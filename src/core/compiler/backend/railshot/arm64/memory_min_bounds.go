// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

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
