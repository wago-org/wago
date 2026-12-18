// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (amd64 || arm64) && !tinygo

package wago_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	wago "github.com/wago-org/wago/src/wago"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func simdRawCode(body []byte) []byte {
	return append(wasmtest.ULEB(uint32(len(body))), body...)
}

func simdLocalGet(b *bytes.Buffer, idx uint32) {
	b.WriteByte(0x20)
	b.Write(wasmtest.ULEB(idx))
}

func simdLocalSet(b *bytes.Buffer, idx uint32) {
	b.WriteByte(0x21)
	b.Write(wasmtest.ULEB(idx))
}

func simdLocalTee(b *bytes.Buffer, idx uint32) {
	b.WriteByte(0x22)
	b.Write(wasmtest.ULEB(idx))
}

func simdSLEB64(b *bytes.Buffer, v int64) {
	for {
		byteVal := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && byteVal&0x40 == 0) || (v == -1 && byteVal&0x40 != 0) {
			b.WriteByte(byteVal)
			return
		}
		b.WriteByte(byteVal | 0x80)
	}
}

func simdI32Const(b *bytes.Buffer, v int32) {
	b.WriteByte(0x41)
	simdSLEB64(b, int64(v))
}

func simdF64Const(b *bytes.Buffer, v float64) {
	b.WriteByte(0x44)
	var raw [8]byte
	binary.LittleEndian.PutUint64(raw[:], math.Float64bits(v))
	b.Write(raw[:])
}

func simdMemOp(b *bytes.Buffer, op byte, align, offset uint32) {
	b.WriteByte(op)
	b.Write(wasmtest.ULEB(align))
	b.Write(wasmtest.ULEB(offset))
}

func simdBuildModule(params, results []wasm.ValType, body []byte, pages uint32) []byte {
	// Pad function body to >= 96 bytes and include a trivial fallthrough br_table
	// after the loop so RailIR compiles every test loop under default compiler
	// settings (without deferring small kernels to Level 1).
	padded := make([]byte, 0, max(len(body)+16, 112))
	padded = append(padded, body[:len(body)-1]...)
	// block $b1 { block $b0 { local.get 0; br_table 0 1 } } (always falls through)
	padded = append(padded,
		0x02, 0x40, // block
		0x02, 0x40, // block
		0x20, 0x00, // local.get 0
		0x0e, 0x01, 0x00, 0x01, // br_table [0] default=1
		0x0b, // end
		0x0b, // end
	)
	for len(padded) < 111 {
		padded = append(padded, 0x01) // nop
	}
	padded = append(padded, 0x0b) // end
	memEntry := append([]byte{0x00}, wasmtest.ULEB(pages)...)
	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(params, results))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec(memEntry)),
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("memory", 2, 0),
			wasmtest.ExportEntry("run", 0, 0),
		)),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(padded))),
	)
}

func simdCompileAndInstantiate(t *testing.T, wasmBytes []byte) *wago.Instance {
	t.Helper()
	mod, err := wago.Compile(nil, wasmBytes)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	return inst
}

