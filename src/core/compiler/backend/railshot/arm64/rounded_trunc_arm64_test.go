//go:build (linux || darwin) && arm64

package arm64

import (
	"errors"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

func roundedF32ToU32Module(t *testing.T, round byte) *wasm.Module {
	t.Helper()
	return mod1(t, []wasm.ValType{wasm.F32}, []wasm.ValType{wasm.I32}, []byte{
		0x00,
		0x20, 0x00, // local.get 0
		round,
		0xa9, // i32.trunc_f32_u
		0x0b,
	})
}

func TestRoundedF32ToU32Fusion(t *testing.T) {
	modes := []struct {
		name string
		op   byte
		one  uint32
	}{
		{"ceil", 0x8d, 2},
		{"floor", 0x8e, 1},
		{"trunc", 0x8f, 1},
		{"nearest", 0x90, 2},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			m := roundedF32ToU32Module(t, mode.op)
			stats := compileWithStats(t, m, false).Funcs[0]
			if got := stats.Peephole["rounded-f32-u32-trunc"]; got != 1 {
				t.Fatalf("fusion count = %d, want 1 (all: %v)", got, stats.Peephole)
			}

			valid := []struct {
				name string
				in   float32
				want uint32
			}{
				{"zero", 0, 0},
				{"negative-zero", math.Float32frombits(1 << 31), 0},
				{"fraction", 1.5, mode.one},
				{"max-f32-u32", 4294967040, 4294967040},
			}
			if mode.op != 0x8e { // floor(-0.25) is -1 and must trap.
				valid = append(valid, struct {
					name string
					in   float32
					want uint32
				}{"negative-fraction-to-zero", -0.25, 0})
			}
			for _, tc := range valid {
				t.Run(tc.name, func(t *testing.T) {
					got, err := runArm64Wrapper(t, m, uint64(math.Float32bits(tc.in)))
					if err != nil {
						t.Fatalf("call: %v", err)
					}
					if uint32(got) != tc.want {
						t.Fatalf("result = %d, want %d", uint32(got), tc.want)
					}
				})
			}

			traps := []struct {
				name string
				in   float32
			}{
				{"negative-one", -1},
				{"upper-bound", 4294967296},
				{"positive-infinity", float32(math.Inf(1))},
				{"nan", math.Float32frombits(0x7fc00001)},
			}
			if mode.op == 0x8e {
				traps = append(traps, struct {
					name string
					in   float32
				}{"negative-fraction", -0.25})
			}
			for _, tc := range traps {
				t.Run(tc.name, func(t *testing.T) {
					_, err := runArm64Wrapper(t, m, uint64(math.Float32bits(tc.in)))
					var trap *coreruntime.TrapError
					if !errors.As(err, &trap) || trap.Code != coreruntime.TrapTruncOverflow {
						t.Fatalf("error = %v, want truncation overflow", err)
					}
				})
			}
		})
	}
}
