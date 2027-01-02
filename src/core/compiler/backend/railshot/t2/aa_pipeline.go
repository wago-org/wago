// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// OptimizeConfig configures the shared Tier 2/3 optimization & register
// allocation pipeline used identically across amd64, arm64, and riscv64.
type OptimizeConfig struct {
	Module               *wasm.Module
	FuncIdx              int
	BodyLen              int
	GuardMode            bool
	FastTier             bool // Tier 2 fast O(N) vs Tier 3 full optimization
	ForceAll             bool // disable size/fast-tier cutoffs (tests/fuzzing)
	LazyCompile          bool
	SmallModule          bool // module fits in eager small-module T3 budget
	MemNoGrowKnown       bool // caller precomputed whether module contains memory.grow
	MemNoGrow            bool // valid when MemNoGrowKnown: module contains no memory.grow
	AllowPMULL           bool
	AllowFullSIMD        bool // host CPU supports full Wasm SIMD (NEON on arm64, AVX+SSE4.2 on amd64)
	V6GCMode             bool
	V6ReadOnly           bool
	CalleeClobbers       []CalleeClobber
	CalleeReturnFacts    []analysis.ReturnFact
	PrivateGlobalOwner   []int32
	GlobalInitOnlyWriter []int32
	ModGlobals           []ModuleGlobalPin
	ROModGlobals         []ModuleGlobalPin
	CalleeSavedGP        RegMask
	CalleeSavedFP        RegMask
	ExcludeGP            RegMask
	CalleeSavedABI       bool
	VerifyPasses         bool // run f.Verify() between optimization stages
}

// Optimize executes the unified Tier 2 (Fast) or Tier 3 (Full) optimization
// pipeline followed by TargetRegs-parameterized linear-scan register allocation.
func (f *Func) Optimize(cfg *OptimizeConfig) error {
	raFast, err := f.OptimizeIR(cfg)
	if err != nil {
		return err
	}
	if err := f.runRegAlloc(
		cfg.CalleeSavedGP,
		cfg.CalleeSavedFP,
		cfg.ExcludeGP,
		cfg.CalleeClobbers,
		cfg.CalleeSavedABI,
		cfg.ROModGlobals,
		cfg.GuardMode,
		raFast,
	); err != nil {
		return err
	}
	if cfg.VerifyPasses {
		if err := f.Verify(); err != nil {
			return err
		}
	}
	return nil
}

func (f *Func) verifyStage(cfg *OptimizeConfig) error {
	if !cfg.VerifyPasses {
		return nil
	}
	return f.Verify()
}

func (f *Func) recheckFastTier(cfg *OptimizeConfig, fastRPOCap, nCode int) bool {
	if cfg.ForceAll {
		return false
	}
	if cfg.SmallModule {
		rpoCap := 4096
		if t2LeanTinyGo {
			rpoCap = 2048
		}
		return len(f.RPO) > rpoCap || len(f.Nodes) > 32768 ||
			(t2LeanTinyGo && f.OpFlags&FlagBrTable != 0 && len(f.RPO) > 512 && len(f.Nodes) > 5000)
	}
	if cfg.LazyCompile {
		return len(f.RPO) > 2048 || len(f.Nodes) > 32768 ||
			(t2LeanTinyGo && f.OpFlags&FlagBrTable != 0 && len(f.RPO) > 512 && len(f.Nodes) > 5000)
	}
	if !cfg.FastTier {
		// Functions explicitly admitted to the tight TierT3 budget in large modules
		// should not be prematurely downgraded to fast-tier just because they contain
		// cold panic/bounds-check calls; only cap truly huge CFGs/IRs.
		return len(f.RPO) > max(fastRPOCap, 1024) || len(f.Nodes) > 20480
	}
	return len(f.RPO) > fastRPOCap || len(f.Nodes) > 4096 ||
		(nCode >= 32 && len(f.Nodes) > 2048 && len(f.RPO) > 128) ||
		(f.HasAnyCall && nCode >= 32 && (len(f.RPO) > 96 || len(f.Nodes) > 1536))
}

