// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	encoderamd64 "github.com/wago-org/wago/src/core/encoder/amd64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"os"
	"runtime"
	"time"
	"unsafe"
)

type regExhausted struct{ class string }

func (e regExhausted) Error() string {
	return fmt.Sprintf("no %s register available after spilling optional pins", e.class)
}

// Below this count, optional inlining can erase the only relocation and an
// eager arena reserve crosses too few target size classes to repay itself.
const minPreallocatedCallRelocs = 8

type zT1Body struct{ *zT1Fn }

// zT1CompileFunc compiles one function exactly once. Optional local pins are
// pressure-spillable inside the attempt, so emitted work is never discarded.
//
//go:noinline
func (*zT1Fn) compileFunc(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTables []immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers bool, custom map[uint32]CustomInstruction, gcFrameRoots *shared.GCFrameRootPlan, stats *CodegenStats, sc *scratch, wrapperTargets []bool, bodyViews ...map[uint32]codegen.GCBodyView) (code []byte, relocs []callReloc, internalOff int, err error) {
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
	if sc != nil {
		sc.lastRailIRClobber = irCalleeClobber{}
	}
	moduleEH := hints.flags.has(hintModuleEH)
	pinLocals := !moduleEH
	if !pinLocals {
		// The bounded EH handler restores an older native frame directly. Keep
		// locals/globals canonical in memory until handler-state convergence is
		// generalized to pinned registers.
		modGlobals = nil
	}
	code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD, modGlobals, hints, immutableTables, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH, custom, gcFrameRoots, stats, pinLocals, sc, wrapperTargets, bodyViews...)
	var exhausted regExhausted
	if pinLocals && errors.As(err, &exhausted) {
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
		if sc != nil {
			sc.lastRailIRClobber = irCalleeClobber{}
		}
		code, relocs, internalOff, err = (*zT1Fn)(nil).compileFuncAttempt(m, gcTypeLayouts, funcIdx, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD, modGlobals, hints, immutableTables, importBindings, syncHostCalls, syncHostSlots, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH, custom, gcFrameRoots, stats, false, sc, wrapperTargets, bodyViews...)
	}
	if len(sc.stack.chunks) > 1 {
		sc.finishStackFunction()
	}
	if diagnosticsEnabled && stats != nil {
		sc.noteControlScratch()
	}
	return
}

// compilerPanicError reads diagnostic context only after an invariant failed.
// A nil state means setup failed before the current function replaced scratch.
func (f *zT1Fn) compilerPanicError(m *wasm.Module, funcIdx int, recovered any) *railcore.InternalCompilerError {
	index, offset := funcIdx, -1
	if m != nil {
		index += m.ImportedFuncCount()
	}
	if f != nil {
		index = int(f.traceFuncIdx)
		// Valid bodies begin with the local-declaration vector; zero means no
		// instruction location has yet been recorded by the driver.
		if f.wasmPC != 0 {
			offset = int(f.wasmPC)
		}
	}
	return railcore.NewInternalCompilerError("amd64", index, offset, recovered)
}

// Finish the active attempt even if lowering panics. Until the active
// function takes ownership of the scratch, its state may still be stale.
func (sc *scratch) finishCompileAttempt(m *wasm.Module, index int, err *error) {
	var state *zT1Fn
	if sc.attemptActive {
		state = &sc.fnState
		sc.attemptActive = false
		sc.ctrl = state.ctrl
		sc.transient = state.transient
		sc.relocs = state.relocs
		sc.bodyReader = wasm.Reader{}
		if regallocCheckEnabled {
			state.checkEndLifetimes()
		}
	}
	if recovered := recover(); recovered != nil {
		if os.Getenv("WAGO_DEBUG_PANIC") == "1" {
			panic(recovered)
		}
		*err = (&zT1Body{state}).compilerPanicError(m, index, recovered)
	}
}

