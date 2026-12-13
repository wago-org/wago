// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"
	"math/bits"
	"slices"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (fr *ctrlFrame) branchArity() int { return int(fr.branchN) }

func (fr *ctrlFrame) baseTypeStart() int { return int(uint8(fr.baseTypes)) }

func (fr *ctrlFrame) baseTypeCount() int {
	if fr.has(ctrlColdBaseTypes) {
		return len(fr.types) - fr.paramN - fr.resultN
	}
	return int(uint8(fr.baseTypes >> 8))
}

func (fr *ctrlFrame) setBaseTypeRange(start, count int) {
	if uint(start) > 255 || uint(count) > 255 {
		panic("arm64: control base-type range exceeds packed storage")
	}
	fr.baseTypes = uint16(uint8(start)) | uint16(uint8(count))<<8
}

func (fr *ctrlFrame) has(flag ctrlFlags) bool { return fr.flags&flag != 0 }

func (fr *ctrlFrame) set(flag ctrlFlags, enabled bool) {
	if enabled {
		fr.flags |= flag
	} else {
		fr.flags &^= flag
	}
}

func (m *ctrlFrameMerge) countedLoop() (counter int, ok bool) {
	if m == nil {
		return 0, false
	}
	encoded := (m.loopSetMeta & countedLoopCounterMask) >> countedLoopShift
	if encoded == 0 {
		return 0, false
	}
	return int(encoded - 1), true
}

// tryCountedLoopLatch recognizes the exact tail of a top-tested i32 countdown
// and branches from the decrement flags directly to the loop body. Interruptible
// loops retain their header poll and are deliberately excluded.
func (f *fn) tryCountedLoopLatch(r *wasm.Reader, x int) (bool, error) {
	// The fused latch consumes the branch before the main reader sees it.
	// Retain ordinary backedge reconciliation while regional homes are live.
	if f.intervalControl && f.intervalActive != 0 {
		return false, nil
	}
	if !f.opt(optCountedLoopLatch) || f.loopInterruptible() || f.usesCalls && !f.inCallFreeLoop() || len(f.ctrl) < 2 || f.s.back() != nil {
		return false, nil
	}
	loop := &f.ctrl[len(f.ctrl)-1]
	outer := &f.ctrl[len(f.ctrl)-2]
	if loop.kind != cfLoop || loop.paramN != 0 || loop.resultN != 0 || outer.kind != cfBlock || outer.branchArity() != 0 {
		return false, nil
	}
	counter, ok := f.ctrlMerge(loop).countedLoop()
	if !ok || counter != x || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	reg, isFloat, pinned := f.pinReg(x)
	if !pinned || isFloat {
		return false, nil
	}
	latchEnd, ok := inspectCountedLoopLatchTail(r, x)
	if !ok {
		return false, nil
	}
	// The replacement branch will be emitted one instruction after the current
	// position. Reject oversized functions before changing reader or local state;
	// the ordinary backedge has the wider imm26 range and remains valid.
	delta := loop.controlSite + 4 - (f.a.Len() + 4)
	if delta&3 != 0 || delta < -(1<<20) || delta >= 1<<20 {
		return false, nil
	}
	if err := r.JumpTo(latchEnd); err != nil {
		return false, err
	}
	f.convergeBranchLocals(loop)
	f.invalidateLocalWriteFacts(x)
	f.setFactsForLocal(x, 0)
	if f.tryUnrolledLinearSumLatch(x) {
		f.stats.peep("counted-loop-latch")
		return true, nil
	}
	f.a.SubsImm32(reg, reg, 1)
	f.markLocalDirty(x)
	site := f.a.Bcond(condNE)
	if !f.a.PatchBranch19(site, loop.controlSite+4) {
		return false, fmt.Errorf("arm64: counted loop body branch out of range")
	}
	f.stats.peep("counted-loop-latch")
	return true, nil
}

func (f *fn) frameEH(fr *ctrlFrame) *ctrlFrameEH {
	if extra := f.ctrlExtra(fr); extra != nil {
		return extra.eh
	}
	return nil
}

func (f *fn) ctrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
	if fr.mergeIndex == 0 {
		return nil
	}
	return &f.scratchState().ctrlMerges[fr.mergeIndex-1]
}

func (f *fn) ensureCtrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge
	}
	sc := f.scratchState()
	if sc.ctrlMerges == nil {
		sc.ctrlMerges = make([]ctrlFrameMerge, 0, initialCtrlMergeCapacity)
	}
	sc.ctrlMerges = append(sc.ctrlMerges, ctrlFrameMerge{})
	fr.mergeIndex = uint32(len(sc.ctrlMerges))
	return &sc.ctrlMerges[fr.mergeIndex-1]
}

func (f *fn) ctrlExtra(fr *ctrlFrame) *ctrlFrameMergeExtra {
	merge := f.ctrlMerge(fr)
	if merge == nil || merge.extraIndex == 0 {
		return nil
	}
	return &f.scratchState().ctrlExtras[merge.extraIndex-1]
}

func (f *fn) releaseCtrlMerge(fr *ctrlFrame) {
	if fr.mergeIndex == 0 {
		return
	}
	sc := f.scratchState()
	merge := &sc.ctrlMerges[fr.mergeIndex-1]
	extraIndex := merge.extraIndex
	if extraIndex != 0 {
		sc.ctrlExtras[extraIndex-1] = ctrlFrameMergeExtra{}
	}
	*merge = ctrlFrameMerge{extraIndex: extraIndex}
	if int(fr.mergeIndex) <= len(sc.ctrlRoots) {
		sc.ctrlRoots[fr.mergeIndex-1] = ctrlFrameRoots{}
	}
}

// pushCtrl reuses a cold-merge slot previously assigned to this nesting depth.
// Control frames are stack-disciplined, so depth is a stable bounded owner and
// the sidecar arena grows with maximum depth rather than total blocks compiled.
func (f *fn) pushCtrl(fr *ctrlFrame) {
	depth := len(f.ctrl)
	if depth < cap(f.ctrl) {
		stale := f.ctrl[:cap(f.ctrl)][depth].mergeIndex
		switch {
		case fr.mergeIndex == 0:
			fr.mergeIndex = stale
		case stale != 0 && stale != fr.mergeIndex:
			sc := f.scratchState()
			fresh := fr.mergeIndex
			if extra := sc.ctrlMerges[stale-1].extraIndex; extra != 0 {
				sc.ctrlExtras[extra-1] = ctrlFrameMergeExtra{nextFree: sc.ctrlExtraFree}
				sc.ctrlExtraFree = extra
			}
			sc.ctrlMerges[stale-1] = sc.ctrlMerges[fresh-1]
			sc.ctrlMerges[fresh-1] = ctrlFrameMerge{}
			if int(fresh) <= len(sc.ctrlRoots) {
				for len(sc.ctrlRoots) < int(stale) {
					sc.ctrlRoots = append(sc.ctrlRoots, ctrlFrameRoots{})
				}
				sc.ctrlRoots[stale-1] = sc.ctrlRoots[fresh-1]
				sc.ctrlRoots[fresh-1] = ctrlFrameRoots{}
			} else if int(stale) <= len(sc.ctrlRoots) {
				sc.ctrlRoots[stale-1] = ctrlFrameRoots{}
			}
			if int(fresh) == len(sc.ctrlMerges) {
				sc.ctrlMerges = sc.ctrlMerges[:len(sc.ctrlMerges)-1]
			}
			fr.mergeIndex = stale
		}
	}
	fr.ehDepth = uint16(f.ehTryDepth)
	f.ctrl = append(f.ctrl, *fr)
	if fr.kind == cfLoop {
		f.innermostLoop = uint32(depth + 1)
	}
}

func (f *fn) frameBranchState(fr *ctrlFrame) packedLocStates {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.branchState
	}
	return packedLocStates{}
}

func (f *fn) frameEntryState(fr *ctrlFrame) packedLocStates {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.entryState
	}
	return packedLocStates{}
}

func (f *fn) setFrameBranchState(fr *ctrlFrame, state packedLocStates) {
	if !state.empty() {
		f.ensureCtrlMerge(fr).branchState = state
	}
}

func (f *fn) frameBaseGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasBaseGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height {
		return roots.flags[:fr.height]
	}
	return nil
}

func (fr *ctrlFrame) appendResultTypes(dst []machineType) []machineType {
	if fr.resultN == 1 && fr.types == nil && !fr.has(ctrlColdBaseTypes) {
		return append(dst, fr.res0)
	}
	start := fr.paramN
	if fr.has(ctrlColdBaseTypes) {
		start += fr.baseTypeCount()
	}
	return append(dst, fr.types[start:start+fr.resultN]...)
}

func (f *fn) setFrameBaseTypes(fr *ctrlFrame, types []machineType) {
	fr.set(ctrlBaseTypesSet, true)
	start := int(f.controlBaseTypeN)
	storage := f.scratchState().functionResultTypeArena[:]
	if start+len(types) <= len(storage) {
		copy(storage[start:], types)
		fr.setBaseTypeRange(start, len(types))
		f.controlBaseTypeN += uint8(len(types))
		return
	}

	// Unusually wide/deep control uses the frame's existing cold type backing.
	// This preserves exact semantics without growing persistent worker state.
	all := make([]machineType, len(types)+fr.paramN+fr.resultN)
	copy(all, types)
	sig := all[len(types):]
	copy(sig, fr.types[:fr.paramN])
	if fr.resultN == 1 && fr.types == nil {
		sig[fr.paramN] = fr.res0
	} else {
		copy(sig[fr.paramN:], fr.types[fr.paramN:fr.paramN+fr.resultN])
	}
	fr.types = all
	fr.set(ctrlColdBaseTypes, true)
}

func (f *fn) frameBaseTypes(fr *ctrlFrame) []machineType {
	if fr.has(ctrlColdBaseTypes) {
		return fr.types[:fr.baseTypeCount()]
	}
	start := fr.baseTypeStart()
	return f.scratchState().functionResultTypeArena[start : start+fr.baseTypeCount()]
}

func (f *fn) releaseFrameBaseTypes(fr *ctrlFrame) {
	if !fr.has(ctrlBaseTypesSet) {
		return
	}
	if fr.has(ctrlColdBaseTypes) {
		return
	}
	start := fr.baseTypeStart()
	end := start + fr.baseTypeCount()
	if end != int(f.controlBaseTypeN) {
		panic(fmt.Sprintf("arm64: control base-type arena released out of order: range [%d,%d), top %d", start, end, f.controlBaseTypeN))
	}
	f.controlBaseTypeN = uint8(start)
}

