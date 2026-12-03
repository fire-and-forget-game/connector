// faf-connector runs a Fire & Forget fleet from the player's machine: it dials
// the backend and drives the fleet's Kubernetes cluster with the player's own
// credentials, so neither the backend nor anything in the cluster ever sees
// them. Every ship is a Deployment whose pods carry the faf-miner.
//
// In a terminal it asks for whatever the flags leave open (wizard.go) and then
// shows the fleet live (dashboard.go); without one, or with --plain, it logs:
//
//	faf-connector                                       ask for everything
//	faf-connector --server URL                          a new k3d cluster
//	faf-connector ... --eks [--region R]                a new EKS Auto Mode cluster (eksctl)
//	faf-connector ... --context NAME [--ships ns/name]  an existing cluster: picked
//	                                                    Deployments get a miner sidecar
//
// The connector asks for the pairing code, or reads it from FAF_TOKEN or a
// pipe, so it stays out of the process list and the shell history.
//
// Clusters made for the fleet are deleted after the game; on an existing
// cluster the picked Deployments are restored. Wire protocol:
// src/server/modules/tunnel/model.ts.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/coder/websocket"
)

// version is set by GoReleaser (.goreleaser.yaml). A release runs the miner
// image of its own version; dev and snapshot builds run the latest release.
var version = "dev"

// stdin is shared by every prompt, so input one buffers is not lost to the next.
var stdin = bufio.NewReader(os.Stdin)

func defaultMinerImage() string {
	tag := version
	if version == "dev" || strings.Contains(version, "-dev.") {
		tag = "latest"
	}
	return "ghcr.io/fire-and-forget-game/faf-miner:" + tag
}

type inbound struct {
	Type              string   `json:"type"`
	ShipID            string   `json:"shipId"`
	Name              string   `json:"name"`
	Ships             []string `json:"ships"`
	StatusIntervalSec int      `json:"statusIntervalSec"`
	ChallengeID       string   `json:"challengeId"`
	Seed              string   `json:"seed"`
	Difficulty        int      `json:"difficulty"`
	ReqID             string   `json:"reqId"`
	Label             string   `json:"label"`
	Length            int      `json:"length"`
	Hits              int      `json:"hits"`
	Window            string   `json:"window"`
	Reason            string   `json:"reason"`
	Message           string   `json:"message"`
	Fatal             bool     `json:"fatal"`
}

type config struct {
	server, token, dockID string
	// driver tells the backend what runs the fleet: k3d, eks or kubernetes.
	driver string
	kube   *kube
	// notify receives the events of events.go; nil without a dashboard.
	notify func(any)
}

// Exit codes: 0 done, 1 failed, 2 wrong usage, 130 quit during the setup.
const (
	exitFailed  = 1
	exitUsage   = 2
	exitAborted = 130
)

func main() { os.Exit(runMain()) }

