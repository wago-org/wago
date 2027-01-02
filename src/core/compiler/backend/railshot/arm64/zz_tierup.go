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

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// TierUpCompiler eagerly compiles 100% of functions to native ARM64 baseline
// code (zero-pass T0 with seamless T1 fallback) at Compile() time inside a
// single contiguous JITArena slab, and automatically promotes hot functions to
// full RailIR T3 on demand via atomic CMODX 4-byte `NOP -> B t3_entry` patching.
type TierUpCompiler struct {
	m               *wasm.Module
	numFuncs        int
	totalBodyBytes  int
	opts            CompileOptions
	policy          CodegenPolicy
	analysis        *wasm.ValidatedModuleAnalysis
	immutableTable  immutableTableHint
	modGlobals      []moduleGlobalPin
	pinGlobal0      bool
	importedFuncs   int
	nGlobals        int
	guardMode       bool
	boundsFacts     bool
	taskDirectCalls bool
	calleeSavedGP   regMask
	calleeSavedFP   regMask

	jitArena    *coreruntime.JITArena
	baseAddr    uintptr
	dispatchOff int

	hasTierUpStubs bool
	counters       []int32
	wantTierUp     []bool
	t1InternalOff  []int
	t1ResumeOff    []int
	t3InternalOff  []int
	t3InternalAddr []uintptr
	tieredUp       []atomic.Uint32

	requiresLSE       atomic.Bool
	usedARM64Features atomic.Uint32

	mu               sync.Mutex
	entry            []int
	internalEntry    []int
	hostAdapters     []bool
	allHints         []funcHints
	hintViews        []funcHintView
	hintScanned      []bool
	classifier       wasm.ModuleInstructionClassifier
	moduleTypes      moduleTypeCache
	calleeClobbers   []calleeClobberSummary
	calleeReturnFact []analysis.ReturnFact
	funcWave         []uint32
	waveSeq          uint32
	pendingT3Relocs  [][]pendingT3Reloc // target localIdx -> B/BL sites in already-published T3 callers

	// Runtime call_indirect inline-cache (IC) feedback recorded in T0 baseline
	// and consumed during T3 tier-up for guarded devirtualization & inlining.
	icChunks    []*[256]int32
	icChunkUsed int
	icSites     [][]tierUpICSite

	// Lazily computed module-wide global facts (populated on first TierUpFunc
	// for small/medium modules so Compile() pays zero cost).
	globalFactsReady     bool
	privateGlobalOwner   []int32
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int

	closed bool
}

type tierUpICSite struct {
	opOff uint32
	slot  *int32
}

type pendingT3Reloc struct {
	site   int
	isTail bool
}

func (tc *TierUpCompiler) allocICSlotPtr() *int32 {
	if len(tc.icChunks) == 0 || tc.icChunkUsed >= len(tc.icChunks[len(tc.icChunks)-1]) {
		chunk := new([256]int32)
		for i := range chunk {
			chunk[i] = -2 // unseen
		}
		tc.icChunks = append(tc.icChunks, chunk)
		tc.icChunkUsed = 0
	}
	p := &tc.icChunks[len(tc.icChunks)-1][tc.icChunkUsed]
	tc.icChunkUsed++
	return p
}

