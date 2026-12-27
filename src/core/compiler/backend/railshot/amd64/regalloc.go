// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "github.com/wago-org/wago/src/core/runtime"

type intConstReg struct {
	bits int64
	reg  Reg
}

func (f *fn) cachedIntConst(st storage) (Reg, bool) {
	if st.typ != mtI64 {
		return regNone, false
	}
	for i := 0; i < int(f.iconstN); i++ {
		if f.iconsts[i].bits == st.cval {
			return f.iconsts[i].reg, true
		}
	}
	return regNone, false
}

func (f *fn) preloadLoopIntConsts(h *funcHintView) {
	if !f.opt(optWideLoopIntConst) || f.makesCalls || h.loopIntConsts == nil {
		return
	}
	for i := 0; i < int(h.loopIntConsts.count) && i < len(f.iconsts); i++ {
		reg := regNone
		for _, candidate := range [...]Reg{R12, R13, R14, R15, R9, R10, R11, RDI, RSI} {
			// Bulk lowerings use fixed pointer registers. Keep the table/call R9
			// exclusion conservative, including inlined bodies whose scratch
			// flags are not propagated. Caches cannot share fixed scratch.
			if (candidate == RDI || candidate == RSI) && h.flags.has(hintUsesBulkMem|hintMutatesTable|hintHasCall) ||
				candidate == R9 && h.flags.has(hintMutatesTable|hintHasCall) {
				continue
			}
			// Loop interrupt polls use RSI as fixed scratch after the operand stack
			// is flushed. It cannot simultaneously hold function-persistent state.
			if f.interruptible && candidate == RSI {
				continue
			}
			if !f.reserved.has(candidate) && !f.pinnedLocalMask.has(candidate) && f.regUser[candidate] == nil {
				reg = candidate
				break
			}
		}
		if reg == regNone {
			break
		}
		bits := h.loopIntConsts.bits[i]
		f.loadConst(reg, storage{kind: stConst, typ: mtI64, cval: bits})
		f.iconsts[f.iconstN] = intConstReg{bits: bits, reg: reg}
		if regallocCheckEnabled {
			f.checkImmutable(reg, false, 8)
		}
		f.iconstN++
		f.reserved = f.reserved.add(reg)
		f.stats.peep("wide-loop-int-const")
	}
}

func (f *fn) intConstReadReg(st storage, avoid regMask) (Reg, bool) {
	if reg, ok := f.cachedIntConst(st); ok {
		return reg, false
	}
	reg := f.allocReg(avoid)
	f.loadConst(reg, st)
	return reg, true
}

// On-the-fly register allocator — the core of WARP's speed. Values (locals,
// temporaries, deferred results) live in registers over the whole general-purpose
// file and are spilled to frame slots only when the allocator runs out. Ported
// from WARP's reqScratchReg / spillFromStack / liftToRegInPlace (Common.cpp) and
// the register occupancy the backend tracks (x86_64_backend.cpp).

const regNone Reg = 0xFF

// occupy records that value elem e now lives in register r. When e was a deferred
// node, its storage inherits the node's result type so downstream consumers
// (select width, result marshaling) see the correct machine type.
func (f *fn) occupy(e *elem, r Reg) {
	f.s.forgetSpill(e)
	if regallocCheckEnabled {
		f.checkOccupy(e, r, false)
	}

	f.s.canonicalSlots = false
	local, hasLocal := gcLocalProvenance(e)
	f.regUser[r] = e
	if e.isDeferred() && e.valueType() != mtNone {
		e.st.typ = e.valueType()
	}
	e.setElemKind(ekValue)
	e.st.kind, e.st.reg, e.st.cval = stReg, r, 0
	e.st.meta &^= uint8(storageCapturedBounds)
	e.st.aux = 0
	if e.st.hasGCRoot() && e.st.hasLogicalRoot() {
		f.s.hasGCRoots = true
	}
	if hasLocal {
		markGCLocalProvenance(e, local)
	}
}

// pushReg pushes a register-resident value of the given type onto the operand
// stack and records the register's new owner.
func (f *fn) pushReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.regUser[r] = e
	return e
}

// release marks register r free (its value has been consumed or moved out).
func (f *fn) release(r Reg) {
	if r != regNone {
		f.regUser[r] = nil
	}
}

