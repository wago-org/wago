// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
)

func TestFuncSigLocalRegABIWideGPParams(t *testing.T) {
	for n := 1; n <= 8; n++ {
		params := make([]ValType, n)
		for i := range params {
			params[i] = ValI32
		}
		sig := FuncSig{Params: params, Results: []ValType{ValI32}}
		if !funcSigLocalRegABI(sig) {
			t.Fatalf("funcSigLocalRegABI(%d i32 params -> i32) = false, want true", n)
		}
	}
	nine := make([]ValType, 9)
	for i := range nine {
		nine[i] = ValI32
	}
	if funcSigLocalRegABI(FuncSig{Params: nine, Results: []ValType{ValI32}}) {
		t.Fatalf("funcSigLocalRegABI(9 i32 params -> i32) = true, want false")
	}
}

func encodeTestU32(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			dst = append(dst, b|0x80)
		} else {
			return append(dst, b)
		}
	}
}

func encodeTestI64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func testWasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = encodeTestU32(out, uint32(len(payload)))
	return append(out, payload...)
}

func testWasmFuncBody(locals [][2]uint32, code []byte) []byte {
	var body []byte
	body = encodeTestU32(body, uint32(len(locals)))
	for _, l := range locals {
		body = encodeTestU32(body, l[0])
		body = append(body, byte(l[1]))
	}
	body = append(body, code...)
	var out []byte
	out = encodeTestU32(out, uint32(len(body)))
	return append(out, body...)
}

// Regression test for TinyGo immutable-table call_indirect with 5..8 GP params:
// funcSigLocalRegABI must allow up to 8 GP params so instantiate.go publishes
// FuncRefEntryInternal matching the compiler's sigFitsRegABI.
func TestCallIndirectImmutableTableWideGPParams(t *testing.T) {
	// Type 0: (i32 x 7) -> i32
	// Type 1: () -> i32
	var typeSec []byte
	typeSec = append(typeSec, 2)
	typeSec = append(typeSec, 0x60, 7, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 0, 1, 0x7f)

	funcSec := []byte{2, 0, 1}
	// Table 0: funcref min=1 max=1 (immutable)
	tableSec := []byte{1, 0x70, 0x01, 1, 1}
	// Export "run" -> func 1
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}
	// Elem section: table 0, offset 0, [func 0]
	elemSec := []byte{1, 0, 0x41, 0, 0x0b, 1, 0}

	// func 0: sum Weighted(a0..a6) = a0 + 2*a1 + 3*a2 + 4*a3 + 5*a4 + 6*a5 + 7*a6
	var f0 []byte
	for i := uint32(0); i < 7; i++ {
		f0 = append(f0, 0x20)
		f0 = encodeTestU32(f0, i)
		f0 = append(f0, 0x41)
		f0 = encodeTestU32(f0, i+1)
		f0 = append(f0, 0x6c) // i32.mul
		if i > 0 {
			f0 = append(f0, 0x6a) // i32.add
		}
	}
	f0 = append(f0, 0x0b)

	// func 1: call_indirect type 0, table 0 with args (10, 20, 30, 40, 50, 60, 70), idx=0
	var f1 []byte
	for i := int64(1); i <= 7; i++ {
		f1 = append(f1, 0x41)
		f1 = encodeTestI64(f1, i*10)
	}
	f1 = append(f1, 0x41, 0, 0x11, 0, 0, 0x0b)

	var codeSec []byte
	codeSec = append(codeSec, 2)
	codeSec = append(codeSec, testWasmFuncBody(nil, f0)...)
	codeSec = append(codeSec, testWasmFuncBody(nil, f1)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, testWasmSection(1, typeSec)...)
	mod = append(mod, testWasmSection(3, funcSec)...)
	mod = append(mod, testWasmSection(4, tableSec)...)
	mod = append(mod, testWasmSection(7, exportSec)...)
	mod = append(mod, testWasmSection(9, elemSec)...)
	mod = append(mod, testWasmSection(10, codeSec)...)

	cfg := NewRuntimeConfig().WithDeferBoundsChecks(true).WithFunctionWorkers(1)
	compiled, err := CompileWithConfig(cfg, mod)
	if err != nil {
		t.Fatalf("CompileWithConfig: %v", err)
	}
	defer compiled.Close()

	inst, err := Instantiate(compiled, InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("WasmFunc(run): %v", err)
	}
	out, err := fn.Invoke()
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	const want uint64 = 10*1 + 20*2 + 30*3 + 40*4 + 50*5 + 60*6 + 70*7 // 1400
	if len(out) != 1 || out[0] != want {
		t.Fatalf("got %v, want [%d]", out, want)
	}
}

