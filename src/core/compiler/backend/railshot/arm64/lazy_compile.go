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
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

type compactLazyFunc struct {
	bodyOff        uint32
	bodyLen        uint32
	localDeclBytes uint32
}

// LazyCompiler implements Railshot v2's per-function / reachable-subset lazy
// compilation on top of off-heap Arena A (reclaimable scratch) and Arena B
// (contiguous MAP_JIT incremental executable slab).
type LazyCompiler struct {
	m              *wasm.Module
	numFuncs       int
	wasmSource     []byte
	compactCode    []compactLazyFunc
	opts           CompileOptions
	policy         CodegenPolicy
	sidetable      *wasm.ModuleSidetable
	analysis       *wasm.ValidatedModuleAnalysis
	immutableTable immutableTableHint
	importedFuncs  int
	nGlobals       int
	guardMode      bool
	boundsFacts    bool

	jitArena *coreruntime.JITArena

	mu                  sync.Mutex
	compiled            []atomic.Uint32
	entry               []int
	internalEntry       []int
	hostAdapters        []bool
	hostAdaptersReady   bool
	calleeHints         []funcHints
	compiledCount       atomic.Int32
	requiresLSE         atomic.Bool
	tableTargetsQueued  bool
	classifierReady     bool
	classifier          wasm.ModuleInstructionClassifier
	moduleTypesReady    bool
	moduleTypes         moduleTypeCache
	totalBodyBytes      int
	gcHelperUses        uint64
	atomicHelperUses    uint8
	directPrepared      []uint64
	directPreparedLight []uint64
	directPreparedBound []uint64
	boundedSafe         []uint64
	boundedWork         []uint16
	boundedDepth        []uint8
	closed              bool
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
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, sidetable *wasm.ModuleSidetable, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	if opts.SyncHostSlots < coreruntime.MaxHostArity || opts.SyncHostSlots > coreruntime.MaxSyncHostSlots {
		return nil, fmt.Errorf("arm64: synchronous host slot capacity %d is outside %d..%d", opts.SyncHostSlots, coreruntime.MaxHostArity, coreruntime.MaxSyncHostSlots)
	}
	opts.SyncHostCalls = opts.SyncHostCalls || opts.GCStructHelpers || opts.GCArrayHelpers || moduleUsesSyncHostCalls(m, opts.ImportBindings)

	selection := opts.Selection
	if !optimizationBindings.Owns(selection) {
		var err error
		selection, err = optimizationBindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
		if err != nil {
			return nil, fmt.Errorf("arm64: %w", err)
		}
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
	if totalBody < 16<<10 && m.TagCount() == 0 {
		slabBytes = totalBody*16 + 256<<10
		if slabBytes < 1<<20 {
			slabBytes = 1 << 20
		}
	} else {
		slabBytes = totalBody*16 + 1<<20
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
			hint.monomorphicTarget = immutableLocalTableTarget(m)
		}
		immTable = hint
	}
	entry, internalEntry := shared.ModuleEntries(n)
	return &LazyCompiler{
		m:              m,
		numFuncs:       n,
		opts:           opts,
		policy:         policy,
		sidetable:      sidetable,
		analysis:       analysis,
		immutableTable: immTable,
		importedFuncs:  m.ImportedFuncCount(),
		nGlobals:       m.GlobalCount(),
		guardMode:      opts.ElideBoundsChecks,
		boundsFacts:    policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts,
		jitArena:       arena,
		compiled:       make([]atomic.Uint32, n),
		entry:          entry,
		internalEntry:  internalEntry,
		totalBodyBytes: totalBody,
	}, nil
}

