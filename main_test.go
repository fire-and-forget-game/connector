package main

import (
	"bufio"
	"runtime"
	"strings"
	"testing"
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

func TestVersionInfo(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "1.2.3"
	got := versionInfo()
	for _, want := range []string{
		"faf-connector 1.2.3",
		"ghcr.io/fire-and-forget-game/faf-miner:1.2.3",
		runtime.GOOS + "/" + runtime.GOARCH,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("versionInfo lacks %q:\n%s", want, got)
		}
	}
	version = "dev"
	if got := versionInfo(); !strings.Contains(got, "faf-miner:latest") {
		t.Errorf("a dev build runs the latest miner:\n%s", got)
	}
}
