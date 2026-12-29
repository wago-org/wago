// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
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
	gp0 := irNode{Op: irParam, Typ: t2.MachineType(mtI32), PhysReg: t2.Reg(X2), HomeSlot: railIRNoSlot}
	gp1 := irNode{Op: irParam, Typ: t2.MachineType(mtI32), PhysReg: t2.Reg(X3), HomeSlot: railIRNoSlot}
	gp64_0 := irNode{Op: irParam, Typ: t2.MachineType(mtI64), PhysReg: t2.Reg(X4), HomeSlot: railIRNoSlot}
	gp64_1 := irNode{Op: irParam, Typ: t2.MachineType(mtI64), PhysReg: t2.Reg(X5), HomeSlot: railIRNoSlot}
	fp0 := irNode{Op: irParam, Typ: t2.MachineType(mtF32), PhysReg: 2, HomeSlot: railIRNoSlot}
	fp1 := irNode{Op: irParam, Typ: t2.MachineType(mtF32), PhysReg: 3, HomeSlot: railIRNoSlot}
	fd0 := irNode{Op: irParam, Typ: t2.MachineType(mtF64), PhysReg: 4, HomeSlot: railIRNoSlot}
	fd1 := irNode{Op: irParam, Typ: t2.MachineType(mtF64), PhysReg: 5, HomeSlot: railIRNoSlot}

	probes := []probe{
		{"irCopy", irNode{Op: irCopy, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irConstI32", irNode{Op: irConstI32, Typ: t2.MachineType(mtI32), Imm64: 0x12345678, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, nil},
		{"irConstI64", irNode{Op: irConstI64, Typ: t2.MachineType(mtI64), Imm64: 0x123456789ABCDEF0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, nil},
		{"irI32Add", irNode{Op: irI32Add, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Sub", irNode{Op: irI32Sub, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Mul", irNode{Op: irI32Mul, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32And", irNode{Op: irI32And, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Or", irNode{Op: irI32Or, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Xor", irNode{Op: irI32Xor, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Shl", irNode{Op: irI32Shl, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32ShrS", irNode{Op: irI32ShrS, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32ShrU", irNode{Op: irI32ShrU, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Rotl", irNode{Op: irI32Rotl, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Rotr", irNode{Op: irI32Rotr, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
		{"irI32Clz", irNode{Op: irI32Clz, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Ctz", irNode{Op: irI32Ctz, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Popcnt", irNode{Op: irI32Popcnt, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Bswap", irNode{Op: irI32Bswap, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI64Add", irNode{Op: irI64Add, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Sub", irNode{Op: irI64Sub, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Mul", irNode{Op: irI64Mul, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64And", irNode{Op: irI64And, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Or", irNode{Op: irI64Or, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI64Xor", irNode{Op: irI64Xor, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0, gp64_1}},
		{"irI32WrapI64", irNode{Op: irI32WrapI64, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp64_0}},
		{"irI64ExtendI32S", irNode{Op: irI64ExtendI32S, Typ: t2.MachineType(mtI64), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI64ExtendI32U", irNode{Op: irI64ExtendI32U, Typ: t2.MachineType(mtI64), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Extend8S", irNode{Op: irI32Extend8S, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Extend16S", irNode{Op: irI32Extend16S, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irF32Add", irNode{Op: irF32Add, Typ: t2.MachineType(mtF32), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Sub", irNode{Op: irF32Sub, Typ: t2.MachineType(mtF32), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Mul", irNode{Op: irF32Mul, Typ: t2.MachineType(mtF32), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Div", irNode{Op: irF32Div, Typ: t2.MachineType(mtF32), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0, fp1}},
		{"irF32Abs", irNode{Op: irF32Abs, Typ: t2.MachineType(mtF32), Arg0: 0, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF32Neg", irNode{Op: irF32Neg, Typ: t2.MachineType(mtF32), Arg0: 0, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF32Sqrt", irNode{Op: irF32Sqrt, Typ: t2.MachineType(mtF32), Arg0: 0, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irF64Add", irNode{Op: irF64Add, Typ: t2.MachineType(mtF64), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Sub", irNode{Op: irF64Sub, Typ: t2.MachineType(mtF64), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Mul", irNode{Op: irF64Mul, Typ: t2.MachineType(mtF64), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF64Div", irNode{Op: irF64Div, Typ: t2.MachineType(mtF64), Arg0: 0, Arg1: 1, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fd0, fd1}},
		{"irF32DemoteF64", irNode{Op: irF32DemoteF64, Typ: t2.MachineType(mtF32), Arg0: 0, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fd0}},
		{"irF64PromoteF32", irNode{Op: irF64PromoteF32, Typ: t2.MachineType(mtF64), Arg0: 0, PhysReg: 6, HomeSlot: railIRNoSlot}, []irNode{fp0}},
		{"irLoad_guard", irNode{Op: irLoad, Typ: t2.MachineType(mtI32), Sub: irMemI32, Arg0: 0, Imm32: 16, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irStore_guard", irNode{Op: irStore, Typ: t2.MachineType(mtNone), Sub: irMemI32, Arg0: 0, Arg1: 1, Imm32: 16, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot}, []irNode{gp0, gp1}},
	}

	for _, tc := range probes {
		if !irOpPreservesFlags(tc.nd.Op, true) {
			t.Fatalf("%s unexpectedly reported irOpPreservesFlags=false", tc.name)
		}
		nodes := make([]irNode, 0, len(tc.args)+1)
		nodes = append(nodes, tc.args...)
		targetID := uint16(len(nodes))
		tc.nd.Block = 0
		nodes = append(nodes, tc.nd)

		ir := &irFunc{
			Nodes:  nodes,
			Blocks: []irBlock{{ID: 0, Nodes: []uint16{targetID}, Term: irTermReturn, TermCond: railIRNoVal, Succ0: railIRNoBlock, Succ1: railIRNoBlock}},
			RPO:    []uint16{0},
		}
		var asm a64.Asm
		host := &zT1Fn{a: &asm, guardMode: true}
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
		Nodes: []irNode{
			{Op: irParam, Typ: t2.MachineType(mtI32), Block: 0, PhysReg: t2.Reg(X2), HomeSlot: railIRNoSlot},                                 // 0: a
			{Op: irParam, Typ: t2.MachineType(mtI32), Block: 0, PhysReg: t2.Reg(X3), HomeSlot: railIRNoSlot},                                 // 1: b
			{Op: irParam, Typ: t2.MachineType(mtI32), Block: 0, PhysReg: t2.Reg(X4), HomeSlot: railIRNoSlot},                                 // 2: x
			{Op: irConstI32, Typ: t2.MachineType(mtI32), Block: 0, Imm64: 31, Remat: true, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot}, // 3: 31
			{Op: irI32LtS, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1, PhysReg: t2.Reg(X5), HomeSlot: railIRNoSlot},              // 4: cmp = a < b
			{Op: irSelect, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1, Arg2: 4, PhysReg: t2.Reg(X6), HomeSlot: railIRNoSlot},     // 5: sel1
			{Op: irI32ShrS, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 2, Arg1: 3, PhysReg: t2.Reg(X7), HomeSlot: railIRNoSlot},             // 6: x >> 31
			{Op: irI32Xor, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 2, Arg1: 6, PhysReg: t2.Reg(X8), HomeSlot: railIRNoSlot},              // 7: x ^ (x >> 31)
			{Op: irI32Sub, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 7, Arg1: 6, PhysReg: t2.Reg(X9), HomeSlot: railIRNoSlot},              // 8: abs(x)
			{Op: irSelect, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 8, Arg1: 5, Arg2: 4, PhysReg: t2.Reg(X10), HomeSlot: railIRNoSlot},    // 9: sel2 using cmp!
		},
		Blocks: []irBlock{
			{
				ID:       0,
				Nodes:    []uint16{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
				Term:     irTermReturn,
				TermCond: 9,
				Succ0:    railIRNoBlock,
				Succ1:    railIRNoBlock,
			},
		},
		RPO: []uint16{0},
	}
	ir.MarkPreRegAllocFusions()
	var asm a64.Asm
	em := irEmitter{
		f:  &zT1Fn{a: &asm, guardMode: true},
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
	f.Nodes = []irNode{
		{Op: irParam, Typ: t2.MachineType(mtI32), Block: 0, Imm32: 0},          // 0: p0
		{Op: irConstI32, Typ: t2.MachineType(mtI32), Block: 0, Imm64: 7},       // 1: 7
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 2: p0 + 7
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 3: duplicate p0 + 7 (CSE target)
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 2, Arg1: 3}, // 4: (p0+7) + (p0+7)
		{Op: irI32Mul, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 5: dead mul (DCE target)
	}
	f.Blocks = []irBlock{
		{
			ID:       0,
			Nodes:    []uint16{0, 1, 2, 3, 4, 5},
			Term:     irTermReturn,
			TermCond: 4,
			Succ0:    railIRNoBlock,
			Succ1:    railIRNoBlock,
		},
	}
	f.NParams = 1
	f.ResultType = t2.MachineType(mtI32)
	f.ComputeRPO()
	if len(f.RPO) != 1 || f.RPO[0] != 0 {
		t.Fatalf("unexpected RPO: %v", f.RPO)
	}
	if !f.RunLocalCSE() {
		t.Fatal("expected runLocalCSE to eliminate duplicate add")
	}
	f.RunDCE()
	if !f.Nodes[5].Dead {
		t.Fatal("expected dead mul node 5 to be eliminated by DCE")
	}
	if f.Nodes[4].Arg0 != 2 || f.Nodes[4].Arg1 != 2 {
		t.Fatalf("expected CSE to rewrite node 4 args to (2, 2), got (%d, %d)", f.Nodes[4].Arg0, f.Nodes[4].Arg1)
	}
	if err := f.RunRegAlloc(0, 0, 0, nil, false, nil, true, false); err != nil {
		t.Fatalf("runRegAlloc failed: %v", err)
	}
	if f.Nodes[4].PhysReg == t2.RegNone {
		t.Fatal("expected live return value node 4 to receive a physical register")
	}
}
