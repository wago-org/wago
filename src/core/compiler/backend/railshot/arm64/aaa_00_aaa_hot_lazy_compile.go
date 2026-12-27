// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// LazyCompiler implements Railshot v2's per-function / reachable-subset lazy
// compilation on top of off-heap Arena A (reclaimable scratch) and Arena B
// (contiguous MAP_JIT incremental executable slab).
type LazyCompiler struct {
	// Immutable module and codegen configuration.
	m               *wasm.Module
	numFuncs        int
	totalBodyBytes  int
	opts            CompileOptions
	policy          CodegenPolicy
	analysis        *wasm.ValidatedModuleAnalysis
	immutableTable  immutableTableHint
	importedFuncs   int
	nGlobals        int
	guardMode       bool
	boundsFacts     bool
	taskDirectCalls bool
	calleeSavedGP   regMask
	calleeSavedFP   regMask

	// Arena B: contiguous incremental MAP_JIT executable slab.
	jitArena *coreruntime.JITArena

	// Lock-free publication state read by invocation fast paths.
	compiled          []atomic.Uint32
	compiledCount     atomic.Int32
	requiresLSE       atomic.Bool
	usedARM64Features atomic.Uint32

	// Mutex-guarded compilation, reachability, and batch-analysis state.
	mu                   sync.Mutex
	modGlobals           []moduleGlobalPin
	privateGlobalOwner   []int32
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int
	modGlobalsReady      bool
	compact              compactLazyCode
	entry                []int
	internalEntry        []int
	hostAdapters         []bool
	hostAdaptersReady    bool
	calleeHints          []funcHints
	calleeHintsReady     []bool
	calleeClobbers       []calleeClobberSummary
	funcWave             []uint32
	nextBatchWave        uint32
	tableTargetsQueued   bool
	classifierReady      bool
	classifier           wasm.ModuleInstructionClassifier
	moduleTypesReady     bool
	moduleTypes          moduleTypeCache
	gcHelperUses         uint64
	atomicHelperUses     uint8
	directPrepared       []uint64
	directPreparedLight  []uint64
	directPreparedBound  []uint64
	boundedSafe          []uint64
	boundedWork          []uint16
	boundedDepth         []uint8
	closed               bool
}

var lazyScratchPool struct {
	mu    sync.Mutex
	arena *coreruntime.ScratchArena
}

func acquireLazyScratchArena() *coreruntime.ScratchArena {
	lazyScratchPool.mu.Lock()
	a := lazyScratchPool.arena
	lazyScratchPool.arena = nil
	lazyScratchPool.mu.Unlock()
	if a != nil {
		a.Reset()
		return a
	}
	a, _ = coreruntime.NewScratchArena(4 << 20)
	return a
}

func releaseLazyScratchArena(a *coreruntime.ScratchArena) {
	if a == nil {
		return
	}
	if a.HighWater() >= 16<<10 {
		a.Reclaim()
	} else {
		a.Reset()
	}
	lazyScratchPool.mu.Lock()
	if lazyScratchPool.arena == nil {
		lazyScratchPool.arena = a
		lazyScratchPool.mu.Unlock()
		return
	}
	lazyScratchPool.mu.Unlock()
	_ = a.Close()
}

// NewLazyCompiler initializes a lazy ARM64 compiler for a validated module.
// Zero machine code is emitted and zero RX pages are faulted.
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	return NewLazyCompilerWithEntries(m, opts, analysis, nil, nil)
}

// NewLazyCompilerWithEntries initializes a lazy ARM64 compiler using pre-allocated
// entry and internalEntry slices when provided.
func NewLazyCompilerWithEntries(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis, entry, internalEntry []int) (*LazyCompiler, error) {
	if !opts.ARM64FeaturesSet {
		opts.ARM64Features = shared.ARM64HostFeatures()
	}
	if opts.ARM64Features&^shared.ARM64KnownFeatures != 0 {
		return nil, fmt.Errorf("arm64: unknown CPU feature mask %#x", opts.ARM64Features)
	}
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	if opts.SyncHostSlots < coreruntime.MaxHostArity || opts.SyncHostSlots > coreruntime.MaxSyncHostSlots {
		return nil, fmt.Errorf("arm64: synchronous host slot capacity %d is outside %d..%d", opts.SyncHostSlots, coreruntime.MaxHostArity, coreruntime.MaxSyncHostSlots)
	}
	opts.SyncHostCalls = opts.SyncHostCalls || opts.GCStructHelpers || opts.GCArrayHelpers || moduleUsesSyncHostCalls(m, opts.ImportBindings)

	selection, err := resolveSelection(opts)
	if err != nil {
		return nil, fmt.Errorf("arm64: %w", err)
	}
	policy := shared.DefaultCodegenPolicy(selection)
	if !nativeCompactionDisabled && opts.CompactNative {
		policy = shared.CompactCodegenPolicy(selection)
	}
	if policy.FunctionAlignLog2 < 2 {
		policy.FunctionAlignLog2 = 2
	}
	if policy.InternalAlignLog2 < 2 {
		policy.InternalAlignLog2 = 2
	}
	if policy.LoopAlignLog2 < 2 {
		policy.LoopAlignLog2 = 2
	}

	n := len(m.Code)
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	// Reserve a single contiguous virtual MAP_JIT slab sized generously enough
	// for EH/SIMD/br_table expansion while staying within ARM64's ±128 MiB BL range.
	// Physical pages remain unfaulted (0 RSS) until written; small non-EH
	// modules use a 1 MiB virtual reservation to cut kernel VM-map overhead.
	var slabBytes int
	hasEH := m.TagCount() != 0 || (analysis != nil && analysis.ValidFor(m) && analysis.Flags()&wasm.ValidatedFuncUsesExceptionHandling != 0)
	if totalBody < 16<<10 && !hasEH {
		slabBytes = totalBody*16 + n*4096 + 256<<10
		if slabBytes < 1<<20 {
			slabBytes = 1 << 20
		}
	} else {
		slabBytes = totalBody*16 + n*4096 + 1<<20
		if slabBytes < 8<<20 {
			slabBytes = 8 << 20
		}
	}
	if slabBytes > 120<<20 {
		slabBytes = 120 << 20
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("arm64: lazy jit arena: %w", err)
	}
	immTable := immutableTableHint{monomorphicTarget: -1}
	if analysis != nil && analysis.ValidFor(m) &&
		policy.EnabledOption(optImmutableTable) &&
		m.ImportedTableCount() == 0 && m.ImportedFuncCount() == 0 && len(m.Tables) == 1 && !moduleExportsTable(m) &&
		analysis.Flags()&(wasm.ValidatedFuncUsesReferenceTypes|wasm.ValidatedFuncUsesTableGrow|wasm.ValidatedFuncUsesBulkMemory) == 0 {
		tableType, tableTyped := immutableLocalTableTypeWithPolicy(m, policy)
		hint := immutableTableHint{
			local:             true,
			typeKey:           tableType,
			typed:             tableTyped,
			monomorphicTarget: -1,
		}
		hint.preparedTargets, hint.preparedLocal = immutablePreparedTableTargets(m, hint)
		if hint.preparedLocal {
			hint.preparedIndex = buildImmutablePreparedIndex(m, hint.preparedTargets)
			hint.internalEntries = !shared.LocalFuncRefsMayEscape(m)
			hint.monomorphicTarget = immutableLocalTableTarget(m)
		}
		immTable = hint
	}
	hasAnalysis := analysis != nil && analysis.ValidFor(m)
	mem0, hasMem0 := m.MemoryType(0)
	taskDirectCalls := opts.Interruptible && !coreruntime.NativeCancellationSchedulerAvailable() &&
		!profileEnabled && !opts.SourceMaps && !opts.UnwindMaps &&
		m.ImportedFuncCount() == 0 && m.MemCount() <= 1 && m.TagCount() == 0 &&
		!opts.SyncHostCalls && !opts.GCTypeSubtypingRefTest && !opts.GCStructHelpers && !opts.GCArrayHelpers &&
		opts.GCFrameRoots == nil && len(opts.Codegen.Module.GCTypeLayouts) == 0 && len(opts.CustomInstructions) == 0 &&
		(!hasMem0 || !mem0.Shared) &&
		hasAnalysis &&
		(m.TableCount() == 0 && analysis.Flags()&(wasm.ValidatedFuncHasIndirectCall|wasm.ValidatedFuncHasCallRef) == 0 ||
			m.TableCount() == 1 && immTable.preparedLocal && analysis.Flags()&(wasm.ValidatedFuncHasCallRef|wasm.ValidatedFuncUsesTableGrow) == 0)
	var csGP, csFP regMask
	const lazyAnyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	lazyHasAnyCall := !hasAnalysis || analysis.Flags()&lazyAnyCallMask != 0
	if calleeSavedABIEnabled && lazyHasAnyCall && !profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative {
		csGP = calleeSavedGPBaseMask | 1<<X24 | 1<<X25
		if opts.ElideBoundsChecks {
			csGP = calleeSavedGPGuardMask
		}
		if hasEH {
			csGP = csGP.remove(ehReg)
		}
		if opts.GCFrameRoots != nil || opts.GCStructHelpers || opts.GCArrayHelpers || opts.GCV6ABI {
			csGP = csGP &^ (1<<X19 | 1<<X20 | 1<<X24 | 1<<X27)
		}
		csFP = calleeSavedFPMask
	}
	if len(entry) != n || len(internalEntry) != n {
		entry, internalEntry = shared.ModuleEntries(n)
	}
	return &LazyCompiler{
		m:               m,
		numFuncs:        n,
		totalBodyBytes:  totalBody,
		opts:            opts,
		policy:          policy,
		analysis:        analysis,
		immutableTable:  immTable,
		importedFuncs:   m.ImportedFuncCount(),
		nGlobals:        m.GlobalCount(),
		guardMode:       opts.ElideBoundsChecks,
		boundsFacts:     policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts,
		taskDirectCalls: taskDirectCalls,
		calleeSavedGP:   csGP,
		calleeSavedFP:   csFP,
		jitArena:        arena,
		compiled:        make([]atomic.Uint32, n),
		entry:           entry,
		internalEntry:   internalEntry,
	}, nil
}

