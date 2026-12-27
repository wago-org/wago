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
)

// TestLoopLiveMaskAltHomeBank verifies that irAltHi32 alternate spill homes
// are recorded in loopLiveGP (not loopLiveFP), while XMM-backed alternate homes
// are recorded in loopLiveFP.
func TestLoopLiveMaskAltHomeBank(t *testing.T) {
	var f irFunc
	f.HasAnyLoop = true
	f.Blocks = []irBlock{
		{
			IsLoopHdr: true,
			StartPos:  10,
			EndPos:    20,
			Preds:     []uint16{1, 0},
			Term:      irTermBranch,
			Succ0:     0,
			Succ1:     2,
			Nodes:     []uint16{0, 1, 0, 1, 0, 1},
		},
	}
	f.Nodes = []irNode{
		{Op: irParam, Typ: t2.MachineType(mtI32), PhysReg: t2.Reg(regNone), Block: 0, Pos: 10},
		{Op: irParam, Typ: t2.MachineType(mtI32), PhysReg: t2.Reg(regNone), Block: 0, Pos: 10},
	}
	f.AltHomes = []irAltHome{
		{Kind: irAltHi32, Reg: t2.Reg(R10)},
		{Kind: irAltFPScalar, Reg: 5},
	}
	f.Intervals = []irInterval{
		{Val: 0, Start: 0, End: 30},
		{Val: 1, Start: 0, End: 30},
	}
	f.ComputeLoopLiveMasks()
	b := &f.Blocks[0]
	if !b.LoopLiveGP.Has(t2.Reg(R10)) {
		t.Fatalf("expected loopLiveGP to include R10 for irAltHi32, got %#x", uint32(b.LoopLiveGP))
	}
	if b.LoopLiveFP.Has(t2.Reg(R10)) {
		t.Fatalf("expected loopLiveFP NOT to include R10 for irAltHi32, got %#x", uint32(b.LoopLiveFP))
	}
	if !b.LoopLiveFP.Has(5) {
		t.Fatalf("expected loopLiveFP to include XMM5 for irAltFPScalar, got %#x", uint32(b.LoopLiveFP))
	}
	if b.LoopLiveGP.Has(5) {
		t.Fatalf("expected loopLiveGP NOT to include reg 5 for irAltFPScalar, got %#x", uint32(b.LoopLiveGP))
	}
}
