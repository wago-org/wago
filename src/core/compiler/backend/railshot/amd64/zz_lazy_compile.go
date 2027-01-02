// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin) && amd64 && (!tinygo || !wago_minimal)

package amd64

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/amd64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// LazyCompiler implements toggleable branch-bounded eager-frontier + on-demand
// lazy compilation on AMD64. At Compile time it compiles all exported local
// functions (plus local start) and their direct callees within a bounded
// conditional-branch depth; remaining functions sit behind immutable W^X-safe
// dispatch stubs backed by stubTargets[] and compile on first execution.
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
	calleeSavedGP   regMask
	calleeSavedFP   regMask

	jitArena *coreruntime.JITArena
	baseAddr uintptr

	hasStubs     bool
	stubOff      []int
	entryStubOff []int
	stubTargets  []uintptr

	compiled          []atomic.Uint32
	compiledCount     atomic.Int32
	requiresBMI2      atomic.Bool
	requiresBitCount  atomic.Uint32
	usedAMD64Features atomic.Uint32

	mu            sync.Mutex
	entry         []int
	internalEntry []int
	hostAdapters  []bool
	allHints      []funcHints
	hintScanned   []bool
	classifier    wasm.ModuleInstructionClassifier
	closed        bool
}

// NewLazyCompiler initializes a lazy AMD64 compiler for a validated module and
// compiles its initial branch-bounded export frontier (exported functions +
// local start + shallow direct callees). Deferred functions receive immutable
// dispatch stubs and compile on first call.
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	if !opts.AMD64FeaturesSet {
		opts.AMD64Features = shared.AMD64ModernBaseline | shared.AMD64BMI2
	}
	if opts.AMD64Features&^shared.AMD64KnownFeatures != 0 {
		return nil, fmt.Errorf("amd64: unknown CPU feature mask %#x", opts.AMD64Features)
	}
	opts.AMD64Features = opts.AMD64Features.Normalize()
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
	selection, err := resolveSelection(opts)
	if err != nil {
		return nil, fmt.Errorf("amd64: %w", err)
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
	guardMode := opts.ElideBoundsChecks
	if guardMode {
		if mt0, ok := m.MemoryType(0); ok && mt0.Limits.Addr64 {
			guardMode = false
		}
	}
	boundsFacts := policy.EnabledOption(optBoundsFacts) && !opts.NoBoundsFacts
	n := len(m.Code)
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}

	stubReserve := 512 + n*32
	slabBytes := shared.TaperedModuleCodeCapacity(totalBody, n, 32, 28, 768<<10) + stubReserve + (64 << 10)
	if slabBytes < 4<<20 {
		slabBytes = 4 << 20
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("amd64: lazy jit arena: %w", err)
	}
	baseAddr, err := arena.ReserveBase()
	if err != nil {
		_ = arena.Close()
		return nil, fmt.Errorf("amd64: lazy jit arena reserve: %w", err)
	}

	hostAdapters, err := shared.HostAdapterSet(m)
	if err != nil {
		_ = arena.Close()
		return nil, fmt.Errorf("amd64: lazy host adapters: %w", err)
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)

	hasAnalysis := analysis != nil && analysis.ValidFor(m)
	moduleHasSIMD := !hasAnalysis || analysis.Flags()&wasm.ValidatedFuncUsesSIMD != 0
	var immTables []immutableTableHint

	var csGP, csFP regMask
	const lazyAnyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	lazyHasAnyCall := !hasAnalysis || analysis.Flags()&lazyAnyCallMask != 0
	if calleeSavedABIEnabled && lazyHasAnyCall && !profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative {
		csGP = calleeSavedGPBaseMask
		if guardMode {
			csGP = calleeSavedGPGuardMask
		}
	}

	entry, internalEntry := shared.ModuleEntries(n)
	lc := &LazyCompiler{
		m:               m,
		numFuncs:        n,
		totalBodyBytes:  totalBody,
		opts:            opts,
		policy:          policy,
		analysis:        analysis,
		immutableTables: immTables,
		importedFuncs:   m.ImportedFuncCount(),
		nGlobals:        m.GlobalCount(),
		guardMode:       guardMode,
		boundsFacts:     boundsFacts,
		moduleHasSIMD:   moduleHasSIMD,
		calleeSavedGP:   csGP,
		calleeSavedFP:   csFP,
		jitArena:        arena,
		baseAddr:        baseAddr,
		compiled:        make([]atomic.Uint32, n),
		entry:           entry,
		internalEntry:   internalEntry,
		hostAdapters:    hostAdapters,
		allHints:        make([]funcHints, n),
		hintScanned:     make([]bool, n),
		classifier:      classifier,
	}

	roots := shared.ExportAndStartLocalRoots(m)
	initialBatch := shared.CollectLazyFrontier(m, analysis, &lc.classifier, roots, nil, shared.DefaultLazyInitialConfig(totalBody))

	if len(initialBatch) < n {
		if err := lc.emitDispatchStubsLocked(); err != nil {
			_ = arena.Close()
			return nil, err
		}
	}

	if len(initialBatch) > 0 {
		if err := lc.compileAndPublishBatchLocked(initialBatch); err != nil {
			_ = arena.Close()
			return nil, err
		}
	}
	return lc, nil
}