// TestSIMDArrayF64SubDivConstLHS reproduces the AMD64 f64x2 DAG register-reuse
// miscompile where a dying RHS operand's XMM register was pushed to the free
// pool and immediately popped as dst for non-commutative SUBPD/DIVPD, causing
// dst to overwrite RHS before reading it (computing x - x or x / x).
func TestSIMDArrayF64SubDivConstLHS(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   byte // 0xa1=f64.sub, 0xa3=f64.div
		calc func(lhs, rhs float64) float64
	}{
		{"sub", 0xa1, func(a, b float64) float64 { return a - b }},
		{"div", 0xa3, func(a, b float64) float64 { return a / b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// func run(dst: i32, src: i32, limit: i32)
			// local j: i32 (idx 3)
			// loop:
			//   f64.store(dst + j, 42.0 <op> f64.load(src + j))
			//   j = j + 8
			//   br_if 0 (j != limit)
			var body bytes.Buffer
			body.Write(wasmtest.ULEB(1))
			body.Write(wasmtest.ULEB(1))
			body.WriteByte(0x7f) // local 3: j (i32)

			body.WriteByte(0x03)
			body.WriteByte(0x40)
			simdLocalGet(&body, 0)
			simdLocalGet(&body, 3)
			body.WriteByte(0x6a) // dst + j
			simdF64Const(&body, 42.0)
			simdLocalGet(&body, 1)
			simdLocalGet(&body, 3)
			body.WriteByte(0x6a) // src + j
			simdMemOp(&body, 0x2b, 3, 0)
			body.WriteByte(tc.op)
			simdMemOp(&body, 0x39, 3, 0)

			simdLocalGet(&body, 3)
			simdI32Const(&body, 8)
			body.WriteByte(0x6a)
			simdLocalTee(&body, 3)
			simdLocalGet(&body, 2)
			body.WriteByte(0x47) // i32.ne
			body.WriteByte(0x0d)
			body.WriteByte(0x00)
			body.WriteByte(0x0b)
			body.WriteByte(0x0b)

			inst := simdCompileAndInstantiate(t, simdBuildModule(
				[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
			))
			mem := inst.Memory().UnsafeBytes()

			const n = 9
			const dstOff = 0
			const srcOff = 256
			for i := 0; i < n; i++ {
				v := float64(i + 2)
				binary.LittleEndian.PutUint64(mem[srcOff+i*8:], math.Float64bits(v))
				binary.LittleEndian.PutUint64(mem[dstOff+i*8:], math.Float64bits(-1.0))
			}

			if _, err := inst.Invoke("run", wago.I32(dstOff), wago.I32(srcOff), wago.I32(n*8)); err != nil {
				t.Fatalf("invoke: %v", err)
			}
			for i := 0; i < n; i++ {
				got := math.Float64frombits(binary.LittleEndian.Uint64(mem[dstOff+i*8:]))
				want := tc.calc(42.0, float64(i+2))
				if math.Float64bits(got) != math.Float64bits(want) {
					t.Fatalf("elem %d: got %v (%#x), want %v (%#x)",
						i, got, math.Float64bits(got), want, math.Float64bits(want))
				}
			}
		})
	}
}

// TestSIMDArrayF64SubLiveLHS tests dst[i] = (a[i] + 1.0) + (a[i] - b[i]),
// where LHS a[i] stays live while RHS b[i] dies at the subtraction.
func TestSIMDArrayF64SubLiveLHS(t *testing.T) {
	// params: dst(0), a(1), b(2), limit(3); local j(4), av(5: f64)
	var body bytes.Buffer
	body.Write(wasmtest.ULEB(2))
	body.Write(wasmtest.ULEB(1))
	body.WriteByte(0x7f) // local 4: j (i32)
	body.Write(wasmtest.ULEB(1))
	body.WriteByte(0x7c) // local 5: av (f64)

	body.WriteByte(0x03)
	body.WriteByte(0x40)
	// av = a[j]
	simdLocalGet(&body, 1)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x2b, 3, 0)
	simdLocalSet(&body, 5)
	// dst[j] = (av - b[j]) + (av + 1.0)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdLocalGet(&body, 5)
	simdLocalGet(&body, 2)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x2b, 3, 0)
	body.WriteByte(0xa1) // av - b[j]
	simdLocalGet(&body, 5)
	simdF64Const(&body, 1.0)
	body.WriteByte(0xa0) // av + 1.0
	body.WriteByte(0xa0) // +
	simdMemOp(&body, 0x39, 3, 0)

	simdLocalGet(&body, 4)
	simdI32Const(&body, 8)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 4)
	simdLocalGet(&body, 3)
	body.WriteByte(0x47)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)
	body.WriteByte(0x0b)

	inst := simdCompileAndInstantiate(t, simdBuildModule(
		[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
	))
	mem := inst.Memory().UnsafeBytes()

	const n = 13
	const dstOff, aOff, bOff = 0, 256, 512
	for i := 0; i < n; i++ {
		av := float64(10 + i*3)
		bv := float64(1 + i)
		binary.LittleEndian.PutUint64(mem[aOff+i*8:], math.Float64bits(av))
		binary.LittleEndian.PutUint64(mem[bOff+i*8:], math.Float64bits(bv))
	}
	if _, err := inst.Invoke("run", wago.I32(dstOff), wago.I32(aOff), wago.I32(bOff), wago.I32(n*8)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for i := 0; i < n; i++ {
		av := float64(10 + i*3)
		bv := float64(1 + i)
		want := (av - bv) + (av + 1.0)
		got := math.Float64frombits(binary.LittleEndian.Uint64(mem[dstOff+i*8:]))
		if math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("elem %d: got %v, want %v", i, got, want)
		}
	}
}

