package main

// The game socket (/ws) of the terminal client: authenticate, then receive the
// whole game after every change. It reconnects like the browser does.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type serverMessage struct {
	Type    string    `json:"type"`
	Game    *gameView `json:"game"`
	Message string    `json:"message"`
}

// What the socket tells the game screen.
type (
	gameStateMsg struct{ game *gameView }
	gameErrMsg   struct{ text string }
	socketMsg    struct{ online bool }
)

type gameSocket struct {
	url  string
	auth map[string]any
	// deliver hands messages to the game screen (tea.Program.Send).
	deliver func(any)

	mu   sync.Mutex
	conn *websocket.Conn
}

func newGameSocket(base string, s seated, deliver func(any)) *gameSocket {
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/ws"
	return &gameSocket{
		url:     wsURL,
		auth:    map[string]any{"type": "auth", "gameId": s.GameID, "playerId": s.PlayerID, "secret": s.Secret},
		deliver: deliver,
	}
}

// run keeps the socket connected until ctx ends.
func (g *gameSocket) run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := g.session(ctx); err != nil && ctx.Err() == nil {
			g.deliver(socketMsg{online: false})
		}
		select {
		case <-ctx.Done():
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

func (g *gameSocket) session(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dctx, g.url, nil)
	cancel()
	if err != nil {
		return err
	}
	conn.SetReadLimit(8 << 20)
	defer conn.CloseNow()
	g.mu.Lock()
	g.conn = conn
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.conn = nil
		g.mu.Unlock()
	}()
	if err := g.send(g.auth); err != nil {
		return err
	}
	g.deliver(socketMsg{online: true})
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var m serverMessage
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch {
		case m.Type == "state" && m.Game != nil:
			g.deliver(gameStateMsg{m.Game})
		case m.Type == "error" || m.Type == "validation":
			g.deliver(gameErrMsg{m.Message})
		}
	}
}

// send writes one message; it fails while the socket reconnects.
func (g *gameSocket) send(msg map[string]any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == nil {
		return errors.New("not connected to the game, retrying")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return g.conn.Write(ctx, websocket.MessageText, b)
}
