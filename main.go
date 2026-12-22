// faf-connector runs a Fire and Forget fleet from the player's machine: it dials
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
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/huh/v2"
	"charm.land/log/v2"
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

func versionInfo() string {
	return fmt.Sprintf("faf-connector %s\nminer         %s\nplatform      %s/%s (%s)",
		version, defaultMinerImage(), runtime.GOOS, runtime.GOARCH, runtime.Version())
}

func main() {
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
	var showVersion bool
	flag.BoolVar(&showVersion, "version", false, "print the version, the miner image it runs and the platform, then exit")
	flag.BoolVar(&showVersion, "v", false, "short for --version")
	flag.Parse()
	if showVersion {
		fmt.Println(versionInfo())
		return
	}
	if local.eks && local.existing() {
		log.Fatal("--eks creates a cluster and --context/--kubeconfig use an existing one; pick one")
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			log.Warn("other users on this machine can read --token with ps; leave it out to be asked for the code, or set FAF_TOKEN")
		}
	})
	setupToolEnv()
	interactive := !*plain && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	if interactive {
		if err := runWizard(&c, &local); err != nil {
			if errors.Is(err, huh.ErrUserAborted) {
				os.Exit(130)
			}
			log.Fatal(err)
		}
	} else {
		if c.server == "" {
			flag.Usage()
			os.Exit(2)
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
				log.Fatal(err)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		// Cleaning up can take minutes (an EKS cluster). Handing the signals back
		// lets a second Ctrl-C quit right away.
		signal.Stop(sigs)
		log.Infof("stopping; press Ctrl-C again to quit without cleaning up")
		cancel()
	}()
	var err error
	if interactive {
		err = runDashboard(ctx, cancel, c, local)
	} else {
		err = runLocal(ctx, c, local)
	}
	if err != nil {
		log.Fatal(err)
	}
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

// runAgent keeps the tunnel up across games until the backend terminates the
// session (e.g. shutdown or expired code) or the connector is stopped.
func runAgent(ctx context.Context, c config) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := newSession(c).run(ctx)
		if ctx.Err() != nil {
			break
		}
		if fatal, ok := errors.AsType[*fatalError](err); ok {
			log.Errorf("the backend ended this connector session: %v", fatal)
			c.emit(connEvent{connEnded, fatal.Error()})
			return
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		log.Warnf("disconnected (%v); reconnecting in %s", err, backoff)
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
	// fleetCtx scopes one game's ships, watchers and mining goroutines so a
	// release wipes them cleanly without closing the tunnel.
	fleetCtx    context.Context
	fleetCancel context.CancelFunc
	fleetWG     sync.WaitGroup
	welcomed    bool
}

func newSession(c config) *session {
	return &session{cfg: c, ships: map[string]*ship{}, queues: map[string]chan func(){}, every: 10 * time.Second}
}

func (s *session) send(v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Errorf("encoding a %v message: %v", v["type"], err)
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, b); err != nil && s.ctx.Err() == nil {
		// A failed write leaves the connection unusable; closing it makes run
		// return, and runAgent reconnects.
		log.Errorf("sending to the backend: %v", err)
		_ = s.conn.CloseNow()
	}
}

