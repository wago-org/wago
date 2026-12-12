// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"testing"

	"github.com/wago-org/wago"
)

func swEncodeI32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func swEncodeI64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

// TestSwitchyardCallIndirectCalleeSavedReconcile verifies that call_indirect
// mixing fast internal targets and imported host targets in the same loop
// preserves all callee-saved pinned locals across the fast/slow join.
func TestSwitchyardCallIndirectCalleeSavedReconcile(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Type 1: (i32) -> (i32) (exported loop driver)
	// Import 0: env.host_add(i32) -> i32
	// Local 0 (funcIdx 1): internal_mul(x) = x*3 + 1
	// Local 1 (funcIdx 2): driver(n) with 8 live locals across call_indirect
	// Table 0: [func 0 (host), func 1 (internal)]
	typeSec := []byte{
		1,
		0x60, 1, 0x7f, 1, 0x7f,
	}
	impSec := []byte{
		1,
		3, 'e', 'n', 'v',
		8, 'h', 'o', 's', 't', '_', 'a', 'd', 'd',
		0x00, 0,
	}
	funcSec := []byte{2, 0, 0}
	tableSec := []byte{1, 0x70, 0x00, 2}
	expSec := []byte{
		1,
		6, 'd', 'r', 'i', 'v', 'e', 'r', 0x00, 2,
	}
	elemSec := []byte{
		1, 0, 0x41, 0, 0x0b, 2, 0, 1,
	}

	// func 1: (x * 3) + 1
	f1 := p4FuncBody(nil, []byte{
		0x20, 0, 0x41, 3, 0x6c, 0x41, 1, 0x6a, 0x0b,
	})

	// func 2: driver(n: i32) -> i32
	// locals: 0=n, 1=i, 2..7 = 6 live accumulators kept across call_indirect
	var dCode []byte
	// Initialize locals 2..7 with distinct non-zero seeds
	for l := byte(2); l <= 7; l++ {
		dCode = append(dCode, 0x41)
		dCode = swEncodeI32(dCode, int32(l*11+3))
		dCode = append(dCode, 0x21, l)
	}
	// block $done; loop $L
	dCode = append(dCode, 0x02, 0x40, 0x03, 0x40)
	// if i >= n: br $done
	dCode = append(dCode, 0x20, 1, 0x20, 0, 0x4e, 0x0d, 1)
	// r = call_indirect type 0 (arg = i + l2, tableIdx = i & 1)
	dCode = append(dCode, 0x20, 1, 0x20, 2, 0x6a)
	dCode = append(dCode, 0x20, 1, 0x41, 1, 0x71)
	dCode = append(dCode, 0x11, 0, 0)
	// mix r into locals 2..7 (keeping all 6 live across every call_indirect)
	dCode = append(dCode, 0x21, 8) // tmp = r
	for l := byte(2); l <= 7; l++ {
		dCode = append(dCode, 0x20, l, 0x20, 8, 0x6a, 0x20, 1, 0x73, 0x21, l)
	}
	// i = i + 1; br $L
	dCode = append(dCode, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 0)
	// end loop, end block
	dCode = append(dCode, 0x0b, 0x0b)
	// return l2 ^ l3 ^ l4 ^ l5 ^ l6 ^ l7
	dCode = append(dCode, 0x20, 2)
	for l := byte(3); l <= 7; l++ {
		dCode = append(dCode, 0x20, l, 0x73)
	}
	dCode = append(dCode, 0x0b)
	f2 := p4FuncBody([][2]uint32{{8, 0x7f}}, dCode)

	codePayload := []byte{2}
	codePayload = append(codePayload, f1...)
	codePayload = append(codePayload, f2...)

	var mod []byte
	mod = append(mod, 0x00, 'a', 's', 'm', 1, 0, 0, 0)
	mod = append(mod, p4Section(1, typeSec)...)
	mod = append(mod, p4Section(2, impSec)...)
	mod = append(mod, p4Section(3, funcSec)...)
	mod = append(mod, p4Section(4, tableSec)...)
	mod = append(mod, p4Section(7, expSec)...)
	mod = append(mod, p4Section(9, elemSec)...)
	mod = append(mod, p4Section(10, codePayload)...)

	c, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	imps := wago.NewImports()
	imps.HostFunc("env", "host_add", func(x int32) int32 { return x + 7 })
	inst, err := wago.Instantiate(c, imps)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	// Reference model
	want := func(n int32) int32 {
		var l [8]int32
		for k := int32(2); k <= 7; k++ {
			l[k] = k*11 + 3
		}
		for i := int32(0); i < n; i++ {
			arg := i + l[2]
			var r int32
			if i&1 == 0 {
				r = arg + 7
			} else {
				r = arg*3 + 1
			}
			for k := 2; k <= 7; k++ {
				l[k] = (l[k] + r) ^ i
			}
		}
		return l[2] ^ l[3] ^ l[4] ^ l[5] ^ l[6] ^ l[7]
	}

	for _, n := range []int32{0, 1, 2, 15, 64} {
		got, err := inst.Invoke("driver", wago.I32(n))
		if err != nil {
			t.Fatalf("driver(%d) err: %v", n, err)
		}
		if int32(got[0]) != want(n) {
			t.Fatalf("driver(%d) = %d, want %d", n, int32(got[0]), want(n))
		}
	}
}

