// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/runtime"
)

// stageFlushSpills protects live sources before a prefix flush's canonical stores.
// The caller reserves the destination range with spillFloor. Deferred children
// and operands above the prefix must survive too, so inspect the physical stack.
func (f *zT1Body) stageFlushSpills(belowSlots int, belowRoots []*elem) {
	if belowSlots == 0 {
		return
	}
	f.s.spillExtentValid = false
	nextSlot := f.spillFloor
	direct := true
	scratch := regNone
	for pass := 0; pass < 2; pass++ {
		rootIndex, canonicalSlot := 0, 0
		overlaps := false
		for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
			canonical := false
			destination := -1
			if rootIndex < len(belowRoots) && e == belowRoots[rootIndex] {
				destination = canonicalSlot
				canonical = e.isValue() && e.st.kind == stSlot && e.st.slotIndex() == canonicalSlot
				canonicalSlot += rootMachineType(e).stackSlots()
				rootIndex++
			}
			if !e.isValue() || e.st.kind != stSlot {
				continue
			}
			from, width := e.st.slotIndex(), e.st.typ.stackSlots()
			if pass == 0 && from+width > nextSlot {
				nextSlot = from + width
			}
			// A root already at its destination is not written by flushBelow.
			if from >= belowSlots || canonical {
				continue
			}
			overlaps = true
			if pass == 0 {
				direct = direct && destination >= from
				continue
			}
			for i := 0; i < width; i++ {
				f.a.Load64(scratch, RSP, f.spillOff(from+i))
				f.a.Store64(RSP, f.spillOff(nextSlot+i), scratch)
			}
			e.st.aux = uint32(nextSlot)
			nextSlot += width
		}
		if !overlaps {
			return
		}
		if pass == 0 {
			// Use an allocator-owned scratch. A fixed RAX save/restore temporarily
			// overwrites pending load addresses and pinned arguments. Allocation
			// materializes or spills an owner before that register can be reused.
			scratch = f.allocReg(0)
			nextSlot = max(nextSlot, f.curSpillSlot())
			if direct {
				f.canonicalizeFlushSpills(belowSlots, belowRoots, scratch)
				break
			}
		}
	}
	// Staging moved live homes after curSpillSlot cached their old extent.
	f.s.spillExtentValid = false
	f.release(scratch)
	if nextSlot > f.maxSpill {
		f.maxSpill = nextSlot
	}
}

// When every overlapping source is a complete prefix root at or below its own
// destination, copy backwards directly to canonical homes. Each write then lies
// above all earlier sources; no temporary spill range or second copy is needed.
func (f *zT1Body) canonicalizeFlushSpills(slot int, roots []*elem, scratch Reg) {
	f.s.spillExtentValid = false
	limit := slot
	for i := len(roots) - 1; i >= 0; i-- {
		root := roots[i]
		width := rootMachineType(root).stackSlots()
		slot -= width
		if !root.isValue() || root.st.kind != stSlot {
			continue
		}
		from := root.st.slotIndex()
		if from >= limit || from == slot {
			continue
		}
		// Copy both halves backwards when a vector overlaps its new home.
		for j := width - 1; j >= 0; j-- {
			f.a.Load64(scratch, RSP, f.spillOff(from+j))
			f.a.Store64(RSP, f.spillOff(slot+j), scratch)
		}
		root.st.aux = uint32(slot)
	}
}

// WARP's STACK_REG lazy local-spill model (Common.cpp saveLocalsAndParamsFor
// FuncCall / recoverLocalToReg / recoverAllLocalsToRegBranch), for call-making
// functions and functions with regional local caches. Each pinned local has a
// dedicated register AND a frame slot; its value is tracked in one of four states:
//
//	lsConstZero — declared local's initial zero; neither register nor slot is live
//	lsReg       — value only in the register (register is dirty vs the slot)
//	lsStackReg — value in BOTH register and slot (register is clean/mirrors memory)
//	lsMem       — value only in the slot (register was clobbered by a call)
//
// The point is to avoid spilling/reloading every pinned local around every call:
//   - at a call we store only DIRTY locals (a clean one is already in its slot),
//     then mark all as clobbered (lsMem) — and DON'T eagerly reload;
//   - a subsequent local.get reloads lazily (recoverLocal);
//   - branches converge everything to lsStackReg so all edges agree.
//
// Regional caches use the recorded edge contracts even without calls. Other
// call-free functions restore relinquished pins to a register-only invariant.

