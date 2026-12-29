// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"math/bits"
)

func (s packedLocStates) empty() bool { return !s.present }

// pinReg returns local x's dedicated register (GP or V/FP), whether it is a float
// register, and whether x is pinned at all.
func (f *zT1Fn) pinReg(x int) (reg Reg, isFloat, ok bool) {
	if x < 0 || x >= len(f.locals) {
		return regNone, false, false
	}
	d := f.locals[x]
	if d.reg == regNone {
		return regNone, false, false
	}
	return d.reg, d.isFloat, true
}

func (f *zT1Body) localConstZero(x int) bool {
	return x >= 0 && x < len(f.locals) && f.locals[x].state == lsConstZero
}

// recoverLocal ensures pinned local x's value is in its register before a read.
// It materializes lazy declared-zero locals even in call-free functions.
func (f *zT1Body) recoverLocal(x int) {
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
func (f *zT1Body) markLocalDirty(x int) {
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
func (f *zT1Body) reconcileLocals() {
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
func (f *zT1Body) prepareCallingLoopEntry() {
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

func (f *zT1Body) packFrameEndSite(site int, conditional bool) uint32 {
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

func (f *zT1Body) freeEndsBuf(b []uint32) {
	if capacity := cap(b); capacity > 0 && capacity <= maxRetainedEndsBufSites && len(f.scratchState().endsPool) < maxRetainedEndsBufs {
		f.scratchState().endsPool = append(f.scratchState().endsPool, b[:0])
	}
}

func (f *zT1Body) convergeEdgeToWithDead(target *packedLocStates, deadGP, deadFP regMask, registerTarget bool, preferredEntry *packedLocStates) {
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
func (f *zT1Body) planForwardMergeDeadLocals(r *wasm.Reader, target, source packedLocStates) (deadGP, deadFP regMask) {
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
func (f *zT1Body) setLocalsState(t packedLocStates) {
	if !f.usesCalls || t.empty() {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = t.get(slot)
	}
}

func (f *zT1Fn) cachedIntConst(st storage) (Reg, bool) {
	for i := 0; i < int(f.iconstN); i++ {
		c := f.iconsts[i]
		if !c.address && c.typ == st.typ && c.bits == st.cval {
			return c.reg, true
		}
	}
	return regNone, false
}

func (f *zT1Body) preloadLoopIntConsts(h *funcHintView) {
	if !f.opt(optLoopIntConst) || f.makesCalls || (h.loopIntConstCount == 0 && h.loopIntOneHints() == 0) {
		return
	}
	if h.loopIntConstCount != 0 {
		f.reserveLoopIntConsts(h, false, false)
	}
	if hints := h.loopIntOneHints(); hints != 0 {
		inline := funcHintView{funcHints: h.funcHints}
		if hints&loopI32OneHintMask != 0 {
			inline.loopIntConst[inline.loopIntConstCount] = 1
			inline.loopIntConstTypes |= 1 << (2 * inline.loopIntConstCount)
			inline.loopIntConstCount++
		}
		if hints&loopI64OneHintMask != 0 {
			inline.loopIntConst[inline.loopIntConstCount] = 1
			inline.loopIntConstTypes |= 2 << (2 * inline.loopIntConstCount)
			inline.loopIntConstCount++
		}
		f.reserveLoopIntConsts(&inline, false, false)
	}
}

func (f *zT1Body) reserveLoopIntConsts(h *funcHintView, scoped, callSafe bool) {
	for i := 0; i < int(h.loopIntConstCount) && int(f.iconstN) < len(f.iconsts); i++ {
		if h.loopIntConstTypes>>(2*i)&3 != 3 {
			typ := mtI32
			if h.loopIntConstTypes>>(2*i)&3 == 2 {
				typ = mtI64
			}
			if _, ok := f.cachedIntConst(storage{typ: typ, cval: h.loopIntConst[i]}); ok {
				continue
			}
		}
		address := h.loopIntConstTypes>>(2*i)&3 == 3
		if address && (!f.opt(optLoopMemoryBase) || f.memoryAddr64(0) || f.threadedMemory0 ||
			h.flags.has(hintUsesBulkMem|hintMutatesTable|hintModuleEH) || f.moduleEH ||
			len(f.customInstructions) != 0 || f.m != nil && len(f.m.Tables) != 0) {
			continue
		}
		reg := regNone
		candidates := [...]Reg{X25, X24, X23, X27, X14, X13}
		for _, candidate := range candidates {
			if callSafe && !callerPinPreservedReg(candidate) {
				continue
			}
			if wideScopedLoopConstsEnabled && f.regUser[candidate] != nilNodeID {
				continue
			}
			if candidate == X14 || candidate == X13 {
				// Fixed-register bulk/table/EH lowering cannot preserve scratch
				// constants. A scoped lease has scanned the entire loop for those
				// barriers, even if an unrelated table exists in the module.
				// Keep an ordinary temporary-register floor too.
				if h.flags.has(hintUsesBulkMem|hintMutatesTable|hintModuleEH) || f.moduleEH ||
					(f.m != nil && len(f.m.Tables) != 0 && (!scoped || !wideScopedLoopConstsEnabled)) || len(f.customInstructions) != 0 {
					continue
				}
				free := 0
				for _, r := range gpAlloc {
					if !f.reserved.has(r) && !f.pinnedLocalMask.has(r) && f.regUser[r] == nilNodeID {
						free++
					}
				}
				floor := 7
				if address {
					floor = 4
				} else if expensiveLoopLeaseEnabled && h.loopIntConstTypes>>(2*i)&3 == 2 && intConstWideMoveCost(h.loopIntConst[i], 2) >= 3 {
					floor = 4
				}
				if free <= floor {
					continue
				}
			}
			if !f.reserved.has(candidate) && !f.pinnedLocalMask.has(candidate) {
				reg = candidate
				break
			}
		}
		if reg == regNone {
			if f.opt(optLoopMemoryBase) {
				continue
			}
			break
		}
		typ := mtI32
		if address || h.loopIntConstTypes>>(2*i)&3 == 2 {
			typ = mtI64
		}
		bits := h.loopIntConst[i]
		if address {
			f.a.AddImm64LSL12(reg, linMemReg, uint32(bits))
			f.stats.peep("loop-memory-base")
		} else {
			f.loadConst(reg, storage{kind: stConst, typ: typ, cval: bits})
		}
		f.iconsts[f.iconstN] = intConstReg{typ: typ, bits: bits, reg: reg, address: address}
		if regallocCheckEnabled {
			f.checkImmutable(reg, false, 8)
		}
		f.iconstN++
		f.reserved = f.reserved.add(reg)
		if !address {
			f.stats.peep("loop-int-const")
		}
	}
}

func (f *zT1Body) intConstReadReg(st storage, avoid regMask) (Reg, bool) {
	if reg, ok := f.cachedIntConst(st); ok {
		return reg, false
	}
	reg := f.allocReg(avoid)
	f.loadConst(reg, st)
	return reg, true
}

// occupy records that value elem e now lives in register r. When e was a deferred
// node, its storage inherits the node's result type so downstream consumers
// (select width, result marshaling) see the correct machine type.
func (f *zT1Fn) occupy(e *elem, r Reg) {
	if regallocCheckEnabled {
		f.checkOccupy(e, r, false)
	}

	f.regUser[r] = f.s.id(e)
	if e.isDeferred() {
		f.s.removePendingDeferred()
		f.invalidateFrameForwardReg(r)
	}
	e.st.kind, e.st.reg = stReg, r
	e.setElemKind(ekValue)
}

// pushReg pushes a register-resident value of the given type onto the operand
// stack and records the register's new owner.
func (f *zT1Body) pushReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.regUser[r] = f.s.head.prev
	return e
}

// release marks register r free (its value has been consumed or moved out).
func (f *zT1Fn) release(r Reg) {
	if r != regNone {
		f.regUser[r] = nilNodeID
	}
}

// unblockedGPCount returns the number of allocatable GP registers not currently
// pinned, reserved, or bound to pinned locals.
func (f *zT1Body) unblockedGPCount() int {
	block := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	n := 0
	for _, r := range gpAlloc {
		if !block.has(r) {
			n++
		}
	}
	return n
}

// allocReg returns a free allocatable GPR, spilling the deepest spillable value
// on the stack when none is free. Registers in `avoid` (live operands) and
// f.pinned are never chosen. Prefers freely-allocatable regs over the reserved
// scratch regs (gpAlloc lists scratch last, so first-fit does this naturally).
func (f *zT1Fn) allocReg(avoid regMask) Reg {
	r := f.allocRegOrNone(avoid)
	if r == regNone {
		// Register exhaustion is reported through zT1CompileFunc's ordinary error path.
		panic(regExhausted{class: "GP"})
	}
	return r
}

// allocRegOrNone is allocReg's non-panicking form: regNone when every candidate
// is blocked and nothing on the stack is spillable. Callers with a memory-operand
// fallback (condenseBinary's RHS relocation) use it to degrade to a spill slot
// instead of failing under extreme pressure.
func (f *zT1Fn) allocRegOrNone(avoid regMask) Reg {
	block := avoid.union(f.pinned).union(f.pinnedLocalMask).union(f.reserved)
	softAvoid := f.liveCacheRegMask()
	fallback := regNone
	for _, r := range gpAlloc {
		if f.regUser[r] == nilNodeID && !block.has(r) {
			if !softAvoid.has(r) {
				if r == X15 {
					f.v6StructBaseLocal = 0
					f.v6LastRefTestX15 = false
				}
				return r
			}
			if fallback == regNone {
				fallback = r
			}
		}
	}
	if fallback != regNone {
		if fallback == X15 {
			f.v6StructBaseLocal = 0
			f.v6LastRefTestX15 = false
		}
		return fallback
	}
	// Spill a victim: the deepest (bottom-most) stack value in a register — it is
	// used furthest in the future, WARP's spill heuristic approximated by depth.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stReg && !e.st.typ.isXMM() && !block.has(e.st.reg) {
			r := e.st.reg
			f.spill(e)
			if r == X15 {
				f.v6StructBaseLocal = 0
				f.v6LastRefTestX15 = false
			}
			return r
		}
	}
	// Under high pressure, a pending deferred load holds an address register: emit
	// its load and spill the result to free the register.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stMemRef && !block.has(e.st.reg) {
			r := e.st.reg
			if e.st.typ.isFloat() {
				x := f.allocFReg(0)
				f.loadFMemRef(x, e)
				f.releaseMemRef(e.st)
				f.occupyF(e, x)
				f.spillF(e)
			} else {
				f.loadMemRef(r, e)
				f.occupy(e, r)
				f.spill(e)
			}
			return r
		}
	}
	// The cached global cell pointer and store-forwarding entry are straight-line
	// caches pinned in f.pinned, not hard semantic reservations. Under peak
	// transient pressure (e.g. a 4-register bounds-checked store with 19 pinned
	// locals), evict them rather than exhausting the transient GP floor.
	if r := f.globalCellReg; r != regNone && !avoid.has(r) &&
		!f.pinnedLocalMask.has(r) && !f.reserved.has(r) && f.regUser[r] == nilNodeID {
		f.invalidateGlobalsCache()
		return r
	}
	if f.storeFwd.valid {
		if r := f.storeFwd.reg; r != regNone && !avoid.has(r) &&
			!f.pinnedLocalMask.has(r) && !f.reserved.has(r) && f.regUser[r] == nilNodeID {
			f.invalidateStoreForward()
			return r
		}
	}
	return regNone
}

// materialize ensures value elem e lives in a register and returns it. A deferred
// node is condensed; a constant/local/slot value is loaded/moved into a fresh reg.
func (f *zT1Body) materialize(e *elem) Reg {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.st.typ == mtCustom {
		panic("custom value escaped to an ordinary Wasm instruction")
	}
	if e.isDeferred() {
		return f.condense(e, regNone)
	}
	switch e.st.kind {
	case stReg:
		return e.st.reg
	case stConst:
		r := f.allocReg(0)
		f.loadConst(r, e.st)
		f.occupy(e, r)
		return r
	case stFuncRef:
		r := f.allocReg(0)
		f.ld64(r, linMemReg, -int32(offFuncRefDescPtr))
		f.trapIfZero(r, true, true, trapIndirectOOB)
		f.leaDisp(r, r, int32((e.st.index()+1)*runtime.FuncRefDescBytes), true)
		f.occupy(e, r)
		return r
	case stFPSpill:
		f.stats.addReload()
		vr := e.st.reg
		savedFPinned := f.fpinned
		f.fpinned = f.fpinned.add(vr)
		r := f.allocReg(0)
		f.fpinned = savedFPinned
		before := f.a.Len()
		f.a.FmovToGpr(r, vr, e.st.typ == mtI64)
		f.stats.addGCSpillReloadBytes(f.a.Len() - before)
		if profileEnabled {
			f.recordProfileCodeSite(before, "gp-fp-reload")
		}
		f.fregUser[vr] = nilNodeID
		f.occupy(e, r)
		return r
	case stSlot:
		f.stats.addReload()
		oldFloor := f.spillFloor
		if end := e.st.slotIndex() + e.st.typ.stackSlots(); end > f.spillFloor {
			f.spillFloor = end
		}
		r := f.allocReg(0)
		f.spillFloor = oldFloor
		before := f.a.Len()
		f.ld64(r, SP, f.spillOff(e.st.slotIndex()))
		f.stats.addGCSpillReloadBytes(f.a.Len() - before)
		if profileEnabled {
			f.recordProfileCodeSite(before, "gp-reload")
		}
		f.occupy(e, r)
		return r
	case stLocalRef:
		if e.st.typ == mtV128 {
			panic("arm64: v128 local requires NEON materialization")
		}
		r := f.allocReg(0)
		f.ld64(r, SP, f.localOff(e.st.index()))
		f.occupy(e, r)
		return r
	case stLocalReg:
		// Borrowed pinned-local register: copy its value into an owned register so
		// the caller may clobber it without corrupting the local.
		r := f.allocReg(0)
		f.a.MovReg64(r, e.st.reg)
		f.occupy(e, r)
		return r
	case stGlobReg:
		// Borrowed value-pinned global register: copy out, mirroring stLocalReg.
		r := f.allocReg(0)
		f.a.MovReg64(r, e.st.reg)
		f.occupy(e, r)
		return r
	case stMemRef:
		// Deferred load: emit the load now, reusing an OWNED address register as
		// the destination; a borrowed (pinned-local) address loads into a fresh one.
		dst := e.st.reg
		if e.st.memBorrow() >= 0 {
			dst = f.allocReg(maskOf(e.st.reg))
		}
		f.loadMemRef(dst, e)
		f.occupy(e, dst)
		return dst
	}
	panic("arm64: cannot materialize storage")
}

// materializeRead returns a register holding e's value for an IMMEDIATE,
// READ-ONLY use, plus whether the caller owns (and must release) it. A borrowed
// pinned-local register is returned in place — no copy (WARP's
// liftToRegInPlace with writable=false) — which is safe only when the use is
// emitted before anything that could write the local (no deferral, no
// local.set in between).
func (f *zT1Body) materializeRead(e *elem) (Reg, bool) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stGlobReg) {
		return e.st.reg, false
	}
	return f.materialize(e), true
}