// TestSIMDArrayUnsignedLtUTripCountWrap checks that bottom-tested i32.lt_u
// loops do not wrap (limit - j) when initial j >= limit.
func TestSIMDArrayUnsignedLtUTripCountWrap(t *testing.T) {
	// params: dstBase(0), srcBase(1), jInit(2), limit(3)
	// loop:
	//   f64.store(dstBase + j, f64.load(srcBase + j) + 1.0)
	//   j = j + 8
	//   br_if 0 (j <u limit)
	var body bytes.Buffer
	body.Write(wasmtest.ULEB(0)) // no extra locals; mutate param 2 (j)

	body.WriteByte(0x03)
	body.WriteByte(0x40)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 2)
	body.WriteByte(0x6a)
	simdLocalGet(&body, 1)
	simdLocalGet(&body, 2)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x2b, 3, 0)
	simdF64Const(&body, 1.0)
	body.WriteByte(0xa0)
	simdMemOp(&body, 0x39, 3, 0)

	simdLocalGet(&body, 2)
	simdI32Const(&body, 8)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 2)
	simdLocalGet(&body, 3)
	body.WriteByte(0x49) // i32.lt_u
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)
	body.WriteByte(0x0b)

	inst := simdCompileAndInstantiate(t, simdBuildModule(
		[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
	))
	mem := inst.Memory().UnsafeBytes()

	cases := []struct {
		name    string
		dstBase uint32
		srcBase uint32
		jInit   uint32
		limit   uint32
		dstAddr int
		srcAddr int
	}{
		// jInit > limit with wrapping dstBase so dstStart = 64 (in bounds, doesn't wrap on 32-bit addr!).
		// Scalar loop runs EXACTLY 1 iteration (j=0xFFFFFFE0 -> jNext=0xFFFFFFE8 <u 64 is false!).
		// Buggy rem = uint32(64 - 0xFFFFFFE0) = 96 -> vectorizes 80 bytes!
		{
			name:    "jInit_near_max_gt_limit",
			dstBase: 0x0000_0060, // uint32(0x60 + 0xFFFF_FFE0) == 64
			srcBase: 0x0000_0220, // uint32(0x220 + 0xFFFF_FFE0) == 512
			jInit:   0xFFFF_FFE0,
			limit:   64,
			dstAddr: 64,
			srcAddr: 512,
		},
		// jInit == limit: scalar runs 1 iteration at j=64, jNext=72 <u 64 is false.
		{
			name:    "jInit_eq_limit",
			dstBase: 0,
			srcBase: 512,
			jInit:   64,
			limit:   64,
			dstAddr: 64,
			srcAddr: 576,
		},
		// jInit > limit normal: jInit=128, limit=64 -> scalar runs 1 iteration at j=128.
		{
			name:    "jInit_gt_limit",
			dstBase: 0,
			srcBase: 512,
			jInit:   128,
			limit:   64,
			dstAddr: 128,
			srcAddr: 640,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 1024; i += 8 {
				binary.LittleEndian.PutUint64(mem[i:], math.Float64bits(999.0))
			}
			binary.LittleEndian.PutUint64(mem[tc.srcAddr:], math.Float64bits(7.0))

			if _, err := inst.Invoke("run",
				wago.I32(int32(tc.dstBase)),
				wago.I32(int32(tc.srcBase)),
				wago.I32(int32(tc.jInit)),
				wago.I32(int32(tc.limit)),
			); err != nil {
				t.Fatalf("invoke: %v", err)
			}
			// Only the single element at tc.dstAddr should have been written (7.0 + 1.0 = 8.0).
			got0 := math.Float64frombits(binary.LittleEndian.Uint64(mem[tc.dstAddr:]))
			if got0 != 8.0 {
				t.Fatalf("elem 0 at %d: got %v, want 8.0", tc.dstAddr, got0)
			}
			// Adjacent elements must remain untouched sentinel 999.0.
			for k := 1; k <= 10; k++ {
				gotK := math.Float64frombits(binary.LittleEndian.Uint64(mem[tc.dstAddr+k*8:]))
				if gotK != 999.0 {
					t.Fatalf("elem %d at %d was unexpectedly overwritten: got %v, want 999.0",
						k, tc.dstAddr+k*8, gotK)
				}
			}
		})
	}
}

