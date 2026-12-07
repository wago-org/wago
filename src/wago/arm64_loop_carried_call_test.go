//go:build arm64 && !wago_standalone

package wago

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// The loop parameters carry two values around the backedge. Twenty-four additional
// locals stay live across the call, exercising register and frame homes together.
func TestARM64LoopParametersSurviveCallPressure(t *testing.T) {
	body := []byte{1, 26, 0x7f} // 26 i32 locals after the count parameter
	for i := byte(1); i <= 26; i++ {
		body = append(body, 0x20, 0, 0x41, i, 0x6a, 0x21, i) // local[i] = count + i
	}
	body = append(body,
		0x02, 0x40, // block
		0x20, 1, 0x20, 2, // initial loop arguments
		0x03, 1, // loop type (i32, i32) -> ()
		0x21, 2, 0x21, 1, // save loop arguments
		0x20, 0, 0x45, 0x0d, 1, // exit on zero count
		0x20, 1, 0x10, 1, 0x21, 1, // a = helper(a)
		0x20, 2, 0x20, 1, 0x6a, 0x21, 2, // b += a
		0x20, 0, 0x41, 1, 0x6b, 0x21, 0, // count--
		0x20, 1, 0x20, 2, 0x0c, 0, // pass both back to the loop
		0x0b, 0x0b, // end loop and block
		0x20, 1,
	)
	for i := byte(2); i <= 26; i++ {
		body = append(body, 0x20, i, 0x6a)
	}
	body = append(body, 0x0b)
	body = append(wasmtest.ULEB(uint32(len(body))), body...)
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
			wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, nil),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(body, wasmtest.Code([]byte{0x20, 0, 0x41, 1, 0x6a, 0x0b}))),
	)
	compiled, err := Compile(NewRuntimeConfig().WithOptimization("inline", false), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	for _, tc := range []struct{ count, want uint64 }{{0, 351}, {1, 381}, {2, 414}, {5, 531}} {
		got, err := instance.Invoke("run", tc.count)
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Fatalf("run(%d) = %v, %v; want %d", tc.count, got, err, tc.want)
		}
	}
}
