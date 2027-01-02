// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin || linux) && arm64 && (!tinygo || !wago_minimal)

package arm64

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// LazyCompiler implements toggleable branch-bounded eager-frontier + on-demand
// lazy compilation on ARM64. At Compile time it compiles all exported local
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
	immutableTable  immutableTableHint
	importedFuncs   int
	nGlobals        int
	guardMode       bool
	boundsFacts     bool
	taskDirectCalls bool
	calleeSavedGP   regMask
	calleeSavedFP   regMask

	jitArena *coreruntime.JITArena
	baseAddr uintptr

	// Immutable RX stub table: non-empty only when at least one local function
	// was deferred past the initial Compile-time frontier.
	// Slot 2*i dispatches to internalEntry[i]; slot 2*i+1 dispatches to entry[i]
	// (used by wide-arity direct calls and wrapper-ABI table entries).
	hasStubs     bool
	stubOff      []int
	entryStubOff []int
	stubTargets  []uintptr // atomic target PCs read by shared_lazy_dispatch

	// Lock-free publication state.
	compiled          []atomic.Uint32
	compiledCount     atomic.Int32
	requiresLSE       atomic.Bool
	usedARM64Features atomic.Uint32

	// Mutex-guarded compilation state.
	mu            sync.Mutex
	entry         []int
	internalEntry []int
	hostAdapters  []bool
	allHints      []funcHints
	hintScanned   []bool
	classifier    wasm.ModuleInstructionClassifier
	moduleTypes   moduleTypeCache
	closed        bool
}

