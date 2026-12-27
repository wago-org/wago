// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (s packedLocStates) empty() bool { return !s.present }

// pinReg returns local x's dedicated register (GP or V/FP), whether it is a float
// register, and whether x is pinned at all.
func (f *fn) pinReg(x int) (reg Reg, isFloat, ok bool) {
	if x < 0 || x >= len(f.locals) {
		return regNone, false, false
	}
	d := f.locals[x]
	if d.reg == regNone {
		return regNone, false, false
	}
	return d.reg, d.isFloat, true
}

func (f *fn) localConstZero(x int) bool {
	return x >= 0 && x < len(f.locals) && f.locals[x].state == lsConstZero
}

// recoverLocal ensures pinned local x's value is in its register before a read.
// It materializes lazy declared-zero locals even in call-free functions.
func (f *fn) recoverLocal(x int) {
	reg, isFloat, ok := f.pinReg(x)
	if !ok {
		return
	}
	if f.locals[x].state == lsConstZero {
		f.materializeZeroLocal(x, false)
		return
	}
	if !f.usesCalls {
		return
	}
	if f.locals[x].state == lsMem {
		f.loadLocalReg(x, reg, isFloat)
		f.stats.peep("call-local-reload")
		if isFloat {
			f.stats.peep("call-local-reload-fp")
		} else {
			f.stats.peep("call-local-reload-gp")
		}
		f.locals[x].state = lsStackReg
	}
}

// markLocalDirty records that pinned local x was just written (value only in reg).
func (f *fn) markLocalDirty(x int) {
	if uint(x) < 64 {
		f.localConstMask &^= uint64(1) << uint(x)
	}
	if f.usesCalls || f.lazyZero || len(f.intervalLast) != 0 {
		f.locals[x].state = lsReg
	}
}

// reconcileLocals converges local state at a control-flow boundary. Lazy zero
// locals are materialized before paths diverge so unpinned locals have a real
// slot value on every edge. In call-making functions, pinned locals are also
// converged to lsStackReg so branches and fall-through agree on storage.
// Used where an eager full converge is the right call: loop entries (hoisting
// post-call reloads out of the body) and br_table (one state satisfying every
// target). Other edges use convergeEdgeTo's lazier per-frame agreement.
func (f *fn) reconcileLocals() {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, true)
			}
		}
	}
	if !f.usesCalls {
		return
	}
	if f.pinSlotMask == 0 {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		if f.calleeSavedABI && f.isCalleeSavedLocalIndex(x) {
			if d.state == lsMem {
				f.loadLocalReg(x, d.reg, d.isFloat)
			}
			f.locals[x].state = lsReg
			continue
		}
		switch d.state {
		case lsMem:
			f.loadLocalReg(x, d.reg, d.isFloat)
		case lsReg:
			f.storeLocalReg(x, d.reg, d.isFloat)
		}
		f.locals[x].state = lsStackReg
	}
}

// prepareCallingLoopEntry establishes the entry/backedge local-state target for
// a loop that contains calls. Callee-saved pins (X19..X23, D8..D14) stay in
// registers (lsReg) across all internal calls and backedges. Caller-saved pins
// are flushed once if dirty and demoted to lsMem so backedges never eagerly
// reload caller-saved locals that are unused or clobbered by calls in the loop.
func (f *fn) prepareCallingLoopEntry() {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, true)
			}
		}
	}
	if !f.usesCalls || f.pinSlotMask == 0 {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		if f.calleeSavedABI && f.isCalleeSavedLocalIndex(x) {
			if d.state == lsMem {
				f.loadLocalReg(x, d.reg, d.isFloat)
			}
			f.locals[x].state = lsReg
			continue
		}
		if d.isFloat {
			switch d.state {
			case lsMem:
				f.loadLocalReg(x, d.reg, true)
			case lsReg:
				f.storeLocalReg(x, d.reg, true)
			}
			f.locals[x].state = lsStackReg
			continue
		}
		if d.state == lsReg {
			f.storeLocalReg(x, d.reg, false)
		}
		f.locals[x].state = lsMem
	}
}

func (f *fn) packFrameEndSite(site int, conditional bool) uint32 {
	if site < 0 || site >= int(frameEndConditional)-1 {
		f.setRepresentationLimit(functionRepresentationFrameEnd)
		return 0
	}
	packed := uint32(site + 1) // zero remains the inline-site sentinel
	if conditional {
		packed |= frameEndConditional
	}
	return packed
}

func (f *fn) freeEndsBuf(b []uint32) {
	if capacity := cap(b); capacity > 0 && capacity <= maxRetainedEndsBufSites && len(f.scratchState().endsPool) < maxRetainedEndsBufs {
		f.scratchState().endsPool = append(f.scratchState().endsPool, b[:0])
	}
}

