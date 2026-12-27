// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"testing"

	enc "github.com/wago-org/wago/src/core/encoder/amd64"
)

// x86BytesModifyEFLAGS performs a lightweight prefix/opcode check over short
// straight-line x86-64 sequences emitted by nodePreservesFlags-eligible ops
// (MOV / MOVZX / MOVSX / LEA) to ensure no EFLAGS-clobbering ALU opcode
// (ADD/SUB/AND/OR/XOR/CMP/TEST) was accidentally emitted.
func x86FirstOpcode(b []byte) (op byte, twoByte bool) {
	i := 0
	for i < len(b) {
		c := b[i]
		// Legacy prefixes (0x66, 0x67, 0xF2, 0xF3) and REX (0x40..0x4F)
		if c == 0x66 || c == 0x67 || c == 0xF2 || c == 0xF3 || (c >= 0x40 && c <= 0x4F) {
			i++
			continue
		}
		if c == 0x0F && i+1 < len(b) {
			return b[i+1], true
		}
		return c, false
	}
	return 0, false
}

// TestAMD64NodePreservesFlagsAudit verifies that every node approved by
// nodePreservesFlags emits a strictly EFLAGS-preserving instruction (MOV or LEA).
func TestAMD64NodePreservesFlagsAudit(t *testing.T) {
	type probe struct {
		name string
		nd   irNode
		args []irNode
	}
	gp0 := irNode{op: irParam, typ: mtI32, physReg: R8, homeSlot: railIRNoSlot}
	gp64 := irNode{op: irParam, typ: mtI64, physReg: R9, homeSlot: railIRNoSlot}
	c5_32 := irNode{op: irConstI32, typ: mtI32, imm64: 5, remat: true, physReg: regNone, homeSlot: railIRNoSlot}
	c5_64 := irNode{op: irConstI64, typ: mtI64, imm64: 5, remat: true, physReg: regNone, homeSlot: railIRNoSlot}

	probes := []probe{
		{"irCopy_i32", irNode{op: irCopy, typ: mtI32, arg0: 0, physReg: R10, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irCopy_i64", irNode{op: irCopy, typ: mtI64, arg0: 0, physReg: R10, homeSlot: railIRNoSlot}, []irNode{gp64}},
		{"irLoad_i32_guard", irNode{op: irLoad, typ: mtI32, sub: irMemI32, arg0: 0, imm32: 16, physReg: R10, homeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Add_imm_LEA", irNode{op: irI32Add, typ: mtI32, arg0: 0, arg1: 1, physReg: R10, homeSlot: railIRNoSlot}, []irNode{gp0, c5_32}},
		{"irI64Add_imm_LEA", irNode{op: irI64Add, typ: mtI64, arg0: 0, arg1: 1, physReg: R10, homeSlot: railIRNoSlot}, []irNode{gp64, c5_64}},
	}

	for _, tc := range probes {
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
		var asm enc.Asm
		host := &fn{a: &asm, guardMode: true}
		em := irEmitter{
			f:           host,
			ir:          ir,
			fused:       make([]bool, len(nodes)),
			useCount:    make([]uint16, len(nodes)),
			zfVal:       railIRNoVal,
			cmpFlagVal:  railIRNoVal,
			raxVal:      railIRNoVal,
			rdxVal:      railIRNoVal,
			xmm0Val:     railIRNoVal,
			xmm1Val:     railIRNoVal,
			curEmitNode: targetID,
		}
		if !em.nodePreservesFlags(targetID) {
			t.Fatalf("%s unexpectedly rejected by nodePreservesFlags", tc.name)
		}
		em.emitNode(targetID)
		if len(asm.B) == 0 {
			t.Fatalf("%s emitted 0 bytes", tc.name)
		}
		op, twoByte := x86FirstOpcode(asm.B)
		// Only MOV (0x89/0x8B), LEA (0x8D), MOVZX/MOVSX (0F B6/B7/BE/BF) preserve EFLAGS.
		ok := (!twoByte && (op == 0x89 || op == 0x8B || op == 0x8D)) ||
			(twoByte && (op == 0xB6 || op == 0xB7 || op == 0xBE || op == 0xBF))
		if !ok {
			t.Errorf("%s approved by nodePreservesFlags emitted non-MOV/LEA opcode twoByte=%v op=%#02x bytes=%x", tc.name, twoByte, op, asm.B)
		}
	}
}

// TestAMD64CorePassesInvariants exercises core RailIR optimization & regalloc
// passes directly inside package amd64.
func TestAMD64CorePassesInvariants(t *testing.T) {
	f := acquireIRFunc()
	defer releaseIRFunc(f)
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, block: 0, imm32: 0},          // 0: p0
		{op: irConstI32, typ: mtI32, block: 0, imm64: 11},      // 1: 11
		{op: irI32Add, typ: mtI32, block: 0, arg0: 0, arg1: 1}, // 2: p0 + 11
		{op: irI32Add, typ: mtI32, block: 0, arg0: 0, arg1: 1}, // 3: dup p0 + 11
		{op: irI32Add, typ: mtI32, block: 0, arg0: 2, arg1: 3}, // 4: (p0+11) + (p0+11)
		{op: irI32Mul, typ: mtI32, block: 0, arg0: 0, arg1: 1}, // 5: dead mul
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
	if err := f.runRegAlloc(0, 0, 0, nil, false, false, false, true, false); err != nil {
		t.Fatalf("runRegAlloc failed: %v", err)
	}
	if f.nodes[4].physReg == regNone {
		t.Fatal("expected live return value node 4 to receive a physical register")
	}
}