//go:noinline
func (*zT1Fn) compileFuncAttempt(m *wasm.Module, gcTypeLayouts []codegen.GCTypeLayout, funcIdx int, hostAdapter, guardMode, boundsFacts, interruptible, moduleHasSIMD bool, modGlobals []moduleGlobalPin, hints *funcHintView, immutableTables []immutableTableHint, importBindings []ImportBinding, syncHostCalls bool, syncHostSlots int, gcTypeSubtypingRefTest, gcStructHelpers, gcArrayHelpers, moduleEH bool, custom map[uint32]CustomInstruction, gcFrameRoots *shared.GCFrameRootPlan, stats *CodegenStats, pinLocals bool, sc *scratch, wrapperTargets []bool, bodyViews ...map[uint32]codegen.GCBodyView) (code []byte, relocs []callReloc, internalOff int, err error) {
	sc.attemptActive = false
	defer sc.finishCompileAttempt(m, funcIdx, &err)

	ft, ok := m.LocalFuncType(funcIdx)
	if !ok {
		return nil, nil, 0, fmt.Errorf("unknown function type")
	}
	c := &m.Code[funcIdx]
	// Module hint construction already validated and counted the parameters and
	// local runs. Reuse that result.
	nLocals := hints.nLocals

	if pinLocals && railIREnabled && !sc.skipRailIR {
		if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
			m, gcTypeLayouts, funcIdx, c.BodyBytes, ft, nLocals,
			hostAdapter, guardMode, interruptible, modGlobals, hints,
			gcFrameRoots, gcStructHelpers, gcArrayHelpers, custom,
			immutableTables, wrapperTargets, sc,
		); rErr == nil {
			return rCode, rRelocs, rInternal, nil
		}
	}

	sc.reset()
	if diagnosticsEnabled && stats != nil {
		sc.asm.EncodingStats = &stats.Encoding
	} else {
		sc.asm.EncodingStats = nil
	}
	sc.asm.Grow(asmCapForBody(len(c.BodyBytes)))
	globalIdx := m.ImportedFuncCount() + funcIdx
	f := &zT1Body{&sc.fnState}
	policy := sc.policy
	if !policy.Valid() {
		policy = currentCodegenPolicy()
	}
	coldLarge := false
	if !policy.CompactNative && !hints.hasFuncTailCall() {
		if sc != nil && sc.tierPlan != nil {
			isHotT1 := sc.tierPlan.IsExportHot(funcIdx) ||
				(hints.hasFuncEHOps() && hints.flags.has(hintHasLoop))
			coldLarge = !sc.tierPlan.SmallModule && funcIdx >= 0 && funcIdx < len(sc.tierPlan.Tiers) && sc.tierPlan.Tiers[funcIdx] == tierT1 && !isHotT1
		} else if !hints.flags.has(hintHasLoop) && !hints.calledInLoop() {
			coldLarge = len(m.Code) >= 2048
		}
	}
	if compactNativePolicy(sc.policy) {
		if coldLarge || hints.flags.has(hintHasLoop) && !loopCompactionEnabled || hints.flags.has(hintHasJumpTableData) && !jumpTableCompactionEnabled || len(custom) != 0 {
			// These are finalizer exclusions known before emission. Avoid
			// recording sites only to take identity.
			sc.asm.ResetRel32Recorder(0)
		} else if !sc.rel32TailBound && sc.asm.BindRel32Tail(finalizerRel32Limit(sc.policy)) {
			sc.rel32TailBound = true
		}
	}
	if symbolicLocalSlotPackingPolicy(sc.policy) && !sc.localRefTailBound && sc.asm.BindLocalRefTail(&sc.localRefs, maxAMD64LocalRefSites) {
		sc.localRefTailBound = true
	}
	if coldLarge {
		pinLocals = false
	}
	sc.asm.CompactAccumulatorImmediates = compactAccumulatorImmediatePolicy(policy)
	localType, localSlot, locals, globalReg := f.localType, f.localSlot, f.locals, f.globalReg
	for _, g := range f.globalPinIndices[:f.nGlobalPins] {
		if int(g) < len(globalReg) {
			globalReg[g] = regNone
		}
	}
	mt0, _ := m.MemoryType(0)
	bmi2Rorx := policy.EnabledOption(optBMI2Rorx)
	if optsFeatures := sc.amd64Features; !optsFeatures.Has(shared.AMD64BMI2) {
		bmi2Rorx = false
	}
	// Preserve reusable buffers before zeroing in place. A whole populated zT1Fn
	// literal forces a large Go stack temporary for the self-referential slice
	// fields, even though the compiler state itself is already worker-owned.
	gcLocalTypes := f.gcLocalTypes
	*f.zT1Fn = zT1Fn{}
	f.a, f.s, f.sc, f.m, f.ft, f.localRuns = sc.asm, sc.stack, sc, m, ft, c.Locals.Runs
	f.gcTypeLayouts, f.transient = gcTypeLayouts, sc.transient
	if len(bodyViews) > 0 {
		f.gcBodyViews = bodyViews[0]
	}
	f.globalIdx, f.traceFuncIdx, f.tracePCBase = globalIdx, uint32(globalIdx), c.LocalDeclBytes
	f.customInstructions = custom
	f.nParams, f.nLocals = len(ft.Params), nLocals
	f.localType, f.gcLocalTypes, f.localSlot, f.locals = localType, gcLocalTypes, localSlot, locals
	f.globalReg = globalReg[:0]
	f.guardMode, f.boundsFacts, f.interruptible = guardMode, boundsFacts, interruptible
	// With a single scheduler thread, cancellation cannot begin while a body
	// that never yields is running. Its prologue still checks pending traps.
	f.pollBeforeBodyOnly = interruptible && !coreruntime.NativeCancellationSchedulerAvailable() &&
		hints.flags.has(hintHasLoop) && !hints.flags.has(hintMutatesTable|hintModuleEH) &&
		(sc.taskDirectCalls || !hints.flags.has(hintHasCall|hintUsesBulkMem)) &&
		m.ImportedFuncCount() == 0 && m.MemCount() <= 1 && !mt0.Shared &&
		len(custom) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil && !syncHostCalls
	f.regMerge = policy.EnabledOption(optRegMerge) && !moduleEH && !coldLarge
	f.coldLarge = coldLarge
	f.globalCellReg, f.memSizeReg, f.moduleGlobalRegionalLease = regNone, regNone, regNone
	f.immutableTables, f.importBindings = immutableTables, importBindings
	f.stagedTailDescriptors = hints.flags.has(hintHasTailCall)
	f.stats, f.policy, f.gcFrameRoots = stats, policy, gcFrameRoots
	f.gcV6ABI = sc.v6GCABI
	f.sharedTailAdapterReturn = sc.sharedTailAdapterReturn
	f.calleeSavedGPMask = sc.calleeSavedGP
	f.calleeSavedFPMask = sc.calleeSavedFP
	f.calleeSaveFP16 = sc.calleeSaveFP16
	f.calleeSavedABI = sc.calleeSavedGP != 0
	f.moduleEH, f.threadedMemory0 = moduleEH, mt0.Shared
	f.hasLoop, f.moduleHasSIMD = hints.flags.has(hintHasLoop), moduleHasSIMD
	f.compactLoopAlign32 = policy.EnabledOption(optCompactLoopAlign32) && len(c.BodyBytes) <= 64 && !coldLarge
	f.bmi2Rorx = bmi2Rorx && !coldLarge
	f.gcSharedResolver, f.gcDeferResolver = hints.flags.has(hintGCSharedResolver), hints.flags.has(hintGCDeferredResolver)
	f.classifier = sc.classifier
	f.referenceWrapperTargets = wrapperTargets
	// Transfer pointer scratch ownership to the active function. Cached slice
	// headers must not keep detached backings alive when these buffers grow.
	sc.transient.tmpRoots = nil
	sc.transient.tmpBelow = nil
	sc.transient.tmpDeferred = nil
	sc.transient.tmpRootsWritten = 0
	sc.transient.tmpBelowWritten = 0
	sc.transient.tmpDeferredWritten = 0
	sc.attemptActive = true
	if f.nParams >= 64 {
		f.localWritten = ^uint64(0)
	} else if f.nParams != 0 {
		f.localWritten = 1<<f.nParams - 1
	}
	f.relocs = sc.relocs[:0]
	if count := int(hints.callRelocSiteCount()); count >= minPreallocatedCallRelocs && cap(f.relocs) < count {
		f.relocs = make([]callReloc, 0, count)
	}
	f.v128Pool = f.v128Pool[:0]
	f.poolSites = f.poolSites[:0]
	f.literalWords = f.literalWords[:0]
	if buildfeatures.ExceptionHandling != 0 && moduleEH {
		shape, err := ehFrameShape(sc, c.BodyBytes)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("function %d: %w", funcIdx, err)
		}
		f.ehTryCap, f.ehRootCap = shape.TryRecords, shape.RootRecords
	}
	f.syncHostCalls = syncHostCalls
	// These instruction classes always fail the scalar CFG proof. The existing
	// hint pass has already found them, so do not build and clear a proof graph
	// merely to reject an ordinary memory/SIMD/table-mutating body.
	hostCFGEligible := !hints.flags.has(hintTouchesMemory | hintHasSIMD | hintMutatesTable)
	f.dynamicHostFast = hostCFGEligible && f.opt(optDirectGoHostImport) && syncHostCalls && !f.moduleEH && shared.BoundedHostSegments(c.BodyBytes, uint32(m.ImportedFuncCount()))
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
	f.gcStructHelpers = gcStructHelpers
	f.gcArrayHelpers = gcArrayHelpers
	if f.threadedMemory0 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) || !guardMode && len(m.Memories) > 0 {
		f.memSizeReg = R15 // explicit bounds: R15 = memBytes for the whole module
	}
	if cap(f.localType) < nLocals {
		f.localType = make([]machineType, nLocals)
	} else {
		f.localType = f.localType[:nLocals]
	}
	// A dead local can still supply a live operand-stack reference. Preserve
	// its declared reference type independently of the compacted frame roots.
	f.gcLocalTypes = f.gcLocalTypes[:0]
	if gcFrameRoots != nil {
		words := (nLocals + 63) / 64
		if cap(f.gcLocalTypes) < words {
			f.gcLocalTypes = make([]uint64, words)
		} else {
			f.gcLocalTypes = f.gcLocalTypes[:words]
			clear(f.gcLocalTypes)
		}
	}
	isGCType := func(typ wasm.ValType) bool {
		if gcFrameRoots == nil || typ.Kind() != wasm.ValRef {
			return false
		}
		heap := typ.Ref().Heap()
		if heap.Kind() == wasm.HeapTypeIndex && !heap.Type().Rec {
			index := heap.Type().Index
			if int(index) < len(gcTypeLayouts) && gcTypeLayouts[index].Type != nil {
				kind := gcTypeLayouts[index].Type.Comp.Kind
				return kind == wasm.CompStruct || kind == wasm.CompArray
			}
		}
		return gcFrameRefType(m, typ)
	}
	i := 0
	for _, p := range ft.Params {
		if isGCType(p) {
			f.gcLocalTypes[i/64] |= uint64(1) << uint(i%64)
		}
		f.localType[i] = mtOf(p)
		i++
	}
	for _, run := range c.Locals.Runs {
		gcRef := isGCType(run.Type)
		for k := 0; k < int(run.Count); k++ {
			if gcRef {
				f.gcLocalTypes[i/64] |= uint64(1) << uint(i%64)
			}
			f.localType[i] = mtOf(run.Type)
			i++
		}
	}

	if cap(f.localSlot) < nLocals {
		f.localSlot = make([]uint32, nLocals)
	} else {
		f.localSlot = f.localSlot[:nLocals]
	}
	// Call-free integer kernels benefit from a denser frame: two i32
	// locals share one 8-byte slot. Besides halving their footprint, this keeps
	// more RSP-relative accesses in x86's compact disp8 encoding. Structured
	// control flow uses the same typed local load/store helpers and is safe to
	// admit. Call argument staging selects local load width from the value type;
	// inline-only scratch locals remain naturally word-sized beyond the packed
	// caller region. EH/GC layouts remain deliberately boring. Tiny functions stay
	// on the old layout because their locals are normally register-homed and do not
	// repay a second layout mode.
	i32Locals := 0
	for _, mt := range f.localType {
		if mt == mtI32 {
			i32Locals++
		}
	}
	compactI32Frame := f.opt(optCompactI32Frame) && !moduleEH && gcFrameRoots == nil && i32Locals >= 2
	if compactI32Frame {
		f.stats.peep("compact-i32-frame")
	}
	localBytes := 0
	for i, mt := range f.localType {
		// Validation caps a function at 65,535 locals, so its pre-inline local
		// area fits exactly in the packed offset. Synthetic locals are checked
		// together below before code generation consumes any home.
		if compactI32Frame && mt == mtI32 {
			f.localSlot[i] = uint32(localBytes)
			localBytes += 4
			continue
		}
		localBytes = (localBytes + 7) &^ 7
		f.localSlot[i] = uint32(localBytes)
		localBytes += 8 * mt.stackSlots()
	}
	f.nLocalSlots = (localBytes + 7) / 8
	hasCall := hints.flags.has(hintHasCall)
	touchesMemory := hints.flags.has(hintTouchesMemory)
	if buildfeatures.TailCall != 0 && hasCall && !touchesMemory && hints.globalCount == 0 && nLocals <= 8 && len(c.BodyBytes) <= 256 && f.onlyLocalTailTransfers(c.BodyBytes) {
		f.localTailLeaf, hasCall = true, false
		if f.onlySelfTailTransfers(c.BodyBytes) {
			f.selfTailLoop, f.hasLoop = true, true
			f.stats.peep("tail-self-leaf")
		} else {
			f.stats.peep("tail-local-leaf")
		}
	}
	directReferenceABI := f.opt(optRegABI) && f.directReferenceRegABI(funcIdx, ft)
	regABI := f.opt(optRegABI) && (directReferenceABI || sigFitsRegABI(ft) || (f.stagedTailDescriptors && sigFitsReferenceResultRegABI(ft, f.m)) || (f.gcV6ABI && sigFitsV6RefRegABI(ft)))
	if directReferenceABI && !hostAdapter {
		return nil, nil, 0, fmt.Errorf("amd64: direct reference target %d has no wrapper adapter", funcIdx)
	}
	if !f.threadedMemory0 && f.opt(optMemSizeRegionalLease) && f.memSizeReg != regNone && pinLocals && regABI &&
		hints.flags.has(hintIntervalRegionStorage) && !hasCall &&
		!hints.flags.has(hintHasControlFlow|hintUsesBulkMem) {
		f.memSizeReg = regNone
		f.memSizeRegionalLease = true
		f.stats.peep("memsize-regional-lease")
	}
	f.moduleGlobalRegionalLease = selectModuleGlobalRegionalLease(
		f.opt(optModuleGlobalRegionLease), touchesMemory, pinLocals, regABI,
		hasCall, 0, hints.flags, modGlobals, hints.sparseGlobals,
	)
	if f.moduleGlobalRegionalLease != regNone {
		f.moduleGlobalRegionalLeaseSlot = uint32(f.nLocalSlots)
		f.nLocalSlots++
		f.stats.peep("module-global-regional-lease")
	}
	// Ordinary register-ABI bodies never consume frResultsOff: adapters preserve
	// RCX below the internal frame and direct calls return in registers. Retain the
	// established header for tail transfer, EH, and GC-frame paths whose auxiliary
	// offset protocols still refer to that fixed layout.
	f.compactFrameHeader = regABI && !hints.flags.has(hintHasTailCall) && !moduleEH
	if f.compactFrameHeader && !f.prepareCompactGCFrameHeader(gcFrameRoots) {
		f.compactFrameHeader = false
	}
	if f.compactFrameHeader {
		f.stats.peep("frame-header-elide")
	}
	if !f.localTailLeaf && !coldLarge {
		f.scalarSummary = f.admitScalar(c)
	}
	if f.scalarSummary.Eligible {
		pinLocals = false
	} else {
		sc.ensureTargetStack()
	}
	gpPool := gpPinPool(sc.gpPinPoolStorage[:0], regABI, f.nParams, !hasCall, f.opt(optEntryArgPins))
	if f.cacheNativeImportTarget(regABI, importBindings) {
		f.nativeImportTargetCached = true
		gpPool = withoutReg(gpPool, R15)
		f.reserved = f.reserved.add(R15)
	}
	if compactLowPinEnabled && f.policy.CompactNative && !hasCall && !hints.flags.has(hintHasControlFlow) {
		preferPinReg(gpPool, RBP)
	}
	// Tiny prepared integer leaves can use a slimmer host trampoline when their
	// generated code is constrained to caller-saved GPRs. Reserve every Go
	// callee-saved allocatable register up front; RBX remains the explicit linMem
	// input. The body/local bounds keep any spill tradeoff away from larger code.
	// Register preservation is independent of scheduler admission. Keep this
	// allocation constraint when bounded entry is disabled; the finalizer drops
	// the direct-entry proof without changing the guest body.
	nativeHostDirect := hostCFGEligible && coreruntime.NativeScalarLeafSupported && f.opt(optNativeLeafHost) && m.ImportedFuncCount() == 1 && shared.BoundedNativeHostBody(c.BodyBytes, 1)
	directPrepared := f.opt(optPreparedDirectEntry) && regABI && (preparedDirectIntSig(ft) || preparedDirectFloatSupported && (preparedDirectFloatSig(ft) || preparedDirectMixedSig(ft))) && (!hasCall || hints.hasNonDirectCall() || nativeHostDirect) && !touchesMemory && len(modGlobals) == 0 && !moduleEH && (!hints.hasUnsupportedDynamicCall() || nativeHostDirect) &&
		(!hasCall || len(gcTypeLayouts) == 0 && !gcTypeSubtypingRefTest && !gcStructHelpers && !gcArrayHelpers && gcFrameRoots == nil) &&
		((m.ImportedFuncCount() == 0 && (m.MemCount() == 0 || !hasCall)) || nativeHostDirect) && len(c.BodyBytes) <= 96 && nLocals <= 8
	if directPrepared {
		for _, r := range [...]Reg{RBP, R12, R13, R14, R15} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
	}
	if moduleEH {
		// Staged EH carries the active handler in RBP. Keep it a module-wide
		// invariant across local and exact cross-instance calls rather than sharing
		// a mutable basedata slot between concurrent executions.
		gpPool = withoutReg(gpPool, RBP)
		f.reserved = f.reserved.add(RBP)
	}
	if f.gcV6ABI || gcStructHelpers || gcArrayHelpers {
		// Hard Invariant 1 (R14/g untouched) & Section 4.1 pinned GC regs:
		// R12 = CAGE_BASE, R13 = MUTATOR_CTX.
		for _, r := range [...]Reg{R12, R13, R14} {
			gpPool = withoutReg(gpPool, r)
			f.reserved = f.reserved.add(r)
		}
	}
	if f.memSizeReg != regNone {
		gpPool = withoutReg(gpPool, f.memSizeReg) // R15 is the module-wide memBytes cache
		f.reserved = f.reserved.add(f.memSizeReg)
	} else if guardMode && hasCall && touchesMemory {
		// Guarded callers need transient capacity for address construction and
		// argument staging. Start from the historical pool without R9/R10, then
		// offer the qualified leases below under their fixed-scratch contracts.
		gpPool = withoutReg(withoutReg(gpPool, R9), R10)
		if !guardCallPinEnabled {
			gpPool = withoutReg(gpPool, R11)
		} else if guardSecondCallPinEnabled && (!regABI || f.nParams <= 4) &&
			!moduleEH && len(custom) == 0 && len(gcTypeLayouts) == 0 && !gcTypeSubtypingRefTest &&
			!gcStructHelpers && !gcArrayHelpers && gcFrameRoots == nil {
			// Preserve current homes, then offer a second argument-register pin.
			// Ordinary calls spill local homes before staging fixed R10 uses;
			// GC, EH, and custom lowering have separate scratch contracts.
			gpPool = append(gpPool, R10)
			// Inline callees do not propagate their scratch flags into the
			// caller hints. Keep R9 outside this conservative lease.
			if guardThirdCallPinEnabled && thirdCallPinEligible(hints.flags, 0) {
				gpPool = append(gpPool, R9)
			}
		}
	}
	for _, mg := range modGlobals {
		if mg.reg == f.moduleGlobalRegionalLease {
			continue
		}
		gpPool = withoutReg(gpPool, mg.reg) // module-pinned global registers
		f.reserved = f.reserved.add(mg.reg)
	}
	if f.calleeSavedABI && f.calleeSavedGPMask != 0 {
		var reordered [16]Reg
		rn := 0
		if hasCall {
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
	// Preserve the established pin budget for ordinary functions. Deep variable-
	// shift trees reserve a wider transient floor because every active local is
	// commonly borrowed by the tree; all other functions can relinquish a pin
	// lazily at the exact exhaustion point.
	maxPins := len(gpAlloc) - numScratchGP
	if f.memSizeReg != regNone {
		maxPins--
	}
	if hasCall && touchesMemory && !guardMode && maxPins > 4 {
		// Explicit bounds checks need two transient registers around memory-heavy
		// call staging in addition to x86's fixed scratch floor. With five or more
		// local pins, ripgrep's stable small-sort silently corrupted a pinned value
		// before a memcmp call and eventually cycled dlmalloc's free tree.
		maxPins = 4
	}
	if hints.hasDeepVariableShift() {
		maxPins = gpPinLimit(f.reserved, 9)
	}
	if f.calleeSavedABI && !hasCall {
		maxCallerPins := gpPinLimit(f.reserved.union(f.calleeSavedGPMask), numScratchGP)
		var filtered [16]Reg
		fnCount, csUsed := 0, 0
		for _, r := range gpPool {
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
	}
	if len(gpPool) > maxPins {
		gpPool = gpPool[:maxPins]
	}
	if !pinLocals {
		gpPool = nil
	} else if nLocals > 64 {
		if hasCall && touchesMemory && !guardMode {
			gpPool = nil
		} else if len(gpPool) > 2 {
			// x86-64 has 16 GP registers; wide-local functions cap GP pins at 2
			// to preserve the transient floor while still allowing full XMM FP pins.
			gpPool = gpPool[:2]
		}
	}
	// Hot mutable-int globals share the GP pin pool with locals, holding their VALUE
	// in the register (WARP's model). In call-free functions any loop-accessed global
	// qualifies; in call-making functions only globals accessed inside a CALL-FREE
	// loop do — the spill/reload keeping the cell coherent then lands on the sparse
	// out-of-loop calls, not per iteration. Non-eligible globals use the per-run
	// cell-pointer cache (globalCellPtr).
	var globalHints []shared.GlobalHint
	if regABI {
		globalHints = hints.sparseGlobals
	}
	f.installModuleGlobals(modGlobals)
	// Deeper FP local pinning extends the float pin pool past XMM12-15 into the
	// WARP-sized pool (see pinnedFLocalRegs). Call-making functions use the existing
	// pinned-local spill/reload state machine to preserve these caller-saved regs.
	fpPinLimit := baseFPPins
	if f.opt(optExtendedFPPins) {
		fpPinLimit = len(pinnedFLocalRegs)
	}
	if !pinLocals {
		fpPinLimit = 0
	}
	f.vectorRegion.enabled = vectorRegionsEnabled && pinLocals && regABI &&
		!moduleEH && len(gcTypeLayouts) == 0 && len(custom) == 0 &&
		hints.flags.has(hintHasSIMD) && (!hints.flags.has(hintUsesBulkMem) || vectorRegionsBroaderEnabled) &&
		(f.nLocals >= 16 || vectorRegionsBroaderEnabled && f.nLocals >= 8) && f.nLocals <= 256 && len(c.BodyBytes) >= 128 && len(c.BodyBytes) <= 16<<10
	if f.vectorRegion.enabled && fpPinLimit > 8 {
		fpPinLimit = 8
	}
	f.assignPinnedLocals(hints.localScore, globalHints, gpPool, fpPinLimit, hasCall, pinLocals && buildfeatures.SIMD != 0 && f.opt(optV128Pins) && !hasCall)
	if diagnosticsEnabled && guardCallPinEnabled && guardMode && hasCall && touchesMemory && f.memSizeReg == regNone {
		for _, x := range f.pinnedLocals {
			if !f.locals[x].isFloat && f.locals[x].reg == R11 {
				f.stats.peep("guard-call-pin")
			}
			if guardSecondCallPinEnabled && !f.locals[x].isFloat && f.locals[x].reg == R10 {
				f.stats.peep("second-call-pin")
			}
			if guardThirdCallPinEnabled && !f.locals[x].isFloat && f.locals[x].reg == R9 {
				f.stats.peep("third-call-pin")
			}
		}
	}
	if regABI && !hasCall && f.nParams > 4 {
		for i := range f.locals {
			if r := f.locals[i].reg; r == R9 || r == R10 || r == R11 {
				f.stats.peep("entry-arg-local-pin") // hot local kept in a free incoming-arg register
			}
		}
	}
	if f.pinnedLocalMask.has(mergeReg) || f.fpinnedLocalMask.has(mergeFReg) {
		f.regMerge = false // A merge register already holds a pinned local/global.
	}
	if f.regMerge && !f.selfTailLoop && hints.flags.has(hintCallsSelf) && len(c.BodyBytes) <= 64 &&
		!touchesMemory && hints.globalCount == 0 && !hints.flags.has(hintHasLoop) &&
		len(ft.Results) == 1 && isIntValType(ft.Results[0]) {
		// In small, pure integer recursion the callee also uses the canonical
		// merge register. Let its branch results converge through the stack.
		f.regMerge = false
		f.stats.peep("recursive-stack-merge")
	}
	// STACK_REG (lazy pinned-local spill) for every call-making function,
	// including memory-touching ones: dirty-only stores before a call, lazy reload
	// on the next read (WARP's model). #68 disabled this for memory functions as a
	// workaround; the actual root cause was the opElse merge edge skipping
	// reconcileLocals (fixed in control.go, TestExecIfElseLocalMerge).
	f.makesCalls = hasCall
	// Regional caches can force dedicated pins into memory even without a call.
	// Use the existing edge contracts to restore those pins at loop headers and
	// joins. The eager call-free model assumes they never leave their registers.
	f.usesCalls = hasCall && f.opt(optStackReg) || f.intervalControl || f.vectorRegion.enabled
	// A call-free leaf extends the deepest checked stack by exactly one frame; the
	// fence's 256 KiB margin (runtime stackFenceMargin) absorbs that when the frame
	// is provably small. frameSize isn't known until after the body, so bound it:
	// spill slots never exceed the body's operand pushes (< one per body byte).
	f.skipFence = shouldSkipStackFence(hasCall, f.nLocalSlots, len(c.BodyBytes))
	// The return-in-register hint helps compute/call-heavy code (recursion,
	// dispatch) but adds register pressure in the deep, memory-bound call graphs
	// (json-as's TLSF/GC) where it measured as a small regression. Gate it on
	// !touchesMemory so it only fires where it's a win.
	f.singleRegResult = regABI && !touchesMemory && len(ft.Results) == 1 && !moduleEH
	if f.singleRegResult {
		rt := mtOf(ft.Results[0])
		f.resultFloat = rt.isFloat()
		f.resultF64 = rt == mtF64
	}
	f.lazyZero = hints.flags.has(hintCallsSelf) && touchesMemory && len(c.BodyBytes) <= 192 && nLocals-len(ft.Params) <= 8
	f.storeForwardOK = f.opt(optStoreForward) && len(c.BodyBytes) <= 256 && nLocals <= 8

	f.computeCalleeSaveArea(hints, gcTypeLayouts)
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate {
		for i := range f.gcFrameRoots.Locals {
			idx := int(f.gcFrameRoots.Locals[i].Index)
			if idx >= 0 && idx < f.nLocals {
				f.gcFrameRoots.Locals[i].Offset = uint32(f.localOff(idx))
			}
		}
	}
	if uint64(f.nLocalSlots)*8 > uint64(localSlotOffsetMask) {
		return nil, nil, 0, fmt.Errorf("amd64: local frame %d bytes exceeds packed offset range %d", 8*f.nLocalSlots, localSlotOffsetMask)
	}
	if symbolicLocalSlotPackingPolicy(policy) && sc.localRefTailBound && !moduleEH && gcFrameRoots == nil &&
		sc.localRefs.Reset(f.nLocals, maxAMD64LocalRefSites) {
		sc.asm.LocalRefs = &sc.localRefs
	}

	if profileEnabled && f.stats != nil && f.stats.RecordUnwind {
		// Only the two fixed frame adjustments may change RSP in this subset.
		// Direct local calls use the fixed frame; other lowerings are rejected
		// after emission. GC/plugin paths need separate recovery rules.
		f.stats.UnwindHasCalls = hasCall
		f.stats.RecordUnwind = !moduleEH && len(custom) == 0 && len(gcTypeLayouts) == 0 && gcFrameRoots == nil && !hints.flags.has(hintHasTailCall|hintUsesBulkMem|hintMutatesTable|hintHasJumpTableData|hintGCSharedResolver|hintGCDeferredResolver)
	}

	if regallocCheckEnabled {
		checkSourceBegin(f.zT1Fn, hostAdapter || !regABI)
	}

	if regABI {
		// The prepared trampoline establishes RBX, and every admitted function was
		// compiled without the unsaved R12-R15 set. The module finalizer below
		// separately proves that a bounded candidate can only reach independently
		// admitted local functions or private immutable-table targets.
		sc.directPrepared = directPrepared
		sc.directPreparedBounded = directPrepared && !f.hasLoop &&
			!hints.flags.has(hintUsesBulkMem|hintMutatesTable|hintHasTailCall) &&
			len(custom) == 0 && f.opt(optPreparedBoundedEntry)
		internalOff, err := f.emitRegABI(c, hostAdapter, hints.flags.has(hintHasFloatConst), hints.flags.has(hintHasSIMD), hints.localScore, hints)
		if err != nil {
			return nil, nil, 0, err
		}
		f.emitV128ConstPool()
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
		if gcFrameRoots != nil && gcFrameRoots.Candidate {
			gcFrameRoots.FrameBytes = uint32(f.frameSize())
			gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
			if f.gcCallsiteIndex != gcFrameRoots.CallMaskCount() {
				gcFrameRoots.Exact = false
			}
		}
		return f.a.B, f.relocs, internalOff, nil
	}

	// The ordinary wrapper can also stay on the Go P for a small, call-free
	// scalar leaf. Its adapter has bounded argument/result copies; the module
	// finalizer applies the same body-work proof used by register entries.
	sc.directPreparedBounded = !regABI && f.opt(optPreparedBoundedEntry) && sigIsIntOnly(ft) &&
		len(ft.Params) <= 128 && len(ft.Results) <= 128 && nLocals <= 128 &&
		len(c.BodyBytes) != 0 && len(c.BodyBytes) <= maxBoundedPreparedBodyBytes && !f.hasLoop &&
		!hints.flags.has(hintHasCall|hintUsesBulkMem|hintMutatesTable|hintHasTailCall) &&
		!touchesMemory && len(modGlobals) == 0 && !moduleEH && len(custom) == 0 &&
		len(gcTypeLayouts) == 0 && gcFrameRoots == nil
	f.prologue(hints.localScore)
	if hints.flags.has(hintHasFloatConst) {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (hints.flags.has(hintHasSIMD)) {
		f.preloadV128Consts(c.BodyBytes)
	}
	f.preloadLoopIntConsts(hints)
	if err := f.runBody(c); err != nil {
		return nil, nil, 0, err
	}
	f.epilogue()
	if buildfeatures.GC != 0 {
		f.emitNativeGCStubs()
	}
	if profileEnabled {
		f.collectProfileSources(0)
	}
	f.emitTrapStubs()
	if !f.coldLarge {
		f.finalizeBranchFolds()
	}
	if err := f.patchFrameSize(); err != nil {
		return nil, nil, 0, err
	}
	f.emitV128ConstPool() // trailing rip-relative pool for v128 constants (after all code)
	if _, err := f.finalizeNativeCode(0); err != nil {
		return nil, nil, 0, err
	}
	f.finalizeStats(len(f.a.B))
	if gcFrameRoots != nil && gcFrameRoots.Candidate {
		gcFrameRoots.FrameBytes = uint32(f.frameSize())
		gcFrameRoots.AdapterReturnOffset = uint32(f.adapterReturnOff)
		if f.gcCallsiteIndex != gcFrameRoots.CallMaskCount() {
			gcFrameRoots.Exact = false
		}
	}
	return f.a.B, f.relocs, 0, nil
}

// These filters skip compiler work without changing native selection. Keep
// defaults on the platform with paired native qualification; zero is rollback.
var rotateByteFilterEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_ROTATE_BYTE_FILTER") != "0"
var lazyIntervalBorrowsEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_LAZY_INTERVAL_BORROWS") != "0"

// denseRotateBody identifies only large, unrolled rotate-heavy functions where
// RORX's three-byte VEX prefix becomes a measured instruction-fetch liability.
// The module-aware classifier keeps proposal immediates synchronized; malformed
// input fails closed to the ordinary BMI2 selection and is rejected later by
// normal lowering.
func denseRotateBody(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	// An opcode must occur as a byte in the body. Immediate bytes may cause a
	// false positive in this count, which still goes through exact decoding.
	if rotateByteFilterEnabled &&
		bytes.Count(body, []byte{0x77})+bytes.Count(body, []byte{0x78})+
			bytes.Count(body, []byte{0x89})+bytes.Count(body, []byte{0x8a}) < denseRorxOpCrossover {
		return false
	}
	r := wasm.ReaderFrom(body)
	rotates := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x77, 0x78, 0x89, 0x8a: // i32/i64 rotl/rotr
			rotates++
			if rotates >= denseRorxOpCrossover {
				return true
			}
		}
		if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			continue
		}
		if err := classifier.SkipImmediate(&r, op); err != nil {
			return false
		}
	}
	return false
}