func (f *fn) convergeEdgeToWithDead(target *packedLocStates, deadGP, deadFP regMask, registerTarget bool, preferredEntry *packedLocStates) {
	locals := f.locals[:f.nLocals]
	// Lazy zeros materialize before choosing a target; register-only targets
	// otherwise preserve dirty pins. Non-lazy functions skip the zero scan.
	if f.lazyZero {
		for x := range locals {
			if locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, true)
			}
		}
	}
	if !f.usesCalls {
		return
	}
	// Merge snapshots describe only register-homed locals. Avoid allocating and
	// copying an all-dead snapshot for call-making functions with no local pins.
	if f.pinSlotMask == 0 {
		return
	}
	firstEdge := target.empty()
	if !registerTarget || !firstEdge {
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			local := &locals[x]
			// Callee-saved pins (X19..X23, D8..D14) survive all internal Wasm calls
			// in registers, so they never need eager [SP] publication on loop
			// entries, backedges, or control-flow joins.
			regOnly := registerTarget || f.isCalleeSavedLocalIndex(x)
			if local.state == lsReg && (!regOnly || (!firstEdge && target.get(slot) != lsReg)) {
				if f.v6IsLocalDeadAtCurPC(x) {
					local.state = lsMem
					f.stats.peep("merge-dead-store")
					continue
				}
				f.storeLocalReg(x, local.reg, local.isFloat)
				local.state = lsStackReg
			}
		}
	}
	if firstEdge { // first edge fixes the frame's merge state
		var t packedLocStates
		preferEntry := registerTarget && implicitEntryRegisterMergeEnabled && preferredEntry != nil && !preferredEntry.empty()
		changed := false
		if preferEntry {
			t.present = true
			for m := f.pinSlotMask; m != 0; m &= m - 1 {
				slot := bits.TrailingZeros64(m)
				x := int(f.pinnedLocals[slot])
				local := &locals[x]
				state := local.state
				// An implicit false edge already guarantees this register. Choosing
				// it here avoids a second state walk and a false-edge store stub.
				if preferredEntry.get(slot) == lsReg && state != lsReg {
					if state == lsMem {
						f.loadLocalReg(x, local.reg, local.isFloat)
						local.state = lsStackReg
					}
					state = lsReg
					changed = true
				}
				t.set(slot, state)
			}
		} else {
			t = f.packLocalStates()
		}
		*target = t
		if changed {
			f.stats.peep("implicit-entry-register-merge")
		}
		return
	}
	t := *target
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		local := &locals[x]
		reg, isFloat := local.reg, local.isFloat
		if (t.get(slot) == lsStackReg || t.get(slot) == lsReg) && local.state == lsMem {
			dead := deadGP.has(reg)
			if isFloat {
				dead = deadFP.has(reg)
			}
			if !dead && f.v6IsLocalDeadAtCurPC(x) {
				dead = true
			}
			if dead {
				t.set(slot, lsMem)
				f.stats.peep("merge-dead-reload")
				continue
			}
			f.loadLocalReg(x, reg, isFloat)
			local.state = lsStackReg
		}
	}
	*target = t
}

// planForwardMergeDeadLocals returns fixed register masks for target locals
// that arrive memory-only on the current forward edge and are overwritten or
// dead before their next read after the merge. It copies the active reader and
// uses constant storage; uncertainty, nested control, and fuel exhaustion keep
// the existing eager edge reload.
func (f *fn) planForwardMergeDeadLocals(r *wasm.Reader, target, source packedLocStates) (deadGP, deadFP regMask) {
	if !f.opt(optMergeNextUse) || !f.usesCalls || f.moduleEH || target.empty() {
		return 0, 0
	}
	var candidates [64]shared.MergeLocalCandidate
	n := 0
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		state := f.locals[x].state
		if !source.empty() {
			state = source.get(slot)
		}
		if (target.get(slot) != lsStackReg && target.get(slot) != lsReg) || state != lsMem {
			continue
		}
		d := f.locals[x]
		if n == len(candidates) {
			return 0, 0
		}
		candidates[n] = shared.MergeLocalCandidate{Local: uint32(x), Reg: uint8(d.reg), FP: d.isFloat}
		n++
	}
	if n == 0 {
		return 0, 0
	}
	gp, fp, ok := shared.ScanForwardMergeDeadLocals(r, f.localBase, candidates[:n])
	if !ok {
		return 0, 0
	}
	return regMask(gp), regMask(fp)
}

// setLocalsState installs a merge point's recorded target as the tracked state
// (no code): every reaching edge guaranteed at least this much.
func (f *fn) setLocalsState(t packedLocStates) {
	if !f.usesCalls || t.empty() {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = t.get(slot)
	}
}