// CompactCode replaces pointer-rich m.Code ([]wasm.Func + LocalRuns) with a
// pointer-free 12-byte-per-function offset table backed by wasmBytes, cutting
// post-compile retained heap and GC pointer scanning on large modules.
func (lc *LazyCompiler) CompactCode(wasmBytes []byte) {
	if lc == nil || lc.m == nil || len(lc.m.Code) < 256 || len(wasmBytes) == 0 || uint64(len(wasmBytes)) > uint64(^uint32(0)) {
		return
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed || lc.compactCode != nil || len(lc.m.Code) != lc.numFuncs {
		return
	}
	basePtr := uintptr(unsafe.Pointer(unsafe.SliceData(wasmBytes)))
	totalLen := uintptr(len(wasmBytes))
	compact := make([]compactLazyFunc, lc.numFuncs)
	for i := range lc.m.Code {
		body := lc.m.Code[i].BodyBytes
		decl := lc.m.Code[i].LocalDeclBytes
		if len(body) == 0 {
			return
		}
		off := uintptr(unsafe.Pointer(unsafe.SliceData(body))) - basePtr
		if off > totalLen || uintptr(len(body)) > totalLen-off || uintptr(decl) > off {
			return
		}
		compact[i] = compactLazyFunc{
			bodyOff:        uint32(off),
			bodyLen:        uint32(len(body)),
			localDeclBytes: decl,
		}
	}
	lc.compactCode = compact
	lc.wasmSource = wasmBytes
	lc.m.Code = nil
}

func (lc *LazyCompiler) bodyBytesLocked(fIdx int) []byte {
	if lc.compactCode != nil {
		c := lc.compactCode[fIdx]
		return lc.wasmSource[c.bodyOff : c.bodyOff+c.bodyLen]
	}
	return lc.m.Code[fIdx].BodyBytes
}

func (lc *LazyCompiler) materializeBatchLocked(batch []int) error {
	if lc.compactCode == nil {
		return nil
	}
	if lc.m.Code == nil {
		lc.m.Code = make([]wasm.Func, lc.numFuncs)
	}
	for _, fIdx := range batch {
		if len(lc.m.Code[fIdx].BodyBytes) != 0 {
			continue
		}
		c := lc.compactCode[fIdx]
		locals, err := wasm.DecodeLocals(lc.wasmSource[c.bodyOff-c.localDeclBytes : c.bodyOff])
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d locals: %w", fIdx, err)
		}
		lc.m.Code[fIdx] = wasm.Func{
			Locals:         locals,
			LocalDeclBytes: c.localDeclBytes,
			BodyBytes:      lc.wasmSource[c.bodyOff : c.bodyOff+c.bodyLen],
		}
	}
	return nil
}

// PreparedIsolatedTables reports whether table 0 is local, unexported, and
// statically proven immutable by validation analysis.
func (lc *LazyCompiler) PreparedIsolatedTables() bool {
	return lc != nil && lc.immutableTable.local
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
	if lc.compactCode != nil && lc.m.Code == nil {
		lc.m.Code = make([]wasm.Func, lc.numFuncs)
	}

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

	batch := lc.collectReachableUncompiledLocked(roots)
	if len(batch) == 0 {
		return 0, nil
	}
	if err := lc.materializeBatchLocked(batch); err != nil {
		return 0, err
	}

	if err := lc.compileAndPublishBatchLocked(batch); err != nil {
		return 0, err
	}
	return len(batch), nil
}

