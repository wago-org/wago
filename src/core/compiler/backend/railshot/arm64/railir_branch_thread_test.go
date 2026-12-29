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
)

func TestThreadConstBranchEdgesPreservesOtherBranchUse(t *testing.T) {
	// M's Phi controls both M and its successor T. Threading an incoming
	// constant edge around M would leave T's branch without its definition.
	f := &irFunc{
		Nodes: []irNode{
			{Op: irConstI32, Typ: t2.MachineType(mtI32), Imm64: 1},
			{Op: irConstI32, Typ: t2.MachineType(mtI32)},
			{Op: irPhi, Typ: t2.MachineType(mtI32), Block: 2, Arg0: 0},
		},
		Blocks: []irBlock{
			{ID: 0, Term: irTermJump, TermCond: railIRNoVal, Succ0: 2, Succ1: railIRNoBlock},
			{ID: 1, Term: irTermJump, TermCond: railIRNoVal, Succ0: 2, Succ1: railIRNoBlock},
			{ID: 2, Preds: []uint16{0, 1}, Phis: []uint16{2}, Term: irTermBranch, TermCond: 2, Succ0: 3, Succ1: 4},
			{ID: 3, Preds: []uint16{2}, Term: irTermBranch, TermCond: 2, Succ0: 5, Succ1: 4},
			{ID: 4, Preds: []uint16{2, 3}, Term: irTermReturn, TermCond: railIRNoVal, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
			{ID: 5, Preds: []uint16{3}, Term: irTermReturn, TermCond: railIRNoVal, Succ0: railIRNoBlock, Succ1: railIRNoBlock},
		},
		Phis:      []irPhiDesc{{ValID: 2, Block: 2, Typ: t2.MachineType(mtI32), InStart: 0, InCount: 2, InCap: 2}},
		PhiInputs: []irPhiInput{{Pred: 0, Val: 0}, {Pred: 1, Val: 1}},
		RPO:       []uint16{0, 1, 2, 3, 4, 5},
	}
	if f.ThreadConstBranchEdges(false) {
		t.Fatal("threaded an edge past a Phi still used by another branch")
	}
	if f.Blocks[0].Succ0 != 2 || f.Blocks[1].Succ0 != 2 {
		t.Fatal("changed predecessor edges")
	}
}
