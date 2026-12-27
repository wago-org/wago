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
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

type compactLazyFunc struct {
	bodyOff        uint32
	bodyLen        uint32
	localDeclBytes uint32
}

type compactLazyCode struct {
	source []byte
	spans  []compactLazyFunc
}

func (c *compactLazyCode) compact(m *wasm.Module, numFuncs int, wasmBytes []byte) {
	if c.spans != nil || m == nil || len(m.Code) < 256 || len(m.Code) != numFuncs ||
		len(wasmBytes) == 0 || uint64(len(wasmBytes)) > uint64(^uint32(0)) {
		return
	}
	basePtr := uintptr(unsafe.Pointer(unsafe.SliceData(wasmBytes)))
	totalLen := uintptr(len(wasmBytes))
	spans := make([]compactLazyFunc, numFuncs)
	for i := range m.Code {
		body := m.Code[i].BodyBytes
		decl := m.Code[i].LocalDeclBytes
		if len(body) == 0 {
			return
		}
		off := uintptr(unsafe.Pointer(unsafe.SliceData(body))) - basePtr
		if off > totalLen || uintptr(len(body)) > totalLen-off || uintptr(decl) > off {
			return
		}
		spans[i] = compactLazyFunc{
			bodyOff:        uint32(off),
			bodyLen:        uint32(len(body)),
			localDeclBytes: decl,
		}
	}
	c.spans = spans
	c.source = wasmBytes
	m.Code = nil
}

func (c *compactLazyCode) bodyBytes(m *wasm.Module, fIdx int) []byte {
	if c.spans != nil {
		s := c.spans[fIdx]
		return c.source[s.bodyOff : s.bodyOff+s.bodyLen]
	}
	return m.Code[fIdx].BodyBytes
}

func (c *compactLazyCode) ensureCodeSlice(m *wasm.Module, numFuncs int) {
	if c.spans != nil && m.Code == nil {
		m.Code = make([]wasm.Func, numFuncs)
	}
}

func (c *compactLazyCode) materializeBatch(m *wasm.Module, numFuncs int, batch []int) error {
	if c.spans == nil {
		return nil
	}
	c.ensureCodeSlice(m, numFuncs)
	for _, fIdx := range batch {
		if len(m.Code[fIdx].BodyBytes) != 0 {
			continue
		}
		s := c.spans[fIdx]
		locals, err := wasm.DecodeLocals(c.source[s.bodyOff-s.localDeclBytes : s.bodyOff])
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d locals: %w", fIdx, err)
		}
		m.Code[fIdx] = wasm.Func{
			Locals:         locals,
			LocalDeclBytes: s.localDeclBytes,
			BodyBytes:      c.source[s.bodyOff : s.bodyOff+s.bodyLen],
		}
	}
	return nil
}

// LazyCompiler implements Railshot v2's per-function / reachable-subset lazy
// compilation on AMD64 using an incremental contiguous executable JITArena.
type LazyCompiler struct {
	m                *wasm.Module
	numFuncs         int
	totalBodyBytes   int
	opts             CompileOptions
	policy           CodegenPolicy
	analysis         *wasm.ValidatedModuleAnalysis
	immutableTables  []immutableTableHint
	importedFuncs    int
	nGlobals         int
	guardMode        bool
	boundsFacts      bool
	moduleHasSIMD    bool
	taskDirectCalls  bool
	guardVecEligible bool
	guardVectorCache bool
	calleeSavedGP    regMask
	calleeSavedFP    regMask

	jitArena *coreruntime.JITArena

	compiled          []atomic.Uint32
	compiledCount     atomic.Int32
	usedAMD64Features atomic.Uint32
	requiresBMI2      atomic.Bool

	mu                   sync.Mutex
	compact              compactLazyCode
	modGlobals           []moduleGlobalPin
	privateGlobalOwner   []int32
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int
	modGlobalsReady      bool
	entry                []int
	internalEntry        []int
	hostAdapters         []bool
	hostAdaptersReady    bool
	calleeHints          []funcHints
	calleeHintsReady     []bool
	calleeClobbers       []irCalleeClobber
	funcWave             []uint32
	nextBatchWave        uint32
	directPreparedBound  []uint64
	boundedSafe          []uint64
	boundedWork          []uint16
	boundedDepth         []uint8
	tableTargetsQueued   bool
	classifierReady      bool
	classifier           wasm.ModuleInstructionClassifier
	moduleTypesReady     bool
	moduleTypes          moduleTypeCache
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

// NewLazyCompiler initializes a lazy AMD64 compiler for a validated module.
// Zero machine code is emitted and zero executable pages are faulted.
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	return NewLazyCompilerWithEntries(m, opts, analysis, nil, nil)
}

