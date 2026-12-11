// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "math/bits"

// RegClass classifies a candidate's preferred physical register class inside a loop.
type RegClass uint8

const (
	RegClassCalleeSaved     RegClass = iota // survives all internal calls
	RegClassCalleePreserved                 // preserved by all callees in loop subtree
	RegClassCallClobbered                   // caller-saved, clobbered by calls in loop
)

// LoopCandidate describes one local or SSA value competing for residency in a loop.
type LoopCandidate struct {
	LocalID            uint16
	IsFP               bool
	Width              uint8  // 4, 8, or 16
	ReadsInLoop        uint16 // weighted reads inside this loop
	WritesInLoop       uint16 // weighted writes inside this loop
	CallsCrossing      uint16 // weighted calls across which this candidate is live
	CallBeforeFirstUse bool   // true if a clobbering call precedes first use in loop
	IsGCRoot           bool
	ChildDeltaScore    int32 // actual (Reg_child - Mem_child) benefit from already-planned child loops
}

// LoopPlanInput captures the loop-level inputs for Switchyard's 3-class +
// bounded physical candidate residency planner.
type LoopPlanInput struct {
	Env                MachineEnv
	FreeGP             uint64 // currently free GP regs
	FreeFP             uint64 // currently free FP regs
	LendableGP         uint64 // outer pins unused in this loop (LiveIn(C) \ UsedIn(C))
	LendableFP         uint64 // outer FP pins unused in this loop
	FixedHazardGP      uint64 // regs clobbered by fixed-reg ops (e.g. x86 RAX:RDX, RCX)
	SubtreeClobberGP   uint64 // union of callee clobber masks in this loop
	SubtreeClobberFP   uint64
	HasCalls           bool
	LoopWeight         int32 // >= 1
	MinTransientGP     int   // transient floor to leave unallocated
	MinTransientFP     int
	FirstActivationPen int32 // prologue/epilogue cost for activating a new callee-saved reg
	Candidates         []LoopCandidate
}

// LoopAssignment is the chosen physical register for one admitted candidate.
type LoopAssignment struct {
	LocalID       uint16
	Reg           PhysReg
	IsFP          bool
	LentFromOuter bool // true if Reg was borrowed via Use-Gap Lending
	Score         int32
}

// ScoreLoopCandidate computes the net benefit of keeping c resident in a
// register of class cls, accounting for weighted read/write savings, call
// clobber penalties, call-phase header placement, fixed-register hazard
// displacement, actual child-loop transition delta, and first-activation cost.
func ScoreLoopCandidate(c LoopCandidate, cls RegClass, loopWeight int32, hazardPenalty int32, firstActPenalty int32) int32 {
	if loopWeight < 1 {
		loopWeight = 1
	}
	// Each read/write in a register saves ~1 [SP] load/store per iteration.
	benefit := int32(c.ReadsInLoop+c.WritesInLoop) * loopWeight * 2
	// Add actual child-loop transition outcome (may be negative if child spills!).
	benefit += c.ChildDeltaScore
	switch cls {
	case RegClassCalleeSaved:
		if c.IsGCRoot {
			// GC roots must still publish to frame homes at safepoints.
			benefit -= int32(c.CallsCrossing) * loopWeight * 2
		}
		benefit -= firstActPenalty
	case RegClassCalleePreserved:
		// Preserved by all callees in this subtree: zero call clobber penalty.
	case RegClassCallClobbered:
		// Clobbered by calls in the loop: charge spill+reload per crossing call.
		benefit -= int32(c.CallsCrossing) * loopWeight * 3
		if c.CallBeforeFirstUse {
			// Entering register-resident before an immediate clobbering call wastes
			// a header reload; discourage call-clobbered header residency.
			benefit -= loopWeight * 2
		}
	}
	benefit -= hazardPenalty
	return benefit
}

