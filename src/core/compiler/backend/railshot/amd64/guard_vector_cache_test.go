//go:build linux && amd64

package amd64

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
	"golang.org/x/sys/cpu"
)

func TestGuardVectorCacheSelectsProvedLoops(t *testing.T) {
	abs := absReduceModule(t, 8, false, false, 0, 4096, 8, 0, 32)
	loop := []byte{0x20, 0, 0x20, 1, 0x6a, 0x20, 2, 0x20, 1, 0x6a, 0x28, 2, 0, 0x22, 4, 0x41, 3, 0x6a, 0x20, 4, 0x20, 4, 0x41, 9, 0x4a, 0x1b, 0x36, 2, 0, 0x20, 1, 0x41, 4, 0x6a, 0x22, 1, 0x20, 3, 0x47, 0x0d, 0, 0x0b}
	body := append([]byte{1, 1, 0x7f, 0x03, 0x40}, loop...)
	body = append(body, 0x20, 4, 0x0b)
	integer := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
	for name, m := range map[string]*wasm.Module{"absolute-difference": abs, "integer-map": integer} {
		t.Run(name, func(t *testing.T) {
			hints := make([]funcHints, len(m.Code))
			hints[0].flags.set(hintHasLoop)
			classifier := wasm.NewModuleInstructionClassifier(m, true)
			if !moduleNeedsGuardVectorCache(m, hints, classifier, shared.AMD64ModernBaseline) {
				t.Fatal("proved vector loop not selected")
			}
			if moduleNeedsGuardVectorCache(m, hints, classifier, 0) {
				t.Fatal("selected without SIMD features")
			}
			m.Memories[0].Shared = true
			if moduleNeedsGuardVectorCache(m, hints, classifier, shared.AMD64ModernBaseline) {
				t.Fatal("selected shared memory")
			}
			m.Memories[0].Shared = false
			hints[0].flags.set(hintModuleEH)
			if moduleNeedsGuardVectorCache(m, hints, classifier, shared.AMD64ModernBaseline) {
				t.Fatal("selected exception-handling module")
			}
		})
	}
}

func TestGuardVectorCacheAcrossInternalCall(t *testing.T) {
	if !cpu.X86.HasSSSE3 {
		t.Skip("SSSE3 required")
	}
	old := guardVectorCacheEnabled
	defer func() { guardVectorCacheEnabled = old }()
	kernel := absReduceModule(t, 8, false, false, 0, 4096, 8, 0, 32)
	callee := append([]byte{1, 9, 0x7f}, kernel.Code[0].BodyBytes...)
	entry := func(body []byte) []byte { return append(wasmtest.ULEB(uint32(len(body))), body...) }
	data := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("f", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(entry([]byte{0, 0x10, 1, 0x0b}), entry(callee))),
	)
	m, err := wasm.DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	opts := CompileOptions{ElideBoundsChecks: true, AMD64FeaturesSet: true, AMD64Features: shared.AMD64ModernBaseline}
	setup := func(mem []byte) {
		for i := range mem {
			mem[i] = byte(i*17 + 3)
		}
	}
	for _, workers := range []int{1, 2} {
		opts.Workers = workers
		guardVectorCacheEnabled = false
		want, wantMem, wantErr := runMemAmd64WithOptions(t, m, opts, setup)
		guardVectorCacheEnabled = true
		got, gotMem, gotErr := runMemAmd64WithOptions(t, m, opts, setup)
		if got != want || !bytes.Equal(gotMem, wantMem) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
			t.Fatalf("workers=%d result=%x/%v want=%x/%v", workers, got, gotErr, want, wantErr)
		}
	}
}

func TestGuardVectorCacheEmitsAbsLoop(t *testing.T) {
	requireCompilerDiagnostics(t)
	if profileEnabled {
		t.Skip("vector lowering is disabled during source profiling")
	}
	old := guardVectorCacheEnabled
	defer func() { guardVectorCacheEnabled = old }()
	m := absReduceModule(t, 8, false, false, 0, 4096, 8, 0, 32)
	for _, enabled := range []bool{false, true} {
		guardVectorCacheEnabled = enabled
		var stats ModuleStats
		cm, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true, AMD64FeaturesSet: true, AMD64Features: shared.AMD64ModernBaseline, Stats: &stats})
		if err != nil {
			t.Fatal(err)
		}
		cm.CodeImage.Close()
		if hit := stats.Funcs[0].Peephole["abs-reduce-loop-vector"] != 0; hit != enabled {
			t.Fatalf("enabled=%t hit=%t", enabled, hit)
		}
	}
}
