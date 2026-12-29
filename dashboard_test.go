package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func testDashboard(t *testing.T) (*dashboard, *bool) {
	t.Helper()
	cancelled := false
	d := newDashboard(config{token: "tok", server: "wss://example.test/tunnel"}, localOptions{},
		context.CancelFunc(func() { cancelled = true }), true)
	d.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return d, &cancelled
}

func TestDashboardShips(t *testing.T) {
	d, _ := testDashboard(t)
	d.Update(connEvent{connConnected, "wss://example.test/tunnel"})
	d.Update(shipEvent{id: "a", name: "faf-g1-1-battleship", phase: shipProvisioning, label: "Battleship", length: 4})
	d.Update(shipEvent{id: "b", name: "faf-g1-0-carrier", phase: shipProvisioning, label: "Carrier", length: 5, hits: 1})
	d.Update(shipEvent{id: "a", phase: shipBooting, target: "faf/faf-g1-1-battleship"})
	// A status update knows neither label nor length; they must stay.
	d.Update(shipEvent{id: "a", phase: shipMining, target: "faf/faf-g1-1-battleship", detail: "1 pod(s) mining"})
	d.Update(damageEvent{"a", 2})
	d.Update(minedEvent{"a"})
	d.Update(minedEvent{"a"})
	d.Update(shipEvent{id: "b", phase: shipSunk})

	a := d.ships["a"]
	if a.label != "Battleship" || a.length != 4 || a.hits != 2 || a.mined != 2 || a.phase != shipMining {
		t.Errorf("ship a = %+v", *a)
	}
	if got := d.sortedShips(); got[0].id != "b" || got[1].id != "a" {
		t.Errorf("ships not in slot order: %s, %s", got[0].name, got[1].name)
	}

	view := ansi.Strip(d.render())
	for _, want := range []string{"● connected", "Battleship", "■■■■", "mining", "1/2 mining · 2 solved", "sunk", "×××××"} {
		if !strings.Contains(view, want) {
			t.Errorf("view lacks %q:\n%s", want, view)
		}
	}
	i := 0
	for line := range strings.SplitSeq(view, "\n") {
		if w := ansi.StringWidth(line); w > 100 {
			t.Errorf("line %d is %d cells wide, the terminal 100: %q", i, w, line)
		}
		i++
	}
}

func TestDashboardStop(t *testing.T) {
	d, cancelled := testDashboard(t)
	press := func(k string) tea.Cmd {
		_, cmd := d.Update(tea.KeyPressMsg(keyFor(k)))
		return cmd
	}

	press("q")
	if !d.confirming || *cancelled {
		t.Fatal("q must ask first")
	}
	press("n")
	if d.confirming || *cancelled {
		t.Fatal("n must keep the connector running")
	}
	press("q")
	press("y")
	if !d.stopping || !*cancelled {
		t.Fatal("y must stop the connector")
	}
	if cmd := press("ctrl+c"); cmd == nil || !d.forced {
		t.Fatal("a second ctrl+c must quit right away")
	}
}

func TestDashboardLogKeepsTheLatest(t *testing.T) {
	d, _ := testDashboard(t)
	for i := range maxLogLines + 10 {
		d.Update(logMsg{text: strings.Repeat("x", i%7)})
	}
	if len(d.logs) != maxLogLines {
		t.Errorf("%d log lines kept, want %d", len(d.logs), maxLogLines)
	}
}

// keyFor is the key press String() reports as k.
func keyFor(k string) tea.Key {
	if k == "ctrl+c" {
		return tea.Key{Code: 'c', Mod: tea.ModCtrl}
	}
	return tea.Key{Code: rune(k[0]), Text: k}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{send: func(l string) { got = append(got, l) }}
	w.Write([]byte("first\nsec"))
	w.Write([]byte("ond\r\n\x1b[32mcoloured\x1b[0m\rredrawn\n\n"))
	if want := []string{"first", "second", "coloured", "redrawn"}; !slices.Equal(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
}

func TestDisplayName(t *testing.T) {
	for name, want := range map[string]string{
		"faf-abc123-5-patrol-boat": "Patrol Boat",
		"faf-abc123-0-carrier":     "Carrier",
		"web":                      "web",
	} {
		if got := displayName(name); got != want {
			t.Errorf("displayName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestValidateServer(t *testing.T) {
	for s, ok := range map[string]bool{
		"wss://fire-and-forget.app/tunnel": true,
		"ws://localhost:8080/tunnel":       true,
		"https://fire-and-forget.app":      false,
		"fire-and-forget.app":              false,
		"":                                 false,
	} {
		if err := validateServer(s); (err == nil) != ok {
			t.Errorf("validateServer(%q) = %v", s, err)
		}
	}
}

func TestExistingTarget(t *testing.T) {
	o := localOptions{kubeconfig: "/k/config", kubeContext: "prod"}
	if got := o.existingTarget(); !slices.Equal(got, []string{"--kubeconfig", "/k/config", "--context", "prod"}) {
		t.Errorf("target = %v", got)
	}
	if (localOptions{}).existing() {
		t.Error("no kubeconfig and no context is not an existing cluster")
	}
}

func TestDashboardKeepsAFailureOnScreen(t *testing.T) {
	d, _ := testDashboard(t)
	if _, cmd := d.Update(doneMsg{errors.New("creating the cluster: no runtime")}); cmd != nil {
		t.Fatal("a failure must stay on screen")
	}
	if view := ansi.Strip(d.render()); !strings.Contains(view, "✗ creating the cluster: no runtime") || !strings.Contains(view, "press any key") {
		t.Errorf("view:\n%s", view)
	}
	if _, cmd := d.Update(tea.KeyPressMsg(keyFor("x"))); cmd == nil {
		t.Error("any key must quit after a failure")
	}
}

func TestDashboardClearsShipsOnFleetCleared(t *testing.T) {
	d, _ := testDashboard(t)
	d.Update(connEvent{connConnected, "wss://example.test/tunnel"})
	d.Update(shipEvent{id: "a", name: "faf-g1-0-carrier", phase: shipMining, label: "Carrier", length: 5})
	d.Update(logMsg{text: "fleet wiped; ready for the next game"})
	d.Update(fleetClearedEvent{})

	if len(d.ships) != 0 {
		t.Errorf("ships = %d, want 0", len(d.ships))
	}
	view := ansi.Strip(d.render())
	for _, want := range []string{"● connected", "No active ships", "fleet wiped; ready for the next game"} {
		if !strings.Contains(view, want) {
			t.Errorf("view lacks %q:\n%s", want, view)
		}
	}
}
