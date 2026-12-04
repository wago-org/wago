//go:build (linux || darwin) && arm64

package arm64

import (
	"encoding/binary"
	"math"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/arm64spike"
)

// TestPortedExecInternal tries to EXECUTE the ported backend's register-ABI
// internal entry (args in X0..X7, result X0) via the spike trampoline. For a
// leaf function with no linear memory this should need no basedata setup.
func TestPortedExecInternal(t *testing.T) {
	i32 := []wasm.ValType{wasm.I32}
	cases := []struct {
		name   string
		in     []wasm.ValType
		body   []byte
		a0, a1 uintptr
		want   uintptr
	}{
		{"add", []wasm.ValType{wasm.I32, wasm.I32}, []byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b}, 40, 2, 42},
		{"sub", []wasm.ValType{wasm.I32, wasm.I32}, []byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x6b, 0x0b}, 100, 58, 42},
		{"mul", []wasm.ValType{wasm.I32, wasm.I32}, []byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x6c, 0x0b}, 6, 7, 42},
		{
			"fib", i32,
			[]byte{
				0x01, 0x03, 0x7f,
				0x41, 0x00, 0x21, 0x01, 0x41, 0x01, 0x21, 0x02, 0x41, 0x00, 0x21, 0x03,
				0x02, 0x40, 0x03, 0x40,
				0x20, 0x03, 0x20, 0x00, 0x4e, 0x0d, 0x01,
				0x20, 0x01, 0x20, 0x02, 0x6a, 0x20, 0x02, 0x21, 0x01, 0x21, 0x02,
				0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03,
				0x0c, 0x00, 0x0b, 0x0b, 0x20, 0x01, 0x0b,
			}, 10, 0, 55,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := i32
			m := mod1(t, tc.in, out, tc.body)
			cm, err := CompileModule(m)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			mem, err := arm64spike.MapExec(cm.Code)
			if err != nil {
				t.Fatalf("map: %v", err)
			}
			internal := cm.InternalEntry[0]
			entry := uintptr(unsafe.Pointer(&mem[internal]))
			got := arm64spike.Call2(entry, tc.a0, tc.a1)
			// result is in X0; mask to i32 since upper bits may hold the wide reg
			if uint32(got) != uint32(tc.want) {
				t.Fatalf("%s(%d,%d) = %d, want %d (raw %#x)", tc.name, tc.a0, tc.a1, uint32(got), tc.want, got)
			}
		})
	}
}

func TestArm64I64NarrowSignExtensions(t *testing.T) {
	i64 := []wasm.ValType{wasm.I64}
	for _, tc := range []struct {
		name string
		op   byte
		in   uint64
		want uint64
	}{
		{"extend8_s", 0xc2, 0xff, ^uint64(0)},
		{"extend16_s", 0xc3, 0x8000, 0xffffffffffff8000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mod1(t, i64, i64, []byte{0x00, 0x20, 0x00, tc.op, 0x0b})
			got := uint64(runArm64Internal2(t, m, uintptr(tc.in), 0))
			if got != tc.want {
				t.Fatalf("%s(%#x) = %#x, want %#x", tc.name, tc.in, got, tc.want)
			}
		})
	}
}

func TestArm64WrappedNarrowSignExtensions(t *testing.T) {
	i32 := []wasm.ValType{wasm.I32}
	for _, width := range []struct {
		op   byte
		arg  uint64
		want uint64
	}{{0xc2, 0x1_1234_0080, 0xffff_ff80}, {0xc3, 0x1_1234_8000, 0xffff_8000}} {
		for _, extend := range []byte{0xac, 0xad} {
			body := []byte{0, 0x20, 0, extend, width.op, 0xa7, 0x0b}
			m := mod1(t, i32, i32, body)
			got, err := runArm64Wrapper(t, m, width.arg)
			if err != nil || got != width.want {
				t.Fatalf("extension %#x, width %#x: got %#x, %v, want %#x", extend, width.op, got, err, width.want)
			}
		}
	}
}

func TestArm64UnsignedDivRemSum(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, width := range []struct {
		val                wasm.ValType
		constant, div, rem byte
		add                byte
		input              uint64
	}{
		{wasm.I32, 0x41, 0x6e, 0x70, 0x6a, 0xffff_ffff},
		{wasm.I64, 0x42, 0x80, 0x82, 0x7c, 0xffff_ffff_ffff_ffff},
	} {
		for _, swap := range []bool{false, true} {
			left, right := width.div, width.rem
			if swap {
				left, right = right, left
			}
			body := []byte{0, 0x20, 0, width.constant, 7, left, 0x20, 0, width.constant, 7, right, width.add, 0x0b}
			m := mod1(t, []wasm.ValType{width.val}, []wasm.ValType{width.val}, body)
			var stats ModuleStats
			opts := CompileOptions{Stats: &stats}
			got, err := runArm64WrapperWithOptions(t, m, opts, width.input)
			if want := width.input/7 + width.input%7; err != nil || got != want {
				t.Fatalf("%v swap=%t: got %#x, %v, want %#x", width.val, swap, got, err, want)
			}
			if hits := stats.Funcs[0].Peephole["unsigned-div-rem-sum"]; hits != 1 {
				t.Fatalf("%v swap=%t: quotient and remainder fusion count = %d, want 1", width.val, swap, hits)
			}
		}
	}
}

