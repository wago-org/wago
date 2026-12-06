package wago

import (
	"reflect"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestGuardedGrowCallCapacityDoesNotChangeReachability(t *testing.T) {
	data := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(0), wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{1, 1, 2})),
		wasmtest.Section(10, wasmtest.Vec(
			wasmtest.Code([]byte{0x10, 1, 0x0b}),
			wasmtest.Code([]byte{0x41, 1, 0x40, 0, 0x0b}),
			wasmtest.Code([]byte{0x41, 0, 0x0b}),
		)),
	)
	m, err := wasm.DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	var analysis wasm.ValidatedModuleAnalysis
	if err = wasm.ValidateModuleWithAnalysis(m, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{}, &analysis); err != nil {
		t.Fatal(err)
	}
	for _, capacity := range []int{0, 1, 8} {
		if got, want := guardedMemoryGrowFunctions(m, &analysis, capacity), []bool{true, true, false}; !reflect.DeepEqual(got, want) {
			t.Fatalf("capacity %d: got %v, want %v", capacity, got, want)
		}
	}
	summary := shared.NewGrowCallSummary(m)
	summary.Record(0, 1)
	summary.Finish(m)
	if got, ok := summary.GrowingFunctions(m, &analysis); !ok || !reflect.DeepEqual(got, []bool{true, true, false}) {
		t.Fatalf("collected grow reachability = %v, available = %v", got, ok)
	}
}
