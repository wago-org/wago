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
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/nativeabi"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"math/bits"
	"runtime"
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
func (f *zT1Body) tryCountedLoopLatch(r *wasm.Reader, x int) (bool, error) {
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

func (f *zT1Body) frameEH(fr *ctrlFrame) *ctrlFrameEH {
	if extra := f.ctrlExtra(fr); extra != nil {
		return extra.eh
	}
	return nil
}

func (f *zT1Body) ctrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
	if fr.mergeIndex == 0 {
		return nil
	}
	return &f.scratchState().ctrlMerges[fr.mergeIndex-1]
}

func (f *zT1Body) ensureCtrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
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

func (f *zT1Body) ctrlExtra(fr *ctrlFrame) *ctrlFrameMergeExtra {
	merge := f.ctrlMerge(fr)
	if merge == nil || merge.extraIndex == 0 {
		return nil
	}
	return &f.scratchState().ctrlExtras[merge.extraIndex-1]
}

func (f *zT1Body) releaseCtrlMerge(fr *ctrlFrame) {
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
func (f *zT1Body) pushCtrl(fr *ctrlFrame) {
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

func (f *zT1Body) frameBranchState(fr *ctrlFrame) packedLocStates {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.branchState
	}
	return packedLocStates{}
}

func (f *zT1Body) frameEntryState(fr *ctrlFrame) packedLocStates {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.entryState
	}
	return packedLocStates{}
}

func (f *zT1Body) setFrameBranchState(fr *ctrlFrame, state packedLocStates) {
	if !state.empty() {
		f.ensureCtrlMerge(fr).branchState = state
	}
}