// NewTierUpCompiler eagerly compiles every local function in m to native ARM64
// baseline code (T0 fast path with T1 fallback) without running a whole-module
// hint scan, and installs lightweight hot-function tier-up guards on loop and
// non-trivial functions.
func NewTierUpCompiler(m *wasm.Module, opts CompileOptions, valAnalysis *wasm.ValidatedModuleAnalysis) (*TierUpCompiler, error) {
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
	importedFuncs := m.ImportedFuncCount()
	nGlobals := m.GlobalCount()
	hasAnalysis := valAnalysis != nil && valAnalysis.ValidFor(m)

	hostAdapters, err := shared.HostAdapterSet(m)
	if err != nil {
		return nil, fmt.Errorf("arm64: host adapter analysis: %w", err)
	}
	if hasAnalysis && valAnalysis.Flags()&wasm.ValidatedFuncHasTailCall != 0 {
		for i := range hostAdapters {
			hostAdapters[i] = true
		}
	}
	if policy.EnabledOption(optRegABI) {
		for i := range m.Code {
			ft, ok := m.FuncSignature(uint32(importedFuncs + i))
			if ok && sigFitsReferenceResultRegABI(ft) {
				hostAdapters[i] = true
			}
		}
	}
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}

	t1Cap := shared.TaperedModuleCodeCapacity(totalBody, n, 32, 28, 768<<10)
	t3Headroom := min(max(totalBody, 16<<10)*8, 16<<20)
	slabBytes := max(t1Cap, totalBody*8+64<<10) + t3Headroom + (256 << 10)
	if slabBytes < 512<<10 {
		slabBytes = 512 << 10
	}
	arena, err := coreruntime.NewJITArena(slabBytes)
	if err != nil {
		return nil, fmt.Errorf("arm64: tierup jit arena: %w", err)
	}
	baseAddr, err := arena.ReserveBase()
	if err != nil {
		_ = arena.Close()
		return nil, fmt.Errorf("arm64: tierup jit arena reserve: %w", err)
	}

	var modGlobals []moduleGlobalPin
	pinGlobal0 := false
	if m.ImportedGlobalCount() == 0 && len(m.Globals) > 0 && n >= 64 && totalBody >= 64<<10 &&
		m.Globals[0].Type.Mutable && wasm.EqualValType(m.Globals[0].Type.Type, wasm.I32) &&
		!profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative {
		modGlobals = []moduleGlobalPin{{global: 0, reg: X25}}
		pinGlobal0 = true
	}

	var csGP, csFP regMask
	const anyCallMask = wasm.ValidatedFuncHasDirectCall | wasm.ValidatedFuncHasIndirectCall | wasm.ValidatedFuncHasTailCall
	hasAnyCall := !hasAnalysis || valAnalysis.Flags()&anyCallMask != 0
	if calleeSavedABIEnabled && hasAnyCall && !profileEnabled && len(opts.CustomInstructions) == 0 && !opts.Interruptible && !policy.CompactNative {
		csGP = calleeSavedGPBaseMask | 1<<X24 | 1<<X25
		if guardMode {
			csGP = calleeSavedGPGuardMask
		}
		if pinGlobal0 {
			csGP &^= 1 << X25
		}
		csFP = calleeSavedFPMask
	}

	immTable := immutableTableHint{monomorphicTarget: -1}
	if hasAnalysis && valAnalysis.Flags()&(wasm.ValidatedFuncUsesTableGrow|wasm.ValidatedFuncUsesReferenceTypes) == 0 &&
		policy.EnabledOption(optImmutableTable) && m.ImportedTableCount() == 0 && len(m.Tables) == 1 && !moduleExportsTable(m) {
		immTable = computeImmutableTableHint(m, nil, policy)
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	entry, internalEntry := shared.ModuleEntries(n)
	funcWave := make([]uint32, n)
	for i := range funcWave {
		funcWave[i] = ^uint32(0)
	}

	tc := &TierUpCompiler{
		m:                m,
		numFuncs:         n,
		totalBodyBytes:   totalBody,
		opts:             opts,
		policy:           policy,
		analysis:         valAnalysis,
		immutableTable:   immTable,
		modGlobals:       modGlobals,
		pinGlobal0:       pinGlobal0,
		importedFuncs:    importedFuncs,
		nGlobals:         nGlobals,
		guardMode:        guardMode,
		boundsFacts:      boundsFacts,
		calleeSavedGP:    csGP,
		calleeSavedFP:    csFP,
		jitArena:         arena,
		baseAddr:         baseAddr,
		counters:         make([]int32, n),
		wantTierUp:       make([]bool, n),
		t1InternalOff:    make([]int, n),
		t1ResumeOff:      make([]int, n),
		t3InternalOff:    make([]int, n),
		t3InternalAddr:   make([]uintptr, n),
		tieredUp:         make([]atomic.Uint32, n),
		entry:            entry,
		internalEntry:    internalEntry,
		hostAdapters:     hostAdapters,
		allHints:         make([]funcHints, n),
		hintViews:        make([]funcHintView, n),
		hintScanned:      make([]bool, n),
		classifier:       classifier,
		calleeClobbers:   make([]calleeClobberSummary, n),
		calleeReturnFact: make([]analysis.ReturnFact, n),
		funcWave:         funcWave,
		pendingT3Relocs:  make([][]pendingT3Reloc, n),
		icSites:          make([][]tierUpICSite, n),
		startFuncIdx:     -1,
	}

	if err := tc.compileAllBaselineEager(hasAnalysis); err != nil {
		_ = arena.Close()
		return nil, err
	}
	return tc, nil
}

func (tc *TierUpCompiler) ensureHintsLocked(fIdx int) (*funcHintView, error) {
	if tc.hintScanned[fIdx] {
		return &tc.hintViews[fIdx], nil
	}
	ft, ok := tc.m.LocalFuncType(fIdx)
	if !ok {
		return nil, fmt.Errorf("arm64: tierup function %d: missing type", fIdx)
	}
	nLocals := len(ft.Params)
	for _, r := range tc.m.Code[fIdx].Locals.Runs {
		nLocals += int(r.Count)
	}
	bh := tc.m.BranchHintsForFunc(uint32(tc.importedFuncs + fIdx))
	hv, err := scanFuncBody(tc.m.Code[fIdx], nLocals, tc.nGlobals, uint32(tc.importedFuncs+fIdx), bh, tc.m)
	if err != nil {
		return nil, fmt.Errorf("arm64: tierup hints function %d: %w", fIdx, err)
	}
	hv.flags.assign(hintPreservesCallerPins, false)
	tc.allHints[fIdx] = hv.funcHints
	tc.hintViews[fIdx] = hv
	tc.hintScanned[fIdx] = true
	return &tc.hintViews[fIdx], nil
}