// TestSwitchyardLoopRotateDeadPhiAndConstDivRem exercises:
//   - rotateTopTestedLoops dead header-Phi elimination before regalloc
//   - lowerLoopConstDivRem (32-bit and 64-bit unsigned magic div/rem)
//   - bitwise-not fusion (a & ~b, a | ~b, a ^ ~b)
func TestSwitchyardLoopRotateDeadPhiAndConstDivRem(t *testing.T) {
	// Type 0: (i32, i64) -> (i64)
	typeSec := []byte{1, 0x60, 2, 0x7f, 0x7e, 1, 0x7e}
	funcSec := []byte{1, 0}
	expSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 0}

	// Locals: 0=n (i32), 1=seed (i64), 2=i (i32), 3=deadOnEntry (i32),
	// 4=liveAcc (i32), 5=acc64 (i64), 6=tmp32 (i32), 7=tmp64 (i64)
	var code []byte
	// Pad body > 260B with real arithmetic so RailIR admits the function on both ARM64 & AMD64.
	// i = 0; deadOnEntry = 99; liveAcc = 17; acc64 = seed
	code = append(code, 0x41, 0, 0x21, 2)
	code = append(code, 0x41)
	code = swEncodeI32(code, 99)
	code = append(code, 0x21, 3)
	code = append(code, 0x41, 17, 0x21, 4)
	code = append(code, 0x20, 1, 0x21, 5)

	// Top-tested loop: block $done; loop $L
	code = append(code, 0x02, 0x40, 0x03, 0x40)
	// if i >= n: br $done (top test -> triggers rotateTopTestedLoops!)
	code = append(code, 0x20, 2, 0x20, 0, 0x4e, 0x0d, 1)
	// deadOnEntry is overwritten BEFORE any read in body, and only read after loop exit!
	// deadOnEntry = i * 5 + 3
	code = append(code, 0x20, 2, 0x41, 5, 0x6c, 0x41, 3, 0x6a, 0x21, 3)

	// In-loop u32 div/rem by 3, 7, 10 (lowerLoopConstDivRem)
	// x32 = liveAcc ^ (i * 0x01010101)
	code = append(code, 0x20, 4, 0x20, 2, 0x41)
	code = swEncodeI32(code, 0x01010101)
	code = append(code, 0x6c, 0x73, 0x21, 6)
	for _, d := range []int32{3, 7, 10} {
		// liveAcc += (x32 /u d) + (x32 %u d)
		code = append(code, 0x20, 4, 0x20, 6, 0x41)
		code = swEncodeI32(code, d)
		code = append(code, 0x6e, 0x6a)
		code = append(code, 0x20, 6, 0x41)
		code = swEncodeI32(code, d)
		code = append(code, 0x70, 0x6a, 0x21, 4)
	}
	// Bitwise-not fusions (i32): BIC, ORN, EON
	// liveAcc = (liveAcc & ~i) ^ (liveAcc | ~(i+1)) ^ (liveAcc ^ ~(i+2))
	code = append(code,
		0x20, 4, 0x20, 2, 0x41, 0x7f, 0x73, 0x71, // liveAcc & ~i
		0x20, 4, 0x20, 2, 0x41, 1, 0x6a, 0x41, 0x7f, 0x73, 0x72, // liveAcc | ~(i+1)
		0x73,
		0x20, 4, 0x20, 2, 0x41, 2, 0x6a, 0x41, 0x7f, 0x73, 0x73, // liveAcc ^ ~(i+2)
		0x73,
		0x21, 4,
	)

	// In-loop u64 div/rem by 3, 10, 1000003 + 64-bit BIC/ORN/EON
	// tmp64 = acc64 ^ (i64.extend_i32_u(liveAcc) * 0x9e3779b97f4a7c15)
	code = append(code, 0x20, 5, 0x20, 4, 0xad, 0x42)
	code = swEncodeI64(code, -7046029254386353131) // 0x9e3779b97f4a7c15
	code = append(code, 0x7e, 0x85, 0x21, 7)
	for _, d := range []int64{3, 10, 1000003} {
		code = append(code, 0x20, 5, 0x20, 7, 0x42)
		code = swEncodeI64(code, d)
		code = append(code, 0x80, 0x7c)
		code = append(code, 0x20, 7, 0x42)
		code = swEncodeI64(code, d)
		code = append(code, 0x82, 0x7c, 0x21, 5)
	}
	// Bitwise-not fusions (i64): BIC, ORN, EON
	code = append(code,
		0x20, 5, 0x20, 7, 0x42, 0x7f, 0x85, 0x83,
		0x20, 5, 0x20, 7, 0x42, 1, 0x7c, 0x42, 0x7f, 0x85, 0x84,
		0x85,
		0x20, 5, 0x20, 7, 0x42, 2, 0x7c, 0x42, 0x7f, 0x85, 0x85,
		0x85,
		0x21, 5,
	)
	// i = i + 1; br $L
	code = append(code, 0x20, 2, 0x41, 1, 0x6a, 0x21, 2, 0x0c, 0)
	// end loop, end block
	code = append(code, 0x0b, 0x0b)
	// return acc64 ^ i64.extend_i32_u(deadOnEntry + liveAcc)
	code = append(code, 0x20, 5, 0x20, 3, 0x20, 4, 0x6a, 0xad, 0x85, 0x0b)

	fnBody := p4FuncBody([][2]uint32{{3, 0x7f}, {1, 0x7e}, {1, 0x7f}, {1, 0x7e}}, code)
	codePayload := append([]byte{1}, fnBody...)

	var mod []byte
	mod = append(mod, 0x00, 'a', 's', 'm', 1, 0, 0, 0)
	mod = append(mod, p4Section(1, typeSec)...)
	mod = append(mod, p4Section(3, funcSec)...)
	mod = append(mod, p4Section(7, expSec)...)
	mod = append(mod, p4Section(10, codePayload)...)

	c, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	inst, err := wago.Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	want := func(n int32, seed uint64) uint64 {
		deadOnEntry := uint32(99)
		liveAcc := uint32(17)
		acc64 := seed
		for i := int32(0); i < n; i++ {
			ui := uint32(i)
			deadOnEntry = ui*5 + 3
			x32 := liveAcc ^ (ui * 0x01010101)
			for _, d := range []uint32{3, 7, 10} {
				liveAcc += (x32 / d) + (x32 % d)
			}
			liveAcc = (liveAcc & ^ui) ^ (liveAcc | ^(ui + 1)) ^ (liveAcc ^ ^(ui + 2))
			tmp64 := acc64 ^ (uint64(liveAcc) * 0x9e3779b97f4a7c15)
			for _, d := range []uint64{3, 10, 1000003} {
				acc64 += (tmp64 / d) + (tmp64 % d)
			}
			acc64 = (acc64 & ^tmp64) ^ (acc64 | ^(tmp64 + 1)) ^ (acc64 ^ ^(tmp64 + 2))
		}
		return acc64 ^ uint64(deadOnEntry+liveAcc)
	}

	for _, tc := range []struct {
		n    int32
		seed uint64
	}{
		{0, 0},
		{1, 0},
		{1, 0xFFFFFFFFFFFFFFFF},
		{7, 0x123456789ABCDEF0},
		{64, 0x7FFFFFFFFFFFFFFF},
	} {
		got, err := inst.Invoke("run", wago.I32(tc.n), wago.I64(int64(tc.seed)))
		if err != nil {
			t.Fatalf("run(%d, %#x) err: %v", tc.n, tc.seed, err)
		}
		exp := want(tc.n, tc.seed)
		if got[0] != exp {
			t.Fatalf("run(%d, %#x) = %#x, want %#x", tc.n, tc.seed, got[0], exp)
		}
	}
}

