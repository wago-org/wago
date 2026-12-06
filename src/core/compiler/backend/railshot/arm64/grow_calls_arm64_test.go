//go:build arm64

package arm64

import (
	"reflect"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestHintScanCollectsGrowCalls(t *testing.T) {
	data := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0), wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{1, 1, 2})),
		wasmtest.Section(10, wasmtest.Vec(
			wasmtest.Code([]byte{0x10, 1, 0x0b}),
			wasmtest.Code([]byte{0x41, 1, 0x40, 0, 0x0b}),
			wasmtest.Code([]byte{0x10, 3, 0x0b}),
			wasmtest.Code([]byte{0x10, 2, 0x0b}),
		)),
	)
	m, err := wasm.DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	var analysis wasm.ValidatedModuleAnalysis
	if err := wasm.ValidateModuleWithAnalysis(m, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
		t.Fatal(err)
	}
	summary := shared.NewGrowCallSummary(m)
	if _, _, _, err := computeModuleHintsWithGrowCalls(m, m.GlobalCount(), m.ImportedFuncCount(), 1, currentCodegenPolicy(), false, summary); err != nil {
		t.Fatal(err)
	}
	if got, ok := summary.GrowingFunctions(m, &analysis); !ok || !reflect.DeepEqual(got, []bool{true, true, false, false}) {
		t.Fatalf("hint scan reachability = %v, available = %v", got, ok)
	}
}