func (lc *LazyCompiler) emitDispatchStubsLocked() error {
	n := lc.numFuncs
	lc.stubTargets = make([]uintptr, 2*n)
	lc.stubOff = make([]int, n)
	lc.entryStubOff = make([]int, n)
	tableBase := uintptr(unsafe.Pointer(&lc.stubTargets[0]))

	var a enc.Asm
	a.B = make([]byte, 0, 512+n*24)
	// Reserve offset 0 with UD2 + NOP so uncompiled Entry[i]==0 never aliases dispatchOff.
	a.B = append(a.B, 0x0f, 0x0b, 0x90, 0x90)

	// Shared lazy-dispatch trampoline.
	// Entry: [RSP] = localFuncIdx (pushed by stub), [RSP+8] = caller return PC,
	// RAX/RCX/RDX/R8/R9/R10/R11/RDI & XMM0..XMM7 = Wasm args, RSI is scratch.
	dispatchOff := a.Len()
	a.Push(RAX)
	a.Load64(RAX, RSP, 8)
	a.Add64(RAX, RAX)
	a.Add64(RAX, RAX)
	a.Add64(RAX, RAX)
	a.MovImm64(RSI, uint64(tableBase))
	a.Add64(RSI, RAX)
	a.Load64(RSI, RSI, 0)
	a.TestReg(RSI, RSI, true)
	jzSlow := a.JccPlaceholder(condE)
	a.Pop(RAX)
	a.AddRsp(8)
	a.JmpReg(RSI)

	// Slow path: save remaining Wasm arg regs + XMM0..XMM7, park via hostCallStub,
	// read compiled internal PC from hcResults[0], restore regs, and tail-jump.
	a.PatchRel32(jzSlow, a.Len())
	a.SubRsp(192)
	a.Store64(RSP, 0, RCX)
	a.Store64(RSP, 8, RDX)
	a.Store64(RSP, 16, R8)
	a.Store64(RSP, 24, R9)
	a.Store64(RSP, 32, R10)
	a.Store64(RSP, 40, R11)
	a.Store64(RSP, 48, RDI)
	for xmm := Reg(0); xmm < 8; xmm++ {
		a.MovdquStoreDisp(RSP, 64+int32(xmm)*16, xmm)
	}

	a.Load64(RAX, RSP, 192+8)
	a.MovImm32(RCX, int32(shared.LazyCompileDispatchBit))
	a.Or32(RAX, RCX)
	a.Load64(R8, RBX, -offCustomCtx)
	a.Store32(R8, hcImportIdx, RAX)
	a.StoreImm32Mem(R8, hcNArgs, int32(1<<16))
	a.CallMem(R8, hcTrampoline)

	a.Load64(R8, RBX, -offCustomCtx)
	a.Load64(RSI, R8, hcResults)
	for xmm := Reg(0); xmm < 8; xmm++ {
		a.MovdquLoadDisp(xmm, RSP, 64+int32(xmm)*16)
	}
	a.Load64(RDI, RSP, 48)
	a.Load64(R11, RSP, 40)
	a.Load64(R10, RSP, 32)
	a.Load64(R9, RSP, 24)
	a.Load64(R8, RSP, 16)
	a.Load64(RDX, RSP, 8)
	a.Load64(RCX, RSP, 0)
	a.AddRsp(192)
	a.Pop(RAX)
	a.AddRsp(8)
	a.JmpReg(RSI)

	// Per-function immutable stubs:
	//   slot 2*i   -> internalEntry[i] (register ABI)
	//   slot 2*i+1 -> entry[i]         (wrapper ABI / wide-arity)
	for i := 0; i < n; i++ {
		lc.stubOff[i] = a.Len()
		v0 := uint32(2 * i)
		a.B = append(a.B, 0x68, byte(v0), byte(v0>>8), byte(v0>>16), byte(v0>>24))
		a.JmpBack(dispatchOff)

		lc.entryStubOff[i] = a.Len()
		v1 := uint32(2*i + 1)
		a.B = append(a.B, 0x68, byte(v1), byte(v1>>8), byte(v1>>16), byte(v1>>24))
		a.JmpBack(dispatchOff)
	}

	batchOff, _, err := lc.jitArena.PublishBatchAtOffset(len(a.B), 16, func(slab []byte, startOff int) (int, error) {
		return copy(slab[startOff:], a.B), nil
	})
	if err != nil {
		return fmt.Errorf("amd64: publish lazy stubs: %w", err)
	}
	for i := 0; i < n; i++ {
		lc.stubOff[i] += batchOff
		lc.entryStubOff[i] += batchOff
		lc.internalEntry[i] = lc.stubOff[i]
		lc.entry[i] = lc.entryStubOff[i]
	}
	lc.hasStubs = true
	return nil
}

