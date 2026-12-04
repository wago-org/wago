//go:build (darwin || linux || windows) && arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestAffineSumImmutableGlobal(t *testing.T) {
	if !diagnosticsEnabled {
		t.Skip("requires compiler diagnostics")
	}
	body := []byte{
		1, 2, 0x7f, 0x03, 0x40, 0x20, 2, 0x23, 0, 0x6a, 0x21, 2,
		0x20, 1, 0x41, 1, 0x6a, 0x22, 1, 0x20, 0, 0x49, 0x0d, 0,
		0x0b, 0x20, 2, 0x0b,
	}
	for _, mode := range []string{"literal", "mutable", "imported", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
			global := wasm.Global{Type: wasm.GlobalType{Type: wasm.I32, Mutable: mode == "mutable"},
				Init: wasm.Expr{Instrs: []wasm.Instruction{{Kind: wasm.InstrI32Const, I32: -17}}}}
			if mode == "imported" {
				m.Imports = []wasm.Import{{Type: wasm.NewGlobalExternType(global.Type)}}
			} else {
				m.Globals = []wasm.Global{global}
			}
			if err := wasm.ValidateModule(m); err != nil {
				t.Fatal(err)
			}
			var stats ModuleStats
			options := CompileOptions{Stats: &stats, Optimizations: map[string]bool{
				"linear-integer-tree": true, "value-facts": mode != "disabled",
			}}
			compiled, err := CompileModuleWith(m, options)
			if err != nil {
				t.Fatal(err)
			}
			compiled.CodeImage.Close()
			hits := stats.Funcs[0].Peephole["affine-sum-loop"]
			if (hits == 1) != (mode == "literal") {
				t.Fatalf("affine sum lowering count = %d", hits)
			}
			if mode == "literal" {
				options.Stats = nil
				for _, arg := range []uint32{0, 1, 257, 0xffffffff} {
					want := uint64(uint32(-17 * int64(max(1, arg))))
					got, err := runArm64WrapperWithOptions(t, m, options, uint64(arg))
					if err != nil || got != want {
						t.Fatalf("count %d = %#x, %v; want %#x", arg, got, err, want)
					}
				}
			}
		})
	}
}
