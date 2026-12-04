//go:build arm64

package arm64

import (
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestWrappedOwnedBinaryRead(t *testing.T) {
	requireCompilerDiagnostics(t)
	body := []byte{1, 1, 0x7f, 0x20, 1, 0x20, 0, 0xfc, 6, 0xa7, 0x6a, 0x21, 1, 0x20, 1, 0x0b}
	m := mod1(t, []wasm.ValType{wasm.F64}, []wasm.ValType{wasm.I32}, body)
	for _, input := range []float64{0, 3.25, -1.5, math.Inf(1), math.Inf(-1), math.NaN()} {
		var stats ModuleStats
		got, err := runArm64WrapperWithOptions(t, m, CompileOptions{Stats: &stats}, math.Float64bits(input))
		want := truncSatI64LowWord(input)
		if err != nil || uint32(got) != want {
			t.Fatalf("input %v: got %#x, %v, want %#x", input, got, err, want)
		}
		if hits := stats.Funcs[0].Peephole["wrapped-binary-read"]; hits != 1 {
			t.Fatalf("input %v: reads=%d want=1; peeps=%v", input, hits, stats.Funcs[0].Peephole)
		}
	}
}

func truncSatI64LowWord(value float64) uint32 {
	switch {
	case math.IsNaN(value):
		return 0
	case value >= math.Ldexp(1, 63):
		integer := uint64(math.MaxInt64)
		return uint32(integer)
	case value <= -math.Ldexp(1, 63):
		integer := uint64(1) << 63
		return uint32(integer)
	default:
		return uint32(int64(value))
	}
}
