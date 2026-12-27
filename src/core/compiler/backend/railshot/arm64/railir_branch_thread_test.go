// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "testing"

func TestThreadConstBranchEdgesPreservesOtherBranchUse(t *testing.T) {
	// M's Phi controls both M and its successor T. Threading an incoming
	// constant edge around M would leave T's branch without its definition.
	f := &irFunc{
		nodes: []irNode{
			{op: irConstI32, typ: mtI32, imm64: 1},
			{op: irConstI32, typ: mtI32},
			{op: irPhi, typ: mtI32, block: 2, arg0: 0},
		},
		blocks: []irBlock{
			{id: 0, term: irTermJump, termCond: railIRNoVal, succ0: 2, succ1: railIRNoBlock},
			{id: 1, term: irTermJump, termCond: railIRNoVal, succ0: 2, succ1: railIRNoBlock},
			{id: 2, preds: []uint16{0, 1}, phis: []uint16{2}, term: irTermBranch, termCond: 2, succ0: 3, succ1: 4},
			{id: 3, preds: []uint16{2}, term: irTermBranch, termCond: 2, succ0: 5, succ1: 4},
			{id: 4, preds: []uint16{2, 3}, term: irTermReturn, termCond: railIRNoVal, succ0: railIRNoBlock, succ1: railIRNoBlock},
			{id: 5, preds: []uint16{3}, term: irTermReturn, termCond: railIRNoVal, succ0: railIRNoBlock, succ1: railIRNoBlock},
		},
		phis:      []irPhiDesc{{valID: 2, block: 2, typ: mtI32, inStart: 0, inCount: 2, inCap: 2}},
		phiInputs: []irPhiInput{{pred: 0, val: 0}, {pred: 1, val: 1}},
		rpo:       []uint16{0, 1, 2, 3, 4, 5},
	}
	if f.threadConstBranchEdges(false) {
		t.Fatal("threaded an edge past a Phi still used by another branch")
	}
	if f.blocks[0].succ0 != 2 || f.blocks[1].succ0 != 2 {
		t.Fatal("changed predecessor edges")
	}
}
