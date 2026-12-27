// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"cmp"
	"fmt"
	"math/bits"
	"os"
	"slices"
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

// irAltHomeKind describes a register-resident spill home for a GP value that
// did not receive a dedicated 64-bit GP physical register.
type irAltHomeKind uint8

const (
	irAltNone     irAltHomeKind = iota // standard physReg or stack homeSlot
	irAltHi32                          // packed into bits 32..63 of GP reg (LSR/BFI)
	irAltFPScalar                      // stored in scalar FP reg D/S (FMOV)
	irAltFPLane32                      // stored in NEON V[reg].S[lane] (INS/UMOV)
	irAltFPLane64                      // stored in NEON V[reg].D[lane] (INS/UMOV)
)

type irAltHome struct {
	kind irAltHomeKind
	reg  Reg
	lane uint8
}

type irPosRange struct {
	start int32
	end   int32
}

// altHomeMode controls which spill-home tiers are active.
// Set WAGO_ARM64_ALT_HOME to one of:
//
//	"" (default: Tier A hi32 only), "all", "off", "tierA" / "hi32",
//	"tierB1" / "fp", "tierA+tierB1" / "hi32+fp", "tierA+tierB1+tierB2" / "no-tierC"
type altHomeConfig struct {
	enableTierA  bool // hi32 of read-only i32 GP host (zero host overhead)
	enableTierB1 bool // scalar FP reg (FMOV D/S)
	enableTierB2 bool // multi-lane NEON (INS/UMOV) overflow
	enableTierC  bool // lo32/hi32 symmetric halves (cost-guarded, recurrence-vetoed)
}

var altHomeCfg = parseAltHomeConfig(os.Getenv("WAGO_ARM64_ALT_HOME"))
var altHomeAuditEnabled = os.Getenv("WAGO_ARM64_ALT_HOME_AUDIT") == "1"

// SetAltHomeAuditEnabled toggles process-wide alt-home promotion counters (for tests/diagnostics).
func SetAltHomeAuditEnabled(on bool) (prev bool) {
	prev = altHomeAuditEnabled
	altHomeAuditEnabled = on
	return prev
}

func parseAltHomeConfig(v string) altHomeConfig {
	switch v {
	case "off", "0", "none":
		return altHomeConfig{}
	case "tierA", "hi32":
		return altHomeConfig{enableTierA: true}
	case "tierB1", "fp":
		return altHomeConfig{enableTierB1: true}
	case "tierB", "fp+neon":
		return altHomeConfig{enableTierB1: true, enableTierB2: true}
	case "tierA+tierB1", "hi32+fp":
		return altHomeConfig{enableTierA: true, enableTierB1: true}
	case "tierA+tierB1+tierB2", "no-tierC":
		return altHomeConfig{enableTierA: true, enableTierB1: true, enableTierB2: true}
	case "tierA+tierC", "hi32-all":
		return altHomeConfig{enableTierA: true, enableTierC: true}
	case "all":
		return altHomeConfig{
			enableTierA:  true,
			enableTierB1: true,
			enableTierB2: true,
			enableTierC:  true,
		}
	default: // "" -> off: hi32 BFI creates false 64-bit RAW dependencies on Apple Silicon (hurts spill-heavy loops by up to -20% and adds compile time)
		return altHomeConfig{}
	}
}

// AltHomeAuditStats tracks process-wide spill and alt-home promotion counts
// for corpus telemetry and benchmarking.
type AltHomeAuditStats struct {
	SpillingFuncs      atomic.Uint64
	TotalGPSpills      atomic.Uint64
	LoopGPSpills       atomic.Uint64
	I32Spills          atomic.Uint64
	I64Spills          atomic.Uint64
	GCRefSpills        atomic.Uint64
	CrossCallSpills    atomic.Uint64
	PromotedTierA      atomic.Uint64
	PromotedTierB1     atomic.Uint64
	PromotedTierB2     atomic.Uint64
	PromotedTierC      atomic.Uint64
	RemainingStackGP   atomic.Uint64
	SlotsBefore        atomic.Uint64
	SlotsAfter         atomic.Uint64
	BaselineFPSpills   atomic.Uint64
	BaselineStackSpill atomic.Uint64
}

var GlobalAltHomeAudit AltHomeAuditStats

func (s *AltHomeAuditStats) Reset() {
	s.SpillingFuncs.Store(0)
	s.TotalGPSpills.Store(0)
	s.LoopGPSpills.Store(0)
	s.I32Spills.Store(0)
	s.I64Spills.Store(0)
	s.GCRefSpills.Store(0)
	s.CrossCallSpills.Store(0)
	s.PromotedTierA.Store(0)
	s.PromotedTierB1.Store(0)
	s.PromotedTierB2.Store(0)
	s.PromotedTierC.Store(0)
	s.RemainingStackGP.Store(0)
	s.SlotsBefore.Store(0)
	s.SlotsAfter.Store(0)
	s.BaselineFPSpills.Store(0)
	s.BaselineStackSpill.Store(0)
}

func (s *AltHomeAuditStats) Summary() string {
	return fmt.Sprintf(
		"funcs=%d gpSpills=%d (loop=%d i32=%d i64=%d gcRef=%d xcall=%d) promoted=[A:%d B1:%d B2:%d C:%d] remStack=%d slots=%d->%d baseFP=%d baseStack=%d",
		s.SpillingFuncs.Load(),
		s.TotalGPSpills.Load(),
		s.LoopGPSpills.Load(),
		s.I32Spills.Load(),
		s.I64Spills.Load(),
		s.GCRefSpills.Load(),
		s.CrossCallSpills.Load(),
		s.PromotedTierA.Load(),
		s.PromotedTierB1.Load(),
		s.PromotedTierB2.Load(),
		s.PromotedTierC.Load(),
		s.RemainingStackGP.Load(),
		s.SlotsBefore.Load(),
		s.SlotsAfter.Load(),
		s.BaselineFPSpills.Load(),
		s.BaselineStackSpill.Load(),
	)
}