// TestSIMDArrayMemoryTrapOrder verifies that vector pre-loops never trap before
// scalar stores that must commit prior to an out-of-bounds memory access.
func TestSIMDArrayMemoryTrapOrder(t *testing.T) {
	t.Run("f64_dag_trap_after_store0", func(t *testing.T) {
		// 1-page memory (65536 bytes).
		// dst = 0, src = 65528 (elem 0 at [65528,65536) is in-bounds; elem 1 at [65536,65544) traps!).
		// Scalar must write dst[0] = src[0] + 1.0 before trapping on src[1].
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(1))
		body.Write(wasmtest.ULEB(1))
		body.WriteByte(0x7f) // local 3: j

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 1)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x2b, 3, 0)
		simdF64Const(&body, 1.0)
		body.WriteByte(0xa0)
		simdMemOp(&body, 0x39, 3, 0)

		simdLocalGet(&body, 3)
		simdI32Const(&body, 8)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 3)
		simdLocalGet(&body, 2)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		mem := inst.Memory().UnsafeBytes()
		binary.LittleEndian.PutUint64(mem[0:], math.Float64bits(-1.0))
		binary.LittleEndian.PutUint64(mem[8:], math.Float64bits(-2.0))
		binary.LittleEndian.PutUint64(mem[65528:], math.Float64bits(12.5))

		_, err := inst.Invoke("run", wago.I32(0), wago.I32(65528), wago.I32(32))
		if err == nil {
			t.Fatal("expected OOB trap, got nil")
		}
		got0 := math.Float64frombits(binary.LittleEndian.Uint64(mem[0:]))
		if got0 != 13.5 {
			t.Fatalf("dst[0] was not committed before OOB trap: got %v, want 13.5", got0)
		}
	})

	t.Run("i32_minplus_trap_after_store0", func(t *testing.T) {
		// dst = 0, src = 65532 (elem 0 in-bounds; elem 1 at 65536 traps!).
		// params: dst(0), src(1), scalar(2), limit(3); local j(4), d(5), s(6)
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(1))
		body.Write(wasmtest.ULEB(3))
		body.WriteByte(0x7f)

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		// d = dst[j]
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 4)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x28, 2, 0)
		simdLocalSet(&body, 5)
		// s = src[j] + scalar
		simdLocalGet(&body, 1)
		simdLocalGet(&body, 4)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x28, 2, 0)
		simdLocalGet(&body, 2)
		body.WriteByte(0x6a)
		simdLocalSet(&body, 6)
		// dst[j] = select(s, d, s <s d)
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 4)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 6)
		simdLocalGet(&body, 5)
		simdLocalGet(&body, 6)
		simdLocalGet(&body, 5)
		body.WriteByte(0x48) // i32.lt_s
		body.WriteByte(0x1b) // select
		simdMemOp(&body, 0x36, 2, 0)

		simdLocalGet(&body, 4)
		simdI32Const(&body, 4)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 4)
		simdLocalGet(&body, 3)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		mem := inst.Memory().UnsafeBytes()
		binary.LittleEndian.PutUint32(mem[0:], 100)
		binary.LittleEndian.PutUint32(mem[65532:], 10)

		_, err := inst.Invoke("run", wago.I32(0), wago.I32(65532), wago.I32(5), wago.I32(32))
		if err == nil {
			t.Fatal("expected OOB trap, got nil")
		}
		got0 := int32(binary.LittleEndian.Uint32(mem[0:]))
		if got0 != 15 {
			t.Fatalf("dst[0] was not committed before OOB trap: got %d, want 15", got0)
		}
	})

	t.Run("extra_dropped_trapping_load_in_loop", func(t *testing.T) {
		// Loop has a valid f64 store PLUS an extra (drop (i32.load (i32.add j 65536))) before the store.
		// The extra load MUST trap on iteration 0 before dst[0] is modified!
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(1))
		body.Write(wasmtest.ULEB(1))
		body.WriteByte(0x7f) // local 3: j

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		// Extra trapping load (dropped) BEFORE store:
		simdLocalGet(&body, 3)
		simdI32Const(&body, 65536)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x28, 2, 0)
		body.WriteByte(0x1a) // drop
		// Valid store:
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 1)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x2b, 3, 0)
		simdF64Const(&body, 1.0)
		body.WriteByte(0xa0)
		simdMemOp(&body, 0x39, 3, 0)

		simdLocalGet(&body, 3)
		simdI32Const(&body, 8)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 3)
		simdLocalGet(&body, 2)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		mem := inst.Memory().UnsafeBytes()
		binary.LittleEndian.PutUint64(mem[0:], math.Float64bits(777.0))
		binary.LittleEndian.PutUint64(mem[256:], math.Float64bits(3.0))

		_, err := inst.Invoke("run", wago.I32(0), wago.I32(256), wago.I32(64))
		if err == nil {
			t.Fatal("expected OOB trap from extra dropped load, got nil")
		}
		got0 := math.Float64frombits(binary.LittleEndian.Uint64(mem[0:]))
		if got0 != 777.0 {
			t.Fatalf("dst[0] was modified despite trapping load before store: got %v, want 777.0", got0)
		}
	})
}

