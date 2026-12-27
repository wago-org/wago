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

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func (f *fn) setLocalPin(x int, reg Reg, isFloat bool) {
	if f.locals[x].pinSlot == unpinnedSlot {
		slot := bits.TrailingZeros64(^(f.pinSlotMask | f.hiddenPinSlotMask))
		if slot >= packedLocStateCapacity {
			panic("arm64: pinned local slots exceed packedLocStateCapacity")
		}
		f.pinSlotMask |= uint64(1) << uint(slot)
		f.pinnedLocals[slot] = uint32(x)
		f.locals[x].pinSlot = uint8(slot)
	}
	f.locals[x].reg = reg
	f.locals[x].isFloat = isFloat
	if isFloat {
		f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
	} else {
		f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
	}
	if uint(x) < 64 && f.calleeSavedABI {
		if isFloat {
			if f.calleeSavedFPMask.has(reg) {
				f.calleeSavedLocalMask |= uint64(1) << uint(x)
			} else {
				f.calleeSavedLocalMask &^= uint64(1) << uint(x)
			}
		} else if (!f.tracksGCFrameRoots() || !f.gcFrameRoots.TracksLocal(uint32(x))) && f.calleeSavedGPMask.has(reg) {
			f.calleeSavedLocalMask |= uint64(1) << uint(x)
		} else {
			f.calleeSavedLocalMask &^= uint64(1) << uint(x)
		}
	}
}

func (f *fn) clearLocalPin(x int) {
	reg := f.locals[x].reg
	isFloat := f.locals[x].isFloat
	if slot := f.locals[x].pinSlot; slot != unpinnedSlot {
		f.pinSlotMask &^= uint64(1) << uint(slot)
		f.locals[x].pinSlot = unpinnedSlot
	}
	f.locals[x].reg = regNone
	f.locals[x].isFloat = false
	if reg != regNone {
		if isFloat {
			f.fpinnedLocalMask = f.fpinnedLocalMask.remove(reg)
		} else {
			f.pinnedLocalMask = f.pinnedLocalMask.remove(reg)
		}
	}
	if uint(x) < 64 {
		f.calleeSavedLocalMask &^= uint64(1) << uint(x)
	}
}

func (s packedLocStates) get(index int) locState {
	if index < 0 || index >= packedLocStateCapacity {
		return lsReg
	}
	return locState(s.states[index>>5] >> (uint(index&31) * 2) & 3)
}

func (s *packedLocStates) set(index int, state locState) {
	s.present = true
	if index < 0 || index >= packedLocStateCapacity {
		return
	}
	word := index >> 5
	shift := uint(index&31) * 2
	mask := uint64(3) << shift
	s.states[word] = s.states[word]&^mask | uint64(state)<<shift
}

func (f *fn) packLocalStates() (snapshot packedLocStates) {
	if f.pinSlotMask == 0 {
		return
	}
	snapshot.present = true
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		snapshot.set(slot, f.locals[x].state)
	}
	return
}

func (f *fn) storeLocalReg(x int, reg Reg, isFloat bool) {
	// arm64: frame slots are addressed off SP; the store helpers hide the
	// scaled-immediate encodability fallback (large frames overflow imm12) —
	// see CONTRACT §6.1. Float slots pick STR S/D by the local's f64-ness; a
	// v128 pin needs the full 128-bit STR Q.
	if f.localType[x] == mtV128 {
		f.stV128(a64.SP, f.localOff(x), reg)
	} else if isFloat {
		f.fst(a64.SP, f.localOff(x), reg, f.localType[x] == mtF64)
	} else {
		f.st64(a64.SP, f.localOff(x), reg)
	}
}

func (f *fn) loadLocalReg(x int, reg Reg, isFloat bool) {
	if f.localType[x] == mtV128 {
		f.a.LdrQ(reg, a64.SP, f.localOff(x))
	} else if isFloat {
		f.fld(reg, a64.SP, f.localOff(x), f.localType[x] == mtF64)
	} else {
		f.ld64(reg, a64.SP, f.localOff(x))
	}
}

func (f *fn) markPinnedLocalsDirty() {
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = lsReg
	}
}

// prepareCallFreeLoopEntry establishes one register-resident state for a loop
// that cannot call. Unlike reconcileLocals it never writes an already-live pin
// to its canonical slot: the loop cannot observe that slot, and its backedges
// preserve the dedicated register. Memory-only pins are reloaded once before
// the header so the same instruction stream is correct on every iteration.
func (f *fn) prepareCallFreeLoopEntry() {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, f.locals[x].reg == regNone)
			}
		}
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		if d.state == lsMem {
			f.loadLocalReg(x, d.reg, d.isFloat)
			f.stats.peep("callfree-loop-entry-reload")
		}
		if d.state == lsReg {
			f.stats.peep("callfree-loop-entry-store-elide")
		}
		f.locals[x].state = lsReg
	}
}