func (f *irFunc) altHomeOf(v uint16) irAltHome {
	if int(v) < len(f.altHomes) {
		return f.altHomes[v]
	}
	return irAltHome{}
}

func (f *irFunc) hasNodeHome(v uint16) bool {
	if int(v) >= len(f.nodes) {
		return false
	}
	if f.nodes[v].homeSlot >= 0 {
		return true
	}
	return int(v) < len(f.altHomes) && f.altHomes[v].kind != irAltNone
}

func (f *irFunc) isLo32Protected(r Reg, pos int32) bool {
	if !f.promotedLo32GP.has(r) || f.lo32Ranges == nil {
		return false
	}
	for _, rng := range f.lo32Ranges[r] {
		if pos >= rng.start && pos <= rng.end {
			return true
		}
	}
	return false
}

// isLo32ProtectedAtRange returns true if any hi32 guest on register r is live
// at program position pos.
func rangesOverlap(aStart, aEnd, bStart, bEnd int32) bool {
	return aStart <= bEnd && bStart <= aEnd
}

func listOverlaps(ranges []irPosRange, start, end int32) bool {
	for _, r := range ranges {
		if rangesOverlap(r.start, r.end, start, end) {
			return true
		}
	}
	return false
}

type altCand struct {
	v         uint16
	start     int32
	end       int32
	score     uint64
	inLoop    bool
	defInLoop bool // true if defined inside a loop (avoid GP->FP->GP hot round-trips)
	crossCall bool
	clobGP    regMask
	clobFP    regMask
	isI32     bool
	isPhi     bool
	defBlk    uint16
}

// assignAltSpillHomes runs after full GP regalloc and post-RA hole/loop passes
// to eliminate remaining GP stack spills via:
//
//	Tier A  : hi32 of a read-only i32 GP host (LSR/BFI, zero host overhead)
//	Tier B1 : unused scalar FP register (FMOV D/S, works for i32/i64/irHostBase)
//	Tier B2 : multi-lane NEON V-register overflow (INS/UMOV, 4x i32 or 2x i64)
//	Tier C  : cost-guarded lo32/hi32 symmetric halves (recurrence-vetoed)
//	Tier D  : re-compact remaining GP stack spill slots
type bypassCoalescePair struct {
	mPhi uint16
	hPhi uint16
}