// runMain is main with deferred calls that run: os.Exit skips them, so only
// main exits.
func runMain() int {
	var (
		c     config
		local localOptions
	)
	flag.StringVar(&c.server, "server", os.Getenv("FAF_SERVER"), "backend tunnel URL, e.g. wss://fire-and-forget.app/tunnel")
	flag.StringVar(&c.token, "token", os.Getenv("FAF_TOKEN"), "pairing code shown in the game (default: $FAF_TOKEN, else asked for); other users can read it with ps")
	flag.StringVar(&local.kubeContext, "context", "", "attach to this existing kubectl context instead of creating a cluster")
	flag.StringVar(&local.kubeconfig, "kubeconfig", "", "attach to an existing cluster with this kubeconfig (its current context, unless --context)")
	flag.StringVar(&local.ships, "ships", "", "on an existing cluster: deployments that become ships (namespace/name,...), instead of asking")
	flag.BoolVar(&local.eks, "eks", false, "create an EKS Auto Mode cluster with eksctl and your AWS credentials instead of k3d")
	flag.StringVar(&local.region, "region", os.Getenv("AWS_REGION"), "with --eks: AWS region (default: your AWS config)")
	flag.StringVar(&local.minerImage, "miner-image", defaultMinerImage(), "image of the faf-miner the ships run")
	flag.BoolVar(&local.keep, "keep", false, "keep the fleet's cluster (or your picked workloads' changes) when the connector stops")
	flag.BoolVar(&local.importImgs, "import", false, "k3d only: import a locally built miner image instead of pulling it")
	plain := flag.Bool("plain", false, "no interactive setup and dashboard, just log lines (the default without a terminal)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return 0
	}
	if local.eks && local.existing() {
		fmt.Fprintln(flag.CommandLine.Output(), "--eks creates a cluster and --context/--kubeconfig use an existing one; pick one")
		return exitUsage
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			log.Print("warning: other users on this machine can read --token with ps; leave it out to be asked for the code, or set FAF_TOKEN")
		}
	})
	setupToolEnv()
	interactive := !*plain && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	if interactive {
		if err := runWizard(&c, &local); err != nil {
			// Ctrl-C in a form aborts it; in a spinner (listing deployments,
			// ...) it interrupts the program. Both mean the player quit.
			if errors.Is(err, huh.ErrUserAborted) || errors.Is(err, tea.ErrInterrupted) {
				return exitAborted
			}
			log.Print(err)
			return exitFailed
		}
	} else {
		if c.server == "" {
			flag.Usage()
			return exitUsage
		}
		if c.token == "" {
			// Even without a terminal: mintty (Git Bash) passes stdin as a pipe.
			fmt.Fprint(os.Stderr, "Pairing code: ")
			var err error
			c.token, err = readToken(stdin)
			if !isTerminal(os.Stdin) {
				fmt.Fprintln(os.Stderr)
			}
			if err != nil {
				log.Print(err)
				return exitFailed
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		select {
		case <-sigs:
		case <-ctx.Done():
			return
		}
		// Cleaning up can take minutes (an EKS cluster). Handing the signals back
		// lets a second Ctrl-C quit right away.
		signal.Stop(sigs)
		log.Printf("stopping; press Ctrl-C again to quit without cleaning up")
		cancel()
	}()
	var err error
	if interactive {
		err = runDashboard(ctx, cancel, c, local)
	} else {
		err = runLocal(ctx, c, local)
	}
	if err != nil {
		log.Print(err)
		return exitFailed
	}
	return 0
}

// readToken reads the pairing code from the first line of in.
func readToken(in *bufio.Reader) (string, error) {
	line, err := in.ReadString('\n')
	if token := strings.TrimSpace(line); token != "" {
		return token, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return "", errors.New("no pairing code: enter the one the game shows, or set FAF_TOKEN")
}

// runAgent keeps the tunnel up until the backend ends the game (it then
// revokes the fleet's token) or the connector is stopped.
func runAgent(ctx context.Context, c config) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := newSession(c).run(ctx)
		if ctx.Err() != nil {
			break
		}
		if fatal, ok := errors.AsType[*fatalError](err); ok {
			log.Printf("the backend ended this fleet: %v", fatal)
			c.emit(connEvent{connEnded, fatal.Error()})
			return
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		log.Printf("disconnected (%v); reconnecting in %s", err, backoff)
		c.emit(connEvent{connRetrying, fmt.Sprintf("%v; retrying in %s", err, backoff)})
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

type fatalError struct{ msg string }

func (e *fatalError) Error() string { return e.msg }

// ---------------------------------------------------------------------------

type ship struct {
	id     string
	target shipTarget
	cancel context.CancelFunc
}

type session struct {
	cfg   config
	conn  *websocket.Conn
	wmu   sync.Mutex
	mu    sync.Mutex
	ships map[string]*ship
	// queues run each ship's provision and destroy one after another, in the
	// order they arrived, while different ships proceed in parallel.
	queues map[string]chan func()
	every  time.Duration
	ctx    context.Context
	cancel context.CancelFunc
}

func newSession(c config) *session {
	return &session{cfg: c, ships: map[string]*ship{}, queues: map[string]chan func(){}, every: 10 * time.Second}
}

func (s *session) send(v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("encoding a %v message: %v", v["type"], err)
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, b); err != nil && s.ctx.Err() == nil {
		// A failed write leaves the connection unusable; closing it makes run
		// return, and runAgent reconnects.
		log.Printf("sending to the backend: %v", err)
		_ = s.conn.CloseNow()
	}
}

func (s *session) run(parent context.Context) error {
	s.ctx, s.cancel = context.WithCancel(parent)
	defer s.cancel()
	s.cfg.emit(connEvent{connConnecting, s.cfg.server})
	dctx, dcancel := context.WithTimeout(s.ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dctx, s.cfg.server, nil)
	dcancel()
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", s.cfg.server, err)
	}
	conn.SetReadLimit(256 * 1024)
	s.conn = conn
	defer conn.CloseNow()
	// Stopping the connector closes the connection with a close handshake, so
	// the backend sees a goodbye rather than a dropped connection. That also
	// ends the read below, which must not watch the context itself: cancelling
	// a read drops the connection.
	stopClosing := context.AfterFunc(parent, func() {
		_ = conn.Close(websocket.StatusNormalClosure, "connector stopped")
	})
	defer stopClosing()

	host, _ := os.Hostname()
	s.send(map[string]any{
		"type": "hello", "token": s.cfg.token, "mode": "dock", "dockId": s.cfg.dockID, "driver": s.cfg.driver,
		"host": map[string]any{"hostname": host, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "version": version},
	})
	log.Printf("connected to %s as %s", s.cfg.server, s.cfg.dockID)
	s.cfg.emit(connEvent{connConnected, s.cfg.server})

	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			if parent.Err() != nil {
				return parent.Err()
			}
			return fmt.Errorf("reading from the backend: %w", err)
		}
		if err := s.handle(data); err != nil {
			return err
		}
	}
}

