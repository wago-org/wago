// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"fmt"
	"strings"
)

// OptimizationLevel selects the compiler optimization tier and compile-time vs
// execution-speed trade-off.
type OptimizationLevel uint8

const (
	// OptAuto (default) uses Wago's automatic tier router (T1/T2/T3) to balance
	// compile latency, steady-state execution speed, and peak RSS.
	OptAuto OptimizationLevel = iota
	// OptNone locks compilation to the ultra-fast baseline tier (T0 on supported
	// targets, else T1) with no promotion: fastest compile time and lowest RSS.
	OptNone
	// OptFastCompile locks compilation to T1 (single-pass native compiler):
	// fast compile time, fastest cold end-to-end, low RSS.
	OptFastCompile
	// OptBalanced locks compilation to T2 (lightweight SSA): fast compile with
	// strong steady-state execution speed.
	OptBalanced
	// OptMaxSpeed locks compilation to T3 (full optimizing SSA): maximum
	// steady-state execution speed.
	OptMaxSpeed
)

// String returns a human-readable name for the optimization level.
func (l OptimizationLevel) String() string {
	switch l {
	case OptAuto:
		return "auto"
	case OptNone:
		return "none"
	case OptFastCompile:
		return "fast-compile"
	case OptBalanced:
		return "balanced"
	case OptMaxSpeed:
		return "max-speed"
	default:
		return fmt.Sprintf("OptimizationLevel(%d)", l)
	}
}

// Valid reports whether l is a known optimization level.
func (l OptimizationLevel) Valid() bool {
	return l <= OptMaxSpeed
}

// ParseOptimizationLevel parses an environment/CLI optimization level name.
func ParseOptimizationLevel(s string) (OptimizationLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto", "default":
		return OptAuto, true
	case "none", "o0", "0", "t0", "baseline":
		return OptNone, true
	case "fast", "fast-compile", "compile", "o1", "1", "t1":
		return OptFastCompile, true
	case "balanced", "o2", "2", "t2":
		return OptBalanced, true
	case "speed", "max", "max-speed", "o3", "3", "t3":
		return OptMaxSpeed, true
	default:
		return OptAuto, false
	}
}
