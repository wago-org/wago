// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"os"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var newtonSqrtFoldEnabled = os.Getenv("WAGO_ARM64_NO_NEWTON_SQRT") != "1"

const (
	f64HalfBits uint64 = 0x3fe0000000000000 // +0.5
	f64HalfImm8 uint8  = 0x60               // ARM64 VFPExpandImm(0x60) == +0.5
)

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
//   - Fast path (when K >= 23, x ∈ [2^-28, 2^28], and |exp(y_0) - floor((exp(x)+1023)/2)| <= 14):
//     In IEEE-754 binary64 round-to-nearest-even, g(y) = fl((fl(x/y) + y) * 0.5) has
//     a unique fixed point equal to g(fl(sqrt(x))) with no 2-cycles, and starting from
//     any such y_0 reaches that fixed point in at most 21 iterations (<= K-1).
//     Therefore y_{K-1} == y_K == g(FSQRT(x)) bit-for-bit.
//   - General fallback (all other inputs, including 0, negative, subnormal, Inf, NaN,
//     extreme exponents, or K < 23): executes the exact K-step recurrence in a compact
//     loop, stopping early only when the 64-bit IEEE-754 representation of y_j equals
//     y_{j-1} identically (a true fixed point where all remaining steps are no-ops).
func (f *fn) tryFoldNewtonSqrt(r *wasm.Reader, yLocal int) bool {
	if !newtonSqrtFoldEnabled || f.unreachable || yLocal < 0 || yLocal >= f.nLocals || f.localType[yLocal] != mtF64 {
		return false
	}
	rawY := uint32(yLocal - f.localBase)

	// Scan step 1: 0x20 rawX, 0x20 rawY, 0xa3, 0xa0, 0x44 <0.5>, 0xa2.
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

	// Ensure enough free scratch registers without spilling live values.
	oldPinned, oldFPinned := f.pinned, f.fpinned
	cnt := f.allocRegOrNone(0)
	if cnt == regNone {
		return false
	}
	f.pinned = f.pinned.add(cnt)
	defer func() {
		f.pinned = oldPinned
		f.release(cnt)
	}()

	prX, _, pinX := f.pinReg(xLocal)
	halfConst, hasHalfConst := f.floatConstReg(storage{kind: stConst, typ: mtF64, cval: int64(f64HalfBits)})

	needFP := 2 // dY, dT
	if !pinX {
		needFP++
	}
	if !hasHalfConst {
		needFP++
	}
	availFP := 0
	blocked := f.blockedFRegs(0)
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			availFP++
		}
	}
	if availFP < needFP {
		return false
	}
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
		f.a.FmovReg(dY, srcY, true)
		if ownedY {
			f.releaseF(srcY)
		}
	}
	f.fpinned = f.fpinned.add(dY)

	// Preserve any older stack references to yLocal before overwriting it.
	f.invalidateLocalWriteFacts(yLocal)
	f.setFactsForLocal(yLocal, 0)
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
			f.a.FmovFromGpr(dX, a64.ZR, true)
		} else {
			f.a.LdrD(dX, SP, f.localOff(xLocal))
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
		f.a.FmovImm(dHalf, f64HalfImm8, true)
	}

	var donePatches [4]int
	nDone := 0
	emitDone := func(p int) {
		donePatches[nDone] = p
		nDone++
	}

	if steps >= 23 {
		// Fast path: check x ∈ [2^-28, 2^28] (biased exp in [995, 1051], sign == 0)
		// and |exp(y_0) - ((exp(x)+1023)>>1)| <= 14 (which also proves sign(y_0) == 0
		// and finite positive normal y_0).
		f.a.FmovToGpr(X16, dX, true)
		f.a.FmovToGpr(X17, dY, true)
		f.a.LsrImm(X16, X16, 52, false)
		f.a.LsrImm(X17, X17, 52, false)
		f.a.SubImm32(cnt, X16, 995)
		f.cmpImm(cnt, 56, false)
		slow1 := f.a.Bcond(condA)

		f.a.AddImm32(cnt, X16, 1023)
		f.a.LsrImm32(cnt, cnt, 1)
		f.a.Sub32(cnt, X17, cnt)
		f.a.AddImm32(cnt, cnt, 14)
		f.cmpImm(cnt, 28, false)
		slow2 := f.a.Bcond(condA)

		// Exact fixed point: g(FSQRT(x)) == y_{K-1} == y_K.
		f.a.Fsqrt(dT, dX, true)
		f.a.Fdiv(dY, dX, dT, true)
		f.a.Fadd(dY, dT, dY, true)
		f.a.Fmul(dT, dY, dHalf, true)
		f.a.FmovReg(dY, dT, true)
		emitDone(f.a.Branch())

		f.patchBranch19(slow1, f.a.Len())
		f.patchBranch19(slow2, f.a.Len())
	}

	// Exact K-step fixed-point-checked loop:
	// On exit (both fixed-point and count==0): dY == y_{K-1}, dT == y_K.
	f.a.MovImm32(cnt, int32(steps))
	loop := f.a.Len()
	f.a.Fdiv(dT, dX, dY, true)
	f.a.Fadd(dT, dY, dT, true)
	f.a.Fmul(dT, dT, dHalf, true)
	f.a.FmovToGpr(X16, dY, true)
	f.a.FmovToGpr(X17, dT, true)
	f.cmpRR(X16, X17, true)
	emitDone(f.a.Bcond(condE))
	f.a.SubsImm32(cnt, cnt, 1)
	emitDone(f.a.Bcond(condE))
	f.a.FmovReg(dY, dT, true)
	f.patchBranch26(f.a.Branch(), loop)

	donePC := f.a.Len()
	for i := 0; i < nDone; i++ {
		if i == 0 && steps >= 23 {
			f.patchBranch26(donePatches[i], donePC)
		} else {
			f.patchBranch19(donePatches[i], donePC)
		}
	}

	// Publish local Y = dY (y_{K-1}).
	if prY, _, pinY := f.pinReg(yLocal); pinY {
		if prY != dY {
			f.a.FmovReg(prY, dY, true)
		}
		f.markLocalDirty(yLocal)
	} else {
		f.a.StrD(SP, f.localOff(yLocal), dY)
		f.locals[yLocal].state = lsMem
	}

	// Release temps and push dT (y_K) as the new top-of-stack value.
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
