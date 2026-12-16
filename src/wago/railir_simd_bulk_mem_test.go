// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"testing"

	"github.com/wago-org/wago"
)

func appendSLEBI32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func appendI32Const(dst []byte, v int32) []byte {
	dst = append(dst, 0x41)
	return appendSLEBI32(dst, v)
}

func appendV128Op(dst []byte, op uint32) []byte {
	dst = append(dst, 0xfd)
	return encodeLEBU32(dst, op)
}

func appendV128Const(dst []byte, b [16]byte) []byte {
	dst = appendV128Op(dst, 12)
	return append(dst, b[:]...)
}

// buildRailIRBulkMemModule builds a Wasm module whose exported copy/fill functions
// contain a loop so they are guaranteed to be compiled by RailIR.
func buildRailIRBulkMemModule() []byte {
	typeSec := []byte{
		2,
		0x60, 3, 0x7f, 0x7f, 0x7f, 0, // type 0: (i32, i32, i32) -> ()
		0x60, 2, 0x7f, 0x7f, 0, // type 1: (i32, i32) -> ()
	}
	// func 0: copy(dst, src, len)
	// func 1: fill_zero(dst, len)  [const 0 -> exercises DC ZVA + cached 64B]
	// func 2: fill_const(dst, len) [const 0xA5 -> exercises STNP + cached 64B]
	// func 3: fill_dyn(dst, val, len)
	funcSec := []byte{4, 0, 1, 1, 0}
	memSec := []byte{1, 0x00, 4} // 4 pages = 256 KiB
	exportSec := []byte{
		4,
		4, 'c', 'o', 'p', 'y', 0x00, 0,
		9, 'f', 'i', 'l', 'l', '_', 'z', 'e', 'r', 'o', 0x00, 1,
		10, 'f', 'i', 'l', 'l', '_', 'c', 'o', 'n', 's', 't', 0x00, 2,
		8, 'f', 'i', 'l', 'l', '_', 'd', 'y', 'n', 0x00, 3,
	}

	// Wrap each bulk op in a 1-iteration loop with padding so RailIR admission triggers naturally.
	wrapLoop := func(nParams byte, inner []byte) []byte {
		var body []byte
		idx := nParams // i32 loop counter local
		body = appendI32Const(body, 1)
		body = append(body, 0x21, idx)  // local.set idx
		body = append(body, 0x03, 0x40) // loop
		body = append(body, inner...)
		// Trivial arithmetic to push body size comfortably above RailIR loop threshold.
		for k := 0; k < 20; k++ {
			body = append(body, 0x20, idx, 0x41, 0x01, 0x6a, 0x41, 0x01, 0x6b, 0x21, idx)
		}
		body = append(body, 0x20, idx, 0x41, 0x01, 0x6b, 0x22, idx, 0x0d, 0x00)
		body = append(body, 0x0b, 0x0b) // end loop, end func
		return encodeWasmFunc([][2]uint32{{1, 0x7f}}, body)
	}

	copyInner := []byte{0x20, 0, 0x20, 1, 0x20, 2, 0xfc, 10, 0x00, 0x00}
	fillZeroInner := []byte{0x20, 0, 0x41, 0x00, 0x20, 1, 0xfc, 11, 0x00}
	fillConstInner := append([]byte{0x20, 0}, appendI32Const(nil, 0xA5)...)
	fillConstInner = append(fillConstInner, 0x20, 1, 0xfc, 11, 0x00)
	fillDynInner := []byte{0x20, 0, 0x20, 1, 0x20, 2, 0xfc, 11, 0x00}

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 4)
	codeSec = append(codeSec, wrapLoop(3, copyInner)...)
	codeSec = append(codeSec, wrapLoop(2, fillZeroInner)...)
	codeSec = append(codeSec, wrapLoop(2, fillConstInner)...)
	codeSec = append(codeSec, wrapLoop(3, fillDynInner)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)
	return mod
}

func TestRailIRMemCopyExhaustive(t *testing.T) {
	mod := buildRailIRBulkMemModule()
	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	mem := ins.Memory().UnsafeBytes()

	// Deterministic non-repeating pattern so any shifted/dropped/corrupted byte is caught.
	initPattern := func() []byte {
		ref := make([]byte, len(mem))
		for i := range ref {
			ref[i] = byte((i*131 + (i>>8)*37 + 19) & 0xff)
		}
		copy(mem, ref)
		return ref
	}

	checkCopy := func(name string, dst, src, n uint32) {
		t.Helper()
		ref := initPattern()
		copy(ref[dst:dst+n], ref[src:src+n])
		if _, err := ins.Invoke("copy", wago.I32(int32(dst)), wago.I32(int32(src)), wago.I32(int32(n))); err != nil {
			t.Fatalf("%s (dst=%d src=%d n=%d): unexpected error: %v", name, dst, src, n, err)
		}
		if !bytes.Equal(mem, ref) {
			for i := range mem {
				if mem[i] != ref[i] {
					t.Fatalf("%s (dst=%d src=%d n=%d): mismatch at offset %d (dst+%d): got 0x%02x want 0x%02x",
						name, dst, src, n, i, i-int(dst), mem[i], ref[i])
				}
			}
		}
	}

	lengths := []uint32{
		0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 48, 49, 63, 64,
		65, 66, 95, 96, 97, 127, 128, 129, 191, 192, 193, 255, 256, 257,
		1024, 16383, 16384, 16385, 16511, 16512, 16513, 16575, 16576, 16577,
		20000, 32768, 32769, 49153,
	}
	dstAligns := []uint32{0, 1, 15, 31, 32, 63, 64, 127}

	// Disjoint copies across all lengths and alignments (both dst < src and dst > src).
	for _, n := range lengths {
		for _, da := range dstAligns {
			checkCopy("disjoint_fwd", 1024+da, 131072+((da*7)&31), n)
			checkCopy("disjoint_rev", 131072+da, 1024+((da*5)&31), n)
		}
	}

	// Overlapping forward (dst < src < dst+n) and backward (src < dst < src+n) and same-addr.
	ovLengths := []uint32{1, 16, 33, 64, 65, 96, 97, 128, 129, 257, 1024, 16384, 16577, 32769}
	ovDeltas := []uint32{0, 1, 7, 16, 31, 32, 63, 64, 127, 128}
	for _, n := range ovLengths {
		for _, delta := range ovDeltas {
			for _, align := range []uint32{0, 1, 31, 63} {
				base := uint32(4096) + align
				checkCopy("overlap_fwd", base, base+delta, n)
				checkCopy("overlap_bwd", base+delta, base, n)
			}
		}
	}

	// Out-of-bounds traps (including zero-length OOB).
	memSize := uint32(len(mem))
	if _, err := ins.Invoke("copy", wago.I32(int32(memSize+1)), wago.I32(0), wago.I32(0)); err == nil {
		t.Fatalf("expected OOB trap for dst=memSize+1, len=0")
	}
	if _, err := ins.Invoke("copy", wago.I32(0), wago.I32(int32(memSize-10)), wago.I32(11)); err == nil {
		t.Fatalf("expected OOB trap for src+len > memSize")
	}
}

func TestRailIRMemFillExhaustive(t *testing.T) {
	mod := buildRailIRBulkMemModule()
	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	mem := ins.Memory().UnsafeBytes()

	lengths := []uint32{
		0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64, 65,
		127, 128, 129, 255, 256, 1024, 4096, 32767, 32768, 32769, 32832, 32833, 40000, 65536,
	}
	aligns := []uint32{0, 1, 15, 31, 63, 64, 127}

	checkFill := func(name string, hasVal bool, val byte, dst, n uint32) {
		t.Helper()
		ref := make([]byte, len(mem))
		for i := range ref {
			ref[i] = byte((i*29 + 0x5A) & 0xff)
		}
		copy(mem, ref)
		for i := dst; i < dst+n; i++ {
			ref[i] = val
		}
		var err error
		if hasVal {
			_, err = ins.Invoke(name, wago.I32(int32(dst)), wago.I32(int32(uint32(val)|0x123400)), wago.I32(int32(n)))
		} else {
			_, err = ins.Invoke(name, wago.I32(int32(dst)), wago.I32(int32(n)))
		}
		if err != nil {
			t.Fatalf("%s (dst=%d n=%d): unexpected error: %v", name, dst, n, err)
		}
		if !bytes.Equal(mem, ref) {
			for i := range mem {
				if mem[i] != ref[i] {
					t.Fatalf("%s (dst=%d n=%d): mismatch at offset %d: got 0x%02x want 0x%02x",
						name, dst, n, i, mem[i], ref[i])
				}
			}
		}
	}

	for _, n := range lengths {
		for _, a := range aligns {
			dst := uint32(4096) + a
			checkFill("fill_zero", false, 0x00, dst, n)
			checkFill("fill_const", false, 0xA5, dst, n)
			checkFill("fill_dyn", true, 0x3C, dst, n)
		}
	}
}

