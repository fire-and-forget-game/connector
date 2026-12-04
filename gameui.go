package main

// The game screen of `faf-connector play`: lobby, placing the fleet, the
// battle and its result, driven by the game socket (gamenet.go). Once the fleet
// is deployed it also runs the fleet's connector (runLocal) in the background,
// whose progress shows up next to the game. Rendering is in gameview.go.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type (
	tickMsg time.Time
	// stopMsg: the connector was told to stop (SIGTERM), so the game screen
	// leaves once the fleet is cleaned up.
	stopMsg struct{}
)

type gameUI struct {
	ctx      context.Context
	base     string
	cfg      serverConfig
	sock     *gameSocket
	opts     localOptions
	external bool
	// deliver hands a message to the program from any goroutine.
	deliver func(any)
	st      styles
	spin    spinner.Model
	width   int
	height  int
	now     time.Time

	game   *gameView
	online bool
	flash  string
	bad    bool
	flashT time.Time

	// Placing the fleet: local until it is complete and sent.
	placed   []placement
	synced   bool
	active   int
	vertical bool
	cursor   coord
	buying   bool

	// power is the targeted power-up waiting for its target; turn notices a
	// new turn, which drops it.
	power string
	turn  string

	// The fleet's connector.
	fleetStarted, fleetDone bool
	stopFleet               context.CancelFunc
	fleetPhase              string
	fleetConn               connEvent
	fleetLog                []logMsg
	fleetErr                error
	// shipProblems are the connector's reasons a ship is not mining, by slot.
	shipProblems map[int]string

	confirming bool
	// leaving: quit once the fleet is cleaned up.
	leaving, forced bool
}

// runGameUI plays the game; it reports whether the game finished.
func runGameUI(ctx context.Context, base string, cfg serverConfig, seat seated, o localOptions, external bool) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	u := &gameUI{
		ctx: ctx, base: base, cfg: cfg, opts: o, external: external,
		st:           newStyles(lipgloss.HasDarkBackground(os.Stdin, os.Stdout)),
		now:          time.Now(),
		shipProblems: map[int]string{},
		fleetConn:    connEvent{state: connConnecting},
	}
	u.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(u.st.accent))
	p := tea.NewProgram(u)
	u.deliver = func(m any) { p.Send(m) }
	u.sock = newGameSocket(base, seat, u.deliver)

	// The terminal belongs to the game now; the connector's log goes to it.
	// (Nothing in Update may log: Send would wait for Update itself.)
	out := &lineWriter{send: func(line string) { p.Send(logMsg{time.Now(), line}) }}
	log.SetFlags(0)
	log.SetOutput(out)
	toolOutput = out
	go u.sock.run(ctx)
	go func() {
		<-ctx.Done()
		p.Send(stopMsg{})
	}()

	_, err := p.Run()
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags)
	fmt.Println(u.summary())
	finished := u.game != nil && u.game.Phase == "finished"
	switch {
	case err != nil:
		return finished, err
	case u.forced:
		return finished, errors.New("quit without cleaning up the fleet: run `faf-connector play` again to resume the game and remove it")
	}
	return finished, u.fleetErr
}