func compactAccumulatorImmediatePolicy(policy CodegenPolicy) bool {
	return policy.CompactNative && policy.EnabledOption(optAccumulatorImmediate)
}

func symbolicLocalSlotPackingPolicy(policy CodegenPolicy) bool {
	return compactNativePolicy(policy) && policy.EnabledOption(optLocalSlotOrder)
}

// packLocalSlots uses exact emitted local-home references after the forward
// lowering. It only swaps equal-type homes: a low home with zero references and
// a referenced disp32 home. The moved-out local has no machine references to
// expand, so every changed site is a monotonic disp32 -> disp8/disp0 shrink.
func (f *zT1Body) packLocalSlots(siteBudget int) int {
	r := f.a.LocalRefs
	if f.gcFrameRoots != nil || r == nil || r.Overflow || r.Pending || siteBudget <= 0 || int(r.Locals) != f.nLocals {
		return 0
	}

	swaps := 0
	for donor := 0; donor < f.nLocals && siteBudget != 0; donor++ {
		// A v128 home can emit multiple machine references from one localAddr
		// call (for example, two scalar stores during zeroing). Until the
		// recorder attaches identity to each actual memory operand, keep this
		// one-call/one-site proof limited to single-slot values.
		if f.localType[donor].stackSlots() != 1 || f.localRefCount(donor) != 0 || f.localOff(donor) > 127 {
			continue
		}
		best, bestCount := -1, uint32(0)
		for local := range f.nLocals {
			count := f.localRefCount(local)
			if int(count) > siteBudget || count <= bestCount || f.localType[local].stackSlots() != 1 ||
				f.localType[local] != f.localType[donor] || f.localOff(local) <= 127 {
				continue
			}
			recorded := uint32(0)
			for _, site := range r.Sites {
				if int(site.Local) == local {
					recorded++
				}
			}
			if recorded != count {
				continue
			}
			best, bestCount = local, count
		}
		if best < 0 {
			continue
		}
		donorSlot, bestSlot := f.localSlot[donor], f.localSlot[best]
		f.localSlot[donor] = donorSlot&^localSlotOffsetMask | bestSlot&localSlotOffsetMask
		f.localSlot[best] = bestSlot&^localSlotOffsetMask | donorSlot&localSlotOffsetMask
		siteBudget -= int(bestCount)
		swaps++
	}
	if swaps != 0 {
		f.stats.peep("local-slot-order")
	}
	return swaps
}

func (f *zT1Body) localRefCount(local int) uint32 { return f.localSlot[local] >> localSlotRefShift }

// finalizeStats fills the per-function size counters from final compiler state
// (no-op when collection is off). Per-event counters are incremented at their
// emission sites during the body.
func (f *zT1Body) finalizeStats(codeLen int) {
	s := f.stats
	if !diagnosticsEnabled || s == nil {
		return
	}
	s.Rel32Sites = f.a.Rel32Count
	s.Rel32Recorded = len(f.a.Rel32Sites)
	s.Rel32Overflow = f.a.Rel32Overflow
	s.CodeBytes = codeLen
	s.NativeSize.TotalBytes = codeLen
	s.NativeSize.InternalFunctionBytes = codeLen - s.NativeSize.HostAdapterBytes - s.NativeSize.AdapterToInternalPaddingBytes
	s.GCCodeBytes.Total = codeLen
	s.FrameBytes = f.frameSize()
	s.MaxSpillSlots = f.maxSpill
}

// runBody opens the function control frame, lowers the body, and patches every
// return/br-to-function site to the (current) epilogue position.
func (f *zT1Body) runBody(c *wasm.Func) error {
	if f.scalarSummary.Eligible {
		f.ctrl = f.sc.ctrl[:0]
		return f.scalarBody()
	}

	sc := f.scratchState()
	resultTypes := lowerFunctionResultTypes(sc, f.ft.Results)
	if len(resultTypes) <= len(sc.functionResultTypeArena) {
		f.controlBaseTypeN = uint8(len(resultTypes))
	}
	// Seed the control-frame stack from scratch's retained backing so its
	// (large-struct) array is reused across functions rather than regrown to peak
	// nesting depth for every one; sc.ctrl is written back below to keep the cap.
	f.ctrl = append(sc.ctrl[:0], ctrlFrame{kind: cfFunc, resultN: len(resultTypes), branchN: uint32(len(resultTypes)), types: resultTypes})
	if err := f.body(c.BodyBytes); err != nil {
		return err
	}
	f.patchReturnSites()
	return nil
}

func (f *zT1Body) appendReturnSite(site int) {
	if site < 0 || uint64(site) >= uint64(^uint32(0)) || site+4 > len(f.a.B) {
		f.setRepresentationLimit(functionRepresentationReturnSite)
		return
	}
	sc := f.scratchState()
	binary.LittleEndian.PutUint32(f.a.B[site:site+4], sc.retSiteHead)
	sc.retSiteHead = uint32(site + 1)
}

func (f *zT1Body) patchReturnSites() {
	sc := f.scratchState()
	for head := sc.retSiteHead; head != 0; {
		site := int(head - 1)
		head = binary.LittleEndian.Uint32(f.a.B[site : site+4])
		f.a.PatchRel32(site, f.a.Len())
	}
}

// assignPinnedLocals dedicates registers to the hottest integer locals (by the
// hotness scores). Locals with a zero score (the DecodeModule BodyBytes path or
// unused) are ordered by index, so byte-backed bodies fall back to first-N
// pinning.
// gpPinPool returns the registers available to hold pinned integer locals, in
// priority order (hottest local gets the first). The base is R12-R15; call-making
// functions also pin the arg-staging registers R9/R10/R11 and the block-merge
// register RBP, all spill-managed around calls by the STACK_REG model.
//
// RDI/RSI are deliberately NOT pinned. A call's linMem/trap setup clobbers them
// (RDI is an eighth argument register, but is not safe for a pinned local), and
// in a register-heavy function that both touches memory (which reserves R15,
// pushing pins onto RDI/RSI) and makes multi-arg calls, having a pinned local live
// in RDI/RSI on top of the arg-register pins over-subscribed the file: the call's
// arg-staging + setup ran out of free scratch and silently corrupted a pinned
// local's value. The observable repro is sqlite's tokenizer — every SQL keyword
// misreads as an identifier ("near \"SELECT\": syntax error"). Excluding RDI/RSI
// removes the hazard; R9/R10/R11 pins
// (which the STACK_REG spill/reload does handle) stay. See TestSyncSQLiteQuery.
//
// R9/R10/R11 are still excluded in reg-ABI functions with >4 params (the internal
// entry's incoming args would collide with the prologue's arg→pinned moves). RBP
// costs the block-merge register (the caller drops regMerge). RAX/RCX/RDX/R8 always
// stay free here for operand evaluation and the x86 fixed-role ops (div/shift/return);
// callHost's scratch also lives there. reserveInlineLocals may separately lease R8
// to a private tail local after excluding every fixed R8 role.
func gpPinPool(pool []Reg, regABI bool, nParams int, callFree, entryArgPins bool) []Reg {
	pool = append(pool, pinnedLocalRegs...) // R12-R15
	if !regABI || nParams <= 4 {
		pool = append(pool, R9, R10, R11)
	} else if callFree && entryArgPins {
		// Entry-argument pinning (ledger ARM64→AMD64): a call-free reg-ABI leaf
		// never clobbers its caller-saved argument registers (no calls), so the
		// incoming-arg registers past the parameter count are free to hold hot pins.
		// Only R9/R10/R11 qualify — RAX/RCX/RDX carry fixed x86 roles (mul/div/shift)
		// and R8 doubles as bulk-memory scratch. Using total nParams as the index is
		// conservative for mixed GP/FP signatures (it may add fewer than are actually
		// free, never a register that carries a parameter — no arg-homing cycle).
		for i := nParams; i < len(intArgRegs); i++ {
			if r := intArgRegs[i]; r == R9 || r == R10 || r == R11 {
				pool = append(pool, r)
			}
		}
	}
	return append(pool, RBP)
}

