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
	"slices"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
)

func (f *fn) compactCallRelocField(value int) uint32 {
	if value < 0 || uint64(value) >= uint64(invalidCallRelocField) {
		f.setRepresentationLimit(functionRepresentationCallReloc)
		return 0
	}
	return uint32(value)
}

func (f *fn) newCallReloc(at, target int, internal bool) callReloc {
	return callReloc{
		at:       f.compactCallRelocField(at),
		target:   f.compactCallRelocField(target),
		internal: internal,
	}
}

func preparedDirectFloatSig(ft *wasm.CompType) bool {
	if len(ft.Params) > len(fpArgRegs) || len(ft.Results) > len(fpArgRegs) {
		return false
	}
	for _, typ := range ft.Params {
		if !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isFloatValType(typ) {
			return false
		}
	}
	return true
}

func preparedDirectMixedSig(ft *wasm.CompType) bool {
	if len(ft.Params) > 4 || len(ft.Results) > 4 || len(ft.Results) > 2 && !sigHasMixedWideResults(ft) {
		return false
	}
	for _, typ := range ft.Params {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	for _, typ := range ft.Results {
		if !isIntValType(typ) && !isFloatValType(typ) {
			return false
		}
	}
	return !preparedDirectIntSig(ft) && !preparedDirectFloatSig(ft)
}

func stagedTailRegisterABI(ft *wasm.CompType, staged bool) bool {
	return sigFitsRegABI(ft) || staged && sigFitsReferenceResultRegABI(ft)
}

func (f *fn) callOp(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.functionSignature(idx)
	if !ok {
		return fmt.Errorf("call: unknown function %d", idx)
	}
	imported := f.importedFunctionCount()
	if int(idx) < imported && f.customInstructions != nil {
		if custom, ok := f.customInstructions[idx]; ok && (pluginARM64Lowering(custom) != nil || instructionRecipeEligible(custom)) {
			// Native lowering replaces the source call without a return address.
			// Consume its mask so later calls retain their source-site liveness.
			f.consumeGCFrameCallsite()
			return f.emitCustomInstruction(custom, ft)
		}
	}
	// Auto-inlining (WAGO_INLINE): splice a straight-line leaf callee's body here
	// instead of emitting a call. The frame reserved the callee's locals past
	// f.nLocals in this caller; the splice binds params, zeroes declared locals, and
	// runs the body with localBase set. Straight-line callees touch no control frame,
	// so this is a pure operand-stack/local transform.
	if !f.inlineTargets.empty() {
		if t := f.inlineTargets.target(int(idx)); t != nil {
			if _, ok := f.inlineBase[int(idx)]; ok && (!t.recursive() || f.inlineDepth < recursiveInlineDepth) && !(t.inlineInLoopIsRegressive() && f.inCallSiteLoop()) && (!t.usesExpandedBudget() || f.inlineExpandedBytes+len(t.body) <= inlineMaxCallerGrowthBytes) {
				if t.usesExpandedBudget() {
					f.inlineExpandedBytes += len(t.body)
				}
				f.consumeGCFrameCallsite()
				return f.inlineCall(t, r)
			}
		}
	}
	if int(idx) < imported {
		if f.importBindings != nil && int(idx) < len(f.importBindings) && (f.importBindings[idx].Dynamic || f.importBindings[idx].CrossInstance) {
			return f.emitDynamicHostOrCrossInstance(f.importBindings[idx], ft)
		}
		// A module with any returning host import uses the synchronous control
		// frame for ALL its host calls, so the async log and the control frame
		// never both occupy offCustomCtx. Otherwise void imports keep the cheaper
		// async log-and-replay path.
		if f.syncHostCalls || len(ft.Results) != 0 {
			return f.callHostSync(int(idx), ft) // synchronous re-entry
		}
		return f.callHost(int(idx), ft) // void: async log-and-replay
	}
	// `call f; local.set x` fusion: an int-only register-ABI call whose single
	// int result feeds a pinned local moves X0 straight into the local's
	// register — no intermediate result register, no separate set lowering.
	hint := -1
	if f.opt(optRegABI) && ((sigFitsRegABI(ft) && sigIsIntOnly(ft)) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft) && sigIsV6GPOnly(ft))) && len(ft.Results) == 1 {
		r2 := *r // peek past the call without committing
		if b, err := r2.Byte(); err == nil && b == 0x21 {
			if x, err := r2.U32(); err == nil {
				if pr, isFloat, ok := f.pinReg(int(x)); ok && !isFloat && pr != regNone {
					// All operand-stack refs to x are flushed to slots by the call
					// sequence itself, so skipping setLocal's realizeLocalRefs is safe.
					f.stats.peep("call-localset-fuse")
					hint = int(x)
					if err := r.JumpTo(r2.Offset()); err != nil {
						return err
					}
				}
			}
		}
	}
	return f.callInternal(int(idx)-imported, ft, hint)
}

func (f *fn) gcFramePrefixRoots(roots []nodeID, n int) []bool {
	if !f.tracksGCFrameRoots() || n <= 0 {
		return nil
	}
	flags := f.scratchState().tmpGCRoots2[:0]
	for _, id := range roots[:n] {
		root := f.s.node(id)
		flags = append(flags, root.elemKind() == ekValue && root.st.hasGCRoot())
	}
	f.scratchState().tmpGCRoots2 = flags
	return flags
}