// NewLazyCompilerWithEntries initializes a lazy AMD64 compiler using pre-allocated
// entry and internalEntry slices when provided.
func NewLazyCompilerWithEntries(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis, entry, internalEntry []int) (*LazyCompiler, error) {
	if !opts.AMD64FeaturesSet {
		opts.AMD64Features = shared.AMD64ModernBaseline | shared.AMD64BMI2
	}
	if opts.AMD64Features&^shared.AMD64KnownFeatures != 0 {
		return nil, fmt.Errorf("amd64: unknown CPU features")
	}
	opts.AMD64Features = opts.AMD64Features.Normalize()
	if opts.AMD64FeaturesSet {
		var allowed uint8
		if opts.AMD64Features.Has(shared.AMD64BMI1) {
			allowed |= shared.BitCountTZCNT
		}
		if opts.AMD64Features.Has(shared.AMD64LZCNT) {
			allowed |= shared.BitCountLZCNT
		}
		if opts.AMD64Features.Has(shared.AMD64POPCNT) {
			allowed |= shared.BitCountPOPCNT
		}
		opts.BitCountFeatures &= allowed
	}
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	if opts.SyncHostSlots < coreruntime.MaxHostArity || opts.SyncHostSlots > coreruntime.MaxSyncHostSlots {
		return nil, fmt.Errorf("amd64: synchronous host slot capacity %d is outside %d..%d", opts.SyncHostSlots, coreruntime.MaxHostArity, coreruntime.MaxSyncHostSlots)
	}
	opts.SyncHostCalls = opts.SyncHostCalls || opts.GCStructHelpers || opts.GCArrayHelpers || moduleUsesSyncHostCalls(m, opts.ImportBindings)

	selection, err := resolveSelection(opts)
	if err != nil {
		return nil, fmt.Errorf("amd64: %w", err)
	}
	policy := shared.DefaultCodegenPolicy(selection)
	if !nativeCompactionDisabled && opts.CompactNative {
		policy = shared.CompactCodegenPolicy(selection)
	}

	n := len(m.Code)
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	// Reserve a contiguous virtual slab within AMD64's +/-2 GiB rel32 range.
	// Physical pages stay unfaulted (0 RSS) until written.
	var slabBytes int
	hasEH := m.TagCount() != 0 || (analysis != nil && analysis.ValidFor(m) && analysis.Flags()&wasm.ValidatedFuncUsesExceptionHandling != 0)
	if totalBody < 16<<10 && !hasEH {
		slabBytes = totalBody*20 + n*4096 + 256<<10
		if slabBytes < 1<<20 {
			slabBytes = 1 << 20
		}
	} else {
		slabBytes = totalBody*20 + n*4096 + 2<<20
		if slabBytes < 8<<20 {
			slabBytes = 8 << 20
		}
	}
	if slabBytes > 256<<20 {
		slabBytes = 256 << 20
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("amd64: lazy jit arena: %w", err)
	}

	var immTables []immutableTableHint
	if analysis != nil && analysis.ValidFor(m) &&
		policy.EnabledOption(optImmutableTable) &&
		m.ImportedTableCount() == 0 && m.ImportedFuncCount() == 0 && len(m.Tables) == 1 && !moduleExportsTable(m, 0) &&
		analysis.Flags()&(wasm.ValidatedFuncUsesReferenceTypes|wasm.ValidatedFuncUsesTableGrow|wasm.ValidatedFuncUsesBulkMemory) == 0 {
		tableType, tableTyped := immutableLocalTableTypeWithPolicy(m, 0, policy)
		hint := immutableTableHint{
			local:             true,
			internalEntries:   !shared.LocalFuncRefsMayEscape(m),
			typeKey:           tableType,
			typed:             tableTyped,
			monomorphicTarget: -1,
		}
		if immutableLocalTableEntries(m, 0) {
			hint.monomorphicTarget = immutableLocalTableTarget(m, 0)
		}
		immTables = []immutableTableHint{hint}
	}
	hasSIMD := analysis != nil && analysis.ValidFor(m) && analysis.Flags()&wasm.ValidatedFuncUsesSIMD != 0
	hasAnalysis := analysis != nil && analysis.ValidFor(m)
	mem0, hasMem0 := m.MemoryType(0)
	taskDirectCalls := opts.Interruptible && !coreruntime.NativeCancellationSchedulerAvailable() &&
		m.ImportedFuncCount() == 0 && m.TableCount() == 0 && m.MemCount() <= 1 && m.TagCount() == 0 &&
		!opts.SyncHostCalls && !opts.GCTypeSubtypingRefTest && opts.GCFrameRoots == nil &&
		len(opts.Codegen.Module.GCTypeLayouts) == 0 && len(opts.CustomInstructions) == 0 &&
		(!hasMem0 || !mem0.Shared) &&
		hasAnalysis && analysis.Flags()&(wasm.ValidatedFuncHasIndirectCall|wasm.ValidatedFuncHasCallRef) == 0
	guardVecEligible := opts.ElideBoundsChecks && guardVectorCacheEnabled && !profileEnabled &&
		(!opts.Interruptible || taskDirectCalls) && opts.GCFrameRoots == nil &&
		len(opts.Codegen.Module.GCTypeLayouts) == 0 && len(opts.CustomInstructions) == 0 &&
		hasMem0 && !mem0.Shared && !mem0.Limits.Addr64 && len(m.Memories) > 0 &&
		m.ImportedFuncCount() == 0 && m.ImportedMemCount() == 0 && m.TableCount() == 0 && m.TagCount() == 0 &&
		hasAnalysis && analysis.Flags()&(wasm.ValidatedFuncHasIndirectCall|wasm.ValidatedFuncHasCallRef) == 0
	guardVectorCache := false
	if guardVecEligible {
		tryInt := integerMapLoopEnabled && opts.AMD64Features.Has(shared.AMD64SSE41)
		tryAbs := absReduceLoopEnabled && opts.AMD64Features.Has(shared.AMD64SSSE3)
		if tryInt || tryAbs {
			for fIdx := range m.Code {
				data := m.Code[fIdx].BodyBytes
				if len(data) <= 32768 && bytes.IndexByte(data, 0x03) >= 0 && bytes.IndexByte(data, 0x28) >= 0 {
					if (tryInt && (bytes.IndexByte(data, 0x36) >= 0 || bytes.IndexByte(data, 0x3a) >= 0 || bytes.IndexByte(data, 0x3b) >= 0 || bytes.IndexByte(data, 0x38) >= 0 || bytes.IndexByte(data, 0x39) >= 0)) ||
						(tryAbs && bytes.IndexByte(data, 0x75) >= 0) {
						guardVectorCache = true
						break
					}
				}
			}
		}
	}
	var csGP, csFP regMask
	const lazyAnyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	lazyHasAnyCall := !hasAnalysis || analysis.Flags()&lazyAnyCallMask != 0
	lazyHasUnsupportedDyn := hasAnalysis && analysis.Flags()&wasm.ValidatedFuncHasCallRef != 0
	if calleeSavedABIEnabled && lazyHasAnyCall && !lazyHasUnsupportedDyn && !profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative &&
		opts.GCFrameRoots == nil && !opts.GCStructHelpers && !opts.GCArrayHelpers && !opts.GCV6ABI {
		csGP = calleeSavedGPBaseMask
		if opts.ElideBoundsChecks && !guardVectorCache && (!hasMem0 || !mem0.Shared) {
			csGP = calleeSavedGPGuardMask
		}
		if hasEH {
			csGP = csGP.remove(RBP)
		}
		if !hasSIMD {
			csFP = calleeSavedFPBaseMask
		}
	}
	if len(entry) != n || len(internalEntry) != n {
		entry, internalEntry = shared.ModuleEntries(n)
	}
	return &LazyCompiler{
		m:                m,
		numFuncs:         n,
		totalBodyBytes:   totalBody,
		opts:             opts,
		policy:           policy,
		analysis:         analysis,
		immutableTables:  immTables,
		importedFuncs:    m.ImportedFuncCount(),
		nGlobals:         m.GlobalCount(),
		guardMode:        opts.ElideBoundsChecks,
		boundsFacts:      policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts,
		moduleHasSIMD:    hasSIMD,
		taskDirectCalls:  taskDirectCalls,
		guardVecEligible: guardVecEligible,
		guardVectorCache: guardVectorCache,
		calleeSavedGP:    csGP,
		calleeSavedFP:    csFP,
		jitArena:         arena,
		compiled:         make([]atomic.Uint32, n),
		entry:            entry,
		internalEntry:    internalEntry,
	}, nil
}