// handle acts on one message from the backend. Its error ends the session.
func (s *session) handle(data []byte) error {
	var m inbound
	if err := json.Unmarshal(data, &m); err != nil {
		log.Printf("ignoring a malformed message from the backend: %v", err)
		return nil
	}
	switch m.Type {
	case "welcome":
		if m.StatusIntervalSec > 0 {
			s.every = time.Duration(m.StatusIntervalSec) * time.Second
		}
		log.Printf("welcome: %d ship(s) known to the backend", len(m.Ships))
		// The Kubernetes proxy is running and the connector can host ships.
		s.send(map[string]any{"type": "ready"})
	case "mining":
		s.cfg.emit(miningEvent{miningWindow(m.Window)})
	case "provision":
		s.cfg.emit(shipEvent{id: m.ShipID, name: m.Name, phase: shipProvisioning, label: m.Label, length: m.Length, hits: m.Hits})
		s.inOrder(m.ShipID, func() { s.provision(m.ShipID, m.Name) })
	case "destroy":
		s.inOrder(m.ShipID, func() { s.destroy(m.ShipID, m.Name) })
	case "damage":
		s.cfg.emit(damageEvent{m.ShipID, m.Hits})
	case "challenge":
		go s.mine(m)
	case "probe":
		go s.probe(m)
	case "shutdown":
		log.Printf("backend asked to shut down: %s", m.Reason)
		return errors.New("shutdown: " + m.Reason)
	case "error":
		if m.Fatal {
			return &fatalError{m.Message}
		}
		log.Printf("backend error: %s", m.Message)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Ships

// inOrder queues work for one ship. Without it a destroy could overtake the
// provision before it, and the sunk ship would be created afterwards.
func (s *session) inOrder(shipID string, work func()) {
	s.mu.Lock()
	q := s.queues[shipID]
	if q == nil {
		q = make(chan func(), 16)
		s.queues[shipID] = q
		go func() {
			for {
				select {
				case <-s.ctx.Done():
					return
				case w := <-q:
					w()
				}
			}
		}()
	}
	s.mu.Unlock()
	select {
	case q <- work:
	case <-s.ctx.Done():
	}
}

func (s *session) provision(shipID, name string) {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	t, err := s.cfg.kube.createShip(ctx, shipID, name)
	cancel()
	if err != nil {
		s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipFailed, detail: err.Error()})
		s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	if t.attached {
		log.Printf("[%s] ship %s: miner sidecar injected", t, name)
	} else {
		log.Printf("[%s] ship %s: miner deployment created", t, name)
	}
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipBooting, target: t.String()})
	s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": true, "detail": t.String()})
	s.watchShip(shipID, name, t)
}