type locState uint8

const (
	lsReg       locState = iota // dirty: value only in the register; keep zero-value for old eager path
	lsStackReg                  // clean: value in both register and slot
	lsMem                       // spilled: value only in the slot
	lsConstZero                 // declared local's initial zero, not materialized yet
)

type localDef struct {
	typ     machineType
	reg     Reg
	isFloat bool
	state   locState
}

// pinReg returns local x's dedicated register (GP or XMM), whether it is a float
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

func zeroStorage(typ machineType) storage {
	return storage{kind: stConst, typ: typ, cval: 0}
}

func (f *zT1Body) localConstZero(x int) bool {
	return x >= 0 && x < len(f.locals) && f.locals[x].state == lsConstZero
}

func (f *zT1Fn) loadFrameInt(dst Reg, off int32, typ machineType) {
	start := f.a.Len()
	if typ == mtI32 {
		f.a.Load32(dst, RSP, off)
	} else {
		f.a.Load64(dst, RSP, off)
	}
	if profileEnabled {
		f.recordProfileCodeSite(start, "gp-local-load")
	}
}

func (f *zT1Body) moveInt(dst, src Reg, typ machineType) {
	if typ == mtI32 {
		f.a.MovRegReg32(dst, src)
	} else {
		f.a.MovReg64(dst, src)
	}
}

func (f *zT1Fn) storeFrameInt(off int32, src Reg, typ machineType) {
	start := f.a.Len()
	if typ == mtI32 {
		f.a.Store32(RSP, off, src)
	} else {
		f.a.Store64(RSP, off, src)
	}
	if profileEnabled {
		f.recordProfileCodeSite(start, "gp-local-store")
	}
}

// Frame-local transfers are distinct from operand-stack spills. Keep these
// sites on the transfer instruction only, after any allocator work.
func (f *zT1Fn) loadFrameFloat(dst Reg, off int32, f64 bool) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.a.FLoadDisp(dst, RSP, off, f64)
	if profileEnabled {
		f.recordProfileCodeSite(start, "fp-local-load")
	}
}
func (f *zT1Fn) storeFrameFloat(off int32, src Reg, f64 bool) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.a.FStoreDisp(RSP, off, src, f64)
	if profileEnabled {
		f.recordProfileCodeSite(start, "fp-local-store")
	}
}
func (f *zT1Fn) loadFrameVector(dst Reg, off int32) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.mov128LoadDisp(dst, RSP, off)
	if profileEnabled {
		f.recordProfileCodeSite(start, "vector-local-load")
	}
}
func (f *zT1Fn) storeFrameVector(off int32, src Reg) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.mov128StoreDisp(RSP, off, src)
	if profileEnabled {
		f.recordProfileCodeSite(start, "vector-local-store")
	}
}

func (f *zT1Body) markDeclaredLocalZero(x int) {
	f.locals[x].state = lsConstZero
}

func (f *zT1Fn) storeLocalReg(x int, reg Reg, isFloat bool) {
	if f.localType[x] == mtV128 {
		f.storeFrameVector(f.localAddr(x), reg)
	} else if isFloat {
		f.storeFrameFloat(f.localAddr(x), reg, f.localType[x] == mtF64)
	} else {
		f.storeFrameInt(f.localAddr(x), reg, f.localType[x])
	}
}

