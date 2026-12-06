//go:build (linux || darwin || windows) && arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// A local written in a loop but read only after it still needs its incoming
// value on the zero-trip edge and its updated value on every exit edge.
func TestLocalLiveThroughLoop(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		body := []byte{
			1, 1, 0x7f, // one i32 local, index 1
			0x41, 7, 0x21, 1, // local 1 = 7
			0x02, 0x40, // block
			0x20, 0, 0x45, 0x0d, 0, // skip loop when count is zero
			0x03, 0x40, // loop
			0x41, 42, 0x21, 1, // local 1 = 42
			0x20, 0, 0x41, 1, 0x6b, 0x22, 0, 0x0d, 0, // decrement and repeat
			0x0b, 0x0b,
		}
		if overwrite {
			body = append(body, 0x41, 13, 0x21, 1)
		}
		body = append(body, 0x20, 1, 0x0b)
		m := modFuncs(t, funcDef{[]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body})
		for _, enabled := range []bool{false, true} {
			opts := CompileOptions{Workers: 1, Optimizations: map[string]bool{"loop-local-params": enabled}}
			for _, count := range []uint64{0, 1, 2, 17} {
				want := uint64(42)
				if count == 0 {
					want = 7
				}
				if overwrite {
					want = 13
				}
				got, err := runArm64WrapperWithOptions(t, m, opts, count)
				if err != nil || got != want {
					t.Fatalf("overwrite=%t enabled=%t count=%d got=%d err=%v want=%d", overwrite, enabled, count, got, err, want)
				}
			}
		}
	}
}
