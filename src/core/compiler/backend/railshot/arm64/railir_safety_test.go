// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// arm64WordModifiesNZCV reports whether a 32-bit A64 instruction word modifies
// the architectural NZCV condition flags.
func arm64WordModifiesNZCV(w uint32) bool {
	// Add/Subtract (immediate) with S=1: op0=[28:24]=10001, S=bit29=1 -> bits[29:24]=110001 (0x31)
	if (w>>24)&0x3F == 0x31 {
		return true
	}
	// Logical (immediate) ANDS: bits[30:23] == 0b11_100100 (0xE4)
	if (w>>23)&0xFF == 0xE4 {
		return true
	}
	// Add/Subtract (shifted register) with S=1: bits[29:24]=101011 (0x2B), bit21=0
	if (w>>24)&0x3F == 0x2B && (w>>21)&1 == 0 {
		return true
	}
	// Add/Subtract (extended register) with S=1: bits[29:24]=101011 (0x2B), bit21=1
	if (w>>24)&0x3F == 0x2B && (w>>21)&1 == 1 {
		return true
	}
	// Add/Subtract (with carry) ADCS/SBCS: bits[29:21]=1_11010000 (0x1D0)
	if (w>>21)&0x1FF == 0x1D0 && (w>>10)&0x3F == 0 {
		return true
	}
	// Logical (shifted register) ANDS/BICS: bits[30:24]=11_01010 (0x6A)
	if (w>>24)&0x7F == 0x6A {
		return true
	}
	// Conditional compare (register / immediate) CCMP/CCMN: bits[28:21]=11010010 (0xD2), bit29=1
	if (w>>21)&0x1FF == 0x1D2 && (w>>10)&1 == 0 && (w>>4)&1 == 0 {
		return true
	}
	// Floating-point compare FCMP/FCMPE: bits[31:24]=00011110, bit21=1, bits[15:10]=001000
	if (w>>24)&0xFF == 0x1E && (w>>21)&1 == 1 && (w>>10)&0x3F == 0x08 {
		return true
	}
	// Floating-point conditional compare FCCMP/FCCMPE: bits[31:24]=00011110, bit21=1, bits[11:10]=01
	if (w>>24)&0xFF == 0x1E && (w>>21)&1 == 1 && (w>>10)&0x3 == 0x1 {
		return true
	}
	// MSR NZCV, Xt: 0xD51B4200 mask 0xFFFFFFE0
	if (w & 0xFFFFFFE0) == 0xD51B4200 {
		return true
	}
	return false
}

