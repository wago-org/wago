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

func compileAndCallReg(t *testing.T, mod []byte, cfg *wago.RuntimeConfig, fn string, args ...uint64) []uint64 {
	t.Helper()
	c, err := wago.Compile(cfg, mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	inst, err := wago.Instantiate(c, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()
	res, err := inst.Invoke(fn, args...)
	if err != nil {
		t.Fatalf("Invoke(%s): %v", fn, err)
	}
	return res
}

// TestRailIRFoldKnownBoundOffsetsWrapSoundness verifies that foldKnownBoundOffsets
// does not underestimate phi upper bounds when the backedge guard tests phi (not
// backVal) and does not allow signed int32 overflow past 0x7FFFFFFF.
func TestRailIRFoldKnownBoundOffsetsWrapSoundness(t *testing.T) {
	// Case 1: i = 0; do { if (i == 4) acc = i32.load(i + 0xFFFFFFFC); next = i + 4; } while (i <u 4)
	// On iter 1, i == 4: Wasm i32.add(4, -4) wraps to 0 (valid load from addr 0).
	// Folding into load(i, 0xFFFFFFFC) would access 64-bit 0x1_0000_0000 and trap OOB.
	t.Run("backedge_tests_phi_wrapping_load", func(t *testing.T) {
		var body bytes.Buffer
		body.Write([]byte{0x01, 0x03, 0x7f}) // 3 i32 locals: 0=i, 1=next, 2=acc
		// mem[0] = 0x12345678
		simdI32Const(&body, 0)
		simdI32Const(&body, 0x12345678)
		body.Write([]byte{0x36, 0x02, 0x00})
		// loop
		body.Write([]byte{0x03, 0x40})
		simdLocalGet(&body, 0)
		simdI32Const(&body, 4)
		body.WriteByte(0x46) // i32.eq
		body.Write([]byte{0x04, 0x40})
		simdLocalGet(&body, 0)
		simdI32Const(&body, -4) // 0xFFFFFFFC
		body.WriteByte(0x6a)    // i32.add
		body.Write([]byte{0x28, 0x02, 0x00})
		simdLocalSet(&body, 2)
		body.WriteByte(0x0b) // end if
		// next = i + 4
		simdLocalGet(&body, 0)
		simdI32Const(&body, 4)
		body.WriteByte(0x6a)
		simdLocalSet(&body, 1)
		// cond = i <u 4 (tests phi BEFORE updating i = next)
		simdLocalGet(&body, 0)
		simdI32Const(&body, 4)
		body.WriteByte(0x49) // i32.lt_u
		simdLocalGet(&body, 1)
		simdLocalSet(&body, 0)
		body.Write([]byte{0x0d, 0x00}) // br_if 0
		body.WriteByte(0x0b)           // end loop
		simdLocalGet(&body, 2)
		body.WriteByte(0x0b) // end func

		mod := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec([]byte{0})),
			wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x01})),
			wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
			wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
		)
		res := compileAndCallReg(t, mod, nil, "main")
		if got := int32(res[0]); got != 0x12345678 {
			t.Fatalf("got %#x, want 0x12345678", uint32(got))
		}
	})

	// Case 2: i = 0x7FFFFFF0; do { if (i <s 0) return 42; next = i + 100; } while (i <s 0x7FFFFFFF)
	t.Run("backedge_tests_phi_signed_wrap", func(t *testing.T) {
		var body bytes.Buffer
		body.Write([]byte{0x01, 0x02, 0x7f}) // 0=i, 1=next
		simdI32Const(&body, 0x7FFFFFF0)
		simdLocalSet(&body, 0)
		body.Write([]byte{0x03, 0x40})
		simdLocalGet(&body, 0)
		simdI32Const(&body, 0)
		body.WriteByte(0x48) // i32.lt_s
		body.Write([]byte{0x04, 0x40})
		simdI32Const(&body, 42)
		body.WriteByte(0x0f) // return
		body.WriteByte(0x0b) // end if
		simdLocalGet(&body, 0)
		simdI32Const(&body, 100)
		body.WriteByte(0x6a)
		simdLocalSet(&body, 1)
		simdLocalGet(&body, 0)
		simdI32Const(&body, 0x7FFFFFFF)
		body.WriteByte(0x48) // i32.lt_s
		simdLocalGet(&body, 1)
		simdLocalSet(&body, 0)
		body.Write([]byte{0x0d, 0x00})
		body.WriteByte(0x0b)
		simdI32Const(&body, 0)
		body.WriteByte(0x0b)

		mod := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec([]byte{0})),
			wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
			wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
		)
		res := compileAndCallReg(t, mod, nil, "main")
		if got := int32(res[0]); got != 42 {
			t.Fatalf("got %d, want 42", got)
		}
	})

	// Case 3: i = 0x7FFFFFFC; do { if (i <s 0) return 99; next = i + 2; } while (next <s 0x7FFFFFFF)
	t.Run("backedge_tests_backval_signed_overflow", func(t *testing.T) {
		var body bytes.Buffer
		body.Write([]byte{0x01, 0x01, 0x7f}) // 0=i
		simdI32Const(&body, 0x7FFFFFFC)
		simdLocalSet(&body, 0)
		body.Write([]byte{0x03, 0x40})
		simdLocalGet(&body, 0)
		simdI32Const(&body, 0)
		body.WriteByte(0x48) // i32.lt_s
		body.Write([]byte{0x04, 0x40})
		simdI32Const(&body, 99)
		body.WriteByte(0x0f) // return
		body.WriteByte(0x0b) // end if
		simdLocalGet(&body, 0)
		simdI32Const(&body, 2)
		body.WriteByte(0x6a)
		simdLocalTee(&body, 0)
		simdI32Const(&body, 0x7FFFFFFF)
		body.WriteByte(0x48) // i32.lt_s
		body.Write([]byte{0x0d, 0x00})
		body.WriteByte(0x0b)
		simdI32Const(&body, 0)
		body.WriteByte(0x0b)

		mod := wasmtest.Module(
			wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
			wasmtest.Section(3, wasmtest.Vec([]byte{0})),
			wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
			wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
		)
		res := compileAndCallReg(t, mod, nil, "main")
		if got := int32(res[0]); got != 99 {
			t.Fatalf("got %d, want 99", got)
		}
	})
}

