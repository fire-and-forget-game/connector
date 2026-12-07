package main

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

var testFleet = []fleetSlot{{"Carrier", 5}, {"Battleship", 4}, {"Cruiser", 3}, {"Submarine", 3}, {"Destroyer", 2}}

func TestPlacementRules(t *testing.T) {
	carrier := placement{Slot: 0, X: 0, Y: 0, Dir: "h"}
	if !fits(testFleet, nil, carrier) {
		t.Fatal("a carrier fits into the corner")
	}
	if fits(testFleet, nil, placement{Slot: 0, X: 6, Y: 0, Dir: "h"}) {
		t.Error("a carrier at F1 leaves the board")
	}
	// Touching, even diagonally, is not allowed: ships need water between them.
	if fits(testFleet, []placement{carrier}, placement{Slot: 4, X: 5, Y: 1, Dir: "h"}) {
		t.Error("a ship touching the carrier's corner fits")
	}
	if !fits(testFleet, []placement{carrier}, placement{Slot: 4, X: 0, Y: 2, Dir: "h"}) {
		t.Error("a ship one row of water away does not fit")
	}
	for range 50 {
		if ps := randomPlacements(testFleet); !completeFleet(testFleet, ps) {
			t.Fatalf("random placement is not a legal fleet: %v", ps)
		}
	}
	if completeFleet(testFleet, []placement{carrier}) {
		t.Error("one ship is not a fleet")
	}
}