// CompactCode replaces pointer-rich m.Code with a pointer-free span table.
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

// PreparedIsolatedTables reports whether table 0 is statically proven local and immutable.
func (lc *LazyCompiler) PreparedIsolatedTables() bool {
	return lc != nil && len(lc.immutableTables) > 0 && lc.immutableTables[0].local
}

// ResolvePreparedIsolatedTables reports whether NewLazyCompiler would mark
// table 0 as a local, unexported, immutable table for the given options.
func ResolvePreparedIsolatedTables(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (bool, error) {
	if analysis == nil || !analysis.ValidFor(m) ||
		m.ImportedTableCount() != 0 || m.ImportedFuncCount() != 0 || len(m.Tables) != 1 || moduleExportsTable(m, 0) ||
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

// ReserveBase reserves the contiguous slab and returns its fixed base address.
func (lc *LazyCompiler) ReserveBase() (uintptr, error) {
	return lc.jitArena.ReserveBase()
}

// Base returns the fixed slab base address (0 if ReserveBase not yet called).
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

// EntrySlices returns the shared entry and internalEntry offset slices.
func (lc *LazyCompiler) EntrySlices() (entry, internal []int) {
	return lc.entry, lc.internalEntry
}

// EnsureReachable compiles all uncompiled local functions reachable from roots
// in a single incremental batch.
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
		return 0, fmt.Errorf("amd64: lazy compiler closed")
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
				return 0, fmt.Errorf("amd64: lazy host adapter analysis: %w", err)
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

	prevTableTargetsQueued := lc.tableTargetsQueued
	batch := lc.collectReachableUncompiledLocked(roots)
	if len(batch) == 0 {
		return 0, nil
	}
	if err := lc.compact.materializeBatch(lc.m, lc.numFuncs, batch); err != nil {
		lc.tableTargetsQueued = prevTableTargetsQueued
		return 0, err
	}
	var skipRailIR []bool
	var exportLoopCalled []bool
	if isStart && len(roots) == 1 {
		skipRailIR, exportLoopCalled = lc.startOnlySkipAndLoopSetsLocked(roots[0], batch)
	}
	if err := lc.compileAndPublishBatchLocked(batch, skipRailIR, exportLoopCalled); err != nil {
		lc.tableTargetsQueued = prevTableTargetsQueued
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
					lc.enqueueTableTargetsLocked(enqueue)
				}
			}
		}
	}
	return queue
}

