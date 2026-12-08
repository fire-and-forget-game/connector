package main

import (
	"context"
	"errors"
	"fmt"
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
	d.Update(shipEvent{id: "a", phase: shipReady, target: "faf/faf-g1-1-battleship", detail: "1 pod(s) mining"})
	d.Update(damageEvent{"a", 2})
	d.Update(minedEvent{"a"})
	d.Update(minedEvent{"a"})
	d.Update(shipEvent{id: "b", phase: shipSunk})

	a := d.ships["a"]
	if a.label != "Battleship" || a.length != 4 || a.hits != 2 || a.mined != 2 || a.phase != shipReady {
		t.Errorf("ship a = %+v", *a)
	}
	if got := d.sortedShips(); got[0].id != "b" || got[1].id != "a" {
		t.Errorf("ships not in slot order: %s, %s", got[0].name, got[1].name)
	}

	// A ready miner only mines while the backend hands out challenges.
	d.Update(miningEvent{miningSetup})
	if view := ansi.Strip(d.render()); strings.Contains(view, "■■■■   mining") || !strings.Contains(view, "■■■■   ready") || !strings.Contains(view, "1/2 ready · mining starts with the battle") {
		t.Errorf("before the battle the ship is ready, not mining:\n%s", view)
	}
	d.Update(miningEvent{miningOpen})
	view := ansi.Strip(d.render())
	for _, want := range []string{"● connected", "Battleship", "■■■■   mining", "1/2 ready · mining during the enemy's turn · 2 solved", "sunk", "×××××"} {
		if !strings.Contains(view, want) {
			t.Errorf("view lacks %q:\n%s", want, view)
		}
	}
	for i, line := range strings.Split(view, "\n") {
		if w := ansi.StringWidth(line); w > 100 {
			t.Errorf("line %d is %d cells wide, the terminal 100: %q", i, w, line)
		}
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

func TestDashboardShowsWhyAShipIsStuck(t *testing.T) {
	d, _ := testDashboard(t)
	d.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	reason := "ImagePullBackOff: ghcr.io/x/faf-miner:latest: 403 Forbidden"
	d.Update(shipEvent{id: "a", name: "faf-g1-1-battleship", phase: shipProvisioning, label: "Battleship", length: 4})
	d.Update(shipEvent{id: "a", phase: shipStuck, target: "faf/faf-g1-1-battleship", detail: reason})

	view := ansi.Strip(d.render())
	// The row is too narrow for the reason; the lines under it are not.
	if !strings.Contains(view, "stuck") || !strings.Contains(view, "Forbidden") {
		t.Errorf("view lacks the stuck ship's reason:\n%s", view)
	}
	assertFits(t, view, 60, 30)
	if summary := ansi.Strip(d.summary()); !strings.Contains(summary, "Forbidden") {
		t.Errorf("summary lacks the reason:\n%s", summary)
	}
}

func TestDashboardShowsWhyItCannotConnect(t *testing.T) {
	d, _ := testDashboard(t)
	d.Update(connEvent{connRetrying, "dial: connection refused; retrying in 4s"})
	// The next attempt does not hide why the last one failed...
	d.Update(connEvent{connConnecting, "wss://example.test/tunnel"})
	if view := ansi.Strip(d.render()); !strings.Contains(view, "connection refused") {
		t.Errorf("view lacks the connection error:\n%s", view)
	}
	// ...but a successful one does.
	d.Update(connEvent{connConnected, "wss://example.test/tunnel"})
	if view := ansi.Strip(d.render()); strings.Contains(view, "connection refused") {
		t.Errorf("connected, but the old error is still shown:\n%s", view)
	}
	d.Update(connEvent{connEnded, "the game is over"})
	if view := ansi.Strip(d.render()); !strings.Contains(view, "the game is over") {
		t.Errorf("view lacks why the fleet ended:\n%s", view)
	}
}

func TestDashboardFitsTheTerminal(t *testing.T) {
	for _, size := range []struct{ w, h, ships int }{{100, 30, 5}, {60, 20, 5}, {80, 16, 8}, {50, 24, 3}} {
		d, _ := testDashboard(t)
		d.Update(tea.WindowSizeMsg{Width: size.w, Height: size.h})
		d.Update(connEvent{connRetrying, strings.Repeat("a long dial error ", 6)})
		for i := range size.ships {
			id := string(rune('a' + i))
			d.Update(shipEvent{id: id, name: "faf-g1-" + id + "-carrier", phase: shipProvisioning, label: "Carrier", length: 5})
			if i%2 == 0 {
				d.Update(shipEvent{id: id, phase: shipStuck, detail: "not scheduled: " + strings.Repeat("0/1 nodes are available ", 8)})
			}
		}
		for range 20 {
			d.Update(logMsg{text: "line"})
		}
		view := ansi.Strip(d.render())
		assertFits(t, view, size.w, size.h)
		if lines := strings.Count(view, "\n") + 1; lines < size.h && strings.Contains(view, "more (enlarge") {
			t.Errorf("%dx%d: ships hidden although %d rows are free:\n%s", size.w, size.h, size.h-lines, view)
		}
	}
}

func assertFits(t *testing.T, view string, w, h int) {
	t.Helper()
	lines := strings.Split(view, "\n")
	if len(lines) > h {
		t.Errorf("%d lines, the terminal %d:\n%s", len(lines), h, view)
	}
	for i, line := range lines {
		if lw := ansi.StringWidth(line); lw > w {
			t.Errorf("line %d is %d cells wide, the terminal %d: %q", i, lw, w, line)
		}
	}
}

func TestRunRecovered(t *testing.T) {
	err := runRecovered(func() error {
		var k *kube
		return k.ensureNamespace(context.Background())
	})
	if p, ok := errors.AsType[*panicError](err); !ok || !strings.HasPrefix(err.Error(), "internal error: ") || len(p.stack) == 0 {
		t.Errorf("err = %v", err)
	}
	if err := runRecovered(func() error { return errors.New("plain") }); err == nil || err.Error() != "plain" {
		t.Errorf("err = %v", err)
	}
}

func TestWatchedPhase(t *testing.T) {
	for _, c := range []struct {
		h     shipHealth
		mined bool
		want  shipPhase
	}{
		{shipHealth{ready: true}, false, shipReady},
		{shipHealth{ready: true}, true, shipReady},
		{shipHealth{}, false, shipBooting},
		{shipHealth{}, true, shipWaiting},
		{shipHealth{stuck: true}, false, shipStuck},
		{shipHealth{stuck: true}, true, shipStuck},
	} {
		if got := watchedPhase(c.h, c.mined); got != c.want {
			t.Errorf("watchedPhase(%+v, %v) = %v, want %v", c.h, c.mined, got, c.want)
		}
	}
}

// The summary keeps the dashboard's boxes, sized to what is in them.
func TestDashboardSummary(t *testing.T) {
	d, _ := testDashboard(t)
	d.Update(connEvent{connConnected, ""})
	d.Update(miningEvent{miningOpen})
	d.Update(shipEvent{id: "a", name: "faf-g1-0-carrier", phase: shipReady, label: "Carrier", length: 5})
	for i := range summaryLogLines + 5 {
		d.Update(logMsg{text: fmt.Sprintf("line %d", i)})
	}
	d.Update(connEvent{connEnded, "game over"})

	summary := ansi.Strip(d.summary())
	for _, want := range []string{"FIRE & FORGET", "■ game over", "Ships", "╭", "Carrier", "Log", "line 16"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
	// After the game nothing mines; and only the latest lines are kept.
	if strings.Contains(summary, "mining") || strings.Contains(summary, "line 4\n") {
		t.Errorf("summary:\n%s", summary)
	}
	// Header, blank, ships (heading, 2 borders, 1 ship), blank, log (heading,
	// 2 borders, the lines): no padding to the window's height.
	if got, want := strings.Count(summary, "\n")+1, 2+1+4+1+3+summaryLogLines; got != want {
		t.Errorf("summary has %d lines, want %d:\n%s", got, want, summary)
	}
	assertFits(t, summary, 100, 100)
}
