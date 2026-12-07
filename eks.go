package main

// EKS fleets, created from the player's machine: eksctl creates an EKS Auto
// Mode cluster with the player's own AWS credentials (environment, ~/.aws
// profile or SSO, as for the aws CLI) and writes a kubeconfig just for it.
// The backend never sees those credentials. AWS provisions nodes for the
// miner pods on demand, and the cluster is deleted after the game.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"charm.land/log/v2"
)

// createEKS creates (or, on a restart, reuses) the fleet's cluster and returns
// the path of its kubeconfig.
func createEKS(ctx context.Context, name, region string) (string, error) {
	for _, t := range []string{"eksctl", "aws"} {
		if _, err := exec.LookPath(t); err != nil {
			return "", fmt.Errorf("%s not found in PATH (--eks needs eksctl and the aws CLI with your credentials)", t)
		}
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	dir = filepath.Join(dir, "fire-and-forget")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	kubeconfig := filepath.Join(dir, name+".kubeconfig")

	if _, err := run(ctx, time.Minute, "eksctl", withRegion(region, "get", "cluster", "--name", name)...); err == nil {
		log.Infof("reusing EKS cluster %s", name)
		out, err := run(ctx, time.Minute, "eksctl", withRegion(region, "utils", "write-kubeconfig", "--cluster", name, "--kubeconfig", kubeconfig)...)
		if err != nil {
			return "", fmt.Errorf("writing the kubeconfig: %s", lastLine(out, err))
		}
		return kubeconfig, nil
	}

	log.Infof("creating EKS Auto Mode cluster %s (takes ~15 minutes, billed to your AWS account)", name)
	if err := stream(ctx, 45*time.Minute, "eksctl", withRegion(region, "create", "cluster", "--name", name,
		"--enable-auto-mode", "--kubeconfig", kubeconfig, "--tags", "app=fire-and-forget")...); err != nil {
		return "", fmt.Errorf("creating the EKS cluster: %w", err)
	}
	return kubeconfig, nil
}

// deleteEKS deletes the fleet's cluster, so it stops costing money.
func deleteEKS(name, region string) {
	log.Infof("deleting EKS cluster %s (takes a few minutes)", name)
	if err := stream(context.Background(), 45*time.Minute, "eksctl", withRegion(region, "delete", "cluster", "--name", name, "--wait")...); err != nil {
		log.Warnf("could not delete it, run `eksctl delete cluster --name %s`: %v", name, err)
	}
}

func withRegion(region string, args ...string) []string {
	if region != "" {
		args = append(args, "--region", region)
	}
	return args
}

// stream runs a long command with its output shown to the player.
func stream(ctx context.Context, timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = toolOutput, toolOutput
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}
