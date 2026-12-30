// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestPlanModuleTiersWithPGO(t *testing.T) {
	// Construct a large module (> 512 KiB) where static heuristics would cap T3,
	// and verify PGO promotes profiled hot functions to T3 while keeping cold
	// (zero-weight) functions on T1.
	const n = 300
	infos := make([]FuncRouteInfo, n)
	for i := range infos {
		infos[i] = FuncRouteInfo{
			BodyLen: 2500,
			Flags:   RouteHasLoop | RouteHasLoopMem,
		}
	}
	infos[5].Flags |= RouteDisqualified

	weights := make([]uint64, n)
	weights[42] = 10000
	weights[17] = 5000
	weights[5] = 99999 // disqualified must stay T1 even with highest weight

	plan := PlanModuleTiersWithPGO(infos, false, nil, weights)
	if plan.Tiers[42] != TierT3 {
		t.Fatalf("expected hot func 42 on TierT3, got %v", plan.Tiers[42])
	}
	if plan.Tiers[17] != TierT3 {
		t.Fatalf("expected hot func 17 on TierT3, got %v", plan.Tiers[17])
	}
	if plan.Tiers[5] != TierT1 {
		t.Fatalf("expected disqualified func 5 on TierT1, got %v", plan.Tiers[5])
	}
	if plan.Tiers[0] != TierT1 || plan.Tiers[100] != TierT1 {
		t.Fatalf("expected cold funcs on TierT1, got f0=%v f100=%v", plan.Tiers[0], plan.Tiers[100])
	}
	if plan.T3Funcs != 2 || plan.T1Funcs != n-2 {
		t.Fatalf("unexpected tier counts: T1=%d T2=%d T3=%d", plan.T1Funcs, plan.T2Funcs, plan.T3Funcs)
	}
}

func TestPlanModuleTiersWithPGOEmptyFallsBackToStatic(t *testing.T) {
	infos := make([]FuncRouteInfo, 4)
	for i := range infos {
		infos[i] = FuncRouteInfo{BodyLen: 64, Flags: RouteHasLoop}
	}
	// All-zero weights must fall back to normal static small-module routing.
	plan := PlanModuleTiersWithPGO(infos, false, nil, make([]uint64, 4))
	if plan.T3Funcs != 4 {
		t.Fatalf("expected all 4 small-module funcs on TierT3, got T3=%d", plan.T3Funcs)
	}
}

func TestPlanModuleTiersWithPGOWarmTailGoesToT2(t *testing.T) {
	// In a large module (!smallModule), hot core gets T3; 1-shot loopless warm
	// tail gets fast T2; zero-weight cold functions stay on T1.
	const n = 300
	infos := make([]FuncRouteInfo, n)
	for i := range infos {
		infos[i] = FuncRouteInfo{BodyLen: 2500}
	}
	weights := make([]uint64, n)
	weights[0] = 10000 // hot core
	weights[1] = 1     // warm tail (0.01% of weight, 1-shot, no loop) -> T2
	plan := PlanModuleTiersWithPGO(infos, false, nil, weights)
	if plan.Tiers[0] != TierT3 {
		t.Fatalf("expected hot func 0 on TierT3, got %v", plan.Tiers[0])
	}
	if plan.Tiers[1] != TierT2 {
		t.Fatalf("expected warm 1-shot func 1 on TierT2, got %v", plan.Tiers[1])
	}
	if plan.Tiers[2] != TierT1 {
		t.Fatalf("expected cold func 2 on TierT1, got %v", plan.Tiers[2])
	}
}