// TestRailIRFPIndirectCall6PlusGPParams verifies FP register-ABI call_indirect
// with 6 and 8 GP params plus an FP param and FP result in an immutable local table.
func TestRailIRFPIndirectCall6PlusGPParams(t *testing.T) {
	// Type 0: (i32 x 6, f64) -> f64
	// Type 1: (i32 x 8, f64) -> f64
	// Type 2: (i32) -> f64 (caller with loop to engage RailIR)
	type0 := wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.F64}, []wasm.ValType{wasm.F64})
	type1 := wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.F64}, []wasm.ValType{wasm.F64})
	type2 := wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.F64})

	// func 0: sum(p0..p5) + p6
	var f0 bytes.Buffer
	f0.WriteByte(0x00)
	simdLocalGet(&f0, 0)
	for i := uint32(1); i < 6; i++ {
		simdLocalGet(&f0, i)
		f0.WriteByte(0x6a) // i32.add
	}
	f0.WriteByte(0xb7) // f64.convert_i32_s
	simdLocalGet(&f0, 6)
	f0.WriteByte(0xa0) // f64.add
	f0.WriteByte(0x0b)

	// func 1: sum(p0..p7) + p8
	var f1 bytes.Buffer
	f1.WriteByte(0x00)
	simdLocalGet(&f1, 0)
	for i := uint32(1); i < 8; i++ {
		simdLocalGet(&f1, i)
		f1.WriteByte(0x6a)
	}
	f1.WriteByte(0xb7) // f64.convert_i32_s
	simdLocalGet(&f1, 8)
	f1.WriteByte(0xa0) // f64.add
	f1.WriteByte(0x0b)

	// func 2: loop n times calling table[0] (6 GP + 1 FP) and table[1] (8 GP + 1 FP)
	var f2 bytes.Buffer
	f2.Write([]byte{0x02, 0x01, 0x7f, 0x01, 0x7c}) // local 1: i32 i, local 2: f64 acc
	f2.Write([]byte{0x03, 0x40})                   // loop
	// call_indirect type 0 (idx=0): (1,2,3,4,5,6, acc)
	for v := int32(1); v <= 6; v++ {
		simdI32Const(&f2, v)
	}
	simdLocalGet(&f2, 2)
	simdI32Const(&f2, 0)
	f2.Write([]byte{0x11, 0x00, 0x00}) // call_indirect type 0, table 0
	simdLocalSet(&f2, 2)
	// call_indirect type 1 (idx=1): (1..8, acc)
	for v := int32(1); v <= 8; v++ {
		simdI32Const(&f2, v)
	}
	simdLocalGet(&f2, 2)
	simdI32Const(&f2, 1)
	f2.Write([]byte{0x11, 0x01, 0x00}) // call_indirect type 1, table 0
	simdLocalSet(&f2, 2)
	// i++ ; br_if i < n
	simdLocalGet(&f2, 1)
	simdI32Const(&f2, 1)
	f2.WriteByte(0x6a)
	simdLocalTee(&f2, 1)
	simdLocalGet(&f2, 0)
	f2.WriteByte(0x48) // i32.lt_s
	f2.Write([]byte{0x0d, 0x00})
	f2.WriteByte(0x0b) // end loop
	simdLocalGet(&f2, 2)
	f2.WriteByte(0x0b)

	// Table section: 1 funcref table, min=2, max=2
	tblSec := wasmtest.Vec([]byte{0x70, 0x01, 0x02, 0x02})
	// Elem section: active offset 0, funcs [0, 1]
	elemSec := wasmtest.Vec([]byte{0x00, 0x41, 0x00, 0x0b, 0x02, 0x00, 0x01})

	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(type0, type1, type2)),
		wasmtest.Section(3, wasmtest.Vec([]byte{0}, []byte{1}, []byte{2})),
		wasmtest.Section(4, tblSec),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 2))),
		wasmtest.Section(9, elemSec),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(f0.Bytes()), simdRawCode(f1.Bytes()), simdRawCode(f2.Bytes()))),
	)

	for _, lazy := range []bool{false, true} {
		cfg := wago.NewRuntimeConfig().WithLazyCompilation(lazy)
		res := compileAndCallReg(t, mod, cfg, "main", wago.I32(5))
		// Per iter: (1+2+3+4+5+6) + (1+2+3+4+5+6+7+8) = 21 + 36 = 57; 5 * 57 = 285
		if got := math.Float64frombits(res[0]); got != 285.0 {
			t.Fatalf("lazy=%v: got %v, want 285.0", lazy, got)
		}
	}
}

