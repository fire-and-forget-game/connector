package main

// The terminal game client's side of the backend (`faf-connector play`): the
// game's wire types (src/shared/game.ts), the placement rules the board needs
// for its previews, the HTTP API under /api and what the client remembers
// between runs. The backend stays the judge of every rule.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const boardSize = 10

// chargeMult is CHARGE_PRICE_MULT: a prepaid charge costs twice the in-game price.
const chargeMult = 2

type coord struct {
	X int `json:"x"`
	Y int `json:"y"`
}

type placement struct {
	Slot int    `json:"slot"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	Dir  string `json:"dir"`
}

type fleetSlot struct {
	Name   string `json:"name"`
	Length int    `json:"length"`
}

type powerupDef struct {
	Label       string  `json:"label"`
	CostPerShip float64 `json:"costPerShip"`
	Targeted    bool    `json:"targeted"`
	EndsTurn    bool    `json:"endsTurn"`
	Description string  `json:"description"`
}

// powerupKinds is POWERUP_KINDS, in the order the game shows them.
var powerupKinds = []string{"sonar", "recon", "airstrike"}

type serverConfig struct {
	PublicURL   string                `json:"publicUrl"`
	TunnelURL   string                `json:"tunnelUrl"`
	Fleet       []fleetSlot           `json:"fleet"`
	MinFleet    int                   `json:"minFleet"`
	MaxFleet    int                   `json:"maxFleet"`
	Powerups    map[string]powerupDef `json:"powerups"`
	TurnSeconds int                   `json:"turnSeconds"`
}

func (c serverConfig) fleetFor(size int) []fleetSlot { return c.Fleet[:min(size, len(c.Fleet))] }

// powerupCost is powerupCost() of the game: prices grow with the fleet.
func (c serverConfig) powerupCost(kind string, fleetSize int) int {
	return int(math.Round(c.Powerups[kind].CostPerShip * float64(fleetSize)))
}

type shipView struct {
	Slot        int     `json:"slot"`
	Name        string  `json:"name"`
	Length      int     `json:"length"`
	State       string  `json:"state"`
	Hits        int     `json:"hits"`
	Sunk        bool    `json:"sunk"`
	Cells       []coord `json:"cells"`
	TokensMined float64 `json:"tokensMined"`
	ResourceID  string  `json:"resourceId"`
	Error       string  `json:"error"`
}

type shotView struct {
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Result string `json:"result"`
	Via    string `json:"via"`
}

type intelView struct {
	Kind  string `json:"kind"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	Count int    `json:"count"`
}

type dockView struct {
	ID        string `json:"id"`
	Hostname  string `json:"hostname"`
	Driver    string `json:"driver"`
	Connected bool   `json:"connected"`
	Ships     int    `json:"ships"`
}

type infraSummary struct {
	Label     string     `json:"label"`
	DockToken string     `json:"dockToken"`
	Docks     []dockView `json:"docks"`
}

type playerView struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Connected bool          `json:"connected"`
	Deployed  bool          `json:"deployed"`
	Tokens    float64       `json:"tokens"`
	Bank      float64       `json:"bank"`
	Charges   []string      `json:"charges"`
	Banked    *float64      `json:"banked"`
	Infra     *infraSummary `json:"infra"`
	Ships     []shipView    `json:"ships"`
}

type logEntry struct {
	ID   int    `json:"id"`
	TS   int64  `json:"ts"`
	Text string `json:"text"`
	Tone string `json:"tone"`
}

type gameView struct {
	ID            string      `json:"id"`
	Phase         string      `json:"phase"`
	FleetSize     int         `json:"fleetSize"`
	Turn          string      `json:"turn"`
	TurnDeadline  int64       `json:"turnDeadline"`
	TurnSeconds   int         `json:"turnSeconds"`
	PowerupUsed   bool        `json:"powerupUsed"`
	Winner        string      `json:"winner"`
	Me            playerView  `json:"me"`
	Opponent      *playerView `json:"opponent"`
	Placements    []placement `json:"placements"`
	ShotsFired    []shotView  `json:"shotsFired"`
	ShotsReceived []shotView  `json:"shotsReceived"`
	Intel         []intelView `json:"intel"`
	Log           []logEntry  `json:"log"`
	Server        struct {
		TunnelURL string `json:"tunnelUrl"`
	} `json:"server"`
}

func (g *gameView) myTurn() bool { return g.Phase == "battle" && g.Turn == g.Me.ID }

// ---------------------------------------------------------------------------
// Placement rules (validatePlacements and randomPlacements of the game)

func placementCells(p placement, length int) []coord {
	cells := make([]coord, length)
	for i := range cells {
		if p.Dir == "h" {
			cells[i] = coord{p.X + i, p.Y}
		} else {
			cells[i] = coord{p.X, p.Y + i}
		}
	}
	return cells
}

func inBounds(c coord) bool { return c.X >= 0 && c.Y >= 0 && c.X < boardSize && c.Y < boardSize }

