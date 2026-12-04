//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestSignExtendedHighWordWrap(t *testing.T) {
	requireCompilerDiagnostics(t)
	inputs := []uint32{0, 1, 0x7fffffff, 0x80000000, 0xfffffffe, 0xffffffff}
	for _, extension := range []byte{0xac, 0xad} {
		body := []byte{0, 0x20, 0, extension, 0xc4, 0x42, 32, 0x87, 0xa7, 0x0b}
		m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
		for _, input := range inputs {
			var stats ModuleStats
			got, err := runArm64WrapperWithOptions(t, m, CompileOptions{Stats: &stats}, uint64(input))
			want := uint32(int32(input) >> 31)
			if err != nil || uint32(got) != want {
				t.Fatalf("extension %#x input %#x: got %#x, %v, want %#x", extension, input, got, err, want)
			}
			if hits := stats.Funcs[0].Peephole["sign-mask-wrap"]; hits != 1 {
				t.Fatalf("extension %#x input %#x: folds=%d want=1; peeps=%v", extension, input, hits, stats.Funcs[0].Peephole)
			}
		}
	}
}