// allocReg returns a free allocatable GPR, spilling the deepest spillable value
// on the stack when none is free. Registers in `avoid` (live operands) and
// f.pinned are never chosen. Prefers freely-allocatable regs over the reserved
// scratch regs (gpAlloc lists scratch last, so first-fit does this naturally).
func (f *fn) allocReg(avoid regMask) Reg {
	r := f.allocRegOrNone(avoid)
	if r == regNone {
		// Register exhaustion is reported through compileFunc's ordinary error path.
		panic(regExhausted{class: "GP"})
	}
	return r
}

// allocRegOrNone is allocReg's non-panicking form: regNone when every candidate
// is blocked and nothing on the stack is spillable. Callers with a memory-operand
// fallback (condenseBinary's RHS relocation) use it to degrade to a spill slot
// instead of failing under extreme pressure.
func (f *fn) allocRegOrNone(avoid regMask) Reg {
	block := avoid.union(f.pinned).union(f.pinnedLocalMask).union(f.reserved)
	for _, r := range gpAlloc {
		if f.regUser[r] == nil && !block.has(r) {
			return r
		}
	}
	// Regional local pins are a cache, not a hard reservation. Under pressure,
	// spill a non-borrowed cached local before spilling a live Valent operand.
	if r := f.evictIntervalLocal(avoid); r != regNone {
		return r
	}
	// Spill a victim: the deepest (bottom-most) stack value in a register — it is
	// used furthest in the future, WARP's spill heuristic approximated by depth.
	// Exclude f.pinnedLocalMask here: a stack value sitting in a relinquished
	// pinned-local register has f.regUser[r] == e and is spillable.
	spillBlock := avoid.union(f.pinned).union(f.reserved)
	for e := f.s.firstUnspilled(); e != f.s.head; e = f.s.next(e) {
		if e.isValue() && e.st.kind == stReg && !e.st.typ.isXMM() && !spillBlock.has(e.st.reg) && f.regUser[e.st.reg] == e {
			r := e.st.reg
			f.spill(e)
			return r
		}
	}
	// Under high pressure, a pending deferred load holds an address register: emit
	// its load and spill the result to free the register.
	for e := f.s.firstUnspilled(); e != f.s.head; e = f.s.next(e) {
		if e.isValue() && e.st.kind == stMemRef && e.st.memBorrow() < 0 && !spillBlock.has(e.st.reg) {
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
	// The cached global cell pointer is a pure straight-line cache pinned in
	// f.pinned. Evict it under pressure before homing a pinned local.
	if r := f.globalCellReg; r != regNone && !avoid.has(r) &&
		!f.pinnedLocalMask.has(r) && !f.reserved.has(r) && f.regUser[r] == nil {
		f.invalidateGlobalsCache()
		return r
	}
	// A pinned local is a cache, not a semantic reservation. At the exact
	// exhaustion point, home one non-borrowed GP local and lend its register to the
	// current lowering step. recoverLocal evicts any borrower before restoring the
	// local. This bounded relinquishment avoids recompiling the whole function.
	if r := f.relinquishPinnedLocal(avoid); r != regNone {
		return r
	}
	return regNone
}

func (f *fn) relinquishPinnedLocal(avoid regMask) Reg {
	block := avoid.union(f.pinned).union(f.reserved)
	for i := len(f.pinnedLocals) - 1; i >= 0; i-- {
		x := f.pinnedLocals[i]
		d := f.locals[x]
		if d.isFloat || d.state == lsConstZero || block.has(d.reg) || f.regUser[d.reg] != nil {
			continue
		}
		borrowed := false
		for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
			if f.s.subtreeRefsLocal(e, x) || f.s.subtreeBorrowsLocalAddress(e, x) {
				borrowed = true
				break
			}
		}
		if borrowed {
			continue
		}
		if d.state == lsReg {
			f.storeFrameInt(f.localAddr(x), d.reg, d.typ)
		}
		f.locals[x].state = lsMem
		f.pinRelinquished = true
		if diagnosticsEnabled && f.stats != nil {
			f.stats.PinRelinquishments++
		}
		f.stats.peep("pin-relinquish")
		return d.reg
	}
	return regNone
}

func (s *stack) subtreeBorrowsLocalAddress(e *elem, x int) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return e.st.kind == stMemRef && e.st.memBorrow() == x
	}
	return e.isDeferred() && (s.subtreeBorrowsLocalAddress(s.child0(e), x) || s.subtreeBorrowsLocalAddress(s.child1(e), x))
}

