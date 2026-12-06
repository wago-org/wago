// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// The condense engine: materialize a deferred-action valent block into machine
// code, with target hints (compute the result straight into a destination
// register and reuse operand registers in place). Ported from WARP's
// condenseValentBlock / emitDeferredAction / selectInstr operand folding.
//
// AArch64 is a load/store, three-operand, orthogonal RISC: no memory operands, no
// flag side-effects on ordinary ALU ops, and no fixed-register instructions. Every
// fold x86 did inside one instruction becomes an explicit sequence here — but the
// operand-stack / valent-block / condense architecture is unchanged; only the leaf
// lowering differs (see the arm64 CONTRACT §4).

// aluEnc identifies a binary integer ALU op for the applyALU dispatcher. On x86
// this carried the encoding bytes (rr/rm/digit) an instruction selected between;
// AArch64 has a distinct orthogonal instruction per op (ADD/SUB/AND/ORR/EOR in
// both widths), so the "encoding" reduces to the wasm op itself plus the
// commutativity flag the selector consults.
type aluEnc struct {
	op   wOp
	comm bool
}

var aluTable = [...]aluEnc{
	opAdd: {opAdd, true},
	opSub: {opSub, false},
	opAnd: {opAnd, true},
	opOr:  {opOr, true},
	opXor: {opXor, true},
}

func readOnlyIntegerOperand(value *elem) bool {
	if value == nil || value.elemKind() != ekValue {
		return false
	}
	switch value.st.kind {
	case stConst, stReg, stSlot, stLocalReg, stLocalRef, stGlobReg:
		return true
	default:
		return false
	}
}

func (f *fn) emitExtendedAdd(node, other, extArg *elem, dest Reg, signedBits uint8) Reg {
	// Read the extend source's low 32 bits in place when it's a pinned local; the
	// extended-register add never writes its sources. Pin it across the other
	// operand's materialization.
	y, yOwned := f.materializeRead(extArg)
	f.pinned = f.pinned.add(y)
	x, xOwned := f.materializeRead(other)
	f.pinned = f.pinned.remove(y)
	if dest == regNone {
		switch {
		case xOwned:
			dest = x
		case yOwned:
			dest = y
		default:
			dest = f.allocReg(0)
		}
	}
	if signedBits == 0 {
		f.stats.peep("uxtw-add")
		f.a.AddExtUXTW(dest, x, y)
	} else {
		f.stats.peep("signed-extend-add")
		f.a.AddExtSigned(dest, x, y, signedBits, node.st.typ.is64())
	}
	if yOwned && y != dest {
		f.release(y)
	}
	if xOwned && x != dest {
		f.release(x)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return dest
}

func isZExt32Deferred(e *elem) bool {
	return e != nil && e.elemKind() == ekDeferred && e.deferredOp() == opZExt32
}

func (f *fn) asrv(d, n, m Reg, w bool) {
	if w {
		f.a.Asrv64(d, n, m)
	} else {
		f.a.Asrv32(d, n, m)
	}
}

func (f *fn) sdiv(d, n, m Reg, w bool) {
	if w {
		f.a.Sdiv64(d, n, m)
	} else {
		f.a.Sdiv32(d, n, m)
	}
}

// msub emits `d = ra - n*m` (MSUB), the remainder computation dividend - quot*divisor.
func (f *fn) msub(d, n, m, ra Reg, w bool) {
	if w {
		f.a.Msub64(d, n, m, ra)
	} else {
		f.a.Msub32(d, n, m, ra)
	}
}

// cmpIntMin compares the dividend against the type's most-negative value
// (INT_MIN), for the div_s overflow check. AArch64 has no large compare immediate,
// so INT_MIN is materialized in the backend scratch X16 (all value registers are
// live here) and compared register-register.
func (f *fn) cmpIntMin(dividend Reg, w bool) {
	if w {
		f.a.MovImm64(X16, 0x8000000000000000)
		f.a.CmpReg64(dividend, X16)
	} else {
		f.a.MovImm64(X16, uint64(uint32(0x80000000))) // 32-bit INT_MIN
		f.a.CmpReg32(dividend, X16)
	}
}

// addFoldImm folds `dest = dest + v` (signed) into the 12-bit add/sub-immediate
// form: a non-negative v uses AddImm, a negative v uses SubImm of its magnitude.
// Returns false when |v| exceeds the 12-bit range.
func (f *fn) addFoldImm(dest Reg, v int64, w bool) bool {
	return f.addFoldImm3(dest, dest, v, w)
}

// memRefFoldable reports whether a deferred load may be folded directly as an
// ALU/CMP operand. AArch64 has no memory operands, so a deferred load can NEVER be
// folded — applyALU/applyMul/condenseCompare therefore always take their
// materialize→reg-reg path (see the arm64 CONTRACT §4a).
func memRefFoldable(st storage, w bool) bool { return false }

var _ = a64.X0 // ensure the a64 import is referenced even before the encoder methods land
