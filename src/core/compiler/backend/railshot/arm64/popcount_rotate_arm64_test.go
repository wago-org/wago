//go:build (linux || darwin) && arm64

package arm64

import (
	"math/bits"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func popcountRotateModuleArm64(t *testing.T, wide, left, constant bool, count int32) *wasm.Module {
	typ, c, rotate, popcount := wasm.I32, byte(0x41), byte(0x77), byte(0x69)
	body := []byte{0x00, 0x20, 0x00}
	if wide {
		typ, c, rotate, popcount = wasm.I64, 0x42, 0x89, 0x7b
	}
	if !left {
		rotate++
	}
	if constant {
		body = append(body, c)
		if wide {
			body = append(body, wasmtest.SLEB64(int64(count))...)
		} else {
			body = append(body, wasmtest.SLEB32(count)...)
		}
	} else {
		body = append(body, 0x20, 0x01)
	}
	body = append(body, rotate, popcount, 0x0b)
	params := []wasm.ValType{typ}
	if !constant {
		params = append(params, typ)
	}
	return mod1(t, params, []wasm.ValType{typ}, body)
}

func TestPopcountRotateElisionArm64(t *testing.T) {
	for _, wide := range []bool{false, true} {
		for _, left := range []bool{false, true} {
			for _, count := range []int32{0, 1, 7, 31, 32, 63, -1} {
				m := popcountRotateModuleArm64(t, wide, left, true, count)
				for _, value := range []uint64{0, 1, 0x80000001, 0x12345678, 0x8877665544332211, ^uint64(0)} {
					want := uint64(bits.OnesCount64(value))
					if !wide {
						want = uint64(bits.OnesCount32(uint32(value)))
					}
					if got, err := runArm64Wrapper(t, m, value); err != nil || got != want {
						t.Fatalf("wide=%t left=%t count=%d value=%x: got=%d want=%d err=%v", wide, left, count, value, got, want, err)
					}
				}
				if diagnosticsEnabled {
					wantHits := 1
					width := int32(32)
					if wide {
						width = 64
					}
					if count&(width-1) == 0 {
						wantHits = 0 // the generic shift folder already removes rotate-by-zero
					}
					if got := compileWithStats(t, m, false).Funcs[0].Peephole["popcount-rotate-elide"]; got != wantHits {
						t.Fatalf("wide=%t left=%t count=%d: popcount-rotate-elide=%d, want %d", wide, left, count, got, wantHits)
					}
				}
			}
		}
	}
}

func TestPopcountVariableRotateIsNotElidedArm64(t *testing.T) {
	if !diagnosticsEnabled {
		t.Skip("requires codegen stats")
	}
	m := popcountRotateModuleArm64(t, false, true, false, 0)
	if got := compileWithStats(t, m, false).Funcs[0].Peephole["popcount-rotate-elide"]; got != 0 {
		t.Fatalf("variable rotate elisions=%d, want 0", got)
	}
}

func popcountRotateLoopModuleArm64(t *testing.T) *wasm.Module {
	body := []byte{
		0x01, 0x02, 0x7f, // locals: i, sum
		0x03, 0x40, // loop
		0x20, 0x02, // sum
		0x20, 0x01, 0x41, 0x07, 0x77, 0x69, // popcnt(rotl(i, 7))
		0x6a, 0x21, 0x02, // sum += term
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01, // ++i
		0x20, 0x00, 0x49, 0x0d, 0x00, // i < n; br_if loop
		0x0b, 0x20, 0x02, 0x0b,
	}
	return mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
}

func TestPopcountRotateLoopUnrollArm64(t *testing.T) {
	m := popcountRotateLoopModuleArm64(t)
	for _, enabled := range []bool{false, true} {
		for _, workers := range []int{1, 4} {
			for _, n := range []uint32{0, 1, 2, 3, 4, 5, 7, 8, 15, 16, 17, 255, 4096} {
				var want uint32
				for i := uint32(0); i < n; i++ {
					want += uint32(bits.OnesCount32(i))
				}
				var stats ModuleStats
				opts := CompileOptions{Workers: workers, Optimizations: map[string]bool{"scalar-loop-unroll": enabled}}
				if diagnosticsEnabled {
					opts.Stats = &stats
				}
				got, err := runArm64WrapperWithOptions(t, m, opts, uint64(n))
				if err != nil || uint32(got) != want {
					t.Fatalf("enabled=%t workers=%d n=%d: got=%d want=%d err=%v", enabled, workers, n, got, want, err)
				}
				if diagnosticsEnabled {
					if hits := stats.Funcs[0].Peephole["popcount-rotate-elide"]; hits != 1 {
						t.Fatalf("enabled=%t workers=%d n=%d: rotate elisions=%d, want 1", enabled, workers, n, hits)
					}
					if hits := stats.Funcs[0].Peephole["scalar-loop-unroll"]; (hits != 0) != (enabled && !profileEnabled) {
						t.Fatalf("enabled=%t workers=%d n=%d: scalar unroll hits=%d", enabled, workers, n, hits)
					}
				}
			}
		}
	}
}
