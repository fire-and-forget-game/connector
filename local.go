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
	"strings"
	"time"
)

type localOptions struct {
	minerImage string
	keep       bool
	importImgs bool
	// eks creates an EKS cluster in region instead of a k3d one.
	eks    bool
	region string
	// kubeContext attaches to an existing cluster instead of creating one.
	kubeContext string
	// ships picks the workloads up front ("ns/name,..."), skipping the prompt.
	ships string
}

func runLocal(ctx context.Context, c config, o localOptions) error {
	setupToolEnv()
	tools := []string{"kubectl"}
	if o.kubeContext == "" && !o.eks {
		tools = append(tools, "k3d")
	}
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s not found in PATH (the connector needs kubectl, plus Docker or Podman and k3d unless you pass --eks or --context)", t)
		}
	}
	// The same token always maps to the same fleet, so a restart resumes it.
	sum := sha256.Sum256([]byte(c.token))
	fleet := "faf-" + hex.EncodeToString(sum[:4])
	c.dockID = fleet

	if o.importImgs && (o.eks || o.kubeContext != "") {
		return fmt.Errorf("--import only works for k3d clusters; push %s somewhere the cluster can pull from", o.minerImage)
	}
	// target selects the cluster for kubectl.
	var target []string
	switch {
	case o.kubeContext != "":
		target = []string{"--context", o.kubeContext}
		c.driver = "kubernetes"
	case o.eks:
		c.driver = "eks"
		if !o.keep {
			// Also after an interrupted creation: the cluster may exist already.
			defer deleteEKS(fleet, o.region)
		}
		kubeconfig, err := createEKS(ctx, fleet, o.region)
		if err != nil {
			return err
		}
		target = []string{"--kubeconfig", kubeconfig}
	default:
		c.driver = "k3d"
		target = []string{"--context", "k3d-" + fleet}
		if err := createK3d(ctx, fleet); err != nil {
			return err
		}
		if !o.keep {
			defer deleteK3d(fleet)
		}
		if o.importImgs {
			log.Printf("importing the local image %s", o.minerImage)
			if out, err := run(ctx, 5*time.Minute, "k3d", "image", "import", "-c", fleet, o.minerImage); err != nil {
				return fmt.Errorf("importing the miner image: %s", lastLine(out, err))
			}
		}
	}

	api, stopProxy, err := startProxy(target)
	if err != nil {
		return err
	}
	defer stopProxy()
	k := &kube{api: api, http: &http.Client{Timeout: 90 * time.Second}, minerImage: o.minerImage,
		pullPolicy: pullPolicy(o.minerImage, o.importImgs), fleet: fleet}
	c.kube = k

	if o.kubeContext != "" {
		if o.ships == "" && !isTerminal(os.Stdin) {
			return errors.New("pass --ships namespace/name,... to pick the ships without a terminal")
		}
		picks, err := chooseWorkloads(ctx, o.kubeContext, fleet, o.ships, os.Stdin)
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
		log.Printf("fleet %s on cluster %s, ships: %s", fleet, o.kubeContext, strings.Join(names, ", "))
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
	runAgent(ctx, c)
	if o.keep {
		return nil
	}
	if o.kubeContext != "" {
		log.Printf("restoring your workloads")
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := k.removeFleet(cleanup); err != nil {
			return fmt.Errorf("restoring the fleet (check annotations %s on your deployments): %w", annReplicas, err)
		}
		log.Printf("all workloads restored")
	}
	return nil
}

// startProxy runs `kubectl proxy` on a free local port: it authenticates every
// request with the cluster's credentials, whatever kind they are (client
// certificates for k3d, `aws eks get-token` for EKS, ...).
func startProxy(target []string) (string, func(), error) {
	pctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, "kubectl", append(target, "proxy", "--port=0", "--address=127.0.0.1")...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
	}
	addr := make(chan string, 1)
	exited := make(chan error, 1)
	go func() {
		// "Starting to serve on 127.0.0.1:43215". Keep reading afterwards, so
		// the proxy never blocks on a full pipe.
		scanner := bufio.NewScanner(stdout)
		sent := false
		for scanner.Scan() {
			if _, a, ok := strings.Cut(scanner.Text(), "serve on "); ok && !sent {
				addr <- strings.TrimSpace(a)
				sent = true
			}
		}
		err := scanner.Err()
		if err != nil {
			// The scanner gave up (a line over 64 KiB); still drain the pipe.
			_, _ = io.Copy(io.Discard, stdout)
		}
		if !sent {
			exited <- err
		}
	}()
	select {
	case a := <-addr:
		return "http://" + a, stop, nil
	case err := <-exited:
		stop()
		if err != nil {
			return "", nil, fmt.Errorf("kubectl proxy (%s): reading its output: %w", strings.Join(target, " "), err)
		}
		return "", nil, fmt.Errorf("kubectl proxy (%s) exited before serving", strings.Join(target, " "))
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
		return fmt.Errorf("creating the cluster: %s", lastLine(out, err))
	}
	return nil
}

func deleteK3d(name string) {
	log.Printf("deleting k3d cluster %s", name)
	if out, err := run(context.Background(), 3*time.Minute, "k3d", "cluster", "delete", name); err != nil {
		log.Printf("could not delete it, run `k3d cluster delete %s`: %s", name, lastLine(out, err))
	}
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
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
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