// gpPinLimit leaves the requested target-derived transient floor after every
// module role has been removed. Function and workload identity are deliberately
// absent: callers choose the floor from lowering obligations observed by the
// existing body scan.
func gpPinLimit(reserved regMask, minTransientGP int) int {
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

// withoutReg returns pool with r removed (order preserved).
func withoutReg(pool []Reg, r Reg) []Reg {
	out := pool[:0]
	for _, p := range pool {
		if p != r {
			out = append(out, p)
		}
	}
	return out
}

func preferPinReg(pool []Reg, preferred Reg) {
	for i, r := range pool {
		if r != preferred || i == 0 {
			continue
		}
		copy(pool[1:i+1], pool[:i])
		pool[0] = preferred
		return
	}
}

func (f *zT1Body) assignPinnedLocals(scores []uint32, globalHints []shared.GlobalHint, gpPool []Reg, fpPinLimit int, hasCall, pinV128 bool) {
	if cap(f.locals) < f.nLocals {
		f.locals = make([]localDef, f.nLocals)
	} else {
		f.locals = f.locals[:f.nLocals]
	}
	for i := range f.locals {
		f.locals[i] = localDef{reg: regNone, typ: f.localType[i], state: lsReg}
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
	if len(gpPool) > len(f.sc.gpPinCandidates) {
		panic("amd64: GP pin pool exceeds architectural register file")
	}
	gp := f.sc.gpPinCandidates[:0]
	if len(gpPool) != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i] == mtI32 || f.localType[i] == mtI64 {
				n := insertGPCandidate(gp, gpCand{idx: uint32(i), score: localHotness(scores[i])}, len(gpPool))
				gp = gp[:n]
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
		n := insertGPCandidate(gp, gpCand{global: true, idx: uint32(g), score: gh.Score}, len(gpPool))
		gp = gp[:n]
	}
	for k, c := range gp {
		if k >= len(gpPool) {
			break
		}
		// The extended pool slots (beyond the R12-R15 base) only take locals that
		// are actually used (score > 0): pinning a cold local there costs prologue
		// and call-spill traffic for nothing. Zero-score candidates still fill the
		// base slots so byte-backed decoded bodies keep the first-N fallback.
		if (k >= len(pinnedLocalRegs) || f.nLocals > 64) && c.score == 0 {
			break
		}
		idx := int(c.idx)
		if c.global {
			f.globalReg[idx] = gpPool[k]
			f.recordGlobalPin(uint32(idx))
			f.stats.addPinnedGlobalValue()
		} else {
			f.locals[idx].reg = gpPool[k]
			f.stats.addPinnedLocal()
			if gpPool[k] == RBP && k == 0 && compactLowPinEnabled && f.policy.CompactNative {
				f.stats.peep("compact-low-local-pin")
			}
		}
		f.pinnedLocalMask = f.pinnedLocalMask.add(gpPool[k])
	}
	// Float locals use the separate XMM pin pool. Call-free functions also pin hot
	// v128 locals here (same pool, full 128-bit): every XMM is caller-saved, so a
	// v128 pin is confined to the call-free class (pinV128).
	if fpPinLimit > len(pinnedFLocalRegs) {
		fpPinLimit = len(pinnedFLocalRegs)
	}
	if fpPinLimit > len(f.sc.fpPinCandidates) {
		panic("amd64: FP pin limit exceeds architectural register file")
	}
	fc := f.sc.fpPinCandidates[:0]
	if fpPinLimit != 0 {
		for i := 0; i < f.nLocals && i < len(scores); i++ {
			if f.localType[i].isFloat() || (pinV128 && f.localType[i] == mtV128) {
				n := insertLocalCandidate(fc, uint16(i), scores, fpPinLimit)
				fc = fc[:n]
			}
		}
	}
	fpPinRegs := pinnedFLocalRegs
	if f.calleeSavedABI && !hasCall && f.calleeSavedFPMask != 0 {
		// Leaf functions prefer caller-saved XMM registers first to avoid prologue saves.
		fpPinRegs = []Reg{8, 9, 10, 7, 6, 5, 4, 11, 12, 13, 14, 15}
	}
	for k, local := range fc {
		if k >= fpPinLimit {
			break
		}
		if f.nLocals > 64 && localHotness(scores[int(local)]) == 0 {
			break
		}
		if hasCall && f.nLocals > 64 && localHotness(scores[int(local)]) < 4 {
			break
		}
		i := int(local)
		reg := fpPinRegs[k]
		if reg < 12 {
			f.stats.peep("deep-fp-local-pin") // extended XMM8-10/XMM4-7 pin
		}
		f.locals[i].reg = reg
		f.locals[i].isFloat = true
		f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
		f.stats.addPinnedLocal()
	}
	// Record the pinned-local index list so the per-edge/per-call state loops
	// iterate only pinned locals rather than scanning every local (the pin set is
	// fixed for the rest of the function). Backed by scratch so it is not
	// reallocated per function.
	f.pinnedLocals = f.sc.pinnedLocals[:0]
	for x := range f.locals {
		if f.locals[x].reg != regNone {
			f.pinnedLocals = append(f.pinnedLocals, x)
		}
	}
	f.sc.pinnedLocals = f.pinnedLocals
}

// derivePinnedGlobals loads each pinned global's cell pointer into its dedicated
// register, once, in the prologue (RBX = linMem must already be set). A no-op when
// no globals are pinned. Every later access reads/writes through the register.
func (f *zT1Fn) globalIs64(g int) bool {
	gt, _ := f.globalType(uint32(g))
	return wasm.EqualValType(wasm.GlobalValueType(gt), wasm.I64)
}

const globalRegDirty Reg = 1 << 7

func globalRegValue(state Reg) Reg {
	if state == regNone {
		return regNone
	}
	return state &^ globalRegDirty
}

func globalRegIsDirty(state Reg) bool {
	return state != regNone && state&globalRegDirty != 0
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

// recordGlobalPin preserves the dense array's emission order without scanning
// unpinned globals at every call, return, trap, and GC helper. There can be at
// most one global value per physical GP register. Reinstalling a pin is harmless.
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
		panic("amd64: global pins exceed physical registers")
	}
	copy(f.globalPinIndices[at+1:n+1], f.globalPinIndices[at:n])
	f.globalPinIndices[at] = global
	f.nGlobalPins++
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
		f.a.Load64(reg, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(reg, reg, int32(g*8))
		if f.globalIs64(g) {
			f.a.Load64(reg, reg, 0)
		} else {
			f.a.Load32(reg, reg, 0)
		}
	}
}

func (f *zT1Fn) storeModuleGlobals(scratch Reg) {
	f.storeGlobalPins(scratch, false)
}

// Trap exits also persist dirty function-local value pins. The caller supplies
// a terminal-path scratch register; allocator state need not match a trap site.
func (f *zT1Fn) storeGlobalPins(scratch Reg, valuePins bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || (!f.isModuleGlobal(g) && (!valuePins || !globalRegIsDirty(state))) {
			continue
		}
		f.a.Load64(scratch, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(scratch, scratch, int32(g*8))
		if f.globalIs64(g) {
			f.a.Store64(scratch, 0, reg)
		} else {
			f.a.Store32(scratch, 0, reg)
		}
	}
}

// derivePinnedGlobals loads each value-pinned global's current value into its
// register from memory (base → &cell → value, reusing the register for the chain).
// Used in the prologue and to reload after a call (the callee may have changed the
// shared global). A no-op when no globals are pinned.
func (f *zT1Fn) derivePinnedGlobals() {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) {
			continue
		}
		f.a.Load64(reg, RBX, -int32(abi.GlobalsPtrOffset)) // globals array base
		f.a.Load64(reg, reg, int32(g*8))                   // &cell[g]
		if f.globalIs64(g) {
			f.a.Load64(reg, reg, 0)
		} else {
			f.a.Load32(reg, reg, 0) // i32: low half, zero-extended
		}
	}
}

// storePinnedGlobals writes value-pinned globals' registers back to their memory
// cells. dirtyOnly (epilogue) writes only the globals this function actually set;
// the call path (dirtyOnly=false) writes all of them before a call so the callee
// observes the current value. Avoids RAX (the int result register) for the
// cell-address scratch.
func (f *zT1Body) storePinnedGlobals(dirtyOnly bool) {
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		reg := globalRegValue(state)
		if reg == regNone || f.isModuleGlobal(g) || (dirtyOnly && !globalRegIsDirty(state)) {
			continue
		}
		t := f.allocReg(maskOf(reg, RAX))
		f.a.Load64(t, RBX, -int32(abi.GlobalsPtrOffset))
		f.a.Load64(t, t, int32(g*8))
		if f.globalIs64(g) {
			f.a.Store64(t, 0, reg)
		} else {
			f.a.Store32(t, 0, reg)
		}
		f.release(t)
	}
}

// prologue: frameless — one `sub rsp,frameSize` (no frame-pointer push), pin
// linMem in RBX (moved from RSI per WARP's convention), stash trap/results in the
// RSP-relative header, load params into their register or slot, zero declared
// locals.
func (f *zT1Body) prologue(localScores []uint32) {
	a := f.a
	f.subRspAt = len(a.B) + 3 // SubRsp opcode is 3 bytes (48 81 EC), then imm32
	a.SubRsp(0)               // frame; imm32 patched after body
	f.emitCalleeSavePrologue()
	a.MovReg64(RBX, RSI)              // linMem → RBX (pinned for the whole function)
	a.Store64(RSP, frResultsOff, RCX) // results ptr (trap cell ptr lives in basedata)
	if f.gcV6ABI {
		f.emitV6LoadPinnedRegs(RAX)
	}
	if f.memSizeReg != regNone {
		// Offset-0 entry: establish the module-wide memBytes cache. Direct wasm→wasm
		// register-ABI calls skip this (the caller's value is valid by construction).
		f.loadMemoryCache()
	}
	f.emitStackFenceCheck(RBX, RAX)
	f.emitInterruptCheck(RAX) // RAX still free: params load below
	f.emitPGOEntryCounter(RAX)
	f.entryTrapEnd = a.Len()
	// Copy v128 params through XMM0 before loading any pinned scalar float params.
	// XMM0 is only a prologue scratch here; keeping these copies first prevents a
	// future pin-pool change from letting a later v128 copy clobber an already-live
	// scalar param register.
	paramOff := int32(0)
	for i, pt := range f.ft.Params {
		if f.localType[i] == mtV128 {
			if pr, _, ok := f.pinReg(i); ok {
				f.mov128LoadDisp(pr, RDI, paramOff) // pinned v128 param → its XMM register
			} else {
				f.mov128LoadDisp(0, RDI, paramOff)
				f.storeFrameVector(f.localAddr(i), 0)
			}
		}
		paramOff += abiValSize(pt)
	}
	rdiParamOff := int32(-1) // a param pinned in RDI must load LAST: RDI is the args base
	rdiParamType := mtI64
	paramOff = 0
	for i, pt := range f.ft.Params {
		if f.localType[i] != mtV128 {
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pr == RDI {
					rdiParamOff = paramOff
					rdiParamType = f.localType[i]
				} else {
					if f.opt(optCanonicalI32) && f.localType[i] == mtI32 {
						a.Load32(pr, RDI, paramOff)
					} else {
						a.Load64(pr, RDI, paramOff)
					}
				}
			} else if ok && isFloat {
				a.FLoadDisp(pr, RDI, paramOff, f.localType[i] == mtF64) // pinned float param → XMM
			} else {
				a.Load64(RAX, RDI, paramOff)
				f.storeFrameInt(f.localAddr(i), RAX, f.localType[i])
			}
		}
		paramOff += abiValSize(pt)
	}
	if rdiParamOff >= 0 {
		if f.opt(optCanonicalI32) && rdiParamType == mtI32 {
			a.Load32(RDI, RDI, rdiParamOff)
		} else {
			a.Load64(RDI, RDI, rdiParamOff)
		}
	}
	f.zeroDeclaredLocals(localScores)
	f.derivePinnedGlobals()
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
}

// zeroDeclaredLocals initializes non-parameter locals. Most functions keep the
// old eager zeroing path; small call+memory functions use WARP-style lazy zero,
// where reads materialize zero on demand and control-flow reconciliation stores it
// to the frame before paths diverge when required.
func (f *zT1Body) zeroDeclaredLocals(localScores []uint32) {
	if buildfeatures.ExceptionHandling != 0 {
		f.zeroEHGCRootLanes()
	}
	if f.scalarSummary.Eligible {
		// Shared locals start as zero constants. Its control agreements store
		// every dirty local before borrowing a frame home. Admission excludes
		// GC, EH and effects; extending it requires revisiting this invariant.
		return
	}
	if f.nLocals <= f.nParams {
		return
	}
	if !f.lazyZero {
		entryInitElision := f.gcFrameRoots == nil || !f.gcFrameRoots.Candidate
		a := f.a
		a.XorSelf32(RAX)
		for i := f.nParams; i < f.nLocals; i++ {
			if entryInitElision && i < 64 && ((i < len(localScores) && localScores[i]&localScoreEntryInitialized != 0) || (f.t1Live != nil && f.t1Live.IsDeadAtEntry(i))) {
				continue
			}
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				a.XorSelf32(pr)
			} else if ok && isFloat {
				a.SseRR(0x66, 0x57, pr, pr, false) // xorpd pr,pr -> 0.0
			} else if f.localType[i] == mtV128 {
				a.Store64(RSP, f.localAddr(i), RAX)
				a.Store64(RSP, f.localAddr(i)+8, RAX)
			} else {
				f.storeFrameInt(f.localAddr(i), RAX, f.localType[i])
			}
		}
		return
	}
	for i := f.nParams; i < f.nLocals; i++ {
		f.markDeclaredLocalZero(i)
	}
}

// zeroEHGCRootLanes clears the GC lanes of every exception root slot at entry.
// Those lanes are fixed collector roots at every safepoint of the frame, before
// any try_table has initialized its slot.
func (f *zT1Body) zeroEHGCRootLanes() {
	if f.ehRootCap == 0 || f.gcFrameRoots == nil || !f.gcFrameRoots.HasFixedOffsets() {
		return
	}
	f.a.XorSelf32(RAX)
	for root := 0; root < f.ehRootCap; root++ {
		for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
			f.a.Store64(RSP, f.ehRootOff(root)+8+int32(lane)*8, RAX)
		}
	}
}