// blockedAround marks the cells of the placements and their neighbours:
// ships need one square of water between them.
func blockedAround(fleet []fleetSlot, ps []placement) map[coord]bool {
	blocked := map[coord]bool{}
	for _, p := range ps {
		for _, c := range placementCells(p, fleet[p.Slot].Length) {
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					blocked[coord{c.X + dx, c.Y + dy}] = true
				}
			}
		}
	}
	return blocked
}

// fits reports whether p can join the others on the board.
func fits(fleet []fleetSlot, others []placement, p placement) bool {
	blocked := blockedAround(fleet, others)
	for _, c := range placementCells(p, fleet[p.Slot].Length) {
		if !inBounds(c) || blocked[c] {
			return false
		}
	}
	return true
}

// completeFleet is true when every ship of the fleet is placed, legally.
func completeFleet(fleet []fleetSlot, ps []placement) bool {
	if len(ps) != len(fleet) {
		return false
	}
	for i, p := range ps {
		if !fits(fleet, ps[:i], p) {
			return false
		}
	}
	return true
}

func randomPlacements(fleet []fleetSlot) []placement {
	for {
		var out []placement
		for slot := range fleet {
			for range 200 {
				p := placement{Slot: slot, X: mrand.IntN(boardSize), Y: mrand.IntN(boardSize), Dir: "h"}
				if mrand.IntN(2) == 0 {
					p.Dir = "v"
				}
				if fits(fleet, out, p) {
					out = append(out, p)
					break
				}
			}
		}
		if len(out) == len(fleet) {
			return out
		}
	}
}

// ---------------------------------------------------------------------------
// HTTP API

type seated struct {
	GameID   string `json:"gameId"`
	PlayerID string `json:"playerId"`
	Secret   string `json:"secret"`
}

type gameSummary struct {
	ID        string   `json:"id"`
	Phase     string   `json:"phase"`
	FleetSize int      `json:"fleetSize"`
	Players   []string `json:"players"`
	Joinable  bool     `json:"joinable"`
}

type gameAPI struct {
	base string
	http *http.Client
}

func newGameAPI(base string) *gameAPI {
	return &gameAPI{base: base, http: &http.Client{Timeout: 15 * time.Second}}
}

// call sends body (if any) as JSON and decodes the answer into out; the
// backend's `{ error }` becomes the error.
func (a *gameAPI) call(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	return json.Unmarshal(data, out)
}

func (a *gameAPI) config(ctx context.Context) (serverConfig, error) {
	var c serverConfig
	err := a.call(ctx, http.MethodGet, "/api/config", nil, &c)
	if err == nil && len(c.Fleet) == 0 {
		err = errors.New("the server sent no fleet; is this a Fire & Forget server?")
	}
	return c, err
}

func (a *gameAPI) bank(ctx context.Context, captainID string) (float64, error) {
	var w struct{ Bank float64 }
	err := a.call(ctx, http.MethodPost, "/api/wallet", map[string]string{"captainId": captainID}, &w)
	return w.Bank, err
}

func (a *gameAPI) create(ctx context.Context, name, captainID string, fleetSize int) (seated, error) {
	var s seated
	err := a.call(ctx, http.MethodPost, "/api/games", map[string]any{"name": name, "captainId": captainID, "fleetSize": fleetSize}, &s)
	return s, err
}

func (a *gameAPI) join(ctx context.Context, gameID, name, captainID string) (seated, error) {
	var s seated
	err := a.call(ctx, http.MethodPost, "/api/games/"+url.PathEscape(gameID)+"/join", map[string]any{"name": name, "captainId": captainID}, &s)
	return s, err
}

func (a *gameAPI) summary(ctx context.Context, gameID string) (gameSummary, error) {
	var s gameSummary
	err := a.call(ctx, http.MethodGet, "/api/games/"+url.PathEscape(gameID), nil, &s)
	return s, err
}

// gameBase turns what the player typed (a site, or the connector's tunnel
// URL) into the HTTP base of the backend.
func gameBase(server string) (string, error) {
	s := strings.TrimSpace(server)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%q is not a server address", server)
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("%q is not an http(s) or ws(s) address", server)
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/tunnel")
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimSuffix(u.String(), "/"), nil
}

// ---------------------------------------------------------------------------
// What the client remembers: the captain (the wallet's secret, as the
// browser keeps it in localStorage), the name and the running game.

type savedSession struct {
	Base     string `json:"base"`
	GameID   string `json:"gameId"`
	PlayerID string `json:"playerId"`
	Secret   string `json:"secret"`
}

type clientState struct {
	CaptainID string        `json:"captainId"`
	Name      string        `json:"name"`
	Session   *savedSession `json:"session,omitempty"`
}

func statePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "fire-and-forget", "client.json"), nil
}

func loadClientState() clientState {
	var s clientState
	if path, err := statePath(); err == nil {
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, &s)
		}
	}
	if s.CaptainID == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		s.CaptainID = hex.EncodeToString(b)
		s.save()
	}
	return s
}

// save keeps the state for the next run; it holds secrets, so only for this user.
func (s clientState) save() {
	path, err := statePath()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(path, b, 0o600)
}