func (lc *LazyCompiler) enqueueTableTargetsLocked(enqueue func(int)) {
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
	literalWords          []uint64
	internalOff           int
	directPrepared        bool
	directPreparedBounded bool
}

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int, skipRailIR, exportLoopCalled []bool) error {
	n := len(lc.m.Code)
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
	owner := takeSerialCompileScratch()
	defer releaseSerialCompileScratch(owner)
	sc := owner.prepare(stackCap)
	sc.mappedOperands = shouldMapOperands(maxBody)
	sc.taskDirectCalls = lc.taskDirectCalls
	sc.lazyCompile = true
	sc.amd64Features = lc.opts.AMD64Features
	sc.asm.BitCountState = lc.opts.BitCountFeatures & 0x07
	sc.policy = lc.policy
	sc.classifier = lc.classifier
	sc.moduleTypes = lc.moduleTypes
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
		sc.guardVectorCache = false
		sc.lazyCompile = false
		sc.skipRailIR = false
		sc.calleeClobbers = nil
		sc.globalInitOnlyWriter = nil
		sc.startGlobalConsts = nil
		sc.startReachable = nil
		sc.startFuncIdx = -1
		sc.lastRailIRClobber = irCalleeClobber{}
	}()

	sc.guardVectorCache = lc.guardVectorCache

	memory64 := false
	if mt, ok := lc.m.MemoryType(0); ok {
		memory64 = mt.Limits.Addr64
	}
	moduleEH := lc.m.TagCount() != 0 || (lc.analysis != nil && lc.analysis.ValidFor(lc.m) && lc.analysis.Flags()&wasm.ValidatedFuncUsesExceptionHandling != 0)
	moduleHasTailCall := lc.analysis == nil || !lc.analysis.ValidFor(lc.m) || lc.analysis.Flags()&wasm.ValidatedFuncHasTailCall != 0
	collectLoopIntConsts := lc.policy.EnabledOption(optWideLoopIntConst)
	useLiteralIsland := moduleLiteralIsland(lc.policy)

	var scanner byteBodyScanner
	elig := newGlobalEligibilityTracker(lc.nGlobals)
	var sparseAccum shared.GlobalHintAccumulator
	var localEvents shared.LocalEventTape
	var localScoresBuf []uint32
	var localLastGetsBuf []uint32

	// Populate per-batch calleeHints and build a batch-scoped inlineTargetTable
	// so lazy execution gets full leaf/tuple/tail-loop inlining without touching
	// dead functions.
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
				batchOwner = initPrivateGlobalOwnerAMD64(lc.m, lc.nGlobals)
			}
		}
		for _, fIdx := range batch {
			ft, ok := lc.m.LocalFuncType(fIdx)
			if !ok {
				return fmt.Errorf("amd64: lazy function %d: unknown function type", fIdx)
			}
			nLocals, err := countLocals(ft.Params, lc.m.Code[fIdx].Locals)
			if err != nil {
				return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
			}
			h := funcHintView{}
			h.nLocals = nLocals
			h.localCount = uint16(nLocals)
			sparseAccum.Reset(lc.nGlobals)
			h, _, _, err = scanner.scanFuncBodyWithLoopIntConsts(
				lc.m.Code[fIdx], nLocals, lc.nGlobals,
				uint32(lc.importedFuncs+fIdx), h, &elig, memory64, lc.m, &lc.classifier,
				lc.opts.Codegen.Module.GCTypeLayouts, lc.opts.GCStructHelpers,
				calleeHints, lc.importedFuncs, &sparseAccum, false,
			)
			if err != nil {
				return fmt.Errorf("amd64: lazy function %d pre-hints: %w", fIdx, err)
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
			prevSites := calleeHints[fIdx].inlineCallSites
			calleeHints[fIdx] = h.funcHints
			calleeHints[fIdx].inlineCallSites = prevSites
			if exportLoopCalled != nil && exportLoopCalled[fIdx] {
				calleeHints[fIdx].inlineCallSites |= 0x40
			}
			lc.calleeHintsReady[fIdx] = true
			if moduleEH {
				calleeHints[fIdx].flags.assign(hintModuleEH, true)
			}
		}
		// Propagate calledInLoop through small loop-called wrappers (e.g.
		// operator/method wrappers calling core runtime helpers like add/cmp/alloc).
		if len(batch) > 1 {
			var imm wasm.InstructionImmediate
			propHop := func(maxCallerBytes, maxCalleeBytes int) {
				var newlyMarked []int
				for _, fIdx := range batch {
					if !calleeHints[fIdx].calledInLoop() || !calleeHints[fIdx].flags.has(hintHasCall) {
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
							if li >= 0 && li < n && !calleeHints[li].calledInLoop() {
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
					calleeHints[li].inlineCallSites |= 0x40
				}
			}
			propHop(512, 4096)
			propHop(2048, 512)
		}
		if !lc.modGlobalsReady {
			if lc.nGlobals > 0 && lc.totalBodyBytes <= 512<<10 && len(batch)*2 < lc.numFuncs {
				globalScores, lc.privateGlobalOwner = scanModuleGlobalScoresFastAMD64(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
			} else if batchOwner != nil {
				lc.privateGlobalOwner = finalizePrivateGlobalOwnerAMD64(batchOwner)
			} else if lc.nGlobals > 0 && lc.numFuncs == 1 {
				lc.privateGlobalOwner = singleFuncPrivateGlobalOwnerAMD64(lc.m, lc.nGlobals)
			}
			if globalScores != nil {
				lc.modGlobals = pickModuleGlobals(lc.m, lc.nGlobals, globalScores)
				for _, mg := range lc.modGlobals {
					lc.calleeSavedGP = lc.calleeSavedGP.remove(mg.reg)
				}
				sc.calleeSavedGP = lc.calleeSavedGP
			}
			lc.globalInitOnlyWriter = computeReadOnlyMutableGlobalsLazyAMD64(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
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
			globalScores, owner := scanModuleGlobalScoresFastAMD64(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
			lc.privateGlobalOwner = owner
			if globalScores != nil {
				lc.modGlobals = pickModuleGlobals(lc.m, lc.nGlobals, globalScores)
				for _, mg := range lc.modGlobals {
					lc.calleeSavedGP = lc.calleeSavedGP.remove(mg.reg)
				}
				sc.calleeSavedGP = lc.calleeSavedGP
			}
		} else if lc.nGlobals > 0 && lc.numFuncs == 1 {
			lc.privateGlobalOwner = singleFuncPrivateGlobalOwnerAMD64(lc.m, lc.nGlobals)
		}
		lc.globalInitOnlyWriter = computeReadOnlyMutableGlobalsLazyAMD64(lc.m, &lc.compact, &lc.classifier, lc.numFuncs, lc.nGlobals)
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

	// Partition batch into Wave 0 (pure leaves) before Wave 1 (callers) so callers
	// consume exact callee GP/FP clobber summaries deterministically.
	useWaveClobbers := waveClobberSummaryEnabledAMD64 && hasAnyCall && calleeHints != nil && (len(batch) > 1 || lc.calleeClobbers != nil)
	leafCount := 0
	batchWave := uint32(1)
	if useWaveClobbers {
		if lc.calleeClobbers == nil {
			lc.calleeClobbers = make([]irCalleeClobber, n)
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
				if isWave0LeafAMD64(calleeHints[fIdx]) {
					ordered = append(ordered, fIdx)
					lc.funcWave[fIdx] = 0
				}
			}
			leafCount = len(ordered)
			for _, fIdx := range batch {
				if !isWave0LeafAMD64(calleeHints[fIdx]) {
					ordered = append(ordered, fIdx)
					lc.funcWave[fIdx] = batchWave
				}
			}
			batch = ordered
		} else if len(batch) == 1 && isWave0LeafAMD64(calleeHints[batch[0]]) {
			leafCount = 1
			lc.funcWave[batch[0]] = 0
		} else if len(batch) == 1 {
			lc.funcWave[batch[0]] = batchWave
		}
	}

	var singleResult [1]lazyCompiledFunc
	var results []lazyCompiledFunc
	if len(batch) == 1 {
		results = singleResult[:]
	} else {
		results = make([]lazyCompiledFunc, len(batch))
	}
	totalEmitBytes := 0
	anyComplexBounded := false
	var allBatchLiterals []uint64
	var singleLitOffsets [2]uint32
	var batchLiteralOffsets []uint32
	if useLiteralIsland {
		if len(batch) == 1 {
			batchLiteralOffsets = singleLitOffsets[:]
		} else {
			batchLiteralOffsets = make([]uint32, len(batch)+1)
		}
	}

	for bi, fIdx := range batch {
		if useWaveClobbers && bi >= leafCount {
			sc.calleeClobbers = lc.calleeClobbers
		} else {
			sc.calleeClobbers = nil
		}
		sc.lastRailIRClobber = irCalleeClobber{}
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("amd64: lazy function %d: unknown function type", fIdx)
		}
		nLocals, err := countLocals(ft.Params, lc.m.Code[fIdx].Locals)
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
		}
		bodyLen := len(lc.m.Code[fIdx].BodyBytes)
		intervalStorage := intervalRegionHintStorageEligible(lc.policy.EnabledOption(optIntervalRegionPins), bodyLen, nLocals, moduleEH)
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
		if intervalStorage {
			if cap(localLastGetsBuf) < nLocals {
				localLastGetsBuf = make([]uint32, nLocals)
			}
			lastGets := localLastGetsBuf[:nLocals]
			clear(lastGets)
			h.localLastGet = lastGets
			localEvents.ResetCountOnly(shared.LocalEventLimit)
			h.localEvents = &localEvents
		}
		sparseAccum.Reset(lc.nGlobals)
		var loopBits [2]int64
		var loopCount uint8
		h, loopBits, loopCount, err = scanner.scanFuncBodyWithLoopIntConsts(
			lc.m.Code[fIdx], nLocals, lc.nGlobals,
			uint32(lc.importedFuncs+fIdx), h, &elig, memory64, lc.m, &lc.classifier,
			lc.opts.Codegen.Module.GCTypeLayouts, lc.opts.GCStructHelpers,
			nil, lc.importedFuncs, &sparseAccum, collectLoopIntConsts,
		)
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d hints: %w", fIdx, err)
		}
		if lc.nGlobals > 0 {
			batchSparseGlobals = sparseAccum.AppendTo(batchSparseGlobals[:0])
			h.sparseGlobals = batchSparseGlobals
		}
		if moduleEH {
			h.flags.assign(hintModuleEH, true)
		}
		if calleeHints != nil {
			h.inlineCallSites = calleeHints[fIdx].inlineCallSites
		}
		var loopEntry loopIntConstHintEntry
		if loopCount != 0 {
			loopEntry = loopIntConstHintEntry{function: uint32(fIdx), bits: loopBits, count: loopCount}
			h.loopIntConsts = &loopEntry
		}

		asmNeed := asmTailCapacityAMD64(bodyLen, lc.policy)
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
		sc.asm.Rel32Sites = nil
		sc.rel32TailBound = false
		sc.localRefs.Sites = nil
		sc.localRefTailBound = false
		sc.reserveLocalScratch(nLocals + 16)

		needAdapter := true
		if fIdx >= 0 && fIdx < len(lc.hostAdapters) {
			needAdapter = lc.hostAdapters[fIdx] || lc.tableTargetsQueued || moduleHasTailCall
		}
		sc.skipRailIR = skipRailIR != nil && skipRailIR[fIdx]
		fnCode, rl, internalOff, err := compileFunc(
			lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx,
			needAdapter, lc.guardMode, lc.boundsFacts, lc.opts.Interruptible, lc.moduleHasSIMD,
			lc.modGlobals,
			&h, lc.immutableTables,
			lc.opts.ImportBindings, lc.opts.SyncHostCalls, lc.opts.SyncHostSlots,
			lc.opts.GCTypeSubtypingRefTest, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers,
			lc.opts.CustomInstructions, lc.opts.GCFrameRoots.Function(fIdx),
			nil, inlineTargets, sc, nil, lc.opts.Codegen.Module.GCBodyViews,
		)
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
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
			myWave := batchWave
			if bi < leafCount {
				myWave = 0
			}
			recordAMD64ClobberSummaryInto(fIdx, rl, calleeHints[fIdx], false, sc.lastRailIRClobber, lc.calleeSavedGP, lc.calleeSavedFP, lc.calleeClobbers, lc.calleeClobbers, myWave, lc.funcWave)
		}
		if sc.asm.UsesBMI2 {
			lc.requiresBMI2.Store(true)
		}
		if sc.usedAMD64Features != 0 {
			for {
				old := lc.usedAMD64Features.Load()
				if old&uint32(sc.usedAMD64Features) == uint32(sc.usedAMD64Features) ||
					lc.usedAMD64Features.CompareAndSwap(old, old|uint32(sc.usedAMD64Features)) {
					break
				}
			}
		}
		if sc.directPreparedBounded {
			lc.directPreparedBound = markDirectPrepared(lc.directPreparedBound, n, fIdx)
		}

		var relocsCopy []callReloc
		if len(rl) > 0 {
			relocsCopy = make([]callReloc, len(rl))
			copy(relocsCopy, rl)
		}
		var litCopy []uint64
		if useLiteralIsland {
			if len(sc.fnState.literalWords) > 0 {
				litCopy = append([]uint64(nil), sc.fnState.literalWords...)
				allBatchLiterals = append(allBatchLiterals, litCopy...)
			}
			batchLiteralOffsets[bi+1] = uint32(len(allBatchLiterals))
		}
		isLeafBounded := sc.directPreparedBounded && lc.importedFuncs == 0 && len(rl) == 0 && !h.hasNonDirectCall()
		if sc.directPreparedBounded && !isLeafBounded && calleeHints != nil {
			anyComplexBounded = true
		}
		results[bi] = lazyCompiledFunc{
			localIdx:              fIdx,
			code:                  fnCode,
			relocs:                relocsCopy,
			literalWords:          litCopy,
			internalOff:           internalOff,
			directPrepared:        sc.directPrepared,
			directPreparedBounded: isLeafBounded,
		}
		totalEmitBytes += (len(fnCode) + 15) &^ 15
	}

	if lc.importedFuncs == 0 && (anyComplexBounded || lc.boundedSafe != nil) {
		lc.resolveBatchBoundedPreparedEntriesLocked(calleeHints, results)
	} else if lc.importedFuncs == 0 && lc.calleeHints != nil {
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

	var literalCode []byte
	var moduleLiterals []moduleLiteral
	if useLiteralIsland && len(allBatchLiterals) > 0 {
		literalCode, moduleLiterals = buildModuleLiteralIsland(allBatchLiterals, batchLiteralOffsets)
		totalEmitBytes += 16 + len(literalCode)
	}
	if totalEmitBytes == 0 {
		return nil
	}

	prevEntry := make([]int, len(results))
	prevInternalEntry := make([]int, len(results))
	for i := range results {
		fIdx := results[i].localIdx
		prevEntry[i] = lc.entry[fIdx]
		prevInternalEntry[i] = lc.internalEntry[fIdx]
	}

	_, _, err := lc.jitArena.PublishBatchAtOffset(totalEmitBytes, 64, func(slab []byte, startOff int) (int, error) {
		cur := startOff
		const internalOffsetMask = (uint(1) << 54) - 1
		directPreparedBit := ^(^uint(0) >> 1)
		directPreparedBoundedBit := directPreparedBit >> 2
		guardedMemoryGrowBit := directPreparedBit >> 8
		batchGrowsMemory := false
		if lc.guardMode && lc.analysis != nil && lc.analysis.ValidFor(lc.m) &&
			lc.analysis.Flags()&wasm.ValidatedFuncUsesMemoryGrow != 0 {
			if _, multipleMemories := lc.m.MemoryType(1); !multipleMemories {
				batchGrowsMemory = true
			}
		}

		var singleEntry [1]int
		var batchEntries []int
		if len(results) == 1 {
			batchEntries = singleEntry[:]
		} else {
			batchEntries = make([]int, len(results))
		}
		for i := range results {
			cur = (cur + 15) &^ 15
			fIdx := results[i].localIdx
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.entry[fIdx])), uintptr(cur))
			batchEntries[i] = cur
			flags := uint(lc.internalEntry[fIdx]) &^ internalOffsetMask
			if results[i].directPrepared {
				flags |= directPreparedBit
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

		if len(literalCode) > 0 {
			cur = (cur + 15) &^ 15
			litBase := cur
			copy(slab[cur:cur+len(literalCode)], literalCode)
			cur += len(literalCode)
			if err := patchModuleLiteralRelocs(slab[:cur], batchEntries, allBatchLiterals, batchLiteralOffsets, litBase, moduleLiterals); err != nil {
				return 0, err
			}
		}

		for i := range results {
			fIdx := results[i].localIdx
			base := lc.entry[fIdx]
			for _, rl := range results[i].relocs {
				if rl.gcStub != gcSharedStubNone {
					return 0, fmt.Errorf("amd64: lazy function %d: GC shared stub unsupported in lazy batch", fIdx)
				}
				targetIdx := int(rl.target)
				if rl.target == invalidCallRelocField || targetIdx >= n {
					return 0, fmt.Errorf("amd64: lazy function %d: invalid call relocation target %d", fIdx, rl.target)
				}
				site := base + int(rl.at)
				target := lc.entry[targetIdx]
				if rl.internal {
					target = int(uint(lc.internalEntry[targetIdx])&internalOffsetMask) + int(rl.entryAdvance)
				}
				if buildfeatures.TailCall != 0 && rl.internal && rl.tailEdge != 0 {
					end := cur
					target = localTailEntryTarget(slab[:cur], target, end, rl.tailEdge)
				}
				delta := int64(target) - int64(site+4)
				if delta < math.MinInt32 || delta > math.MaxInt32 {
					return 0, fmt.Errorf("amd64: lazy relocation from %d (%#x) to %d (%#x) exceeds rel32 range", fIdx, site, targetIdx, target)
				}
				binary.LittleEndian.PutUint32(slab[site:], uint32(int32(delta)))
			}
		}
		return cur - startOff, nil
	})
	if err != nil {
		for i := range results {
			fIdx := results[i].localIdx
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.entry[fIdx])), uintptr(prevEntry[i]))
			atomic.StoreUintptr((*uintptr)(unsafe.Pointer(&lc.internalEntry[fIdx])), uintptr(prevInternalEntry[i]))
		}
		return err
	}

	for i := range results {
		lc.compiled[results[i].localIdx].Store(1)
	}
	lc.compiledCount.Add(int32(len(results)))
	return nil
}