// emitPGOEntryCounter emits a lightweight 64-bit entry counter increment using
// a single free scratch register (RAX in wrapper-ABI, RSI in reg-ABI) via
// `movabs scratch, &counters[funcIdx]; inc qword ptr [scratch]`.
func (f *zT1Fn) emitPGOEntryCounter(scratch Reg) {
	if f.sc == nil || f.sc.pgoFuncIdx < 0 || f.sc.pgoFuncIdx >= len(f.sc.pgoCollectCounters) {
		return
	}
	addr := uint64(uintptr(unsafe.Pointer(&f.sc.pgoCollectCounters[f.sc.pgoFuncIdx])))
	f.a.MovImm64(scratch, addr)
	// REX.W (0x48) + 0xFF /0 (INC r/m64) + ModRM(mod=00, reg=0, rm=scratch&7).
	// Valid for RAX (0) and RSI (6) (neither requires SIB or disp8).
	f.a.EmitBytes([]byte{0x48, 0xFF, byte(scratch) & 7})
}

// emitStackFenceCheck traps (StackFence → "call stack exhausted") when RSP has
// dropped below the fence stored at [linMem-72], turning unbounded recursion into
// a clean trap instead of a fault. A zero fence disables the check (RSP > 0).
func (f *zT1Fn) emitStackFenceCheck(linMemReg, scratch Reg) {
	if !f.opt(optStackFence) || f.skipFence {
		return
	}
	f.a.Load64(scratch, linMemReg, -72)
	f.a.Cmp64(RSP, scratch)
	f.trapIf(condB, trapStackFence) // RSP below the fence → cold stub
}

// emitRegABI emits a register-ABI function as [host adapter | internal entry].
// The adapter at offset 0 keeps the wrapper ABI working for exports/host calls;
// the internal entry takes args in GP/XMM registers and returns numeric results
// in independent GP/FP banks.
// Returns the internal entry's offset within the function's code.
func (f *zT1Body) emitRegABI(c *wasm.Func, hostAdapter, hasFloatConst, hasSIMD bool, localScores []uint32, hints *funcHintView) (int, error) {
	a := f.a
	np, rN := f.nParams, len(f.ft.Results)

	// Host→internal adapter (offset 0): in RDI=serArgs, RSI=linMem, RDX=trap,
	// RCX=results; loads args into registers, calls the internal entry, stores the
	// single register result.
	var adapterCall int
	gp, fp := 0, 0
	if hostAdapter {
		a.MovReg64(RBX, RSI) // linMem → RBX: the module-wide invariant the internal entry inherits
		if f.gcV6ABI {
			f.emitV6LoadPinnedRegs(RAX)
		}
		if f.memSizeReg != regNone {
			// Offset-0 entry (from Go, or an indirect call): establish the module-wide
			// memBytes cache before the internal entry runs (which relies on it).
			f.loadMemoryCache()
		}
		f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
		a.Push(RCX)             // results ptr (also keeps RSP 16-aligned at the internal call)
		if profileEnabled && f.stats != nil && f.stats.RecordAdapterUnwind {
			f.stats.unwindAdapterPushEnd = a.Len()
		}
		gp, fp = 0, 0
		rdiArgOff := int32(-1)
		for i := 0; i < np; i++ {
			mt := f.localType[i]
			if mt.isFloat() {
				a.FLoadDisp(fpArgRegs[fp], RDI, int32(8*i), mt == mtF64)
				fp++
			} else if intArgRegs[gp] == RDI {
				rdiArgOff = int32(8 * i)
				gp++
			} else {
				a.Load64(intArgRegs[gp], RDI, int32(8*i))
				gp++
			}
		}
		if rdiArgOff >= 0 {
			a.Load64(RDI, RDI, rdiArgOff)
		}
		if f.sharedTailAdapterReturn {
			if shape := sharedTailAdapterShape(f.ft); shape >= 0 {
				leaSite := a.LeaRipPlaceholder(RSI)
				f.relocs = append(f.relocs, callReloc{
					at:     f.compactCallRelocField(leaSite),
					gcStub: sharedTailAdapterStubKind(shape),
				})
				a.Push(RSI)
				adapterCall = a.JmpPlaceholder()
				f.adapterReturnOff = 0
				f.adapterEndOff = a.Len()
				if diagnosticsEnabled && f.stats != nil {
					f.stats.NativeSize.HostAdapterBytes = a.Len()
				}
				goto adapterDone
			}
		}
		adapterCall = a.CallRel32()
		f.adapterReturnOff = adapterCall + 4
		if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
			a.Pop(RCX)
			for i, typ := range f.ft.Results {
				a.FStoreDisp(RCX, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else if registerQuadResultsSupported && rN > 2 {
			// RCX is result 2; for eight results RDI is result 7 too.
			resultPtr := RDI
			if rN == 8 {
				resultPtr = RSI
			}
			a.Pop(resultPtr)
			gp, fp := 0, 0
			for i, typ := range f.ft.Results {
				if mtOf(typ).isFloat() {
					a.FStoreDisp(resultPtr, int32(i*8), Reg(fp), mtOf(typ) == mtF64)
					fp++
				} else {
					a.Store64(resultPtr, int32(i*8), []Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI}[gp])
					gp++
				}
			}
		} else {
			a.Pop(RCX) // results
		}
		if preparedDirectFloatSupported && rN == 2 && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FStoreDisp(RCX, 0, 0, mtOf(f.ft.Results[0]) == mtF64)
			a.Store64(RCX, 8, RAX)
		} else if preparedDirectFloatSupported && rN == 2 && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			a.Store64(RCX, 0, RAX)
			a.FStoreDisp(RCX, 8, 0, mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && rN == 2 && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FStoreDisp(RCX, int32(i*8), Reg(i), mtOf(typ) == mtF64)
			}
		} else if rN == 2 {
			// Two-int register return in RAX/RDX. Store both to the results buffer
			// BEFORE storeModuleGlobals, which uses RDX as scratch.
			a.Store64(RCX, 0, RAX)
			a.Store64(RCX, 8, RDX)
		}
		f.storeModuleGlobals(RDX) // Go exit: module-pinned registers → cells (RAX/RDX hold the result)
		if rN == 1 {
			rt := mtOf(f.ft.Results[0])
			if rt.isFloat() {
				a.FStoreDisp(RCX, 0, 0, rt == mtF64) // XMM0
			} else {
				a.Store64(RCX, 0, RAX)
			}
		}
		a.Ret()
		f.adapterEndOff = a.Len()
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterBytes = a.Len()
		}
	adapterDone:
	}

	// Internal entry (frameless): RBX (linMem) is inherited from the caller —
	// every wasm function keeps it pinned, and the adapter establishes it at the
	// Go boundary — and the trap cell pointer lives in basedata, so the entry
	// carries no environment setup at all (WARP's model). Args in GP/XMM regs.
	if hostAdapter {
		beforeAlign := a.Len()
		align := internalEntryShouldAlign(a.Len(), len(c.BodyBytes), f.policy)
		if f.stagedTailDescriptors || f.gcV6ABI {
			// Tail-call modules place a 4-byte backlink directly below the internal
			// entry: its distance from this function's offset-0 adapter. An internal
			// funcref descriptor names only the internal entry, and a wrapper-ABI
			// caller tail-enters such a target through the adapter (see
			// emitTailWrapperToAdapterJump). The adapter ends in RET, so the
			// backlink and its padding are never executed.
			pad := 0
			if align {
				pad = (-(a.Len() + 4)) & 15
			}
			var link [4]byte
			binary.LittleEndian.PutUint32(link[:], uint32(a.Len()+pad+4))
			for range pad {
				a.EmitBytes([]byte{0xcc})
			}
			a.EmitBytes(link[:])
		} else if align {
			a.Align16()
		}
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.AdapterToInternalPaddingBytes = a.Len() - beforeAlign
		}
	}
	internalOff := a.Len()
	splitPoll := f.sc.taskDirectCalls && hints.flags.has(hintCallsSelf) &&
		!hints.flags.has(hintHasTailCall) && f.m.GlobalCount() == 0 && !profileEnabled
	if splitPoll {
		f.emitInterruptCheck(RSI)
		// Keep the recursive path at the same offset within each 64-byte window.
		for range (internalOff - a.Len()) & 63 {
			a.EmitBytes([]byte{0x90})
		}
		f.selfEntryAfterPoll = a.Len()
	}
	f.subRspAt = a.Len() + 3
	a.SubRsp(0)
	f.emitCalleeSavePrologue()
	if f.moduleGlobalRegionalLease != regNone {
		a.Store64(RSP, f.moduleGlobalRegionalLeaseOff(), f.moduleGlobalRegionalLease)
	}
	f.emitStackFenceCheck(RBX, RSI)
	if !splitPoll {
		f.emitInterruptCheck(RSI) // RSI is not an int-arg reg: free before args are homed
	}
	f.emitPGOEntryCounter(RSI)
	f.entryTrapEnd = a.Len()
	if f.nativeImportTargetCached {
		f.emitCacheNativeImportTarget()
	}
	gp, fp = 0, 0
	type fpParamMove struct {
		src  Reg
		dst  Reg
		is64 bool
	}
	var fpMoves [8]fpParamMove
	nFPMoves := 0
	var fpWritten regMask
	for i := 0; i < np; i++ {
		mt := f.localType[i]
		if mt.isFloat() {
			src := fpArgRegs[fp]
			if pr, isFloat, ok := f.pinReg(i); ok && isFloat {
				if pr != src {
					fpMoves[nFPMoves] = fpParamMove{src: src, dst: pr, is64: mt == mtF64}
					nFPMoves++
				} else {
					fpWritten = fpWritten.add(pr)
				}
			} else {
				f.storeFrameFloat(f.localAddr(i), src, mt == mtF64)
			}
			fp++
		} else if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
			f.moveInt(pr, intArgRegs[gp], mt)
		} else {
			f.storeFrameInt(f.localAddr(i), intArgRegs[gp], mt)
		}
		if !mt.isFloat() {
			gp++
		}
	}
	// Resolve pinned FP param register moves in parallel so assigning XMM4..XMM7
	// as extended FP local pins cannot clobber incoming fpArgRegs[4..7].
	for nFPMoves > 0 {
		progressed := false
		for i := 0; i < nFPMoves; {
			dst := fpMoves[i].dst
			blocked := false
			for j := 0; j < nFPMoves; j++ {
				if j != i && fpMoves[j].src == dst {
					blocked = true
					break
				}
			}
			if blocked {
				i++
				continue
			}
			a.FMov(dst, fpMoves[i].src, fpMoves[i].is64)
			fpWritten = fpWritten.add(dst)
			fpMoves[i] = fpMoves[nFPMoves-1]
			nFPMoves--
			progressed = true
		}
		if !progressed {
			// All remaining moves form disjoint cycles among fpArgRegs (XMM0..XMM7).
			var busy regMask
			busy = fpWritten
			for j := 0; j < nFPMoves; j++ {
				busy = busy.add(fpMoves[j].src).add(fpMoves[j].dst)
			}
			if f.calleeSavedABI {
				busy = busy.union(f.calleeSavedFPMask &^ f.calleeSaveFP)
			}
			scratch := regNone
			for r := Reg(0); r < 16; r++ {
				if !busy.has(r) {
					scratch = r
					break
				}
			}
			a.FMov(scratch, fpMoves[0].src, true)
			fpMoves[0].src = scratch
		}
	}
	f.selfTailEntry = f.a.Len()
	f.zeroDeclaredLocals(localScores)
	if hasFloatConst {
		f.preloadFloatConsts(c.BodyBytes)
	}
	if buildfeatures.SIMD != 0 && (hasSIMD) {
		f.preloadV128Consts(c.BodyBytes)
	}
	f.derivePinnedGlobals()
	f.preloadLoopIntConsts(hints)
	if err := f.runBody(c); err != nil {
		return 0, err
	}
	// Results are canonical now; this terminal return cannot use body caches.
	// Attempt cleanup owns observer restoration if epilogue emission panics.
	var returnGPWrites regallocWriteMask
	if regallocCheckEnabled {
		returnGPWrites = f.checkTerminalWrites()
	}
	f.storePinnedGlobals(true) // write dirty value-pinned globals back to their cells (all returns land here)
	if rN == 1 && !f.singleRegResult {
		rt := mtOf(f.ft.Results[0])
		if rt.isFloat() {
			a.FLoadDisp(0, RSP, f.spillOff(0), rt == mtF64) // result -> XMM0
		} else {
			a.Load64(RAX, RSP, f.spillOff(0)) // result -> RAX
		}
	}
	if rN == 2 {
		// Both results converged to slots 0,1. singleRegResult is
		// reserved for one-result functions.
		if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() && !mtOf(f.ft.Results[1]).isFloat() {
			a.FLoadDisp(0, RSP, f.spillOff(0), mtOf(f.ft.Results[0]) == mtF64)
			a.Load64(RAX, RSP, f.spillOff(1))
		} else if preparedDirectFloatSupported && !mtOf(f.ft.Results[0]).isFloat() && mtOf(f.ft.Results[1]).isFloat() {
			a.Load64(RAX, RSP, f.spillOff(0))
			a.FLoadDisp(0, RSP, f.spillOff(1), mtOf(f.ft.Results[1]) == mtF64)
		} else if preparedDirectFloatSupported && mtOf(f.ft.Results[0]).isFloat() {
			for i, typ := range f.ft.Results {
				a.FLoadDisp(Reg(i), RSP, f.spillOff(i), mtOf(typ) == mtF64)
			}
		} else {
			a.Load64(RAX, RSP, f.spillOff(0))
			a.Load64(RDX, RSP, f.spillOff(1))
		}
	}
	if preparedDirectFloatSupported && rN > 2 && sigIsFloatOnly(f.ft) {
		for i, typ := range f.ft.Results {
			a.FLoadDisp(Reg(i), RSP, f.spillOff(i), mtOf(typ) == mtF64)
		}
	} else if registerQuadResultsSupported && rN > 2 {
		gp, fp := 0, 0
		for i, typ := range f.ft.Results {
			if mtOf(typ).isFloat() {
				a.FLoadDisp(Reg(fp), RSP, f.spillOff(i), mtOf(typ) == mtF64)
				fp++
			} else {
				a.Load64([]Reg{RAX, RDX, RCX, R8, R9, R10, R11, RDI}[gp], RSP, f.spillOff(i))
				gp++
			}
		}
	}
	// singleRegResult: every exit already produced the result in RAX/XMM0.
	// No trap-slot protocol on return: the runtime zeroes the trap cell before
	// entry, and a trap never returns through here (handler-jump).
	if f.memSizeRegionalLease {
		a.Load64(R15, RBX, -bdCurBytes)
	}
	f.restoreModuleGlobalRegionalLease()
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len() + 3
	a.AddRsp(0) // undo the frame; imm32 patched after body
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnGPWrites)
	}
	if buildfeatures.GC != 0 {
		f.emitNativeGCStubs()
	}
	if profileEnabled {
		f.collectProfileSources(internalOff)
	}
	f.emitTrapStubs()
	if !f.coldLarge {
		f.finalizeBranchFolds()
	}

	f.elideRegisterOnlyFrame() // register-homed call-free leaf → frameSize 0
	if err := f.patchFrameSize(); err != nil {
		return 0, err
	}
	if hostAdapter {
		a.PatchRel32(adapterCall, internalOff)
		if diagnosticsEnabled && f.stats != nil {
			f.stats.NativeSize.HostAdapterShapeHash = shared.AdapterShapeHash(f.a.B[:f.stats.NativeSize.HostAdapterBytes], adapterCall, 4)
			f.stats.NativeSize.HostAdapterTailBytes = f.stats.NativeSize.HostAdapterBytes - f.adapterReturnOff
			f.stats.NativeSize.HostAdapterTailShapeHash = shared.AdapterShapeHash(f.a.B[f.adapterReturnOff:f.stats.NativeSize.HostAdapterBytes], -1, 0)
		}
	}
	return internalOff, nil
}

