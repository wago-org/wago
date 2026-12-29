// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"math/bits"

	"github.com/wago-org/wago/internal/buildfeatures"
)

// IntOp names integer semantics; targets keep instruction selection separate.
type IntOp uint8

const (
	IntNone IntOp = iota
	IntAdd
	IntSub
	IntAnd
	IntOr
	IntXor
	IntShl
	IntShrU
	IntShrS
	IntRotl
	IntRotr
	IntMul
	IntDivU
	IntDivS
	IntRemU
	IntRemS
	IntClz
	IntCtz
	IntPopcnt
	IntWrap
	IntSExt32
	IntZExt32
	IntSExt8
	IntSExt16
	IntEq
	IntNe
	IntLtS
	IntLtU
	IntGtS
	IntGtU
	IntLeS
	IntLeU
	IntGeS
	IntGeU
	IntEqz
)

const (
	integerOperandWide IntOp = 1 << 7
	integerMayTrap     IntOp = 1 << 6
)

// The binary opcode is the stable source identifier for the integer
// comparisons and arithmetic instructions. Their selected operation and
// operand width fit in one byte.
var integerOpcode = [256]IntOp{
	0x45: IntEqz, 0x46: IntEq, 0x47: IntNe,
	0x48: IntLtS, 0x49: IntLtU, 0x4a: IntGtS,
	0x4b: IntGtU, 0x4c: IntLeS, 0x4d: IntLeU,
	0x4e: IntGeS, 0x4f: IntGeU, 0x50: IntEqz | integerOperandWide,
	0x51: IntEq | integerOperandWide, 0x52: IntNe | integerOperandWide, 0x53: IntLtS | integerOperandWide,
	0x54: IntLtU | integerOperandWide, 0x55: IntGtS | integerOperandWide, 0x56: IntGtU | integerOperandWide,
	0x57: IntLeS | integerOperandWide, 0x58: IntLeU | integerOperandWide, 0x59: IntGeS | integerOperandWide,
	0x5a: IntGeU | integerOperandWide, 0x67: IntClz, 0x68: IntCtz,
	0x69: IntPopcnt, 0x6a: IntAdd, 0x6b: IntSub,
	0x6c: IntMul, 0x6d: IntDivS | integerMayTrap, 0x6e: IntDivU | integerMayTrap,
	0x6f: IntRemS | integerMayTrap, 0x70: IntRemU | integerMayTrap, 0x71: IntAnd,
	0x72: IntOr, 0x73: IntXor, 0x74: IntShl,
	0x75: IntShrS, 0x76: IntShrU, 0x77: IntRotl,
	0x78: IntRotr, 0x79: IntClz | integerOperandWide, 0x7a: IntCtz | integerOperandWide,
	0x7b: IntPopcnt | integerOperandWide, 0x7c: IntAdd | integerOperandWide, 0x7d: IntSub | integerOperandWide,
	0x7e: IntMul | integerOperandWide, 0x7f: IntDivS | integerOperandWide | integerMayTrap, 0x80: IntDivU | integerOperandWide | integerMayTrap,
	0x81: IntRemS | integerOperandWide | integerMayTrap, 0x82: IntRemU | integerOperandWide | integerMayTrap, 0x83: IntAnd | integerOperandWide,
	0x84: IntOr | integerOperandWide, 0x85: IntXor | integerOperandWide, 0x86: IntShl | integerOperandWide,
	0x87: IntShrS | integerOperandWide, 0x88: IntShrU | integerOperandWide, 0x89: IntRotl | integerOperandWide,
	0x8a: IntRotr | integerOperandWide,
}

// DecodeIntegerOpcode identifies an integer comparison or arithmetic opcode.
// IntNone indicates that the opcode is outside this group.
func DecodeIntegerOpcode(op byte) (operation IntOp, wide bool) {
	entry := integerOpcode[op]
	return entry &^ (integerOperandWide | integerMayTrap), entry&integerOperandWide != 0
}

// DecodePureIntegerOpcode combines selection and the integer trap check in
// the same lookup. Unknown and trapping instructions stay with the ordinary
// source-order driver.
func DecodePureIntegerOpcode(op byte) (operation IntOp, wide bool) {
	entry := integerOpcode[op]
	if entry&integerMayTrap != 0 {
		return IntNone, false
	}
	return entry &^ integerOperandWide, entry&integerOperandWide != 0
}

func FoldBin(op IntOp, a, b int64, w bool) int64 {
	if w {
		return FoldI64(op, a, b)
	}
	return int64(int32(FoldI32(op, uint32(a), uint32(b))))
}