// TestARM64OpPreservesFlagsAudit verifies that scalar/FP/memory ops claiming
// irOpPreservesFlags(op, true) == true do not emit any NZCV-modifying ARM64
// instructions under standard (non-fused, non-overflow) register emission.
func TestARM64OpPreservesFlagsAudit(t *testing.T) {
	type probe struct {
		name string
		nd   irNode
		args []irNode
	}
	gp0 := irNode{op: irParam, typ: mtI32, physReg: X2, homeSlot: railIRNoSlot}
	gp1 := irNode{op: irParam, typ: mtI32, physReg: X3, homeSlot: railIRNoSlot}
	gp64_0 := irNode{op: irParam, typ: mtI64, physReg: X4, homeSlot: railIRNoSlot}
	gp64_1 := irNode{op: irParam, typ: mtI64, physReg: X5, homeSlot: railIRNoSlot}
	fp0 := irNode{op: irParam, typ: mtF32, physReg: 2, homeSlot: railIRNoSlot}
	fp1 := irNode{op: irParam, typ: mtF32, physReg: 3, homeSlot: railIRNoSlot}
	fd0 := irNode{op: irParam, typ: mtF64, physReg: 4, homeSlot: railIRNoSlot}
	fd1 := irNode{op: irParam, typ: mtF64, physReg: 5, homeSlot: railIRNoSlot}

	probes := []probe{
		{"irCopy", irNode{op: irCopy, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irConstI32", irNode{op: irConstI32, typ: mtI32, imm64: 0x12345678, physReg: X6, homeSlot: railIRNoSlot}, nil},
		{"irConstI64", irNode{op: irConstI64, typ: mtI64, imm64: 0x123456789ABCDEF0, physReg: X6, homeSlot: railIRNoSlot}, nil},
		{"irI32Add", irNode{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Sub", irNode{op: irI32Sub, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Mul", irNode{op: irI32Mul, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32And", irNode{op: irI32And, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Or", irNode{op: irI32Or, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Xor", irNode{op: irI32Xor, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Shl", irNode{op: irI32Shl, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32ShrS", irNode{op: irI32ShrS, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32ShrU", irNode{op: irI32ShrU, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Rotl", irNode{op: irI32Rotl, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Rotr", irNode{op: irI32Rotr, typ: mtI32, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Clz", irNode{op: irI32Clz, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Ctz", irNode{op: irI32Ctz, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Popcnt", irNode{op: irI32Popcnt, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Bswap", irNode{op: irI32Bswap, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI64Add", irNode{op: irI64Add, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Sub", irNode{op: irI64Sub, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Mul", irNode{op: irI64Mul, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64And", irNode{op: irI64And, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Or", irNode{op: irI64Or, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Xor", irNode{op: irI64Xor, typ: mtI64, arg0: 0, arg1: 1, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI32WrapI64", irNode{op: irI32WrapI64, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp64_0}},
		{"irI64ExtendI32S", irNode{op: irI64ExtendI32S, typ: mtI64, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI64ExtendI32U", irNode{op: irI64ExtendI32U, typ: mtI64, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Extend8S", irNode{op: irI32Extend8S, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Extend16S", irNode{op: irI32Extend16S, typ: mtI32, arg0: 0, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irF32Add", irNode{op: irF32Add, typ: mtF32, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Sub", irNode{op: irF32Sub, typ: mtF32, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Mul", irNode{op: irF32Mul, typ: mtF32, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Div", irNode{op: irF32Div, typ: mtF32, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Abs", irNode{op: irF32Abs, typ: mtF32, arg0: 0, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF32Neg", irNode{op: irF32Neg, typ: mtF32, arg0: 0, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF32Sqrt", irNode{op: irF32Sqrt, typ: mtF32, arg0: 0, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF64Add", irNode{op: irF64Add, typ: mtF64, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Sub", irNode{op: irF64Sub, typ: mtF64, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Mul", irNode{op: irF64Mul, typ: mtF64, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Div", irNode{op: irF64Div, typ: mtF64, arg0: 0, arg1: 1, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF32DemoteF64", irNode{op: irF32DemoteF64, typ: mtF32, arg0: 0, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fd0}},
		{"irF64PromoteF32", irNode{op: irF64PromoteF32, typ: mtF64, arg0: 0, physReg: 6, homeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irLoad_guard", irNode{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 16, physReg: X6, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irStore_guard", irNode{op: irStore, typ: mtNone, sub: irMemI32, arg0: 0, arg1: 1, imm32: 16, physReg: regNone, homeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
	}

	for _, tc := range probes {
		if !irOpPreservesFlags(tc.nd.op, true) {
			t.Fatalf("%s unexpectedly reported irOpPreservesFlags=false", tc.name)
		}
		nodes := make([]irNode, 0, len(tc.args)+1)
		nodes = append(nodes, tc.args...)
		targetID := uint16(len(nodes))
		tc.nd.block = 0
		nodes = append(nodes, tc.nd)

		ir := &irFunc{
			nodes:  nodes,
			blocks: []irBlock{{id: 0, nodes: []uint16{targetID}, term: irTermReturn, termCond: railIRNoVal, succ0: railIRNoBlock, succ1: railIRNoBlock}},
			rpo:    []uint16{0},
		}
		var asm a64.Asm
		host := &fn{a: &asm, guardMode: true}
		em := irEmitter{
			f:            host,
			ir:           ir,
			fused:        make([]bool, len(nodes)),
			useCount:     make([]uint16, len(nodes)),
			scratchGPVal: [2]uint16{railIRNoVal, railIRNoVal},
			scratchFPVal: [2]uint16{railIRNoVal, railIRNoVal},
			x16DecodeVal: railIRNoVal,
			curEmitNode:  targetID,
		}
		em.emitNode(targetID)
		if len(asm.B)%4 != 0 {
			t.Fatalf("%s emitted unaligned byte len %d", tc.name, len(asm.B))
		}
		for i := 0; i < len(asm.B)/4; i++ {
			w := decodeARM64Word(asm.B, i)
			if arm64WordModifiesNZCV(w) {
				t.Errorf("%s claims irOpPreservesFlags=true, yet emitted NZCV-modifying word %#08x at instr %d", tc.name, w, i)
			}
		}
	}
}

// TestARM64FlagsOnlyInvalidatedAcrossFusedABS guards against the regression
// where a compare marked flagsOnly spanned a fused ABS ((x^(x>>31))-(x>>31))
// that emits CMP #0 + CSNEG and clobbers NZCV flags before a second irSelect.
func TestARM64FlagsOnlyInvalidatedAcrossFusedABS(t *testing.T) {
	ir := &irFunc{
		nodes: []irNode{
			{op: irParam, typ: mtI32, block: 0, physReg: X2, homeSlot: railIRNoSlot},                              // 0: a
			{op: irParam, typ: mtI32, block: 0, physReg: X3, homeSlot: railIRNoSlot},                              // 1: b
			{op: irParam, typ: mtI32, block: 0, physReg: X4, homeSlot: railIRNoSlot},                              // 2: x
			{op: irConstI32, typ: mtI32, block: 0, imm64: 31, remat: true, physReg: regNone, homeSlot: railIRNoSlot}, // 3: 31
			{op: irI32LtS, typ: mtI32, block: 0, arg0: 0, arg1: 1, physReg: X5, homeSlot: railIRNoSlot},           // 4: cmp = a < b
			{op: irSelect, typ: mtI32, block: 0, arg0: 0, arg1: 1, arg2: 4, physReg: X6, homeSlot: railIRNoSlot},  // 5: sel1
			{op: irI32ShrS, typ: mtI32, block: 0, arg0: 2, arg1: 3, physReg: X7, homeSlot: railIRNoSlot},          // 6: x >> 31
			{op: irI32Xor, typ: mtI32, block: 0, arg0: 2, arg1: 6, physReg: X8, homeSlot: railIRNoSlot},           // 7: x ^ (x >> 31)
			{op: irI32Sub, typ: mtI32, block: 0, arg0: 7, arg1: 6, physReg: X9, homeSlot: railIRNoSlot},           // 8: abs(x)
			{op: irSelect, typ: mtI32, block: 0, arg0: 8, arg1: 5, arg2: 4, physReg: X10, homeSlot: railIRNoSlot}, // 9: sel2 using cmp!
		},
		blocks: []irBlock{
			{
				id:       0,
				nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
				term:     irTermReturn,
				termCond: 9,
				succ0:    railIRNoBlock,
				succ1:    railIRNoBlock,
			},
		},
		rpo: []uint16{0},
	}
	ir.markPreRegAllocFusions()
	var asm a64.Asm
	em := irEmitter{
		f:  &fn{a: &asm, guardMode: true},
		ir: ir,
	}
	em.computeUsesAndFusions()
	if !em.fused[6] || !em.fused[7] {
		t.Fatalf("expected fused ABS inputs (6, 7) to be fused, got fused[6]=%v fused[7]=%v", em.fused[6], em.fused[7])
	}
	if em.flagsOnly != nil && em.flagsOnly[4] {
		t.Fatalf("cmp node 4 must NOT be marked flagsOnly across fused ABS node 8 (clobbers NZCV)")
	}
}

// TestARM64CorePassesInvariants exercises core optimization passes directly on
// small constructed IR graphs to ensure fast in-package regression detection.
func TestARM64CorePassesInvariants(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0, imm32: 0},                   // 0: p0
		{op: irConstI32, typ: mtI32, block: 0, imm64: 7},                // 1: 7
		{op: irI32Add, typ: mtI32, block: 0, arg0: 0, arg1: 1},          // 2: p0 + 7
		{op: irI32Add, typ: mtI32, block: 0, arg0: 0, arg1: 1},          // 3: duplicate p0 + 7 (CSE target)
		{op: irI32Add, typ: mtI32, block: 0, arg0: 2, arg1: 3},          // 4: (p0+7) + (p0+7)
		{op: irI32Mul, typ: mtI32, block: 0, arg0: 0, arg1: 1},          // 5: dead mul (DCE target)
	}
	f.blocks = []irBlock{
		{
			id:       0,
			nodes:    []uint16{0, 1, 2, 3, 4, 5},
			term:     irTermReturn,
			termCond: 4,
			succ0:    railIRNoBlock,
			succ1:    railIRNoBlock,
		},
	}
	f.nParams = 1
	f.resultType = mtI32
	f.computeRPO()
	if len(f.rpo) != 1 || f.rpo[0] != 0 {
		t.Fatalf("unexpected RPO: %v", f.rpo)
	}
	if !f.runLocalCSE() {
		t.Fatal("expected runLocalCSE to eliminate duplicate add")
	}
	f.runDCE()
	if !f.nodes[5].dead {
		t.Fatal("expected dead mul node 5 to be eliminated by DCE")
	}
	if f.nodes[4].arg0 != 2 || f.nodes[4].arg1 != 2 {
		t.Fatalf("expected CSE to rewrite node 4 args to (2, 2), got (%d, %d)", f.nodes[4].arg0, f.nodes[4].arg1)
	}
	if err := f.runRegAlloc(0, 0, 0, nil, false, nil, true, false); err != nil {
		t.Fatalf("runRegAlloc failed: %v", err)
	}
	if f.nodes[4].physReg == regNone {
		t.Fatal("expected live return value node 4 to receive a physical register")
	}
}