func (f *zT1Fn) loadLocalReg(x int, reg Reg, isFloat bool) {
	if isFloat {
		f.evictRelinquishedFReg(reg)
	} else if f.pinRelinquished {
		if f.regUser[reg] != nil {
			f.spillIfUsed(reg)
		}
	}
	if f.localType[x] == mtV128 {
		f.loadFrameVector(reg, f.localAddr(x))
	} else if isFloat {
		f.loadFrameFloat(reg, f.localAddr(x), f.localType[x] == mtF64)
	} else {
		f.loadFrameInt(reg, f.localAddr(x), f.localType[x])
	}
}

// evictRelinquishedFReg preserves a live temporary that borrowed a dedicated
// XMM local register after the local was homed under pressure. Every later
// restoration or rewrite of that local must call this before clobbering reg.
func (f *zT1Fn) evictRelinquishedFReg(reg Reg) {
	if f.pinRelinquished {
		if u := f.fregUser[reg]; u != nil {
			f.spillF(u)
		}
	}
}

func (f *zT1Body) materializeZeroLocal(x int, needSlot bool) {
	reg, isFloat, ok := f.pinReg(x)
	if ok {
		if isFloat {
			f.a.SseRR(0x66, 0x57, reg, reg, false) // xorpd reg,reg -> +0.0
		} else {
			f.a.XorSelf32(reg)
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
		r := f.allocReg(0)
		f.a.XorSelf32(r)
		if f.localType[x] == mtV128 {
			off := f.localAddr(x)
			f.a.Store64(RSP, off, r)
			f.a.Store64(RSP, off+8, r)
		} else {
			f.storeFrameInt(f.localAddr(x), r, f.localType[x])
		}
		f.release(r)
		f.locals[x].state = lsMem
	}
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
	if !f.usesCalls && f.locals[x].state != lsMem {
		return
	}
	if f.locals[x].state == lsMem {
		f.loadLocalReg(x, reg, isFloat)
		f.locals[x].state = lsStackReg
	}
}

// markLocalDirty records that pinned local x was just written (value only in reg).
func (f *zT1Body) markLocalDirty(x int) {
	if f.minBoundLocal == uint32(x)+1 {
		f.minBoundLocal = 0
	}
	if uint(x) < 64 {
		f.localConstMask &^= uint64(1) << uint(x)
	}
	if f.usesCalls || f.lazyZero || f.pinRelinquished || f.locals[x].state == lsMem {
		f.locals[x].state = lsReg
	}
}

// spillLocalsForCall stores dirty pinned locals to their slots and marks all
// pinned locals clobbered (lsMem) — the WARP save-before-call step. No reload
// follows; the next read recovers lazily. Callers must emit this before a call.
func (f *zT1Body) materializeGCFrameRootLocalsForCall(importIdx int) {
	if importIdx < 0 || f.gcFrameRoots == nil || !f.gcFrameRoots.Candidate {
		return
	}
	dispatch := uint32(importIdx)
	if dispatch&gcStructDispatchBit == 0 {
		return
	}
	helper, _ := shared.DecodeGCDispatch(dispatch &^ gcStructDispatchBit)
	if !gcHelperMayAllocate(helper) {
		return
	}
	f.materializeAllGCFrameLocals()
}

func (f *zT1Body) materializeAllGCFrameLocals() {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	for _, local := range f.gcFrameRoots.Locals {
		f.materializeGCFrameLocal(local.Index)
	}
}

func (f *zT1Body) materializeGCFrameLocalsAt(site int, call bool) {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	if !f.gcFrameRoots.VisitLiveLocals(site, call, func(root int) {
		f.materializeGCFrameLocal(f.gcFrameRoots.Locals[root].Index)
	}) {
		f.gcFrameRoots.Exact = false
	}
}

func (f *zT1Body) materializeGCFrameLocal(index uint32) {
	x := int(index)
	if x < 0 || x >= f.nLocals {
		f.gcFrameRoots.Exact = false
		return
	}
	if f.locals[x].state == lsConstZero {
		f.materializeZeroLocal(x, true)
	}
}

func (f *zT1Body) spillLocalsForCall() {
	f.spillLocalsForCallMode(false)
}

func (f *zT1Body) spillAllLocalsForCall() {
	f.spillLocalsForCallMode(true)
}

func (f *zT1Body) spillLocalsForCallMode(spillAll bool) {
	f.publishCalleeSavedLocalsForEH()
	for _, x := range f.pinnedLocals {
		if !spillAll && f.isCalleeSavedLocalIndex(x) {
			continue
		}
		reg, isFloat := f.locals[x].reg, f.locals[x].isFloat
		dead := f.t1IsLocalDeadAtCurPC(x)
		// Argument materialization may have reassigned a relinquished pin to a
		// temporary. Its local already has a valid frame home; the eager model
		// must honor that state too, instead of saving the temporary over it.
		if !f.usesCalls && !f.pinRelinquished {
			if dead {
				f.stats.peep("dead-call-local-store")
			} else {
				f.storeLocalReg(x, reg, isFloat) // old model: store all; reloaded after the call
			}
			continue
		}
		if f.locals[x].state == lsConstZero {
			continue // a clobbered register does not change the wasm local's zero value
		}
		if f.locals[x].state == lsReg { // dirty: write it back unless no source read remains
			if dead {
				f.stats.peep("dead-call-local-store")
			} else {
				f.storeLocalReg(x, reg, isFloat)
			}
		}
		f.locals[x].state = lsMem // callee clobbers the register
	}
}

// Loop-free interval candidates retain exact source offsets for every local's
// final read. Backedges, EH and inlined readers decline through the existing
// interval-admission and local guards.
func (f *zT1Body) computeT1LocalLiveness(body []byte) {
	if f.sc == nil || f.nLocals <= 0 || f.nLocals > 64 || len(body) == 0 {
		return
	}
	var conservativeMask uint64
	if f.gcFrameRoots != nil && f.gcFrameRoots.Conservative {
		for _, loc := range f.gcFrameRoots.Locals {
			if int(loc.Index) < f.nLocals {
				conservativeMask |= 1 << loc.Index
			}
		}
	}
	if f.sc.t1Live.Compute(body, f.nParams, f.nLocals, conservativeMask, &f.sc.classifier) {
		f.t1Live = &f.sc.t1Live
	}
}

func (f *zT1Body) t1IsLocalDeadAtCurPC(x int) bool {
	if f.t1Live == nil || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || x < 0 || x >= 64 {
		return false
	}
	return f.t1Live.IsDeadAfter(uint32(f.wasmPC-f.tracePCBase), x)
}

// reloadLocalsForCall restores caller-saved pinned locals after an internal
// call — only for the non-STACK_REG model (usesCalls false); STACK_REG reloads
// lazily on read. Callee-saved locals were not spilled before the call and
// remain live in their registers.
func (f *zT1Body) reloadLocalsForCall() {
	f.reloadLocalsForCallMode(false)
}

// reloadAllLocalsForCall restores every pinned local after an external/host
// call that was preceded by spillAllLocalsForCall.
func (f *zT1Body) reloadAllLocalsForCall() {
	f.reloadLocalsForCallMode(true)
}

func (f *zT1Body) reloadLocalsForCallMode(reloadAll bool) {
	if f.usesCalls {
		return
	}
	for _, x := range f.pinnedLocals {
		if !reloadAll && f.isCalleeSavedLocalIndex(x) {
			continue
		}
		f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
	}
}

// callFreeRegMerges uses the existing whole-function call classification. With
// no calls, every edge can promise register homes without also storing locals.
func (f *zT1Body) callFreeRegMerges() bool {
	return (f.intervalControl || f.vectorRegion.enabled) && !f.makesCalls && callFreeRegMergesEnabled
}

// Callers materialize lazy zeros and finish deferred operand evaluation first.
func (f *zT1Body) restorePinnedRegisters() {
	for _, x := range f.pinnedLocals {
		if f.locals[x].state == lsMem {
			f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
		}
		f.locals[x].state = lsReg
	}
}

// reconcileLocals converges local state at a control-flow boundary. Lazy zero
// locals are materialized before paths diverge so unpinned locals have a real
// slot value on every edge. In call-making functions, pinned locals are also
// converged to lsStackReg so branches and fall-through agree on storage.
// Call-free edges restore relinquished pins and assume only registers are valid.
// Used where an eager full converge is the right call: loop entries (hoisting
// post-call reloads out of the body) and br_table (one state satisfying every
// target). Other edges use convergeEdgeTo's lazier per-frame agreement.
func (f *zT1Body) reconcileLocals() {
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, true) // leaves pinned locals in lsStackReg
			}
		}
	}
	if f.callFreeRegMerges() {
		f.restorePinnedRegisters()
		return
	}
	if !f.usesCalls {
		f.restoreCallFreePins()
		return
	}
	for _, x := range f.pinnedLocals {
		if f.isCalleeSavedLocalIndex(x) {
			if f.locals[x].state == lsMem {
				f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
			}
			f.locals[x].state = lsReg
			continue
		}
		switch f.locals[x].state {
		case lsMem:
			f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
		case lsReg:
			f.storeLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
		}
		f.locals[x].state = lsStackReg
	}
}