func (tc *TierUpCompiler) emitDispatchTrampoline() ([]byte, int, error) {
	var a a64.Asm
	a.B = make([]byte, 0, 256)
	a.B = append(a.B, 0x00, 0x00, 0x20, 0xd4) // BRK #0 at offset 0
	dispatchOff := a.Len()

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

	if !a.OrrImm32(a64.X16, a64.X16, shared.TierUpDispatchBit) {
		return nil, 0, fmt.Errorf("arm64: tierup sentinel encode failed")
	}
	a.Ldur64(a64.X9, linMemReg, -int32(offCustomCtx))
	a.Store32(a64.X16, a64.X9, uint32(hcImportIdx))
	a.MovImm32(a64.X10, 1<<16) // 0 args, 1 result slot (compiled T3 internal PC)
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

	return a.B, dispatchOff, nil
}

func (tc *TierUpCompiler) compileAllBaselineEager(hasAnalysis bool) error {
	n := tc.numFuncs
	trampBytes, dispatchOff, err := tc.emitDispatchTrampoline()
	if err != nil {
		return err
	}

	relocs := newCallRelocTable(n, 0)
	defer relocs.close()

	var owner *compileScratchOwner
	var sc *scratch
	ensureT1Scratch := func() *scratch {
		if sc != nil {
			return sc
		}
		owner = takeSerialCompileScratch()
		sc = owner.prepare(defaultStackArenaCap)
		sc.skipRailIR = true
		sc.lazyCompile = true
		sc.taskDirectCalls = tc.taskDirectCalls
		sc.arm64Features = tc.opts.ARM64Features
		sc.calleeSavedGP = tc.calleeSavedGP
		sc.calleeSavedFP = tc.calleeSavedFP
		sc.calleeClobbers = nil
		sc.tierPlan = nil
		if !tc.moduleTypes.valid {
			tc.moduleTypes = buildModuleTypeCache(tc.m, tc.totalBodyBytes)
		}
		sc.classifier = tc.classifier
		sc.moduleTypes = tc.moduleTypes
		sc.hostSegmentProofs = tc.opts.HostSegmentProofs
		return sc
	}
	defer func() {
		if sc != nil {
			sc.skipRailIR = false
			sc.lazyCompile = false
			sc.tierCounterAddr = 0
			sc.tierResumeOff = 0
			sc.tierDispatchBranchOff = -1
			sc.calleeSavedGP = 0
			sc.calleeSavedFP = 0
		}
		if owner != nil {
			releaseSerialCompileScratch(owner)
		}
	}()

	dispatchBranches := make([]int, n)
	for i := range dispatchBranches {
		dispatchBranches[i] = -1
	}

	// Emit trampoline + all n baseline functions directly into the JITArena slab
	// under a single W^X toggle (zero heap buffer allocation, zero memmove copy,
	// zero Go GC pressure, lower Peak RSS).
	t1Reserve := max(shared.TaperedModuleCodeCapacity(tc.totalBodyBytes, n, 32, 28, 768<<10), tc.totalBodyBytes*8+64<<10) + len(trampBytes)
	t0 := acquireT0Compiler()
	defer releaseT0Compiler(t0)

	_, _, err = tc.jitArena.PublishBatchAtOffset(t1Reserve, 16, func(slab []byte, startOff int) (int, error) {
		pos := startOff
		copy(slab[pos:], trampBytes)
		tc.dispatchOff = startOff + dispatchOff
		pos += len(trampBytes)
		limit := len(slab)

		for i := 0; i < n; i++ {
			if pad := alignmentPadding(pos, 2); pad != 0 {
				if pos+pad > limit {
					return 0, fmt.Errorf("arm64: tierup slab exhausted at pad func %d", i)
				}
				for p := 0; p < pad; p += 4 {
					slab[pos+p+0] = 0x1F
					slab[pos+p+1] = 0x20
					slab[pos+p+2] = 0x03
					slab[pos+p+3] = 0xD5
				}
				pos += pad
			}
			tc.entry[i] = pos

			ft, hasFT := tc.m.LocalFuncType(i)
			bodyLen := len(tc.m.Code[i].BodyBytes)
			hasLoop := !hasAnalysis || tc.analysis.Func(i).Flags&wasm.ValidatedFuncHasLoop != 0
			hasCall := hasAnalysis && tc.analysis.Func(i).Flags&wasm.ValidatedFuncHasDirectCall != 0
			hasIndirect := hasAnalysis && tc.analysis.Func(i).Flags&wasm.ValidatedFuncHasIndirectCall != 0
			inImmTable := tc.immutableTable.preparedLocal && (i>>6) < len(tc.immutableTable.preparedTargets) &&
				tc.immutableTable.preparedTargets[i>>6]&(uint64(1)<<uint(i&63)) != 0
			allowPromote := railIREnabled && tc.opts.OptimizationLevel != shared.OptNone && tc.opts.OptimizationLevel != shared.OptFastCompile
			wantTierUp := allowPromote && hasFT && (hasLoop || hasIndirect || inImmTable || tc.hostAdapters[i] || (hasCall && bodyLen >= 24) || (n <= 96 && bodyLen >= 16) || bodyLen >= 64)
			var counterAddr uint64
			if wantTierUp {
				if hasIndirect && tc.immutableTable.local {
					// Run 1 call in T0 to populate call_indirect IC feedback,
					// then tier up on call #2 with live monomorphic devirtualization.
					tc.counters[i] = 2
				} else if hasLoop {
					tc.counters[i] = 1
				} else {
					// Cold 1-shot functions stay on T0; any function called >= 2
					// times promotes to T3 before steady-state execution.
					tc.counters[i] = 2
				}
				tc.wantTierUp[i] = true
				counterAddr = uint64(uintptr(unsafe.Pointer(&tc.counters[i])))
				tc.hasTierUpStubs = true
			}

			asmCap := asmCapForBody(bodyLen)
			var dstSlice []byte
			if pos+asmCap <= limit {
				dstSlice = slab[pos:pos:limit]
			} else {
				dstSlice = make([]byte, 0, asmCap)
			}

			// Fast path: zero-pass T0 single-pass ARM64 baseline compiler.
			if hasFT && !tc.opts.Interruptible && len(tc.opts.CustomInstructions) == 0 {
				var fnICSites []tierUpICSite
				var allocIC func(opOff uint32) uint64
				if wantTierUp && hasIndirect && tc.immutableTable.local {
					allocIC = func(opOff uint32) uint64 {
						p := tc.allocICSlotPtr()
						fnICSites = append(fnICSites, tierUpICSite{opOff: opOff, slot: p})
						return uint64(uintptr(unsafe.Pointer(p)))
					}
				}
				if fnCode, rl, internalOff, resumeOff, dispBr, ok := t0.compileFunc(
					tc.m, i, ft, tc.hostAdapters[i], tc.guardMode, tc.pinGlobal0, counterAddr, allocIC, dstSlice,
				); ok {
					if len(fnICSites) > 0 {
						tc.icSites[i] = fnICSites
					}
					if len(fnCode) > 0 && (pos+len(fnCode) > limit || &fnCode[0] != &slab[pos]) {
						if pos+len(fnCode) > limit {
							return 0, fmt.Errorf("arm64: tierup slab exhausted at T0 func %d", i)
						}
						copy(slab[pos:], fnCode)
					}
					tc.internalEntry[i] = pos + internalOff
					tc.t1InternalOff[i] = pos + internalOff
					if wantTierUp {
						tc.t1ResumeOff[i] = resumeOff
						if dispBr >= 0 {
							dispatchBranches[i] = pos + dispBr
						}
						if t0.adapterCallOff >= 0 {
							tc.pendingT3Relocs[i] = append(tc.pendingT3Relocs[i], pendingT3Reloc{site: pos + t0.adapterCallOff, isTail: false})
						}
					}
					if !relocs.appendFunction(i, rl) {
						return 0, fmt.Errorf("arm64: tierup T0 relocs overflow")
					}
					pos += len(fnCode)
					continue
				}
			}

			// Fallback: existing T1 compiler for exotic opcodes (SIMD, bulk mem, imports, indirect calls, etc.).
			hv, herr := tc.ensureHintsLocked(i)
			if herr != nil {
				return 0, herr
			}
			t1sc := ensureT1Scratch()
			t1sc.tierCounterAddr = counterAddr
			t1sc.tierFuncIdx = i
			t1sc.tierResumeOff = 0
			t1sc.tierDispatchBranchOff = -1
			t1sc.fnState.requiresLSE = false
			t1sc.fnState.usedARM64Features = 0
			t1sc.asm.B = dstSlice

			fnCode, rl, internalOff, cerr := (*zT1Fn)(nil).compileFunc(
				tc.m, tc.opts.Codegen.Module.GCTypeLayouts, i, tc.hostAdapters[i],
				tc.guardMode, tc.boundsFacts, tc.opts.Interruptible, tc.modGlobals,
				hv, tc.immutableTable, tc.opts.ImportBindings, tc.opts.SyncHostCalls,
				tc.opts.SyncHostSlots, tc.opts.GCTypeSubtypingRefTest, tc.opts.GCStructHelpers,
				tc.opts.GCArrayHelpers, nil, tc.opts.CustomInstructions, nil,
				tc.allHints, tc.policy, t1sc,
			)
			if cerr != nil {
				return 0, fmt.Errorf("arm64: tierup T1 func %d: %w", i, cerr)
			}
			if t1sc.fnState.requiresLSE {
				tc.requiresLSE.Store(true)
			}
			if t1sc.fnState.usedARM64Features != 0 {
				tc.usedARM64Features.Store(tc.usedARM64Features.Load() | uint32(t1sc.fnState.usedARM64Features))
			}
			if len(fnCode) > 0 && (pos+len(fnCode) > limit || &fnCode[0] != &slab[pos]) {
				if pos+len(fnCode) > limit {
					return 0, fmt.Errorf("arm64: tierup slab exhausted at T1 func %d", i)
				}
				copy(slab[pos:], fnCode)
			}
			tc.internalEntry[i] = pos + internalOff
			tc.t1InternalOff[i] = pos + internalOff
			if wantTierUp {
				tc.t1ResumeOff[i] = t1sc.tierResumeOff
				if t1sc.tierDispatchBranchOff >= 0 {
					dispatchBranches[i] = pos + t1sc.tierDispatchBranchOff
				}
			}
			if !relocs.appendFunction(i, rl) {
				return 0, fmt.Errorf("arm64: tierup relocs overflow")
			}
			pos += len(fnCode)
		}

		// Patch all direct-call relocations and cold tier-up dispatch branches.
		asm := &a64.Asm{B: slab[:pos]}
		for i := 0; i < n; i++ {
			if br := dispatchBranches[i]; br >= 0 {
				if br+4 > pos || slab[br+3]&0xFC != 0x14 {
					return 0, fmt.Errorf("arm64: tierup dispatch branch site mismatch func %d off=%d word=%#x", i, br, uint32(slab[br])|uint32(slab[br+1])<<8|uint32(slab[br+2])<<16|uint32(slab[br+3])<<24)
				}
				if !asm.PatchBranch26(br, tc.dispatchOff) {
					return 0, fmt.Errorf("arm64: tierup dispatch branch out of range func %d", i)
				}
			}
		}
		if err := patchCallRelocsReclaim(slab[:pos], tc.entry, tc.internalEntry, &relocs, nil); err != nil {
			return 0, err
		}
		return pos - startOff, nil
	})
	return err
}

