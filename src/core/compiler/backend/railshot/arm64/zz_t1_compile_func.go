// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"os"
	"time"
)

type zT1Body struct{ *zT1Fn }

// zT1CompileFunc emits the ordinary body and an optional guarded native-import
// variant. Its target-derived transient register floor prevents optional
// whole-function pins from forcing a register-pressure retry.
func (*zT1Fn) compileFunc(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTable immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, gcFrameRoots *shared.GCFrameRootPlan, customInstructions map[uint32]railcore.CustomInstruction, stats *CodegenStats, calleeHints []funcHints, policy CodegenPolicy, sc *scratch) (code []byte, relocs []callReloc, internalOff int, err error) {
	var compileStart time.Time
	if diagnosticsEnabled && stats != nil {
		stats.FunctionAttempts++
		compileStart = time.Now()
		defer func() { stats.CompileNanos += uint64(time.Since(compileStart)) }()
	}
	if gcFrameRoots != nil && gcFrameRoots.Candidate {
		gcFrameRoots.Exact = true
		gcFrameRoots.ResetSafepoints()
		gcFrameRoots.ResetCallsites()
		gcFrameRoots.FrameBytes = 0
		gcFrameRoots.AdapterReturnOffset = 0
	}
	sc.asm.ReserveBranch19 = false
	sc.forceLargeFrame = false
	code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, calleeHints, policy, sc)
	var exhausted regExhausted
	if errors.As(err, &exhausted) {
		// A legal expression may still need more transient registers than the
		// pinning estimate reserved. Compile without optional local pins before
		// reporting an internal compiler error to the guest.
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, false, calleeHints, policy, sc)
	}
	if errors.Is(err, errSmallFrameOverflow) {
		sc.forceLargeFrame = true
		defer func() { sc.forceLargeFrame = false }()
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, calleeHints, policy, sc)
	}
	if errors.Is(err, errIndexedReuseTarget) {
		// An omitted X16 address computation turned out to be a branch target.
		// Recompile once without indexed-base reuse; keep it off for any
		// branch-range retry of this function as well.
		sc.noIndexedReuse = true
		defer func() { sc.noIndexedReuse = false }()
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, calleeHints, policy, sc)
	}
	if errors.Is(err, errNativeBranchRange) {
		// Retry once with expansion slots. The ordinary pass keeps small
		// functions byte-for-byte unchanged; only failing functions pay for
		// the extra slots and second compilation.
		sc.asm.ReserveBranch19 = true
		if stats != nil {
			*stats = CodegenStats{FuncIdx: stats.FuncIdx, Name: stats.Name,
				RecordSources: stats.RecordSources, FunctionAttempts: stats.FunctionAttempts + 1}
		}
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.Exact = true
			gcFrameRoots.ResetSafepoints()
			gcFrameRoots.ResetCallsites()
			gcFrameRoots.FrameBytes = 0
			gcFrameRoots.AdapterReturnOffset = 0
		}
		code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, gcFrameRoots, customInstructions, stats, true, calleeHints, policy, sc)
	}
	if err == nil && sc.fnState.nativeImportRouter > 0 {
		router := sc.fnState.nativeImportRouter
		if len(relocs) == 0 {
			fastScratch := newScratchWithStackCap(32)
			fastScratch.nativeImportFast = true
			fastScratch.classifier = sc.classifier
			fastScratch.moduleTypes = sc.moduleTypes
			var variantStats *CodegenStats
			if diagnosticsEnabled && stats != nil {
				variantStats = &CodegenStats{}
				stats.FunctionAttempts++
			}
			fastCode, fastRelocs, fastInternal, fastErr := (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, false, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, nil, customInstructions, variantStats, true, calleeHints, policy, fastScratch)
			if errors.Is(fastErr, errIndexedReuseTarget) {
				fastScratch.noIndexedReuse = true
				fastCode, fastRelocs, fastInternal, fastErr = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, false, guardMode, boundsFacts, interruptible, modGlobals, hints, immutableTable, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, nil, customInstructions, variantStats, true, calleeHints, policy, fastScratch)
			}
			if fastErr == nil && len(fastRelocs) == 0 {
				oldLen := len(code)
				padding := alignmentPadding(oldLen, 4)
				combined := append(code, make([]byte, padding)...)
				combined = append(combined, fastCode...)
				combinedAsm := &a64.Asm{B: combined}
				if combinedAsm.PatchBranch19(router, oldLen+padding+fastInternal) {
					router = -1
					code = combined
					sc.asm.B = combined
					if diagnosticsEnabled && stats != nil {
						extra := len(combined) - oldLen
						stats.CodeBytes += extra
						stats.NativeSize.TotalBytes += extra
						stats.NativeSize.InternalFunctionBytes += extra
						stats.NativeSize.FrameAdjustmentBytes += variantStats.NativeSize.FrameAdjustmentBytes
						stats.NativeSize.DeadFrameReservationBytes += variantStats.NativeSize.DeadFrameReservationBytes
						stats.NativeSize.BranchFoldHoleBytes += variantStats.NativeSize.BranchFoldHoleBytes
						stats.NativeSize.StoreLoadNopBytes += variantStats.NativeSize.StoreLoadNopBytes
						stats.NativeSize.SharedTrapBodyBytes = 0
						stats.NativeSize.LiteralPoolBytes = 0
						stats.GCCodeBytes.Add(variantStats.GCCodeBytes)
						stats.GCCodeBytes.Total += padding
						stats.peep("native-import-guarded-variant")
					}
				}
			}
		}
		if router >= 0 {
			// The self-edge preserved the unresolved router during
			// finalization. Fill its displacement once, either to the fast
			// entry above or to the ordinary body immediately after it.
			asm := &a64.Asm{B: code}
			if !asm.PatchBranch19(router, router+4) {
				return nil, nil, 0, fmt.Errorf("native import router range")
			}
		}
	}

	if sc.stack.chunkCount() > 1 {
		sc.finishStackFunction()
	}
	if diagnosticsEnabled && stats != nil {
		sc.noteControlScratch()
	}
	return
}

// finishCompileAttempt reads compiler state only after the current function has
// initialized it. Passing the unwind inputs directly avoids capturing mutable
// locals on every native function compile.
func (sc *scratch) finishCompileAttempt(m *wasm.Module, funcIdx int, err *error) {
	var state *zT1Fn
	if sc != nil && sc.attemptStage != attemptStarting {
		state = &sc.fnState
		sc.bodyReader = wasm.Reader{}
		if sc.attemptStage == attemptOwnsBuffers {
			sc.ctrl, sc.relocs = state.ctrl, state.relocs
		}
		if regallocCheckEnabled {
			state.checkEndLifetimes()
		}
		if sc.attemptStage == attemptOwnsBuffers {
			sc.finishControlFunction()
		}
	}
	if recovered := recover(); recovered != nil {
		if os.Getenv("WAGO_DEBUG_PANIC") == "1" {
			panic(recovered)
		}
		*err = (&zT1Body{state}).compilerPanicError(m, funcIdx, recovered)
	}
}