// TestRailIRSIMDAndOptRegressions exercises RailIR v128 SIMD lowering (literal pool,
// bitmask on compare-mask and arbitrary non-mask inputs, any_true branch fusion,
// v128 live across calls and under spill pressure, i64x2.mul, narrow, swizzle/shuffle),
// EXTR fusion, De Morgan range check, and direct inline local globals alongside imports.
func TestRailIRSIMDAndOptRegressions(t *testing.T) {
	typeSec := []byte{
		4,
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> i32
		0x60, 2, 0x7f, 0x7f, 1, 0x7f, // type 1: (i32, i32) -> i32
		0x60, 0, 1, 0x7f, // type 2: () -> i32
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 3: (i32, i32, i32) -> i32
	}
	// Import 1 i32 global ("env"."imp_g") to verify direct local global offsets account for imports.
	importSec := []byte{
		1,
		3, 'e', 'n', 'v',
		5, 'i', 'm', 'p', '_', 'g',
		0x03, 0x7f, 0x01, // mutable i32 global
	}
	// 4 local globals: g1 (i32 mut), g2 (i64 mut), g3 (v128 mut), g4 (i32 mut)
	var globalSec []byte
	globalSec = append(globalSec, 4)
	globalSec = append(globalSec, 0x7f, 0x01, 0x41, 0x0a, 0x0b) // g1 = 10
	globalSec = append(globalSec, 0x7e, 0x01, 0x42, 0x14, 0x0b) // g2 = 20
	globalSec = append(globalSec, 0x7b, 0x01)                   // g3 = v128
	globalSec = appendV128Const(globalSec, [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	globalSec = append(globalSec, 0x0b)
	globalSec = append(globalSec, 0x7f, 0x01, 0x41, 0x2a, 0x0b) // g4 = 42

	// func 0: helper_clobber(x) -> x + 1 (also mutates g4 so caller must not keep stale cached value)
	// func 1: simd_bitmask_and_call(ptr, iters) -> i32
	// func 2: simd_spill_pressure(ptr, iters) -> i32
	// func 3: extr_and_range_globals(a, b, x) -> i32
	funcSec := []byte{4, 0, 1, 1, 3}
	memSec := []byte{1, 0x00, 1}
	exportSec := []byte{
		3,
		12, 's', 'i', 'm', 'd', '_', 'b', 'i', 't', 'm', 'a', 's', 'k', 0x00, 1,
		10, 's', 'i', 'm', 'd', '_', 's', 'p', 'i', 'l', 'l', 0x00, 2,
		10, 'e', 'x', 't', 'r', '_', 'r', 'a', 'n', 'g', 'e', 0x00, 3,
	}

	// func 0: helper_clobber(x): g4 = g4 + 1; return x + g4
	var f0 []byte
	f0 = append(f0, 0x23, 4, 0x41, 0x01, 0x6a, 0x24, 4) // g4++
	f0 = append(f0, 0x20, 0, 0x23, 4, 0x6a, 0x0b)       // x + g4

	// func 1: simd_bitmask(ptr, iters):
	// Holds 2 v128 values across a call to func 0 (testing full 128-bit preservation, not 64-bit!),
	// tests i8x16.bitmask on BOTH a non-mask raw loaded vector AND a compare-mask vector,
	// tests v128.any_true fused with br_if, and tests v128 literal pool constant in a loop.
	var f1 []byte
	// locals: 2: i32 acc, 3: v128 vKeep0, 4: v128 vKeep1, 5: v128 vTmp
	f1 = appendV128Const(f1, [16]byte{0x10, 0x21, 0x32, 0x43, 0x54, 0x65, 0x76, 0x87, 0x98, 0xa9, 0xba, 0xcb, 0xdc, 0xed, 0xfe, 0x0f})
	f1 = append(f1, 0x21, 3) // vKeep0
	f1 = appendV128Const(f1, [16]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80})
	f1 = append(f1, 0x21, 4)    // vKeep1
	f1 = append(f1, 0x03, 0x40) // loop
	// Load 16 raw bytes at [ptr] -> vTmp
	f1 = append(f1, 0x20, 0)
	f1 = appendV128Op(f1, 0) // v128.load align=0 off=0
	f1 = append(f1, 0x00, 0x00)
	f1 = append(f1, 0x22, 5) // local.tee vTmp
	// Bitmask on ARBITRARY non-mask bytes (must NOT skip sshr!)
	f1 = appendV128Op(f1, 100)              // i8x16.bitmask
	f1 = append(f1, 0x20, 2, 0x6a, 0x21, 2) // acc += raw_bitmask
	// Compare mask: (vTmp == 0x22) | (vTmp == 0x5c) -> bitmask
	f1 = append(f1, 0x20, 5)
	f1 = appendV128Const(f1, [16]byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22})
	f1 = appendV128Op(f1, 35) // i8x16.eq
	f1 = append(f1, 0x20, 5)
	f1 = appendV128Const(f1, [16]byte{0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c, 0x5c})
	f1 = appendV128Op(f1, 35)               // i8x16.eq
	f1 = appendV128Op(f1, 80)               // v128.or
	f1 = appendV128Op(f1, 100)              // i8x16.bitmask
	f1 = append(f1, 0x20, 2, 0x6a, 0x21, 2) // acc += cmp_bitmask
	// Call func 0 while vKeep0 and vKeep1 are live!
	f1 = append(f1, 0x20, 2, 0x10, 0x00, 0x21, 2)
	// Test v128.any_true branch fusion inside a block:
	f1 = append(f1, 0x02, 0x40) // block
	f1 = append(f1, 0x20, 5)
	f1 = appendV128Op(f1, 83)                           // v128.any_true
	f1 = append(f1, 0x0d, 0x00)                         // br_if 0
	f1 = append(f1, 0x20, 2, 0x41, 0x07, 0x6a, 0x21, 2) // skipped when any_true
	f1 = append(f1, 0x0b)                               // end block
	// Decrement iters and loop
	f1 = append(f1, 0x20, 1, 0x41, 0x01, 0x6b, 0x22, 1, 0x0d, 0x00)
	f1 = append(f1, 0x0b) // end loop
	// Extract high lanes (lane 15 and lane 1) of vKeep0 and vKeep1 to prove upper 64 bits survived call!
	f1 = append(f1, 0x20, 3)
	f1 = appendV128Op(f1, 22) // i8x16.extract_lane_u
	f1 = append(f1, 14)       // 0xfe
	f1 = append(f1, 0x20, 4)
	f1 = appendV128Op(f1, 22) // i8x16.extract_lane_u
	f1 = append(f1, 15)       // 0x80
	f1 = append(f1, 0x6a, 0x20, 2, 0x6a, 0x0b)

	// func 2: simd_spill(ptr, iters):
	// Creates 18 live v128 locals across a loop, forcing 16B-aligned FP spills/reloads in RailIR,
	// and exercises i64x2.mul + i32x4.dot_i16x8_s + i8x16.narrow_i16x8_u.
	var f2 []byte
	const nVec = 18
	for i := 0; i < nVec; i++ {
		var c [16]byte
		for lane := 0; lane < 16; lane++ {
			c[lane] = byte((i*13 + lane*3 + 1) & 0xff)
		}
		f2 = appendV128Const(f2, c)
		f2 = append(f2, 0x21, byte(2+i))
	}
	f2 = append(f2, 0x03, 0x40) // loop
	for i := 0; i < nVec; i++ {
		f2 = append(f2, 0x20, byte(2+i), 0x20, 0)
		f2 = appendV128Op(f2, 0) // v128.load
		f2 = append(f2, 0x00, 0x00)
		f2 = appendV128Op(f2, 110) // i8x16.add
		f2 = append(f2, 0x21, byte(2+i))
	}
	f2 = append(f2, 0x20, 1, 0x41, 0x01, 0x6b, 0x22, 1, 0x0d, 0x00)
	f2 = append(f2, 0x0b) // end loop
	// Fold all 18 vectors with xor, then extract high+low i32 lanes.
	f2 = append(f2, 0x20, 2)
	for i := 1; i < nVec; i++ {
		f2 = append(f2, 0x20, byte(2+i))
		f2 = appendV128Op(f2, 81) // v128.xor
	}
	f2 = append(f2, 0x22, 2)
	f2 = appendV128Op(f2, 27) // i32x4.extract_lane 0
	f2 = append(f2, 0)
	f2 = append(f2, 0x20, 2)
	f2 = appendV128Op(f2, 27) // i32x4.extract_lane 3 (upper 64 bits!)
	f2 = append(f2, 3)
	f2 = append(f2, 0x73, 0x0b) // i32.xor

	// func 3: extr_range(a, b, x):
	// Exercises: (a << 7) | (b >>> 25) (EXTR), De Morgan (x < 10) || (x > 25),
	// and reading/writing local globals g1, g2, g4 + imported global g0 across a call.
	var f3 []byte
	// local 3: i32 i, local 4: i32 res
	f3 = appendI32Const(f3, 2)
	f3 = append(f3, 0x21, 3)
	f3 = append(f3, 0x03, 0x40) // loop
	// EXTR: (a << 7) | (b >>> 25)
	f3 = append(f3, 0x20, 0, 0x41, 7, 0x74)  // a << 7
	f3 = append(f3, 0x20, 1, 0x41, 25, 0x76) // b >>> 25
	f3 = append(f3, 0x72)                    // or
	// De Morgan range check: (x <u 10) | (x >u 25)
	f3 = append(f3, 0x20, 2, 0x41, 10, 0x49)            // x <u 10
	f3 = append(f3, 0x20, 2, 0x41, 25, 0x4b)            // x >u 25
	f3 = append(f3, 0x72)                               // or
	f3 = append(f3, 0x04, 0x40)                         // if out-of-range
	f3 = append(f3, 0x23, 1, 0x41, 0x01, 0x6a, 0x24, 1) // g1++
	f3 = append(f3, 0x0b)
	// Read g0 (imported), g1 (local), call func 0 (which mutates g4), read g4 (local).
	f3 = append(f3, 0x23, 0, 0x6a, 0x23, 1, 0x6a)
	f3 = append(f3, 0x20, 4, 0x10, 0x00, 0x6a, 0x23, 4, 0x6a)
	f3 = append(f3, 0x21, 4) // res = ...
	f3 = append(f3, 0x20, 3, 0x41, 0x01, 0x6b, 0x22, 3, 0x0d, 0x00)
	f3 = append(f3, 0x0b)
	f3 = append(f3, 0x20, 4, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 4)
	codeSec = append(codeSec, encodeWasmFunc(nil, f0)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{1, 0x7f}, {3, 0x7b}}, f1)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{nVec, 0x7b}}, f2)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{2, 0x7f}}, f3)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(2, importSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(6, globalSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)

	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()

	impGlobal := wago.NewGlobalI32(100, true)
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{
		Imports: wago.NewImports().Global("env", "imp_g", impGlobal),
	})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	mem := ins.Memory().UnsafeBytes()
	// Populate [0..15] with tricky non-mask bytes (0x80, 0x7f, 0x81, 0x00, 0xff) AND 0x22 / 0x5c.
	testVec := [16]byte{0x80, 0x7f, 0x22, 0x81, 0x5c, 0x00, 0xff, 0x01, 0x82, 0x22, 0x7e, 0x5c, 0xfe, 0x00, 0x80, 0x40}
	copy(mem[:16], testVec[:])

	// 1. Test simd_bitmask (3 iterations).
	rawMask := uint32(0)
	cmpMask := uint32(0)
	for i, b := range testVec {
		if b&0x80 != 0 {
			rawMask |= 1 << i
		}
		if b == 0x22 || b == 0x5c {
			cmpMask |= 1 << i
		}
	}
	g4 := uint32(42)
	wantAcc := uint32(0)
	for iter := 0; iter < 3; iter++ {
		wantAcc += rawMask
		wantAcc += cmpMask
		g4++
		wantAcc += g4 // helper_clobber returns acc + g4
	}
	wantF1 := wantAcc + 0xfe + 0x80

	got, err := ins.Invoke("simd_bitmask", wago.I32(0), wago.I32(3))
	if err != nil {
		t.Fatalf("simd_bitmask: %v", err)
	}
	if uint32(wago.AsI32(got[0])) != wantF1 {
		t.Fatalf("simd_bitmask: got 0x%x, want 0x%x (rawMask=0x%x cmpMask=0x%x)", uint32(wago.AsI32(got[0])), wantF1, rawMask, cmpMask)
	}

	// 2. Test simd_spill (5 iterations).
	var vecs [nVec][16]byte
	for i := 0; i < nVec; i++ {
		for lane := 0; lane < 16; lane++ {
			vecs[i][lane] = byte((i*13 + lane*3 + 1) & 0xff)
		}
	}
	for iter := 0; iter < 5; iter++ {
		for i := 0; i < nVec; i++ {
			for lane := 0; lane < 16; lane++ {
				vecs[i][lane] += testVec[lane]
			}
		}
	}
	folded := vecs[0]
	for i := 1; i < nVec; i++ {
		for lane := 0; lane < 16; lane++ {
			folded[lane] ^= vecs[i][lane]
		}
	}
	wantSpill := binary.LittleEndian.Uint32(folded[0:4]) ^ binary.LittleEndian.Uint32(folded[12:16])
	gotSpill, err := ins.Invoke("simd_spill", wago.I32(0), wago.I32(5))
	if err != nil {
		t.Fatalf("simd_spill: %v", err)
	}
	if uint32(wago.AsI32(gotSpill[0])) != wantSpill {
		t.Fatalf("simd_spill: got 0x%08x, want 0x%08x", uint32(wago.AsI32(gotSpill[0])), wantSpill)
	}

	// 3. Test extr_range + imported & local globals across boundary values.
	g1 := uint32(10)
	for _, x := range []uint32{0, 9, 10, 17, 25, 26, 0xffffffff} {
		a := uint32(0x12345678)
		b := uint32(0x9abcdef0)
		extr := (a << 7) | (b >> 25)
		res := uint32(0)
		for iter := 0; iter < 2; iter++ {
			if x < 10 || x > 25 {
				g1++
			}
			g4++
			res = extr + 100 + g1 + (res + g4) + g4
		}
		gotExtr, err := ins.Invoke("extr_range", wago.I32(int32(a)), wago.I32(int32(b)), wago.I32(int32(x)))
		if err != nil {
			t.Fatalf("extr_range(x=%d): %v", x, err)
		}
		if uint32(wago.AsI32(gotExtr[0])) != res {
			t.Fatalf("extr_range(x=%d): got 0x%08x, want 0x%08x", x, uint32(wago.AsI32(gotExtr[0])), res)
		}
	}
}