func tick() tea.Cmd {
	return tea.Tick(250*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (u *gameUI) Init() tea.Cmd { return tea.Batch(u.spin.Tick, tick()) }

func (u *gameUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		u.width, u.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		return u, u.key(msg.String())
	case tickMsg:
		u.now = time.Time(msg)
		return u, tick()
	case spinner.TickMsg:
		var cmd tea.Cmd
		u.spin, cmd = u.spin.Update(msg)
		return u, cmd

	case socketMsg:
		u.online = msg.online
	case gameStateMsg:
		u.setGame(msg.game)
	case gameErrMsg:
		u.note(msg.text, true)
		if strings.HasPrefix(msg.text, "Unknown game") {
			return u, u.leave()
		}

	case logMsg:
		u.fleetLog = append(u.fleetLog, msg)
		if len(u.fleetLog) > maxLogLines {
			u.fleetLog = slices.Clone(u.fleetLog[len(u.fleetLog)-maxLogLines:])
		}
	case connEvent:
		u.fleetConn = msg
	case phaseEvent:
		u.fleetPhase = msg.text
	case shipEvent:
		if slot, ok := shipSlot(msg.name); ok {
			if msg.detail == "" || msg.phase == shipMining {
				delete(u.shipProblems, slot)
			} else {
				u.shipProblems[slot] = msg.detail
			}
		}
	case doneMsg:
		u.fleetDone, u.fleetErr = true, msg.err
		if u.leaving {
			return u, tea.Quit
		}
	case stopMsg:
		return u, u.leave()
	}
	return u, nil
}

func (u *gameUI) setGame(g *gameView) {
	u.game = g
	if !u.synced {
		// A resumed game: pick up the placement the backend has.
		u.placed, u.synced = slices.Clone(g.Placements), true
	}
	if g.Turn != u.turn {
		u.turn, u.power = g.Turn, ""
	}
	u.maybeStartFleet()
}

// maybeStartFleet runs the fleet's connector as soon as the backend made the
// fleet, which hands out its token.
func (u *gameUI) maybeStartFleet() {
	g := u.game
	if u.external || u.fleetStarted || g.Phase == "finished" || g.Me.Infra == nil || g.Me.Infra.DockToken == "" {
		return
	}
	u.fleetStarted = true
	ctx, stop := context.WithCancel(u.ctx)
	u.stopFleet = stop
	c := config{server: g.Server.TunnelURL, token: g.Me.Infra.DockToken, notify: u.deliver}
	o := u.opts
	go func() {
		err := runLocal(ctx, c, o)
		u.deliver(doneMsg{err})
	}()
}

func (u *gameUI) fleetRunning() bool { return u.fleetStarted && !u.fleetDone }

func (u *gameUI) note(text string, bad bool) {
	u.flash, u.bad, u.flashT = text, bad, u.now
}

// send writes to the game socket off the UI's goroutine.
func (u *gameUI) send(msg map[string]any) tea.Cmd {
	return func() tea.Msg {
		if err := u.sock.send(msg); err != nil {
			return gameErrMsg{err.Error()}
		}
		return nil
	}
}

// leave quits once the fleet is cleaned up. The game itself goes on, so
// `faf-connector play` can resume it.
func (u *gameUI) leave() tea.Cmd {
	u.leaving = true
	if u.fleetRunning() {
		u.stopFleet()
		return nil
	}
	return tea.Quit
}

// ---------------------------------------------------------------------------
// Keys

func (u *gameUI) key(k string) tea.Cmd {
	if u.leaving {
		if k == "ctrl+c" {
			u.forced = true
			return tea.Quit
		}
		return nil
	}
	if u.confirming {
		u.confirming = false
		if k == "y" || k == "enter" {
			// The backend ends the game, which also ends the fleet's connector.
			u.leaving = true
			if u.fleetRunning() {
				return u.send(map[string]any{"type": "abandon"})
			}
			return tea.Sequence(u.send(map[string]any{"type": "abandon"}), tea.Quit)
		}
		return nil
	}
	switch k {
	case "ctrl+c":
		return u.leave()
	case "q":
		if u.game == nil || u.game.Phase == "finished" {
			return u.leave()
		}
		u.confirming = true
		return nil
	}
	if u.game == nil {
		return nil
	}
	switch u.game.Phase {
	case "lobby":
		if k == "c" {
			u.note("Game code copied", false)
			return tea.SetClipboard(u.game.ID)
		}
	case "setup":
		return u.setupKey(k)
	case "battle":
		return u.battleKey(k)
	}
	return nil
}

func (u *gameUI) moveCursor(k string) bool {
	dx, dy := 0, 0
	switch k {
	case "left", "h":
		dx = -1
	case "right", "l":
		dx = 1
	case "up", "k":
		dy = -1
	case "down", "j":
		dy = 1
	default:
		return false
	}
	u.cursor = coord{min(max(u.cursor.X+dx, 0), boardSize-1), min(max(u.cursor.Y+dy, 0), boardSize-1)}
	return true
}

func (u *gameUI) setupKey(k string) tea.Cmd {
	g := u.game
	fleet := u.cfg.fleetFor(g.FleetSize)
	if u.buying {
		u.buying = false
		if kind, ok := map[string]string{"s": "sonar", "r": "recon", "a": "airstrike"}[k]; ok {
			return u.send(map[string]any{"type": "buyCharge", "kind": kind})
		}
		return nil
	}
	if k == "b" {
		u.buying = true
		return nil
	}
	if g.Me.Deployed || u.moveCursor(k) {
		return nil
	}
	switch k {
	case "r":
		u.vertical = !u.vertical
	case "tab":
		u.active = (u.active + 1) % len(fleet)
	case "shift+tab":
		u.active = (u.active + len(fleet) - 1) % len(fleet)
	case "enter", "space":
		return u.placeActive(fleet)
	case "R":
		u.placed = randomPlacements(fleet)
		return u.sendPlacements()
	case "x":
		u.placed = nil
		u.active = 0
	case "d":
		if !completeFleet(fleet, u.placed) {
			u.note("Place all your ships first", true)
			return nil
		}
		return tea.Sequence(u.sendPlacements(), u.send(map[string]any{"type": "deploy", "infra": map[string]string{"kind": "connector"}}))
	default:
		if n, err := strconv.Atoi(k); err == nil && n >= 1 && n <= len(fleet) {
			u.active = n - 1
		}
	}
	return nil
}

func (u *gameUI) activePlacement() placement {
	dir := "h"
	if u.vertical {
		dir = "v"
	}
	return placement{Slot: u.active, X: u.cursor.X, Y: u.cursor.Y, Dir: dir}
}

// othersThanActive are the placed ships except the one being placed.
func (u *gameUI) othersThanActive() []placement {
	return slices.DeleteFunc(slices.Clone(u.placed), func(p placement) bool { return p.Slot == u.active })
}

func (u *gameUI) placeActive(fleet []fleetSlot) tea.Cmd {
	p := u.activePlacement()
	others := u.othersThanActive()
	if !fits(fleet, others, p) {
		u.note(fleet[u.active].Name+" does not fit there: ships need a square of water between them", true)
		return nil
	}
	u.placed = append(others, p)
	for slot := range fleet {
		if !slices.ContainsFunc(u.placed, func(q placement) bool { return q.Slot == slot }) {
			u.active = slot
			break
		}
	}
	if completeFleet(fleet, u.placed) {
		return u.sendPlacements()
	}
	return nil
}

func (u *gameUI) sendPlacements() tea.Cmd {
	return u.send(map[string]any{"type": "place", "placements": u.placed})
}

func (u *gameUI) battleKey(k string) tea.Cmd {
	g := u.game
	if u.moveCursor(k) {
		return nil
	}
	if !g.myTurn() {
		return nil
	}
	switch k {
	case "esc":
		u.power = ""
	case "enter", "space", "f":
		if kind := u.power; kind != "" {
			u.power = ""
			return u.send(map[string]any{"type": "powerup", "kind": kind, "x": u.cursor.X, "y": u.cursor.Y})
		}
		return u.send(map[string]any{"type": "fire", "x": u.cursor.X, "y": u.cursor.Y})
	case "s":
		return u.usePower("sonar")
	case "r":
		return u.usePower("recon")
	case "a":
		return u.usePower("airstrike")
	}
	return nil
}

// powerReady says why a power-up cannot be used now, or "".
func (u *gameUI) powerReady(kind string) string {
	g := u.game
	switch {
	case !g.myTurn():
		return "wait for your turn"
	case g.PowerupUsed:
		return "one power-up per turn"
	case slices.Contains(g.Me.Charges, kind):
		return ""
	case g.Me.Tokens < float64(u.cfg.powerupCost(kind, g.FleetSize)):
		return fmt.Sprintf("needs %d tokens", u.cfg.powerupCost(kind, g.FleetSize))
	}
	return ""
}

func (u *gameUI) usePower(kind string) tea.Cmd {
	if why := u.powerReady(kind); why != "" {
		u.note(u.cfg.Powerups[kind].Label+": "+why, true)
		return nil
	}
	if u.cfg.Powerups[kind].Targeted {
		if u.power == kind {
			u.power = ""
		} else {
			u.power = kind
		}
		return nil
	}
	return u.send(map[string]any{"type": "powerup", "kind": kind})
}

// shipResource matches the name of a ship's Deployment (instanceName of the
// backend): faf-<game scope>-<slot>-<ship>.
var shipResource = regexp.MustCompile(`^faf-.+?-(\d+)-([a-z0-9-]+)$`)

func shipSlot(name string) (int, bool) {
	m := shipResource.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	slot, err := strconv.Atoi(m[1])
	return slot, err == nil
}