func (s *session) destroy(shipID, name string) {
	s.mu.Lock()
	sh := s.ships[shipID]
	delete(s.ships, shipID)
	s.mu.Unlock()
	if sh != nil {
		sh.cancel()
	}
	log.Printf("ship %s sunk", name)
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipSinking})
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	err := s.cfg.kube.sinkShip(ctx, shipID, name)
	cancel()
	if err != nil {
		s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipFailed, detail: "sinking: " + err.Error()})
		s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipSunk})
	s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": true})
}

// watchShip reports whenever the ship starts or stops having a ready miner to
// the backend, and every change of what its pods do to the dashboard and log.
func (s *session) watchShip(shipID, name string, t shipTarget) {
	s.mu.Lock()
	if old := s.ships[shipID]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.ships[shipID] = &ship{id: shipID, target: t, cancel: cancel}
	s.mu.Unlock()

	go func() {
		var last *shipHealth
		wasReady := false
		ticker := time.NewTicker(s.every)
		defer ticker.Stop()
		for {
			rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
			h := s.cfg.kube.shipHealth(rctx, t)
			rcancel()
			if ctx.Err() != nil {
				return
			}
			if last == nil || *last != h {
				// The full detail goes to the log: the dashboard's row may only
				// have room for the start of it.
				log.Printf("ship %s: %s", name, h.detail)
				s.cfg.emit(shipEvent{id: shipID, phase: watchedPhase(h, wasReady), target: t.String(), detail: h.detail})
				// The backend only needs the ready changes.
				if last == nil || last.ready != h.ready {
					s.send(map[string]any{"type": "status", "shipId": shipID, "ready": h.ready, "detail": h.detail})
				}
				last = &h
				wasReady = wasReady || h.ready
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// watchedPhase is the phase a ship's health puts it in; wasReady says whether
// it had a ready miner before.
func watchedPhase(h shipHealth, wasReady bool) shipPhase {
	switch {
	case h.ready:
		return shipReady
	case h.stuck:
		return shipStuck
	case wasReady:
		return shipWaiting
	}
	return shipBooting
}

func (s *session) shipTarget(shipID string) (shipTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sh := s.ships[shipID]; sh != nil {
		return sh.target, true
	}
	return shipTarget{}, false
}

func (s *session) probe(m inbound) {
	t, ok := s.shipTarget(m.ShipID)
	if !ok {
		s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": false, "output": "unknown ship"})
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	out, healthy := s.cfg.kube.describe(ctx, t)
	s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": healthy, "output": out})
}

// mine hands a challenge to the ship's miner sidecar and relays its answer.
func (s *session) mine(m inbound) {
	t, ok := s.shipTarget(m.ShipID)
	if !ok {
		return
	}
	// The backend drops unanswered challenges after a minute.
	ctx, cancel := context.WithTimeout(s.ctx, 65*time.Second)
	defer cancel()
	nonce, err := s.cfg.kube.solve(ctx, t, m.Seed, m.Difficulty)
	if err != nil {
		log.Printf("[%s] miner: %v", t, err)
		return
	}
	if nonce != "" {
		s.send(map[string]any{"type": "solution", "shipId": m.ShipID, "challengeId": m.ChallengeID, "nonce": nonce})
		s.cfg.emit(minedEvent{m.ShipID})
	}
}

// truncate shortens msg to at most 300 bytes without splitting a character.
func truncate(msg string) string {
	if len(msg) <= 300 {
		return msg
	}
	return strings.ToValidUTF8(msg[:300], "")
}