// CompactCode replaces pointer-rich m.Code ([]wasm.Func + LocalRuns) with a
// pointer-free 12-byte-per-function offset table backed by wasmBytes, cutting
// post-compile retained heap and GC pointer scanning on large modules.
func (lc *LazyCompiler) CompactCode(wasmBytes []byte) {
	if lc == nil {
		return
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed {
		return
	}
	lc.compact.compact(lc.m, lc.numFuncs, wasmBytes)
}

// PreparedIsolatedTables reports whether table 0 is local, unexported, and
// statically proven immutable by validation analysis.
func (lc *LazyCompiler) PreparedIsolatedTables() bool {
	return lc != nil && lc.immutableTable.local
}

// ResolvePreparedIsolatedTables reports whether NewLazyCompiler would mark
// table 0 as a local, unexported, immutable table for the given options.
func ResolvePreparedIsolatedTables(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (bool, error) {
	if analysis == nil || !analysis.ValidFor(m) ||
		m.ImportedTableCount() != 0 || m.ImportedFuncCount() != 0 || len(m.Tables) != 1 || moduleExportsTable(m) ||
		analysis.Flags()&(wasm.ValidatedFuncUsesReferenceTypes|wasm.ValidatedFuncUsesTableGrow|wasm.ValidatedFuncUsesBulkMemory) != 0 {
		return false, nil
	}
	selection, err := resolveSelection(opts)
	if err != nil {
		return false, err
	}
	policy := shared.DefaultCodegenPolicy(selection)
	if !nativeCompactionDisabled && opts.CompactNative {
		policy = shared.CompactCodegenPolicy(selection)
	}
	return policy.EnabledOption(optImmutableTable), nil
}

// ReserveBase reserves the contiguous MAP_JIT slab (0 physical RSS until written)
// and returns its fixed base address.
func (lc *LazyCompiler) ReserveBase() (uintptr, error) {
	return lc.jitArena.ReserveBase()
}

// Base returns the fixed MAP_JIT base address (0 if ReserveBase not yet called).
func (lc *LazyCompiler) Base() uintptr {
	return lc.jitArena.Base()
}

// IsCompiled reports whether local function localIdx has been compiled.
func (lc *LazyCompiler) IsCompiled(localIdx int) bool {
	if lc == nil || localIdx < 0 || localIdx >= len(lc.compiled) {
		return false
	}
	return lc.compiled[localIdx].Load() != 0
}

// CompiledCount returns the number of local functions compiled so far.
func (lc *LazyCompiler) CompiledCount() int {
	if lc == nil {
		return 0
	}
	return int(lc.compiledCount.Load())
}

// UsedBytes returns the total executable machine-code bytes published so far.
func (lc *LazyCompiler) UsedBytes() int {
	if lc == nil || lc.jitArena == nil {
		return 0
	}
	return lc.jitArena.UsedBytes()
}

// EntryAt returns the published host-wrapper and internal entry offsets for
// localIdx relative to Base(). Caller must ensure IsCompiled(localIdx) is true.
func (lc *LazyCompiler) EntryAt(localIdx int) (entry, internal int) {
	return lc.entry[localIdx], lc.internalEntry[localIdx]
}

// EntrySlices returns the shared entry and internalEntry offset slices.
func (lc *LazyCompiler) EntrySlices() (entry, internal []int) {
	return lc.entry, lc.internalEntry
}

// RequiresLSE reports whether any lazily compiled function emitted ARM64 LSE instructions.
func (lc *LazyCompiler) RequiresLSE() bool {
	return lc != nil && lc.requiresLSE.Load()
}

// EnsureReachable compiles all uncompiled local functions reachable from roots
// in a single incremental MAP_JIT batch. Returns the number of newly compiled
// functions.
func (lc *LazyCompiler) EnsureReachable(roots ...int) (int, error) {
	return lc.ensureReachable(roots, false)
}

// EnsureReachableStart compiles a module's start function and its reachable
// callees. Strictly start-only functions (unreachable from exports or tables)
// skip RailIR SSA/regalloc in favor of the single-pass compiler so one-shot
// initialization compiles rapidly without affecting steady-state execution.
func (lc *LazyCompiler) EnsureReachableStart(startLocalIdx int) (int, error) {
	return lc.ensureReachable([]int{startLocalIdx}, true)
}

func (lc *LazyCompiler) ensureReachable(roots []int, isStart bool) (int, error) {
	if lc == nil || len(roots) == 0 {
		return 0, nil
	}
	allReady := true
	for _, r := range roots {
		if r >= 0 && r < len(lc.compiled) && lc.compiled[r].Load() == 0 {
			allReady = false
			break
		}
	}
	if allReady {
		return 0, nil
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed {
		return 0, fmt.Errorf("arm64: lazy compiler closed")
	}
	lc.compact.ensureCodeSlice(lc.m, lc.numFuncs)

	if !lc.classifierReady {
		lc.classifier = wasm.NewModuleInstructionClassifier(lc.m, true)
		lc.classifierReady = true
	}
	if !lc.moduleTypesReady {
		lc.moduleTypes = buildModuleTypeCache(lc.m, lc.totalBodyBytes)
		lc.moduleTypesReady = true
	}
	if !lc.hostAdaptersReady {
		if len(lc.m.Code) == 1 {
			lc.hostAdapters = []bool{true}
		} else {
			ha, err := shared.HostAdapterSet(lc.m)
			if err != nil {
				return 0, fmt.Errorf("arm64: lazy host adapter analysis: %w", err)
			}
			lc.hostAdapters = ha
		}
		lc.hostAdaptersReady = true
	}
	for _, r := range roots {
		if r >= 0 && r < len(lc.hostAdapters) {
			lc.hostAdapters[r] = true
		}
	}

	savedTableTargetsQueued := lc.tableTargetsQueued
	batch := lc.collectReachableUncompiledLocked(roots)
	if len(batch) == 0 {
		return 0, nil
	}
	if err := lc.compact.materializeBatch(lc.m, lc.numFuncs, batch); err != nil {
		lc.tableTargetsQueued = savedTableTargetsQueued
		return 0, err
	}

	var skipRailIR []bool
	var exportLoopCalled []bool
	if isStart && len(roots) == 1 {
		skipRailIR, exportLoopCalled = lc.startOnlySkipAndLoopSetsLocked(roots[0], batch)
	}
	if err := lc.compileAndPublishBatchLocked(batch, skipRailIR, exportLoopCalled); err != nil {
		lc.tableTargetsQueued = savedTableTargetsQueued
		return 0, err
	}
	return len(batch), nil
}

//go:noinline
func (lc *LazyCompiler) isNoreturnFuncLocked(fIdx int) bool {
	body := lc.compact.bodyBytes(lc.m, fIdx)
	if len(body) < 2 || body[len(body)-1] != 0x0b {
		return false
	}
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	depth := 0
	lastTopUnreachable := false
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			if depth == 0 {
				return !r.HasNext() && lastTopUnreachable
			}
			depth--
			if depth == 0 {
				lastTopUnreachable = false
			}
			continue
		}
		if op == 0x05 {
			if depth == 0 {
				return false
			}
			continue
		}
		if lc.classifier.ClassifyInto(r, op, &imm) != nil {
			return false
		}
		if depth == 0 {
			lastTopUnreachable = op == 0x00
		}
		switch imm.Kind {
		case wasm.InstrBlock, wasm.InstrLoop, wasm.InstrIf:
			depth++
		case wasm.InstrTryTable:
			return false
		case wasm.InstrReturn, wasm.InstrReturnCall, wasm.InstrReturnCallIndirect, wasm.InstrReturnCallRef, wasm.InstrBrTable:
			return false
		case wasm.InstrBr, wasm.InstrBrIf, wasm.InstrBrOnNull, wasm.InstrBrOnNonNull, wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
			if int(imm.Index) >= depth {
				return false
			}
		}
	}
	return false
}

//go:noinline
func (lc *LazyCompiler) startOnlySkipSetLocked(startLocalIdx int, batch []int) []bool {
	skip, _ := lc.startOnlySkipAndLoopSetsLocked(startLocalIdx, batch)
	return skip
}

//go:noinline
func (lc *LazyCompiler) startOnlySkipAndLoopSetsLocked(startLocalIdx int, batch []int) ([]bool, []bool) {
	n := len(lc.m.Code)
	if startLocalIdx < 0 || startLocalIdx >= n || n > 256 {
		return nil, nil
	}
	for i := range lc.m.Globals {
		if wasm.GlobalValueType(lc.m.Globals[i].Type).Kind() == wasm.ValRef {
			return nil, nil
		}
	}
	for i := range lc.m.Tables {
		if lc.m.Tables[i].Init != nil {
			return nil, nil
		}
	}
	exportReachable := make([]bool, n)
	queue := make([]int, 0, len(lc.m.Exports)+8)
	mark := func(localIdx int) {
		if localIdx >= 0 && localIdx < n && !exportReachable[localIdx] {
			exportReachable[localIdx] = true
			queue = append(queue, localIdx)
		}
	}
	for i := range lc.m.Exports {
		if lc.m.Exports[i].Index.Kind == wasm.ExternFunc {
			mark(int(lc.m.Exports[i].Index.Index) - lc.importedFuncs)
		}
	}
	for i := range lc.m.Elements {
		e := &lc.m.Elements[i]
		if e.Kind.Kind != wasm.ElemFuncs {
			return nil, nil
		}
		for _, fidx := range e.Kind.Funcs {
			mark(int(fidx) - lc.importedFuncs)
		}
	}
	noreturn := make([]bool, n)
	for i := 0; i < n; i++ {
		noreturn[i] = lc.isNoreturnFuncLocked(i)
	}
	exportLoopCalled := make([]bool, n)
	hasAnalysis := lc.analysis != nil && lc.analysis.ValidFor(lc.m)
	const callMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasTailCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasCallRef | wasm.ValidatedFuncUsesRefFunc
	var imm wasm.InstructionImmediate
	var loopStack [64]bool
	for head := 0; head < len(queue); head++ {
		fIdx := queue[head]
		if noreturn[fIdx] {
			continue
		}
		if hasAnalysis && lc.analysis.Func(fIdx).Flags&callMask == 0 {
			continue
		}
		body := lc.compact.bodyBytes(lc.m, fIdx)
		if len(body) == 0 {
			continue
		}
		r := wasm.NewReader(body)
		depth := 0
		loopDepth := 0
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return nil, nil
			}
			if op == 0x0b {
				if depth > 0 {
					depth--
					if depth < len(loopStack) && loopStack[depth] {
						loopDepth--
					}
				}
				continue
			}
			if op == 0x05 {
				continue
			}
			if lc.classifier.ClassifyInto(r, op, &imm) != nil {
				return nil, nil
			}
			switch imm.Kind {
			case wasm.InstrLoop:
				if depth < len(loopStack) {
					loopStack[depth] = true
				}
				depth++
				loopDepth++
			case wasm.InstrBlock, wasm.InstrIf, wasm.InstrTryTable:
				if depth < len(loopStack) {
					loopStack[depth] = false
				}
				depth++
			case wasm.InstrCall, wasm.InstrReturnCall, wasm.InstrRefFunc:
				callee := int(imm.Index) - lc.importedFuncs
				mark(callee)
				if loopDepth > 0 && imm.Kind != wasm.InstrRefFunc && callee >= 0 && callee < n {
					exportLoopCalled[callee] = true
				}
			}
		}
	}
	skip := make([]bool, n)
	anySkip := false
	for _, fIdx := range batch {
		if !exportReachable[fIdx] || noreturn[fIdx] {
			skip[fIdx] = true
			anySkip = true
		}
	}
	if !anySkip {
		return nil, exportLoopCalled
	}
	return skip, exportLoopCalled
}

