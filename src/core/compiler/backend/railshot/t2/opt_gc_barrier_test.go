// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func addTestNode(f *Func, bid uint16, n Node) uint16 {
	n.Block = bid
	id := uint16(len(f.Nodes))
	f.Nodes = append(f.Nodes, n)
	f.Blocks[bid].Nodes = append(f.Blocks[bid].Nodes, id)
	return id
}

func TestElideFreshGCWriteBarriers(t *testing.T) {
	t.Run("fresh_struct_same_block_elided", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks:     []Block{{ID: 0, Term: TermReturn}},
		}
		refVal := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		alloc := addTestNode(f, 0, Node{Op: OpGCV6StructAlloc, Typ: MtI64, Sub: 1, Imm32: 0, Imm64: 16, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})
		setID := addTestNode(f, 0, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Arg0: addr, Arg1: refVal, Imm32: 8})
		f.ComputeRPO()

		if !f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier elision on fresh struct store")
		}
		if f.Nodes[setID].Sub&MemRefBarrierFlag != 0 {
			t.Fatal("expected MemRefBarrierFlag to be cleared")
		}
	})

	t.Run("safepoint_free_array_init_loop_elided", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks: []Block{
				{ID: 0, Term: TermJump, Succ0: 1},
				{ID: 1, Term: TermBranch, Succ0: 1, Succ1: 2, Preds: []uint16{0, 1}, IsLoopHdr: true},
				{ID: 2, Term: TermReturn, Preds: []uint16{1}},
			},
		}
		refVal := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		idx := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})
		nElems := addTestNode(f, 0, Node{Op: OpConstI32, Typ: MtI32, Imm64: 16})
		alloc := addTestNode(f, 0, Node{Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: 1, Arg0: nElems, Arg1: NoVal, Imm32: 0, Imm64: 4, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})
		eight := addTestNode(f, 0, Node{Op: OpConstI64, Typ: MtI64, Imm64: 8})
		payload := addTestNode(f, 0, Node{Op: OpI64Add, Typ: MtI64, Arg0: addr, Arg1: eight})

		elemAddr := addTestNode(f, 1, Node{Op: OpGCV6ElemAddr, Typ: MtI64, Sub: 2, Arg0: payload, Arg1: idx})
		setID := addTestNode(f, 1, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Flags: FlagGCArrayAccess, Arg0: elemAddr, Arg1: refVal, Imm32: 0})
		f.Blocks[1].TermCond = idx
		f.ComputeRPO()

		if !f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier elision in safepoint-free initializer loop")
		}
		if f.Nodes[setID].Sub&MemRefBarrierFlag != 0 {
			t.Fatal("expected MemRefBarrierFlag to be cleared in safepoint-free loop")
		}
	})

	t.Run("intervening_call_preserves_barrier", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks:     []Block{{ID: 0, Term: TermReturn}},
		}
		refVal := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		alloc := addTestNode(f, 0, Node{Op: OpGCV6StructAlloc, Typ: MtI64, Sub: 1, Imm32: 0, Imm64: 16, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})
		addTestNode(f, 0, Node{Op: OpCall, Typ: MtNone, Imm32: 0})
		setID := addTestNode(f, 0, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Arg0: addr, Arg1: refVal, Imm32: 8})
		f.ComputeRPO()

		if f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier to be preserved after intervening call")
		}
		if f.Nodes[setID].Sub&MemRefBarrierFlag == 0 {
			t.Fatal("MemRefBarrierFlag was unsoundly cleared after safepoint")
		}
	})

	t.Run("loop_with_safepoint_after_store_preserves_barrier", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks: []Block{
				{ID: 0, Term: TermJump, Succ0: 1},
				{ID: 1, Term: TermBranch, Succ0: 1, Succ1: 2, Preds: []uint16{0, 1}, IsLoopHdr: true},
				{ID: 2, Term: TermReturn, Preds: []uint16{1}},
			},
		}
		refVal := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		idx := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})
		alloc := addTestNode(f, 0, Node{Op: OpGCV6StructAlloc, Typ: MtI64, Sub: 1, Imm32: 0, Imm64: 16, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})

		// Store happens BEFORE call in loop body, so on iteration 2+ the call
		// has already executed and may have promoted alloc!
		setID := addTestNode(f, 1, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Arg0: addr, Arg1: refVal, Imm32: 8})
		addTestNode(f, 1, Node{Op: OpCall, Typ: MtNone, Imm32: 0})
		f.Blocks[1].TermCond = idx
		f.ComputeRPO()

		if f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier to be preserved in loop containing safepoint")
		}
		if f.Nodes[setID].Sub&MemRefBarrierFlag == 0 {
			t.Fatal("MemRefBarrierFlag was unsoundly cleared across loop back-edge safepoint")
		}
	})

	t.Run("dynamic_or_large_array_preserves_barrier", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks:     []Block{{ID: 0, Term: TermReturn}},
		}
		refVal := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 0, IsGCRef: true})
		dynLen := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI32, Imm32: 1})
		alloc := addTestNode(f, 0, Node{Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: 1, Arg0: dynLen, Arg1: NoVal, Imm32: 0, Imm64: 4, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})
		setID := addTestNode(f, 0, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Flags: FlagGCArrayAccess, Arg0: addr, Arg1: refVal, Imm32: 8})
		f.ComputeRPO()

		if f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier to be preserved on dynamic-length array (potential LOS)")
		}
		if f.Nodes[setID].Sub&MemRefBarrierFlag == 0 {
			t.Fatal("MemRefBarrierFlag was unsoundly cleared on dynamic array")
		}
	})

	t.Run("redundant_zero_init_elided_on_full_overwrite", func(t *testing.T) {
		f := &Func{
			HasGCAlloc: true,
			Blocks:     []Block{{ID: 0, Term: TermReturn}},
		}
		v0 := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
		v1 := addTestNode(f, 0, Node{Op: OpParam, Typ: MtI64, Imm32: 1})
		// 16-byte struct: header [0..4), field0 [4..8) i32, field1 [8..16) i64.
		alloc := addTestNode(f, 0, Node{Op: OpGCV6StructAlloc, Typ: MtI64, Sub: 1, Imm32: 0, Imm64: 16, IsGCRef: true})
		addr := addTestNode(f, 0, Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: alloc, Arg1: NoVal})
		addTestNode(f, 0, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI32 | MemRefBarrierFlag, Arg0: addr, Arg1: v0, Imm32: 4})
		addTestNode(f, 0, Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: MemI64, Arg0: addr, Arg1: v1, Imm32: 8})
		f.ComputeRPO()

		if !f.ElideFreshGCWriteBarriers() {
			t.Fatal("expected barrier + zero-init elision")
		}
		if f.Nodes[alloc].Sub&1 != 0 {
			t.Fatal("expected redundant zeroFields bit (Sub&1) to be cleared after full payload overwrite")
		}
	})
}