func (*zT1Fn) compileFuncAttempt(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTable immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, gcFrameRoots *shared.GCFrameRootPlan, customInstructions map[uint32]railcore.CustomInstruction, stats *CodegenStats, pinLocals bool, calleeHints []funcHints, policy CodegenPolicy, sc *scratch) (code []byte, relocs []callReloc, internalOff int, err error) {
	defer sc.finishCompileAttempt(m, funcIdx, &err)
	if sc != nil {
		sc.attemptStage = attemptStarting
	}

	ft, ok := m.LocalFuncType(funcIdx)
	if !ok {
		return nil, nil, 0, fmt.Errorf("unknown function type")
	}
	c := &m.Code[funcIdx]
	// Module hint construction already validated and counted the parameters and
	// local runs. Reuse that result.
	nLocals := hints.nLocals

	if pinLocals && railIREnabled && !sc.skipRailIR {
		sc.fnState.requiresLSE = false
		sc.fnState.usedARM64Features = 0
		if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
			m, gcTypeLayouts, funcIdx, c.BodyBytes, ft, nLocals,
			hostAdapter, guardMode, interruptible, modGlobals, hints,
			gcFrameRoots, gcStructHelpers, gcArrayHelpers, customInstructions,
			calleeHints, immutableTable, policy, sc,
		); rErr == nil {
			return rCode, rRelocs, rInternal, nil
		}
	}

	sc.reset()
	sc.asm.DenseIdxDisp = true
	// The encoder accepts only a tiny straight-line window whose instructions
	// preserve the base, index, and X16. Branches and unknown words terminate the
	// proof, so check-elided code can use the same local reuse safely.
	coldLarge := false
	if sc != nil && sc.tierCounterAddr != 0 {
		coldLarge = true
		pinLocals = false
	} else if !policy.CompactNative && !hints.hasTailTransfer() {
		if sc != nil && sc.tierPlan != nil {
			isHotT1 := sc.tierPlan.IsExportHot(funcIdx) ||
				(hints.hasFuncEHOps() && hints.flags.has(hintHasLoop))
			coldLarge = !sc.tierPlan.SmallModule && funcIdx >= 0 && funcIdx < len(sc.tierPlan.Tiers) && sc.tierPlan.Tiers[funcIdx] == tierT1 && !isHotT1
		} else if !hints.flags.has(hintHasLoop | hintHasInlineLoopCall) {
			coldLarge = len(m.Code) >= 2048
		}
	}
	if coldLarge && !hints.flags.has(hintHasLoop) {
		pinLocals = false
	}
	sc.asm.ReuseIndexedBase = policy.EnabledOption(optIndexedBaseReuse) && !sc.noIndexedReuse && !coldLarge
	// Repeated execution can repay the encoder's bitmask-matching work even
	// when whole-function native compaction is disabled.
	sc.asm.DisableLogicalMoveImmediate = !logicalMoveImmediateEnabled ||
		(!policy.CompactNative && !hints.flags.has(hintHasLoop))
	sc.asm.AllowSingleNegativeMove32 = policy.EnabledOption(optSingleNegativeMove32)
	sc.asm.DisableCompactMoveImmediate32 = !compactMoveImmediate32Enabled ||
		!policy.CompactNative
	sc.codeTailDataBytes = 0
	sc.asm.Grow(asmCapForBody(len(c.BodyBytes)))
	globalIdx := m.ImportedFuncCount() + funcIdx
	f := &zT1Body{&sc.fnState}
	localType, localSlot, locals, globalReg := f.localType, f.localSlot, f.locals, f.globalReg
	for _, g := range f.globalPinIndices[:f.nGlobalPins] {
		if int(g) < len(globalReg) {
			globalReg[g] = regNone
		}
	}
	mt0, _ := m.MemoryType(0)
	boundedMemcopy := len(c.BodyBytes) <= 4096 && hints.memOpCount() <= 128
	// Initialize worker-owned state in place. A populated fn literal retains
	// a large Go stack temporary even though the destination already exists.
	*f.zT1Fn = zT1Fn{}
	f.a, f.s, f.sc, f.m, f.ft = sc.asm, sc.stack, sc, m, ft
	f.gcTypeLayouts, f.classifier = gcTypeLayouts, sc.classifier
	f.traceFuncIdx, f.tracePCBase = uint32(globalIdx), c.LocalDeclBytes
	f.customInstructions = customInstructions
	f.nParams, f.nLocals = len(ft.Params), nLocals
	f.localType, f.localSlot, f.locals = localType, localSlot, locals
	f.globalReg = globalReg[:0]
	f.guardMode, f.boundsFacts = guardMode, boundsFacts && !(coldLarge && !hints.flags.has(hintHasLoop))
	f.coldLarge = coldLarge
	f.conditionalBoundsSized = len(c.BodyBytes) >= 1024
	f.interruptible = interruptible
	f.hasLoop = hints.flags.has(hintHasLoop)
	f.loopMemory = hints.hasLoopMemory()
	f.gcStructHelpers, f.gcArrayHelpers, f.gcFrameRoots = gcStructHelpers, gcArrayHelpers, gcFrameRoots
	f.gcDisableLegacyHandleCast = sc.v6GCABI
	f.v6NoRefRegABI = sc.v6NoRefRegABI
	f.sharedTailAdapterReturn = sc.sharedTailAdapterReturn
	f.sharedTailAdapterShape = -1
	f.v6NoGC = sc.v6GCABI && funcIdx >= 0 && funcIdx < len(sc.v6FuncNoGC) && sc.v6FuncNoGC[funcIdx]
	if sc.v6GCABI {
		f.v6FuncNoGC = sc.v6FuncNoGC
	}
	f.moduleEH = hints.flags.has(hintModuleEH)
	f.regMerge = policy.EnabledOption(optRegMerge) && !coldLarge
	f.globalCellReg, f.memSizeReg, f.memLimitReg, f.trapCellReg = regNone, regNone, regNone, regNone
	f.immutableLocalTable, f.immutablePreparedTable, f.immutableInternalEntries, f.immutableTableType, f.immutableTableTyped = immutableTable.local, immutableTable.preparedLocal, immutableTable.internalEntries, immutableTable.typeKey, immutableTable.typed
	f.immutablePreparedTargets = immutableTable.preparedTargets
	f.immutablePreparedIndex = immutableTable.preparedIndex
	f.monomorphicTarget = immutableTable.monomorphicTarget
	f.importBindings = importBindings
	f.stagedTailDescriptors = true
	f.stats, f.policy = stats, policy
	f.branchHints = m.BranchHintsForFunc(uint32(globalIdx))
	f.branchHintLocalDecl = c.LocalDeclBytes
	f.calleeHints = calleeHints
	f.threadedMemory0 = mt0.Shared
	f.localFactsEnabled = policy.EnabledOption(optValueFacts) && !coldLarge
	if !coldLarge {
		f.loadDefinedLocals = loadDefinedLocalMaskForHints(hints)
		f.shiftedALUAddressLocals = reusedAddressLocalMaskForHints(hints)
	}
	f.memcopyTail4 = buildfeatures.BulkMemoryOperations != 0 && policy.EnabledOption(optMemcopyTail4) && boundedMemcopy && !coldLarge
	f.memcopyQPairs = buildfeatures.BulkMemoryOperations != 0 && policy.EnabledOption(optMemcopyQPairs) && boundedMemcopy && !coldLarge
	f.floatLiteralPool = policy.EnabledOption(optFPLiteralPool) && len(c.BodyBytes) <= 16<<10 && !coldLarge
	sc.attemptStage = attemptHasFunction
	// Private facts require a source global reference; the existing sparse
	// inventory is complete even when global register pinning is disabled.
	if len(m.Code) == 1 && hints.globalCount != 0 {
		f.privateGlobalConsts, f.privateStableLocals = f.provePrivateConstants()
	}
	f.adapterBacklink = sc.moduleNeedsAdapterBacklink(calleeHints)
	if f.nParams >= 64 {
		f.localWritten = ^uint64(0)
	} else if f.nParams != 0 {
		f.localWritten = 1<<f.nParams - 1
	}
	// Relocations are transient until the module owner copies them into its flat
	// arena. Reuse one function buffer instead of allocating one backing per
	// caller; larger decoded call counts can still reserve the exact target-cost
	// threshold without retaining one buffer per function.
	f.relocs = sc.relocs[:0]
	sc.floatPool = sc.floatPool[:0]
	sc.floatPoolSites = sc.floatPoolSites[:0]
	callRelocSites := hints.callRelocSiteCount()
	if callRelocSites >= minPreallocatedCallRelocs && cap(f.relocs) < int(callRelocSites) {
		f.relocs = make([]callReloc, 0, callRelocSites)
	}
	sc.attemptStage = attemptOwnsBuffers
	if buildfeatures.ExceptionHandling != 0 && f.moduleEH {
		shape, err := ehFrameShape(sc, c.BodyBytes)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("function %d: %w", funcIdx, err)
		}
		f.ehTryCap, f.ehRootCap = shape.TryRecords, shape.RootRecords
	}
	f.storeForwardOK = policy.EnabledOption(optStoreForward) && len(c.BodyBytes) <= 256 && nLocals <= 8
	if f.storeForwardOK && !profileEnabled && !f.guardMode && m.ImportedMemCount() == 0 && len(m.Memories) == 1 {
		mem := m.Memories[0]
		f.sharedStoreForward = mem.Shared && !mem.Limits.Addr64 && mem.Limits.HasMax && mem.Limits.Min == mem.Limits.Max && os.Getenv("WAGO_ARM64_SHARED_STORE_FORWARD") != "0"
	}
	f.syncHostCalls = syncHostCalls
	// Both host-call lowering and loop-local pinning may need this same CFG
	// proof. Keep it function-local and compute it only if a consumer needs it.
	var hostSegmentsKnown, hostSegments bool
	boundedHostSegments := func() bool {
		if !hostSegmentsKnown {
			hostSegments = sc.hostSegmentProofs.Bounded(m, funcIdx, false)
			hostSegmentsKnown = true
		}
		return hostSegments
	}
	// This proof is consumed only by direct imported calls. A leaf or a body
	// touching memory cannot use it; reject those from the existing hints before
	// allocating a CFG for every small function in a large module.
	f.dynamicHostFast = f.opt(optDirectGoHostImport) && syncHostCalls && !f.moduleEH && hints.flags.has(hintHasCall) && !hints.flags.has(hintTouchesMemory) && m.ImportedFuncCount() != 0 && boundedHostSegments()
	for _, typ := range ft.Params {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	for _, typ := range ft.Results {
		if typ.Kind() != wasm.ValNum || mtOf(typ) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	for _, run := range c.Locals.Runs {
		if run.Type.Kind() != wasm.ValNum || mtOf(run.Type) == mtV128 {
			f.dynamicHostFast = false
		}
	}
	f.syncHostSlots = syncHostSlots
	f.gcTypeSubtypingRefTest = gcTypeSubtypingRefTest
	sharedBase := f.threadedMemory0 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase)
	if f.gcStructHelpers || f.gcArrayHelpers {
		// Explicit GC paths read the bound from basedata. Internal GC calls
		// can preserve X24 independently of the current memory bound.
		if sharedBase {
			f.memSizeReg = X24
		}
	} else if sharedBase || !guardMode && len(m.Memories) > 0 {
		f.memSizeReg = X27
	}
	if cap(f.localType) < nLocals {
		f.localType = make([]machineType, nLocals)
	} else {
		f.localType = f.localType[:nLocals]
	}
	if cap(f.localSlot) < nLocals {
		f.localSlot = make([]uint32, nLocals)
	} else {
		f.localSlot = f.localSlot[:nLocals]
	}
	// Validation caps a function at 65,535 locals, so even an all-v128
	// local area fits exactly in uint32 slots. Construct the type and home
	// tables together, converting each declared-local run only once.
	f.v6NonNullLocalMask = 0
	f.v6ArrayRefLocalMask = 0
	f.v6HeapRefLocalMask = 0
	f.v6NullCheckedLocalMask = 0
	f.v6NotI31LocalMask = 0
	f.v6NonNullStackID = nilNodeID
	f.v6StructBaseLocal = 0
	f.v6LastRefTestNode = nilNodeID
	f.v6LastRefTestLocal = 0
	f.v6LastRefTestX15 = false
	f.v6FreshNurseryLocalMask = 0
	f.v6FreshNurseryStackID = nilNodeID
	f.v6NonNegMask = 0
	f.v6ArrLenLocal = [64]int16{}
	f.v6PendingArrLen = 0
	f.v6LastCmpDepth = 0
	f.v6IfGuardDepth = 0
	f.v6ArrBCEIdxLocal = -1
	f.v6ArrBCE1 = false
	f.v6ArrBCE2 = false
	f.v6AllocLoopDepth = 0
	f.v6AllocLoopPtrFree = false
	f.v6AllocLoopHasHdr = false
	f.v6AllocLoopTypeIdx = 0
	f.v6ColdBuf = f.v6ColdBuf[:0]
	f.v6ColdStubs = f.v6ColdStubs[:0]
	f.v6LastPFFallbackN = 0
	f.v6LastPFCold = false
	f.v6ForceColdNextPF = false
	f.v6StructSetDstReg = regNone
	f.v6StructSetFused = false
	f.t1Live = nil
	i, slots := 0, 0
	isArrayRefValType := func(vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		h := vt.Ref().Heap()
		if h.Kind() == wasm.HeapDefType {
			k, ok := h.DefCompKind()
			return ok && k == wasm.CompArray
		}
		if h.Kind() != wasm.HeapTypeIndex {
			return false
		}
		st, ok := f.m.TypeSubType(h.Type().Index)
		return ok && st.Comp.Kind == wasm.CompArray
	}
	isHeapRefValType := func(vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		h := vt.Ref().Heap()
		if h.Kind() == wasm.HeapAbs {
			return h.Abs() == wasm.HeapStruct || h.Abs() == wasm.HeapArray
		}
		if h.Kind() != wasm.HeapTypeIndex || f.m == nil {
			return false
		}
		st, ok := f.m.TypeSubType(h.Type().Index)
		return ok && (st.Comp.Kind == wasm.CompStruct || st.Comp.Kind == wasm.CompArray)
	}
	for _, param := range ft.Params {
		typ := mtOf(param)
		f.localType[i], f.localSlot[i] = typ, uint32(slots)
		if i < 64 {
			if param.Kind() == wasm.ValRef && !param.Ref().Nullable() {
				f.v6NonNullLocalMask |= 1 << uint(i)
			}
			if isArrayRefValType(param) {
				f.v6ArrayRefLocalMask |= 1 << uint(i)
			}
			if isHeapRefValType(param) {
				f.v6HeapRefLocalMask |= 1 << uint(i)
			}
		}
		slots += typ.stackSlots()
		i++
	}
	for _, run := range c.Locals.Runs {
		typ := mtOf(run.Type)
		nonNull := run.Type.Kind() == wasm.ValRef && !run.Type.Ref().Nullable()
		arrRef := isArrayRefValType(run.Type)
		heapRef := isHeapRefValType(run.Type)
		nonNeg := typ == mtI32
		for k := uint32(0); k < run.Count; k++ {
			f.localType[i], f.localSlot[i] = typ, uint32(slots)
			if i < 64 {
				if nonNull {
					f.v6NonNullLocalMask |= 1 << uint(i)
				}
				if arrRef {
					f.v6ArrayRefLocalMask |= 1 << uint(i)
				}
				if heapRef {
					f.v6HeapRefLocalMask |= 1 << uint(i)
				}
				if nonNeg {
					f.v6NonNegMask |= 1 << uint(i)
				}
			}
			slots += typ.stackSlots()
			i++
		}
	}
	f.nLocalSlots = slots
	// Guard mode relies on the protected linear-memory mapping instead of
	// explicit minimum-memory checks, so the local-address proof has no
	// consumer. Avoid a redundant full-body walk on the ordinary Darwin path.
	if !guardMode && hints.flags.has(hintTouchesMemory) {
		f.prepareLocalAddressBounds(c.BodyBytes)
	}
	// Integer pointer loops with calls keep canonical loaded addresses in their
	// producer registers. Floating-point functions retain the load rename policy;
	// unknown upper bits still require canonicalization.
	if f.hasLoop && f.loadDefinedLocals != 0 && hints.flags.has(hintHasCall) {
		integerLocals := true
		for _, typ := range f.localType {
			if typ != mtI32 && typ != mtI64 {
				integerLocals = false
				break
			}
		}
		if integerLocals {
			f.loadDefinedLocals = 0
		}
	}
	f.canonicalI32Params = canonicalI32ParamMask(hints, f.localType, f.nParams, f.opt(optValueFacts))
	hasCall := hints.flags.has(hintHasCall)
	if f.v6NoGC && hasCall && !hints.hasTailTransfer() && !f.moduleEH && !v6LeafHasNonGCHelperCall(c.BodyBytes, f.classifier) {
		hasCall = false
	}
	localTailLeaf := buildfeatures.TailCall != 0 && hasCall && hints.hasTailTransfer() && f.onlyLocalTailTransfers(c.BodyBytes)
	if localTailLeaf {
		hasCall = false
		if hints.flags.has(hintCallsSelf | hintHasNonDirectCall) {
			f.hasLoop = true // removed self relocations must remain logically unbounded
		}
		f.stats.peep("tail-local-leaf")
	}
	touchesMemory := hints.flags.has(hintTouchesMemory)
	// A private prepared entry establishes X26 and preserves the full Go
	// callee-saved set, so small integer functions need not be leaves. Keep host
	// imports on the adapter unless the native-host candidate below is proven;
	// memory-touching functions, module-pinned globals and EH retain the adapter. A module-level memory alone is harmless when this function's
	// bounded scan proves that its body never reads, writes, or grows memory.
	// A native-host candidate has a register entry, but its runtime admission
	// still requires the module-wide work proof and a proven native import.
	directPrepared := policy.EnabledOption(optPreparedDirectEntry) && policy.EnabledOption(optRegABI) && (preparedDirectIntSig(ft) || preparedDirectFloatSupported && (preparedDirectFloatSig(ft) || preparedDirectMixedSig(ft))) && !touchesMemory && len(modGlobals) == 0 && !hints.flags.has(hintModuleEH) && len(c.BodyBytes) <= 96 && nLocals <= 8 &&
		((m.ImportedFuncCount() == 0 && (m.MemCount() == 0 || !hasCall)) ||
			policy.EnabledOption(optNativeLeafHost) && policy.EnabledOption(optPreparedBoundedEntry) && m.ImportedFuncCount() == 1 && sc.hostSegmentProofs.Bounded(m, funcIdx, true))
	f.hasLoop = hints.flags.has(hintHasLoop)
	pageShift0 := mt0.EffectivePageSizeLog2()
	minMemAtLeast4 := mt0.Limits.Min != 0 && (pageShift0 >= 2 || mt0.Limits.Min >= uint64(4)>>pageShift0)
	if !f.threadedMemory0 && commonBoundsLimitEnabled && hints.bounds4OpCount() >= 2 && f.memSizeReg != regNone && !hasCall && hints.flags.has(hintHasControlFlow) && len(modGlobals) == 0 &&
		minMemAtLeast4 && touchesMemory {
		f.memLimitReg, f.memLimitExtent = X25, 4
		f.reserved = f.reserved.add(f.memLimitReg)
		f.stats.peep("common-bounds-limit")
		f.stats.peepN("common-bounds-limit-candidate", int(hints.bounds4OpCount()))
	}
	effectiveHints := *hints
	effectiveHints.flags.assign(hintHasCall, hasCall)
	f.preserveCallerPins = preservesCallerPins(ft, nLocals, effectiveHints.funcHints)
	if f.preserveCallerPins {
		for _, r := range pinnedLocalRegs {
			f.reserved = f.reserved.add(r)
		}
		for _, r := range [...]Reg{X24, X25, X27} {
			f.reserved = f.reserved.add(r)
		}
		for _, r := range [...]Reg{X8, X9, X10, X11, mergeReg} {
			f.reserved = f.reserved.add(r)
		}
	}
	regABI := policy.EnabledOption(optRegABI) && (sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft)) || (f.gcDisableLegacyHandleCast && !f.v6NoRefRegABI && sigFitsV6RefRegABI(ft)))
	// Only wrapper-ABI code reads frResultsOff. Register-ABI adapters preserve X3
	// below the internal frame, while direct internal and tail paths return in
	// registers. EH and GC frame plans retain the established fixed layout until
	// their independently generated offset tables become header-relative.
	f.compactFrameHeader = regABI && !f.moduleEH && (gcFrameRoots == nil || f.nLocalSlots > 0)
	if f.compactFrameHeader && !f.prepareCompactGCFrameHeader(gcFrameRoots) {
		f.compactFrameHeader = false
	}
	if f.compactFrameHeader {
		f.stats.peep("frame-header-elide")
	}
	// The original body scan already saw effects and loops that the scalar
	// tape cannot represent. There is no need to decode those bodies again.
	if !hints.flags.has(hintHasCall | hintHasLoop | hintTouchesMemory | hintHasFloatConst | hintUsesBulkMem | hintMutatesTable) {
		f.scalarSummary = f.admitScalar(c)
	}
	if f.scalarSummary.Eligible {
		pinLocals = false
	} else {
		sc.ensureTargetStack()
	}
	f.calleeSavedGPMask = sc.calleeSavedGP
	f.calleeSavedFPMask = sc.calleeSavedFP
	f.calleeSavedABI = sc.calleeSavedGP != 0 || sc.calleeSavedFP != 0
	f.calleeClobbers = sc.calleeClobbers
	gpPool := gpPinPoolWithPolicy(sc.gpPinPool[:0], regABI, f.nParams, !hasCall, policy)
	if f.memLimitReg != regNone {
		gpPool = withoutReg(gpPool, f.memLimitReg)
	}
	if f.moduleEH {
		// X22 carries the active handler across every local call in an
		// exception-enabled module. Cross-instance call paths save it explicitly.
		gpPool = withoutReg(gpPool, ehReg)
		f.reserved = f.reserved.add(ehReg)
	}
	if f.gcStructHelpers || f.gcArrayHelpers || f.gcDisableLegacyHandleCast {
		// Hard Invariant 1 (X18/X27/X28 untouched) & Section 4.1 pinned GC regs:
		// X19 = CAGE_BASE, X20 = MUTATOR_CTX. Also remove X15 from gpPool so
		// v6 decoded-struct-base caching stays free without aborting later pins (X8/X7/X6).
		for _, r := range [...]Reg{X19, X20, X27} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
		if f.gcDisableLegacyHandleCast && f.gcStructHelpers {
			gpPool = withoutReg(gpPool, X15)
		}
	}
	if policy.EnabledOption(optLeafScratchPins) && !hasCall {
		// Keep the conservative loop exclusion and reserve X12-X14 for memory,
		// table and segment helpers (including inlined helpers). Scalar leaves
		// retain all three extra candidates.
		if !hints.flags.has(hintHasLoop | hintUsesBulkMem) {
			gpPool = append(gpPool, X12, X13)
		}
		if !hints.flags.has(hintUsesBulkMem) && len(m.Tables) == 0 {
			gpPool = append(gpPool, X14)
		}
	}
	if f.calleeSavedABI && f.calleeSavedGPMask != 0 {
		var reordered [32]Reg
		rn := 0
		if hasCall {
			// Calling functions put all callee-saved GP regs (including X24/X25/X27
			// when available) first so calling loops keep up to 7-8 GP locals call-safe.
			for _, r := range gpPool {
				if f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
			for _, r := range gpPool {
				if !f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
		} else {
			// Leaf functions prefer caller-saved GP pins first so they avoid saving
			// and restoring callee-saved registers in their prologue/epilogue.
			for _, r := range gpPool {
				if !f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
			for _, r := range gpPool {
				if f.calleeSavedGPMask.has(r) {
					reordered[rn] = r
					rn++
				}
			}
		}
		gpPool = append(gpPool[:0], reordered[:rn]...)
	}
	if policy.EnabledOption(optEntryArgPins) && regABI && !hasCall {
		gpPool = append(gpPool, X2, X3, X4, X5, X6, X7)
	}
	// The inline bulk-memory helpers use X9/X10/X11 as fixed dst/src/count
	// registers after canonicalizing the operand stack. They do not participate in
	// the general allocator, so assigning a local to one of those registers would
	// let bulk memory/table helpers silently overwrite live local state (fannkuch's dynamic
	// memory.copy turned its permutation loop into an infinite loop). The pre-scan
	// records this lowering class; reserve only the colliding helper registers
	// and retain the rest of the call-free pin pool.
	if hints.flags.has(hintUsesBulkMem) {
		gpPool = withoutReg(withoutReg(withoutReg(gpPool, X9), X10), X11)
	}
	// A call-free function can execute loop-nested scalar result joins far more
	// often than it enters or exits. Keep the canonical merge register available
	// in that class instead of spending it on one additional whole-function
	// local; this removes a spill/reload pair from each single-result join edge.
	if f.opt(optWeightedScalarMerge) && f.regMerge && !hasCall && hints.hasHotScalarMerge() {
		gpPool = withoutReg(gpPool, mergeReg)
		f.stats.peep("weighted-reg-merge")
	}
	// Memory-touching call-makers with imports or tables retain only the native
	// callee-saved pin block. Host/cross-instance/indirect setup has a wider
	// caller-clobbered surface, but X19-X25 survive those boundaries and the
	// STACK_REG model still publishes dirty values before calls. Keeping this
	// narrow block also lets hot loops remain resident when a cold import follows
	// them, matching the safe AMD64 treatment of its callee-saved pin set.
	loopLocalPinSites := uint16(0)
	safeColdLocalCalls := f.opt(optColdCallLocalPins) && !hints.flags.has(hintHasNonDirectCall|hintCallsImport) &&
		(!hints.flags.has(hintHasLoopCall) || localLoopPinsEnabled)
	safeLoopLocalCalls := hasCall && safeColdLocalCalls && hints.flags.has(hintHasLoopCall)
	safeMemoryCallPins := ((hints.flags.has(hintCallsSelf) && m.ImportedFuncCount() == 0) || safeColdLocalCalls) && len(m.Tables) == 0
	if safeLoopLocalCalls && safeMemoryCallPins && !(hints.flags.has(hintCallsSelf) && m.ImportedFuncCount() == 0) {
		loopLocalPinSites = hints.callRelocSiteCount()
	}
	// An ordinary direct same-instance call publishes dirty locals before argument
	// staging; a pin-preserving leaf reserves X8 above. X8 is therefore available
	// as one more STACK_REG-managed local between proven local calls. Keep it out
	// of modules with imports and the ordinary call-making pool: imports, indirect
	// calls, tables and unproven sites have wider fixed-register surfaces. The
	// assignment gate below charges every known boundary before using it.
	if hasCall && loopLocalPinSites != 0 && m.ImportedFuncCount() == 0 && f.opt(optX8Pin) && !f.reserved.has(X8) {
		gpPool = append(gpPool, X8)
	}
	// v6 WasmGC reserves X19 (CAGE_BASE), X20 (MUTATOR_CTX), and X27 (Go reserved),
	// shrinking the call-making GP pin pool from 10 down to 7 registers. Replenish
	// with X8, X7, X6 as STACK_REG-managed caller-saved pins when the function has
	// no linear memory, no imports, no EH, and <= 6 params so hot loop variables
	// (like VM pc/stack/prog) stay in registers instead of spilling to the stack.
	if f.gcDisableLegacyHandleCast && hasCall && regABI && !touchesMemory && !f.moduleEH && m.ImportedFuncCount() == 0 && f.nParams <= 6 && !hints.flags.has(hintCallsImport) {
		for _, r := range [...]Reg{X8, X7, X6} {
			if f.reserved.has(r) {
				continue
			}
			present := false
			for _, g := range gpPool {
				if g == r {
					present = true
					break
				}
			}
			if !present {
				gpPool = append(gpPool, r)
			}
		}
	}
	if touchesMemory && hasCall && !safeMemoryCallPins {
		gpPool = callSafePinPool(gpPool)
	}
	if f.memSizeReg != regNone {
		gpPool = withoutReg(gpPool, f.memSizeReg) // X27 is the module-wide memBytes cache
		f.reserved = f.reserved.add(f.memSizeReg)
	} else if guardMode && hasCall && touchesMemory {
		// Don't pin locals to the call-scratch registers X9/X10/X11 in a
		// memory-touching, call-making function under guard-page bounds. Guard mode
		// elides the inline bounds-check code, which shifts the register liveness
		// around a call's argument staging + linMem/trap setup; a pinned local in a
		// call-scratch register is meant to be spill-managed by the STACK_REG model,
		// but in that guard-page window the staging runs out of free scratch and
		// silently corrupts the pinned value (the #144/sqlite-tokenizer register-
		// pressure class — the same one that motivated excluding the wrapper-arg
		// registers). Explicit bounds keep the check code that preserves these
		// registers here, so this is guard-page-specific. Pinning is a pure speed
		// optimization, so excluding these registers only for this class is always
		// correct. Excluding X27 instead is NOT a fix: it pushes a pin onto
		// X9/X10/X11 for other modules and reintroduces the bug.
		gpPool = withoutReg(withoutReg(withoutReg(gpPool, X9), X10), X11)
	}
	// Cache immutable instance dispatch metadata in an otherwise
	// unused callee-saved register. Admit only import-only scalar call graphs.
	fixedShared := !guardMode && len(m.Memories) == 1 && mt0.Shared && !mt0.Limits.Addr64 && mt0.Limits.HasMax && mt0.Limits.Min == mt0.Limits.Max
	nativeLeaf := f.opt(optNativeLeafHost)
	fixedSharedGo := false
	if fixedShared && m.ImportedFuncCount() == 1 && f.opt(optDirectGoHostImport) && os.Getenv("WAGO_ARM64_FIXED_SHARED_GOCALL") != "0" {
		if sig, ok := m.ImportFuncType(0); ok {
			fixedSharedGo = len(sig.Params) == 1 && sig.Params[0] == wasm.I32 && len(sig.Results) == 1 && sig.Results[0] == wasm.I32
		}
	}
	if (nativeLeaf || fixedSharedGo) && syncHostCalls && hints.flags.has(hintCallsImport) && hints.flags.has(hintHasLoopCall) && !hints.flags.has(hintHasNonDirectCall|hintModuleEH) && len(modGlobals) == 0 && m.GlobalCount() == 0 && len(customInstructions) == 0 && len(gcTypeLayouts) == 0 {
		proof := boundedHostSegments()
		if !proof && fixedShared {
			proof, _ = shared.BoundedFixedSharedHostSegments(c.BodyBytes, uint32(m.ImportedFuncCount()), 0)
		}
		used := 0
		for _, score := range hints.localScore {
			if score > 0 {
				used++
			}
		}
		remainingPins := 0
		for _, reg := range gpPool {
			if reg >= X19 && reg <= X24 {
				remainingPins++
			}
		}
		dynamic := false
		for _, binding := range importBindings {
			if binding.Dynamic {
				dynamic = true
				break
			}
		}
		if proof && dynamic && used <= remainingPins && !f.reserved.has(X25) {
			f.cacheImportDispatch = true
			f.sharedNativePins = f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_NATIVE_PINS") != "0"
			gpPool = withoutReg(gpPool, X25)
			f.reserved = f.reserved.add(X25)
			f.stats.peep("import-dispatch-cache")
			if nativeLeaf && used < remainingPins && !f.reserved.has(X24) && (len(m.Memories) == 0 || f.threadedMemory0 && os.Getenv("WAGO_ARM64_SHARED_IMPORT_VARIANT") != "0") && regABI && os.Getenv("WAGO_ARM64_NATIVE_IMPORT_VARIANT") != "0" && os.Getenv("WAGO_ARM64_NATIVE_IMPORT_TARGET_CACHE") != "0" && nativeI32ImportAliases(m) && f.nativeImportVariantEligible(c.BodyBytes) {
				f.cacheNativeImportTarget = true
				gpPool = withoutReg(gpPool, X24)
				f.reserved = f.reserved.add(X24)
				f.stats.peep("native-import-target-cache")
			}
		}
	}
	for _, mg := range modGlobals {
		gpPool = withoutReg(gpPool, mg.reg) // module-pinned global registers
		f.reserved = f.reserved.add(mg.reg)
	}
	// Leave enough unreserved registers for the widest ordinary lowering step:
	// three protected inputs/temporaries plus one result. This is a target-derived
	// bound over the allocatable file after module roles are removed, not a
	// workload heuristic. The allocator may still use these registers normally;
	// whole-function pins alone cannot consume them.
	maxTotalPins := gpPinLimit(f.reserved)
	if f.calleeSavedABI && !hasCall {
		// Leaf functions reserve unused callee-saved regs out of transient
		// allocation after pinning, so transient expressions must always have
		// >= 4 caller-saved GP regs left, while never exceeding maxTotalPins
		// overall (so expression-heavy loops keep enough transient registers).
		maxCallerPins := gpPinLimit(f.reserved.union(f.calleeSavedGPMask))
		var filtered [32]Reg
		fnCount, csUsed := 0, 0
		for _, r := range gpPool {
			if fnCount >= maxTotalPins {
				break
			}
			if f.calleeSavedGPMask.has(r) {
				filtered[fnCount] = r
				fnCount++
			} else if csUsed < maxCallerPins {
				filtered[fnCount] = r
				fnCount++
				csUsed++
			}
		}
		gpPool = append(gpPool[:0], filtered[:fnCount]...)
	} else if len(gpPool) > maxTotalPins {
		gpPool = gpPool[:maxTotalPins]
	}
	if !pinLocals {
		gpPool = nil
	}
	// Hot mutable-int globals share the GP pin pool with locals, holding their VALUE
	// in the register (WARP's model). In call-free functions any loop-accessed global
	// qualifies; in call-making functions only globals accessed inside a CALL-FREE
	// loop do — the spill/reload keeping the cell coherent then lands on the sparse
	// out-of-loop calls, not per iteration. Non-eligible globals use the per-run
	// cell-pointer cache (globalCellPtr).
	var globalHints []shared.GlobalHint
	// A small scalar wrapper is bounded even when its signature exceeds the
	// register ABI. The ordinary adapter only copies a capped number of slots;
	// the finalizer checks the body-work proof before publishing this bit.
	sc.directPreparedBounded = !regABI && f.opt(optPreparedBoundedEntry) && sigIsIntOnly(ft) &&
		len(ft.Params) <= 128 && len(ft.Results) <= 128 && nLocals <= 128 &&
		len(c.BodyBytes) != 0 && len(c.BodyBytes) <= maxBoundedPreparedBodyBytes && !f.hasLoop &&
		!hints.flags.has(hintHasCall|hintUsesBulkMem|hintMutatesTable) &&
		!touchesMemory && len(modGlobals) == 0 && !hints.flags.has(hintModuleEH) &&
		len(customInstructions) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil
	if regABI {
		sc.directPrepared = directPrepared
		sc.directPreparedLight = directPrepared && f.preserveCallerPins && f.opt(optPreparedLightEntry)
		// Scheduler retention and register preservation are independent proofs.
		// This is the byte-backed, loop-free candidate set; module finalization
		// admits only acyclic bounded callees. Calls removed by inlining have no
		// relocation for the finalizer to charge, while bulk/table mutations may
		// lower to guest-counted native loops, so both classes fail closed here.
		// preserveCallerPins independently selects the smaller register-save thunk.
		sc.directPreparedBounded = directPrepared && len(c.BodyBytes) != 0 && !f.hasLoop &&
			!hints.flags.has(hintUsesBulkMem|hintMutatesTable) &&
			len(customInstructions) == 0 && f.opt(optPreparedBoundedEntry)
		globalHints = hints.sparseGlobals
	}
	f.installModuleGlobals(modGlobals)
	f.assignPinnedLocals(hints.localScore, globalHints, gpPool, hasCall, pinLocals, loopLocalPinSites, int(hints.callRelocSiteCount()), hints.flags.has(hintHasLoopCall))
	if f.opt(optLoopTrapCell) && f.loopInterruptible() && f.hasLoop && !hasCall && !f.preserveCallerPins {
		// Prefer X27 when explicit bounds do not own it. Otherwise spend only an
		// extended local-pin register that residency left unused; the poll cache
		// must never evict a hot local merely to save one metadata load.
		if candidate := selectLoopTrapCellReg(f.memSizeReg, f.reserved, f.pinnedLocalMask); candidate != regNone {
			f.trapCellReg = candidate
			f.reserved = f.reserved.add(candidate)
			f.stats.peep("loop-trap-cell")
		}
	}
	for i := range f.locals {
		if r := f.locals[i].reg; r >= X2 && r <= X7 {
			f.stats.peep("entry-arg-local-pin")
		}
	}
	// A call-free register-ABI leaf can keep its integer parameters in the
	// incoming argument registers.  Unlike the normal X19..X23 local pins, those
	// registers are caller-clobbered, so this leaves the caller's pinned locals
	// intact across a hot direct call.  It also removes the otherwise redundant
	// internal-entry arg-to-local moves.  This is deliberately leaf-only: a
	// callee that itself makes a call must retain the normal callee-saved local
	// model for its own call boundaries.
	if (f.preserveCallerPins || (f.v6NoGC && !hasCall && regABI && !f.moduleEH && nLocals == len(ft.Params) && nLocals <= len(intArgRegs))) && !f.scalarSummary.Eligible {
		f.pinLeafRegABIIntParams()
	}
	if f.pinnedLocalMask.has(mergeReg) {
		f.regMerge = false // X15 now holds a pinned local/global, so it can't be the merge register
	}
	// STACK_REG (lazy pinned-local spill) for every call-making function,
	// including memory-touching ones: dirty-only stores before a call, lazy reload
	// on the next read (WARP's model). #68 disabled this for memory functions as a
	// workaround; the actual root cause was the opElse merge edge skipping
	// reconcileLocals (fixed in control.go, TestExecIfElseLocalMerge).
	f.makesCalls = hasCall
	f.scopedConstHints.flags = hints.flags
	if f.opt(optScopedLoopIntConst) && hasCall && hints.loopIntConstCount != 0 {
		f.scopedConstHints = scopedConstHintsFrom(hints)
	}
	f.usesCalls = hasCall && policy.EnabledOption(optStackReg)
	if f.gcDisableLegacyHandleCast && f.usesCalls && !f.moduleEH && f.nLocals > 0 && f.nLocals <= 64 {
		f.computeT1LocalLiveness(c.BodyBytes)
	}
	// A call-free leaf extends the deepest checked stack by exactly one frame; the
	// fence's 256 KiB margin (runtime stackFenceMargin) absorbs that when the frame
	// is provably small. frameSize isn't known until after the body, so bound it:
	// spill slots never exceed the body's operand pushes (< one per body byte).
	f.skipFence = shouldSkipStackFence(hasCall, f.nLocalSlots, len(c.BodyBytes))
	// The return-in-register hint helps compute/call-heavy code (recursion,
	// dispatch) but adds register pressure in the deep, memory-bound call graphs
	// (json-as's TLSF/GC) where it measured as a small regression. Gate it on
	// !touchesMemory so it only fires where it's a win.
	f.singleRegResult = regABI && len(ft.Results) == 1
	f.directPairResult = regABI && !f.coldLarge && !policy.CompactNative && !touchesMemory && hints.globalCount == 0 && f.directIntegerPairCandidate(c)
	if f.singleRegResult {
		rt := mtOf(ft.Results[0])
		f.resultFloat = rt.isFloat()
		f.resultF64 = rt == mtF64
	}
	f.lazyZero = !localTailLeaf && hints.flags.has(hintCallsSelf) && touchesMemory && len(c.BodyBytes) <= 192 && nLocals-len(ft.Params) <= 8

	f.computeCalleeSaveArea(hints, gcTypeLayouts)
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
		for i := range f.gcFrameRoots.Locals {
			idx := int(f.gcFrameRoots.Locals[i].Index)
			if idx >= 0 && idx < f.nLocals {
				f.gcFrameRoots.Locals[i].Offset = uint32(f.localOff(idx))
			}
		}
	}
	f.smallFrameSlot = !sc.forceLargeFrame && !policy.CompactNative && f.opt(optSmallFrame) &&
		f.frameHeaderBytes()+8*f.nLocalSlots+f.ehFrameBytes() <= 3072
	// Reject an already-oversized locals/header frame before emitting any
	// SP-relative homes whose architecture encoding has a smaller displacement.
	// Operand spills can only grow this frame and remain checked after lowering.
	if err := f.validateFrameSize(f.frameSize()); err != nil {
		return nil, nil, 0, err
	}

	if regallocCheckEnabled {
		checkSourceBegin(f.zT1Fn, hostAdapter || !regABI)
	}

	if regABI {
		internalOff, err := f.emitRegABI(c, hostAdapter, hints.localScore, hints.flags.has(hintHasFloatConst), hints)
		if err != nil {
			return nil, nil, 0, err
		}
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.FrameBytes = uint32(f.frameSize())
			if f.gcCallsiteIndex != f.gcFrameRoots.CallMaskCount() {
				f.gcFrameRoots.Exact = false
			}
		}
		if f.opaqueFragments {
			f.threadJumpTables()
		}
		codeEndBeforePool := f.a.Len()
		if err := f.emitFloatConstPool(); err != nil {
			return nil, nil, 0, err
		}
		if f.sc != nil {
			f.sc.codeTailDataBytes = f.a.Len() - codeEndBeforePool
		}
		if regallocCheckEnabled {
			checkSourceFinishEmission(f.zT1Fn)
		}
		internalOff, err = f.finalizeNativeCode(internalOff)
		if err != nil {
			return nil, nil, 0, err
		}
		if regallocCheckEnabled {
			checkSourceVerify(f.zT1Fn)
		}
		f.finalizeStats(len(f.a.B))
		return f.a.B, f.relocs, internalOff, nil
	}

	wrapperTierBranchPos := -1
	if f.sc != nil && f.sc.tierCounterAddr != 0 {
		f.sc.tierDispatchBranchOff = -1
		f.a.Nop() // atomic CMODX patch slot -> B t3Entry
		f.a.MovImm64(X16, f.sc.tierCounterAddr)
		f.a.Load32(X17, X16, 0)
		f.a.SubImm32(X17, X17, 1)
		f.a.Store32(X17, X16, 0)
		wrapperTierBranchPos = f.a.Cbz32(X17)
		f.sc.tierResumeOff = f.a.Len()
	}
	f.prologue(hints.localScore)
	if !f.coldLarge {
		f.preloadLoopIntConsts(hints)
		if hints.flags.has(hintHasFloatConst) {
			f.preloadFloatConsts(c.BodyBytes)
		}
		if buildfeatures.SIMD != 0 && (hints.hasVectorConstCandidates()) {
			f.preloadV128Consts(c.BodyBytes)
		}
	}
	if f.gcDisableLegacyHandleCast {
		// Load pinned v6 GC registers (X20 = MUTATOR_CTX, X19 = CAGE_BASE) once
		// at function entry; hostCallStub preserves X19/X20 across parked calls.
		f.emitLoadV6GCRegs()
	}
	if err := f.runBody(c); err != nil {
		return nil, nil, 0, err
	}
	f.epilogue()
	if profileEnabled {
		f.collectProfileSources(0)
	}
	f.emitV6ColdStubs()
	f.emitTrapStubs()
	f.emitPrivateZeroFillStubs()
	if wrapperTierBranchPos >= 0 {
		coldOff := f.a.Len()
		if f.a.PatchBranch19(wrapperTierBranchPos, coldOff) {
			f.a.MovReg64(linMemReg, X1) // wrapper ABI passes linMem in X1
			f.a.MovImm32(X16, int32(f.sc.tierFuncIdx))
			f.sc.tierDispatchBranchOff = f.a.Len()
			f.a.Branch() // patched to tierUpDispatch during PublishBatchAtOffset
		} else {
			binary.LittleEndian.PutUint32(f.a.B[wrapperTierBranchPos:], 0xD503201F)
			f.sc.tierDispatchBranchOff = -1
		}
	}
	f.emitPhasePadding()
	if err := f.patchFrameAdjusts(); err != nil {
		return nil, nil, 0, err
	}
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.FrameBytes = uint32(f.frameSize())
		if f.gcCallsiteIndex != f.gcFrameRoots.CallMaskCount() {
			f.gcFrameRoots.Exact = false
		}
	}
	codeEndBeforePool := f.a.Len()
	if err := f.emitFloatConstPool(); err != nil {
		return nil, nil, 0, err
	}
	if f.sc != nil {
		f.sc.codeTailDataBytes = f.a.Len() - codeEndBeforePool
	}
	if _, err := f.finalizeNativeCode(0); err != nil {
		return nil, nil, 0, err
	}
	f.finalizeStats(len(f.a.B))
	return f.a.B, f.relocs, 0, nil
}

