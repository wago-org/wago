//go:build arm64 && !wago_standalone

package wago

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestLoopLocalReadAfterExit(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		body := []byte{
			0x41, 7, 0x21, 1, // x = 7
			0x02, 0x40, 0x03, 0x40, // block; loop
			0x20, 0, 0x45, 0x0d, 1, // leave if count is zero
			0x41, 42, 0x21, 1, // x = 42; its only read is after the loop
			0x20, 0, 0x41, 1, 0x6b, 0x21, 0, // count--
			0x0c, 0, 0x0b, 0x0b,
		}
		if overwrite {
			body = append(body, 0x41, 0xe3, 0, 0x21, 1)
		}
		body = append(body, 0x20, 1, 0x0b)
		fn := append([]byte{1, 1, 0x7f}, body...) // one declared i32 local
		code := append(wasmtest.ULEB(uint32(len(fn))), fn...)
		module := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
			wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
			wasmtest.Section(10, wasmtest.Vec(code)),
		)
		for _, enable := range []bool{false, true} {
			cfg := NewRuntimeConfig().WithFunctionWorkers(1).WithOptimization("loop-local-params", enable)
			compiled, err := Compile(cfg, module)
			if err != nil {
				t.Fatal(err)
			}
			instance, err := Instantiate(compiled)
			if err != nil {
				_ = compiled.Close()
				t.Fatal(err)
			}
			for _, count := range []uint64{0, 1, 2, 9} {
				want := int32(7)
				if count != 0 {
					want = 42
				}
				if overwrite {
					want = 99
				}
				got, err := instance.Invoke("run", count)
				if err != nil || len(got) != 1 || AsI32(got[0]) != want {
					t.Errorf("overwrite=%t enabled=%t count=%d: got %v, %v; want %d", overwrite, enable, count, got, err, want)
				}
			}
			_ = instance.Close()
			_ = compiled.Close()
		}
	}
}
