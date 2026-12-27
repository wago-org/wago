// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"fmt"
	"os"
)

// Tier selects which compilation tier compiles a local Wasm function.
type Tier uint8

const (
	TierT1 Tier = iota // Valent Blocks single-pass native backend
	TierT2             // Fast linear-time T2 SSA (skips heavy GVN/unroll/deep LICM)
	TierT3             // Full optimizing T3 SSA (full LICM, unroll, VecPlan, divrem, remat)
)

func (t Tier) String() string {
	switch t {
	case TierT1:
		return "T1"
	case TierT2:
		return "T2"
	case TierT3:
		return "T3"
	default:
		return "unknown"
	}
}

// FuncRouteInfo carries the already-scanned per-function hints consumed by
// PlanModuleTiers with zero extra bytecode passes.
type FuncRouteInfo struct {
	BodyLen          int
	NLocals          int
	ImmFreeOps       int
	CallSites        int
	HasLoop          bool
	HasLoopMem       bool
	HasCall          bool
	HasNonDirectCall bool
	CallsImport      bool
	CallsSelf        bool
	CalledInLoop     bool
	HasSIMD          bool
	HasFloat         bool
	HasControlFlow   bool
	HostAdapter      bool
	HotLeaf          bool
	Disqualified     bool
}

// ModuleTierPlan holds deterministic per-function tier assignments and exact
// function/byte split telemetry for a module.
type ModuleTierPlan struct {
	Tiers          []Tier
	SmallModule    bool
	TotalCodeBytes int
	T1Funcs        int
	T2Funcs        int
	T3Funcs        int
	T1Bytes        int
	T2Bytes        int
	T3Bytes        int
}

const (
	routerSmallModuleBytes = 512 << 10 // <= 512 KiB total Wasm body bytes -> generous T3 admission
	routerSmallModuleFuncs = 128       // <= 128 local functions -> generous T3 admission
	routerMaxT3BudgetBytes = 384 << 10 // cap full T3 SSA bytes on multi-MB AOT apps
	routerMaxT2BudgetBytes = 384 << 10 // cap fast T2 SSA bytes on multi-MB AOT apps
	routerMinLargeScore    = 22        // minimum inner-loop compute-density score for large modules
)

var logTierStats = os.Getenv("WAGO_TIER_STATS") == "1"

// PlanModuleTiers computes a deterministic O(N) T1/T2/T3 routing plan from
// per-function scan summaries.
//
// Small/medium modules (<= 512 KiB code or <= 128 functions) receive generous
// T3 admission so compute kernels, hot callers, and VM dispatch loops never
// suffer eager-vs-lazy steady-state regressions.
//
// Large multi-MB modules score candidate functions by inner-loop compute
// density (compactness, call sparsity, memory/FP/SIMD intensity) and allocate
// deterministic T3 and T2 byte budgets in O(N) via 64-bucket counting sort,
// routing cold dispatch/error/glue functions directly to T1 Valent Blocks.
func PlanModuleTiers(infos []FuncRouteInfo, forceAll bool) ModuleTierPlan {
	n := len(infos)
	plan := ModuleTierPlan{
		Tiers: make([]Tier, n),
	}
	if n == 0 {
		return plan
	}
	totalBytes := 0
	for i := range infos {
		totalBytes += infos[i].BodyLen
	}
	plan.TotalCodeBytes = totalBytes

	if forceAll {
		plan.SmallModule = true
		for i := range infos {
			if infos[i].Disqualified {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += infos[i].BodyLen
			} else {
				plan.Tiers[i] = TierT3
				plan.T3Funcs++
				plan.T3Bytes += infos[i].BodyLen
			}
		}
		if logTierStats {
			plan.logStats()
		}
		return plan
	}

	smallModule := totalBytes <= routerSmallModuleBytes || n <= routerSmallModuleFuncs
	plan.SmallModule = smallModule

	if smallModule {
		for i := range infos {
			in := &infos[i]
			if in.Disqualified {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += in.BodyLen
				continue
			}
			// Keep tiny pure leaf non-loop functions on T1 (hot tiny leaves are
			// still inlined directly into T3 loop callers by t2.Build).
			if !in.HasLoop && !in.HasCall && !in.HasNonDirectCall && in.BodyLen < 48 && in.NLocals <= 8 && !in.HotLeaf {
				plan.Tiers[i] = TierT1
				plan.T1Funcs++
				plan.T1Bytes += in.BodyLen
				continue
			}
			plan.Tiers[i] = TierT3
			plan.T3Funcs++
			plan.T3Bytes += in.BodyLen
		}
		if logTierStats {
			plan.logStats()
		}
		return plan
	}

	// Large multi-function module: score functions by inner-loop compute density
	// and assign T3 / T2 byte budgets in deterministic O(N) bucket order.
	t3Budget := totalBytes / 3
	if t3Budget > routerMaxT3BudgetBytes {
		t3Budget = routerMaxT3BudgetBytes
	}
	t2Budget := totalBytes / 5
	if t2Budget > routerMaxT2BudgetBytes {
		t2Budget = routerMaxT2BudgetBytes
	}

	var bucketCount [64]int
	scores := make([]int8, n)
	nCand := 0
	for i := range infos {
		sc := scoreLargeModuleFunc(&infos[i])
		scores[i] = sc
		if sc >= routerMinLargeScore {
			bucketCount[sc]++
			nCand++
		}
	}

	if nCand > 0 {
		var bucketOff [64]int
		off := 0
		for b := 63; b >= routerMinLargeScore; b-- {
			bucketOff[b] = off
			off += bucketCount[b]
		}
		order := make([]int, nCand)
		for i, sc := range scores {
			if sc >= routerMinLargeScore {
				order[bucketOff[sc]] = i
				bucketOff[sc]++
			}
		}

		t3Used := 0
		t2Used := 0
		for _, idx := range order {
			in := &infos[idx]
			bl := in.BodyLen
			sc := scores[idx]
			// Very large functions with calls belong at most in T2 Fast.
			t3Eligible := bl <= 16384 && sc >= 30 && (!in.HasCall || bl <= 8192 || in.CallSites*64 < bl)
			if t3Eligible && t3Used+bl <= t3Budget {
				plan.Tiers[idx] = TierT3
				t3Used += bl
			} else if t2Used+bl <= t2Budget && bl <= 16384 {
				plan.Tiers[idx] = TierT2
				t2Used += bl
			}
			// Else remains TierT1.
		}
	}

	for i := range infos {
		bl := infos[i].BodyLen
		switch plan.Tiers[i] {
		case TierT3:
			plan.T3Funcs++
			plan.T3Bytes += bl
		case TierT2:
			plan.T2Funcs++
			plan.T2Bytes += bl
		default:
			plan.T1Funcs++
			plan.T1Bytes += bl
		}
	}
	if logTierStats {
		plan.logStats()
	}
	return plan
}

