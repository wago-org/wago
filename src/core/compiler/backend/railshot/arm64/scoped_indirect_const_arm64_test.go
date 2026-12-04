//go:build arm64

package arm64

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func scopedIndirectConstFixture(t testing.TB) *wasm.Module {
	i32 := []wasm.ValType{wasm.I32}
	caller := []byte{
		1, 65, 0x7f, // 65 i32 locals keep this on the wide scoped-lease path.
		0x41, 17, 0x21, 2, // counter = 17
		0x03, 0x40, // loop
		0x20, 0, 0x41, 0xed, 0x9c, 0x65, 0x6c, // n = n*1664525
		0x41, 0xdf, 0xbd, 0xf3, 0xe3, 0x03, 0x6a, 0x21, 0, // +1013904223
		0x20, 1, 0x20, 0, 0x41, 7, 0x6e, // accumulator + n/7
		0x41, 0, 0x11, 0, 0, // call_indirect type 0, table 0
		0x6a, 0x21, 1,
		0x20, 2, 0x41, 1, 0x6b, 0x22, 2, 0x0d, 0, // counter--, continue
		0x0b,
		0x20, 1, 0x0b,
	}
	callerCode := append(wasmtest.ULEB(uint32(len(caller))), caller...)
	raw := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(i32, i32))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0}, []byte{0}, []byte{0}, []byte{0})),
		wasmtest.Section(4, wasmtest.Vec([]byte{0x70, 0, 3})),
		wasmtest.Section(9, wasmtest.Vec([]byte{0, 0x41, 0, 0x0b, 3, 1, 2, 3})),
		wasmtest.Section(10, wasmtest.Vec(
			callerCode,
			wasmtest.Code([]byte{0x20, 0, 0x41, 1, 0x6a, 0x0b}),
			wasmtest.Code([]byte{0x20, 0, 0x41, 2, 0x6a, 0x0b}),
			wasmtest.Code([]byte{0x20, 0, 0x41, 3, 0x6a, 0x0b}),
		)),
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasm.ValidateModule(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestScopedIndirectCallMagicConstAdmission(t *testing.T) {
	requireCompilerDiagnostics(t)
	m := scopedIndirectConstFixture(t)
	stats := &ModuleStats{}
	opts := CompileOptions{
		Stats:                stats,
		OptimizationSnapshot: CurrentOptKnobSnapshot(),
		OptimizationDeltas: map[string]bool{
			"inline":                false,
			"loop-int-const":        true,
			"scoped-loop-int-const": true,
			"magic-div":             true,
			"immutable-table":       true,
			"immutable-table-type":  true,
			"reg-abi":               true,
			"stack-reg":             true,
		},
	}
	selection, err := optimizationBindings.ResolveSnapshot(nil, opts.OptimizationSnapshot, opts.OptimizationDeltas)
	if err != nil {
		t.Fatal(err)
	}
	policy := shared.DefaultCodegenPolicy(selection)
	hints, sidecar, _, err := computeModuleHintsWithPolicy(m, 0, 0, policy, false)
	if err != nil {
		t.Fatal(err)
	}
	if view := sidecar.viewAt(hints[0], 0); view.loopIntConstCount == 0 {
		t.Fatalf("fixture did not discover its magic divisor constant: flags=%x body=%x", hints[0].flags, m.Code[0].BodyBytes)
	}
	if table := computeImmutableTableHint(m, hints, policy); !table.preparedLocal {
		t.Fatal("fixture table did not retain the immutable prepared-table proof")
	}
	cm, err := CompileModuleWith(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if got := stats.Funcs[0].Peephole["immutable-local-call-preserve-pins"]; got == 0 {
		t.Fatal("fixture did not lower through the pin-preserving call_indirect path")
	}
	if got := stats.Funcs[0].Peephole["scoped-loop-int-const"]; got == 0 {
		t.Fatal("pin-preserving call_indirect loop did not lease its magic divisor constant")
	}
	if got := stats.Funcs[0].Peephole["magic-loop-int-const"]; got == 0 {
		t.Fatal("leased reciprocal was not consumed by magic division")
	}
}

func TestScopedIndirectCallMagicConstRequiresPreservingPrivateTargets(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, tc := range []struct {
		name   string
		mutate func(*wasm.Module)
	}{
		{
			name: "declared target local",
			mutate: func(m *wasm.Module) {
				m.Code[2].Locals.Runs = []wasm.LocalRun{{Count: 1, Type: wasm.I32}}
				m.Code[2].LocalDeclBytes = 3
			},
		},
		{
			name: "exported table",
			mutate: func(m *wasm.Module) {
				m.Exports = append(m.Exports, wasm.Export{Name: "table", Index: wasm.ExternIdx{Kind: wasm.ExternTable, Index: 0}})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := scopedIndirectConstFixture(t)
			tc.mutate(m)
			stats := &ModuleStats{}
			cm, err := CompileModuleWith(m, CompileOptions{
				Stats:                stats,
				OptimizationSnapshot: CurrentOptKnobSnapshot(),
				OptimizationDeltas: map[string]bool{
					"inline":                false,
					"loop-int-const":        true,
					"scoped-loop-int-const": true,
					"magic-div":             true,
					"immutable-table":       true,
					"immutable-table-type":  true,
					"reg-abi":               true,
					"stack-reg":             true,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer cm.CodeImage.Close()
			if got := stats.Funcs[0].Peephole["immutable-local-call-preserve-pins"]; got != 0 {
				t.Fatalf("unsafe target set preserved pins %d times", got)
			}
			if got := stats.Funcs[0].Peephole["scoped-loop-int-const"]; got != 0 {
				t.Fatalf("unsafe calling loop leased constants %d times", got)
			}
		})
	}
}
