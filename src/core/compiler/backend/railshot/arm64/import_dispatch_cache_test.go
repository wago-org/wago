//go:build arm64

package arm64

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestImportDispatchCacheSelection(t *testing.T) {
	requireCompilerDiagnostics(t)
	body := []byte{0, 0x03, 0x40, 0x20, 1, 0x10, 0, 0x10, 1, 0x21, 1, 0x20, 0, 0x41, 1, 0x6b, 0x22, 0, 0x0d, 0, 0x0b, 0x20, 1, 0x0b}
	raw := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}), wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(2, []byte{2, 3, 'e', 'n', 'v', 1, 'a', 0, 0, 3, 'e', 'n', 'v', 1, 'b', 0, 0}),
		wasmtest.Section(3, wasmtest.Vec([]byte{1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 2))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = wasm.ValidateModule(m); err != nil {
		t.Fatal(err)
	}
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{SyncHostCalls: true, Stats: &stats, ImportBindings: []ImportBinding{{Dynamic: true, ImportIndex: 0}, {Dynamic: true, ImportIndex: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if stats.Funcs[0].Peephole["import-dispatch-cache"] != 1 {
		t.Fatal("dispatch cache absent")
	}
}

func TestImportDispatchCachePreservesSavedHostPins(t *testing.T) {
	requireCompilerDiagnostics(t)
	body := []byte{0, 0x03, 0x40, 0x20, 1, 0x10, 0, 0x21, 1, 0x20, 0, 0x41, 1, 0x6b, 0x22, 0, 0x0d, 0, 0x0b, 0x20, 1, 0x0b}
	raw := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}), wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(2, []byte{1, 3, 'e', 'n', 'v', 1, 'a', 0, 0}),
		wasmtest.Section(3, wasmtest.Vec([]byte{1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = wasm.ValidateModule(m); err != nil {
		t.Fatal(err)
	}
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{SyncHostCalls: true, Stats: &stats, ImportBindings: []ImportBinding{{Dynamic: true, ImportIndex: 0}}})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if stats.Funcs[0].Peephole["import-dispatch-cache"] != 1 {
		t.Fatal("dispatch cache absent")
	}
	if got := stats.Funcs[0].Peephole["call-local-store"]; got != 0 {
		t.Fatalf("saved host registers produced %d local stores", got)
	}
}

func TestCompactNativeImportVariantBranchTarget(t *testing.T) {
	if profileEnabled || nativeCompactionDisabled {
		t.Skip("test requires compact native code with guarded import specialization")
	}
	t.Setenv("WAGO_ARM64_NATIVE_IMPORT_TARGET_CACHE", "1")
	t.Setenv("WAGO_ARM64_NATIVE_IMPORT_VARIANT", "1")
	i32 := []wasm.ValType{wasm.I32}
	step := append(append(wasmtest.Name("env"), wasmtest.Name("step")...), 0, 0)
	body := []byte{
		1, 2, 0x7f, // Two i32 locals.
		0x03, 0x40, // loop
		0x20, 2, 0x20, 1, 0x10, 0,
		0x20, 1, 0x41, 3, 0x6a, 0x10, 1,
		0x6a, 0x6a, 0x21, 2,
		0x20, 1, 0x41, 1, 0x6a, 0x22, 1,
		0x20, 0, 0x49, 0x0d, 0,
		0x0b, 0x20, 2, 0x0b,
	}
	raw := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(i32, i32))),
		wasmtest.Section(2, wasmtest.Vec(step, step)),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 2))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasm.ValidateModule(m); err != nil {
		t.Fatal(err)
	}
	cm, err := CompileModuleWith(m, CompileOptions{
		CompactNative: true, SyncHostCalls: true, Workers: 1,
		ImportBindings: []ImportBinding{{Dynamic: true, ImportIndex: 0}, {Dynamic: true, ImportIndex: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()

	// The router follows the two dispatch loads and the native-leaf tag test.
	router := cm.InternalEntry[0] + 3*4
	word := binary.LittleEndian.Uint32(cm.Code[router:])
	if word&^(0x7ffff<<5) != 0xb5000011 { // CBNZ X17
		t.Fatalf("native import router at %#x has instruction %#08x", router, word)
	}
	target, ok := decodeBranchTarget(router, word)
	var prologue a64.Asm
	prologue.StpPre(FP, LR, SP, -16)
	if !ok || target <= router+4 || target+len(prologue.B) > len(cm.Code) ||
		!bytes.Equal(cm.Code[target:target+len(prologue.B)], prologue.B) {
		t.Fatalf("native import router at %#x misses fast prologue at target %#x", router, target)
	}
}
