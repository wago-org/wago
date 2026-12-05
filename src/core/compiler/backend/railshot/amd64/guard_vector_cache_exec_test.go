//go:build linux && amd64 && (wago_guardpage || (!tinygo && !wago_target_tinygo && !wago_no_guardpage))

package amd64

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
	"golang.org/x/sys/cpu"
)

func TestGuardVectorCacheMatchesExplicitTraps(t *testing.T) {
	if !cpu.X86.HasSSSE3 {
		t.Skip("SSSE3 required")
	}
	old := guardVectorCacheEnabled
	guardVectorCacheEnabled = true
	defer func() { guardVectorCacheEnabled = old }()
	initial := make([]byte, 65536)
	for i := range initial {
		initial[i] = byte(i*17 + 3)
	}
	for _, rows := range []uint32{1, 2, 8} {
		for _, src := range []uint32{0, 1, 65520, 0xfffffffc} {
			m := absReduceModule(t, 8, false, false, src, 4096, rows, 0, 32)
			opts := CompileOptions{AMD64FeaturesSet: true, AMD64Features: shared.AMD64ModernBaseline}
			want, wantMem, wantErr := runMemAmd64WithOptions(t, m, opts, func(mem []byte) { copy(mem, initial) })
			opts.ElideBoundsChecks = true
			got, gotMem, gotErr := runGuardVectorMemory(t, m, opts, initial)
			var gotTrap, wantTrap *rt.TrapError
			trapsMatch := gotErr == nil && wantErr == nil || errors.As(gotErr, &gotTrap) && errors.As(wantErr, &wantTrap) && gotTrap.Code == wantTrap.Code
			if got != want || !bytes.Equal(gotMem, wantMem) || !trapsMatch {
				t.Fatalf("rows=%d src=%x got=%x/%v want=%x/%v", rows, src, got, gotErr, want, wantErr)
			}
		}
	}
}

func runGuardVectorMemory(t *testing.T, m *wasm.Module, opts CompileOptions, initial []byte) (uint64, []byte, error) {
	t.Helper()
	var stats ModuleStats
	opts.Stats = optionalTestStats(&stats)
	cm, err := CompileModuleWith(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if diagnosticsEnabled && stats.Funcs[0].Peephole["abs-reduce-loop-vector"] == 0 {
		t.Fatal("vector loop not emitted")
	}
	if err = rt.InstallGuardTrapHandler(); err != nil {
		t.Fatal(err)
	}
	eng, err := rt.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	jm, err := rt.NewJobMemoryGuarded(65536, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer jm.Close()
	copy(jm.LinearMemory(), initial)
	ar, err := rt.NewArena(4096)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	code, entry, err := rt.MapCode(cm.Code)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Unmap(code)
	args, results, trap := ar.Alloc(8), ar.Alloc(8), ar.Alloc(rt.TrapBufferBytes)
	err = eng.CallGuarded(entry+uintptr(cm.Entry[0]), args, jm.LinMemBase(), trap, results, jm)
	return binary.LittleEndian.Uint64(results), append([]byte(nil), jm.LinearMemory()...), err
}
