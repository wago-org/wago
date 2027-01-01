// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"sync"
	"sync/atomic"
)

// PassDisableMask selects Railshot T2/T3 optimization groups to suppress during
// automated compiler diagnosis/bisection. Zero in normal execution.
type PassDisableMask uint64

const (
	PassDisableForceFastTier PassDisableMask = 1 << iota
	PassDisablePeepholes
	PassDisableJumpThread
	PassDisableLoopT3
)

// DiagnosePassGroup pairs a human-readable optimization group name with its
// PassDisableMask bit for automatic pass bisection.
type DiagnosePassGroup struct {
	Name string
	Mask PassDisableMask
}

// DiagnosePassGroups lists the bisect-able optimization pass groups in order.
var DiagnosePassGroups = []DiagnosePassGroup{
	{Name: "T3 full optimization (force T2 fast tier)", Mask: PassDisableForceFastTier},
	{Name: "T3 loop optimization (LICM/unroll/VecPlan/SLP)", Mask: PassDisableLoopT3},
	{Name: "CFG jump-threading & if-conversion", Mask: PassDisableJumpThread},
	{Name: "Early algebraic peepholes", Mask: PassDisablePeepholes},
}

type tierOverrideState struct {
	forceAllT1 bool
	overrides  []Tier // indexed by local function index; len==0 means unused
}

var (
	diagnoseMu         sync.Mutex
	activeTierOverride atomic.Pointer[tierOverrideState]
	activePassDisable  atomic.Uint64
)

// WithDiagnoseOverrides runs fn with scoped per-function tier overrides and/or
// optimization pass disables, serialized via diagnoseMu so concurrent compiles
// cannot observe half-applied diagnostic settings. Normal compiles pay only a
// single relaxed atomic nil/zero check.
func WithDiagnoseOverrides(forceAllT1 bool, overrides []Tier, disableMask PassDisableMask, fn func()) {
	diagnoseMu.Lock()
	defer diagnoseMu.Unlock()
	var st *tierOverrideState
	if forceAllT1 || len(overrides) > 0 {
		cp := append([]Tier(nil), overrides...)
		st = &tierOverrideState{forceAllT1: forceAllT1, overrides: cp}
	}
	prevTier := activeTierOverride.Swap(st)
	prevMask := activePassDisable.Swap(uint64(disableMask))
	defer func() {
		activeTierOverride.Store(prevTier)
		activePassDisable.Store(prevMask)
	}()
	fn()
}

func currentPassDisableMask() PassDisableMask {
	return PassDisableMask(activePassDisable.Load())
}

func applyDiagnoseTierOverride(plan *ModuleTierPlan, infos []FuncRouteInfo) bool {
	st := activeTierOverride.Load()
	if st == nil {
		return false
	}
	plan.T1Funcs, plan.T2Funcs, plan.T3Funcs = 0, 0, 0
	plan.T1Bytes, plan.T2Bytes, plan.T3Bytes = 0, 0, 0
	for i := range infos {
		bl := int(infos[i].BodyLen)
		var t Tier
		if st.forceAllT1 || infos[i].has(RouteDisqualified) {
			t = TierT1
		} else if i < len(st.overrides) {
			t = st.overrides[i]
		} else {
			t = plan.Tiers[i]
		}
		plan.Tiers[i] = t
		switch t {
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
	return true
}