// resolveBatchBoundedPreparedEntriesLocked mirrors resolveBoundedPreparedEntries
// across lazy batches so bounded direct and immutable-table call_indirect
// dispatchers receive directPreparedBounded parity with eager compilation.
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
		if directPreparedMarked(candidates, fIdx) && fIdx < len(hints) && hints[fIdx].hasNonDirectCall() {
			tableTargets, tableTargetsOK = immutablePreparedTableTargets(m, lc.immutableTables)
			break
		}
	}
	if lc.boundedSafe == nil {
		lc.boundedSafe = make([]uint64, len(candidates))
		lc.boundedWork = make([]uint16, n)
		lc.boundedDepth = make([]uint8, n)
	}
	safe, work, depth := lc.boundedSafe, lc.boundedWork, lc.boundedDepth
	for i := range results {
		if results[i].directPreparedBounded {
			fIdx := results[i].localIdx
			if bodyBytes := len(m.Code[fIdx].BodyBytes); bodyBytes > 0 && bodyBytes <= maxBoundedPreparedBodyBytes {
				safe[fIdx>>6] |= uint64(1) << uint(fIdx&63)
				work[fIdx] = uint16(bodyBytes)
				depth[fIdx] = 1
			}
		}
	}
	for changed := true; changed; {
		changed = false
		tableTargetsSafe, maxTargetWork, maxTargetDepth := boundedPreparedTableSummary(tableTargets, safe, work, depth, n, tableTargetsOK)
		for i := range results {
			fIdx := results[i].localIdx
			if !directPreparedMarked(candidates, fIdx) || directPreparedMarked(safe, fIdx) || fIdx >= len(hints) {
				continue
			}
			h := hints[fIdx]
			if h.hasUnsupportedDynamicCall() || h.flags.has(hintHasLoop|hintHasTailCall) {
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
				if rl.gcStub != gcSharedStubNone || rl.target == invalidCallRelocField || target >= n || !directPreparedMarked(safe, target) {
					admit = false
					break
				}
				candidateWork += int(work[target])
				candidateDepth = max(candidateDepth, int(depth[target])+1)
			}
			if !admit {
				continue
			}
			if h.hasNonDirectCall() {
				if !tableTargetsSafe {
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

func initPrivateGlobalOwnerAMD64(m *wasm.Module, nGlobals int) []int32 {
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

func finalizePrivateGlobalOwnerAMD64(owner []int32) []int32 {
	for _, o := range owner {
		if o >= 0 {
			return owner
		}
	}
	return nil
}

func singleFuncPrivateGlobalOwnerAMD64(m *wasm.Module, nGlobals int) []int32 {
	owner := initPrivateGlobalOwnerAMD64(m, nGlobals)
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

func computeReadOnlyMutableGlobalsLazyAMD64(m *wasm.Module, compact *compactLazyCode, classifier *wasm.ModuleInstructionClassifier, numFuncs, nGlobals int) []int32 {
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

func scanModuleGlobalScoresFastAMD64(m *wasm.Module, compact *compactLazyCode, classifier *wasm.ModuleInstructionClassifier, numFuncs, nGlobals int) ([]int64, []int32) {
	if nGlobals <= 0 || numFuncs <= 0 {
		return nil, nil
	}
	scores := make([]int64, nGlobals)
	owner := initPrivateGlobalOwnerAMD64(m, nGlobals)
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
			case 0x02, 0x04, 0x1f:
				if depth < len(isLoop) {
					isLoop[depth] = false
				}
				depth++
				if classifier.ClassifyInto(r, op, &imm) != nil {
					ownerValid = false
					goto nextFunc
				}
			case 0x03:
				if depth < len(isLoop) {
					isLoop[depth] = true
				}
				depth++
				loopDepth++
				if classifier.ClassifyInto(r, op, &imm) != nil {
					ownerValid = false
					goto nextFunc
				}
			case 0x0b:
				if depth > 0 {
					depth--
					if depth < len(isLoop) && isLoop[depth] && loopDepth > 0 {
						loopDepth--
					}
				}
			case 0x23, 0x24:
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

// Close releases the executable slab and compiler state.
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
