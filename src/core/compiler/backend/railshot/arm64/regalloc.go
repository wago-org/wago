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
	"github.com/wago-org/wago/src/core/runtime"
	"os"
)

var expensiveLoopLeaseEnabled = os.Getenv("WAGO_ARM64_NO_EXPENSIVE_LOOP_LEASE") != "1"

type intConstReg struct {
	typ     machineType
	bits    int64
	reg     Reg
	address bool
}

func (f *fn) cachedIntConst(st storage) (Reg, bool) {
	for i := 0; i < int(f.iconstN); i++ {
		c := f.iconsts[i]
		if !c.address && c.typ == st.typ && c.bits == st.cval {
			return c.reg, true
		}
	}
	return regNone, false
}

func (f *fn) preloadLoopIntConsts(h *funcHintView) {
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

func (f *fn) reserveLoopIntConsts(h *funcHintView, scoped, callSafe bool) {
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
	if f.intervalControl {
		f.intervalRegLimit = f.currentIntervalRegLimit()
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
// the register occupancy the backend tracks (aarch64_cc.hpp).

const regNone Reg = 0xFF

// occupy records that value elem e now lives in register r. When e was a deferred
// node, its storage inherits the node's result type so downstream consumers
// (select width, result marshaling) see the correct machine type.
func (f *fn) occupy(e *elem, r Reg) {
	if regallocCheckEnabled {
		f.checkOccupy(e, r, false)
	}

	f.regUser[r] = f.s.id(e)
	if e.isDeferred() {
		f.s.removePendingDeferred()
	}
	e.st.kind, e.st.reg = stReg, r
	e.setElemKind(ekValue)
}

// pushReg pushes a register-resident value of the given type onto the operand
// stack and records the register's new owner.
func (f *fn) pushReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.regUser[r] = f.s.head.prev
	return e
}

// release marks register r free (its value has been consumed or moved out).
func (f *fn) release(r Reg) {
	if r != regNone {
		f.regUser[r] = nilNodeID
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
		if f.regUser[r] == nilNodeID && !block.has(r) {
			return r
		}
	}
	// Regional pins are a cache, not a hard reservation. Under pressure, evict a
	// non-borrowed cached local before spilling a live operand-stack value.
	if r := f.evictIntervalLocal(avoid); r != regNone {
		return r
	}
	// Spill a victim: the deepest (bottom-most) stack value in a register — it is
	// used furthest in the future, WARP's spill heuristic approximated by depth.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stReg && !e.st.typ.isXMM() && !block.has(e.st.reg) {
			r := e.st.reg
			f.spill(e)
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
	return regNone
}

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
		f.ld64(r, linMemReg, -int32(offFuncRefDescPtr))
		f.trapIfZero(r, true, true, trapIndirectOOB)
		f.leaDisp(r, r, int32((e.st.index()+1)*runtime.FuncRefDescBytes), true)
		f.occupy(e, r)
		return r
	case stSlot:
		f.stats.addReload()
		r := f.allocReg(0)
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
func (f *fn) materializeRead(e *elem) (Reg, bool) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stGlobReg) {
		return e.st.reg, false
	}
	return f.materialize(e), true
}

// memRefValue emits a deferred load and returns an OWNED register holding the
// value (the address register is reused when owned; a borrowed pinned-local
// address loads into a fresh register). The caller releases the result.
func (f *fn) memRefValue(e *elem) Reg {
	st := e.st
	dst := st.reg
	if st.memBorrow() >= 0 {
		dst = f.allocReg(maskOf(st.reg))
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

// loadMemRef emits the actual load for a deferred memory value into dst. The
// linear-memory base linMemReg replaces amd64's RBX; LoadIdx lowers to an LDR off the
// base + effective-address register (+ folded displacement), honoring the access
// width's sign/zero extension (LDRB/LDRH/LDR zero-extend; signed uses the
// LDRSB/LDRSH/LDRSW forms).
func (f *fn) loadMemRef(dst Reg, e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(e)
		defer f.switchProfileOrigin(previous)
	}
	st := e.st
	if st.memUXTW() {
		f.loadLinearIdxUXTW(dst, st.reg, st.memDisp(), st.memSize(), st.memSigned(), st.typ.is64())
	} else {
		f.loadLinearIdx(dst, st.reg, st.memDisp(), st.memSize(), st.memSigned(), st.typ.is64())
	}
}

// materializeByType realizes e with the register class required by its machine
// type. v128 values are NEON (V-register) values even though they are not scalar
// floats.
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

func (f *fn) materializePendingEffects(loads bool) {
	// The physical stack is in postfix/bytecode order. Visit individual trapping
	// nodes so pure ancestors stay deferred and nested traps cannot be reordered.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.isDeferred() && isDivRem(e.deferredOp()) {
			f.materialize(e)
		} else if loads && e.elemKind() == ekValue && e.st.kind == stMemRef {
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
func (f *fn) materializePendingLoadsBeforeStore(base Reg, baseLocal int, baseLocalOK bool, disp int32, size int) {
	store := shared.SourceMemoryAccess{RelativeOffset: int64(disp), Width: uint8(size), Effects: shared.SourceMemoryWrite}
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() != ekValue || e.st.kind != stMemRef {
			continue
		}
		load := shared.SourceMemoryAccess{RelativeOffset: int64(e.st.memDisp()), Width: uint8(e.st.memSize()), Effects: shared.SourceMemoryRead}
		sameBase := e.st.reg == base || baseLocalOK && e.st.memAliasLocal() == baseLocal
		if shared.DisjointSourceMemoryAccesses(load, store, sameBase) {
			f.stats.peep("alias-load-kept")
			continue
		}
		f.stats.addForcedLoad()
		f.materializeByType(e)
	}
}

// loadConst emits an immediate load of st's constant into r. A W-register move
// zero-extends a 32-bit constant into the physical X register.
func (f *fn) loadConst(r Reg, st storage) {
	if st.typ.is64() {
		f.a.MovImm64(r, uint64(st.cval))
	} else {
		f.a.MovImm32(r, int32(st.cval))
	}
}