// TestSIMDArrayAddressOffsetsAndMemArg checks:
//  1. Large 32-bit i32.add offsets with bits 24..31 set (e.g., -8 and 0x01000000)
//     are NOT truncated to 24 bits on ARM64.
//  2. Wrapping i32.add constants are NOT folded into 64-bit Wasm memarg.offset
//     (e.g., i32.add(4, -8) = 0xFFFFFFFC with offset=8 has EA=0x100000004 -> MUST TRAP).
func TestSIMDArrayAddressOffsetsAndMemArg(t *testing.T) {
	t.Run("large_i32_add_offset_bits_24_31", func(t *testing.T) {
		// dst[j] = f64.load(i32.add(j, 0x01000000)) + 1.0
		// Start j = 0xFF000100, limit = 0xFF000100 + n*8, dstBase = 0x00FFF_F00 (= -0xFF000100):
		// uint32(j + 0x01000000) = 256 + 8*k (cannot be LICM-hoisted because j is the step Phi!).
		// If bits 24..31 of 0x01000000 are dropped, address becomes 0xFF000100 (OOB trap!).
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(0)) // params: dstBase(0), j(1), limit(2)

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 1)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 1)
		simdI32Const(&body, 0x01000000)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x2b, 3, 0)
		simdF64Const(&body, 1.0)
		body.WriteByte(0xa0)
		simdMemOp(&body, 0x39, 3, 0)

		simdLocalGet(&body, 1)
		simdI32Const(&body, 8)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 1)
		simdLocalGet(&body, 2)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		mem := inst.Memory().UnsafeBytes()
		const n = 8
		for i := 0; i < n; i++ {
			binary.LittleEndian.PutUint64(mem[256+i*8:], math.Float64bits(float64(i*2)))
		}
		jInit := uint32(0xFF00_0100)
		dstBase := uint32(0) - jInit // uint32(dstBase + jInit) == 0
		if _, err := inst.Invoke("run",
			wago.I32(int32(dstBase)),
			wago.I32(int32(jInit)),
			wago.I32(int32(jInit+n*8)),
		); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 0; i < n; i++ {
			got := math.Float64frombits(binary.LittleEndian.Uint64(mem[i*8:]))
			want := float64(i*2) + 1.0
			if got != want {
				t.Fatalf("elem %d: got %v, want %v", i, got, want)
			}
		}
	})

	t.Run("negative_i32_add_offset_minus8", func(t *testing.T) {
		// dst[j] = f64.load(i32.add(srcBase + j, -8)) + 1.0
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(1))
		body.Write(wasmtest.ULEB(1))
		body.WriteByte(0x7f)

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 1)
		simdLocalGet(&body, 3)
		body.WriteByte(0x6a)
		simdI32Const(&body, -8)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x2b, 3, 0)
		simdF64Const(&body, 1.0)
		body.WriteByte(0xa0)
		simdMemOp(&body, 0x39, 3, 0)

		simdLocalGet(&body, 3)
		simdI32Const(&body, 8)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 3)
		simdLocalGet(&body, 2)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		mem := inst.Memory().UnsafeBytes()
		const n = 8
		for i := 0; i < n; i++ {
			binary.LittleEndian.PutUint64(mem[256+i*8:], math.Float64bits(float64(i+5)))
		}
		if _, err := inst.Invoke("run", wago.I32(0), wago.I32(256+8), wago.I32(n*8)); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 0; i < n; i++ {
			got := math.Float64frombits(binary.LittleEndian.Uint64(mem[i*8:]))
			want := float64(i+5) + 1.0
			if got != want {
				t.Fatalf("elem %d: got %v, want %v", i, got, want)
			}
		}
	})

	t.Run("i32_add_wrap_vs_memarg_offset_must_trap", func(t *testing.T) {
		// dst[j] = f64.load offset=8 (i32.add(j, -8)) + 1.0
		// Start with j = 4, limit = 68 (step 8):
		// Iter 0: uint32(4 + -8) = 0xFFFFFFFC; Wasm EA = uint64(0xFFFFFFFC) + 8 = 0x100000004 -> MUST TRAP!
		// If -8 and offset=8 are erroneously folded to 0, vector loop reads address 4 and succeeds!
		var body bytes.Buffer
		body.Write(wasmtest.ULEB(0)) // params: dstBase(0), j(1), limit(2)

		body.WriteByte(0x03)
		body.WriteByte(0x40)
		simdLocalGet(&body, 0)
		simdLocalGet(&body, 1)
		body.WriteByte(0x6a)
		simdLocalGet(&body, 1)
		simdI32Const(&body, -8)
		body.WriteByte(0x6a)
		simdMemOp(&body, 0x2b, 0, 8) // offset=8!
		simdF64Const(&body, 1.0)
		body.WriteByte(0xa0)
		simdMemOp(&body, 0x39, 0, 0)

		simdLocalGet(&body, 1)
		simdI32Const(&body, 8)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 1)
		simdLocalGet(&body, 2)
		body.WriteByte(0x47)
		body.WriteByte(0x0d)
		body.WriteByte(0x00)
		body.WriteByte(0x0b)
		body.WriteByte(0x0b)

		inst := simdCompileAndInstantiate(t, simdBuildModule(
			[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
		))
		_, err := inst.Invoke("run", wago.I32(512), wago.I32(4), wago.I32(68))
		if err == nil {
			t.Fatal("expected OOB trap for uint64(uint32(4-8)) + offset=8 == 0x100000004, got nil")
		}
	})
}