func (f *fn) recordV6BlockEdge(fr *ctrlFrame, nullMask uint64, baseLocal int, provLocal int32, provHeap int64) {
	if !f.gcDisableLegacyHandleCast || fr.kind != cfBlock {
		return
	}
	fi := -1
	for i := len(f.ctrl) - 1; i >= 0; i-- {
		if &f.ctrl[i] == fr {
			fi = i
			break
		}
	}
	if fi < 0 || fi >= len(f.v6IfEntryNullChecked) {
		return
	}
	bit := uint32(1) << uint(fi)
	if f.v6BlockEdgeMask&bit == 0 {
		f.v6BlockEdgeMask |= bit
		f.v6IfEntryNullChecked[fi] = nullMask
		f.v6IfEntryStructBase[fi] = baseLocal
		f.v6BlockProvenLocal[fi] = provLocal
		f.v6BlockProvenHeap[fi] = provHeap
	} else {
		f.v6IfEntryNullChecked[fi] &= nullMask
		if f.v6IfEntryStructBase[fi] != baseLocal {
			f.v6IfEntryStructBase[fi] = 0
		}
		if f.v6BlockProvenLocal[fi] != provLocal || f.v6BlockProvenHeap[fi] != provHeap {
			f.v6BlockProvenLocal[fi] = 0
		}
	}
}

func (f *fn) appendFrameEnd(fr *ctrlFrame, site int, conditional bool) {
	if fr.kind == cfLoop {
		panic("arm64: forward end site on loop frame")
	}
	provLocal := int32(0)
	provHeap := int64(0)
	if f.v6ProvenTypeLocal != 0 && !f.v6ProvenTypeNullable && f.v6ProvenTypeExact {
		provLocal = f.v6ProvenTypeLocal
		provHeap = f.v6ProvenTypeHeap
	}
	f.recordV6BlockEdge(fr, f.v6NullCheckedLocalMask, f.v6StructBaseLocal, provLocal, provHeap)
	cold := f.ensureCtrlMerge(fr)
	packed := f.packFrameEndSite(site, conditional)
	if packed == 0 {
		return
	}
	if cold.loopSetStart == 0 {
		cold.loopSetStart = packed
		return
	}
	if cold.loopSetMeta == 0 {
		cold.loopSetMeta = packed
		return
	}
	f.appendEndSite(&f.ensureCtrlExtra(fr).ends, packed)
}

func (f *fn) frameEndSites(fr *ctrlFrame) (uint32, uint32, []uint32) {
	if fr.kind != cfLoop {
		if cold := f.ctrlMerge(fr); cold != nil {
			if extra := f.ctrlExtra(fr); extra != nil {
				return cold.loopSetStart, cold.loopSetMeta, extra.ends
			}
			return cold.loopSetStart, cold.loopSetMeta, nil
		}
	}
	return 0, 0, nil
}

func (f *fn) patchFrameEndSites(first, second uint32, overflow []uint32) {
	if first != 0 {
		f.patchFrameEndSite(first)
	}
	if second != 0 {
		f.patchFrameEndSite(second)
	}
	for _, packed := range overflow {
		f.patchFrameEndSite(packed)
	}
}

func (f *fn) patchFrameEndSite(packed uint32) {
	conditional := packed&frameEndConditional != 0
	site := int(packed&^frameEndConditional) - 1
	if conditional {
		f.patchBranch19(site, f.a.Len())
	} else {
		f.patchBranch26(site, f.a.Len())
	}
}

func (f *fn) frameParamGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasParamGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN {
		return roots.flags[fr.height : fr.height+fr.paramN]
	}
	return nil
}

func (f *fn) frameResultGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasResultGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN+fr.resultN {
		start := fr.height + fr.paramN
		return roots.flags[start : start+fr.resultN]
	}
	return nil
}

func (f *fn) frameColdEdges(fr *ctrlFrame) []coldEdge {
	if extra := f.ctrlExtra(fr); extra != nil {
		return extra.coldEdges
	}
	return nil
}

// A register-only join inside a loop can move a rare arm's spills onto every
// backedge by forgetting clean slot guarantees. Keep canonical loop-contained
// targets; acyclic targets can retain registers without that repeated cost.
func (f *fn) registerOnlyMergeFor(fr *ctrlFrame) bool {
	if registerOnlyMergeEnabled && !f.moduleEH && f.gcDisableLegacyHandleCast {
		return true
	}
	return registerOnlyMergeEnabled && !f.moduleEH && (!registerMergeLoopLimitEnabled || fr.kind != cfLoop && fr.has(ctrlAcyclicLocalMerge))
}

func (f *fn) convergeFrameBranchState(fr *ctrlFrame) {
	state := f.frameBranchState(fr)
	f.convergeEdgeToWithDead(&state, 0, 0, f.registerOnlyMergeFor(fr), nil)
	f.setFrameBranchState(fr, state)
}

func (f *fn) convergeFrameBranchStateWithDead(fr *ctrlFrame, deadGP, deadFP regMask, preferredEntry *packedLocStates) {
	state := f.frameBranchState(fr)
	f.convergeEdgeToWithDead(&state, deadGP, deadFP, f.registerOnlyMergeFor(fr), preferredEntry)
	f.setFrameBranchState(fr, state)
}

func rootMachineType(root *elem) machineType {
	typ := root.st.typ
	if root.elemKind() == ekDeferred && root.st.typ != mtNone {
		typ = root.st.typ
	}
	return typ
}

func slotsOfTypes(types []machineType) int {
	n := 0
	for _, typ := range types {
		n += typ.stackSlots()
	}
	return n
}

// depth returns the number of logical operands (valent-block roots) on the stack.
func (f *fn) depth() int {
	n := 0
	for cur := f.s.prev(f.s.head); cur != f.s.head; cur = f.s.prev(f.s.baseOfValentBlock(cur)) {
		n++
	}
	return n
}

// rootsBottomToTop returns the logical operands in bottom-to-top order.
// The returned scratch slice is valid only until the next helper using f.scratchState().tmpRoots.
func (f *fn) rootsBottomToTop() []nodeID {
	roots := f.scratchState().tmpRoots[:0]
	for id := f.s.head.prev; id != sentinelNodeID; {
		roots = append(roots, id)
		id = f.s.baseOfValentBlock(f.s.node(id)).prev
	}
	slices.Reverse(roots)
	f.scratchState().tmpRoots = roots
	return roots
}

func (f *fn) logicalTypes(roots []nodeID) []machineType {
	types := f.scratchState().tmpTypes[:0]
	for _, id := range roots {
		root := f.s.node(id)
		types = append(types, rootMachineType(root))
	}
	f.scratchState().tmpTypes = types
	return types
}

func (f *fn) currentLogicalTypes() []machineType { return f.logicalTypes(f.rootsBottomToTop()) }

func (f *fn) captureGCFrameShape(fr *ctrlFrame) {
	if !f.tracksGCFrameRoots() {
		return
	}
	roots := f.rootsBottomToTop()
	if fr.height < 0 || fr.height+fr.paramN > len(roots) {
		return
	}
	var flags []bool
	for i, id := range roots[:fr.height+fr.paramN] {
		root := f.s.node(id)
		if root.elemKind() != ekValue || !root.st.hasGCRoot() {
			continue
		}
		if flags == nil {
			flags = make([]bool, fr.height+fr.paramN+fr.resultN)
		}
		flags[i] = true
		if i < fr.height {
			fr.set(ctrlHasBaseGCRoots, true)
		} else {
			fr.set(ctrlHasParamGCRoots, true)
		}
	}
	if flags != nil {
		f.ensureCtrlRoots(fr).flags = flags
	}
}

func (f *fn) recordGCBranchResults(fr *ctrlFrame, n int) {
	if !f.tracksGCFrameRoots() || n == 0 {
		return
	}
	roots := f.rootsBottomToTop()
	if n > len(roots) {
		return
	}
	for i, id := range roots[len(roots)-n:] {
		root := f.s.node(id)
		if root.elemKind() != ekValue || !root.st.hasGCRoot() {
			continue
		}
		f.setFrameResultGCRoot(fr, i)
	}
}

func frameGCRootFlags(base, suffix []bool) []bool {
	if len(base)+len(suffix) == 0 {
		return nil
	}
	flags := make([]bool, 0, len(base)+len(suffix))
	flags = append(flags, base...)
	flags = append(flags, suffix...)
	return flags
}

func (f *fn) moveBranchValues(fr *ctrlFrame, d, a int) {
	// An empty edge has no values or result roots to reconcile.
	if a == 0 && !regallocCheckEnabled {
		return
	}
	if fr.kind != cfLoop {
		f.recordGCBranchResults(fr, a)
	}
	types := f.currentLogicalTypes()
	fromSlot := slotOfLogicalTypes(types, d-a)
	toSlot := slotsOfTypes(f.frameBaseTypes(fr))
	nSlots := slotOfLogicalTypes(types, d) - fromSlot
	f.moveSlots(fromSlot, toSlot, nSlots)
}

func (f *fn) frameDepthTypesForFrame(fr *ctrlFrame, parameters bool) []machineType {
	out := f.scratchState().tmpTypes[:0]
	out = append(out, f.frameBaseTypes(fr)...)
	if parameters {
		out = fr.appendParameterTypes(out)
	} else {
		out = fr.appendResultTypes(out)
	}
	f.scratchState().tmpTypes = out
	return out
}

