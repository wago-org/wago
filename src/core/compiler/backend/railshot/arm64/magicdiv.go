// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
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

// divConstUnsigned rewrites res (holding the W-bit dividend) to res / d or res % d
// (unsigned) in place.
func (f *fn) divConstUnsigned(res Reg, d uint64, w, wantRem bool) {
	if d == 1 {
		if wantRem {
			f.a.MovImm64(res, 0) // x % 1 == 0 (register-zero; not a flag op on arm64)
		}
		return
	}
	if d&(d-1) == 0 { // power of two
		k := log2u(d)
		if wantRem {
			f.andImm(res, int64(d-1), w) // x % 2^k == x & (2^k - 1)
		} else {
			f.shiftImm(shLSR, res, byte(k), w) // lsr res, k
		}
		return
	}
	f.divConstUnsignedMagic(res, d, w, wantRem)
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

// divConstUnsignedMagic rewrites res (the W-bit dividend) to res / d or res % d
// (unsigned, d not a power of two) via a multiply-high + shift.
func (f *fn) divConstUnsignedMagic(res Reg, d uint64, w, wantRem bool) {
	W := uint(32)
	if w {
		W = 64
	}
	magic, shift, add := railshot.MagicU(d, W)
	if !w && add {
		if !wantRem {
			// The dividend is dead after an unsigned quotient. Canonicalize it
			// through its own W register and overwrite it with UMULH instead of
			// allocating a second register and copying the quotient back.
			f.magicWideU32QuotientInto(res, d, res, false)
			f.stats.peep("magic-u32-wide-in-place")
			return
		}
		q := f.magicWideU32Quotient(res, d)
		f.remFromQuot(res, q, int64(d), false)
		f.pinned = f.pinned.remove(q)
		return
	}
	postShift := uint(0)
	if !w && !add {
		postShift, shift = shift, 0
	}
	q := f.magicMulHighShift(res, magic, w, false, postShift) // q = high(res * magic), pinned
	if postShift > 0 && postShift < 32 {
		f.stats.peep("magic-u32-shift")
	}
	if add {
		// q = ((n - q) >> 1) + q  (an overflow-free way to add n before the shift).
		t := f.allocReg(maskOf(res, q))
		f.pinned = f.pinned.add(t)
		if w {
			f.a.Sub64(t, res, q)
		} else {
			f.a.Sub32(t, res, q)
		}
		// Three-operand SUB and shifted ADD preserve the dividend for a
		// possible remainder while avoiding copies through the correction scratch.
		f.a.AddShiftedReg(q, q, t, a64.RegShiftLSR, 1, !w)
		f.stats.peep("magic-unsigned-add-shift")
		f.pinned = f.pinned.remove(t)
	}
	if shift > 0 {
		f.shiftImm(shLSR, q, byte(shift), w) // q >>= shift (logical)
	}
	if wantRem {
		f.remFromQuot(res, q, int64(d), w) // res = n - q*d
	} else {
		f.a.MovReg64(res, q)
	}
	f.pinned = f.pinned.remove(q)
}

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

// A 32-bit unsigned quotient without an add correction can shift the full
// product once, combining high-half extraction with the final quotient shift.
// Keep the same source ownership and register allocation as magicMulHigh.
func (f *fn) magicMulHighShift(res Reg, magic uint64, w, signed bool, postShift uint) Reg {
	typ, bits := mtI64, int64(magic)
	if !w {
		typ = mtI32
		bits = int64(int32(uint32(magic)))
	}
	previousPins := f.pinned
	mr, cached := f.cachedMagicConst(magic, w)
	owned := false
	if !cached {
		mr, owned = f.intConstReadReg(storage{kind: stConst, typ: typ, cval: bits}, maskOf(res))
	}
	f.pinned = f.pinned.add(mr)
	if !owned {
		f.stats.peep("magic-loop-int-const")
	}
	hi := f.allocReg(maskOf(res, mr)) // clear of res and the magic
	f.pinned = f.pinned.add(hi)
	if w {
		if signed {
			f.a.Smulh(hi, res, mr) // hi = high 64 bits of (res * magic), signed
		} else {
			f.a.Umulh(hi, res, mr) // hi = high 64 bits of (res * magic), unsigned
		}
	} else {
		// 32-bit high half: form the full 32×32→64 product, then take bits [63:32]
		// down into the low half (a subsequent w=false op reads the low 32 bits).
		if signed {
			f.a.Smull(hi, res, mr)          // hi = (int64)res_lo32 * (int64)magic_lo32
			f.shiftImm(shASR, hi, 32, true) // arithmetic: high 32 bits → low half
		} else {
			f.a.Umull(hi, res, mr) // hi = (uint64)res_lo32 * (uint64)magic_lo32
			f.shiftImm(shLSR, hi, byte(32+postShift), true)
			if postShift != 0 {
				f.stats.peep("magic-product-shift")
			}
		}
	}
	f.pinned = previousPins.add(hi)
	if owned {
		f.release(mr)
	}
	return hi
}

// remFromQuot rewrites nreg (holding the dividend n) to n - q*d — the remainder,
// given the already-computed quotient q. Low-W bits of q*d suffice (mod 2^W).
// AArch64 MSUB fuses the multiply/subtract as `nreg = nreg - q*d`.
func (f *fn) remFromQuot(nreg, q Reg, d int64, w bool) {
	if d > 1 && uint64(d-1)&uint64(d-2) == 0 {
		// This shifted product is writable scratch, never a borrowed constant.
		t := f.allocReg(maskOf(nreg, q))
		previousPins := f.pinned
		f.pinned = f.pinned.add(t)
		f.a.AddShifted(t, q, q, uint8(bits.TrailingZeros64(uint64(d-1))), !w)
		f.aluRR(opSub, nreg, t, w)
		f.stats.peep("magic-rem-shifted-product")
		f.pinned = previousPins
		f.release(t)
		return
	}
	typ, bits := mtI64, d
	if !w {
		typ = mtI32
		bits = int64(int32(uint32(d)))
	}
	previousPins := f.pinned
	t, owned := f.intConstReadReg(storage{kind: stConst, typ: typ, cval: bits}, maskOf(nreg, q))
	f.pinned = f.pinned.add(t)
	f.msub(nreg, q, t, nreg, w)
	f.pinned = previousPins
	if owned {
		f.release(t)
	}
}