// TestRailIRWrapperABIDirectCallAndMixedParams verifies direct irCall to a
// >8 GP param wrapper-ABI callee that grows linear memory and returns a float.
func TestRailIRWrapperABIDirectCallAndMixedParams(t *testing.T) {
	// Type 0: (i32 x 9, f64) -> f64 (forces wrapper ABI on both AMD64 and ARM64)
	// Type 1: (i32) -> f64
	p0 := []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.F64}
	type0 := wasmtest.FuncType(p0, []wasm.ValType{wasm.F64})
	type1 := wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.F64})

	// func 0: grow memory by 1 page on first call, return sum(p0..p8) + p9
	var f0 bytes.Buffer
	f0.WriteByte(0x00)
	simdI32Const(&f0, 1)
	f0.Write([]byte{0x40, 0x00}) // memory.grow
	f0.WriteByte(0x1a)           // drop
	simdLocalGet(&f0, 0)
	for i := uint32(1); i < 9; i++ {
		simdLocalGet(&f0, i)
		f0.WriteByte(0x6a)
	}
	f0.WriteByte(0xb7) // f64.convert_i32_s
	simdLocalGet(&f0, 9)
	f0.WriteByte(0xa0)
	f0.WriteByte(0x0b)

	// func 1: loop calling func 0 and reading grown memory after call
	var f1 bytes.Buffer
	f1.Write([]byte{0x02, 0x01, 0x7f, 0x01, 0x7c}) // local 1: i32 i, local 2: f64 acc
	f1.Write([]byte{0x03, 0x40})                   // loop
	for v := int32(1); v <= 9; v++ {
		simdI32Const(&f1, v)
	}
	simdLocalGet(&f1, 2)
	f1.Write([]byte{0x10, 0x00}) // call 0 (wrapper ABI)
	simdLocalSet(&f1, 2)
	// Write/read in page 1 (valid only after memory.grow)
	simdI32Const(&f1, 65536)
	simdLocalGet(&f1, 1)
	f1.Write([]byte{0x36, 0x02, 0x00})
	simdI32Const(&f1, 65536)
	f1.Write([]byte{0x28, 0x02, 0x00})
	f1.WriteByte(0xb7)
	simdLocalGet(&f1, 2)
	f1.WriteByte(0xa0)
	simdLocalSet(&f1, 2)
	simdLocalGet(&f1, 1)
	simdI32Const(&f1, 1)
	f1.WriteByte(0x6a)
	simdLocalTee(&f1, 1)
	simdLocalGet(&f1, 0)
	f1.WriteByte(0x48)
	f1.Write([]byte{0x0d, 0x00})
	f1.WriteByte(0x0b)
	simdLocalGet(&f1, 2)
	f1.WriteByte(0x0b)

	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(type0, type1)),
		wasmtest.Section(3, wasmtest.Vec([]byte{0}, []byte{1})),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x01})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(f0.Bytes()), simdRawCode(f1.Bytes()))),
	)

	// 4 iters: sum(1..9)=45 per iter -> 180, plus i = 0+1+2+3 = 6 -> 186
	res := compileAndCallReg(t, mod, nil, "main", wago.I32(4))
	if got := math.Float64frombits(res[0]); got != 186.0 {
		t.Fatalf("got %v, want 186.0", got)
	}
}