// flush materializes every operand into canonical frame slots, condensing
// deferred nodes, then rebuilds the stack model as canonical slot entries with
// all registers freed. v128 values occupy two adjacent 8-byte slots.
func (f *fn) flush() {
	f.v6StructBaseLocal = 0
	f.v6StructBase2Local = 0
	f.v6FreshNurseryLocalMask = 0
	f.v6FreshNurseryStackID = nilNodeID
	f.stats.addFlush()
	f.invalidateGlobalsCache() // the cached cell ptr must not span a call/control boundary
	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	roots := f.rootsBottomToTop()
	if regallocCheckEnabled {
		f.checkBeginFlush(roots)
		defer f.checkEndFlush()
	}
	var gcRoots []bool
	if f.tracksGCFrameRoots() {
		gcRoots = f.scratchState().tmpGCRoots[:0]
		for _, id := range roots {
			root := f.s.node(id)
			gcRoots = append(gcRoots, root.elemKind() == ekValue && root.st.hasGCRoot())
		}
		f.scratchState().tmpGCRoots = gcRoots
	}
	if f.flushWideStack(roots, gcRoots) {
		return
	}
	// New allocation spills must stay above the canonical destinations that
	// this pass is still writing, including both halves of every v128.
	oldFloor := f.spillFloor
	f.spillFloor = max(oldFloor, slotsOfTypes(f.scratchState().tmpFlushTypes))
	types := f.scratchState().tmpTypes[:0]
	slot := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := rootMachineType(root)
		if typ == mtCustom {
			panic("custom value cannot cross a control-flow or ordinary call boundary")
		}
		f.stats.addFlushRoot(root.elemKind() == ekDeferred)
		types = append(types, typ)
		if root.elemKind() == ekValue && root.st.kind == stSlot && root.st.slotIndex() == slot && root.st.typ == typ {
			slot += typ.stackSlots()
			continue // already canonical
		}
		if typ == mtV128 {
			x := f.materializeV128(root)
			f.a.StrQ(SP, f.spillOff(slot), x)
			f.releaseF(x)
			slot += 2
			continue
		}
		if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
			if root.st.typ.isFloat() {
				f.fst(SP, f.spillOff(slot), root.st.reg, true)
			} else {
				f.st64(SP, f.spillOff(slot), root.st.reg) // copy pinned local/global's value; never release
			}
			slot++
			continue
		}
		if root.elemKind() == ekValue && root.st.typ.isFloat() {
			x := f.materializeF(root)
			f.fst(SP, f.spillOff(slot), x, true) // 8B store
			f.releaseF(x)
			slot++
			continue
		}
		r := f.materialize(root)
		f.st64(SP, f.spillOff(slot), r)
		f.release(r)
		slot++
	}
	f.spillFloor = oldFloor
	f.scratchState().tmpTypes = types
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// flushWideStack stages wide or overlapping operand stacks in a disjoint frame
// range before copying them to canonical slots. Existing spilled roots and
// deferred children must survive earlier canonical stores.
func (f *fn) flushWideStack(roots []nodeID, gcRoots []bool) bool {
	const wideFlushSlots = 64

	types := f.scratchState().tmpFlushTypes[:0]
	total := 0
	needsStage := false
	for _, id := range roots {
		root := f.s.node(id)
		typ := rootMachineType(root)
		types = append(types, typ)
		if root.elemKind() == ekValue && root.st.kind == stSlot && root.st.slotIndex() < total ||
			root.isDeferred() && f.flushSpillBefore(root, total) {
			needsStage = true
		}
		total += typ.stackSlots()
	}
	f.scratchState().tmpFlushTypes = types
	if total <= wideFlushSlots && !needsStage {
		return false
	}

	stageBase := f.curSpillSlot()
	if stageBase < total {
		stageBase = total
	}
	stageEnd := stageBase + total
	if stageEnd > f.maxSpill {
		f.maxSpill = stageEnd
	}
	oldFloor := f.spillFloor
	f.spillFloor = stageEnd

	slot := stageBase
	for i, id := range roots {
		root := f.s.node(id)
		if diagnosticsEnabled {
			f.stats.addFlushRoot(root.elemKind() == ekDeferred)
		}
		typ := types[i]
		switch {
		case typ == mtV128:
			x := f.materializeV128(root)
			f.a.StrQ(SP, f.spillOff(slot), x)
			f.releaseF(x)
		case typ.isFloat():
			x := f.materializeF(root)
			f.fst(SP, f.spillOff(slot), x, true)
			f.releaseF(x)
		default:
			r := f.materialize(root)
			f.st64(SP, f.spillOff(slot), r)
			f.release(r)
		}
		slot += typ.stackSlots()
	}
	f.spillFloor = oldFloor

	f.moveSlots(stageBase, 0, total)
	f.setDepthTypesWithGCRoots(types, gcRoots)
	return true
}

func (f *fn) setDepthTypesWithGCRoots(types []machineType, gcRoots []bool) {
	f.s.head.prev, f.s.head.next = sentinelNodeID, sentinelNodeID
	slot := 0
	for i, typ := range types {
		value := f.pushValue(storage{kind: stSlot, typ: typ, aux: uint32(slot)})
		if i < len(gcRoots) {
			value.st.setGCRoot(gcRoots[i])
		}
		slot += typ.stackSlots()
	}
	if slot > f.maxSpill {
		f.maxSpill = slot
	}
	clear(f.regUser[:])
	clear(f.fregUser[:])
	f.pinned = 0
	f.fpinned = 0
	f.s.rewindPending = f.s.cur != 0
}

// blockType decodes a block's parameter and result types, plus the first
// result's machine type (res0; mtNone when resultN == 0).
func (f *fn) blockType(r *wasm.Reader) (params, results, frameTypes []machineType, res0 machineType, err error) {
	b, ok := r.Peek()
	if !ok {
		return nil, nil, nil, mtNone, fmt.Errorf("eof in blocktype")
	}
	if b == 0x40 { // empty
		_, _ = r.Byte()
		return nil, nil, nil, mtNone, nil
	}
	if isValByte(b) {
		_, _ = r.Byte()
		mt := valByteMT(b)
		return nil, nil, nil, mt, nil
	}
	if b == 0x63 || b == 0x64 { // ref null <heaptype> / ref <heaptype>
		_, _ = r.Byte()
		if next, ok := r.Peek(); ok && next == 0x62 { // exact indexed heap prefix
			_, _ = r.Byte()
		}
		if _, e := r.S33(); e != nil {
			return nil, nil, nil, mtNone, e
		}
		return nil, nil, nil, mtI64, nil
	}
	if buildfeatures.MultiValue == 0 {
		return nil, nil, nil, mtNone, fmt.Errorf("multi-value is disabled in this build")
	}
	return f.indexedBlockType(r)
}

// convergeBranchLocals converges pinned-local state for a br/br_if/br_table
// edge into fr's branch target. Function-frame targets (returns) need nothing —
// the locals die — so nothing is emitted, keeping conditional returns free.
func (f *fn) convergeBranchLocals(fr *ctrlFrame) {
	f.publishTemporaryLoopExit(fr)
	if fr.kind == cfFunc || f.frameLocalsDie(fr) {
		return
	}
	if callFreeLoopRegionEnabled && (fr.has(ctrlLoopCallFree) || fr.has(ctrlCallFreeRegion)) {
		return
	}
	f.convergeFrameBranchState(fr)
}

func (f *fn) convergeBrTableCaseLocals(fr *ctrlFrame) {
	f.publishTemporaryLoopExit(fr)
	if fr.kind == cfFunc || f.frameLocalsDie(fr) {
		return
	}
	if callFreeLoopRegionEnabled && (fr.has(ctrlLoopCallFree) || fr.has(ctrlCallFreeRegion)) {
		return
	}
	state := f.frameBranchState(fr)
	registerTarget := fr.kind != cfLoop && !f.moduleEH
	f.convergeEdgeToWithDead(&state, 0, 0, registerTarget, nil)
	f.setFrameBranchState(fr, state)
}

// Blocks inherit the nearest loop or enclosing call-free region. Only leaving a
// loop requires searching for its parent, rather than searching the entire
// control stack at every block.
func (f *fn) inCallFreeLoop() bool {
	return f.innermostLoop != 0 && f.ctrl[f.innermostLoop-1].has(ctrlLoopCallFree)
}

func (f *fn) inCallFreeRegion() bool {
	if f.inCallFreeLoop() {
		return true
	}
	return len(f.ctrl) > 0 && f.ctrl[len(f.ctrl)-1].has(ctrlCallFreeRegion)
}

func (f *fn) popCtrl() {
	last := len(f.ctrl) - 1
	if f.loopLocalParams.depth == uint32(last+1) {
		f.loopLocalParams = loopLocalParamHomes{}
	}
	if f.v6ArrLoopDepth == last+1 {
		f.regMerge = f.v6ArrSavedRegMerge
		f.reserved = f.reserved.remove(f.v6ArrBaseReg).remove(f.v6ArrLenReg)
		if f.v6ArrLocal2 >= 0 {
			f.reserved = f.reserved.remove(f.v6ArrBaseReg2).remove(f.v6ArrLenReg2)
		}
		f.v6ArrLoopDepth = 0
		f.v6ArrLocal = -1
		f.v6ArrBaseReg = regNone
		f.v6ArrLenReg = regNone
		f.v6ArrLocal2 = -1
		f.v6ArrBaseReg2 = regNone
		f.v6ArrLenReg2 = regNone
		f.v6ArrBCEIdxLocal = -1
		f.v6ArrBCE1 = false
		f.v6ArrBCE2 = false
	}
	if f.v6IfGuardDepth == last+1 {
		f.v6IfGuardDepth = 0
	}
	f.v6PendingArrLen = 0
	fr := f.ctrl[last]
	f.ctrl[last] = ctrlFrame{mergeIndex: fr.mergeIndex}
	f.ctrl = f.ctrl[:last]
	if uint32(last+1) != f.innermostLoop {
		return
	}
	f.innermostLoop = 0
	for i := last - 1; i >= 0; i-- {
		if f.ctrl[i].kind == cfLoop {
			f.innermostLoop = uint32(i + 1)
			return
		}
	}
}

// callFreeLoopExit reports whether a branch to frame fi exits a surrounding
// loop whose body contains no operation that can enter native or Go code. Such
// an edge may defer local reconciliation to its taken path: no call on the hot
// fall-through can observe the canonical slots before the loop is exited.
func (f *fn) callFreeLoopExit(fi int) bool {
	if !f.opt(optCallFreeLoopColdExit) {
		return false
	}
	if fi < 0 || fi >= len(f.ctrl) {
		return false
	}
	for i := len(f.ctrl) - 1; i > fi; i-- {
		if f.ctrl[i].kind == cfLoop && f.ctrl[i].has(ctrlLoopCallFree) {
			return true
		}
		if f.ctrl[i].has(ctrlCallFreeRegion) {
			return true
		}
	}
	// A forward br_if inside any loop (targeting a block/if inside or outside
	// the loop) should flush dirty pinned locals on its cold taken edge, never
	// on the hot fall-through path.
	if f.ctrl[fi].kind != cfLoop && f.innermostLoop != 0 {
		return true
	}
	return false
}