func appendI64Const(dst []byte, v int64) []byte {
	dst = append(dst, 0x42)
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && (b&0x40) == 0) || (v == -1 && (b&0x40) != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func encodeWasmExport(name string, kind byte, idx uint32) []byte {
	var out []byte
	out = encodeLEBU32(out, uint32(len(name)))
	out = append(out, name...)
	out = append(out, kind)
	out = encodeLEBU32(out, idx)
	return out
}

func TestRailIRGeneralOptimizations(t *testing.T) {
	// Types:
	// 0: (i64) -> (i64)                 prefix_xor
	// 1: (i64, i64, i64, i32) -> (i64)  demorgan_csinv
	// 2: (i64, i64) -> (i64)            umulh_schoolbook
	// 3: (i32) -> (i64)                 bitmask4_i64
	// 4: (i32, i64) -> (i32)            bitscan_predicated
	// 5: (i32, i32) -> (i32)            safe_cond_load
	// 6: (i32, i32, i32) -> (i32)       memcopy_preserve_fp
	// 7: (i32) -> (i32)                 private_global_signed_range
	var typeSec []byte
	typeSec = encodeLEBU32(typeSec, 8)
	typeSec = append(typeSec, 0x60, 1, 0x7e, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 4, 0x7e, 0x7e, 0x7e, 0x7f, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 2, 0x7e, 0x7e, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 1, 0x7f, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 2, 0x7f, 0x7e, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 2, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 1, 0x7f, 1, 0x7f)

	var funcSec []byte
	funcSec = encodeLEBU32(funcSec, 8)
	funcSec = append(funcSec, 0, 1, 2, 3, 4, 5, 6, 7)

	// Memory: 12 pages (768 KiB) to test >= 256 KiB streaming memory.copy boundaries.
	var memSec []byte
	memSec = encodeLEBU32(memSec, 1)
	memSec = append(memSec, 0x00)
	memSec = encodeLEBU32(memSec, 12)

	// Private mutable global g0 (dead-on-entry in func 7, never accessed elsewhere).
	var globalSec []byte
	globalSec = encodeLEBU32(globalSec, 1)
	globalSec = append(globalSec, 0x7f, 0x01, 0x41, 0x00, 0x0b)

	var exportSec []byte
	exportSec = encodeLEBU32(exportSec, 9)
	exportSec = append(exportSec, encodeWasmExport("memory", 0x02, 0)...)
	exportSec = append(exportSec, encodeWasmExport("prefix_xor", 0x00, 0)...)
	exportSec = append(exportSec, encodeWasmExport("demorgan_csinv", 0x00, 1)...)
	exportSec = append(exportSec, encodeWasmExport("umulh_schoolbook", 0x00, 2)...)
	exportSec = append(exportSec, encodeWasmExport("bitmask4_i64", 0x00, 3)...)
	exportSec = append(exportSec, encodeWasmExport("bitscan_predicated", 0x00, 4)...)
	exportSec = append(exportSec, encodeWasmExport("safe_cond_load", 0x00, 5)...)
	exportSec = append(exportSec, encodeWasmExport("memcopy_preserve_fp", 0x00, 6)...)
	exportSec = append(exportSec, encodeWasmExport("private_global_signed_range", 0x00, 7)...)

	// Helper to ensure RailIR compiles straight-line test functions (SIMD presence).
	var simdNop []byte
	simdNop = appendV128Const(simdNop, [16]byte{})
	simdNop = append(simdNop, 0x1a) // drop

	// func 0: prefix_xor(x) with permuted shift order {4, 1, 16, 2, 32, 8}.
	f0 := append([]byte(nil), simdNop...)
	f0 = append(f0, 0x20, 0)
	for _, sh := range []int64{4, 1, 16, 2, 32, 8} {
		// local 0 = local 0 ^ (local 0 << sh)
		f0 = append(f0, 0x20, 0)
		f0 = appendI64Const(f0, sh)
		f0 = append(f0, 0x86, 0x85, 0x22, 0) // i64.shl, i64.xor, local.tee 0
	}
	f0 = append(f0, 0x0b)

	// func 1: demorgan_csinv(x, y, z, cond):
	// t = select(~x, x, cond)  [CSINV]
	// return z & (~t & ~y)     [De Morgan -> z & ~(t|y) -> ORR + BIC]
	f1 := append([]byte(nil), simdNop...)
	// local 4: t (i64)
	f1 = append(f1, 0x20, 0)
	f1 = appendI64Const(f1, -1)
	f1 = append(f1, 0x85)             // ~x
	f1 = append(f1, 0x20, 0)          // x
	f1 = append(f1, 0x20, 3, 0x1b)    // select(~x, x, cond)
	f1 = append(f1, 0x21, 4)          // t = ...
	f1 = append(f1, 0x20, 2)          // z
	f1 = append(f1, 0x20, 4)          // t
	f1 = appendI64Const(f1, -1)       // -1
	f1 = append(f1, 0x85)             // ~t
	f1 = append(f1, 0x20, 1)          // y
	f1 = appendI64Const(f1, -1)       // -1
	f1 = append(f1, 0x85)             // ~y
	f1 = append(f1, 0x83, 0x83, 0x0b) // (~t & ~y), z & ...

	// func 2: umulh_schoolbook(a, b): 3-term schoolbook 64x64->hi64.
	// lo(x) = x & 0xFFFFFFFF, hi(x) = x >>u 32
	// ll = lo(a)*lo(b), lh = lo(a)*hi(b), hl = hi(a)*lo(b), hh = hi(a)*hi(b)
	// mid = (ll >>u 32) + lo(lh) + lo(hl)
	// return hh + (lh >>u 32) + (hl >>u 32) + (mid >>u 32)
	f2 := append([]byte(nil), simdNop...)
	// locals: 2=aLo, 3=aHi, 4=bLo, 5=bHi, 6=lh, 7=hl, 8=mid
	f2 = append(f2, 0x20, 0)
	f2 = appendI64Const(f2, 0xFFFFFFFF)
	f2 = append(f2, 0x83, 0x21, 2) // aLo
	f2 = append(f2, 0x20, 0)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x21, 3) // aHi
	f2 = append(f2, 0x20, 1)
	f2 = appendI64Const(f2, 0xFFFFFFFF)
	f2 = append(f2, 0x83, 0x21, 4) // bLo
	f2 = append(f2, 0x20, 1)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x21, 5) // bHi
	// lh = aLo * bHi, hl = aHi * bLo
	f2 = append(f2, 0x20, 2, 0x20, 5, 0x7e, 0x21, 6)
	f2 = append(f2, 0x20, 3, 0x20, 4, 0x7e, 0x21, 7)
	// mid = ((aLo * bLo) >>u 32) + (lh & 0xFFFFFFFF) + (hl & 0xFFFFFFFF)
	f2 = append(f2, 0x20, 2, 0x20, 4, 0x7e)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88)
	f2 = append(f2, 0x20, 6)
	f2 = appendI64Const(f2, 0xFFFFFFFF)
	f2 = append(f2, 0x83, 0x7c)
	f2 = append(f2, 0x20, 7)
	f2 = appendI64Const(f2, 0xFFFFFFFF)
	f2 = append(f2, 0x83, 0x7c, 0x21, 8)
	// hh + (lh >> 32) + (hl >> 32) + (mid >> 32)
	f2 = append(f2, 0x20, 3, 0x20, 5, 0x7e)
	f2 = append(f2, 0x20, 6)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x7c)
	f2 = append(f2, 0x20, 7)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x7c)
	f2 = append(f2, 0x20, 8)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x7c, 0x0b)

	// func 3: bitmask4_i64(ptr): 4-way i8x16.bitmask -> i64 on both compare masks and raw non-mask bytes.
	// Returns cmp_bitmask64 ^ raw_bitmask64.
	var f3 []byte
	// locals: 1..4 = v128, 5 = cmpMask64 (i64)
	for i := uint32(0); i < 4; i++ {
		f3 = append(f3, 0x20, 0)
		f3 = appendV128Op(f3, 0) // v128.load
		f3 = append(f3, 0x00)
		f3 = encodeLEBU32(f3, i*16)
		f3 = append(f3, 0x21, byte(1+i))
	}
	// Compare masks (== 0x22) combined via i64 shifts/or -> triggers 4-way bitmask tree.
	for i := uint32(0); i < 4; i++ {
		f3 = append(f3, 0x20, byte(1+i))
		f3 = appendV128Const(f3, [16]byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22})
		f3 = appendV128Op(f3, 35)  // i8x16.eq
		f3 = appendV128Op(f3, 100) // i8x16.bitmask
		f3 = append(f3, 0xad)      // i64.extend_i32_u
		if i > 0 {
			f3 = appendI64Const(f3, int64(i*16))
			f3 = append(f3, 0x86, 0x84) // i64.shl, i64.or
		}
	}
	f3 = append(f3, 0x21, 5)
	// Raw non-mask 4-way bitmask (must still extract MSB!).
	for i := uint32(0); i < 4; i++ {
		f3 = append(f3, 0x20, byte(1+i))
		f3 = appendV128Op(f3, 100) // i8x16.bitmask
		f3 = append(f3, 0xad)      // i64.extend_i32_u
		if i > 0 {
			f3 = appendI64Const(f3, int64(i*16))
			f3 = append(f3, 0x86, 0x84)
		}
	}
	f3 = append(f3, 0x20, 5, 0x85, 0x0b)

	// func 4: bitscan_predicated(base, mask):
	// Loads [base..base+127] (proving base..base+128 safe), then runs a Kernighan
	// bit-scan loop on UTF-16 code units at [base + ctz(mask)*2], updating depth (+1 on '['/'{',
	// -1 on ']'/'}') and returning `base + ctz*2 + 2` immediately when depth hits 0, else -depth.
	var f4 []byte
	// locals: 2=depth(i32), 3=pos(i32), 4=ch(i32), 5=vDummy(v128)
	// Dominating load of [base + 112 .. base + 127] (proves 128B range).
	f4 = append(f4, 0x20, 0)
	f4 = appendV128Op(f4, 0) // v128.load offset=112
	f4 = append(f4, 0x00)
	f4 = encodeLEBU32(f4, 112)
	f4 = append(f4, 0x21, 5)
	// depth = 1
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x21, 2)
	// if mask != 0:
	f4 = append(f4, 0x20, 1, 0x50, 0x45, 0x04, 0x40) // i64.eqz, i32.eqz, if
	f4 = append(f4, 0x03, 0x40)                      // loop
	// pos = base + i32.wrap_i64(ctz(mask) << 1)
	f4 = append(f4, 0x20, 0, 0x20, 1, 0x7a) // local 0, local 1, i64.ctz
	f4 = appendI64Const(f4, 1)
	f4 = append(f4, 0x86, 0xa7, 0x6a, 0x22, 3) // i64.shl, i32.wrap_i64, i32.add, local.tee 3
	// mask &= mask - 1
	f4 = append(f4, 0x20, 1, 0x20, 1)
	f4 = appendI64Const(f4, 1)
	f4 = append(f4, 0x7d, 0x83, 0x21, 1)
	// ch = i32.load16_u(pos) & ~0x20
	f4 = append(f4, 0x2f, 0x00, 0x00) // i32.load16_u align=0 off=0 (consumes tee 3)
	f4 = appendI32Const(f4, 0xffdf)
	f4 = append(f4, 0x71, 0x22, 4) // i32.and, local.tee 4
	// if ch == 0x5b: depth++ else if ch == 0x5d: depth--; if depth == 0 return pos + 2
	f4 = appendI32Const(f4, 0x5b)
	f4 = append(f4, 0x46, 0x04, 0x40) // i32.eq, if
	f4 = append(f4, 0x20, 2)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x6a, 0x21, 2)
	f4 = append(f4, 0x05) // else
	f4 = append(f4, 0x20, 4)
	f4 = appendI32Const(f4, 0x5d)
	f4 = append(f4, 0x46, 0x04, 0x40) // i32.eq, if
	f4 = append(f4, 0x20, 2)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x6b, 0x22, 2, 0x45, 0x04, 0x40) // depth--, if depth == 0
	f4 = append(f4, 0x20, 3)
	f4 = appendI32Const(f4, 2)
	f4 = append(f4, 0x6a, 0x0f) // return pos + 2
	f4 = append(f4, 0x0b, 0x0b, 0x0b)
	// br_if 0 (mask != 0)
	f4 = append(f4, 0x20, 1, 0x50, 0x45, 0x0d, 0x00)
	f4 = append(f4, 0x0b, 0x0b) // end loop, end if
	// return -depth
	f4 = appendI32Const(f4, 0)
	f4 = append(f4, 0x20, 2, 0x6b, 0x0b)

	// func 5: safe_cond_load(ptr, cond):
	// Loads [ptr] (making ptr a dominating safe address), then if cond != 0 loads [ptr - 2] == 0x5c.
	// Must NOT trap when ptr == 0 and cond == 0 (ptr - 2 == 0xFFFFFFFE OOB!), MUST trap when ptr == 0 and cond != 0!
	f5 := append([]byte(nil), simdNop...)
	// local 2: dummy (i32), local 3: res (i32)
	f5 = append(f5, 0x20, 0, 0x2f, 0x00, 0x00, 0x21, 2) // dummy = load16_u(ptr)
	f5 = append(f5, 0x20, 1, 0x04, 0x7f)                // if cond != 0 -> i32
	f5 = append(f5, 0x20, 0)
	f5 = appendI32Const(f5, 2)
	f5 = append(f5, 0x6b, 0x2f, 0x00, 0x00) // load16_u(ptr - 2)
	f5 = appendI32Const(f5, 0x5c)
	f5 = append(f5, 0x46) // == 0x5c
	f5 = append(f5, 0x05) // else
	f5 = appendI32Const(f5, 0)
	f5 = append(f5, 0x0b, 0x21, 3)
	f5 = append(f5, 0x20, 3, 0x20, 2, 0x6a, 0x0b)

	// func 6: memcopy_preserve_fp(dst, src, n):
	// Keeps 6 live v128 vectors across memory.copy (forces q2..q5 live!) and verifies they survive >= 256 KiB copy!
	var f6 []byte
	// locals: 3..8 = v128
	for i := 0; i < 6; i++ {
		var c [16]byte
		for lane := 0; lane < 16; lane++ {
			c[lane] = byte(0x10 + i*17 + lane)
		}
		f6 = appendV128Const(f6, c)
		f6 = append(f6, 0x21, byte(3+i))
	}
	f6 = append(f6, 0x20, 0, 0x20, 1, 0x20, 2, 0xfc, 0x0a, 0x00, 0x00) // memory.copy
	f6 = append(f6, 0x20, 3)
	for i := 1; i < 6; i++ {
		f6 = append(f6, 0x20, byte(3+i))
		f6 = appendV128Op(f6, 81) // v128.xor
	}
	f6 = append(f6, 0x22, 3)
	f6 = appendV128Op(f6, 27) // i32x4.extract_lane 0
	f6 = append(f6, 0)
	f6 = append(f6, 0x20, 3)
	f6 = appendV128Op(f6, 27) // i32x4.extract_lane 3
	f6 = append(f6, 3)
	f6 = append(f6, 0x73, 0x0b)

	// func 7: private_global_signed_range(x):
	// Dead-on-entry private global g0 + signed range check (x >=s -10 && x <=s 5).
	f7 := append([]byte(nil), simdNop...)
	f7 = appendI32Const(f7, 7)
	f7 = append(f7, 0x24, 0) // g0 = 7 (dead-on-entry!)
	// if x >=s -10 && x <=s 5: g0 = g0 + x + 100
	f7 = append(f7, 0x20, 0)
	f7 = appendI32Const(f7, -10)
	f7 = append(f7, 0x4e) // i32.ge_s
	f7 = append(f7, 0x20, 0)
	f7 = appendI32Const(f7, 5)
	f7 = append(f7, 0x4c, 0x71, 0x04, 0x40) // i32.le_s, i32.and, if
	f7 = append(f7, 0x23, 0, 0x20, 0, 0x6a)
	f7 = appendI32Const(f7, 100)
	f7 = append(f7, 0x6a, 0x24, 0)
	f7 = append(f7, 0x0b)
	f7 = append(f7, 0x23, 0, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 8)
	codeSec = append(codeSec, encodeWasmFunc(nil, f0)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{1, 0x7e}}, f1)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{7, 0x7e}}, f2)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{4, 0x7b}, {1, 0x7e}}, f3)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{3, 0x7f}, {1, 0x7b}}, f4)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{2, 0x7f}}, f5)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{6, 0x7b}}, f6)...)
	codeSec = append(codeSec, encodeWasmFunc(nil, f7)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(6, globalSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)

	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()

	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	// 1. prefix_xor (PMULL / 6-stage XOR-prefix-sum).
	for _, x := range []uint64{0, 1, 2, 1 << 63, ^uint64(0), 0x5555555555555555, 0x123456789abcdef0, 0x8000000100000001} {
		want := x
		want ^= want << 1
		want ^= want << 2
		want ^= want << 4
		want ^= want << 8
		want ^= want << 16
		want ^= want << 32
		got, err := ins.Invoke("prefix_xor", wago.I64(int64(x)))
		if err != nil {
			t.Fatalf("prefix_xor(0x%x): %v", x, err)
		}
		if uint64(wago.AsI64(got[0])) != want {
			t.Fatalf("prefix_xor(0x%x): got 0x%016x, want 0x%016x", x, uint64(wago.AsI64(got[0])), want)
		}
	}

	// 2. demorgan_csinv.
	for _, cond := range []int32{0, 1, -1} {
		x, y, z := uint64(0x0f0f0f0f12345678), uint64(0x00ff00ff87654321), uint64(0xdeadbeefcafebabe)
		tv := x
		if cond != 0 {
			tv = ^x
		}
		want := z & ((^tv) & (^y))
		got, err := ins.Invoke("demorgan_csinv", wago.I64(int64(x)), wago.I64(int64(y)), wago.I64(int64(z)), wago.I32(cond))
		if err != nil {
			t.Fatalf("demorgan_csinv: %v", err)
		}
		if uint64(wago.AsI64(got[0])) != want {
			t.Fatalf("demorgan_csinv(cond=%d): got 0x%016x, want 0x%016x", cond, uint64(wago.AsI64(got[0])), want)
		}
	}

	// 3. umulh_schoolbook.
	mulCases := [][2]uint64{
		{0, 0}, {1, ^uint64(0)}, {^uint64(0), ^uint64(0)},
		{0xFFFFFFFF, 0xFFFFFFFF}, {0x100000000, 0x100000000},
		{0xFEDCBA9876543210, 0x123456789ABCDEF1},
		{0x8000000000000001, 0x8000000000000001},
	}
	for _, tc := range mulCases {
		want, _ := bits.Mul64(tc[0], tc[1])
		got, err := ins.Invoke("umulh_schoolbook", wago.I64(int64(tc[0])), wago.I64(int64(tc[1])))
		if err != nil {
			t.Fatalf("umulh(0x%x, 0x%x): %v", tc[0], tc[1], err)
		}
		if uint64(wago.AsI64(got[0])) != want {
			t.Fatalf("umulh(0x%x, 0x%x): got 0x%016x, want 0x%016x", tc[0], tc[1], uint64(wago.AsI64(got[0])), want)
		}
	}

	// 4. bitmask4_i64.
	mem := ins.Memory().UnsafeBytes()
	var cmp64, raw64 uint64
	for i := 0; i < 64; i++ {
		var b byte
		switch i % 7 {
		case 0:
			b = 0x22
		case 1:
			b = 0x80
		case 2:
			b = 0x81
		case 3:
			b = 0x7f
		case 4:
			b = 0xff
		case 5:
			b = 0x00
		default:
			b = byte(i * 3)
		}
		mem[256+i] = b
		if b == 0x22 {
			cmp64 |= 1 << uint(i)
		}
		if b&0x80 != 0 {
			raw64 |= 1 << uint(i)
		}
	}
	gotBM, err := ins.Invoke("bitmask4_i64", wago.I32(256))
	if err != nil {
		t.Fatalf("bitmask4_i64: %v", err)
	}
	if uint64(wago.AsI64(gotBM[0])) != (cmp64 ^ raw64) {
		t.Fatalf("bitmask4_i64: got 0x%016x, want 0x%016x", uint64(wago.AsI64(gotBM[0])), cmp64^raw64)
	}

	// 5. bitscan_predicated: test at the very end of linear memory (last 128B!) so any
	// OOB access from ctz(0)==64 would trap immediately, across 0..64 bit counts & early exits.
	endBase := len(mem) - 128
	setUTF16 := func(base int, s string) uint64 {
		var mask uint64
		for i := 0; i < 64; i++ {
			ch := uint16('a')
			if i < len(s) {
				ch = uint16(s[i])
			}
			binary.LittleEndian.PutUint16(mem[base+i*2:], ch)
			if ch == '{' || ch == '}' || ch == '[' || ch == ']' {
				mask |= 1 << uint(i)
			}
		}
		return mask
	}
	scanCases := []struct {
		s    string
		want int32
	}{
		{"aaaa", -1},                       // 0 bits
		{"}", int32(endBase + 2)},          // 1 bit, immediate exit
		{"{", -2},                          // 1 bit, no exit
		{"{}", -1},                         // 2 bits, no exit
		{"{}}", int32(endBase + 6)},        // 3 bits, exit on bit 2
		{"{[}]", -1},                       // 4 bits, no exit
		{"{[}]}", int32(endBase + 10)},     // 5 bits, exit on bit 4
		{"{}{}{}", -1},                     // 6 bits, no exit
		{"{}{}{}}", int32(endBase + 14)},   // 7 bits, exit on bit 6
		{"{}{}{}{}", -1},                   // 8 bits, no exit
		{"{}{}{}{}}", int32(endBase + 18)}, // 9 bits, exit on bit 8
		{"{{{{{{{{{{}}}}}}}}}}}", int32(endBase + 42)},                           // 21 bits, exit at bit 20
		{"{{{{{{{{{{{{{{{{{{{{{{{{{{{{{{{{}}}}}}}}}}}}}}}}}}}}}}}}}}}}}}}}", -1}, // 64 bits
	}
	for _, tc := range scanCases {
		mask := setUTF16(endBase, tc.s)
		got, err := ins.Invoke("bitscan_predicated", wago.I32(int32(endBase)), wago.I64(int64(mask)))
		if err != nil {
			t.Fatalf("bitscan_predicated(%q): %v", tc.s, err)
		}
		if wago.AsI32(got[0]) != tc.want {
			t.Fatalf("bitscan_predicated(%q): got %d, want %d", tc.s, wago.AsI32(got[0]), tc.want)
		}
	}

	// 6. safe_cond_load: ptr=0, cond=0 must NOT trap (even though ptr-2 wraps to 0xFFFFFFFE);
	// ptr=0, cond=1 MUST trap OOB; ptr=4, mem[2]=0x5c must return 1+mem[4].
	binary.LittleEndian.PutUint16(mem[0:], 0x1234)
	binary.LittleEndian.PutUint16(mem[2:], 0x5c)
	binary.LittleEndian.PutUint16(mem[4:], 0x0040)
	if got, err := ins.Invoke("safe_cond_load", wago.I32(0), wago.I32(0)); err != nil {
		t.Fatalf("safe_cond_load(0, 0) unexpectedly trapped: %v", err)
	} else if wago.AsI32(got[0]) != 0x1234 {
		t.Fatalf("safe_cond_load(0, 0): got 0x%x, want 0x1234", wago.AsI32(got[0]))
	}
	if _, err := ins.Invoke("safe_cond_load", wago.I32(0), wago.I32(1)); err == nil {
		t.Fatalf("safe_cond_load(0, 1) expected OOB trap, got nil")
	}
	if got, err := ins.Invoke("safe_cond_load", wago.I32(4), wago.I32(1)); err != nil {
		t.Fatalf("safe_cond_load(4, 1): %v", err)
	} else if wago.AsI32(got[0]) != 0x0041 {
		t.Fatalf("safe_cond_load(4, 1): got 0x%x, want 0x41", wago.AsI32(got[0]))
	}

	// 7. memcopy_preserve_fp across >= 256 KiB streaming tier boundaries (256B loop + 128B tail + overlap tail).
	var wantFP [16]byte
	for i := 0; i < 6; i++ {
		for lane := 0; lane < 16; lane++ {
			wantFP[lane] ^= byte(0x10 + i*17 + lane)
		}
	}
	wantFPHash := binary.LittleEndian.Uint32(wantFP[0:4]) ^ binary.LittleEndian.Uint32(wantFP[12:16])
	srcBase := 31 // deliberately unaligned!
	dstBase := 393216 + 17
	for _, n := range []int{262144, 262145, 262271, 262272, 262273, 262400, 262401, 262527, 262528, 262529, 300003} {
		for i := 0; i < n; i++ {
			mem[srcBase+i] = byte((i*31 + 7) & 0xff)
		}
		mem[dstBase-1] = 0xAA
		mem[dstBase+n] = 0x55
		for i := 0; i < n; i++ {
			mem[dstBase+i] = 0xEE
		}
		got, err := ins.Invoke("memcopy_preserve_fp", wago.I32(int32(dstBase)), wago.I32(int32(srcBase)), wago.I32(int32(n)))
		if err != nil {
			t.Fatalf("memcopy_preserve_fp(n=%d): %v", n, err)
		}
		if uint32(wago.AsI32(got[0])) != wantFPHash {
			t.Fatalf("memcopy_preserve_fp(n=%d): FP regs clobbered! got 0x%08x, want 0x%08x", n, uint32(wago.AsI32(got[0])), wantFPHash)
		}
		if mem[dstBase-1] != 0xAA || mem[dstBase+n] != 0x55 {
			t.Fatalf("memcopy_preserve_fp(n=%d): sentinel overwritten (before=0x%x after=0x%x)", n, mem[dstBase-1], mem[dstBase+n])
		}
		for i := 0; i < n; i++ {
			if mem[dstBase+i] != mem[srcBase+i] {
				t.Fatalf("memcopy_preserve_fp(n=%d): mismatch at byte %d: got 0x%x, want 0x%x", n, i, mem[dstBase+i], mem[srcBase+i])
			}
		}
	}

	// 8. private_global_signed_range across signed boundaries (including MinInt32 / MaxInt32).
	for _, x := range []int32{-2147483648, -11, -10, -1, 0, 5, 6, 2147483647} {
		want := int32(7)
		if x >= -10 && x <= 5 {
			want = 7 + x + 100
		}
		got, err := ins.Invoke("private_global_signed_range", wago.I32(x))
		if err != nil {
			t.Fatalf("private_global_signed_range(%d): %v", x, err)
		}
		if wago.AsI32(got[0]) != want {
			t.Fatalf("private_global_signed_range(%d): got %d, want %d", x, wago.AsI32(got[0]), want)
		}
	}
}

