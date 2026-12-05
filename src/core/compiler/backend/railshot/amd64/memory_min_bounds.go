// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

var memoryMinimumBoundsEnabled = true
var teeMinimumRangeEnabled = os.Getenv("WAGO_AMD64_NO_TEE_MIN_RANGE") != "1"

func (f *fn) minimumMemoryAccess(memoryIndex uint32, offset uint64, size int) bool {
	if !f.opt(optMemoryMinimumBounds) {
		return false
	}
	mt, ok := f.memoryType(memoryIndex)
	if !ok || !shared.ProvenMinimumAccess(mt, 0, offset, size) {
		return false
	}
	e := f.s.back()
	maximum, _ := f.s.unsignedAddressMaximum(e, mt.Limits.Addr64, 32)
	if !mt.Limits.Addr64 && f.minBoundLocal != 0 && e != nil {
		if e.isValue() && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux+1 == f.minBoundLocal {
			maximum = uint64(f.minBoundMaximum)
		}
	}
	return shared.ProvenMinimumAccess(mt, maximum, offset, size)
}

// The transient expression tree needs no new facts or per-local storage. A
// fixed node budget bounds recursive work; unknown expressions use the full
// unsigned domain. Address lowering still evaluates every source operation.
func (s *stack) unsignedAddressMaximum(e *elem, wide bool, budget int) (uint64, int) {
	limit := uint64(^uint32(0))
	typ := mtI32
	if wide {
		limit = ^uint64(0)
		typ = mtI64
	}
	if e == nil || budget <= 0 || e.st.typ != typ {
		return limit, budget
	}
	budget--
	if e.elemKind() == ekValue {
		if e.st.kind == stConst {
			value := uint64(e.st.cval)
			if !wide {
				value = uint64(uint32(value))
			}
			return value, budget
		}
		return limit, budget
	}
	if e.elemKind() != ekDeferred {
		return limit, budget
	}
	op := e.deferredOp()
	switch op {
	case opAdd, opAnd, opOr, opXor, opMul, opShl, opShrU:
	default:
		return limit, budget
	}
	left, right := s.child0(e), s.child1(e)
	a, budget := s.unsignedAddressMaximum(left, wide, budget)
	b, budget := s.unsignedAddressMaximum(right, wide, budget)
	constant := uint64(0)
	known := right != nil && right.elemKind() == ekValue && right.st.kind == stConst && right.st.typ == typ
	if known {
		constant = uint64(right.st.cval)
	}
	return shared.UnsignedOperationMaximum(shared.IntOp(op), a, b, constant, known, wide), budget
}
