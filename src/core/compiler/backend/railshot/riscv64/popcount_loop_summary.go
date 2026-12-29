// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

var rvPopcountLoopSummaryEnabled = os.Getenv("WAGO_RV64_NO_POPCOUNT_LOOP_SUMMARY") != "1"

// emitRVPopcountLoopSummary replaces a proved post-test i32 recurrence
// x' = x & (x - 1) with independent affine updates a' = a + c by one O(1)
// branchless SWAR population count and closed affine updates, returning a
// JumpLong site that integer.go patches to the loop's end.
func emitRVPopcountLoopSummary(
	source *wasm.Reader,
	nlocals int,
	locals, localRefs []bool,
	emit *integerEmitter,
) int {
	if !rvPopcountLoopSummaryEnabled || emit == nil || emit.err != nil || emit.a.Err() != nil {
		return -1
	}
	var p shared.PopcountLoopPlan
	isI32 := func(idx uint32) bool {
		i := int(idx)
		return i < nlocals && !locals[i] && (len(localRefs) == 0 || !localRefs[i])
	}
	if !shared.InspectPopcountLoop(source, isI32, &p) {
		return -1
	}

	a := &emit.a
	popLoc := int(p.Cells[p.Pop].Index)
	emit.Load(uint8(enc.X5), emit.LocalOffset(popLoc), false)

	// Branchless 32-bit SWAR popcount in X5 using X6, X7.
	a.Srliw(enc.X6, enc.X5, 1)
	a.Constant32(enc.X7, 0x55555555)
	a.And(enc.X6, enc.X6, enc.X7)
	a.Subw(enc.X5, enc.X5, enc.X6)

	a.Constant32(enc.X7, 0x33333333)
	a.Srliw(enc.X6, enc.X5, 2)
	a.And(enc.X5, enc.X5, enc.X7)
	a.And(enc.X6, enc.X6, enc.X7)
	a.Addw(enc.X5, enc.X5, enc.X6)

	a.Srliw(enc.X6, enc.X5, 4)
	a.Addw(enc.X5, enc.X5, enc.X6)
	a.Constant32(enc.X7, 0x0f0f0f0f)
	a.And(enc.X5, enc.X5, enc.X7)
	a.Constant32(enc.X7, 0x01010101)
	a.Mulw(enc.X5, enc.X5, enc.X7)
	a.Srliw(enc.X5, enc.X5, 24)

	// trips = max(popcnt(x), 1) in X5
	skipOne := a.Len()
	a.Branch(enc.NE, enc.X5, enc.Zero, 0)
	a.Addiw(enc.X5, enc.Zero, 1)
	if err := a.PatchBranch(skipOne, a.Len()); err != nil {
		emit.err = err
	}

	for i := 0; i < p.N; i++ {
		c := p.Cells[i]
		if !c.Written || c.Pop || c.Delta == 0 {
			continue
		}
		loc := int(c.Index)
		emit.Load(uint8(enc.X6), emit.LocalOffset(loc), false)
		switch c.Delta {
		case 1:
			a.Addw(enc.X6, enc.X6, enc.X5)
		case ^uint32(0):
			a.Subw(enc.X6, enc.X6, enc.X5)
		default:
			a.Constant32(enc.X7, c.Delta)
			a.Mulw(enc.X7, enc.X5, enc.X7)
			a.Addw(enc.X6, enc.X6, enc.X7)
		}
		emit.Store(emit.LocalOffset(loc), uint8(enc.X6), false)
	}
	emit.Store(emit.LocalOffset(popLoc), uint8(enc.Zero), false)
	return emit.Jump()
}