// releaseMemRef frees a consumed deferred load's address register — unless it
// was a borrowed pinned-local register, which is never allocator-owned.
func (f *zT1Fn) releaseMemRef(st storage) {
	if st.memBorrow() < 0 {
		f.release(st.reg)
	}
}

// loadMemRef emits the actual load for a deferred memory value into dst. The
// linear-memory base linMemReg replaces amd64's RBX; LoadIdx lowers to an LDR off the
// base + effective-address register (+ folded displacement), honoring the access
// width's sign/zero extension (LDRB/LDRH/LDR zero-extend; signed uses the
// LDRSB/LDRSH/LDRSW forms).
func (f *zT1Fn) loadMemRef(dst Reg, e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(e)
		defer f.switchProfileOrigin(previous)
	}
	st := e.st
	aliasLocal := st.memAliasLocal()
	if aliasLocal >= 0 && !f.memoryAddr64(0) && !f.threadedMemory0 {
		if src, ok := f.lookupMemLoadCache(uint32(aliasLocal), st.memDisp(), uint8(st.memSize()), st.memSigned(), st.typ.is64()); ok {
			if dst != src {
				if st.typ.is64() {
					f.a.MovReg64(dst, src)
				} else {
					f.a.MovReg32(dst, src)
				}
			}
			f.stats.peep("bb-mem-load-cache")
			return
		}
	}
	if st.memUXTW() {
		f.loadLinearIdxUXTW(dst, st.reg, st.memDisp(), st.memSize(), st.memSigned(), st.typ.is64())
	} else {
		f.loadLinearIdx(dst, st.reg, st.memDisp(), st.memSize(), st.memSigned(), st.typ.is64())
	}
	if aliasLocal >= 0 {
		f.recordMemLoadCache(uint32(aliasLocal), st.memDisp(), uint8(st.memSize()), st.memSigned(), st.typ.is64(), dst)
	}
}

