package wasm_test

import (
	"bytes"
	"reflect"
	"runtime"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func compactDataModule(count int) []byte {
	segments := make([][]byte, count)
	for i := range segments {
		switch i % 3 {
		case 0: // active on memory zero
			segments[i] = append([]byte{0, 0x41}, wasmtest.SLEB32(int32(i))...)
			segments[i] = append(segments[i], 0x0b, 1, byte(i))
		case 1: // passive, including empty payloads
			segments[i] = []byte{1, 0}
		case 2: // explicit memory index
			segments[i] = append([]byte{2, 0, 0x41}, wasmtest.SLEB32(int32(i))...)
			segments[i] = append(segments[i], 0x0b, 1, byte(i))
		}
	}
	return wasmtest.Module(
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(11, wasmtest.Vec(segments...)),
	)
}

func TestCompilerCompactDataMatchesOrdinaryDecode(t *testing.T) {
	threshold := 8
	if runtime.GOARCH == "riscv64" {
		threshold = 4096
	}
	for _, count := range []int{threshold - 1, threshold, 5000} {
		data := compactDataModule(count)
		ordinary, err := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{})
		if err != nil {
			t.Fatal(err)
		}
		var scratch wasm.CompilerDecodeScratch
		compact, err := scratch.DecodeForCompilation(data, wasm.ValidationFeatures{})
		if err != nil {
			t.Fatal(err)
		}
		if compact.NumDataSegments() != count || (compact.Data == nil) != (count >= threshold) {
			t.Fatalf("count %d: segments=%d, compact=%t", count, compact.NumDataSegments(), compact.Data == nil)
		}
		for i := range count {
			if got, want := compact.DataSegment(i), ordinary.DataSegment(i); !reflect.DeepEqual(got, want) {
				t.Fatalf("count %d segment %d: got %#v, want %#v", count, i, got, want)
			}
		}
		if err := wasm.ValidateModuleWithFeatures(compact, wasm.ValidationFeatures{}); err != nil {
			t.Fatalf("count %d: compact validation: %v", count, err)
		}
		if err := wasm.ValidateModuleWithFeatures(ordinary, wasm.ValidationFeatures{}); err != nil {
			t.Fatalf("count %d: ordinary validation: %v", count, err)
		}
		scratch.Reset()
	}
}

func TestCompilerCompactDataRejectsTruncatedLateSegment(t *testing.T) {
	data := compactDataModule(4096)
	data = bytes.Clone(data[:len(data)-1])
	var scratch wasm.CompilerDecodeScratch
	_, compactErr := scratch.DecodeForCompilation(data, wasm.ValidationFeatures{})
	_, ordinaryErr := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{})
	if compactErr == nil || ordinaryErr == nil || !reflect.DeepEqual(compactErr, ordinaryErr) {
		t.Fatalf("compact error %v, ordinary error %v", compactErr, ordinaryErr)
	}
}

func TestCompilerCompactDataRejectsInvalidLateOffset(t *testing.T) {
	// A late active segment has an offset of the wrong type.
	segments := make([][]byte, 4096)
	for i := range segments {
		segments[i] = []byte{1, 0}
	}
	segments[len(segments)-1] = []byte{0, 0x43, 0, 0, 0, 0, 0x0b, 0}
	data := wasmtest.Module(
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(11, wasmtest.Vec(segments...)),
	)
	var scratch wasm.CompilerDecodeScratch
	compact, err := scratch.DecodeForCompilation(data, wasm.ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	compactErr := wasm.ValidateModuleWithFeatures(compact, wasm.ValidationFeatures{})
	ordinaryErr := wasm.ValidateModuleWithFeatures(ordinary, wasm.ValidationFeatures{})
	if compactErr == nil || ordinaryErr == nil || compactErr.Error() != ordinaryErr.Error() {
		t.Fatalf("compact error %v, ordinary error %v", compactErr, ordinaryErr)
	}
}
