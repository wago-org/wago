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
