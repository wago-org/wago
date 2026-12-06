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

// tryDivByConst lowers node (a div/rem whose divisor arg1 is the constant c) via
// strength reduction, returning (resultReg, true) on success or (regNone, false)
// to fall back to the general div path (e.g. c == 0, which must trap).
func (f *fn) tryDivByConst(node *elem, dest Reg, c int64) (Reg, bool) {
	if c == 0 {
		return regNone, false // div/rem by zero traps — leave it to the div path
	}
	w := node.st.typ.is64()
	signed := node.deferredOp() == opDivS || node.deferredOp() == opRemS
	wantRem := node.deferredOp() == opRemU || node.deferredOp() == opRemS

	// Decide whether we can handle this divisor before emitting anything, so a
	// bail-out leaves the operand stack untouched for the div fallback.
	if !strengthReducibleWithMagic(c, w, signed, f.opt(optMagicDiv)) {
		return regNone, false
	}

	if !w && !signed && !wantRem && uint32(c) > 1 && uint32(c)&(uint32(c)-1) != 0 {
		if result, ok := f.tryBorrowedUnsignedQuotient(node, dest, uint64(uint32(c))); ok {
			return result, true
		}
	}

	if !w && signed && !wantRem {
		if result, ok := f.tryDirectSignedQuotient(node, dest, c); ok {
			return result, true
		}
	}

	// Compute the dividend into an owned result register. Unlike x86 (which had to
	// keep it clear of RAX/RDX for the one-operand MUL), AArch64's multiply-high is
	// orthogonal, so no register needs to be avoided here.
	res := f.allocReg(maskOf())
	f.pinned = f.pinned.add(res)
	f.condenseInto(f.s.arg0(node), res) // res = n (dividend)

	if signed {
		f.divConstSigned(res, c, w, wantRem)
	} else {
		ud := uint64(c)
		if !w {
			ud = uint64(uint32(c))
		}
		f.divConstUnsigned(res, ud, w, wantRem)
	}
	f.pinned = f.pinned.remove(res)

	result := res
	if dest != regNone && dest != res {
		f.a.MovReg64(dest, res)
		f.release(res)
		result = dest
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	f.stats.peep("div-by-const")
	return result, true
}

func strengthReducibleWithMagic(c int64, w, signed, magic bool) bool {
	if c == 0 {
		return false
	}
	var ad uint64 // divisor magnitude, as an unsigned W-bit value
	if signed {
		if c == 1 || c == -1 {
			return false
		}
		if c < 0 {
			ad = uint64(-c)
		} else {
			ad = uint64(c)
		}
	} else {
		ad = uint64(c)
		if !w {
			ad = uint64(uint32(c))
		}
	}
	if ad&(ad-1) == 0 {
		return true // power of two (or, unsigned, d == 1)
	}
	if signed {
		return magic && magicDivSignedEnabled
	}
	return magic
}

// divConstSigned rewrites res (holding the W-bit dividend) to res / d or res % d
// (signed, truncating toward zero) in place. Only called for |d| >= 2.
func (f *fn) divConstSigned(res Reg, d int64, w, wantRem bool) {
	W := uint(32)
	if w {
		W = 64
	}
	ad := d
	neg := d < 0
	if neg {
		ad = -d
	}
	if ad&(ad-1) == 0 { // |d| is a power of two
		k := log2u(uint64(ad))
		// Bias the dividend toward zero before an arithmetic shift: add (2^k - 1)
		// when it is negative. bias = (res >>s (W-1)) >>u (W-k) is 2^k-1 for res<0,
		// else 0.
		if !wantRem && f.opt(optShiftedRegisterALU) {
			// ADD's shifted register consumes the sign bias without a separate
			// logical shift. The original dividend remains intact until ADD.
			bias := f.allocReg(maskOf(res))
			f.a.AsrImm(bias, res, uint8(W-1), !w)
			f.a.AddShiftedReg(res, res, bias, a64.RegShiftLSR, uint8(int(W)-k), !w)
			f.shiftImm(shASR, res, byte(k), w)
			if neg {
				f.neg(res, w)
			}
			f.release(bias)
			f.stats.peep("signed-power-two-shifted-bias")
			return
		}
		bias := f.signBias(res, k, W, w)
		if wantRem {
			// r = ((res + bias) & (2^k-1)) - bias — sign follows the dividend and is
			// independent of d's sign (wasm: x % d == x % -d). AArch64 ALU ops are
			// three-operand; the in-place store-form (dst = dst op src) is emitted
			// as Rd==Rn==dst via aluRR.
			f.aluRR(opAdd, res, bias, w) // res += bias
			f.andImm(res, int64(uint64(ad)-1), w)
			f.aluRR(opSub, res, bias, w) // res -= bias
		} else {
			f.aluRR(opAdd, res, bias, w)       // res += bias
			f.shiftImm(shASR, res, byte(k), w) // asr res, k
			if neg {
				f.neg(res, w)
			}
		}
		f.pinned = f.pinned.remove(bias)
		return
	}
	f.divConstSignedMagic(res, d, w, wantRem)
}

func (f *fn) cachedMagicConst(magic uint64, wide bool) (Reg, bool) {
	// Loop reciprocal hints retain the full multiplier. Tail-inline constants
	// can instead have an i32 home; either lease supplies the same low 32 bits.
	if reg, ok := f.cachedIntConst(storage{kind: stConst, typ: mtI64, cval: int64(magic)}); ok {
		return reg, true
	}
	if !wide {
		return f.cachedIntConst(storage{kind: stConst, typ: mtI32, cval: int64(int32(uint32(magic)))})
	}
	return regNone, false
}
