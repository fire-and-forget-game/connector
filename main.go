// faf-connector: dials the Fire & Forget backend and manages the Kubernetes
// clusters that act as battleships.
//
//	--mode dock  runs on your own machine: creates one k3d cluster per ship the
//	             backend assigns and deletes it when the ship is sunk.
//	--mode self  runs on a ship's own VM (started by cloud-init): reports the
//	             local k3s as ready and answers diagnostics.
//
// Both modes mine tokens by solving the backend's proof-of-work challenges.
// Wire protocol: server/src/tunnel/protocol.ts.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/bits"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const version = "0.1.0"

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
	mode, server, token, dockID string
	maxParallel                 int
}

func main() {
	var c config
	flag.StringVar(&c.mode, "mode", "dock", "dock (homelab) or self (runs on the ship's own server)")
	flag.StringVar(&c.server, "server", os.Getenv("FAF_SERVER"), "backend tunnel URL, e.g. ws://host:8080/tunnel")
	flag.StringVar(&c.token, "token", os.Getenv("FAF_TOKEN"), "connector token")
	flag.StringVar(&c.dockID, "dock-id", "", "stable id for this dock (default: hostname)")
	flag.IntVar(&c.maxParallel, "parallel", 2, "clusters created at once in dock mode")
	flag.Parse()
	if m := os.Getenv("FAF_MODE"); m != "" && !flagSet("mode") {
		c.mode = m
	}
	if c.server == "" || c.token == "" || (c.mode != "dock" && c.mode != "self") {
		flag.Usage()
		os.Exit(2)
	}
	if c.dockID == "" {
		c.dockID, _ = os.Hostname()
	}
	setupToolEnv()
	if c.mode == "dock" {
		for _, t := range []string{"k3d", "kubectl"} {
			if _, err := exec.LookPath(t); err != nil {
				log.Fatalf("%s not found in PATH (dock mode needs k3d and kubectl)", t)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := newSession(c).run(ctx)
		if ctx.Err() != nil {
			break
		}
		var fatal *fatalError
		if errors.As(err, &fatal) {
			log.Fatalf("rejected by backend: %v", fatal)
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
	log.Println("stopped. Clusters keep running; the backend removes them when ships sink.")
}

func flagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

type fatalError struct{ msg string }

func (e *fatalError) Error() string { return e.msg }

// setupToolEnv makes k3d/kubectl usable for a normal user: finds ~/.local/bin
// installs and, for rootless podman, the docker-compatible socket.
func setupToolEnv() {
	if home, err := os.UserHomeDir(); err == nil {
		os.Setenv("PATH", filepath.Join(home, ".local/bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if os.Getenv("DOCKER_HOST") == "" {
		sock := fmt.Sprintf("/run/user/%d/podman/podman.sock", os.Getuid())
		if _, err := os.Stat(sock); err == nil {
			os.Setenv("DOCKER_HOST", "unix://"+sock)
		}
	}
	if h := os.Getenv("DOCKER_HOST"); os.Getenv("DOCKER_SOCK") == "" && strings.HasPrefix(h, "unix://") {
		os.Setenv("DOCKER_SOCK", strings.TrimPrefix(h, "unix://"))
	}
	if os.Getenv("KUBECONFIG") == "" {
		if _, err := os.Stat("/etc/rancher/k3s/k3s.yaml"); err == nil {
			os.Setenv("KUBECONFIG", "/etc/rancher/k3s/k3s.yaml")
		}
	}
}

// ---------------------------------------------------------------------------

type ship struct {
	id, cluster string
	cancel      context.CancelFunc
}

type session struct {
	cfg    config
	conn   *websocket.Conn
	wmu    sync.Mutex
	mu     sync.Mutex
	ships  map[string]*ship
	sem    chan struct{}
	every  time.Duration
	ctx    context.Context
	cancel context.CancelFunc
}

func newSession(c config) *session {
	return &session{cfg: c, ships: map[string]*ship{}, sem: make(chan struct{}, c.maxParallel), every: 10 * time.Second}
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
	hello := map[string]any{
		"type": "hello", "token": s.cfg.token, "mode": s.cfg.mode, "dockId": s.cfg.dockID, "driver": "k3d",
		"host": map[string]any{"hostname": host, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "version": version},
	}
	if s.cfg.mode == "self" {
		hello["driver"] = "k3s"
	}
	s.send(hello)
	log.Printf("connected to %s as %s (%s)", s.cfg.server, s.cfg.mode, s.cfg.dockID)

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
			if s.cfg.mode == "self" && len(m.Ships) > 0 {
				s.startShip(m.Ships[0], "")
			}
			log.Printf("welcome: %d ship(s) known to the backend", len(m.Ships))
		case "provision":
			go s.provision(m.ShipID, m.Name)
		case "destroy":
			go s.destroy(m.ShipID, m.Name)
		case "challenge":
			go func() {
				nonce := solve(m.Seed, m.Difficulty)
				s.send(map[string]any{"type": "solution", "shipId": m.ShipID, "challengeId": m.ChallengeID, "nonce": nonce})
			}()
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

func clusterContext(name string) string { return "k3d-" + name }

func (s *session) provision(shipID, name string) {
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	s.mu.Lock()
	_, known := s.ships[shipID]
	s.mu.Unlock()
	if !known {
		log.Printf("[%s] creating k3d cluster (real k3s node, takes ~15s)", name)
		out, err := run(s.ctx, 4*time.Minute, "k3d", "cluster", "create", name, "--no-lb", "--wait", "--timeout", "200s",
			"--k3s-arg", "--disable=traefik@server:0",
			// Lets the kubelet start inside rootless containers; harmless otherwise.
			"--k3s-arg", "--kubelet-arg=feature-gates=KubeletInUserNamespace=true@server:0")
		if err != nil && !strings.Contains(out, "already exists") {
			_, _ = run(s.ctx, time.Minute, "k3d", "cluster", "delete", name)
			s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": false, "error": lastLine(out, err)})
			return
		}
	}
	s.send(map[string]any{"type": "provisioned", "shipId": shipID, "ok": true, "detail": name})
	s.startShip(shipID, name)
}

func (s *session) destroy(shipID, name string) {
	s.mu.Lock()
	sh := s.ships[shipID]
	delete(s.ships, shipID)
	s.mu.Unlock()
	if sh != nil {
		sh.cancel()
	}
	if name != "" {
		log.Printf("[%s] ship sunk, deleting cluster", name)
		// k3d exits 0 when the cluster is already gone.
		if out, err := run(s.ctx, 3*time.Minute, "k3d", "cluster", "delete", name); err != nil {
			s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": false, "error": lastLine(out, err)})
			return
		}
	}
	s.send(map[string]any{"type": "destroyed", "shipId": shipID, "ok": true})
}

// startShip begins reporting readiness for a ship's cluster.
func (s *session) startShip(shipID, cluster string) {
	s.mu.Lock()
	if old := s.ships[shipID]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	sh := &ship{id: shipID, cluster: cluster, cancel: cancel}
	s.ships[shipID] = sh
	s.mu.Unlock()

	go func() {
		var last *bool
		ticker := time.NewTicker(s.every)
		defer ticker.Stop()
		for {
			ready, detail := s.ready(ctx, cluster)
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

func (s *session) kubectl(cluster string, args ...string) []string {
	if cluster == "" {
		return args
	}
	return append([]string{"--context", clusterContext(cluster)}, args...)
}

func (s *session) ready(ctx context.Context, cluster string) (bool, string) {
	args := s.kubectl(cluster, "get", "nodes", "--request-timeout=4s", "-o",
		`jsonpath={range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
	out, err := run(ctx, 10*time.Second, "kubectl", args...)
	if err != nil {
		return false, lastLine(out, err)
	}
	nodes := strings.Fields(out)
	for _, n := range nodes {
		if !strings.HasSuffix(n, "=True") {
			return false, "node not ready"
		}
	}
	return len(nodes) > 0, fmt.Sprintf("%d node(s) Ready", len(nodes))
}

func (s *session) probe(m inbound) {
	s.mu.Lock()
	sh := s.ships[m.ShipID]
	s.mu.Unlock()
	if sh == nil {
		s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": false, "output": "unknown ship"})
		return
	}
	var out strings.Builder
	ok := true
	for _, cmd := range [][]string{{"get", "nodes", "-o", "wide"}, {"get", "pods", "-A"}} {
		args := s.kubectl(sh.cluster, cmd...)
		res, err := run(s.ctx, 15*time.Second, "kubectl", args...)
		fmt.Fprintf(&out, "$ kubectl %s\n%s\n", strings.Join(args, " "), strings.TrimRight(res, "\n"))
		if err != nil {
			ok = false
		}
	}
	s.send(map[string]any{"type": "probeResult", "reqId": m.ReqID, "ok": ok, "output": out.String()})
}

// ---------------------------------------------------------------------------

func run(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	l := lines[len(lines)-1]
	if strings.TrimSpace(l) == "" && err != nil {
		l = err.Error()
	}
	if len(l) > 300 {
		l = l[:300]
	}
	return l
}

// solve finds a nonce so sha256("seed:nonce") has `difficulty` leading zero bits.
func solve(seed string, difficulty int) string {
	prefix := []byte(seed + ":")
	for n := uint64(0); ; n++ {
		sum := sha256.Sum256(strconv.AppendUint(append([]byte(nil), prefix...), n, 10))
		zeros := 0
		for _, b := range sum {
			if b == 0 {
				zeros += 8
				continue
			}
			zeros += bits.LeadingZeros8(b)
			break
		}
		if zeros >= difficulty {
			return strconv.FormatUint(n, 10)
		}
	}
}