// OptimizeIR executes all SSA optimization passes, branch unwrapping,
// constant remat marking, and pre-regalloc fusion marking, returning whether
// fast-tier register allocation should be used.
func (f *Func) OptimizeIR(cfg *OptimizeConfig) (bool, error) {
	if cfg == nil {
		return false, ErrFallback
	}
	tgt := f.target()
	m := cfg.Module

	if len(f.RPO) == 0 {
		f.ComputeRPO()
	}
	if f.OpFlags&FlagMem != 0 && cfg.GuardMode && !f.MemAddr64 && f.inlineConstBulkMem(cfg) {
		f.runDCE()
	}
	if err := f.verifyStage(cfg); err != nil {
		return false, err
	}

	fastTier := cfg.FastTier && !cfg.ForceAll
	nCode := 0
	if m != nil {
		nCode = len(m.Code)
	}
	fastRPOCap := 192
	if nCode < 32 {
		fastRPOCap = 256
	}
	if !fastTier && !cfg.ForceAll && (len(f.RPO) > 2048 || len(f.Nodes) > 32768 ||
		(!f.HasAnyLoop && ((t2LeanTinyGo && (len(f.RPO) > 32 || len(f.Nodes) > 512)) || (!t2LeanTinyGo && (len(f.RPO) > 256 || len(f.Nodes) > 4096)))) ||
		(t2LeanTinyGo && f.OpFlags&FlagBrTable != 0 && len(f.RPO) > 512 && len(f.Nodes) > 5000)) {
		fastTier = true
	}

	// Propagate interprocedural return facts (constants, GC non-null/concrete/type)
	// and whole-module callee clobber/memory-effect summaries before CSE/GVN/LICM.
	f.CalleeReturnFacts = cfg.CalleeReturnFacts
	f.CalleeClobbers = cfg.CalleeClobbers
	if len(cfg.CalleeReturnFacts) > 0 && f.HasAnyCall {
		f.ApplyCalleeReturnFacts(cfg.CalleeReturnFacts)
	}

	// Mark init-only globals before CSE/LICM so read-only globals can be hoisted/remat'd.
	if len(cfg.GlobalInitOnlyWriter) > 0 && cfg.FuncIdx >= 0 && f.OpFlags&FlagGlobal != 0 {
		giw := cfg.GlobalInitOnlyWriter
		for i := range f.Nodes {
			nd := &f.Nodes[i]
			if !nd.Dead && nd.Op == OpGlobalGet && nd.Sub == 0 && int(nd.Imm32) < len(giw) {
				w := giw[nd.Imm32]
				if w == -1 || (w >= 0 && w != int32(cfg.FuncIdx)) {
					nd.Sub = 1
				}
			}
		}
	}

	// Early algebraic peepholes.
	if !fastTier {
		if f.OpFlags&FlagI64Mul != 0 {
			(&zRareFunc{f}).peepholeUmulh()
		}
		if f.OpFlags&FlagBitwise != 0 {
			f.peepholeDeMorgan()
			f.peepholeRangeChecks()
		}
		if f.OpFlags&FlagShift != 0 && tgt.Caps.SupportsBswap32 {
			(&zRareFunc{f}).peepholeBswap32()
		}
		if f.OpFlags&FlagBitwise != 0 && f.OpFlags&FlagShift != 0 && tgt.Caps.SupportsPrefixXor {
			rarePassHook(f, rarePeepholePrefixXor, cfg.AllowPMULL)
		}
		if f.HasV128 && f.targetArch() == ArchARM64 {
			ultraColdHook(f, ultraPeepholeSIMDBitmask)
		}
	}

	var memMinBytes uint64
	if m != nil {
		if mt, ok := m.MemoryType(0); ok && !mt.Shared && !mt.Limits.Addr64 {
			if shift := mt.EffectivePageSizeLog2(); shift <= 32 {
				if mt.Limits.Min >= (uint64(1) << (32 - shift)) {
					memMinBytes = 1 << 32
				} else {
					memMinBytes = mt.Limits.Min << shift
				}
			}
		}
	}
	f.MemMinBytes = memMinBytes

	// Fold constant-address loads from proven read-only private linear memory (.rodata).
	if !fastTier && m != nil && !f.MemAddr64 && f.OpFlags&FlagLoad != 0 && len(m.Memories) == 1 && len(m.Data) > 0 &&
		m.ImportedMemCount() == 0 && len(cfg.CalleeClobbers) == len(m.Code) && len(m.Code) > 0 {
		memExp := false
		for _, exp := range m.Exports {
			if exp.Index.Kind == wasm.ExternMem && exp.Index.Index == 0 {
				memExp = true
				break
			}
		}
		if !memExp {
			allRO := true
			for i := range cfg.CalleeClobbers {
				if !cfg.CalleeClobbers[i].GlobalsValid || !cfg.CalleeClobbers[i].NoMemWrite {
					allRO = false
					break
				}
			}
			if allRO {
				f.foldReadOnlyDataLoads(m, true)
			}
		}
	}

	if !fastTier {
		f.runDCE()
	}
	if err := f.verifyStage(cfg); err != nil {
		return false, err
	}
	if !fastTier && f.HasAnyCall && cfg.FuncIdx >= 0 && f.synthesizeTailRecursionLoop(cfg.FuncIdx) {
		f.runDCE()
	}

	dceDirty := false
	if !fastTier && !f.HasAnyLoop && len(f.Nodes) >= 20 {
		dceDirty = f.runLocalCSE()
	}
	if !fastTier && f.OpFlags&FlagMem != 0 {
		f.forwardDominatedLoads()
		dceDirty = true
	}
	idomValid := false
	if !fastTier && len(f.RPO) >= 8 {
		if !t2LeanTinyGo {
			(&zColdFunc{f}).foldRangeCheckBranches()
		}
		idomValid = f.foldDominatedBranches()
		if f.threadConstBranchEdges(false) {
			idomValid = false
			dceDirty = true
			f.mergeSinglePredBlocks()
			if f.OpFlags&FlagMem != 0 {
				f.forwardDominatedLoads()
			}
		}
	}
	if !fastTier && !t2LeanTinyGo && tgt.Arch == ArchARM64 && f.OpFlags&FlagFloat != 0 && len(f.RPO) >= 6 {
		if (&zColdFunc{f}).foldFPMinMaxNum() {
			idomValid = false
			f.mergeSinglePredBlocks()
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
			f.runDCE()
			dceDirty = false
		}
	}
	switched := !fastTier && !t2LeanTinyGo && len(f.RPO) >= 12 && (&zColdFunc{f}).foldSwitchChainsToBrTable()
	if switched {
		f.OpFlags |= FlagBrTable
		idomValid = false
		f.runDCE()
		dceDirty = false
	}
	if len(cfg.PrivateGlobalOwner) > 0 && f.OpFlags&FlagGlobal != 0 {
		(&zColdFunc{f}).promotePrivateGlobals(cfg.FuncIdx, cfg.PrivateGlobalOwner, cfg.ModGlobals)
	}
	if f.OpFlags&FlagGlobal != 0 {
		(&zColdFunc{f}).forwardLocalGlobals(cfg.CalleeClobbers)
		dceDirty = true
	}
	if !fastTier && len(f.RPO) > 1 {
		if f.mergeSinglePredBlocks() {
			idomValid = false
			if switched && f.OpFlags&FlagMem != 0 {
				f.forwardDominatedLoads()
				dceDirty = true
			}
		}
	}
	if fastTier && switched && !f.recheckFastTier(cfg, fastRPOCap, nCode) {
		fastTier = false
	}
	if !fastTier && len(f.RPO) > 2 && f.OpFlags&(FlagBitwise|FlagShift) != 0 && (&zColdFunc{f}).peepholeKnownBits() {
		dceDirty = true
		if f.threadConstBranchEdges(false) {
			idomValid = false
			if f.mergeSinglePredBlocks() {
				idomValid = false
			}
		}
	}
	if f.OpFlags&FlagBrTable != 0 && ultraColdHook(f, ultraLowerTwoTargetBrTables) {
		idomValid = false
		if f.mergeSinglePredBlocks() {
			idomValid = false
		}
	}
	allowCondStore := m == nil || len(m.Memories) == 0 || !m.Memories[0].Shared
	ifConverted := len(f.RPO) >= 3 && (!fastTier || len(f.RPO) <= 32) && f.ifConvertDiamonds(allowCondStore)
	if ifConverted {
		f.OpFlags |= FlagSelect
		idomValid = false
		dceDirty = true
	}
	if len(f.RPO) > 1 && f.mergeSinglePredBlocks() {
		idomValid = false
		if (switched || ifConverted) && f.OpFlags&FlagMem != 0 {
			f.forwardDominatedLoads()
			dceDirty = true
		}
	}
	if ifConverted && !fastTier && !f.HasAnyLoop && f.runLocalCSE() {
		dceDirty = true
	}
	if fastTier && ifConverted && !f.recheckFastTier(cfg, fastRPOCap, nCode) {
		fastTier = false
	}
	if !cfg.FastTier && f.OpFlags&FlagBrTable != 0 && ultraColdHook(f, ultraDeReloopConstBrTable) {
		idomValid = false
		f.mergeSinglePredBlocks()
		f.foldDominatedBranches()
		f.mergeSinglePredBlocks()
		f.runDCE()
		dceDirty = false
		if fastTier && !f.recheckFastTier(cfg, fastRPOCap, nCode) {
			fastTier = false
		}
	}
	if !fastTier && len(f.RPO) > 3 {
		if f.threadConstBranchEdges(true) {
			idomValid = false
			f.threadConstBranchEdges(true)
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
			f.mergeSinglePredBlocks()
			f.foldDominatedBranches()
			f.mergeSinglePredBlocks()
			(&zColdFunc{f}).foldUnrolledConstants()
			if f.OpFlags&FlagMem != 0 {
				f.forwardDominatedLoads()
			}
			if f.ifConvertDiamonds(allowCondStore) {
				f.OpFlags |= FlagSelect
				f.mergeSinglePredBlocks()
			}
			f.runDCE()
			dceDirty = false
		}
		if !t2LeanTinyGo && f.OpFlags&(FlagSelect|FlagBitwise) == (FlagSelect|FlagBitwise) && (&zColdFunc{f}).sinkBitmaskSelectChains() {
			idomValid = false
			dceDirty = true
		}
	}
	if err := f.verifyStage(cfg); err != nil {
		return false, err
	}

	memBelow4GiB := false
	memBelow4GiB64K := false
	memBelow2GiB := false
	if m != nil {
		if mt, ok := m.MemoryType(0); ok && cfg.GuardMode && !mt.Limits.Addr64 {
			if mt.MaxByteLimitBelow4GiB() {
				memBelow4GiB = true
				if mt.EffectivePageSizeLog2() == 16 {
					memBelow4GiB64K = true
				}
				if mt.Limits.HasMax {
					if shift := mt.EffectivePageSizeLog2(); shift <= 31 && mt.Limits.Max <= (uint64(1)<<(31-shift)) {
						memBelow2GiB = true
					}
				}
			} else if !mt.Limits.HasMax && mt.Limits.Min < 65536 && mt.EffectivePageSizeLog2() == 16 && m.ImportedMemCount() == 0 {
				// Unbounded local 32-bit guarded memories cap growth at 65535 pages
				// (4 GiB - 64 KiB) in compile_metadata.go, making memBelow4GiB sound
				// even when linear memory is exported or uses memory.grow.
				memBelow4GiB = true
				memBelow4GiB64K = true
			}
			if !memBelow2GiB && mt.Limits.Min < 65536 && m.ImportedMemCount() == 0 {
				// Private (unexported, unimported) memory with no memory.grow in module
				// can never grow to 4 GiB (or 2 GiB when Min <= 2 GiB).
				memExported := false
				for _, exp := range m.Exports {
					if exp.Index.Kind == wasm.ExternMem && exp.Index.Index == 0 {
						memExported = true
						break
					}
				}
				if !memExported {
					hasGrow := false
					if cfg.MemNoGrowKnown {
						hasGrow = !cfg.MemNoGrow
					} else {
						hasGrow = ModuleHasMemGrow(m)
					}
					if !hasGrow {
						memBelow4GiB = true
						if mt.EffectivePageSizeLog2() == 16 {
							memBelow4GiB64K = true
						}
						if shift := mt.EffectivePageSizeLog2(); shift <= 31 && mt.Limits.Min <= (uint64(1)<<(31-shift)) {
							memBelow2GiB = true
						}
					}
				}
			}
		}
	}

	rematDoneNodes := -1
	if f.HasAnyLoop && fastTier {
		(&zColdFunc{f}).optimizeLoopFast(cfg, memBelow4GiB, memBelow4GiB64K, memMinBytes, idomValid, dceDirty)
	} else if f.HasAnyLoop {
		var err error
		rematDoneNodes, err = (&zColdFunc{f}).optimizeLoopT3(cfg, tgt, nCode, memBelow4GiB, memBelow4GiB64K, memBelow2GiB, memMinBytes, allowCondStore, fastTier, idomValid, dceDirty)
		if err != nil {
			return false, err
		}
	} else {
		if cfg.V6GCMode && f.HasGCAlloc && f.OpFlags&FlagGC != 0 {
			if ultraColdHook(f, ultraScalarReplaceGCV6Structs) {
				f.runDCE()
			}
			ultraColdHook(f, ultraElideFreshGCWriteBarriers)
		}
		if cfg.V6GCMode && f.OpFlags&FlagGC != 0 {
			if ultraColdHook(f, ultraForwardGCV6StructLoads) {
				f.runDCE()
			}
			ultraColdHook(f, ultraV6LoopFreeCSE)
		}
		if !fastTier && f.OpFlags&FlagDivRem != 0 {
			if (&zRareFunc{f}).lowerLoopConstDivRem() {
				f.runDCE()
			}
		}
		if f.OpFlags&FlagMem != 0 {
			if !fastTier && f.OpFlags&FlagStore != 0 {
				(&zRareFunc{f}).coalesceAdjacentConstStores()
				if f.OpFlags&FlagShift != 0 && (&zRareFunc{f}).combineAdjacentByteStores() {
					f.runDCE()
				}
			}
			if cfg.GuardMode && !fastTier {
				f.foldSafeLoadOffsetsMem(memBelow4GiB64K)
				if f.OpFlags&FlagShift != 0 {
					f.foldSafeScaledLoads(memBelow4GiB)
				}
			}
			if f.targetArch() != ArchAMD64 {
				f.foldKnownBoundOffsets()
				f.promoteBlockHostBases(cfg.GuardMode)
			}
		}
		if !fastTier && f.OpFlags&(FlagBitwise|FlagSelect) != 0 && f.peepholeMergeBitRanges() {
			f.runDCE()
		}
		if !fastTier && f.OpFlags&FlagBitwise != 0 && f.peepholeMultiEqBitmask() {
			f.runDCE()
		}
		if !fastTier && f.dedupConstants() {
			f.runDCE()
		}
	}
	f.elimRedundantZeroExt()
	if !fastTier {
		f.runDCE()
	}
	if !fastTier && f.OpFlags&FlagDivRem != 0 {
		(&zRareFunc{f}).markNonTrappingDivs()
	}
	if !fastTier && !f.HasAnyLoop && len(f.RPO) >= 3 && f.inlineTrivialReturnBlocks() {
		f.runDCE()
	}

	// Unwrap negated/boolean-vs-zero branch conditions on 0/1 compare results.
	if (!fastTier || f.HasAnyLoop) && len(f.Nodes) > 0 {
		unwrappedEqz := false
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.Term == TermBranch && b.TermCond != NoVal {
				for {
					cn := &f.Nodes[b.TermCond]
					if cn.Dead {
						break
					}
					if cn.Op == OpI32Eqz && cn.Arg0 != NoVal && f.Nodes[cn.Arg0].Op.IsCompare() {
						b.TermCond = cn.Arg0
						b.Succ0, b.Succ1 = b.Succ1, b.Succ0
						unwrappedEqz = true
						continue
					}
					if (cn.Op == OpI32GtS || cn.Op == OpI32GtU || cn.Op == OpI32Ne || cn.Op == OpI32LeS || cn.Op == OpI32LeU || cn.Op == OpI32Eq) &&
						cn.Arg0 != NoVal && cn.Arg1 != NoVal &&
						f.Nodes[cn.Arg0].Op.IsCompare() && f.Nodes[cn.Arg1].Op == OpConstI32 && f.Nodes[cn.Arg1].Imm64 == 0 {
						b.TermCond = cn.Arg0
						if cn.Op == OpI32LeS || cn.Op == OpI32LeU || cn.Op == OpI32Eq {
							b.Succ0, b.Succ1 = b.Succ1, b.Succ0
						}
						unwrappedEqz = true
						continue
					}
					break
				}
			}
		}
		if unwrappedEqz {
			f.runDCE()
		}
	}
	if err := f.verifyStage(cfg); err != nil {
		return false, err
	}

	if fastTier && !f.HasAnyLoop {
		for i := range f.Nodes {
			if f.Nodes[i].Op.IsConst() {
				f.Nodes[i].Remat = true
			}
		}
	} else if rematDoneNodes != len(f.Nodes) {
		f.markConstRemat()
	}
	if !fastTier && (f.OpFlags&(FlagI64Mul|FlagShift) != 0 || len(f.RPO) >= 6) {
		f.fuseOverflowChecks()
	}
	f.markPreRegAllocFusions()
	f.TmpSlab.ReclaimIfLarge(slabReclaimThreshold)
	raFast := (fastTier || (!cfg.ForceAll && tgt.Arch != ArchAMD64 && tgt.Arch != ArchARM64 && len(f.RPO) > 256 && len(f.Nodes) > 4096)) && !(f.HasAnyLoop && nCode < 32 && len(f.RPO) <= 512 && len(f.Nodes) <= 6144)
	return raFast, nil
}

