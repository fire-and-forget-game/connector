package main

import (
	"bufio"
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