// preservesCallerPins identifies the deliberately narrow internal-call ABI
// variant used for hot, simple leaves. Such a function has no declared locals,
// calls, memory access, or global access; its integer parameters can stay in the
// incoming argument registers while every caller-pinned register is reserved.
// Consequently it cannot observe or modify caller state outside X0..X7/X16/X17.
func preservesCallerPins(ft *wasm.CompType, nLocals int, h funcHints) bool {
	if !sigFitsRegABI(ft) || !sigIsIntOnly(ft) || nLocals != len(ft.Params) || h.flags.has(hintHasCall|hintTouchesMemory|hintUsesBulkMem) {
		return false
	}
	if h.globalCount != 0 {
		return false
	}
	return true
}

// v6LeafHasNonGCHelperCall reports whether a v6NoGC function body contains any
// real call, memory.grow, bulk-mem/table, atomic, or EH instruction. Because
// computeV6FuncNoGC already proved every 0xfb GC op in a v6NoGC body lowers
// completely inline without helper calls, a false result proves the function
// is a true physical leaf that never clobbers LR.
func v6LeafHasNonGCHelperCall(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.Offset() < len(body) {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		switch op {
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40, 0xfc, 0xfe, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x18, 0x19, 0x1f:
			return true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
	}
	return false
}

// finalizeStats fills the per-function size counters from final compiler state
// (no-op when collection is off). Per-event counters are incremented at their
// emission sites during the body.
func (f *zT1Body) finalizeStats(codeLen int) {
	s := f.stats
	if !diagnosticsEnabled || s == nil {
		return
	}
	s.CodeBytes = codeLen
	s.NativeSize.TotalBytes = codeLen
	s.NativeSize.InternalFunctionBytes = codeLen - s.NativeSize.HostAdapterBytes - s.NativeSize.AdapterToInternalPaddingBytes
	s.GCCodeBytes.Total = codeLen
	s.peepN("logical-move-immediate", f.a.LogicalMoveImmediates)
	s.peepN("compact-move-immediate32", f.a.CompactMoveImmediates32)
	s.peepN("single-negative-move32", f.a.SingleNegativeMoves32)
	s.peepN("indexed-base-reuse", f.a.IndexedBaseReuses)
	s.FrameBytes = f.frameSize()
	s.MaxSpillSlots = f.maxSpill
	s.MaxPendingNodes = int(f.s.maxPending)
}

// runBody opens the function control frame, lowers the body, and patches every
// return/br-to-function site to the current epilogue position.
func (f *zT1Body) runBody(c *wasm.Func) error {
	f.innermostLoop = 0
	if f.scalarSummary.Eligible {
		f.ctrl = f.sc.ctrl[:0]
		return f.scalarBody()
	}

	sc := f.scratchState()
	resultTypes := lowerFunctionResultTypes(sc, f.ft.Results)
	if len(resultTypes) <= len(sc.functionResultTypeArena) {
		f.controlBaseTypeN = uint8(len(resultTypes))
	}
	f.ctrl = append(sc.ctrl[:0], ctrlFrame{kind: cfFunc, resultN: len(resultTypes), branchN: uint32(len(resultTypes)), types: resultTypes})
	if err := f.body(c.BodyBytes); err != nil {
		return err
	}
	f.patchReturnSites()
	return nil
}

func (f *zT1Body) patchReturnSites() {
	sc := f.scratchState()
	for head := sc.retSiteHead; head != 0; {
		site := int(head-1) * 4
		word := rdWord(f.a.B, site)
		head = word & 0x03ffffff
		wrWord(f.a.B, site, word&0xfc000000)
		f.patchBranch26(site, f.a.Len())
	}
}

func gpPinPoolWithPolicy(pool []Reg, regABI bool, nParams int, callFree bool, policy CodegenPolicy) []Reg {
	pool = append(pool, pinnedLocalRegs...) // X19-X23
	pool = append(pool, X24, X25)
	if callFree && policy.EnabledOption(optX8Pin) {
		pool = append(pool, X8)
		// X8 is neither an internal integer argument (X0-X7) nor a fixed-role
		// backend scratch.
	}
	pool = append(pool, X9, X10, X11)
	pool = append(pool, X15)
	if !callFree {
		pool = append(pool, X27)
	}
	return pool
}

// gpPinLimit leaves enough of the target's unreserved allocatable file for the
// widest ordinary lowering step: three protected inputs/temporaries plus one
// result. Whole-function pins are optional; transient lowering must not retry a
// function merely because module roles made the physical file smaller.
func gpPinLimit(reserved regMask) int {
	const minTransientGP = 4
	available := 0
	for _, r := range gpAlloc {
		if !reserved.has(r) {
			available++
		}
	}
	if available <= minTransientGP {
		return 0
	}
	return available - minTransientGP
}

func (f *zT1Body) assignPinnedLocals(scores []uint32, globalHints []shared.GlobalHint, gpPool []Reg, hasCall, pinLocals bool, loopLocalPinSites uint16, callSites int, hasLoopCall bool) {
	if cap(f.locals) < f.nLocals {
		f.locals = make([]localDef, f.nLocals)
	} else {
		f.locals = f.locals[:f.nLocals]
	}
	f.pinSlotMask = 0
	f.hiddenPinSlotMask = 0
	for i := range f.locals {
		facts := valueFacts(0)
		if f.localFactsEnabled && i >= f.nParams && f.localType[i] == mtI32 {
			facts = factUpper32Zero | factBoolean // declared locals start at zero
		}
		f.locals[i] = localDef{reg: regNone, facts: facts, state: lsReg, pinSlot: unpinnedSlot}
	}
	// Module-pinned globals (installModuleGlobals) already occupy globalReg
	// entries; keep them and size for whichever view is larger.
	if len(f.globalReg) < f.m.GlobalCount() {
		f.initGlobalRegs(f.m.GlobalCount())
	}
	// The GP pin pool is shared by hot INT locals and hot globals, both holding their
	// VALUE in the register (WARP's model). A global is a candidate only when it is a
	// mutable int accessed inside a loop (score >= one loop level): WARP pins only int
	// globals as values, and the loop gate ensures the per-iteration memory traffic it
	// removes outweighs the one-time prologue load + epilogue write-back.
	var gpStorage [32]gpCand // no target can dedicate more than its physical register file
	if len(gpPool) > len(gpStorage) {
		panic("arm64: GP pin pool exceeds architectural register file")
	}
	gp := gpStorage[:len(gpPool)]
	gpCount := 0
	if len(gpPool) != 0 {
		scoreLen := len(scores)
		for i := 0; i < f.nLocals; i++ {
			if f.localType[i] == mtI32 || f.localType[i] == mtI64 {
				var score uint32
				if i < scoreLen {
					score = localHotness(scores[i])
				}
				if i < len(f.wideReuseScore) && f.wideReuseScore[i] > score {
					score = f.wideReuseScore[i]
				}
				gpCount = insertGPCandidate(gp, gpCount, gpCand{idx: uint32(i), score: score})
			}
		}
	}
	loopMin := uint32(loopWeight(1))
	for _, gh := range globalHints {
		g := int(gh.Index)
		if gh.Score < loopMin || f.isModuleGlobal(g) || hasCall && !gh.Eligible {
			continue
		}
		gt, ok := f.globalType(gh.Index)
		if !ok || !gt.Mutable || !isIntValType(wasm.GlobalValueType(gt)) {
			continue
		}
		gpCount = insertGPCandidate(gp, gpCount, gpCand{global: true, idx: uint32(g), score: gh.Score})
	}
	for k, c := range gp[:gpCount] {
		// The extended pool slots (beyond the X19-X23 base) only take locals that
		// are actually used (score > 0): pinning a cold local there costs prologue
		// and call-spill traffic for nothing. Zero-score candidates still fill the
		// base slots so byte-backed decoded bodies keep the first-N fallback.
		if (k >= len(pinnedLocalRegs) || f.nLocals > 64) && c.score == 0 {
			break
		}
		if hasCall && f.nLocals > 64 && (callSites >= 16 || hasLoopCall) && c.score < 4 {
			break
		}
		// Direct same-instance calls preserve the ordinary STACK_REG contract, but
		// each extra caller-saved pin adds publication/reload work at every call.
		// Admit X15 only when its loop-weighted traffic repays that boundary cost;
		// X8 and X27 have a higher threshold because they are opportunistic pins
		// that increase pressure around call setup. This uses the generic hint
		// scores and relocation count, rather than recognizing source shapes.
		if hasCall && loopLocalPinSites != 0 {
			if (gpPool[k] == X8 || gpPool[k] == X15 || gpPool[k] == X27) && !(f.gcDisableLegacyHandleCast && !c.global && c.idx < 64) && !localLoopPinProfitable(gpPool[k], loopLocalPinSites, c.score) {
				break
			}
		}
		// X27 is the last, opportunistic call-making pin. Spending it adds one
		// more entry home and call-boundary state transition, so require enough
		// loop-weighted traffic to repay that fixed cost. Twenty loop-level local
		// references (20*loopWeight(1)) separates dense kernels from marginal
		// residents without changing the established X19-X25/X15 assignments.
		if gpPool[k] == X27 && hasCall && c.score < 200 {
			break
		}
		if gpPool[k] == X27 {
			f.stats.peep("cold-call-x27-pin")
		}
		if gpPool[k] == X8 {
			f.stats.peep("direct-call-x8-pin")
		}
		idx := int(c.idx)
		if c.global {
			f.globalReg[idx] = gpPool[k]
			f.recordGlobalPin(uint32(idx))
			f.stats.addPinnedGlobalValue()
			f.pinnedLocalMask = f.pinnedLocalMask.add(gpPool[k])
		} else {
			f.setLocalPin(idx, gpPool[k], false)
			f.stats.addPinnedLocal()
			if f.nLocals > 64 {
				f.stats.peep("wide-reuse-local-pin")
				if diagnosticsEnabled && f.stats != nil {
					f.stats.peep(fmt.Sprintf("wide-reuse-local-%d", idx))
				}
			}
		}
	}
	// Float and v128 locals share the V pin pool. Call boundaries home vector
	// locals at full width and recover them lazily after the call.
	pinV128 := buildfeatures.SIMD != 0 && f.opt(optV128Pins)
	hotV128Candidates := 0
	if pinLocals {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if pinV128 && f.localType[i] == mtV128 && localHotness(scores[i]) > 0 {
				hotV128Candidates++
			}
		}
	}
	fpPinLimit := len(pinnedFLocalRegs)
	deepV128Pins := false
	if !f.opt(optExtendedFPPins) && fpPinLimit > basePinnedFLocalRegs {
		fpPinLimit = basePinnedFLocalRegs
	} else if !hasCall && hotV128Candidates >= 24 {
		// Wide vector kernels have short expression trees but large named v128
		// state. Keep a transient V-register floor matching NEON lowering
		// (v128ConstTransientRegReserve = 7), accounting for V8..V14 reserved
		// under calleeSavedABI in call-free leaves.
		maxAllowed := len(fpAllocRegs) - v128ConstTransientRegReserve
		if f.calleeSavedABI {
			maxAllowed -= f.calleeSavedFPMask.count()
		}
		if maxAllowed > len(pinnedFLocalRegs) {
			maxAllowed = len(pinnedFLocalRegs)
		}
		if maxAllowed < callFreePinnedFLocalRegs {
			maxAllowed = callFreePinnedFLocalRegs
		}
		fpPinLimit = maxAllowed
		deepV128Pins = true
		f.stats.peep("deep-v128-local-pins")
	} else if !hasCall && fpPinLimit > callFreePinnedFLocalRegs {
		// Call-free numeric loops still need room for wide expression trees. Past
		// this point nbody loses more to transient-register pressure than it gains
		// from another local pin. Call-making raytrace has sparse call sites and a
		// much larger live-local set, so its existing STACK_REG path profitably uses
		// the full pool.
		fpPinLimit = callFreePinnedFLocalRegs
	} else if hasCall && fpPinLimit > 27 {
		fpPinLimit = 27
	}
	callHeavy := hasCall && (callSites >= 16 || hasLoopCall)
	if callHeavy && fpPinLimit > 16 {
		fpPinLimit = 16
	}
	if !pinLocals {
		fpPinLimit = 0
	}
	var fcStorage [32]uint16 // bounded by the 32-register architectural V file
	if fpPinLimit > len(fcStorage) {
		panic("arm64: FP pin limit exceeds architectural register file")
	}
	fc := fcStorage[:fpPinLimit]
	fcCount := 0
	if fpPinLimit != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i].isFloat() || (pinV128 && f.localType[i] == mtV128) {
				fcCount = insertLocalCandidate(fc, fcCount, uint16(i), scores)
			}
		}
	}
	fpPool := pinnedFLocalRegs
	if f.calleeSavedABI && !hasCall {
		fpPool = pinnedFLocalRegsLeaf
	}
	usedFP := 0
	for k, local := range fc[:fcCount] {
		i := int(local)
		hot := localHotness(scores[i])
		if (deepV128Pins || f.nLocals > 64) && hot == 0 {
			break
		}
		if callHeavy {
			minScore := uint32(4)
			if k >= 8 && (hasLoopCall || f.nLocals > 64) {
				minScore = loopMin
			}
			if hot < minScore {
				break
			}
		}
		reg := fpPool[usedFP]
		if f.calleeSavedABI && f.localType[i] == mtV128 && f.calleeSavedFPMask.has(reg) {
			// Callee-saved FP area saves 64-bit D8..D14; keep 128-bit v128 pins
			// in caller-saved V-registers.
			found := false
			for j := usedFP + 1; j < fpPinLimit; j++ {
				if !f.calleeSavedFPMask.has(fpPool[j]) && !f.fpinnedLocalMask.has(fpPool[j]) {
					reg = fpPool[j]
					found = true
					break
				}
			}
			if !found {
				continue
			}
		} else {
			for usedFP < fpPinLimit && f.fpinnedLocalMask.has(fpPool[usedFP]) {
				usedFP++
			}
			if usedFP >= fpPinLimit {
				break
			}
			reg = fpPool[usedFP]
			usedFP++
		}
		f.setLocalPin(i, reg, true)
		f.stats.addPinnedLocal()
	}
	f.assignPinnedFloatGlobals(globalHints, hasCall, loopMin, usedFP, fpPinLimit)
}

