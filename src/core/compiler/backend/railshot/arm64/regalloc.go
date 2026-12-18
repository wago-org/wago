// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

var expensiveLoopLeaseEnabled = true

type intConstReg struct {
	typ     machineType
	bits    int64
	reg     Reg
	address bool
}

// On-the-fly register allocator — the core of WARP's speed. Values (locals,
// temporaries, deferred results) live in registers over the whole general-purpose
// file and are spilled to frame slots only when the allocator runs out. Ported
// from WARP's reqScratchReg / spillFromStack / liftToRegInPlace (Common.cpp) and
// the register occupancy the backend tracks (aarch64_cc.hpp).

const regNone Reg = 0xFF

// spillIfUsed evicts register r's occupant to a frame slot if one is resident,
// freeing r for a fixed-role use. AArch64 has no fixed-register ALU ops (mul/div/
// shift are all orthogonal), so this is needed far less than on x86; it survives
// only to free the X0 result register when it must hold a specific value.
func (f *fn) spillIfUsed(r Reg) {
	if u := f.s.node(f.regUser[r]); u != nil {
		f.spill(u)
	}
}

// spill evicts the register-resident value elem e to a fresh frame slot.
func (f *fn) spill(e *elem) {
	before := f.a.Len()
	defer func() { f.stats.addGCSpillReloadBytes(f.a.Len() - before) }()
	if e.st.kind == stMemRef {
		// e is a deferred load: e.st.reg holds the effective ADDRESS, not the
		// loaded value. Emit the load now and spill the value. Storing the address
		// register directly (and marking e as a plain slot value) would silently
		// drop the load, so a later reload uses the address as if it were the
		// loaded value. This mirrors the pending-load eviction in allocReg and the
		// stMemRef case of materialize(). Reached via spillIfUsed when a deferred
		// load's owned address register is reclaimed for a fixed role (e.g. the X0
		// result register).
		if e.st.typ.isFloat() {
			x := f.allocFReg(0)
			f.loadFMemRef(x, e)
			f.releaseMemRef(e.st)
			f.occupyF(e, x)
			f.spillF(e)

			return
		}

		dst := e.st.reg
		if e.st.memBorrow() >= 0 {
			// Borrowed pinned-local address register: never clobber it — load into
			// a fresh register instead.
			dst = f.allocReg(maskOf(e.st.reg))
		}
		f.loadMemRef(dst, e)
		f.occupy(e, dst)
		// e is now a plain register value; fall through to spill it.
	}

	f.stats.addSpill()
	r := e.st.reg
	// Fast O(1) baseline FP-register spill: if an unused caller-saved V register
	// is available (never touching callee-saved V8..V15, GC roots, or EH roots),
	// spill GP->V via FMOV instead of touching the stack.
	if altHomeCfg.enableTierB1 && !e.st.hasGCRoot() && !e.st.hasEHRoot() && (e.st.typ == mtI32 || e.st.typ == mtI64) {
		block := f.blockedFRegs(0)
		for _, vr := range fpAllocRegs[:24] {
			if f.fregUser[vr] == nilNodeID && !block.has(vr) {
				spillStart := f.a.Len()
				f.a.FmovFromGpr(vr, r, e.st.typ == mtI64)
				if profileEnabled {
					f.recordProfileCodeSite(spillStart, "gp-fp-spill")
				}
				f.regUser[r] = nilNodeID
				f.fregUser[vr] = f.s.id(e)
				f.replaceStorage(e, storage{kind: stFPSpill, typ: e.st.typ, reg: vr, meta: e.st.meta})
				if altHomeAuditEnabled {
					GlobalAltHomeAudit.BaselineFPSpills.Add(1)
				}
				return
			}
		}
	}
	if altHomeAuditEnabled {
		GlobalAltHomeAudit.BaselineStackSpill.Add(1)
	}
	slot := f.allocSpillSlot()
	spillStart := f.a.Len()
	f.st64(SP, f.spillOff(slot), r)
	if profileEnabled {
		f.recordProfileCodeSite(spillStart, "gp-spill")
	}
	f.regUser[r] = nilNodeID
	f.replaceStorage(e, storage{kind: stSlot, typ: e.st.typ, aux: uint32(slot)})
}

// allocSpillSlot returns the next 8-byte operand spill slot index, growing the frame.
func (f *fn) allocSpillSlot() int { return f.allocSpillSlots(1) }

func (f *fn) allocSpillSlots(n int) int {
	slot := f.curSpillSlot()
	if slot+n > f.maxSpill {
		f.maxSpill = slot + n
	}
	return slot
}

// curSpillSlot counts how many stack values currently occupy spill slots, giving
// the next free slot index. (Simple bump within the current operand-stack extent;
// slots are reclaimed as values are consumed.)
func (f *fn) curSpillSlot() int {
	used := f.spillFloor
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stSlot {
			end := e.st.slotIndex() + e.st.typ.stackSlots()
			if end > used {
				used = end
			}
		}
	}
	return used
}