func TestRailIRGeneralizedOptimizations(t *testing.T) {
	// Types:
	// 0: (i32) -> (i32)            prefix_xor32
	// 1: (i64, i64) -> (i64)       not_identities
	// 2: (i64, i32) -> (i64)       umulh64x32_dyn
	// 3: (i32) -> (i32)            bitmask2_i32
	// 4: (i32, i32) -> (i32)       bitscan32_byte
	// 5: (i64) -> (i32)            range64_dualcmp
	var typeSec []byte
	typeSec = encodeLEBU32(typeSec, 6)
	typeSec = append(typeSec, 0x60, 1, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 2, 0x7e, 0x7e, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 2, 0x7e, 0x7f, 1, 0x7e)
	typeSec = append(typeSec, 0x60, 1, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 2, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 1, 0x7e, 1, 0x7f)

	var funcSec []byte
	funcSec = encodeLEBU32(funcSec, 6)
	funcSec = append(funcSec, 0, 1, 2, 3, 4, 5)

	var memSec []byte
	memSec = encodeLEBU32(memSec, 1)
	memSec = append(memSec, 0x00)
	memSec = encodeLEBU32(memSec, 1) // 1 page = 64 KiB

	var exportSec []byte
	exportSec = encodeLEBU32(exportSec, 7)
	exportSec = append(exportSec, encodeWasmExport("memory", 0x02, 0)...)
	exportSec = append(exportSec, encodeWasmExport("prefix_xor32", 0x00, 0)...)
	exportSec = append(exportSec, encodeWasmExport("not_identities", 0x00, 1)...)
	exportSec = append(exportSec, encodeWasmExport("umulh64x32_dyn", 0x00, 2)...)
	exportSec = append(exportSec, encodeWasmExport("bitmask2_i32", 0x00, 3)...)
	exportSec = append(exportSec, encodeWasmExport("bitscan32_byte", 0x00, 4)...)
	exportSec = append(exportSec, encodeWasmExport("range64_dualcmp", 0x00, 5)...)

	var simdNop []byte
	simdNop = appendV128Const(simdNop, [16]byte{})
	simdNop = append(simdNop, 0x1a) // drop

	// func 0: prefix_xor32(x) with permuted shift order {8, 1, 16, 2, 4}.
	f0 := append([]byte(nil), simdNop...)
	f0 = append(f0, 0x20, 0)
	for _, sh := range []int32{8, 1, 16, 2, 4} {
		f0 = append(f0, 0x20, 0)
		f0 = appendI32Const(f0, sh)
		f0 = append(f0, 0x74, 0x73, 0x22, 0) // i32.shl, i32.xor, local.tee 0
	}
	f0 = append(f0, 0x0b)

	// func 1: not_identities(a, b) = (~(~a)) + ((~a) ^ (~b))
	f1 := append([]byte(nil), simdNop...)
	f1 = append(f1, 0x20, 0)
	f1 = appendI64Const(f1, -1)
	f1 = append(f1, 0x85)
	f1 = appendI64Const(f1, -1)
	f1 = append(f1, 0x85) // ~(~a)
	f1 = append(f1, 0x20, 0)
	f1 = appendI64Const(f1, -1)
	f1 = append(f1, 0x85) // ~a
	f1 = append(f1, 0x20, 1)
	f1 = appendI64Const(f1, -1)
	f1 = append(f1, 0x85)       // ~b
	f1 = append(f1, 0x85, 0x7c) // (~a ^ ~b), add
	f1 = append(f1, 0x0b)

	// func 2: umulh64x32_dyn(a, d): dynamic 64x32->hi64 with c = i64.extend_i32_u(d).
	// locals: 2 = c (i64)
	f2 := append([]byte(nil), simdNop...)
	f2 = append(f2, 0x20, 1, 0xad, 0x21, 2) // c = i64.extend_i32_u(d)
	// ((a >> 32) * c + (((0xFFFFFFFF & a) * c) >> 32)) >> 32
	f2 = append(f2, 0x20, 0)
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x20, 2, 0x7e) // (a >> 32) * c
	f2 = appendI64Const(f2, 0xFFFFFFFF)
	f2 = append(f2, 0x20, 0, 0x83) // 0xFFFFFFFF & a (commutative!)
	f2 = append(f2, 0x20, 2, 0x7e) // * c
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x7c) // >> 32, +
	f2 = appendI64Const(f2, 32)
	f2 = append(f2, 0x88, 0x0b) // >> 32

	// func 3: bitmask2_i32(ptr): 2-way i8x16.bitmask -> i32 (cmp mask via add, raw via or).
	// locals: 1..2 = v128, 3 = cmp32 (i32)
	var f3 []byte
	for i := uint32(0); i < 2; i++ {
		f3 = append(f3, 0x20, 0)
		f3 = appendV128Op(f3, 0) // v128.load
		f3 = append(f3, 0x00)
		f3 = encodeLEBU32(f3, i*16)
		f3 = append(f3, 0x21, byte(1+i))
	}
	// Compare mask 2-way via i32.add: bm(v0 == 0x22) + (bm(v1 == 0x22) << 16)
	f3 = append(f3, 0x20, 1)
	f3 = appendV128Const(f3, [16]byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22})
	f3 = appendV128Op(f3, 35)  // i8x16.eq
	f3 = appendV128Op(f3, 100) // i8x16.bitmask
	f3 = append(f3, 0x20, 2)
	f3 = appendV128Const(f3, [16]byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22})
	f3 = appendV128Op(f3, 35)
	f3 = appendV128Op(f3, 100)
	f3 = appendI32Const(f3, 16)
	f3 = append(f3, 0x74, 0x6a, 0x21, 3) // shl 16, add, set 3
	// Raw 2-way via i32.or: (bm(v1) << 16) | bm(v0) (commuted!)
	f3 = append(f3, 0x20, 2)
	f3 = appendV128Op(f3, 100)
	f3 = appendI32Const(f3, 16)
	f3 = append(f3, 0x74)
	f3 = append(f3, 0x20, 1)
	f3 = appendV128Op(f3, 100)
	f3 = append(f3, 0x72, 0x20, 3, 0x73, 0x0b) // i32.or, xor cmp32

	// func 4: bitscan32_byte(base, mask32):
	// Dominating v128.load at base+16 (proves 32B range), then 32-bit Kernighan loop
	// using `m ^= m & (0 - m)` and byte load `i32.load8_u(base + ctz(m))`.
	// locals: 2=depth(i32), 3=pos(i32), 4=ch(i32), 5=vDummy(v128)
	var f4 []byte
	f4 = append(f4, 0x20, 0)
	f4 = appendV128Op(f4, 0) // v128.load offset=16
	f4 = append(f4, 0x00)
	f4 = encodeLEBU32(f4, 16)
	f4 = append(f4, 0x21, 5)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x21, 2) // depth = 1
	f4 = append(f4, 0x20, 1, 0x04, 0x40)
	f4 = append(f4, 0x03, 0x40) // loop
	// pos = base + i32.ctz(mask32)
	f4 = append(f4, 0x20, 0, 0x20, 1, 0x68, 0x6a, 0x22, 3)
	// mask32 ^= mask32 & (0 - mask32)
	f4 = append(f4, 0x20, 1, 0x20, 1)
	f4 = appendI32Const(f4, 0)
	f4 = append(f4, 0x20, 1, 0x6b, 0x71, 0x73, 0x21, 1)
	// ch = i32.load8_u(pos) & 0xdf
	f4 = append(f4, 0x2d, 0x00, 0x00) // i32.load8_u align=0 off=0
	f4 = appendI32Const(f4, 0xdf)
	f4 = append(f4, 0x71, 0x22, 4)
	f4 = appendI32Const(f4, 0x5b)
	f4 = append(f4, 0x46, 0x04, 0x40)
	f4 = append(f4, 0x20, 2)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x6a, 0x21, 2)
	f4 = append(f4, 0x05)
	f4 = append(f4, 0x20, 4)
	f4 = appendI32Const(f4, 0x5d)
	f4 = append(f4, 0x46, 0x04, 0x40)
	f4 = append(f4, 0x20, 2)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x6b, 0x22, 2, 0x45, 0x04, 0x40)
	f4 = append(f4, 0x20, 3)
	f4 = appendI32Const(f4, 1)
	f4 = append(f4, 0x6a, 0x0f) // return pos + 1
	f4 = append(f4, 0x0b, 0x0b, 0x0b)
	f4 = append(f4, 0x20, 1, 0x0d, 0x00) // br_if 0 (mask32 != 0)
	f4 = append(f4, 0x0b, 0x0b)
	f4 = appendI32Const(f4, 0)
	f4 = append(f4, 0x20, 2, 0x6b, 0x0b)

	// func 5: range64_dualcmp(x):
	// returns (1 if (-20 <=s x && x <=s 15) else 0) | (2 if (0x5b == x || x == 0x7b) else 0)
	// locals: 1=acc(i32)
	f5 := append([]byte(nil), simdNop...)
	f5 = appendI64Const(f5, -20)
	f5 = append(f5, 0x20, 0, 0x57) // -20 <=s x (commuted!)
	f5 = append(f5, 0x20, 0)
	f5 = appendI64Const(f5, 15)
	f5 = append(f5, 0x57, 0x71) // x <=s 15, i32.and
	f5 = append(f5, 0x04, 0x7f)
	f5 = appendI32Const(f5, 1)
	f5 = append(f5, 0x05)
	f5 = appendI32Const(f5, 0)
	f5 = append(f5, 0x0b, 0x21, 1)
	f5 = appendI64Const(f5, 0x5b)
	f5 = append(f5, 0x20, 0, 0x51) // 0x5b == x (commuted!)
	f5 = append(f5, 0x20, 0)
	f5 = appendI64Const(f5, 0x7b)
	f5 = append(f5, 0x51, 0x72) // x == 0x7b, i32.or
	f5 = append(f5, 0x04, 0x7f)
	f5 = appendI32Const(f5, 2)
	f5 = append(f5, 0x05)
	f5 = appendI32Const(f5, 0)
	f5 = append(f5, 0x0b, 0x20, 1, 0x72, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 6)
	codeSec = append(codeSec, encodeWasmFunc(nil, f0)...)
	codeSec = append(codeSec, encodeWasmFunc(nil, f1)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{1, 0x7e}}, f2)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{2, 0x7b}, {1, 0x7f}}, f3)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{3, 0x7f}, {1, 0x7b}}, f4)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{1, 0x7f}}, f5)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)

	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	// 1. prefix_xor32
	for _, x := range []uint32{0, 1, 2, 1 << 31, ^uint32(0), 0x55555555, 0x12345678, 0x80000001} {
		want := x
		want ^= want << 1
		want ^= want << 2
		want ^= want << 4
		want ^= want << 8
		want ^= want << 16
		got, err := ins.Invoke("prefix_xor32", wago.I32(int32(x)))
		if err != nil {
			t.Fatalf("prefix_xor32(0x%x): %v", x, err)
		}
		if uint32(wago.AsI32(got[0])) != want {
			t.Fatalf("prefix_xor32(0x%08x): got 0x%08x, want 0x%08x", x, uint32(wago.AsI32(got[0])), want)
		}
	}

	// 2. not_identities
	for _, p := range [][2]uint64{{0, 0}, {1, 2}, {0x123456789abcdef0, 0xfedcba9876543210}, {^uint64(0), 0x5555555555555555}} {
		want := p[0] + (p[0] ^ p[1])
		got, err := ins.Invoke("not_identities", wago.I64(int64(p[0])), wago.I64(int64(p[1])))
		if err != nil {
			t.Fatalf("not_identities: %v", err)
		}
		if uint64(wago.AsI64(got[0])) != want {
			t.Fatalf("not_identities: got 0x%016x, want 0x%016x", uint64(wago.AsI64(got[0])), want)
		}
	}

	// 3. umulh64x32_dyn
	for _, p := range []struct {
		a uint64
		d uint32
	}{
		{0, 0},
		{^uint64(0), ^uint32(0)},
		{0x123456789abcdef0, 0x80000001},
		{0x8000000000000000, 0xdeadbeef},
	} {
		want, _ := bits.Mul64(p.a, uint64(p.d))
		got, err := ins.Invoke("umulh64x32_dyn", wago.I64(int64(p.a)), wago.I32(int32(p.d)))
		if err != nil {
			t.Fatalf("umulh64x32_dyn: %v", err)
		}
		if uint64(wago.AsI64(got[0])) != want {
			t.Fatalf("umulh64x32_dyn(0x%x, 0x%x): got 0x%016x, want 0x%016x", p.a, p.d, uint64(wago.AsI64(got[0])), want)
		}
	}

	// 4. bitmask2_i32
	mem := ins.Memory().UnsafeBytes()
	var wantCmp, wantRaw uint32
	for i := 0; i < 32; i++ {
		var b byte
		switch i % 5 {
		case 0:
			b = 0x22
		case 1:
			b = 0x80
		case 2:
			b = 0x7f
		case 3:
			b = 0xff
		default:
			b = byte(i * 9)
		}
		mem[128+i] = b
		if b == 0x22 {
			wantCmp |= 1 << uint(i)
		}
		if b&0x80 != 0 {
			wantRaw |= 1 << uint(i)
		}
	}
	gotBM, err := ins.Invoke("bitmask2_i32", wago.I32(128))
	if err != nil {
		t.Fatalf("bitmask2_i32: %v", err)
	}
	if uint32(wago.AsI32(gotBM[0])) != (wantCmp ^ wantRaw) {
		t.Fatalf("bitmask2_i32: got 0x%08x, want 0x%08x", uint32(wago.AsI32(gotBM[0])), wantCmp^wantRaw)
	}

	// 5. bitscan32_byte at exact end of 64 KiB linear memory.
	endBase := len(mem) - 32
	for _, tc := range []struct {
		name string
		text string
	}{
		{"empty", "................................"},
		{"one_close", "..]............................."},
		{"nested_close", ".[..{..}..].]..................."},
		{"all_open", "[{[{[{[{[{[{[{[{................"},
		{"late_close", ".[.{.[.{.].}.].}..]............."},
	} {
		var mask uint32
		for i := 0; i < 32; i++ {
			ch := tc.text[i]
			mem[endBase+i] = ch
			if ch == '[' || ch == ']' || ch == '{' || ch == '}' {
				mask |= 1 << uint(i)
			}
		}
		depth := int32(1)
		want := int32(0)
		found := false
		for m := mask; m != 0; m ^= m & -m {
			idx := bits.TrailingZeros32(m)
			c := mem[endBase+idx] & 0xdf
			if c == 0x5b {
				depth++
			} else if c == 0x5d {
				depth--
				if depth == 0 {
					want = int32(endBase + idx + 1)
					found = true
					break
				}
			}
		}
		if !found {
			want = -depth
		}
		got, err := ins.Invoke("bitscan32_byte", wago.I32(int32(endBase)), wago.I32(int32(mask)))
		if err != nil {
			t.Fatalf("bitscan32_byte(%s): %v", tc.name, err)
		}
		if wago.AsI32(got[0]) != want {
			t.Fatalf("bitscan32_byte(%s): got %d, want %d", tc.name, wago.AsI32(got[0]), want)
		}
	}

	// 6. range64_dualcmp across MinInt64/MaxInt64, range boundaries, and dual-compare targets.
	for _, x := range []int64{-1 << 63, -21, -20, 0, 15, 16, 0x5a, 0x5b, 0x5c, 0x7b, 0x7c, (1 << 63) - 1} {
		want := int32(0)
		if x >= -20 && x <= 15 {
			want |= 1
		}
		if x == 0x5b || x == 0x7b {
			want |= 2
		}
		got, err := ins.Invoke("range64_dualcmp", wago.I64(x))
		if err != nil {
			t.Fatalf("range64_dualcmp(%d): %v", x, err)
		}
		if wago.AsI32(got[0]) != want {
			t.Fatalf("range64_dualcmp(%d): got %d, want %d", x, wago.AsI32(got[0]), want)
		}
	}
}