// TestSwitchyardSIMDGuardVectorCalleeSaved verifies that modules combining
// v128 SIMD loads/stores, direct calls, and high live local pressure do not
// corrupt the memory size register (R15 on AMD64) when callee-saved ABI is active.
func TestSwitchyardSIMDGuardVectorCalleeSaved(t *testing.T) {
	// Type 0: (i32) -> (i32)
	// Mem 0: 1 page (min=1, max=2)
	// Func 0: helper(x) = x ^ 0x55
	// Func 1: run(n) -> loops n times doing v128.load, v128.xor, v128.store + call helper + 10 live i32 locals
	typeSec := []byte{1, 0x60, 1, 0x7f, 1, 0x7f}
	funcSec := []byte{2, 0, 0}
	memSec := []byte{1, 0x01, 1, 2}
	expSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	f0 := p4FuncBody(nil, []byte{0x20, 0, 0x41, 0xd5, 0x00, 0x73, 0x0b})

	var code []byte
	// Initialize 10 locals (2..11) and write a pattern to memory[0..15]
	for l := byte(2); l <= 11; l++ {
		code = append(code, 0x41, l, 0x21, l)
	}
	code = append(code, 0x41, 0, 0x42, 0x01, 0x37, 3, 0)
	code = append(code, 0x41, 8, 0x42, 0x02, 0x37, 3, 0)
	// block $done; loop $L
	code = append(code, 0x02, 0x40, 0x03, 0x40)
	// if i >= n: br $done
	code = append(code, 0x20, 1, 0x20, 0, 0x4e, 0x0d, 1)
	// v128.store(0, v128.load(0) ^ v128.load(16))
	code = append(code,
		0x41, 0,
		0x41, 0, 0xfd, 0x00, 4, 0, // v128.load align=4 off=0
		0x41, 16, 0xfd, 0x00, 4, 0, // v128.load align=4 off=16
		0xfd, 0x51, // v128.xor
		0xfd, 0x0b, 4, 0, // v128.store align=4 off=0
	)
	// r = call helper(i + l2)
	code = append(code, 0x20, 1, 0x20, 2, 0x6a, 0x10, 0, 0x21, 12)
	for l := byte(2); l <= 11; l++ {
		code = append(code, 0x20, l, 0x20, 12, 0x6a, 0x21, l)
	}
	// i++ ; br $L
	code = append(code, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 0)
	code = append(code, 0x0b, 0x0b)
	// return (l2 + ... + l11) ^ i32.load(0)
	code = append(code, 0x20, 2)
	for l := byte(3); l <= 11; l++ {
		code = append(code, 0x20, l, 0x6a)
	}
	code = append(code, 0x41, 0, 0x28, 2, 0, 0x73, 0x0b)
	f1 := p4FuncBody([][2]uint32{{12, 0x7f}}, code)

	codePayload := []byte{2}
	codePayload = append(codePayload, f0...)
	codePayload = append(codePayload, f1...)

	var mod []byte
	mod = append(mod, 0x00, 'a', 's', 'm', 1, 0, 0, 0)
	mod = append(mod, p4Section(1, typeSec)...)
	mod = append(mod, p4Section(3, funcSec)...)
	mod = append(mod, p4Section(5, memSec)...)
	mod = append(mod, p4Section(7, expSec)...)
	mod = append(mod, p4Section(10, codePayload)...)

	c, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	inst, err := wago.Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	got, err := inst.Invoke("run", wago.I32(32))
	if err != nil {
		t.Fatalf("run(32) err: %v", err)
	}
	var l [12]uint32
	for k := uint32(2); k <= 11; k++ {
		l[k] = k
	}
	for i := uint32(0); i < 32; i++ {
		r := (i + l[2]) ^ 0x55
		for k := 2; k <= 11; k++ {
			l[k] += r
		}
	}
	var sum uint32
	for k := 2; k <= 11; k++ {
		sum += l[k]
	}
	want := sum ^ 1
	if uint32(got[0]) != want {
		t.Fatalf("run(32) = %#x, want %#x", uint32(got[0]), want)
	}
}