// TestSIMDArrayMinPlusUnalignedScalarOverlap verifies byte-range overlap handling
// when min-plus loads its scalar from memory at an unaligned address straddling
// either the start of dst (including dstStart < 4) or an internal 16-byte chunk boundary.
func TestSIMDArrayMinPlusUnalignedScalarOverlap(t *testing.T) {
	// params: dst(0), src(1), sAddr(2), limit(3); locals: j(4), d(5), s(6)
	var body bytes.Buffer
	body.Write(wasmtest.ULEB(1))
	body.Write(wasmtest.ULEB(3))
	body.WriteByte(0x7f)

	body.WriteByte(0x03)
	body.WriteByte(0x40)
	// d = dst[j]
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x28, 0, 0)
	simdLocalSet(&body, 5)
	// s = src[j] + i32.load(sAddr)
	simdLocalGet(&body, 1)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x28, 0, 0)
	simdLocalGet(&body, 2)
	simdMemOp(&body, 0x28, 0, 0)
	body.WriteByte(0x6a)
	simdLocalSet(&body, 6)
	// dst[j] = select(s, d, s <s d)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdLocalGet(&body, 6)
	simdLocalGet(&body, 5)
	simdLocalGet(&body, 6)
	simdLocalGet(&body, 5)
	body.WriteByte(0x48) // i32.lt_s
	body.WriteByte(0x1b) // select
	simdMemOp(&body, 0x36, 0, 0)

	simdLocalGet(&body, 4)
	simdI32Const(&body, 4)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 4)
	simdLocalGet(&body, 3)
	body.WriteByte(0x47)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)
	body.WriteByte(0x0b)

	inst := simdCompileAndInstantiate(t, simdBuildModule(
		[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
	))
	mem := inst.Memory().UnsafeBytes()

	cases := []struct {
		name  string
		dst   int
		src   int
		sAddr int
		n     int
	}{
		// Straddles dstStart with dstStart < 4 (tests both AMD64 missing sAddr+4>dstStart and ARM64 dstStart-4 underflow).
		{name: "straddle_start_dst2_sAddr0", dst: 2, src: 256, sAddr: 0, n: 12},
		// Straddles dstStart with dstStart >= 4.
		{name: "straddle_start_dst10_sAddr8", dst: 10, src: 256, sAddr: 8, n: 12},
		// Straddles 16-byte chunk boundary inside split path: rel = 14 (bytes 14..17 overlap chunk 0 and chunk 1!).
		{name: "straddle_chunk16_boundary_rel14", dst: 32, src: 256, sAddr: 32 + 14, n: 12},
		// Aligned inside dst (normal Floyd-Warshall split path).
		{name: "aligned_inside_rel8", dst: 32, src: 256, sAddr: 32 + 8, n: 12},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := make([]byte, 512)
			for i := 0; i < 128; i++ {
				ref[i] = byte(0x70 + (i*13)%0x30)
			}
			// Make dst[k] large positive so min-plus overwrites bytes of sAddr!
			for k := 0; k < tc.n; k++ {
				binary.LittleEndian.PutUint32(ref[tc.dst+k*4:], uint32(0x4000_0000-k*1000))
				binary.LittleEndian.PutUint32(ref[tc.src+k*4:], uint32(k*7+1))
			}
			// Put a small negative/positive value at sAddr so overwriting its upper bytes changes sAddr dramatically!
			binary.LittleEndian.PutUint32(ref[tc.sAddr:], 0x0001_0005)

			copy(mem[:len(ref)], ref)

			// Compute exact scalar Wasm reference.
			for k := 0; k < tc.n; k++ {
				d := int32(binary.LittleEndian.Uint32(ref[tc.dst+k*4:]))
				sv := int32(binary.LittleEndian.Uint32(ref[tc.src+k*4:]))
				sc := int32(binary.LittleEndian.Uint32(ref[tc.sAddr:]))
				sum := sv + sc
				if sum < d {
					binary.LittleEndian.PutUint32(ref[tc.dst+k*4:], uint32(sum))
				}
			}

			if _, err := inst.Invoke("run",
				wago.I32(int32(tc.dst)),
				wago.I32(int32(tc.src)),
				wago.I32(int32(tc.sAddr)),
				wago.I32(int32(tc.n*4)),
			); err != nil {
				t.Fatalf("invoke: %v", err)
			}

			for i := 0; i < len(ref); i++ {
				if mem[i] != ref[i] {
					t.Fatalf("byte %d mismatch: got %#02x, want %#02x", i, mem[i], ref[i])
				}
			}
		})
	}
}