func globalRegValue(state Reg) Reg {
	if state == regNone {
		return regNone
	}
	return state &^ (globalRegDirty | globalRegFloat)
}

func (f *zT1Fn) initGlobalRegs(n int) {
	f.nGlobalPins = 0
	if cap(f.globalReg) < n {
		f.globalReg = make([]Reg, n)
		for i := range f.globalReg {
			f.globalReg[i] = regNone
		}
		if f.sc != nil {
			f.sc.globalRegCleanLen = n
		}
		return
	}
	f.globalReg = f.globalReg[:n]
	clean := 0
	if f.sc != nil {
		clean = f.sc.globalRegCleanLen
	}
	if clean < n {
		for i := clean; i < n; i++ {
			f.globalReg[i] = regNone
		}
		if f.sc != nil {
			f.sc.globalRegCleanLen = n
		}
	}
}

func (f *zT1Fn) recordGlobalPin(global uint32) {
	n := int(f.nGlobalPins)
	at := 0
	for at < n && f.globalPinIndices[at] < global {
		at++
	}
	if at < n && f.globalPinIndices[at] == global {
		return
	}
	if n == len(f.globalPinIndices) {
		panic("arm64: global pins exceed physical registers")
	}
	copy(f.globalPinIndices[at+1:n+1], f.globalPinIndices[at:n])
	f.globalPinIndices[at] = global
	f.nGlobalPins++
}