// spillIfUsed evicts register r's occupant to a frame slot if one is resident,
// freeing r for a fixed-role use (shift count in RCX, div operands in RAX/RDX).
func (f *fn) spillIfUsed(r Reg) {
	if u := f.regUser[r]; u != nil {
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
		// load's owned address register is reclaimed for a fixed role (e.g. RAX/RDX
		// for div/mul, RCX for a shift count).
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
	f.a.Store64(RSP, f.spillOff(slot), r)
	if profileEnabled {
		f.recordProfileCodeSite(spillStart, "gp-spill")
	}
	f.regUser[r] = nil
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
	s := f.s
	if !s.spillExtentValid {
		used := 0
		for e := s.next(s.head); e != s.head; e = s.next(e) {
			if e.isValue() && e.st.kind == stSlot {
				end := e.st.slotIndex() + e.st.typ.stackSlots()
				if end > used {
					used = end
				}
			}
		}
		if uint64(used) > uint64(^uint32(0)) {
			return max(used, f.spillFloor)
		}
		s.spillExtent, s.spillExtentValid = uint32(used), true
	}
	return max(int(s.spillExtent), f.spillFloor)
}

// materialize ensures value elem e lives in a register and returns it. A deferred
// node is condensed; a constant/local/slot value is loaded/moved into a fresh reg.
func (f *fn) materialize(e *elem) Reg {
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
		f.a.Load64(r, RBX, -int32(offFuncRefDescPtr))
		f.a.TestSelf(r, true)
		f.trapIf(condE, trapIndirectOOB)
		f.a.LeaDisp(r, r, int32((e.st.aux+1)*runtime.FuncRefDescBytes))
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
		if f.opt(optCanonicalI32) && e.st.typ == mtI32 {
			f.a.Load32(r, RSP, f.spillOff(e.st.slotIndex()))
		} else {
			f.a.Load64(r, RSP, f.spillOff(e.st.slotIndex()))
		}
		f.stats.addGCSpillReloadBytes(f.a.Len() - before)
		if profileEnabled {
			f.recordProfileCodeSite(before, "gp-reload")
		}
		f.occupy(e, r)
		return r
	case stLocalRef:
		if e.st.typ == mtV128 {
			panic("amd64: v128 local requires XMM materialization")
		}
		r := f.allocReg(0)
		f.loadFrameInt(r, f.localAddr(e.st.index()), e.st.typ)
		f.occupy(e, r)
		return r
	case stLocalReg:
		// Borrowed pinned-local register: copy its value into an owned register so
		// the caller may clobber it without corrupting the local. If the pin was
		// relinquished under pressure, reload from its home frame slot.
		idx := e.st.index()
		r := f.allocReg(0)
		if f.locals[idx].state == lsMem {
			f.loadFrameInt(r, f.localAddr(idx), e.st.typ)
		} else {
			f.moveInt(r, e.st.reg, e.st.typ)
		}
		f.occupy(e, r)
		return r
	case stGlobReg:
		// Borrowed value-pinned global register: copy out, mirroring stLocalReg.
		r := f.allocReg(0)
		f.moveInt(r, e.st.reg, e.st.typ)
		f.occupy(e, r)
		return r
	case stMemRef:
		// Deferred load: emit the mov now, reusing an OWNED address register as
		// the destination; a borrowed (pinned-local) address loads into a fresh one.
		dst := e.st.reg
		if e.st.memBorrow() >= 0 {
			dst = f.allocReg(maskOf(e.st.reg))
		}
		f.loadMemRef(dst, e)
		f.occupy(e, dst)
		return dst
	}
	panic("amd64: cannot materialize storage")
}

// materializeRead returns a register holding e's value for an IMMEDIATE,
// READ-ONLY use, plus whether the caller owns (and must release) it. A borrowed
// pinned-local register is returned in place — no copy (WARP's
// liftToRegInPlace with writable=false) — which is safe only when the use is
// emitted before anything that could write the local (no deferral, no
// local.set in between).
func (f *fn) materializeRead(e *elem) (Reg, bool) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.isValue() && ((e.st.kind == stLocalReg && f.locals[e.st.index()].state != lsMem) || e.st.kind == stGlobReg) {
		return e.st.reg, false
	}
	return f.materialize(e), true
}