// spillLocalsForCall stores dirty pinned locals to their slots and marks all
// pinned locals clobbered (lsMem) — the WARP save-before-call step. No reload
// follows; the next read recovers lazily. Callers must emit this before a call.
func (f *fn) spillLocalsForCall() {
	f.publishCalleeSavedLocalsForEH()
	position, discardDead := f.deadCallLocalPosition()
	gpClobbers, fpClobbers := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		gpClobbers &^= f.calleeSavedGPMask
		fpClobbers &^= f.calleeSavedFPMask
	}
	deadRefMask := f.gcCallDeadRefMask
	f.gcCallDeadRefMask = 0
	f.spillLocalsForClobbersAtWithDeadRef(gpClobbers, fpClobbers, discardDead, position, deadRefMask)
}

// Loop-free interval candidates retain exact source offsets for every local's
// final read. Backedges, EH and inlined readers decline through the existing
// interval-admission and local guards.
func (f *fn) deadCallLocalPosition() (uint32, bool) {
	if f.hasLoop || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || len(f.intervalLast) != f.nLocals {
		return 0, false
	}
	return uint32(f.wasmPC - f.tracePCBase), true
}

func (f *fn) spillLocalsForClobbersAt(gpClobbers, fpClobbers regMask, discardDead bool, position uint32) {
	f.spillLocalsForClobbersAtWithDeadRef(gpClobbers, fpClobbers, discardDead, position, 0)
}

func (f *fn) spillLocalsForClobbersAtWithDeadRef(gpClobbers, fpClobbers regMask, discardDead bool, position uint32, deadRefMask uint64) {
	if f.pinnedLocalMask&gpClobbers == 0 && f.fpinnedLocalMask&fpClobbers == 0 && !f.tracksGCFrameRoots() {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		reg, isFloat := d.reg, d.isFloat
		if isFloat {
			if !fpClobbers.has(reg) {
				continue
			}
		} else if !gpClobbers.has(reg) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(x))) {
			continue
		}
		if !f.usesCalls {
			f.storeLocalReg(x, reg, isFloat) // old model: store selected pins; reloaded after the clobber
			continue
		}
		if d.state == lsConstZero {
			continue // a clobbered register does not change the wasm local's zero value
		}
		if d.state == lsReg { // dirty: write it back unless no source read remains
			last := f.intervalLast
			v6Dead := f.v6IsLocalDeadAtCurPC(x)
			if (x < 64 && deadRefMask&(1<<uint(x)) != 0) || (discardDead && (last[x] == 0 || last[x] <= position)) || v6Dead {
				f.stats.peep("dead-call-local-store")
			} else {
				f.storeLocalReg(x, reg, isFloat)
				f.stats.peep("call-local-store")
			}
		}
		f.locals[x].state = lsMem // the fixed sequence or callee clobbers the register
	}
}

// reloadLocalsForCall restores every pinned local after a call — only for the
// non-STACK_REG model (usesCalls false); STACK_REG reloads lazily on read.
func (f *fn) reloadLocalsForCall() {
	f.reloadLocalsForClobbers(^regMask(0), ^regMask(0))
}

func (f *fn) reloadLocalsForClobbers(gpClobbers, fpClobbers regMask) {
	if f.usesCalls {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		d := f.locals[x]
		reg, isFloat := d.reg, d.isFloat
		if isFloat {
			if !fpClobbers.has(reg) {
				continue
			}
		} else if !gpClobbers.has(reg) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(x))) {
			continue
		}
		f.loadLocalReg(x, reg, isFloat)
	}
}

func (f *fn) appendEndSite(sites *[]uint32, site uint32) {
	if *sites == nil {
		if n := len(f.scratchState().endsPool); n > 0 {
			*sites = f.scratchState().endsPool[n-1][:0]
			f.scratchState().endsPool[n-1] = nil
			f.scratchState().endsPool = f.scratchState().endsPool[:n-1]
		}
	}
	*sites = append(*sites, site)
}

// snapshotLocalStates captures the pinned-local state tracker for speculative
// edge emission. Functions with unmaterialized unpinned lazy-zero locals
// decline because restoring only pinned slots would not restore unpinned zeros.
func (f *fn) snapshotLocalStates() (packedLocStates, bool) {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].pinSlot == unpinnedSlot && f.locals[x].state == lsConstZero {
				return packedLocStates{}, false
			}
		}
	}
	return f.packLocalStates(), true
}

func (f *fn) restoreLocalStates(snapshot packedLocStates) {
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = snapshot.get(slot)
	}
}
