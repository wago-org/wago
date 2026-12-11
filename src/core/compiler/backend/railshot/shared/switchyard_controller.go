// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// PrecisionLevel selects one of Switchyard's three compilation tiers.
type PrecisionLevel uint8

const (
	PrecisionL0AcyclicDirect  PrecisionLevel = iota // loop-free, single-walk Valent
	PrecisionL1LoopPlanned                          // loop-planned stream / outer shell
	PrecisionL2RegionalSSA                          // bounded RailIR SSA region
)

// WorkWeights are offline-calibrated cost weights for deterministic Stage-0
// Level-2 admission without observing wall-clock time during compilation.
type WorkWeights struct {
	ByteL0         uint64 // work units per bytecode byte in L0
	ByteL1         uint64 // work units per bytecode byte in L1
	NodeL2         uint64 // work units per estimated RailIR node in L2
	L2BudgetRatio  uint64 // numerator over 1000 (e.g. 250 = 25% of baseline work reserved for L2)
	FallbackMargin uint64 // numerator over 1000 reserved for L2->L1 fallback attempts
	MinSingleJob   uint64 // floor for per-function critical-path cap
}

// DefaultWorkWeights returns conservative offline-calibrated weights targeting
// <= 1.30x compile CPU and <= 1.30x multi-worker wall time.
func DefaultWorkWeights() WorkWeights {
	return WorkWeights{
		ByteL0:         1,
		ByteL1:         2,
		NodeL2:         6,
		L2BudgetRatio:  250, // 25% of base work -> <= 1.25x nominal CPU
		FallbackMargin: 150, // 15% safety margin for rare capacity fallbacks
		MinSingleJob:   2048,
	}
}

// RegionCandidate describes one candidate function or sliced loop-nest region
// evaluated in Stage 0 before parallel workers start.
type RegionCandidate struct {
	FuncIdx    uint32
	RegionIdx  uint16 // 0 = whole function; >0 = sliced loop-nest / br_table arm
	BodyBytes  uint32
	EstNodes   uint32
	LoopDepth  uint8
	HasLoop    bool
	EstBenefit uint64 // weighted hot-loop / spill-reduction benefit score
}

// RegionAssignment is the Stage-0 frozen decision for one RegionCandidate.
type RegionAssignment struct {
	FuncIdx     uint32
	RegionIdx   uint16
	Level       PrecisionLevel
	Tier        ArenaTier
	NeedsSlice  bool // true if whole function exceeded MaxSingleJobWork and must slice into loop nests
	EstWork     uint64
}

// PlanModuleAdmission computes the deterministic Stage-0 tier assignments for
// all candidate regions in a module. It depends strictly on module signatures,
// bytecode sizes, weights, and configured worker count (never on wall time or
// thread scheduling).
func PlanModuleAdmission(candidates []RegionCandidate, configuredWorkers int, w WorkWeights) []RegionAssignment {
	if len(candidates) == 0 {
		return nil
	}
	if configuredWorkers < 1 {
		configuredWorkers = 1
	}
	out := make([]RegionAssignment, len(candidates))
	var moduleBaseWork uint64
	for i, c := range candidates {
		bw := uint64(c.BodyBytes) * w.ByteL0
		if c.HasLoop {
			bw = uint64(c.BodyBytes) * w.ByteL1
			out[i] = RegionAssignment{FuncIdx: c.FuncIdx, RegionIdx: c.RegionIdx, Level: PrecisionL1LoopPlanned, EstWork: bw}
		} else {
			out[i] = RegionAssignment{FuncIdx: c.FuncIdx, RegionIdx: c.RegionIdx, Level: PrecisionL0AcyclicDirect, EstWork: bw}
		}
		moduleBaseWork += bw
	}

	// Effective L2 budget after reserving FallbackMargin.
	rawBudget := (moduleBaseWork * w.L2BudgetRatio) / 1000
	l2Budget := (rawBudget * (1000 - w.FallbackMargin)) / 1000

	// Per-function critical-path slicing cap: no single L2 job may exceed
	// max(MinSingleJob, ModuleBaseWork / (2 * ConfiguredWorkers)).
	maxSingleJob := moduleBaseWork / uint64(2*configuredWorkers)
	if maxSingleJob < w.MinSingleJob {
		maxSingleJob = w.MinSingleJob
	}

	// Collect eligible L2 candidates (loop-bearing or high-benefit regions).
	type scored struct {
		idx     int
		estWork uint64
		benefit uint64
		tier    ArenaTier
	}
	var eligible []scored
	for i, c := range candidates {
		if !c.HasLoop || c.EstBenefit == 0 || c.EstNodes == 0 {
			continue
		}
		estWork := uint64(c.EstNodes) * w.NodeL2
		if estWork > maxSingleJob && c.RegionIdx == 0 {
			// Oversized whole function: mark NeedsSlice so caller slices into
			// independent loop-nest / br_table-arm jobs across Level-1 seams.
			out[i].NeedsSlice = true
			continue
		}
		var tier ArenaTier
		switch {
		case int(c.EstNodes) <= MicroCapacitySpec().MaxNodes:
			tier = ArenaTierMicro
		case int(c.EstNodes) <= StandardCapacitySpec().MaxNodes:
			tier = ArenaTierStandard
		case int(c.EstNodes) <= LargeCapacitySpec().MaxNodes:
			tier = ArenaTierLarge
		default:
			out[i].NeedsSlice = true
			continue
		}
		eligible = append(eligible, scored{idx: i, estWork: estWork, benefit: c.EstBenefit, tier: tier})
	}

	// Sort deterministically by EstBenefit / EstWork descending (cross-multiplied
	// to avoid float rounding), tie-breaking by (FuncIdx, RegionIdx) ascending.
	for i := 1; i < len(eligible); i++ {
		cur := eligible[i]
		j := i - 1
		for j >= 0 {
			prev := eligible[j]
			lhs := cur.benefit * prev.estWork
			rhs := prev.benefit * cur.estWork
			better := lhs > rhs || (lhs == rhs && (candidates[cur.idx].FuncIdx < candidates[prev.idx].FuncIdx ||
				(candidates[cur.idx].FuncIdx == candidates[prev.idx].FuncIdx && candidates[cur.idx].RegionIdx < candidates[prev.idx].RegionIdx)))
			if !better {
				break
			}
			eligible[j+1] = prev
			j--
		}
		eligible[j+1] = cur
	}

	var usedBudget uint64
	for _, e := range eligible {
		if usedBudget+e.estWork > l2Budget {
			continue
		}
		usedBudget += e.estWork
		out[e.idx].Level = PrecisionL2RegionalSSA
		out[e.idx].Tier = e.tier
		out[e.idx].EstWork = e.estWork
	}
	return out
}
