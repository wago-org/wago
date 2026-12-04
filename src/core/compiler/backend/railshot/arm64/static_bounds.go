// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// unsignedAddressBound inspects at most sixteen deferred nodes. It does not
// materialize operands or discard their effects; unknown producers fail closed.
func (f *fn) unsignedAddressBound(e *elem, remaining int) (uint64, int, bool) {
	if e == nil || e.st.typ != mtI32 || remaining <= 0 {
		return 0, remaining, false
	}
	remaining--
	if e.elemKind() != ekValue && e.elemKind() != ekDeferred {
		return 0, remaining, false
	}
	if e.st.valueFacts().has(factBoolean) {
		return 1, remaining, true
	}
	if e.elemKind() == ekValue {
		if e.st.kind == stConst {
			return uint64(uint32(e.st.cval)), remaining, true
		}
		if e.st.kind == stMemRef && !e.st.memSigned() && e.st.memSize() > 0 && e.st.memSize() < 4 {
			return (uint64(1) << uint(8*e.st.memSize())) - 1, remaining, true
		}
		return 0, remaining, false
	}
	if e.elemKind() != ekDeferred {
		return 0, remaining, false
	}
	a, b := f.s.arg0(e), f.s.arg1(e)
	constant := func(x *elem) (uint32, bool) {
		if x != nil && x.elemKind() == ekValue && x.st.kind == stConst && x.st.typ == mtI32 {
			return uint32(x.st.cval), true
		}
		return 0, false
	}
	switch e.deferredOp() {
	case opAnd:
		if mask, ok := constant(b); ok {
			return uint64(mask), remaining, true
		}
		if mask, ok := constant(a); ok {
			return uint64(mask), remaining, true
		}
		bound, remaining, ok := f.unsignedAddressBound(a, remaining)
		if ok {
			return bound, remaining, true
		}
		return f.unsignedAddressBound(b, remaining)
	case opRemU:
		if divisor, ok := constant(b); ok && divisor != 0 {
			return uint64(divisor - 1), remaining, true
		}
	case opShrU:
		shift, ok := constant(b)
		if !ok {
			return 0, remaining, false
		}
		bound := uint64(^uint32(0))
		known, remaining, ok := f.unsignedAddressBound(a, remaining)
		if ok {
			bound = known
		}
		return bound >> (shift & 31), remaining, true
	case opShl:
		shift, ok := constant(b)
		if !ok {
			return 0, remaining, false
		}
		bound, remaining, ok := f.unsignedAddressBound(a, remaining)
		if !ok {
			return 0, remaining, false
		}
		bound <<= shift & 31
		if bound > 0xffffffff {
			return 0, remaining, false
		}
		return bound, remaining, true
	case opAdd, opMul:
		x, remaining, ok := f.unsignedAddressBound(a, remaining)
		if !ok {
			return 0, remaining, false
		}
		y, remaining, ok := f.unsignedAddressBound(b, remaining)
		if !ok {
			return 0, remaining, false
		}
		if e.deferredOp() == opAdd {
			x += y
		} else {
			x *= y
		}
		if x > 0xffffffff {
			return 0, remaining, false
		}
		return x, remaining, true
	}
	return 0, remaining, false
}

func (f *fn) staticallyInBounds(off uint64, size int) bool {
	if f.m == nil || f.s == nil || off > 0xffffffff || size <= 0 {
		return false
	}
	bound, _, ok := f.unsignedAddressBound(f.s.back(), 16)
	if !ok {
		return false
	}
	memory, ok := f.m.MemoryType(0)
	return ok && !memory.Limits.Addr64 && bound+off+uint64(size) <= memory.Limits.Min<<16
}
