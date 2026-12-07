// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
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
			return fmt.Errorf("rv64: lazy function %d locals: %w", fIdx, err)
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
// compilation on Linux RISC-V 64 using a contiguous incremental JITArena.
type LazyCompiler struct {
	m              *wasm.Module
	numFuncs       int
	totalBodyBytes int
	opts           CompileOptions
	analysis       *wasm.ValidatedModuleAnalysis
	state          moduleState
	importedFuncs  int
	threadedMemory bool
	directExports  []uint64

	jitArena *coreruntime.JITArena

	compiled      []atomic.Uint32
	compiledCount atomic.Int32

	mu                 sync.Mutex
	compact            compactLazyCode
	entry              []int
	internalEntry      []int
	tableTargetsQueued bool
	classifierReady    bool
	classifier         wasm.ModuleInstructionClassifier
	closed             bool
}

// NewLazyCompiler initializes a lazy RV64 compiler for a validated core module.
// Returns (nil, nil) if the module uses RV64-specific profiles (SWAR SIMD,
// exceptions, native tail calls, reference functions, or custom instructions)
// that must take the eager CompileModuleWith path.
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	if m == nil || len(m.Code) == 0 || m.TagCount() != 0 ||
		opts.NativeTailCalls || opts.NativeReferenceCalls || opts.NativeReferenceFunctions ||
		opts.ExceptionHandlingSource || opts.GCFrameRoots != nil || opts.GCFrameRootsSource ||
		len(opts.CustomInstructions) != 0 || opts.Profile || opts.SourceMaps || opts.UnwindMaps {
		return nil, nil
	}
	if analysis != nil && analysis.ValidFor(m) &&
		analysis.Flags()&(wasm.ValidatedFuncUsesSIMD|wasm.ValidatedFuncUsesReferenceTypes|wasm.ValidatedFuncUsesBulkMemory) != 0 {
		return nil, nil
	}
	if usesSWAR, err := UsesSWARWithAnalysis(m, analysis); err != nil || usesSWAR {
		return nil, nil
	}
	opts.production = true
	opts.publicStarts = true
	opts.hostImports = true
	if err := admitShapeProfileFunctions(m, true, true, true, false, false); err != nil {
		return nil, nil
	}
	state, err := admitStatePolicy(m, true, true, true, opts.Interruptible && opts.ForeignTableCalls)
	if err != nil {
		return nil, nil
	}
	state.integerSourceLimit = min(publicModuleByteLimit(opts), MaxModuleBytes)
	state.foreignTableCalls = opts.ForeignTableCalls
	state.capacity = max(state.capacity, atomicHelperSlots(m, analysis))

	n := len(m.Code)
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	slabBytes := totalBody*24 + 1<<20
	if slabBytes < 2<<20 {
		slabBytes = 2 << 20
	}
	if slabBytes > 256<<20 {
		slabBytes = 256 << 20
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("rv64: lazy jit arena: %w", err)
	}
	entry, internalEntry := shared.ModuleEntries(n)
	var directExports []uint64
	if opts.InvocationContext && opts.Optimizations["reg-abi"] && opts.Optimizations["prepared-direct-entry"] {
		for _, ex := range m.Exports {
			if ex.Index.Kind != wasm.ExternFunc || ex.Index.Index < uint32(state.importedFunctions) {
				continue
			}
			local := int(ex.Index.Index) - state.importedFunctions
			if local < 0 || local >= n {
				continue
			}
			if directExports == nil {
				directExports = make([]uint64, (n+63)/64)
			}
			directExports[local/64] |= 1 << uint(local%64)
		}
	}
	return &LazyCompiler{
		m:              m,
		numFuncs:       n,
		totalBodyBytes: totalBody,
		opts:           opts,
		analysis:       analysis,
		state:          state,
		importedFuncs:  m.ImportedFuncCount(),
		threadedMemory: moduleThreadedMemory(m),
		directExports:  directExports,
		jitArena:       arena,
		compiled:       make([]atomic.Uint32, n),
		entry:          entry,
		internalEntry:  internalEntry,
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

// PreparedIsolatedTables reports whether table 0 is statically proven isolated.
func (lc *LazyCompiler) PreparedIsolatedTables() bool { return false }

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

// PublishedSpan returns the contiguous published RX slice and base address of
// the primary slab.
func (lc *LazyCompiler) PublishedSpan() ([]byte, uintptr) {
	if lc == nil || lc.jitArena == nil {
		return nil, 0
	}
	return lc.jitArena.PublishedSpan()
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
		return 0, fmt.Errorf("rv64: lazy compiler closed")
	}
	lc.compact.ensureCodeSlice(lc.m, lc.numFuncs)
	if !lc.classifierReady {
		lc.classifier = wasm.NewModuleInstructionClassifier(lc.m, true)
		lc.classifierReady = true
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
	localIdx      int
	code          []byte
	calls         []directCall
	directOff     int
	directBounded bool
}

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int) error {
	const scalarEffects = wasm.ValidatedFuncHasLoop | wasm.ValidatedFuncHasDirectCall |
		wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasCallRef |
		wasm.ValidatedFuncTouchesMemory | wasm.ValidatedFuncTouchesTable |
		wasm.ValidatedFuncTouchesGlobal | wasm.ValidatedFuncUsesSIMD
	hasAnalysis := lc.analysis != nil && lc.analysis.ValidFor(lc.m)
	var worker shared.ScalarState
	defer worker.FinishWorker()
	var emissionScratch functionEmissionScratch

	results := make([]lazyCompiledFunc, len(batch))
	totalEmitBytes := 0
	for bi, fIdx := range batch {
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("rv64: lazy function %d: unknown function type", fIdx)
		}
		mode := emissionMode{
			production:        true,
			interruptible:     lc.opts.Interruptible,
			foreignTableCalls: lc.opts.ForeignTableCalls,
			invocationContext: lc.opts.InvocationContext,
			threadedMemory:    lc.threadedMemory,
			elideBounds:       lc.opts.ElideBoundsChecks,
			functionIndex:     uint32(fIdx + lc.importedFuncs),
			entryPC:           uint32(lc.m.Code[fIdx].LocalDeclBytes),
		}
		var code []byte
		var info FunctionInfo
		var calls []directCall
		compiledScalar := false
		var err error
		if !lc.opts.ForceFallback && (!hasAnalysis || lc.analysis.Func(fIdx).Flags&scalarEffects == 0) {
			summary := shared.AdmitScalarFunction(&lc.m.Code[fIdx], ft)
			if summary.Eligible {
				code, info, err = compileFunctionMode(&worker, &lc.m.Code[fIdx], ft, summary, scalarRegisters[:], mode, nil)
				if err != nil {
					return fmt.Errorf("rv64: lazy function %d: %w", fIdx, err)
				}
				compiledScalar = true
			}
		}
		if !compiledScalar {
			summary, err := walkInteger(&lc.m.Code[fIdx], ft, &lc.state, nil)
			if err != nil {
				return fmt.Errorf("rv64: lazy function %d: %w", fIdx, err)
			}
			code, info, calls, err = emitIntegerFunction(&lc.m.Code[fIdx], ft, &lc.state, summary, mode, &emissionScratch)
			if err != nil {
				return fmt.Errorf("rv64: lazy function %d: %w", fIdx, err)
			}
		}
		// Clone emitted bytes since emissionScratch reuses its slice across functions.
		codeCopy := append([]byte(nil), code...)
		directOff := 0
		directBounded := false
		if fIdx/64 < len(lc.directExports) && lc.directExports[fIdx/64]&(1<<uint(fIdx%64)) != 0 &&
			directIntegerSignature(ft) && boundedDirectInteger(&lc.m.Code[fIdx], codeCopy, info.FrameBytes) {
			direct := (len(codeCopy) + 15) &^ 15
			if adapter := directIntegerAdapter(-int64(direct), len(ft.Params), len(ft.Results)); len(adapter) != 0 {
				for len(codeCopy) < direct {
					codeCopy = append(codeCopy, 0x13, 0, 0, 0)
				}
				codeCopy = append(codeCopy, adapter...)
				directOff = direct
				directBounded = lc.opts.Optimizations["prepared-bounded-entry"]
			}
		}
		results[bi] = lazyCompiledFunc{
			localIdx:      fIdx,
			code:          codeCopy,
			calls:         calls,
			directOff:     directOff,
			directBounded: directBounded,
		}
		totalEmitBytes += (len(codeCopy) + 15) &^ 15
	}
	if totalEmitBytes == 0 {
		return nil
	}

	_, _, err := lc.jitArena.PublishBatchAtOffset(totalEmitBytes, 64, func(slab []byte, startOff int) (int, error) {
		cur := startOff
		const internalOffsetMask = (uint(1) << 54) - 1
		directPreparedBit := ^(^uint(0) >> 1)
		directPreparedBoundedBit := directPreparedBit >> 2
		for i := range results {
			cur = (cur + 15) &^ 15
			fIdx := results[i].localIdx
			lc.entry[fIdx] = cur
			flags := uint(lc.internalEntry[fIdx]) &^ internalOffsetMask
			if results[i].directOff != 0 {
				flags |= directPreparedBit
				if results[i].directBounded {
					flags |= directPreparedBoundedBit
				}
			}
			lc.internalEntry[fIdx] = int(flags | uint(cur+results[i].directOff))
			copy(slab[cur:cur+len(results[i].code)], results[i].code)
			cur += len(results[i].code)
		}
		image := enc.Asm{B: slab[:cur]}
		for i := range results {
			fIdx := results[i].localIdx
			base := lc.entry[fIdx]
			for _, call := range results[i].calls {
				if call.atomicHelper != 0 || call.helper != 0 {
					return 0, fmt.Errorf("rv64: lazy function %d: helper call unsupported in lazy batch", fIdx)
				}
				if uint64(call.callee) >= uint64(len(lc.entry)) {
					return 0, fmt.Errorf("rv64: lazy function %d: invalid call target %d", fIdx, call.callee)
				}
				target := lc.entry[call.callee]
				if err := image.PatchLong(base+call.site, int64(target)); err != nil {
					return 0, fmt.Errorf("rv64: lazy direct call relocation: %w", err)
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
