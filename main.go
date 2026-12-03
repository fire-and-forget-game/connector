// faf-connector runs a Fire & Forget fleet from the player's machine: it dials
// the backend and drives the fleet's Kubernetes cluster with the player's own
// credentials, so neither the backend nor anything in the cluster ever sees
// them. Every ship is a Deployment whose pods carry the faf-miner.
//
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
	return "ghcr.io/robinsmith-source/faf-miner:" + tag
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
	Reason            string   `json:"reason"`
	Message           string   `json:"message"`
	Fatal             bool     `json:"fatal"`
}

type config struct {
	server, token, dockID string
	// driver tells the backend what runs the fleet: k3d, eks or kubernetes.
	driver string
	kube   *kube
}

func main() {
	var (
		c     config
		local localOptions
	)
	flag.StringVar(&c.server, "server", os.Getenv("FAF_SERVER"), "backend tunnel URL, e.g. wss://fire-and-forget.app/tunnel")
	flag.StringVar(&c.token, "token", os.Getenv("FAF_TOKEN"), "pairing code shown in the game (default: $FAF_TOKEN, else asked for); other users can read it with ps")
	flag.StringVar(&local.kubeContext, "context", "", "attach to this existing kubectl context instead of creating a cluster")
	flag.StringVar(&local.ships, "ships", "", "with --context: deployments that become ships (namespace/name,...), instead of asking")
	flag.BoolVar(&local.eks, "eks", false, "create an EKS Auto Mode cluster with eksctl and your AWS credentials instead of k3d")
	flag.StringVar(&local.region, "region", os.Getenv("AWS_REGION"), "with --eks: AWS region (default: your AWS config)")
	flag.StringVar(&local.minerImage, "miner-image", defaultMinerImage(), "image of the faf-miner the ships run")
	flag.BoolVar(&local.keep, "keep", false, "keep the fleet's cluster (or your picked workloads' changes) when the connector stops")
	flag.BoolVar(&local.importImgs, "import", false, "k3d only: import a locally built miner image instead of pulling it")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		log.SetFlags(0)
		log.Println(version)
		return
	}
	if c.server == "" {
		flag.Usage()
		os.Exit(2)
	}
	if local.eks && local.kubeContext != "" {
		log.Fatal("--eks creates a cluster and --context uses an existing one; pick one")
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			log.Print("warning: other users on this machine can read --token with ps; leave it out to be asked for the code, or set FAF_TOKEN")
		}
	})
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runLocal(ctx, c, local); err != nil {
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
		var fatal *fatalError
		if errors.As(err, &fatal) {
			log.Printf("the backend ended this fleet: %v", fatal)
			return
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		log.Printf("disconnected (%v); reconnecting in %s", err, backoff)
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
	b, _ := json.Marshal(v)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	_ = s.conn.Write(ctx, websocket.MessageText, b)
}

func (s *session) run(parent context.Context) error {
	s.ctx, s.cancel = context.WithCancel(parent)
	defer s.cancel()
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
	log.Printf("connected to %s as %s", s.cfg.server, s.cfg.dockID)

	for {
		_, data, err := conn.Read(s.ctx)
		if err != nil {
			return err
		}
		var m inbound
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case "welcome":
			if m.StatusIntervalSec > 0 {
				s.every = time.Duration(m.StatusIntervalSec) * time.Second
			}
			log.Printf("welcome: %d ship(s) known to the backend", len(m.Ships))
			// The Kubernetes proxy is running and the connector can host ships.
			s.send(map[string]any{"type": "ready"})
		case "provision":
			s.inOrder(m.ShipID, func() { s.provision(m.ShipID, m.Name) })
		case "destroy":
			s.inOrder(m.ShipID, func() { s.destroy(m.ShipID, m.Name) })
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
	}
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
		s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	if t.attached {
		log.Printf("[%s] ship %s: miner sidecar injected", t, name)
	} else {
		log.Printf("[%s] ship %s: miner deployment created", t, name)
	}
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
	log.Printf("ship %s sunk", name)
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	err := s.cfg.kube.sinkShip(ctx, shipID, name)
	cancel()
	if err != nil {
		s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": false, "error": truncate(err.Error())})
		return
	}
	s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": true})
}

// watchShip reports whenever the ship starts or stops having a ready miner.
func (s *session) watchShip(shipID string, t shipTarget) {
	s.mu.Lock()
	if old := s.ships[shipID]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.ships[shipID] = &ship{id: shipID, target: t, cancel: cancel}
	s.mu.Unlock()

	go func() {
		var last *bool
		ticker := time.NewTicker(s.every)
		defer ticker.Stop()
		for {
			rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
			ready, detail := s.cfg.kube.shipReady(rctx, t)
			rcancel()
			if ctx.Err() != nil {
				return
			}
			if last == nil || *last != ready {
				s.send(map[string]any{"type": "status", "shipId": shipID, "ready": ready, "detail": detail})
				last = &ready
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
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
	}
}

func truncate(msg string) string {
	if len(msg) > 300 {
		return msg[:300]
	}
	return msg
}
