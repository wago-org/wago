// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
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