func scoreLargeModuleFunc(in *FuncRouteInfo) int8 {
	if in.Disqualified || in.CallsImport || in.BodyLen > 32768 {
		return 0
	}
	if !in.HasLoop {
		// Acyclic helpers in large modules: only promote hot loop callees or
		// recursive kernels with enough body to benefit from SSA regalloc.
		if !(in.CalledInLoop || in.CallsSelf || (in.HostAdapter && in.BodyLen >= 512)) {
			return 0
		}
		if in.BodyLen < 64 || in.BodyLen > 4096 {
			return 0
		}
		sc := 20
		if in.CalledInLoop {
			sc += 10
		}
		if in.CallsSelf {
			sc += 8
		}
		if !in.HasCall && !in.HasNonDirectCall {
			sc += 8
		} else if in.CallSites*24 >= in.BodyLen {
			sc -= 14
		}
		if in.HasSIMD || in.HasFloat {
			sc += 6
		}
		if sc < 0 {
			return 0
		}
		if sc > 63 {
			return 63
		}
		return int8(sc)
	}

	// Loop-containing function: prioritize compact, compute-dense, call-sparse loops.
	sc := 22
	if !in.HasCall && !in.HasNonDirectCall {
		sc += 22
	} else if in.CallSites*64 < in.BodyLen {
		sc += 12
	} else if in.CallSites*20 >= in.BodyLen {
		// Call-heavy dispatcher / error-handling loop (e.g. Go/LLVM AST glue).
		sc -= 18
	}
	if in.HasLoopMem {
		sc += 6
	}
	if in.HasSIMD || in.HasFloat {
		sc += 6
	}
	if in.CalledInLoop || in.CallsSelf {
		sc += 6
	}
	if in.BodyLen >= 64 && in.BodyLen <= 2048 {
		sc += 6
	}
	if in.ImmFreeOps*4 >= in.BodyLen {
		sc += 4
	}
	if in.BodyLen > 4096 {
		sc -= 8
	}
	if in.BodyLen > 8192 {
		sc -= 10
	}
	if in.HasNonDirectCall && in.BodyLen > 2048 {
		sc -= 8
	}
	if sc < 0 {
		return 0
	}
	if sc > 63 {
		return 63
	}
	return int8(sc)
}

func (p *ModuleTierPlan) logStats() {
	tot := p.TotalCodeBytes
	if tot == 0 {
		tot = 1
	}
	fmt.Fprintf(os.Stderr,
		"TIER_SPLIT small=%v funcs=%d(T1=%d T2=%d T3=%d) bytes=%d(T1=%.1f%% T2=%.1f%% T3=%.1f%%)\n",
		p.SmallModule, len(p.Tiers), p.T1Funcs, p.T2Funcs, p.T3Funcs, p.TotalCodeBytes,
		100*float64(p.T1Bytes)/float64(tot),
		100*float64(p.T2Bytes)/float64(tot),
		100*float64(p.T3Bytes)/float64(tot),
	)
}