func (lc *LazyCompiler) collectReachableUncompiledLocked(roots []int) []int {
	n := len(lc.m.Code)
	const callScanMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasCallRef | wasm.ValidatedFuncUsesRefFunc
	hasAnalysis := lc.analysis != nil && lc.analysis.ValidFor(lc.m)
	if len(roots) == 1 {
		r := roots[0]
		if r < 0 || r >= n || lc.compiled[r].Load() != 0 {
			return nil
		}
		if hasAnalysis && lc.analysis.Func(r).Flags&callScanMask == 0 {
			return roots
		}
	}
	visited := make([]bool, n)
	queue := make([]int, 0, len(roots)*2+8)
	enqueue := func(localIdx int) {
		if localIdx < 0 || localIdx >= n {
			return
		}
		if visited[localIdx] || lc.compiled[localIdx].Load() != 0 {
			return
		}
		visited[localIdx] = true
		queue = append(queue, localIdx)
	}
	for _, r := range roots {
		enqueue(r)
	}

	var imm wasm.InstructionImmediate
	for head := 0; head < len(queue); head++ {
		fIdx := queue[head]
		if hasAnalysis && lc.analysis.Func(fIdx).Flags&callScanMask == 0 {
			continue
		}
		body := lc.compact.bodyBytes(lc.m, fIdx)
		if len(body) == 0 {
			continue
		}
		r := wasm.NewReader(body)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				break
			}
			imm = wasm.InstructionImmediate{}
			if err := lc.classifier.ClassifyInto(r, op, &imm); err != nil {
				break
			}
			switch imm.Kind {
			case wasm.InstrCall, wasm.InstrReturnCall, wasm.InstrRefFunc:
				gIdx := int(imm.Index)
				if gIdx >= lc.importedFuncs {
					enqueue(gIdx - lc.importedFuncs)
				}
			case wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
				if !lc.tableTargetsQueued {
					lc.tableTargetsQueued = true
					lc.enqueueTableAndGlobalFuncRefsLocked(enqueue)
				}
			}
		}
	}
	return queue
}

