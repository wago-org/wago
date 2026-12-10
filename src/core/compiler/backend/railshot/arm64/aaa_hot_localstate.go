// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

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

func packLocalStates(locals []localDef) (snapshot packedLocStates) {
	snapshot.present = len(locals) != 0
	limit := min(len(locals), packedLocStateCapacity)
	for base := 0; base < limit; base += 32 {
		var word uint64
		for x := min(base+32, limit); x > base; x-- {
			word = word<<2 | uint64(locals[x-1].state)
		}
		snapshot.states[base>>5] = word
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
	for x := range f.locals {
		if _, _, ok := f.pinReg(x); ok {
			f.locals[x].state = lsReg
		}
	}
}

// prepareCallFreeLoopEntry establishes one register-resident state for a loop
// that cannot call. Unlike reconcileLocals it never writes an already-live pin
// to its canonical slot: the loop cannot observe that slot, and its backedges
// preserve the dedicated register. Memory-only pins are reloaded once before
// the header so the same instruction stream is correct on every iteration.
func (f *fn) prepareCallFreeLoopEntry() {
	for x := 0; x < f.nLocals; x++ {
		reg, isFloat, pinned := f.pinReg(x)
		if f.locals[x].state == lsConstZero {
			f.materializeZeroLocal(x, !pinned)
			continue
		}
		if !pinned {
			continue
		}
		if f.locals[x].state == lsMem {
			f.loadLocalReg(x, reg, isFloat)
			f.stats.peep("callfree-loop-entry-reload")
		}
		if f.locals[x].state == lsReg {
			f.stats.peep("callfree-loop-entry-store-elide")
		}
		f.locals[x].state = lsReg
	}
}

// spillLocalsForCall stores dirty pinned locals to their slots and marks all
// pinned locals clobbered (lsMem) — the WARP save-before-call step. No reload
// follows; the next read recovers lazily. Callers must emit this before a call.
func (f *fn) spillLocalsForCall() {
	position, discardDead := f.deadCallLocalPosition()
	deadRefMask := f.gcCallDeadRefMask
	f.gcCallDeadRefMask = 0
	f.spillLocalsForClobbersAtWithDeadRef(^regMask(0), ^regMask(0), discardDead, position, deadRefMask)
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
	if f.pinnedLocalMask&gpClobbers == 0 && f.fpinnedLocalMask&fpClobbers == 0 {
		return
	}
	for x := 0; x < f.nLocals; x++ {
		reg, isFloat, ok := f.pinReg(x)
		if !ok {
			continue
		}
		if isFloat {
			if !fpClobbers.has(reg) {
				continue
			}
		} else if !gpClobbers.has(reg) {
			continue
		}
		if !f.usesCalls {
			f.storeLocalReg(x, reg, isFloat) // old model: store selected pins; reloaded after the clobber
			continue
		}
		if f.locals[x].state == lsConstZero {
			continue // a clobbered register does not change the wasm local's zero value
		}
		if f.locals[x].state == lsReg { // dirty: write it back unless no source read remains
			last := f.intervalLast
			v6Dead := f.v6HasLocalLastGet && !f.hasLoop && !f.moduleEH && f.inlineDepth == 0 &&
				f.wasmPC >= f.tracePCBase && x < 64 &&
				(f.v6LocalLastGet[x] == 0 || f.v6LocalLastGet[x] <= uint32(f.wasmPC-f.tracePCBase))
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
	for x := 0; x < f.nLocals; x++ {
		reg, isFloat, ok := f.pinReg(x)
		if !ok {
			continue
		}
		if isFloat {
			if !fpClobbers.has(reg) {
				continue
			}
		} else if !gpClobbers.has(reg) {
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

// snapshotLocalStates captures the complete local-state tracker for speculative
// edge emission. Larger functions decline this edge optimization, including
// call-free functions with bounded wide pins.
func (f *fn) snapshotLocalStates() (localStateSnapshot, bool) {
	var snapshot localStateSnapshot
	if len(f.locals) > len(snapshot) {
		return snapshot, false
	}
	for x := range f.locals {
		snapshot[x] = f.locals[x].state
	}
	return snapshot, true
}

func (f *fn) restoreLocalStates(snapshot localStateSnapshot) {
	for x := range f.locals {
		f.locals[x].state = snapshot[x]
	}
}
