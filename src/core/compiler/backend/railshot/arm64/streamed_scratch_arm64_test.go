//go:build arm64

package arm64

import (
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestStreamedFunctionScratchRetention(t *testing.T) {
	for _, capacity := range []int{2 << 20, 2<<20 + 1} {
		code := make([]byte, 1, capacity)
		asm := &a64.Asm{B: code}
		scratch := retainStreamedFunctionScratch(asm, code)
		if capacity <= 2<<20 {
			if len(scratch) != 0 || cap(scratch) != capacity {
				t.Fatalf("capacity %d: scratch len/cap = %d/%d", capacity, len(scratch), cap(scratch))
			}
			continue
		}
		if scratch != nil || asm.B != nil {
			t.Fatalf("capacity %d: oversized scratch is still referenced", capacity)
		}
	}
}