func (lc *LazyCompiler) enqueueTableAndGlobalFuncRefsLocked(enqueue func(int)) {
	scanExpr := func(expr wasm.Expr) {
		if len(expr.BodyBytes) != 0 {
			r := wasm.NewReader(expr.BodyBytes)
			var imm wasm.InstructionImmediate
			for r.HasNext() {
				op, err := r.Byte()
				if err != nil {
					break
				}
				imm = wasm.InstructionImmediate{}
				if err := lc.classifier.ClassifyInto(r, op, &imm); err != nil {
					break
				}
				if imm.Kind == wasm.InstrRefFunc && int(imm.Index) >= lc.importedFuncs {
					enqueue(int(imm.Index) - lc.importedFuncs)
				}
			}
			return
		}
		for _, in := range expr.Instrs {
			if in.Kind == wasm.InstrRefFunc && int(in.Index) >= lc.importedFuncs {
				enqueue(int(in.Index) - lc.importedFuncs)
			}
		}
	}
	for i := range lc.m.Elements {
		el := &lc.m.Elements[i]
		for _, fnIdx := range el.Kind.Funcs {
			if int(fnIdx) >= lc.importedFuncs {
				enqueue(int(fnIdx) - lc.importedFuncs)
			}
		}
		for _, expr := range el.Kind.Exprs {
			scanExpr(expr)
		}
	}
	for i := range lc.m.Globals {
		scanExpr(lc.m.Globals[i].Init)
	}
	for i := range lc.m.Tables {
		if lc.m.Tables[i].Init != nil {
			scanExpr(*lc.m.Tables[i].Init)
		}
	}
}