// restoreCallFreePins restores the register-only edge invariant after operand
// materialization, which can itself relinquish pins. Loads and spills preserve
// flags, so this is also safe between a condition's comparison and branch.
func (f *zT1Body) restoreCallFreePins() {
	if f.usesCalls || !f.pinRelinquished {
		return
	}
	for _, x := range f.pinnedLocals {
		if f.locals[x].state == lsConstZero {
			continue // a conditional return need not materialize untouched zeros
		}
		if f.locals[x].state == lsMem {
			f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
		}
		// Another incoming edge need not have an up-to-date slot.
		f.locals[x].state = lsReg
	}
}

// convergeEdgeTo converges pinned-local state for a control edge into the
// per-frame target *target, RECORDING the target from the current state when
// this is the frame's first edge. Targets are per-local:
//   - lsReg: only the register is guaranteed (a proved call-free contract);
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
// newLocStateBuf returns one state byte per pinned local for a frame merge
// target, recycled from lsPool when available. Unpinned locals are canonical in
// frame slots and never participate in merge-state reconciliation.
func (f *zT1Body) newLocStateBuf() []locState {
	n := len(f.pinnedLocals)
	for i := len(f.lsPool) - 1; i >= 0; i-- {
		b := f.lsPool[i]
		if cap(b) < n {
			continue
		}
		last := len(f.lsPool) - 1
		f.lsPool[i] = f.lsPool[last]
		f.lsPool[last] = nil
		f.lsPool = f.lsPool[:last]
		f.lsPoolBytes -= cap(b)
		return b[:n]
	}
	if last := len(f.lsPool) - 1; last >= 0 {
		b := f.lsPool[last]
		f.lsPool[last] = nil
		f.lsPool = f.lsPool[:last]
		f.lsPoolBytes -= cap(b)
	}
	return make([]locState, n)
}

