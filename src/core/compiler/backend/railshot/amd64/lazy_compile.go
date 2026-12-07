// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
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
	m               *wasm.Module
	numFuncs        int
	totalBodyBytes  int
	opts            CompileOptions
	policy          CodegenPolicy
	analysis        *wasm.ValidatedModuleAnalysis
	immutableTables []immutableTableHint
	importedFuncs   int
	nGlobals        int
	guardMode       bool
	boundsFacts     bool
	moduleHasSIMD   bool

	jitArena *coreruntime.JITArena

	compiled          []atomic.Uint32
	compiledCount     atomic.Int32
	usedAMD64Features atomic.Uint32
	requiresBMI2      atomic.Bool

	mu                 sync.Mutex
	compact            compactLazyCode
	entry              []int
	internalEntry      []int
	hostAdapters       []bool
	hostAdaptersReady  bool
	tableTargetsQueued bool
	classifierReady    bool
	classifier         wasm.ModuleInstructionClassifier
	moduleTypesReady   bool
	moduleTypes        moduleTypeCache
	closed             bool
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
	if !opts.AMD64FeaturesSet {
		opts.AMD64Features = shared.AMD64ModernBaseline | shared.AMD64BMI2
	}
	if opts.AMD64Features&^shared.AMD64KnownFeatures != 0 {
		return nil, fmt.Errorf("amd64: unknown CPU features")
	}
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

	selection, err := optimizationBindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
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
	if totalBody < 16<<10 && m.TagCount() == 0 {
		slabBytes = totalBody*20 + 256<<10
		if slabBytes < 1<<20 {
			slabBytes = 1 << 20
		}
	} else {
		slabBytes = totalBody*20 + 2<<20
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
	entry, internalEntry := shared.ModuleEntries(n)
	return &LazyCompiler{
		m:               m,
		numFuncs:        n,
		totalBodyBytes:  totalBody,
		opts:            opts,
		policy:          policy,
		analysis:        analysis,
		immutableTables: immTables,
		importedFuncs:   m.ImportedFuncCount(),
		nGlobals:        m.GlobalCount(),
		guardMode:       opts.ElideBoundsChecks,
		boundsFacts:     policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts,
		moduleHasSIMD:   hasSIMD,
		jitArena:        arena,
		compiled:        make([]atomic.Uint32, n),
		entry:           entry,
		internalEntry:   internalEntry,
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

	batch := lc.collectReachableUncompiledLocked(roots)
	if len(batch) == 0 {
		return 0, nil
	}
	if err := lc.compact.materializeBatch(lc.m, lc.numFuncs, batch); err != nil {
		return 0, err
	}
	if err := lc.compileAndPublishBatchLocked(batch); err != nil {
		return 0, err
	}
	return len(batch), nil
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

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int) error {
	n := len(lc.m.Code)
	totalBatchBody := 0
	for _, fIdx := range batch {
		totalBatchBody += len(lc.m.Code[fIdx].BodyBytes)
	}
	var scratchArena *coreruntime.ScratchArena
	if len(batch) > 4 || totalBatchBody > 4096 {
		scratchArena = acquireLazyScratchArena()
		defer releaseLazyScratchArena(scratchArena)
	}

	stackCap := 256
	if totalBatchBody > 4096 {
		stackCap = 1024
	}
	sc := newCompileScratch(stackCap)
	defer func() { closeOperandArena(sc.stack.arena) }()
	sc.amd64Features = lc.opts.AMD64Features
	sc.asm.BitCountState = lc.opts.BitCountFeatures & 0x07
	sc.policy = lc.policy
	sc.classifier = lc.classifier
	sc.moduleTypes = lc.moduleTypes

	memory64 := false
	if mt, ok := lc.m.MemoryType(0); ok {
		memory64 = mt.Limits.Addr64
	}
	collectLoopIntConsts := lc.policy.EnabledOption(optWideLoopIntConst)
	useLiteralIsland := moduleLiteralIsland(lc.policy)

	var scanner byteBodyScanner
	elig := newGlobalEligibilityTracker(lc.nGlobals)
	var sparseAccum shared.GlobalHintAccumulator
	var localEvents shared.LocalEventTape
	var localScoresBuf []uint32
	var localLastGetsBuf []uint32

	results := make([]lazyCompiledFunc, len(batch))
	totalEmitBytes := 0
	var allBatchLiterals []uint64
	var batchLiteralOffsets []uint32
	if useLiteralIsland {
		batchLiteralOffsets = make([]uint32, len(batch)+1)
	}

	for bi, fIdx := range batch {
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("amd64: lazy function %d: unknown function type", fIdx)
		}
		nLocals, err := countLocals(ft.Params, lc.m.Code[fIdx].Locals)
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
		}
		bodyLen := len(lc.m.Code[fIdx].BodyBytes)
		intervalStorage := nLocals > 0 && nLocals <= 64 && bodyLen > 0
		scoreCount := nLocals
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
		var loopEntry loopIntConstHintEntry
		if loopCount != 0 {
			loopEntry = loopIntConstHintEntry{function: uint32(fIdx), bits: loopBits, count: loopCount}
			h.loopIntConsts = &loopEntry
		}

		asmNeed := asmTailCapacityAMD64(bodyLen, lc.policy)
		if scratchArena != nil {
			if buf := scratchArena.AllocAligned(asmNeed, 16); buf != nil {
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
			needAdapter = lc.hostAdapters[fIdx] || lc.tableTargetsQueued || h.flags.has(hintHasTailCall)
		}
		fnCode, rl, internalOff, err := compileFunc(
			lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx,
			needAdapter, lc.guardMode, lc.boundsFacts, lc.opts.Interruptible, lc.moduleHasSIMD,
			nil, // no module-global pins in lazy mode so functions compile independently
			&h, lc.immutableTables,
			lc.opts.ImportBindings, lc.opts.SyncHostCalls, lc.opts.SyncHostSlots,
			lc.opts.GCTypeSubtypingRefTest, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers,
			lc.opts.CustomInstructions, lc.opts.GCFrameRoots.Function(fIdx),
			nil, inlineTargetTable{}, sc, nil, lc.opts.Codegen.Module.GCBodyViews,
		)
		if err != nil {
			return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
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

	var literalCode []byte
	var moduleLiterals []moduleLiteral
	if useLiteralIsland && len(allBatchLiterals) > 0 {
		literalCode, moduleLiterals = buildModuleLiteralIsland(allBatchLiterals, batchLiteralOffsets)
		totalEmitBytes += 16 + len(literalCode)
	}
	if totalEmitBytes == 0 {
		return nil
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
				for i := range results {
					if lc.analysis.Func(results[i].localIdx).Flags&wasm.ValidatedFuncUsesMemoryGrow != 0 {
						batchGrowsMemory = true
						break
					}
				}
			}
		}

		batchEntries := make([]int, len(results))
		for i := range results {
			cur = (cur + 15) &^ 15
			fIdx := results[i].localIdx
			lc.entry[fIdx] = cur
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
			lc.internalEntry[fIdx] = int(flags | uint(cur+results[i].internalOff))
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
		return err
	}

	for i := range results {
		lc.compiled[results[i].localIdx].Store(1)
	}
	lc.compiledCount.Add(int32(len(results)))
	return nil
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
