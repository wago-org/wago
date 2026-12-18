// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "testing"

// TestLoopLiveMaskAltHomeBank verifies that irAltHi32 alternate spill homes
// are recorded in loopLiveGP (not loopLiveFP), while XMM-backed alternate homes
// are recorded in loopLiveFP.
func TestLoopLiveMaskAltHomeBank(t *testing.T) {
	var f irFunc
	f.hasAnyLoop = true
	f.blocks = []irBlock{
		{
			isLoopHdr: true,
			startPos:  10,
			endPos:    20,
			preds:     []uint16{1, 0},
			term:      irTermBranch,
			succ0:     0,
			succ1:     2,
			nodes:     []uint16{0, 1, 0, 1, 0, 1},
		},
	}
	f.nodes = []irNode{
		{op: irParam, typ: mtI32, physReg: regNone, block: 0, pos: 10},
		{op: irParam, typ: mtI32, physReg: regNone, block: 0, pos: 10},
	}
	f.altHomes = []irAltHome{
		{kind: irAltHi32, reg: R10},
		{kind: irAltFPScalar, reg: 5},
	}
	f.intervals = []irInterval{
		{val: 0, start: 0, end: 30},
		{val: 1, start: 0, end: 30},
	}
	f.computeLoopLiveMasks()
	b := &f.blocks[0]
	if !b.loopLiveGP.has(R10) {
		t.Fatalf("expected loopLiveGP to include R10 for irAltHi32, got %#x", uint32(b.loopLiveGP))
	}
	if b.loopLiveFP.has(R10) {
		t.Fatalf("expected loopLiveFP NOT to include R10 for irAltHi32, got %#x", uint32(b.loopLiveFP))
	}
	if !b.loopLiveFP.has(5) {
		t.Fatalf("expected loopLiveFP to include XMM5 for irAltFPScalar, got %#x", uint32(b.loopLiveFP))
	}
	if b.loopLiveGP.has(5) {
		t.Fatalf("expected loopLiveGP NOT to include reg 5 for irAltFPScalar, got %#x", uint32(b.loopLiveGP))
	}
}
