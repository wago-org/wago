// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot"
)

// Constant-divisor strength reduction. A div/rem by a constant is replaced with
// cheap shifts (power-of-2 divisors) or a multiply-high + shift (the Granlund–
// Montgomery "magic number" method, added on top of this), avoiding the ~20–40-
// cycle SDIV/UDIV. Correctness is checked exhaustively against SDIV/UDIV in the
// tests.

// A bare caller-local dividend remains read-only throughout multiply-high and
// add correction. Keep the quotient in its own result register instead of
// copying the dividend into and the quotient back out of a private accumulator.
func (f *fn) tryBorrowedUnsignedQuotient(node *elem, dest Reg, divisor uint64) (Reg, bool) {
	left := f.s.arg0(node)
	if left.elemKind() != ekValue || left.st.kind != stLocalReg {
		return regNone, false
	}
	previousPins := f.pinned
	dividend, _ := f.materializeRead(left)
	f.pinned = f.pinned.add(dividend)
	magic, shift, add := railshot.MagicU(divisor, 32)
	var q Reg
	if add {
		if wideQuotientSinkEnabled {
			q = f.magicWideU32QuotientInto(dividend, divisor, dest, left.st.valueFacts().has(factUpper32Zero))
			f.stats.peep("wide-quotient-sink")
		} else {
			q = f.magicWideU32Quotient(dividend, divisor)
		}
	} else {
		// Write the requested destination directly when no add correction is
		// needed; both reciprocal lease widths supply the same low 32 bits.
		q = dest
		if q == regNone {
			q = f.allocReg(maskOf(dividend))
		}
		f.pinned = f.pinned.add(q)
		constant, cached := f.cachedMagicConst(magic, false)
		if !cached {
			constant = q
			if q == dividend {
				constant = f.allocReg(maskOf(dividend, q))
			}
			f.a.MovImm32(constant, int32(uint32(magic)))
		}
		f.a.Umull(q, dividend, constant)
		f.shiftImm(shLSR, q, byte(32+shift), true)
		if !cached && constant != q {
			f.release(constant)
		}
		if cached {
			f.stats.peep("magic-loop-int-const")
		}
		f.stats.peep("magic-quotient-direct")
	}
	result := q
	if dest != regNone && dest != q {
		f.a.MovReg32(dest, q)
		f.pinned = f.pinned.remove(q)
		f.release(q)
		result = dest
	}
	f.pinned = previousPins
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	f.stats.peep("div-by-const")
	f.stats.peep("magic-quotient-borrowed")
	return result, true
}

// magicDivEnabled / magicDivSignedEnabled gate the multiply-high path for non-
// power-of-2 divisors (power-of-2 shifts are always used). Signed magic is a
// separate flag so it can be disabled independently.
var (
	magicDivEnabled       = true
	magicDivSignedEnabled = true
)

// strengthReducible reports whether div/rem by the constant c is lowered here
// rather than via SDIV/UDIV. Signed ±1 stay on the div path (it handles the
// INT_MIN/-1 trap and x%±1). Power-of-2 divisors are always reducible;
// non-power-of-2 needs the (gated) magic path.
func strengthReducible(c int64, w, signed bool) bool {
	return strengthReducibleWithMagic(c, w, signed, magicDivEnabled)
}

// signBias returns an owned register holding (2^k - 1) when res is negative, else
// 0 — the round-toward-zero bias for a signed power-of-2 divide.
func (f *fn) signBias(res Reg, k int, W uint, w bool) Reg {
	t := f.allocReg(maskOf(res))
	f.pinned = f.pinned.add(t)              // pinned so a later andImm scratch can't clobber it
	f.a.AsrImm(t, res, uint8(W-1), !w)      // asr t, W-1  → 0 or -1
	f.shiftImm(shLSR, t, byte(int(W)-k), w) // lsr t, W-k  → 0 or (2^k - 1)
	return t
}

// neg negates reg in place (NEG Rd,Rm == SUB Rd,ZR,Rm — AArch64 has no dedicated
// NEG, it is an alias of the reverse-subtract from the zero register).
func (f *fn) neg(reg Reg, w bool) {
	if w {
		f.a.Sub64(reg, ZR, reg)
	} else {
		f.a.Sub32(reg, ZR, reg)
	}
}

// andImm emits `and reg, imm`. AArch64 logical ops take a bitmask immediate (a
// rotated run of ones); when the mask is encodable the encoder's AndImm* folds it
// directly, otherwise the constant is materialized into a scratch and the reg-reg
// form is used (replacing x86's single fitsImm32 gate).
func (f *fn) andImm(reg Reg, imm int64, w bool) {
	var ok bool
	if w {
		ok = f.a.AndImm64(reg, reg, uint64(imm))
	} else {
		ok = f.a.AndImm32(reg, reg, uint32(imm))
	}
	if ok {
		return
	}
	t := f.allocReg(maskOf(reg))
	f.a.MovImm64(t, uint64(imm))
	f.aluRR(opAnd, reg, t, w) // reg &= t
	f.release(t)
}

// --- magic multiply-high path (non-power-of-2 divisors) ---

// divConstSignedMagic rewrites res (the W-bit dividend) to res / d or res % d
// (signed, |d| not a power of two) via a signed multiply-high + shift.
func (f *fn) divConstSignedMagic(res Reg, d int64, w, wantRem bool) {
	W := uint(32)
	if w {
		W = 64
	}
	ad := uint64(d)
	neg := d < 0
	if neg {
		ad = uint64(-d)
	}
	magic, shift, addN := railshot.MagicS(ad, W)
	q := f.magicMulHigh(res, uint64(magic), w, true) // signed high(res * magic), pinned
	if addN {
		f.aluRR(opAdd, q, res, w) // q += n
	}
	if shift > 0 {
		f.shiftImm(shASR, q, byte(shift), w) // q >>= shift (arithmetic)
	}
	// Turn floor toward negative infinity into truncation toward zero: q += (q>>W-1).
	sign := f.allocReg(maskOf(res, q))
	f.pinned = f.pinned.add(sign)
	f.a.MovReg64(sign, q)
	f.shiftImm(shLSR, sign, byte(W-1), w) // sign = 1 if q<0 else 0
	f.aluRR(opAdd, q, sign, w)            // q += sign
	f.pinned = f.pinned.remove(sign)
	if neg {
		f.neg(q, w) // divisor was negative: negate the quotient
	}
	if wantRem {
		f.remFromQuot(res, q, d, w) // res = n - q*d (d carries its sign; rem sign = dividend's)
	} else {
		f.a.MovReg64(res, q)
	}
	f.pinned = f.pinned.remove(q)
}

// magicMulHigh returns a pinned register holding the high W bits of res*magic
// (signed iff signed). AArch64's multiply-high is orthogonal — SMULH/UMULH write
// the high 64 bits of a 64×64 product into any register, and the 32-bit high half
// is bits [63:32] of a full SMULL/UMULL 32×32→64 product — so unlike x86's
// one-operand MUL/IMUL there is no RDX:RAX pair to spill and pin, and res is left
// untouched. The caller unpins the result.
func (f *fn) magicMulHigh(res Reg, magic uint64, w, signed bool) Reg {
	return f.magicMulHighShift(res, magic, w, signed, 0)
}