type lazyCompiledFunc struct {
	localIdx              int
	code                  []byte
	relocs                []callReloc
	internalOff           int
	alignPad              int
	directPrepared        bool
	directPreparedLight   bool
	directPreparedBounded bool
}

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int, skipRailIR, exportLoopCalled []bool) error {
	owner := takeSerialCompileScratch()
	defer releaseSerialCompileScratch(owner)

	// Estimate per-function stack arena cap across only this batch.
	maxBody := 0
	for _, fIdx := range batch {
		if l := len(lc.m.Code[fIdx].BodyBytes); l > maxBody {
			maxBody = l
		}
	}
	var scratchArena *coreruntime.ScratchArena
	if maxBody >= 16<<10 || len(batch) >= 32 {
		scratchArena = acquireLazyScratchArena()
		defer releaseLazyScratchArena(scratchArena)
	}
	stackCap := defaultStackArenaCap
	if maxBody < 512 && len(batch) <= 4 {
		stackCap = max(32, maxBody/2)
	}
	sc := owner.prepare(stackCap)
	sc.taskDirectCalls = lc.taskDirectCalls
	sc.mappedOperands = shouldMapOperands(maxBody)
	if sc.mappedOperands {
		defer sc.finishStackWorker()
	} else if sc.stackCap == defaultStackArenaCap {
		defer sc.cacheInitialStackChunk()
	}
	sc.classifier = lc.classifier
	sc.moduleTypes = lc.moduleTypes
	sc.hostSegmentProofs = lc.opts.HostSegmentProofs
	sc.calleeSavedGP = lc.calleeSavedGP
	sc.calleeSavedFP = lc.calleeSavedFP
	sc.calleeClobbers = nil
	sc.globalInitOnlyWriter = nil
	sc.startGlobalConsts = nil
	sc.startReachable = nil
	sc.startFuncIdx = -1
	defer func() {
		sc.calleeSavedGP = 0
		sc.calleeSavedFP = 0
		sc.calleeClobbers = nil
		sc.globalInitOnlyWriter = nil
		sc.startGlobalConsts = nil
		sc.startReachable = nil
		sc.startFuncIdx = -1
		sc.lazyCompile = false
		sc.skipRailIR = false
		if sc.railIR != nil {
			releaseIRFunc(sc.railIR)
			sc.railIR = nil
		}
	}()

	var scanner byteBodyScanner
	var sparseAccum shared.GlobalHintAccumulator
	elig := newGlobalEligibilityTracker(lc.nGlobals)
	var localScoresBuf []uint32
	var localLastGetsBuf []uint32
	var localEvents shared.LocalEventTape
	moduleEH := lc.m.TagCount() != 0 || (lc.analysis != nil && lc.analysis.ValidFor(lc.m) && lc.analysis.Flags()&wasm.ValidatedFuncUsesExceptionHandling != 0)
	collectLoopIntConsts := lc.policy.EnabledOption(optLoopIntConst)
	collectLoopMemoryBases := lc.policy.EnabledOption(optLoopMemoryBase)

	var singleResult [1]lazyCompiledFunc
	var results []lazyCompiledFunc
	if len(batch) == 1 {
		results = singleResult[:]
	} else {
		results = make([]lazyCompiledFunc, len(batch))
	}
	totalEmitBytes := 0
	anyComplexBounded := false
	n := len(lc.m.Code)
	moduleHasTailCall := lc.analysis == nil || !lc.analysis.ValidFor(lc.m) || lc.analysis.Flags()&wasm.ValidatedFuncHasTailCall != 0

	// Wave 2B: when compiling a multi-function batch (or single-function recursive module),
	// populate per-batch calleeHints (hintPreservesCallerPins) and build a batch-scoped
	// inlineTargetTable so lazy execution gets full leaf inlining and pin-preserving calls
	// without touching dead functions.
	var inlineTargets inlineTargetTable
	var calleeHints []funcHints
	var batchSparseGlobals []shared.GlobalHint
	const anyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	hasAnyCall := lc.analysis == nil || !lc.analysis.ValidFor(lc.m) || lc.analysis.Flags()&anyCallMask != 0
	if hasAnyCall && (len(batch) > 1 || n == 1 || lc.calleeHints != nil) {
		if lc.calleeHints == nil {
			lc.calleeHints = make([]funcHints, n)
			lc.calleeHintsReady = make([]bool, n)
		}
		calleeHints = lc.calleeHints
		var globalScores []int64
		var batchOwner []int32
		if !lc.modGlobalsReady && lc.nGlobals > 0 && len(batch) > 1 {
			globalScores = make([]int64, lc.nGlobals)
			if len(batch) == lc.numFuncs {
				batchOwner = initPrivateGlobalOwner(lc.m, lc.nGlobals)
			}
		}
		for _, fIdx := range batch {
			ft, ok := lc.m.LocalFuncType(fIdx)
			if !ok {
				return fmt.Errorf("arm64: lazy function %d: unknown function type", fIdx)
			}
			nLocals, err := countLocals(ft.Params, lc.m.Code[fIdx].Locals)
			if err != nil {
				return fmt.Errorf("arm64: lazy function %d: %w", fIdx, err)
			}
			h := funcHintView{}
			h.nLocals = nLocals
			h.localCount = uint16(nLocals)
			sparseAccum.Reset(lc.nGlobals)
			h, err = scanner.scanFuncBodyIntoModule(
				lc.m.Code[fIdx], nLocals, lc.nGlobals,
				uint32(lc.importedFuncs+fIdx),
				lc.m.BranchHintsForFunc(uint32(lc.importedFuncs+fIdx)),
				h, &elig, lc.m, &lc.classifier, calleeHints, lc.importedFuncs,
				&sparseAccum, false, false,
			)
			if err != nil {
				return fmt.Errorf("arm64: lazy function %d pre-hints: %w", fIdx, err)
			}
			if globalScores != nil {
				batchSparseGlobals = sparseAccum.AppendTo(batchSparseGlobals[:0])
				for _, gh := range batchSparseGlobals {
					g := int(gh.Index)
					if g < len(globalScores) {
						globalScores[g] += int64(gh.Score)
						if batchOwner != nil && batchOwner[g] != -2 {
							if batchOwner[g] == -1 {
								batchOwner[g] = int32(fIdx)
							} else if batchOwner[g] != int32(fIdx) {
								batchOwner[g] = -2
							}
						}
					}
				}
			}
			// Preserve call-site counts accumulated by earlier functions in this batch.
			prevSites := calleeHints[fIdx].inlineCallSites
			prevRefs := calleeHints[fIdx].directCallRefs
			prevLoopCall := calleeHints[fIdx].flags.has(hintHasInlineLoopCall)
			calleeHints[fIdx] = h.funcHints
			// Lazy-compiled callees may hit a lazy-compilation stub that enters
			// the Go runtime and clobbers caller V-registers, so never advertise
			// calleePreservesFP in lazy compilation mode.
			calleeHints[fIdx].immediateFreeOps &^= calleePreservesFPHintMask
			calleeHints[fIdx].inlineCallSites = prevSites
			calleeHints[fIdx].directCallRefs = prevRefs
			if prevLoopCall || (exportLoopCalled != nil && exportLoopCalled[fIdx]) {
				calleeHints[fIdx].flags.set(hintHasInlineLoopCall)
			}
			lc.calleeHintsReady[fIdx] = true
			if moduleEH {
				calleeHints[fIdx].flags.assign(hintModuleEH, true)
			}
			calleeHints[fIdx].flags.assign(hintPreservesCallerPins, preservesCallerPins(ft, nLocals, calleeHints[fIdx]))
			if buildfeatures.TailCall != 0 && !calleeHints[fIdx].flags.has(hintPreservesCallerPins) && calleeHints[fIdx].hasTailTransfer() {
				th := calleeHints[fIdx]
				th.flags.assign(hintHasCall, false)
				if preservesCallerPins(ft, nLocals, th) {
					calleeHints[fIdx].flags.assign(hintPreservesCallerPins, proveSelfTailCallerPins(lc.m, ft, fIdx, &lc.opts, th, lc.policy, lc.classifier, lc.immutableTable))
				}
			}
		}
		// Propagate hintHasInlineLoopCall through small loop-called wrappers (e.g.
		// operator/method wrappers calling core runtime helpers like add/cmp/alloc).
		if len(batch) > 1 {
			var imm wasm.InstructionImmediate
			propHop := func(maxCallerBytes, maxCalleeBytes int) {
				var newlyMarked []int
				for _, fIdx := range batch {
					if !calleeHints[fIdx].flags.has(hintHasInlineLoopCall) || !calleeHints[fIdx].flags.has(hintHasCall) {
						continue
					}
					body := lc.m.Code[fIdx].BodyBytes
					if len(body) == 0 || len(body) > maxCallerBytes || bytes.IndexByte(body, 0x10) < 0 {
						continue
					}
					r := wasm.NewReader(body)
					for r.HasNext() {
						op, err := r.Byte()
						if err != nil {
							break
						}
						if op == 0x10 {
							idx, err := r.U32()
							if err != nil {
								break
							}
							li := int(idx) - lc.importedFuncs
							if li >= 0 && li < n && !calleeHints[li].flags.has(hintHasInlineLoopCall) {
								if maxCalleeBytes <= 0 || len(lc.compact.bodyBytes(lc.m, li)) <= maxCalleeBytes {
									newlyMarked = append(newlyMarked, li)
								}
							}
							continue
						}
						if lc.classifier.ClassifyInto(r, op, &imm) != nil {
							break
						}
					}
				}
				for _, li := range newlyMarked {
					calleeHints[li].flags.set(hintHasInlineLoopCall)
				}
			}
			propHop(512, 4096)
			propHop(2048, 512)
		}
		if !lc.modGlobalsReady {
			if lc.nGlobals > 0 && lc.totalBodyBytes <= 512<<10 && len(batch)*2 < lc.numFuncs {
				globalScores, lc.privateGlobalOwner = scanModuleGlobalScoresFast(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
			} else if batchOwner != nil {
				lc.privateGlobalOwner = finalizePrivateGlobalOwner(batchOwner)
			} else if lc.nGlobals > 0 && lc.numFuncs == 1 {
				lc.privateGlobalOwner = singleFuncPrivateGlobalOwner(lc.m, lc.nGlobals)
			}
			if globalScores != nil {
				lc.modGlobals = pickModuleGlobals(lc.m, lc.nGlobals, globalScores)
				for _, mg := range lc.modGlobals {
					lc.calleeSavedGP = lc.calleeSavedGP.remove(mg.reg)
				}
				sc.calleeSavedGP = lc.calleeSavedGP
			}
			lc.globalInitOnlyWriter = computeReadOnlyMutableGlobalsLazy(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
			lc.startGlobalConsts, lc.startReachable, lc.startFuncIdx = shared.ComputeStartGlobalConstsWithBodies(lc.m, lc.globalInitOnlyWriter, lc.numFuncs, func(i int) []byte {
				return lc.compact.bodyBytes(lc.m, i)
			})
			lc.modGlobalsReady = true
		}
		allowTail := buildfeatures.TailCall != 0 && lc.policy.EnabledOption(optTailLoopInline) &&
			!profileEnabled && !lc.opts.Interruptible && lc.opts.GCFrameRoots == nil &&
			len(lc.opts.CustomInstructions) == 0 && !lc.opts.SourceMaps && !lc.opts.UnwindMaps
		inlineCandidates := batch
		if lc.compiledCount.Load() > 0 && lc.calleeHintsReady != nil {
			inlineCandidates = make([]int, 0, len(batch)+int(lc.compiledCount.Load()))
			inlineCandidates = append(inlineCandidates, batch...)
			for i := 0; i < n; i++ {
				if lc.compiled[i].Load() != 0 && lc.calleeHintsReady[i] && len(lc.m.Code[i].BodyBytes) > 0 {
					inlineCandidates = append(inlineCandidates, i)
				}
			}
		}
		inlineTargets = buildInlineTargetsForBatch(lc.m, calleeHints, batch, inlineCandidates, lc.policy, lc.classifier, allowTail)
	} else if !lc.modGlobalsReady {
		if lc.nGlobals > 0 && lc.totalBodyBytes <= 512<<10 && len(batch)*2 < lc.numFuncs {
			globalScores, owner := scanModuleGlobalScoresFast(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
			lc.privateGlobalOwner = owner
			if globalScores != nil {
				lc.modGlobals = pickModuleGlobals(lc.m, lc.nGlobals, globalScores)
				for _, mg := range lc.modGlobals {
					lc.calleeSavedGP = lc.calleeSavedGP.remove(mg.reg)
				}
				sc.calleeSavedGP = lc.calleeSavedGP
			}
		} else if lc.nGlobals > 0 && lc.numFuncs == 1 {
			lc.privateGlobalOwner = singleFuncPrivateGlobalOwner(lc.m, lc.nGlobals)
		}
		lc.globalInitOnlyWriter = computeReadOnlyMutableGlobalsLazy(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
		lc.startGlobalConsts, lc.startReachable, lc.startFuncIdx = shared.ComputeStartGlobalConstsWithBodies(lc.m, lc.globalInitOnlyWriter, lc.numFuncs, func(i int) []byte {
			return lc.compact.bodyBytes(lc.m, i)
		})
		lc.modGlobalsReady = true
	}
	sc.privateGlobalOwner = lc.privateGlobalOwner
	sc.globalInitOnlyWriter = lc.globalInitOnlyWriter
	sc.startGlobalConsts = lc.startGlobalConsts
	sc.startReachable = lc.startReachable
	sc.startFuncIdx = lc.startFuncIdx
	sc.adapterBacklinkKnown = true
	sc.adapterBacklink = moduleHasTailCall

	// Partition batch into Wave 0 (pure leaves) before Wave 1 (callers) so callers
	// in this batch and future batches consume exact callee GP/FP clobber masks and
	// global-write facts deterministically without touching dead functions.
	useWaveClobbers := waveClobberSummaryEnabled && hasAnyCall && calleeHints != nil && (len(batch) > 1 || lc.calleeClobbers != nil)
	leafCount := 0
	batchWave := uint32(1)
	if useWaveClobbers {
		if lc.calleeClobbers == nil {
			lc.calleeClobbers = make([]calleeClobberSummary, n)
			lc.funcWave = make([]uint32, n)
			for i := range lc.funcWave {
				lc.funcWave[i] = ^uint32(0)
			}
		}
		lc.nextBatchWave++
		batchWave = lc.nextBatchWave
		if len(batch) > 1 {
			ordered := make([]int, 0, len(batch))
			for _, fIdx := range batch {
				if isWave0Leaf(calleeHints[fIdx], false) {
					ordered = append(ordered, fIdx)
					lc.funcWave[fIdx] = 0
					if wg, wh, ok := scanLeafWrittenGlobals(lc.m.Code[fIdx].BodyBytes, &lc.classifier); ok {
						lc.calleeClobbers[fIdx].writtenGlobals = wg
						lc.calleeClobbers[fIdx].writesHighGlobal = wh
						lc.calleeClobbers[fIdx].globalsValid = true
					}
				}
			}
			leafCount = len(ordered)
			for _, fIdx := range batch {
				if !isWave0Leaf(calleeHints[fIdx], false) {
					ordered = append(ordered, fIdx)
					lc.funcWave[fIdx] = batchWave
				}
			}
			batch = ordered
		} else if len(batch) == 1 && isWave0Leaf(calleeHints[batch[0]], false) {
			leafCount = 1
			f0 := batch[0]
			lc.funcWave[f0] = 0
			if wg, wh, ok := scanLeafWrittenGlobals(lc.m.Code[f0].BodyBytes, &lc.classifier); ok {
				lc.calleeClobbers[f0].writtenGlobals = wg
				lc.calleeClobbers[f0].writesHighGlobal = wh
				lc.calleeClobbers[f0].globalsValid = true
			}
		} else if len(batch) == 1 {
			lc.funcWave[batch[0]] = batchWave
		}
	}

	for bi, fIdx := range batch {
		if useWaveClobbers && bi >= leafCount {
			sc.calleeClobbers = lc.calleeClobbers
		} else {
			sc.calleeClobbers = nil
		}
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("arm64: lazy function %d: unknown function type", fIdx)
		}
		nLocals, err := countLocals(ft.Params, lc.m.Code[fIdx].Locals)
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d: %w", fIdx, err)
		}
		intervalStorage := intervalRegionHintStorageEligible(lc.policy.EnabledOption(optIntervalRegionPins), len(lc.m.Code[fIdx].BodyBytes), nLocals, moduleEH)
		scoreCount := nLocals
		if nLocals > maxScoredLocals && !intervalStorage {
			scoreCount = maxScoredLocals
		}
		if cap(localScoresBuf) < scoreCount {
			localScoresBuf = make([]uint32, scoreCount)
		}
		scores := localScoresBuf[:scoreCount]
		clear(scores)

		h := funcHintsWithStorage(scores)
		h.nLocals = nLocals
		h.localCount = uint16(nLocals)
		h.flags.assign(hintIntervalRegionStorage, intervalStorage)
		var lastGets []uint32
		if intervalStorage {
			if cap(localLastGetsBuf) < nLocals {
				localLastGetsBuf = make([]uint32, nLocals)
			}
			lastGets = localLastGetsBuf[:nLocals]
			clear(lastGets)
			h.localLastGet = lastGets
			localEvents.ResetCountOnly(shared.LocalEventLimit)
			h.localEvents = &localEvents
		}
		sparseAccum.Reset(lc.nGlobals)
		h, err = scanner.scanFuncBodyIntoModule(
			lc.m.Code[fIdx], nLocals, lc.nGlobals,
			uint32(lc.importedFuncs+fIdx),
			lc.m.BranchHintsForFunc(uint32(lc.importedFuncs+fIdx)),
			h, &elig, lc.m, &lc.classifier, nil, lc.importedFuncs,
			&sparseAccum, collectLoopIntConsts, collectLoopMemoryBases,
		)
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d hints: %w", fIdx, err)
		}
		if lc.nGlobals > 0 {
			batchSparseGlobals = sparseAccum.AppendTo(batchSparseGlobals[:0])
			h.sparseGlobals = batchSparseGlobals
		}
		if moduleEH {
			h.flags.assign(hintModuleEH, true)
		}

		if calleeHints != nil {
			ch := calleeHints[fIdx]
			h.flags.assign(hintPreservesCallerPins, ch.flags.has(hintPreservesCallerPins))
			if ch.flags.has(hintHasInlineLoopCall) {
				h.flags.set(hintHasInlineLoopCall)
			}
			h.inlineCallSites = ch.inlineCallSites
			h.directCallRefs = ch.directCallRefs
		}

		// Reserve per-function assembler buffer in off-heap ScratchArena (Arena A)
		// for large functions/batches, avoiding Go-heap churn; small batches use
		// a tiny slice without paying an mmap(4 MiB) syscall.
		asmNeed := asmCapForBody(len(lc.m.Code[fIdx].BodyBytes))
		var arenaBuf []byte
		arenaStart := 0
		if scratchArena != nil {
			arenaStart = scratchArena.Mark()
			if buf := scratchArena.AllocAligned(asmNeed, 16); buf != nil {
				arenaBuf = buf
				sc.asm.B = buf[:0]
			} else {
				sc.asm.B = make([]byte, 0, asmNeed)
			}
		} else {
			sc.asm.B = make([]byte, 0, asmNeed)
		}
		sc.reserveLocalScratch(nLocals + 16)

		needAdapter := true
		if fIdx >= 0 && fIdx < len(lc.hostAdapters) {
			needAdapter = lc.hostAdapters[fIdx] || lc.tableTargetsQueued || moduleHasTailCall
		}
		sc.lazyCompile = true
		sc.skipRailIR = skipRailIR != nil && skipRailIR[fIdx]
		sc.arm64Features = lc.opts.ARM64Features
		fnCode, rl, internalOff, err := compileFunc(
			lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx,
			needAdapter,
			lc.guardMode, lc.boundsFacts, lc.opts.Interruptible,
			lc.modGlobals,
			&h, lc.immutableTable,
			lc.opts.ImportBindings, lc.opts.SyncHostCalls, lc.opts.SyncHostSlots,
			lc.opts.GCTypeSubtypingRefTest, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers,
			lc.opts.GCFrameRoots.Function(fIdx), lc.opts.CustomInstructions,
			nil, inlineTargets, calleeHints, lc.policy, sc,
		)
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d: %w", fIdx, err)
		}
		if arenaBuf != nil {
			if len(fnCode) > 0 && &fnCode[0] == &arenaBuf[0] && len(fnCode) <= len(arenaBuf) {
				bufStart := (arenaStart + 15) &^ 15
				scratchArena.Rewind(bufStart + len(fnCode))
			} else {
				scratchArena.Rewind(arenaStart)
			}
		}
		if useWaveClobbers {
			scanCode := fnCode
			if tail := sc.codeTailDataBytes; tail > 0 && len(fnCode)-tail >= internalOff {
				scanCode = fnCode[:len(fnCode)-tail]
			}
			myWave := batchWave
			if bi < leafCount {
				myWave = 0
			}
			recordClobberSummary(fIdx, scanCode, internalOff, rl, calleeHints[fIdx], lc.calleeClobbers, myWave, lc.funcWave)
		}
		if sc.fnState.requiresLSE {
			lc.requiresLSE.Store(true)
			sc.fnState.usedARM64Features |= shared.ARM64LSE
		}
		if sc.fnState.usedARM64Features != 0 {
			for {
				old := lc.usedARM64Features.Load()
				if old&uint32(sc.fnState.usedARM64Features) == uint32(sc.fnState.usedARM64Features) ||
					lc.usedARM64Features.CompareAndSwap(old, old|uint32(sc.fnState.usedARM64Features)) {
					break
				}
			}
		}
		if sc.directPrepared {
			lc.directPrepared = markDirectPrepared(lc.directPrepared, n, fIdx)
		}
		if sc.directPreparedLight {
			lc.directPreparedLight = markDirectPrepared(lc.directPreparedLight, n, fIdx)
		}
		if sc.directPreparedBounded {
			lc.directPreparedBound = markDirectPrepared(lc.directPreparedBound, n, fIdx)
		}
		lc.gcHelperUses |= sc.fnState.gcHelperUses
		lc.atomicHelperUses |= sc.fnState.atomicHelperUses

		// Clone relocs slice since sc reuses its backing array on the next function.
		var relocsCopy []callReloc
		if len(rl) > 0 {
			relocsCopy = make([]callReloc, len(rl))
			copy(relocsCopy, rl)
		}
		isLeafBounded := sc.directPreparedBounded && lc.importedFuncs == 0 && len(rl) == 0 && !h.flags.has(hintHasNonDirectCall)
		if sc.directPreparedBounded && !isLeafBounded && calleeHints != nil {
			anyComplexBounded = true
		}
		results[bi] = lazyCompiledFunc{
			localIdx:              fIdx,
			code:                  fnCode,
			relocs:                relocsCopy,
			internalOff:           internalOff,
			directPrepared:        sc.directPrepared,
			directPreparedLight:   sc.directPreparedLight,
			directPreparedBounded: isLeafBounded,
		}
		// 16-byte align each function inside the slab.
		totalEmitBytes += (len(fnCode) + 15) &^ 15
	}
	// Release RailIR off-heap arenas before faulting MAP_JIT pages in PublishBatchAtOffset
	// so peak RSS does not stack RailIR scratch pages on top of newly faulted JIT pages.
	if sc.railIR != nil {
		releaseIRFunc(sc.railIR)
		sc.railIR = nil
	}

	if lc.importedFuncs == 0 && (anyComplexBounded || lc.boundedSafe != nil) {
		lc.resolveBatchBoundedPreparedEntriesLocked(calleeHints, results)
	} else if lc.importedFuncs == 0 && lc.calleeHints != nil {
		// Record proved leaf-bounded functions from this batch so subsequent
		// batches (e.g. a call_indirect dispatcher) can prove themselves bounded.
		for i := range results {
			if results[i].directPreparedBounded {
				fIdx := results[i].localIdx
				if bodyBytes := len(lc.m.Code[fIdx].BodyBytes); bodyBytes > 0 && bodyBytes <= maxBoundedPreparedBodyBytes {
					if lc.boundedSafe == nil {
						lc.boundedSafe = make([]uint64, (n+63)/64)
						lc.boundedWork = make([]uint16, n)
						lc.boundedDepth = make([]uint8, n)
					}
					lc.boundedSafe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
					lc.boundedWork[fIdx] = uint16(bodyBytes)
					lc.boundedDepth[fIdx] = 1
				}
			}
		}
	}

	if totalEmitBytes == 0 {
		return nil
	}

	savedEntries := make([]int, len(results))
	savedInternals := make([]int, len(results))
	for i := range results {
		fIdx := results[i].localIdx
		savedEntries[i] = lc.entry[fIdx]
		savedInternals[i] = lc.internalEntry[fIdx]
	}

	// Publish the entire batch directly into the contiguous MAP_JIT slab under
	// a single pthread_jit_write_protect_np toggle + sys_icache_invalidate.
	_, _, err := lc.jitArena.PublishBatchAtOffset(totalEmitBytes, 64, func(slab []byte, startOff int) (int, error) {
		cur := startOff
		const internalOffsetMask = (uint(1) << 54) - 1
		directPreparedBit := ^(^uint(0) >> 1)
		directPreparedLightBit := directPreparedBit >> 1
		directPreparedBoundedBit := directPreparedBit >> 2
		guardedMemoryGrowBit := directPreparedBit >> 8
		batchGrowsMemory := false
		if lc.guardMode && lc.analysis != nil && lc.analysis.ValidFor(lc.m) &&
			lc.analysis.Flags()&wasm.ValidatedFuncUsesMemoryGrow != 0 {
			if _, multipleMemories := lc.m.MemoryType(1); !multipleMemories {
				batchGrowsMemory = true
			}
		}
		for i := range results {
			cur = (cur + 15) &^ 15
			fIdx := results[i].localIdx
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.entry[fIdx])), uintptr(cur))
			flags := uint(lc.internalEntry[fIdx]) &^ internalOffsetMask
			if results[i].directPrepared {
				flags |= directPreparedBit
			}
			if results[i].directPreparedLight {
				flags |= directPreparedLightBit
			}
			if results[i].directPreparedBounded {
				flags |= directPreparedBoundedBit
			}
			if batchGrowsMemory {
				flags |= guardedMemoryGrowBit
			}
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.internalEntry[fIdx])), uintptr(flags|uint(cur+results[i].internalOff)))
			copy(slab[cur:cur+len(results[i].code)], results[i].code)
			cur += len(results[i].code)
		}
		// Patch all call relocations for this batch (both intra-batch and to
		// previously published functions in the same contiguous slab).
		asm := &a64.Asm{B: slab[:cur]}
		for i := range results {
			fIdx := results[i].localIdx
			base := lc.entry[fIdx]
			for _, rl := range results[i].relocs {
				if rl.gcObject {
					return 0, fmt.Errorf("arm64: lazy function %d: checked-object stub unsupported in lazy batch", fIdx)
				}
				targetIdx := int(rl.target)
				if rl.target == invalidCallRelocField || targetIdx >= n {
					return 0, fmt.Errorf("arm64: lazy function %d: invalid call relocation target %d", fIdx, rl.target)
				}
				site := base + int(rl.at)
				target := lc.entry[targetIdx]
				if rl.internal {
					target = int(uint(lc.internalEntry[targetIdx]) & internalOffsetMask)
				}
				if !asm.PatchBranch26(site, target) {
					return 0, fmt.Errorf("arm64: lazy relocation from %d (%#x) to %d (%#x) exceeds BL range", fIdx, site, targetIdx, target)
				}
			}
		}
		return cur - startOff, nil
	})
	if err != nil {
		for i := range results {
			fIdx := results[i].localIdx
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.entry[fIdx])), uintptr(savedEntries[i]))
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.internalEntry[fIdx])), uintptr(savedInternals[i]))
		}
		return err
	}

	for i := range results {
		lc.compiled[results[i].localIdx].Store(1)
	}
	lc.compiledCount.Add(int32(len(results)))
	return nil
}

