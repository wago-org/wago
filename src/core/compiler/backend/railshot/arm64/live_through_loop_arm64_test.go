//go:build arm64

package arm64

import (
	"fmt"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestLoopLocalLiveThroughBackedge(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		for _, padded := range []bool{false, true} {
			// x starts at 7. The loop writes x but reads it only after leaving
			// the loop; the counter parameter controls whether the loop runs.
			locals := byte(1)
			if padded {
				// Cross the interval planner's body and local-count thresholds.
				locals = 32
			}
			body := []byte{1, locals, 0x7f}
			if padded {
				for i := 0; i < 128; i++ {
					body = append(body, 0x01) // nop
				}
				body = append(body, 0x20, 2, 0x1a, 0x20, 2, 0x1a)
			}
			body = append(body, []byte{
				0x41, 7, 0x21, 1, // x = 7
				0x02, 0x40, // block
				0x03, 0x40, // loop
				0x20, 0, 0x45, 0x0d, 1, // if n == 0, exit block
				0x41, 42, 0x21, 1, // x = 42
				0x20, 0, 0x41, 1, 0x6b, 0x21, 0, // n--
				0x0c, 0, 0x0b, 0x0b, // continue loop; end loop and block
			}...)
			if overwrite {
				body = append(body, 0x41, 13, 0x21, 1) // x = 13 after the loop
			}
			body = append(body, 0x20, 1, 0x0b)
			m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
			for _, intervals := range []bool{false, true} {
				for _, n := range []uint64{0, 1, 2, 17} {
					t.Run(fmt.Sprintf("overwrite=%t/padded=%t/intervals=%t/n=%d", overwrite, padded, intervals, n), func(t *testing.T) {
						want := uint64(42)
						if n == 0 {
							want = 7
						}
						if overwrite {
							want = 13
						}
						opts := CompileOptions{Optimizations: map[string]bool{"interval-region-pins": intervals}}
						got, err := runArm64WrapperWithOptions(t, m, opts, n)
						if err != nil || uint64(uint32(got)) != want {
							t.Fatalf("got %d, want %d: %v", got, want, err)
						}
					})
				}
			}
		}
	}
}
