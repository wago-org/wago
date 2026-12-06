// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Select pure arguments for two self-tail arms, then make one transfer. Argument
// values are captured before any parameter assignment, preserving permutations.
func (f *fn) tryTailArgumentSelect(r *wasm.Reader) (bool, error) {
	if f.inlineTailLoopFrame == 0 || profileEnabled || f.interruptible || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 {
		return false, nil
	}
	target := f.inlineTargets.target(int(f.traceFuncIdx))
	if target == nil || !target.tailLoop() || target.paramCount() < 1 || target.paramCount() > 4 {
		return false, nil
	}
	condition := f.s.back()
	if condition == nil || condition.elemKind() == ekValue && condition.st.kind == stConst {
		return false, nil
	}
	free := 0
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	for _, reg := range gpAlloc {
		if f.regUser[reg] == nilNodeID && !blocked.has(reg) {
			free++
		}
	}
	if free < target.paramCount()+5 {
		return false, nil
	}
	scan := *r
	left, ok := f.scanTailSelectArm(&scan, target, 0x05)
	if !ok {
		return false, nil
	}
	right, ok := f.scanTailSelectArm(&scan, target, 0x0b)
	if !ok {
		return false, nil
	}
	f.materializePendingTraps()
	condition = f.s.back()
	if free >= 2*target.paramCount()+3 && f.tailSelectFlagsCondition(condition) {
		return f.emitTailSelectOnFlags(r, scan.Offset(), left, right, target, condition)
	}
	return f.emitTailSelectOnValue(r, scan.Offset(), left, right, target)
}