// branchJump emits the jump for a branch that targets frame fr.
// Only explicit unconditional source branches supply the following Wasm reader.
func (f *fn) branchJump(fr *ctrlFrame, after ...*wasm.Reader) {
	switch fr.kind {
	case cfLoop:
		if f.unrollScalarPretest(fr, after...) || f.unrollScalarBranches(fr) || f.tryPretestLoopLatch(fr) {
			return
		}
		// Backward unconditional branch to the loop top (imm26, ±128 MiB): emit a B
		// placeholder and patch it immediately since the target is already known.
		f.patchBranch26(f.a.Branch(), fr.controlSite)
	case cfFunc:
		// Result slots are canonical; this taken edge leaves the function.
		var writes regallocWriteMask
		if regallocCheckEnabled {
			writes = f.checkTerminalWrites()
		}
		// The caller already converged the result to slot 0 (fr.height == 0); with
		// the register-return hint the epilogue no longer reloads it, so load it
		// into the return register here so every exit agrees on X0/V0 = result.
		if f.singleRegResult {
			if f.resultFloat {
				f.fld(0, SP, f.spillOff(0), f.resultF64)
			} else {
				f.ld64(X0, SP, f.spillOff(0))
			}
		}
		f.appendReturnSite(f.a.Branch())
		if regallocCheckEnabled {
			f.checkRestoreWrites(writes)
		}
	default:
		f.appendFrameEnd(fr, f.a.Branch(), false)
		fr.set(ctrlEndReachable, true)
	}
}

// condBranchJump emits a single conditional branch (taken when cc holds) to
// frame fr's target — the empty-edge fast path for br_if. It replaces the
// `B.cond(skip) ; B target` double-branch with one instruction and no padding
// NOP, which matters in tight loops where the fall-through NOP would otherwise
// execute every iteration. Returns false (emitting nothing) when it cannot lower
// the edge — a function-frame target (conditional return; the branch carries the
// result load) or a backward loop target out of the conditional branch's imm19
// (±1 MiB) range — so the caller falls back to the guarded double-branch form.
func (f *fn) condBranchJump(fr *ctrlFrame, cc Cond) bool {
	switch fr.kind {
	case cfLoop:
		if f.unrollScalarLatch(fr, cc) || f.unrollScalarLoopGraph(fr, cc) {
			return true
		}
		site := f.a.Bcond(cc)
		if !f.a.PatchBranch19(site, fr.controlSite) {
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rewindProfileEmission(site)
			}
			f.truncateNativeCode(site) // out of imm19 range: undo and let the caller fall back
			return false
		}
		return true
	case cfBlock, cfIf:
		f.appendFrameEnd(fr, f.a.Bcond(cc), true) // patched to the block end (imm19)
		fr.set(ctrlEndReachable, true)
		return true
	}
	return false // cfFunc: the guarded form carries the singleRegResult load
}

// alignLoopHeader uses the policy's loop alignment without padding for a
// cooperative poll that poll-free loops no longer execute. Scoped float loops
// retain their complete fetch boundary when cached constants shorten the body.
func (f *fn) alignLoopHeader() {
	// Materialize any phase debt before choosing this hot loop's address. This
	// preserves the exact alignment decision the unoptimized stream would have
	// made while keeping the deleted instructions off every backedge.
	f.emitPhasePadding()
	loopAlign := f.policy.LoopAlignLog2
	if loopAlign == 0 {
		loopAlign = 4
	}
	scopedFloat := f.nLocals <= pollFreeLoopPhaseMaxLocals && len(f.fconsts) != 0 &&
		f.fconsts[0].loopDepth != 0
	if scopedFloat && loopAlign < 5 {
		// A cached FP constant removes one instruction from the loop body.
		// Put the shortened body on a full fetch boundary instead of preserving
		// the phase chosen for the uncached four-instruction poll.
		loopAlign = 5
	}
	// Check sharing can shorten an earlier initialization loop without changing
	// the instructions of a later hot loop. Give those later headers a full
	// fetch boundary instead of inheriting an arbitrary half-boundary phase.
	if f.affineBoundsLayout && loopAlign < 5 {
		loopAlign = 5
	}
	f.loopSeedSite = 0
	if f.alignCode(loopAlign) >= 4 {
		f.loopSeedSite = f.a.Len()
	}
}

