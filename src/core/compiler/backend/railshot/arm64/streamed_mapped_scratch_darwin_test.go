//go:build darwin && arm64 && !tinygo

package arm64

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestStreamedMappedFunctionScratchGrowth(t *testing.T) {
	// The first body makes the module large enough for file-backed streaming.
	// The second is over the per-function mapping threshold and emits more
	// than four native bytes per Wasm byte, so append must grow off the mapping.
	first := append([]byte{0}, bytes.Repeat([]byte{0x01}, 2_000_000)...)
	first = append(first, 0x20, 0, 0x0b)
	second := append([]byte{0}, bytes.Repeat([]byte{0x20, 0, 0x20, 0, 0x6d, 0x1a}, 100_000)...)
	second = append(second, 0x20, 0, 0x0b)
	entry := func(body []byte) []byte {
		return append(wasmtest.ULEB(uint32(len(body))), body...)
	}
	moduleBytes := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(entry(first), entry(second))),
	)
	dm, err := wasm.DecodeModuleByteBacked(moduleBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasm.ValidateDecodedByteBackedModule(dm); err != nil {
		t.Fatal(err)
	}
	heap, err := CompileModuleWith(dm.Module, CompileOptions{Workers: 1, DeferCodeMapping: true})
	if err != nil {
		t.Fatal(err)
	}
	if heap.CodeImage != nil {
		defer heap.CodeImage.Close()
	}
	mapped, err := CompileModuleWith(dm.Module, CompileOptions{Workers: 1, DeferCodeMapping: true, MapDeferredCode: true})
	if err != nil {
		t.Fatal(err)
	}
	if mapped.CodeImage != nil {
		defer mapped.CodeImage.Close()
	}
	streaming, ok := mapped.CodeImage.(interface{ StreamingStaging() bool })
	if !ok || !streaming.StreamingStaging() {
		t.Skip("file-backed staging unavailable")
	}
	if len(mapped.Code)-mapped.Entry[1] <= 4*len(second) {
		t.Fatal("fixture did not exceed the mapped scratch estimate")
	}
	if !bytes.Equal(heap.Code, mapped.Code) {
		t.Fatal("mapped scratch changed the native image")
	}
	engine, err := coreruntime.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	memory, err := coreruntime.NewJobMemory(65536)
	if err != nil {
		t.Fatal(err)
	}
	defer memory.Close()
	arena, err := coreruntime.NewArena(4096)
	if err != nil {
		t.Fatal(err)
	}
	defer arena.Close()
	code, entryPoint, err := coreruntime.MapCode(mapped.Code)
	if err != nil {
		t.Fatal(err)
	}
	defer coreruntime.Unmap(code)
	args, result, trap := arena.Alloc(8), arena.Alloc(8), arena.Alloc(coreruntime.TrapBufferBytes)
	binary.LittleEndian.PutUint64(args, 7)
	if err := engine.Call(entryPoint+uintptr(mapped.Entry[1]), args, memory.LinearMemory(), trap, result); err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint64(result); uint32(got) != 7 {
		t.Fatalf("overflowed function returned %d, want 7", got)
	}
	binary.LittleEndian.PutUint64(args, 0)
	if err := engine.Call(entryPoint+uintptr(mapped.Entry[1]), args, memory.LinearMemory(), trap, result); err == nil {
		t.Fatal("overflowed function failed to trap on division by zero")
	}
}