// Regression test for arm64 interval-region local.set eviction under
// callee-saved ABI: when a straight-line leaf with >=32 locals is called by
// another function in the module, computeCalleeSaveArea reserves unused
// callee-saved GP registers and setLocal must keep its destination pin in
// f.reserved across condenseInto so interval-region eviction cannot reclaim pr
// mid-expression.
func TestARM64IntervalRegionSetLocalEviction(t *testing.T) {
	const numLocals = 40
	// Type 0: (i64) -> i64
	// Type 1: () -> i64
	typeSec := []byte{
		2,
		0x60, 1, 0x7e, 1, 0x7e,
		0x60, 0, 1, 0x7e,
	}
	// func 0: straight-line leaf (type 0)
	// func 1: caller (type 1) calling func 0 so calleeSavedABI activates
	funcSec := []byte{2, 0, 1}
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	// Build a straight-line leaf body (> 128 bytes) with 40 i64 locals that
	// populates all locals and computes nested expression trees into locals
	// under high register pressure so allocRegOrNone triggers interval eviction.
	var ref [numLocals]uint64
	ref[0] = 0x123456789abcdef0

	var f0 []byte
	emitGet := func(idx uint32) {
		f0 = append(f0, 0x20)
		f0 = encodeTestU32(f0, idx)
	}
	emitSet := func(idx uint32) {
		f0 = append(f0, 0x21)
		f0 = encodeTestU32(f0, idx)
	}
	emitConst := func(v int64) {
		f0 = append(f0, 0x42)
		f0 = encodeTestI64(f0, v)
	}

	// Initialize locals 1..39 from local 0.
	for i := uint32(1); i < numLocals; i++ {
		emitGet(0)
		emitConst(int64(i*0x9e3779b9 + 1))
		f0 = append(f0, 0x7c) // i64.add
		emitSet(i)
		ref[i] = ref[0] + uint64(i*0x9e3779b9+1)
	}

	// Deep expression trees writing into locals while many other locals are live.
	for round := uint32(0); round < 3; round++ {
		for dst := uint32(1); dst < numLocals; dst++ {
			a := (dst + round*7 + 1) % numLocals
			b := (dst + round*7 + 5) % numLocals
			c := (dst + round*7 + 11) % numLocals
			d := (dst + round*7 + 17) % numLocals
			e := (dst + round*7 + 23) % numLocals
			g := (dst + round*7 + 29) % numLocals
			// ((a * b) ^ (c + d)) + ((e * g) ^ (a + e))
			emitGet(a)
			emitGet(b)
			f0 = append(f0, 0x7e) // i64.mul
			emitGet(c)
			emitGet(d)
			f0 = append(f0, 0x7c) // i64.add
			f0 = append(f0, 0x85) // i64.xor
			emitGet(e)
			emitGet(g)
			f0 = append(f0, 0x7e) // i64.mul
			emitGet(a)
			emitGet(e)
			f0 = append(f0, 0x7c) // i64.add
			f0 = append(f0, 0x85) // i64.xor
			f0 = append(f0, 0x7c) // i64.add
			emitSet(dst)

			v1 := (ref[a] * ref[b]) ^ (ref[c] + ref[d])
			v2 := (ref[e] * ref[g]) ^ (ref[a] + ref[e])
			ref[dst] = v1 + v2
		}
	}

	// Sum all locals as final return value.
	emitGet(0)
	want := ref[0]
	for i := uint32(1); i < numLocals; i++ {
		emitGet(i)
		f0 = append(f0, 0x7c) // i64.add
		want += ref[i]
	}
	f0 = append(f0, 0x0b)

	// func 1: call func 0 twice and xor/add results so caller holds live values
	// across the call (exercising callee-saved ABI).
	var f1 []byte
	f1 = append(f1, 0x42)
	f1 = encodeTestI64(f1, int64(ref[0]))
	f1 = append(f1, 0x10, 0) // call 0
	f1 = append(f1, 0x42)
	f1 = encodeTestI64(f1, int64(ref[0]))
	f1 = append(f1, 0x10, 0) // call 0
	f1 = append(f1, 0x7c)    // i64.add
	f1 = append(f1, 0x0b)
	wantTotal := want + want

	var codeSec []byte
	codeSec = append(codeSec, 2)
	codeSec = append(codeSec, testWasmFuncBody([][2]uint32{{numLocals - 1, 0x7e}}, f0)...)
	codeSec = append(codeSec, testWasmFuncBody(nil, f1)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, testWasmSection(1, typeSec)...)
	mod = append(mod, testWasmSection(3, funcSec)...)
	mod = append(mod, testWasmSection(7, exportSec)...)
	mod = append(mod, testWasmSection(10, codeSec)...)

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithDeferBoundsChecks(true).WithFunctionWorkers(1)))
	defer rt.Close()

	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer compiled.Close()

	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("WasmFunc(run): %v", err)
	}
	out, err := fn.Invoke()
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(out) != 1 || out[0] != wantTotal {
		t.Fatalf("got %#x, want %#x", out[0], wantTotal)
	}
}

