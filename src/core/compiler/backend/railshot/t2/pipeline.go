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
	AllowPMULL           bool
	V6GCMode             bool
	V6ReadOnly           bool
	CalleeClobbers       []CalleeClobber
	CalleeReturnFacts    []analysis.ReturnFact
	PrivateGlobalOwner   []int32
	GlobalInitOnlyWriter []int32
	ModGlobals           []ModuleGlobalPin
	ROModGlobals         map[uint32]Reg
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

// OptimizeIR executes all SSA optimization passes, branch unwrapping,
// constant remat marking, and pre-regalloc fusion marking, returning whether
// fast-tier register allocation should be used.
func (f *Func) OptimizeIR(cfg *OptimizeConfig) (bool, error) {
	if cfg == nil {
		return false, ErrFallback
	}
	tgt := f.target()
	m := cfg.Module
	verify := func(stage string) error {
		if !cfg.VerifyPasses {
			return nil
		}
		return f.Verify()
	}

	if len(f.RPO) == 0 {
		f.ComputeRPO()
	}
	if err := verify("post-build"); err != nil {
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
	recheckFastTier := func() bool {
		if cfg.ForceAll {
			return false
		}
		if cfg.LazyCompile || cfg.SmallModule {
			return len(f.RPO) > 2048 || len(f.Nodes) > 32768
		}
		if tgt.Arch == ArchAMD64 {
			return len(f.RPO) > fastRPOCap || len(f.Nodes) > 4096 ||
				(nCode >= 32 && len(f.Nodes) > 2048 && len(f.RPO) > 128) ||
				(f.HasAnyCall && nCode >= 32 && (len(f.RPO) > 96 || len(f.Nodes) > 1536))
		}
		return len(f.RPO) > fastRPOCap || len(f.Nodes) > 4096 ||
			(nCode >= 32 && len(f.Nodes) > 1536 && len(f.RPO) > 96) ||
			(f.HasAnyCall && nCode >= 32 && (len(f.RPO) > 64 || len(f.Nodes) > 1024))
	}

	// Propagate interprocedural constant return facts from earlier SCC waves
	// (keeping every OpCall alive for side effects) before CSE/GVN/folding.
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
	if f.OpFlags&FlagI64Mul != 0 {
		f.peepholeUmulh()
	}
	if f.OpFlags&FlagBitwise != 0 {
		f.peepholeDeMorgan()
		f.peepholeRangeChecks()
	}
	if f.OpFlags&FlagShift != 0 && tgt.Caps.SupportsBswap32 {
		f.peepholeBswap32()
	}
	if f.OpFlags&FlagBitwise != 0 && f.OpFlags&FlagShift != 0 && tgt.Caps.SupportsPrefixXor {
		f.peepholePrefixXor(cfg.AllowPMULL)
	}
	if f.HasV128 {
		f.PeepholeSIMDBitmask()
	}

	var memMinBytes uint64
	if m != nil {
		if mt, ok := m.MemoryType(0); ok && !mt.Shared {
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

	f.elimRedundantZeroExt()
	f.runDCE()
	if err := verify("post-peephole"); err != nil {
		return false, err
	}

	dceDirty := false
	if !fastTier {
		dceDirty = f.runLocalCSE()
	}
	if !fastTier && f.OpFlags&FlagMem != 0 {
		f.forwardDominatedLoads()
		dceDirty = true
	}
	idomValid := false
	if !fastTier {
		f.foldRangeCheckBranches()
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
	switched := f.foldSwitchChainsToBrTable()
	if switched {
		f.OpFlags |= FlagBrTable
		idomValid = false
		f.runDCE()
		dceDirty = false
	}
	if len(cfg.PrivateGlobalOwner) > 0 && f.OpFlags&FlagGlobal != 0 {
		f.promotePrivateGlobals(cfg.FuncIdx, cfg.PrivateGlobalOwner, cfg.ModGlobals)
	}
	if f.OpFlags&FlagGlobal != 0 {
		f.forwardLocalGlobals(cfg.CalleeClobbers)
		dceDirty = true
	}
	if f.mergeSinglePredBlocks() {
		idomValid = false
		if switched && f.OpFlags&FlagMem != 0 {
			f.forwardDominatedLoads()
			dceDirty = true
		}
	}
	if fastTier && switched && !recheckFastTier() {
		fastTier = false
	}
	if !fastTier && f.peepholeKnownBits() {
		dceDirty = true
		if f.threadConstBranchEdges(false) {
			idomValid = false
			if f.mergeSinglePredBlocks() {
				idomValid = false
			}
		}
	}
	if f.OpFlags&FlagBrTable != 0 && f.lowerTwoTargetBrTables() {
		idomValid = false
		if f.mergeSinglePredBlocks() {
			idomValid = false
		}
	}
	allowCondStore := m == nil || len(m.Memories) == 0 || !m.Memories[0].Shared
	ifConverted := (!fastTier || len(f.RPO) <= 256) && f.ifConvertDiamonds(allowCondStore)
	if ifConverted {
		f.OpFlags |= FlagSelect
		idomValid = false
		dceDirty = true
	}
	if f.mergeSinglePredBlocks() {
		idomValid = false
		if (switched || (tgt.Arch == ArchAMD64 && ifConverted)) && f.OpFlags&FlagMem != 0 {
			f.forwardDominatedLoads()
			dceDirty = true
		}
	}
	if fastTier && ifConverted && !recheckFastTier() {
		fastTier = false
	}
	if !fastTier {
		if f.threadConstBranchEdges(true) {
			idomValid = false
			f.threadConstBranchEdges(true)
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
			f.mergeSinglePredBlocks()
			f.foldDominatedBranches()
			f.mergeSinglePredBlocks()
			f.foldUnrolledConstants()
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
		if f.OpFlags&FlagSelect != 0 && f.sinkBitmaskSelectChains() {
			idomValid = false
			dceDirty = true
		}
	}
	if err := verify("post-cfg"); err != nil {
		return false, err
	}

	memBelow4GiB := false
	if m != nil {
		if mt, ok := m.MemoryType(0); ok && cfg.GuardMode && mt.MaxByteLimitBelow4GiB() {
			memBelow4GiB = true
		}
	}

	if f.HasAnyLoop && fastTier {
		if f.OpFlags&FlagDivRem != 0 {
			f.lowerLoopConstDivRem()
			dceDirty = true
		}
		if dceDirty {
			f.runDCE()
			dceDirty = false
		}
		f.runLICM(cfg.GuardMode, memBelow4GiB, memMinBytes, cfg.CalleeClobbers, idomValid, cfg.V6ReadOnly, true)
		if cfg.V6GCMode {
			f.elimGCV6BoundsChecks()
			f.promoteLoopStructFields()
		}
		if f.dedupConstants() {
			f.runDCE()
		}
		f.scheduleTermCondEarly()
	} else if f.HasAnyLoop {
		if f.rotateTopTestedLoops(idomValid) {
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
		if f.OpFlags&FlagDivRem != 0 {
			f.lowerLoopConstDivRem()
			dceDirty = true
		}
		if f.OpFlags&FlagMem != 0 {
			f.foldKnownBoundOffsets()
			dceDirty = true
		}
		if dceDirty {
			f.runDCE()
			dceDirty = false
		}
		f.markConstRemat()
		promotedDiamond, _ := f.runLICM(cfg.GuardMode, memBelow4GiB, memMinBytes, cfg.CalleeClobbers, idomValid, cfg.V6ReadOnly, false)
		if promotedDiamond {
			if f.ifConvertDiamonds(allowCondStore) {
				f.OpFlags |= FlagSelect
				idomValid = false
				if f.mergeSinglePredBlocks() {
					idomValid = false
				}
			}
		}
		if promotedDiamond && f.foldUnrolledConstants() {
			f.ComputeRPO()
			f.rebuildPredsAndPrunePhis()
			f.mergeSinglePredBlocks()
			if f.threadConstBranchEdges(true) {
				f.mergeSinglePredBlocks()
			}
			f.runDCE()
			f.runLocalCSE()
		}
		if f.reassociateLoopAdds() {
			f.runDCE()
		}
		if cfg.V6GCMode {
			f.elimGCV6BoundsChecks()
			f.promoteLoopStructFields()
		}
		if cfg.GuardMode && f.OpFlags&FlagMem != 0 {
			f.foldSafeLoadOffsets()
			if f.OpFlags&FlagShift != 0 {
				f.foldSafeScaledLoads(memBelow4GiB)
			}
		}
		if tgt.Arch == ArchAMD64 && f.OpFlags&FlagMem != 0 && f.foldSafeAddOffsets(cfg.GuardMode, memBelow4GiB) {
			f.runDCE()
		}
		if f.OpFlags&FlagMem != 0 && f.OpFlags&FlagShift != 0 && f.OpFlags&FlagBitwise != 0 && f.combineAdjacentByteLoads() {
			f.runDCE()
		}
		f.sinkColdExitPureNodes()
		if err := verify("post-licm"); err != nil {
			return false, err
		}

		// Attach VecPlans once before unrolling so vectorizable loops are preserved
		// intact for NEON/AVX2/RVV lowering; invalidate if unrolling mutates loops.
		if f.VecLoopMatcher == nil {
			f.MatchVecPlans()
		}
		eagerHeavyOK := cfg.LazyCompile || cfg.SmallModule || nCode < 32 || len(f.RPO) <= 64
		unrolled := false
		if f.unrollCountedLoops() {
			unrolled = true
			f.ComputeRPO()
			f.foldUnrolledConstants()
			f.runLocalCSE()
			f.runDCE()
			if (eagerHeavyOK || tgt.Arch == ArchAMD64) && f.unrollCountedLoops() {
				f.ComputeRPO()
				f.foldUnrolledConstants()
				f.runLocalCSE()
				f.runDCE()
			}
		}
		if tgt.Arch == ArchARM64 && f.OpFlags&FlagBitwise != 0 {
			if f.unrollPredicatedBitScanLoops([]int{2, 4}) {
				unrolled = true
			}
		}
		if eagerHeavyOK || tgt.Arch == ArchAMD64 {
			if f.unrollSmallInnerLoops(4) {
				unrolled = true
				f.runDCE()
			}
		}
		if unrolled {
			f.InvalidateVecPlans()
		}
		postDirty := false
		if f.OpFlags&FlagMem != 0 {
			f.foldKnownBoundOffsets()
			postDirty = true
		}
		if tgt.Arch != ArchAMD64 {
			f.dupTinyLoopLatches()
		}
		if f.dedupConstants() {
			postDirty = true
		}
		if (eagerHeavyOK || tgt.Arch == ArchAMD64) && f.splitColdTrapOrBranches() {
			f.foldDominatedBranches()
			f.mergeSinglePredBlocks()
			postDirty = true
		}
		if f.runLocalCSE() {
			postDirty = true
		}
		if f.runDomGVN() {
			postDirty = true
			if f.OpFlags&FlagMem != 0 {
				f.forwardDominatedLoads()
			}
		}
		if cfg.GuardMode && (tgt.Caps.SupportsV128 || (tgt.Arch == ArchAMD64 && cfg.CalleeSavedFP == 0)) && f.OpFlags&FlagMem != 0 && f.runSLPVectorize() {
			postDirty = true
		}
		if postDirty {
			f.runDCE()
		}
		f.scheduleTermCondEarly()
		if f.HasAnyCall {
			f.splitCallFreeLoopExits()
			f.splitOuterLoopGaps()
		}
		if unrolled && f.VecLoopMatcher == nil {
			f.MatchVecPlans()
		}
	} else {
		if cfg.V6GCMode {
			f.runV6LoopFreeCSE()
		}
		if f.OpFlags&FlagMem != 0 {
			if tgt.Arch != ArchAMD64 {
				f.foldKnownBoundOffsets()
				f.promoteBlockHostBases(cfg.GuardMode)
			}
		}
		if f.dedupConstants() {
			f.runDCE()
		}
	}
	if f.OpFlags&FlagDivRem != 0 {
		f.markNonTrappingDivs()
	}

	// Unwrap negated/boolean-vs-zero branch conditions on 0/1 compare results.
	{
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
	if err := verify("pre-regalloc"); err != nil {
		return false, err
	}

	f.markConstRemat()
	f.markPreRegAllocFusions()
	raFast := fastTier && !(f.HasAnyLoop && nCode < 32 && len(f.RPO) <= 512 && len(f.Nodes) <= 6144)
	return raFast, nil
}

// ComputeLoopLiveMasks exports loop-live register mask computation for tests.
func (f *Func) ComputeLoopLiveMasks() { f.computeLoopLiveMasks() }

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
	return f.runLICM(guardMode, memBelow4GiB, memMinBytes, calleeClobbers, idomValid, v6ReadOnly, fastTier)
}

// RunRegAlloc exports register allocation for unit tests.
func (f *Func) RunRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP RegMask, calleeClobbers []CalleeClobber, calleeSavedABI bool, roModGlobals map[uint32]Reg, guardMode, fastTier bool) error {
	return f.runRegAlloc(calleeSavedGP, calleeSavedFP, excludeGP, calleeClobbers, calleeSavedABI, roModGlobals, guardMode, fastTier)
}