// scanModuleGlobalScoresFast performs a lightweight, zero-materialization
// loop-weighted global access scan across all module functions when Batch 1 is
// tiny (e.g. a module start function) so module-wide global pins (like the
// shadow stack pointer) are selected consistently before compiling Batch 1.
func initPrivateGlobalOwner(m *wasm.Module, nGlobals int) []int32 {
	owner := make([]int32, nGlobals)
	for i := range owner {
		owner[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			owner[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok || !gt.Mutable {
			owner[g] = -2
			continue
		}
		vt := wasm.GlobalValueType(gt)
		if vt.Kind() == wasm.ValRef {
			owner[g] = -2
			continue
		}
		switch mtOf(vt) {
		case mtI32, mtI64, mtF32, mtF64:
		default:
			owner[g] = -2
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			owner[ex.Index.Index] = -2
		}
	}
	return owner
}

func finalizePrivateGlobalOwner(owner []int32) []int32 {
	for _, o := range owner {
		if o >= 0 {
			return owner
		}
	}
	return nil
}

func singleFuncPrivateGlobalOwner(m *wasm.Module, nGlobals int) []int32 {
	owner := initPrivateGlobalOwner(m, nGlobals)
	has := false
	for i, o := range owner {
		if o == -1 {
			owner[i] = 0
			has = true
		}
	}
	if !has {
		return nil
	}
	return owner
}

func computeReadOnlyMutableGlobalsLazy(m *wasm.Module, compact *compactLazyCode, classifier *wasm.ModuleInstructionClassifier, numFuncs, nGlobals int) []int32 {
	if m == nil || nGlobals <= 0 || numFuncs <= 0 || len(m.Globals) == 0 {
		return nil
	}
	imported := m.ImportedGlobalCount()
	anyCand := false
	for i, gl := range m.Globals {
		if gl.Type.Mutable && imported+i < nGlobals {
			anyCand = true
			break
		}
	}
	if !anyCand {
		return nil
	}
	writer := make([]int32, nGlobals)
	for i := range writer {
		writer[i] = -2
	}
	rem := 0
	for i, gl := range m.Globals {
		g := imported + i
		if g >= nGlobals {
			break
		}
		if gl.Type.Mutable {
			writer[g] = -1
			rem++
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			if writer[ex.Index.Index] == -1 {
				writer[ex.Index.Index] = -2
				rem--
			}
		}
	}
	if rem <= 0 {
		return nil
	}
	startLocal := -1
	if m.Start != nil && m.ImportedFuncCount() == 0 {
		sl := int(*m.Start)
		if sl >= 0 && sl < numFuncs {
			startOK := true
			for _, ex := range m.Exports {
				if ex.Index.Kind == wasm.ExternFunc && ex.Index.Index == uint32(sl) {
					startOK = false
					break
				}
			}
			for _, elem := range m.Elements {
				if elem.Kind.Kind != wasm.ElemFuncs {
					startOK = false
					break
				}
				for _, fIdx := range elem.Kind.Funcs {
					if uint32(fIdx) == uint32(sl) {
						startOK = false
						break
					}
				}
				if !startOK {
					break
				}
			}
			if startOK {
				exprHasRefFunc := func(e wasm.Expr) bool {
					if bytes.IndexByte(e.BodyBytes, 0xd2) >= 0 {
						return true
					}
					for _, in := range e.Instrs {
						if in.Kind == wasm.InstrRefFunc {
							return true
						}
					}
					return false
				}
				for i := range m.Globals {
					if exprHasRefFunc(m.Globals[i].Init) {
						startOK = false
						break
					}
				}
				if startOK {
					for i := range m.Tables {
						if m.Tables[i].Init != nil && exprHasRefFunc(*m.Tables[i].Init) {
							startOK = false
							break
						}
					}
				}
			}
			if startOK {
				startLocal = sl
			}
		}
	}
	startCalled := false
	var imm wasm.InstructionImmediate
	for i := 0; i < numFuncs; i++ {
		body := compact.bodyBytes(m, i)
		if len(body) == 0 {
			continue
		}
		hasSet := bytes.IndexByte(body, 0x24) >= 0
		if !hasSet && (startLocal < 0 || startCalled || (bytes.IndexByte(body, 0x10) < 0 && bytes.IndexByte(body, 0x12) < 0 && bytes.IndexByte(body, 0xd2) < 0)) {
			continue
		}
		r := wasm.NewReader(body)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return nil
			}
			if op == 0x24 {
				g, err := r.U32()
				if err != nil {
					return nil
				}
				if int(g) < nGlobals && writer[g] != -2 {
					if startLocal >= 0 && !startCalled && i == startLocal {
						if writer[g] == -1 {
							writer[g] = int32(startLocal)
						}
					} else {
						writer[g] = -2
						rem--
						if rem <= 0 {
							return nil
						}
					}
				}
				continue
			}
			if startLocal >= 0 && !startCalled && (op == 0x10 || op == 0x12 || op == 0xd2) {
				idx, err := r.U32()
				if err != nil {
					return nil
				}
				if idx == uint32(startLocal) {
					startCalled = true
				}
				continue
			}
			if classifier.ClassifyInto(r, op, &imm) != nil {
				return nil
			}
		}
	}
	if startCalled && startLocal >= 0 {
		for g := range writer {
			if writer[g] == int32(startLocal) {
				writer[g] = -2
				rem--
			}
		}
	}
	if rem <= 0 {
		return nil
	}
	return writer
}

