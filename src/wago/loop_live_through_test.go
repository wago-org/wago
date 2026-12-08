//go:build !wago_standalone

package wago

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestLoopLocalLiveThroughExit(t *testing.T) {
	body := []byte{
		1, 1, 0x7f, // one i32 local
		0x41, 7, 0x21, 1, // x = 7
		0x02, 0x40, 0x03, 0x40, // block; loop
		0x20, 0, 0x45, 0x0d, 1, // leave when count is zero
		0x41, 42, 0x21, 1, // x = 42 on the backedge
		0x20, 0, 0x41, 1, 0x6b, 0x21, 0, // count--
		0x0c, 0, 0x0b, 0x0b, // repeat; end loop and block
	}
	withResult := func(overwrite bool) []byte {
		code := append([]byte(nil), body...)
		if overwrite {
			code = append(code, 0x41, 0xe3, 0x00, 0x21, 1) // signed LEB for 99; x = 99
		}
		code = append(code, 0x20, 1, 0x0b)
		return append(wasmtest.ULEB(uint32(len(code))), code...)
	}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("live", 0, 0), wasmtest.ExportEntry("overwrite", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(withResult(false), withResult(true))),
	)
	compiled, err := Compile(NewRuntimeConfig(), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	for _, tc := range []struct {
		name  string
		count uint64
		want  uint64
	}{
		{"live", 0, 7}, {"live", 1, 42}, {"live", 4, 42},
		{"overwrite", 0, 99}, {"overwrite", 1, 99}, {"overwrite", 4, 99},
	} {
		got, err := instance.Invoke(tc.name, tc.count)
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Fatalf("%s(%d) = %v, %v; want %d", tc.name, tc.count, got, err, tc.want)
		}
	}
}

func TestCompileRejectsInvalidLateBody(t *testing.T) {
	types := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
	functions := make([][]byte, 64)
	codes := make([][]byte, len(functions))
	for i := range functions {
		functions[i] = wasmtest.ULEB(0)
		codes[i] = wasmtest.Code([]byte{0x0b})
	}
	codes[len(codes)-1] = wasmtest.Code([]byte{0x41, 1, 0x0b}) // unexpected result
	module := wasmtest.Module(types, wasmtest.Section(3, wasmtest.Vec(functions...)), wasmtest.Section(10, wasmtest.Vec(codes...)))
	compiled, err := Compile(NewRuntimeConfig(), module)
	if err == nil || compiled != nil {
		if compiled != nil {
			compiled.Close()
		}
		t.Fatalf("invalid late body returned compiled=%v, error=%v", compiled != nil, err)
	}
	codes[len(codes)-1] = wasmtest.Code([]byte{0x0b})
	valid := wasmtest.Module(types, wasmtest.Section(3, wasmtest.Vec(functions...)), wasmtest.Section(10, wasmtest.Vec(codes...)))
	compiled, err = Compile(NewRuntimeConfig(), valid)
	if err != nil {
		t.Fatal(err)
	}
	compiled.Close()
}