// callInternal lowers a direct call to another local function. Integer-only
// callees use the fast register ABI (args/result in registers); others go
// through the wrapper (sp-buffer) ABI.
func (f *fn) callInternal(localIdx int, ft *wasm.CompType, resHint int) error {
	calleeNoGC := f.gcDisableLegacyHandleCast && localIdx >= 0 && localIdx < len(f.v6FuncNoGC) && f.v6FuncNoGC[localIdx]
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		if calleeNoGC {
			if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
				f.gcCallsiteIndex++
			}
		} else {
			rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
			defer func() { f.gcCallDeadRefMask = 0 }()
		}
	}
	relocBase := len(f.relocs)
	finishRoots := func() {
		if !recordRoots {
			return
		}
		if len(f.relocs) != relocBase+1 {
			f.gcFrameRoots.Exact = false
			return
		}
		f.gcFrameRoots.RecordCallsite(uint32(f.relocs[relocBase].at+4), 0, rootOffsets)
	}
	f.flushV6HoistedAllocPtr()
	if f.opt(optRegABI) && (stagedTailRegisterABI(ft, f.stagedTailDescriptors) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft))) {
		if sigIsIntOnly(ft) || (f.gcDisableLegacyHandleCast && sigIsV6GPOnly(ft)) {
			f.stats.call(callKindRegisterABI)
			preservesPins := f.directCalleePreservesPins(localIdx)
			if recordRoots {
				// Exact caller maps name frame slots. Force the ordinary spill-managed
				// call path even for a leaf that could otherwise preserve caller pins.
				preservesPins = false
			}
			f.emitRegisterCall(localIdx, ft, resHint, preservesPins)
		} else {
			f.stats.call(callKindMixed)
			f.emitMixedRegisterCall(localIdx, ft)
		}
		finishRoots()
		f.reloadV6HoistedAllocPtr()
		return nil
	}
	f.stats.call(callKindWrapper)
	f.emitWrapperCall(ft, func() {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, false))
	})
	finishRoots()
	f.reloadV6HoistedAllocPtr()
	return nil
}

func (f *fn) prepareGCFrameCallsite(paramCount int) ([]uint32, bool) {
	if buildfeatures.GC == 0 {
		return nil, false
	}
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return nil, false
	}
	siteIndex := f.gcCallsiteIndex
	f.gcCallsiteIndex++
	if siteIndex >= plan.CallMaskCount() {
		plan.Exact = false
		return nil, false
	}
	roots := f.rootsBottomToTop()
	if paramCount < 0 || paramCount > len(roots) {
		plan.Exact = false
		return nil, false
	}
	f.materializeGCFrameLocalsAt(siteIndex, true)
	offsets := f.scratchState().tmpGCOffsets[:0]
	defer func() {
		if uint64(cap(offsets))*4 <= shared.MaxRetainedGCCallsiteOffsetBytes {
			f.scratchState().tmpGCOffsets = offsets[:0]
		} else {
			f.scratchState().tmpGCOffsets = nil
		}
	}()
	f.gcCallDeadRefMask = 0
	if plan.Conservative {
		for _, loc := range plan.Locals {
			offsets = append(offsets, loc.Offset)
		}
	} else {
		var allRefMask, liveRefMask uint64
		for _, loc := range plan.Locals {
			if loc.Index < 64 {
				allRefMask |= 1 << loc.Index
			}
		}
		if !plan.VisitLiveLocals(siteIndex, true, func(root int) {
			loc := plan.Locals[root]
			offsets = append(offsets, loc.Offset)
			if loc.Index < 64 {
				liveRefMask |= 1 << loc.Index
			}
		}) {
			plan.Exact = false
			return nil, false
		}
		f.gcCallDeadRefMask = allRefMask &^ liveRefMask
	}
	hidden := len(roots) - paramCount
	slot := 0
	for i, id := range roots {
		root := f.s.node(id)
		if i < hidden && root.elemKind() == ekValue && root.st.hasGCRoot() {
			off := f.spillOff(slot)
			if off < 0 {
				plan.Exact = false
				return nil, false
			}
			offsets = append(offsets, uint32(off))
		}
		slot += rootMachineType(root).stackSlots()
	}
	for _, off := range plan.FixedOffsets() {
		offsets = append(offsets, off+uint32(f.calleeSaveBytes))
	}
	slices.Sort(offsets)
	return offsets, true
}

// emitRegisterCall lowers an internal call to a register-ABI function: the top p
// operands become the argument registers (via a parallel move), the callee is
// entered at its internal entry, and the single result is taken from X0.
// resHint >= 0 fuses a following `local.set resHint`: X0 moves straight into
// the pinned local's register instead of an allocated result register.
func (f *fn) emitRegisterCall(localIdx int, ft *wasm.CompType, resHint int, preservesPins bool) {
	f.emitRegisterCallVia(ft, resHint, preservesPins, localIdx, regNone)
}