func sparseGlobalHintContains(hints []shared.GlobalHint, global uint32) bool {
	for _, hint := range hints {
		if hint.Index == global {
			return true
		}
	}
	return false
}

func selectModuleGlobalRegionalLease(enabled, touchesMemory, pinLocals, regABI, hasCall bool, inlinedCallees int, flags funcHintFlags, pins []moduleGlobalPin, globals []shared.GlobalHint) Reg {
	if !enabled || !touchesMemory || !pinLocals || !regABI || hasCall || inlinedCallees != 0 ||
		!flags.has(hintIntervalRegionStorage) || flags.has(hintHasControlFlow|hintUsesBulkMem) {
		return regNone
	}
	for _, pin := range pins {
		if !sparseGlobalHintContains(globals, pin.global) {
			return pin.reg
		}
	}
	return regNone
}

func (f *zT1Fn) restoreModuleGlobalRegionalLease() {
	if f.moduleGlobalRegionalLease != regNone {
		f.a.Load64(f.moduleGlobalRegionalLease, RSP, f.moduleGlobalRegionalLeaseOff())
	}
}

func (f *zT1Fn) moduleGlobalRegionalLeaseOff() int32 {
	return int32(f.frameHeaderBytes()) + int32(8*f.moduleGlobalRegionalLeaseSlot)
}

func (f *zT1Body) patchFrameSize() error {
	frameBytes := f.frameSize()
	if !shared.NativeFrameFitsStackFence(frameBytes, shared.MaxNativeInboundCallBytes) {
		return fmt.Errorf("amd64: native frame %d bytes exceeds stack-fence headroom %d", frameBytes, shared.MaxNativeFrameBytes-shared.MaxNativeInboundCallBytes)
	}
	size := uint32(frameBytes)
	if diagnosticsEnabled && f.stats != nil {
		sites := len(f.sc.tailFrameSites) + 2
		f.stats.NativeSize.FrameAdjustmentBytes += 7 * sites
		deadPerSite := 0
		if size == 0 {
			deadPerSite = 7
		} else if size <= 127 {
			deadPerSite = 3
		}
		f.stats.NativeSize.DeadFrameReservationBytes += deadPerSite * sites
	}
	f.a.PatchU32(f.subRspAt, size)
	f.a.PatchU32(f.addRspAt, size)
	for _, site := range f.sc.tailFrameSites {
		f.a.PatchU32(site, size)
	}
	if buildfeatures.TailCall != 0 {
		f.finishLocalTailArgumentFlags(size)
	}
	return nil
}

// epilogue: copy results from their canonical slots to the results buffer, clear
// the trap slot, and return. Every reaching path (fallthrough end, return, br to
// the function label) has already placed the results in slots [0, resultN).
func (f *zT1Body) epilogue() {
	// On panic, zT1CompileFuncAttempt retires the abandoned function's observer.
	var returnGPWrites regallocWriteMask
	if regallocCheckEnabled {
		returnGPWrites = f.checkTerminalWrites()
	}
	a := f.a
	f.storeModuleGlobals(RDX)        // Go exit: module-pinned registers → cells
	a.Load64(RDI, RSP, frResultsOff) // results ptr
	resSlot := 0
	out := int32(0)
	for _, rt := range f.ft.Results {
		if mtOf(rt) == mtV128 {
			f.mov128LoadDisp(0, RSP, f.spillOff(resSlot))
			f.mov128StoreDisp(RDI, out, 0)
			resSlot += 2
		} else {
			a.Load64(RAX, RSP, f.spillOff(resSlot))
			a.Store64(RDI, out, RAX)
			resSlot++
		}
		out += abiValSize(rt)
	}
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len() + 3
	a.AddRsp(0) // undo the frame; imm32 patched after body
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnGPWrites)
	}
}

func abiValOff(ts []wasm.ValType, idx int) int32 {
	off := int32(0)
	for i := 0; i < idx; i++ {
		off += abiValSize(ts[i])
	}
	return off
}

