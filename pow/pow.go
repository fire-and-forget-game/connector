// Package pow is the proof of work the backend asks ships for: a decimal nonce
// so that sha256("seed:nonce") starts with `difficulty` zero bits.
// Keep in sync with src/server/mining/pow.ts.
package pow

import (
	"context"
	"crypto/sha256"
	"math/bits"
	"strconv"
)

// Solve brute-forces a nonce. It returns "" if ctx ends first.
func Solve(ctx context.Context, seed string, difficulty int) string {
	prefix := []byte(seed + ":")
	buf := make([]byte, 0, len(prefix)+20)
	for n := uint64(0); ; n++ {
		if n%65536 == 0 && ctx.Err() != nil {
			return ""
		}
		sum := sha256.Sum256(strconv.AppendUint(append(buf[:0], prefix...), n, 10))
		if leadingZeroBits(sum[:]) >= difficulty {
			return strconv.FormatUint(n, 10)
		}
	}
}

func leadingZeroBits(b []byte) int {
	zeros := 0
	for _, x := range b {
		if x != 0 {
			return zeros + bits.LeadingZeros8(x)
		}
		zeros += 8
	}
	return zeros
}