func TestGameBase(t *testing.T) {
	for in, want := range map[string]string{
		"fire-and-forget.app":              "https://fire-and-forget.app",
		"https://fire-and-forget.app/":     "https://fire-and-forget.app",
		"wss://fire-and-forget.app/tunnel": "https://fire-and-forget.app",
		"ws://localhost:8080/tunnel":       "http://localhost:8080",
		"http://127.0.0.1:8080":            "http://127.0.0.1:8080",
	} {
		if got, err := gameBase(in); err != nil || got != want {
			t.Errorf("gameBase(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := gameBase("ftp://x"); err == nil {
		t.Error("ftp accepted")
	}
}

func TestShipNames(t *testing.T) {
	for name, want := range map[string]struct {
		slot  int
		label string
	}{
		"faf-dd336ec2-b-0-carrier":     {0, "Carrier"},
		"faf-12345678-a-5-patrol-boat": {5, "Patrol Boat"},
		"faf-abc-3-submarine":          {3, "Submarine"},
	} {
		if slot, ok := shipSlot(name); !ok || slot != want.slot {
			t.Errorf("shipSlot(%q) = %d, %t", name, slot, ok)
		}
		if got := displayName(name); got != want.label {
			t.Errorf("displayName(%q) = %q, want %q", name, got, want.label)
		}
	}
}

func testGameUI(t *testing.T, g *gameView) *gameUI {
	t.Helper()
	u := &gameUI{
		ctx: context.Background(), base: "http://example.test", st: newStyles(true),
		shipProblems: map[int]string{}, online: true,
		cfg: serverConfig{Fleet: testFleet, Powerups: map[string]powerupDef{
			"sonar": {Label: "Sonar Ping", CostPerShip: 1.5, Targeted: true}, "recon": {Label: "Recon Drone", CostPerShip: 2},
			"airstrike": {Label: "Airstrike", CostPerShip: 5, Targeted: true, EndsTurn: true},
		}},
		// No socket: this game is offline, so nothing is sent.
		sock: &gameSocket{},
	}
	u.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	u.Update(gameStateMsg{g})
	return u
}

func press(u *gameUI, keys ...string) {
	for _, k := range keys {
		u.Update(tea.KeyPressMsg(keyFor(k)))
	}
}

func TestPlacingTheFleet(t *testing.T) {
	g := &gameView{ID: "g1", Phase: "setup", FleetSize: 2, Me: playerView{ID: "me", Name: "Robin"}}
	u := testGameUI(t, g)
	fleet := u.cfg.fleetFor(2)

	press(u, "enter") // carrier at A1, horizontal
	if len(u.placed) != 1 || u.active != 1 {
		t.Fatalf("after placing the carrier: %v, active %d", u.placed, u.active)
	}
	press(u, "enter") // the battleship would touch the carrier
	if len(u.placed) != 1 || !u.bad {
		t.Fatal("a touching battleship was placed")
	}
	press(u, "j", "j", "r", "enter") // A3, vertical
	if !completeFleet(fleet, u.placed) {
		t.Fatalf("fleet not complete: %v", u.placed)
	}
	view := ansi.Strip(u.render())
	for _, want := range []string{"Place your fleet", "Press d to deploy", "Armory"} {
		if !strings.Contains(view, want) {
			t.Errorf("setup view lacks %q:\n%s", want, view)
		}
	}
	press(u, "x")
	if len(u.placed) != 0 {
		t.Error("x does not clear the board")
	}
}

func TestBattleScreen(t *testing.T) {
	g := &gameView{
		ID: "g1", Phase: "battle", FleetSize: 2, Turn: "me", TurnSeconds: 30,
		Me: playerView{ID: "me", Name: "Robin", Tokens: 2, Ships: []shipView{
			{Slot: 0, Name: "Carrier", Length: 5, State: "online", Cells: []coord{{0, 0}, {1, 0}, {2, 0}, {3, 0}, {4, 0}}, Hits: 1},
			{Slot: 1, Name: "Battleship", Length: 4, State: "booting", Cells: []coord{{0, 2}, {0, 3}, {0, 4}, {0, 5}}},
		}},
		Opponent:      &playerView{ID: "them", Name: "Lea", Ships: []shipView{{Slot: 0, Name: "Carrier", Length: 5}, {Slot: 1, Name: "Battleship", Length: 4, Sunk: true, Hits: 4}}},
		ShotsFired:    []shotView{{X: 3, Y: 3, Result: "hit"}, {X: 9, Y: 9, Result: "miss"}},
		ShotsReceived: []shotView{{X: 1, Y: 0, Result: "hit"}},
		Intel:         []intelView{{Kind: "sonar", X: 5, Y: 5, Count: 2}},
		Log:           []logEntry{{ID: 1, Text: "Robin fires at D4: hit!", Tone: "hit"}},
	}
	u := testGameUI(t, g)
	u.Update(shipEvent{name: "faf-g1-a-1-battleship", phase: shipBooting, detail: "ErrImagePull: ghcr.io/x: 403 Forbidden"})

	view := ansi.Strip(u.render())
	for _, want := range []string{"Your turn: fire!", "Enemy waters", "Your fleet", "✕", "○", "2", "sunk", "Robin fires at D4", "403 Forbidden", "Sonar Ping"} {
		if !strings.Contains(view, want) {
			t.Errorf("battle view lacks %q:\n%s", want, view)
		}
	}

	press(u, "a") // airstrike costs 10, there are 2 tokens
	if u.power != "" || !u.bad {
		t.Error("an unaffordable airstrike was selected")
	}
	u.game.Me.Tokens = 20
	press(u, "a")
	if u.power != "airstrike" {
		t.Fatal("the airstrike was not selected")
	}
	press(u, "esc")
	if u.power != "" {
		t.Error("esc does not cancel the airstrike")
	}
	press(u, "a")
	u.Update(gameStateMsg{&gameView{ID: "g1", Phase: "battle", FleetSize: 2, Turn: "them", Me: g.Me, Opponent: g.Opponent}})
	if u.power != "" {
		t.Error("a selected power-up carried over into the opponent's turn")
	}
	for _, width := range []int{120, 80} {
		u.Update(tea.WindowSizeMsg{Width: width, Height: 40})
		for _, line := range strings.Split(ansi.Strip(u.render()), "\n") {
			if w := ansi.StringWidth(line); w > width {
				t.Errorf("line is %d cells wide in a %d column terminal: %q", w, width, line)
			}
		}
	}
}

func TestAbandonAsksFirst(t *testing.T) {
	u := testGameUI(t, &gameView{ID: "g1", Phase: "setup", FleetSize: 2, Me: playerView{ID: "me"}})
	press(u, "q")
	if !u.confirming || u.leaving {
		t.Fatal("q must ask before abandoning")
	}
	press(u, "n")
	if u.confirming || u.leaving {
		t.Fatal("n must keep playing")
	}
}