// TestRailIRSemiDiamondFlagsOnlyAndHoleRemat guards two RailIR ARM64 correctness
// regressions caught by the application corpus:
//  1. A compare consumed by both a materialized irSelect and a fused
//     irSelect(fusedCmp, 0, cond) branch terminator must not be marked flagsOnly
//     because emitting fusedCmp clobbers NZCV before loading cond.
//  2. Hole-aware inner-loop Phi coalescing must mark the donor value as
//     phiCoalesced so RematDependent cannot rematerialize a spilled add(donor, k)
//     from the donor's clobbered register inside the inner loop.
func TestRailIRSemiDiamondFlagsOnlyAndHoleRemat(t *testing.T) {
	// Types:
	// 0: (i32, i32, i32) -> (i32)  semi_flagsonly
	// 1: (i32, i32) -> (i32)       hole_remat
	var typeSec []byte
	typeSec = encodeLEBU32(typeSec, 2)
	typeSec = append(typeSec, 0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 2, 0x7f, 0x7f, 1, 0x7f)

	var funcSec []byte
	funcSec = encodeLEBU32(funcSec, 2)
	funcSec = append(funcSec, 0, 1)

	var memSec []byte
	memSec = encodeLEBU32(memSec, 1)
	memSec = append(memSec, 0x00)
	memSec = encodeLEBU32(memSec, 1)

	var exportSec []byte
	exportSec = encodeLEBU32(exportSec, 3)
	exportSec = append(exportSec, encodeWasmExport("memory", 0x02, 0)...)
	exportSec = append(exportSec, encodeWasmExport("semi_flagsonly", 0x00, 0)...)
	exportSec = append(exportSec, encodeWasmExport("hole_remat", 0x00, 1)...)

	// func 0: semi_flagsonly(flag, val, iters) -> i32
	// Loops `iters` times; each iteration has a semi-diamond:
	//   if (flag == 0) { if (val == 6) return 999; acc = 6; } else { acc = acc; }
	// With padding to pass RailIR size threshold, semi-diamond produces
	// acc = select(6, acc, flag==0) and termCond = select(val==6, 0, flag==0).
	// locals: 3=acc(i32), 4=i(i32)
	var f0 []byte
	// Pad body >= 80 bytes with v128.const+drop so RailIR always compiles f0.
	for range 2 {
		f0 = appendV128Const(f0, [16]byte{})
		f0 = append(f0, 0x1a)
	}
	f0 = appendI32Const(f0, 42)
	f0 = append(f0, 0x21, 3)    // acc = 42
	f0 = append(f0, 0x02, 0x40) // block $exit
	f0 = append(f0, 0x03, 0x40) // loop $L
	// Load memory[0] to keep loop non-trivial and prevent trivial folding.
	f0 = append(f0, 0x20, 0, 0x45) // flag == 0
	f0 = append(f0, 0x04, 0x40)    // if (flag == 0)
	f0 = append(f0, 0x20, 1)
	f0 = appendI32Const(f0, 6)
	f0 = append(f0, 0x46, 0x0d, 0x02) // if (val == 6) br $exit (depth 2: if=0, loop=1, block=2)
	f0 = appendI32Const(f0, 6)
	f0 = append(f0, 0x21, 3) // acc = 6
	f0 = append(f0, 0x0b)    // end if
	// Update val and flag slightly from memory so loop isn't constant-folded.
	f0 = append(f0, 0x20, 4)
	f0 = appendI32Const(f0, 1)
	f0 = append(f0, 0x6a, 0x22, 4, 0x20, 2, 0x49, 0x0d, 0x00) // ++i <u iters
	f0 = append(f0, 0x0b)                                     // end loop
	f0 = append(f0, 0x20, 3, 0x0f)                            // return acc
	f0 = append(f0, 0x0b)                                     // end block $exit
	f0 = appendI32Const(f0, 999)
	f0 = append(f0, 0x0b)

	// func 1: hole_remat(base, count) -> i32
	// Creates 24 live GEPs `base + k*4` so several spill into RematDependent candidates,
	// branches around an inner loop whose Phi starts from `base` (dead inside the inner
	// loop while `base` is still live on the skipped-loop path), and dereferences the
	// spilled GEPs inside the inner loop.
	// locals: 2..25 = 24 i32 GEPs, 26 = p(i32), 27 = sum(i32), 28 = n(i32)
	var f1 []byte
	for k := int32(0); k < 24; k++ {
		f1 = append(f1, 0x20, 0)
		f1 = appendI32Const(f1, k*4)
		f1 = append(f1, 0x6a, 0x21, byte(2+k))
	}
	f1 = append(f1, 0x20, 1, 0x04, 0x40) // if (count != 0)
	f1 = append(f1, 0x20, 0, 0x21, 26)   // p = base
	f1 = append(f1, 0x20, 1, 0x21, 28)   // n = count
	f1 = append(f1, 0x03, 0x40)          // loop
	// Modify p (which may borrow base's register in the live-range hole!).
	f1 = append(f1, 0x20, 26)
	f1 = appendI32Const(f1, 1000000)
	f1 = append(f1, 0x6a, 0x21, 26) // p += 1000000 (OOB if confused with base!)
	// Read all 24 GEPs and accumulate into sum.
	for k := 0; k < 24; k++ {
		f1 = append(f1, 0x20, 27, 0x20, byte(2+k), 0x28, 0x02, 0x00, 0x6a, 0x21, 27)
	}
	f1 = append(f1, 0x20, 28)
	f1 = appendI32Const(f1, 1)
	f1 = append(f1, 0x6b, 0x22, 28, 0x0d, 0x00) // --n != 0
	f1 = append(f1, 0x0b)                       // end loop
	f1 = append(f1, 0x20, 27, 0x0f)             // return sum
	f1 = append(f1, 0x0b)                       // end if
	// Skipped-loop path uses `base` so `base`'s linear interval spans past the inner loop.
	f1 = append(f1, 0x20, 0, 0x28, 0x02, 0x00, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 2)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{2, 0x7f}}, f0)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{27, 0x7f}}, f1)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)

	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	// 1. semi_flagsonly: test all (flag, val) combinations.
	for _, tc := range []struct {
		flag, val, iters, want int32
	}{
		{0, 6, 3, 999}, // flag==0 && val==6 -> early exit 999
		{0, 5, 3, 6},   // flag==0 && val!=6 -> acc becomes 6
		{1, 6, 3, 42},  // flag!=0 && val==6 -> must NOT exit! acc stays 42
		{1, 5, 3, 42},  // flag!=0 && val!=6 -> acc stays 42
	} {
		got, err := ins.Invoke("semi_flagsonly", wago.I32(tc.flag), wago.I32(tc.val), wago.I32(tc.iters))
		if err != nil {
			t.Fatalf("semi_flagsonly(%d,%d,%d): %v", tc.flag, tc.val, tc.iters, err)
		}
		if wago.AsI32(got[0]) != tc.want {
			t.Fatalf("semi_flagsonly(%d,%d,%d): got %d, want %d", tc.flag, tc.val, tc.iters, wago.AsI32(got[0]), tc.want)
		}
	}

	// 2. hole_remat: write 1..24 at base=256 and verify both loop and skipped-loop paths.
	mem := ins.Memory().UnsafeBytes()
	const base = 256
	wantPerIter := int32(0)
	for k := 0; k < 24; k++ {
		v := uint32(k + 1)
		binary.LittleEndian.PutUint32(mem[base+k*4:], v)
		wantPerIter += int32(v)
	}
	gotLoop, err := ins.Invoke("hole_remat", wago.I32(base), wago.I32(4))
	if err != nil {
		t.Fatalf("hole_remat(loop): %v", err)
	}
	if wago.AsI32(gotLoop[0]) != wantPerIter*4 {
		t.Fatalf("hole_remat(loop): got %d, want %d", wago.AsI32(gotLoop[0]), wantPerIter*4)
	}
	gotSkip, err := ins.Invoke("hole_remat", wago.I32(base), wago.I32(0))
	if err != nil {
		t.Fatalf("hole_remat(skip): %v", err)
	}
	if wago.AsI32(gotSkip[0]) != 1 {
		t.Fatalf("hole_remat(skip): got %d, want 1", wago.AsI32(gotSkip[0]))
	}
}