func encodeTestF64(dst []byte, v float64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))
	return append(dst, b[:]...)
}

func encodeTestF32(dst []byte, v float32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
	return append(dst, b[:]...)
}

// Regression test for amd64 extended FP local pins overlapping incoming
// fpArgRegs[4..7] (XMM4..XMM7): emitRegABI must resolve pinned FP parameter
// moves in parallel so earlier parameters cannot clobber incoming XMM4..XMM7.
func TestRegABIWideFloatParamsNoClobber(t *testing.T) {
	// Type 0: (f64 x 8) -> f64
	// Type 1: () -> f64
	typeSec := []byte{
		2,
		0x60, 8, 0x7c, 0x7c, 0x7c, 0x7c, 0x7c, 0x7c, 0x7c, 0x7c, 1, 0x7c,
		0x60, 0, 1, 0x7c,
	}
	funcSec := []byte{2, 0, 1}
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	// func 0: 8 f64 params + 4 f64 locals; hot-use locals 8..11 and params 0..3
	// so extended FP pins land on XMM4..XMM7, then return weighted sum of all 8 params.
	var f0 []byte
	for i := uint32(0); i < 4; i++ {
		f0 = append(f0, 0x20, byte(i), 0x20, byte(i+4), 0xa0, 0x21, byte(8+i)) // local[8+i] = p[i] + p[i+4]
	}
	// Weighted sum: sum_{i=0..7} (i+1)*p[i] + sum_{j=0..3} local[8+j]
	for i := 0; i < 8; i++ {
		f0 = append(f0, 0x20, byte(i), 0x44)
		f0 = encodeTestF64(f0, float64(i+1))
		f0 = append(f0, 0xa2) // f64.mul
		if i > 0 {
			f0 = append(f0, 0xa0) // f64.add
		}
	}
	for j := 0; j < 4; j++ {
		f0 = append(f0, 0x20, byte(8+j), 0xa0) // f64.add
	}
	f0 = append(f0, 0x0b)

	// func 1: call func 0 with (1, 2, 3, 4, 5, 6, 7, 8)
	var f1 []byte
	for i := 1; i <= 8; i++ {
		f1 = append(f1, 0x44)
		f1 = encodeTestF64(f1, float64(i))
	}
	f1 = append(f1, 0x10, 0, 0x0b)

	var codeSec []byte
	codeSec = append(codeSec, 2)
	codeSec = append(codeSec, testWasmFuncBody([][2]uint32{{4, 0x7c}}, f0)...)
	codeSec = append(codeSec, testWasmFuncBody(nil, f1)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, testWasmSection(1, typeSec)...)
	mod = append(mod, testWasmSection(3, funcSec)...)
	mod = append(mod, testWasmSection(7, exportSec)...)
	mod = append(mod, testWasmSection(10, codeSec)...)

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithDeferBoundsChecks(true).WithFunctionWorkers(1)))
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer compiled.Close()
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("WasmFunc(run): %v", err)
	}
	out, err := fn.Invoke()
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	// sum_{i=1..8} i*i = 204; sum_{i=1..8} i = 36 -> total 240.0
	want := math.Float64bits(240.0)
	if len(out) != 1 || out[0] != want {
		t.Fatalf("got %v (%g), want %v (240)", out, math.Float64frombits(out[0]), want)
	}
}