// materializeByType realizes e with the register class required by its machine
// type. v128 values are NEON (V-register) values even though they are not scalar
// floats.
func (f *zT1Body) materializeByType(e *elem) Reg {
	if e.st.typ.isV128() {
		return f.materializeV128(e)
	}
	if e.st.typ.isFloat() {
		return f.materializeF(e)
	}
	return f.materialize(e)
}

// materializePendingTraps forces div/rem and guard-backed loads before an
// observable effect or a return that discards the live operand prefix.
func (f *zT1Body) materializePendingTraps() {
	f.materializePendingEffects(f.guardMode)
}

func (f *zT1Body) materializePendingEffects(loads bool) {
	// The physical stack is in postfix/bytecode order. Visit individual trapping
	// nodes so pure ancestors stay deferred and nested traps cannot be reordered.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.isDeferred() && e.deferredSourceEffects()&shared.SourceMayTrap != 0 {
			f.materialize(e)
		} else if e.elemKind() == ekValue && e.st.kind == stMemRef &&
			(loads || e.st.sourceMemoryAccess().Effects&shared.SourceMayTrap != 0) {
			f.stats.addForcedLoad()
			f.materializeByType(e)
		}
	}
	if loads && f.s.pendingDeferred != 0 && f.opt(optCrowdedProducts) {
		f.finishCrowdedProducts()
	}

}