// TestSwitchyardRailIRCallTermCondAndFrameForward verifies three regressions:
//  1. ARM64 RailIR compare-to-branch fusion checking irCall.arg0 against e.fused
//     before checking cnd.op.isCompare().
//  2. ARM64 L1 frame-load forwarding with shared-register stores and zero-cost
//     i64.extend_i32_u (ext-elim) under -tags=wago_regalloccheck.
//  3. Shared RailIR splitCallFreeLoopExits dominance and promoteSpilledLoopValues
//     per-block promoted register tracking across nested loops with calls.
func TestSwitchyardRailIRCallTermCondAndFrameForward(t *testing.T) {
	// Type 0: (i32, i32, i32, i32, i32, i32, i32, i32) -> (i32)
	// Type 1: (i32) -> (i32)
	// Type 2: (i32, i32) -> (i64)
	typeSec := []byte{
		3,
		0x60, 8, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 2, 0x7f, 0x7f, 1, 0x7e,
	}
	funcSec := []byte{4, 0, 1, 1, 2}
	expSec := []byte{
		3,
		4, 'c', 'a', 'l', 'l', 0x00, 1,
		4, 'n', 'e', 's', 't', 0x00, 2,
		3, 'f', 'w', 'd', 0x00, 3,
	}

	// Func 0: wide8(a0..a7) -> (a0+a1+a2+a3+a4+a5+a6+a7+1) & 1
	f0 := p4FuncBody(nil, []byte{
		0x20, 0, 0x20, 1, 0x6a, 0x20, 2, 0x6a, 0x20, 3, 0x6a,
		0x20, 4, 0x6a, 0x20, 5, 0x6a, 0x20, 6, 0x6a, 0x20, 7, 0x6a,
		0x41, 1, 0x6a, 0x41, 1, 0x71, 0x0b,
	})

	// Func 1: call(n) -> many wide8 calls so extraArgs offset > len(nodes),
	// with a direct call result used as an `if` branch condition inside a loop.
	var c1 []byte
	c1 = append(c1, 0x02, 0x40, 0x03, 0x40)
	c1 = append(c1, 0x20, 1, 0x20, 0, 0x4e, 0x0d, 1) // if i >= n: break
	for k := 0; k < 24; k++ {
		for a := byte(0); a < 8; a++ {
			c1 = append(c1, 0x20, 1, 0x41, a+byte(k&7), 0x6a)
		}
		c1 = append(c1, 0x10, 0, 0x20, 2, 0x6a, 0x21, 2)
	}
	// Branch directly on call result (`b.termCond` is `irCall` with large arg0).
	for a := byte(0); a < 8; a++ {
		c1 = append(c1, 0x20, 1, 0x41, a, 0x6a)
	}
	c1 = append(c1, 0x10, 0, 0x04, 0x40, 0x20, 2, 0x41, 7, 0x6a, 0x21, 2, 0x0b)
	c1 = append(c1, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 0, 0x0b, 0x0b)
	c1 = append(c1, 0x20, 2, 0x0b)
	f1 := p4FuncBody([][2]uint32{{2, 0x7f}}, c1)

	// Func 2: nest(n) -> calls + high live-local pressure + nested loops + non-dominated sibling arm.
	var c2 []byte
	for l := byte(1); l <= 18; l++ {
		c2 = append(c2, 0x20, 0, 0x41, l, 0x6a, 0x21, l)
	}
	// Outer block/loop + call + nested call-free inner loop.
	c2 = append(c2, 0x02, 0x40, 0x03, 0x40)
	c2 = append(c2, 0x20, 19, 0x20, 0, 0x4e, 0x0d, 1)
	// Conditional branch around inner loop (tests non-dominated sibling paths).
	c2 = append(c2, 0x20, 19, 0x41, 1, 0x71, 0x04, 0x40)
	// Call-free inner loop using spilled outer locals multiple times.
	c2 = append(c2, 0x41, 0, 0x21, 20, 0x02, 0x40, 0x03, 0x40)
	c2 = append(c2, 0x20, 20, 0x41, 4, 0x4e, 0x0d, 1)
	for l := byte(1); l <= 18; l++ {
		c2 = append(c2, 0x20, 21, 0x20, l, 0x6a, 0x21, 21)
	}
	c2 = append(c2, 0x20, 20, 0x41, 1, 0x6a, 0x21, 20, 0x0c, 0, 0x0b, 0x0b)
	c2 = append(c2, 0x05) // else branch reading the same outer locals
	for l := byte(1); l <= 18; l++ {
		c2 = append(c2, 0x20, 21, 0x20, l, 0x73, 0x21, 21)
	}
	c2 = append(c2, 0x0b)
	// Call inside outer loop to force callee-saved pressure and spill promotion.
	for a := byte(1); a <= 8; a++ {
		c2 = append(c2, 0x20, a)
	}
	c2 = append(c2, 0x10, 0, 0x20, 21, 0x6a, 0x21, 21)
	c2 = append(c2, 0x20, 19, 0x41, 1, 0x6a, 0x21, 19, 0x0c, 0, 0x0b, 0x0b)
	c2 = append(c2, 0x20, 21)
	for l := byte(1); l <= 18; l++ {
		c2 = append(c2, 0x20, l, 0x6a)
	}
	c2 = append(c2, 0x0b)
	f2 := p4FuncBody([][2]uint32{{21, 0x7f}}, c2)

	// Func 3: fwd(a, b) -> shared-register local.tee/local.set + i64.extend_i32_u + control flush.
	var c3 []byte
	c3 = append(c3,
		0x20, 0, 0x41, 3, 0x6a, // a + 3 (upper 32 zero)
		0x22, 2, 0x21, 3, // tee local 2; set local 3 (shared reg in frameForward)
		0x20, 2, 0xad, // i64.extend_i32_u(local 2) -> ext-elim candidate
		0x20, 2, 0xad, // second read of local 2 in same flush
		0x20, 3, 0xad, // read of local 3 sharing same reg
		0x20, 1, 0x04, 0x7e, // if b -> (i64)
		0x42, 1,
		0x05,
		0x42, 2,
		0x0b,
		0x7c, 0x7c, 0x7c, 0x0b, // sum all 4 i64s
	)
	f3 := p4FuncBody([][2]uint32{{2, 0x7f}}, c3)

	codePayload := []byte{4}
	codePayload = append(codePayload, f0...)
	codePayload = append(codePayload, f1...)
	codePayload = append(codePayload, f2...)
	codePayload = append(codePayload, f3...)

	var mod []byte
	mod = append(mod, 0x00, 'a', 's', 'm', 1, 0, 0, 0)
	mod = append(mod, p4Section(1, typeSec)...)
	mod = append(mod, p4Section(3, funcSec)...)
	mod = append(mod, p4Section(7, expSec)...)
	mod = append(mod, p4Section(10, codePayload)...)

	c, err := wago.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	defer c.Close()

	inst, err := wago.Instantiate(c)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	if got, err := inst.Invoke("call", wago.I32(5)); err != nil {
		t.Fatalf("call(5): %v", err)
	} else if want := uint64(5 * (24 + 7)); got[0] != want {
		t.Fatalf("call(5) = %d, want %d", got[0], want)
	}

	gotNest, err := inst.Invoke("nest", wago.I32(6))
	if err != nil {
		t.Fatalf("nest(6): %v", err)
	}
	var wantAcc uint32
	for i := uint32(0); i < 6; i++ {
		if i&1 != 0 {
			for j := 0; j < 4; j++ {
				for l := uint32(1); l <= 18; l++ {
					wantAcc += 6 + l
				}
			}
		} else {
			for l := uint32(1); l <= 18; l++ {
				wantAcc ^= 6 + l
			}
		}
		var s uint32
		for l := uint32(1); l <= 8; l++ {
			s += 6 + l
		}
		wantAcc += (s + 1) & 1
	}
	for l := uint32(1); l <= 18; l++ {
		wantAcc += 6 + l
	}
	if uint32(gotNest[0]) != wantAcc {
		t.Fatalf("nest(6) = %#x, want %#x", uint32(gotNest[0]), wantAcc)
	}

	gotFwd, err := inst.Invoke("fwd", wago.I32(10), wago.I32(1))
	if err != nil {
		t.Fatalf("fwd(10, 1): %v", err)
	}
	if gotFwd[0] != 13*3+1 {
		t.Fatalf("fwd(10, 1) = %d, want %d", gotFwd[0], 13*3+1)
	}
}