//go:noinline
func (zc *zColdFunc) optimizeLoopFast(cfg *OptimizeConfig, memBelow4GiB, memBelow4GiB64K bool, memMinBytes uint64, idomValid, dceDirty bool) {
	f := zc.Func
	if f.OpFlags&FlagDivRem != 0 {
		(&zRareFunc{f}).lowerLoopConstDivRem()
		dceDirty = true
	}
	if dceDirty {
		f.runDCE()
	}
	if len(f.Nodes) >= 16 && len(f.RPO) <= 256 {
		zc.runLICM(cfg.GuardMode, memBelow4GiB, memMinBytes, cfg.CalleeClobbers, idomValid, cfg.V6ReadOnly, true)
	}
	if cfg.V6GCMode && f.OpFlags&FlagGC != 0 {
		if f.HasGCAlloc {
			ultraColdHook(f, ultraElideFreshGCWriteBarriers)
		}
		ultraColdHook(f, ultraElimGCV6BoundsChecks)
		ultraColdHook(f, ultraPromoteLoopStructFields)
	}
	if cfg.GuardMode && f.OpFlags&FlagMem != 0 && len(f.Nodes) <= 1024 {
		f.foldSafeLoadOffsets()
		if !f.MemAddr64 && !f.hasRegRegDisp() {
			f.promoteBlockHostBases(cfg.GuardMode)
		}
	}
	if len(f.Nodes) >= 32 && f.dedupConstants() {
		f.runDCE()
	}
}