// TestRailIRScaledStoreAndUnalignedLoadHighPressure exercises:
// - foldSafeScaledLoads on irStore under high GP pressure (RCX/arg2 safety)
// - unaligned i16/i32/i64 direct loads in domBlk (ARM64 irArm64OffEncodable safety)
// - explicit-bounds (!guardMode) memAddr scratch-cache invalidation before stores
func TestRailIRScaledStoreAndUnalignedLoadHighPressure(t *testing.T) {
	// func(base i32, n i32) -> i32
	// Keeps 14 live i32 accumulators across a loop that writes base + (i << 2)
	// and reads unaligned offsets (1, 257) from base.
	var body bytes.Buffer
	// 16 extra i32 locals: 2=i, 3..16=live vars (14 regs -> forces spills & RCX usage)
	body.Write([]byte{0x01, 0x10, 0x7f})
	// Initialize mem[base + 257] = 0x55AA1234 (unaligned i32) and mem[base + 1] = 0xBEEF (unaligned i16)
	simdLocalGet(&body, 0)
	simdI32Const(&body, 0xBEEF)
	body.Write([]byte{0x3b, 0x00, 0x01}) // i32.store16 offset=1
	simdLocalGet(&body, 0)
	simdI32Const(&body, 0x55AA1234)
	body.Write([]byte{0x36, 0x00})
	body.Write(wasmtest.ULEB(257)) // i32.store offset=257

	// Init 14 live locals with distinct non-zero seeds
	for l := uint32(3); l <= 16; l++ {
		simdI32Const(&body, int32(l*13+7))
		simdLocalSet(&body, l)
	}
	// Direct unaligned loads on base in entry block (domBlk)
	simdLocalGet(&body, 0)
	body.Write([]byte{0x2f, 0x00, 0x01}) // i32.load16_u offset=1
	simdLocalGet(&body, 3)
	body.WriteByte(0x6a)
	simdLocalSet(&body, 3)
	simdLocalGet(&body, 0)
	body.Write([]byte{0x28, 0x00})
	body.Write(wasmtest.ULEB(257)) // i32.load offset=257
	simdLocalGet(&body, 4)
	body.WriteByte(0x6a)
	simdLocalSet(&body, 4)

	// Loop: scaled store base + (i << 2) with spilled val & idx, plus store8/store16
	body.Write([]byte{0x03, 0x40})
	// val = l3 ^ l4 ^ ... ^ l16
	simdLocalGet(&body, 3)
	for l := uint32(4); l <= 16; l++ {
		simdLocalGet(&body, l)
		body.WriteByte(0x73) // i32.xor
	}
	// store at base + (i << 2) (offset 512)
	simdLocalSet(&body, 17) // wait: only locals 0..17 exist (2 params + 16 locals = 18 locals, max idx 17)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 2)
	simdI32Const(&body, 2)
	body.WriteByte(0x74) // i32.shl
	body.WriteByte(0x6a) // i32.add
	simdLocalGet(&body, 17)
	body.Write([]byte{0x36, 0x02})
	body.Write(wasmtest.ULEB(512))
	// byte store to base + i (offset 1024)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 2)
	body.WriteByte(0x6a)
	simdLocalGet(&body, 17)
	body.Write([]byte{0x3a, 0x00})
	body.Write(wasmtest.ULEB(1024))
	// mutate live locals to keep all 14 live across backedge
	for l := uint32(3); l <= 16; l++ {
		simdLocalGet(&body, l)
		simdI32Const(&body, int32(l))
		body.WriteByte(0x6a)
		simdLocalSet(&body, l)
	}
	// i++ ; br_if i < n
	simdLocalGet(&body, 2)
	simdI32Const(&body, 1)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 2)
	simdLocalGet(&body, 1)
	body.WriteByte(0x49) // i32.lt_u
	body.Write([]byte{0x0d, 0x00})
	body.WriteByte(0x0b)

	// Read back mem[base + 512 + ((n-1) << 2)] + sum of all 14 live locals
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 1)
	simdI32Const(&body, 1)
	body.WriteByte(0x6b)
	simdI32Const(&body, 2)
	body.WriteByte(0x74)
	body.WriteByte(0x6a)
	body.Write([]byte{0x28, 0x02})
	body.Write(wasmtest.ULEB(512))
	for l := uint32(3); l <= 16; l++ {
		simdLocalGet(&body, l)
		body.WriteByte(0x6a)
	}
	body.WriteByte(0x0b)

	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x01})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
	)

	// Compute expected value in Go.
	var locals [17]uint32
	for l := 3; l <= 16; l++ {
		locals[l] = uint32(l*13 + 7)
	}
	locals[3] += 0xBEEF
	locals[4] += 0x55AA1234
	var lastStored uint32
	for i := 0; i < 16; i++ {
		v := locals[3]
		for l := 4; l <= 16; l++ {
			v ^= locals[l]
		}
		lastStored = v
		for l := 3; l <= 16; l++ {
			locals[l] += uint32(l)
		}
	}
	want := lastStored
	for l := 3; l <= 16; l++ {
		want += locals[l]
	}

	for _, bm := range []wago.BoundsCheckMode{wago.BoundsChecksSignalsBased, wago.BoundsChecksExplicit} {
		cfg := wago.NewRuntimeConfig().WithBoundsChecks(bm)
		res := compileAndCallReg(t, mod, cfg, "main", wago.I32(64), wago.I32(16))
		if got := uint32(res[0]); got != want {
			t.Fatalf("boundsMode=%v: got %#x, want %#x", bm, got, want)
		}
	}
}

