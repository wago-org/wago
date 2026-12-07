// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"encoding/binary"
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var newtonSqrtFoldEnabled = os.Getenv("WAGO_AMD64_NO_NEWTON_SQRT") != "1"

const f64HalfBits uint64 = 0x3fe0000000000000 // +0.5

// tryFoldNewtonSqrt recognizes unrolled fixed-point Newton-Raphson square-root
// chains starting at `local.tee Y`:
//
//	local.tee Y
//	(local.get X; local.get Y; f64.div; f64.add; f64.const 0.5; f64.mul; [local.tee Y]) × K
//
// Semantics of the matched span (from before the triggering `local.tee Y` through
// the final `f64.mul` of step K):
//   - Stack top y_0 is replaced by y_K.
//   - Local Y receives y_{K-1} (the value teed before the K-th step).
//
// Bit-exactness:
//   - Fast path (when K >= 23, x ∈ [2^-28, 2^28], and |exp(y_0) - ((exp(x)+1023)>>1)| <= 14):
//     In IEEE-754 binary64 round-to-nearest-even, g(y) = fl((fl(x/y) + y) * 0.5) has
//     a unique fixed point equal to g(fl(sqrt(x))) with no 2-cycles, and starting from
//     any such y_0 reaches that fixed point in at most 21 iterations (<= K-1).
//     Therefore y_{K-1} == y_K == g(SQRTSD(x)) bit-for-bit.
//   - General fallback (all other inputs, including 0, negative, subnormal, Inf, NaN,
//     extreme exponents, or K < 23): executes the exact K-step recurrence in a compact
//     loop, stopping early only when the 64-bit IEEE-754 representation of y_j equals
//     y_{j-1} identically.
func (f *fn) tryFoldNewtonSqrt(r *wasm.Reader, yLocal int) bool {
	if !newtonSqrtFoldEnabled || f.unreachable || yLocal < 0 || yLocal >= f.nLocals || f.localType[yLocal] != mtF64 {
		return false
	}
	rawY := uint32(yLocal - f.localBase)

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
		if err != nil || binary.LittleEndian.Uint64(raw) != f64HalfBits {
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
	xLocal := int(rawX) + f.localBase
	if xLocal < 0 || xLocal >= f.nLocals || f.localType[xLocal] != mtF64 {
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

	// Reserve 3 genuinely free GP scratch registers (rX, rY, cnt) without spilling.
	gpBlocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	var gp [3]Reg
	ng := 0
	for _, reg := range gpAlloc {
		if gpBlocked.has(reg) || f.regUser[reg] != nil {
			continue
		}
		gp[ng] = reg
		ng++
		if ng == len(gp) {
			break
		}
	}
	if ng != len(gp) {
		return false
	}

	prX, _, pinX := f.pinReg(xLocal)
	halfConst, hasHalfConst := f.floatConstReg(storage{kind: stConst, typ: mtF64, cval: int64(f64HalfBits)})
	needFP := 2 // dY, dT
	if !pinX {
		needFP++
	}
	if !hasHalfConst {
		needFP++
	}
	fpBlocked := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	availFP := 0
	for reg := Reg(0); reg < 16; reg++ {
		if !fpBlocked.has(reg) && f.fregUser[reg] == nil {
			availFP++
		}
	}
	if availFP < needFP {
		return false
	}

	oldPinned, oldFPinned := f.pinned, f.fpinned
	for _, r := range gp {
		f.pinned = f.pinned.add(r)
	}
	defer func() {
		f.pinned = oldPinned
		for _, r := range gp {
			f.release(r)
		}
	}()
	rX, rY, cnt := gp[0], gp[1], gp[2]

	if len(f.intervalLast) != 0 {
		f.activateIntervalLocal(xLocal, r.Offset(), true)
		f.activateIntervalLocal(yLocal, r.Offset(), false)
		prX, _, pinX = f.pinReg(xLocal)
	}

	// Consume y_0 from the operand stack into an owned dY register.
	e := f.popValue()
	srcY, ownedY := f.operandRegF(e)
	var dY Reg
	if ownedY && (!pinX || srcY != prX) && (!hasHalfConst || srcY != halfConst) {
		dY = srcY
	} else {
		dY = f.allocFReg(maskOf(srcY))
		f.a.FMov(dY, srcY, true)
		if ownedY {
			f.releaseF(srcY)
		}
	}
	f.fpinned = f.fpinned.add(dY)

	// Preserve any older stack references to yLocal before overwriting it.
	f.invalidateGCLocalTypeFact(yLocal)
	f.invalidateGCLoadFactsForLocal(yLocal)
	f.clearV128LocalAliases(yLocal)
	f.realizeLocalRefs(yLocal, nil)

	dT := f.allocFReg(0)
	f.fpinned = f.fpinned.add(dT)

	var dX Reg
	var dXOwned bool
	if pinX {
		f.recoverLocal(xLocal)
		dX = prX
	} else {
		dX = f.allocFReg(0)
		f.fpinned = f.fpinned.add(dX)
		dXOwned = true
		if f.locals[xLocal].state == lsConstZero {
			f.a.SseRR(0x66, 0xef, dX, dX, false)
		} else {
			f.a.FLoadDisp(dX, RSP, f.localAddr(xLocal), true)
		}
	}

	var dHalf Reg
	var dHalfOwned bool
	if hasHalfConst {
		dHalf = halfConst
	} else {
		dHalf = f.allocFReg(0)
		f.fpinned = f.fpinned.add(dHalf)
		dHalfOwned = true
		f.a.MovImm64(rX, f64HalfBits)
		f.a.MovGprToXmm(dHalf, rX, true)
	}

	var donePatches [4]int
	nDone := 0
	emitDone := func(p int) {
		donePatches[nDone] = p
		nDone++
	}

	if steps >= 23 {
		// Fast path: check x ∈ [2^-28, 2^28] (biased exp in [995, 1051], sign == 0)
		// and |exp(y_0) - ((exp(x)+1023)>>1)| <= 14.
		f.a.MovXmmToGpr(rX, dX, true)
		f.a.MovXmmToGpr(rY, dY, true)
		f.a.ShiftImm(5, rX, 52, true) // SHR rX, 52
		f.a.ShiftImm(5, rY, 52, true) // SHR rY, 52
		f.a.MovRegReg32(cnt, rX)
		f.a.AluRI(5, cnt, 995, false)       // SUB cnt, 995
		f.a.AluRI(cmpDigit, cnt, 56, false) // CMP cnt, 56
		slow1 := f.a.JccPlaceholder(condA)

		f.a.MovRegReg32(cnt, rX)
		f.a.AluRI(0, cnt, 1023, false) // ADD cnt, 1023
		f.a.ShiftImm(5, cnt, 1, false) // SHR cnt, 1
		f.a.Sub32(rY, cnt)             // rY = ye - half
		f.a.AluRI(0, rY, 14, false)    // ADD rY, 14
		f.a.AluRI(cmpDigit, rY, 28, false)
		slow2 := f.a.JccPlaceholder(condA)

		// Exact fixed point: g(SQRTSD(x)) == y_{K-1} == y_K.
		// dT = sqrt(dX); dY = dX / dT + dT; dT = dY * 0.5; dY = dT.
		f.a.FSqrt(dT, dX, true)
		f.a.FMov(dY, dX, true)
		f.a.FDiv(dY, dT, true)
		f.a.FAdd(dY, dT, true)
		f.a.FMul(dY, dHalf, true)
		f.a.FMov(dT, dY, true)
		emitDone(f.a.JmpPlaceholder())

		f.a.PatchRel32(slow1, f.a.Len())
		f.a.PatchRel32(slow2, f.a.Len())
	}

	// Exact K-step fixed-point-checked loop:
	// On exit (both fixed-point and count==0): dY == y_{K-1}, dT == y_K.
	f.a.MovImm32(cnt, int32(steps))
	loop := f.a.Len()
	f.a.FMov(dT, dX, true)
	f.a.FDiv(dT, dY, true)
	f.a.FAdd(dT, dY, true)
	f.a.FMul(dT, dHalf, true)
	f.a.MovXmmToGpr(rX, dY, true)
	f.a.MovXmmToGpr(rY, dT, true)
	f.a.Cmp64(rX, rY)
	emitDone(f.a.JccPlaceholder(condE))
	f.a.AluRI(5, cnt, 1, false)
	emitDone(f.a.JccPlaceholder(condE))
	f.a.FMov(dY, dT, true)
	f.a.PatchRel32(f.a.JmpPlaceholder(), loop)

	donePC := f.a.Len()
	for i := 0; i < nDone; i++ {
		f.a.PatchRel32(donePatches[i], donePC)
	}

	// Publish local Y = dY (y_{K-1}).
	if prY, _, pinY := f.pinReg(yLocal); pinY {
		if prY != dY {
			f.a.FMov(prY, dY, true)
		}
		f.markLocalDirty(yLocal)
	} else {
		f.a.FStoreDisp(RSP, f.localAddr(yLocal), dY, true)
		f.locals[yLocal].state = lsMem
	}

	f.fpinned = oldFPinned
	f.releaseF(dY)
	if dXOwned {
		f.releaseF(dX)
	}
	if dHalfOwned {
		f.releaseF(dHalf)
	}
	f.pushFReg(dT, mtF64)

	*r = endScan
	f.stats.peep("f64-newton-sqrt-fold")
	return true
}