// installModuleGlobals records the module-wide global→register pins on this
// function (every function in the module shares the same assignment).
func (f *zT1Fn) installModuleGlobals(pins []moduleGlobalPin) {
	if len(pins) == 0 {
		return
	}
	nG := f.m.GlobalCount()
	if len(f.globalReg) < nG {
		f.initGlobalRegs(nG)
	}
	f.moduleGlobals = pins
	for _, p := range pins {
		f.globalReg[p.global] = p.reg
		f.recordGlobalPin(p.global)
	}
}

func (f *zT1Fn) isModuleGlobal(g int) bool {
	for _, p := range f.moduleGlobals {
		if int(p.global) == g {
			return true
		}
	}
	return false
}

// deriveModuleGlobals / storeModuleGlobals sync the module-pinned globals with
// their cells at wasm↔native boundaries (offset-0 prologues and epilogues, the
// adapter's Go exit, trap stubs) and before wrapper-ABI calls (whose callee's
// offset-0 prologue reloads). Register-ABI calls and returns carry nothing.
// scratch must be a register safe to clobber at the call site.
func (f *zT1Fn) deriveModuleGlobals() {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || !f.isModuleGlobal(g) {
			continue
		}
		f.ld64(reg, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(reg, reg, int32(g*8))
		if f.globalIs64(g) {
			f.ld64(reg, reg, 0)
		} else {
			f.ld32(reg, reg, 0)
		}
	}
}

func (f *zT1Fn) storeModuleGlobals(scratch Reg) {
	f.storeGlobalPins(scratch, false)
}

// Trap exits also persist dirty function-local value pins using a fixed scratch.
func (f *zT1Fn) storeGlobalPins(scratch Reg, valuePins bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || (!f.isModuleGlobal(g) && (!valuePins || !globalRegIsDirty(state))) {
			continue
		}
		f.ld64(scratch, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(scratch, scratch, int32(g*8))
		f.storePinnedGlobalValue(g, state, scratch)
	}
}

// derivePinnedGlobals loads each value-pinned global's current value into its
// register from memory (base → &cell → value, reusing the register for the chain).
// Used in the prologue and to reload after a call (the callee may have changed the
// shared global). A no-op when no globals are pinned.
func (f *zT1Fn) derivePinnedGlobals() {
	f.derivePinnedGlobalsIn(^regMask(0))
}

// derivePinnedGlobalsIn reloads only globals assigned to registers in regs.
// Fixed-register sequences use it to restore their narrow scratch bank without
// touching unrelated value pins.
func (f *zT1Fn) derivePinnedGlobalsIn(regs regMask) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) {
			continue
		}
		if globalRegIsFloat(state) {
			// Narrow masks describe GP clobbers, not the overlapping V-register bank.
			if regs != ^regMask(0) {
				continue
			}
			cell := f.allocReg(maskOf(X0))
			f.ld64(cell, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(cell, cell, int32(g*8))
			gt, _ := f.globalType(uint32(g))
			f.a.LdrF(reg, cell, 0, wasm.EqualValType(wasm.GlobalValueType(gt), wasm.F64))
			f.release(cell)
		} else {
			if !regs.has(reg) {
				continue
			}
			f.ld64(reg, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(reg, reg, int32(g*8))
			if f.globalIs64(g) {
				f.ld64(reg, reg, 0)
			} else {
				f.ld32(reg, reg, 0)
			}
		}
	}
}

// storePinnedGlobals writes value-pinned globals' registers back to their memory
// cells. dirtyOnly (epilogue) writes only the globals this function actually set;
// the call path (dirtyOnly=false) writes all of them before a call so the callee
// observes the current value. Avoids X0 (the int result register) for the
// cell-address scratch.
func (f *zT1Body) storePinnedGlobals(dirtyOnly bool) {
	f.storePinnedGlobalsIn(^regMask(0), dirtyOnly)
}

// storePinnedGlobalsIn writes only globals assigned to registers in regs.
func (f *zT1Body) storePinnedGlobalsIn(regs regMask, dirtyOnly bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) || (globalRegIsFloat(state) && regs != ^regMask(0)) || (!globalRegIsFloat(state) && !regs.has(reg)) || (dirtyOnly && !globalRegIsDirty(state)) {
			continue
		}
		t := f.allocReg(maskOf(reg, X0))
		f.ld64(t, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(t, t, int32(g*8))
		f.storePinnedGlobalValue(g, state, t)
		f.release(t)
	}
}

// zeroDeclaredLocals initializes non-parameter locals. Most functions keep the
// old eager zeroing path; small call+memory functions use WARP-style lazy zero,
// where reads materialize zero on demand and control-flow reconciliation stores it
// to the frame before paths diverge when required.
func (f *zT1Fn) zeroDeclaredLocals(localScores []uint32) {
	if f.scalarSummary.Eligible {
		// ScalarState owns zero values and establishes homes only when needed.
		return
	}
	if buildfeatures.ExceptionHandling != 0 {
		f.zeroEHGCRootLanes()
	}
	if f.nLocals <= f.nParams {
		return
	}
	if !f.lazyZero {
		a := f.a
		pairZeros := f.opt(optEntryZeroPairs)
		entryInitElision := f.opt(optEntryInitElision)
		gcCandidate := f.tracksGCFrameRoots()
		pendingZero := int32(-1)
		// AArch64 has a zero register (XZR): store it directly, no scratch to clear.
		for i := f.nParams; i < f.nLocals; i++ {
			if entryInitElision && i < 64 && ((i < len(localScores) && localScores[i]&localScoreEntryInitialized != 0) || (!gcCandidate && f.t1Live != nil && f.t1Live.IsDeadAtEntry(i))) && (!gcCandidate || !f.gcFrameRoots.TracksLocal(uint32(i)) || !f.gcFrameRoots.Conservative) {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				f.stats.peep("entry-init-elide")
				continue
			}
			if pr, _, ok := f.pinReg(i); ok && f.localType[i] == mtV128 {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.NeonEor16b(pr, pr, pr) // zero the whole 128-bit pin register
			} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.MovImm64(pr, 0)
			} else if ok && isFloat {
				if pairZeros {
					pendingZero = f.flushDeclaredZeroSlot(pendingZero)
				}
				a.FmovFromGpr(pr, ZR, false) // fmov d,xzr → 0.0
			} else if f.localType[i] == mtV128 {
				if pairZeros {
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i))
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i)+8)
				} else {
					f.st64(SP, f.localOff(i), ZR)
					f.st64(SP, f.localOff(i)+8, ZR)
				}
			} else {
				if pairZeros {
					pendingZero = f.queueDeclaredZeroSlot(pendingZero, f.localOff(i))
				} else {
					f.st64(SP, f.localOff(i), ZR)
				}
			}
		}
		if pairZeros {
			f.flushDeclaredZeroSlot(pendingZero)
		}
		return
	}
	for i := f.nParams; i < f.nLocals; i++ {
		f.markDeclaredLocalZero(i)
	}
}

func (f *zT1Fn) flushDeclaredZeroSlot(pending int32) int32 {
	if pending >= 0 {
		f.st64(SP, pending, ZR)
	}
	return -1
}

// emitStackFenceCheck traps (StackFence → "call stack exhausted") when SP has
// dropped below the fence stored at [linMem-72], turning unbounded recursion into
// a clean trap instead of a fault. A zero fence disables the check (SP > 0).
func (f *zT1Fn) emitStackFenceCheck(linMemReg, scratch Reg) {
	if !f.opt(optStackFence) || f.skipFence {
		return
	}
	f.ld64(scratch, linMemReg, -72)
	f.a.CmpSP64(scratch)            // CMP SP, scratch (SP-in-Rn extended-register form)
	f.trapIf(condB, trapStackFence) // SP below the fence → cold stub
}

// emitHostAdapter emits the wrapper-to-register ABI bridge and returns the BL
// site that will be patched to the internal entry after the function body.
func (f *zT1Fn) emitHostAdapter(np, rN int) int {
	a := f.a
	a.MovReg64(linMemReg, X1) // linMem → linMemReg: the module-wide invariant the internal entry inherits
	if f.memSizeReg != regNone {
		// Offset-0 entry (from Go, or an indirect call): establish the module-wide
		// memBytes cache before the internal entry runs (which relies on it).
		f.loadMemoryCache()
	}
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
	if f.gcDisableLegacyHandleCast {
		// Load pinned v6 GC registers (X20 = MUTATOR_CTX, X19 = CAGE_BASE) once
		// at the Go→Wasm adapter entry; internal calls and hostCallStub preserve X19/X20.
		f.emitLoadV6GCRegs()
	}
	a.StpPre(LR, X3, SP, -16) // save LR (BL clobbers it) + results ptr; keeps SP 16-aligned
	gp, fp := 0, 0
	x0ArgOff := int32(-1) // the arg targeting X0 aliases the serArgs base: load it LAST
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			a.FLoadDisp(fpArgRegs[fp], X0, int32(8*i), mt == mtF64)
			fp++
		} else {
			if intArgRegs[gp] == X0 {
				x0ArgOff = int32(8 * i)
			} else {
				f.ld64(intArgRegs[gp], X0, int32(8*i))
			}
			gp++
		}
	}
	if x0ArgOff >= 0 {
		f.ld64(X0, X0, x0ArgOff)
	}
	if f.sharedTailAdapterReturn {
		if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
			f.emitSharedAdapterReturnAddr(LR, shape)
			adapterCall := a.Branch()
			f.adapterReturnOff = 0
			f.sharedTailAdapterShape = int8(shape)
			f.adapterEndOff = a.Len()
			if diagnosticsEnabled && f.stats != nil {
				f.stats.NativeSize.HostAdapterBytes = a.Len()
			}
			return adapterCall
		}
	}
	adapterCall := a.Bl()
	f.adapterReturnOff = adapterCall + 4
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.AdapterReturnOffset = uint32(adapterCall + 4)
	}
	if registerQuadResultsSupported && rN > 2 && !sigIsFloatOnly(f.ft) {
		// X3 may be result 3; restore the results pointer into X8 instead.
		a.LdpPost(LR, X8, SP, 16)
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FStoreDisp(X8, int32(i*8), Reg(fp), mtOf(typ) == mtF64)
				fp++
			} else {
				f.st64(X8, int32(i*8), []Reg{X0, X1, X2, X3, X4, X5, X6, X7}[gp])
				gp++
			}
		}
	} else {
		a.LdpPost(LR, X3, SP, 16) // restore LR + results ptr
	}
	f.storeModuleGlobals(X2) // Go exit: module-pinned registers → cells
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FStoreDisp(X3, int32(i*8), Reg(i), mtOf(typ) == mtF64)
		}
	}
	if rN == 1 {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FStoreDisp(X3, 0, 0, rt == mtF64)
		} else {
			f.st64(X3, 0, X0)
		}
	} else if rN == 2 {
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FStoreDisp(X3, 0, 0, mtOf(f.ft.Results[0]) == mtF64)
			f.st64(X3, 8, X0)
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			f.st64(X3, 0, X0)
			a.FStoreDisp(X3, 8, 0, mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FStoreDisp(X3, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else {
			f.st64(X3, 0, X0)
			f.st64(X3, 8, X1)
		}
	}
	a.Ret()
	f.adapterEndOff = a.Len()
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.HostAdapterBytes = a.Len()
	}
	return adapterCall
}

