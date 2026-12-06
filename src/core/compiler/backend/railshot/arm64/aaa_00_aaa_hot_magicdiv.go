// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// An unsigned quotient plus its remainder is n - q*(d-1). Reuse the
// quotient when both operands read the same local with the same nonzero
// constant divisor.
func (f *fn) tryUnsignedDivRemSum(node, left, right *elem, dest Reg) Reg {
	if !left.isDeferred() || !right.isDeferred() {
		return regNone
	}
	div, rem := left, right
	if div.deferredOp() == opRemU {
		div, rem = rem, div
	}
	if div.deferredOp() != opDivU || rem.deferredOp() != opRemU {
		return regNone
	}
	divisor, other := f.s.arg1(div), f.s.arg1(rem)
	if divisor.elemKind() != ekValue || other.elemKind() != ekValue ||
		divisor.st.kind != stConst || other.st.kind != stConst || divisor.st.cval != other.st.cval {
		return regNone
	}
	wide := node.st.typ.is64()
	d := uint64(divisor.st.cval)
	if !wide {
		d = uint64(uint32(d))
	}
	if d == 0 || d&(d-1) == 0 || !f.opt(optMagicDiv) {
		return regNone
	}
	a, b := f.s.arg0(div), f.s.arg0(rem)
	index, local := localAddressKey(a)
	otherIndex, sameLocal := localAddressKey(b)
	if !local || !sameLocal || index != otherIndex {
		return regNone
	}

	pins := f.pinned
	n, nOwned := f.materializeRead(b)
	f.pinned = f.pinned.add(n)
	q := f.condenseDivRem(div, regNone)
	f.pinned = f.pinned.add(q)
	factor := f.allocReg(maskOf(n, q, dest))
	if wide {
		f.a.MovImm64(factor, d-1)
	} else {
		f.a.MovImm32(factor, int32(d-1))
	}
	result := dest
	if result == regNone {
		result = q
	}
	f.msub(result, q, factor, n, wide)
	f.release(factor)
	f.pinned = pins
	if nOwned && n != result {
		f.release(n)
	}
	if q != result {
		f.release(q)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	f.stats.peep("unsigned-div-rem-sum")
	return result
}
