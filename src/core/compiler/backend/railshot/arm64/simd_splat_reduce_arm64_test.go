//go:build (darwin || linux || windows) && arm64

package arm64

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestUniformSIMDSplatLaneReduction(t *testing.T) {
	for _, test := range []struct {
		name              string
		typ               wasm.ValType
		splat, arithmetic uint32
		extract           uint32
		lane              byte
		constant, third   []byte
		input, expected   uint64
	}{
		{"wrapping i32", wasm.I32, 17, 174, 27, 2, []byte{0x41, 0x03}, nil, 0xffffffff, 2},
		{"wrapping i64", wasm.I64, 18, 213, 29, 1, []byte{0x42, 0x03}, nil, ^uint64(0), ^uint64(2)},
		{"f32 negative zero", wasm.F32, 19, 231, 31, 3,
			binary.LittleEndian.AppendUint32([]byte{0x43}, math.Float32bits(2)), nil, 0x80000000, 0x80000000},
		{"f64 subtract", wasm.F64, 20, 241, 33, 1,
			binary.LittleEndian.AppendUint64([]byte{0x44}, math.Float64bits(8)), nil, math.Float64bits(4), math.Float64bits(-4)},
		{"f32 repeated local multiply", wasm.F32, 19, 230, 31, 1, []byte{0x20, 0}, nil, 0x40000000, 0x40800000},
		{"f32 sqrt negative zero", wasm.F32, 19, 227, 31, 2, nil, nil, 0x80000000, 0x80000000},
		{"f32 unfused rounding", wasm.F32, 19, 261, 31, 2,
			binary.LittleEndian.AppendUint32([]byte{0x43}, 0x3f7ffffe),
			binary.LittleEndian.AppendUint32([]byte{0x43}, 0xbf800000), 0x3f800001, 0},
		{"i32 select first", wasm.I32, 17, 267, 27, 1, []byte{0x41, 2}, []byte{0x41, 0x7f}, 3, 3},
		{"i32 select second", wasm.I32, 17, 267, 27, 1, []byte{0x41, 2}, []byte{0x41, 0}, 3, 2},
		{"i32 mixed mask", wasm.I32, 17, 267, 27, 1, []byte{0x41, 2}, []byte{0x41, 1}, 3, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte{0, 0x20, 0}
			splat := func(op uint32) {
				body = append(body, 0xfd)
				body = append(body, wasmtest.ULEB(op)...)
			}
			splat(test.splat)
			if test.constant != nil {
				body = append(body, test.constant...)
				splat(test.splat)
			}
			if test.third != nil {
				body = append(body, test.third...)
				splat(test.splat)
			}
			splat(test.arithmetic)
			splat(test.extract)
			body = append(body, test.lane, 0x0b)
			data := wasmtest.Module(
				wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{test.typ}, []wasm.ValType{test.typ}))),
				wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
				wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
			)
			module, err := wasm.DecodeModule(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := wasm.ValidateModule(module); err != nil {
				t.Fatal(err)
			}
			for _, enabled := range []bool{false, true} {
				opts := CompileOptions{Optimizations: map[string]bool{"simd-superopt": enabled}}
				got, err := runArm64WrapperWithOptions(t, module, opts, test.input)
				if err != nil || got != test.expected {
					t.Fatalf("optimization enabled=%t: got %#x, %v, want %#x", enabled, got, err, test.expected)
				}
			}
		})
	}
}
