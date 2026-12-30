// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestScheduleInnerLoopsCriticalPathAndMemOrder(t *testing.T) {
	t.Run("hoists_high_latency_fdiv_ahead_of_short_alu", func(t *testing.T) {
		f := &Func{
			Target:     &TargetARM64,
			HasAnyLoop: true,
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
		a := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
		b := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})
		x := addN(0, Node{Op: OpParam, Typ: MtF64, Imm32: 2})
		y := addN(0, Node{Op: OpParam, Typ: MtF64, Imm32: 3})

		// Short independent i32 ALU ops come first in original order.
		i1 := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: a, Arg1: b})
		i2 := addN(1, Node{Op: OpI32Xor, Typ: MtI32, Arg0: i1, Arg1: a})
		i3 := addN(1, Node{Op: OpI32Or, Typ: MtI32, Arg0: i2, Arg1: b})
		i4 := addN(1, Node{Op: OpI32Sub, Typ: MtI32, Arg0: i3, Arg1: a})
		i5 := addN(1, Node{Op: OpI32And, Typ: MtI32, Arg0: i4, Arg1: b})
		// High-latency f64.div + f64.mul chain comes last in original order.
		d1 := addN(1, Node{Op: OpF64Div, Typ: MtF64, Arg0: x, Arg1: y})
		d2 := addN(1, Node{Op: OpF64Mul, Typ: MtF64, Arg0: d1, Arg1: x})
		d3 := addN(1, Node{Op: OpF64Add, Typ: MtF64, Arg0: d2, Arg1: y})
		_ = d3
		f.Blocks[1].TermCond = i5
		f.ComputeRPO()

		if !f.scheduleInnerLoops() {
			t.Fatal("expected scheduleInnerLoops to reorder high-latency f64.div chain earlier")
		}
		if f.Blocks[1].Nodes[0] != d1 {
			t.Fatalf("expected f64.div (node %d) scheduled first, got node %d", d1, f.Blocks[1].Nodes[0])
		}
		if err := f.Verify(); err != nil {
			t.Fatalf("Verify failed after scheduleInnerLoops: %v", err)
		}
	})

	t.Run("preserves_store_load_memory_order", func(t *testing.T) {
		f := &Func{
			Target:     &TargetAMD64,
			HasAnyLoop: true,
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
		p1 := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})

		st := addN(1, Node{Op: OpStore, Typ: MtNone, Sub: MemI32, Arg0: p0, Arg1: p1})
		ld := addN(1, Node{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: p1, Arg1: NoVal})
		a1 := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: ld, Arg1: p0})
		a2 := addN(1, Node{Op: OpI32Mul, Typ: MtI32, Arg0: a1, Arg1: p1})
		a3 := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: a2, Arg1: p0})
		a4 := addN(1, Node{Op: OpI32Xor, Typ: MtI32, Arg0: a3, Arg1: p1})
		a5 := addN(1, Node{Op: OpI32Sub, Typ: MtI32, Arg0: a4, Arg1: p0})
		a6 := addN(1, Node{Op: OpI32Eqz, Typ: MtI32, Arg0: a5, Arg1: NoVal})
		f.Blocks[1].TermCond = a6
		f.ComputeRPO()

		f.scheduleInnerLoops()
		stPos, ldPos := -1, -1
		for idx, nid := range f.Blocks[1].Nodes {
			if nid == st {
				stPos = idx
			}
			if nid == ld {
				ldPos = idx
			}
		}
		if stPos < 0 || ldPos < 0 || stPos >= ldPos {
			t.Fatalf("store/load ordering violated: stPos=%d ldPos=%d", stPos, ldPos)
		}
	})

	t.Run("never_hoists_gc_decode_across_alloc_safepoint", func(t *testing.T) {
		f := &Func{
			Target:     &TargetAMD64,
			HasAnyLoop: true,
			HasGCAlloc: true,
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
		ref := addN(0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		x := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})

		// Allocation safepoint must stay BEFORE OpGCV6Decode(ref), even though
		// decode feeds a high-latency StructGet chain.
		alloc := addN(1, Node{Op: OpGCV6StructAlloc, Typ: MtI64, Imm32: 0, Imm64: 16, IsGCRef: true})
		dec := addN(1, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal})
		get := addN(1, Node{Op: OpGCV6StructGet, Typ: MtI32, Sub: MemI32, Arg0: dec, Arg1: NoVal, Imm32: 4})
		m1 := addN(1, Node{Op: OpI32Mul, Typ: MtI32, Arg0: get, Arg1: x})
		m2 := addN(1, Node{Op: OpI32Mul, Typ: MtI32, Arg0: m1, Arg1: x})
		m3 := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: m2, Arg1: x})
		m4 := addN(1, Node{Op: OpI32Xor, Typ: MtI32, Arg0: m3, Arg1: x})
		m5 := addN(1, Node{Op: OpI32Eqz, Typ: MtI32, Arg0: m4, Arg1: NoVal})
		_ = alloc
		f.Blocks[1].TermCond = m5
		f.ComputeRPO()

		f.scheduleInnerLoops()
		allocPos, decPos := -1, -1
		for idx, nid := range f.Blocks[1].Nodes {
			if nid == alloc {
				allocPos = idx
			}
			if nid == dec {
				decPos = idx
			}
		}
		if allocPos < 0 || decPos < 0 || allocPos >= decPos {
			t.Fatalf("OpGCV6Decode hoisted across GC alloc safepoint: allocPos=%d decPos=%d", allocPos, decPos)
		}
	})

	t.Run("never_splits_multivalue_call_from_opresult", func(t *testing.T) {
		f := &Func{
			Target:     &TargetARM64,
			HasAnyLoop: true,
			HasAnyCall: true,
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
		x := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
		call := addN(1, Node{Op: OpCall, Typ: MtI32, Imm32: 0})
		res1 := addN(1, Node{Op: OpResult, Typ: MtI32, Sub: 1, Arg0: call, Arg1: NoVal})
		m1 := addN(1, Node{Op: OpI32Mul, Typ: MtI32, Arg0: call, Arg1: x})
		m2 := addN(1, Node{Op: OpI32Mul, Typ: MtI32, Arg0: m1, Arg1: x})
		m3 := addN(1, Node{Op: OpI32Add, Typ: MtI32, Arg0: m2, Arg1: res1})
		m4 := addN(1, Node{Op: OpI32Xor, Typ: MtI32, Arg0: m3, Arg1: x})
		m5 := addN(1, Node{Op: OpI32Sub, Typ: MtI32, Arg0: m4, Arg1: x})
		m6 := addN(1, Node{Op: OpI32Eqz, Typ: MtI32, Arg0: m5, Arg1: NoVal})
		f.Blocks[1].TermCond = m6
		f.ComputeRPO()

		if f.scheduleInnerLoops() {
			t.Fatal("expected scheduleInnerLoops to skip blocks containing OpResult")
		}
		if f.Blocks[1].Nodes[0] != call || f.Blocks[1].Nodes[1] != res1 {
			t.Fatalf("OpCall/OpResult adjacency broken: %v", f.Blocks[1].Nodes)
		}
	})
}