func (lc *LazyCompiler) HasDeferredStubs() bool { return lc != nil && lc.hasStubs }
func (lc *LazyCompiler) PreparedIsolatedTables() bool {
	return lc != nil && len(lc.immutableTables) > 0 && lc.immutableTables[0].local
}
func (lc *LazyCompiler) ReserveBase() (uintptr, error) {
	if lc == nil || lc.jitArena == nil {
		return 0, nil
	}
	return lc.jitArena.ReserveBase()
}
func (lc *LazyCompiler) Base() uintptr {
	if lc == nil {
		return 0
	}
	return lc.baseAddr
}
func (lc *LazyCompiler) EntrySlices() ([]int, []int) { return lc.entry, lc.internalEntry }
func (lc *LazyCompiler) UsedBytes() int {
	if lc == nil || lc.jitArena == nil {
		return 0
	}
	return lc.jitArena.UsedBytes()
}
func (lc *LazyCompiler) IsCompiled(localIdx int) bool {
	if lc == nil || localIdx < 0 || localIdx >= len(lc.compiled) {
		return false
	}
	return lc.compiled[localIdx].Load() != 0
}
func (lc *LazyCompiler) CompiledCount() int {
	if lc == nil {
		return 0
	}
	return int(lc.compiledCount.Load())
}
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
	if lc.jitArena != nil {
		return lc.jitArena.Close()
	}
	return nil
}

