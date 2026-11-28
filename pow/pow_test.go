package pow

import (
	"context"
	"crypto/sha256"
	"testing"
)

func TestSolve(t *testing.T) {
	nonce := Solve(context.Background(), "abc", 12)
	sum := sha256.Sum256([]byte("abc:" + nonce))
	if leadingZeroBits(sum[:]) < 12 {
		t.Fatalf("nonce %s does not meet difficulty", nonce)
	}
}

func TestSolveCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n := Solve(ctx, "abc", 64); n != "" {
		t.Fatalf("expected no nonce after cancel, got %s", n)
	}
}