func (f *fn) opBlock(r *wasm.Reader, op byte) error {
	signature := *r
	paramTypes, resultTypes, frameTypes, res0, err := f.blockType(r)
	if err != nil {
		return err
	}
	pN, rN := len(paramTypes), len(resultTypes)
	if frameTypes == nil && res0 != mtNone {
		rN = 1
	}
	kind := cfBlock
	if op == 0x03 {
		kind = cfLoop
	} else if op == 0x04 {
		kind = cfIf
	}
	predicate := uint32(0)
	if kind == cfIf && !f.unreachable && pN == 0 {
		predicate = f.inlineNonzeroPredicate(f.s.back())
	}
	if kind == cfIf && !f.unreachable {
		// Caller operands precede the condition in Wasm evaluation order.
		// Resolve their traps before lowering a possibly trapping condition.
		f.materializePendingTraps()
	}
	if kind == cfIf && !f.unreachable && pN == 0 && rN == 2 {
		if done, err := f.tryColdTupleLoopExit(r, signature, resultTypes); done || err != nil {
			return err
		}
	}
	if buildfeatures.TailCall != 0 && kind == cfIf && !f.unreachable && pN == 0 && rN == 0 {
		if done, err := f.tryInlineColdReturn(r); done || err != nil {
			return err
		}
	}
	if buildfeatures.TailCall != 0 && kind == cfIf && !f.unreachable && pN == 0 {
		if done, err := f.tryTailArgumentSelect(r); done || err != nil {
			return err
		}
	}
	if kind == cfIf && !f.unreachable && pN == 0 && rN == 1 && res0 == mtI32 {
		if done, err := f.tryAffineIfSelect(r); done || err != nil {
			return err
		}
		if done, err := f.trySimpleIfLocalSet(r); done || err != nil {
			return err
		}
	}
	if kind == cfIf && !f.unreachable && pN == 0 && rN == 1 && (res0 == mtI32 || res0 == mtI64) {
		if done, err := f.tryPureIntegerIfSelect(r, res0); done || err != nil {
			return err
		}
	}
	if kind == cfIf && !f.unreachable && f.gcDisableLegacyHandleCast && f.v6LastCmpDepth != 0 {
		if top := f.s.back(); top != nil && f.v6LastCmpDepth == int(f.s.id(top))+1 {
			f.v6IfGuardDepth = len(f.ctrl) + 1
			f.v6IfGuardIdx = f.v6LastCmpIdx
			f.v6IfGuardBound = f.v6LastCmpBound
		}
		f.v6LastCmpDepth = 0
	}
	fr := ctrlFrame{kind: kind, paramN: pN, resultN: rN, controlSite: -1, res0: res0, types: frameTypes}
	if f.gcDisableLegacyHandleCast && kind == cfBlock {
		if depth := len(f.ctrl); depth < len(f.v6IfEntryNullChecked) {
			f.v6BlockEdgeMask &^= uint32(1) << uint(depth)
			f.v6IfEntryNullChecked[depth] = 0
			f.v6IfEntryStructBase[depth] = 0
			f.v6BlockProvenLocal[depth] = 0
			f.v6BlockProvenHeap[depth] = 0
		}
	}
	f.setInlineNonzeroPredicate(predicate)
	if kind == cfLoop && len(f.ctrl) == 1 {
		f.rootLoopRangeLocal, f.rootLoopRangeMinimum, f.rootLoopRangeMaximum = 0, 0, 0
		if !f.unreachable {
			f.prepareRootLoopRange(r)
		}
	}
	if kind == cfLoop {
		var keepNonNull uint64
		if f.gcDisableLegacyHandleCast && !f.unreachable && f.v6NullCheckedLocalMask != 0 {
			keepNonNull = f.v6LoopPreservesNonNull(r, f.v6NullCheckedLocalMask)
		}
		// A loop header is also reached by backedges whose assignment versions
		// are not represented by the current preheader state.
		f.clearLocalValueFacts()
		f.v6NullCheckedLocalMask = keepNonNull
	}

	fr.set(ctrlEntryUnreachable, f.unreachable)
	if (kind == cfIf || kind == cfBlock) && !f.unreachable && f.terminalScalarIf(r, kind, pN, rN) {
		fr.set(ctrlIfLocalsDie, true)
		f.stats.peep("terminal-if-local-stores-elide")
	}

	if f.straightLineBlock(r, kind, pN, rN, res0, signature) {
		fr.controlSite = straightLineBlockSite
	}
	if kind == cfLoop {
		fr.branchN = uint32(pN)
	} else {
		fr.branchN = uint32(rN)
	}
	// Phase 2/3: a block or if producing exactly one result (int → mergeReg, float
	// → mergeFReg) carries that value in a register across all its edges (fall-
	// through, else, br/br_if/br_table, and an if's cond-false passthrough) instead
	// of a frame slot. Excludes loops (params, back-edge) and multi-value.
	fr.set(ctrlRegMerge1, f.regMerge && (kind == cfBlock || kind == cfIf) && rN == 1 && res0 != mtNone && res0 != mtV128)
	fr.set(ctrlCallFreeRegion, callFreeLoopRegionEnabled && kind != cfLoop && f.inCallFreeRegion())
	fr.set(ctrlAcyclicLocalMerge, kind != cfLoop && f.innermostLoop == 0)
	// A bounded block wrapping a call-free loop (or a call-free block inside a
	// function with loops) can retain the same register invariant through its
	// exit. Establish every pin before the region so a preceding call cannot
	// leave a stale register marked live at the merge.
	if callFreeLoopRegionEnabled && kind == cfBlock && !fr.has(ctrlCallFreeRegion) && !f.unreachable && pN == 0 && rN == 0 &&
		f.usesCalls && !f.moduleEH && len(f.customInstructions) == 0 && f.pinSlotMask != 0 && r.BytesLeft() <= 4096 {
		next, ok := r.Peek()
		if ok && (next == 0x03 || (f.hasLoop && r.BytesLeft() <= 1024)) {
			var modified [64]uint16
			sets, hasCall := scanLoopSetLocals(r, f.classifier, modified[:0], nil)
			if sets != nil && !hasCall {
				f.prepareCallFreeLoopEntry()
				fr.set(ctrlCallFreeRegion, true)
				f.stats.peep("callfree-loop-wrapper")
			}
		}
	}

	var recipeFacts loopRecipeFacts
	wideConstContext := wideScopedLoopConstsEnabled && f.nLocals > 64 && f.pinnedLocalMask == 0 && f.fpinnedLocalMask == 0
	wideConstProbe := kind == cfLoop && wideConstContext && f.hasWideScopedConstPrefix(r)
	loopConstCallsPreservePins := false
	if kind == cfLoop && !f.unreachable && ((diagnosticsEnabled && f.stats != nil) || f.usesCalls && (f.pinnedLocalMask != 0 || f.fpinnedLocalMask != 0 || wideConstProbe)) {
		base := len(f.scratchState().loopSetLocals)
		uses, collectConsts := f.scopedLoopConstUses()
		if wideConstContext && !wideConstProbe {
			collectConsts = false
		}
		var collect *scopedLoopConstUses
		if collectConsts {
			if wideConstProbe && f.pinnedLocalMask == 0 && f.fpinnedLocalMask == 0 {
				uses.work = &f.scopedConstWork
			}
			collect = &uses
		}
		setLocals, hasCall := scanLoopSetLocalsFacts(r, f.classifier, f.scratchState().loopSetLocals, collect, &recipeFacts)
		if f.localBase != 0 && setLocals != nil {
			for i := base; i < len(setLocals); i++ {
				absolute := uint64(setLocals[i]) + uint64(f.localBase)
				if absolute > uint64(^uint16(0)) {
					setLocals, hasCall = nil, true
					break
				}
				setLocals[i] = uint16(absolute)
			}
		}
		// An exhausted scan can leave a partial constant mask and no contrary
		// call evidence. A nil set means the loop boundary was never proved.
		pinPreservingCalls := setLocals != nil && hasCall && collect != nil && collect.callsPreservePins
		if collectConsts && (!hasCall || pinPreservingCalls) {
			fr.flags |= ctrlFlags(uses.mask) << 12
			loopConstCallsPreservePins = pinPreservingCalls
		}
		if setLocals != nil {
			f.scratchState().loopSetLocals = setLocals
			cold := f.ensureCtrlMerge(&fr)
			cold.setLoopSet(uint32(base), uint16(len(setLocals)-base))
			callFree := !hasCall && !f.moduleEH && len(f.customInstructions) == 0
			fr.set(ctrlLoopCallFree, callFree)
			if callFree {
				f.stats.peep("callfree-loop")
			}
		}
	}
	if f.unreachable {
		f.pushCtrl(&fr)
		f.releaseCtrlMerge(&fr)
		return nil
	}
	if fr.isStraightLineBlock() {
		fr.set(ctrlRegMerge1, false)
		fr.height = f.depth() - pN
		f.pushCtrl(&fr)
		f.stats.peep("straight-line-block")
		return nil
	}
	if kind == cfIf {
		ifDepth := len(f.ctrl)
		if f.gcDisableLegacyHandleCast && ifDepth < len(f.v6IfEntryNullChecked) {
			f.v6IfEntryNullChecked[ifDepth] = f.v6NullCheckedLocalMask
			f.v6IfEntryNotI31[ifDepth] = f.v6NotI31LocalMask
			f.v6IfEntryStructBase[ifDepth] = 0
			f.v6IfFalseNonNull[ifDepth] = 0
			f.v6IfFalseNotI31[ifDepth] = 0
			f.v6IfElseProvenLocal[ifDepth] = 0
			f.v6IfElseProvenHeap[ifDepth] = 0
		}
		if !fr.has(ctrlCallFreeRegion) {
			f.convergeFrameEntryState(&fr) // header snapshot: else entry / cond-false edge state
		}
		if isFusableCondition(f.s.back()) {
			cond := f.s.back()
			tagLocal, tagThenSub, hasTagThen, tagElseSub, hasTagElse := f.v6CondTagProven(cond)
			nonNullLocal := f.v6CondNonNullLocal(cond, true)
			if falseLocal := f.v6CondNonNullLocal(cond, false); falseLocal >= 0 && falseLocal < 64 && ifDepth < len(f.v6IfFalseNonNull) {
				f.v6IfFalseNonNull[ifDepth] = int8(falseLocal + 1)
			}
			f.flushBelow(cond)
			if f.opt(optZeroBranch) {
				if creg, cOwned, wide, ok := f.condenseSimpleEqzOperand(cond); ok {
					fr.height = f.depth() - pN
					f.setFrameBaseTypes(&fr, f.currentLogicalTypes()[:fr.height])
					f.captureGCFrameShape(&fr)
					if wide {
						fr.controlSite = f.a.Cbnz64(creg)
					} else {
						fr.controlSite = f.a.Cbnz32(creg)
					}
					if cOwned {
						f.release(creg)
					}
					f.stats.peep("zero-branch")
					if f.gcDisableLegacyHandleCast && ifDepth < len(f.v6IfEntryStructBase) {
						f.v6IfEntryStructBase[ifDepth] = f.v6StructBaseLocal
						if hasTagElse && tagLocal != 0 {
							f.v6IfElseProvenLocal[ifDepth] = tagLocal
							f.v6IfElseProvenHeap[ifDepth] = int64(tagElseSub)
						}
					}
					f.pushCtrl(&fr)
					if hasTagThen && tagLocal != 0 {
						f.v6ProvenTypeLocal = tagLocal
						f.v6ProvenTypeHeap = int64(tagThenSub)
						f.v6ProvenTypeNullable = false
						f.v6ProvenTypeExact = true
					}
					return nil
				}
			}
			cc := f.condenseToFlags(cond)
			fr.height = f.depth() - pN
			f.setFrameBaseTypes(&fr, f.currentLogicalTypes()[:fr.height])
			f.captureGCFrameShape(&fr)
			fr.controlSite = f.a.Bcond(invertCond(cc)) // to else/end when false
			if f.gcDisableLegacyHandleCast && ifDepth < len(f.v6IfEntryStructBase) {
				f.v6IfEntryStructBase[ifDepth] = f.v6StructBaseLocal
				if hasTagElse && tagLocal != 0 {
					f.v6IfElseProvenLocal[ifDepth] = tagLocal
					f.v6IfElseProvenHeap[ifDepth] = int64(tagElseSub)
				}
			}
			f.pushCtrl(&fr)
			if nonNullLocal >= 0 {
				f.v6MarkLocalNullChecked(nonNullLocal)
			}
			if hasTagThen && tagLocal != 0 {
				f.v6ProvenTypeLocal = tagLocal
				f.v6ProvenTypeHeap = int64(tagThenSub)
				f.v6ProvenTypeNullable = false
				f.v6ProvenTypeExact = true
			}
			return nil
		}
		var provenLocal int32
		var provenHeap int64
		var provenNullable, provenExact, provenX15 bool
		var directTagElseLocal int32
		var directTagElseHeap int64
		if f.gcDisableLegacyHandleCast && f.v6LastRefTestLocal != 0 && f.s.back() != nil && f.s.id(f.s.back()) == f.v6LastRefTestNode {
			provenLocal = f.v6LastRefTestLocal
			provenHeap = f.v6LastRefTestHeap
			provenNullable = f.v6LastRefTestNullable
			provenExact = f.v6LastRefTestExact
			provenX15 = f.v6LastRefTestX15
		} else if tl, thenSub, hasThen, elseSub, hasElse := f.v6CondTagProven(f.s.back()); tl != 0 {
			if hasThen {
				provenLocal = tl
				provenHeap = int64(thenSub)
				provenNullable = false
				provenExact = true
			}
			if hasElse {
				directTagElseLocal = tl
				directTagElseHeap = int64(elseSub)
			}
		}
		f.v6LastRefTestLocal = 0
		f.v6LastRefTestX15 = false
		creg, cOwned := f.materializeRead(f.popValue()) // the test only reads: a pinned local needs no copy
		fr.height = f.depth() - pN
		f.setFrameBaseTypes(&fr, f.currentLogicalTypes()[:fr.height])
		f.captureGCFrameShape(&fr)
		savedIfBase := 0
		if f.gcDisableLegacyHandleCast && f.depth() == 0 && f.v6StructBaseLocal != 0 && creg != X15 && !f.pinnedLocalMask.has(X15) {
			savedIfBase = f.v6StructBaseLocal
		}
		f.flush()
		if savedIfBase != 0 {
			f.v6StructBaseLocal = savedIfBase
		}
		if f.opt(optZeroBranch) {
			fr.controlSite = f.a.Cbz32(creg) // false edge; flags are dead at this control edge
			f.stats.peep("zero-branch")
		} else {
			f.a.CmpImm32(creg, 0) // CMP creg, #0 — sets NZCV (no x86 test/flag side effect)
			fr.controlSite = f.a.Bcond(condE)
		}
		if cOwned {
			f.release(creg)
		}
		if f.gcDisableLegacyHandleCast && ifDepth < len(f.v6IfEntryStructBase) {
			f.v6IfEntryStructBase[ifDepth] = f.v6StructBaseLocal
			if directTagElseLocal != 0 {
				f.v6IfElseProvenLocal[ifDepth] = directTagElseLocal
				f.v6IfElseProvenHeap[ifDepth] = directTagElseHeap
			}
		}
		if provenLocal != 0 {
			f.v6ProvenTypeLocal = provenLocal
			f.v6ProvenTypeHeap = provenHeap
			f.v6ProvenTypeNullable = provenNullable
			f.v6ProvenTypeExact = provenExact
			if !provenNullable {
				f.v6MarkLocalNullChecked(int(provenLocal - 1))
			}
			if provenHeap == -20 && !provenNullable && provenLocal <= 64 && ifDepth < len(f.v6IfFalseNotI31) {
				f.v6IfFalseNotI31[ifDepth] = int8(provenLocal)
			}
			if provenX15 && !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID {
				f.v6StructBaseLocal = int(provenLocal)
				f.v6StructBaseStackID = nilNodeID
			}
		}
	} else {
		fr.height = f.depth() - pN
		f.setFrameBaseTypes(&fr, f.currentLogicalTypes()[:fr.height])
		f.captureGCFrameShape(&fr)
		savedFreshNursery := f.v6FreshNurseryLocalMask
		if kind == cfLoop {
			if homes, afterBindings, ok := f.planLoopLocalParams(r, &fr, signature); ok {
				f.materializePendingTraps()
				f.bindLoopLocalParams(homes, pN)
				f.flush()
				if err := r.JumpTo(afterBindings); err != nil {
					return err
				}
				if savedFreshNursery != 0 && f.gcDisableLegacyHandleCast && !f.loopInterruptible() {
					f.v6FreshNurseryLocalMask = f.v6PreserveFreshNurseryAcrossLoop(r, savedFreshNursery)
				}
				if f.gcDisableLegacyHandleCast && f.gcArrayHelpers && f.v6ArrLoopDepth == 0 && rN == 0 {
					f.tryHoistV6LoopArray(r)
				}
				f.alignLoopHeader()
				fr.controlSite = f.a.Len()
				if f.loopInterruptible() {
					f.emitInterruptCheck(true)
				}
				fr.set(ctrlLoopCallFree, true)
				f.pushCtrl(&fr)
				homes.depth = uint32(len(f.ctrl))
				f.loopLocalParams = homes
				f.stats.peep("loop-local-params")
				return nil
			}
			if fr.has(ctrlLoopCallFree) && callFreeLoopEntryEnabled {
				// Keep live pins in registers and reload only memory-resident ones.
				// With no call in the body, every backedge preserves that state.
				f.prepareCallFreeLoopEntry()
			} else if f.gcDisableLegacyHandleCast && !f.moduleEH && registerOnlyMergeEnabled && !f.v6LoopHasWasmCall(r) {
				// v6 GC ops (struct.new/get/set, array.new/get/set) stay in registers
				// on the 99.95% fast path; keep loop headers in lsReg so modified
				// pinned locals don't write-through to stack on every iteration.
				f.prepareCallFreeLoopEntry()
				f.convergeFrameBranchState(&fr) // records the all-lsReg target
			} else {
				// Calling loops keep callee-saved pins in registers (lsReg) and
				// demote caller-saved pins to lsMem so backedges never reload
				// unused or call-clobbered caller-saved locals on every iteration.
				f.prepareCallingLoopEntry()
				f.convergeFrameBranchState(&fr)
			}
		}
		f.flush()
		if kind == cfLoop {
			f.settleByteBoundsPhase()
			if pN == 0 && rN == 0 {
				if !f.gcStructHelpers && !f.gcArrayHelpers && (!recipeFacts.complete || recipeFacts.hasAndOrPopcnt) && f.emitPopcountLoopSummary(r) {
					fr.controlSite = f.a.Len()
					f.pushCtrl(&fr)
					return nil
				}
				if f.gcArrayHelpers && recipeFacts.mayHaveEffect(shared.SourceGC) {
					f.emitGCArrayCopyPrefix(r)
				}
				f.emitPureReduce(r)
				if f.loopMemory {
					if !recipeFacts.complete {
						_, _ = scanLoopSetLocalsFacts(r, f.classifier, nil, nil, &recipeFacts)
					}
					// These prerequisites are shared by all dot-loop vector recipes.
					// Byte reduction has a separate policy and keeps its original order.
					vectorRecipes := f.opt(optDotLoopVector) && !f.loopInterruptible() && !f.moduleEH &&
						f.localBase == 0 && len(f.customInstructions) == 0 && !f.memoryAddr64(0) && !f.threadedMemory0
					if vectorRecipes && (!recipeFacts.complete || recipeFacts.anyLoads) {
						f.emitMaxSumLoop(r)
					}
					if !recipeFacts.complete || recipeFacts.anyLoads {
						f.emitByteReduceLoop(r)
					}
					if vectorRecipes {
						if !recipeFacts.complete || recipeFacts.anyLoads {
							f.emitDotLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.loads >= 6 && recipeFacts.stores >= 2 {
							f.emitMinPlusLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.hasFloatMem {
							f.emitFloatMapLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.anyLoads {
							f.emitIntegerLoadMap(r)
						}
						if !recipeFacts.complete || recipeFacts.anyStores {
							f.emitIntegerWordMap(r)
						}
						if !recipeFacts.complete || (recipeFacts.hasXor && recipeFacts.hasByteMem) {
							f.emitByteXorMaskLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.anyStores {
							f.emitConstFillLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.hasFloatMem {
							f.emitFloatDotLoop(r)
						}
						if !recipeFacts.complete || (recipeFacts.anyLoads && recipeFacts.anyStores) {
							f.emitMinPlusBranchLoop(r)
						}
						if !recipeFacts.complete || recipeFacts.signedShift {
							f.emitAbsReduceLoop(r)
						}
					}
				}
			}
			if f.gcDisableLegacyHandleCast && (f.gcArrayHelpers || f.gcStructHelpers) && pN == 0 && rN == 0 {
				if f.tryEmitV6ArrayVecLoop(r, &fr) {
					return nil
				}
			}
			if savedFreshNursery != 0 && f.gcDisableLegacyHandleCast && !f.loopInterruptible() {
				f.v6FreshNurseryLocalMask = f.v6PreserveFreshNurseryAcrossLoop(r, savedFreshNursery)
			}
			if f.gcDisableLegacyHandleCast && f.gcArrayHelpers && f.v6ArrLoopDepth == 0 && rN == 0 {
				f.tryHoistV6LoopArray(r)
			}
			if f.gcDisableLegacyHandleCast && f.gcStructHelpers && (f.v6ArrLoopDepth == 0 || f.v6ArrLocal2 < 0) && f.v6AllocLoopDepth == 0 && rN == 0 && !f.moduleEH {
				f.tryHoistV6LoopAlloc(r)
			}
			f.beginLoopLocalLease(r, &fr)
			f.preloadScopedLoopConsts(&fr, loopConstCallsPreservePins)
			f.preloadScopedFloatConsts(r)
			if !f.alignCountedLoopBody(r, &fr) {
				f.alignLoopHeader()
			}
			fr.controlSite = f.a.Len()
			if f.loopInterruptible() {
				f.emitInterruptCheck(true)
			}
		}
	}
	f.pushCtrl(&fr)
	return nil
}

func (f *fn) markEHReferenceResults(fr *ctrlFrame) {
	eh := f.frameEH(fr)
	if eh == nil {
		return
	}
	e := f.s.back()
	for i := fr.resultN - 1; i >= 0; i-- {
		if i < ehMaxPayloadWords+1 && eh.refResults&(1<<i) != 0 {
			e.st.setEHRoot(true)
		}
		e = f.s.prev(e)
	}
}

func (f *fn) opEnd(r *wasm.Reader) error {
	last := len(f.ctrl) - 1
	fr := f.ctrl[last]
	err := f.opEndInner(r, last, fr)
	postV6NonNull := f.v6NullCheckedLocalMask
	postProvenLocal := f.v6ProvenTypeLocal
	postProvenHeap := f.v6ProvenTypeHeap
	postProvenNullable := f.v6ProvenTypeNullable
	postProvenExact := f.v6ProvenTypeExact
	if fr.has(ctrlLoopConstScope) {
		f.releaseScopedLoopConsts(uint8(fr.flags >> 12))
	}
	if fr.kind == cfLoop {
		f.releaseScopedFloatConsts(last + 1)
	}
	if fr.kind != cfFunc {
		f.clearLocalValueFacts()
		if postV6NonNull != 0 && (fr.kind == cfIf || fr.kind == cfBlock) && !fr.has(ctrlEntryUnreachable) {
			f.v6NullCheckedLocalMask = postV6NonNull
		}
		if postProvenLocal != 0 && (fr.kind == cfIf || fr.kind == cfBlock) && !fr.has(ctrlEntryUnreachable) {
			f.v6ProvenTypeLocal = postProvenLocal
			f.v6ProvenTypeHeap = postProvenHeap
			f.v6ProvenTypeNullable = postProvenNullable
			f.v6ProvenTypeExact = postProvenExact
		}
	}
	return err
}

func (f *fn) opEndInner(r *wasm.Reader, last int, fr ctrlFrame) error {
	if fr.kind == cfLoop && f.linearSumLoopDepth == uint16(last+1) {
		f.linearSumLoop = 0
		f.linearSumLoopDepth = 0
	}
	branchState := f.frameBranchState(&fr)
	entryState := f.frameEntryState(&fr)
	baseGCRoots := f.frameBaseGCRoots(&fr)
	paramGCRoots := f.frameParamGCRoots(&fr)
	resultGCRoots := f.frameResultGCRoots(&fr)
	firstEnd, secondEnd, ends := f.frameEndSites(&fr)
	coldEdges := f.frameColdEdges(&fr)
	// ctrl backing is reused across functions. Clear the popped slot so its
	// variable-sized type and loop-analysis slices do not stay live in scratch.
	f.popCtrl()

	if fr.isInlineTupleFallthrough() {
		f.releaseCtrlMerge(&fr)
		f.releaseFrameBaseTypes(&fr)
		if firstEnd != 0 || secondEnd != 0 || len(ends) != 0 || len(coldEdges) != 0 || !f.unreachable && f.depth() != fr.height+fr.resultN {
			return fmt.Errorf("arm64: inline tuple fallthrough boundary mismatch")
		}
		return nil
	}

	if fr.isStraightLineBlock() {
		f.releaseCtrlMerge(&fr)
		// A private inlined callee can trap or diverge without reaching this
		// block's end. Its isolated controls supply no caller fallthrough edge.
		if f.unreachable {
			return nil
		}
		if f.depth() != fr.height+fr.resultN {
			return fmt.Errorf("straight-line block stack height mismatch")
		}
		return nil
	}

	if fr.kind == cfFunc {
		if !f.unreachable {
			if f.singleRegResult {
				f.placeSingleResult() // fall-through return: result straight to X0/V0
			} else if f.directPairResult {
				f.placeDirectIntegerPair()
			} else {
				f.flush() // results land in slots [0, resultN)
			}
		}
		if len(coldEdges) != 0 {
			skip := -1
			if !f.unreachable {
				skip = f.a.Branch()
			}
			for i := range coldEdges {
				f.patchBranch19(coldEdges[i].site, f.a.Len())
				f.a.B = append(f.a.B, coldEdges[i].code...)
				f.branchJump(&fr) // branch from the cold edge to the shared epilogue
			}
			if skip != -1 {
				f.patchBranch26(skip, f.a.Len())
			}
		}
		return nil
	}

	if fr.isColdTupleLoopExit() && !f.unreachable {
		return fmt.Errorf("arm64: cold tuple loop continuation unexpectedly falls through")
	}
	fallthroughReachable := !f.unreachable
	if fallthroughReachable {
		f.recordGCBranchResults(&fr, fr.resultN)
		resultGCRoots = f.frameResultGCRoots(&fr)
		if fr.kind != cfLoop && !fr.has(ctrlCallFreeRegion) && !f.frameLocalsDie(&fr) {
			// Merge edge: converge to the end's recorded state (or fix it).
			// A loop end is NOT a merge — br edges target the loop TOP — so the
			// fall-through's state simply flows out.
			deadGP, deadFP := f.planForwardMergeDeadLocals(r, branchState, packedLocStates{})
			var preferredEntry *packedLocStates
			if fr.kind == cfIf && !fr.has(ctrlHasElse|ctrlEntryUnreachable) {
				preferredEntry = &entryState
			}
			f.convergeFrameBranchStateWithDead(&fr, deadGP, deadFP, preferredEntry)
			branchState = f.frameBranchState(&fr)
		}
		if fr.has(ctrlRegMerge1) {
			f.reconcileMerge1(&fr) // result → mergeReg, operands below → slots
		} else {
			f.flush() // results at [height, height+resultN)
		}
	}
	// An if without else: the cond-false path reaches end with params == results.
	if fr.kind == cfIf && !fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable) {
		for i := 0; i < len(paramGCRoots) && i < fr.resultN; i++ {
			if paramGCRoots[i] {
				f.setFrameResultGCRoot(&fr, i)
			}
		}
		resultGCRoots = f.frameResultGCRoots(&fr)
		// The cond-false edge arrives in the header-snapshot state; if then-side
		// edges fixed a stronger end state (or a regMerge1 passthrough needs its
		// value in mergeReg), a stub on this edge converges it. The then
		// fall-through jumps over the stub.
		deadGP, deadFP := f.planForwardMergeDeadLocals(r, branchState, entryState)
		needLocals := false
		if f.usesCalls && !branchState.empty() && !entryState.empty() {
			for m := f.pinSlotMask; m != 0; m &= m - 1 {
				slot := bits.TrailingZeros64(m)
				x := int(f.pinnedLocals[slot])
				d := f.locals[x]
				target, source := branchState.get(slot), entryState.get(slot)
				if source == lsReg && target != lsReg {
					needLocals = true
					break
				}
				if (target != lsStackReg && target != lsReg) || source != lsMem {
					continue
				}
				dead := deadGP.has(d.reg)
				if d.isFloat {
					dead = deadFP.has(d.reg)
				}
				if !dead {
					needLocals = true
					break
				}
			}
		}
		skip := -1
		if (fr.has(ctrlRegMerge1) || needLocals) && fallthroughReachable {
			skip = f.a.Branch()
		}
		f.patchBranch19(fr.controlSite, f.a.Len()) // the false edge is a B.cond (imm19)
		if fr.has(ctrlRegMerge1) {
			slot := slotsOfTypes(f.frameBaseTypes(&fr))
			if fr.res0.isFloat() {
				f.fld(mergeFReg, SP, f.spillOff(slot), fr.res0 == mtF64) // passthrough → mergeFReg
			} else {
				f.ld64(f.frameMergeGPReg(&fr), SP, f.spillOff(slot)) // passthrough value → mergeReg
			}
		}
		// Converge the cond-false edge from the header snapshot into the end state
		// (records it when this is the only end edge).
		if fr.has(ctrlCallFreeRegion) {
			f.markPinnedLocalsDirty()
		} else {
			f.setLocalsState(entryState)
			f.convergeFrameBranchStateWithDead(&fr, deadGP, deadFP, nil)
			branchState = f.frameBranchState(&fr)
		}
		if skip != -1 {
			f.patchBranch26(skip, f.a.Len()) // the skip is an unconditional B (imm26)
		}
		fr.set(ctrlEndReachable, true)
	}
	if fr.kind == cfLoop && len(coldEdges) != 0 {
		skip := -1
		if fallthroughReachable {
			skip = f.a.Branch()
		}
		for i := range coldEdges {
			f.patchBranch19(coldEdges[i].site, f.a.Len())
			f.a.B = append(f.a.B, coldEdges[i].code...)
			f.patchBranch26(f.a.Branch(), fr.controlSite)
		}
		if skip != -1 {
			f.patchBranch26(skip, f.a.Len())
		}
	}
	// Emit deferred cold br_if edges immediately before this frame's target. A
	// hinted false path therefore falls through at its source; only the unlikely
	// true edge reaches these fragments. Each fragment branches to the target
	// below along with ordinary forward edges.
	if fr.kind != cfLoop && len(coldEdges) != 0 {
		// A normal fall-through must not execute a cold reconciliation fragment.
		// Its skip and every cold-edge jump converge at the target below.
		skip := -1
		if fallthroughReachable {
			skip = f.a.Branch()
		}
		for i := range coldEdges {
			f.patchBranch19(coldEdges[i].site, f.a.Len())
			f.a.B = append(f.a.B, coldEdges[i].code...)
			f.appendFrameEnd(&fr, f.a.Branch(), false)
			firstEnd, secondEnd, ends = f.frameEndSites(&fr)
			fr.set(ctrlEndReachable, true)
		}
		if skip != -1 {
			f.patchBranch26(skip, f.a.Len())
		}
	}
	f.patchFrameEndSites(firstEnd, secondEnd, ends)
	endReachable := fallthroughReachable || fr.has(ctrlEndReachable)
	f.unreachable = !endReachable
	if endReachable {
		if fr.kind != cfLoop {
			if fr.isColdTupleLoopExit() {
				for m := f.pinSlotMask; m != 0; m &= m - 1 {
					slot := bits.TrailingZeros64(m)
					x := int(f.pinnedLocals[slot])
					f.locals[x].state = entryState.get(slot)
				}
			} else if fr.has(ctrlCallFreeRegion) {
				f.markPinnedLocalsDirty()
			} else {
				f.setLocalsState(branchState) // merge: what every edge guaranteed
			}
		}
		if fr.has(ctrlRegMerge1) {
			// Every reaching edge left the result in the merge register (int→mergeReg,
			// float→mergeFReg) and the operands below in canonical slots [0, height).
			f.setDepthTypesWithGCRoots(f.frameBaseTypes(&fr), baseGCRoots)
			var result *elem
			if fr.res0.isFloat() {
				result = f.pushFReg(mergeFReg, fr.res0)
			} else {
				result = f.pushReg(f.frameMergeGPReg(&fr), fr.res0)
			}
			if len(resultGCRoots) != 0 {
				result.st.setGCRoot(resultGCRoots[0])
			}
		} else {
			f.setDepthTypesWithGCRoots(f.frameDepthTypesForFrame(&fr, false), frameGCRootFlags(baseGCRoots, resultGCRoots))
		}
		if buildfeatures.ExceptionHandling != 0 {
			f.markEHReferenceResults(&fr)
		}
	}
	if buildfeatures.ExceptionHandling != 0 && fr.kind == cfTry && !fr.has(ctrlEntryUnreachable) {
		recordOff := f.ehRecordOff(int(f.ensureFrameEH(&fr).recordIndex))
		if endReachable {
			f.restorePreviousEHHandler(recordOff)
		}
		skip := -1
		if endReachable {
			skip = f.a.Branch()
		}
		f.emitEHHandler(&fr)
		if skip != -1 {
			f.patchBranch26(skip, f.a.Len())
		}
		f.ehTryDepth--
	}
	if f.gcDisableLegacyHandleCast && fr.kind == cfIf && !fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable) &&
		firstEnd == 0 && secondEnd == 0 && len(ends) == 0 && len(coldEdges) == 0 &&
		last < len(f.v6IfEntryNullChecked) {
		if !fallthroughReachable {
			f.v6NullCheckedLocalMask = f.v6IfEntryNullChecked[last]
			f.v6StructBaseLocal = f.v6IfEntryStructBase[last]
			if f.v6IfFalseNonNull[last] > 0 {
				f.v6MarkLocalNullChecked(int(f.v6IfFalseNonNull[last] - 1))
			}
			if f.v6IfElseProvenLocal[last] != 0 {
				f.v6ProvenTypeLocal = f.v6IfElseProvenLocal[last]
				f.v6ProvenTypeHeap = f.v6IfElseProvenHeap[last]
				f.v6ProvenTypeNullable = false
				f.v6ProvenTypeExact = true
			}
		} else {
			f.v6NullCheckedLocalMask &= f.v6IfEntryNullChecked[last]
			if f.v6StructBaseLocal != f.v6IfEntryStructBase[last] {
				f.v6StructBaseLocal = 0
			}
		}
	} else if f.gcDisableLegacyHandleCast && fr.kind == cfIf && fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable) &&
		secondEnd == 0 && len(ends) == 0 && len(coldEdges) == 0 &&
		(firstEnd == 0 || !f.v6IfThenUnreachable[last]) && last < len(f.v6IfEntryNullChecked) {
		if !f.v6IfThenUnreachable[last] && fallthroughReachable {
			f.v6NullCheckedLocalMask &= f.v6IfThenEndNullChecked[last]
		} else if !f.v6IfThenUnreachable[last] && !fallthroughReachable {
			f.v6NullCheckedLocalMask = f.v6IfThenEndNullChecked[last]
		}
		// else if thenUnreachable && fallthroughReachable: keep else's f.v6NullCheckedLocalMask
	} else if f.gcDisableLegacyHandleCast && fr.kind == cfBlock && !fr.has(ctrlEntryUnreachable) && last < len(f.v6IfEntryNullChecked) {
		if f.v6BlockEdgeMask&(uint32(1)<<uint(last)) != 0 {
			if !fallthroughReachable {
				f.v6NullCheckedLocalMask = f.v6IfEntryNullChecked[last]
				f.v6StructBaseLocal = f.v6IfEntryStructBase[last]
				if f.v6BlockProvenLocal[last] != 0 {
					f.v6ProvenTypeLocal = f.v6BlockProvenLocal[last]
					f.v6ProvenTypeHeap = f.v6BlockProvenHeap[last]
					f.v6ProvenTypeNullable = false
					f.v6ProvenTypeExact = true
				}
			} else {
				f.v6NullCheckedLocalMask &= f.v6IfEntryNullChecked[last]
				if f.v6StructBaseLocal != f.v6IfEntryStructBase[last] {
					f.v6StructBaseLocal = 0
				}
				if f.v6ProvenTypeLocal != f.v6BlockProvenLocal[last] || f.v6ProvenTypeHeap != f.v6BlockProvenHeap[last] {
					f.v6ProvenTypeLocal = 0
				}
			}
		} else if !fallthroughReachable {
			f.v6NullCheckedLocalMask = 0
			f.v6StructBaseLocal = 0
			f.v6ProvenTypeLocal = 0
		}
	} else {
		f.v6NullCheckedLocalMask = 0
		f.v6StructBaseLocal = 0
		f.v6ProvenTypeLocal = 0
	}
	f.v6StructBase2Local = 0
	f.v6NotI31LocalMask = 0
	if f.v6AllocLoopDepth == last+1 {
		if !f.unreachable {
			f.flushV6HoistedAllocPtr()
		}
		f.reserved = f.reserved.remove(X12).remove(X13)
		if f.v6AllocLoopHasHdr {
			f.reserved = f.reserved.remove(X8)
			f.v6AllocLoopHasHdr = false
		}
		f.v6AllocLoopDepth = 0
	}
	f.finishDotLoop(last + 1)
	f.finishByteReduceLoop(last + 1)
	f.finishPureReduce(last + 1)
	f.finishLoopLocalLease(last + 1)
	f.releaseCtrlMerge(&fr)
	f.freeEndsBuf(ends)
	f.releaseFrameBaseTypes(&fr)
	return nil
}

// branchHandlerRecord identifies the outermost installed try exited by an edge.
// Handler records form a dense depth-indexed prefix. A target retains the prefix
// it had at entry (including itself for a try target, whose end pops it). The
// packed depth avoids rescanning arbitrarily deep non-try control nests. The top
// frame also excludes the already-popped record while emitting a catch route.
func (f *fn) branchHandlerRecord(fi int) int {
	if f.ehTryDepth != 0 && f.ctrl[fi].ehDepth < f.ctrl[len(f.ctrl)-1].ehDepth {
		return int(f.ctrl[fi].ehDepth)
	}
	return -1
}

// Emit only on the taken edge, alongside its value/local reconciliation.
func (f *fn) restoreBranchHandlers(fi int) {
	if buildfeatures.ExceptionHandling == 0 {
		return
	}
	if record := f.branchHandlerRecord(fi); record >= 0 {
		f.restorePreviousEHHandler(f.ehRecordOff(record))
	}
}

// branchToFrame emits an unconditional branch edge to control frame fi: converge
// pinned locals, flush operands, move the branched values into the frame's
// canonical slots (or merge register), and jump. Shared by opBr's unconditional
// path and opReturn's inlined-callee routing. The caller sets f.unreachable.
func (f *fn) branchToFrame(fi int, after ...*wasm.Reader) {
	fr := &f.ctrl[fi]
	if f.loopLocalParams.depth == uint32(fi+1) {
		f.materializePendingTraps()
		f.bindLoopLocalParams(f.loopLocalParams, fr.paramN)
		f.flush()
		f.branchJump(fr, after...)
		f.stats.peep("loop-local-params-edge")
		return
	}
	f.convergeBranchLocals(fr)
	a, d := fr.branchArity(), f.depth()
	if fr.has(ctrlRegMerge1) && d > 0 && f.s.back() != nil && !fr.res0.isFloat() {
		f.recordGCBranchResults(fr, 1)
		top := f.popValue()
		r, owned := f.materializeRead(top)
		mreg := f.frameMergeGPReg(fr)
		if r != mreg {
			f.a.MovReg64(mreg, r)
		}
		if owned {
			f.release(r)
		}
		f.pinned = f.pinned.add(mreg)
		f.flush()
		f.pinned = f.pinned.remove(mreg)
	} else {
		f.flush()
		if fr.has(ctrlRegMerge1) {
			f.branchEdgeToMerge1(fr, d)
		} else {
			f.moveBranchValues(fr, d, a)
		}
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr, after...)
}

func (f *fn) opBr(r *wasm.Reader, conditional bool) error {
	return f.opBrWithArithmeticFlags(r, conditional, -1)
}

func (f *fn) opBrWithArithmeticFlags(r *wasm.Reader, conditional bool, arithmeticAt int) error {
	if f.unreachable {
		if conditional {
			// still need to consume nothing extra; label follows
		}
		_, err := r.U32() // label
		return err
	}
	// Fuse `<compare> br_if L` into CMP + conditional jump. (Local convergence is
	// per-target and happens after the label frame is resolved.)
	if conditional && isFusableCondition(f.s.back()) {
		top := f.s.back()
		nonNullLocal := f.v6CondNonNullLocal(top, false)
		idx, err := r.U32()
		if err != nil {
			return err
		}
		if done, err := f.brIfSimpleEqz(r, top, idx); done || err != nil {
			if err == nil && nonNullLocal >= 0 {
				f.v6MarkLocalNullChecked(nonNullLocal)
			}
			return err
		}
		err = f.brIfFused(top, idx)
		if err == nil && nonNullLocal >= 0 {
			f.v6MarkLocalNullChecked(nonNullLocal)
		}
		return err
	}
	var creg Reg
	cOwned := false
	if conditional {
		creg, cOwned = f.materializeRead(f.popValue()) // the test only reads
	}
	idx, err := r.U32()
	if err != nil {
		return err
	}
	fi := f.sourceLabelFrame(idx)
	if fi < 0 {
		return errBadLabel
	}
	if !conditional {
		f.branchToFrame(fi, r)
		f.unreachable = true
		return nil
	}
	fr := &f.ctrl[fi]
	reconcileMark := f.a.Len()
	canDefer := f.callFreeLoopExit(fi)
	var saved packedLocStates
	if canDefer {
		saved, canDefer = f.snapshotLocalStates()
	}
	f.convergeBranchLocals(fr)
	var coldEdgeCode []byte
	if canDefer && f.a.Len() != reconcileMark {
		coldEdgeCode = append(coldEdgeCode, f.a.B[reconcileMark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(reconcileMark)
		}
		f.truncateNativeCode(reconcileMark)
		f.restoreLocalStates(saved)
	}
	if f.conditionalBoundsEligible() {
		defer f.restoreConditionalBounds(f.conditionalBoundsSnapshot(-1))
	}
	a, d := fr.branchArity(), f.depth()
	f.flush()
	testAt := f.a.Len()
	if !f.reuseArithmeticZeroFlags(arithmeticAt, creg) {
		f.a.CmpImm32(creg, 0) // retained when the arithmetic flags cannot be reused
	}
	if cOwned {
		f.release(creg)
	}
	// Emit the value-move edge first and measure it. The edge
	// helpers emit only straight-line, position-independent LDR/STR/MOV — no
	// branches or PC-relative ops — so the bytes can be relocated freely below.
	mark := f.a.Len()
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, a)
	}
	f.restoreBranchHandlers(fi)
	if len(coldEdgeCode) != 0 {
		coldEdgeCode = append(coldEdgeCode, f.a.B[mark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(mark)
		}
		f.truncateNativeCode(mark)
		site := f.a.Bcond(condNE)
		f.appendFrameColdEdge(fr, coldEdge{site: site, code: coldEdgeCode})
		fr.set(ctrlEndReachable, true)
		f.stats.peep("callfree-loop-exit-cold")
		return nil
	}
	if f.a.Len() == mark {
		// Preserve the normal-mode unroller's first choice. Only a remaining
		// explicit CMP can be removed; an arithmetic-flags consumer keeps its
		// established path and needs no extra branch instruction.
		normalZero := normalZeroBranchEnabled && !f.policy.CompactNative && mark-testAt == 4 && fr.kind == cfLoop
		if f.opt(optZeroBranch) && (f.policy.CompactNative || normalZero) {
			if normalZero && f.opt(optBranchFold) && fr.kind == cfLoop && f.unrollScalarLatch(fr, condNE) {
				return nil
			}
			if normalZero {
				// Keep following function entry phases unchanged. This replaces
				// the removed hot CMP with one word in the unreachable tail.
				f.phasePadWords++
				f.stats.peep("normal-zero-branch")
			}
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rewindProfileEmission(testAt)
			}
			f.truncateNativeCode(testAt)
			if f.opt(optBranchFold) && f.zeroBranchJump(fr, creg) {
				f.stats.peep("zero-branch")
				return nil
			}
			over := f.a.Cbz32(creg)
			f.branchJump(fr)
			f.patchBranch19(over, f.a.Len())
			f.stats.peep("zero-branch")
			return nil
		}
		// Empty edge: one conditional branch straight to the target (taken when the
		// condition holds, != 0), with no skip branch and no padding NOP.
		if f.opt(optBranchFold) && f.condBranchJump(fr, condNE) {
			return nil
		}
		// Fold disabled / unsupported target / out of range: guarded form (edge empty).
		over := f.a.Bcond(condE)
		f.branchJump(fr)
		f.patchBranch19(over, f.a.Len())
		return nil
	}
	if f.branchHintUnlikely {
		// Emit the edge into a temporary assembler. It contains only the
		// position-independent local/value reconciliation bytes; its final jump
		// is emitted when the target frame closes.
		edge := append([]byte(nil), f.a.B[mark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(mark)
		}
		f.truncateNativeCode(mark)
		site := f.a.Bcond(condNE)
		f.appendFrameColdEdge(fr, coldEdge{site: site, code: edge})
		return nil
	}
	// Non-empty edge: the edge is already emitted at [mark:]; insert the skip guard
	// before it by relocating the (position-independent) edge bytes up one word.
	f.scratchState().edgeScratch = append(f.scratchState().edgeScratch[:0], f.a.B[mark:]...)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rewindProfileEmission(mark)
	}
	f.truncateNativeCode(mark)
	over := f.a.Bcond(condE) // skip the edge when the condition is false (== 0)
	f.a.B = append(f.a.B, f.scratchState().edgeScratch...)
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len()) // `over` is a B.cond (imm19)
	return nil
}
