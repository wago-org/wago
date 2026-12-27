// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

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

func zeroStorage(typ machineType) storage {
	return storage{kind: stConst, typ: typ, cval: 0}
}

func (f *fn) localConstZero(x int) bool {
	return x >= 0 && x < len(f.locals) && f.locals[x].state == lsConstZero
}

func (f *fn) loadFrameInt(dst Reg, off int32, typ machineType) {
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

func (f *fn) moveInt(dst, src Reg, typ machineType) {
	if typ == mtI32 {
		f.a.MovRegReg32(dst, src)
	} else {
		f.a.MovReg64(dst, src)
	}
}

func (f *fn) storeFrameInt(off int32, src Reg, typ machineType) {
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
func (f *fn) loadFrameFloat(dst Reg, off int32, f64 bool) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.a.FLoadDisp(dst, RSP, off, f64)
	if profileEnabled {
		f.recordProfileCodeSite(start, "fp-local-load")
	}
}
func (f *fn) storeFrameFloat(off int32, src Reg, f64 bool) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.a.FStoreDisp(RSP, off, src, f64)
	if profileEnabled {
		f.recordProfileCodeSite(start, "fp-local-store")
	}
}
func (f *fn) loadFrameVector(dst Reg, off int32) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.mov128LoadDisp(dst, RSP, off)
	if profileEnabled {
		f.recordProfileCodeSite(start, "vector-local-load")
	}
}
func (f *fn) storeFrameVector(off int32, src Reg) {
	start := 0
	if profileEnabled {
		start = f.a.Len()
	}
	f.mov128StoreDisp(RSP, off, src)
	if profileEnabled {
		f.recordProfileCodeSite(start, "vector-local-store")
	}
}

func (f *fn) markDeclaredLocalZero(x int) {
	f.locals[x].state = lsConstZero
}

func (f *fn) storeLocalReg(x int, reg Reg, isFloat bool) {
	if f.localType[x] == mtV128 {
		f.storeFrameVector(f.localAddr(x), reg)
	} else if isFloat {
		f.storeFrameFloat(f.localAddr(x), reg, f.localType[x] == mtF64)
	} else {
		f.storeFrameInt(f.localAddr(x), reg, f.localType[x])
	}
}

func (f *fn) loadLocalReg(x int, reg Reg, isFloat bool) {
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
func (f *fn) evictRelinquishedFReg(reg Reg) {
	if f.pinRelinquished {
		if u := f.fregUser[reg]; u != nil {
			f.spillF(u)
		}
	}
}

func (f *fn) materializeZeroLocal(x int, needSlot bool) {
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
		f.storeFrameInt(f.localAddr(x), r, f.localType[x])
		f.release(r)
		f.locals[x].state = lsMem
	}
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
	if !f.usesCalls && f.locals[x].state != lsMem {
		return
	}
	if f.locals[x].state == lsMem {
		f.loadLocalReg(x, reg, isFloat)
		f.locals[x].state = lsStackReg
	}
}

// markLocalDirty records that pinned local x was just written (value only in reg).
func (f *fn) markLocalDirty(x int) {
	if f.minBoundLocal == uint32(x)+1 {
		f.minBoundLocal = 0
	}
	if uint(x) < 64 {
		f.localConstMask &^= uint64(1) << uint(x)
	}
	if f.usesCalls || f.lazyZero || f.pinRelinquished || len(f.intervalReg) != 0 || f.locals[x].state == lsMem {
		f.locals[x].state = lsReg
	}
}

