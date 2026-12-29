// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"encoding/binary"
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

var newtonSqrtFoldEnabled = os.Getenv("WAGO_RV64_NO_NEWTON_SQRT") != "1"

const rvF64HalfBits uint64 = 0x3fe0000000000000 // +0.5

// tryFoldNewtonSqrtRV64 recognizes unrolled fixed-point Newton-Raphson
// square-root chains starting at `local.tee Y` in lockstep across both pass 1
// (emit == nil) and pass 2 (emit != nil) of walkInteger:
//
//	local.tee Y
//	(local.get X; local.get Y; f64.div; f64.add; f64.const 0.5; f64.mul; [local.tee Y]) × K
//
// On match, r is advanced past the final `f64.mul` of step K, local Y receives
// y_{K-1}, and top-of-stack y_0 is replaced by y_K.
//
// Bit-exactness:
//   - Fast path (K >= 23, x ∈ [2^-28, 2^28], |exp(y_0) - ((exp(x)+1023)>>1)| <= 14):
//     Computes g(FSQRT.D(x)) directly, which is proven bit-for-bit identical to
//     y_{K-1} and y_K for every IEEE-754 binary64 value in range.
//   - General fallback: executes the exact K-step recurrence in a short-branch
//     register-resident FP loop with 64-bit exact fixed-point early exit.
func tryFoldNewtonSqrtRV64(
	r *wasm.Reader,
	yIdx, nlocals int,
	locals, localRefs []bool,
	h int,
	spillHome func(int) int32,
	emit *integerEmitter,
) bool {
	if !newtonSqrtFoldEnabled || yIdx < 0 || yIdx >= nlocals || !locals[yIdx] || localRefs[yIdx] {
		return false
	}
	next, ok := r.Peek()
	if !ok || next != 0x20 {
		return false
	}
	rawY := uint32(yIdx)
	scan := *r
	matchStep := func(s *wasm.Reader, wantX bool, rawX *uint32) bool {
		op, err := s.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		x, err := s.U32()
		if err != nil {
			return false
		}
		if wantX {
			if x == rawY {
				return false
			}
			*rawX = x
		} else if x != *rawX {
			return false
		}
		op, err = s.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		y, err := s.U32()
		if err != nil || y != rawY {
			return false
		}
		op1, err := s.Byte()
		if err != nil || op1 != 0xa3 { // f64.div
			return false
		}
		op2, err := s.Byte()
		if err != nil || op2 != 0xa0 { // f64.add
			return false
		}
		op3, err := s.Byte()
		if err != nil || op3 != 0x44 { // f64.const
			return false
		}
		raw, err := s.Bytes(8)
		if err != nil || binary.LittleEndian.Uint64(raw) != rvF64HalfBits {
			return false
		}
		op4, err := s.Byte()
		if err != nil || op4 != 0xa2 { // f64.mul
			return false
		}
		return true
	}

	var rawX uint32
	if !matchStep(&scan, true, &rawX) {
		return false
	}
	xIdx := int(rawX)
	if xIdx < 0 || xIdx >= nlocals || !locals[xIdx] || localRefs[xIdx] {
		return false
	}
	steps := 1
	endScan := scan
	for steps < 64 {
		probe := scan
		op, err := probe.Byte()
		if err != nil || op != 0x22 {
			break
		}
		y, err := probe.U32()
		if err != nil || y != rawY {
			break
		}
		if !matchStep(&probe, false, &rawX) {
			break
		}
		steps++
		scan = probe
		endScan = probe
	}
	if steps < 4 {
		return false
	}

	if emit != nil {
		// Flush deferred integer expressions so stack slot h and local xIdx are canonical.
		emit.flushExpressions(spillHome, false)

		// Load y_0 (stack slot h) into F0, x (local xIdx) into F1, 0.5 into F2.
		// Scratch GP regs: X5 (xbits/tmp), X6 (ybits/tmp), X7 (cnt/tmp), X9 (tmp).
		emit.Load(5, emit.SpillOffset(h), true)
		emit.a.FmvDX(enc.F0, enc.X5)
		emit.Load(6, emit.LocalOffset(xIdx), true)
		emit.a.FmvDX(enc.F1, enc.X6)
		emit.a.Constant64(enc.X7, int64(rvF64HalfBits))
		emit.a.FmvDX(enc.F2, enc.X7)

		var doneSites [4]int
		nDone := 0
		emitDone := func(site int) {
			doneSites[nDone] = site
			nDone++
		}

		if steps >= 23 {
			// Fast path check:
			//   xe = uint64(xbits) >> 52; (xe - 995) <= 56 (unsigned)
			//   ye = uint64(ybits) >> 52; (ye - ((xe+1023)>>1) + 14) <= 28 (unsigned)
			emit.a.Srli(enc.X10, enc.X6, 52) // xe
			emit.a.Srli(enc.X11, enc.X5, 52) // ye
			emit.a.Addi(enc.X7, enc.X10, -995)
			emit.a.Addi(enc.X9, enc.Zero, 56)
			slow1 := emit.a.Len()
			emit.a.Branch(enc.LTU, enc.X9, enc.X7, 0) // 56 < xe-995 => slow

			emit.a.Addi(enc.X7, enc.X10, 1023)
			emit.a.Srli(enc.X7, enc.X7, 1) // half = (xe+1023)>>1
			emit.a.Sub(enc.X7, enc.X11, enc.X7)
			emit.a.Addi(enc.X7, enc.X7, 14)
			emit.a.Addi(enc.X9, enc.Zero, 28)
			slow2 := emit.a.Len()
			emit.a.Branch(enc.LTU, enc.X9, enc.X7, 0) // 28 < (ye-half+14) => slow

			// Exact fixed point: g(FSQRT.D(x)) == y_{K-1} == y_K.
			// F3 = sqrt(F1); F0 = (F1 / F3 + F3) * 0.5; F3 = F0.
			emit.a.FsqrtD(enc.F3, enc.F1, enc.RNE)
			emit.a.FdivD(enc.F0, enc.F1, enc.F3, enc.RNE)
			emit.a.FaddD(enc.F0, enc.F3, enc.F0, enc.RNE)
			emit.a.FmulD(enc.F3, enc.F0, enc.F2, enc.RNE)
			emit.a.FsgnjD(enc.F0, enc.F3, enc.F3) // F0 = F3 = y_{K-1} = y_K
			emitDone(emit.a.Len())
			emit.a.Branch(enc.EQ, enc.Zero, enc.Zero, 0)

			slowPC := emit.a.Len()
			if err := emit.a.PatchBranch(slow1, slowPC); err != nil {
				emit.err = err
			}
			if err := emit.a.PatchBranch(slow2, slowPC); err != nil {
				emit.err = err
			}
		}

		// Exact K-step fixed-point-checked loop:
		// Invariant at done: F0 = y_{K-1} (local Y), F3 = y_K (stack top).
		emit.a.Addi(enc.X7, enc.Zero, int32(steps))
		loopPC := emit.a.Len()
		emit.a.FdivD(enc.F3, enc.F1, enc.F0, enc.RNE)
		emit.a.FaddD(enc.F3, enc.F0, enc.F3, enc.RNE)
		emit.a.FmulD(enc.F3, enc.F3, enc.F2, enc.RNE)
		emit.a.FmvXD(enc.X5, enc.F0)
		emit.a.FmvXD(enc.X6, enc.F3)
		emitDone(emit.a.Len())
		emit.a.Branch(enc.EQ, enc.X5, enc.X6, 0) // fixed point! F0 == F3
		emit.a.Addi(enc.X7, enc.X7, -1)
		emitDone(emit.a.Len())
		emit.a.Branch(enc.EQ, enc.X7, enc.Zero, 0) // finished K steps: F0 = y_{K-1}, F3 = y_K
		emit.a.FsgnjD(enc.F0, enc.F3, enc.F3)
		emit.a.Branch(enc.EQ, enc.Zero, enc.Zero, int32(loopPC-emit.a.Len()))

		donePC := emit.a.Len()
		for i := 0; i < nDone; i++ {
			if err := emit.a.PatchBranch(doneSites[i], donePC); err != nil {
				emit.err = err
			}
		}

		// Store local Y = F0 (y_{K-1}) and stack slot h = F3 (y_K).
		emit.a.FmvXD(enc.X5, enc.F0)
		emit.Store(emit.LocalOffset(yIdx), 5, true)
		emit.a.FmvXD(enc.X6, enc.F3)
		emit.Store(emit.SpillOffset(h), 6, true)
	}

	*r = endScan
	return true
}