// TierUpFunc compiles localIdx (and its hot direct callees) to full RailIR T3,
// publishes the T3 code into JITArena, and atomically patches each baseline
// internal entry's leading NOP to `B t3InternalOff`.
func (tc *TierUpCompiler) TierUpFunc(localIdx int) (uintptr, error) {
	if tc == nil || localIdx < 0 || localIdx >= tc.numFuncs {
		return 0, fmt.Errorf("arm64: tierup invalid func %d", localIdx)
	}
	if tc.tieredUp[localIdx].Load() != 0 {
		return tc.t3InternalAddr[localIdx], nil
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.closed {
		return 0, fmt.Errorf("arm64: tierup compiler closed")
	}
	if tc.tieredUp[localIdx].Load() != 0 {
		return tc.t3InternalAddr[localIdx], nil
	}

	// Lazily compute module-wide global facts on first tier-up for small/medium
	// modules so T3 gets full global constant folding, bounds-check elimination,
	// and private-global register promotion with zero Compile() overhead.
	if !tc.globalFactsReady {
		tc.globalFactsReady = true
		if tc.nGlobals > 0 && tc.numFuncs <= 1024 {
			tc.computeGlobalFactsLocked()
		}
	}

	batch := tc.collectTierUpBatchLocked(localIdx)
	// Ensure callee hints are populated for every function in the batch and
	// their direct callees so RailIR inlining and call lowering see accurate
	// calleeHints (zero cost at Compile() time).
	for _, fIdx := range batch {
		_, _ = tc.ensureHintsLocked(fIdx)
	}
	directCallees := shared.CollectLazyFrontier(
		tc.m, tc.analysis, &tc.classifier, batch,
		func(idx int) bool { return tc.hintScanned[idx] },
		shared.LazyFrontierConfig{MaxBranchDepth: 8, MaxCallDepth: 1, MaxBatchBytes: 256 << 10},
	)
	for _, cIdx := range directCallees {
		_, _ = tc.ensureHintsLocked(cIdx)
	}

	owner := takeSerialCompileScratch()
	defer releaseSerialCompileScratch(owner)
	sc := owner.prepare(defaultStackArenaCap)
	sc.lazyCompile = true
	sc.tierUpHot = true
	sc.optLevel = tc.opts.OptimizationLevel
	sc.tierPlan = nil
	sc.taskDirectCalls = tc.taskDirectCalls
	sc.arm64Features = tc.opts.ARM64Features
	sc.calleeSavedGP = tc.calleeSavedGP
	sc.calleeSavedFP = tc.calleeSavedFP
	sc.calleeClobbers = tc.calleeClobbers
	sc.calleeReturnFacts = tc.calleeReturnFact
	sc.privateGlobalOwner = tc.privateGlobalOwner
	sc.globalInitOnlyWriter = tc.globalInitOnlyWriter
	sc.startGlobalConsts = tc.startGlobalConsts
	sc.startReachable = tc.startReachable
	sc.startFuncIdx = tc.startFuncIdx
	sc.classifier = tc.classifier
	sc.moduleTypes = tc.moduleTypes
	sc.hostSegmentProofs = tc.opts.HostSegmentProofs
	defer func() {
		sc.lazyCompile = false
		sc.tierUpHot = false
		sc.optLevel = shared.OptAuto
		sc.indirectCallHints = nil
		sc.calleeSavedGP = 0
		sc.calleeSavedFP = 0
		sc.calleeClobbers = nil
		sc.calleeReturnFacts = nil
		sc.privateGlobalOwner = nil
		sc.globalInitOnlyWriter = nil
		sc.startGlobalConsts = nil
		sc.startReachable = nil
		sc.startFuncIdx = -1
	}()

	type tierUpCompiled struct {
		localIdx    int
		code        []byte
		relocs      []callReloc
		internalOff int
		alignPad    int
		declined    bool
	}
	compiled := make([]tierUpCompiled, len(batch))
	totalBytes := 0
	for bi, fIdx := range batch {
		ft, ok := tc.m.LocalFuncType(fIdx)
		if !ok {
			compiled[bi] = tierUpCompiled{localIdx: fIdx, declined: true}
			continue
		}
		hv, herr := tc.ensureHintsLocked(fIdx)
		if herr != nil {
			compiled[bi] = tierUpCompiled{localIdx: fIdx, declined: true}
			continue
		}
		sc.asm.B = make([]byte, 0, asmCapForBody(len(tc.m.Code[fIdx].BodyBytes)))
		sc.fnState.requiresLSE = false
		sc.fnState.usedARM64Features = 0
		sc.lastReturnFact = analysis.ReturnFact{}
		sc.indirectCallHints = tc.collectICHintsLocked(fIdx)
		wantHostAdapter := !sigFitsRegABI(ft)
		rCode, rRelocs, rInternal, rErr := tryCompileRailIR(
			tc.m, tc.opts.Codegen.Module.GCTypeLayouts, fIdx, tc.m.Code[fIdx].BodyBytes, ft, hv.nLocals,
			wantHostAdapter, tc.guardMode, tc.opts.Interruptible, tc.modGlobals, hv,
			nil, tc.opts.GCStructHelpers, tc.opts.GCArrayHelpers, tc.opts.CustomInstructions,
			tc.allHints, tc.immutableTable, tc.policy, sc,
		)
		if rErr != nil {
			// RailIR declined this hot function: promote it from dumb T0 to
			// full optimizing T1 (with local register pinning & Valent Blocks)
			// so hot non-RailIR kernels match eager steady-state performance.
			sc.asm.B = make([]byte, 0, asmCapForBody(len(tc.m.Code[fIdx].BodyBytes)))
			sc.tierCounterAddr = 0
			sc.fnState.requiresLSE = false
			sc.fnState.usedARM64Features = 0
			t1Code, t1Relocs, t1Internal, t1Err := (*zT1Fn)(nil).compileFunc(
				tc.m, tc.opts.Codegen.Module.GCTypeLayouts, fIdx, wantHostAdapter,
				tc.guardMode, tc.boundsFacts, tc.opts.Interruptible, tc.modGlobals,
				hv, tc.immutableTable, tc.opts.ImportBindings, tc.opts.SyncHostCalls,
				tc.opts.SyncHostSlots, tc.opts.GCTypeSubtypingRefTest, tc.opts.GCStructHelpers,
				tc.opts.GCArrayHelpers, nil, tc.opts.CustomInstructions, nil,
				tc.allHints, tc.policy, sc,
			)
			if t1Err != nil {
				compiled[bi] = tierUpCompiled{localIdx: fIdx, declined: true}
				continue
			}
			rCode, rRelocs, rInternal = t1Code, t1Relocs, t1Internal
		}
		if sc.fnState.requiresLSE {
			tc.requiresLSE.Store(true)
		}
		if sc.fnState.usedARM64Features != 0 {
			tc.usedARM64Features.Store(tc.usedARM64Features.Load() | uint32(sc.fnState.usedARM64Features))
		}
		scanCode := rCode
		if tailBytes := sc.codeTailDataBytes; tailBytes > 0 && len(rCode)-tailBytes >= rInternal {
			scanCode = rCode[:len(rCode)-tailBytes]
		}
		tc.waveSeq++
		myWave := tc.waveSeq
		tc.funcWave[fIdx] = myWave
		recordClobberSummaryInto(fIdx, scanCode, rInternal, rRelocs, tc.allHints[fIdx], tc.calleeClobbers, tc.calleeClobbers, myWave, tc.funcWave)
		if sc.lastReturnFact.Flags != 0 {
			tc.calleeReturnFact[fIdx] = sc.lastReturnFact
		}
		var rlCopy []callReloc
		if len(rRelocs) > 0 {
			rlCopy = append([]callReloc(nil), rRelocs...)
		}
		pad := alignmentPadding(totalBytes, 4)
		totalBytes += pad + len(rCode)
		compiled[bi] = tierUpCompiled{
			localIdx:    fIdx,
			code:        rCode,
			relocs:      rlCopy,
			internalOff: rInternal,
			alignPad:    pad,
		}
	}

	if totalBytes > 0 {
		batchEntry := make([]int, len(compiled))
		batchInternal := make([]int, len(compiled))
		_, _, err := tc.jitArena.PublishBatchAtOffset(totalBytes, 16, func(slab []byte, batchBaseOff int) (int, error) {
			dst := slab[batchBaseOff:]
			pos := 0
			for bi := range compiled {
				cf := &compiled[bi]
				if cf.declined {
					continue
				}
				for p := 0; p < cf.alignPad; p += 4 {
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
				tc.t3InternalOff[cf.localIdx] = batchInternal[bi]
			}
			asm := &a64.Asm{B: slab[:batchBaseOff+pos]}
			for bi := range compiled {
				cf := &compiled[bi]
				if cf.declined {
					continue
				}
				for _, rl := range cf.relocs {
					if rl.at == invalidCallRelocField || rl.target == invalidCallRelocField || int(rl.target) >= tc.numFuncs {
						return 0, fmt.Errorf("arm64: tierup T3 invalid call reloc in func %d -> %d", cf.localIdx, rl.target)
					}
					var target int
					site := batchEntry[bi] + int(rl.at)
					if rl.internal {
						if t3 := tc.t3InternalOff[rl.target]; t3 > 0 {
							target = t3
						} else {
							target = tc.t1InternalOff[rl.target]
							// Record for direct T3->T3 B/BL back-patching once rl.target tiers up.
							// Bit 31 of ARM64 B (0x14) vs BL (0x94) distinguishes tail vs call.
							isTail := slab[site+3]&0x80 == 0
							tc.pendingT3Relocs[rl.target] = append(tc.pendingT3Relocs[rl.target], pendingT3Reloc{site: site, isTail: isTail})
						}
					} else {
						target = tc.entry[rl.target]
					}
					if rl.gcObject || rl.sharedAdapterReturn {
						return 0, fmt.Errorf("arm64: tierup T3 unsupported reloc kind func %d -> %d (gc=%v shared=%v)", cf.localIdx, rl.target, rl.gcObject, rl.sharedAdapterReturn)
					}
					if site+4 > len(slab) || slab[site+3]&0x7C != 0x14 {
						w := uint32(slab[site]) | uint32(slab[site+1])<<8 | uint32(slab[site+2])<<16 | uint32(slab[site+3])<<24
						return 0, fmt.Errorf("arm64: tierup T3 bad reloc word %#x at func %d site=%d (at=%d) -> %d", w, cf.localIdx, site, rl.at, rl.target)
					}
					if !asm.PatchBranch26(site, target) {
						return 0, fmt.Errorf("arm64: tierup T3 call reloc out of range func %d -> %d", cf.localIdx, rl.target)
					}
				}
			}
			return pos, nil
		})
		if err != nil {
			return 0, fmt.Errorf("arm64: tierup publish T3: %w", err)
		}
	}

	for bi := range compiled {
		cf := &compiled[bi]
		fIdx := cf.localIdx
		t1Site := tc.t1InternalOff[fIdx]
		var targetOff int
		if !cf.declined && tc.t3InternalOff[fIdx] > 0 {
			targetOff = tc.t3InternalOff[fIdx]
			if tc.wantTierUp[fIdx] {
				if word, ok := encodeARM64B26(t1Site, targetOff); ok {
					_ = tc.jitArena.PatchWordAt(t1Site, word)
				}
			}
			// Back-patch any previously compiled T3 callers' B/BL sites directly to
			// t3InternalOff[fIdx] so hot T3->T3 calls never hop through T1 stubs.
			if len(tc.pendingT3Relocs[fIdx]) > 0 {
				for _, pr := range tc.pendingT3Relocs[fIdx] {
					var word uint32
					var ok bool
					if pr.isTail {
						word, ok = encodeARM64B26(pr.site, targetOff)
					} else {
						word, ok = encodeARM64BL26(pr.site, targetOff)
					}
					if ok {
						_ = tc.jitArena.PatchWordAt(pr.site, word)
					}
				}
				tc.pendingT3Relocs[fIdx] = nil
			}
		} else {
			targetOff = t1Site + tc.t1ResumeOff[fIdx]
			if tc.wantTierUp[fIdx] && tc.t1ResumeOff[fIdx] > 0 {
				if word, ok := encodeARM64B26(t1Site, targetOff); ok {
					_ = tc.jitArena.PatchWordAt(t1Site, word)
				}
			}
		}
		tc.t3InternalAddr[fIdx] = tc.baseAddr + uintptr(targetOff)
		tc.tieredUp[fIdx].Store(1)
	}
	return tc.t3InternalAddr[localIdx], nil
}

func encodeARM64B26(site, target int) (uint32, bool) {
	diff := target - site
	if diff&3 != 0 {
		return 0, false
	}
	imm26 := diff >> 2
	if imm26 < -(1<<25) || imm26 >= (1<<25) {
		return 0, false
	}
	return 0x14000000 | (uint32(imm26) & 0x03FFFFFF), true
}

func encodeARM64BL26(site, target int) (uint32, bool) {
	diff := target - site
	if diff&3 != 0 {
		return 0, false
	}
	imm26 := diff >> 2
	if imm26 < -(1<<25) || imm26 >= (1<<25) {
		return 0, false
	}
	return 0x94000000 | (uint32(imm26) & 0x03FFFFFF), true
}

func (tc *TierUpCompiler) collectICHintsLocked(fIdx int) map[uint32]uint32 {
	sites := tc.icSites[fIdx]
	if len(sites) == 0 {
		return nil
	}
	var hints map[uint32]uint32
	for _, s := range sites {
		v := atomic.LoadInt32(s.slot)
		if v >= 0 {
			if hints == nil {
				hints = make(map[uint32]uint32, len(sites))
			}
			hints[s.opOff] = uint32(v)
		}
	}
	return hints
}

func (tc *TierUpCompiler) computeGlobalFactsLocked() {
	var sparseGlobals []shared.GlobalHint
	for i := 0; i < tc.numFuncs; i++ {
		hv, err := tc.ensureHintsLocked(i)
		if err != nil {
			return
		}
		if len(hv.sparseGlobals) > 0 {
			tc.allHints[i].globalStart = uint32(len(sparseGlobals))
			tc.allHints[i].globalCount = uint32(len(hv.sparseGlobals))
			sparseGlobals = append(sparseGlobals, hv.sparseGlobals...)
		}
	}
	if len(sparseGlobals) == 0 {
		return
	}
	// Populate directCallRefs accurately before computeGlobalInitOnlyWriters
	// so any directly-called writer is never misclassified as uncalled.
	for i := 0; i < tc.numFuncs; i++ {
		if !tc.allHints[i].flags.has(hintHasCall) {
			continue
		}
		r := wasm.NewReader(tc.m.Code[i].BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				break
			}
			if op == 0x10 || op == 0x12 { // call, return_call
				fidx, err := r.U32()
				if err != nil {
					break
				}
				if int(fidx) >= tc.importedFuncs {
					c := int(fidx) - tc.importedFuncs
					if c >= 0 && c < tc.numFuncs && tc.allHints[c].directCallRefs < ^uint8(0) {
						tc.allHints[c].directCallRefs++
					}
				}
				continue
			}
			if err := tc.classifier.SkipImmediate(r, op); err != nil {
				break
			}
		}
	}
	tc.privateGlobalOwner = computePrivateGlobalOwners(tc.m, tc.nGlobals, tc.allHints, sparseGlobals)
	tc.globalInitOnlyWriter = computeGlobalInitOnlyWriters(tc.m, tc.nGlobals, tc.allHints, sparseGlobals)
	tc.startGlobalConsts, tc.startReachable, tc.startFuncIdx = shared.ComputeStartGlobalConsts(tc.m, tc.globalInitOnlyWriter)
}

func (tc *TierUpCompiler) collectTierUpBatchLocked(root int) []int {
	const maxBatch = 64
	const maxDepth = 8
	visited := make(map[int]bool, maxBatch)
	order := make([]int, 0, maxBatch)
	var dfs func(fIdx, depth int)
	dfs = func(fIdx, depth int) {
		if len(order) >= maxBatch || visited[fIdx] {
			return
		}
		visited[fIdx] = true
		if depth < maxDepth {
			callees := shared.CollectLazyFrontier(
				tc.m, tc.analysis, &tc.classifier, []int{fIdx},
				func(idx int) bool {
					return idx != fIdx && tc.tieredUp[idx].Load() != 0
				},
				shared.LazyFrontierConfig{MaxBranchDepth: 8, MaxCallDepth: 1, MaxBatchBytes: 512 << 10},
			)
			for _, c := range callees {
				if c == fIdx || visited[c] {
					continue
				}
				if tc.tieredUp[c].Load() == 0 {
					dfs(c, depth+1)
				}
			}
			// For small immutable tables (<= 16 distinct local target functions),
			// promote table targets bottom-up so their clobber summaries & return
			// facts are ready before compiling fIdx.
			if depth <= 2 && tc.immutableTable.preparedLocal && len(tc.immutableTable.preparedTargets) > 0 {
				nTargets := 0
				for _, w := range tc.immutableTable.preparedTargets {
					for x := w; x != 0; x &= x - 1 {
						nTargets++
					}
				}
				if nTargets > 0 && nTargets <= 16 {
					for wi, w := range tc.immutableTable.preparedTargets {
						for x := w; x != 0; x &= x - 1 {
							bit := 0
							for y := x & -x; y > 1; y >>= 1 {
								bit++
							}
							li := wi*64 + bit
							if li >= 0 && li < tc.numFuncs && li != fIdx && !visited[li] && tc.tieredUp[li].Load() == 0 {
								dfs(li, depth+1)
							}
						}
					}
				}
			}
		}
		order = append(order, fIdx)
	}
	dfs(root, 0)
	return order
}

func (tc *TierUpCompiler) HasTierUpStubs() bool         { return tc != nil && tc.hasTierUpStubs }
func (tc *TierUpCompiler) PreparedIsolatedTables() bool { return tc != nil && tc.immutableTable.local }
func (tc *TierUpCompiler) ReserveBase() (uintptr, error) {
	if tc == nil || tc.jitArena == nil {
		return 0, nil
	}
	return tc.jitArena.ReserveBase()
}
func (tc *TierUpCompiler) Base() uintptr {
	if tc == nil {
		return 0
	}
	return tc.baseAddr
}
func (tc *TierUpCompiler) EntrySlices() ([]int, []int) { return tc.entry, tc.internalEntry }
func (tc *TierUpCompiler) UsedBytes() int {
	if tc == nil || tc.jitArena == nil {
		return 0
	}
	return tc.jitArena.UsedBytes()
}
func (tc *TierUpCompiler) CompiledCount() int {
	if tc == nil {
		return 0
	}
	return tc.numFuncs
}
func (tc *TierUpCompiler) Close() error {
	if tc == nil {
		return nil
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.closed {
		return nil
	}
	tc.closed = true
	if tc.jitArena != nil {
		return tc.jitArena.Close()
	}
	return nil
}
