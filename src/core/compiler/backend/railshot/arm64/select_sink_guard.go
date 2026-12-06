// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var selectSinkPureGuardEnabled = os.Getenv("WAGO_ARM64_NO_SELECT_SINK_PURE_GUARD") != "1"

// Pure integer work can be skipped when a select keeps its destination local.
// Trapping loads/divides and unsupported nodes decline. The bounded weighted
// cost avoids branching around a single cheap operation.
func pureSelectSinkCost(s *stack, e *elem, budget int) (int, bool) {
	if e == nil || budget <= 0 || (e.st.typ != mtI32 && e.st.typ != mtI64) {
		return 0, false
	}
	if e.elemKind() == ekValue {
		switch e.st.kind {
		case stConst, stReg, stSlot, stLocalRef, stLocalReg, stGlobReg:
			return 0, true
		}
		return 0, false
	}
	if !e.isDeferred() {
		return 0, false
	}
	cost := 1
	switch e.deferredOp() {
	case opMul:
		cost = 4
	case opAdd, opSub, opAnd, opOr, opXor, opShl, opShrS, opShrU, opRotl, opRotr:
	default:
		return 0, false
	}
	a, ok := pureSelectSinkCost(s, s.arg0(e), budget-1)
	if !ok {
		return 0, false
	}
	b, ok := pureSelectSinkCost(s, s.arg1(e), budget-1)
	return a + b + cost, ok
}
