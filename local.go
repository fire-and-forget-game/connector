package main

// Running a fleet. The connector drives the fleet's cluster with the player's
// own credentials through `kubectl proxy`, so nothing but the ships runs in the
// cluster. The cluster is either
//
//   - one the connector creates for the fleet, k3d (default) or EKS (--eks, see
//     eks.go): the ships are new pods that are just the miner, and the cluster
//     is deleted after the game, or
//   - an existing cluster (--context): the ships are Deployments the player
//     picks, which get the miner as a sidecar (see pick.go) and are restored
//     after the game. The cluster itself is left alone.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
)

type localOptions struct {
	minerImage string
	keep       bool
	importImgs bool
	// eks creates an EKS cluster in region instead of a k3d one.
	eks    bool
	region string
	// kubeconfig and kubeContext attach to an existing cluster instead of
	// creating one; either may be empty for kubectl's default.
	kubeconfig, kubeContext string
	// ships picks the workloads up front ("ns/name,..."), skipping the prompt.
	ships string
}

// existing is true when the fleet runs in a cluster the player already has.
func (o localOptions) existing() bool { return o.kubeContext != "" || o.kubeconfig != "" }

// existingTarget are the kubectl flags that select the existing cluster.
func (o localOptions) existingTarget() []string {
	var target []string
	if o.kubeconfig != "" {
		target = append(target, "--kubeconfig", o.kubeconfig)
	}
	if o.kubeContext != "" {
		target = append(target, "--context", o.kubeContext)
	}
	return target
}

// clusterLabel names the existing cluster in messages.
func (o localOptions) clusterLabel() string {
	if o.kubeContext != "" {
		return o.kubeContext
	}
	if o.kubeconfig != "" {
		return o.kubeconfig
	}
	return "your current kubectl context"
}

// fleetName is the fleet's cluster and dock name. The same token always maps
// to the same fleet, so a restart resumes it.
func fleetName(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "faf-" + hex.EncodeToString(sum[:4])
}

func runLocal(ctx context.Context, c config, o localOptions) error {
	tools := []string{"kubectl"}
	if !o.existing() && !o.eks {
		tools = append(tools, "k3d")
	}
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s not found in PATH (the connector needs kubectl, plus Docker or Podman and k3d unless you pass --eks or --context)", t)
		}
	}
	fleet := fleetName(c.token)
	c.dockID = fleet

	if o.importImgs && (o.eks || o.existing()) {
		return fmt.Errorf("--import only works for k3d clusters; push %s somewhere the cluster can pull from", o.minerImage)
	}
	// target selects the cluster for kubectl.
	var target []string
	switch {
	case o.existing():
		target = o.existingTarget()
		c.driver = "kubernetes"
	case o.eks:
		c.driver = "eks"
		if !o.keep {
			// Also after an interrupted creation: the cluster may exist already.
			defer func() {
				c.emit(phaseEvent{"Deleting EKS cluster " + fleet + " (takes a few minutes)"})
				deleteEKS(fleet, o.region)
			}()
		}
		c.emit(phaseEvent{"Creating EKS cluster " + fleet + " (takes ~15 minutes)"})
		kubeconfig, err := createEKS(ctx, fleet, o.region)
		if err != nil {
			return err
		}
		target = []string{"--kubeconfig", kubeconfig}
	default:
		c.driver = "k3d"
		target = []string{"--context", "k3d-" + fleet}
		if err := containerRuntimeProblem(); err != nil {
			return err
		}
		c.emit(phaseEvent{"Creating k3d cluster " + fleet + " (takes ~30s)"})
		if err := createK3d(ctx, fleet); err != nil {
			return err
		}
		if !o.keep {
			defer func() {
				c.emit(phaseEvent{"Deleting k3d cluster " + fleet})
				deleteK3d(fleet)
			}()
		}
		if o.importImgs {
			log.Printf("importing the local image %s", o.minerImage)
			if out, err := run(ctx, 5*time.Minute, "k3d", "image", "import", "-c", fleet, o.minerImage); err != nil {
				return fmt.Errorf("importing the miner image: %s", toolError(out, err))
			}
		}
	}

	c.emit(phaseEvent{"Starting kubectl proxy"})
	api, stopProxy, err := startProxy(target)
	if err != nil {
		return err
	}
	defer stopProxy()
	k := &kube{api: api, http: &http.Client{Timeout: 90 * time.Second}, minerImage: o.minerImage,
		pullPolicy: pullPolicy(o.minerImage, o.importImgs), fleet: fleet}
	c.kube = k

	if o.existing() {
		if o.ships == "" {
			return errors.New("pass --ships namespace/name,... to pick the ships (or run the connector in a terminal to pick them there)")
		}
		picks, err := resolveShips(ctx, target, fleet, o.ships)
		if err != nil {
			return err
		}
		names := make([]string, len(picks))
		for i, w := range picks {
			names[i] = w.String()
		}
		k.chosen = picks
		load, cancel := context.WithTimeout(ctx, time.Minute)
		k.loadAssignments(load)
		cancel()
		log.Printf("fleet %s on cluster %s, ships: %s", fleet, o.clusterLabel(), strings.Join(names, ", "))
	} else {
		setup, cancel := context.WithTimeout(ctx, time.Minute)
		err := k.ensureNamespace(setup)
		cancel()
		if err != nil {
			return fmt.Errorf("creating the %s namespace: %w", shipNamespace, err)
		}
		log.Printf("fleet %s on its own %s cluster", fleet, c.driver)
	}

	log.Printf("docking with %s. Ctrl-C removes the fleet.", c.server)
	c.emit(phaseEvent{""})
	runAgent(ctx, c)
	if o.keep {
		return nil
	}
	if o.existing() {
		log.Printf("restoring your workloads")
		c.emit(phaseEvent{"Restoring your workloads"})
		// A Ctrl-C in the terminal reached kubectl proxy as well, so restore
		// through a fresh one.
		stopProxy()
		restoreAPI, stopRestoreProxy, err := startProxy(target)
		if err != nil {
			return fmt.Errorf("restoring the fleet: %w", err)
		}
		defer stopRestoreProxy()
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := k.withAPI(restoreAPI).removeFleet(cleanup); err != nil {
			return fmt.Errorf("restoring the fleet (check annotations %s on your deployments): %w", annReplicas, err)
		}
		log.Printf("all workloads restored")
	}
	return nil
}