func FoldI32(op IntOp, a, b uint32) uint32 {
	switch op {
	case IntAdd:
		return a + b
	case IntSub:
		return a - b
	case IntMul:
		return a * b
	case IntAnd:
		return a & b
	case IntOr:
		return a | b
	case IntXor:
		return a ^ b
	case IntShl:
		return a << (b & 31)
	case IntShrU:
		return a >> (b & 31)
	case IntShrS:
		return uint32(int32(a) >> (b & 31))
	case IntRotl:
		s := b & 31
		return a<<s | a>>((32-s)&31)
	case IntRotr:
		s := b & 31
		return a>>s | a<<((32-s)&31)
	}
	panic("shared: FoldI32 unsupported op")
}

func FoldI64(op IntOp, a, b int64) int64 {
	ua, ub := uint64(a), uint64(b)
	switch op {
	case IntAdd:
		return a + b
	case IntSub:
		return a - b
	case IntMul:
		return a * b
	case IntAnd:
		return a & b
	case IntOr:
		return a | b
	case IntXor:
		return a ^ b
	case IntShl:
		return int64(ua << (ub & 63))
	case IntShrU:
		return int64(ua >> (ub & 63))
	case IntShrS:
		return a >> (ub & 63)
	case IntRotl:
		s := ub & 63
		return int64(ua<<s | ua>>((64-s)&63))
	case IntRotr:
		s := ub & 63
		return int64(ua>>s | ua<<((64-s)&63))
	}
	panic("shared: FoldI64 unsupported op")
}

// Foldable reports whether op can be constant-folded by FoldBin.
func Foldable(op IntOp) bool {
	switch op {
	case IntAdd, IntSub, IntMul, IntAnd, IntOr, IntXor, IntShl, IntShrU, IntShrS, IntRotl, IntRotr:
		return true
	}
	return false
}

// FoldCompare folds a relational compare of two integer constants to its 0/1
// result. w selects the operand width (i64 else i32); the result is always i32.
// Signed ops interpret the operands at the operand width, unsigned ops at the
// same width unsigned — matching wasm's per-width comparison semantics.
func FoldCompare(op IntOp, a, b int64, w bool) int64 {
	var res bool
	if w {
		ua, ub := uint64(a), uint64(b)
		switch op {
		case IntEq:
			res = a == b
		case IntNe:
			res = a != b
		case IntLtS:
			res = a < b
		case IntLtU:
			res = ua < ub
		case IntGtS:
			res = a > b
		case IntGtU:
			res = ua > ub
		case IntLeS:
			res = a <= b
		case IntLeU:
			res = ua <= ub
		case IntGeS:
			res = a >= b
		case IntGeU:
			res = ua >= ub
		default:
			panic("shared: FoldCompare unsupported op")
		}
	} else {
		sa, sb := int32(a), int32(b)
		ua, ub := uint32(a), uint32(b)
		switch op {
		case IntEq:
			res = sa == sb
		case IntNe:
			res = sa != sb
		case IntLtS:
			res = sa < sb
		case IntLtU:
			res = ua < ub
		case IntGtS:
			res = sa > sb
		case IntGtU:
			res = ua > ub
		case IntLeS:
			res = sa <= sb
		case IntLeU:
			res = ua <= ub
		case IntGeS:
			res = sa >= sb
		case IntGeU:
			res = ua >= ub
		default:
			panic("shared: FoldCompare unsupported op")
		}
	}
	if res {
		return 1
	}
	return 0
}

// FoldUnaryConst folds a unary integer op over a constant operand: counting ops
// (clz/ctz/popcnt), eqz, and width conversions (wrap / sign- & zero-extend).
// wide indicates an i64 operand; resWide reports whether the folded result is i64.
func FoldUnaryConst(op IntOp, a int64, wide bool) (val int64, resWide bool, ok bool) {
	switch op {
	case IntEqz:
		if (wide && a == 0) || (!wide && uint32(a) == 0) {
			return 1, false, true
		}
		return 0, false, true
	case IntClz:
		if wide {
			return int64(bits.LeadingZeros64(uint64(a))), true, true
		}
		return int64(bits.LeadingZeros32(uint32(a))), false, true
	case IntCtz:
		if wide {
			return int64(bits.TrailingZeros64(uint64(a))), true, true
		}
		return int64(bits.TrailingZeros32(uint32(a))), false, true
	case IntPopcnt:
		if wide {
			return int64(bits.OnesCount64(uint64(a))), true, true
		}
		return int64(bits.OnesCount32(uint32(a))), false, true
	case IntWrap:
		return int64(int32(a)), false, true
	case IntSExt32:
		return int64(int32(a)), true, true
	case IntZExt32:
		return int64(uint32(a)), true, true
	case IntSExt8:
		if buildfeatures.SignExtensionOps == 0 {
			break
		}
		if wide {
			return int64(int8(a)), true, true
		}
		return int64(int32(int8(a))), false, true
	case IntSExt16:
		if buildfeatures.SignExtensionOps == 0 {
			break
		}
		if wide {
			return int64(int16(a)), true, true
		}
		return int64(int32(int16(a))), false, true
	}
	return 0, false, false
}
