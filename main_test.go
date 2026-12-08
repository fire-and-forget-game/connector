package main

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// Stopping the connector says goodbye with a close handshake instead of
// dropping the connection.
func TestSessionClosesCleanly(t *testing.T) {
	closed := make(chan websocket.StatusCode, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		if _, hello, err := conn.Read(r.Context()); err != nil || !strings.Contains(string(hello), `"type":"hello"`) {
			t.Errorf("hello = %s, %v", hello, err)
		}
		_, _, err = conn.Read(r.Context())
		closed <- websocket.CloseStatus(err)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- newSession(config{server: "ws" + strings.TrimPrefix(srv.URL, "http"), token: "tok"}).run(ctx)
	}()
	time.Sleep(100 * time.Millisecond) // let it connect and say hello
	cancel()

	select {
	case status := <-closed:
		if status != websocket.StatusNormalClosure {
			t.Errorf("the backend saw close status %v, want a normal closure", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run = %v, want context.Canceled", err)
	}
}
