// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestSynthesizeTailRecursionLoopAccumulator(t *testing.T) {
	// Factorial:
	//   func fact(n i32) i32 {
	//     if n <= 1 { return 1 }
	//     return n * fact(n - 1)
	//   }
	f := &Func{
		Target:     &TargetARM64,
		HasAnyCall: true,
		NumResults: 1,
		ResultType: MtI32,
		Blocks: []Block{
			{ID: 0, Term: TermBranch, Succ0: 1, Succ1: 2},
			{ID: 1, Term: TermReturn, Preds: []uint16{0}},
			{ID: 2, Term: TermReturn, Preds: []uint16{0}},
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
	nParam := addN(0, Node{Op: OpParam, Typ: MtI32, Imm32: 0})
	c1 := addN(0, Node{Op: OpConstI32, Typ: MtI32, Imm64: 1})
	cond := addN(0, Node{Op: OpI32LeS, Typ: MtI32, Arg0: nParam, Arg1: c1})
	f.Blocks[0].TermCond = cond

	// Base case block 1: return 1.
	f.Blocks[1].TermCond = c1

	// Recursive block 2: return n * fact(n - 1).
	nSub := addN(2, Node{Op: OpI32Sub, Typ: MtI32, Arg0: nParam, Arg1: c1})
	argStart := uint16(len(f.ExtraArgs))
	f.ExtraArgs = append(f.ExtraArgs, nSub)
	call := addN(2, Node{Op: OpCall, Typ: MtI32, Arg0: argStart, Arg1: 1, Imm32: 0})
	mul := addN(2, Node{Op: OpI32Mul, Typ: MtI32, Arg0: nParam, Arg1: call})
	f.Blocks[2].TermCond = mul
	f.ComputeRPO()

	if err := f.Verify(); err != nil {
		t.Fatalf("initial IR invalid: %v", err)
	}
	if !f.synthesizeTailRecursionLoop(0) {
		t.Fatal("expected factorial to convert to accumulator-passing loop")
	}
	if f.HasAnyCall {
		t.Fatal("expected self-call to be eliminated (HasAnyCall == false)")
	}
	if !f.HasAnyLoop {
		t.Fatal("expected HasAnyLoop == true after tail-recursion synthesis")
	}
	if err := f.Verify(); err != nil {
		t.Fatalf("IR invalid after synthesizeTailRecursionLoop: %v", err)
	}
}