func TestArm64UnsignedSqrtSquareRoundtrip(t *testing.T) {
	for _, second := range []byte{0, 1} {
		body := []byte{0, 0x20, 0, 0xb8, 0x20, second, 0xb8, 0xa2, 0x9f, 0xab, 0x0b}
		module := mod1(t, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
		for _, input := range []uint32{0, 1, 7, 1<<26 - 1, 1 << 26, 1<<26 + 1, 0x8000_0001, 0xffff_ffff} {
			var stats ModuleStats
			opts := CompileOptions{}
			if diagnosticsEnabled {
				opts.Stats = &stats
			}
			got, err := runArm64WrapperWithOptions(t, module, opts, 1<<32|uint64(input), 16)
			want := uint64(input)
			if second != 0 {
				want = uint64(math.Sqrt(float64(input) * 16))
			}
			if err != nil || got != want {
				t.Fatalf("input=%#x second=%d: got %#x, %v, want %#x", input, second, got, err, want)
			}
			if diagnosticsEnabled && (stats.Funcs[0].Peephole["u32-f64-sqrt-square"] == 1) != (second == 0) {
				t.Fatalf("second=%d peepholes=%v", second, stats.Funcs[0].Peephole)
			}
		}
	}
}

func TestArm64ExactUnsignedScale(t *testing.T) {
	requireCompilerDiagnostics(t)
	for _, tc := range []struct {
		scale    float64
		fused    bool
		shiftAdd bool
	}{
		{3.25, true, false},
		{1, true, false},
		{0x1.fffffp-1, true, false},
		{0x1.ffffffp-1, false, false},
		{-3.25, false, false},
		{math.SmallestNonzeroFloat64, false, false},
		{math.NaN(), false, false},
	} {
		for _, op := range []byte{6, 7} {
			body := []byte{0, 0x20, 0, 0xb8, 0x44}
			body = binary.LittleEndian.AppendUint64(body, math.Float64bits(tc.scale))
			body = append(body, 0xa2, 0xfc, op, 0x0b)
			module := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I64}, body)
			for _, input := range []uint32{0, 1, 7, 0x8000_0000, 0xffff_ffff} {
				var stats ModuleStats
				got, err := runArm64WrapperWithOptions(t, module, CompileOptions{Stats: &stats}, 1<<32|uint64(input))
				var want uint64
				if value := float64(input) * tc.scale; !math.IsNaN(value) && (op == 6 || value >= 0) {
					want = uint64(int64(value))
				}
				if err != nil || got != want {
					t.Fatalf("%d * %g, sat opcode %d: got %#x, %v, want %#x", input, tc.scale, op, got, err, want)
				}
				if fused := stats.Funcs[0].Peephole["exact-u32-f64-scale"] == 1; fused != tc.fused {
					t.Fatalf("scale %g fused = %t, want %t", tc.scale, fused, tc.fused)
				}
				if shiftAdd := stats.Funcs[0].Peephole["exact-u32-f64-scale-shift-add"] == 1; shiftAdd != tc.shiftAdd {
					t.Fatalf("scale %g shift-add = %t, want %t", tc.scale, shiftAdd, tc.shiftAdd)
				}
			}
		}
	}
}

func TestArm64ExactUnsignedScaleShiftAdd(t *testing.T) {
	requireCompilerDiagnostics(t)
	body := []byte{0, 0x20, 0, 0x41, 1, 0x6a, 0xb8, 0x44}
	body = binary.LittleEndian.AppendUint64(body, math.Float64bits(3.25))
	body = append(body, 0xa2, 0xfc, 6, 0x0b)
	module := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I64}, body)
	for _, input := range []uint32{0, 1, 7, 0x7fff_ffff, 0xffff_ffff} {
		var stats ModuleStats
		got, err := runArm64WrapperWithOptions(t, module, CompileOptions{Stats: &stats}, uint64(input))
		want := uint64(float64(input+1) * 3.25)
		if err != nil || got != want {
			t.Fatalf("(%d+1)*3.25: got %#x, %v, want %#x", input, got, err, want)
		}
		if hits := stats.Funcs[0].Peephole["exact-u32-f64-scale-shift-add"]; hits != 1 {
			t.Fatalf("input %d: shift-add hits=%d want=1; peeps=%v", input, hits, stats.Funcs[0].Peephole)
		}
	}
}