// emitRegABI emits a register-ABI function as [host adapter | internal entry].
// The adapter at offset 0 keeps the wrapper ABI working for exports/host calls;
// the internal entry takes args in GP/V registers and returns numeric results
// in independent GP/FP banks.
// Returns the internal entry's offset within the function's code.
func (f *zT1Body) emitRegABI(c *wasm.Func, hostAdapter bool, localScores []uint32, hasFloatConst bool, intConstHints *funcHintView) (int, error) {
	a := f.a
	np, rN := f.nParams, len(f.ft.Results)

	// Host→internal adapter (offset 0): in X0=serArgs, X1=linMem, X2=trap,
	// X3=results; loads args into registers, calls the internal entry, stores the
	// register results.
	gp, fp := 0, 0
	var adapterCall int
	cachedAdapter := false
	if hostAdapter {
		if f.sc != nil && !f.sharedTailAdapterReturn {
			if template, returnOff, endOff, ok := f.sc.adapterTemplate.lookup(f.ft, f.memSizeReg); ok {
				a.B = append(a.B, template...)
				f.adapterReturnOff = returnOff
				f.adapterEndOff = endOff
				adapterCall = returnOff - 4
				cachedAdapter = true
				if f.gcFrameRoots != nil {
					f.gcFrameRoots.AdapterReturnOffset = uint32(returnOff)
				}
				if diagnosticsEnabled && f.stats != nil {
					f.stats.NativeSize.HostAdapterBytes = endOff
					f.stats.NativeSize.AdapterToInternalPaddingBytes = len(template) - endOff
				}
			}
		}
		if !cachedAdapter {
			adapterCall = f.emitHostAdapter(np, rN)
		}
	}

	// Internal entry (frameless): linMemReg (linMem) is inherited from the caller —
	// every wasm function keeps it pinned, and the adapter establishes it at the
	// Go boundary — and the trap cell pointer lives in basedata, so the entry
	// carries no environment setup at all (WARP's model). Args in GP/V regs.
	if hostAdapter && !cachedAdapter {
		beforeAlign := a.Len()
		if f.adapterBacklink {
			// A 4-byte backlink directly below the internal entry holds its
			// distance from this function's offset-0 adapter. An internal funcref
			// descriptor names only the internal entry; a wrapper-ABI caller
			// tail-enters such a target through the adapter (see
			// emitTailWrapperToAdapterJump). The adapter ends in RET, so the word
			// is never executed, and cached adapter templates carry it along.
			log2 := f.policy.InternalAlignLog2
			if log2 == 0 {
				log2 = 4
			}
			for range alignmentPadding(a.Len()+4, log2) / 4 {
				a.Nop()
			}
			a.B = binary.LittleEndian.AppendUint32(a.B, uint32(a.Len()+4))
		} else {
			f.alignCode(f.policy.InternalAlignLog2)
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.AdapterToInternalPaddingBytes = a.Len() - beforeAlign
		}
	}
	internalOff := a.Len()
	tierUpBranchPos := -1
	if f.sc != nil && f.sc.tierCounterAddr != 0 {
		f.sc.tierDispatchBranchOff = -1
		a.Nop() // atomic CMODX patch slot: overwritten with `B t3InternalOff` on tier-up
		a.MovImm64(X16, f.sc.tierCounterAddr)
		a.Load32(X17, X16, 0)
		a.SubImm32(X17, X17, 1)
		a.Store32(X17, X16, 0)
		tierUpBranchPos = a.Cbz32(X17)
		f.sc.tierResumeOff = a.Len() - internalOff
	}
	f.beginNativeImportVariant()
	if f.makesCalls {
		a.StpPre(FP, LR, SP, -16) // save FP/LR frame record (BL clobbers LR)
		a.AddImm64(FP, SP, 0)     // MOV X29, SP
	}
	f.subRspAt = a.Len()
	if f.smallFrameSlot {
		a.SubImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0)
		a.Movk64(X16, 0, 1)
		a.SubSPReg(X16)
	}
	f.emitCalleeSavePrologue()
	// X16 (backend scratch) is the fence scratch: the reg-ABI args occupy X0-X7 at
	// entry, so an arg register cannot double as scratch here (amd64 used RSI, which
	// is not one of its arg registers).
	f.emitStackFenceCheck(linMemReg, X16)
	if f.trapCellReg != regNone {
		f.ld64(f.trapCellReg, linMemReg, -int32(offTrapCellPtr))
	}
	f.emitInterruptCheck(false)
	f.entryTrapEnd = a.Len()
	if f.cacheImportDispatch {
		f.ld64(X25, linMemReg, -int32(offImportDispatchPtr))
	}
	if f.cacheNativeImportTarget {
		f.ld64(X24, X25, coreruntime.ImportDispatchCodePtrOffset)
		f.a.AddImm64(X24, X24, coreruntime.NativeScalarLeafRegisterEntryOffset)
	}
	gp, fp = 0, 0
	moves := f.scratchState().tmpMoves[:0]
	var fpMovesBuf [8]regMove
	fpMoves := fpMovesBuf[:0]
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			src := fpArgRegs[fp]
			if pr, isFloat, ok := f.pinReg(i); ok && isFloat {
				if pr != src {
					fpMoves = append(fpMoves, regMove{dst: pr, src: src})
				}
			} else {
				a.FStoreDisp(SP, f.localOff(i), src, mt == mtF64)
			}
			fp++
		} else if f.scalarSummary.Eligible {
			// Transfer the untouched incoming register to shared ownership. There
			// is no valid frame copy until the shared state explicitly stores one.
			if f.canonicalI32Local(i) {
				a.MovReg32(intArgRegs[gp], intArgRegs[gp])
				f.stats.peep("entry-i32-param-canonicalize")
			}
		} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
			if f.canonicalI32Local(i) {
				if pr == intArgRegs[gp] {
					a.MovReg32(pr, pr)
				} else if pr >= X8 {
					// Pinned locals live in X8..X15/X19..X27 (disjoint from incoming
					// intArgRegs X0..X7), so MOV Wd, Ws both copies and zero-extends
					// in one instruction instead of MOV W0, W0 + MOV Xd, X0.
					a.MovReg32(pr, intArgRegs[gp])
				} else {
					a.MovReg32(intArgRegs[gp], intArgRegs[gp])
					moves = append(moves, regMove{dst: pr, src: intArgRegs[gp]})
				}
				f.stats.peep("entry-i32-param-canonicalize")
			} else if pr != intArgRegs[gp] {
				moves = append(moves, regMove{dst: pr, src: intArgRegs[gp]})
			}
		} else {
			if f.canonicalI32Local(i) {
				a.MovReg32(intArgRegs[gp], intArgRegs[gp])
				f.stats.peep("entry-i32-param-canonicalize")
			}
			f.st64(SP, f.localOff(i), intArgRegs[gp])
		}
		if !mt.isFloat() {
			gp++
		}
	}
	if len(fpMoves) != 0 {
		fpSwapSlot := -1
		fpSwapChains := resolveRegMovesWindow(fpMoves,
			func(dst, src Reg) { a.FmovReg(dst, src, true) },
			func(x, y Reg) {
				if fpSwapSlot < 0 {
					fpSwapSlot = f.allocSpillSlot()
				}
				off := f.spillOff(fpSwapSlot)
				f.fst(SP, off, x, true)
				a.FmovReg(x, y, true)
				f.fld(y, SP, off, true)
			},
			func(r0, r1, r2 Reg) {
				if fpSwapSlot < 0 {
					fpSwapSlot = f.allocSpillSlot()
				}
				off := f.spillOff(fpSwapSlot)
				f.fst(SP, off, r0, true)
				a.FmovReg(r0, r1, true)
				a.FmovReg(r1, r2, true)
				f.fld(r2, SP, off, true)
			})
		f.stats.peepN("machine-swap-chain", fpSwapChains)
	}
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
	f.entryLocalsInit = a.Len()
	f.zeroDeclaredLocals(localScores)
	if !f.coldLarge {
		if hasFloatConst {
			f.preloadFloatConsts(c.BodyBytes)
		}
		if buildfeatures.SIMD != 0 && (intConstHints.hasVectorConstCandidates()) {
			f.preloadV128Consts(c.BodyBytes)
		}
	}
	f.derivePinnedGlobals()
	if !f.coldLarge {
		f.preloadLoopIntConsts(intConstHints)
	}
	if f.memSizeReg == X17 {
		// X17 is caller-clobbered backend scratch, so establish this leaf-local
		// cache after entry setup and immediately before the body that consumes it.
		f.ld64(X17, linMemReg, -bdCurBytes)
	}
	if f.memLimitReg != regNone {
		// The register-ABI internal entry can be reached directly from another Wasm
		// function, so derive the function-local adjusted limit here rather than in
		// the host adapter alone.
		f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
	}
	if err := f.runBody(c); err != nil {
		return 0, err
	}
	// Body results are canonical; terminal reloads may reuse cache registers.
	// Attempt cleanup owns observer restoration if return emission panics.
	var returnWrites regallocWriteMask
	if regallocCheckEnabled {
		returnWrites = f.checkTerminalWrites()
	}
	f.storePinnedGlobals(true) // write dirty value-pinned globals back to their cells (all returns land here)
	if rN == 1 && !f.singleRegResult {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FLoadDisp(0, SP, f.spillOff(0), rt == mtF64) // result -> V0
		} else {
			f.ld64(X0, SP, f.spillOff(0)) // result -> X0
		}
	} else if rN == 2 && !f.directPairResult {
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FLoadDisp(0, SP, f.spillOff(0), mtOf(f.ft.Results[0]) == mtF64)
			f.ld64(X0, SP, f.spillOff(1))
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			f.ld64(X0, SP, f.spillOff(0))
			a.FLoadDisp(0, SP, f.spillOff(1), mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FLoadDisp(Reg(i), SP, f.spillOff(i), mtOf(typ) == mtF64)
			}
		} else {
			f.ld64(X0, SP, f.spillOff(0))
			f.ld64(X1, SP, f.spillOff(1))
		}
	}
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FLoadDisp(Reg(i), SP, f.spillOff(i), mtOf(typ) == mtF64)
		}
	} else if registerQuadResultsSupported && rN > 2 {
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FLoadDisp(Reg(fp), SP, f.spillOff(i), mtOf(typ) == mtF64)
				fp++
			} else {
				f.ld64([]Reg{X0, X1, X2, X3, X4, X5, X6, X7}[gp], SP, f.spillOff(i))
				gp++
			}
		}
	}
	// singleRegResult: every exit already produced the result in X0/V0.
	// No trap-slot protocol on return: the runtime zeroes the trap cell before
	// entry, and a trap never returns through here (handler-jump).
	if f.memSizeReg == X17 {
		// Regional leaves can reuse X27. Restore the module bound for direct
		// callers, including when this leaf grew an alias of primary memory.
		f.ld64(X27, linMemReg, -bdCurBytes)
	}
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len()
	if f.smallFrameSlot {
		a.AddImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0) // undo the frame; imm patched after body
		a.Movk64(X16, 0, 1)
		a.AddSPReg(X16)
	}
	if f.makesCalls {
		a.LdpPost(FP, LR, SP, 16) // restore FP/LR
	}
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnWrites)
	}
	if profileEnabled {
		f.collectProfileSources(internalOff)
	}
	f.emitV6ColdStubs()
	f.emitTrapStubs()
	f.emitPrivateZeroFillStubs()
	if tierUpBranchPos >= 0 {
		coldOff := a.Len()
		if a.PatchBranch19(tierUpBranchPos, coldOff) {
			a.MovImm32(X16, int32(f.sc.tierFuncIdx))
			f.sc.tierDispatchBranchOff = a.Len()
			a.Branch() // patched to tierUpDispatch during PublishBatchAtOffset
		} else {
			binary.LittleEndian.PutUint32(a.B[tierUpBranchPos:], 0xD503201F)
			f.sc.tierDispatchBranchOff = -1
		}
	}
	f.emitPhasePadding()

	f.elideRegisterOnlyFrame()
	if err := f.patchFrameAdjusts(); err != nil {
		return 0, err
	}
	if hostAdapter {
		if !cachedAdapter {
			f.patchBranch26(adapterCall, internalOff)
			if f.sc != nil && f.adapterReturnOff != 0 {
				f.sc.adapterTemplate.observe(f.ft, f.memSizeReg, f.a.B[:internalOff], f.adapterReturnOff, f.adapterEndOff)
			}
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterShapeHash = shared.AdapterShapeHash(f.a.B[:f.stats.NativeSize.HostAdapterBytes], adapterCall, 4)
			f.stats.NativeSize.HostAdapterTailBytes = f.stats.NativeSize.HostAdapterBytes - f.adapterReturnOff
			f.stats.NativeSize.HostAdapterTailShapeHash = shared.AdapterShapeHash(f.a.B[f.adapterReturnOff:f.stats.NativeSize.HostAdapterBytes], -1, 0)
		}
	}
	return internalOff, nil
}

func (f *zT1Body) emitPhasePadding() {
	words := f.phasePadWords
	// Preserve downstream fetch alignment while avoiding a long run of NOPs
	// on the entry path. No control-flow target exists inside this padding.
	if words >= 8 && f.opt(optLayoutPaddingSkip) {
		branch := f.a.Branch()
		for range words - 1 {
			f.a.Nop()
		}
		f.patchBranch26(branch, f.a.Len())
	} else {
		for range words {
			f.a.Nop()
		}
	}
	f.phasePadWords = 0
	f.byteBoundsPhaseWords = 0
}

func mtOf(t wasm.ValType) machineType {
	switch {
	case wasm.EqualValType(t, wasm.I32):
		return mtI32
	case wasm.EqualValType(t, wasm.I64):
		return mtI64
	case wasm.EqualValType(t, wasm.F32):
		return mtF32
	case wasm.EqualValType(t, wasm.F64):
		return mtF64
	case wasm.EqualValType(t, wasm.V128):
		return mtV128
	case t.Kind() == wasm.ValRef:
		return mtI64
	}
	return mtNone
}

func countLocals(params []wasm.ValType, locals wasm.Locals) (int, error) {
	n := len(params)
	for _, run := range locals.Runs {
		n += int(run.Count)
	}
	return n, nil
}

// zeroEHGCRootLanes clears the GC lanes of every exception root slot at entry.
// Those lanes are fixed collector roots at every safepoint of the frame, before
// any try_table has initialized its slot.
func (f *zT1Fn) zeroEHGCRootLanes() {
	if f.ehRootCap == 0 || f.gcFrameRoots == nil || !f.gcFrameRoots.HasFixedOffsets() {
		return
	}
	for root := 0; root < f.ehRootCap; root++ {
		for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
			f.st64(SP, f.ehRootOff(root)+8+int32(lane)*8, ZR)
		}
	}
}

// Mandatory patches must not discard a range failure. Keep the first error in
// the existing function state so hot patching needs no allocation or extra code
// bytes. Finalization rejects the function, including failures in late stubs.
// Speculative short-branch probes keep using the encoder directly: they check
// its Boolean result and can replace the instruction with their fallback.
func (f *zT1Fn) patchBranch19(site, target int) {
	if !f.a.PatchBranch19(site, target) {
		f.setRepresentationLimit(functionRepresentationBranchRange)
	}
}

func (f *zT1Fn) patchBranch26(site, target int) {
	if !f.a.PatchBranch26(site, target) {
		f.setRepresentationLimit(functionRepresentationBranchRange)
	}
}

func (f *zT1Fn) compactNative() bool {
	return !f.coldLarge && !nativeCompactionDisabled && (nativeCompactionEnabled || f.policy.CompactNative)
}

func (f *zT1Body) finalizeNativeCode(internalOff int) (int, error) {
	// Mandatory branch patches also occur after body lowering, in return, trap,
	// and adapter code. Reject failures before any optional finalization path.
	if f.representationLimit != functionRepresentationOK {
		return 0, f.representationError()
	}
	if !nativeFinalizerEnabled {
		return internalOff, nil
	}
	if f.scratchState().fragmentOverflow {
		return 0, fmt.Errorf("arm64 finalizer: fragment offset exceeds 32-bit function domain")
	}
	if nativeFinalizerValidate {
		if err := f.validateFinalizerInventory(internalOff); err != nil {
			return 0, err
		}
	}
	oldLen := len(f.a.B)
	if uint64(oldLen) > uint64(^uint32(0)) {
		return 0, fmt.Errorf("arm64 finalizer: finalizer: invalid %d-byte function length", oldLen)
	}
	if !f.compactNative() && !(profileEnabled && f.stats != nil && f.stats.RecordSources) &&
		oldLen < int(invalidCallRelocField) && internalOff >= 0 && internalOff <= oldLen {
		return internalOff, nil
	}
	offsets := finalNativeOffsets{length: oldLen}
	frameDeleted := 0
	if f.compactNative() {
		var err error
		offsets.compact, frameDeleted, err = f.compactFinalNativeCode()
		if err != nil {
			return 0, err
		}
	}
	codeLen := len(f.a.B)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		sites, err := shared.RemapNativeCodeSites(f.stats.CodeSites, offsets)
		if err != nil {
			return 0, err
		}
		f.stats.CodeSites = sites
		mapped, err := shared.RemapNativeSources(f.stats.SourceRanges, offsets)
		if err != nil {
			return 0, err
		}
		f.stats.SourceRanges = mapped
		start, _, ok := offsets.MapRange(internalOff, internalOff)
		if !ok {
			return 0, fmt.Errorf("invalid profile internal entry")
		}
		f.stats.SourceInternalOffset = start
	}

	mappedInternal, err := mapFinalOffset(offsets, internalOff, codeLen, "internal entry")
	if err != nil {
		return 0, err
	}
	internalOff = mappedInternal
	if f.nativeImportRouter > 0 {
		mapped, err := mapFinalOffset(offsets, f.nativeImportRouter, codeLen, "native import router")
		if err != nil {
			return 0, err
		}
		f.nativeImportRouter = mapped
	}
	for i := range f.relocs {
		mapped, err := mapFinalOffset(offsets, int(f.relocs[i].at), codeLen, "call relocation")
		if err != nil {
			return 0, err
		}
		if uint64(mapped) >= uint64(invalidCallRelocField) {
			return 0, fmt.Errorf("arm64 finalizer: call relocation offset %#x exceeds compact domain", mapped)
		}
		f.relocs[i].at = uint32(mapped)
	}
	if f.adapterReturnOff != 0 {
		mapped, err := mapFinalOffset(offsets, f.adapterReturnOff, codeLen, "adapter return")
		if err != nil {
			return 0, err
		}
		f.adapterReturnOff = mapped
	}
	if f.sc != nil && f.sc.tierDispatchBranchOff >= 0 {
		mapped, err := mapFinalOffset(offsets, f.sc.tierDispatchBranchOff, codeLen, "tier dispatch branch")
		if err != nil {
			return 0, err
		}
		f.sc.tierDispatchBranchOff = mapped
	}
	if f.trapBodyEnd > f.trapBodyOff {
		mappedOff, err := mapFinalOffset(offsets, f.trapBodyOff, codeLen, "trap body start")
		if err != nil {
			return 0, err
		}
		mappedEnd, err := mapFinalOffset(offsets, f.trapBodyEnd, codeLen, "trap body end")
		if err != nil {
			return 0, err
		}
		f.trapBodyOff, f.trapBodyEnd = mappedOff, mappedEnd
	}
	if plan := f.gcFrameRoots; plan != nil {
		if plan.AdapterReturnOffset != 0 {
			mapped, err := mapFinalOffset(offsets, int(plan.AdapterReturnOffset), codeLen, "GC adapter return")
			if err != nil {
				return 0, err
			}
			plan.AdapterReturnOffset = uint32(mapped)
		}
		var callsiteErr error
		if !plan.VisitCallsites(func(_ int, callsite shared.GCFrameCallsite) bool {
			var mapped int
			mapped, callsiteErr = mapFinalOffset(offsets, int(callsite.ReturnOffset()), codeLen, "GC call return")
			if callsiteErr != nil {
				return false
			}
			callsite.SetReturnOffset(uint32(mapped))
			return true
		}) {
			if callsiteErr != nil {
				return 0, callsiteErr
			}
			return 0, fmt.Errorf("arm64: malformed GC callsite stream")
		}
	}
	if codeLen != oldLen {
		f.remapNativeSizeStats(offsets.compact, internalOff, frameDeleted)
	}
	return internalOff, nil
}

func mapFinalOffset(offsets finalNativeOffsets, off, codeLen int, what string) (int, error) {
	if offsets.compact == nil {
		if uint(off) <= uint(offsets.length) {
			return off, nil
		}
	} else if mapped, ok := offsets.compact.Map(off); ok {
		return mapped, nil
	}
	return 0, fmt.Errorf("arm64 identity finalizer: %s offset %d is outside %d-byte function", what, off, codeLen)
}