// emitRegisterCallVia emits either a direct internal BL (localIdx >= 0) or an
// indirect BLR. Explicit operands avoid allocating a closure at every wasm call.
func (f *fn) emitRegisterCallVia(ft *wasm.CompType, resHint int, preservesPins bool, localIdx int, indirect Reg) uint32 {
	f.v6StructBaseLocal = 0
	f.v6LastRefTestX15 = false
	if indirect != regNone {
		// Argument staging owns X0-X7, including a target selected under pressure.
		f.a.MovReg64(X17, indirect)
		indirect = X17
	}
	p, rN := len(ft.Params), len(ft.Results)
	allRoots := f.rootsBottomToTop()
	d := len(allRoots)
	allTypes := f.logicalTypes(allRoots)
	belowTypes := append(f.scratchState().tmpTypes2[:0], allTypes[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowSlots := slotsOfTypes(belowTypes)
	belowGCRoots := f.gcFramePrefixRoots(allRoots, d-p)
	if !preservesPins {
		f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call (scratch is free here)
	}

	// Materialization preserves these roots without reusing their slice.
	argRoots := allRoots[d-p:]

	// Capture register args and overlapping slots before the lower stack flush.
	moves := f.scratchState().tmpMoves[:0]
	deferred := f.scratchState().tmpDeferred[:0]
	for i := 0; i < p; i++ {
		root := f.s.node(argRoots[i])
		if f.opt(optBorrowedRegisterArgs) && (ft.Params[i] == wasm.I32 || ft.Params[i] == wasm.I64) {
			if _, _, _, ok := f.pinnedImmediateCallArgument(root); ok {
				deferred = append(deferred, deferredArg{target: intArgRegs[i], root: argRoots[i]})
				f.stats.peep("register-call-immediate-arg")
				continue
			}
		}
		capture := root.isDeferred()
		if root.elemKind() == ekValue {
			switch root.st.kind {
			case stReg, stLocalReg, stGlobReg, stMemRef, stFPSpill:
				capture = true
			case stSlot:
				capture = root.st.slotIndex() < belowSlots
			}
		}
		if capture {
			var reg Reg
			if f.opt(optBorrowedRegisterArgs) && root.elemKind() == ekValue && root.st.kind == stLocalReg &&
				(ft.Params[i] == wasm.I32 || ft.Params[i] == wasm.I64 || (f.gcDisableLegacyHandleCast && ft.Params[i].Kind() == wasm.ValRef)) {
				// The local pin is stable through the lower-stack flush and
				// spillLocalsForCall only stores it. Parallel moves resolve
				// staging aliases before the callee can clobber this register.
				reg = root.st.reg
				f.stats.peep("register-call-borrowed-arg")
			} else {
				reg = f.materialize(root) // includes deferred loads
			}
			f.pinned = f.pinned.add(reg)
			moves = append(moves, regMove{dst: intArgRegs[i], src: reg})
		} else {
			deferred = append(deferred, deferredArg{target: intArgRegs[i], root: argRoots[i]})
		}
	}
	calleeNoGC := f.gcDisableLegacyHandleCast && localIdx >= 0 && localIdx < len(f.v6FuncNoGC) && f.v6FuncNoGC[localIdx]
	savedNoGC := f.v6NoGC
	if calleeNoGC {
		f.v6NoGC = true
	}
	var argResGP regMask
	for i := 0; i < p && i < len(intArgRegs); i++ {
		argResGP = argResGP.add(intArgRegs[i])
	}
	for i := 0; i < len(ft.Results) && i < len(intArgRegs); i++ {
		argResGP = argResGP.add(intArgRegs[i])
	}
	var skipBelowMask uint64
	var preservedBelow [8]storage
	if p > 0 {
		if f.ehTryDepth == 0 {
			nBelow := d - p
			if nBelow > len(preservedBelow) {
				nBelow = len(preservedBelow)
			}
			for i := 0; i < nBelow; i++ {
				br := f.s.node(allRoots[i])
				if br.elemKind() != ekValue {
					continue
				}
				if br.st.kind == stConst && br.st.typ != mtV128 && !br.st.hasGCRoot() {
					skipBelowMask |= uint64(1) << uint(i)
					preservedBelow[i] = br.st
					continue
				}
				if br.st.kind == stLocalReg && br.st.typ != mtV128 {
					locIdx := int(br.st.aux)
					if locIdx != resHint && locIdx < len(f.locals) && !(f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(locIdx))) {
						preserved := f.calleeSavedABI && f.isCalleeSavedLocalIndex(locIdx)
						if !preserved && localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].valid {
							d := f.locals[locIdx]
							if d.reg != regNone {
								if d.isFloat {
									preserved = !f.calleeClobbers[localIdx].fp.has(d.reg)
								} else {
									preserved = !(f.calleeClobbers[localIdx].gp.union(argResGP)).has(d.reg)
								}
							}
						}
						if preserved {
							skipBelowMask |= uint64(1) << uint(i)
							preservedBelow[i] = br.st
						}
					}
				}
			}
		}
		f.stats.addCallFlush()
		f.flushBelowSkipping(f.s.node(argRoots[0]), skipBelowMask) // operands below the args → canonical slots
	} else {
		f.stats.addCallFlush()
		f.flush()
	}
	// Store dirty pinned locals BEFORE the argument staging: a pinned local may
	// live in an argument register (X5-X7 for 6+-arg calls) or be clobbered by the
	// staging below. Argument sources remain protected until the parallel moves
	// resolve all aliases. Lazy reload on the next read — WARP's STACK_REG model.
	reloadGP, reloadFP := ^regMask(0), ^regMask(0)
	if f.calleeSavedABI {
		reloadGP &^= f.calleeSavedGPMask
		reloadFP &^= f.calleeSavedFPMask
	}
	if !preservesPins {
		f.discardDeadTerminalCallLocals()
		if localIdx >= 0 && localIdx < len(f.calleeClobbers) && f.calleeClobbers[localIdx].valid {
			// Wave-0 exact callee clobber summary: spill/invalidate only the
			// physical GP and FP registers actually written by this leaf callee
			// or by argument staging / return values.
			f.publishCalleeSavedLocalsForEH()
			gpClobbers := f.calleeClobbers[localIdx].gp.union(argResGP)
			fpClobbers := f.calleeClobbers[localIdx].fp
			if f.calleeSavedABI {
				gpClobbers &^= f.calleeSavedGPMask
				fpClobbers &^= f.calleeSavedFPMask
			}
			reloadGP, reloadFP = gpClobbers, fpClobbers
			f.spillLocalsForClobbers(gpClobbers, fpClobbers)
			f.stats.peep("call-wave-clobber-mask")
		} else if localIdx >= 0 && f.directCalleePreservesFP(localIdx) {
			// Callee uses no V8..V31 registers (at most V0..V7 in integer NEON loops).
			// Spill/invalidate only caller-saved GP pins and V0..V7; preserve V8..V31 FP pins.
			f.publishCalleeSavedLocalsForEH()
			gpClobbers := ^regMask(0)
			if f.calleeSavedABI {
				gpClobbers &^= f.calleeSavedGPMask
			}
			reloadGP, reloadFP = gpClobbers, regMask(0xff)
			f.spillLocalsForClobbers(reloadGP, reloadFP)
			f.stats.peep("call-preserve-fp-pins")
		} else {
			f.spillLocalsForCall()
		}
	}
	f.v6NoGC = savedNoGC

	// Unpin the owned source registers, then resolve the parallel move into targets.
	for _, m := range moves {
		f.pinned = f.pinned.remove(m.src)
	}
	// AArch64 has no XCHG: a register swap goes through the backend scratch X16.
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves, false)
		defer checkMoves()
	}
	swapChains := f.emitGPParallelMoves(moves)
	if regallocCheckEnabled {
		checkMoves()
	}
	f.stats.peepN("machine-swap-chain", swapChains)
	f.scratchState().tmpMoves = moves[:0]
	for _, da := range deferred {
		root := f.s.node(da.root)
		if root.isDeferred() {
			source, immediate, wide, ok := f.pinnedImmediateCallArgument(root)
			if !ok || !f.addFoldImm3(da.target, source, immediate, wide) {
				panic("arm64: deferred immediate argument proof mismatch")
			}
			// This path emits without materialize/occupy. Retire the tree
			// explicitly before the canonical-stack reset abandons its nodes.
			f.consumeBlockBelow(root)
			f.erase(root)
			continue
		}
		switch root.st.kind {
		case stConst:
			f.loadConst(da.target, root.st)
		case stSlot:
			f.ld64(da.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(da.target, SP, f.localOff(root.st.index()))
		}
	}
	f.scratchState().tmpDeferred = deferred[:0]

	// Consume the args while preserving v128 slot widths and collector identity.
	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	if skipBelowMask != 0 {
		i := 0
		for e := f.s.next(f.s.head); e != f.s.head && i < len(preservedBelow); e = f.s.next(e) {
			if skipBelowMask&(uint64(1)<<uint(i)) != 0 {
				e.st = preservedBelow[i]
			}
			i++
		}
	}

	// No environment passing: linMemReg (linMem) is a whole-module invariant and the
	// trap cell pointer lives in basedata — the callee inherits both (WARP model).
	var returnOffset uint32
	if localIdx >= 0 {
		if regallocCheckEnabled {
			if preservesPins {
				f.checkCallClobberPreservingPins()
			} else {
				f.checkCallClobber()
			}
		}
		site := f.a.Bl()
		f.relocs = append(f.relocs, f.newCallReloc(site, localIdx, true))
		returnOffset = uint32(site + 4)
	} else {
		if regallocCheckEnabled {
			if preservesPins {
				f.checkCallClobberPreservingPins()
			} else {
				f.checkCallClobber()
			}
		}
		f.a.Blr(indirect)
		returnOffset = uint32(f.a.Len())
	}
	f.clearFrameForward()
	f.clearMemLoadCache()

	// A pin-preserving callee leaves the caller state untouched, so its result can
	// remain allocator-owned in X0. For direct internal calls in STACK_REG mode
	// with no non-module pinned globals, no post-call reload runs either, so X0/X1
	// can stay in place. (Indirect calls join a slow path that allocates via gpAlloc.)
	noPostCallReload := preservesPins
	if !noPostCallReload && localIdx >= 0 && f.usesCalls {
		noPostCallReload = true
		for g, state := range f.globalReg {
			if globalRegValue(state) != regNone && !f.isModuleGlobal(g) {
				noPostCallReload = false
				break
			}
		}
	}
	resReg := regNone
	if rN == 1 && resHint < 0 {
		keepX0 := noPostCallReload || (indirect == regNone && f.usesCalls && len(f.globalReg) == 0)
		if keepX0 && !f.pinned.has(X0) && !f.pinnedLocalMask.has(X0) && !f.reserved.has(X0) && f.regUser[X0] == nilNodeID {
			resReg = X0
			f.stats.peep("call-result-x0")
		} else {
			resReg = f.allocReg(maskOf(X0))
			f.a.MovReg64(resReg, X0)
		}
		f.pinned = f.pinned.add(resReg)
	}
	var pairRes [2]Reg
	if rN == 2 && isIntValType(ft.Results[0]) {
		if noPostCallReload && !f.pinned.has(X0) && !f.pinned.has(X1) &&
			!f.pinnedLocalMask.has(X0) && !f.pinnedLocalMask.has(X1) &&
			!f.reserved.has(X0) && !f.reserved.has(X1) &&
			f.regUser[X0] == nilNodeID && f.regUser[X1] == nilNodeID {
			pairRes = [2]Reg{X0, X1}
		} else {
			pairRes[0] = f.allocReg(maskOf(X0, X1))
			f.pinned = f.pinned.add(pairRes[0])
			f.a.MovReg64(pairRes[0], X0)
			pairRes[1] = f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(pairRes[1], X1)
		}
		f.pinned = f.pinned.add(pairRes[0]).add(pairRes[1])
	}
	var quadRes [8]Reg
	resultsInSlots := false
	if registerQuadResultsSupported && rN > 2 {
		// Results remain protected until local/global reloads finish. Whole-
		// function pins can leave fewer destinations than the result count.
		avoid := maskOf(X0, X1, X2, X3, X4, X5, X6, X7)
		blocked := avoid.union(f.pinned).union(f.pinnedLocalMask).union(f.reserved)
		available := 0
		for _, reg := range gpAlloc {
			if !blocked.has(reg) {
				available++
			}
		}
		resultsInSlots = available < rN
		base := 0
		if resultsInSlots {
			base = f.allocSpillSlots(rN)
		}
		for i, src := range []Reg{X0, X1, X2, X3, X4, X5, X6, X7}[:rN] {
			if resultsInSlots {
				f.st64(SP, f.spillOff(base+i), src)
				value := f.pushValue(storage{kind: stSlot, typ: mtOf(ft.Results[i]), aux: uint32(base + i)})
				value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[i]))
			} else {
				quadRes[i] = f.allocReg(avoid)
				f.a.MovReg64(quadRes[i], src)
				f.pinned = f.pinned.add(quadRes[i])
			}
		}
	}
	if !preservesPins {
		f.reloadLocalsForClobbers(reloadGP, reloadFP) // non-STACK_REG model only
		f.derivePinnedGlobals()                       // reload value-pinned globals: the callee may have changed the shared cell
	}
	// No post-call trap check: a callee trap jumps straight back to enterNative
	// via emitTrap's handler-jump, so control never returns here with *trap set.

	if rN == 1 && resHint >= 0 {
		// Fused `local.set`: the result lands directly in the pinned local's
		// register — after any eager post-call reload, which would otherwise
		// overwrite it with the stale slot value.
		pr, _, _ := f.pinReg(resHint)
		if f.canonicalI32Local(resHint) && ft.Results[0] == wasm.I32 {
			f.a.MovReg32(pr, X0)
			f.stats.peep("local-i32-canonicalize")
		} else {
			f.a.MovReg64(pr, X0)
		}
		f.markLocalDirty(resHint)
	}

	if rN == 1 && resHint < 0 {
		f.pinned = f.pinned.remove(resReg)
		e := f.pushReg(resReg, mtOf(ft.Results[0]))
		if f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, ft.Results[0]) {
			e.st.setGCRoot(true)
		}
	}
	if preparedDirectFloatSupported && rN == 2 && isFloatValType(ft.Results[0]) {
		for i := range 2 {
			f.pushFReg(Reg(i), mtOf(ft.Results[i]))
		}
	} else if rN == 2 {
		for i, reg := range pairRes {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	if registerQuadResultsSupported && rN > 2 && !resultsInSlots {
		for i, reg := range quadRes[:rN] {
			f.pinned = f.pinned.remove(reg)
			f.pushReg(reg, mtOf(ft.Results[i]))
		}
	}
	return returnOffset
}

// directCalleePreservesPins returns the module-precomputed leaf classification
// for one direct target. This is compile-time only; execution stays a plain BL.
func (f *fn) directCalleePreservesPins(localIdx int) bool {
	if f.ehTryDepth != 0 || f.pinnedLocalMask&regMask(0xff) != 0 {
		return false
	}
	if localIdx < 0 || localIdx >= len(f.calleeHints) {
		return false
	}
	if !f.calleeHints[localIdx].flags.has(hintPreservesCallerPins) {
		return false
	}
	if f.fpinnedLocalMask == 0 {
		return true
	}
	return f.fpinnedLocalMask&regMask(0xff) == 0 && f.calleeHints[localIdx].preservesFP()
}

// directCalleePreservesFP reports whether calling localIdx preserves V8..V31
// (no FP/SIMD ops in the callee or its transitive direct callees).
func (f *fn) directCalleePreservesFP(localIdx int) bool {
	if f.ehTryDepth != 0 || f.fpinnedLocalMask == 0 {
		return false
	}
	if localIdx < 0 || localIdx >= len(f.calleeHints) {
		return false
	}
	return f.calleeHints[localIdx].preservesFP()
}

// immutableTableMonoTarget returns the unique local function index in the
// private immutable table whose declared structural type matches canon, or -1
// if 0 or >=2 table entries match.
func (f *fn) immutableTableMonoTarget(typeIdx uint32, canon uint64) int {
	if !f.immutablePreparedTable || f.m.ImportedFuncCount() != 0 {
		return -1
	}
	target, ok := f.m.TypeSubType(typeIdx)
	if !ok || !target.Final {
		return -1
	}
	if f.immutableTableTyped && f.immutableTableType == canon && f.monomorphicTarget >= 0 {
		return f.monomorphicTarget
	}
	if idx := f.immutablePreparedIndex; idx != nil {
		if !idx.valid {
			return -1
		}
		if found, ok := idx.monoTarget[canon]; ok {
			return found
		}
		return -1
	}
	found := -1
	for local := range f.m.Code {
		if !directPreparedMarked(f.immutablePreparedTargets, local) {
			continue
		}
		declared, valid := f.m.FuncTypeIndex(uint32(local))
		if !valid {
			return -1
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid || candidate != canon {
			continue
		}
		if found >= 0 && found != local {
			return -1
		}
		found = local
	}
	return found
}

// immutableTableTypeKeyBits returns the shortest little-endian key prefix that
// distinguishes this final call type from every other initialized type in the
// private immutable table. The runtime compares the same structural keys; a
// full-key match remains accepted, while any shorter-prefix collision makes the
// proof fall back to a wider load or the ordinary 64-bit check.
func (f *fn) immutableTableTypeKeyBits(typeIdx uint32, key uint64) int {
	if !f.opt(optImmutableTableType) || !f.immutablePreparedTable || f.m.ImportedFuncCount() != 0 {
		return 64
	}
	target, ok := f.m.TypeSubType(typeIdx)
	if !ok || !target.Final {
		return 64
	}
	if idx := f.immutablePreparedIndex; idx != nil {
		if !idx.valid {
			return 64
		}
		var self uint32
		if _, exists := idx.monoTarget[key]; exists {
			self = 1
		}
		if idx.c8[key&0xff] <= self {
			return 8
		}
		if idx.c16[uint16(key)] <= self {
			return 16
		}
		if idx.c32[uint32(key)] <= self {
			return 32
		}
		return 64
	}
	bits := 8
	for local := range f.calleeHints {
		if !directPreparedMarked(f.immutablePreparedTargets, local) {
			continue
		}
		declared, valid := f.m.FuncTypeIndex(uint32(f.m.ImportedFuncCount() + local))
		if !valid {
			return 64
		}
		candidate, valid := f.m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return 64
		}
		if candidate == key {
			continue
		}
		if candidate&0xff == key&0xff {
			bits = max(bits, 16)
		}
		if candidate&0xffff == key&0xffff {
			bits = max(bits, 32)
		}
		if candidate&0xffffffff == key&0xffffffff {
			return 64
		}
	}
	return bits
}

func (f *fn) emitImmutableTableTypeCheck(entry Reg, offset int32, key uint64, typeIdx uint32, avoid regMask) bool {
	bits := f.immutableTableTypeKeyBits(typeIdx, key)
	if bits == 64 {
		return false
	}
	got := f.allocReg(avoid)
	switch bits {
	case 8:
		f.a.Ldrb(got, entry, uint32(offset))
	case 16:
		f.a.Ldrh(got, entry, uint32(offset))
	case 32:
		f.ld32(got, entry, offset)
	}
	mask := uint64(1)<<bits - 1
	want := uint32(key & mask)
	if bits == 8 {
		f.cmpImm(got, want, false)
	} else {
		constant := f.allocReg(avoid.add(got))
		f.a.MovImm32(constant, int32(want))
		f.cmpRR(got, constant, false)
		f.release(constant)
	}
	f.release(got)
	f.trapIf(condNE, trapIndirectSig)
	f.stats.peep(fmt.Sprintf("immutable-table-type-key-%d", bits))
	return true
}

// callIndirect lowers call_indirect: bounds-check the table index, verify the
// entry's canonical type key, reject a null entry, then call the entry's code
// pointer via the wrapper ABI. Table layout matches the runtime (32-byte entries;
// +8 code ptr, +16 type key) with the descriptor pointer at [linMem-offTablePtr].
func (f *fn) callIndirect(r *wasm.Reader) error {
	f.stats.call(callKindIndirect)
	typeIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := r.U32()
	if err != nil {
		return err
	}
	ft, ok := f.m.TypeFunc(typeIdx)
	if !ok {
		return fmt.Errorf("call_indirect: bad type %d", typeIdx)
	}
	canon, ok := f.m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return fmt.Errorf("call_indirect: type %d exceeds bounded native identity", typeIdx)
	}

	f.materializePendingTraps()
	idxReg := f.materialize(f.popValue())
	var rootOffsets []uint32
	var recordRoots bool
	if buildfeatures.GC != 0 {
		rootOffsets, recordRoots = f.prepareGCFrameCallsite(len(ft.Params))
		defer func() { f.gcCallDeadRefMask = 0 }()
	}
	relocBase := len(f.relocs)
	f.canonicalizeTableOperand(idxReg, tableIdx)
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)

	ln := f.allocReg(0)
	f.ld32(ln, tbl, 0) // table length
	f.cmpRR(idxReg, ln, f.tableAddr64(tableIdx))
	f.release(ln)
	f.trapIf(condAE, trapIndirectOOB) // idx >= length → cold stub

	// 64-bit pointer arithmetic: entry address = tbl + idx*32 (TableEntryBytes).
	f.a.AddShifted(idxReg, tbl, idxReg, 5, false) // idx = tbl + (idx << 5)
	f.pinned = f.pinned.remove(tbl)
	f.release(tbl)

	// Entry fields (folding the 8-byte descriptor header): +8 code, +16 type key,
	// +24 home linMem. Check null (uninitialized element) BEFORE the signature so a
	// zero-initialized entry traps as an empty slot, not a type mismatch.
	code := f.allocReg(0)
	f.ld64(code, idxReg, 8)                         // entry code ptr (offset-0 entry)
	f.trapIfZero(code, true, true, trapIndirectOOB) // null entry

	typedTableMatches := false
	if tt, ok := f.m.TableType(tableIdx); ok && tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		tblTypeIdx := tt.Ref.Heap().Type().Index
		if tblTypeIdx == typeIdx {
			typedTableMatches = true
		}
	}
	if typedTableMatches {
		f.stats.peep("typed-table-type-check-elide")
	} else if f.gcTypeSubtypingRefTest {
		f.pinned = f.pinned.add(code)
		identity := f.allocReg(maskOf(idxReg, code))
		f.ld64(identity, idxReg, 8+runtime.TableEntryRefSlotOffset)
		f.emitLocalFunctionSubtypeIdentityCheck(identity, typeIdx, false, false, trapIndirectSig)
		f.release(identity)
		f.pinned = f.pinned.remove(code)
	} else if tableIdx == 0 && f.immutableTableTyped && f.immutableTableType == canon {
		f.stats.peep("immutable-table-type-check-elide")
	} else {
		if tableIdx != 0 || !f.emitImmutableTableTypeCheck(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code)) {
			f.checkCallType(idxReg, 8+runtime.TableEntrySigKeyOffset, canon, typeIdx, maskOf(idxReg, code))
		}
	}

	// With one private local immutable table and no function imports, every non-null
	// entry is necessarily a same-module internal entry. Avoid loading its home pointer,
	// testing the internal-entry tag, emitting the wrapper/cross-instance path, and
	// reconciling two compiler states. The ordinary OOB/null/type checks above are
	// still required and deliberately remain on this hot path.
	if tableIdx == 0 && f.opt(optRegABI) && f.immutablePreparedTable && f.monomorphicTarget >= 0 && sigFitsRegABI(ft) {
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
		f.pinned = f.pinned.remove(code)
		f.release(code)
		f.stats.peep("monomorphic-call-indirect")
		if sigIsIntOnly(ft) {
			preservesPins := f.directCalleePreservesPins(f.monomorphicTarget)
			if recordRoots {
				preservesPins = false
			}
			f.emitRegisterCall(f.monomorphicTarget, ft, -1, preservesPins)
		} else {
			f.emitMixedRegisterCallVia(f.monomorphicTarget, regNone, ft)
		}
		if recordRoots {
			if len(f.relocs) != relocBase+1 {
				f.gcFrameRoots.Exact = false
			} else {
				f.gcFrameRoots.RecordCallsite(uint32(f.relocs[relocBase].at+4), 0, rootOffsets)
			}
		}
		return nil
	}
	// A private immutable table with no function imports and no escaping local
	// funcrefs can only contain this module's internal entries. The signature
	// check above still protects mixed-type tables; after it succeeds, call the
	// selected internal entry directly through the register ABI without
	// redundant home-tag validation.
	if tableIdx == 0 && f.opt(optRegABI) && f.immutableInternalEntries && f.m.ImportedFuncCount() == 0 && len(ft.Results) <= 2 && sigFitsRegABI(ft) {
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
		f.pinned = f.pinned.add(code)
		f.stats.peep("internal-call-indirect-context-elide")
		f.stats.peep("immutable-local-indirect-descriptor-elide")
		f.stats.peep("immutable-local-call-indirect")
		var returnOffset uint32
		if sigIsIntOnly(ft) {
			preservesPins := f.ehTryDepth == 0 && f.fpinnedLocalMask == 0 && immutablePreparedTableTypePreservesPins(f.m, f.immutablePreparedTargets, f.immutablePreparedIndex, f.calleeHints, typeIdx)
			if preservesPins {
				f.stats.peep("immutable-local-call-preserve-pins")
			}
			returnOffset = f.emitRegisterCallVia(ft, -1, preservesPins, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		f.release(code)
		return nil
	}
	home := f.allocReg(maskOf(idxReg, code))
	f.ld64(home, idxReg, 24) // entry home linMem base
	// The uniform private-table proof only accepts active function-index elements
	// and no table initializer. Without function imports, its non-null entries
	// therefore have valid local descriptors. Keep the entry cursor until the
	// wrapper arm needs that descriptor, while retaining the runtime ABI tag fork.
	localDescriptors := tableIdx == 0 && f.immutableLocalTable && f.immutableTableTyped && f.immutableTableType == canon && f.m.ImportedFuncCount() == 0
	if f.opt(optRegABI) && (sigFitsRegABI(ft) || sigFitsReferenceResultRegABI(ft)) {
		// Flush once, then emit both guarded paths from the same canonical stack
		// state. Keep targetContext loading and tag stripping exclusively in the
		// cold wrapper arm so same-instance regABI calls take the leanest path.
		roots := f.rootsBottomToTop()
		types := make([]machineType, len(roots))
		gcRoots := f.gcRootFlags(roots)
		for i, id := range roots {
			root := f.s.node(id)
			types[i] = root.st.typ
			if root.elemKind() == ekDeferred && root.st.typ != mtNone {
				types[i] = root.st.typ
			}
		}
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		f.flush()
		savedLocals := append([]localDef(nil), f.locals...)
		// FuncRefInternalHomeTag is bit 63 (sign bit): home < 0 iff internal regABI.
		f.a.CmpImm64(home, 0)
		wrapper := f.a.Bcond(condGE)
		f.stats.peep("internal-call-indirect-context-elide")
		if localDescriptors {
			f.stats.peep("immutable-local-indirect-descriptor-elide")
		}
		f.pinned = f.pinned.remove(home).remove(idxReg)
		var returnOffset uint32
		if sigIsIntOnly(ft) {
			returnOffset = f.emitRegisterCallVia(ft, -1, false, -1, code)
		} else {
			returnOffset = f.emitMixedRegisterCallVia(-1, code, ft)
		}
		if recordRoots {
			f.gcFrameRoots.RecordCallsite(returnOffset, 0, rootOffsets)
		}
		f.pinned = f.pinned.remove(code)
		fastLocals := append([]localDef(nil), f.locals...)
		done := f.a.Branch()
		f.patchBranch19(wrapper, f.a.Len())
		f.locals = savedLocals
		f.setDepthTypesWithGCRoots(types, gcRoots)
		f.pinned = f.pinned.add(code).add(home).add(idxReg)
		targetContext := idxReg
		f.ld64(targetContext, targetContext, 32)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.ld64(targetContext, targetContext, runtime.FuncRefContextOffset)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.st64(linMemReg, -int32(offSpillRegion), code)
		f.pinned = f.pinned.remove(code)
		f.release(code)
		kind := f.descriptorEntryKind(home, maskOf(home, targetContext))
		f.stripDescriptorHomeTags(home)
		f.validateWrapperDescriptor(kind, home)
		f.release(kind)
		f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
		f.reconcileWrapperCallLocals(fastLocals)
		f.patchBranch26(done, f.a.Len())
		return nil
	}
	targetContext := idxReg
	if !localDescriptors {
		targetContext = f.allocReg(maskOf(idxReg, code, home))
		f.ld64(targetContext, idxReg, 32) // canonical descriptor pointer
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
		f.pinned = f.pinned.remove(idxReg)
		f.release(idxReg)
	}

	// This signature always uses the wrapper entry and its descriptor context.
	if localDescriptors {
		f.ld64(targetContext, targetContext, 32)
		f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	}
	f.ld64(targetContext, targetContext, runtime.FuncRefContextOffset)
	f.trapIfZero(targetContext, true, true, trapIndirectOOB)
	// Stash the code ptr in linMem scratch so it survives the call staging.
	kind := f.descriptorEntryKind(home, maskOf(code, home, targetContext))
	f.stripDescriptorHomeTags(home)
	f.validateWrapperDescriptor(kind, home)
	f.release(kind)
	f.st64(linMemReg, -int32(offSpillRegion), code)
	f.release(code)

	f.emitIndirectCallHomeAware(ft, home, targetContext, rootOffsets, recordRoots)
	return nil
}

// emitWrapperCall sets up the wrapper ABI registers (X0=args, X3=results,
// X1=linMem, X2=trap), runs emitCall, and loads the results back onto the
// operand stack. Frameless: the wrapper argument and result buffers are the
// operand SPILL SLOTS themselves — after the flush, the p arguments already sit
// contiguously and in order at their canonical spill slots (exactly the wrapper
// ABI layout the callee's prologue reads), and the results land in free slots
// just above the current operand slot top. So there is no separate native-stack
// buffer and no transient SubSP/AddSP — SP stays put for the whole call.
func (f *fn) emitWrapperCall(ft *wasm.CompType, emitCall func()) {
	p := len(ft.Params)
	roots := f.rootsBottomToTop()
	d := len(roots)
	types := f.scratchState().tmpTypes[:0]
	slotOf := f.scratchState().tmpStackSlots[:0]
	slotTop := 0
	for _, id := range roots {
		root := f.s.node(id)
		typ := root.st.typ
		if root.elemKind() == ekDeferred && root.st.typ != mtNone {
			typ = root.st.typ
		}
		types = append(types, typ)
		slotOf = append(slotOf, uint32(slotTop))
		slotTop += typ.stackSlots()
	}
	f.scratchState().tmpTypes = types
	f.scratchState().tmpStackSlots = slotOf
	belowTypes := f.scratchState().tmpTypes2[:0]
	if cap(belowTypes) < d-p {
		belowTypes = make([]machineType, 0, d-p)
	}
	belowTypes = append(belowTypes, types[:d-p]...)
	f.scratchState().tmpTypes2 = belowTypes
	belowGCRoots := f.gcFramePrefixRoots(roots, d-p)
	resultSlot := slotTop
	resultSlots := 0
	for _, rt := range ft.Results {
		resultSlots += mtOf(rt).stackSlots()
	}

	f.flush() // all operands to canonical slots; args start at slotOf[d-p]
	// Store dirty pinned locals BEFORE storeModuleGlobals(X9) and call-setup
	// writes: a pinned local may reside in X9 and be clobbered by setup itself.
	f.spillLocalsForCall()
	f.storePinnedGlobals(false) // spill value-pinned globals to their cells before the call
	f.storeModuleGlobals(X9)    // wrapper callee's offset-0 prologue reloads from the cells

	// Reserve result slots above the full slot-width operand area, including v128 args.
	if need := resultSlot + resultSlots; need > f.maxSpill {
		f.maxSpill = need
	}
	argOff := f.spillOff(resultSlot) // p==0: unused, but a valid in-frame address
	if p > 0 {
		argOff = f.spillOff(int(slotOf[d-p]))
	}
	f.a.LeaSP(X0, argOff)                 // args = &first arg slot
	f.a.LeaSP(X3, f.spillOff(resultSlot)) // results = &slot top
	f.a.MovReg64(X1, linMemReg)           // linMem (kept in linMemReg); trap ptr lives in basedata
	emitCall()

	// No post-call trap check: a callee trap unwinds the whole native call tree
	// in one jump (emitTrap's handler-jump back to enterNative), so control never
	// returns here with *trap set.
	f.reloadLocalsForCall() // non-STACK_REG model only
	f.derivePinnedGlobals() // reload value-pinned globals: the callee may have changed the shared cell

	// Publish the wrapper results without imposing a physical-register arity limit.
	f.finishWrapperResultsWithRoots(belowTypes, belowGCRoots, resultSlot, ft.Results)
}

func (f *fn) finishWrapperResultsWithRoots(belowTypes []machineType, belowGCRoots []bool, resultSlot int, results []wasm.ValType) {
	const maxRegisterResults = 12
	if len(results) > maxRegisterResults || !f.wrapperResultsFitRegisters(results) {
		f.adoptWideWrapperResults(belowTypes, belowGCRoots, resultSlot, results)
		return
	}

	f.setDepthTypesWithGCRoots(belowTypes, belowGCRoots)
	resultN := len(results)
	regs := f.scratchState().tmpRegs[:0]
	if cap(regs) < resultN {
		regs = make([]Reg, 0, resultN)
	}
	regs = regs[:resultN]
	f.scratchState().tmpRegs = regs
	types := f.scratchState().tmpTypes[:0]
	if cap(types) < resultN {
		types = make([]machineType, 0, resultN)
	}
	types = types[:resultN]
	f.scratchState().tmpTypes = types
	resultSlotCursor := resultSlot
	for i, result := range results {
		typ := mtOf(result)
		types[i] = typ
		switch {
		case typ.isV128():
			regs[i] = f.allocFReg(0)
			f.a.VMovdquLoadDisp(regs[i], SP, f.spillOff(resultSlotCursor))
			f.fpinned = f.fpinned.add(regs[i])
		case typ.isFloat():
			tmp := f.allocReg(0)
			f.ld64(tmp, SP, f.spillOff(resultSlotCursor))
			regs[i] = f.allocFReg(0)
			f.a.FmovFromGpr(regs[i], tmp, true)
			f.release(tmp)
			f.fpinned = f.fpinned.add(regs[i])
		default:
			regs[i] = f.allocReg(0)
			f.ld64(regs[i], SP, f.spillOff(resultSlotCursor))
			f.pinned = f.pinned.add(regs[i])
		}
		resultSlotCursor += typ.stackSlots()
	}
	for i, typ := range types {
		var value *elem
		switch {
		case typ.isV128():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushVReg(regs[i])
		case typ.isFloat():
			f.fpinned = f.fpinned.remove(regs[i])
			value = f.pushFReg(regs[i], typ)
		default:
			f.pinned = f.pinned.remove(regs[i])
			value = f.pushReg(regs[i], typ)
		}
		value.st.setGCRoot(f.tracksGCFrameRoots() && arm64GCFrameRefType(f.m, results[i]))
	}
}

// wrapperResultsFitRegisters mirrors the amd64 pressure gate. Wrapper results
// are pinned until all slot loads finish, while local/global reservations and FP
// constant registers remain unavailable after setDepthTypes. Scalar floats also
// need one temporary GPR for the slot-to-V-register move.
func (f *fn) wrapperResultsFitRegisters(results []wasm.ValType) bool {
	gpNeed, fpNeed := 0, 0
	needsFloatTmp := false
	for _, result := range results {
		typ := mtOf(result)
		switch {
		case typ.isV128():
			fpNeed++
		case typ.isFloat():
			fpNeed++
			needsFloatTmp = true
		default:
			gpNeed++
		}
	}
	if needsFloatTmp {
		gpNeed++
	}
	gpBlock := f.pinnedLocalMask.union(f.reserved)
	gpAvail := 0
	for _, r := range gpAlloc {
		if !gpBlock.has(r) {
			gpAvail++
		}
	}
	fpBlock := f.fpinnedLocalMask.union(f.freserved).union(f.fconstMask())
	fpAvail := 0
	for _, r := range fpAllocRegs {
		if !fpBlock.has(r) {
			fpAvail++
		}
	}
	return gpNeed <= gpAvail && fpNeed <= fpAvail
}