func (f *irFunc) assignAltSpillHomes(
	rpoIdx []int,
	effDepth []uint8,
	gpCallerRegs, csGP, fpCallerRegs, csFP []Reg,
	calleeSavedGP, calleeSavedFP, excludeGP, rematBaseGP regMask,
	lentBlkGP []regMask,
	fpSpills []shared.HomeHull,
	fpSpillVals []uint16,
	bypassPairsGP []bypassCoalescePair,
	bypassPairsFP []bypassCoalescePair,
	packCoalesced func([]shared.HomeHull, []uint16, int) int,
) {
	if f.numSpillGP == 0 {
		return
	}
	cfg := altHomeCfg
	enabled := cfg.enableTierA || cfg.enableTierB1 || cfg.enableTierB2 || cfg.enableTierC
	if !enabled && !altHomeAuditEnabled {
		return
	}

	altMark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(altMark)
	nNodes := len(f.nodes)
	nStart := len(f.raStart)

	// 1. Identify nodes referenced by cold GC alloc stubs (must keep stack slots).
	var coldGCBlocked []bool
	if f.hasGCAlloc {
		coldGCBlocked = irArenaMake[bool](f.tmpArena, nNodes)
		for i := range f.nodes {
			nd := &f.nodes[i]
			if nd.dead {
				continue
			}
			switch nd.op {
			case irGCV6StructAlloc:
				coldGCBlocked[i] = true
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					coldGCBlocked[nd.arg0] = true
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
					coldGCBlocked[nd.arg1] = true
				}
			case irGCV6ArrayAlloc:
				coldGCBlocked[i] = true
				if nd.arg0 != railIRNoVal && int(nd.arg0) < nNodes {
					coldGCBlocked[nd.arg0] = true
				}
				if nd.arg1 != railIRNoVal && int(nd.arg1) < nNodes {
					coldGCBlocked[nd.arg1] = true
				}
			}
		}
	}

	// 2. Collect exact live intervals for all nodes and identify GP spill candidates.
	nodeStart := irArenaMake[int32](f.tmpArena, nNodes)
	nodeEnd := irArenaMake[int32](f.tmpArena, nNodes)
	for i := 0; i < nNodes; i++ {
		if i < nStart && f.raEnd[i] >= f.raStart[i] {
			nodeStart[i] = f.raStart[i]
			nodeEnd[i] = f.raEnd[i]
		} else {
			nd := &f.nodes[i]
			if int(nd.block) < len(f.blocks) {
				b := &f.blocks[nd.block]
				nodeStart[i] = b.startPos
				nodeEnd[i] = b.endPos
				if b.isLoopHdr && int(b.loopEndBlk) < len(f.blocks) {
					if le := f.blocks[b.loopEndBlk].endPos; le > nodeEnd[i] {
						nodeEnd[i] = le
					}
				}
			}
		}
	}

	// Collect GP spill candidates & compute loop-weighted access scores.
	cands := irArenaCap[altCand](f.tmpArena, 32)
	candIdx := irArenaMake[int32](f.tmpArena, nNodes)
	for i := range candIdx {
		candIdx[i] = -1
	}

	var bypassNoAlt, bypassMergedM []bool
	var bypassExtEnd []int32
	if len(bypassPairsGP) > 0 {
		bypassNoAlt = irArenaMake[bool](f.tmpArena, nNodes)
		bypassMergedM = irArenaMake[bool](f.tmpArena, nNodes)
		bypassExtEnd = irArenaMake[int32](f.tmpArena, nNodes)
		for _, bp := range bypassPairsGP {
			if int(bp.hPhi) < nNodes && int(bp.mPhi) < nNodes {
				hnd, mnd := &f.nodes[bp.hPhi], &f.nodes[bp.mPhi]
				// Only keep the pair coalesced if BOTH are still stack-spilled after
				// post-RA passes (lendLoopRegisters/fillBlockHoleRegisters/coalesceEdgePhiDefs
				// may have promoted hPhi or mPhi into a physical register!).
				if hnd.physReg == regNone && hnd.homeSlot != railIRNoSlot &&
					mnd.physReg == regNone && mnd.homeSlot != railIRNoSlot {
					bypassNoAlt[bp.hPhi] = true
					bypassNoAlt[bp.mPhi] = true
					bypassMergedM[bp.mPhi] = true
					if nodeEnd[bp.mPhi] > bypassExtEnd[bp.hPhi] {
						bypassExtEnd[bp.hPhi] = nodeEnd[bp.mPhi]
					}
				}
			}
		}
	}

	var spillFuncCounted bool
	for i := 0; i < nNodes; i++ {
		if bypassNoAlt != nil && bypassNoAlt[i] {
			continue
		}
		nd := &f.nodes[i]
		if nd.dead || nd.remat || nd.op.isConst() || irIsFPBank(nd.typ) {
			continue
		}
		if nd.physReg != regNone || nd.homeSlot == railIRNoSlot {
			continue
		}
		if int(i) < len(f.fused) && f.fused[i] {
			continue
		}
		if altHomeAuditEnabled {
			if !spillFuncCounted {
				GlobalAltHomeAudit.SpillingFuncs.Add(1)
				GlobalAltHomeAudit.SlotsBefore.Add(uint64(f.numSpillGP))
				spillFuncCounted = true
			}
			GlobalAltHomeAudit.TotalGPSpills.Add(1)
			if nd.isGCRef {
				GlobalAltHomeAudit.GCRefSpills.Add(1)
			} else if nd.typ == mtI32 {
				GlobalAltHomeAudit.I32Spills.Add(1)
			} else {
				GlobalAltHomeAudit.I64Spills.Add(1)
			}
		}
		// Never relocate traced GC refs or cold-GC-stub operands.
		if nd.isGCRef || (coldGCBlocked != nil && coldGCBlocked[i]) {
			continue
		}
		st, en := nodeStart[i], nodeEnd[i]
		if en < st {
			continue
		}
		// Compute cross-call and clobber masks from callSites inside (st, en).
		var crossCall bool
		var clobGP, clobFP regMask
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			if cs.pos > st && cs.pos < en {
				crossCall = true
				clobGP |= cs.clobGP
				clobFP |= cs.clobFP
			}
		}
		if altHomeAuditEnabled && crossCall {
			GlobalAltHomeAudit.CrossCallSpills.Add(1)
		}
		inLoop := int(nd.block) < len(effDepth) && effDepth[nd.block] > 0
		var defW uint64 = 1
		if int(nd.block) < len(effDepth) {
			defW = pow10Depth(effDepth[nd.block])
		}
		candIdx[i] = int32(len(cands))
		cands = append(cands, altCand{
			v:         uint16(i),
			start:     st,
			end:       en,
			score:     defW,
			inLoop:    inLoop,
			defInLoop: inLoop,
			crossCall: crossCall,
			clobGP:    clobGP,
			clobFP:    clobFP,
			isI32:     nd.typ == mtI32,
			isPhi:     nd.op == irPhi,
			defBlk:    nd.block,
		})
	}

	if len(cands) == 0 {
		if altHomeAuditEnabled && spillFuncCounted {
			GlobalAltHomeAudit.SlotsAfter.Add(uint64(f.numSpillGP))
		}
		return
	}

	// Accumulate use weights for candidates and track whether they are used in loops.
	addUse := func(u uint16, blk uint16) {
		if u == railIRNoVal || int(u) >= nNodes {
			return
		}
		ci := candIdx[u]
		if ci < 0 {
			return
		}
		d := uint8(0)
		if int(blk) < len(effDepth) {
			d = effDepth[blk]
		}
		if d > 0 {
			cands[ci].inLoop = true
		}
		cands[ci].score += pow10Depth(d)
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead {
				continue
			}
			f.forEachNodeArg(nd, func(u uint16) { addUse(u, bid) })
		}
		if b.termCond != railIRNoVal {
			addUse(b.termCond, bid)
		}
		for _, pid := range b.phis {
			pnd := &f.nodes[pid]
			if pnd.dead {
				continue
			}
			p := &f.phis[pnd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				inp := f.phiInputs[p.inStart+uint32(k)]
				addUse(inp.val, inp.pred)
			}
		}
	}

	if altHomeAuditEnabled {
		for i := range cands {
			if cands[i].inLoop {
				GlobalAltHomeAudit.LoopGPSpills.Add(1)
			}
		}
	}
	if !enabled {
		if altHomeAuditEnabled && spillFuncCounted {
			GlobalAltHomeAudit.RemainingStackGP.Add(uint64(len(cands)))
			GlobalAltHomeAudit.SlotsAfter.Add(uint64(f.numSpillGP))
		}
		return
	}

	// Fast path: skip acyclic functions under default loop-only Tier A policy.
	if !f.hasAnyLoop && !cfg.enableTierB1 && !cfg.enableTierB2 && !altHomeAuditEnabled {
		return
	}
	// Check which candidate classes exist so we skip unused occupancy maps!
	hasI32Cand := false
	hasColdFPCand := false
	for i := range cands {
		if cands[i].isI32 && cands[i].inLoop && (cfg.enableTierA || cfg.enableTierC) {
			hasI32Cand = true
		}
		if !cands[i].inLoop && (cfg.enableTierB1 || cfg.enableTierB2) {
			hasColdFPCand = true
		}
	}
	if !hasI32Cand && !hasColdFPCand {
		if altHomeAuditEnabled && spillFuncCounted {
			GlobalAltHomeAudit.RemainingStackGP.Add(uint64(len(cands)))
			GlobalAltHomeAudit.SlotsAfter.Add(uint64(f.numSpillGP))
		}
		return
	}

	// Sort candidates descending by loop-weighted score so hottest spills get best homes.
	slices.SortFunc(cands, func(a, b altCand) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.start, b.start)
	})

	// 3. Build occupancy tables for FP registers and GP registers (only what is needed).
	var fpBusy [32][]irPosRange      // real FP/SIMD values occupying V[r]
	var fpSpillBusy [32][]irPosRange // scalar FP spill occupants of V[r]
	var fpLaneBusy [32][4][]irPosRange
	var fpLane0Nodes [32][]uint16   // ValueIDs currently using irAltFPScalar on V[r]
	var fpLaneHasLoopWrite [32]bool // true if a lane in V[r] is written inside a loop
	var fpLaneMode [32]uint8        // 0=unused, 1=scalar32, 2=scalar64, 3=lane32, 4=lane64

	var gpNonI32Busy [32][]irPosRange // intervals where GP r holds mtI64/irHostBase/isGCRef or a zero-ext i32 used as 64-bit
	if hasI32Cand {
		// Detect any mtI32 node consumed directly as a 64-bit operand (e.g. after
		// elimRedundantZeroExt removes irI64ExtendI32U): its host register's upper
		// 32 bits must remain zero throughout its live range! Propagate through
		// spilled irPhis too since storeGPToMoveDst stores all 64 bits to the slot.
		needs64Seen := irArenaMake[bool](f.tmpArena, nNodes)
		var markNeeds64 func(u uint16)
		markNeeds64 = func(u uint16) {
			if u == railIRNoVal || int(u) >= nNodes || needs64Seen[u] {
				return
			}
			needs64Seen[u] = true
			un := &f.nodes[u]
			if un.dead || un.remat || irIsFPBank(un.typ) {
				return
			}
			if un.physReg != regNone && un.physReg < 32 {
				if un.typ == mtI32 {
					gpNonI32Busy[un.physReg] = append(gpNonI32Busy[un.physReg], irPosRange{nodeStart[u], nodeEnd[u]})
				}
				return
			}
			if un.op == irPhi {
				p := &f.phis[un.arg0]
				for k := uint16(0); k < p.inCount; k++ {
					markNeeds64(f.phiInputs[p.inStart+uint32(k)].val)
				}
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, pid := range b.phis {
				pnd := &f.nodes[pid]
				if pnd.dead || pnd.typ != mtI64 {
					continue
				}
				p := &f.phis[pnd.arg0]
				for k := uint16(0); k < p.inCount; k++ {
					markNeeds64(f.phiInputs[p.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irI64Add, irI64Sub, irI64Mul, irI64DivS, irI64DivU, irI64RemS, irI64RemU, irI64MulDivCheck,
					irI64And, irI64Or, irI64Xor, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
					irI64Clz, irI64Ctz, irI64Popcnt, irI64Eqz,
					irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU,
					irI64Extend8S, irI64Extend16S, irI64Extend32S,
					irF32ConvertI64S, irF32ConvertI64U, irF64ConvertI64S, irF64ConvertI64U, irF64ReinterpretI64,
					irCall, irCallIndirect, irV128Unary, irV128Binary, irV128Ternary, irGCV6ArrayAlloc:
					f.forEachNodeArg(nd, markNeeds64)
				case irCopy, irSelect, irGlobalSet:
					if nd.typ == mtI64 || nd.op == irGlobalSet {
						f.forEachNodeArg(nd, markNeeds64)
					}
				case irStore:
					if (nd.sub &^ irMemFlagMask) == irMemI64 {
						markNeeds64(nd.arg1)
					}
				}
			}
			if b.term == irTermReturn && b.termCond != railIRNoVal && f.resultType == mtI64 {
				markNeeds64(b.termCond)
			}
		}
	}
	type gpWriteSite struct {
		pos    int32
		weight uint64
		inLoop bool
		blk    uint16
	}
	var gpWrites [32][]gpWriteSite
	var hi32Busy [32][]irPosRange

	// Pre-count occupancy slices so all backing storage lives in f.tmpArena (0 Go heap allocs).
	var fpBusyCnt, gpNonI32Cnt, gpWriteCnt [32]int
	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if nd.dead || nd.remat || nd.physReg == regNone {
			continue
		}
		r := nd.physReg
		if r >= 32 {
			continue
		}
		if irIsFPBank(nd.typ) {
			if hasColdFPCand {
				fpBusyCnt[r]++
			}
			continue
		}
		if !hasI32Cand {
			continue
		}
		if nd.typ != mtI32 || nd.isGCRef || nd.op == irHostBase || nd.op == irHostConstBase {
			gpNonI32Cnt[r]++
		}
		if nd.op == irPhi {
			gpWriteCnt[r] += 1 + int(f.phis[nd.arg0].inCount)
		} else {
			gpWriteCnt[r]++
		}
	}
	if hasI32Cand {
		for ci := range f.callSites {
			for m := f.callSites[ci].clobGP; m != 0; m &= m - 1 {
				r := Reg(bits.TrailingZeros64(uint64(m)))
				if r < 32 {
					gpWriteCnt[r]++
				}
			}
		}
	}
	totFP, totNonI32, totGW := 0, 0, 0
	for r := 0; r < 32; r++ {
		totFP += fpBusyCnt[r]
		totNonI32 += gpNonI32Cnt[r] + len(gpNonI32Busy[r])
		totGW += gpWriteCnt[r]
	}
	if totFP > 0 {
		pool := irArenaMakeNoZero[irPosRange](f.tmpArena, totFP)
		off := 0
		for r := 0; r < 32; r++ {
			if c := fpBusyCnt[r]; c > 0 {
				fpBusy[r] = pool[off : off : off+c]
				off += c
			}
		}
	}
	if totNonI32 > 0 {
		pool := irArenaMakeNoZero[irPosRange](f.tmpArena, totNonI32)
		off := 0
		for r := 0; r < 32; r++ {
			old := gpNonI32Busy[r]
			c := gpNonI32Cnt[r] + len(old)
			if c > 0 {
				copy(pool[off:], old)
				gpNonI32Busy[r] = pool[off : off+len(old) : off+c]
				off += c
			}
		}
	}
	if totGW > 0 {
		pool := irArenaMakeNoZero[gpWriteSite](f.tmpArena, totGW)
		off := 0
		for r := 0; r < 32; r++ {
			if c := gpWriteCnt[r]; c > 0 {
				gpWrites[r] = pool[off : off : off+c]
				off += c
			}
		}
	}

	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if nd.dead || nd.remat || nd.physReg == regNone {
			continue
		}
		r := nd.physReg
		if r >= 32 {
			continue
		}
		st, en := nodeStart[i], nodeEnd[i]
		if irIsFPBank(nd.typ) {
			if hasColdFPCand {
				fpBusy[r] = append(fpBusy[r], irPosRange{st, en})
			}
			continue
		}
		if !hasI32Cand {
			continue
		}
		if nd.typ != mtI32 || nd.isGCRef || nd.op == irHostBase || nd.op == irHostConstBase {
			gpNonI32Busy[r] = append(gpNonI32Busy[r], irPosRange{st, en})
		}
		d := uint8(0)
		if int(nd.block) < len(effDepth) {
			d = effDepth[nd.block]
		}
		w := pow10Depth(d)
		if nd.op == irPhi {
			// A Phi in block B is written at every predecessor P.endPos (and at B.startPos).
			b := &f.blocks[nd.block]
			gpWrites[r] = append(gpWrites[r], gpWriteSite{pos: b.startPos, weight: w, inLoop: d > 0, blk: nd.block})
			p := &f.phis[nd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				pred := f.phiInputs[p.inStart+uint32(k)].pred
				if int(pred) < len(f.blocks) {
					pd := uint8(0)
					if int(pred) < len(effDepth) {
						pd = effDepth[pred]
					}
					gpWrites[r] = append(gpWrites[r], gpWriteSite{
						pos:    f.blocks[pred].endPos,
						weight: pow10Depth(pd),
						inLoop: pd > 0,
						blk:    pred,
					})
				}
			}
		} else {
			gpWrites[r] = append(gpWrites[r], gpWriteSite{pos: nd.pos, weight: w, inLoop: d > 0, blk: nd.block})
		}
	}
	// Mark all call-clobbered GP registers as written at call sites (including saved
	// caller-saved regs, because emitCallerRestore writes all 64 bits after commitGP).
	for ci := range f.callSites {
		cs := &f.callSites[ci]
		for m := cs.clobGP; m != 0; m &= m - 1 {
			r := Reg(bits.TrailingZeros64(uint64(m)))
			if r < 32 {
				gpWrites[r] = append(gpWrites[r], gpWriteSite{pos: cs.pos, weight: 1000, inLoop: true})
			}
		}
	}
	// Mark registers lent by promoteSpilledLoopValues/lendLoopRegisters as busy
	// across their lent blocks, and mark bulk-mem / memory.grow clobbers.
	if hasI32Cand && lentBlkGP != nil {
		for _, bid := range f.rpo {
			m := lentBlkGP[bid]
			if m == 0 {
				continue
			}
			b := &f.blocks[bid]
			for ; m != 0; m &= m - 1 {
				r := Reg(bits.TrailingZeros64(uint64(m)))
				if r < 32 {
					gpNonI32Busy[r] = append(gpNonI32Busy[r], irPosRange{b.startPos, b.endPos})
				}
			}
		}
	}
	if hasI32Cand {
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				switch nd.op {
				case irMemGrow:
					for _, r := range gpCallerRegs {
						if r < 32 {
							gpWrites[r] = append(gpWrites[r], gpWriteSite{pos: nd.pos, weight: 1000, inLoop: true})
						}
					}
				case irMemCopy, irMemFill, irMemScanI32:
					for _, r := range [...]Reg{X0, X1, X2, X3} {
						gpWrites[r] = append(gpWrites[r], gpWriteSite{pos: nd.pos, weight: 1000, inLoop: true})
					}
				}
			}
		}
	}

	// Build candidate host GP pool (caller-saved + callee-saved, excluding reserved/rematBase).
	var gpHostPool [32]Reg
	nGPHost := 0
	var gpHostSeen regMask
	addGPHost := func(r Reg) {
		if r >= 32 || gpHostSeen.has(r) || excludeGP.has(r) || rematBaseGP.has(r) {
			return
		}
		if r == X1 || r == X16 || r == X17 {
			return
		}
		gpHostSeen = gpHostSeen.add(r)
		gpHostPool[nGPHost] = r
		nGPHost++
	}
	for _, r := range gpCallerRegs {
		addGPHost(r)
	}
	for _, r := range csGP {
		addGPHost(r)
	}

	// Build FP spill pool (exclude V1, V15, V31 which are emitter scratches).
	var fpCallerPool, fpCSPool [32]Reg
	nFPCaller, nFPCS := 0, 0
	for _, vr := range fpCallerRegs {
		if vr < 32 && vr != 1 && vr != 15 && vr != 31 {
			fpCallerPool[nFPCaller] = vr
			nFPCaller++
		}
	}
	for _, vr := range csFP {
		if vr < 32 && vr != 1 && vr != 15 && vr != 31 {
			fpCSPool[nFPCS] = vr
			nFPCS++
		}
	}

	// Allocate altHomes side-table from f.arena on first promotion.
	ensureAltHomes := func() {
		if f.altHomes == nil {
			f.altHomes = irArenaMake[irAltHome](f.arena, nNodes)
		}
	}

	promotedAny := false
	const csFPSaveThreshold = 20 // only activate a fresh callee-saved GP/FP reg for genuinely hot loop spills

	for i := range cands {
		c := &cands[i]
		assigned := false
		// If c.v is the result of a call, emitCall/emitCallIndirect runs
		// emitCallerRestore(saveGP, saveFP) AFTER commitGP/commitFP. Never place
		// c.v into a register that emitCallerRestore will immediately overwrite.
		var defCallSaveGP, defCallSaveFP regMask
		if f.callSiteOf != nil {
			if ci, ok := f.callSiteOf[c.v]; ok {
				defCallSaveGP = f.callSites[ci].saveGP
				defCallSaveFP = f.callSites[ci].saveFP
			}
		}

		// --- Tier A: hi32 of a read-only i32 GP host (zero host overhead) ---
		if cfg.enableTierA && c.isI32 && c.inLoop {
			cNd := &f.nodes[c.v]
			var phiPredEnds []int32
			if cNd.op == irPhi && int(cNd.block) < len(f.blocks) {
				p := &f.phis[cNd.arg0]
				for k := uint16(0); k < p.inCount; k++ {
					pr := f.phiInputs[p.inStart+uint32(k)].pred
					if int(pr) < len(f.blocks) {
						phiPredEnds = append(phiPredEnds, f.blocks[pr].endPos)
					}
				}
			}
			bestHost := regNone
			for hi := 0; hi < nGPHost; hi++ {
				r := gpHostPool[hi]
				if defCallSaveGP.has(r) {
					continue
				}
				if c.crossCall && c.clobGP.has(r) {
					continue
				}
				if calleeSavedGP.has(r) && !f.usedCSGP.has(r) && c.score < csFPSaveThreshold {
					continue
				}
				if listOverlaps(hi32Busy[r], c.start, c.end) {
					continue
				}
				if listOverlaps(gpNonI32Busy[r], c.start, c.end) {
					continue
				}
				// Check zero writes to r inside [c.start, c.end] and at every Phi pred edge.
				hasWrite := false
				for _, ws := range gpWrites[r] {
					if ws.pos >= c.start && ws.pos <= c.end {
						hasWrite = true
						break
					}
					for _, pe := range phiPredEnds {
						if ws.pos == pe {
							hasWrite = true
							break
						}
					}
					if hasWrite {
						break
					}
				}
				if !hasWrite {
					for _, pe := range phiPredEnds {
						if listOverlaps(hi32Busy[r], pe, pe) || listOverlaps(gpNonI32Busy[r], pe, pe) {
							hasWrite = true
							break
						}
					}
				}
				if hasWrite {
					continue
				}
				// Prefer already-used callee-saved or caller-saved (avoid activating new CSGP if possible).
				if bestHost == regNone || (calleeSavedGP.has(bestHost) && !f.usedCSGP.has(bestHost) && (!calleeSavedGP.has(r) || f.usedCSGP.has(r))) {
					bestHost = r
					if !calleeSavedGP.has(r) || f.usedCSGP.has(r) {
						break
					}
				}
			}
			if bestHost != regNone {
				ensureAltHomes()
				f.altHomes[c.v] = irAltHome{kind: irAltHi32, reg: bestHost}
				f.nodes[c.v].homeSlot = railIRNoSlot
				hi32Busy[bestHost] = append(hi32Busy[bestHost], irPosRange{c.start, c.end})
				for _, pe := range phiPredEnds {
					hi32Busy[bestHost] = append(hi32Busy[bestHost], irPosRange{pe, pe})
				}
				if calleeSavedGP.has(bestHost) {
					f.usedCSGP = f.usedCSGP.add(bestHost)
				}
				promotedAny = true
				assigned = true
				if altHomeAuditEnabled {
					GlobalAltHomeAudit.PromotedTierA.Add(1)
				}
			}
		}

		// --- Tier B1: Unused scalar FP register (FMOV D/S) ---
		// Guard: never place loop-active GP values (inLoop) into FP registers!
		// Measured on Apple M4 Max: FP->GP FMOV throughput (1-2/cycle, ~7c latency)
		// loses to L1D LDR [SP] (3/cycle, ~3-4c) inside hot loops (+13% to +20% slower).
		// FP homes remain strictly profitable for non-loop spills (eliminating stack
		// frame slots/traffic outside loops with zero hot-loop cross-domain penalty).
		if !assigned && cfg.enableTierB1 && !c.inLoop {
			pickFP := regNone
			tryFPPool := func(pool []Reg, isCS bool) Reg {
				for _, vr := range pool {
					if defCallSaveFP.has(vr) {
						continue
					}
					if c.crossCall && c.clobFP.has(vr) {
						continue
					}
					if isCS && !f.usedCSFP.has(vr) && c.score < csFPSaveThreshold {
						continue
					}
					if fpLaneMode[vr] >= 3 {
						continue // already used in multi-lane mode
					}
					if listOverlaps(fpBusy[vr], c.start, c.end) {
						continue
					}
					if listOverlaps(fpSpillBusy[vr], c.start, c.end) {
						continue
					}
					return vr
				}
				return regNone
			}
			// Prefer caller-saved FP regs (not clobbered by callee if crossCall), then callee-saved.
			pickFP = tryFPPool(fpCallerPool[:nFPCaller], false)
			if pickFP == regNone {
				pickFP = tryFPPool(fpCSPool[:nFPCS], true)
			}
			if pickFP != regNone {
				ensureAltHomes()
				f.altHomes[c.v] = irAltHome{kind: irAltFPScalar, reg: pickFP}
				f.nodes[c.v].homeSlot = railIRNoSlot
				fpSpillBusy[pickFP] = append(fpSpillBusy[pickFP], irPosRange{c.start, c.end})
				fpLaneBusy[pickFP][0] = append(fpLaneBusy[pickFP][0], irPosRange{c.start, c.end})
				fpLane0Nodes[pickFP] = append(fpLane0Nodes[pickFP], c.v)
				if fpLaneMode[pickFP] == 0 {
					if c.isI32 {
						fpLaneMode[pickFP] = 1 // scalar32
					} else {
						fpLaneMode[pickFP] = 2 // scalar64
					}
				} else if (fpLaneMode[pickFP] == 1 && !c.isI32) || (fpLaneMode[pickFP] == 2 && c.isI32) {
					fpLaneMode[pickFP] = 2 // mixed -> treat as 64-bit
				}
				if c.inLoop {
					fpLaneHasLoopWrite[pickFP] = true
				}
				if calleeSavedFP.has(pickFP) {
					f.usedCSFP = f.usedCSFP.add(pickFP)
				}
				promotedAny = true
				assigned = true
				if altHomeAuditEnabled {
					GlobalAltHomeAudit.PromotedTierB1.Add(1)
				}
			}
		}

		// --- Tier B2: Multi-lane NEON (INS/UMOV) overflow ---
		// Only for call-free, non-loop intervals (AAPCS64 callee-saved V8..V15
		// only preserve low 64 bits, and INS/UMOV inside loops incurs cross-domain latency).
		if !assigned && cfg.enableTierB2 && !c.crossCall && !c.inLoop {
			maxLanes := 2
			wantScalarMode := uint8(2) // scalar64
			wantLaneMode := uint8(4)   // lane64
			kind := irAltFPLane64
			if c.isI32 {
				maxLanes = 4
				wantScalarMode = 1 // scalar32
				wantLaneMode = 3   // lane32
				kind = irAltFPLane32
			}
			pickVR := regNone
			pickLane := uint8(0)
			for _, vr := range fpCallerPool[:nFPCaller] {
				if defCallSaveFP.has(vr) {
					continue
				}
				if fpLaneMode[vr] != wantScalarMode && fpLaneMode[vr] != wantLaneMode {
					continue
				}
				if listOverlaps(fpBusy[vr], c.start, c.end) {
					continue
				}
				// Recurrence guard: don't serialize two loop-mutated values in one V reg.
				if c.inLoop && fpLaneHasLoopWrite[vr] {
					continue
				}
				for lane := 1; lane < maxLanes; lane++ {
					if !listOverlaps(fpLaneBusy[vr][lane], c.start, c.end) {
						pickVR = vr
						pickLane = uint8(lane)
						break
					}
				}
				if pickVR != regNone {
					break
				}
			}
			if pickVR != regNone {
				ensureAltHomes()
				// Upgrade any existing scalar FMOV occupants in lane 0 to INS/UMOV lane 0
				// so their writes never zero bits 64..127 (preserving lanes >= 1)!
				if fpLaneMode[pickVR] == wantScalarMode {
					for _, l0v := range fpLane0Nodes[pickVR] {
						f.altHomes[l0v] = irAltHome{kind: kind, reg: pickVR, lane: 0}
					}
					fpLaneMode[pickVR] = wantLaneMode
				}
				f.altHomes[c.v] = irAltHome{kind: kind, reg: pickVR, lane: pickLane}
				f.nodes[c.v].homeSlot = railIRNoSlot
				fpLaneBusy[pickVR][pickLane] = append(fpLaneBusy[pickVR][pickLane], irPosRange{c.start, c.end})
				if c.inLoop {
					fpLaneHasLoopWrite[pickVR] = true
				}
				promotedAny = true
				assigned = true
				if altHomeAuditEnabled {
					GlobalAltHomeAudit.PromotedTierB2.Add(1)
				}
			}
		}

		// --- Tier C: lo32/hi32 symmetric halves (cost-guarded, recurrence-vetoed) ---
		if !assigned && cfg.enableTierC && c.isI32 {
			bestHost := regNone
			var bestPenalty uint64 = ^uint64(0)
			for hi := 0; hi < nGPHost; hi++ {
				r := gpHostPool[hi]
				if defCallSaveGP.has(r) {
					continue
				}
				if c.crossCall && c.clobGP.has(r) {
					continue
				}
				if calleeSavedGP.has(r) && !f.usedCSGP.has(r) && c.score < csFPSaveThreshold {
					continue
				}
				if listOverlaps(hi32Busy[r], c.start, c.end) {
					continue
				}
				if listOverlaps(gpNonI32Busy[r], c.start, c.end) {
					continue
				}
				// Evaluate write penalty on host r inside [c.start, c.end].
				var hostWritePenalty uint64
				veto := false
				for _, ws := range gpWrites[r] {
					if ws.pos < c.start || ws.pos > c.end {
						continue
					}
					// Hard veto: don't serialize two loop-mutated values through the same GP reg!
					if c.inLoop && ws.inLoop {
						veto = true
						break
					}
					hostWritePenalty += ws.weight
				}
				if veto {
					continue
				}
				// Require strict net win: guest spill benefit (3*score) > host BFI penalty (4*hostWritePenalty).
				if c.score*3 <= hostWritePenalty*4 {
					continue
				}
				if hostWritePenalty < bestPenalty {
					bestPenalty = hostWritePenalty
					bestHost = r
				}
			}
			if bestHost != regNone {
				ensureAltHomes()
				f.altHomes[c.v] = irAltHome{kind: irAltHi32, reg: bestHost}
				f.nodes[c.v].homeSlot = railIRNoSlot
				hi32Busy[bestHost] = append(hi32Busy[bestHost], irPosRange{c.start, c.end})
				f.promotedLo32GP = f.promotedLo32GP.add(bestHost)
				if f.lo32Ranges == nil {
					f.lo32Ranges = new([32][]irPosRange)
				}
				f.lo32Ranges[bestHost] = append(f.lo32Ranges[bestHost], irPosRange{c.start, c.end})
				if calleeSavedGP.has(bestHost) {
					f.usedCSGP = f.usedCSGP.add(bestHost)
				}
				promotedAny = true
				assigned = true
				if altHomeAuditEnabled {
					GlobalAltHomeAudit.PromotedTierC.Add(1)
				}
			}
		}

		if !assigned && altHomeAuditEnabled {
			GlobalAltHomeAudit.RemainingStackGP.Add(1)
		}
	}

	// --- Tier D: Re-compact remaining GP stack spill slots ---
	if promotedAny {
		remGPSpills := irArenaCap[shared.HomeHull](f.tmpArena, len(cands))
		remGPValIDs := irArenaCap[uint16](f.tmpArena, len(cands))
		for i := 0; i < nNodes; i++ {
			if bypassMergedM != nil && bypassMergedM[i] {
				continue
			}
			nd := &f.nodes[i]
			if nd.dead || nd.remat || nd.op.isConst() || irIsFPBank(nd.typ) {
				continue
			}
			if nd.physReg != regNone || nd.homeSlot == railIRNoSlot {
				continue
			}
			st, en := nodeStart[i], nodeEnd[i]
			if bypassExtEnd != nil && bypassExtEnd[i] > en {
				en = bypassExtEnd[i]
			}
			if en < st {
				en = st
			}
			remGPSpills = append(remGPSpills, shared.HomeHull{
				HomeID:    uint16(len(remGPValIDs)),
				StartInst: uint32(st),
				EndInst:   uint32(en + 1),
				Width:     8,
			})
			remGPValIDs = append(remGPValIDs, uint16(i))
		}
		f.numSpillGP = packCoalesced(remGPSpills, remGPValIDs, 0)
		for _, bp := range bypassPairsGP {
			if bypassMergedM != nil && bypassMergedM[bp.mPhi] {
				f.nodes[bp.mPhi].homeSlot = f.nodes[bp.hPhi].homeSlot
			}
		}
		// Re-base still-spilled FP slots after the compacted GP spill slots.
		if len(fpSpillVals) > 0 {
			var fpBypassMerged []bool
			if len(bypassPairsFP) > 0 {
				fpBypassMerged = irArenaMake[bool](f.tmpArena, nNodes)
				for _, bp := range bypassPairsFP {
					if int(bp.hPhi) < nNodes && int(bp.mPhi) < nNodes {
						hnd, mnd := &f.nodes[bp.hPhi], &f.nodes[bp.mPhi]
						if hnd.physReg == regNone && hnd.homeSlot != railIRNoSlot &&
							mnd.physReg == regNone && mnd.homeSlot != railIRNoSlot {
							fpBypassMerged[bp.mPhi] = true
						}
					}
				}
			}
			var remFPSpills []shared.HomeHull
			var remFPValIDs []uint16
			for idx, fv := range fpSpillVals {
				if int(fv) < nNodes {
					fnd := &f.nodes[fv]
					if !fnd.dead && fnd.physReg == regNone && fnd.homeSlot != railIRNoSlot {
						h := fpSpills[idx]
						h.HomeID = uint16(len(remFPValIDs))
						remFPSpills = append(remFPSpills, h)
						remFPValIDs = append(remFPValIDs, fv)
					}
				}
			}
			// Any FP bypass mPhi whose hPhi was promoted to a reg by a post-RA pass
			// was dropped from fpSpillVals by runBypassCoalesce; re-include it if still spilled.
			for _, bp := range bypassPairsFP {
				if int(bp.mPhi) < nNodes && (fpBypassMerged == nil || !fpBypassMerged[bp.mPhi]) {
					mnd := &f.nodes[bp.mPhi]
					if !mnd.dead && mnd.physReg == regNone && mnd.homeSlot != railIRNoSlot {
						st, en := nodeStart[bp.mPhi], nodeEnd[bp.mPhi]
						if en < st {
							en = st
						}
						remFPSpills = append(remFPSpills, shared.HomeHull{
							HomeID:    uint16(len(remFPValIDs)),
							StartInst: uint32(st),
							EndInst:   uint32(en + 1),
							Width:     8,
						})
						remFPValIDs = append(remFPValIDs, bp.mPhi)
					}
				}
			}
			f.numSpillFP = packCoalesced(remFPSpills, remFPValIDs, f.numSpillGP)
			for _, bp := range bypassPairsFP {
				if fpBypassMerged != nil && fpBypassMerged[bp.mPhi] {
					f.nodes[bp.mPhi].homeSlot = f.nodes[bp.hPhi].homeSlot
				}
			}
		}
	}

	if altHomeAuditEnabled && spillFuncCounted {
		GlobalAltHomeAudit.SlotsAfter.Add(uint64(f.numSpillGP))
	}
}

func pow10Depth(d uint8) uint64 {
	switch d {
	case 0:
		return 1
	case 1:
		return 10
	case 2:
		return 100
	case 3:
		return 1000
	case 4:
		return 10000
	default:
		return 100000
	}
}