// Regression test for amd64 assoc-tree repeated-alias protection and consumed
// stReg cleanup: SHA-256 Sigma0(a) + Maj(a, b, c) + t1 assigned back into a.
func TestAssocTreeSHA256SigmaAndRepeatedAlias(t *testing.T) {
	// Type 0: (i32, i32, i32, i32) -> i32
	typeSec := []byte{1, 0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f}
	funcSec := []byte{1, 0}
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 0}

	var f0 []byte
	emitRotr := func(localIdx, r uint32) {
		// (x << (32-r)) | (x >>> r)
		f0 = append(f0, 0x20, byte(localIdx), 0x41)
		f0 = encodeTestI64(f0, int64(32-r))
		f0 = append(f0, 0x74) // i32.shl
		f0 = append(f0, 0x20, byte(localIdx), 0x41)
		f0 = encodeTestI64(f0, int64(r))
		f0 = append(f0, 0x76) // i32.shr_u
		f0 = append(f0, 0x72) // i32.or
	}
	// 4 rounds of: a = (rotr(a,2) ^ rotr(a,13) ^ rotr(a,22)) + ((a & b) ^ (a & c) ^ (b & c)) + t1
	for round := 0; round < 4; round++ {
		emitRotr(0, 22)
		emitRotr(0, 2)
		emitRotr(0, 13)
		f0 = append(f0, 0x73, 0x73) // xor, xor
		// Maj(a, b, c)
		f0 = append(f0, 0x20, 0, 0x20, 1, 0x71) // a & b
		f0 = append(f0, 0x20, 0, 0x20, 2, 0x71) // a & c
		f0 = append(f0, 0x20, 1, 0x20, 2, 0x71) // b & c
		f0 = append(f0, 0x73, 0x73)             // xor, xor
		f0 = append(f0, 0x20, 3)                // t1
		f0 = append(f0, 0x6a, 0x6a)             // add, add
		f0 = append(f0, 0x21, 0)                // local.set 0 (dest aliases a!)
	}
	f0 = append(f0, 0x20, 0, 0x0b)

	var codeSec []byte
	codeSec = append(codeSec, 1)
	codeSec = append(codeSec, testWasmFuncBody(nil, f0)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, testWasmSection(1, typeSec)...)
	mod = append(mod, testWasmSection(3, funcSec)...)
	mod = append(mod, testWasmSection(7, exportSec)...)
	mod = append(mod, testWasmSection(10, codeSec)...)

	a, b, c, t1 := uint32(0x6a09e667), uint32(0xbb67ae85), uint32(0x3c6ef372), uint32(0x428a2f98)
	rotr := func(x, r uint32) uint32 { return (x << (32 - r)) | (x >> r) }
	want := a
	for round := 0; round < 4; round++ {
		s0 := rotr(want, 22) ^ rotr(want, 2) ^ rotr(want, 13)
		maj := (want & b) ^ (want & c) ^ (b & c)
		want = s0 + maj + t1
	}

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithDeferBoundsChecks(true).WithFunctionWorkers(1)))
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer compiled.Close()
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("WasmFunc(run): %v", err)
	}
	out, err := fn.Invoke(uint64(a), uint64(b), uint64(c), uint64(t1))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(out) != 1 || uint32(out[0]) != want {
		t.Fatalf("got %#x, want %#x", uint32(out[0]), want)
	}
}