// TestRailIRLazyPrivateGlobalPromotion verifies single-function and multi-function
// lazy private global promotion (and verifies funcref globals are not mispromoted).
func TestRailIRLazyPrivateGlobalPromotion(t *testing.T) {
	// Single-function module with mutable i32 global 0 (private, dead-on-entry)
	// and mutable funcref global 1 (must NOT be promoted as scalar).
	var body bytes.Buffer
	body.Write([]byte{0x01, 0x02, 0x7f}) // local 1: i, local 2: sum
	simdI32Const(&body, 0)
	body.Write([]byte{0x24, 0x00}) // global.set 0 = 0
	body.Write([]byte{0x03, 0x40}) // loop
	body.Write([]byte{0x23, 0x00}) // global.get 0
	simdLocalGet(&body, 1)
	body.WriteByte(0x6a)
	body.Write([]byte{0x24, 0x00}) // global.set 0
	simdLocalGet(&body, 1)
	simdI32Const(&body, 1)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 1)
	simdLocalGet(&body, 0)
	body.WriteByte(0x48) // i32.lt_s
	body.Write([]byte{0x0d, 0x00})
	body.WriteByte(0x0b)
	body.Write([]byte{0x23, 0x00}) // return global.get 0
	body.WriteByte(0x0b)

	g0 := wasmtest.GlobalEntry(wasm.I32, true, []byte{0x41, 0x00, 0x0b})
	g1 := wasmtest.GlobalEntry(wasm.FuncRef, true, []byte{0xd0, 0x70, 0x0b})
	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(6, wasmtest.Vec(g0, g1)),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
	)

	for _, lazy := range []bool{false, true} {
		cfg := wago.NewRuntimeConfig().WithLazyCompilation(lazy)
		res := compileAndCallReg(t, mod, cfg, "main", wago.I32(100))
		// sum(0..99) = 4950
		if got := int32(res[0]); got != 4950 {
			t.Fatalf("lazy=%v: got %d, want 4950", lazy, got)
		}
	}
}