func (s *session) run(parent context.Context) error {
	s.ctx, s.cancel = context.WithCancel(parent)
	s.fleetCtx, s.fleetCancel = context.WithCancel(s.ctx)
	defer func() {
		s.cancel()
		s.stopFleet()
	}()
	s.cfg.emit(connEvent{connConnecting, s.cfg.server})
	dctx, dcancel := context.WithTimeout(s.ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dctx, s.cfg.server, nil)
	dcancel()
	if err != nil {
		return err
	}
	conn.SetReadLimit(256 * 1024)
	s.conn = conn
	defer conn.CloseNow()

	host, _ := os.Hostname()
	s.send(map[string]any{
		"type": "hello", "token": s.cfg.token, "mode": "dock", "dockId": s.cfg.dockID, "driver": s.cfg.driver,
		"host": map[string]any{"hostname": host, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "version": version},
	})
	log.Infof("connected to %s as %s", s.cfg.server, s.cfg.dockID)
	s.cfg.emit(connEvent{connConnected, s.cfg.server})

	for {
		_, data, err := conn.Read(s.ctx)
		if err != nil {
			return err
		}
		var m inbound
		if err := json.Unmarshal(data, &m); err != nil {
			log.Warnf("ignoring a malformed message from the backend: %v", err)
			continue
		}
		switch m.Type {
		case "welcome":
			if m.StatusIntervalSec > 0 {
				s.every = time.Duration(m.StatusIntervalSec) * time.Second
			}
			log.Infof("welcome: %d ship(s) known to the backend", len(m.Ships))
			if !s.welcomed && len(m.Ships) == 0 {
				s.wipeFleet("")
			}
			s.welcomed = true
			if s.ctx.Err() == nil {
				// The Kubernetes proxy is running and the connector can host ships.
				s.send(map[string]any{"type": "ready"})
			}
		case "provision":
			s.cfg.emit(shipEvent{id: m.ShipID, name: m.Name, phase: shipProvisioning, label: m.Label, length: m.Length, hits: m.Hits})
			s.inOrder(m.ShipID, func() { s.provision(m.ShipID, m.Name) })
		case "destroy":
			s.inOrder(m.ShipID, func() { s.destroy(m.ShipID, m.Name) })
		case "damage":
			s.cfg.emit(damageEvent{m.ShipID, m.Hits})
		case "challenge":
			fctx := s.fleetCtx
			s.fleetWG.Go(func() { s.mine(fctx, m) })
		case "probe":
			fctx := s.fleetCtx
			s.fleetWG.Go(func() { s.probe(fctx, m) })
		case "release":
			s.wipeFleet(m.Reason)
			if s.ctx.Err() == nil {
				s.send(map[string]any{"type": "ready"})
			}
		case "shutdown":
			log.Infof("backend asked to shut down: %s", m.Reason)
			return errors.New("shutdown: " + m.Reason)
		case "error":
			if m.Fatal {
				return &fatalError{m.Message}
			}
			log.Errorf("backend error: %s", m.Message)
		}
	}
}

// stopFleet cancels every goroutine working on the current game's ships and
// waits for them to exit before clearing local ship state.
func (s *session) stopFleet() {
	s.fleetCancel()
	s.fleetWG.Wait()
	s.mu.Lock()
	clear(s.ships)
	clear(s.queues)
	s.mu.Unlock()
}

// wipeFleet tears down the current game's ships/workloads while keeping the
// cluster and tunnel alive for another round.
func (s *session) wipeFleet(reason string) {
	if reason != "" {
		log.Infof("wiping fleet (%s)", reason)
	}
	s.stopFleet()
	if s.ctx.Err() != nil {
		return
	}
	if s.cfg.kube != nil {
		s.cfg.emit(phaseEvent{"Cleaning up fleet"})
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		err := s.cfg.kube.removeFleet(ctx)
		cancel()
		s.cfg.emit(phaseEvent{""})
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Errorf("cleaning up fleet: %v", err)
		} else if reason != "" {
			log.Infof("fleet wiped; ready for the next game")
		}
	}
	s.fleetCtx, s.fleetCancel = context.WithCancel(s.ctx)
	s.cfg.emit(fleetClearedEvent{})
}

// ---------------------------------------------------------------------------
// Ships

// inOrder queues work for one ship. Without it a destroy could overtake the
// provision before it, and the sunk ship would be created afterwards.
func (s *session) inOrder(shipID string, work func()) {
	s.mu.Lock()
	fctx := s.fleetCtx
	q := s.queues[shipID]
	if q == nil {
		q = make(chan func(), 16)
		s.queues[shipID] = q
		s.fleetWG.Go(func() {
			for {
				select {
				case <-fctx.Done():
					return
				case w := <-q:
					if fctx.Err() != nil {
						return
					}
					w()
				}
			}
		})
	}
	s.mu.Unlock()
	select {
	case q <- work:
	case <-fctx.Done():
	}
}