func (f *zT1Body) freeLocStateBuf(b []locState) {
	if len(b) != 0 && &b[0] == &registerOnlyMergeStates[0] {
		return // shared contracts never become mutable pool storage
	}
	if n := len(f.pinnedLocals); cap(b) >= n && n > 0 && len(f.lsPool) < maxRetainedLocStateBufs && f.lsPoolBytes+cap(b) <= maxRetainedLocStateBytes {
		if len(f.lsPool) == cap(f.lsPool) {
			newCap := min(max(16, 2*cap(f.lsPool)), maxRetainedLocStateBufs)
			pool := make([][]locState, len(f.lsPool), newCap)
			copy(pool, f.lsPool)
			f.lsPool = pool
		}
		f.lsPool = append(f.lsPool, b[:cap(b)])
		f.lsPoolBytes += cap(b)
	}
}

// frameAddEnd stores the first two forward-jump sites inline. Only overflow
// draws backing from endsPool.
func (f *zT1Body) frameAddEnd(fr *ctrlFrame, site int) {
	if fr.kind == cfLoop {
		panic("amd64: forward end site on loop frame")
	}
	if site < 0 || uint64(site) >= uint64(^uint32(0)) {
		f.setRepresentationLimit(functionRepresentationFrameEnd)
		return
	}
	cold := f.ensureCtrlMerge(fr)
	packed := uint32(site + 1) // zero remains the inline-site sentinel
	if cold.firstEndSite == 0 {
		cold.firstEndSite = packed
		return
	}
	if cold.secondEndSite == 0 {
		cold.secondEndSite = packed
		return
	}
	if cold.ends == nil {
		if n := len(f.endsPool); n > 0 {
			cold.ends = f.endsPool[n-1][:0]
			f.endsPool[n-1] = nil
			f.endsPool = f.endsPool[:n-1]
		}
	}
	cold.ends = append(cold.ends, packed)
}

