//go:build (linux || darwin || windows) && arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestSignedExtendAdd(t *testing.T) {
	for _, tc := range []struct {
		name                string
		wide                bool
		operand             []byte
		add                 byte
		input, addend, want uint64
	}{
		{"byte", false, []byte{0x20, 1, 0xc0}, 0x6a, 0x123456fe, 1, 0xffffffff},
		{"halfword", false, []byte{0x20, 1, 0xc1}, 0x6a, 0x0aff8000, 7, 0xffff8007},
		{"wrapped-byte-product", false, []byte{0x20, 1, 0x41, 13, 0x6c, 0xad, 0xc2, 0xa7}, 0x6a, 10, 7, 0xffffff89},
		{"wrapped-halfword-product", false, []byte{0x20, 1, 0x41, 31, 0x6c, 0xad, 0xc3, 0xa7}, 0x6a, 1058, 9, 0xffff8027},
		{"wide-word", true, []byte{0x20, 1, 0xc4}, 0x7c, 0x12345678ffffffff, 0xffffffffffffffff, 0xfffffffffffffffe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ := wasm.I32
			if tc.wide {
				typ = wasm.I64
			}
			body := append([]byte{0, 0x20, 0}, tc.operand...)
			body = append(body, tc.add, 0x0b)
			module := modFuncs(t, funcDef{[]wasm.ValType{typ, typ}, []wasm.ValType{typ}, body})
			var stats ModuleStats
			opts := CompileOptions{}
			if diagnosticsEnabled {
				opts.Stats = &stats
			}
			got, err := runArm64WrapperWithOptions(t, module, opts, tc.addend, tc.input)
			if err != nil || got != tc.want {
				t.Fatalf("result = %x, %v; want %x", got, err, tc.want)
			}
			if diagnosticsEnabled && stats.Funcs[0].Peephole["signed-extend-add"] != 1 {
				t.Fatalf("sign extension was not folded into add: %v", stats.Funcs[0].Peephole)
			}
		})
	}
}