func (f *zT1Fn) ldst(store bool, size int, rt, base Reg, disp int32) {
	switch {
	case disp >= 0 && disp%int32(size) == 0 && disp/int32(size) <= 0xFFF:
		off := uint32(disp)
		switch {
		case store && size == 8:
			f.a.Store64(rt, base, off)
		case store:
			f.a.Store32(rt, base, off)
		case size == 8:
			f.a.Load64(rt, base, off)
		default:
			f.a.Load32(rt, base, off)
		}
	case disp >= -256 && disp < 256:
		switch {
		case store && size == 8:
			f.a.Stur64(rt, base, disp)
		case store:
			f.a.Stur32(rt, base, disp)
		case size == 8:
			f.a.Ldur64(rt, base, disp)
		default:
			f.a.Ldur32(rt, base, disp)
		}
	case !store && disp < -256 && disp >= -0xfff:
		f.a.SubImm64(rt, base, uint32(-disp))
		if size == 8 {
			f.a.Load64(rt, rt, 0)
		} else {
			f.a.Load32(rt, rt, 0)
		}
	case disp >= 0:
		addr := rt
		remaining := uint32(disp)
		if store {
			addr = X16
			if rt == X16 || (base == X16 && base != SP) {
				// X17 can hold an exception root or indirect call target here.
				// Preserve it across the address calculation without enlarging
				// the function's permanent frame.
				f.a.SubSP64(16)
				previous := f.a.ObserveRegalloc(nil)
				f.a.Store64(X17, SP, 0)
				f.a.ObserveRegalloc(previous)
				addr = X17
				if base == SP {
					remaining += 16
				}
			}
		}
		from := base
		for remaining >= 0x1000 {
			step := remaining &^ uint32(0xfff)
			if step > 0xfff000 {
				step = 0xfff000
			}
			f.a.AddImm64LSL12(addr, from, step)
			remaining -= step
			from = addr
		}
		if remaining != 0 {
			f.a.AddImm64(addr, from, remaining)
		}
		switch {
		case store && size == 8:
			f.a.Store64(rt, addr, 0)
		case store:
			f.a.Store32(rt, addr, 0)
		case size == 8:
			f.a.Load64(rt, addr, 0)
		default:
			f.a.Load32(rt, addr, 0)
		}
		if base == SP {
			if store {
				f.a.ObserveFrameStore(rt, disp, size)
			} else {
				f.a.ObserveFrameLoad(rt, disp, size)
			}
		}
		if store && addr == X17 {
			previous := f.a.ObserveRegalloc(nil)
			f.a.Load64(X17, SP, 0)
			f.a.ObserveRegalloc(previous)
			f.a.AddSP64(16)
		}
	default:
		panic("arm64 ldst: byte offset out of range for a single load/store")
	}
}

func (f *zT1Fn) ld64(rt, base Reg, disp int32) {
	if base == SP && f.forwardFrameLoad(rt, disp) {
		return
	}
	if uint32(disp) <= 0xfff*8 && disp&7 == 0 {
		f.a.Load64(rt, base, uint32(disp))
		if base == SP {
			f.rememberFrameLoad(disp, rt)
		}
		return
	}
	f.ldst(false, 8, rt, base, disp)
	if base == SP {
		f.rememberFrameLoad(disp, rt)
	}
}

func (f *zT1Fn) st64(base Reg, disp int32, rt Reg) {
	if base == SP {
		f.invalidateFrameForwardOff(disp)
	}
	if uint32(disp) <= 0xfff*8 && disp&7 == 0 {
		f.a.Store64(rt, base, uint32(disp))
		return
	}
	f.ldst(true, 8, rt, base, disp)
}

func (f *zT1Fn) st32(base Reg, disp int32, rt Reg) {
	if base == SP {
		f.invalidateFrameForwardOff(disp)
		f.invalidateFrameForwardOff(disp &^ 7)
	}
	if uint32(disp) <= 0xfff*4 && disp&3 == 0 {
		f.a.Store32(rt, base, uint32(disp))
		return
	}
	f.ldst(true, 4, rt, base, disp)
}

func (f *zT1Fn) recordFinalizerMarker(off int, marker finalizerMarker) {
	if !nativeFinalizerEnabled || !nativeFinalizerValidate {
		return
	}
	sc := f.scratchState()
	if sc.finalizerMarkers == nil {
		sc.finalizerMarkers = make(map[int]bool, 16)
	}
	sc.finalizerMarkers[finalizerMarkerKey(off, marker)] = true
}

func (f *zT1Body) recordJumpTableData(start, end int) {
	f.noteReuseData(start, end, true)
	f.opaqueFragments = true
	f.recordFinalizerFragment(start, end, fragmentJumpData)
	f.recordFinalizerMarker(start, markerJumpDataStart)
	f.recordFinalizerMarker(end, markerJumpDataEnd)
}

func (f *zT1Fn) recordOpaqueData(start, end int) {
	f.noteReuseData(start, end, false)
	if end > start {
		f.opaqueFragments = true
		f.recordFinalizerFragment(start, end, fragmentOpaqueData)
		f.recordFinalizerMarker(start, markerOpaqueDataStart)
		f.recordFinalizerMarker(end, markerOpaqueDataEnd)
	}
}

func (f *zT1Fn) recordFinalizerFragment(start, end int, kind finalizerFragmentKind) {
	if !nativeFinalizerEnabled || !f.compactNative() || end <= start {
		return
	}
	sc := f.scratchState()
	if start < 0 || uint64(end) > uint64(^uint32(0)) {
		sc.fragmentOverflow = true
		return
	}
	sc.finalFragments = append(sc.finalFragments, finalizerFragment{start: uint32(start), end: uint32(end), kind: kind})
}

func (f *zT1Fn) recordPCRelative(off int) {
	if nativeFinalizerEnabled {
		f.scratchState().hasPCRelative = true
	}
	f.recordFinalizerMarker(off, markerPCRelative)
}

func (f *zT1Fn) ld32(rt, base Reg, disp int32) {
	if uint32(disp) <= 0xfff*4 && disp&3 == 0 {
		f.a.Load32(rt, base, uint32(disp))
		return
	}
	f.ldst(false, 4, rt, base, disp)
}

func (f *zT1Fn) noteReuseData(start, end int, jump bool) {
	if end <= start {
		return
	}
	sc := f.scratchState()
	sc.reuseData = append(sc.reuseData, reuseDataRange{start: start, end: end, jump: jump})
}

// validateIndexedReuse proves that every indexed-base reuse in the finished body
// is entered only by straight-line fallthrough. It must run before any pass
// that moves code. Entry offsets are additional targets.
func (f *zT1Body) validateIndexedReuse(entries ...int) error {
	if f.a.IndexedReuseCount() == 0 {
		return nil
	}
	sc := f.scratchState()
	b := f.a.B
	for _, r := range sc.reuseData {
		if !r.jump {
			continue
		}
		for pc := r.start; pc+4 <= r.end && pc+4 <= len(b); pc += 4 {
			target := r.start + int(int32(binary.LittleEndian.Uint32(b[pc:])))
			if !f.a.IndexedReuseAcceptsTarget(target) {
				return errIndexedReuseTarget
			}
		}
	}
	if len(sc.reuseData) == 0 {
		if !f.a.ValidateIndexedReuse(entries, nil) {
			return errIndexedReuseTarget
		}
		return nil
	}
	next := 0
	opaque := func(pc int) bool {
		for next < len(sc.reuseData) && pc >= sc.reuseData[next].end {
			next++
		}
		// Ranges are recorded in emission order; check the current one and any
		// overlapping successor conservatively.
		for i := next; i < len(sc.reuseData) && sc.reuseData[i].start <= pc; i++ {
			if pc < sc.reuseData[i].end {
				return true
			}
		}
		return false
	}
	if !f.a.ValidateIndexedReuse(entries, opaque) {
		return errIndexedReuseTarget
	}
	return nil
}

func (f *zT1Body) directIntegerPairCandidate(c *wasm.Func) bool {
	if profileEnabled || f.interruptible || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || f.makesCalls || len(f.ft.Results) != 2 || !sigIsIntOnly(f.ft) || f.nLocals > 8 || len(c.BodyBytes) > 64 {
		return false
	}
	for _, run := range c.Locals.Runs {
		if run.Type != wasm.I32 && run.Type != wasm.I64 {
			return false
		}
	}
	// Every normal exit is the final function end; explicit returns, branches,
	// calls, loops and conditional control retain canonical result slots.
	return shared.IsStraightLineBlock(wasm.NewReader(c.BodyBytes), &f.classifier)
}

func (f *zT1Body) patchAdr(site, target int) {
	if !f.a.PatchAdr(site, target) {
		f.setRepresentationLimit(functionRepresentationADRRange)
	}
}

// WAGO_FINALIZE=0 is the rollout oracle for the symbolic finalization seam. The
// default identity path retains explicit sites and remaps offsets without
// shrinking; later relaxation changes must remain byte-for-byte comparable
// through this switch until their corpus and metadata gates pass.
var nativeFinalizerEnabled = true
var nativeFinalizerValidate = false

// WAGO_COMPACT=1 forces bounded shrinking for measurement and rollout checks.
// CompileOptions.CompactNative selects the same path for an individual
// compilation; WAGO_COMPACT=0 disables it globally as a rollback oracle.
var nativeCompactionEnabled = false
var nativeCompactionDisabled = false
var loopCompactionEnabled = true

// WAGO_ARM64_LOOP_COMPACTION_LIMIT selects the measured rollback/experiment
// bounds around the 32 KiB default. The immutable per-compilation policy remains
// the upper bound.
var arm64LoopCompactionLimit = 32 << 10

var finalizerDeletionLimitOverride = 0

const maxFinalizerDeletions = shared.MaxOffsetMapDeletions

type finalizerMarker uint8

const (
	markerDeadHole finalizerMarker = iota
	markerJumpDataStart
	markerJumpDataEnd
	markerPluginStart
	markerPluginEnd
	markerPCRelative
	markerBranchNext
	markerOpaqueDataStart
	markerOpaqueDataEnd
)

type finalizerFragmentKind uint8

const (
	fragmentJumpData finalizerFragmentKind = iota + 1
	fragmentOpaqueData
	fragmentPlugin
)

type finalizerFragment struct {
	start uint32
	end   uint32
	kind  finalizerFragmentKind
}

type finalizerFragmentCursor struct {
	fragments []finalizerFragment
	index     int
}

func (c *finalizerFragmentCursor) at(pc int) (finalizerFragment, bool) {
	for c.index < len(c.fragments) && pc >= int(c.fragments[c.index].end) {
		c.index++
	}
	if c.index == len(c.fragments) || pc < int(c.fragments[c.index].start) {
		return finalizerFragment{}, false
	}
	return c.fragments[c.index], true
}

func finalizerMarkerKey(off int, marker finalizerMarker) int {
	return -((off << 4) | int(marker)) - 1
}

func decodeFinalizerMarker(key int) (off int, marker finalizerMarker, ok bool) {
	if key >= 0 {
		return 0, 0, false
	}
	value := -key - 1
	return value >> 4, finalizerMarker(value & 15), true
}

func (f *zT1Body) recordOpaquePlugin(start, end int) {
	f.noteReuseData(start, end, false)
	if end > start {
		f.opaqueFragments = true
		f.recordFinalizerFragment(start, end, fragmentPlugin)
		f.recordFinalizerMarker(start, markerPluginStart)
		f.recordFinalizerMarker(end, markerPluginEnd)
	}
}

func (f *zT1Body) recordBranchNext(off int) {
	if !nativeFinalizerEnabled || !f.compactNative() {
		return
	}
	sc := f.scratchState()
	storage := sc.compactionStorage()
	for i := range int(sc.branchNextN) {
		if storage.branches[i] == off {
			return
		}
	}
	if int(sc.branchNextN) < len(storage.branches) {
		storage.branches[sc.branchNextN] = off
		sc.branchNextN++
	} else {
		largest := 0
		for i := 1; i < len(storage.branches); i++ {
			if storage.branches[i] > storage.branches[largest] {
				largest = i
			}
		}
		if off < storage.branches[largest] {
			storage.branches[largest] = off
		}
	}
	if nativeFinalizerValidate {
		f.recordFinalizerMarker(off, markerBranchNext)
	}
}

func (f *zT1Body) finalizerDeletionLimit() int {
	limit := int(f.policy.MaxFinalizerDeletions)
	if limit == 0 {
		limit = 8
	}
	if finalizerDeletionLimitOverride != 0 && limit > finalizerDeletionLimitOverride {
		limit = finalizerDeletionLimitOverride
	}
	return min(limit, maxFinalizerDeletions)
}

func loopCompactionLimitArm64(policy CodegenPolicy) int {
	limit := int(policy.MaxLoopCompactionBytes)
	if limit == 0 {
		limit = 16 << 10
	}
	return min(arm64LoopCompactionLimit, limit)
}

// finalNativeOffsets maps the emitted function's coordinates after
// finalization. A nil compaction map is a checked identity mapping.
type finalNativeOffsets struct {
	length  int
	compact *shared.OffsetMap
}

func (o finalNativeOffsets) MapRange(start, end int) (int, int, bool) {
	if o.compact != nil {
		return o.compact.MapRange(start, end)
	}
	if start < 0 || end < start || end > o.length {
		return 0, 0, false
	}
	return start, end, true
}

// compactFinalNativeCode keeps the bounded planning data out of the
// size-preserving path and reuses it for the next compacted function.
func (f *zT1Body) compactFinalNativeCode() (*shared.OffsetMap, int, error) {
	work := f.scratchState().compactionStorage()
	deletions, frameDeleted, ok := f.buildCompactionPlan(work.deletions[:0:f.finalizerDeletionLimit()])
	if !ok {
		return nil, 0, nil
	}
	if err := work.offsets.Reset(len(f.a.B), deletions); err != nil {
		return nil, 0, fmt.Errorf("arm64 finalizer: %w", err)
	}
	code, err := f.compactNativeCode(&work.offsets, deletions)
	if err != nil {
		return nil, 0, err
	}
	f.a.B = code
	return &work.offsets, frameDeleted, nil
}