func (lc *LazyCompiler) EnsureCompiled(roots ...int) error {
	if lc == nil || len(roots) == 0 {
		return nil
	}
	allReady := true
	for _, r := range roots {
		if r >= 0 && r < len(lc.compiled) && lc.compiled[r].Load() == 0 {
			allReady = false
			break
		}
	}
	if allReady {
		return nil
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed {
		return fmt.Errorf("amd64: lazy compiler closed")
	}
	batch := shared.CollectLazyFrontier(lc.m, lc.analysis, &lc.classifier, roots, lc.IsCompiled, shared.DefaultLazyOnDemandConfig())
	if len(batch) == 0 {
		return nil
	}
	return lc.compileAndPublishBatchLocked(batch)
}

func (lc *LazyCompiler) EnsureCompiled1(localIdx int) error {
	if lc == nil || localIdx < 0 || localIdx >= len(lc.compiled) {
		return nil
	}
	if lc.compiled[localIdx].Load() != 0 {
		return nil
	}
	var root [1]int
	root[0] = localIdx
	return lc.EnsureCompiled(root[:]...)
}

type lazyCompiledFunc struct {
	localIdx    int
	code        []byte
	relocs      []callReloc
	internalOff int
	alignPad    int
}

func (lc *LazyCompiler) compileAndPublishBatchLocked(batch []int) error {
	owner := takeSerialCompileScratch()
	defer releaseSerialCompileScratch(owner)

	maxBody := 0
	for _, fIdx := range batch {
		if l := len(lc.m.Code[fIdx].BodyBytes); l > maxBody {
			maxBody = l
		}
	}
	stackCap := defaultStackArenaCap
	if maxBody < 512 && len(batch) <= 4 {
		stackCap = max(32, maxBody/2)
	}
	sc := owner.prepare(stackCap)
	sc.lazyCompile = true
	sc.optLevel = lc.opts.OptimizationLevel
	sc.tierPlan = nil
	sc.policy = lc.policy
	sc.amd64Features = lc.opts.AMD64Features
	sc.calleeSavedGP = lc.calleeSavedGP
	sc.calleeSavedFP = lc.calleeSavedFP
	sc.calleeClobbers = nil
	sc.privateGlobalOwner = nil
	sc.globalInitOnlyWriter = nil
	sc.startGlobalConsts = nil
	sc.startReachable = nil
	sc.startFuncIdx = -1
	sc.classifier = lc.classifier
	defer func() {
		sc.lazyCompile = false
		sc.optLevel = shared.OptAuto
		sc.calleeSavedGP = 0
		sc.calleeSavedFP = 0
		sc.calleeClobbers = nil
	}()

	views := make([]funcHintView, len(batch))
	for bi, fIdx := range batch {
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("amd64: lazy function %d: missing type", fIdx)
		}
		nLocals := len(ft.Params)
		for _, r := range lc.m.Code[fIdx].Locals.Runs {
			nLocals += int(r.Count)
		}
		hv, err := scanFuncBody(lc.m.Code[fIdx], nLocals, lc.nGlobals, uint32(lc.importedFuncs+fIdx))
		if err != nil {
			return fmt.Errorf("amd64: lazy hints function %d: %w", fIdx, err)
		}
		lc.allHints[fIdx] = hv.funcHints
		lc.hintScanned[fIdx] = true
		views[bi] = hv
	}

	compiled := make([]lazyCompiledFunc, len(batch))
	totalBytes := 0
	for bi, fIdx := range batch {
		hints := views[bi]
		sc.asm.B = make([]byte, 0, asmTailCapacityAMD64(len(lc.m.Code[fIdx].BodyBytes), lc.policy))
		sc.asm.Rel32Sites = nil
		sc.rel32TailBound = false
		sc.localRefs.Sites = nil
		sc.localRefTailBound = false

		var fnCode []byte
		var rl []callReloc
		var internalOff int
		var err error

		canRailIR := railIREnabled && !sc.skipRailIR && !hints.flags.has(hintModuleEH) && !profileEnabled && !lc.opts.Interruptible && !lc.policy.CompactNative && len(lc.opts.CustomInstructions) == 0
		compiledRailIR := false
		if canRailIR {
			if ft, ok := lc.m.LocalFuncType(fIdx); ok {
				if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
					lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx, lc.m.Code[fIdx].BodyBytes, ft, hints.nLocals,
					lc.hostAdapters[fIdx], lc.guardMode, lc.opts.Interruptible, nil, &hints,
					nil, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers, lc.opts.CustomInstructions,
					lc.immutableTables, nil, sc,
				); rErr == nil {
					fnCode, rl, internalOff = rCode, rRelocs, rInternal
					compiledRailIR = true
				}
			}
		}
		if !compiledRailIR {
			fnCode, rl, internalOff, err = (*zT1Fn)(nil).compileFunc(
				lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx, lc.hostAdapters[fIdx], lc.guardMode, lc.boundsFacts,
				lc.opts.Interruptible, lc.moduleHasSIMD, nil, &hints, lc.immutableTables, lc.opts.ImportBindings,
				lc.opts.SyncHostCalls, lc.opts.SyncHostSlots, lc.opts.GCTypeSubtypingRefTest,
				lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers, lc.opts.CustomInstructions, nil,
				nil, sc, nil, lc.opts.Codegen.Module.GCBodyViews,
			)
			if err != nil {
				return fmt.Errorf("amd64: lazy function %d: %w", fIdx, err)
			}
		}
		if sc.asm.UsesBMI2 {
			lc.requiresBMI2.Store(true)
		}
		if sc.asm.BitCountState>>4 != 0 {
			lc.requiresBitCount.Store(lc.requiresBitCount.Load() | uint32(sc.asm.BitCountState>>4))
		}
		if sc.usedAMD64Features != 0 {
			lc.usedAMD64Features.Store(lc.usedAMD64Features.Load() | uint32(sc.usedAMD64Features))
		}
		var rlCopy []callReloc
		if len(rl) > 0 {
			rlCopy = append([]callReloc(nil), rl...)
		}
		pad := (-totalBytes) & 15
		totalBytes += pad + len(fnCode)
		compiled[bi] = lazyCompiledFunc{
			localIdx:    fIdx,
			code:        fnCode,
			relocs:      rlCopy,
			internalOff: internalOff,
			alignPad:    pad,
		}
	}
	if totalBytes == 0 {
		return nil
	}

	batchEntry := make([]int, len(compiled))
	batchInternal := make([]int, len(compiled))
	inBatch := make([]bool, lc.numFuncs)
	for bi := range compiled {
		inBatch[compiled[bi].localIdx] = true
	}

	_, _, err := lc.jitArena.PublishBatchAtOffset(totalBytes, 16, func(slab []byte, batchBaseOff int) (int, error) {
		dst := slab[batchBaseOff:]
		pos := 0
		for bi := range compiled {
			cf := &compiled[bi]
			for p := 0; p < cf.alignPad; p++ {
				dst[pos+p] = 0x90 // NOP
			}
			pos += cf.alignPad
			batchEntry[bi] = batchBaseOff + pos
			batchInternal[bi] = batchBaseOff + pos + cf.internalOff
			copy(dst[pos:], cf.code)
			pos += len(cf.code)
		}
		for bi := range compiled {
			fIdx := compiled[bi].localIdx
			lc.entry[fIdx] = batchEntry[bi]
			lc.internalEntry[fIdx] = batchInternal[bi]
		}
		for bi := range compiled {
			cf := &compiled[bi]
			fnLocalBase := batchEntry[bi] - batchBaseOff
			for _, rl := range cf.relocs {
				if rl.at == invalidCallRelocField || rl.target == invalidCallRelocField || int(rl.target) >= lc.numFuncs {
					return 0, fmt.Errorf("amd64: lazy invalid call reloc in func %d -> %d", cf.localIdx, rl.target)
				}
				targetIndex := int(rl.target)
				target := lc.entry[targetIndex]
				if rl.internal {
					target = lc.internalEntry[targetIndex]
					if inBatch[targetIndex] || lc.compiled[targetIndex].Load() != 0 {
						target += int(rl.entryAdvance)
					}
				}
				localSite := fnLocalBase + int(rl.at)
				siteAbs := batchBaseOff + localSite
				rel := int64(target) - int64(siteAbs+4)
				if rel < -1<<31 || rel > 1<<31-1 {
					return 0, fmt.Errorf("amd64: lazy call reloc out of rel32 range func %d -> %d", cf.localIdx, rl.target)
				}
				binary.LittleEndian.PutUint32(dst[localSite:localSite+4], uint32(int32(rel)))
			}
		}
		return pos, nil
	})
	if err != nil {
		return fmt.Errorf("amd64: lazy publish batch: %w", err)
	}

	for bi := range compiled {
		fIdx := compiled[bi].localIdx
		if lc.hasStubs {
			atomic.StoreUintptr(&lc.stubTargets[2*fIdx], lc.baseAddr+uintptr(lc.internalEntry[fIdx]))
			atomic.StoreUintptr(&lc.stubTargets[2*fIdx+1], lc.baseAddr+uintptr(lc.entry[fIdx]))
		}
		lc.compiled[fIdx].Store(1)
	}
	lc.compiledCount.Add(int32(len(compiled)))
	return nil
}