func (s *session) provision(shipID, name string) {
	ctx, cancel := context.WithTimeout(s.fleetCtx, time.Minute)
	t, err := s.cfg.kube.createShip(ctx, shipID, name)
	cancel()
	if s.fleetCtx.Err() != nil {
		return
	}
	if err != nil {
		s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipFailed, detail: err.Error()})
		s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	if t.attached {
		log.Infof("[%s] ship %s: miner sidecar injected", t, name)
	} else {
		log.Infof("[%s] ship %s: miner deployment created", t, name)
	}
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipBooting, target: t.String()})
	s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": true, "detail": t.String()})
	s.watchShip(shipID, t)
}

func (s *session) destroy(shipID, name string) {
	s.mu.Lock()
	sh := s.ships[shipID]
	delete(s.ships, shipID)
	s.mu.Unlock()
	if sh != nil {
		sh.cancel()
	}
	log.Infof("ship %s sunk", name)
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipSinking})
	ctx, cancel := context.WithTimeout(s.fleetCtx, time.Minute)
	err := s.cfg.kube.sinkShip(ctx, shipID, name)
	cancel()
	if s.fleetCtx.Err() != nil {
		return
	}
	if err != nil {
		s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipFailed, detail: "sinking: " + err.Error()})
		s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	s.cfg.emit(shipEvent{id: shipID, name: name, phase: shipSunk})
	s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": true})
}

// watchShip reports whenever the ship starts or stops having a ready miner.
func (s *session) watchShip(shipID string, t shipTarget) {
	s.mu.Lock()
	if old := s.ships[shipID]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(s.fleetCtx)
	s.ships[shipID] = &ship{id: shipID, target: t, cancel: cancel}
	s.mu.Unlock()

	s.fleetWG.Go(func() {
		var last *bool
		lastDetail := ""
		ticker := time.NewTicker(s.every)
		defer ticker.Stop()
		for {
			rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
			ready, detail := s.cfg.kube.shipReady(rctx, t)
			rcancel()
			if ctx.Err() != nil {
				return
			}
			if changed := last == nil || *last != ready; changed || detail != lastDetail {
				phase := shipMining
				switch {
				case !ready && (last == nil || !*last):
					phase = shipBooting
				case !ready:
					phase = shipWaiting
				}
				// The dashboard also learns why a ship is stuck (a failing image
				// pull, ...); the backend only needs the ready changes.
				s.cfg.emit(shipEvent{id: shipID, phase: phase, target: t.String(), detail: detail})
				if changed {
					s.send(map[string]any{"type": "status", "shipId": shipID, "ready": ready, "detail": detail})
				}
				last, lastDetail = &ready, detail
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (s *session) shipTarget(shipID string) (shipTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sh := s.ships[shipID]; sh != nil {
		return sh.target, true
	}
	return shipTarget{}, false
}

func (s *session) probe(fctx context.Context, m inbound) {
	t, ok := s.shipTarget(m.ShipID)
	if !ok {
		s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": false, "output": "unknown ship"})
		return
	}
	ctx, cancel := context.WithTimeout(fctx, 15*time.Second)
	defer cancel()
	out, healthy := s.cfg.kube.describe(ctx, t)
	if fctx.Err() != nil {
		return
	}
	s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": healthy, "output": out})
}

// mine hands a challenge to the ship's miner sidecar and relays its answer.
func (s *session) mine(fctx context.Context, m inbound) {
	t, ok := s.shipTarget(m.ShipID)
	if !ok {
		return
	}
	// The backend drops unanswered challenges after a minute.
	ctx, cancel := context.WithTimeout(fctx, 65*time.Second)
	defer cancel()
	nonce, err := s.cfg.kube.solve(ctx, t, m.Seed, m.Difficulty)
	if fctx.Err() != nil {
		return
	}
	if err != nil {
		log.Infof("[%s] miner: %v", t, err)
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
