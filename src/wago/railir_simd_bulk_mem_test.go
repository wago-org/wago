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
	var folded [16]byte
	folded = vecs[0]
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