func (f *zT1Body) freeEndsBuf(b []uint32) {
	if capacity := cap(b); capacity > 0 && capacity <= maxRetainedEndsBufSites && len(f.endsPool) < maxRetainedEndsBufs {
		f.endsPool = append(f.endsPool, b[:0])
	}
}

// lsReg is zero. This shared contract is read-only, including at loop
// headers, and never enters the mutable state-buffer pool. Wider synthetic
// pin sets retain the ordinary buffer path.
var registerOnlyMergeStates [64]locState

func (f *zT1Body) convergeEdgeTo(target *[]locState) {
	if !f.usesCalls {
		f.reconcileLocals()
		return
	}
	// Lazy zeros always materialize to the slot so unpinned declared-zero locals
	// have a real slot value on every edge (all locals — const-zero ones may be
	// unpinned). materializeZeroLocal leaves a pinned local in lsStackReg, so the
	// pinned-spill pass below correctly skips it. Non-lazy functions can never
	// contain lsConstZero and skip this whole local-array scan.
	if f.lazyZero {
		for x := 0; x < f.nLocals; x++ {
			if f.locals[x].state == lsConstZero {
				f.materializeZeroLocal(x, true)
			}
		}
	}
	if len(f.pinnedLocals) == 0 {
		return
	}
	// A call-free regional function uses the same register-only contract at
	// every merge. Reclaimed pins are restored; dirty live pins need no store.
	if f.callFreeRegMerges() {
		f.restorePinnedRegisters()
		if *target == nil {
			if n := len(f.pinnedLocals); n <= len(registerOnlyMergeStates) {
				*target = registerOnlyMergeStates[:n]
			} else {
				t := f.newLocStateBuf()
				for i := range t {
					t[i] = lsReg
				}
				*target = t
			}
		}
		return
	}
	// A proved call-free loop or register-only merge can keep dirty locals in
	// registers at the join without flushing to [RSP]. Callee-saved locals
	// survive internal calls in registers and never need eager join stores.
	t := *target
	firstEdge := t == nil
	for i, x := range f.pinnedLocals {
		regOnly := f.isCalleeSavedLocalIndex(x)
		if t != nil && t[i] == lsReg {
			if f.locals[x].state == lsMem {
				f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
			}
			f.locals[x].state = lsReg
			continue
		}
		if f.locals[x].state == lsReg && (!regOnly || (!firstEdge && t[i] != lsReg)) {
			if f.t1IsLocalDeadAtCurPC(x) {
				f.locals[x].state = lsMem
				f.stats.peep("merge-dead-store")
				continue
			}
			f.storeLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
			f.locals[x].state = lsStackReg
		}
	}
	if firstEdge { // first edge fixes the frame's merge state
		t := f.newLocStateBuf()
		for i, x := range f.pinnedLocals {
			t[i] = f.locals[x].state
		}
		*target = t
		return
	}
	for i, x := range f.pinnedLocals {
		if (t[i] == lsStackReg || t[i] == lsReg) && f.locals[x].state == lsMem {
			if f.t1IsLocalDeadAtCurPC(x) {
				t[i] = lsMem
				f.stats.peep("merge-dead-reload")
				continue
			}
			f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
			f.locals[x].state = lsStackReg
		}
	}
}