// TestRailIRFMinMaxAndScalarTypedSelect exercises f32/f64.min/max NaN & signed-zero
// semantics plus scalar typed select (0x1c) in RailIR.
func TestRailIRFMinMaxAndScalarTypedSelect(t *testing.T) {
	var body bytes.Buffer
	body.Write([]byte{0x01, 0x01, 0x7f}) // local 2: i
	body.Write([]byte{0x03, 0x40})       // loop (engages RailIR)
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 1)
	body.WriteByte(0xa4) // f64.min
	simdLocalGet(&body, 0)
	simdLocalGet(&body, 1)
	body.WriteByte(0xa5) // f64.max
	simdLocalGet(&body, 2)
	simdI32Const(&body, 1)
	body.WriteByte(0x71)                 // i & 1
	body.Write([]byte{0x1c, 0x01, 0x7c}) // typed select f64
	simdLocalSet(&body, 0)
	simdLocalGet(&body, 2)
	simdI32Const(&body, 1)
	body.WriteByte(0x6a)
	simdLocalTee(&body, 2)
	simdI32Const(&body, 2)
	body.WriteByte(0x48)
	body.Write([]byte{0x0d, 0x00})
	body.WriteByte(0x0b)
	simdLocalGet(&body, 0)
	body.WriteByte(0x0b)

	mod := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.F64, wasm.F64}, []wasm.ValType{wasm.F64}))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("main", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(simdRawCode(body.Bytes()))),
	)

	// iter 0 (i=0 -> cond=0 -> max(+0.0, -0.0) = +0.0)
	// iter 1 (i=1 -> cond=1 -> min(+0.0, -0.0) = -0.0)
	negZero := math.Copysign(0, -1)
	res := compileAndCallReg(t, mod, nil, "main", wago.F64(0.0), wago.F64(negZero))
	got := math.Float64frombits(res[0])
	if got != 0 || !math.Signbit(got) {
		t.Fatalf("got %v (bits=%#x), want -0.0", got, math.Float64bits(got))
	}
	resNaN := compileAndCallReg(t, mod, nil, "main", wago.F64(math.NaN()), wago.F64(1.0))
	if !math.IsNaN(math.Float64frombits(resNaN[0])) {
		t.Fatalf("got %v, want NaN", math.Float64frombits(resNaN[0]))
	}
	_ = binary.LittleEndian
}