// materializePendingLoadsBeforeStore preserves deferred loads that are proven
// disjoint from an immediately following scalar store. Equal effective-address
// registers establish a common base; static displacement ranges then provide a
// complete alias proof. Different registers remain conservative because two
// wasm addresses may hold the same offset.
func (f *zT1Body) materializePendingLoadsBeforeStore(base Reg, baseLocal int, baseLocalOK bool, disp int32, size int) {
	store := shared.SourceMemoryAccess{RelativeOffset: int64(disp), Width: uint8(size), Effects: shared.SourceMemoryWrite | shared.SourceMayTrap}
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() != ekValue || e.st.kind != stMemRef {
			continue
		}
		load := e.st.sourceMemoryAccess()
		sameBase := e.st.reg == base || baseLocalOK && e.st.memAliasLocal() == baseLocal
		proof := shared.SourceReadMotionProof{SameBase: sameBase, ReadNonTrapping: load.Effects&shared.SourceMayTrap == 0,
			UnsharedMemory: !f.threadedMemory0}
		if shared.CanDelayScalarReadPastWrite(load, store, proof) {
			f.stats.peep("alias-load-kept")
			continue
		}
		f.stats.addForcedLoad()
		f.materializeByType(e)
	}
}

// loadConst emits an immediate load of st's constant into r. A W-register move
// zero-extends a 32-bit constant into the physical X register.
func (f *zT1Body) loadConst(r Reg, st storage) {
	if st.typ.is64() {
		f.a.MovImm64(r, uint64(st.cval))
	} else {
		f.a.MovImm32(r, int32(st.cval))
	}
}

