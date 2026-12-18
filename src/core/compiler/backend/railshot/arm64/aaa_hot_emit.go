// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

// condenseConvert lowers the integer width conversions (wrap / sign- & zero-
// extend). Each reads the source register and writes the converted value; the
// source register can be reused when there is no target hint.
func (f *fn) condenseConvert(node *elem, dest Reg) Reg {
	arg0 := f.s.arg0(node)
	// wrap_i64(shr_s(extend32_s(extend_i32_{s,u}(x)), 32)) is the
	// sign bit of x expanded across an i32. Select that directly with one
	// 32-bit ASR instead of emitting two extensions, a 64-bit shift and a wrap.
	if source := f.signMaskWrapSource(node); source != nil {
		src, owned := f.materializeRead(source)
		result := dest
		if result == regNone {
			if owned {
				result = src
			} else {
				result = f.allocReg(maskOf(src))
			}
		}
		f.shiftImmFrom(shASR, result, src, 31, false)
		if owned && result != src {
			f.release(src)
		}
		f.stats.peep("sign-mask-wrap")
		f.consumeBlockBelow(node)
		f.occupy(node, result)
		return result
	}
	// i32.wrap_i64(i64.extend_i32_{s,u}(x)) is exactly x's low 32 bits. Keep the
	// i32 carrier canonical with a W-register move, but skip the otherwise useless
	// sign/zero extension. This occurs frequently in code that widens only for an
	// intermediate ABI or arithmetic operation before returning to i32.
	roundTrip := node.deferredOp() == opWrap && arg0.elemKind() == ekDeferred &&
		(arg0.deferredOp() == opZExt32 || arg0.deferredOp() == opSExt32)
	if roundTrip {
		src := f.materialize(f.s.arg0(arg0))
		result := src
		if dest != regNone {
			result = dest
		}
		f.a.MovReg32(result, src)
		if result != src {
			f.release(src)
		}
		f.stats.peep("extend-wrap-elim")
		f.consumeBlockBelow(node)
		f.occupy(node, result)
		return result
	}

	// A narrow sign extension reads only the low byte or halfword. Use a
	// W-register instruction for a wrapped result and skip any preceding
	// i32-to-i64 extension, which cannot change those input bits.
	op := node.deferredOp()
	if op == opWrap && arg0.isDeferred() && (arg0.deferredOp() == opSExt8 || arg0.deferredOp() == opSExt16) {
		op, arg0 = arg0.deferredOp(), f.s.arg0(arg0)
		f.stats.peep("narrow-extend-wrap")
	}
	if (op == opSExt8 || op == opSExt16) && arg0.isDeferred() &&
		(arg0.deferredOp() == opZExt32 || arg0.deferredOp() == opSExt32) {
		arg0 = f.s.arg0(arg0)
		f.stats.peep("narrow-extend-source")
	}

	// Redundant zero-extend elimination: i64.extend_i32_u of a value already in
	// clean zero-upper form (an i32 produced by a 32-bit instruction, which zeroes
	// the upper 32 bits on AArch64) is a no-op. The semantic fact survives bounded
	// Valent materialization and spills, but local/global reads and signed loads
	// begin unknown and therefore cannot trigger this consumer.
	cleanZExt := node.deferredOp() == opZExt32 && arg0.st.valueFacts().has(factUpper32Zero)
	src, srcOwned := regNone, true
	if f.opt(optConvertRead) {
		src, srcOwned = f.materializeRead(arg0)
	} else {
		src = f.materialize(arg0)
	}
	result := src
	if dest != regNone {
		result = dest
	} else if !srcOwned {
		result = f.allocReg(maskOf(src))
	}
	if !srcOwned {
		f.stats.peep("convert-read")
	}
	switch op {
	case opZExt32:
		if cleanZExt && result == src {
			f.stats.peep("ext-elim") // upper 32 already zero; the mov would be a no-op
			break
		}
		f.a.MovReg32(result, src) // 32-bit MOV (ORR Wd,WZR,Wm) zero-extends into the X register
	case opWrap:
		f.a.MovReg32(result, src)
	case opSExt32:
		f.a.Sxtw(result, src) // SBFM Xd,Xn,#0,#31 — sign-extend 32→64
	case opSExt8:
		if buildfeatures.SignExtensionOps != 0 {
			// The encoder selects W (32-bit) when the width flag is true.
			f.a.Sxtb(result, src, !node.st.typ.is64())
		}
	case opSExt16:
		if buildfeatures.SignExtensionOps != 0 {
			f.a.Sxth(result, src, !node.st.typ.is64())
		}
	}
	if srcOwned && result != src {
		f.release(src)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

func (f *fn) signMaskWrapSource(node *elem) *elem {
	if node.deferredOp() != opWrap || node.st.typ != mtI32 {
		return nil
	}
	shift := f.s.arg0(node)
	if !shift.isDeferred() || shift.deferredOp() != opShrS || shift.st.typ != mtI64 {
		return nil
	}
	count := f.s.arg1(shift)
	if count.elemKind() != ekValue || count.st.kind != stConst || uint64(count.st.cval)&63 != 32 {
		return nil
	}
	extended := f.s.arg0(shift)
	if !extended.isDeferred() || extended.deferredOp() != opSExt32 || extended.st.typ != mtI64 {
		return nil
	}
	source := f.s.arg0(extended)
	if source.st.typ == mtI64 && source.isDeferred() &&
		(source.deferredOp() == opSExt32 || source.deferredOp() == opZExt32) {
		source = f.s.arg0(source)
	}
	if source.st.typ != mtI32 {
		return nil
	}
	return source
}

// leaScaled lowers x86's `lea dst,[base + idx<<scale + disp]` to AArch64 arithmetic:
// ADD dst, base, idx, LSL #scale (the add-shifted-register form), then fold the
// displacement. There is no arm64 LEA instruction; this is its faithful expansion.
func (f *fn) leaScaled(dst, base, idx Reg, scale uint8, disp int32, w bool) {
	// The backend helpers use w==true for 64-bit operations; the encoder's
	// AddShifted flag selects the 32-bit W-form when true.
	f.a.AddShifted(dst, base, idx, scale, !w) // ADD dst, base, idx, LSL #scale
	if disp != 0 {
		f.addDisp(dst, dst, disp, w)
	}
}

// shiftVar emits a variable-count shift/rotate via LSLV/LSRV/ASRV/RORV. rotl has
// no arm64 ROL: rotl(x,n) = rorv(x, -n) — RORV reduces its count mod width, and
// -n mod width is the left-rotate amount. The negation uses the backend scratch X16.
func (f *fn) shiftVar(k shiftKind, dst, cnt Reg, w bool) {
	switch k {
	case shLSL:
		f.lslv(dst, dst, cnt, w)
	case shLSR:
		f.lsrv(dst, dst, cnt, w)
	case shASR:
		f.asrv(dst, dst, cnt, w)
	case shROR:
		f.rorv(dst, dst, cnt, w)
	case shROL:
		if w {
			f.a.Sub64(X16, ZR, cnt)
		} else {
			f.a.Sub32(X16, ZR, cnt)
		}
		f.rorv(dst, dst, X16, w)
	}
}

func (f *fn) lslv(d, n, m Reg, w bool) {
	if w {
		f.a.Lslv64(d, n, m)
	} else {
		f.a.Lslv32(d, n, m)
	}
}

func (f *fn) lsrv(d, n, m Reg, w bool) {
	if w {
		f.a.Lsrv64(d, n, m)
	} else {
		f.a.Lsrv32(d, n, m)
	}
}

func (f *fn) rorv(d, n, m Reg, w bool) {
	if w {
		f.a.Rorv64(d, n, m)
	} else {
		f.a.Rorv32(d, n, m)
	}
}

// condenseCompare lowers the relational ops and eqz to a CMP (or CMN for a
// negative immediate) + Cset, producing a 0/1 i32 result. (Fusing compares
// directly into branches is a later optimization; Phase 1 materializes the
// boolean.) AArch64 has no memory operands, so a slot/local-ref/mem-ref right
// operand is loaded into a register and compared register-register.
func (f *fn) condenseCompare(node *elem, dest Reg) Reg {
	if cc, ok := f.tryMaskedEqzToFlags(node); ok {
		result := dest
		if result == regNone {
			result = f.allocReg(0)
		}
		f.stats.peep("compare-setcc")
		f.a.Cset32(result, cc)
		f.occupy(node, result)
		node.st.typ = mtI32
		return result
	}
	w := node.st.typ.is64()
	left := f.s.arg0(node)
	right := f.s.arg1(node)

	// cmp reads the left comparand read-only, so a borrowed pinned-local/global
	// register can feed the compare in place — no copy — provided nothing between
	// the read and the compare writes it. That holds for eqz and every concrete
	// integer right operand supported below: constants and frame values load into a
	// fresh temporary, while register values emit no setup. Keep the copy when the
	// right operand is a deferred expression: condensing it can overwrite the local
	// after the left local.get captured its old value. When L is borrowed, the
	// trailing cset must not clobber it, so the boolean lands in a separate register
	// (dest or a fresh temp) instead of reusing L.
	inPlaceOK := node.deferredOp() == opEqz
	if right != nil && right.elemKind() == ekValue {
		switch right.st.kind {
		case stConst, stReg, stSlot, stFPSpill, stLocalRef, stLocalReg, stGlobReg, stMemRef:
			inPlaceOK = true
		}
	}
	var L Reg
	ownL := true
	if inPlaceOK {
		L, ownL = f.materializeRead(left)
		if !ownL {
			f.stats.peep("borrowed-compare-read")
		}
	} else {
		L = f.materialize(left)
	}
	f.pinned = f.pinned.add(L)

	var cc Cond
	if node.deferredOp() == opEqz {
		cc = condE
		f.cmpImm(L, 0, w) // SUBS XZR, L, #0
	} else {
		cc = condOf(node.deferredOp())
		if right.isDeferred() {
			// condense rewrites the existing operand node in place.
			f.condense(right, regNone)
		}
		if regallocCheckEnabled {
			f.checkUse(right)
		}
		switch right.st.kind {
		case stConst:
			f.cmpConst(L, right.st, w)
		case stReg:
			f.cmpRR(L, right.st.reg, w)
			f.release(right.st.reg)
		case stLocalReg, stGlobReg:
			f.cmpRR(L, right.st.reg, w) // pinned local/global; never release
		case stFPSpill:
			vr := right.st.reg
			t := f.allocReg(maskOf(L))
			f.a.FmovToGpr(t, vr, right.st.typ == mtI64)
			f.fregUser[vr] = nilNodeID
			if regallocCheckEnabled {
				f.checkOccupy(right, t, false)
			}
			f.cmpRR(L, t, w)
			f.release(t)
		case stSlot:
			t := f.allocReg(maskOf(L))
			f.ld64(t, SP, f.spillOff(right.st.slotIndex()))
			if regallocCheckEnabled {
				f.checkOccupy(right, t, false)
			}
			f.cmpRR(L, t, w)
			f.release(t)
		case stLocalRef:
			t := f.allocReg(maskOf(L))
			f.ld64(t, SP, f.localOff(right.st.index()))
			if regallocCheckEnabled {
				f.checkOccupy(right, t, false)
			}
			f.cmpRR(L, t, w)
			f.release(t)
		case stMemRef:
			// arm64: a deferred load is never foldable into a CMP (memRefFoldable is
			// always false), so materialize it and compare register-register. A load
			// whose address borrows a pinned local must use a fresh destination and
			// must not release the local's register.
			r := f.memRefValue(right)
			f.cmpRR(L, r, w)
			f.release(r)
			f.releaseMemRef(right.st)
		}
	}
	f.pinned = f.pinned.remove(L)

	// Choose the register the cset boolean lands in. If we own L (a scratch temp),
	// reuse it in place. If L is a borrowed pinned register, it must survive, so the
	// result goes to dest or a fresh temp (never L).
	var result Reg
	switch {
	case dest != regNone:
		result = dest
		if ownL && dest != L {
			f.release(L)
		}
	case ownL:
		result = L
	default:
		result = f.allocReg(maskOf(L)) // borrowed L: fresh reg, guaranteed != L
	}
	// A compare materialized to a 0/1 boolean instead of fused into a branch —
	// the stFlags opportunity (no-ir-plan P3). Counting it quantifies how much a
	// flags-resident compare result would save before building it.
	f.stats.peep("compare-setcc")
	f.a.Cset32(result, cc) // relational result is a 0/1 i32
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.st.typ = mtI32 // relational result is always i32
	return result
}

// condenseUnary lowers clz/ctz/popcnt (CLZ; RBIT+CLZ; NEON popcount).
func (f *fn) condenseUnary(node *elem, dest Reg) Reg {
	w := node.st.typ.is64()
	// clz/ctz/popcnt read their source read-only, so a register-resident source
	// (a pinned local or owned temp) can feed the op directly — no copy.
	arg := f.s.arg0(node)
	if node.deferredOp() == opPopcnt && arg.isDeferred() &&
		(arg.deferredOp() == opRotl || arg.deferredOp() == opRotr) {
		if source, _, _, ok := constShiftOperand(f.s, arg, node.st.typ); ok {
			// Rotation only permutes bits, so it cannot change population count.
			// The constant count is pure; consume the whole original tree below
			// after reading the unrotated value normally.
			arg = source
			f.stats.peep("popcount-rotate-elide")
		}
	}
	var src Reg
	srcOwned := true
	if arg.elemKind() == ekValue && (arg.st.kind == stLocalReg || arg.st.kind == stGlobReg) {
		src, srcOwned = arg.st.reg, false // pinned local/global: read directly, never release
	} else {
		src = f.materialize(arg)
	}

	result := dest
	if result == regNone {
		if srcOwned {
			result = src // reuse the owned temp in place
		} else {
			result = f.allocReg(0)
		}
	}
	switch node.deferredOp() {
	case opClz:
		f.a.Clz(result, src, !w)
	case opCtz:
		// AArch64 has no CTZ: reverse the bits, then count leading zeros.
		f.a.Rbit(result, src, !w)
		f.a.Clz(result, result, !w)
	case opPopcnt:
		// AArch64 base has no scalar POPCNT. Use a normal V-register scratch so
		// mixed int/float code observes the same spill/avoid rules as scalar FP.
		vPop := f.allocFReg(0)
		f.a.FmovFromGpr(vPop, src, w) // fmov d/s, x/w
		f.a.Cnt8b(vPop, vPop)         // per-byte popcount
		f.a.Addv8b(vPop, vPop)        // horizontal sum of the byte lanes
		f.a.FmovToGpr(result, vPop, false)
		f.releaseF(vPop)
	}
	if srcOwned && result != src {
		f.release(src)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

// condenseDivRem lowers div_s/div_u/rem_s/rem_u using AArch64's orthogonal
// SDIV/UDIV (any registers, no RDX:RAX pair, no Cdq sign-extend) and MSUB for the
// remainder (rem = dividend - quot*divisor), with the two wasm-mandated integer
// division traps: divide-by-zero (all four ops) and the signed INT_MIN/-1 overflow
// (div_s only; rem_s must instead yield 0 without faulting). Because there are no
// fixed division registers, x86's spill-RAX/spill-RDX/pin/Cdq dance disappears —
// three ordinary registers (dividend, divisor, result) suffice.
func (f *fn) condenseDivRem(node *elem, dest Reg) Reg {
	if f.opt(optBorrowedDivRem) && f.canBorrowDivRemOperands(node) {
		return f.condenseBorrowedDivRem(node, dest)
	}
	w := node.st.typ.is64()
	signed := node.deferredOp() == opDivS || node.deferredOp() == opRemS
	wantRem := node.deferredOp() == opRemS || node.deferredOp() == opRemU
	left := f.s.arg0(node)
	right := f.s.arg1(node)

	// Constant divisor: strength-reduce to shifts / multiply-high, avoiding the divide.
	if right.elemKind() == ekValue && right.st.kind == stConst {
		if r, ok := f.tryDivByConst(node, dest, right.st.cval); ok {
			return r
		}
	}

	// Divisor and dividend into ordinary registers (SDIV/UDIV read both without
	// clobbering either).
	divisor := f.materialize(right)
	f.pinned = f.pinned.add(divisor)
	dividend := f.allocReg(maskOf(divisor))
	f.pinned = f.pinned.add(dividend)
	f.condenseInto(left, dividend)

	// Divide-by-zero trap for every division op.
	if f.inlineTailLoopFrame != 0 && right.st.valueFacts().has(factNonZero) {
		f.stats.peep("inline-divisor-known-nonzero")
	} else {
		f.trapIfZero(divisor, w, true, trapDivZero)
	}

	// The result register: honor the caller hint when it is free of the operand
	// registers, else a fresh temp (the remainder path also needs a scratch quotient
	// distinct from result).
	result := dest
	if result == regNone || result == divisor || result == dividend {
		result = f.allocReg(maskOf(divisor, dividend))
	}

	switch {
	case signed && !wantRem: // div_s: INT_MIN / -1 would fault — trap it as overflow
		f.cmpImmS(divisor, -1, w) // cmp divisor, -1
		noOvf := f.a.Bcond(condNE)
		f.cmpIntMin(dividend, w) // cmp dividend, INT_MIN
		f.trapIf(condE, trapDivOverflow)
		f.patchBranch19(noOvf, f.a.Len())
		f.sdiv(result, dividend, divisor, w)
	case signed: // rem_s: x % -1 == 0, computed directly to avoid the INT_MIN/-1 fault
		f.cmpImmS(divisor, -1, w) // cmp divisor, -1
		notM1 := f.a.Bcond(condNE)
		f.a.MovImm64(result, 0) // remainder is 0
		done := f.a.Branch()
		f.patchBranch19(notM1, f.a.Len())
		q := f.allocReg(maskOf(divisor, dividend, result))
		f.sdiv(q, dividend, divisor, w)
		f.msub(result, q, divisor, dividend, w) // rem = dividend - q*divisor
		f.release(q)
		f.patchBranch26(done, f.a.Len())
	case !wantRem: // div_u
		f.udiv(result, dividend, divisor, w)
	default: // rem_u
		q := f.allocReg(maskOf(divisor, dividend, result))
		f.udiv(q, dividend, divisor, w)
		f.msub(result, q, divisor, dividend, w) // rem = dividend - q*divisor
		f.release(q)
	}

	f.pinned = f.pinned.remove(divisor)
	f.pinned = f.pinned.remove(dividend)
	f.release(divisor)
	f.release(dividend)

	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

func (f *fn) udiv(d, n, m Reg, w bool) {
	if w {
		f.a.Udiv64(d, n, m)
	} else {
		f.a.Udiv32(d, n, m)
	}
}

// madd emits `d = ra + n*m` (MADD), the fused multiply-add.
func (f *fn) madd(d, n, m, ra Reg, w bool) {
	if w {
		f.a.Madd64(d, n, m, ra)
	} else {
		f.a.Madd32(d, n, m, ra)
	}
}

// pureMulAddOperand bounds nested fusion to scalar arithmetic without effects.
// Value loads use the existing materialization path; division is excluded.
func pureMulAddOperand(s *stack, e *elem, budget int) bool {
	if e == nil || budget <= 0 {
		return false
	}
	if e.elemKind() == ekValue {
		return (e.st.typ == mtI32 || e.st.typ == mtI64) && e.st.kind != stFuncRef
	}
	if !e.isDeferred() {
		return false
	}
	switch e.deferredOp() {
	case opAdd, opSub, opMul, opAnd, opOr, opXor, opShl, opShrS, opShrU:
		return pureMulAddOperand(s, s.arg0(e), budget-1) && pureMulAddOperand(s, s.arg1(e), budget-1)
	}
	return false
}

// Fused consumers must honor the immutable constant leases selected for their
// loop, just as ordinary arithmetic does. These operands are read-only.
func (f *fn) mulAddReadOperand(e *elem) (Reg, bool) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}
	if e.elemKind() == ekValue && e.st.kind == stConst {
		st := e.st
		if st.typ == mtI32 {
			st.cval = int64(int32(st.cval))
		}
		reg, owned := f.intConstReadReg(st, f.pinned)
		if !owned {
			f.stats.peep("mul-add-cached-constant")
		}
		return reg, owned
	}
	return f.materializeRead(e)
}