// TestSIMDArrayAXPYUnalignedScaleOverlap tests ARM64 AXPY scaleFromLoad when
// scaleAddr < dstStart and dstStart < 8 (which previously underflowed dstStart - 8).
func TestSIMDArrayAXPYUnalignedScaleOverlap(t *testing.T) {
	// dst[j] = dst[j] + f64.load(scaleAddr) * src[j]
	// params: dst(0), src(1), scaleAddr(2), limit(3); local j(4)
	var body bytes.Buffer
	body.Write(wasmtest.ULEB(1))
	body.Write(wasmtest.ULEB(1))
	body.WriteByte(0x7f)

	body.WriteByte(0x03)
	body.WriteByte(0x40)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x2b, 0, 0)
	simdLocalGet(&body, 1)
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdMemOp(&body, 0x2b, 0, 0)
	simdLocalGet(&body, 2)
	simdMemOp(&body, 0x2b, 0, 0)
	body.WriteByte(0xa2) // f64.mul
	body.WriteByte(0xa0) // f64.add
	simdMemOp(&body, 0x39, 0, 0)

	simdLocalGet(&body, 4)
	simdI32Const(&body, 8)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 4)
	simdLocalGet(&body, 3)
	body.WriteByte(0x47)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)
	body.WriteByte(0x0b)

	inst := simdCompileAndInstantiate(t, simdBuildModule(
		[]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil, body.Bytes(), 1,
	))
	mem := inst.Memory().UnsafeBytes()

	const dst, src, scaleAddr, n = 4, 256, 0, 8
	ref := make([]byte, 512)
	binary.LittleEndian.PutUint64(ref[scaleAddr:], math.Float64bits(2.0))
	for k := 0; k < n; k++ {
		if k > 0 {
			binary.LittleEndian.PutUint64(ref[dst+k*8:], math.Float64bits(float64(k+1)))
		}
		binary.LittleEndian.PutUint64(ref[src+k*8:], math.Float64bits(float64(k+3)))
	}
	copy(mem[:len(ref)], ref)

	for k := 0; k < n; k++ {
		dv := math.Float64frombits(binary.LittleEndian.Uint64(ref[dst+k*8:]))
		sv := math.Float64frombits(binary.LittleEndian.Uint64(ref[src+k*8:]))
		sc := math.Float64frombits(binary.LittleEndian.Uint64(ref[scaleAddr:]))
		binary.LittleEndian.PutUint64(ref[dst+k*8:], math.Float64bits(dv+sv*sc))
	}

	if _, err := inst.Invoke("run", wago.I32(dst), wago.I32(src), wago.I32(scaleAddr), wago.I32(n*8)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for i := 0; i < len(ref); i++ {
		if mem[i] != ref[i] {
			t.Fatalf("byte %d mismatch: got %#02x, want %#02x", i, mem[i], ref[i])
		}
	}
}
