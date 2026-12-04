//go:build (linux || darwin || windows) && arm64

package arm64

import (
	"errors"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
)

func TestScalarFloatLoopConvertsEachIterationIndex(t *testing.T) {
	requireCompilerDiagnostics(t)
	// sum += trunc_sat(float_u(i) * 1.5) in a do-while loop.
	body := []byte{
		0x01, 0x02, 0x7f,
		0x03, 0x40,
		0x20, 0x02,
		0x20, 0x01, 0xb3,
		0x43, 0x00, 0x00, 0xc0, 0x3f, 0x94, 0xfc, 0x00,
		0x6a, 0x21, 0x02,
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01,
		0x20, 0x00, 0x49, 0x0d, 0x00,
		0x0b, 0x20, 0x02, 0x0b,
	}
	m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
	for _, n := range []uint32{1, 2, 3, 4, 5, 8, 17, 4096} {
		var stats ModuleStats
		got, err := runArm64WrapperWithOptions(t, m, CompileOptions{Stats: &stats}, uint64(n))
		var want uint32
		for i := uint32(0); i < n; i++ {
			want += uint32(float32(i) * 1.5)
		}
		if err != nil || uint32(got) != want {
			t.Fatalf("n=%d got=%d err=%v want=%d", n, got, err, want)
		}
		if hit := stats.Funcs[0].Peephole["scalar-loop-unroll"]; hit != 1 {
			t.Fatalf("n=%d scalar-loop-unroll=%d, want 1", n, hit)
		}
	}
}

func floatRoundConvertLoopModule(t testing.TB) *wasm.Module {
	t.Helper()
	// (param $n i32) (result i32), locals: $i i32, $sum i32.
	// Each iteration computes sum += trunc_u(nearest(float_u(i) / 3)).
	body := []byte{
		0x01, 0x02, 0x7f,
		0x03, 0x40,
		0x20, 0x02,
		0x20, 0x01, 0xb3,
		0x43, 0x00, 0x00, 0x40, 0x40, 0x95, 0x90, 0xa9,
		0x6a, 0x21, 0x02,
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01,
		0x20, 0x00, 0x49, 0x0d, 0x00,
		0x0b, 0x20, 0x02, 0x0b,
	}
	return mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
}

func floatTrappingLoopModule(t testing.TB) *wasm.Module {
	t.Helper()
	// The third iteration computes 0 / 0 and must trap during i32.trunc_f32_u.
	body := []byte{
		0x01, 0x02, 0x7f,
		0x03, 0x40,
		0x20, 0x02,
		0x43, 0x00, 0x00, 0x00, 0x00,
		0x20, 0x01, 0x41, 0x02, 0x6b, 0xb2, 0x95, 0xa9,
		0x6a, 0x21, 0x02,
		0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01,
		0x20, 0x00, 0x49, 0x0d, 0x00,
		0x0b, 0x20, 0x02, 0x0b,
	}
	return mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
}

func TestScalarFloatLoopRetainsTruncationTrapsInEveryCopy(t *testing.T) {
	requireCompilerDiagnostics(t)
	m := floatRoundConvertLoopModule(t)
	for _, enabled := range []bool{false, true} {
		for _, workers := range []int{1, 4} {
			for _, n := range []uint32{1, 2, 3, 4, 5, 7, 8, 15, 16, 17, 4096} {
				var stats ModuleStats
				got, err := runArm64WrapperWithOptions(t, m, CompileOptions{
					Workers:       workers,
					Stats:         &stats,
					Optimizations: map[string]bool{"scalar-loop-unroll": enabled},
				}, uint64(n))
				var want uint32
				for i := uint32(0); i < n; i++ {
					want += uint32(math.RoundToEven(float64(float32(i) / 3)))
				}
				if err != nil || uint32(got) != want {
					t.Fatalf("enabled=%t workers=%d n=%d got=%d err=%v want=%d", enabled, workers, n, got, err, want)
				}
				if hit := stats.Funcs[0].Peephole["rounded-f32-u32-trunc"]; hit != 1 {
					t.Fatalf("enabled=%t workers=%d n=%d rounded fusion=%d, want 1", enabled, workers, n, hit)
				}
				if hit := stats.Funcs[0].Peephole["scalar-loop-unroll-trap"]; (hit != 0) != enabled {
					t.Fatalf("enabled=%t workers=%d n=%d trap-unroll=%d stats=%v", enabled, workers, n, hit, stats.Funcs[0].Peephole)
				}
			}
		}
	}
}

func TestScalarFloatLoopTrapsFromCopiedIteration(t *testing.T) {
	m := floatTrappingLoopModule(t)
	for _, enabled := range []bool{false, true} {
		for _, n := range []uint64{1, 2, 3, 4, 7} {
			got, err := runArm64WrapperWithOptions(t, m, CompileOptions{
				Optimizations: map[string]bool{"scalar-loop-unroll": enabled},
			}, n)
			if n < 3 {
				if err != nil || got != 0 {
					t.Fatalf("enabled=%t n=%d got=%d err=%v want zero", enabled, n, got, err)
				}
				continue
			}
			var trap *rt.TrapError
			if !errors.As(err, &trap) || trap.Code != rt.TrapTruncOverflow {
				t.Fatalf("enabled=%t n=%d err=%v want truncation trap", enabled, n, err)
			}
		}
	}
}