// memRefBorrowInMem reports whether a deferred load borrows a pinned local
// whose register has been relinquished to memory.
func (f *fn) memRefBorrowInMem(st storage) bool {
	borrow := st.memBorrow()
	return borrow >= 0 && f.locals[borrow].state == lsMem
}

// memRefValue emits a deferred load and returns an OWNED register holding the
// value (the address register is reused when owned; a borrowed pinned-local
// address loads into a fresh register avoiding avoid). The caller releases the
// result.
func (f *fn) memRefValue(e *elem, avoid regMask) Reg {
	st := e.st
	dst := st.reg
	if st.memBorrow() >= 0 {
		dst = f.allocReg(avoid.add(st.reg))
	}
	f.loadMemRef(dst, e)
	return dst
}

// releaseMemRef frees a consumed deferred load's address register — unless it
// was a borrowed pinned-local register, which is never allocator-owned.
func (f *fn) releaseMemRef(st storage) {
	if st.memBorrow() < 0 {
		f.release(st.reg)
	}
}

// loadMemRef emits the actual load for a deferred memory value into dst.
func (f *fn) loadMemRef(dst Reg, e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(e)
		defer f.switchProfileOrigin(previous)
	}
	st := e.st
	addr := st.reg
	if borrow := st.memBorrow(); borrow >= 0 && f.locals[borrow].state == lsMem {
		addr = dst
		f.loadFrameInt(addr, f.localAddr(borrow), f.localType[borrow])
	}
	f.a.LoadIdx(dst, RBX, addr, st.memDisp(), st.memSize(), st.memSigned(), st.typ.is64())
}

// materializeByType realizes e with the register class required by its machine
// type. v128 values are XMM values even though they are not scalar floats.
func (f *fn) materializeByType(e *elem) Reg {
	if e.st.typ.isV128() {
		return f.materializeV128(e)
	}
	if e.st.typ.isFloat() {
		return f.materializeF(e)
	}
	return f.materialize(e)
}

// materializePendingLoads resolves deferred loads before a memory write and
// preserves any intervening div/rem traps in bytecode order.
func (f *fn) materializePendingLoads() {
	f.materializePendingEffects(true)
}

// materializePendingTraps forces div/rem and guard-backed loads before an
// observable effect or a return that discards the live operand prefix.
func (f *fn) materializePendingTraps() {
	f.materializePendingEffects(f.guardMode)
}

func (f *fn) materializePendingLoadsBelow(limit *elem) {
	f.materializePendingEffectsBelow(true, limit)
}

func (f *fn) materializePendingEffects(loads bool) {
	f.materializePendingEffectsBelow(loads, f.s.head)
}

func (f *fn) materializePendingEffectsBelow(loads bool, limit *elem) {
	mask := pendingTrap
	if loads {
		mask |= pendingLoad
	}
	if f.s.pendingEffects&mask == 0 {
		return
	}
	// The physical stack is in postfix/bytecode order. Visit individual trapping
	// nodes so pure ancestors stay deferred and nested traps cannot be reordered.
	start := f.s.next(f.s.head)
	// Only full barriers can skip a proved prefix. A partial limit may lie
	// before the cursor, and a load barrier is stronger than a trap-only one.
	if limit == f.s.head && f.s.pendingPrefix != nil && (!loads || f.s.pendingPrefixLoads) {
		start = f.s.next(f.s.pendingPrefix)
	}
	allLoadsClear := loads || start == f.s.next(f.s.head) || f.s.pendingPrefixLoads
	for e := start; e != limit; e = f.s.next(e) {
		if e.isDeferred() && isDivRem(e.deferredOp()) {
			f.materialize(e)
		} else if e.elemKind() == ekValue && e.st.kind == stMemRef {
			if loads {
				f.stats.addForcedLoad()
				f.materializeByType(e)
			} else {
				allLoadsClear = false
			}
		}
	}
	// A partial barrier can leave relevant effects above its limit.
	if limit == f.s.head {
		f.s.pendingEffects &^= mask
		f.s.pendingPrefix, f.s.pendingPrefixLoads = f.s.prev(f.s.head), allLoadsClear
	}

}

// loadConst emits an immediate load of st's constant into r.
func (f *fn) loadConst(r Reg, st storage) {
	if st.typ.is64() {
		f.a.MovImm64(r, uint64(st.cval))
	} else {
		f.a.MovImm32(r, int32(st.cval))
	}
}
