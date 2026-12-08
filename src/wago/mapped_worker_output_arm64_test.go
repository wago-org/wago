//go:build (linux || darwin) && arm64 && !wago_standalone

package wago

import (
	"bytes"
	"slices"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestMappedWorkerOutputParityArm64(t *testing.T) {
	body := []byte{0x00, 0x20, 0x00} // no locals; local.get 0
	for range 256 {
		body = append(body, 0x41, 0x01, 0x6a) // i32.const 1; i32.add
	}
	body = append(body, 0x0b)
	funcs, bodies := make([][]byte, 96), make([][]byte, 96)
	for i := range funcs {
		funcs[i] = []byte{0}
		bodies[i] = wasmtest.Code(body)
	}
	i32 := []wasm.ValType{wasm.I32}
	source := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(i32, i32))),
		wasmtest.Section(3, wasmtest.Vec(funcs...)),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(bodies...)),
	)
	// This input exceeds the mapped-output threshold in TinyGo with four
	// workers. Standard Go exercises the same function layout on the heap.
	serial, err := NewRuntimeConfig().WithFunctionWorkers(1).WithLazyCompilation(false).Compile(source)
	if err != nil {
		t.Fatal(err)
	}
	defer serial.Close()
	parallel, err := NewRuntimeConfig().WithFunctionWorkers(4).Compile(source)
	if err != nil {
		t.Fatal(err)
	}
	defer parallel.Close()
	if len(serial.code) == 0 || !bytes.Equal(serial.code, parallel.code) ||
		!slices.Equal(serial.Entry, parallel.Entry) ||
		!slices.Equal(serial.InternalEntry, parallel.InternalEntry) {
		t.Fatal("serial and parallel compilation produced different code or entry offsets")
	}
}
