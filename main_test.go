package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

func TestReadToken(t *testing.T) {
	for in, want := range map[string]string{
		"ABC-DEF\n":     "ABC-DEF",
		" ABC-DEF \r\n": "ABC-DEF", // Windows console, stray spaces from pasting
		"ABC-DEF":       "ABC-DEF", // piped without a trailing newline
	} {
		if got, err := readToken(bufio.NewReader(strings.NewReader(in))); err != nil || got != want {
			t.Errorf("readToken(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "\n", "  \n"} {
		if _, err := readToken(bufio.NewReader(strings.NewReader(in))); err == nil {
			t.Errorf("readToken(%q) accepted an empty code", in)
		}
	}
}

func TestVersionInfo(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "1.2.3"
	got := versionInfo()
	for _, want := range []string{
		"faf-connector 1.2.3",
		"ghcr.io/fire-and-forget-game/faf-miner:1.2.3",
		runtime.GOOS + "/" + runtime.GOARCH,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("versionInfo lacks %q:\n%s", want, got)
		}
	}
	version = "dev"
	if got := versionInfo(); !strings.Contains(got, "faf-miner:latest") {
		t.Errorf("a dev build runs the latest miner:\n%s", got)
	}
}

func TestSessionPersistsAcrossGames(t *testing.T) {
	f := newFakeAPI("web")
	k := testKube(t, f, "web")

	var evMu sync.Mutex
	var cleared int
	notify := func(e any) {
		if _, ok := e.(fleetClearedEvent); ok {
			evMu.Lock()
			cleared++
			evMu.Unlock()
		}
	}

	readMsg := func(ctx context.Context, conn *websocket.Conn) map[string]any {
		t.Helper()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("reading connector message: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("unmarshalling connector message: %v", err)
		}
		return m
	}
	writeMsg := func(ctx context.Context, conn *websocket.Conn, v map[string]any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("writing backend message: %v", err)
		}
	}
	waitForType := func(ctx context.Context, conn *websocket.Conn, want string) map[string]any {
		t.Helper()
		for {
			m := readMsg(ctx, conn)
			if m["type"] == want {
				return m
			}
		}
	}

	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()

		if m := readMsg(ctx, conn); m["type"] != "hello" {
			t.Errorf("first message = %v, want hello", m)
			return
		}
		writeMsg(ctx, conn, map[string]any{"type": "welcome", "ships": []string{}, "statusIntervalSec": 10})
		waitForType(ctx, conn, "ready")

		// Round 1: provision a ship, wait until ready, then send destroy + release back to back.
		writeMsg(ctx, conn, map[string]any{
			"type": "provision", "shipId": "ship-1", "name": "faf-g1-0-carrier",
			"label": "Carrier", "length": 5, "hits": 0,
		})
		if m := waitForType(ctx, conn, "provisioned"); m["ok"] != true || m["detail"] != "shop/web" {
			t.Errorf("round 1 provisioned = %v", m)
			return
		}
		waitForType(ctx, conn, "status")

		writeMsg(ctx, conn, map[string]any{"type": "destroy", "shipId": "ship-1", "name": "faf-g1-0-carrier"})
		writeMsg(ctx, conn, map[string]any{"type": "release", "reason": "game over"})
		waitForType(ctx, conn, "ready")

		f.mu.Lock()
		web := f.deployments["web"]
		replicas, annLen := web.replicas, len(web.annotations)
		f.mu.Unlock()
		if replicas != 3 || annLen != 0 {
			t.Errorf("after release: replicas=%d annotations=%d, want 3 and 0", replicas, annLen)
			return
		}

		// Round 2 on the same WebSocket connection.
		writeMsg(ctx, conn, map[string]any{"type": "welcome", "ships": []string{}, "statusIntervalSec": 10})
		writeMsg(ctx, conn, map[string]any{
			"type": "provision", "shipId": "ship-2", "name": "faf-g2-0-carrier",
			"label": "Carrier", "length": 5, "hits": 0,
		})
		if m := waitForType(ctx, conn, "provisioned"); m["ok"] != true || m["detail"] != "shop/web" {
			t.Errorf("round 2 provisioned = %v", m)
			return
		}
		close(done)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	sess := newSession(config{server: wsURL, token: "ABCD-EFGH-JKLM", dockID: "faf-1234", driver: "kubernetes", kube: k, notify: notify})
	errCh := make(chan error, 1)
	go func() {
		errCh <- sess.run(ctx)
	}()

	<-done
	cancel()
	<-errCh

	evMu.Lock()
	defer evMu.Unlock()
	if cleared < 2 {
		t.Errorf("fleetClearedEvent count = %d, want at least 2 (initial welcome + release)", cleared)
	}
}

func TestSessionWipesLeftoverFleetOnReconnectWhenBackendHasNoShips(t *testing.T) {
	f := newFakeAPI("web")
	f.deployments["web"].replicas = 0
	f.deployments["web"].annotations = map[string]string{
		annFleet: "faf-1234", annShipID: "old-ship", annReplicas: "3",
	}
	k := testKube(t, f, "web")

	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()

		_, _, err = conn.Read(ctx) // hello
		if err != nil {
			t.Errorf("read hello: %v", err)
			return
		}
		b, _ := json.Marshal(map[string]any{"type": "welcome", "ships": []string{}, "statusIntervalSec": 10})
		_ = conn.Write(ctx, websocket.MessageText, b)

		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Errorf("read ready: %v", err)
			return
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] != "ready" {
			t.Errorf("message after welcome = %v, want ready", m)
			return
		}
		f.mu.Lock()
		web := f.deployments["web"]
		replicas, annLen := web.replicas, len(web.annotations)
		f.mu.Unlock()
		if replicas != 3 || annLen != 0 {
			t.Errorf("workload must be restored before ready: replicas=%d annotations=%d", replicas, annLen)
		}
		close(done)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	sess := newSession(config{server: wsURL, token: "ABCD-EFGH-JKLM", dockID: "faf-1234", driver: "kubernetes", kube: k})
	errCh := make(chan error, 1)
	go func() {
		errCh <- sess.run(ctx)
	}()

	<-done
	cancel()
	<-errCh
}
