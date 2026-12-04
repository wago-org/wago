//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestBulkCopyVectorExactTailSelection(t *testing.T) {
	requireCompilerDiagnostics(t)
	for n := 15; n <= 64; n++ {
		body := []byte{0, 0x20, 0, 0x20, 1, 0x41}
		body = append(body, wasmtest.SLEB32(int32(n))...)
		body = append(body, 0xfc, 10, 0, 0, 0x0b)
		m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, nil, body)
		var stats ModuleStats
		compiled, err := CompileModuleWith(m, CompileOptions{Stats: &stats})
		if err != nil {
			t.Fatal(err)
		}
		if compiled.CodeImage != nil {
			compiled.CodeImage.Close()
		}
		tail := n & 15
		want := 0
		if n >= 16 && (tail == 1 || tail == 2 || tail == 4 || tail == 8) {
			want = 1
		}
		if got := stats.Funcs[0].Peephole["memcopy-vector-exact-tail"]; got != want {
			t.Fatalf("n=%d exact tail hits=%d, want %d", n, got, want)
		}
	}
}