//go:noinline
func (zc *zColdFunc) optimizeLoopT3(
	cfg *OptimizeConfig,
	tgt *Target,
	nCode int,
	memBelow4GiB, memBelow4GiB64K, memBelow2GiB bool,
	memMinBytes uint64,
	allowCondStore, fastTier, idomValid, dceDirty bool,
) (int, error) {
	f := zc.Func
	if f.OpFlags&FlagSelect != 0 && zc.simplifyDeadOnExitLoopSelects() {
		dceDirty = true
	}
	hasMultiBlockLoop := func() bool {
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.IsLoopHdr && b.Succ0 != bid && b.Succ1 != bid {
				return true
			}
		}
		return false
	}
	hasTrapBlock := func() bool {
		for _, bid := range f.RPO {
			if f.Blocks[bid].Term == TermTrap {
				return true
			}
		}
		return false
	}
	if hasMultiBlockLoop() && zc.rotateTopTestedLoops(idomValid) {
		idomValid = false
		if f.foldConstCmpSelectAndBranches() {
			f.rebuildPredsAndPrunePhis()
			if f.mergeSinglePredBlocks() {
				f.ComputeRPO()
			}
		}
		f.runDCE()
		dceDirty = false
	}
	if len(f.Phis) > 0 && zc.rebiaseNegativeLoopIVs() {
		dceDirty = true
	}
	if hasMultiBlockLoop() && hasTrapBlock() && rarePassHook(f, rareElimLoopBoundsChecks, false) {
		idomValid = false
		dceDirty = true
		if f.threadConstBranchEdges(false) {
			f.mergeSinglePredBlocks()
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
		}
	}
	if zc.ensureLoopPreheaders() {
		idomValid = false
	}
	if f.OpFlags&FlagDivRem != 0 {
		zr := &zRareFunc{f}
		zr.lowerLoopConstDivRem()
		zr.markNonTrappingDivs()
		if zr.hoistLoopInvDivRem() {
			idomValid = false
		}
		dceDirty = true
	}
	if f.OpFlags&FlagMem != 0 {
		if cfg.GuardMode && f.OpFlags&FlagGlobal != 0 && f.canonicalizeStackFrameSubOffsets() {
			dceDirty = true
		}
		if len(f.Phis) >= 2 && zc.promoteLoopDerivedStepPhis() {
			dceDirty = true
		}
		if f.MemMinBytes > 0 {
			f.foldKnownBoundOffsets()
		}
		if cfg.GuardMode && zc.foldSafeAddOffsets(cfg.GuardMode, memBelow4GiB, memBelow2GiB) {
			dceDirty = true
		}
		dceDirty = true
	}
	if dceDirty {
		f.runDCE()
		dceDirty = false
	}
	if cfg.V6GCMode && f.HasGCAlloc && f.OpFlags&FlagGC != 0 {
		if ultraColdHook(f, ultraScalarReplaceGCV6Structs) {
			f.runDCE()
		}
	}
	f.markConstRemat()
	rematNodes := len(f.Nodes)
	promotedDiamond, _ := zc.runLICM(cfg.GuardMode, memBelow4GiB, memMinBytes, cfg.CalleeClobbers, idomValid, cfg.V6ReadOnly, false)
	if len(f.RAIdom) != len(f.Blocks) {
		idomValid = false
	}
	// Post-LICM bounds check elimination: LICM hoists invariant slice/string
	// length loads (e.g. mem[hdr]) to the preheader; forwarding them unifies
	// loop-header and in-loop length nodes so elimLoopBoundsChecks can fold
	// redundant trap branches before unrolling and vectorization.
	if f.OpFlags&FlagMem != 0 && hasMultiBlockLoop() && hasTrapBlock() {
		f.forwardDominatedLoads()
		if rarePassHook(f, rareElimLoopBoundsChecks, false) {
			idomValid = false
			if f.threadConstBranchEdges(false) {
				f.mergeSinglePredBlocks()
				f.ComputeRPO()
				f.rebuildPredsAndPrunePhis()
			}
			f.runDCE()
		}
	}
	if promotedDiamond {
		if f.ifConvertDiamonds(allowCondStore) {
			f.OpFlags |= FlagSelect
			idomValid = false
			if f.mergeSinglePredBlocks() {
				idomValid = false
			}
		}
	}
	if promotedDiamond && zc.foldUnrolledConstants() {
		f.ComputeRPO()
		f.rebuildPredsAndPrunePhis()
		f.mergeSinglePredBlocks()
		if f.threadConstBranchEdges(true) {
			f.mergeSinglePredBlocks()
		}
		f.runDCE()
		f.runLocalCSE()
	}
	if zc.reassociateLoopAdds() {
		f.runDCE()
	}
	loopCloned := false
	giantLoopCFG := !cfg.ForceAll && (len(f.RPO) > 192 || len(f.Nodes) > 3072 || (nCode > 64 && (len(f.RPO) > 128 || len(f.Nodes) > 2048)))
	medLoopCFG := giantLoopCFG || (!cfg.ForceAll && nCode > 64 && (len(f.RPO) > 64 || len(f.Nodes) > 1024))
	multiLoop := hasMultiBlockLoop()
	if !medLoopCFG && multiLoop && rarePassHook(f, rareUnswitchInvariantLoopBranches, false) {
		f.runDCE()
		idomValid = false
		loopCloned = true
	}
	if !medLoopCFG && ((multiLoop && hasTrapBlock()) || (cfg.V6GCMode && f.OpFlags&FlagGC != 0)) && rarePassHook(f, rareVersionCountedLoopTrapGuards, false) {
		f.runDCE()
		idomValid = false
		loopCloned = true
	}
	if loopCloned && zc.ensureLoopPreheaders() {
		idomValid = false
		zc.runLICM(cfg.GuardMode, memBelow4GiB, memMinBytes, cfg.CalleeClobbers, idomValid, cfg.V6ReadOnly, false)
	}
	if cfg.V6GCMode && f.OpFlags&FlagGC != 0 {
		if f.HasGCAlloc {
			ultraColdHook(f, ultraElideFreshGCWriteBarriers)
		}
		ultraColdHook(f, ultraElimGCV6BoundsChecks)
		ultraColdHook(f, ultraPromoteLoopStructFields)
	}
	if cfg.GuardMode && f.OpFlags&FlagMem != 0 {
		f.foldSafeLoadOffsetsMem(memBelow4GiB64K)
		if f.OpFlags&FlagShift != 0 {
			f.foldSafeScaledLoads(memBelow4GiB)
		}
	}
	if f.OpFlags&FlagMem != 0 && zc.foldSafeAddOffsets(cfg.GuardMode, memBelow4GiB, memBelow2GiB) {
		f.runDCE()
	}
	if f.OpFlags&FlagLoad != 0 && f.OpFlags&FlagShift != 0 && f.OpFlags&FlagBitwise != 0 && (cfg.ForceAll || len(f.Nodes) <= 1536) && (&zRareFunc{f}).combineAdjacentByteLoads() {
		f.runDCE()
	}
	sinkCap := 128
	if !t2LeanTinyGo {
		sinkCap = 512
	}
	if len(f.RPO) > 2 && (cfg.ForceAll || len(f.RPO) <= sinkCap) {
		f.sinkColdExitPureNodes()
	}
	if err := f.verifyStage(cfg); err != nil {
		return -1, err
	}

	// Recognize single-block memset / memcpy / memmove and SWAR strlen/memchr
	// scalar loops before unrolling shatters them into multi-block chains.
	if f.OpFlags&FlagStore != 0 && tgt.Arch != ArchRISCV64 && (cfg.ForceAll || len(f.RPO) <= 96) && (&zRareFunc{f}).recognizeLoopIdioms() {
		f.runDCE()
	}
	if cfg.GuardMode && f.OpFlags&FlagLoad != 0 && !t2LeanTinyGo && f.recognizeSWARByteScan(cfg.GuardMode) {
		f.runDCE()
	}

	// Coalesce adjacent constant stores before VecPlan matching and unrolling
	// so unrolled byte/halfword/word memset loops collapse to i64.store and
	// match 64B/iter NEON/AVX2 fill vectorizers cleanly.
	if f.OpFlags&FlagStore != 0 && (&zRareFunc{f}).coalesceAdjacentConstStores() {
		f.runDCE()
	}

	// Attach VecPlans once before unrolling so vectorizable loops are preserved
	// intact for NEON/AVX2/RVV lowering; invalidate if unrolling mutates loops.
	if f.OpFlags&FlagStore != 0 && f.VecLoopMatcher == nil {
		f.MatchVecPlans()
	}
	if f.MemAddr64 && f.OpFlags&FlagMem != 0 && ultraColdHook(f, ultraHoistMem64LoopBounds) {
		f.runDCE()
	}
	eagerHeavyOK := !giantLoopCFG && (cfg.LazyCompile || cfg.SmallModule || nCode < 32 || len(f.RPO) <= 64)
	unrolled := false
	if !giantLoopCFG && zc.unrollCountedLoops() {
		unrolled = true
		f.ComputeRPO()
		zc.foldUnrolledConstants()
		f.runLocalCSE()
		f.runDCE()
		if (eagerHeavyOK || !fastTier) && len(f.Nodes) <= 1024 && zc.unrollCountedLoops() {
			f.ComputeRPO()
			zc.foldUnrolledConstants()
			f.runLocalCSE()
			f.runDCE()
		}
	}
	if err := f.verifyStage(cfg); err != nil {
		return -1, err
	}
	if !giantLoopCFG && f.targetArch() == ArchARM64 && f.OpFlags&FlagBitwise != 0 {
		if rarePassHook(f, rareUnrollPredicatedBitScanLoops, false) {
			unrolled = true
		}
	}
	if !giantLoopCFG && (eagerHeavyOK || !fastTier) {
		dynUnrolled := zc.unrollDynamicCountedLoops(4, cfg.GuardMode)
		if (cfg.SmallModule || cfg.LazyCompile || (len(f.RPO) <= 64 && len(f.Nodes) <= 1536)) && zc.unrollDynamicCountedLoops(2, cfg.GuardMode) {
			dynUnrolled = true
		}
		if dynUnrolled {
			zc.foldUnrolledConstants()
		}
		smallUnrolled := (cfg.ForceAll || nCode <= 96 || (len(f.RPO) <= 128 && len(f.Nodes) <= 2048)) && zc.unrollSmallInnerLoops(4)
		if smallUnrolled {
			zc.foldUnrolledConstants()
		}
		if dynUnrolled || smallUnrolled {
			unrolled = true
			if cfg.GuardMode && f.OpFlags&FlagMem != 0 {
				f.foldSafeLoadOffsetsMem(memBelow4GiB64K)
				if f.OpFlags&FlagShift != 0 {
					f.foldSafeScaledLoads(memBelow4GiB)
				}
				zc.foldSafeAddOffsets(cfg.GuardMode, memBelow4GiB, memBelow2GiB)
				if !f.MemAddr64 && !f.hasRegRegDisp() {
					f.promoteBlockHostBases(cfg.GuardMode)
				}
			}
			f.runLocalCSE()
			f.runDCE()
		}
	}
	if unrolled {
		f.InvalidateVecPlans()
	}
	if err := f.verifyStage(cfg); err != nil {
		return -1, err
	}
	postDirty := false
	if (unrolled || loopCloned) && f.OpFlags&FlagMem != 0 {
		if cfg.GuardMode && memBelow4GiB64K && !unrolled {
			f.foldSafeLoadOffsetsMem(true)
		}
		f.foldKnownBoundOffsets()
		postDirty = true
	}
	if !medLoopCFG && f.targetArch() != ArchAMD64 && hasMultiBlockLoop() {
		rarePassHook(f, rareDupTinyLoopLatches, false)
	}
	deduped := f.dedupConstants()
	if deduped {
		postDirty = true
	}
	if !medLoopCFG && (eagerHeavyOK || !fastTier) && hasTrapBlock() && rarePassHook(f, rareSplitColdTrapOrBranches, false) {
		f.foldDominatedBranches()
		f.mergeSinglePredBlocks()
		postDirty = true
	}
	if len(f.RPO) >= 6 && f.propagateBranchFacts() {
		postDirty = true
	}
	if len(f.RPO) > 1 && len(f.Nodes) >= 24 && (!giantLoopCFG || len(f.RPO) <= 256) && f.runDomGVN() {
		postDirty = true
	}
	if f.OpFlags&(FlagBitwise|FlagSelect) != 0 && f.peepholeMergeBitRanges() {
		postDirty = true
	}
	if f.OpFlags&FlagBitwise != 0 && f.peepholeMultiEqBitmask() {
		postDirty = true
	}
	if postDirty {
		for _, bid := range f.RPO {
			b := &f.Blocks[bid]
			if b.Term == TermBranch && b.TermCond != NoVal && f.Nodes[b.TermCond].Op == OpConstI32 {
				if f.threadConstBranchEdges(true) {
					f.mergeSinglePredBlocks()
				}
				break
			}
		}
	}
	if f.OpFlags&FlagMem != 0 {
		if unrolled || postDirty {
			f.forwardDominatedLoads()
		}
		if !f.HasAnyCall && f.OpFlags&(FlagGlobal|FlagStore) == (FlagGlobal|FlagStore) {
			if f.promotePrivateShadowStack() {
				postDirty = true
			}
		}
		if f.OpFlags&FlagStore != 0 {
			if len(f.RPO) <= 64 && f.elimDeadStores() {
				postDirty = true
			}
			if (unrolled || postDirty) && (&zRareFunc{f}).coalesceAdjacentConstStores() {
				postDirty = true
			}
			if f.OpFlags&FlagShift != 0 && (&zRareFunc{f}).combineAdjacentByteStores() {
				postDirty = true
			}
		}
	}
	if !giantLoopCFG && (cfg.GuardMode || f.MemAddr64) && (tgt.Caps.SupportsV128 || tgt.Arch == ArchAMD64) && f.OpFlags&FlagMem != 0 && (&zRareFunc{f}).runSLPVectorize(cfg.AllowFullSIMD) {
		postDirty = true
	}
	if cfg.V6GCMode && f.OpFlags&FlagGC != 0 {
		if f.HasGCAlloc && (unrolled || postDirty) {
			if ultraColdHook(f, ultraScalarReplaceGCV6Structs) {
				postDirty = true
			}
			ultraColdHook(f, ultraElideFreshGCWriteBarriers)
		}
		if ultraColdHook(f, ultraForwardGCV6StructLoads) {
			postDirty = true
		}
	}
	if postDirty {
		f.runDCE()
	}
	if unrolled {
		zc.reassociateUnrolledReductions()
	}
	if f.OpFlags&FlagBrTable != 0 && !fastTier && !t2LeanTinyGo && f.threadBrTableDispatchLoops() {
		f.runDCE()
	}
	if !medLoopCFG && !fastTier && !t2LeanTinyGo && f.targetArch() != ArchAMD64 && len(f.RPO) <= 64 {
		f.scheduleInnerLoops()
	}
	if cfg.GuardMode && f.OpFlags&FlagMem != 0 && len(f.Nodes) <= 1536 {
		f.clusterAdjacentMemOps()
	}
	f.scheduleTermCondEarly()
	if !medLoopCFG {
		if f.HasAnyCall {
			rarePassHook(f, rareSplitCallFreeLoopExits, false)
			rarePassHook(f, rareSplitOuterLoopGaps, false)
		} else if f.HasAnyLoop && len(f.RPO) >= 4 && len(f.RPO) <= 512 && len(f.Nodes) <= 8192 {
			minNodes := 96
			if tgt.Arch == ArchARM64 {
				minNodes = 192
			}
			if len(f.Nodes) >= minNodes {
				rarePassHook(f, rareSplitOuterLoopGaps, false)
			}
		}
	}
	if unrolled && f.OpFlags&FlagStore != 0 && f.VecLoopMatcher == nil {
		f.MatchVecPlans()
	}
	if deduped || postDirty || unrolled || loopCloned {
		rematNodes = -1
	}
	return rematNodes, nil
}

