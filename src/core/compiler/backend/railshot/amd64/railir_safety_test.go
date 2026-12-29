// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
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
	gp0 := irNode{Op: irParam, Typ: t2.MachineType(mtI32), PhysReg: t2.Reg(R8), HomeSlot: railIRNoSlot}
	gp64 := irNode{Op: irParam, Typ: t2.MachineType(mtI64), PhysReg: t2.Reg(R9), HomeSlot: railIRNoSlot}
	c5_32 := irNode{Op: irConstI32, Typ: t2.MachineType(mtI32), Imm64: 5, Remat: true, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot}
	c5_64 := irNode{Op: irConstI64, Typ: t2.MachineType(mtI64), Imm64: 5, Remat: true, PhysReg: t2.Reg(regNone), HomeSlot: railIRNoSlot}

	probes := []probe{
		{"irCopy_i32", irNode{Op: irCopy, Typ: t2.MachineType(mtI32), Arg0: 0, PhysReg: t2.Reg(R10), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irCopy_i64", irNode{Op: irCopy, Typ: t2.MachineType(mtI64), Arg0: 0, PhysReg: t2.Reg(R10), HomeSlot: railIRNoSlot}, []irNode{gp64}},
		{"irLoad_i32_guard", irNode{Op: irLoad, Typ: t2.MachineType(mtI32), Sub: irMemI32, Arg0: 0, Imm32: 16, PhysReg: t2.Reg(R10), HomeSlot: railIRNoSlot}, []irNode{gp0}},
		{"irI32Add_imm_LEA", irNode{Op: irI32Add, Typ: t2.MachineType(mtI32), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(R10), HomeSlot: railIRNoSlot}, []irNode{gp0, c5_32}},
		{"irI64Add_imm_LEA", irNode{Op: irI64Add, Typ: t2.MachineType(mtI64), Arg0: 0, Arg1: 1, PhysReg: t2.Reg(R10), HomeSlot: railIRNoSlot}, []irNode{gp64, c5_64}},
	}

	for _, tc := range probes {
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
		var asm enc.Asm
		host := &zT1Fn{a: &asm, guardMode: true}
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
	f.Nodes = []irNode{
		{Op: irParam, Typ: t2.MachineType(mtI32), Block: 0, Imm32: 0},          // 0: p0
		{Op: irConstI32, Typ: t2.MachineType(mtI32), Block: 0, Imm64: 11},      // 1: 11
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 2: p0 + 11
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 3: dup p0 + 11
		{Op: irI32Add, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 2, Arg1: 3}, // 4: (p0+11) + (p0+11)
		{Op: irI32Mul, Typ: t2.MachineType(mtI32), Block: 0, Arg0: 0, Arg1: 1}, // 5: dead mul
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
	f.Target = &t2.TargetAMD64
	if err := f.RunRegAlloc(0, 0, 0, nil, false, nil, true, false); err != nil {
		t.Fatalf("runRegAlloc failed: %v", err)
	}
	if f.Nodes[4].PhysReg == t2.RegNone {
		t.Fatal("expected live return value node 4 to receive a physical register")
	}
}
