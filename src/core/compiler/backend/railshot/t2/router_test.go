// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestPlanModuleTiersSmallModuleGenerousAdmission(t *testing.T) {
	infos := []FuncRouteInfo{
		{BodyLen: 24, NLocals: 2},                                            // tiny leaf -> T3 (keeps T1 __TEXT cold and enables diamond CSEL)
		{BodyLen: 64, NLocals: 4},                                            // medium acyclic -> T3
		{BodyLen: 300, NLocals: 8, Flags: RouteHasLoop | RouteHasCall},       // loop w/ call -> T3
		{BodyLen: 500, NLocals: 10, Flags: RouteHasLoop | RouteDisqualified}, // EH/disqualified -> T1
		{BodyLen: 120, NLocals: 6, Flags: RouteHasCall | RouteCallsImport},   // small mod import caller -> T3
	}
	plan := PlanModuleTiers(infos, false)
	if !plan.SmallModule {
		t.Fatal("expected SmallModule=true")
	}
	want := []Tier{TierT3, TierT3, TierT3, TierT1, TierT3}
	for i, w := range want {
		if plan.Tiers[i] != w {
			t.Fatalf("func[%d]: got %s, want %s", i, plan.Tiers[i], w)
		}
	}
	if plan.T1Bytes+plan.T2Bytes+plan.T3Bytes != plan.TotalCodeBytes {
		t.Fatalf("byte telemetry mismatch: %d+%d+%d != %d", plan.T1Bytes, plan.T2Bytes, plan.T3Bytes, plan.TotalCodeBytes)
	}
}

func TestPlanModuleTiersLargeModuleByteBudgetAndDensity(t *testing.T) {
	// Synthesize a 4 MiB AOT module with 500 functions:
	// - 10 pure compact inner compute loops (1 KiB each) -> must all get T3
	// - 200 call-heavy cold dispatch loops (10 KiB each, 600 calls) -> must get T1
	// - 290 acyclic setup/glue functions (7 KiB each) -> must get T1
	infos := make([]FuncRouteInfo, 0, 500)
	for i := 0; i < 10; i++ {
		infos = append(infos, FuncRouteInfo{
			BodyLen:    1024,
			NLocals:    12,
			ImmFreeOps: 400,
			Flags:      RouteHasLoop | RouteHasLoopMem,
		})
	}
	for i := 0; i < 200; i++ {
		infos = append(infos, FuncRouteInfo{
			BodyLen:   10240,
			NLocals:   20,
			Flags:     RouteHasLoop | RouteHasCall,
			CallSites: 600,
		})
	}
	for i := 0; i < 290; i++ {
		infos = append(infos, FuncRouteInfo{
			BodyLen: 7168,
			NLocals: 16,
		})
	}

	plan := PlanModuleTiers(infos, false)
	if plan.SmallModule {
		t.Fatal("expected SmallModule=false for 4 MiB module")
	}
	for i := 0; i < 10; i++ {
		if plan.Tiers[i] != TierT3 {
			t.Fatalf("hot compute loop %d got %s, want T3", i, plan.Tiers[i])
		}
	}
	for i := 10; i < len(infos); i++ {
		if plan.Tiers[i] != TierT1 {
			t.Fatalf("cold func %d got %s, want T1", i, plan.Tiers[i])
		}
	}
	if plan.T3Bytes > routerMaxT3BudgetBytes {
		t.Fatalf("T3 bytes %d exceeded cap %d", plan.T3Bytes, routerMaxT3BudgetBytes)
	}
	if plan.T2Bytes > routerMaxT2BudgetBytes {
		t.Fatalf("T2 bytes %d exceeded cap %d", plan.T2Bytes, routerMaxT2BudgetBytes)
	}
}