// ModuleHasMemGrow reports whether any local function body in m contains a
// memory.grow (0x40) opcode. Call once per module and pass via OptimizeConfig
// to avoid O(N^2) rescans across functions.
func ModuleHasMemGrow(m *wasm.Module) bool {
	if m == nil {
		return false
	}
	for ci := range m.Code {
		r := wasm.NewReader(m.Code[ci].BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return true
			}
			if op == 0x40 {
				return true
			}
			if err := wasm.SkipInstructionImmediate(r, op); err != nil {
				return true
			}
		}
	}
	return false
}

// ComputeLoopLiveMasks exports loop-live register mask computation for tests.
func (f *Func) ComputeLoopLiveMasks() { (&zColdFunc{f}).computeLoopLiveMasks() }

// MarkPreRegAllocFusions exports the pre-regalloc instruction fusion marker
// for unit tests and backend safety audits.
func (f *Func) MarkPreRegAllocFusions() { f.markPreRegAllocFusions() }

// RunDCE exports dead-code elimination for unit tests.
func (f *Func) RunDCE() { f.runDCE() }

// RunLocalCSE exports local CSE for unit tests.
func (f *Func) RunLocalCSE() bool { return f.runLocalCSE() }

// FoldDominatedBranches exports dominated-branch folding for unit tests.
func (f *Func) FoldDominatedBranches() bool { return f.foldDominatedBranches() }

// ThreadConstBranchEdges exports constant-branch edge threading for unit tests.
func (f *Func) ThreadConstBranchEdges(allowShortCircuit bool) bool {
	return f.threadConstBranchEdges(allowShortCircuit)
}

// RunLICM exports loop-invariant code motion for unit tests.
func (f *Func) RunLICM(guardMode, memBelow4GiB bool, memMinBytes uint64, calleeClobbers []CalleeClobber, idomValid, v6ReadOnly, fastTier bool) (bool, bool) {
	return (&zColdFunc{f}).runLICM(guardMode, memBelow4GiB, memMinBytes, calleeClobbers, idomValid, v6ReadOnly, fastTier)
}

// RunRegAlloc exports register allocation for unit tests.
func (f *Func) RunRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP RegMask, calleeClobbers []CalleeClobber, calleeSavedABI bool, roModGlobals []ModuleGlobalPin, guardMode, fastTier bool) error {
	return f.runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP, calleeClobbers, calleeSavedABI, roModGlobals, guardMode, fastTier)
}
