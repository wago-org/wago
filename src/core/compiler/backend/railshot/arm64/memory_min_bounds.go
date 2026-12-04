// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

var memoryMinimumBoundsEnabled = true

// A narrow store followed by a load with the same width preserves the
// original i32 if its full interval fits the load's representation.
func (f *fn) narrowStoredValueFits(value *elem, size int, signed bool) bool {
	limit := int64(1) << (size * 8)
	if !signed {
		maximum, _ := f.unsignedAddressMaximum(value, false, 32)
		return maximum < uint64(limit)
	}
	limit /= 2
	base, _, bias := f.splitConstantBias(value)
	if bias < -limit || bias >= limit {
		return false
	}
	maximum, _ := f.unsignedAddressMaximum(base, false, 32)
	return int64(maximum)+bias < limit
}

func (f *fn) splitConstantBias(value *elem) (base, constant *elem, bias int64) {
	if value.elemKind() == ekDeferred && (value.deferredOp() == opAdd || value.deferredOp() == opSub) {
		left, right := f.s.arg0(value), f.s.arg1(value)
		if value.deferredOp() == opAdd && left != nil && left.elemKind() == ekValue && left.st.kind == stConst {
			left, right = right, left
		}
		if right != nil && right.elemKind() == ekValue && right.st.kind == stConst {
			bias = int64(int32(right.st.cval))
			if value.deferredOp() == opSub {
				bias = -bias
			}
			return left, right, bias
		}
	}
	return value, nil, 0
}

func (f *fn) minimumMemoryAccess(memoryIndex uint32, offset uint64, size int) bool {
	if !f.opt(optMemoryMinimumBounds) {
		return false
	}
	mt, ok := f.memoryType(memoryIndex)
	if !ok || !shared.ProvenMinimumAccess(mt, 0, offset, size) {
		return false
	}
	maximum, _ := f.unsignedAddressMaximum(f.s.back(), mt.Limits.Addr64, 32)
	return shared.ProvenMinimumAccess(mt, maximum, offset, size)
}

// The transient expression tree needs no new facts or per-local storage. A
// fixed node budget bounds recursive work; unknown expressions use the full
// unsigned domain. Address lowering still evaluates every source operation.
func (f *fn) unsignedAddressMaximum(e *elem, wide bool, budget int) (uint64, int) {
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
		if !wide {
			if maximum, ok := f.localAddressMaximum(e); ok {
				return maximum, budget
			}
		}
		return limit, budget
	}
	if e.elemKind() != ekDeferred {
		return limit, budget
	}
	op := e.deferredOp()
	if wide && op == opZExt32 {
		return f.unsignedAddressMaximum(f.s.arg0(e), false, budget)
	}
	switch op {
	case opAdd, opAnd, opOr, opXor, opMul, opShl, opShrU:
	default:
		return limit, budget
	}
	left, right := f.s.arg0(e), f.s.arg1(e)
	// A constant-entry root loop may deliberately use a high unsigned counter
	// which wraps only in the address expression (for example, a negative
	// displacement counter walking a known positive memory span). Preserve its
	// proved interval through a constant add when both endpoints wrap equally.
	// This is narrower than generic modular range analysis and adds no retained
	// expression facts.
	if !wide && op == opAdd {
		base, constant := left, right
		if base != nil && base.elemKind() == ekValue && base.st.kind == stConst {
			base, constant = right, left
		}
		if constant != nil && constant.elemKind() == ekValue && constant.st.kind == stConst {
			if minimum, maximum, ok := f.rootLoopAddressRange(base); ok {
				bias := uint64(uint32(constant.st.cval))
				low, high := minimum+bias, maximum+bias
				if low>>32 == high>>32 {
					return uint64(uint32(high)), budget
				}
			}
		}
	}
	a, budget := f.unsignedAddressMaximum(left, wide, budget)
	b, budget := f.unsignedAddressMaximum(right, wide, budget)
	constant := uint64(0)
	known := right != nil && right.elemKind() == ekValue && right.st.kind == stConst && right.st.typ == typ
	if known {
		constant = uint64(right.st.cval)
	}
	return shared.UnsignedOperationMaximum(shared.IntOp(op), a, b, constant, known, wide), budget
}