// toolOutput receives what long-running tools print (eksctl, kubectl proxy's
// errors): the terminal, or the dashboard's log while it owns the terminal.
var toolOutput io.Writer = os.Stderr

// startProxy runs `kubectl proxy` on a free local port: it authenticates every
// request with the cluster's credentials, whatever kind they are (client
// certificates for k3d, `aws eks get-token` for EKS, ...). The returned stop
// may be called more than once.
func startProxy(target []string) (string, func(), error) {
	pctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, "kubectl", slices.Concat(target, []string{"proxy", "--port=0", "--address=127.0.0.1"})...)
	// Through an io.Pipe (unlike StdoutPipe) Wait lets the reader below finish
	// instead of closing the pipe under it.
	out, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, toolOutput
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		_ = w.Close() // ends the reader below
		close(exited)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		<-exited
	})

	addr := make(chan string, 1)
	go func() {
		// "Starting to serve on 127.0.0.1:43215"
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			if _, a, ok := strings.Cut(scanner.Text(), "serve on "); ok {
				addr <- strings.TrimSpace(a)
				break
			}
		}
		if err := scanner.Err(); err != nil {
			log.Printf("reading the output of kubectl proxy: %v", err)
		}
		// Keep reading, so the proxy never blocks on a full pipe.
		_, _ = io.Copy(io.Discard, out)
	}()

	select {
	case a := <-addr:
		return "http://" + a, stop, nil
	case <-exited:
		return "", nil, fmt.Errorf("kubectl proxy (%s) exited before serving: %v", strings.Join(target, " "), waitErr)
	case <-time.After(20 * time.Second):
		stop()
		return "", nil, fmt.Errorf("kubectl proxy (%s) did not start", strings.Join(target, " "))
	}
}

func createK3d(ctx context.Context, name string) error {
	if _, err := run(ctx, 30*time.Second, "k3d", "cluster", "get", name); err == nil {
		log.Printf("reusing k3d cluster %s", name)
		return nil
	}
	log.Printf("creating k3d cluster %s (one k3s node, takes ~30s)", name)
	out, err := run(ctx, 5*time.Minute, "k3d", "cluster", "create", name, "--no-lb", "--wait", "--timeout", "240s",
		"--k3s-arg", "--disable=traefik@server:0",
		// Lets the kubelet start inside rootless containers; harmless otherwise.
		"--k3s-arg", "--kubelet-arg=feature-gates=KubeletInUserNamespace=true@server:0")
	if err != nil {
		deleteK3d(name)
		return fmt.Errorf("creating the cluster: %s", toolError(out, err))
	}
	return nil
}

func deleteK3d(name string) {
	log.Printf("deleting k3d cluster %s", name)
	if out, err := run(context.Background(), 3*time.Minute, "k3d", "cluster", "delete", name); err != nil {
		log.Printf("could not delete it, run `k3d cluster delete %s`: %s", name, toolError(out, err))
	}
}

// containerRuntimeProblem explains why k3d cannot reach the container runtime
// DOCKER_HOST names, when its socket is missing. Without DOCKER_HOST, k3d and
// Docker find their own defaults, which are not second-guessed here.
func containerRuntimeProblem() error {
	sock, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://")
	if !ok || runtime.GOOS == "windows" {
		return nil
	}
	if _, err := os.Stat(sock); err == nil {
		return nil
	}
	hint := "start Docker or Podman, or point DOCKER_HOST at its socket"
	switch {
	case strings.HasPrefix(sock, "/run/user/") && strings.Contains(sock, "podman"):
		hint = "start rootless Podman's socket: systemctl --user enable --now podman.socket"
	case strings.Contains(sock, "podman"):
		hint = "start Podman's socket: sudo systemctl enable --now podman.socket"
	}
	return fmt.Errorf("no container runtime at %s (from DOCKER_HOST): %s", sock, hint)
}

// toolLevel matches the level prefix of k3d's and eksctl's log lines.
var toolLevel = regexp.MustCompile(`^(ERRO|FATA)\[\d+\]\s*`)

// toolError is what a failed tool said: its error lines (k3d puts the cause
// before the summary), or else its last line.
func toolError(out string, err error) string {
	var msgs []string
	for _, line := range strings.Split(ansi.Strip(out), "\n") {
		if loc := toolLevel.FindStringIndex(strings.TrimSpace(line)); loc != nil {
			msgs = append(msgs, strings.TrimSpace(line)[loc[1]:])
		}
	}
	if len(msgs) == 0 {
		return lastLine(out, err)
	}
	return truncate(strings.Join(msgs, "; "))
}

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
}

func run(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// Do not hang on a killed command whose children still hold its output.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	l := lines[len(lines)-1]
	if strings.TrimSpace(l) == "" && err != nil {
		l = err.Error()
	}
	return truncate(l)
}