func (f *zT1Body) preloadScopedLoopConsts(fr *ctrlFrame, callsPreservePins bool) {
	uses := uint8(fr.flags >> 12)
	fr.flags &^= ctrlFlags(15 << 12)
	if uses == 0 || (!fr.has(ctrlLoopCallFree) && !callsPreservePins) || f.scopedConstHints.loopIntConstCount == 0 {
		return
	}
	h := funcHintView{}
	// The loop scan rejects every fixed-scratch helper within this lease.
	h.flags = f.scopedConstHints.flags &^ hintUsesBulkMem
	for i := 0; i < int(f.scopedConstHints.loopIntConstCount); i++ {
		if uses&(1<<i) != 0 {
			j := h.loopIntConstCount
			h.loopIntConst[j] = f.scopedConstHints.loopIntConst[i]
			h.loopIntConstTypes |= (f.scopedConstHints.loopIntConstTypes >> (2 * i) & 3) << (2 * j)
			h.loopIntConstCount++
		}
	}
	base := f.iconstN
	f.reserveLoopIntConsts(&h, true, callsPreservePins)
	if f.iconstN != base {
		fr.flags |= ctrlLoopConstScope | ctrlFlags(base)<<12
		f.stats.peep("scoped-loop-int-const")
	}
}

func (f *zT1Fn) setLocalPin(x int, reg Reg, isFloat bool) {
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

func (f *zT1Body) clearLocalPin(x int) {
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

func (f *zT1Body) packLocalStates() (snapshot packedLocStates) {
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

func (f *zT1Fn) storeLocalReg(x int, reg Reg, isFloat bool) {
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

func (f *zT1Fn) loadLocalReg(x int, reg Reg, isFloat bool) {
	if f.localType[x] == mtV128 {
		f.a.LdrQ(reg, a64.SP, f.localOff(x))
	} else if isFloat {
		f.fld(reg, a64.SP, f.localOff(x), f.localType[x] == mtF64)
	} else {
		f.ld64(reg, a64.SP, f.localOff(x))
	}
}

func (f *zT1Body) markPinnedLocalsDirty() {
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
func (f *zT1Body) prepareCallFreeLoopEntry() {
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
func (f *zT1Body) spillLocalsForCall() {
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
func (f *zT1Body) deadCallLocalPosition() (uint32, bool) {
	if f.hasLoop || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || len(f.intervalLast) != f.nLocals {
		return 0, false
	}
	return uint32(f.wasmPC - f.tracePCBase), true
}

func (f *zT1Body) spillLocalsForClobbersAt(gpClobbers, fpClobbers regMask, discardDead bool, position uint32) {
	f.spillLocalsForClobbersAtWithDeadRef(gpClobbers, fpClobbers, discardDead, position, 0)
}

func (f *zT1Body) spillLocalsForClobbersAtWithDeadRef(gpClobbers, fpClobbers regMask, discardDead bool, position uint32, deadRefMask uint64) {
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

// reloadLocalsForCall restores every pinned local clobbered by a call — only
// for the non-STACK_REG model (usesCalls false); STACK_REG reloads lazily on read.
func (f *zT1Body) reloadLocalsForCall() {
	gpClobbers, fpClobbers := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		gpClobbers &^= f.calleeSavedGPMask
		fpClobbers &^= f.calleeSavedFPMask
	}
	f.reloadLocalsForClobbers(gpClobbers, fpClobbers)
}

func (f *zT1Body) reloadLocalsForClobbers(gpClobbers, fpClobbers regMask) {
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

func (f *zT1Body) appendEndSite(sites *[]uint32, site uint32) {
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
func (f *zT1Body) snapshotLocalStates() (packedLocStates, bool) {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].pinSlot == unpinnedSlot && f.locals[x].state == lsConstZero {
				return packedLocStates{}, false
			}
		}
	}
	return f.packLocalStates(), true
}

func (f *zT1Body) restoreLocalStates(snapshot packedLocStates) {
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = snapshot.get(slot)
	}
}

// memRefValue emits a deferred load and returns an OWNED register holding the
// value (the address register is reused when owned; a borrowed pinned-local
// address loads into a fresh register). The caller releases the result.
func (f *zT1Body) memRefValue(e *elem) Reg {
	return f.memRefValueAvoid(e, 0)
}

func (f *zT1Body) memRefValueAvoid(e *elem, avoid regMask) Reg {
	st := e.st
	dst := st.reg
	if st.memBorrow() >= 0 {
		dst = f.allocReg(avoid.add(st.reg))
	}
	f.loadMemRef(dst, e)
	return dst
}

// materializePendingLoads resolves deferred loads before a memory write and
// preserves any intervening div/rem traps in bytecode order.
func (f *zT1Body) materializePendingLoads() {
	f.materializePendingEffects(true)
}

func scopedConstHintsFrom(h *funcHintView) scopedLoopConstHints {
	return scopedLoopConstHints{loopIntConst: h.loopIntConst, flags: h.flags, loopIntConstTypes: h.loopIntConstTypes, loopIntConstCount: h.loopIntConstCount}
}

func (f *zT1Body) scopedLoopConstUses() (scopedLoopConstUses, bool) {
	h := &f.scopedConstHints
	if h.loopIntConstCount == 0 || !f.opt(optLoopIntConst) || f.loopInterruptible() || f.moduleEH || len(f.customInstructions) != 0 || h.flags.has(hintMutatesTable) || !wideScopedLoopConstsEnabled && f.m != nil && len(f.m.Tables) != 0 {
		return scopedLoopConstUses{}, false
	}
	return scopedLoopConstUses{hints: h, callProof: f.zT1Fn, callsPreservePins: true}, true
}

// consumeScopedLoopCall consumes one call-like immediate and proves whether the
// emitted physical call uses the same caller-pin-preserving path as callIndirect.
// All other call forms fail closed while retaining the scanner's reader sync.
func (f *zT1Fn) consumeScopedLoopCall(op byte, r *wasm.Reader) (bool, error) {
	if op != 0x11 { // call_indirect
		return false, f.classifier.SkipImmediate(r, op)
	}
	typeIdx, err := r.U32()
	if err != nil {
		return false, err
	}
	tableIdx, err := r.U32()
	if err != nil {
		return false, err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok || tableIdx != 0 || !f.opt(optRegABI) || !f.immutableInternalEntries ||
		f.m.ImportedFuncCount() != 0 || len(ft.Results) > 2 || !sigFitsRegABI(ft) ||
		!sigIsIntOnly(ft) || f.ehTryDepth != 0 || f.fpinnedLocalMask != 0 {
		return false, nil
	}
	return immutablePreparedTableTypePreservesPins(
		f.m,
		f.immutablePreparedTargets,
		f.immutablePreparedIndex,
		f.calleeHints,
		typeIdx,
	), nil
}

func (u *scopedLoopConstUses) consume(op byte, immediate *wasm.Reader) (wasm.InstrKind, error) {
	typ := uint8(1)
	kind := wasm.InstrI32Const
	var value int64
	var err error
	if op == 0x41 {
		var v int32
		v, err = immediate.I32()
		value = int64(v)
	} else {
		typ = 2
		kind = wasm.InstrI64Const
		value, err = immediate.I64()
	}
	if err != nil {
		return kind, err
	}
	if u.blocked || u.mask == uint8(1<<u.hints.loopIntConstCount)-1 {
		return kind, nil
	}
	consumer, ok := immediate.Peek()
	if !ok {
		return kind, nil
	}
	if !loopIntConstNeedsRegister(consumer, value, typ) {
		return kind, nil
	}
	var matches uint8
	for i := 0; i < int(u.hints.loopIntConstCount); i++ {
		bit := uint8(1 << i)
		if u.mask&bit == 0 && u.hints.loopIntConstTypes>>(2*i)&3 == typ && u.hints.loopIntConst[i] == value {
			matches |= bit
		}
	}
	if matches == 0 {
		return kind, nil
	}
	// The native operator disappears before instruction selection for x*2^n.
	// An existing function hint may include it; a new scoped lease must not
	// reserve a register for a consumer that has already become a shift.
	if consumer == 0x6c || consumer == 0x7e {
		v := uint64(value)
		if typ == 1 {
			v = uint64(uint32(value))
		}
		if v != 0 && v&(v-1) == 0 {
			return kind, nil
		}
	}
	u.mask |= matches
	return kind, nil
}

func (f *zT1Body) releaseScopedLoopConsts(base uint8) {
	for i := base; i < f.iconstN; i++ {
		c := f.iconsts[i]
		f.reserved = f.reserved.remove(c.reg)
		if regallocCheckEnabled {
			f.checkReleaseImmutableGP(c.reg)
		}
		f.iconsts[i] = intConstReg{}
	}
	f.iconstN = base
}

// Table helpers are a boundary even when the selected loop otherwise makes no
// calls. A module's unused tables do not require rejecting a pure numeric loop.
func scopedConstTableBarrier(kind wasm.InstrKind) bool {
	switch kind {
	case wasm.InstrTableGet, wasm.InstrTableSet, wasm.InstrTableSize, wasm.InstrTableGrow, wasm.InstrTableInit, wasm.InstrTableCopy, wasm.InstrTableFill, wasm.InstrElemDrop:
		return true
	default:
		return false
	}
}

// Admit detailed scanning only when a short copied-reader prefix contains a
// selected costly constant. Independent bounded accounting prevents earlier
// map/reduction probes from starving a late loop, without repeated full scans.
func (f *zT1Body) hasWideScopedConstPrefix(source *wasm.Reader) bool {
	if !f.usesCalls || f.scopedConstWork >= scopedLoopConstWorkLimit {
		return false
	}
	uses, ok := f.scopedLoopConstUses()
	if !ok {
		return false
	}
	r := *source
	start := r.Offset()
	var imm wasm.InstructionImmediate
	for ops := 0; ops < 16 && r.Offset()-start < 128 && f.scopedConstWork < scopedLoopConstWorkLimit; ops++ {
		f.scopedConstWork++
		op, e := r.Byte()
		if e != nil {
			return false
		}
		if op >= 0x45 && op <= 0xc4 {
			continue
		}
		if op >= 0x20 && op <= 0x22 {
			index, e := r.U32()
			if e != nil || index >= uint32(f.nLocals) {
				return false
			}
			continue
		}
		if op == 0xfb || op == 0xfe {
			return false
		}
		if op == 0x41 || op == 0x42 {
			if _, e = uses.consume(op, &r); e != nil {
				return false
			}
			if uses.mask != 0 {
				return true
			}
			continue
		}
		if e = f.classifier.ClassifyInto(&r, op, &imm); e != nil {
			return false
		}
		if loopInstructionMayCall(imm.Kind) || usesBulkScratch(imm.Kind) || scopedConstTableBarrier(imm.Kind) || op == 0x0b {
			return false
		}
	}
	return false
}

// WARP's STACK_REG lazy local-spill model (Common.cpp saveLocalsAndParamsFor
// FuncCall / recoverLocalToReg / recoverAllLocalsToRegBranch), for CALL-MAKING
// functions. Each pinned local has a dedicated register AND a frame slot; the
// live value is tracked in one of four states:
//
//	lsConstZero — declared local's initial zero; neither register nor slot is live
//	lsReg       — value only in the register (register is dirty vs the slot)
//	lsStackReg  — value in BOTH register and slot (register is clean/mirrors memory)
//	lsMem       — value only in the slot (register was clobbered by a call)
//
// The point is to avoid spilling/reloading every pinned local around every call:
//   - at a call we store only DIRTY locals (a clean one is already in its slot),
//     then mark all as clobbered (lsMem) — and DON'T eagerly reload;
//   - a subsequent local.get reloads lazily (recoverLocal);
//   - branches reconcile to the recorded register/slot guarantees at each join.
//
// Call-free functions never enter this path: their pinned locals live in
// registers for the whole function (no calls to clobber them), so locals[].state is
// unused and no reconcile stores are emitted (keeps tight compute loops fast).

type locState uint8

const (
	lsReg       locState = iota // dirty: value only in the register; keep zero-value for old eager path
	lsStackReg                  // clean: value in both register and slot
	lsMem                       // spilled: value only in the slot
	lsConstZero                 // declared local's initial zero, not materialized yet
)

// packedLocStateCapacity bounds the number of simultaneously pinned locals
// (GP + FP/V) tracked in packedLocStates via compact pinSlot indices.
const packedLocStateCapacity = 64

const unpinnedSlot = uint8(0xff)

// packedLocStates stores up to packedLocStateCapacity pinned-local states in
// two bits each, indexed by localDef.pinSlot (not raw Wasm local index).
// Presence is separate because a valid snapshot can contain only lsReg,
// encoded as zero. Raw entry and exception snapshots retain all four states.
type packedLocStates struct {
	states  [packedLocStateCapacity / 32]uint64
	present bool
}

var registerOnlyMergeEnabled = true

var implicitEntryRegisterMergeEnabled = true

var registerMergeLoopLimitEnabled = true

type localDef struct {
	facts   valueFacts
	reg     Reg
	isFloat bool
	state   locState
	pinSlot uint8
}

func zeroStorage(typ machineType) storage {
	return storage{kind: stConst, typ: typ, cval: 0}
}

func (f *zT1Fn) markDeclaredLocalZero(x int) {
	f.locals[x].state = lsConstZero
}

func (f *zT1Body) materializeZeroLocal(x int, needSlot bool) {
	reg, isFloat, ok := f.pinReg(x)
	if ok {
		if isFloat {
			// arm64: +0.0 by moving the zero register into the FP register
			// (FMOV Sd/Dd, WZR/XZR) — the twin of x86 xorpd reg,reg.
			f.a.FmovFromGpr(reg, a64.ZR, f.localType[x] == mtF64)
		} else {
			f.a.MovImm64(reg, 0) // zero the register (no flag side effect on arm64)
		}
		if needSlot {
			f.storeLocalReg(x, reg, isFloat)
			f.locals[x].state = lsStackReg
		} else {
			f.locals[x].state = lsReg
		}
		return
	}
	if needSlot {
		off := f.localOff(x)
		f.st64(a64.SP, off, a64.ZR)
		if f.localType[x] == mtV128 {
			f.st64(a64.SP, off+8, a64.ZR)
		}
		f.locals[x].state = lsMem
	}
}

func (f *zT1Body) materializeGCFrameLocalsAt(site int, call bool) {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	if !f.gcFrameRoots.VisitLiveLocals(site, call, func(root int) {
		index := f.gcFrameRoots.Locals[root].Index
		x := int(index)
		if x < 0 || x >= f.nLocals {
			f.gcFrameRoots.Exact = false
			return
		}
		if f.locals[x].state == lsConstZero {
			f.materializeZeroLocal(x, true)
		}
	}) {
		f.gcFrameRoots.Exact = false
	}
}

// spillLocalsForClobbers applies the call-spill state transition only to locals
// assigned to registers in the matching GP or FP clobber mask. Fixed-register
// sequences that do not make a native call use this to preserve their actual
// scratch bank without evicting unrelated local pins.
func (f *zT1Body) spillLocalsForClobbers(gpClobbers, fpClobbers regMask) {
	f.spillLocalsForClobbersAt(gpClobbers, fpClobbers, false, 0)
}

// convergeEdgeTo converges pinned-local state for a control edge into the
// per-frame target *target, recording the first edge's guarantees. Targets are
// per-local, with register-only targets admitted outside exception modules:
//   - lsReg: register valid; the frame slot need not be current;
//   - lsStackReg: register AND slot valid at the merge;
//   - lsMem: only the slot is guaranteed — a call-clobbered local stays
//     unloaded across the merge until a read actually needs it (the lazy-merge
//     win: post-call branch-dense code stops reloading every pinned local at
//     every boundary).
//
// An edge may arrive STRONGER than the target (lsStackReg where lsMem is
// recorded) — always safe: the merge assumes only the target. The merge point
// itself must then install the recorded target as the tracked state
// (setLocalsState).

const frameEndConditional uint32 = 1 << 31

func (f *zT1Body) convergeEdgeTo(target *packedLocStates) {
	f.convergeEdgeToWithDead(target, 0, 0, registerOnlyMergeEnabled && !f.moduleEH, nil)
}

const maxMergeNextUseOps = shared.MergeNextUseFuel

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
func (f *zT1Body) spillIfUsed(r Reg) {
	if u := f.s.node(f.regUser[r]); u != nil {
		f.spill(u)
	}
}

// spill evicts the register-resident value elem e to a fresh frame slot.
func (f *zT1Fn) spill(e *elem) {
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
func (f *zT1Fn) allocSpillSlot() int { return f.allocSpillSlots(1) }

func (f *zT1Fn) allocSpillSlots(n int) int {
	slot := f.curSpillSlot()
	if slot+n > f.maxSpill {
		f.maxSpill = slot + n
	}
	return slot
}

// curSpillSlot counts how many stack values currently occupy spill slots, giving
// the next free slot index. (Simple bump within the current operand-stack extent;
// slots are reclaimed as values are consumed.)
func (f *zT1Fn) curSpillSlot() int {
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

// Immutable leases exist inside proven call-free loops or across the narrower
// immutable-table call path whose targets reserve every call-safe lease register.
// The process default is opt-in; the per-compilation policy owns each selected state.
var wideScopedLoopConstsEnabled = true

var scopedLoopConstsEnabled = true

// Keep only the lease metadata in compiler scratch state. A pointer
// to the full function hint view can make scan-local views escape even when the
// optimization is disabled in a particular compilation.
type scopedLoopConstHints struct {
	loopIntConst      [4]int64
	flags             funcHintFlags
	loopIntConstTypes uint8
	loopIntConstCount uint8
}

type scopedLoopConstUses struct {
	hints             *scopedLoopConstHints
	mask              uint8
	blocked           bool
	work              *uint16
	callProof         *zT1Fn
	callsPreservePins bool
}

func (u *scopedLoopConstUses) note(op byte, source *wasm.Reader) {
	immediate := *source
	_, _ = u.consume(op, &immediate)
}

const scopedLoopConstWorkLimit = 4096
