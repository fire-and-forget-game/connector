package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeKubectl puts a kubectl on PATH that runs script (sh) instead.
func fakeKubectl(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake kubectl is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestStartProxy(t *testing.T) {
	fakeKubectl(t, "echo 'Starting to serve on 127.0.0.1:43215'\nexec sleep 60\n")
	api, stop, err := startProxy([]string{"--context", "test"})
	if err != nil {
		t.Fatal(err)
	}
	if api != "http://127.0.0.1:43215" {
		t.Errorf("api = %q", api)
	}
	done := make(chan struct{})
	go func() {
		stop()
		stop() // the restore stops the proxy before the deferred stop does
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stop did not end the proxy")
	}
}

func TestStartProxyExitsEarly(t *testing.T) {
	fakeKubectl(t, "echo 'error: context \"test\" does not exist' >&2\nexit 1\n")
	start := time.Now()
	_, _, err := startProxy([]string{"--context", "test"})
	if err == nil || !strings.Contains(err.Error(), "exited before serving") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s, want an immediate error instead of the start timeout", time.Since(start))
	}
}

func TestToolErrorKeepsTheCause(t *testing.T) {
	out := "INFO[0000] Prep: Network\n" +
		"\x1b[31mERRO\x1b[0m[0000] Failed to create cluster network: Cannot connect to the Docker daemon at unix:///run/user/1000/podman/podman.sock\n" +
		"\x1b[31mFATA\x1b[0m[0000] Cluster creation FAILED, also FAILED to rollback changes!\n"
	got := toolError(out, nil)
	want := "Failed to create cluster network: Cannot connect to the Docker daemon at unix:///run/user/1000/podman/podman.sock; Cluster creation FAILED, also FAILED to rollback changes!"
	if got != want {
		t.Errorf("toolError = %q\nwant        %q", got, want)
	}
	if got := toolError("plain failure\n", nil); got != "plain failure" {
		t.Errorf("without error lines: %q", got)
	}
}

func TestContainerRuntimeProblem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets only")
	}
	t.Setenv("DOCKER_HOST", "unix:///run/user/4242/podman/podman.sock")
	if err := containerRuntimeProblem(); err == nil || !strings.Contains(err.Error(), "systemctl --user enable --now podman.socket") {
		t.Errorf("missing rootless podman socket: %v", err)
	}
	sock := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	if err := containerRuntimeProblem(); err != nil {
		t.Errorf("existing socket: %v", err)
	}
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2375")
	if err := containerRuntimeProblem(); err != nil {
		t.Errorf("tcp is not checked: %v", err)
	}
}
