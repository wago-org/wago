// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "testing"

func TestComputeSCCWaves(t *testing.T) {
	// 0: leaf
	// 1 -> 0
	// 2 <-> 3 (SCC) -> 1
	// 4 -> 2, 0
	edges := [][]int{
		{},     // 0
		{0},    // 1
		{3, 1}, // 2
		{2},    // 3
		{2, 0}, // 4
	}
	waves, numWaves := ComputeSCCWaves(5, edges)
	if numWaves != 4 {
		t.Fatalf("numWaves = %d, want 4 (waves=%v)", numWaves, waves)
	}
	if waves[0] != 0 || waves[1] != 1 || waves[2] != 2 || waves[3] != 2 || waves[4] != 3 {
		t.Fatalf("unexpected SCC waves: %v", waves)
	}
}

func TestPlanLoopResidency3ClassAndUseGapLending(t *testing.T) {
	env := ARM64MachineEnv(true, false, false, 0)
	// Calling loop where X19..X20 are free callee-saved, X9 is free caller-saved,
	// and X21 is lent from an outer loop (unused in this child loop).
	in := LoopPlanInput{
		Env:              env,
		FreeGP:           (1 << 9) | (1 << 10) | (1 << 11) | (1 << 12) | (1 << 13) | (1 << 19) | (1 << 20),
		LendableGP:       1 << 21,
		SubtreeClobberGP: (1 << 9) | (1 << 10) | (1 << 11) | (1 << 12) | (1 << 13),
		HasCalls:         true,
		LoopWeight:       8,
		MinTransientGP:   4,
		Candidates: []LoopCandidate{
			{LocalID: 1, Width: 8, ReadsInLoop: 4, WritesInLoop: 1, CallsCrossing: 2},
			{LocalID: 2, Width: 8, ReadsInLoop: 3, WritesInLoop: 1, CallsCrossing: 2},
			{LocalID: 3, Width: 8, ReadsInLoop: 3, WritesInLoop: 1, CallsCrossing: 2},
			// Negative child delta should suppress unprofitable residency.
			{LocalID: 4, Width: 8, ReadsInLoop: 1, WritesInLoop: 0, CallsCrossing: 1, ChildDeltaScore: -100},
		},
	}
	assigned := PlanLoopResidency(in)
	if len(assigned) != 3 {
		t.Fatalf("expected 3 assigned candidates (local 4 rejected by negative child delta), got %d: %+v", len(assigned), assigned)
	}
	lentCount := 0
	for _, a := range assigned {
		if a.LocalID == 4 {
			t.Fatalf("local 4 with negative child delta must not be assigned")
		}
		if a.LentFromOuter {
			lentCount++
			if a.Reg != PhysReg(21) {
				t.Fatalf("lent assignment expected X21, got %d", a.Reg)
			}
		}
	}
	if lentCount != 1 {
		t.Fatalf("expected 1 use-gap lent register (X21), got %d", lentCount)
	}
}
