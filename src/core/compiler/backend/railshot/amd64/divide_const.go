// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"math"
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

var constantFloatDivisionEnabled = os.Getenv("WAGO_AMD64_NO_CONST_FLOAT_DIV") != "1"

func (f *fn) constantFloatDivision(op byte, f64 bool, divisor *elem) (hi, lo uint64, ok bool) {
	if !constantFloatDivisionEnabled || op != 0x5e || !f64 || !divisor.isValue() ||
		divisor.st.kind != stConst || !f.inLoop() || f.sc == nil ||
		!f.sc.amd64Features.Has(shared.AMD64AVX|shared.AMD64FMA) {
		return 0, 0, false
	}
	y := math.Float64frombits(uint64(divisor.st.cval))
	if !(y >= 2 && y <= 65535) || float64(uint32(y)) != y {
		return 0, 0, false
	}
	h := 1 / y
	l := math.FMA(-y, h, 1) / y
	if l == 0 || !f.cpuHas(shared.AMD64AVX|shared.AMD64FMA) {
		return 0, 0, false
	}
	return math.Float64bits(h), math.Float64bits(l), true
}

func (f *fn) emitConstantFloatDivision(dst, src Reg, divisor, hiBits, loBits uint64) {
	// 1/y = hi + lo to double-double precision. For normal intermediates,
	// round(x*hi + round(x*lo)) is the correctly rounded x/y: each admitted
	// integer divisor has a zero low significand bit. See Brisebarre et al.,
	// "Accelerating Correctly Rounded Floating-Point Division when the Divisor
	// Is Known in Advance", Theorem 2:
	// https://perso.ens-lyon.fr/jean-michel.muller/DivIEEETC-aug04.pdf
	// For our divisor range a nonzero lo is
	// greater than 2^-84; an input exponent of at least 128 keeps x*lo normal.
	// Smaller inputs, infinities and NaNs use the original hardware divide.
	f.stats.peep("constant-float-div-fma")
	previous := f.fpinned
	f.fpinned = f.fpinned.add(src).add(dst)
	lo := f.loadFConstBits(loBits, true)
	f.fpinned = f.fpinned.add(lo)
	hi := f.loadFConstBits(hiBits, true)
	f.fpinned = f.fpinned.add(hi)
	result := dst
	if dst == src {
		result = f.allocFReg(0)
		f.fpinned = f.fpinned.add(result)
	}
	g := f.allocReg(0)
	f.a.MovXmmToGpr(g, src, true)
	f.a.ShiftImm(4, g, 1, true)
	f.a.ShiftImm(5, g, 53, true)
	f.a.AluRI(7, g, 128, false)
	small := f.a.JccPlaceholder(condB)
	f.a.AluRI(7, g, 2047, false)
	special := f.a.JccPlaceholder(condE)
	f.scalarBinary(0x59, result, src, lo, true)
	f.a.VFMAdd231SD(result, src, hi)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(small, f.a.Len())
	f.a.PatchRel32(special, f.a.Len())
	f.a.MovImm64(g, divisor)
	f.a.MovGprToXmm(lo, g, true)
	f.scalarBinary(0x5e, result, src, lo, true)
	f.a.PatchRel32(done, f.a.Len())
	if result != dst {
		f.a.FMov(dst, result, true)
		f.releaseF(result)
	}
	f.release(g)
	f.releaseF(hi)
	f.releaseF(lo)
	f.fpinned = previous
}