// spillLocalsForCall stores dirty pinned locals to their slots and marks all
// pinned locals clobbered (lsMem) — the WARP save-before-call step. No reload
// follows; the next read recovers lazily. Callers must emit this before a call.
func (f *fn) materializeGCFrameRootLocalsForCall(importIdx int) {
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

func (f *fn) materializeAllGCFrameLocals() {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	for _, local := range f.gcFrameRoots.Locals {
		f.materializeGCFrameLocal(local.Index)
	}
}

func (f *fn) materializeGCFrameLocalsAt(site int, call bool) {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	if !f.gcFrameRoots.VisitLiveLocals(site, call, func(root int) {
		f.materializeGCFrameLocal(f.gcFrameRoots.Locals[root].Index)
	}) {
		f.gcFrameRoots.Exact = false
	}
}

func (f *fn) materializeGCFrameLocal(index uint32) {
	x := int(index)
	if x < 0 || x >= f.nLocals {
		f.gcFrameRoots.Exact = false
		return
	}
	if f.locals[x].state == lsConstZero {
		f.materializeZeroLocal(x, true)
	}
}

func (f *fn) spillLocalsForCall() {
	f.spillLocalsForCallMode(false)
}

func (f *fn) spillAllLocalsForCall() {
	f.spillLocalsForCallMode(true)
}

func (f *fn) spillLocalsForCallMode(spillAll bool) {
	f.publishCalleeSavedLocalsForEH()
	position, discardDead := f.deadCallLocalPosition()
	for _, x := range f.pinnedLocals {
		if !spillAll && f.isCalleeSavedLocalIndex(x) {
			continue
		}
		reg, isFloat := f.locals[x].reg, f.locals[x].isFloat
		dead := (discardDead && (f.intervalLast[x] == 0 || f.intervalLast[x] <= position)) || f.t1IsLocalDeadAtCurPC(x)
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
func (f *fn) computeT1LocalLiveness(body []byte) {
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

func (f *fn) t1IsLocalDeadAtCurPC(x int) bool {
	if f.t1Live == nil || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || x < 0 || x >= 64 {
		return false
	}
	return f.t1Live.IsDeadAfter(uint32(f.wasmPC-f.tracePCBase), x)
}

func (f *fn) deadCallLocalPosition() (uint32, bool) {
	if f.nLocals == 0 || f.hasLoop || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || len(f.intervalLast) != f.nLocals {
		return 0, false
	}
	return uint32(f.wasmPC - f.tracePCBase), true
}

// reloadLocalsForCall restores every pinned local after a call — only for the
// non-STACK_REG model (usesCalls false); STACK_REG reloads lazily on read.
func (f *fn) reloadLocalsForCall() {
	if f.usesCalls {
		return
	}
	for _, x := range f.pinnedLocals {
		f.loadLocalReg(x, f.locals[x].reg, f.locals[x].isFloat)
	}
}

// callFreeRegMerges uses the existing whole-function call classification. With
// no calls, every edge can promise register homes without also storing locals.
func (f *fn) callFreeRegMerges() bool {
	return (f.intervalControl || f.vectorRegion.enabled) && !f.makesCalls && callFreeRegMergesEnabled
}

// Callers materialize lazy zeros and finish deferred operand evaluation first.
func (f *fn) restorePinnedRegisters() {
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
func (f *fn) reconcileLocals() {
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
func (f *fn) restoreCallFreePins() {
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
func (f *fn) newLocStateBuf() []locState {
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

func (f *fn) freeLocStateBuf(b []locState) {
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
func (f *fn) frameAddEnd(fr *ctrlFrame, site int) {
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

func (f *fn) freeEndsBuf(b []uint32) {
	if capacity := cap(b); capacity > 0 && capacity <= maxRetainedEndsBufSites && len(f.endsPool) < maxRetainedEndsBufs {
		f.endsPool = append(f.endsPool, b[:0])
	}
}

// lsReg is zero. This shared contract is read-only, including at loop
// headers, and never enters the mutable state-buffer pool. Wider synthetic
// pin sets retain the ordinary buffer path.
var registerOnlyMergeStates [64]locState

func (f *fn) convergeEdgeTo(target *[]locState) {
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
func (f *fn) setLocalsState(t []locState) {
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