// Regression test for amd64 detached stSlot spill-floor protection:
// with 12 pinned f32 locals leaving only 4 transient XMM registers, a local.tee
// whose realizeLocalRefs spills an operand of an outer fbinInto must not have
// that detached stSlot overwritten when fbinInto reloads it under pressure.
func TestFloatBinaryDetachedSpillSlotNoOverwrite(t *testing.T) {
	// Type 0: () -> f32
	typeSec := []byte{1, 0x60, 0, 1, 0x7d}
	funcSec := []byte{1, 0}
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 0}

	// 14 f32 locals (0..13) initialized to 1..14 so 12 get pinned.
	var f0 []byte
	var lv [14]float32
	for i := 0; i < 14; i++ {
		lv[i] = float32(i + 1)
		f0 = append(f0, 0x43)
		f0 = encodeTestF32(f0, lv[i])
		f0 = append(f0, 0x21, byte(i))
	}
	// Mirror the exact operand stack shape from quadtree-collision-2d func 12:
	// push local 0, local 1, then ((local 2*local 3 - local 4*local 5) tee 0) * local 0 * local 6 + local 1
	// all under 12 pinned f32 locals + deep stack values.
	f0 = append(f0,
		0x20, 0, // local.get 0 (borrowed, realized by local.tee 0 below!)
		0x20, 1, // local.get 1
		0x20, 2, 0x20, 3, 0x94, // local 2 * local 3
		0x20, 4, 0x20, 5, 0x94, // local 4 * local 5
		0x93,    // f32.sub -> fused with local.tee 0 into fbinInto!
		0x22, 0, // local.tee 0
		0x20, 0, 0x94, // * local 0
		0x20, 6, 0x94, // * local 6
		0x92, // + local 1
		0x20, 7, 0x20, 8, 0x94,
		0x20, 9, 0x20, 10, 0x94,
		0x93, 0x22, 0,
		0x20, 0, 0x94,
		0x20, 11, 0x94,
		0x92, // +
		0x95, // f32.div (original local 0 / denom)
		0x20, 12, 0x92,
		0x20, 13, 0x92,
		0x0b,
	)

	orig0 := lv[0]
	t1 := lv[2]*lv[3] - lv[4]*lv[5]
	d1 := lv[1] + t1*t1*lv[6]
	t2 := lv[7]*lv[8] - lv[9]*lv[10]
	d2 := d1 + t2*t2*lv[11]
	want := orig0/d2 + lv[12] + lv[13]

	var codeSec []byte
	codeSec = append(codeSec, 1)
	codeSec = append(codeSec, testWasmFuncBody([][2]uint32{{14, 0x7d}}, f0)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, testWasmSection(1, typeSec)...)
	mod = append(mod, testWasmSection(3, funcSec)...)
	mod = append(mod, testWasmSection(7, exportSec)...)
	mod = append(mod, testWasmSection(10, codeSec)...)

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithDeferBoundsChecks(true).WithFunctionWorkers(1)))
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer compiled.Close()
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		t.Fatalf("WasmFunc(run): %v", err)
	}
	out, err := fn.Invoke()
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	got := math.Float32frombits(uint32(out[0]))
	if math.Float32bits(got) != math.Float32bits(want) {
		t.Fatalf("got %g (%#x), want %g (%#x)", got, math.Float32bits(got), want, math.Float32bits(want))
	}
}