func (f *zT1Body) frameBaseGCRoots(fr *ctrlFrame) []bool {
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

func (f *zT1Body) setFrameBaseTypes(fr *ctrlFrame, types []machineType) {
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

func (f *zT1Body) frameBaseTypes(fr *ctrlFrame) []machineType {
	if fr.has(ctrlColdBaseTypes) {
		return fr.types[:fr.baseTypeCount()]
	}
	start := fr.baseTypeStart()
	return f.scratchState().functionResultTypeArena[start : start+fr.baseTypeCount()]
}

func (f *zT1Body) releaseFrameBaseTypes(fr *ctrlFrame) {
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

func (f *zT1Body) appendFrameEnd(fr *ctrlFrame, site int, conditional bool) {
	if fr.kind == cfLoop {
		panic("arm64: forward end site on loop frame")
	}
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

func (f *zT1Body) frameEndSites(fr *ctrlFrame) (uint32, uint32, []uint32) {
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

func (f *zT1Body) patchFrameEndSites(first, second uint32, overflow []uint32) {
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

func (f *zT1Body) patchFrameEndSite(packed uint32) {
	conditional := packed&frameEndConditional != 0
	site := int(packed&^frameEndConditional) - 1
	if conditional {
		f.patchBranch19(site, f.a.Len())
	} else {
		f.patchBranch26(site, f.a.Len())
	}
}

func (f *zT1Body) frameParamGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasParamGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN {
		return roots.flags[fr.height : fr.height+fr.paramN]
	}
	return nil
}

func (f *zT1Body) frameResultGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasResultGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN+fr.resultN {
		start := fr.height + fr.paramN
		return roots.flags[start : start+fr.resultN]
	}
	return nil
}

func (f *zT1Body) frameColdEdges(fr *ctrlFrame) []coldEdge {
	if extra := f.ctrlExtra(fr); extra != nil {
		return extra.coldEdges
	}
	return nil
}

// A register-only join inside a loop can move a rare arm's spills onto every
// backedge by forgetting clean slot guarantees. Keep canonical loop-contained
// targets; acyclic targets can retain registers without that repeated cost.
func (f *zT1Body) registerOnlyMergeFor(fr *ctrlFrame) bool {
	if registerOnlyMergeEnabled && !f.moduleEH && f.gcDisableLegacyHandleCast {
		return true
	}
	return registerOnlyMergeEnabled && !f.moduleEH && (!registerMergeLoopLimitEnabled || fr.kind != cfLoop && fr.has(ctrlAcyclicLocalMerge))
}

func (f *zT1Body) convergeFrameBranchState(fr *ctrlFrame) {
	state := f.frameBranchState(fr)
	f.convergeEdgeToWithDead(&state, 0, 0, f.registerOnlyMergeFor(fr), nil)
	f.setFrameBranchState(fr, state)
}

func (f *zT1Body) convergeFrameBranchStateWithDead(fr *ctrlFrame, deadGP, deadFP regMask, preferredEntry *packedLocStates) {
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
func (f *zT1Body) depth() int {
	n := 0
	for cur := f.s.prev(f.s.head); cur != f.s.head; cur = f.s.prev(f.s.baseOfValentBlock(cur)) {
		n++
	}
	return n
}

// rootsBottomToTop returns the logical operands in bottom-to-top order.
// The returned scratch slice is valid only until the next helper using f.scratchState().tmpRoots.
func (f *zT1Fn) rootsBottomToTop() []nodeID {
	roots := f.scratchState().tmpRoots[:0]
	for id := f.s.head.prev; id != sentinelNodeID; {
		roots = append(roots, id)
		id = f.s.baseOfValentBlock(f.s.node(id)).prev
	}
	for l, r := 0, len(roots)-1; l < r; l, r = l+1, r-1 {
		roots[l], roots[r] = roots[r], roots[l]
	}
	f.scratchState().tmpRoots = roots
	return roots
}

func (f *zT1Body) logicalTypes(roots []nodeID) []machineType {
	types := f.scratchState().tmpTypes[:0]
	for _, id := range roots {
		root := f.s.node(id)
		types = append(types, rootMachineType(root))
	}
	f.scratchState().tmpTypes = types
	return types
}

func (f *zT1Body) currentLogicalTypes() []machineType { return f.logicalTypes(f.rootsBottomToTop()) }

func (f *zT1Body) captureGCFrameShape(fr *ctrlFrame) {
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

func (f *zT1Body) recordGCBranchResults(fr *ctrlFrame, n int) {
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

func frameGCRootFlags(base, suffix []bool, baseLen int) []bool {
	if len(base)+len(suffix) == 0 {
		return nil
	}
	prefixLen := len(base)
	if len(suffix) > 0 && baseLen > prefixLen {
		prefixLen = baseLen
	}
	flags := make([]bool, prefixLen+len(suffix))
	copy(flags, base)
	copy(flags[prefixLen:], suffix)
	return flags
}

func (f *zT1Body) moveBranchValues(fr *ctrlFrame, d, a int) {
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

func (f *zT1Body) frameDepthTypesForFrame(fr *ctrlFrame, parameters bool) []machineType {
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
func (f *zT1Body) flush() {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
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
		if root.elemKind() == ekValue && root.st.kind == stFPSpill {
			f.fst(SP, f.spillOff(slot), root.st.reg, true)
			f.releaseF(root.st.reg)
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
func (f *zT1Body) flushWideStack(roots []nodeID, gcRoots []bool) bool {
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

func (f *zT1Body) setDepthTypesWithGCRoots(types []machineType, gcRoots []bool) {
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
func (f *zT1Body) blockType(r *wasm.Reader) (params, results, frameTypes []machineType, res0 machineType, err error) {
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
func (f *zT1Body) convergeBranchLocals(fr *ctrlFrame) {
	if fr.kind == cfFunc || f.frameLocalsDie(fr) {
		return
	}
	if callFreeLoopRegionEnabled && (fr.has(ctrlLoopCallFree) || fr.has(ctrlCallFreeRegion)) {
		return
	}
	f.convergeFrameBranchState(fr)
}

func (f *zT1Body) convergeBrTableCaseLocals(fr *ctrlFrame) {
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
func (f *zT1Body) inCallFreeLoop() bool {
	return f.innermostLoop != 0 && f.ctrl[f.innermostLoop-1].has(ctrlLoopCallFree)
}

func (f *zT1Body) inCallFreeRegion() bool {
	if f.inCallFreeLoop() {
		return true
	}
	return len(f.ctrl) > 0 && f.ctrl[len(f.ctrl)-1].has(ctrlCallFreeRegion)
}

func (f *zT1Body) popCtrl() {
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
func (f *zT1Body) callFreeLoopExit(fi int) bool {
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
func (f *zT1Body) branchJump(fr *ctrlFrame, after ...*wasm.Reader) {
	switch fr.kind {
	case cfLoop:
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
func (f *zT1Body) condBranchJump(fr *ctrlFrame, cc Cond) bool {
	switch fr.kind {
	case cfLoop:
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
func (f *zT1Body) alignLoopHeader() {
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

func (f *zT1Body) opBlock(r *wasm.Reader, op byte) error {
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
	if kind == cfIf && !f.unreachable {
		// Caller operands precede the condition in Wasm evaluation order.
		// Resolve their traps before lowering a possibly trapping condition.
		f.materializePendingTraps()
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
	if kind == cfLoop && len(f.ctrl) == 1 {
		f.rootLoopRangeLocal, f.rootLoopRangeMinimum, f.rootLoopRangeMaximum = 0, 0, 0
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
	if !f.coldLarge && kind == cfIf && !f.unreachable && f.terminalScalarIf(r, pN, rN) {
		fr.set(ctrlIfLocalsDie, true)
		f.stats.peep("terminal-if-local-stores-elide")
	}

	if !f.coldLarge && f.straightLineBlock(r, kind, pN, rN, res0, signature) {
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
	if !f.coldLarge && callFreeLoopRegionEnabled && kind == cfBlock && !fr.has(ctrlCallFreeRegion) && !f.unreachable && pN == 0 && rN == 0 &&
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
	wideConstContext := !f.coldLarge && wideScopedLoopConstsEnabled && f.nLocals > 64 && f.pinnedLocalMask == 0 && f.fpinnedLocalMask == 0
	wideConstProbe := kind == cfLoop && wideConstContext && f.hasWideScopedConstPrefix(r)
	loopConstCallsPreservePins := false
	if !f.coldLarge && kind == cfLoop && !f.unreachable && ((diagnosticsEnabled && f.stats != nil) || f.usesCalls && (f.pinnedLocalMask != 0 || f.fpinnedLocalMask != 0 || wideConstProbe)) {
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
		}
		if !fr.has(ctrlCallFreeRegion) {
			f.convergeFrameEntryState(&fr) // header snapshot: else entry / cond-false edge state
		}
		if isFusableCondition(f.s.back()) {
			cond := f.s.back()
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
					}
					f.pushCtrl(&fr)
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
			}
			f.pushCtrl(&fr)
			if nonNullLocal >= 0 {
				f.v6MarkLocalNullChecked(nonNullLocal)
			}
			return nil
		}
		var provenLocal int32
		var provenHeap int64
		var provenNullable, provenExact, provenX15 bool
		if f.gcDisableLegacyHandleCast && f.v6LastRefTestLocal != 0 && f.s.back() != nil && f.s.id(f.s.back()) == f.v6LastRefTestNode {
			provenLocal = f.v6LastRefTestLocal
			provenHeap = f.v6LastRefTestHeap
			provenNullable = f.v6LastRefTestNullable
			provenExact = f.v6LastRefTestExact
			provenX15 = f.v6LastRefTestX15 && f.depth() == 1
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
			if provenX15 && creg != X15 && !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID {
				f.v6StructBaseLocal = int(provenLocal)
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
				if f.gcArrayHelpers && recipeFacts.mayHaveEffect(shared.SourceGC) {
					f.emitGCArrayCopyPrefix(r)
				}
			}
			if savedFreshNursery != 0 && f.gcDisableLegacyHandleCast && !f.loopInterruptible() {
				f.v6FreshNurseryLocalMask = f.v6PreserveFreshNurseryAcrossLoop(r, savedFreshNursery)
			}
			if f.gcDisableLegacyHandleCast && f.gcArrayHelpers && f.v6ArrLoopDepth == 0 && rN == 0 {
				f.tryHoistV6LoopArray(r)
			}
			if f.gcDisableLegacyHandleCast && f.gcStructHelpers && (f.v6ArrLoopDepth == 0 || f.v6ArrLocal2 < 0) && f.v6AllocLoopDepth == 0 && rN == 0 && !f.moduleEH && !f.loopInterruptible() {
				f.tryHoistV6LoopAlloc(r)
			}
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

func (f *zT1Body) markEHReferenceResults(fr *ctrlFrame) {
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

func (f *zT1Body) opEnd(r *wasm.Reader) error {
	last := len(f.ctrl) - 1
	fr := f.ctrl[last]
	err := f.opEndInner(r, last, fr)
	postV6NonNull := f.v6NullCheckedLocalMask
	if fr.has(ctrlLoopConstScope) {
		f.releaseScopedLoopConsts(uint8(fr.flags >> 12))
	}
	if fr.kind == cfLoop {
		f.releaseScopedFloatConsts(last + 1)
	}
	if fr.kind != cfFunc {
		f.clearLocalValueFacts()
		if postV6NonNull != 0 && fr.kind == cfIf && !fr.has(ctrlEntryUnreachable) {
			f.v6NullCheckedLocalMask = postV6NonNull
		}
	}
	return err
}

func (f *zT1Body) opEndInner(r *wasm.Reader, last int, fr ctrlFrame) error {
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
			if fr.has(ctrlCallFreeRegion) {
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
			f.setDepthTypesWithGCRoots(f.frameDepthTypesForFrame(&fr, false), frameGCRootFlags(baseGCRoots, resultGCRoots, fr.height))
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
		} else {
			f.v6NullCheckedLocalMask &= f.v6IfEntryNullChecked[last]
			if f.v6StructBaseLocal != f.v6IfEntryStructBase[last] {
				f.v6StructBaseLocal = 0
			}
		}
	} else if f.gcDisableLegacyHandleCast && fr.kind == cfIf && fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable) &&
		secondEnd == 0 && len(ends) == 0 && len(coldEdges) == 0 &&
		last < len(f.v6IfEntryNullChecked) && (firstEnd == 0 || !f.v6IfThenUnreachable[last]) {
		if !f.v6IfThenUnreachable[last] && fallthroughReachable {
			f.v6NullCheckedLocalMask &= f.v6IfThenEndNullChecked[last]
		} else if !f.v6IfThenUnreachable[last] && !fallthroughReachable {
			f.v6NullCheckedLocalMask = f.v6IfThenEndNullChecked[last]
		}
		// else if thenUnreachable && fallthroughReachable: keep else's f.v6NullCheckedLocalMask
		f.v6StructBaseLocal = 0
		f.v6ProvenTypeLocal = 0
	} else {
		f.v6NullCheckedLocalMask = 0
		f.v6StructBaseLocal = 0
		f.v6ProvenTypeLocal = 0
	}
	if fr.has(ctrlRegMerge1) && !fr.res0.isFloat() && f.frameMergeGPReg(&fr) == X15 {
		f.v6StructBaseLocal = 0
	}
	f.v6ProvenTypeLocal = 0
	f.v6LastRefTestX15 = false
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
func (f *zT1Body) branchHandlerRecord(fi int) int {
	if f.ehTryDepth != 0 && f.ctrl[fi].ehDepth < f.ctrl[len(f.ctrl)-1].ehDepth {
		return int(f.ctrl[fi].ehDepth)
	}
	return -1
}

// Emit only on the taken edge, alongside its value/local reconciliation.
func (f *zT1Body) restoreBranchHandlers(fi int) {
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
func (f *zT1Body) branchToFrame(fi int, after ...*wasm.Reader) {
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
		top := f.s.back()
		f.flushBelow(top)
		f.condenseInto(top, f.frameMergeGPReg(fr))
		f.erase(top)
		f.v6StructBaseLocal = 0
		f.v6LastRefTestX15 = false
		f.v6FreshNurseryLocalMask = 0
		f.v6FreshNurseryStackID = nilNodeID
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

func (f *zT1Body) opBr(r *wasm.Reader, conditional bool) error {
	return f.opBrWithArithmeticFlags(r, conditional, -1)
}

func (f *zT1Body) opBrWithArithmeticFlags(r *wasm.Reader, conditional bool, arithmeticAt int) error {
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
	fi := len(f.ctrl) - 1 - int(idx)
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
	f.a.CmpImm32(creg, 0)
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

// A fused countdown backedge targets the body after the zero-trip CBZ, rather
// than the test itself. Align that actual target. Restrict the entry to a
// resident integer pin with no reconciliation code before the zero test.
func (f *zT1Body) alignCountedLoopBody(r *wasm.Reader, loop *ctrlFrame) bool {
	if !f.opt(optCountedLoopBodyAlign) || !f.opt(optCountedLoopLatch) || !f.opt(optZeroBranch) ||
		f.loopInterruptible() || f.inlineDepth != 0 || f.nLocals > pollFreeLoopPhaseMaxLocals || f.depth() != 0 ||
		loop.paramN != 0 || loop.resultN != 0 || len(f.ctrl) == 0 {
		return false
	}
	outer := &f.ctrl[len(f.ctrl)-1]
	if outer.kind != cfBlock || outer.branchArity() != 0 || f.usesCalls && (!loop.has(ctrlLoopCallFree) || !outer.has(ctrlCallFreeRegion)) {
		return false
	}
	copy := *r
	op, err := copy.Byte()
	if err != nil || op != 0x20 {
		return false
	}
	index, err := copy.U32()
	if err != nil || int(index) >= len(f.localType) || f.localType[index] != mtI32 {
		return false
	}
	_, floating, pinned := f.pinReg(int(index))
	if !pinned || floating {
		return false
	}
	op, err = copy.Byte()
	if err != nil || op != 0x45 {
		return false
	}
	op, err = copy.Byte()
	if err != nil || op != 0x0d {
		return false
	}
	label, err := copy.U32()
	if err != nil || label != 1 {
		return false
	}
	if !f.countedLoopBodyHasLatch(copy, int(index)) {
		return false
	}
	f.emitPhasePadding()
	alignment := f.policy.LoopAlignLog2
	if alignment < 5 {
		alignment = 5
	}
	padding := alignmentPadding(f.a.Len()+4, alignment)
	for range padding / 4 {
		f.a.Nop()
	}
	f.stats.peep("counted-loop-body-align")
	return true
}

func (f *zT1Body) planLoopLocalParams(r *wasm.Reader, fr *ctrlFrame, signature wasm.Reader) (loopLocalParamHomes, int, bool) {
	var homes loopLocalParamHomes
	if !f.opt(optLoopLocalParams) || profileEnabled || f.makesCalls || f.usesCalls ||
		f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 ||
		len(f.intervalLast) != 0 || f.loopLocalParams.depth != 0 ||
		f.policy.CompactNative || fr.kind != cfLoop || fr.paramN < 1 || fr.paramN > len(homes.local) || f.depth() < fr.paramN ||
		f.stats != nil && f.stats.RecordSources {
		return homes, 0, false
	}
	index, err := signature.I64()
	if err != nil || index < 0 || uint64(index) > uint64(^uint32(0)) {
		return homes, 0, false
	}
	ft, ok := f.m.TypeFunc(uint32(index))
	if !ok || !sigIsIntOnly(ft) {
		return homes, 0, false
	}
	peek := *r
	for i := 0; i < fr.paramN; i++ {
		op, err := peek.Byte()
		if err != nil || op != 0x21 {
			return homes, 0, false
		}
		x, err := peek.U32()
		absolute := uint64(x) + uint64(f.localBase)
		if err != nil || absolute > 65535 || absolute >= uint64(len(f.localType)) || f.localType[absolute] != mtOf(ft.Params[fr.paramN-1-i]) {
			return homes, 0, false
		}
		_, isFloat, pinned := f.pinReg(int(absolute))
		if !pinned || isFloat {
			return homes, 0, false
		}
		for _, previous := range homes.local[:i] {
			if previous == uint16(absolute) {
				return homes, 0, false
			}
		}
		homes.local[i] = uint16(absolute)
	}
	afterBindings := peek.Offset()
	depth := 0
	sawBackedge := false
	var imm wasm.InstructionImmediate
	for n := 0; n < 128 && peek.Offset()-afterBindings < 512; n++ {
		op, err := peek.Byte()
		if err != nil {
			return homes, 0, false
		}
		if op == 0x0b {
			if depth == 0 {
				return homes, afterBindings, sawBackedge
			}
			depth--
			continue
		}
		// Calls, nested loops, memory, globals, EH, references and tables keep
		// canonical transfers. Conditional backedges need a taken-edge plan.
		if !(op == 0x01 || op == 0x02 || op == 0x04 || op == 0x05 || op == 0x0c || op == 0x0d ||
			op >= 0x1a && op <= 0x1c || op >= 0x20 && op <= 0x22 || op >= 0x41 && op <= 0xc4) ||
			f.classifier.ClassifyInto(&peek, op, &imm) != nil {
			return homes, 0, false
		}
		if (op == 0x0c || op == 0x0d) && imm.Index == uint32(depth) {
			if op == 0x0d {
				return homes, 0, false
			}
			sawBackedge = true
		}
		if op == 0x02 || op == 0x04 {
			if depth == 8 {
				return homes, 0, false
			}
			depth++
		}
	}
	return homes, 0, false
}

func (f *zT1Body) newScalarLoopMetadataBudget() scalarLoopMetadataBudget {
	return scalarLoopMetadataBudget{remaining: scalarLoopMetadataLimit, stats: f.stats}
}

func (b *scalarLoopMetadataBudget) take(n int) bool {
	if n > b.remaining {
		b.stats.peep("scalar-loop-metadata-limit")
		return false
	}
	b.remaining -= n
	return true
}

func (f *zT1Body) straightLineBlock(r *wasm.Reader, kind ctrlKind, params, results int, result machineType, signature wasm.Reader) bool {
	if !f.opt(optStraightLineBlock) || kind != cfBlock || f.unreachable || params > 8 || results > 1 ||
		(results != 0 && result != mtI32 && result != mtI64 && result != mtF32 && result != mtF64 && result != mtV128) ||
		f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 {
		return false
	}
	// Parameterized blocks use a type index. Admit integer-only signatures;
	// machine types alone cannot distinguish i64 from a reference carrier.
	if params != 0 {
		index, err := signature.I64()
		if err != nil || index < 0 || uint64(index) > uint64(^uint32(0)) {
			return false
		}
		ft, ok := f.m.TypeFunc(uint32(index))
		if !ok {
			return false
		}
		for _, typ := range ft.Params {
			if typ != wasm.I32 && typ != wasm.I64 {
				return false
			}
		}
		for _, typ := range ft.Results {
			if typ != wasm.I32 && typ != wasm.I64 {
				return false
			}
		}
	}
	return shared.IsFallthroughBlock(r, &f.classifier, nil, nestedFallthroughIfEnabled)
}

func (fr *ctrlFrame) isStraightLineBlock() bool {
	return fr.kind == cfBlock && fr.controlSite == straightLineBlockSite
}

func (f *zT1Body) frameLocalsDie(fr *ctrlFrame) bool {
	return fr.kind == cfIf && fr.has(ctrlIfLocalsDie)
}

// The new block-prefix family retains scalar FP/vector initialization: removing
// it broadly regressed recursive floating code. Type filtering happens only
// when this prefix first encounters a definition. The mask is scan scratch,
// never retained in function hints, operand nodes, or local hotness scores.
func (s *byteBodyScanner) blockEntryLocalEligible(index uint32) bool {
	if s.m == nil {
		// Untyped raw-scanner tests collect source facts without target policy.
		return index < 64
	}
	if !s.entryBlockTypesReady {
		s.entryBlockTypesReady = true
		function := int(s.selfIdx) - s.m.ImportedFuncCount()
		sig, ok := s.m.FuncSignature(s.selfIdx)
		if !ok || function < 0 || function >= len(s.m.Code) {
			return false
		}
		local := len(sig.Params)
		for i, run := range s.m.Code[function].Locals.Runs {
			// Zero-count declarations must not permit an unbounded type walk.
			if i >= 64 || local >= 64 {
				break
			}
			end := min(64, local+int(run.Count))
			if run.Type == wasm.I32 || run.Type == wasm.I64 {
				for x := local; x < end; x++ {
					s.entryBlockGP |= uint64(1) << x
				}
			}
			local = end
		}
	}
	return index < 64 && s.entryBlockGP&(uint64(1)<<index) != 0
}

// Capture only a direct Wasm i32 constant or AND mask before normal index
// materialization. Every operand still executes, including pending traps.
// No range fact survives a local assignment or control join.
func (f *zT1Body) branchIndexUpperBound(e *elem) (uint32, bool) {
	if e.st.typ != mtI32 {
		return 0, false
	}
	if e.elemKind() == ekValue && e.st.kind == stConst {
		return uint32(e.st.cval), true
	}
	if !e.isDeferred() || e.deferredOp() != opAnd {
		return 0, false
	}
	for _, id := range [...]nodeID{e.child0ID(), e.child1ID()} {
		child := f.s.node(id)
		if child.elemKind() == ekValue && child.st.kind == stConst && child.st.typ == mtI32 {
			return uint32(child.st.cval), true
		}
	}
	return 0, false
}

// A uniform executable vector needs no offset load: every entry is one B.
// Restrict the first cover to the existing small unique-table cohort, avoiding
// duplicate-heavy edge-list growth and any branch-value/handler setup.
func (f *zT1Body) canBranchVector(labels []uint32, def uint32) bool {
	if !f.opt(optBrTableBranchVector) || f.compactNative() || f.usesCalls || f.moduleEH || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() || len(labels) < brTableJumpMin || !brTableSmallLabelsUnique(labels) {
		return false
	}
	for _, label := range labels {
		if !f.branchVectorTarget(label) {
			return false
		}
	}
	return f.branchVectorTarget(def)
}

func (f *zT1Body) branchVectorTarget(label uint32) bool {
	if uint64(label) >= uint64(len(f.ctrl)) {
		return false
	}
	fr := &f.ctrl[len(f.ctrl)-1-int(label)]
	return fr.kind != cfFunc && fr.branchArity() == 0 && !fr.has(ctrlRegMerge1)
}

func (f *zT1Body) emitBranchVector(labels []uint32, def uint32, index Reg, inRange bool, emitCase func(uint32)) {
	defaultSite := -1
	if inRange {
		f.stats.peep("bounded-branch-index")
	} else {
		f.a.CmpImm32(index, uint32(len(labels))) // bounded unique cohort is <=32.
		defaultSite = f.a.Bcond(condAE)
	}
	adr := f.a.Adr(X16)
	f.recordPCRelative(adr)
	// W-index extension consumes exactly the Wasm i32, even with dirty high bits.
	if !f.a.AddExtUXTWShift(X17, X16, index, 2) {
		panic("invalid branch-vector scale")
	}
	f.a.Br(X17)
	// Keep the default nearby, independent of the selected table entry.
	if defaultSite >= 0 {
		f.patchBranch19(defaultSite, f.a.Len())
	}
	emitCase(def)
	start := f.a.Len()
	f.a.PatchAdr(adr, start)
	for _, label := range labels {
		emitCase(label)
	}
	// Indirect entry slots must remain exactly four bytes apart. Mark them
	// opaque so later size-stable peepholes cannot rewrite their entry points.
	f.recordOpaqueData(start, f.a.Len())
	f.stats.peep("br-table-jump")
	f.stats.peep("br-table-branch-vector")
	f.unreachable = true
}

// A small number of contiguous equal-target runs needs no table, indirect
// dispatch or index scratch. Admission finishes before emitting any code.
func (f *zT1Body) tryBranchTableRuns(labels []uint32, def uint32, index Reg, emitCase func(uint32)) bool {
	if !brTableRunsEnabled || !f.opt(optBranchFold) || f.compactNative() || f.usesCalls || f.moduleEH || len(f.customInstructions) != 0 || f.tracksGCFrameRoots() || len(labels) < 8 || len(labels) > 256 {
		return false
	}
	var runs [3]struct {
		end   int
		label uint32
	}
	n := 0
	for i, label := range labels {
		if i == 0 || label != labels[i-1] {
			if n == len(runs) {
				return false
			}
			fr := &f.ctrl[len(f.ctrl)-1-int(label)]
			if (fr.kind != cfBlock && fr.kind != cfIf) || fr.branchArity() != 0 || fr.has(ctrlRegMerge1) {
				return false
			}
			runs[n].label = label
			n++
		}
		runs[n-1].end = i + 1
	}
	// Compare chains for ordinary small or fragmented tables retain their policy.
	if len(labels) < 2*n {
		return false
	}
	for _, run := range runs[:n] {
		// A trailing default run and all out-of-range indexes share the default.
		if run.end == len(labels) && run.label == def {
			break
		}
		f.a.CmpImm32(index, uint32(run.end))
		fr := &f.ctrl[len(f.ctrl)-1-int(run.label)]
		f.convergeBranchLocals(fr)
		f.condBranchJump(fr, condB)
	}
	emitCase(def)
	f.stats.peep("br-table-runs")
	f.unreachable = true
	return true
}

func coldLoopMove64(word uint32) (Reg, Reg, bool) {
	return Reg(word & 31), Reg(word >> 16 & 31), word&0xffe0ffe0 == 0xaa0003e0
}

func (m *ctrlFrameMerge) setLoopSet(start uint32, count uint16) {
	m.loopSetStart = start
	m.loopSetMeta = m.loopSetMeta&countedLoopCounterMask | uint32(count) | loopSetKnownBit
}

func (f *zT1Body) ensureCtrlExtra(fr *ctrlFrame) *ctrlFrameMergeExtra {
	merge := f.ensureCtrlMerge(fr)
	sc := f.scratchState()
	if merge.extraIndex != 0 {
		return &sc.ctrlExtras[merge.extraIndex-1]
	}
	if sc.ctrlExtraFree != 0 {
		merge.extraIndex = sc.ctrlExtraFree
		extra := &sc.ctrlExtras[merge.extraIndex-1]
		sc.ctrlExtraFree = extra.nextFree
		*extra = ctrlFrameMergeExtra{}
	} else {
		sc.ctrlExtras = append(sc.ctrlExtras, ctrlFrameMergeExtra{})
		merge.extraIndex = uint32(len(sc.ctrlExtras))
	}
	return &sc.ctrlExtras[merge.extraIndex-1]
}

func (f *zT1Body) setFrameEntryState(fr *ctrlFrame, state packedLocStates) {
	if !state.empty() {
		f.ensureCtrlMerge(fr).entryState = state
	}
}

func (fr *ctrlFrame) appendParameterTypes(dst []machineType) []machineType {
	start := 0
	if fr.has(ctrlColdBaseTypes) {
		start = fr.baseTypeCount()
	}
	return append(dst, fr.types[start:start+fr.paramN]...)
}

func (f *zT1Body) appendFrameColdEdge(fr *ctrlFrame, edge coldEdge) {
	cold := f.ensureCtrlExtra(fr)
	cold.coldEdges = append(cold.coldEdges, edge)
}

func (f *zT1Body) convergeFrameEntryState(fr *ctrlFrame) {
	if f.frameLocalsDie(fr) {
		state := f.packLocalStates()
		f.ensureCtrlMerge(fr).entryState = state
		return
	}
	state := f.frameEntryState(fr)
	f.convergeEdgeToWithDead(&state, 0, 0, f.registerOnlyMergeFor(fr), nil)
	f.setFrameEntryState(fr, state)
}

func slotOfLogicalTypes(types []machineType, logical int) int {
	if logical < 0 || logical > len(types) {
		panic("arm64: logical stack index out of range")
	}
	return slotsOfTypes(types[:logical])
}

// flushSpillBefore finds existing deferred inputs that an earlier canonical
// store would overwrite. New spills are separately protected by spillFloor.
// Existing maxDeferDepth bounds this walk to maxDeferDepth+1 simultaneous calls
// including the leaf, the same trees already traversed by materialization.
func (f *zT1Body) flushSpillBefore(root *elem, destination int) bool {
	if root == nil || destination == 0 {
		return false
	}
	if root.elemKind() == ekValue {
		return root.st.kind == stSlot && root.st.slotIndex() < destination
	}
	return root.isDeferred() &&
		(f.flushSpillBefore(f.s.arg0(root), destination) || f.flushSpillBefore(f.s.arg1(root), destination))
}

// setDepth consumes the top operands while preserving the exact machine types
// (and therefore slot widths) of the l values below them.
func (f *zT1Body) setDepth(l int) {
	roots := f.rootsBottomToTop()
	if l < 0 || l > len(roots) {
		panic("arm64: invalid operand depth")
	}
	types := f.scratchState().tmpTypes[:0]
	var gcRoots []bool
	if f.tracksGCFrameRoots() {
		gcRoots = f.scratchState().tmpGCRoots[:0]
	}
	for _, id := range roots[:l] {
		root := f.s.node(id)
		types = append(types, root.st.typ)
		if gcRoots != nil {
			gcRoots = append(gcRoots, root.elemKind() == ekValue && root.st.hasGCRoot())
		}
	}
	f.scratchState().tmpTypes = types
	if gcRoots != nil {
		f.scratchState().tmpGCRoots = gcRoots
	}
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// rewindOperandsAtBoundary runs only at top-level bytecode boundaries. The
// previous instruction has returned, so detached operands cannot survive in
// callers. Reuse arena slots only when the remaining live schedule and its
// child links and register owners fit in the initial chunk.
func (f *zT1Body) rewindOperandsAtBoundary() {
	s := f.s
	s.rewindPending = false
	if f.guardedNonzeroDivisor != nilNodeID || f.pinned != 0 || f.fpinned != 0 ||
		f.inlineDepth != 0 || len(f.customInstructions) != 0 ||
		f.v6NonNullStackID != nilNodeID || f.v6FreshNurseryStackID != nilNodeID ||
		f.v6LastRefTestLocal != 0 || f.v6LastCmpDepth != 0 {
		return
	}
	// Copy only the live physical schedule. Deferred children must belong to
	// that schedule, and the first chunk must hold the entire compacted set.
	var live [32]elem
	var oldIDs [32]nodeID
	n := 0
	for id := s.head.next; id != sentinelNodeID; {
		if n == len(live) || n+1 >= cap(s.first) {
			return
		}
		node := s.node(id)
		if node.elemKind() != ekValue && node.elemKind() != ekDeferred || node.st.typ == mtCustom {
			return
		}
		if (profileEnabled || regallocCheckEnabled) && (node.elemKind() != ekValue || node.st.kind != stSlot) {
			return
		}
		live[n], oldIDs[n] = *node, id
		n++
		id = node.next
	}
	remap := func(id nodeID) (nodeID, bool) {
		if id == nilNodeID {
			return nilNodeID, true
		}
		for i := 0; i < n; i++ {
			if oldIDs[i] == id {
				return nodeID(i + 2), true
			}
		}
		return nilNodeID, false
	}
	// Register owners are arena IDs too. Validate all mappings before moving
	// anything so a detached or otherwise unknown owner leaves the old arena
	// and allocator state untouched.
	var regs, fregs [32]nodeID
	for i := range f.regUser {
		var ok bool
		if regs[i], ok = remap(f.regUser[i]); !ok {
			return
		}
		if fregs[i], ok = remap(f.fregUser[i]); !ok {
			return
		}
	}
	for i := 0; i < n; i++ {
		if live[i].isDeferred() {
			left, ok := remap(live[i].child0ID())
			if !ok {
				return
			}
			right, ok := remap(live[i].child1ID())
			if !ok {
				return
			}
			live[i].setChildren(left, right)
		}
		live[i].prev = nodeID(i + 1)
		live[i].next = nodeID(i + 3)
	}
	if n != 0 {
		live[n-1].next = sentinelNodeID
	}
	pending, peak := s.pendingDeferred, s.maxPending
	previousEnd := 0
	if runtime.GOOS == "linux" {
		previousEnd = s.activeOperandMappingEnd()
	}
	s.initSentinel()
	s.pendingDeferred, s.maxPending = pending, peak
	if n != 0 {
		s.first = append(s.first, live[:n]...)
		s.head = &s.first[0]
		s.head.next, s.head.prev = 2, nodeID(n+1)
	}
	f.regUser, f.fregUser = regs, fregs
	if previousEnd != 0 {
		s.releaseOperandPages(previousEnd)
	}
}

// moveSlots copies n canonical slots from [fromBase, fromBase+n) to
// [toBase, toBase+n). Uses reserved backend scratch X17 so live allocatable GP
// registers (such as X0 holding a branch condition or table index) survive.
func (f *zT1Body) moveSlots(fromBase, toBase, n int) {
	if regallocCheckEnabled {
		done := f.checkBeginSlots(fromBase, toBase, n)
		defer done()
	}

	if fromBase == toBase {
		return
	}
	for i := 0; i < n; i++ {
		f.ld64(X17, SP, f.spillOff(fromBase+i))
		f.st64(SP, f.spillOff(toBase+i), X17)
	}
}

func isValByte(b byte) bool {
	switch b {
	case 0x7F, 0x7E, 0x7D, 0x7C, 0x7B:
		return true
	}
	return b >= 0x69 && b <= 0x74
}

// valByteMT maps a value-type byte to its machine type.
func valByteMT(b byte) machineType {
	switch b {
	case 0x7F:
		return mtI32
	case 0x7E:
		return mtI64
	case 0x7D:
		return mtF32
	case 0x7C:
		return mtF64
	case 0x7B:
		return mtV128
	case 0x69, 0x6A, 0x6B, 0x6C, 0x6D, 0x6E, 0x6F, 0x70, 0x71, 0x72, 0x73, 0x74:
		return mtI64
	}
	return mtNone
}

// placeSingleResult produces the single result value (top of the operand stack)
// directly in the return register — X0 (int) or V0 (float) — the WARP target
// hint for returns, skipping the flush-to-slot + epilogue-reload round trip. Only
// used when f.singleRegResult holds.
func (f *zT1Body) placeSingleResult() {
	f.invalidateGlobalsCache()
	e := f.s.back()
	if f.resultFloat {
		x := f.materializeF(e)
		if x != 0 {
			// The source is materialized; only the terminal result move may
			// reuse body-cache registers. Other emitted arms keep their masks.
			var writes regallocWriteMask
			if regallocCheckEnabled {
				writes = f.checkTerminalWrites()
			}
			f.a.FmovReg(0, x, f.resultF64) // -> V0
			if regallocCheckEnabled {
				f.checkRestoreWrites(writes)
			}
		}
		f.releaseF(x)
	} else {
		f.condenseInto(e, X0)
	}
	f.erase(e)
}

func (f *zT1Body) frameMergeGPReg(fr *ctrlFrame) Reg {
	if fr.has(ctrlIfLocalsDie) && !f.pinnedLocalMask.has(X0) && !f.reserved.has(X0) {
		return X0
	}
	return mergeReg
}

// reconcileMerge1 is the fall-through edge into a regMerge1 block: flush the
// operands below the result to their canonical slots and produce the single
// result directly in mergeReg (no slot store for the value itself).
func (f *zT1Body) reconcileMerge1(fr *ctrlFrame) {
	top := f.s.back()
	f.flushBelow(top)
	if fr.res0.isFloat() {
		x := f.materializeF(top)
		if x != mergeFReg {
			f.a.FmovReg(mergeFReg, x, fr.res0 == mtF64)
		}
		f.releaseF(x)
	} else {
		f.condenseInto(top, f.frameMergeGPReg(fr))
	}
	f.erase(top)
}

// branchEdgeToMerge1 is a branch edge (br / br_if / br_table / fused) into a
// regMerge1 block: the result has already been flushed to its canonical slot at
// depth d-1; load it into mergeReg so the merge finds the value there. The slot
// copy is left intact so a br_if fall-through still sees the value.
func (f *zT1Body) branchEdgeToMerge1(fr *ctrlFrame, d int) {
	f.recordGCBranchResults(fr, 1)
	slot := slotOfLogicalTypes(f.currentLogicalTypes(), d-1)
	if fr.res0.isFloat() {
		f.fld(mergeFReg, SP, f.spillOff(slot), fr.res0 == mtF64)
	} else {
		f.ld64(f.frameMergeGPReg(fr), SP, f.spillOff(slot))
	}
}

// zeroBranchJump is condBranchJump for a materialized i32 condition whose
// branch is taken when nonzero. It is used only after proving the edge emitted
// no reconciliation code, so the condition register still holds the tested
// value and no flags window is required.
func (f *zT1Body) zeroBranchJump(fr *ctrlFrame, condition Reg) bool {
	switch fr.kind {
	case cfLoop:
		site := f.a.Cbnz32(condition)
		if !f.a.PatchBranch19(site, fr.controlSite) {
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rewindProfileEmission(site)
			}
			f.truncateNativeCode(site)
			return false
		}
		return true
	case cfBlock, cfIf:
		f.appendFrameEnd(fr, f.a.Cbnz32(condition), true)
		fr.set(ctrlEndReachable, true)
		return true
	}
	return false
}

// scanLoopSetLocals scans a loop body ahead from the reader's current position
// (the body start, just past the blocktype) to the matching `end`, recording the
// locals it sets. The module-aware classifier keeps mixed memory-width
// immediates synchronized. Any unexpected decode failure returns no proof.
// loopRecipeFacts carry conservative Wasm effects and recipe prerequisites.
// Facts include nested instructions; presence still requires the existing
// recognizer to prove the full pattern.
type loopRecipeFacts struct {
	loads, stores  uint8
	signedShift    bool
	hasFloatMem    bool
	hasXor         bool
	hasByteMem     bool
	hasAndOrPopcnt bool
	anyLoads       bool
	anyStores      bool
	complete       bool
	effects        shared.SourceEffects
}

// mayHaveEffect is conservative until the matching loop end was decoded.
// These are Wasm effects; native register clobbers and safepoints are separate.
func (facts loopRecipeFacts) mayHaveEffect(effect shared.SourceEffects) bool {
	return !facts.complete || facts.effects&effect != 0
}

func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) ([]uint16, bool) {
	return scanLoopSetLocalsFacts(source, classifier, dst, uses, nil)
}

func scanLoopSetLocalsFacts(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses, facts *loopRecipeFacts) (setLocals []uint16, hasCall bool) {
	if facts != nil {
		*facts = loopRecipeFacts{}
	}
	reader := *source
	r := &reader
	start := r.Offset()
	base := len(dst)
	setLocals = dst
	if setLocals == nil {
		setLocals = []uint16{}
	}
	depth := 0
	var lowLocals uint64
	var imm wasm.InstructionImmediate
	for {
		// Wide constant probes have a fixed per-function work budget and
		// inspect at most one short source window.
		if uses != nil && uses.work != nil {
			if r.Offset()-start >= 512 || *uses.work >= scopedLoopConstWorkLimit {
				return nil, true
			}
			(*uses.work)++
		}
		op, err := r.Byte()
		if err != nil {
			return nil, true
		}
		// Prefix subopcodes are classified below after their immediates have
		// been decoded. Unknown instructions retain every possible effect.
		if facts != nil && (op < 0xfb || op > 0xfe) {
			facts.effects |= shared.OpcodeEffects(op)
		}
		if uses != nil && uses.work != nil && (op == 0xfb || op == 0xfe) {
			uses.blocked = true
			uses.mask = 0
			return nil, true
		}
		// Numeric scalar instructions have neither immediates nor effects on
		// locals/call admission. Local operations need only their index, so do
		// not construct a complete classification for these common cases.
		if op >= 0x45 && op <= 0xc4 {
			if facts != nil {
				if op == 0x75 {
					facts.signedShift = true
				} else if op == 0x73 {
					facts.hasXor = true
				} else if op == 0x69 || op == 0x71 || op == 0x7b || op == 0x83 {
					facts.hasAndOrPopcnt = true
				}
			}
			continue
		}
		// Scalar memory accesses cannot write locals or call a helper. Skip
		// their memarg directly, retaining module-specific memory widths.
		if op >= 0x28 && op <= 0x3e {
			if facts != nil {
				if op <= 0x35 {
					facts.anyLoads = true
					if op == 0x28 && facts.loads < 6 {
						facts.loads++
					} else if op == 0x2a || op == 0x2b {
						facts.hasFloatMem = true
					} else if op == 0x2c || op == 0x2d {
						facts.hasByteMem = true
					}
				} else {
					facts.anyStores = true
					if op == 0x36 && facts.stores < 2 {
						facts.stores++
					} else if op == 0x38 || op == 0x39 {
						facts.hasFloatMem = true
					} else if op == 0x3a {
						facts.hasByteMem = true
					}
				}
			}
			if err := classifier.SkipScalarMemoryImmediate(r); err != nil {
				return nil, true
			}
			continue
		}
		if op >= 0x20 && op <= 0x22 {
			index, err := r.U32()
			if err != nil || op != 0x20 && index > uint32(^uint16(0)) {
				return nil, true
			}
			if op != 0x20 {
				if index < 64 {
					lowLocals |= uint64(1) << index
				} else {
					setLocals = append(setLocals, uint16(index))
				}
			}
			continue
		}
		if op >= 0x41 && op <= 0x44 && (uses == nil || op >= 0x43) {
			var err error
			switch op {
			case 0x41:
				_, err = r.I32()
			case 0x42:
				_, err = r.I64()
			case 0x43:
				err = r.Step(4)
			case 0x44:
				err = r.Step(8)
			}
			if err != nil {
				return nil, true
			}
			continue
		}
		// These instructions cannot change a local, invoke a helper, or
		// invalidate a scoped constant. Their decoded operands are unused.
		switch op {
		case 0x00, 0x01, 0x05, 0x0c, 0x0d, 0x0e, 0x0f, 0x1a, 0x1b, 0x1c, 0x23, 0x24:
			if err := classifier.SkipImmediate(r, op); err != nil {
				return nil, true
			}
			continue
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40:
			if uses != nil && uses.callProof != nil {
				preserves, err := uses.callProof.consumeScopedLoopCall(op, r)
				if err != nil {
					return nil, true
				}
				uses.callsPreservePins = uses.callsPreservePins && preserves
			} else if err := classifier.SkipImmediate(r, op); err != nil {
				return nil, true
			}
			hasCall = true
			continue
		}
		if uses != nil && (op == 0x41 || op == 0x42) {
			imm = wasm.InstructionImmediate{}
			imm.Kind, err = uses.consume(op, r)
			if err != nil {
				return nil, true
			}
		} else if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return nil, true
		}
		if facts != nil && op >= 0xfb && op <= 0xfe {
			if imm.Prefix == op {
				facts.effects |= shared.PrefixedOpcodeEffects(op, imm.Subopcode)
			} else {
				facts.effects |= shared.SourceUnknown
			}
		}
		if uses != nil && (usesBulkScratch(imm.Kind) || wideScopedLoopConstsEnabled && scopedConstTableBarrier(imm.Kind)) {
			uses.blocked = true
			uses.mask = 0
		}
		if loopInstructionMayCall(imm.Kind) {
			hasCall = true
			if uses != nil {
				uses.callsPreservePins = false
			}
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1f:
			depth++
		case 0x0b:
			if depth == 0 {
				wide := len(setLocals) != base
				for lowLocals != 0 {
					index := bits.TrailingZeros64(lowLocals)
					setLocals = append(setLocals, uint16(index))
					lowLocals &= lowLocals - 1
				}
				if wide {
					modified := setLocals[base:]
					for a := 1; a < len(modified); a++ {
						x := modified[a]
						b := a - 1
						for b >= 0 && modified[b] > x {
							modified[b+1] = modified[b]
							b--
						}
						modified[b+1] = x
					}
					if len(modified) > 1 {
						w := 1
						for a := 1; a < len(modified); a++ {
							if modified[a] != modified[w-1] {
								modified[w] = modified[a]
								w++
							}
						}
						modified = modified[:w]
					}
					setLocals = setLocals[:base+len(modified)]
				}
				if facts != nil {
					facts.complete = true
				}
				return
			}
			depth--
		}
	}
}

func loopInstructionMayCall(kind wasm.InstrKind) bool {
	switch kind {
	case wasm.InstrCall, wasm.InstrCallIndirect, wasm.InstrReturnCall,
		wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef,
		wasm.InstrMemoryGrow:
		return true
	default:
		return gcOrAtomicInstructionMayCall(kind)
	}
}

// tryAffineIfSelect if-converts a side-effect-free integer diamond of the form
//
//	if (result i32) cond { 0 } else { (local + imm) * powerOfTwo }
//
// into ADD/LSL/CSEL. Besides removing both branches, this deliberately leaves
// operands below the condition in their existing registers. The ordinary
// structured-control path must canonicalize those operands at the split, which
// can otherwise spill a borrowed address in tight construction loops.
func (f *zT1Body) tryAffineIfSelect(r *wasm.Reader) (bool, error) {
	r2 := *r
	op, err := r2.Byte()
	if err != nil || op != 0x41 {
		return false, nil
	}
	zero, err := r2.I32()
	if err != nil || zero != 0 {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x05 { // else
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x20 { // local.get
		return false, nil
	}
	local, err := r2.U32()
	if err != nil {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x41 {
		return false, nil
	}
	add, err := r2.I32()
	if err != nil || add < 0 || add > 0xfff {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x6a { // i32.add
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x41 {
		return false, nil
	}
	mul, err := r2.I32()
	if err != nil || mul <= 0 || mul&(mul-1) != 0 {
		return false, nil
	}
	shift := uint8(0)
	for v := uint32(mul); v > 1; v >>= 1 {
		shift++
	}
	if shift >= 32 {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x6c { // i32.mul
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x0b { // end if
		return false, nil
	}
	x := int(local) + f.localBase
	if x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	src, isFloat, ok := f.pinReg(x)
	if !ok || isFloat {
		return false, nil
	}
	cond := f.s.back()
	if cond == nil {
		return false, fmt.Errorf("arm64: if without condition")
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return false, err
	}
	f.recoverLocal(x)
	// When the condition is `(local + (add-1)) == other`, reuse that exact
	// intermediate with CSINC: equality selects zero, while inequality selects
	// intermediate+1. This computes the affine arm and the selection in four
	// instructions (ADD/CMP/CSINC/LSL) without materializing both arms.
	if cond.isDeferred() && cond.deferredOp() == opEq && add > 0 {
		left, right := f.s.arg0(cond), f.s.arg1(cond)
		var sum, other *elem
		if left != nil && left.isDeferred() && left.deferredOp() == opAdd {
			sum, other = left, right
		} else if right != nil && right.isDeferred() && right.deferredOp() == opAdd {
			sum, other = right, left
		}
		if sum != nil && other != nil && other.elemKind() == ekValue && other.st.kind == stLocalReg {
			a, b := f.s.arg0(sum), f.s.arg1(sum)
			matches := func(localElem, constElem *elem) bool {
				return localElem != nil && localElem.elemKind() == ekValue &&
					(localElem.st.kind == stLocalReg || localElem.st.kind == stLocalRef) && localElem.st.aux == uint32(x) &&
					constElem != nil && constElem.elemKind() == ekValue && constElem.st.kind == stConst && constElem.st.cval == int64(add-1)
			}
			if matches(a, b) || matches(b, a) {
				dest := f.allocReg(maskOf(src, other.st.reg))
				f.a.AddImm32(dest, src, uint32(add-1))
				f.cmpRR(dest, other.st.reg, false)
				f.a.Csinc32(dest, ZR, dest, condE)
				if shift != 0 {
					f.a.LslImm(dest, dest, shift, true)
				}
				f.consumeBlockBelow(cond)
				f.erase(cond)
				result := f.pushReg(dest, mtI32)
				result.st.setValueFacts(factUpper32Zero)
				f.stats.peep("if-affine-select")
				f.stats.peep("if-affine-csinc")
				return true, nil
			}
		}
	}
	dest := f.allocReg(maskOf(src))
	f.a.AddImm32(dest, src, uint32(add))
	if shift != 0 {
		f.a.LslImm(dest, dest, shift, true)
	}
	f.pinned = f.pinned.add(dest)
	var cc Cond
	if isFusableCondition(cond) {
		cc = f.condenseToFlags(cond)
	} else {
		creg, owned := f.materializeRead(f.popValue())
		f.a.CmpImm32(creg, 0)
		cc = condNE
		if owned {
			f.release(creg)
		}
	}
	f.a.Csel(dest, ZR, dest, cc, false)
	f.pinned = f.pinned.remove(dest)
	result := f.pushReg(dest, mtI32)
	result.st.setValueFacts(factUpper32Zero)
	f.stats.peep("if-affine-select")
	return true, nil
}

// trySimpleIfLocalSet fuses a bounded, side-effect-free integer if immediately
// consumed by local.set of the same pinned local:
//
//	if (result i32) cond { x op= immA } else { x op= immB }; local.set x
//
// Both arms are single local.get/constant add-or-sub trees. The chosen arm writes
// x directly, avoiding the merge-register copy which an eager structured merge
// otherwise needs. The branch remains (three dynamic instructions on the common
// path), which is cheaper than evaluating both arms plus CSEL on this shape.
func (f *zT1Body) trySimpleIfLocalSet(r *wasm.Reader) (bool, error) {
	type arm struct {
		local uint32
		op    wOp
		imm   int64
	}
	readArm := func(rr *wasm.Reader) (arm, bool) {
		var a arm
		op, err := rr.Byte()
		if err != nil || op != 0x20 {
			return a, false
		}
		a.local, err = rr.U32()
		if err != nil {
			return a, false
		}
		op, err = rr.Byte()
		if err != nil || op != 0x41 {
			return a, false
		}
		v, err := rr.I32()
		if err != nil {
			return a, false
		}
		a.imm = int64(v)
		op, err = rr.Byte()
		if err != nil {
			return a, false
		}
		switch op {
		case 0x6a:
			a.op = opAdd
		case 0x6b:
			a.op = opSub
		default:
			return a, false
		}
		v = int32(a.imm)
		if v < -0xfff || v > 0xfff {
			return a, false
		}
		return a, true
	}

	r2 := *r
	thenArm, ok := readArm(&r2)
	if !ok {
		return false, nil
	}
	op, err := r2.Byte()
	if err != nil || op != 0x05 { // else
		return false, nil
	}
	elseArm, ok := readArm(&r2)
	if !ok || elseArm.local != thenArm.local {
		return false, nil
	}
	op, err = r2.Byte()
	if err != nil || op != 0x0b { // end if
		return false, nil
	}
	op, err = r2.Byte()
	if err != nil || op != 0x21 { // local.set
		return false, nil
	}
	x32, err := r2.U32()
	if err != nil || x32 != thenArm.local {
		return false, nil
	}
	x := int(x32) + f.localBase
	dest, isFloat, pinned := f.pinReg(x)
	if !pinned || isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return false, err
	}
	f.invalidateLocalWriteFacts(x)
	f.setFactsForLocal(x, 0)
	cond := f.s.back()
	if cond == nil {
		return false, fmt.Errorf("arm64: if without condition")
	}
	f.recoverLocal(x)
	f.realizeLocalRefs(x, f.s.baseOfValentBlock(cond))
	creg, cOwned := f.materializeRead(f.popValue())
	var toElse int
	if f.opt(optZeroBranch) {
		toElse = f.a.Cbz32(creg)
		f.stats.peep("zero-branch")
	} else {
		f.a.CmpImm32(creg, 0)
		toElse = f.a.Bcond(condE)
	}
	if cOwned {
		f.release(creg)
	}
	if !f.aluImm3(thenArm.op, dest, dest, thenArm.imm, false) {
		panic("arm64: prechecked if arm immediate became unencodable")
	}
	toEnd := f.a.Branch()
	f.patchBranch19(toElse, f.a.Len())
	if !f.aluImm3(elseArm.op, dest, dest, elseArm.imm, false) {
		panic("arm64: prechecked if arm immediate became unencodable")
	}
	f.patchBranch26(toEnd, f.a.Len())
	f.markLocalDirty(x)
	f.stats.peep("if-local-sink")
	return true, nil
}

func (f *zT1Body) opElse() error {
	thenNullChecked := f.v6NullCheckedLocalMask
	f.clearLocalValueFacts()
	fr := &f.ctrl[len(f.ctrl)-1]
	if fr.has(ctrlEntryUnreachable) {
		return nil
	}
	thenUnreachable := f.unreachable
	if f.unreachable {
		f.unreachable = false // else edge is reachable (cond-false analogue)
	} else {
		// The then-branch jumps to the if's end — a merge edge like any br
		// (#68's root cause was skipping this). Converge to the end's recorded
		// state; as the chronologically first end edge it usually fixes it.
		f.recordGCBranchResults(fr, fr.resultN)
		if !fr.has(ctrlCallFreeRegion) && !f.frameLocalsDie(fr) {
			f.convergeFrameBranchState(fr)
		}
		if fr.has(ctrlRegMerge1) {
			f.reconcileMerge1(fr) // then-branch result → mergeReg
		} else {
			f.flush()
		}
		f.appendFrameEnd(fr, f.a.Branch(), false)
		fr.set(ctrlEndReachable, true)
	}
	f.patchBranch19(fr.controlSite, f.a.Len()) // the false edge is a B.cond (imm19)
	fr.controlSite = -1
	fr.set(ctrlHasElse, true)
	f.setDepthTypesWithGCRoots(f.frameDepthTypesForFrame(fr, true), frameGCRootFlags(f.frameBaseGCRoots(fr), f.frameParamGCRoots(fr), fr.height))
	// The else body is entered via the if's false edge: locals are exactly in the
	// header-snapshot state (no code).
	if f.frameLocalsDie(fr) {
		f.restoreTerminalIfEntry(fr)
	} else if fr.has(ctrlCallFreeRegion) {
		f.markPinnedLocalsDirty()
	} else {
		f.setLocalsState(f.frameEntryState(fr))
	}
	if f.gcDisableLegacyHandleCast && len(f.ctrl)-1 < len(f.v6IfEntryNullChecked) {
		depth := len(f.ctrl) - 1
		f.v6IfThenEndNullChecked[depth] = thenNullChecked
		f.v6IfThenUnreachable[depth] = thenUnreachable
		f.v6NullCheckedLocalMask = f.v6IfEntryNullChecked[depth]
		f.v6NotI31LocalMask = f.v6IfEntryNotI31[depth]
		f.v6StructBaseLocal = f.v6IfEntryStructBase[depth]
		f.v6ProvenTypeLocal = 0
		f.v6LastRefTestLocal = 0
		f.v6LastRefTestX15 = false
		f.v6IfGuardDepth = 0
		if f.v6IfFalseNonNull[depth] > 0 {
			f.v6MarkLocalNullChecked(int(f.v6IfFalseNonNull[depth] - 1))
		}
		if f.v6IfFalseNotI31[depth] > 0 {
			f.v6NotI31LocalMask |= 1 << uint(f.v6IfFalseNotI31[depth]-1)
		}
	}
	return nil
}

func (f *zT1Body) opBrTable(r *wasm.Reader) error {
	if f.unreachable {
		n, err := r.U32()
		if err != nil {
			return err
		}
		for i := uint32(0); i <= n; i++ {
			if _, err := r.U32(); err != nil {
				return err
			}
		}
		return nil
	}
	var indexBound uint32
	var indexBounded bool
	if f.opt(optBoundedBranchIndex) {
		indexBound, indexBounded = f.branchIndexUpperBound(f.s.back())
	}
	regResidentBrTable := registerOnlyMergeEnabled && f.usesCalls && !f.moduleEH && f.pinSlotMask != 0
	if regResidentBrTable {
		if f.lazyZero {
			for x := 0; x < f.nLocals; x++ {
				if f.locals[x].state == lsConstZero {
					f.materializeZeroLocal(x, true)
				}
			}
		}
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			d := f.locals[x]
			if d.state == lsMem {
				f.loadLocalReg(x, d.reg, d.isFloat)
				f.locals[x].state = lsStackReg
			}
		}
	} else {
		f.reconcileLocals() // eager: one state (all lsStackReg) satisfies every target
	}
	ireg, iOwned := f.materializeRead(f.popValue())
	n, err := r.U32()
	if err != nil {
		return err
	}
	if uint64(n)+1 > uint64(r.BytesLeft()) {
		return fmt.Errorf("br_table label count %d exceeds remaining bytecode", n)
	}
	labelN := int(n)
	labels := f.scratchState().tmpLabels[:0]
	if cap(labels) < labelN {
		labels = make([]uint32, 0, labelN)
	}
	labels = labels[:labelN]
	sc := f.scratchState()
	sc.tmpLabels = labels
	if uint64(cap(labels))*4 > sc.retainedNodeLimit()/4 {
		// Branch-table labels are temporary. A giant table must not pin its
		// backing for every later function compiled by this worker.
		defer func() { sc.tmpLabels = nil }()
	}
	for i := range labels {
		if labels[i], err = r.U32(); err != nil {
			return err
		}
	}
	def, err := r.U32()
	if err != nil {
		return err
	}
	d := f.depth()
	if iOwned {
		f.pinned = f.pinned.add(ireg) // survive the flush
	}
	f.flush()
	var savedLocals packedLocStates
	if regResidentBrTable {
		savedLocals = f.packLocalStates()
	}
	// After the flush + reconcile, per-case edge code (converge / slot moves /
	// merge-reg load) uses only fixed scratch and pinned registers and mutates no
	// compile-time state — so case bodies can be emitted in any order and shared.
	emitCase := func(labelIdx uint32) {
		if regResidentBrTable {
			f.restoreLocalStates(savedLocals)
		}
		fi := len(f.ctrl) - 1 - int(labelIdx)
		fr := &f.ctrl[fi]
		if regResidentBrTable {
			f.convergeBrTableCaseLocals(fr)
		} else {
			f.convergeBranchLocals(fr) // post-reconcile state records/no-op converges (no code, no flags)
		}
		if fr.has(ctrlRegMerge1) {
			f.branchEdgeToMerge1(fr, d)
		} else {
			f.moveBranchValues(fr, d, fr.branchArity())
		}
		f.restoreBranchHandlers(fi)
		f.branchJump(fr)
	}
	if f.tryBranchTableRuns(labels, def, ireg, emitCase) {
		return nil
	}
	if f.canBranchVector(labels, def) {
		f.emitBranchVector(labels, def, ireg, indexBounded && indexBound < n, emitCase)
		return nil
	}
	if brTableUseJump(labels, def, f.policy) {
		compactIDs, uniqueN, compactStubAt := f.brTableCompactPlan(labels, def)
		// Jump table (P7): bounds-check the index, then one indirect jump through
		// a table of stub offsets — O(1) dispatch instead of a cmp/jne chain.
		// The table base and target live in the backend scratch registers X16/X17
		// (IP0/IP1) — excluded from the allocatable file entirely — so no value or
		// pinned register is clobbered by the dispatch. The amd64 br_table RAX
		// hazard (materialize placing the index in the same reg used as the table
		// base, then the LEA overwriting it) therefore cannot arise here: ireg is an
		// owned value register and can never be X16/X17, so no relocation is needed.
		f.stats.peep("br-table-jump")
		if uint32(len(labels)) <= 0xFFF {
			f.a.CmpImm32(ireg, uint32(len(labels)))
		} else { // out of the 12-bit compare-immediate range: materialize + reg compare
			f.a.MovImm64(X16, uint64(uint32(len(labels)))) // X16 is reused as the table base below, after this compare
			f.a.CmpReg32(ireg, X16)
		}
		defSite := f.a.Bcond(condAE) // idx >= n → default (B.cond, imm19)
		adrSite := f.a.Adr(X16)      // X16 = &table (PC-relative ADR, patched)
		f.recordPCRelative(adrSite)
		if compactIDs {
			f.stats.peep("br-table-compact")
			f.a.MovReg32(X17, ireg)                       // zero-extend i32 index before 64-bit LoadIdx
			f.a.LoadIdx(X17, X16, X17, 0, 1, false, true) // X17 = target ID
			f.a.AddImm64(X16, X16, uint32(align4(len(labels))))
			f.a.AddShifted(X17, X16, X17, 2, false) // X17 = &branchVector[ID]
		} else {
			f.a.LdrswIdxUXTWShift2(X17, X16, ireg) // X17 = (i32)table[uint32(idx)]
			f.a.Add64(X17, X16, X17)               // target = table base + entry
		}
		f.a.Br(X17)
		tablePos := f.a.Len()
		f.a.PatchAdr(adrSite, tablePos)
		if compactIDs {
			for _, lbl := range labels {
				f.a.B = append(f.a.B, byte(compactStubAt[lbl]-1))
			}
			for len(f.a.B)&3 != 0 {
				f.a.B = append(f.a.B, 0)
			}
			vectorPos := f.a.Len()
			f.recordOpaqueData(tablePos, vectorPos)
			for range uniqueN {
				f.a.Branch()
			}
			for _, lbl := range labels {
				encodedID := compactStubAt[lbl]
				if encodedID <= 0 {
					continue
				}
				i := encodedID - 1
				p := f.a.Len()
				compactStubAt[lbl] = -p - 1
				f.patchBranch26(vectorPos+4*i, p)
				emitCase(lbl)
			}
			if encoded := compactStubAt[def]; encoded < 0 {
				f.patchBranch19(defSite, -encoded-1)
			} else {
				f.patchBranch19(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		// Reserve the zeroed offset table in one growth operation. Every entry
		// is patched after its target stub has been emitted.
		f.a.B = append(f.a.B, make([]byte, 4*len(labels))...)
		f.recordJumpTableData(tablePos, f.a.Len())
		if brTableSmallLabelsUnique(labels) {
			defIdx := -1
			for i, lbl := range labels {
				if lbl == def {
					defIdx = i
					break
				}
			}
			for i, lbl := range labels {
				p := f.a.Len()
				f.a.NoteBranchTarget(p)
				f.a.PatchU32(tablePos+4*i, uint32(p-tablePos))
				if i == defIdx {
					f.patchBranch19(defSite, p)
				}
				emitCase(lbl)
			}
			if defIdx < 0 {
				f.patchBranch19(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		// Branch labels are control-stack depths, so use one reusable dense scratch
		// table instead of allocating a hash map for every duplicate-heavy br_table.
		// Initialize only the labels used by this table; stale entries for other
		// depths are unreachable until a later table initializes them.
		sc := f.scratchState()
		stubAt := sc.brTableStubAt
		if cap(stubAt) < len(f.ctrl) {
			stubAt = make([]int, len(f.ctrl))
		} else {
			stubAt = stubAt[:len(f.ctrl)]
		}
		sc.brTableStubAt = stubAt
		for _, lbl := range labels {
			stubAt[lbl] = -1
		}
		stubAt[def] = -1
		stub := func(lbl uint32) int {
			if p := stubAt[lbl]; p >= 0 {
				return p
			}
			p := f.a.Len()
			stubAt[lbl] = p
			emitCase(lbl)
			return p
		}
		for i, lbl := range labels {
			p := stub(lbl)
			f.a.NoteBranchTarget(p)
			f.a.PatchU32(tablePos+4*i, uint32(p-tablePos))
		}
		if p := stubAt[def]; p >= 0 {
			f.patchBranch19(defSite, p)
		} else {
			f.patchBranch19(defSite, f.a.Len())
			emitCase(def)
		}
		f.unreachable = true
		return nil
	}
	for i, lbl := range labels {
		fi := len(f.ctrl) - 1 - int(lbl)
		fr := &f.ctrl[fi]
		emptyEdgeOK := !regResidentBrTable || fr.has(ctrlCallFreeRegion) || f.frameBranchState(fr).empty()
		if emptyEdgeOK && f.opt(optBranchFold) && !f.moduleEH && (!f.gcStructHelpers || f.gcDisableLegacyHandleCast) && len(f.customInstructions) == 0 &&
			(fr.kind == cfBlock || fr.kind == cfIf) && fr.branchArity() == 0 && !fr.has(ctrlRegMerge1) {
			// Reconciliation above made every local and operand canonical (or the
			// register-resident case accepts the current state with 0 stores). An
			// empty block edge has no taken-path work, so branch directly instead
			// of guarding an unconditional jump (and retaining its padding).
			if regResidentBrTable {
				f.restoreLocalStates(savedLocals)
				f.convergeBrTableCaseLocals(fr)
			} else {
				f.convergeBranchLocals(fr)
			}
			f.moveBranchValues(fr, d, 0)
			if i == 0 {
				f.appendFrameEnd(fr, f.zeroBranch(ireg, false, true), true)
				fr.set(ctrlEndReachable, true)
			} else {
				f.a.CmpImm32(ireg, uint32(i))
				f.condBranchJump(fr, condE)
			}
			f.stats.peep("br-table-empty-edge")
			continue
		}
		f.a.CmpImm32(ireg, uint32(i)) // cmp ireg, i (i < brTableJumpMin, always fits imm12)
		skip := f.a.Bcond(condNE)
		emitCase(lbl)
		f.patchBranch19(skip, f.a.Len()) // `skip` is a B.cond (imm19)
	}
	emitCase(def)
	f.unreachable = true
	return nil
}

// opReturn is a branch to the function label: like br, its taken edge
// reinstalls the handler that was active at entry when it exits live tries.
func (f *zT1Body) opReturn() error {
	if f.unreachable {
		return nil
	}
	if f.inlineRetFrame > 0 {
		// Inside an inlined control-flow callee: `return` exits the callee, not the
		// enclosing function — branch to its synthetic boundary frame (its `end`
		// merge), exactly like a br to that label.
		f.branchToFrame(f.inlineRetFrame)
		f.unreachable = true
		return nil
	}
	if f.singleRegResult {
		f.materializePendingTraps()
		f.placeSingleResult() // result straight to X0/V0; epilogue does not reload
		f.restoreBranchHandlers(0)
		f.appendReturnSite(f.a.Branch())
		f.unreachable = true
		return nil
	}
	fr := &f.ctrl[0]
	a, d := fr.resultN, f.depth()
	f.flush()
	f.moveBranchValues(fr, d, a)
	f.restoreBranchHandlers(0)
	f.appendReturnSite(f.a.Branch())
	f.unreachable = true
	return nil
}

// brTableCompactPlan returns a byte target-ID table plus a vector of unique
// direct-branch vector only when its exact bytes beat the dense i32 table. It is
// intentionally compaction-only: the compact form adds one predictable
// direct branch after the indirect dispatch.
func (f *zT1Body) brTableCompactPlan(labels []uint32, def uint32) (bool, int, []int) {
	// The aligned target-ID table precedes the branch vector and is added with
	// an unshifted 12-bit immediate, so its offset must not exceed 4095.
	if !f.policy.CompactNative || align4(len(labels)) > 4095 {
		return false, 0, nil
	}
	var seen [4]uint64
	uniqueN := 0
	for _, lbl := range labels {
		if lbl >= 256 {
			return false, 0, nil
		}
		word, bit := lbl>>6, uint64(1)<<(lbl&63)
		if seen[word]&bit == 0 {
			seen[word] |= bit
			uniqueN++
		}
	}
	compactBytes := align4(len(labels)) + 4*uniqueN
	if compactBytes >= 4*len(labels) {
		return false, 0, nil
	}
	sc := f.scratchState()
	stubAt := sc.brTableStubAt
	if cap(stubAt) < len(f.ctrl) {
		stubAt = make([]int, len(f.ctrl))
	} else {
		stubAt = stubAt[:len(f.ctrl)]
	}
	sc.brTableStubAt = stubAt
	for _, lbl := range labels {
		stubAt[lbl] = 0
	}
	stubAt[def] = 0
	nextID := 0
	for _, lbl := range labels {
		if stubAt[lbl] != 0 {
			continue
		}
		nextID++
		stubAt[lbl] = nextID // ID + 1, reserving zero for unseen.
	}
	return true, uniqueN, stubAt
}

// brTableUseJump keeps the O(1) dispatch threshold for ordinary code, but the
// compaction path accounts for the exact fixed dispatch bytes and the
// minimum four-byte branch tail eliminated for every duplicate target. Case
// setup can only make sharing more profitable, so this bounded calculation
// never chooses a jump table that is larger than the linear form.
func brTableUseJump(labels []uint32, def uint32, policy CodegenPolicy) bool {
	if len(labels) < brTableJumpMin {
		return false
	}
	if !policy.CompactNative {
		return true
	}
	// At seven labels the fixed dispatch and table bytes break even with the
	// linear compares before any shared target tails are counted. Avoid scanning
	// the labels of larger tables: their decision is unconditional.
	if len(labels) >= 7 {
		return true
	}
	const jumpFixedBytes = 7 * 4 // cmp, b.cond, adr, lsl, ldr, add, br
	linearBytes := len(labels) * 2 * 4
	jumpBytes := jumpFixedBytes + len(labels)*4

	unique := 0
	for i, lbl := range labels {
		seen := false
		for _, prev := range labels[:i] {
			if prev == lbl {
				seen = true
				break
			}
		}
		if !seen {
			unique++
		}
	}
	defSeen := false
	for _, lbl := range labels {
		if lbl == def {
			defSeen = true
			break
		}
	}
	if !defSeen {
		unique++
	}
	duplicateTargets := len(labels) + 1 - unique
	jumpBytes -= duplicateTargets * 4 // every shared case has at least its branch tail
	return jumpBytes <= linearBytes
}

func brTableSmallLabelsUnique(labels []uint32) bool {
	// Keep the duplicate check bounded: larger tables use the map-backed path,
	// avoiding an O(n²) scan while still saving the map allocation for the small
	// unique jump tables that dominate compiler benchmarks and generated code.
	if len(labels) > 32 {
		return false
	}
	for i, lbl := range labels {
		for _, prev := range labels[:i] {
			if prev == lbl {
				return false
			}
		}
	}
	return true
}

// allowSuffix lets the source lookahead stop at the loop's end without first
// decoding the body merely to find that end. Nested control still rejects.
func (f *zT1Body) scanRootLoopRange(body []byte, known uint64, entries *[64]uint32, allowSuffix bool) (local uint8, minimum, maximum uint32) {
	if len(body) > 16<<10 {
		return
	}
	type instruction struct {
		op       byte
		index    uint32
		constant int32
	}
	var recent [8]instruction
	var writes [64]uint16
	count, branches := 0, 0
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		if !(op == 0x01 || op == 0x1a || op == 0x1b || op == 0x0d || op == 0x0b || op >= 0x20 && op <= 0x22 || op >= 0x28 && op <= 0x3e || op >= 0x41 && op <= 0xc4) {
			return
		}
		in := instruction{op: op}
		switch op {
		case 0x41:
			in.constant, err = r.I32()
		case 0x20, 0x21, 0x22, 0x0d:
			in.index, err = r.U32()
		default:
			err = f.classifier.SkipImmediate(&r, op)
		}
		if err != nil {
			return
		}
		if op == 0x21 || op == 0x22 {
			if int(in.index) >= f.nLocals || in.index >= 64 {
				return
			}
			writes[in.index]++
		}
		if op == 0x0d {
			branches++
		}
		if op == 0x0b && r.HasNext() && !allowSuffix {
			return
		}
		recent[count%len(recent)] = in
		count++
		if op == 0x0b {
			break
		}
	}
	if count < 6 || branches != 1 {
		return
	}
	var tail [8]instruction
	limitForm := count >= len(tail)
	if limitForm {
		for i := range tail {
			tail[i] = recent[(count-len(tail)+i)%len(recent)]
		}
	}
	if limitForm {
		for i, op := range []byte{0x20, 0x41, 0x6a, 0x22, 0x41, 0x47, 0x0d, 0x0b} {
			if tail[i].op != op {
				limitForm = false
				break
			}
		}
	}
	zeroForm := false
	if !limitForm {
		var short [6]instruction
		for i := range short {
			short[i] = recent[(count-6+i)%len(recent)]
		}
		zeroForm = true
		for i, op := range []byte{0x20, 0x41, 0x6a, 0x22, 0x0d, 0x0b} {
			if short[i].op != op {
				zeroForm = false
				break
			}
		}
		if zeroForm {
			tail[0], tail[1], tail[2], tail[3], tail[6], tail[7] = short[0], short[1], short[2], short[3], short[4], short[5]
		}
	}
	if !limitForm && !zeroForm {
		return
	}
	index := tail[0].index
	if index >= 64 || int(index) >= f.nLocals || int(index) < f.nParams || f.localType[index] != mtI32 || known&(uint64(1)<<index) == 0 || tail[3].index != index || writes[index] != 1 || tail[6].index != 0 {
		return
	}
	start := entries[index]
	stride := tail[1].constant
	if stride <= 0 {
		return
	}
	step := uint64(uint32(stride))
	if limitForm {
		limit := uint32(tail[4].constant)
		if start >= limit || uint64(limit-start)%step != 0 {
			return
		}
		return uint8(index + 1), start, limit
	}
	if start == 0 {
		return
	}
	distance := uint64(1<<32) - uint64(start)
	if step > distance || distance%step != 0 {
		return
	}
	return uint8(index + 1), start, uint32(uint64(start) + distance - step)
}

// A root scalar if immediately followed by the function end has no later local
// reads on either path. Bound the scan and decline inline, EH and custom bodies.
func (f *zT1Body) terminalScalarIf(r *wasm.Reader, params, results int) bool {
	if !f.opt(optMergeNextUse) || f.nLocals > 64 || !f.usesCalls || f.moduleEH || len(f.customInstructions) != 0 || f.inlineDepth != 0 || len(f.ctrl) != 1 || params != 0 || results != 1 || len(f.ft.Results) != 1 || f.depth() != 1 || r.BytesLeft() > 4096 {
		return false
	}
	if f.gcFrameRoots != nil && !f.gcDisableLegacyHandleCast {
		return false
	}
	allowRef := f.gcDisableLegacyHandleCast
	isGP := func(typ wasm.ValType) bool {
		return typ == wasm.I32 || typ == wasm.I64 || (allowRef && typ.Kind() == wasm.ValRef)
	}
	for _, typ := range f.ft.Params {
		if !isGP(typ) {
			return false
		}
	}
	if !isGP(f.ft.Results[0]) {
		return false
	}
	index := int(f.traceFuncIdx) - f.importedFunctionCount()
	if index < 0 || index >= len(f.m.Code) {
		return false
	}
	for _, run := range f.m.Code[index].Locals.Runs {
		if !isGP(run.Type) {
			return false
		}
	}
	for _, typ := range f.localType {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	if typ := mtOf(f.ft.Results[0]); typ != mtI32 && typ != mtI64 {
		return false
	}
	copy := *r
	depth := 0
	for copy.HasNext() {
		op, err := copy.Byte()
		if err != nil || f.classifier.SkipImmediate(&copy, op) != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1f:
			depth++
		case 0x0b:
			if depth == 0 {
				next, err := copy.Byte()
				return err == nil && next == 0x0b && !copy.HasNext()
			}
			depth--
		}
	}
	return false
}

// The all-dirty snapshot is zero, which ordinary merge snapshots use as their
// absent sentinel. A terminal if has an explicit entry snapshot even then.
func (f *zT1Body) restoreTerminalIfEntry(fr *ctrlFrame) {
	state := f.frameEntryState(fr)
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = state.get(slot)
	}
}

// Once the operand stack and arguments have been captured for a call, locals
// without any remaining read in this terminal arm need no canonical store.
// Reject all remaining control flow except closing ends: no path can return to
// an earlier read, and the terminal-if proof excludes later function reads.
func (f *zT1Body) discardDeadTerminalCallLocals() {
	if !f.opt(optMergeNextUse) || f.inlineDepth != 0 || len(f.ctrl) == 0 || !f.frameLocalsDie(&f.ctrl[len(f.ctrl)-1]) {
		return
	}
	index := int(f.traceFuncIdx) - f.importedFunctionCount()
	if index < 0 || index >= len(f.m.Code) {
		return
	}
	r := wasm.ReaderFrom(f.m.Code[index].BodyBytes)
	if f.wasmPC < f.tracePCBase || r.JumpTo(int(f.wasmPC-f.tracePCBase)) != nil || r.BytesLeft() > 4096 {
		return
	}
	op, err := r.Byte()
	if err != nil || op != 0x10 {
		return
	}
	if _, err = r.U32(); err != nil {
		return
	}
	var reads uint64
	depth := 0
	for r.HasNext() {
		op, err = r.Byte()
		if err != nil {
			return
		}
		if op == 0x20 {
			local, e := r.U32()
			if e != nil || local >= 64 {
				return
			}
			reads |= uint64(1) << local
			continue
		}
		if depth == 0 && (op == 0x05 || op == 0x0b || op == 0x0f) {
			break
		}
		// The admitted terminal arm needs only numeric/GC/ref operators, local
		// writes, calls, drops and closing ends. Unknown extensions decline.
		if !(op == 0x0b || op == 0x10 || op == 0x1a || op == 0x21 || op == 0x22 ||
			(op >= 0x41 && op <= 0xc4) ||
			(f.gcDisableLegacyHandleCast && (op == 0xfb || (op >= 0xd0 && op <= 0xd4)))) {
			return
		}
		if f.classifier.SkipImmediate(&r, op) != nil {
			return
		}
	}
	var refMask uint64
	if f.gcFrameRoots != nil {
		for _, loc := range f.gcFrameRoots.Locals {
			if loc.Index < 64 {
				refMask |= 1 << loc.Index
			}
		}
	}
	for x := 0; x < f.nLocals; x++ {
		if reads&(uint64(1)<<x) == 0 && f.locals[x].state == lsReg {
			if x < 64 && refMask&(1<<uint(x)) != 0 && f.gcCallDeadRefMask&(1<<uint(x)) == 0 {
				continue // preserve live GC frame root for exact StackMap
			}
			f.locals[x].state = lsMem
			f.stats.peep("terminal-call-local-store-elide")
		}
	}
}

var boundedBranchIndexEnabled = true

var brTableBranchVectorEnabled = true

var brTableRunsEnabled = true

var normalZeroBranchEnabled = true

// Control flow: block / loop / if / else / end / br / br_if / br_table / return /
// unreachable. Ported from WARP's control-flow lowering, but using the canonical-
// slots reconciliation model (the same one backend/railshot/arm64 uses against this
// runtime): at every control boundary the operand stack is flushed to position-
// indexed frame slots, so all edges into a join agree on where each value lives.
// This trades WARP's RegisterCopyResolver register-shuffling for a simpler,
// proven scheme; register residency of locals is layered on separately.
//
// This file is a mechanical arm64 twin of backend/railshot/amd64/control.go: the
// operand-stack canonicalization, control-frame bookkeeping and merge logic are
// architecture-neutral and port verbatim; only the leaf instruction lowering
// changes. Per the port contract, x86 EFLAGS cmp+Jcc fusion becomes CMP + B.cond
// (§4b), the br_table RIP-relative jump table becomes an ADR-based table + BR
// through the backend scratch registers (§4e), and every frame-slot load/store
// goes through the encodability-checked f.ld64/f.st64/f.fld/f.fst helpers off the
// SP base (§6.1/§6.7). Forward branch sites are patched with PatchBranch19 for the
// conditional (imm19, ±1 MiB) sites and PatchBranch26 for the unconditional (imm26,
// ±128 MiB) sites — the two-range split of §6.2 — chosen statically at each site.

var errBadLabel = fmt.Errorf("arm64: br label out of range")

type ctrlKind uint8
type ctrlFlags uint16

const (
	cfFunc ctrlKind = iota
	cfBlock
	cfLoop
	cfIf
	cfTry
)

const (
	ctrlHasElse ctrlFlags = 1 << iota
	ctrlEntryUnreachable
	ctrlEndReachable
	ctrlRegMerge1
	ctrlBaseTypesSet
	ctrlColdBaseTypes
	ctrlHasBaseGCRoots
	ctrlHasParamGCRoots
	ctrlHasResultGCRoots
	ctrlLoopCallFree
	ctrlCallFreeRegion
	ctrlLoopConstScope
)

// Kind-specific upper bits: loops store scoped-constant leases here; ifs
// have no such leases and use one bit for terminal local liveness.
const ctrlIfLocalsDie ctrlFlags = 1 << 12

// Non-loop frames use this upper bit to retain their lexical join context.
// Loop frames use all upper bits for scoped-constant leases instead.
const ctrlAcyclicLocalMerge ctrlFlags = 1 << 13

// ctrlFrame is one open control construct (or the implicit function frame).
type ctrlFrame struct {
	kind       ctrlKind
	res0       machineType // first result's machine type (valid when resultN >= 1)
	flags      ctrlFlags
	mergeIndex uint32 // index+1 into scratch.ctrlMerges; zero has no cold merge state
	branchN    uint32 // values transferred on a branch to this label
	baseTypes  uint16 // fixed-arena start in low byte, count in high byte
	ehDepth    uint16 // installed handler count at this label (uses existing padding)

	height          int // operand depth at the frame's result base
	paramN, resultN int
	controlSite     int           // cfLoop: backward target; cfIf: false-edge branch, -1 once patched
	types           []machineType // parameters followed by results; split by paramN/resultN
}

// ctrlFrameMerge contains feature-specific state needed only by frames that
// merge pinned locals, track GC roots, patch branches, hoist/pin loops, or defer cold edges.
// Keeping it in compact scratch removes pointer-rich fields from ordinary frames.
type ctrlFrameMerge struct {
	branchState  packedLocStates
	entryState   packedLocStates
	loopSetStart uint32 // loop: modified-local range; other frames: first packed end site
	loopSetMeta  uint32 // loop: count/known/counted-counter; other frames: second packed end site
	extraIndex   uint32
}

type ctrlFrameMergeExtra struct {
	ends      []uint32 // overflow after two inline packed forward-end sites
	coldEdges []coldEdge
	eh        *ctrlFrameEH
	nextFree  uint32
}

// ctrlFrameRoots is allocated as a depth-parallel sidecar only when exact GC
// root tracking reaches structured control. Scalar merges do not retain three
// scanned slice headers per reserved merge slot.
type ctrlFrameRoots struct {
	flags []bool // base, parameters, then results
}

const initialCtrlMergeCapacity = 16

const (
	loopSetKnownBit        = uint32(1 << 16)
	countedLoopShift       = 17
	countedLoopCounterMask = uint32(0x7fff << countedLoopShift)
)

func (m *ctrlFrameMerge) hasLoopSet() bool  { return m.loopSetMeta&loopSetKnownBit != 0 }
func (m *ctrlFrameMerge) loopSetCount() int { return int(uint16(m.loopSetMeta)) }

func (m *ctrlFrameMerge) setCountedLoop(counter int) bool {
	if counter < 0 || counter >= 1<<15-1 {
		return false
	}
	m.loopSetMeta = m.loopSetMeta&^countedLoopCounterMask | uint32(counter+1)<<countedLoopShift
	return true
}

// inspectLinearSumLoop recognizes the exact scalar reduction
//
//	acc += i64.load(addr); addr += 8; counter--; br 0
//
// following a top-tested counter==0 exit. It is deliberately exact: admitting
// arbitrary loop bodies would require a general induction/range proof and could
// move a memory trap across an observable effect.
func (f *zT1Body) inspectLinearSumLoop(r *wasm.Reader, counter int) (addr, acc int, loadPC uint32, ok bool) {
	r2 := *r
	readLocal := func(op byte) (int, bool) {
		got, err := r2.Byte()
		if err != nil || got != op {
			return 0, false
		}
		x, err := r2.U32()
		return int(x) + f.localBase, err == nil
	}
	readOp := func(want byte) bool {
		got, err := r2.Byte()
		return err == nil && got == want
	}

	acc, yes := readLocal(0x20) // local.get acc
	if !yes {
		return 0, 0, 0, false
	}
	addr, yes = readLocal(0x20) // local.get addr
	if !yes {
		return 0, 0, 0, false
	}
	loadPC = f.tracePCBase + uint32(r2.Offset())
	if !readOp(0x29) { // i64.load
		return 0, 0, 0, false
	}
	memoryIndex, off, err := f.readMemArg(&r2)
	if err != nil || memoryIndex != 0 || off != 0 || !readOp(0x7c) { // i64.add
		return 0, 0, 0, false
	}
	setAcc, yes := readLocal(0x21)
	if !yes || setAcc != acc {
		return 0, 0, 0, false
	}
	getAddr, yes := readLocal(0x20)
	if !yes || getAddr != addr || !readOp(0x41) {
		return 0, 0, 0, false
	}
	stride, err := r2.I32()
	if err != nil || stride != 8 || !readOp(0x6a) { // i32.add
		return 0, 0, 0, false
	}
	setAddr, yes := readLocal(0x21)
	if !yes || setAddr != addr {
		return 0, 0, 0, false
	}
	getCounter, yes := readLocal(0x20)
	if !yes || getCounter != counter || !readOp(0x41) {
		return 0, 0, 0, false
	}
	one, err := r2.I32()
	if err != nil || one != 1 || !readOp(0x6b) { // i32.sub
		return 0, 0, 0, false
	}
	setCounter, yes := readLocal(0x21)
	if !yes || setCounter != counter || !readOp(0x0c) {
		return 0, 0, 0, false
	}
	label, err := r2.U32()
	if err != nil || label != 0 || !readOp(0x0b) || !readOp(0x0b) {
		return 0, 0, 0, false
	}
	if acc < 0 || acc >= len(f.localType) || f.localType[acc] != mtI64 ||
		addr < 0 || addr >= len(f.localType) || f.localType[addr] != mtI32 || addr == counter ||
		addr >= 1<<16-1 || acc >= 1<<16-1 {
		return 0, 0, 0, false
	}
	return addr, acc, loadPC, true
}

func (f *zT1Body) tryHoistLinearSumBounds(r *wasm.Reader, counter int) {
	if !f.opt(optLinearSumLoop) || f.threadedMemory0 || f.memoryAddr64(0) || !f.guardMode && f.memSizeReg == regNone {
		return
	}
	addr, acc, loadPC, ok := f.inspectLinearSumLoop(r, counter)
	if !ok {
		return
	}
	counterReg, counterFloat, counterPinned := f.pinReg(counter)
	addrReg, addrFloat, addrPinned := f.pinReg(addr)
	if !counterPinned || counterFloat || !addrPinned || addrFloat {
		return
	}
	f.linearSumLoop = uint32(addr+1) | uint32(acc+1)<<16
	f.linearSumLoopDepth = uint16(len(f.ctrl))
	if f.guardMode {
		f.stats.peep("guarded-linear-sum")
		return
	}
	// Both operands are i32 values. Zero-extend before native-width arithmetic;
	// counter*8 cannot overflow uint64, and a bounded end proves every load.
	t := f.allocReg(0)
	f.a.MovReg32(t, counterReg)
	f.a.LslImm(t, t, 3, false)
	f.a.MovReg32(addrReg, addrReg)
	f.a.Add64(t, t, addrReg)
	f.cmpRR(t, f.memSizeReg, true)
	savedPC := f.wasmPC
	f.wasmPC = loadPC
	mt, _ := f.m.MemoryType(0)
	if mt.MaxByteLimitBelow4GiB() {
		f.trapIf(condA, trapMemOOB)
	} else {
		// A full 4 GiB memory32 admits aligned 8-byte accesses across modular
		// i32 address wraparound. For every smaller memory, exceeding the widened
		// end necessarily encounters an out-of-bounds scalar iteration first.
		inBounds := f.a.Bcond(condBE)
		f.a.MovImm64(t, 1<<32)
		f.cmpRR(f.memSizeReg, t, true)
		f.trapIf(condNE, trapMemOOB)
		if !f.a.TstImm32(addrReg, 7) {
			panic("arm64: i32 alignment mask is not encodable")
		}
		f.trapIf(condNE, trapMemOOB)
		f.patchBranch19(inBounds, f.a.Len())
	}
	f.wasmPC = savedPC
	f.release(t)
	f.stats.peep("counted-loop-bounds-hoist")
}

// tryUnrolledLinearSumLatch splits an exact i64 reduction across four native
// accumulators. Addition is associative modulo 2^64, so regrouping preserves
// Wasm semantics while exposing independent load/add chains to the CPU.
func (f *zT1Body) tryUnrolledLinearSumLatch(counter int) bool {
	if f.linearSumLoop == 0 || f.linearSumLoopDepth != uint16(len(f.ctrl)) {
		return false
	}
	addr := int(uint16(f.linearSumLoop) - 1)
	acc := int(uint16(f.linearSumLoop>>16) - 1)
	counterReg, counterFloat, counterPinned := f.pinReg(counter)
	addrReg, addrFloat, addrPinned := f.pinReg(addr)
	accReg, accFloat, accPinned := f.pinReg(acc)
	if !counterPinned || counterFloat || !addrPinned || addrFloat || !accPinned || accFloat {
		return false
	}

	p1 := f.allocReg(0)
	f.pinned = f.pinned.add(p1)
	p2 := f.allocReg(0)
	f.pinned = f.pinned.add(p2)
	p3 := f.allocReg(0)
	f.pinned = f.pinned.add(p3)
	groupAddr := f.allocReg(0)
	f.pinned = f.pinned.add(groupAddr)
	f.a.MovImm64(p1, 0)
	f.a.MovImm64(p2, 0)
	f.a.MovImm64(p3, 0)

	// The scalar body already consumed the first element and advanced addr.
	f.a.SubsImm32(counterReg, counterReg, 1)
	firstDone := f.a.Bcond(condE)
	f.a.CmpImm32(counterReg, 4)
	toRemainder := f.a.Bcond(condB)

	toWrapping := -1
	mt, _ := f.m.MemoryType(0)
	if !mt.MaxByteLimitBelow4GiB() {
		// Native group offsets do not wrap at 2^32. Select the scalar tail
		// once for wrapping ranges, keeping ordinary groups unchanged.
		f.a.MovReg32(X16, counterReg)
		f.a.LslImm(X16, X16, 3, false)
		f.a.Add64(X16, X16, addrReg)
		f.a.LsrImm(X16, X16, 32, false)
		toWrapping = f.a.Cbnz64(X16)
	}

	group := f.a.Len()
	// The non-wrapping range proof covers all four loads. Form their native
	// base once and load adjacent values in pairs, retaining the four
	// independent modular accumulation chains.
	f.a.Add64(groupAddr, linMemReg, addrReg)
	f.a.LdpOffset(X16, X17, groupAddr, 0)
	f.a.Add64(accReg, accReg, X16)
	f.a.Add64(p1, p1, X17)
	f.a.LdpOffset(X16, X17, groupAddr, 16)
	f.a.Add64(p2, p2, X16)
	f.a.Add64(p3, p3, X17)
	f.a.AddImm32(addrReg, addrReg, 32)
	f.a.SubImm32(counterReg, counterReg, 4)
	f.a.CmpImm32(counterReg, 4)
	moreGroups := f.a.Bcond(condAE)
	_ = f.a.PatchBranch19(moreGroups, group)

	_ = f.a.PatchBranch19(toRemainder, f.a.Len())
	if toWrapping >= 0 {
		f.patchBranch19(toWrapping, f.a.Len())
	}
	noRemainder := f.a.Cbz32(counterReg)
	remainder := f.a.Len()
	f.a.LoadIdx(X16, linMemReg, addrReg, 0, 8, false, true)
	f.a.Add64(accReg, accReg, X16)
	f.a.AddImm32(addrReg, addrReg, 8)
	f.a.SubsImm32(counterReg, counterReg, 1)
	moreRemainder := f.a.Bcond(condNE)
	_ = f.a.PatchBranch19(moreRemainder, remainder)

	combine := f.a.Len()
	_ = f.a.PatchBranch19(firstDone, combine)
	_ = f.a.PatchBranch19(noRemainder, combine)
	f.a.Add64(accReg, accReg, p1)
	f.a.Add64(accReg, accReg, p2)
	f.a.Add64(accReg, accReg, p3)
	f.pinned = f.pinned.remove(groupAddr).remove(p3).remove(p2).remove(p1)
	f.release(groupAddr)
	f.release(p3)
	f.release(p2)
	f.release(p1)
	f.markLocalDirty(counter)
	f.markLocalDirty(addr)
	f.markLocalDirty(acc)
	f.setFactsForLocal(counter, 0)
	f.linearSumLoop = 0
	f.linearSumLoopDepth = 0
	f.stats.peep("linear-sum-unroll4")
	return true
}

type ctrlFrameEH struct {
	// cfTry only: one fixed native-stack handler record plus an ordered catch
	// dispatch table. Scalar exceptions carry at most two payload words; reference
	// catches copy those words into a fixed rooted exception slot before exposing
	// its stable frame-relative address.
	catches     []ehCatchClause
	targetSite  uint32
	recordIndex uint16
	refResults  uint16 // bit i: branch-result position i carries a rooted exception identity
}

func (f *zT1Body) ensureFrameEH(fr *ctrlFrame) *ctrlFrameEH {
	cold := f.ensureCtrlExtra(fr)
	if cold.eh == nil {
		cold.eh = new(ctrlFrameEH)
	}
	return cold.eh
}

func (f *zT1Body) ctrlRoots(fr *ctrlFrame) *ctrlFrameRoots {
	if fr.mergeIndex == 0 || int(fr.mergeIndex) > len(f.scratchState().ctrlRoots) {
		return nil
	}
	return &f.scratchState().ctrlRoots[fr.mergeIndex-1]
}

func (f *zT1Body) ensureCtrlRoots(fr *ctrlFrame) *ctrlFrameRoots {
	f.ensureCtrlMerge(fr)
	sc := f.scratchState()
	if sc.ctrlRoots == nil {
		sc.ctrlRoots = make([]ctrlFrameRoots, 0, initialCtrlMergeCapacity)
	}
	for len(sc.ctrlRoots) < int(fr.mergeIndex) {
		sc.ctrlRoots = append(sc.ctrlRoots, ctrlFrameRoots{})
	}
	return &sc.ctrlRoots[fr.mergeIndex-1]
}

func (f *zT1Body) ensureFrameGCRootFlags(fr *ctrlFrame) []bool {
	roots := f.ensureCtrlRoots(fr)
	n := fr.height + fr.paramN + fr.resultN
	if len(roots.flags) < n {
		flags := make([]bool, n)
		copy(flags, roots.flags)
		roots.flags = flags
	}
	return roots.flags[:n]
}

func (f *zT1Body) setFrameResultGCRoot(fr *ctrlFrame, index int) {
	flags := f.ensureFrameGCRootFlags(fr)
	flags[fr.height+fr.paramN+index] = true
	fr.set(ctrlHasResultGCRoots, true)
}

func (f *zT1Body) frameLoopSetLocals(fr *ctrlFrame) []uint16 {
	if cold := f.ctrlMerge(fr); cold != nil && cold.hasLoopSet() {
		start := int(cold.loopSetStart)
		return f.scratchState().loopSetLocals[start : start+cold.loopSetCount()]
	}
	return nil
}

func loopSetsLocal(locals []uint16, index uint32) bool {
	if index > uint32(^uint16(0)) {
		return false
	}
	key := uint16(index)
	lo, hi := 0, len(locals)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if locals[mid] < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(locals) && locals[lo] == key
}

func sortU32Arm64(s []uint32) {
	for i := 1; i < len(s); i++ {
		x := s[i]
		j := i - 1
		for j >= 0 && s[j] > x {
			s[j+1] = s[j]
			j--
		}
		s[j+1] = x
	}
}

type ehCatchClause struct {
	tag       uint32
	frame     uint32
	matchSite uint32
	kind      wasm.CatchKind
	scalarN   uint8
	payloadN  uint8
	rootIndex uint16
	// firstType is the machine type of payload 0, the only one delivered in a
	// register (single-result merge); wider payloads always go through slots.
	firstType machineType
	// gcParams marks tag parameters that are collector references and so
	// live in the GC lanes of the shared payload layout.
	gcParams uint8
}

// lane returns the payload lane of the clause tag's parameter i.
func (c *ehCatchClause) lane(i int) int {
	if c.gcParams&(1<<i) != 0 {
		return shared.EHGCLaneBase + i
	}
	return i
}

type coldEdge struct {
	site int
	code []byte
}

// --- operand-stack canonicalization ---

func typesOfVals(vals []wasm.ValType) []machineType {
	types := make([]machineType, len(vals))
	for i, val := range vals {
		types[i] = mtOf(val)
	}
	return types
}

func (f *zT1Body) gcRootFlags(roots []nodeID) []bool {
	var flags []bool
	for i, id := range roots {
		root := f.s.node(id)
		if root.elemKind() != ekValue || !root.st.hasGCRoot() {
			continue
		}
		if flags == nil {
			flags = make([]bool, len(roots))
		}
		flags[i] = true
	}
	return flags
}

// flushSuffix canonicalizes the stack and returns its logical types plus the
// physical slot where the last n logical operands begin. Logical depth and slot
// depth differ whenever values below the suffix include v128.
func (f *zT1Body) flushSuffix(n int) ([]machineType, int) {
	f.flush()
	types := f.currentLogicalTypes()
	return types, slotOfLogicalTypes(types, len(types)-n)
}

func (f *zT1Body) dropFlushedSuffix(types []machineType, n int) {
	f.setDepthTypes(types[:len(types)-n])
}

func (f *zT1Body) frameDepthTypes(base, suffix []machineType) []machineType {
	out := f.scratchState().tmpTypes[:0]
	out = append(out, base...)
	out = append(out, suffix...)
	f.scratchState().tmpTypes = out
	return out
}

func (f *zT1Body) setDepthTypes(types []machineType) {
	f.setDepthTypesWithGCRoots(types, nil)
}

// --- block types ---

func (f *zT1Body) indexedBlockType(r *wasm.Reader) (params, results, frameTypes []machineType, res0 machineType, err error) {
	x, e := r.I64()
	if e != nil {
		return nil, nil, nil, mtNone, e
	}
	ft, ok := f.m.TypeFunc(uint32(x))
	if x < 0 || !ok {
		return nil, nil, nil, mtNone, fmt.Errorf("bad blocktype index %d", x)
	}
	r0 := mtNone
	if len(ft.Results) > 0 {
		r0 = mtOf(ft.Results[0])
	}
	frameTypes = make([]machineType, len(ft.Params)+len(ft.Results))
	for i, typ := range ft.Params {
		frameTypes[i] = mtOf(typ)
	}
	for i, typ := range ft.Results {
		frameTypes[len(ft.Params)+i] = mtOf(typ)
	}
	return frameTypes[:len(ft.Params)], frameTypes[len(ft.Params):], frameTypes, r0, nil
}

const pollFreeLoopPhaseMaxLocals = 16

// --- control opcodes ---

const (
	// A record is [prev, saved SP, handler target, context anchor, tag, lanes...].
	// Root slots mirror [tag, lanes...] using the shared payload layout.
	// EH bodies keep the ordinary header; its spare word holds CustomCtx.
	frEHCustomCtxOff   = 0
	ehContextAnchorOff = 24 // descriptor zero, replacing the saved linear-memory word
	ehMaxPayloadWords  = shared.MaxEHTagPayloadWords
	ehRecordSlots      = 5 + shared.EHPayloadLanes
	ehRootSlots        = 1 + shared.EHPayloadLanes
	// Historical fixed reservation, kept for modules built without body bytes.
	legacyEHTryRecords  = 4
	legacyEHRootRecords = 4
	// Catch clauses are a growable list dispatched with ordinary branches;
	// the bound only keeps one try_table's dispatch within branch range.
	maxEHCatches         = 1024
	ehPrevOff            = 0
	ehSavedSPOff         = 8
	ehTargetOff          = 16
	ehTagOff             = 32
	offEHTagDirPtr       = abi.EHTagDirPtrOffset
	maxScaled64FrameDisp = 0xfff * 8
	ehReg                = X22
)

var ehStableInstanceContextOffsets = [...]int32{
	offTablePtr,
	offFuncRefDescPtr,
	offPassiveElemPtr,
	offGlobalsPtr,
	offPassiveDataPtr,
	offTableDirPtr,
	offMemoryDirPtr,
	offImportDispatchPtr,
}

// CustomCtx is the first ordinary context word and is activation-dynamic. The
// remaining ordinary prefix has the same order as this stable-field list. Make
// additions fail the build until this cold restore path is updated deliberately.
var _ [int(coreruntime.InstanceContextGCDomainOffset/8) - 1 - len(ehStableInstanceContextOffsets)]struct{}
var _ [len(ehStableInstanceContextOffsets) - (int(coreruntime.InstanceContextGCDomainOffset/8) - 1)]struct{}

// ehFrameRangeBase keeps the common small-frame path on a direct SP-relative
// LDR/STR while rebasing ranges which do not fit AArch64's scaled imm12 field.
func (f *zT1Body) ehFrameRangeBase(scratch Reg, off, last int32) (base Reg, baseOff int32) {
	if off >= 0 && int64(off)+int64(last) <= maxScaled64FrameDisp {
		return SP, off
	}
	f.leaDisp(scratch, SP, off, true)
	return scratch, 0
}

func (f *zT1Body) captureEHInstanceContext() {
	// X16 is the new record base; X17 is reserved scratch, never a live pin.
	// EH bodies retain the ordinary header and its otherwise unused first word.
	f.ld64(X17, linMemReg, -offCustomCtx)
	f.st64(SP, frEHCustomCtxOff, X17)
	// Descriptor zero owns both the stable home and native-context pointers.
	// Reuse the record's saved-linear-memory word so spills and roots never move.
	f.ld64(X17, linMemReg, -offFuncRefDescPtr)
	f.st64(X16, ehContextAnchorOff, X17)
}

func (f *zT1Body) restoreEHInstanceContext(recordOff int32) {
	// Keep the record address encodable even when locals extend beyond 32 KiB.
	f.leaDisp(ehReg, SP, recordOff, true)
	f.ld64(X16, ehReg, ehContextAnchorOff)
	f.ld64(linMemReg, X16, coreruntime.TableEntryHomeLinMemOffset)
	f.ld64(X16, X16, coreruntime.FuncRefContextOffset)
	for i, basedataOff := range ehStableInstanceContextOffsets {
		f.ld64(X17, X16, int32((i+1)*8))
		f.st64(linMemReg, -basedataOff, X17)
	}
	f.ld64(X17, X16, coreruntime.InstanceContextEHTagDirOffset)
	f.st64(linMemReg, -int32(abi.EHTagDirPtrOffset), X17)
	f.ld64(X17, X16, coreruntime.InstanceContextGCNativeViewOffset)
	// The GC view is beyond STUR's signed displacement; only reserved scratch
	// registers are free here, because call-free local pins may remain live.
	f.leaDisp(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset), true)
	f.st64(X16, 0, X17)
	if f.gcDisableLegacyHandleCast {
		// Reload pinned MUTATOR_CTX (X20) and CAGE_BASE (X19) so cross-instance
		// catch handlers never execute with a foreign instance's or non-GC callee's values.
		f.emitLoadV6GCRegs()
	}
	// The activation-specific value wins over the mutable native image.
	f.ld64(X17, SP, frEHCustomCtxOff)
	f.st64(linMemReg, -offCustomCtx, X17)
}

func exceptionPayloadMachineType(typ wasm.ValType) (machineType, bool) {
	if wasm.EqualValType(typ, wasm.I32) || wasm.EqualValType(typ, wasm.I64) || wasm.EqualValType(typ, wasm.F32) || wasm.EqualValType(typ, wasm.F64) {
		return mtOf(typ), true
	}
	if typ.Kind() == wasm.ValRef {
		// One word; exception root maps decide which reference words the
		// collector scans.
		return mtI64, true
	}
	return mtNone, false
}

func moduleTagType(m *wasm.Module, index uint32) (wasm.TagType, bool) {
	for i := range m.Imports {
		im := &m.Imports[i]
		if im.Type.Kind != wasm.ExternTag {
			continue
		}
		if index == 0 {
			return im.Type.TagType(), true
		}
		index--
	}
	if int(index) >= len(m.Tags) {
		return wasm.TagType{}, false
	}
	return m.Tags[index], true
}

func (f *zT1Body) opTryTable(r *wasm.Reader) error {
	f.localConstMask = 0
	paramTypes, resultTypes, frameTypes, res0, err := f.blockType(r)
	if err != nil {
		return err
	}
	n, err := r.U32()
	if err != nil {
		return err
	}
	if n > maxEHCatches {
		return fmt.Errorf("bounded exception handling supports at most %d catches per try_table", maxEHCatches)
	}
	pN, rN := len(paramTypes), len(resultTypes)
	if frameTypes == nil && res0 != mtNone {
		rN = 1
	}
	fr := ctrlFrame{kind: cfTry, paramN: pN, resultN: rN, branchN: uint32(rN), controlSite: -1, res0: res0, types: frameTypes}
	fr.set(ctrlEntryUnreachable, f.unreachable)
	eh := f.ensureFrameEH(&fr)
	for i := uint32(0); i < n; i++ {
		kindByte, err := r.Byte()
		if err != nil {
			return err
		}
		kind := wasm.CatchKind(kindByte)
		clause := ehCatchClause{kind: kind}
		switch kind {
		case wasm.CatchTag, wasm.CatchRef:
			clause.tag, err = r.U32()
			if err != nil {
				return err
			}
			tagType, ok := moduleTagType(f.m, clause.tag)
			if !ok {
				return fmt.Errorf("bounded exception handling catch tag %d is unavailable", clause.tag)
			}
			var ft wasm.CompType
			if !f.m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > ehMaxPayloadWords {
				return fmt.Errorf("bounded exception handling catch tag %d signature unavailable", clause.tag)
			}
			clause.scalarN = uint8(len(ft.Params))
			clause.payloadN = clause.scalarN
			for j, typ := range ft.Params {
				mt, ok := exceptionPayloadMachineType(typ)
				if !ok {
					return fmt.Errorf("bounded exception handling requires scalar or reference tag payloads")
				}
				if j == 0 {
					clause.firstType = mt
				}
				if shared.EHPayloadLane(f.m, typ, j) != j {
					clause.gcParams |= 1 << j
				}
			}
			if kind == wasm.CatchRef {
				if f.ehRootCount >= f.ehRootCap {
					return fmt.Errorf("exception root %d exceeds the %d reserved for this function", f.ehRootCount, f.ehRootCap)
				}
				clause.rootIndex = uint16(f.ehRootCount)
				f.ehRootCount++
				if clause.payloadN == 0 {
					clause.firstType = mtI64
				}
				clause.payloadN++
			}
		case wasm.CatchAll:
		case wasm.CatchAllRef:
			if f.ehRootCount >= f.ehRootCap {
				return fmt.Errorf("exception root %d exceeds the %d reserved for this function", f.ehRootCount, f.ehRootCap)
			}
			clause.rootIndex = uint16(f.ehRootCount)
			f.ehRootCount++
			clause.firstType = mtI64
			clause.payloadN = 1
		default:
			return fmt.Errorf("bounded exception handling rejects unknown catch kind %d", kind)
		}
		label, err := r.U32()
		if err != nil {
			return err
		}
		frame := len(f.ctrl) - 1 - int(label)
		if frame < 0 {
			return errBadLabel
		}
		clause.frame = uint32(frame)
		if f.ctrl[frame].branchArity() != int(clause.payloadN) {
			return fmt.Errorf("bounded exception handler payload arity mismatch")
		}
		if kind == wasm.CatchRef || kind == wasm.CatchAllRef {
			f.ensureFrameEH(&f.ctrl[frame]).refResults |= 1 << (clause.payloadN - 1)
		}
		f.ctrl[frame].set(ctrlRegMerge1, false)
		eh.catches = append(eh.catches, clause)
	}
	// An unreachable stack is polymorphic, so its depth may be below paramN.
	// Like block/loop/if, open the frame without a base-type prefix.
	if f.unreachable {
		f.pushCtrl(&fr)
		return nil
	}
	fr.height = f.depth() - fr.paramN
	f.setFrameBaseTypes(&fr, f.currentLogicalTypes()[:fr.height])
	if f.ehTryDepth >= f.ehTryCap {
		return fmt.Errorf("try_table record %d exceeds the %d reserved for this function", f.ehTryDepth, f.ehTryCap)
	}
	eh.recordIndex = uint16(f.ehTryDepth)
	f.ehTryDepth++
	f.reconcileLocals()
	f.flush()
	for i := range eh.catches {
		clause := &eh.catches[i]
		if clause.kind != wasm.CatchRef && clause.kind != wasm.CatchAllRef {
			continue
		}
		rootOff := f.ehRootOff(int(clause.rootIndex))
		// Root records follow the locals and may lie beyond LDR/STR's scaled
		// displacement. Small frames retain their original direct stores.
		base, baseOff := f.ehFrameRangeBase(X16, rootOff, (ehRootSlots-1)*8)
		for word := int32(0); word < ehRootSlots*8; word += 8 {
			f.st64(base, baseOff+word, ZR)
		}
		f.stats.peep("eh-root-init")
	}
	recordOff := f.ehRecordOff(int(eh.recordIndex))
	f.leaDisp(X16, SP, recordOff, true)
	f.st64(X16, ehPrevOff, ehReg)
	f.a.AddImm64(X17, SP, 0)
	f.st64(X16, ehSavedSPOff, X17)
	eh.targetSite = uint32(f.a.Adr(X17))
	f.recordPCRelative(int(eh.targetSite))
	f.st64(X16, ehTargetOff, X17)
	// An exceptional cross-instance return jumps directly to this frame and skips
	// the normal call continuation. Preserve the activation-dynamic values plus a
	// stable context anchor once per frame so any bounded handler can restore
	// shared-memory basedata without expanding every nested handler record.
	f.captureEHInstanceContext()
	f.a.MovReg64(ehReg, X16)
	f.pushCtrl(&fr)
	return nil
}

func (f *zT1Body) opThrow(r *wasm.Reader) error {
	tag, err := r.U32()
	if err != nil {
		return err
	}
	tagType, ok := moduleTagType(f.m, tag)
	if !ok {
		return fmt.Errorf("bounded exception handling throw tag %d is unavailable", tag)
	}
	var ft wasm.CompType
	if !f.m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > ehMaxPayloadWords {
		return fmt.Errorf("bounded exception handling tag signature unavailable")
	}
	types := f.currentLogicalTypes()
	if len(types) < len(ft.Params) {
		return fmt.Errorf("bounded exception handling payload stack underflow")
	}
	f.reconcileLocals()
	f.publishCalleeSavedLocalsForEH()
	if f.makesCalls && !f.usesCalls {
		// Catch routes reload eager pins, including throws within this frame.
		f.spillLocalsForCall()
	}
	f.flush()
	noHandler := f.zeroBranch(ehReg, true, true)
	// The handler restores its owner context and rederives cached globals from
	// cells, including module-pinned globals whose registers are authoritative
	// while wasm runs. Publish both before that exceptional edge; unhandled
	// throws take the ordinary trap path, which already does this.
	f.storeGlobalPins(X16, true)
	f.ld64(X16, linMemReg, -int32(offEHTagDirPtr))
	if tag <= 4095 {
		f.ld64(X16, X16, int32(tag*8))
	} else {
		f.a.MovImm64(X17, uint64(tag)*8)
		f.a.Add64(X16, X16, X17)
		f.ld64(X16, X16, 0)
	}
	f.st64(ehReg, ehTagOff, X16)
	base := len(types) - len(ft.Params)
	var gcLanes uint32
	for i, typ := range ft.Params {
		slot := slotOfLogicalTypes(types, base+i)
		lane := shared.EHPayloadLane(f.m, typ, i)
		gcLanes |= 1 << lane
		f.ld64(X16, SP, f.spillOff(slot))
		f.st64(ehReg, ehPayloadOff(lane), X16)
	}
	// GC lanes this tag leaves unused may hold an earlier exception's
	// references; clear them so a catch_all_ref root never scans a stale one.
	for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
		if gcLanes&(1<<lane) == 0 {
			f.st64(ehReg, ehPayloadOff(lane), ZR)
		}
	}
	f.ld64(X17, ehReg, ehSavedSPOff)
	f.ld64(X16, ehReg, ehTargetOff)
	f.a.AddImm64(SP, X17, 0)
	f.a.Br(X16)
	f.patchBranch19(noHandler, f.a.Len())
	f.trapAlways(trapUnhandledException)
	f.unreachable = true
	return nil
}

func (f *zT1Body) opThrowRef() error {
	types := f.currentLogicalTypes()
	if len(types) == 0 || types[len(types)-1] != mtI64 {
		return fmt.Errorf("bounded exception handling throw_ref requires an exception reference")
	}
	refSlot := slotOfLogicalTypes(types, len(types)-1)
	f.reconcileLocals()
	f.publishCalleeSavedLocalsForEH()
	if f.makesCalls && !f.usesCalls {
		// Catch routes reload eager pins, including throws within this frame.
		f.spillLocalsForCall()
	}
	f.flush()
	f.ld64(X16, SP, f.spillOff(refSlot))
	f.trapIfZero(X16, true, true, trapNullReference)
	noHandler := f.zeroBranch(ehReg, true, true)
	// X16 carries the exception object, so use the other fixed scratch while
	// making module and dirty pinned globals coherent for the handler's reload.
	f.storeGlobalPins(X17, true)
	for off := int32(0); off < ehRootSlots*8; off += 8 {
		f.ld64(X17, X16, off)
		f.st64(ehReg, ehTagOff+off, X17)
	}
	f.ld64(X17, ehReg, ehSavedSPOff)
	f.ld64(X16, ehReg, ehTargetOff)
	f.a.AddImm64(SP, X17, 0)
	f.a.Br(X16)
	f.patchBranch19(noHandler, f.a.Len())
	f.trapAlways(trapUnhandledException)
	f.unreachable = true
	return nil
}

func (f *zT1Body) emitEHCatchRoute(fr *ctrlFrame, clause *ehCatchClause) {
	target := &f.ctrl[int(clause.frame)]
	// emitEHHandler keeps the current record base in ehReg. Keep it there until
	// every payload is consumed; loading the previous handler earlier would force
	// large SP-relative accesses or require a third reserved scratch register.

	rootOff := int32(0)
	if clause.kind == wasm.CatchRef || clause.kind == wasm.CatchAllRef {
		rootOff = f.ehRootOff(int(clause.rootIndex))
		f.leaDisp(X17, SP, rootOff, true)
		for off := int32(ehTagOff); off < ehTagOff+ehRootSlots*8; off += 8 {
			f.ld64(X16, ehReg, off)
			f.st64(X17, off-ehTagOff, X16)
		}
	}

	loadPayload := func(reg Reg, i int) {
		if i == int(clause.scalarN) {
			f.a.MovReg64(reg, X17)
			return
		}
		f.ld64(reg, ehReg, ehPayloadOff(clause.lane(i)))
	}
	if target.has(ctrlRegMerge1) && clause.payloadN == 1 {
		if clause.scalarN == 0 {
			f.a.MovReg64(mergeReg, X17)
		} else if clause.firstType.isFloat() {
			f.fld(mergeFReg, ehReg, ehPayloadOff(0), clause.firstType == mtF64)
		} else {
			loadPayload(mergeReg, 0)
		}
	} else {
		toSlot := slotsOfTypes(f.frameBaseTypes(target))
		for i := 0; i < int(clause.payloadN); i++ {
			loadPayload(X16, i)
			f.st64(SP, f.spillOff(toSlot+i), X16)
		}
	}
	// The catch continuation owns the previous handler. Delay this load until the
	// record base is no longer needed for payload and rooted-reference copies.
	f.ld64(ehReg, ehReg, ehPrevOff)

	// A throw skips the ordinary post-call eager reload. Direct throws in this
	// frame publish the same slots before unwinding; call-free pins stay live.
	if f.makesCalls && !f.usesCalls {
		f.reloadLocalsForCall()
	}
	// Use the same pinSlot-indexed snapshot as control-frame merges.
	var savedState packedLocStates
	if f.usesCalls {
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			savedState.set(slot, f.locals[x].state)
			f.locals[x].state = lsMem
		}
	}
	f.convergeBranchLocals(target)
	f.restoreBranchHandlers(int(clause.frame))
	f.branchJump(target)
	if f.usesCalls {
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			f.locals[x].state = savedState.get(slot)
		}
	}
}

func (f *zT1Body) emitEHHandler(fr *ctrlFrame) {
	eh := f.ensureFrameEH(fr)
	recordOff := f.ehRecordOff(int(eh.recordIndex))
	handlerPos := f.a.Len()
	f.patchAdr(int(eh.targetSite), handlerPos)
	// A handler jump bypasses the normal cross-instance call continuation. Restore
	// every per-instance basedata pointer before dispatch so tag matching and the
	// catch continuation observe the owner, even when caller and callee share Memory.
	f.restoreEHInstanceContext(recordOff)
	if f.memSizeReg != regNone {
		f.loadMemoryCache()
	}
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()
	// Keep one rebased record pointer through dispatch and matched catch routes.
	// EH records follow locals, so direct SP-relative loads would fail above 32 KiB.
	f.leaDisp(ehReg, SP, recordOff, true)

	dispatchN := len(eh.catches)
	for i := range eh.catches {
		clause := &eh.catches[i]
		if clause.kind == wasm.CatchAll || clause.kind == wasm.CatchAllRef {
			clause.matchSite = uint32(f.a.Branch())
			dispatchN = i + 1
			break
		}
		f.ld64(X17, linMemReg, -int32(offEHTagDirPtr))
		if clause.tag <= 4095 {
			f.ld64(X17, X17, int32(clause.tag*8))
		} else {
			f.a.MovImm64(X16, uint64(clause.tag)*8)
			f.a.Add64(X17, X17, X16)
			f.ld64(X17, X17, 0)
		}
		f.ld64(X16, ehReg, ehTagOff)
		f.cmpRR(X16, X17, true)
		clause.matchSite = uint32(f.a.Bcond(condE))
	}

	// Forward unmatched exceptions with the two reserved backend scratches. X9
	// may hold a call-free pin that the outer catch legitimately keeps live. Keep
	// the record base in X16 so frames beyond LDR's 32 KiB scaled-offset range also
	// work, and use the soon-to-be-replaced EH register as the copy temporary.
	f.a.MovReg64(X16, ehReg)
	f.ld64(X17, X16, ehPrevOff)
	noPrevious := f.zeroBranch(X17, true, true)
	for off := int32(ehTagOff); off < ehTagOff+ehRootSlots*8; off += 8 {
		f.ld64(ehReg, X16, off)
		f.st64(X17, off, ehReg)
	}
	f.a.MovReg64(ehReg, X17)
	f.ld64(X16, X17, ehTargetOff)
	f.ld64(X17, X17, ehSavedSPOff)
	f.a.AddImm64(SP, X17, 0)
	f.a.Br(X16)
	f.patchBranch19(noPrevious, f.a.Len())
	f.trapAlways(trapUnhandledException)

	for i := 0; i < dispatchN; i++ {
		clause := &eh.catches[i]
		if clause.kind == wasm.CatchAll || clause.kind == wasm.CatchAllRef {
			f.patchBranch26(int(clause.matchSite), f.a.Len())
		} else {
			f.patchBranch19(int(clause.matchSite), f.a.Len())
		}
		f.emitEHCatchRoute(fr, clause)
	}
}

// restorePreviousEHHandler leaves the innermost try record without relying on a
// direct SP displacement. Large local frames can place every EH record beyond
// AArch64 LDR's 32 KiB scaled-immediate range.
func (f *zT1Body) restorePreviousEHHandler(recordOff int32) {
	base, baseOff := f.ehFrameRangeBase(X16, recordOff, ehPrevOff)
	f.ld64(ehReg, base, baseOff+ehPrevOff)
}

func (f *zT1Body) brOnNull(r *wasm.Reader) error {
	value := f.popValue()
	gcRoot := value.st.hasGCRoot()
	ref := f.materialize(value)
	idx, err := r.U32()
	if err != nil {
		f.release(ref)
		return err
	}
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		f.release(ref)
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	f.pinned = f.pinned.add(ref)
	f.convergeBranchLocals(fr)
	d := f.depth()
	f.flush()
	f.pinned = f.pinned.remove(ref)
	over := f.zeroBranch(ref, true, false)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len())
	e := f.pushReg(ref, mtI64)
	e.st.setGCRoot(gcRoot)
	if f.gcDisableLegacyHandleCast {
		f.v6NonNullStackID = f.s.id(e)
	}
	return nil
}

func (f *zT1Body) brOnNonNull(r *wasm.Reader) error {
	value := f.popValue()
	gcRoot := value.st.hasGCRoot()
	ref := f.materialize(value)
	idx, err := r.U32()
	if err != nil {
		f.release(ref)
		return err
	}
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		f.release(ref)
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	if fr.has(ctrlRegMerge1) && fr.branchArity() == 1 {
		if gcRoot && f.tracksGCFrameRoots() {
			f.setFrameResultGCRoot(fr, 0)
		}
		f.pinned = f.pinned.add(ref)
		f.convergeBranchLocals(fr)
		f.flush()
		f.pinned = f.pinned.remove(ref)
		over := f.zeroBranch(ref, true, true)
		f.a.MovReg64(f.frameMergeGPReg(fr), ref)
		f.restoreBranchHandlers(fi)
		f.branchJump(fr)
		f.patchBranch19(over, f.a.Len())
		f.release(ref)
		return nil
	}
	f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
	f.convergeBranchLocals(fr)
	allTypes := append([]machineType(nil), f.currentLogicalTypes()...)
	d := len(allTypes)
	refSlot := slotsOfTypes(allTypes) - 1
	f.flush()
	condition := f.allocReg(0)
	f.ld64(condition, SP, f.spillOff(refSlot))
	f.release(condition)
	over := f.zeroBranch(condition, true, true)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len())
	_ = f.popValue()
	return nil
}

// brOnCastResult consumes the helper's i32 match result while leaving the
// original reference at the top of the logical stack. Both edges retain the
// same compact reference identity; validation supplies only the refined type.
func (f *zT1Body) brOnCastResult(idx uint32, branchOnMatch bool) error {
	matched, owned := f.materializeRead(f.popValue())
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		if owned {
			f.release(matched)
		}
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	f.pinned = f.pinned.add(matched)
	f.convergeBranchLocals(fr)
	d := f.depth()
	f.flush()
	f.pinned = f.pinned.remove(matched)
	if owned {
		f.release(matched)
	}
	skipCond := condE
	if !branchOnMatch {
		skipCond = condNE
	}
	over := f.zeroBranch(matched, false, skipCond == condE)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len())
	return nil
}

func skipImmediatesWithMemory64(r *wasm.Reader, op byte, memory64 bool) error {
	if memory64 {
		return wasm.SkipInstructionImmediateWithMemarg64(r, op, true)
	}
	return skipImmediates(r, op)
}

// skipImmediates advances over a dead-code opcode's operands without emitting.
func skipImmediates(r *wasm.Reader, op byte) error {
	switch {
	case op == 0x10: // call
		_, err := r.U32()
		return err
	case op == 0x11: // call_indirect
		if _, err := r.U32(); err != nil {
			return err
		}
		_, err := r.U32()
		return err
	case op == 0x0C || op == 0x0D: // br / br_if
		_, err := r.U32()
		return err
	case op >= 0x20 && op <= 0x26: // local.*/global.*/table.get/set
		_, err := r.U32()
		return err
	case op >= 0x28 && op <= 0x3E: // memarg
		if _, err := r.U32(); err != nil {
			return err
		}
		_, err := r.U32()
		return err
	case op == 0x3F || op == 0x40: // memory.size/grow
		_, err := r.U32()
		return err
	case op == 0x41: // i32.const
		_, err := r.I32()
		return err
	case op == 0x42: // i64.const
		_, err := r.I64()
		return err
	case op == 0x43: // f32.const
		return r.Step(4)
	case op == 0x44: // f64.const
		return r.Step(8)
	case op == 0xd0 || op == 0xd2: // ref.null / ref.func
		_, err := r.U32()
		return err
	case op == 0xfc: // misc prefix: sub-opcode + its own immediates
		sub, err := r.U32()
		if err != nil {
			return err
		}
		switch sub {
		case 8, 12: // memory.init/table.init: segment index + memory/table index
			if _, err := r.U32(); err != nil {
				return err
			}
			_, err = r.U32()
			return err
		case 9, 13: // data.drop / elem.drop: one index
			_, err := r.U32()
			return err
		case 10, 14: // memory.copy/table.copy: two indexes
			if _, err := r.U32(); err != nil {
				return err
			}
			_, err = r.U32()
			return err
		case 11, 15, 16, 17: // memory.fill/table.grow/table.size/table.fill
			_, err := r.U32()
			return err
		}
		return nil
	case op == 0xfb || op == 0xfd: // GC/SIMD prefixes have subopcode-specific immediates.
		return wasm.SkipInstructionImmediate(r, op)
	}
	return nil
}

// brTableJumpMin is the label count at which br_table switches from a linear
// cmp/jne chain to an indirect jump table.
const brTableJumpMin = 5

func align4(n int) int { return (n + 3) &^ 3 }

// ehPayloadOff is the record offset of exception payload word i.
func ehPayloadOff(i int) int32 { return ehTagOff + 8 + int32(i)*8 }

// inspectCountedLoopLatchTail shares the exact decrement/backedge proof with
// header alignment. The reader starts just after local.get counter.
func inspectCountedLoopLatchTail(r *wasm.Reader, x int) (int, bool) {
	r2 := *r
	op, err := r2.Byte()
	if err != nil || op != 0x41 {
		return 0, false
	}
	one, err := r2.I32()
	if err != nil || one != 1 {
		return 0, false
	}
	for _, want := range []byte{0x6b, 0x21} { // i32.sub; local.set
		op, err = r2.Byte()
		if err != nil || op != want {
			return 0, false
		}
	}
	set, err := r2.U32()
	if err != nil || int(set) != x {
		return 0, false
	}
	op, err = r2.Byte()
	if err != nil || op != 0x0c {
		return 0, false
	}
	label, err := r2.U32()
	if err != nil || label != 0 {
		return 0, false
	}
	latchEnd := r2.Offset()
	for range 2 {
		op, err = r2.Byte()
		if err != nil || op != 0x0b {
			return 0, false
		}
	}
	return latchEnd, true
}

var countedLoopBodyAlignEnabled = true

// A zero-test header alone is also used by pointer-chasing loops. Only align
// the post-test body when its sole backedge is the countdown latch emitted by
// tryCountedLoopLatch; otherwise preserve ordinary header alignment.
func (f *zT1Body) countedLoopBodyHasLatch(r wasm.Reader, counter int) bool {
	if r.BytesLeft() > 4096 {
		return false
	}
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil || op < 0x20 {
			return false
		}
		if f.classifier.ClassifyInto(&r, op, &imm) != nil {
			return false
		}
		if op == 0x20 && int(imm.Index) == counter {
			if _, ok := inspectCountedLoopLatchTail(&r, counter); ok {
				return true
			}
		}
	}
	return false
}

// BuildExceptionRootMaps describes reference payloads copied into each
// function's exception root slots.
func BuildExceptionRootMaps(m *wasm.Module) ([]nativeabi.FunctionRootMap, error) {
	return shared.BuildExceptionRootMaps(m, shared.EHRootMapConfig{
		FrameHdrBytes:    frameHdrBytes,
		EHRecordSlots:    ehRecordSlots,
		EHRootSlots:      ehRootSlots,
		EHMaxPayload:     ehMaxPayloadWords,
		LegacyTryRecords: legacyEHTryRecords,
		LegacyRootRecs:   legacyEHRootRecords,
		LocalSlots: func(ft *wasm.CompType, locals wasm.Locals) (int, error) {
			if _, err := countLocals(ft.Params, locals); err != nil {
				return 0, err
			}
			nLocalSlots := 0
			for _, typ := range ft.Params {
				nLocalSlots += mtOf(typ).stackSlots()
			}
			for _, run := range locals.Runs {
				nLocalSlots += int(run.Count) * mtOf(run.Type).stackSlots()
			}
			return nLocalSlots, nil
		},
	})
}

var loopLocalParamsEnabled = true

// The proof excludes nested loops, so only one optimized loop can be active.
// Keep this cold data off the ordinary control-frame and merge arenas.
type loopLocalParamHomes struct {
	depth uint32 // control-frame index plus one
	local [4]uint16
}

// Consume parameters from top to bottom, as the leading local.set sequence
// would. setLocal preserves outstanding reads before each write, including
// overlapping deferred argument trees and rotations of destination locals.
func (f *zT1Body) bindLoopLocalParams(homes loopLocalParamHomes, count int) {
	for _, local := range homes.local[:count] {
		if local < 64 {
			f.localWritten |= uint64(1) << local
		}
		f.setLocal(nil, int(local), false)
		f.setFactsForLocal(int(local), 0)
	}
}

// A forward-only suffix without another read makes the local unobservable.
// Reject branches and new loops: they could revisit a read before this suffix.
// An inline reader ends at its callee boundary; the next splice reinitializes
// its private locals before any new read.
func (f *zT1Body) remainderLocalUnread(reg Reg, after ...*wasm.Reader) bool {
	if len(after) != 1 || after[0] == nil {
		return false
	}
	end := len(f.locals)
	if f.localBase == 0 {
		end = f.nLocals
	}
	local := -1
	for x := f.localBase; x < end; x++ {
		r, floating, pinned := f.pinReg(x)
		if pinned && !floating && r == reg {
			if local != -1 {
				return false
			}
			local = x - f.localBase
		}
	}
	if local < 0 {
		return false
	}
	suffix := *after[0]
	start := suffix.Offset()
	var imm wasm.InstructionImmediate
	for n := 0; n < 128 && suffix.Offset()-start < 512; n++ {
		op, err := suffix.Byte()
		if err != nil {
			return false
		}
		if !(op == 0x01 || op == 0x02 || op == 0x04 || op == 0x05 || op == 0x0b || op >= 0x1a && op <= 0x1c || op >= 0x20 && op <= 0x22 || op >= 0x41 && op <= 0xc4) || f.classifier.ClassifyInto(&suffix, op, &imm) != nil {
			return false
		}
		if op == 0x20 && imm.Index == uint32(local) {
			return false
		}
		if !suffix.HasNext() {
			return op == 0x0b
		}
	}
	return false
}

// Recognize a constant-entry positive induction loop with exactly one counter
// write and one canonical conditional backedge. The latch either compares with
// a higher constant limit or branches on the updated value while progressing to
// zero through one final i32 wrap. Divisibility proves exact termination. The
// returned range covers values observed by the body before the latch update.
// No trapping check is hoisted.
func (f *zT1Body) proveRootLoopRange(body []byte, known uint64, entries *[64]uint32) (local uint8, minimum, maximum uint32) {
	return f.scanRootLoopRange(body, known, entries, false)
}

func (f *zT1Body) scalarLoopFloatLiteral(site int) (uint64, bool, bool) {
	sc := f.scratchState()
	for _, c := range sc.floatPool {
		if c.v128 {
			continue
		}
		for head := c.head; head != 0; {
			s := sc.floatPoolSites[head-1]
			if int(s.off) == site {
				return c.bits, c.f64, true
			}
			head = s.next
		}
	}
	return 0, false, false
}

// Bound proof work as well as copied code. Pending exits and relocations can
// include an arbitrarily large prefix from earlier loops in the same function.
// Exhaustion retains ordinary lowering without modifying code or metadata.
const scalarLoopMetadataLimit = 256

type scalarLoopMetadataBudget struct {
	remaining int
	stats     *CodegenStats
}

var straightLineBlockEnabled = true

var nestedFallthroughIfEnabled = true

// Ordinary blocks have no header branch site (-1). This distinct sentinel
// records the proven fallthrough-only frame without consuming packed flag bits.
const straightLineBlockSite = -2
