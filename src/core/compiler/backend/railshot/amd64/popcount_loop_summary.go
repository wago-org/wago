// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && (!tinygo || !wago_lean)

package amd64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/encoder/amd64"
)

var popcountLoopSummaryEnabled = os.Getenv("WAGO_AMD64_NO_POPCOUNT_LOOP_SUMMARY") != "1"

// emitPopcountLoopSummary replaces a proved post-test i32 recurrence
// x' = x & (x - 1) with independent affine updates a' = a + c by one O(1)
// population count (POPCNT when supported, else branchless SWAR) and closed
// affine updates, then jumps past the scalar loop.
func (f *fn) emitPopcountLoopSummary(source *wasm.Reader) {
	if !popcountLoopSummaryEnabled || f.byteReduceLoop != nil || f.interruptible || f.moduleEH ||
		f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 ||
		f.depth() != 0 || (profileEnabled && f.stats != nil && f.stats.RecordSources) {
		return
	}
	var p shared.PopcountLoopPlan
	isI32 := func(idx uint32) bool {
		return int(idx) < f.nLocals && f.localType[idx] == mtI32
	}
	if !shared.InspectPopcountLoop(source, isI32, &p) {
		return
	}
	var localPins regallocReadMask
	if regallocCheckEnabled {
		localPins = f.checkProtectLocalPins()
		defer checkRestoreRead(f, localPins)
	}
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved).add(RAX).add(RDX)
	tmp := regNone
	for _, reg := range gpAlloc {
		if !blocked.has(reg) && f.regUser[reg] == nil {
			tmp = reg
			break
		}
	}
	if tmp == regNone {
		return
	}

	read32 := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovRegReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.XorSelf32(dst)
		} else {
			f.loadFrameInt(dst, f.localAddr(local), mtI32)
		}
	}
	publish32 := func(local int, val Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			if regallocCheckEnabled {
				f.checkAllowLocalPinWrite(localPins, local)
			}
			f.a.MovRegReg32(reg, val)
			f.markLocalDirty(local)
		} else {
			f.storeFrameInt(f.localAddr(local), val, mtI32)
			f.locals[local].state = lsMem
		}
	}

	for i := 0; i < p.N; i++ {
		if p.Cells[i].Written {
			f.recoverLocal(int(p.Cells[i].Index))
		}
	}

	popLoc := int(p.Cells[p.Pop].Index)
	read32(popLoc, RAX)
	if f.cpuHas(shared.AMD64POPCNT) {
		f.a.Popcnt(RAX, RAX, false)
	} else {
		f.a.MovRegReg32(RDX, RAX)
		f.a.ShiftImm(5, RDX, 1, false)
		f.a.AluRI(4, RDX, 0x55555555, false)
		f.a.Sub32(RAX, RDX)
		f.a.MovRegReg32(RDX, RAX)
		f.a.AluRI(4, RAX, 0x33333333, false)
		f.a.ShiftImm(5, RDX, 2, false)
		f.a.AluRI(4, RDX, 0x33333333, false)
		f.a.Add32(RAX, RDX)
		f.a.MovRegReg32(RDX, RAX)
		f.a.ShiftImm(5, RDX, 4, false)
		f.a.Add32(RAX, RDX)
		f.a.AluRI(4, RAX, 0x0f0f0f0f, false)
		f.a.ImulRI(RAX, 0x01010101, false)
		f.a.ShiftImm(5, RAX, 24, false)
	}
	// trips = max(popcnt(x), 1) in RAX
	f.a.MovImm32(tmp, 1)
	f.a.TestSelf(RAX, false)
	f.a.Cmovcc(amd64.CondE, RAX, tmp, false)

	for i := 0; i < p.N; i++ {
		c := p.Cells[i]
		if !c.Written || c.Pop || c.Delta == 0 {
			continue
		}
		loc := int(c.Index)
		read32(loc, RDX)
		switch c.Delta {
		case 1:
			f.a.Add32(RDX, RAX)
		case ^uint32(0):
			f.a.Sub32(RDX, RAX)
		default:
			f.a.ImulRRI(tmp, RAX, int32(c.Delta), false)
			f.a.Add32(RDX, tmp)
		}
		publish32(loc, RDX)
	}
	f.a.XorSelf32(RDX)
	publish32(popLoc, RDX)

	f.byteReduceLoop = &byteReduceState{depth: len(f.ctrl) + 1, endSite: f.a.JmpPlaceholder()}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("popcount-loop-summary")
}