func (f *zT1Body) buildCompactionPlan(deletions []shared.DeletedRange) ([]shared.DeletedRange, int, bool) {
	// Any deletion before an optionally aligned loop would move its body away
	// from the emission-time alignment. Native compaction clamps loop alignment
	// to ARM64's mandatory four-byte instruction alignment, which every deletion
	// preserves, so their loop-bearing functions are safe to compact.
	if f.hasLoop && !loopCompactionEnabled {
		return f.rejectCompaction("loop-disabled")
	}
	if f.hasLoop && f.policy.LoopAlignLog2 > 2 {
		return f.rejectCompaction("loop-alignment")
	}
	loopLimit := loopCompactionLimitArm64(f.policy)
	if f.hasLoop && len(f.a.B) > loopLimit {
		return f.rejectCompaction("loop-function-size")
	}
	add := func(off, length int) bool {
		if len(deletions) == cap(deletions) {
			return false
		}
		deletions = append(deletions, shared.DeletedRange{Off: uint32(off), Len: uint32(length)})
		return true
	}
	sc := f.scratchState()
	for _, fragment := range sc.finalFragments {
		if fragment.kind == fragmentPlugin {
			return f.rejectCompaction("plugin-fragment")
		}
	}
	if sc.deadHoleOverflow {
		return f.rejectCompaction("dead-hole-overflow")
	}
	var holes, branches []int
	if storage := sc.compaction; storage != nil {
		holes = storage.deadHoles[:sc.deadHoleN]
		branches = storage.branches[:sc.branchNextN]
	}
	for _, off := range holes {
		if !add(off, 4) {
			return f.rejectCompaction("dead-hole-budget")
		}
	}

	frameSize := f.frameSize()
	frameDeleteLen := 0
	frameDeleteDelta := 0
	if f.opt(optSmallFrame) && frameSize <= 4095 {
		frameDeleteLen = 8
		frameDeleteDelta = 4
		if frameSize == 0 {
			frameDeleteLen = 12
			frameDeleteDelta = 0
		}
	}
	frameDeleted := 0
	if frameDeleteLen != 0 {
		if !add(f.subRspAt+frameDeleteDelta, frameDeleteLen) {
			return f.rejectCompaction("frame-site-budget")
		}
		frameDeleted += frameDeleteLen
		for _, off := range f.tailFrameSites {
			if !add(off+frameDeleteDelta, frameDeleteLen) {
				return f.rejectCompaction("frame-site-budget")
			}
			frameDeleted += frameDeleteLen
		}
		if !add(f.addRspAt+frameDeleteDelta, frameDeleteLen) {
			return f.rejectCompaction("frame-site-budget")
		}
		frameDeleted += frameDeleteLen
	}

	// Branches whose target was already the following instruction were recorded
	// during the existing peephole target scan. Spend only budget left after the
	// larger frame/hole wins. If the bound fills, deterministically retain the
	// earliest sites instead of depending on map iteration order.
	branchStart := len(deletions)
	for _, off := range branches {
		candidate := shared.DeletedRange{Off: uint32(off), Len: 4}
		duplicate := false
		for _, deletion := range deletions[:branchStart] {
			if deletion == candidate {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(deletions) < cap(deletions) {
			deletions = append(deletions, candidate)
			continue
		}
		largest := branchStart
		for i := branchStart + 1; i < len(deletions); i++ {
			if deletions[i].Off > deletions[largest].Off {
				largest = i
			}
		}
		if largest < len(deletions) && candidate.Off < deletions[largest].Off {
			deletions[largest] = candidate
		}
	}

	for i := 1; i < len(deletions); i++ {
		value := deletions[i]
		j := i
		for j > 0 && deletions[j-1].Off > value.Off {
			deletions[j] = deletions[j-1]
			j--
		}
		deletions[j] = value
	}
	// A size-preserving peephole can turn a branch-to-next into the same NOP
	// already recorded as a dead hole. Keep one copy of an identical deletion;
	// reject any other overlap rather than guessing which fragment owns it.
	unique := deletions[:0]
	for _, deletion := range deletions {
		if len(unique) != 0 {
			previous := unique[len(unique)-1]
			if deletion.Off == previous.Off && deletion.Len == previous.Len {
				continue
			}
			if deletion.Off < previous.Off+previous.Len {
				return f.rejectCompaction("deletion-overlap")
			}
		}
		unique = append(unique, deletion)
	}
	deletions = unique
	return deletions, frameDeleted, true
}

func (f *zT1Body) rejectCompaction(reason string) ([]shared.DeletedRange, int, bool) {
	f.stats.setFinalizerFallback(reason)
	return nil, 0, false
}

func (f *zT1Body) compactNativeCode(offsets *shared.OffsetMap, deletions []shared.DeletedRange) ([]byte, error) {
	code := f.a.B
	if !f.compactionNeedsReencode() {
		src, dst := 0, 0
		for _, deletion := range deletions {
			off := int(deletion.Off)
			copy(code[dst:], code[src:off])
			dst += off - src
			src = off + int(deletion.Len)
		}
		copy(code[dst:], code[src:])
		return code[:offsets.FinalLen()], nil
	}
	fragments := finalizerFragmentCursor{fragments: f.scratchState().finalFragments}
	deletionIndex := 0
	dst := 0
	for src := 0; src < len(code); src += 4 {
		if deletionIndex < len(deletions) && src == int(deletions[deletionIndex].Off) {
			src += int(deletions[deletionIndex].Len) - 4
			deletionIndex++
			continue
		}
		word := rdWord(code, src)
		var err error
		fragment, inFragment := fragments.at(src)
		if inFragment && fragment.kind == fragmentOpaqueData {
			// Compact target-ID bytes are data, not instructions or relocations.
		} else if inFragment && fragment.kind == fragmentJumpData {
			word, err = remapJumpTableWord(word, int(fragment.start), offsets)
		} else if isPCRelativeWord(word) {
			word, err = remapPCRelativeWord(word, src, dst, offsets)
		}
		if err != nil {
			return nil, err
		}
		wrWord(code, dst, word)
		dst += 4
	}
	if dst != offsets.FinalLen() {
		return nil, fmt.Errorf("arm64 finalizer: compacted length %d, want %d", dst, offsets.FinalLen())
	}
	return code[:offsets.FinalLen()], nil
}

func (f *zT1Body) compactionNeedsReencode() bool {
	if len(f.relocs) != 0 {
		return true
	}
	sc := f.scratchState()
	return sc.hasBranchTargets || sc.hasPCRelative || len(sc.finalFragments) != 0
}

func isPCRelativeWord(word uint32) bool {
	return word&0xFC000000 == 0x14000000 || word&0xFC000000 == 0x94000000 ||
		word&0xFF000010 == 0x54000000 || word&0x7E000000 == 0x34000000 ||
		word&0x7E000000 == 0x36000000 || word&0x9F000000 == 0x10000000 ||
		word&0x3B000000 == 0x18000000
}

func remapJumpTableWord(word uint32, oldBase int, offsets *shared.OffsetMap) (uint32, error) {
	oldTarget := oldBase + int(int32(word))
	newBase, baseOK := offsets.Map(oldBase)
	newTarget, targetOK := offsets.Map(oldTarget)
	if !baseOK || !targetOK {
		return 0, fmt.Errorf("arm64 finalizer: jump-table target %d from base %d intersects deleted code", oldTarget, oldBase)
	}
	delta := int64(newTarget - newBase)
	if delta < -(1<<31) || delta >= 1<<31 {
		return 0, fmt.Errorf("arm64 finalizer: jump-table delta %d exceeds i32", delta)
	}
	return uint32(int32(delta)), nil
}

func remapPCRelativeWord(word uint32, oldPC, newPC int, offsets *shared.OffsetMap) (uint32, error) {
	if oldTarget, literal := literalTarget(oldPC, word); literal {
		newTarget, ok := offsets.Map(oldTarget)
		if !ok {
			return 0, fmt.Errorf("arm64 finalizer: literal load at %d targets deleted offset %d", oldPC, oldTarget)
		}
		delta := newTarget - newPC
		if delta&3 != 0 {
			return 0, fmt.Errorf("arm64 finalizer: unaligned literal delta %d at %d", delta, oldPC)
		}
		d := delta / 4
		if d < -(1<<18) || d >= 1<<18 {
			return 0, fmt.Errorf("arm64 finalizer: literal load at %d exceeds range", oldPC)
		}
		return word&^(0x7FFFF<<5) | (uint32(d)&0x7FFFF)<<5, nil
	}
	oldTarget, branch := branchTarget(oldPC, word)
	if branch {
		newTarget, ok := offsets.Map(oldTarget)
		if !ok {
			return 0, fmt.Errorf("arm64 finalizer: branch at %d targets deleted offset %d", oldPC, oldTarget)
		}
		delta := newTarget - newPC
		if delta&3 != 0 {
			return 0, fmt.Errorf("arm64 finalizer: unaligned branch delta %d at %d", delta, oldPC)
		}
		d := delta / 4
		switch {
		case word&0xFC000000 == 0x14000000, word&0xFC000000 == 0x94000000:
			if d < -(1<<25) || d >= 1<<25 {
				return 0, fmt.Errorf("arm64 finalizer: branch26 at %d exceeds range", oldPC)
			}
			return word&^0x03FFFFFF | uint32(d)&0x03FFFFFF, nil
		case word&0xFF000010 == 0x54000000, word&0x7E000000 == 0x34000000:
			if d < -(1<<18) || d >= 1<<18 {
				return 0, fmt.Errorf("arm64 finalizer: branch19 at %d exceeds range", oldPC)
			}
			return word&^(0x7FFFF<<5) | (uint32(d)&0x7FFFF)<<5, nil
		case word&0x7E000000 == 0x36000000:
			if d < -(1<<13) || d >= 1<<13 {
				return 0, fmt.Errorf("arm64 finalizer: branch14 at %d exceeds range", oldPC)
			}
			return word&^(0x3FFF<<5) | (uint32(d)&0x3FFF)<<5, nil
		}
	}
	if oldTarget, adr := adrTarget(oldPC, word); adr {
		newTarget, ok := offsets.Map(oldTarget)
		if !ok {
			return 0, fmt.Errorf("arm64 finalizer: ADR at %d targets deleted offset %d", oldPC, oldTarget)
		}
		delta := newTarget - newPC
		if delta < -(1<<20) || delta >= 1<<20 {
			return 0, fmt.Errorf("arm64 finalizer: ADR at %d exceeds range", oldPC)
		}
		imm := uint32(delta) & 0x1FFFFF
		word &^= 3<<29 | 0x7FFFF<<5
		return word | (imm&3)<<29 | ((imm>>2)&0x7FFFF)<<5, nil
	}
	return word, nil
}

func literalTarget(pc int, word uint32) (int, bool) {
	if word&0x3B000000 != 0x18000000 {
		return 0, false
	}
	return pc + imm19(word)*4, true
}

func (f *zT1Body) remapNativeSizeStats(offsets *shared.OffsetMap, newInternalOff, frameDeleted int) {
	if !diagnosticsEnabled || f.stats == nil {
		return
	}
	s := &f.stats.NativeSize
	oldAdapterEnd := s.HostAdapterBytes
	if mapped, ok := offsets.Map(oldAdapterEnd); ok {
		s.HostAdapterBytes = mapped
		s.AdapterToInternalPaddingBytes = newInternalOff - mapped
	}
	s.FrameAdjustmentBytes -= frameDeleted
	s.DeadFrameReservationBytes = 0
	s.BranchFoldHoleBytes = 0
	s.StoreLoadNopBytes = 0
}

func (f *zT1Body) validateFinalizerInventory(internalOff int) error {
	sc := f.scratchState()
	var labelStorage [3]shared.CodeLabel
	labels := labelStorage[:1]
	if internalOff != 0 {
		labels = append(labels, shared.CodeLabel{Off: uint32(internalOff)})
	}
	labels = append(labels, shared.CodeLabel{Off: uint32(len(f.a.B))})

	shortFrameLen := uint8(12)
	if f.opt(optSmallFrame) && f.frameSize() <= 4095 {
		shortFrameLen = 4
		if f.frameSize() == 0 {
			shortFrameLen = 0
		}
	}
	validateSite := func(off int, kind shared.RelaxKind, shortLen uint8) error {
		return shared.ValidateRelaxSite(len(f.a.B), shared.RelaxSite{Off: uint32(off), Kind: kind, LongLen: 12, ShortLen: shortLen})
	}
	if err := validateSite(f.subRspAt, shared.RelaxFrameSub, shortFrameLen); err != nil {
		return fmt.Errorf("arm64 identity finalizer: %w", err)
	}
	for _, off := range f.tailFrameSites {
		if err := validateSite(off, shared.RelaxFrameAdd, shortFrameLen); err != nil {
			return fmt.Errorf("arm64 identity finalizer: %w", err)
		}
	}
	if err := validateSite(f.addRspAt, shared.RelaxFrameAdd, shortFrameLen); err != nil {
		return fmt.Errorf("arm64 identity finalizer: %w", err)
	}
	var jumpStarts, jumpEnds, pluginStarts, pluginEnds, dataStarts, dataEnds int
	for encoded := range sc.finalizerMarkers {
		off, marker, ok := decodeFinalizerMarker(encoded)
		if !ok {
			continue
		}
		if marker == markerDeadHole || marker == markerBranchNext {
			kind := shared.RelaxDeadHole
			if marker == markerBranchNext {
				kind = shared.RelaxBranch
			}
			if err := shared.ValidateRelaxSite(len(f.a.B), shared.RelaxSite{Off: uint32(off), Kind: kind, LongLen: 4}); err != nil {
				return fmt.Errorf("arm64 identity finalizer: %w", err)
			}
		} else if off < 0 || off > len(f.a.B) {
			return fmt.Errorf("arm64 identity finalizer: fragment marker %d at %d exceeds %d-byte function", marker, off, len(f.a.B))
		} else {
			switch marker {
			case markerJumpDataStart:
				jumpStarts++
			case markerJumpDataEnd:
				jumpEnds++
			case markerPluginStart:
				pluginStarts++
			case markerPluginEnd:
				pluginEnds++
			case markerOpaqueDataStart:
				dataStarts++
			case markerOpaqueDataEnd:
				dataEnds++
			}
		}
	}
	if jumpStarts != jumpEnds || pluginStarts != pluginEnds || dataStarts != dataEnds {
		return fmt.Errorf("arm64 identity finalizer: unbalanced fragments: jump data %d/%d, opaque data %d/%d, plugin %d/%d", jumpStarts, jumpEnds, dataStarts, dataEnds, pluginStarts, pluginEnds)
	}
	if err := f.validatePCRelativeInventory(); err != nil {
		return err
	}

	_, err := shared.FinalizeIdentity(f.a.B, nil, labels, nil)
	if err != nil {
		return fmt.Errorf("arm64 identity finalizer: %w", err)
	}
	return nil
}

func (f *zT1Body) validatePCRelativeInventory() error {
	markers := f.scratchState().finalizerMarkers
	opaque := false
	for pc := 0; pc+4 <= len(f.a.B); pc += 4 {
		if finalizerOpaqueAt(markers, pc, &opaque) {
			continue
		}
		word := rdWord(f.a.B, pc)
		target, ok := branchTarget(pc, word)
		if !ok {
			target, ok = adrTarget(pc, word)
		}
		if !ok {
			target, ok = literalTarget(pc, word)
		}
		if ok && (target < 0 || target > len(f.a.B) || target&3 != 0) {
			return fmt.Errorf("arm64 identity finalizer: PC-relative reference at %d targets %d outside %d-byte function", pc, target, len(f.a.B))
		}
	}
	// A trailing opaque data fragment ends at len(code), which is a valid marker
	// position but not an instruction offset visited by the loop above.
	finalizerOpaqueAt(markers, len(f.a.B), &opaque)
	if opaque {
		return fmt.Errorf("arm64 identity finalizer: unterminated opaque fragment")
	}
	return nil
}

func adrTarget(pc int, word uint32) (int, bool) {
	if word&0x9F000000 != 0x10000000 {
		return 0, false
	}
	imm := int((word>>29)&3) | int((word>>5)&0x7FFFF)<<2
	if imm&(1<<20) != 0 {
		imm -= 1 << 21
	}
	return pc + imm, true
}

// SP-relative (and general base+disp) load/store helpers the port references as
// f.ld64/ld32/st64/st32. disp is a signed byte offset: a non-negative,
// size-aligned, imm12-scalable offset uses the scaled LDR/STR form; a small
// signed offset uses LDUR/STUR. Larger negative loads within the add/sub
// immediate range materialize the address in the destination register; stores
// must materialize an address explicitly so they cannot clobber a live source.
// Large SP-relative offsets also need an address register when EH frames grow
// beyond the scaled load/store immediate range.

// Float spill load/store helpers (fld/fst/stF) — scalar S/D via the encoder's
// FLoadDisp/FStoreDisp (scaled-imm or address-materialized fallback).
func (f *zT1Fn) fld(rt, base Reg, disp int32, f64 bool) {
	if base == SP && f.fpFrameForwardEnd != 0 && f.fpFrameForwardOff == disp && f.fpFrameForwardF64 == f64 && f.forwardFPFrameLoad(rt, disp, f64) {
		return
	}
	f.a.FLoadDisp(rt, base, disp, f64)
	if base == SP {
		f.rememberFPFrameLoad(rt, disp, f64)
	}
}
func (f *zT1Fn) fst(base Reg, disp int32, rt Reg, f64 bool) {
	if base == SP {
		f.fpFrameForwardEnd = 0
	}
	f.a.FStoreDisp(base, disp, rt, f64)
}
func (f *zT1Body) stF(base Reg, disp int32, rt Reg, f64 bool) {
	if base == SP {
		f.fpFrameForwardEnd = 0
	}
	f.a.FStoreDisp(base, disp, rt, f64)
}

// errIndexedReuseTarget reports that an omitted X16 address computation was
// later found to be entered by a branch, jump-table case, or landing pad whose
// predecessor never established X16. zT1CompileFunc retries without the reuse.
var errIndexedReuseTarget = errors.New("arm64: indexed-base reuse window contains a branch target")

// reuseDataRange marks non-instruction bytes (jump tables, literal data, plugin
// payloads). Jump-table words are signed offsets from the table start.
type reuseDataRange struct {
	start, end int
	jump       bool
}

// X17 normally belongs to encoder address/constant-store helpers. A persistent
// memory-size cache needs a successful-path proof, not merely absence of calls.
// This bounded scalar subset has no such helper: stores, displaced loads,
// globals, SIMD and custom instructions retain the ordinary reserved register.
func (f *zT1Body) leafScratchMemorySafe(body []byte) bool {
	if len(body) == 0 || len(body) > 4096 || len(f.customInstructions) != 0 || f.memoryAddr64(0) || f.threadedMemory0 || f.tracksGCFrameRoots() {
		return false
	}
	for _, typ := range f.localType {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		load := op == 0x28 || op == 0x29 || op >= 0x2c && op <= 0x35
		switch {
		case load:
		case op == 0x01 || op == 0x0b || op == 0x0f || op == 0x1a || op == 0x1b || op == 0x1c ||
			op >= 0x20 && op <= 0x22 || op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x5a ||
			op >= 0x67 && op <= 0x8a || op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4:
		default:
			return false
		}
		if err := f.classifier.ClassifyInto(r, op, &imm); err != nil {
			return false
		}
		if load && (imm.MemOffset != 0 || imm.HasMemIndex && imm.MemIndex != 0) {
			return false
		}
	}
	return true
}

func (f *zT1Body) placeDirectIntegerPair() {
	roots := f.rootsBottomToTop()
	previousPins := f.pinned
	f.pinned = f.pinned.add(X0).add(X1)
	var regs [2]Reg
	// Realize both results before overwriting either incoming argument register.
	for i := range regs {
		root := f.s.node(roots[i])
		reg := f.materialize(root)
		if reg == X0 || reg == X1 {
			safe := f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(safe, reg)
			f.release(reg)
			f.occupy(root, safe)
			reg = safe
		}
		regs[i] = reg
		f.pinned = f.pinned.add(reg)
	}
	var writes regallocWriteMask
	if regallocCheckEnabled {
		writes = f.checkTerminalWrites()
	}
	for i, reg := range regs {
		if f.ft.Results[i] == wasm.I32 {
			f.a.MovReg32(Reg(i), reg)
		} else {
			f.a.MovReg64(Reg(i), reg)
		}
	}
	for i, reg := range regs {
		f.release(reg)
		f.erase(f.s.node(roots[i]))
	}
	if regallocCheckEnabled {
		f.checkRestoreWrites(writes)
	}
	f.pinned = previousPins
	f.stats.peep("direct-integer-pair-results")
}