func abiValSize(t wasm.ValType) int32 {
	if wasm.EqualValType(t, wasm.V128) {
		return 16
	}
	return 8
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

// ehFrameShape sizes one function's exception records from its body. Modules
// built without body bytes keep the historical fixed reservation.
func ehFrameShape(sc *scratch, body []byte) (shared.EHFrameShape, error) {
	if len(body) == 0 {
		return shared.EHFrameShape{TryRecords: legacyEHTryRecords, RootRecords: legacyEHRootRecords}, nil
	}
	return shared.ScanEHFrameShape(&sc.classifier, body)
}

// WAGO_FINALIZE=0 retains the pre-finalizer path as a rollout oracle. The
// identity finalizer changes no bytes; it establishes one owner for every
// function-relative metadata offset before AMD64 relaxation can shrink code.
var nativeFinalizerEnabled = true

// WAGO_COMPACT=1 forces bounded shrinking for measurement and rollout checks.
// CompileOptions.CompactNative selects the same path for an individual
// compilation; WAGO_COMPACT=0 disables it globally as a rollback oracle.
var nativeCompactionEnabled = false
var nativeCompactionDisabled = false
var loopCompactionEnabled = true
var jumpTableCompactionEnabled = true
var jumpTableBranchRelaxationRoundsOverride = func() int {
	switch os.Getenv("WAGO_AMD64_JUMP_TABLE_RELAX") {
	case "0":
		return 0
	case "1":
		return 1
	case "2":
		return 2
	case "4":
		return 4
	case "8":
		return 8
	default:
		return -1
	}
}()
var jumpTableBranchRelaxationBudgetOverride = func() int {
	switch os.Getenv("WAGO_AMD64_JUMP_TABLE_RELAX_BUDGET") {
	case "32":
		return 32
	case "64":
		return 64
	case "128":
		return 128
	case "255":
		return shared.MaxWideOffsetMapDeletions
	default:
		return -1
	}
}()
var loopCompactionByteLimitOverride = func() int {
	if os.Getenv("WAGO_AMD64_LOOP_COMPACTION_LIMIT") == "16K" {
		return 16 << 10
	}
	return 0
}()
var finalizerRel32SiteLimitOverride = func() int {
	switch os.Getenv("WAGO_AMD64_FINALIZER_REL32_SITES") {
	case "256":
		return 256
	case "1024":
		return 1024
	case "1280":
		return 1280
	case "1536":
		return 1536
	case "2048":
		return 2048
	default:
		return 0
	}
}()
var partialHoleCompactionEnabled = true

// WAGO_FINALIZER_DELETIONS selects an older bounded compaction policy for
// exact rollout comparisons. It can only lower the immutable policy limit.
var finalizerDeletionLimitOverride = func() int {
	switch os.Getenv("WAGO_FINALIZER_DELETIONS") {
	case "8":
		return 8
	case "16":
		return 16
	case "32":
		return 32
	case "48":
		return 48
	case "64":
		return 64
	case "128":
		return 128
	default:
		return 0
	}
}()

func compactNativePolicy(policy CodegenPolicy) bool {
	return !nativeCompactionDisabled && (nativeCompactionEnabled || policy.CompactNative)
}

func (f *zT1Body) compactNative() bool { return !f.coldLarge && compactNativePolicy(f.policy) }

func (f *zT1Body) finalizerDeletionLimit() int {
	limit := int(f.policy.MaxFinalizerDeletions)
	if limit == 0 {
		limit = 8
	}
	if finalizerDeletionLimitOverride != 0 && limit > finalizerDeletionLimitOverride {
		limit = finalizerDeletionLimitOverride
	}
	return min(limit, shared.MaxWideOffsetMapDeletions)
}

func (f *zT1Body) finalizerRelaxIterationLimit() int {
	limit := int(f.policy.MaxRelaxIterations)
	if limit == 0 {
		limit = 8
	}
	return min(limit, shared.MaxWideOffsetMapDeletions)
}

const maxAMD64FinalizerRel32Sites = 2048
const maxAMD64LoopCompactionBytes = 64 << 10
const maxAMD64LocalRefSites = shared.MaxWideOffsetMapDeletions

func finalizerRel32Limit(policy CodegenPolicy) int {
	limit := int(policy.MaxRel32Sites)
	if limit == 0 {
		limit = 256
	}
	if finalizerRel32SiteLimitOverride != 0 {
		limit = finalizerRel32SiteLimitOverride
	}
	return min(limit, maxAMD64FinalizerRel32Sites)
}

func loopCompactionLimit(policy CodegenPolicy) int {
	limit := int(policy.MaxLoopCompactionBytes)
	if limit == 0 {
		limit = 16 << 10
	}
	if loopCompactionByteLimitOverride != 0 && limit > loopCompactionByteLimitOverride {
		limit = loopCompactionByteLimitOverride
	}
	return min(limit, maxAMD64LoopCompactionBytes)
}

func (f *zT1Body) loopCompactionAdmitted() bool {
	return !f.hasLoop || loopCompactionEnabled && len(f.a.B) <= loopCompactionLimit(f.policy)
}

func (f *zT1Body) jumpTableBranchRelaxationIterations() int {
	limit := int(f.policy.MaxJumpTableRelaxIters)
	if jumpTableBranchRelaxationRoundsOverride >= 0 {
		limit = jumpTableBranchRelaxationRoundsOverride
	}
	return min(limit, f.finalizerRelaxIterationLimit())
}

func (f *zT1Body) jumpTableBranchRelaxationLimit() int {
	limit := int(f.policy.MaxJumpTableBranches)
	if jumpTableBranchRelaxationBudgetOverride >= 0 {
		limit = jumpTableBranchRelaxationBudgetOverride
	}
	return min(limit, shared.MaxWideOffsetMapDeletions)
}

// threadJumpTables rewrites br_table jump-table delta entries that target pure
// unconditional JMP (0xE9 rel32 / 0xEB rel8) trampolines so indirect JMP lands
// directly at the final case target, eliminating the second branch on dispatch.
func (f *zT1Body) threadJumpTables() {
	if f.coldLarge {
		return
	}
	sc := f.scratchState()
	if len(sc.jumpTableFragments) == 0 || sc.fragmentOverflow {
		return
	}
	b := f.a.B
	n := len(b)
	inTable := func(off int) bool {
		for _, frag := range sc.jumpTableFragments {
			if off >= int(frag.start) && off < int(frag.end) {
				return true
			}
		}
		return false
	}
	for _, frag := range sc.jumpTableFragments {
		if frag.kind != jumpTableFragmentDeltas {
			continue
		}
		start, end := int(frag.start), int(frag.end)
		if start < 0 || end > n || start >= end || (end-start)&3 != 0 {
			continue
		}
		for pos := start; pos+4 <= end; pos += 4 {
			off := int(int32(binary.LittleEndian.Uint32(b[pos:])))
			target := start + off
			cur := target
			for hop := 0; hop < 8 && cur >= 0 && cur < n && !inTable(cur); hop++ {
				var next int
				if b[cur] == 0xE9 && cur+5 <= n {
					rel := int(int32(binary.LittleEndian.Uint32(b[cur+1:])))
					next = cur + 5 + rel
				} else if b[cur] == 0xEB && cur+2 <= n {
					rel := int(int8(b[cur+1]))
					next = cur + 2 + rel
				} else {
					break
				}
				if next < 0 || next >= n || next == cur || inTable(next) {
					break
				}
				cur = next
			}
			if cur != target {
				delta := int64(cur - start)
				if delta >= -(1<<31) && delta < 1<<31 {
					binary.LittleEndian.PutUint32(b[pos:], uint32(int32(delta)))
					f.stats.peep("br-table-direct-target")
				}
			}
		}
	}
}

func (f *zT1Body) finalizeNativeCode(internalOff int) (int, error) {
	f.threadJumpTables()
	if profileEnabled {
		if err := f.collectProfileAdapterUnwind(); err != nil {
			return 0, err
		}
		if err := f.collectProfileUnwind(internalOff); err != nil {
			return 0, err
		}
	}
	if !nativeFinalizerEnabled {
		if err := f.resolveSelfEntryAdvance(internalOff, f.selfEntryAfterPoll); err != nil {
			return 0, err
		}
		return internalOff, nil
	}
	if f.scratchState().fragmentOverflow {
		return 0, fmt.Errorf("amd64 finalizer: jump-table fragment exceeds 32-bit function domain")
	}
	oldLen := len(f.a.B)
	if !profileEnabled && !f.compactNative() && uint64(oldLen) <= uint64(^uint32(0)) {
		if f.selfEntryAfterPoll != 0 {
			if err := f.resolveSelfEntryAdvance(internalOff, f.selfEntryAfterPoll); err != nil {
				return 0, err
			}
		}
		return internalOff, nil
	}
	result, frameDeleted, holeDeleted, err := f.finalizeFrameAdjustments()
	if err != nil {
		return 0, err
	}
	f.a.B = result.Code
	if profileEnabled && f.stats != nil && len(f.stats.AdapterUnwind) != 0 {
		mapped, err := shared.RemapNativeUnwind(f.stats.AdapterUnwind, result.Offsets)
		if err != nil {
			return 0, err
		}
		f.stats.AdapterUnwind = mapped
	}
	if profileEnabled && f.stats != nil && f.stats.RecordUnwind {
		mapped, err := shared.RemapNativeUnwind(f.stats.UnwindRanges, result.Offsets)
		if err != nil {
			return 0, err
		}
		f.stats.UnwindRanges = mapped
		start, _, ok := result.Offsets.MapRange(internalOff, internalOff)
		if !ok {
			return 0, fmt.Errorf("invalid unwind internal entry")
		}
		f.stats.UnwindInternalOffset = start
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		sites, err := shared.RemapNativeCodeSites(f.stats.CodeSites, result.Offsets)
		if err != nil {
			return 0, err
		}
		f.stats.CodeSites = sites
		mapped, err := shared.RemapNativeSources(f.stats.SourceRanges, result.Offsets)
		if err != nil {
			return 0, err
		}
		f.stats.SourceRanges = mapped
		start, _, ok := result.Offsets.MapRange(internalOff, internalOff)
		if !ok {
			return 0, fmt.Errorf("invalid profile internal entry")
		}
		f.stats.SourceInternalOffset = start
	}
	if len(result.Code) == oldLen && internalOff == 0 && len(f.relocs) == 0 && f.adapterReturnOff == 0 && f.trapBodyEnd == 0 && f.gcFrameRoots == nil {
		// The common tiny internal leaf has no function-relative metadata to
		// remap. FinalizeIdentity has still validated the emitted image; avoid a
		// redundant map call for every such function in many-function modules.
		return 0, nil
	}

	internalOff, err = mapAMD64FinalOffset(result.Offsets, internalOff, len(result.Code), "internal entry")
	if err != nil {
		return 0, err
	}
	if f.selfEntryAfterPoll != 0 {
		after, err := mapAMD64FinalOffset(result.Offsets, f.selfEntryAfterPoll, len(result.Code), "recursive entry")
		if err != nil {
			return 0, err
		}
		if err := f.resolveSelfEntryAdvance(internalOff, after); err != nil {
			return 0, err
		}
	}
	for i := range f.relocs {
		mapped, err := mapAMD64FinalOffset(result.Offsets, int(f.relocs[i].at), len(result.Code), "call relocation")
		if err != nil {
			return 0, err
		}
		if uint64(mapped) >= uint64(invalidCallRelocField) {
			return 0, fmt.Errorf("amd64 finalizer: call relocation offset %#x exceeds compact domain", mapped)
		}
		f.relocs[i].at = uint32(mapped)
	}
	if len(f.literalWords) != 0 {
		keyCount := int(f.literalWords[0])
		for i := 1 + 3*keyCount; i < len(f.literalWords); i++ {
			encoded := f.literalWords[i]
			mapped, err := mapAMD64FinalOffset(result.Offsets, int(uint32(encoded>>32)), len(result.Code), "literal relocation")
			if err != nil {
				return 0, err
			}
			f.literalWords[i] = uint64(uint32(mapped))<<32 | uint64(uint32(encoded))
		}
	}
	if f.adapterReturnOff != 0 {
		mapped, err := mapAMD64FinalOffset(result.Offsets, f.adapterReturnOff, len(result.Code), "adapter return")
		if err != nil {
			return 0, err
		}
		f.adapterReturnOff = mapped
	}
	if f.trapBodyEnd > f.trapBodyOff {
		mappedOff, err := mapAMD64FinalOffset(result.Offsets, f.trapBodyOff, len(result.Code), "trap body start")
		if err != nil {
			return 0, err
		}
		mappedEnd, err := mapAMD64FinalOffset(result.Offsets, f.trapBodyEnd, len(result.Code), "trap body end")
		if err != nil {
			return 0, err
		}
		f.trapBodyOff, f.trapBodyEnd = mappedOff, mappedEnd
	}
	if plan := f.gcFrameRoots; plan != nil {
		if plan.AdapterReturnOffset != 0 {
			mapped, err := mapAMD64FinalOffset(result.Offsets, int(plan.AdapterReturnOffset), len(result.Code), "GC adapter return")
			if err != nil {
				return 0, err
			}
			plan.AdapterReturnOffset = uint32(mapped)
		}
		var callsiteErr error
		if !plan.VisitCallsites(func(_ int, callsite shared.GCFrameCallsite) bool {
			var mapped int
			mapped, callsiteErr = mapAMD64FinalOffset(result.Offsets, int(callsite.ReturnOffset()), len(result.Code), "GC call return")
			if callsiteErr != nil {
				return false
			}
			callsite.SetReturnOffset(uint32(mapped))
			return true
		}) {
			if callsiteErr != nil {
				return 0, callsiteErr
			}
			return 0, fmt.Errorf("amd64: malformed GC callsite stream")
		}
	}
	if frameDeleted != 0 && (diagnosticsEnabled && f.stats != nil) {
		f.stats.NativeSize.FrameAdjustmentBytes -= frameDeleted
		f.stats.NativeSize.DeadFrameReservationBytes = 0
	}
	if holeDeleted != 0 && (diagnosticsEnabled && f.stats != nil) {
		f.stats.NativeSize.BranchFoldHoleBytes -= holeDeleted
	}
	return internalOff, nil
}

type amd64FinalizeResult struct {
	Code    []byte
	Offsets *shared.WideOffsetMap
}

func (f *zT1Body) finalizeFrameAdjustments() (amd64FinalizeResult, int, int, error) {
	if !f.compactNative() {
		return f.finalizerIdentity("")
	}
	if f.hasLoop && !loopCompactionEnabled {
		return f.finalizerIdentity("loop-disabled")
	}
	if f.hasLoop && len(f.a.B) > loopCompactionLimit(f.policy) {
		return f.finalizerIdentity("loop-function-size")
	}
	if f.hasJumpTableData && !jumpTableCompactionEnabled {
		return f.finalizerIdentity("jump-table-disabled")
	}
	if len(f.customInstructions) != 0 {
		return f.finalizerIdentity("plugin-fragment")
	}
	if f.a.Rel32Overflow {
		return f.finalizerIdentity("rel32-overflow")
	}
	return f.finalizeCompactFrameAdjustments()
}

func (f *zT1Body) finalizerIdentity(reason string) (amd64FinalizeResult, int, int, error) {
	if reason != "" {
		f.stats.setFinalizerFallback(reason)
	}
	offsets := &f.scratchState().offsetMap
	if err := offsets.Reset(len(f.a.B), nil); err != nil {
		return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: %w", err)
	}
	return amd64FinalizeResult{Code: f.a.B, Offsets: offsets}, 0, 0, nil
}

func (f *zT1Body) finalizeCompactFrameAdjustments() (amd64FinalizeResult, int, int, error) {
	frameSize := f.frameSize()
	compactFrame := frameSize <= 127
	for i := range f.a.Rel32Sites {
		f.a.Rel32Sites[i].SetShort(false)
	}

	var storage [shared.MaxWideOffsetMapDeletions]shared.DeletedRange
	deletions := storage[:0:f.finalizerDeletionLimit()]
	frameSites := 0
	if compactFrame {
		frameSites = len(f.sc.tailFrameSites) + 2
	}
	if frameSites > cap(deletions) {
		return f.finalizerIdentity("frame-site-budget")
	}
	holeBudget := cap(deletions) - frameSites
	holeSites := 0
	for _, over := range f.sc.brFoldSites {
		if over >= 0 && over+9 <= len(f.a.B) &&
			bytes.Equal(f.a.B[over+4:over+9], []byte{0x0f, 0x1f, 0x44, 0x00, 0x00}) {
			holeSites++
		}
	}
	if !partialHoleCompactionEnabled && holeSites > holeBudget {
		return f.finalizerIdentity("dead-hole-budget")
	}
	holeDeleted := 0
	frameDeleted := 0
	for _, over := range f.sc.brFoldSites {
		if holeBudget == 0 {
			break
		}
		if over >= 0 && over+9 <= len(f.a.B) &&
			bytes.Equal(f.a.B[over+4:over+9], []byte{0x0f, 0x1f, 0x44, 0x00, 0x00}) {
			deletions = append(deletions, shared.DeletedRange{Off: uint32(over + 4), Len: 5})
			holeDeleted += 5
			holeBudget--
		}
	}
	localBudget := cap(deletions) - len(deletions) - frameSites
	if localBudget > 0 && f.packLocalSlots(localBudget) != 0 {
		for _, site := range f.a.LocalRefs.Sites {
			local := int(site.Local)
			if local < 0 || local >= len(f.localSlot) {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid local reference identity %d", site.Local)
			}
			newDisp := f.localOff(local)
			if newDisp == site.OldDisp {
				continue
			}
			modRMOff, dispOff := int(site.ModRMOff), int(site.DispOff)
			if modRMOff < 0 || modRMOff >= len(f.a.B) || dispOff < 0 || dispOff+4 > len(f.a.B) ||
				f.a.B[modRMOff]&0xc0 != 0x80 || int32(binary.LittleEndian.Uint32(f.a.B[dispOff:])) != site.OldDisp ||
				newDisp < 0 || newDisp > 127 {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid local disp32 site %d/%d (%d -> %d)", modRMOff, dispOff, site.OldDisp, newDisp)
			}
			deletion := shared.DeletedRange{Off: uint32(dispOff + 1), Len: 3}
			f.a.B[modRMOff] = f.a.B[modRMOff]&0x3f | 0x40
			f.a.B[dispOff] = byte(newDisp)
			if newDisp == 0 {
				f.a.B[modRMOff] &= 0x3f
				deletion = shared.DeletedRange{Off: uint32(dispOff), Len: 4}
			}
			deletions = append(deletions, deletion)
			if s := f.stats; s != nil {
				s.Encoding.MemoryDisp32--
				s.Encoding.FrameDisp32--
				s.Encoding.LocalDisp32--
				if newDisp == 0 {
					s.Encoding.MemoryDisp0++
					s.Encoding.FrameDisp0++
					s.Encoding.LocalDisp0++
				} else {
					s.Encoding.MemoryDisp8++
					s.Encoding.FrameDisp8++
					s.Encoding.LocalDisp8++
				}
			}
		}
	}
	addFrameSite := func(site int, opcode byte) error {
		if site < 3 || site+4 > len(f.a.B) || f.a.B[site-3] != 0x48 ||
			f.a.B[site-2] != 0x81 || f.a.B[site-1] != opcode ||
			binary.LittleEndian.Uint32(f.a.B[site:]) != uint32(frameSize) {
			return fmt.Errorf("amd64 finalizer: invalid frame-adjustment site %d", site)
		}
		if frameSize == 0 {
			deletions = append(deletions, shared.DeletedRange{Off: uint32(site - 3), Len: 7})
			frameDeleted += 7
			return nil
		}
		// 48 81 /digit imm32 -> 48 83 /digit imm8. The low immediate byte is
		// already correct; delete only the trailing three bytes.
		f.a.B[site-2] = 0x83
		deletions = append(deletions, shared.DeletedRange{Off: uint32(site + 1), Len: 3})
		frameDeleted += 3
		return nil
	}
	if compactFrame {
		if err := addFrameSite(f.subRspAt, 0xec); err != nil {
			return amd64FinalizeResult{}, 0, 0, err
		}
		for _, site := range f.sc.tailFrameSites {
			if err := addFrameSite(site, 0xc4); err != nil {
				return amd64FinalizeResult{}, 0, 0, err
			}
		}
		if err := addFrameSite(f.addRspAt, 0xc4); err != nil {
			return amd64FinalizeResult{}, 0, 0, err
		}
	}

	sortDeletions := func(ranges []shared.DeletedRange) {
		for i := 1; i < len(ranges); i++ {
			value := ranges[i]
			j := i
			for j > 0 && ranges[j-1].Off > value.Off {
				ranges[j] = ranges[j-1]
				j--
			}
			ranges[j] = value
		}
	}
	sortDeletions(deletions)
	var deletionPrefix [shared.MaxWideOffsetMapDeletions]uint32
	rebuildDeletionPrefix := func(start int) {
		deleted := uint32(0)
		if start > 0 {
			deleted = deletionPrefix[start-1]
		}
		for i := start; i < len(deletions); i++ {
			deleted += deletions[i].Len
			deletionPrefix[i] = deleted
		}
	}
	rebuildDeletionPrefix(0)
	mapCurrent := func(off int) (int, bool) {
		lo, hi := 0, len(deletions)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if int(deletions[mid].Off) <= off {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		i := lo - 1
		if i < 0 {
			return off, true
		}
		deletion := deletions[i]
		start := int(deletion.Off)
		end := start + int(deletion.Len)
		if off > start && off < end {
			return 0, false
		}
		deleted := deletionPrefix[i]
		if off == start {
			deleted -= deletion.Len
		}
		return off - int(deleted), true
	}
	mapWithExtra := func(off int, extra shared.DeletedRange) (int, bool) {
		mapped, ok := mapCurrent(off)
		if !ok {
			return 0, false
		}
		start := int(extra.Off)
		end := start + int(extra.Len)
		if off > start && off < end {
			return 0, false
		}
		if off >= end {
			mapped -= int(extra.Len)
		}
		return mapped, true
	}
	insertDeletion := func(deletion shared.DeletedRange) bool {
		if len(deletions) == cap(deletions) {
			return false
		}
		at := len(deletions)
		for i, existing := range deletions {
			if deletion.Off < existing.Off {
				at = i
				break
			}
		}
		end := deletion.Off + deletion.Len
		if at > 0 {
			previous := deletions[at-1]
			if previous.Off+previous.Len > deletion.Off {
				return false
			}
		}
		if at < len(deletions) && end > deletions[at].Off {
			return false
		}
		deletions = append(deletions, shared.DeletedRange{})
		copy(deletions[at+1:], deletions[at:])
		deletions[at] = deletion
		rebuildDeletionPrefix(at)
		return true
	}

	// Branch relaxation consumes the same fixed deletion budget as frames and
	// dead holes. Each admitted site changes only long -> short; reconsidering
	// rejected sites after every round finds cascades while bounding work by the
	// eight-range offset map.
	rel32Target := func(site encoderamd64.Rel32Site) (int, bool) {
		at := site.At()
		if at < 0 || at+4 > len(f.a.B) {
			return 0, false
		}
		target := at + 4 + int(int32(binary.LittleEndian.Uint32(f.a.B[at:])))
		return target, target >= 0 && target <= len(f.a.B)
	}
	branchForm := func(site encoderamd64.Rel32Site) (start, shortLen int, deletion shared.DeletedRange, ok bool) {
		at := site.At()
		switch site.Kind() {
		case encoderamd64.Rel32Jmp:
			if at < 1 || at+4 > len(f.a.B) || f.a.B[at-1] != 0xe9 {
				return 0, 0, shared.DeletedRange{}, false
			}
			return at - 1, 2, shared.DeletedRange{Off: uint32(at + 1), Len: 3}, true
		case encoderamd64.Rel32Jcc:
			if at < 2 || at+4 > len(f.a.B) || f.a.B[at-2] != 0x0f || f.a.B[at-1]&0xf0 != 0x80 {
				return 0, 0, shared.DeletedRange{}, false
			}
			return at - 2, 2, shared.DeletedRange{Off: uint32(at), Len: 4}, true
		default:
			return 0, 0, shared.DeletedRange{}, false
		}
	}
	// Exact recorded JMP/Jcc sites need no disassembly pass. Calls are Rel32Other
	// and retain their return-address side effect.
	var deletedBranches [(maxAMD64FinalizerRel32Sites + 63) / 64]uint64
	// Compact target-ID tables address a fixed-width rel32 jump vector, and the
	// large switch functions admitted by explicit fragments made full branch
	// relaxation exceed the compact compile-time gate. Keep every branch in a jump-
	// table function at its emitted width while still remapping it around frame
	// and dead-hole deletions.
	jumpTableRelaxIterations := f.jumpTableBranchRelaxationIterations()
	if !f.hasJumpTableData || jumpTableRelaxIterations != 0 {
		branchBudget := cap(deletions) - len(deletions)
		if limit := f.jumpTableBranchRelaxationLimit(); f.hasJumpTableData && limit < branchBudget {
			branchBudget = limit
		}
		branchDeleted := 0
		for i, site := range f.a.Rel32Sites {
			if branchDeleted == branchBudget {
				break
			}
			start, _, _, ok := branchForm(site)
			if !ok {
				continue
			}
			target, okTarget := rel32Target(site)
			longLen := site.At() + 4 - start
			if !okTarget || target != site.At()+4 {
				continue
			}
			if !insertDeletion(shared.DeletedRange{Off: uint32(start), Len: uint32(longLen)}) {
				continue
			}
			deletedBranches[i>>6] |= uint64(1) << uint(i&63)
			branchDeleted++
		}
		relaxIterations := f.finalizerRelaxIterationLimit()
		if f.hasJumpTableData && jumpTableRelaxIterations < relaxIterations {
			relaxIterations = jumpTableRelaxIterations
		}
		for round := 0; round < relaxIterations && len(deletions) < cap(deletions) && branchDeleted < branchBudget; round++ {
			changed := false
			for i := range f.a.Rel32Sites {
				site := &f.a.Rel32Sites[i]
				if deletedBranches[i>>6]&(uint64(1)<<uint(i&63)) != 0 || site.Short() || len(deletions) == cap(deletions) || branchDeleted == branchBudget {
					continue
				}
				start, shortLen, deletion, ok := branchForm(*site)
				if !ok {
					continue
				}
				target, okTarget := rel32Target(*site)
				if !okTarget {
					continue
				}
				mappedStart, okStart := mapWithExtra(start, deletion)
				mappedTarget, okTarget := mapWithExtra(target, deletion)
				disp := mappedTarget - (mappedStart + shortLen)
				if !okStart || !okTarget || disp < -128 || disp > 127 {
					continue
				}
				if !insertDeletion(deletion) {
					continue
				}
				site.SetShort(true)
				branchDeleted++
				changed = true
			}
			if !changed {
				break
			}
		}
	}
	offsets := &f.scratchState().offsetMap
	if err := offsets.Reset(len(f.a.B), deletions); err != nil {
		return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: %w", err)
	}
	// Jump-table data has an explicit fragment owner. Compact target-ID bytes are
	// opaque and move unchanged; signed i32 entries are relative to the table
	// base and must follow both the base and their code targets.
	for _, fragment := range f.sc.jumpTableFragments {
		start, end := int(fragment.start), int(fragment.end)
		if end < start || end > len(f.a.B) {
			return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid jump-table fragment [%d,%d)", fragment.start, fragment.end)
		}
		for _, deletion := range deletions {
			deletionStart := int(deletion.Off)
			deletionEnd := deletionStart + int(deletion.Len)
			if deletionStart < end && start < deletionEnd {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: deletion [%d,%d) intersects jump-table fragment [%d,%d)", deletionStart, deletionEnd, fragment.start, fragment.end)
			}
		}
		newBase, baseOK := offsets.Map(start)
		newEnd, endOK := offsets.Map(end)
		if !baseOK || !endOK || newEnd-newBase != end-start {
			return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: jump-table fragment [%d,%d) does not map intact", fragment.start, fragment.end)
		}
		switch fragment.kind {
		case jumpTableFragmentIDs:
			continue
		case jumpTableFragmentDeltas:
			if (end-start)&3 != 0 {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: unaligned jump-table fragment [%d,%d)", fragment.start, fragment.end)
			}
			for at := start; at < end; at += 4 {
				oldTarget := start + int(int32(binary.LittleEndian.Uint32(f.a.B[at:])))
				newTarget, targetOK := offsets.Map(oldTarget)
				if !targetOK {
					return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: jump-table target %d intersects deleted code", oldTarget)
				}
				delta := int64(newTarget - newBase)
				if delta < -(1<<31) || delta >= 1<<31 {
					return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: jump-table delta %d exceeds i32", delta)
				}
				binary.LittleEndian.PutUint32(f.a.B[at:], uint32(int32(delta)))
			}
		default:
			return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: unknown jump-table fragment kind %d", fragment.kind)
		}
	}
	// Patch maximal-encoding source fields with their final displacements before
	// the left-to-right copy. Exact recorded fields supply their old targets; no
	// finalized instruction stream is decoded.
	for i, site := range f.a.Rel32Sites {
		if deletedBranches[i>>6]&(uint64(1)<<uint(i&63)) != 0 {
			continue
		}
		targetOld, okTargetOld := rel32Target(site)
		if !okTargetOld {
			return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid rel32 target at %d", site.At())
		}
		target, okTarget := offsets.Map(targetOld)
		if site.Short() {
			start, shortLen := site.At()-1, 2
			if site.Kind() == encoderamd64.Rel32Jcc {
				start = site.At() - 2
			}
			at, okAt := offsets.Map(start)
			if !okAt || !okTarget || at < 0 || at+shortLen > offsets.FinalLen() || target < 0 || target > offsets.FinalLen() {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid rel8 remap %d -> %d", site.At(), targetOld)
			}
			disp := target - (at + shortLen)
			if disp < -128 || disp > 127 {
				return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: rel8 overflow %d -> %d", site.At(), targetOld)
			}
			if site.Kind() == encoderamd64.Rel32Jmp {
				f.a.B[start] = 0xeb
			} else {
				f.a.B[start] = 0x70 | (f.a.B[start+1] & 0x0f)
			}
			f.a.B[start+1] = byte(int8(disp))
			continue
		}
		atOld := site.At()
		at, okAt := offsets.Map(atOld)
		if !okAt || !okTarget || at < 0 || at+4 > offsets.FinalLen() || target < 0 || target > offsets.FinalLen() {
			return amd64FinalizeResult{}, 0, 0, fmt.Errorf("amd64 finalizer: invalid rel32 remap %d -> %d", atOld, targetOld)
		}
		binary.LittleEndian.PutUint32(f.a.B[atOld:], uint32(int32(target-(at+4))))
	}
	src, dst := 0, 0
	for _, deletion := range deletions {
		off := int(deletion.Off)
		copy(f.a.B[dst:], f.a.B[src:off])
		dst += off - src
		src = off + int(deletion.Len)
	}
	copy(f.a.B[dst:], f.a.B[src:])
	code := f.a.B[:offsets.FinalLen()]
	if holeDeleted < holeSites*5 {
		f.stats.setFinalizerFallback("dead-hole-budget-partial")
	}
	return amd64FinalizeResult{Code: code, Offsets: offsets}, frameDeleted, holeDeleted, nil
}

func mapAMD64FinalOffset(offsets *shared.WideOffsetMap, old, codeLen int, kind string) (int, error) {
	mapped, ok := offsets.Map(old)
	if !ok || mapped < 0 || mapped > codeLen {
		return 0, fmt.Errorf("amd64 finalizer: invalid %s offset %d", kind, old)
	}
	return mapped, nil
}

func (f *zT1Body) resolveSelfEntryAdvance(internalOff, afterPoll int) error {
	if f.selfEntryAfterPoll == 0 {
		return nil
	}
	advance := afterPoll - internalOff
	if advance < 1 || advance > 255 {
		return fmt.Errorf("amd64: invalid recursive entry displacement %d", advance)
	}
	for i := range f.relocs {
		if f.relocs[i].entryAdvance != 0 {
			f.relocs[i].entryAdvance = uint8(advance)
		}
	}
	return nil
}

// Optional compilation scratch must not grow without a fixed byte budget.
const maxModuleTypeCacheBytes = 1 << 20

type moduleTypeCache struct {
	funcCount       int
	funcStart       int
	memories        []wasm.MemType
	globals         []wasm.GlobalType
	funcsContiguous bool
	valid           bool
}

func buildModuleTypeCache(m *wasm.Module, bodyBytes int) moduleTypeCache {
	if bodyBytes < minParallelHintBodyBytes {
		return moduleTypeCache{}
	}
	memories, globals := m.MemCount(), m.GlobalCount()
	bytes := uint64(memories)*uint64(unsafe.Sizeof(wasm.MemType{})) +
		uint64(globals)*uint64(unsafe.Sizeof(wasm.GlobalType{}))
	if bytes > maxModuleTypeCacheBytes {
		return moduleTypeCache{}
	}
	c := moduleTypeCache{valid: true, funcsContiguous: true}
	if memories != 0 {
		c.memories = make([]wasm.MemType, memories)
	}
	if globals != 0 {
		c.globals = make([]wasm.GlobalType, globals)
	}
	memAt, globalAt := 0, 0
	// Fill each index space in declaration order in one pass over imports.
	for i := range m.Imports {
		typ := m.Imports[i].Type
		switch typ.Kind {
		case wasm.ExternFunc:
			if c.funcCount == 0 {
				c.funcStart = i
			} else if i != c.funcStart+c.funcCount {
				c.funcsContiguous = false
			}
			c.funcCount++
		case wasm.ExternMem:
			c.memories[memAt] = typ.MemType()
			memAt++
		case wasm.ExternGlobal:
			c.globals[globalAt] = typ.GlobalType()
			globalAt++
		}
	}
	copy(c.memories[memAt:], m.Memories)
	for i := range m.Globals {
		c.globals[globalAt+i] = m.Globals[i].Type
	}
	return c
}

func (f *zT1Fn) memoryType(index uint32) (wasm.MemType, bool) {
	if f.m != nil && len(f.m.Imports) == 0 {
		if uint64(index) >= uint64(len(f.m.Memories)) {
			return wasm.MemType{}, false
		}
		return f.m.Memories[index], true
	}
	if f.sc != nil && f.sc.moduleTypes.valid {
		if int(index) >= len(f.sc.moduleTypes.memories) {
			return wasm.MemType{}, false
		}
		return f.sc.moduleTypes.memories[index], true
	}
	return f.m.MemoryType(index)
}

func (f *zT1Fn) globalType(index uint32) (wasm.GlobalType, bool) {
	if f.m != nil && len(f.m.Imports) == 0 {
		if uint64(index) >= uint64(len(f.m.Globals)) {
			return wasm.GlobalType{}, false
		}
		return f.m.Globals[index].Type, true
	}
	if f.sc != nil && f.sc.moduleTypes.valid {
		if int(index) >= len(f.sc.moduleTypes.globals) {
			return wasm.GlobalType{}, false
		}
		return f.sc.moduleTypes.globals[index], true
	}
	return f.m.GlobalTypeByIndex(index)
}

func (f *zT1Body) importedFunctionCount() int {
	if f.sc != nil && f.sc.moduleTypes.valid {
		return f.sc.moduleTypes.funcCount
	}
	return f.m.ImportedFuncCount()
}

func (f *zT1Body) functionSignature(index uint32) (*wasm.CompType, bool) {
	if f.m != nil && len(f.m.Imports) == 0 {
		return f.m.LocalFuncType(int(index))
	}
	if f.sc != nil && f.sc.moduleTypes.valid {
		c := &f.sc.moduleTypes
		if uint64(index) >= uint64(c.funcCount) {
			return f.m.LocalFuncType(int(uint64(index) - uint64(c.funcCount)))
		}
		if c.funcsContiguous {
			return f.m.ImportFuncType(c.funcStart + int(index))
		}
	}
	return f.m.FuncSignature(index)
}

// wOp is the operation a deferred-action node performs — the backend's internal
// opcode, lowered from a wasm opcode by the driver. Ported from the operation
// taxonomy WARP threads through emitDeferredAction (warp x86_64_backend.cpp);
// kept as a flat Go enum. Extended per phase; Phase 0 needs only the basic ALU
// ops, with the rest reserved for later phases.
type wOp uint8

const (
	opNone wOp = iota

	// Integer binary ALU (commutativity/encoding handled by selectInstr).
	opAdd
	opSub
	opAnd
	opOr
	opXor
	opShl
	opShrU
	opShrS
	opRotl
	opRotr
	opMul
	opDivU
	opDivS
	opRemU
	opRemS

	// Integer unary.
	opClz
	opCtz
	opPopcnt

	// Integer width conversions (unary).
	opWrap   // i32 <- i64 (truncate low 32, zero upper)
	opSExt32 // i64 <- i32 sign-extend (movsxd); also i64.extend32_s
	opZExt32 // i64 <- i32 zero-extend
	opSExt8  // sign-extend low 8  (width from typ)
	opSExt16 // sign-extend low 16 (width from typ)

	// Comparisons (produce a flag/bool).
	opEq
	opNe
	opLtS
	opLtU
	opGtS
	opGtU
	opLeS
	opLeU
	opGeS
	opGeU
	opEqz

	// Floating comparisons, producing an i32 boolean.
	opFEq
	opFNe
	opFLt
	opFGt
	opFLe
	opFGe
)

// aluOps is the set of straight two-operand integer ALU ops selectInstr can fold
// operands for. commutativity is per-op.
func (o wOp) commutative() bool {
	switch o {
	case opAdd, opAnd, opOr, opXor, opMul, opEq, opNe:
		return true
	}
	return false
}

// Operation categories: each deferred op is condensed by one of the emit paths
// (binary-ALU, shift, compare, unary, div/rem), dispatched from condense().

func isBinALU(o wOp) bool {
	switch o {
	case opAdd, opSub, opAnd, opOr, opXor, opMul:
		return true
	}
	return false
}

func isShift(o wOp) bool {
	switch o {
	case opShl, opShrU, opShrS, opRotl, opRotr:
		return true
	}
	return false
}

func isCompare(o wOp) bool {
	switch o {
	case opEq, opNe, opLtS, opLtU, opGtS, opGtU, opLeS, opLeU, opGeS, opGeU:
		return true
	}
	return false
}

func isUnary(o wOp) bool {
	switch o {
	case opClz, opCtz, opPopcnt:
		return true
	}
	return false
}

func isConvert(o wOp) bool {
	switch o {
	case opWrap, opSExt32, opZExt32:
		return true
	case opSExt8, opSExt16:
		return buildfeatures.SignExtensionOps != 0
	}
	return false
}

func isDivRem(o wOp) bool {
	switch o {
	case opDivU, opDivS, opRemU, opRemS:
		return true
	}
	return false
}

// shiftDigit is the /digit ModRM extension selecting the x86 shift/rotate variant.
func shiftDigit(o wOp) byte {
	switch o {
	case opShl:
		return 4 // shl
	case opShrU:
		return 5 // shr (logical)
	case opShrS:
		return 7 // sar (arithmetic)
	case opRotl:
		return 0 // rol
	case opRotr:
		return 1 // ror
	}
	panic("amd64: not a shift op")
}

// condOf maps a compare op to its x86 condition code.
func condOf(o wOp) Cond {
	switch o {
	case opEq:
		return condE
	case opNe:
		return condNE
	case opLtS:
		return condL
	case opLtU:
		return condB
	case opGtS:
		return condG
	case opGtU:
		return condA
	case opLeS:
		return condLE
	case opLeU:
		return condBE
	case opGeS:
		return condGE
	case opGeU:
		return condAE
	}
	panic("amd64: not a compare op")
}

func isFloatCompare(o wOp) bool { return o >= opFEq && o <= opFGe }