// NewLazyCompiler initializes a lazy ARM64 compiler for a validated module and
// compiles its initial branch-bounded export frontier (exported functions +
// local start + shallow direct callees). Deferred functions receive immutable
// dispatch stubs and compile on first call.
func NewLazyCompiler(m *wasm.Module, opts CompileOptions, analysis *wasm.ValidatedModuleAnalysis) (*LazyCompiler, error) {
	if !opts.ARM64FeaturesSet {
		opts.ARM64Features = shared.ARM64HostFeatures()
	}
	if opts.ARM64Features&^shared.ARM64KnownFeatures != 0 {
		return nil, fmt.Errorf("arm64: unknown CPU feature mask %#x", opts.ARM64Features)
	}
	if opts.SyncHostSlots == 0 {
		opts.SyncHostSlots = coreruntime.MaxHostArity
	}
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

	// Reserve one contiguous slab large enough for stubs + module code so every
	// BL/B stays within +/-128 MiB and code addresses never move.
	stubReserve := 256 + n*24
	slabBytes := shared.TaperedModuleCodeCapacity(totalBody, n, 32, 28, 768<<10) + stubReserve + (64 << 10)
	if slabBytes < 4<<20 {
		slabBytes = 4 << 20
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("arm64: lazy jit arena: %w", err)
	}
	baseAddr, err := arena.ReserveBase()
	if err != nil {
		_ = arena.Close()
		return nil, fmt.Errorf("arm64: lazy jit arena reserve: %w", err)
	}

	hostAdapters, err := shared.HostAdapterSet(m)
	if err != nil {
		_ = arena.Close()
		return nil, fmt.Errorf("arm64: lazy host adapters: %w", err)
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	moduleTypes := buildModuleTypeCache(m, totalBody)

	hasAnalysis := analysis != nil && analysis.ValidFor(m)
	immTable := immutableTableHint{}

	var csGP, csFP regMask
	const lazyAnyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	lazyHasAnyCall := !hasAnalysis || analysis.Flags()&lazyAnyCallMask != 0
	if calleeSavedABIEnabled && lazyHasAnyCall && !profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative {
		csGP = calleeSavedGPBaseMask | 1<<X24 | 1<<X25
		if guardMode {
			csGP = calleeSavedGPGuardMask
		}
		csFP = calleeSavedFPMask
	}

	entry, internalEntry := shared.ModuleEntries(n)
	lc := &LazyCompiler{
		m:              m,
		numFuncs:       n,
		totalBodyBytes: totalBody,
		opts:           opts,
		policy:         policy,
		analysis:       analysis,
		immutableTable: immTable,
		importedFuncs:  m.ImportedFuncCount(),
		nGlobals:       m.GlobalCount(),
		guardMode:      guardMode,
		boundsFacts:    boundsFacts,
		calleeSavedGP:  csGP,
		calleeSavedFP:  csFP,
		jitArena:       arena,
		baseAddr:       baseAddr,
		compiled:       make([]atomic.Uint32, n),
		entry:          entry,
		internalEntry:  internalEntry,
		hostAdapters:   hostAdapters,
		allHints:       make([]funcHints, n),
		hintScanned:    make([]bool, n),
		classifier:     classifier,
		moduleTypes:    moduleTypes,
	}

	// Select initial Compile-time frontier: exported functions (+ local start)
	// and direct callees within the conditional-branch budget.
	roots := shared.ExportAndStartLocalRoots(m)
	initialBatch := shared.CollectLazyFrontier(m, analysis, &lc.classifier, roots, nil, shared.DefaultLazyInitialConfig(totalBody))

	// If any local functions were deferred past the initial frontier, publish
	// immutable W^X-safe dispatch stubs up front so compiled functions and tables
	// can target deferred functions without self-modifying code.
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

// emitDispatchStubsLocked publishes the shared lazy-dispatch trampoline and
// per-function immutable stubs at the start of JITArena.
func (lc *LazyCompiler) emitDispatchStubsLocked() error {
	n := lc.numFuncs
	lc.stubTargets = make([]uintptr, 2*n)
	lc.stubOff = make([]int, n)
	lc.entryStubOff = make([]int, n)
	tableBase := uintptr(unsafe.Pointer(&lc.stubTargets[0]))

	var a a64.Asm
	a.B = make([]byte, 0, 256+n*24)
	// Reserve offset 0 with a trap instruction (BRK #0) so uncompiled Entry[i]==0
	// can never silently alias dispatchOff.
	a.B = append(a.B, 0x00, 0x00, 0x20, 0xd4)

	// Shared lazy-dispatch trampoline.
	// Entry contract: X16 = localFuncIdx, LR = caller return address,
	// X0..X7 & V0..V7 = Wasm arguments, SP = caller Wasm stack args.
	dispatchOff := a.Len()
	a.MovImm64(a64.X17, uint64(tableBase))
	a.AddShifted(a64.X17, a64.X17, a64.X16, 3, false) // X17 = &stubTargets[fIdx]
	a.Load64(a64.X17, a64.X17, 0)                     // X17 = stubTargets[fIdx]
	cbzSlow := a.Cbz64(a64.X17)
	a.Br(a64.X17) // fast path: already compiled!

	// Slow path: save incoming Wasm arg regs (X0..X7, Q0..Q7) + LR on Wasm SP,
	// park via hostCallStub with (LazyCompileDispatchBit | fIdx), then restore
	// and tail-jump to the newly compiled internal entry returned in hcResults[0].
	if !a.PatchBranch19(cbzSlow, a.Len()) {
		return fmt.Errorf("arm64: lazy stub slow-path branch out of range")
	}
	a.SubSP64(208)
	a.StpOffset(a64.X0, a64.X1, a64.SP, 0)
	a.StpOffset(a64.X2, a64.X3, a64.SP, 16)
	a.StpOffset(a64.X4, a64.X5, a64.SP, 32)
	a.StpOffset(a64.X6, a64.X7, a64.SP, 48)
	a.Store64(a64.LR, a64.SP, 64)
	a.StpQ(0, 1, a64.SP, 80)
	a.StpQ(2, 3, a64.SP, 112)
	a.StpQ(4, 5, a64.SP, 144)
	a.StpQ(6, 7, a64.SP, 176)

	if !a.OrrImm32(a64.X16, a64.X16, shared.LazyCompileDispatchBit) {
		return fmt.Errorf("arm64: lazy stub sentinel encode failed")
	}
	a.Ldur64(a64.X9, linMemReg, -int32(offCustomCtx))
	a.Store32(a64.X16, a64.X9, uint32(hcImportIdx))
	a.MovImm32(a64.X10, 1<<16) // 0 args, 1 result slot (compiled internal PC)
	a.Store32(a64.X10, a64.X9, uint32(hcNArgs))
	a.Load64(a64.X17, a64.X9, uint32(hcTrampoline))
	a.Blr(a64.X17)

	a.Ldur64(a64.X9, linMemReg, -int32(offCustomCtx))
	a.Load64(a64.X17, a64.X9, uint32(hcResults))
	a.LdpQ(6, 7, a64.SP, 176)
	a.LdpQ(4, 5, a64.SP, 144)
	a.LdpQ(2, 3, a64.SP, 112)
	a.LdpQ(0, 1, a64.SP, 80)
	a.Load64(a64.LR, a64.SP, 64)
	a.LdpOffset(a64.X6, a64.X7, a64.SP, 48)
	a.LdpOffset(a64.X4, a64.X5, a64.SP, 32)
	a.LdpOffset(a64.X2, a64.X3, a64.SP, 16)
	a.LdpOffset(a64.X0, a64.X1, a64.SP, 0)
	a.AddSP64(208)
	a.Br(a64.X17)

	// Per-function immutable stubs:
	//   slot 2*i   -> internalEntry[i] (register ABI)
	//   slot 2*i+1 -> entry[i]         (wrapper ABI / wide-arity)
	for i := 0; i < n; i++ {
		lc.stubOff[i] = a.Len()
		a.MovImm32(a64.X16, int32(2*i))
		br := a.Branch()
		if !a.PatchBranch26(br, dispatchOff) {
			return fmt.Errorf("arm64: lazy stub %d branch out of range", i)
		}
		lc.entryStubOff[i] = a.Len()
		a.MovImm32(a64.X16, int32(2*i+1))
		br2 := a.Branch()
		if !a.PatchBranch26(br2, dispatchOff) {
			return fmt.Errorf("arm64: lazy entry stub %d branch out of range", i)
		}
	}

	batchOff, _, err := lc.jitArena.PublishBatchAtOffset(len(a.B), 16, func(slab []byte, startOff int) (int, error) {
		return copy(slab[startOff:], a.B), nil
	})
	if err != nil {
		return fmt.Errorf("arm64: publish lazy stubs: %w", err)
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

// HasDeferredStubs reports whether any local functions were deferred behind
// runtime lazy-compilation stubs.
func (lc *LazyCompiler) HasDeferredStubs() bool { return lc != nil && lc.hasStubs }

func (lc *LazyCompiler) PreparedIsolatedTables() bool { return lc != nil && lc.immutableTable.local }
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

// EnsureCompiled compiles any uncompiled functions in roots (plus their shallow
// branch-bounded callees) into JITArena and publishes their entry points.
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
		return fmt.Errorf("arm64: lazy compiler closed")
	}
	batch := shared.CollectLazyFrontier(lc.m, lc.analysis, &lc.classifier, roots, lc.IsCompiled, shared.DefaultLazyOnDemandConfig())
	if len(batch) == 0 {
		return nil
	}
	return lc.compileAndPublishBatchLocked(batch)
}

// EnsureCompiled1 is the zero-allocation single-root fast path.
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
	sc.skipRailIR = lc.opts.OptimizationLevel == shared.OptNone || lc.opts.OptimizationLevel == shared.OptFastCompile
	sc.tierPlan = nil
	sc.taskDirectCalls = lc.taskDirectCalls
	sc.arm64Features = lc.opts.ARM64Features
	sc.calleeSavedGP = lc.calleeSavedGP
	sc.calleeSavedFP = lc.calleeSavedFP
	sc.calleeClobbers = nil
	sc.privateGlobalOwner = nil
	sc.globalInitOnlyWriter = nil
	sc.startGlobalConsts = nil
	sc.startReachable = nil
	sc.startFuncIdx = -1
	sc.classifier = lc.classifier
	sc.moduleTypes = lc.moduleTypes
	sc.hostSegmentProofs = lc.opts.HostSegmentProofs
	defer func() {
		sc.lazyCompile = false
		sc.optLevel = shared.OptAuto
		sc.skipRailIR = false
		sc.calleeSavedGP = 0
		sc.calleeSavedFP = 0
		sc.calleeClobbers = nil
	}()

	// Scan hints for every function in this batch.
	views := make([]funcHintView, len(batch))
	for bi, fIdx := range batch {
		ft, ok := lc.m.LocalFuncType(fIdx)
		if !ok {
			return fmt.Errorf("arm64: lazy function %d: missing type", fIdx)
		}
		nLocals := len(ft.Params)
		for _, r := range lc.m.Code[fIdx].Locals.Runs {
			nLocals += int(r.Count)
		}
		bh := lc.m.BranchHintsForFunc(uint32(lc.importedFuncs + fIdx))
		hv, err := scanFuncBody(lc.m.Code[fIdx], nLocals, lc.nGlobals, uint32(lc.importedFuncs+fIdx), bh, lc.m)
		if err != nil {
			return fmt.Errorf("arm64: lazy hints function %d: %w", fIdx, err)
		}
		hv.flags.assign(hintPreservesCallerPins, false)
		lc.allHints[fIdx] = hv.funcHints
		lc.hintScanned[fIdx] = true
		views[bi] = hv
	}

	compiled := make([]lazyCompiledFunc, len(batch))
	totalBytes := 0
	for bi, fIdx := range batch {
		hints := views[bi]
		sc.asm.B = make([]byte, 0, asmCapForBody(len(lc.m.Code[fIdx].BodyBytes)))
		var fnCode []byte
		var rl []callReloc
		var internalOff int
		var err error

		canRailIR := railIREnabled && !sc.skipRailIR && !profileEnabled && !lc.opts.Interruptible && !lc.policy.CompactNative && len(lc.opts.CustomInstructions) == 0
		compiledRailIR := false
		if canRailIR {
			if ft, ok := lc.m.LocalFuncType(fIdx); ok {
				sc.fnState.requiresLSE = false
				sc.fnState.usedARM64Features = 0
				if rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
					lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx, lc.m.Code[fIdx].BodyBytes, ft, hints.nLocals,
					lc.hostAdapters[fIdx], lc.guardMode, lc.opts.Interruptible, nil, &hints,
					nil, lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers, lc.opts.CustomInstructions,
					lc.allHints, lc.immutableTable, lc.policy, sc,
				); rErr == nil {
					fnCode, rl, internalOff = rCode, rRelocs, rInternal
					compiledRailIR = true
				}
			}
		}
		if !compiledRailIR {
			fnCode, rl, internalOff, err = (*zT1Fn)(nil).compileFunc(
				lc.m, lc.opts.Codegen.Module.GCTypeLayouts, fIdx, lc.hostAdapters[fIdx], lc.guardMode, lc.boundsFacts,
				lc.opts.Interruptible, nil, &hints, lc.immutableTable, lc.opts.ImportBindings,
				lc.opts.SyncHostCalls, lc.opts.SyncHostSlots, lc.opts.GCTypeSubtypingRefTest,
				lc.opts.GCStructHelpers, lc.opts.GCArrayHelpers, nil, lc.opts.CustomInstructions,
				nil, lc.allHints, lc.policy, sc,
			)
			if err != nil {
				return fmt.Errorf("arm64: lazy function %d: %w", fIdx, err)
			}
		}
		if sc.fnState.requiresLSE {
			lc.requiresLSE.Store(true)
		}
		if sc.fnState.usedARM64Features != 0 {
			lc.usedARM64Features.Store(lc.usedARM64Features.Load() | uint32(sc.fnState.usedARM64Features))
		}
		var rlCopy []callReloc
		if len(rl) > 0 {
			rlCopy = append([]callReloc(nil), rl...)
		}
		pad := alignmentPadding(totalBytes, 4)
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

	// Publish the entire batch into JITArena and patch relocations.
	batchEntry := make([]int, len(compiled))
	batchInternal := make([]int, len(compiled))
	_, _, err := lc.jitArena.PublishBatchAtOffset(totalBytes, 16, func(slab []byte, batchBaseOff int) (int, error) {
		dst := slab[batchBaseOff:]
		// Pass 1: copy code and compute final slab-relative offsets for this batch.
		pos := 0
		for bi := range compiled {
			cf := &compiled[bi]
			for p := 0; p < cf.alignPad; p += 4 {
				// ARM64 NOP = 0xD503201F
				dst[pos+p+0] = 0x1F
				dst[pos+p+1] = 0x20
				dst[pos+p+2] = 0x03
				dst[pos+p+3] = 0xD5
			}
			pos += cf.alignPad
			batchEntry[bi] = batchBaseOff + pos
			batchInternal[bi] = batchBaseOff + pos + cf.internalOff
			copy(dst[pos:], cf.code)
			pos += len(cf.code)
		}
		// Temporarily map batch targets in lc.entry/lc.internalEntry (under lc.mu)
		// so intra-batch relocations resolve directly to the newly compiled entries.
		for bi := range compiled {
			fIdx := compiled[bi].localIdx
			lc.entry[fIdx] = batchEntry[bi]
			lc.internalEntry[fIdx] = batchInternal[bi]
		}
		// Pass 2: patch all direct call relocations (to this batch, prior batches,
		// or immutable dispatch stubs for still-deferred functions).
		asm := &a64.Asm{B: dst[:pos]}
		for bi := range compiled {
			cf := &compiled[bi]
			fnLocalBase := batchEntry[bi] - batchBaseOff
			for _, rl := range cf.relocs {
				if rl.at == invalidCallRelocField || rl.target == invalidCallRelocField || int(rl.target) >= lc.numFuncs {
					return 0, fmt.Errorf("arm64: lazy invalid call reloc in func %d -> %d", cf.localIdx, rl.target)
				}
				target := lc.entry[rl.target]
				if rl.internal {
					target = lc.internalEntry[rl.target]
				}
				site := fnLocalBase + int(rl.at)
				if !asm.PatchBranch26(site, target-batchBaseOff) {
					return 0, fmt.Errorf("arm64: lazy call reloc out of BL range func %d -> %d", cf.localIdx, rl.target)
				}
			}
		}
		return pos, nil
	})
	if err != nil {
		return fmt.Errorf("arm64: lazy publish batch: %w", err)
	}

	// Publish stubTargets and compiled flags atomically AFTER code is RX + icache-flushed.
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