// setLocalsState installs a merge point's recorded target as the tracked state
// (no code): every reaching edge guaranteed at least this much.
func (f *zT1Body) setLocalsState(t []locState) {
	if !f.usesCalls {
		if f.pinRelinquished {
			for _, x := range f.pinnedLocals {
				// Call-free edges guarantee registers, not path-specific slots.
				f.locals[x].state = lsReg
			}
		}
		return
	}
	if t == nil {
		return
	}
	for i, x := range f.pinnedLocals {
		f.locals[x].state = t[i]
	}
}

type intConstReg struct {
	bits int64
	reg  Reg
}

func (f *zT1Body) cachedIntConst(st storage) (Reg, bool) {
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

func (f *zT1Body) preloadLoopIntConsts(h *funcHintView) {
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

func (f *zT1Body) intConstReadReg(st storage, avoid regMask) (Reg, bool) {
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
func (f *zT1Fn) occupy(e *elem, r Reg) {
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
func (f *zT1Body) pushReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.regUser[r] = e
	return e
}

// release marks register r free (its value has been consumed or moved out).
func (f *zT1Fn) release(r Reg) {
	if r != regNone {
		f.regUser[r] = nil
	}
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
	for _, r := range gpAlloc {
		if f.regUser[r] == nil && !block.has(r) {
			return r
		}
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

func (f *zT1Fn) relinquishPinnedLocal(avoid regMask) Reg {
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
func (f *zT1Fn) spillIfUsed(r Reg) {
	if u := f.regUser[r]; u != nil {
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
func (f *zT1Body) materializeRead(e *elem) (Reg, bool) {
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
func (f *zT1Fn) memRefBorrowInMem(st storage) bool {
	borrow := st.memBorrow()
	return borrow >= 0 && f.locals[borrow].state == lsMem
}

// memRefValue emits a deferred load and returns an OWNED register holding the
// value (the address register is reused when owned; a borrowed pinned-local
// address loads into a fresh register avoiding avoid). The caller releases the
// result.
func (f *zT1Body) memRefValue(e *elem, avoid regMask) Reg {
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
func (f *zT1Fn) releaseMemRef(st storage) {
	if st.memBorrow() < 0 {
		f.release(st.reg)
	}
}

// loadMemRef emits the actual load for a deferred memory value into dst.
func (f *zT1Fn) loadMemRef(dst Reg, e *elem) {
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
func (f *zT1Body) materializeByType(e *elem) Reg {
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
func (f *zT1Body) materializePendingLoads() {
	f.materializePendingEffects(true)
}

// materializePendingTraps forces div/rem and guard-backed loads before an
// observable effect or a return that discards the live operand prefix.
func (f *zT1Body) materializePendingTraps() {
	f.materializePendingEffects(f.guardMode)
}

func (f *zT1Body) materializePendingLoadsBelow(limit *elem) {
	f.materializePendingEffectsBelow(true, limit)
}

func (f *zT1Body) materializePendingEffects(loads bool) {
	f.materializePendingEffectsBelow(loads, f.s.head)
}

func (f *zT1Body) materializePendingEffectsBelow(loads bool, limit *elem) {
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
func (f *zT1Body) loadConst(r Reg, st storage) {
	if st.typ.is64() {
		f.a.MovImm64(r, uint64(st.cval))
	} else {
		f.a.MovImm32(r, int32(st.cval))
	}
}