// PlanLoopResidency implements Switchyard's 3-Class Ranking + Bounded Physical
// Candidate Pricing + Nested Use-Gap Lending.
// It greedily assigns the highest net-scoring candidates to the best available
// physical register (preferring non-hazard, callee-saved/preserved registers
// for call-crossing candidates and free registers before lent outer registers).
func PlanLoopResidency(in LoopPlanInput) []LoopAssignment {
	if len(in.Candidates) == 0 {
		return nil
	}
	availGP := in.FreeGP & in.Env.Allocatable(false)
	availFP := in.FreeFP & in.Env.Allocatable(true)
	lendGP := in.LendableGP & in.Env.Allocatable(false) &^ availGP
	lendFP := in.LendableFP & in.Env.Allocatable(true) &^ availFP

	gpBudget := bits.OnesCount64(availGP) - in.MinTransientGP + bits.OnesCount64(lendGP)
	fpBudget := bits.OnesCount64(availFP) - in.MinTransientFP + bits.OnesCount64(lendFP)
	if gpBudget < 0 {
		gpBudget = 0
	}
	if fpBudget < 0 {
		fpBudget = 0
	}

	used := make([]bool, len(in.Candidates))
	var out []LoopAssignment

	pickReg := func(c LoopCandidate) (PhysReg, bool, int32) {
		var poolFree, poolLend, csMask, clobberMask, hazardMask uint64
		if c.IsFP {
			if fpBudget <= 0 {
				return PhysRegNone, false, -1
			}
			poolFree = availFP
			poolLend = lendFP
			csMask = in.Env.CalleeSavedForWidth(true, c.Width)
			clobberMask = in.SubtreeClobberFP
		} else {
			if gpBudget <= 0 {
				return PhysRegNone, false, -1
			}
			poolFree = availGP
			poolLend = lendGP
			csMask = in.Env.CalleeSavedForWidth(false, c.Width)
			clobberMask = in.SubtreeClobberGP
			hazardMask = in.FixedHazardGP
		}
		bestReg := PhysRegNone
		bestLent := false
		bestScore := int32(0) // strictly positive net benefit required

		evalMask := func(mask uint64, lent bool) {
			for m := mask; m != 0; m &= m - 1 {
				r := PhysReg(bits.TrailingZeros64(m))
				bit := r.Bit()
				cls := RegClassCallClobbered
				firstAct := int32(0)
				if !in.HasCalls || clobberMask&bit == 0 {
					cls = RegClassCalleePreserved
				} else if csMask&bit != 0 {
					cls = RegClassCalleeSaved
					firstAct = in.FirstActivationPen
				}
				hazPen := int32(0)
				if hazardMask&bit != 0 {
					hazPen = in.LoopWeight * 2
				}
				if lent {
					// Lending an outer pin costs at most 1 pre-loop publish (0 if clean).
					hazPen += 2
				}
				sc := ScoreLoopCandidate(c, cls, in.LoopWeight, hazPen, firstAct)
				if sc > bestScore {
					bestScore = sc
					bestReg = r
					bestLent = lent
				}
			}
		}
		evalMask(poolFree, false)
		evalMask(poolLend, true)
		return bestReg, bestLent, bestScore
	}

	// Bounded greedy assignment over candidates (deterministic tie-break by LocalID).
	for {
		bestIdx := -1
		bestReg := PhysRegNone
		bestLent := false
		bestScore := int32(0)
		for i, c := range in.Candidates {
			if used[i] {
				continue
			}
			r, lent, sc := pickReg(c)
			if r == PhysRegNone {
				continue
			}
			if bestIdx < 0 || sc > bestScore || (sc == bestScore && c.LocalID < in.Candidates[bestIdx].LocalID) {
				bestIdx = i
				bestReg = r
				bestLent = lent
				bestScore = sc
			}
		}
		if bestIdx < 0 {
			break
		}
		used[bestIdx] = true
		c := in.Candidates[bestIdx]
		bit := bestReg.Bit()
		if c.IsFP {
			availFP &^= bit
			lendFP &^= bit
			fpBudget--
		} else {
			availGP &^= bit
			lendGP &^= bit
			gpBudget--
		}
		out = append(out, LoopAssignment{
			LocalID:       c.LocalID,
			Reg:           bestReg,
			IsFP:          c.IsFP,
			LentFromOuter: bestLent,
			Score:         bestScore,
		})
	}
	return out
}