// TestRailIRUnrollExitPhiAndFusedSelectRetargetRegressions exercises two RailIR
// ARM64 codegen regressions:
//  1. finalizeUnrolledLoop synthesized exit Phis with zeroed irPhiDesc.valID /
//     block / typ / inCap, causing regalloc passes that inspect f.nodes[p.valID]
//     to ignore the new exit Phi or confuse it with node 0.
//  2. runRegAlloc's backward Phi-source retargeting (noteValReg) stopped at
//     depth 1 and did not recurse into irSelect.arg2, allowing a Phi-feeding
//     irSelect to overwrite cond or operands of a nested fused compare in
//     b.termCond = irSelect(fusedCmp, 0, cond).
func TestRailIRUnrollExitPhiAndFusedSelectRetargetRegressions(t *testing.T) {
	t.Setenv("WAGO_RAILIR_FORCE_ALL", "1")

	typeSec := []byte{
		2,
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 0: (i32, i32, i32) -> i32
		0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 1: (i32, i32, i32, i32) -> i32
	}
	funcSec := []byte{2, 0, 1}
	memSec := []byte{1, 0x00, 1}
	exportSec := []byte{
		2,
		15, 'u', 'n', 'r', 'o', 'l', 'l', '_', 'e', 'x', 'i', 't', '_', 'p', 'h', 'i', 0x00, 0,
		26, 's', 'e', 'm', 'i', '_', 'f', 'u', 's', 'e', 'd', '_', 's', 'e', 'l', 'e', 'c', 't', '_', 'r', 'e', 't', 'a', 'r', 'g', 'e', 't', 0x00, 1,
	}

	// func 0: unroll_exit_phi(ptr, limit, target) -> i32
	// Small 2-block inner loop that scans bytes in memory until either i >= limit
	// or mem[ptr+i] == target, returning the matched index (or -1) via an escaping
	// value computed inside the unrolled latch block.
	// locals: 3=i(i32), 4=res(i32), 5=b(i32)
	var f0 []byte
	f0 = appendI32Const(f0, -1)
	f0 = append(f0, 0x21, 4)    // res = -1
	f0 = append(f0, 0x02, 0x40) // block $done
	f0 = append(f0, 0x03, 0x40) // loop $lp
	// header check: if i >= limit -> br $done
	f0 = append(f0, 0x20, 3, 0x20, 1, 0x4f, 0x0d, 0x01) // i >=u limit -> br $done
	// body: b = load8_u(ptr + i)
	f0 = append(f0, 0x20, 0, 0x20, 3, 0x6a, 0x2d, 0x00, 0x00, 0x21, 5)
	// res = select(i, res, b == target)
	f0 = append(f0, 0x20, 3, 0x20, 4, 0x20, 5, 0x20, 2, 0x46, 0x1b, 0x21, 4)
	// i = i + 1
	f0 = append(f0, 0x20, 3)
	f0 = appendI32Const(f0, 1)
	f0 = append(f0, 0x6a, 0x21, 3)
	// continue while b != target
	f0 = append(f0, 0x20, 5, 0x20, 2, 0x47, 0x0d, 0x00)
	f0 = append(f0, 0x0b)          // end loop
	f0 = append(f0, 0x0b)          // end block $done
	f0 = append(f0, 0x20, 4, 0x0b) // return res

	// func 1: semi_fused_select_retarget(a, b, c, iters) -> i32
	// Multi-pred merge inside a loop with a semi-diamond (jumpIsTrue=false,
	// exitIsBTrue=true) whose combined terminator is select(bCond, 0, cond) while
	// a live merge Phi receives select(vT, vF, cond).
	// locals: 4=acc(i32), 5=i(i32)
	var f1 []byte
	f1 = append(f1, 0x02, 0x40) // block $early
	f1 = append(f1, 0x03, 0x40) // loop $lp
	f1 = append(f1, 0x02, 0x40) // block $merge
	// 3rd pred into $merge: if (c == 99) { acc = acc + 7; br $merge }
	f1 = append(f1, 0x20, 2)
	f1 = appendI32Const(f1, 99)
	f1 = append(f1, 0x46, 0x04, 0x40) // if c == 99
	f1 = append(f1, 0x20, 4)
	f1 = appendI32Const(f1, 7)
	f1 = append(f1, 0x6a, 0x21, 4)
	f1 = append(f1, 0x0c, 0x01) // br $merge
	f1 = append(f1, 0x0b)       // end if
	// head: if (a < b) -> branchArm, else -> jumpArm
	f1 = append(f1, 0x20, 0, 0x20, 1, 0x48, 0x04, 0x40) // if a <s b
	// branchArm: if (b == c) -> br $early, else acc = acc + 3; br $merge (via trampoline)
	f1 = append(f1, 0x20, 1, 0x20, 2, 0x46, 0x0d, 0x03) // if b == c -> br $early
	f1 = append(f1, 0x20, 4)
	f1 = appendI32Const(f1, 3)
	f1 = append(f1, 0x6a, 0x21, 4)
	f1 = append(f1, 0x05) // else (jumpArm)
	f1 = append(f1, 0x20, 4)
	f1 = appendI32Const(f1, 11)
	f1 = append(f1, 0x6a, 0x21, 4)
	f1 = append(f1, 0x0b) // end if -> $merge
	f1 = append(f1, 0x0b) // end block $merge
	// i++; if i < iters -> br $lp
	f1 = append(f1, 0x20, 5)
	f1 = appendI32Const(f1, 1)
	f1 = append(f1, 0x6a, 0x22, 5, 0x20, 3, 0x48, 0x0d, 0x00)
	f1 = append(f1, 0x0b)          // end loop
	f1 = append(f1, 0x20, 4, 0x0f) // return acc
	f1 = append(f1, 0x0b)          // end block $early
	f1 = appendI32Const(f1, -777)
	f1 = append(f1, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 2)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{3, 0x7f}}, f0)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{2, 0x7f}}, f1)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)

	cm, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer cm.Close()
	ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer ins.Close()

	mem := ins.Memory().UnsafeBytes()
	for i := 0; i < 64; i++ {
		mem[128+i] = byte(i + 1)
	}
	for _, tc := range []struct {
		limit, target, want int32
	}{
		{32, 1, 0},   // exit on unrolled lane 0
		{32, 2, 1},   // exit on unrolled lane 1
		{32, 3, 2},   // exit on unrolled lane 2
		{32, 4, 3},   // exit on unrolled lane 3
		{32, 19, 18}, // exit after several unrolled iterations
		{32, 99, -1}, // not found
	} {
		got, err := ins.Invoke("unroll_exit_phi", wago.I32(128), wago.I32(tc.limit), wago.I32(tc.target))
		if err != nil {
			t.Fatalf("unroll_exit_phi(%d,%d): %v", tc.limit, tc.target, err)
		}
		if wago.AsI32(got[0]) != tc.want {
			t.Fatalf("unroll_exit_phi(%d,%d): got %d, want %d", tc.limit, tc.target, wago.AsI32(got[0]), tc.want)
		}
	}

	for _, tc := range []struct {
		a, b, c, iters, want int32
	}{
		{1, 5, 5, 4, -777}, // a < b && b == c -> early exit
		{1, 5, 2, 4, 12},   // a < b && b != c -> +3 * 4
		{9, 5, 5, 4, 44},   // a >= b && b == c -> must NOT exit! +11 * 4
		{1, 5, 99, 4, 28},  // c == 99 -> +7 * 4
	} {
		got, err := ins.Invoke("semi_fused_select_retarget", wago.I32(tc.a), wago.I32(tc.b), wago.I32(tc.c), wago.I32(tc.iters))
		if err != nil {
			t.Fatalf("semi_fused_select_retarget(%d,%d,%d,%d): %v", tc.a, tc.b, tc.c, tc.iters, err)
		}
		if wago.AsI32(got[0]) != tc.want {
			t.Fatalf("semi_fused_select_retarget(%d,%d,%d,%d): got %d, want %d", tc.a, tc.b, tc.c, tc.iters, wago.AsI32(got[0]), tc.want)
		}
	}
}
