// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestThreadBrTableDispatchLoops(t *testing.T) {
	// Dispatch loop:
	//   entry(0) -> hdr(1)
	//   hdr(1): op = load_u8(pc); br_table op [arm2, arm3, arm4, arm5] default exit(6)
	//   arm2..arm5: pure op + jump -> hdr(1)
	f := &Func{
		Target:       &TargetARM64,
		HasAnyLoop:   true,
		OpFlags:      FlagBrTable | FlagLoad,
		TableTargets: []uint16{2, 3, 4, 5},
		Blocks: []Block{
			{ID: 0, Term: TermJump, Succ0: 1},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Term: TermBrTable, Succ0: 6, TableStart: 0, TableCount: 4, Preds: []uint16{0, 2, 3, 4, 5}},
			{ID: 2, LoopDepth: 1, Term: TermJump, Succ0: 1, Preds: []uint16{1}},
			{ID: 3, LoopDepth: 1, Term: TermJump, Succ0: 1, Preds: []uint16{1}},
			{ID: 4, LoopDepth: 1, Term: TermJump, Succ0: 1, Preds: []uint16{1}},
			{ID: 5, LoopDepth: 1, Term: TermJump, Succ0: 1, Preds: []uint16{1}},
			{ID: 6, Term: TermReturn, Preds: []uint16{1}},
		},
	}
	addN := func(bid uint16, n Node) uint16 {
		n.Block = bid
		n.PhysReg = RegNone
		n.HomeSlot = NoSlot
		id := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, n)
		f.Blocks[bid].Nodes = append(f.Blocks[bid].Nodes, id)
		return id
	}
	pc := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
	op := addN(1, Node{Op: OpLoad, Typ: MtI32, Sub: MemI8U, Arg0: pc, Arg1: NoVal})
	f.Blocks[1].TermCond = op
	c1 := addN(2, Node{Op: OpConstI32, Typ: MtI32, Imm64: 1})
	addN(2, Node{Op: OpI32Add, Typ: MtI32, Arg0: pc, Arg1: c1})
	f.ComputeRPO()

	if !f.threadBrTableDispatchLoops() {
		t.Fatal("expected threadBrTableDispatchLoops to thread compact VM arms")
	}
	if f.Blocks[2].Term != TermBrTable {
		t.Fatalf("expected arm block 2 to have threaded TermBrTable, got %v", f.Blocks[2].Term)
	}
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed after threadBrTableDispatchLoops: %v", err)
	}
}

func TestRecognizeSWARByteScan(t *testing.T) {
	// strlen: p = phi(p0, p + 1); b = load_u8(p); br_if hdr (b != 0) else exit
	f := &Func{
		Target:     &TargetARM64,
		HasAnyLoop: true,
		OpFlags:    FlagMem | FlagLoad,
		Blocks: []Block{
			{ID: 0, Term: TermJump, Succ0: 1},
			{ID: 1, IsLoopHdr: true, LoopDepth: 1, Term: TermBranch, Succ0: 1, Succ1: 2, Preds: []uint16{0, 1}},
			{ID: 2, Term: TermReturn, Preds: []uint16{1}},
		},
	}
	addN := func(bid uint16, n Node) uint16 {
		n.Block = bid
		n.PhysReg = RegNone
		n.HomeSlot = NoSlot
		id := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, n)
		f.Blocks[bid].Nodes = append(f.Blocks[bid].Nodes, id)
		return id
	}
	p0 := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
	c1 := addN(0, Node{Op: OpConstI32, Typ: MtI32, Imm64: 1})

	inStart := uint32(len(f.PhiInputs))
	f.PhiInputs = append(f.PhiInputs, PhiInput{Pred: 0, Val: p0}, PhiInput{Pred: 1, Val: NoVal})
	pIdx := uint16(len(f.Phis))
	pPhi := uint16(len(f.Nodes))
	f.Phis = append(f.Phis, PhiDesc{ValID: pPhi, Block: 1, InStart: inStart, InCount: 2})
	f.Nodes = append(f.Nodes, Node{Op: OpPhi, Typ: MtI32, Arg0: pIdx, Arg1: NoVal, Arg2: NoVal, Block: 1, PhysReg: RegNone, HomeSlot: NoSlot})
	f.Blocks[1].Phis = append(f.Blocks[1].Phis, pPhi)

	bVal := addN(1, Node{Op: OpLoad, Typ: MtI32, Sub: MemI8U, Arg0: pPhi, Arg1: NoVal})
	pNext := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: pPhi, Arg1: c1})
	f.PhiInputs[inStart+1].Val = pNext
	f.Blocks[1].TermCond = bVal
	f.Blocks[2].TermCond = pPhi
	f.ComputeRPO()

	if !f.recognizeSWARByteScan(true) {
		t.Fatal("expected recognizeSWARByteScan to synthesize 64-bit SWAR pre-loop for strlen")
	}
	hasI64Load := false
	for i := range f.Nodes {
		nd := &f.Nodes[i]
		if !nd.Dead && nd.Op == OpLoad && (nd.Sub&^MemFlagMask) == MemI64 {
			hasI64Load = true
			break
		}
	}
	if !hasI64Load {
		t.Fatal("expected 64-bit SWAR OpLoad(MemI64) in pre-loop")
	}
	if err := f.Verify(); err != nil {
		t.Fatalf("Verify failed after recognizeSWARByteScan: %v", err)
	}
}

func TestFoldReadOnlyDataLoads(t *testing.T) {
	m := &wasm.Module{
		Memories: []wasm.MemType{{Limits: wasm.Limits{Min: 1}}},
		Data: []wasm.Data{
			{
				Mode: wasm.DataMode{
					Kind:   wasm.DataActive,
					Mem:    0,
					Offset: wasm.Expr{Instrs: []wasm.Instruction{{Kind: wasm.InstrI32Const, I32: 16}}},
				},
				Init: []byte{'W', 'A', 'G', 'O'},
			},
		},
	}
	f := &Func{
		OpFlags:     FlagMem | FlagLoad,
		MemMinBytes: 65536,
		Blocks:      []Block{{ID: 0, Term: TermReturn}},
	}
	addr := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, Node{Op: OpConstI32, Typ: MtI32, Imm64: 16, Block: 0})
	f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, addr)
	ld := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: addr, Arg1: NoVal, Block: 0})
	f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, ld)
	f.Blocks[0].TermCond = ld
	f.ComputeRPO()

	if !f.foldReadOnlyDataLoads(m, true) {
		t.Fatal("expected foldReadOnlyDataLoads to fold constant .rodata load")
	}
	if f.Nodes[ld].Op != OpConstI32 || f.Nodes[ld].Imm64 != 0x4f474157 {
		t.Fatalf("expected OpConstI32(0x4f474157), got op=%v imm64=%#x", f.Nodes[ld].Op, f.Nodes[ld].Imm64)
	}
}