func scanModuleGlobalScoresFast(m *wasm.Module, compact *compactLazyCode, classifier *wasm.ModuleInstructionClassifier, numFuncs, nGlobals int) ([]int64, []int32) {
	if nGlobals <= 0 || numFuncs <= 0 {
		return nil, nil
	}
	scores := make([]int64, nGlobals)
	owner := initPrivateGlobalOwner(m, nGlobals)
	ownerValid := true
	var imm wasm.InstructionImmediate
	var isLoop [64]bool
	any := false
	for i := 0; i < numFuncs; i++ {
		body := compact.bodyBytes(m, i)
		if len(body) == 0 {
			continue
		}
		if bytes.IndexByte(body, 0x23) < 0 && bytes.IndexByte(body, 0x24) < 0 {
			continue
		}
		r := wasm.NewReader(body)
		depth := 0
		loopDepth := 0
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				ownerValid = false
				break
			}
			switch op {
			case 0x02, 0x04, 0x1f: // block, if, try_table
				if depth < len(isLoop) {
					isLoop[depth] = false
				}
				depth++
				if classifier.ClassifyInto(r, op, &imm) != nil {
					ownerValid = false
					goto nextFunc
				}
			case 0x03: // loop
				if depth < len(isLoop) {
					isLoop[depth] = true
				}
				depth++
				loopDepth++
				if classifier.ClassifyInto(r, op, &imm) != nil {
					ownerValid = false
					goto nextFunc
				}
			case 0x0b: // end
				if depth > 0 {
					depth--
					if depth < len(isLoop) && isLoop[depth] && loopDepth > 0 {
						loopDepth--
					}
				}
			case 0x23, 0x24: // global.get, global.set
				idx, err := r.U32()
				if err != nil {
					ownerValid = false
					goto nextFunc
				}
				if int(idx) < nGlobals {
					w := int64(loopWeight(loopDepth))
					if op == 0x24 {
						w *= 2
					}
					scores[idx] += w
					any = true
					if ownerValid && owner[idx] != -2 {
						if owner[idx] == -1 {
							owner[idx] = int32(i)
						} else if owner[idx] != int32(i) {
							owner[idx] = -2
						}
					}
				}
			default:
				if classifier.ClassifyInto(r, op, &imm) != nil {
					ownerValid = false
					goto nextFunc
				}
			}
		}
	nextFunc:
	}
	if !any {
		return nil, nil
	}
	hasPrivate := false
	if ownerValid {
		for _, o := range owner {
			if o >= 0 {
				hasPrivate = true
				break
			}
		}
	}
	if !hasPrivate {
		owner = nil
	}
	return scores, owner
}

// Close releases the MAP_JIT executable slab and all compiler state.
func (lc *LazyCompiler) Close() error {
	if lc == nil {
		return nil
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed {
		return nil
	}
	lc.closed = true
	var firstErr error
	if lc.jitArena != nil {
		if err := lc.jitArena.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		lc.jitArena = nil
	}
	return firstErr
}