func (lc *LazyCompiler) collectReachableUncompiledLocked(roots []int) []int {
	n := len(lc.m.Code)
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
	const callScanMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasCallRef | wasm.ValidatedFuncUsesRefFunc
	hasAnalysis := lc.analysis != nil && lc.analysis.ValidFor(lc.m)
	for head := 0; head < len(queue); head++ {
		fIdx := queue[head]
		if hasAnalysis && lc.analysis.Func(fIdx).Flags&callScanMask == 0 {
			continue
		}
		body := lc.bodyBytesLocked(fIdx)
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

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int) error {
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
	if maxBody >= 2048 || len(batch) >= 16 {
		scratchArena = acquireLazyScratchArena()
		defer releaseLazyScratchArena(scratchArena)
	}
	sc := owner.prepare(defaultStackArenaCap)
	sc.mappedOperands = shouldMapOperands(maxBody)
	if sc.mappedOperands {
		defer sc.finishStackWorker()
	} else if sc.stackCap == defaultStackArenaCap {
		defer sc.cacheInitialStackChunk()
	}
	sc.classifier = lc.classifier
	sc.moduleTypes = lc.moduleTypes
	sc.hostSegmentProofs = lc.opts.HostSegmentProofs

	var scanner byteBodyScanner
	var sparseAccum shared.GlobalHintAccumulator
	elig := newGlobalEligibilityTracker(lc.nGlobals)
	var localScoresBuf []uint32
	var localLastGetsBuf []uint32
	var localEvents shared.LocalEventTape
	moduleEH := lc.m.TagCount() != 0
	collectLoopIntConsts := lc.policy.EnabledOption(optLoopIntConst)
	collectLoopMemoryBases := lc.policy.EnabledOption(optLoopMemoryBase)

	results := make([]lazyCompiledFunc, len(batch))
	totalEmitBytes := 0
	anyComplexBounded := false
	n := len(lc.m.Code)
	moduleHasTailCall := lc.analysis != nil && lc.analysis.ValidFor(lc.m) && lc.analysis.Flags()&wasm.ValidatedFuncHasTailCall != 0

	// Wave 2B: when compiling a multi-function batch (or single-function recursive module),
	// populate per-batch calleeHints (hintPreservesCallerPins) and build a batch-scoped
	// inlineTargetTable so lazy execution gets full leaf inlining and pin-preserving calls
	// without touching dead functions.
	var inlineTargets inlineTargetTable
	var calleeHints []funcHints
	const anyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	hasAnyCall := lc.analysis == nil || !lc.analysis.ValidFor(lc.m) || lc.analysis.Flags()&anyCallMask != 0
	if hasAnyCall && (len(batch) > 1 || n == 1 || lc.calleeHints != nil) {
		if lc.calleeHints == nil {
			lc.calleeHints = make([]funcHints, n)
		}
		calleeHints = lc.calleeHints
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
			// Preserve call-site counts accumulated by earlier functions in this batch.
			prevSites := calleeHints[fIdx].inlineCallSites
			prevRefs := calleeHints[fIdx].directCallRefs
			prevLoopCall := calleeHints[fIdx].flags.has(hintHasInlineLoopCall)
			calleeHints[fIdx] = h.funcHints
			calleeHints[fIdx].inlineCallSites = prevSites
			calleeHints[fIdx].directCallRefs = prevRefs
			if prevLoopCall {
				calleeHints[fIdx].flags.set(hintHasInlineLoopCall)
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
		allowTail := buildfeatures.TailCall != 0 && lc.policy.EnabledOption(optTailLoopInline) &&
			!profileEnabled && !lc.opts.Interruptible && lc.opts.GCFrameRoots == nil &&
			len(lc.opts.CustomInstructions) == 0 && !lc.opts.SourceMaps && !lc.opts.UnwindMaps
		inlineTargets = buildInlineTargetsForBatch(lc.m, calleeHints, batch, lc.policy, lc.classifier, allowTail)
	}
	sc.adapterBacklinkKnown = true
	sc.adapterBacklink = moduleHasTailCall

	for bi, fIdx := range batch {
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
		if nLocals > 64 && !intervalStorage {
			scoreCount = 64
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

		if calleeHints != nil {
			h.flags.assign(hintPreservesCallerPins, calleeHints[fIdx].flags.has(hintPreservesCallerPins))
		}

		// Reserve per-function assembler buffer in off-heap ScratchArena (Arena A)
		// for large functions/batches, avoiding Go-heap churn; small batches use
		// a tiny slice without paying an mmap(4 MiB) syscall.
		asmNeed := asmCapForBody(len(lc.m.Code[fIdx].BodyBytes))
		if scratchArena != nil {
			if buf := scratchArena.AllocAligned(asmNeed, 16); buf != nil {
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
		fnCode, rl, internalOff, err := compileFunc(
			lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx,
			needAdapter,
			lc.guardMode, lc.boundsFacts, lc.opts.Interruptible,
			nil, // no module-global pins in lazy mode so functions compile independently
			&h, lc.immutableTable,
			lc.opts.ImportBindings, lc.opts.SyncHostCalls, lc.opts.SyncHostSlots,
			lc.opts.GCTypeSubtypingRefTest, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers,
			lc.opts.GCFrameRoots.Function(fIdx), lc.opts.CustomInstructions,
			nil, inlineTargets, calleeHints, lc.policy, sc,
		)
		if err != nil {
			return fmt.Errorf("arm64: lazy function %d: %w", fIdx, err)
		}
		if sc.fnState.requiresLSE {
			lc.requiresLSE.Store(true)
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

	// Publish the entire batch directly into the contiguous MAP_JIT slab under
	// a single pthread_jit_write_protect_np toggle + sys_icache_invalidate.
	_, _, err := lc.jitArena.PublishBatchAtOffset(totalEmitBytes, 16, func(slab []byte, startOff int) (int, error) {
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
				for i := range results {
					if lc.analysis.Func(results[i].localIdx).Flags&wasm.ValidatedFuncUsesMemoryGrow != 0 {
						batchGrowsMemory = true
						break
					}
				}
			}
		}
		for i := range results {
			cur = (cur + 15) &^ 15
			fIdx := results[i].localIdx
			lc.entry[fIdx] = cur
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
			lc.internalEntry[fIdx] = int(flags | uint(cur+results[i].internalOff))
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
		return err
	}

	for i := range results {
		lc.compiled[results[i].localIdx].Store(1)
	}
	lc.compiledCount.Add(int32(len(results)))
	return nil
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

// buildInlineTargetsForBatch mirrors buildInlineTargets over a single lazy batch
// in O(len(batch)) time, keeping standalone bodies available for future batches.
func buildInlineTargetsForBatch(m *wasm.Module, allHints []funcHints, batch []int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, allowTail bool) inlineTargetTable {
	if !policy.EnabledOption(optInline) || len(batch) == 0 {
		return inlineTargetTable{}
	}
	hasCall := false
	for _, i := range batch {
		if allHints[i].flags.has(hintHasCall) {
			hasCall = true
			break
		}
	}
	if !hasCall {
		return inlineTargetTable{}
	}
	importedFuncs := m.ImportedFuncCount()
	if uint64(len(m.Code)) > uint64(^uint32(0)) {
		return inlineTargetTable{}
	}
	candidateCount, typeCount := 0, 0
	var slots []uint32
	for _, i := range batch {
		ft, facts, ok := inlineTargetFacts(m, allHints, i, policy, classifier, allowTail)
		if !ok {
			continue
		}
		if slots == nil {
			slots = make([]uint32, len(m.Code))
		}
		slots[i] = 1
		if facts.boundedTuple {
			slots[i] = 2
		}
		candidateCount++
		add := int(allHints[i].localCount) + len(ft.Results)
		if add < 0 || typeCount > int(^uint32(0))-add {
			return inlineTargetTable{}
		}
		typeCount += add
	}
	if candidateCount == 0 || candidateCount >= int(inlineTargetInvalid) {
		return inlineTargetTable{}
	}
	data := &inlineTargetData{
		slots:   slots,
		targets: make([]inlineTarget, 0, candidateCount),
		types:   make([]machineType, 0, typeCount),
	}
	targets := inlineTargetTable{first: importedFuncs, data: data, classifier: classifier}
	for _, i := range batch {
		candidate := slots[i]
		if candidate == 0 {
			continue
		}
		ft, facts, _ := inlineTargetBaseFacts(m, allHints, i)
		facts.boundedTuple = candidate == 2
		h := allHints[i]
		localStart := len(data.types)
		for _, p := range ft.Params {
			data.types = append(data.types, mtOf(p))
		}
		for _, run := range m.Code[i].Locals.Runs {
			for k := 0; k < int(run.Count); k++ {
				data.types = append(data.types, mtOf(run.Type))
			}
		}
		localEnd := len(data.types)
		for _, result := range ft.Results {
			data.types = append(data.types, mtOf(result))
		}
		resultEnd := len(data.types)
		res0 := mtNone
		if len(ft.Results) > 0 {
			res0 = data.types[localEnd]
		}
		params := uint32(facts.params)
		if allowTail && tailLoopInlineCandidate(m, allHints, i, policy) {
			params |= inlineTailLoopFlag
			facts.hasControlFlow = true
		}
		if recursiveInlineCandidate(m, allHints, i, facts, policy) {
			params |= inlineRecursiveFlag
		}
		zeroMask := uint8(0)
		if buildfeatures.TailCall != 0 && params&inlineTailLoopFlag != 0 {
			zeroMask = tailInlineZeroMask(m.Code[i].BodyBytes, facts.params, int(h.localCount), targets.classifier)
		}
		data.targets = append(data.targets, inlineTarget{
			body:           m.Code[i].BodyBytes,
			globalIdx:      importedFuncs + i,
			localDeclBytes: m.Code[i].LocalDeclBytes,
			typeStart:      uint32(localStart),
			localTypeEnd:   uint32(localEnd),
			resultTypeEnd:  uint32(resultEnd),
			params:         params,
			res0:           res0,
			tailZeroMask:   zeroMask,
			touchesMem:     facts.touchesMem,
			touchesGlob:    facts.touchesGlobal,
			hasCtrl:        facts.hasControlFlow,
			omitStandalone: false, // lazy mode retains standalone bodies for future batches
			scalarLeaf: facts.regABIIntOnly && facts.params <= 4 && facts.results == 1 && facts.declaredLocals == 0 &&
				!facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && readonlyIntegerScalarBody(m.Code[i].BodyBytes, targets.classifier),
			pairLeaf: facts.regABIIntOnly && facts.params <= 4 && facts.results == 2 && facts.declaredLocals == 0 &&
				facts.calleeCount == 0 && !facts.hasControlFlow && !facts.touchesMem && !facts.touchesGlobal && len(m.Code[i].BodyBytes) <= 16 &&
				shared.IsStraightLineBlock(wasm.NewReader(m.Code[i].BodyBytes), targets.classifier),
			tupleControl: (facts.hasLoop || facts.bodyBytes > inlineMaxBytes) && facts.inlineIntegerTuple(policy),
		})
		data.slots[i] = uint32(len(data.targets))
	}
	return targets
}

// resolveBatchBoundedPreparedEntriesLocked mirrors resolveBoundedPreparedEntries
// across lazy batches so bounded direct/call_indirect dispatchers (e.g.
// immutable-table dispatchers compiled after their table targets) receive
// directPreparedBounded parity with eager compilation without scanning dead functions.
func (lc *LazyCompiler) resolveBatchBoundedPreparedEntriesLocked(hints []funcHints, results []lazyCompiledFunc) {
	candidates := lc.directPreparedBound
	if len(candidates) == 0 || len(results) == 0 || len(hints) == 0 {
		return
	}
	m := lc.m
	n := len(m.Code)
	var tableTargets []uint64
	var tableTargetsOK bool
	for i := range results {
		fIdx := results[i].localIdx
		if directPreparedMarked(candidates, fIdx) && fIdx < len(hints) && hints[fIdx].flags.has(hintHasNonDirectCall) {
			tableTargets, tableTargetsOK = immutablePreparedTableTargets(m, lc.immutableTable)
			break
		}
	}
	if lc.boundedSafe == nil {
		lc.boundedSafe = make([]uint64, len(candidates))
		lc.boundedWork = make([]uint16, n)
		lc.boundedDepth = make([]uint8, n)
	}
	safe := lc.boundedSafe
	work := lc.boundedWork
	depth := lc.boundedDepth
	for i := range results {
		if results[i].directPreparedBounded {
			fIdx := results[i].localIdx
			bodyBytes := len(m.Code[fIdx].BodyBytes)
			if bodyBytes > 0 && bodyBytes <= maxBoundedPreparedBodyBytes {
				safe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
				work[fIdx] = uint16(bodyBytes)
				depth[fIdx] = 1
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range results {
			fIdx := results[i].localIdx
			if !directPreparedMarked(candidates, fIdx) || directPreparedMarked(safe, fIdx) || fIdx >= len(hints) {
				continue
			}
			h := hints[fIdx]
			if h.hasUnsupportedDynamicCall() || h.flags.has(hintHasLoop) {
				continue
			}
			bodyBytes := len(m.Code[fIdx].BodyBytes)
			if bodyBytes == 0 || bodyBytes > maxBoundedPreparedBodyBytes {
				continue
			}
			candidateWork, candidateDepth := bodyBytes, 1
			admit := true
			for _, rl := range results[i].relocs {
				target := int(rl.target)
				if rl.target == invalidCallRelocField || target >= n || !directPreparedMarked(safe, target) {
					admit = false
					break
				}
				candidateWork += int(work[target])
				candidateDepth = max(candidateDepth, int(depth[target])+1)
			}
			if !admit {
				continue
			}
			if h.flags.has(hintHasNonDirectCall) {
				if !tableTargetsOK {
					continue
				}
				maxTargetWork, maxTargetDepth := 0, 0
				for target := 0; target < n; target++ {
					if !directPreparedMarked(tableTargets, target) {
						continue
					}
					if !directPreparedMarked(safe, target) {
						admit = false
						break
					}
					maxTargetWork = max(maxTargetWork, int(work[target]))
					maxTargetDepth = max(maxTargetDepth, int(depth[target]))
				}
				if !admit {
					continue
				}
				candidateWork += maxTargetWork * (bodyBytes / 2)
				candidateDepth = max(candidateDepth, maxTargetDepth+1)
			}
			if candidateWork > maxBoundedPreparedWorkBytes || candidateDepth > maxBoundedPreparedCallDepth {
				continue
			}
			safe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
			work[fIdx] = uint16(candidateWork)
			depth[fIdx] = uint8(candidateDepth)
			results[i].directPreparedBounded = true
			changed = true
		}
	}
}
