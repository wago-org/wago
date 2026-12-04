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

// condense emits the deferred node's value into a register. dest is a target
// register the result must land in (target hint, e.g. a local's register) or
// regNone to pick a fresh one. Returns the register now holding the value and
// converts `node` into that value on the stack (its operands are consumed).
func (f *fn) condense(node *elem, dest Reg) Reg {
	if regallocCheckEnabled {
		f.checkInputs(node)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(node)
		defer f.switchProfileOrigin(previous)
	}
	f.stats.addCondense()
	switch {
	case isBinALU(node.deferredOp()):
		return f.condenseBinary(node, dest)
	case isShift(node.deferredOp()):
		return f.condenseShift(node, dest)
	case isFloatCompare(node.deferredOp()):
		return f.condenseFloatCompare(node, dest)
	case isCompare(node.deferredOp()) || node.deferredOp() == opEqz:
		return f.condenseCompare(node, dest)
	case isUnary(node.deferredOp()):
		return f.condenseUnary(node, dest)
	case isConvert(node.deferredOp()):
		return f.condenseConvert(node, dest)
	case isDivRem(node.deferredOp()):
		return f.condenseDivRem(node, dest)
	}
	panic("arm64: unsupported deferred op")
}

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

// condenseBinary handles the straight two-operand ALU ops (add/sub/and/or/xor)
// and mul: compute the left operand into dest, then fold the right operand in
// place (const→imm, memory→register load, reg→reg). AArch64 is three-operand, so
// the in-place accumulate is `op Rd,Rn,Rm` with Rd==Rn==dest.
func (f *fn) condenseBinary(node *elem, dest Reg) Reg {
	if node.deferredOp() == opAnd {
		if r := f.tryCompareAndChain(node, dest); r != regNone {
			return r
		}
	}
	if r := f.tryLinearIntegerTree(node, dest); r != regNone {
		return r
	}
	if node.deferredOp() == opAnd {
		if r := f.tryBitfieldPair(node, dest); r != regNone {
			return r
		}
	}
	w := node.st.typ.is64()
	left := f.s.arg0(node)
	right := f.s.arg1(node)
	if node.deferredOp() == opAdd {
		if r := f.tryIncrementIfZero(node, left, right, dest); r != regNone {
			return r
		}
		if r := f.tryUnsignedDivRemSum(node, left, right, dest); r != regNone {
			return r
		}
	}

	// Commutative reassociation (selectInstr): if the left operand is a constant
	// but the right is not, swap so the constant folds as an immediate rather than
	// being loaded into dest.
	if node.deferredOp().commutative() &&
		left.elemKind() == ekValue && left.st.kind == stConst &&
		!(right.elemKind() == ekValue && right.st.kind == stConst) {
		left, right = right, left
	}

	if r := f.tryInvertedLogical(node, left, right, dest); r != regNone {
		return r
	}

	// MADD/MSUB fusion: add(c, a*b) → MADD (c + a*b), sub(c, a*b) → MSUB (c - a*b)
	// in one instruction when the multiply operands have a safe bounded cover.
	// A constant 1+2^k product can instead use a shifted ADD and an ADD/SUB.
	// Checked before the LEA/local-sink forms so a*b±c never splits into MUL + ADD.
	if node.deferredOp() == opAdd || node.deferredOp() == opSub {
		if r := f.tryMulAddFuse(node, dest, w); r != regNone {
			return r
		}
	}

	// Prefer the exact extended-register cover before the generic three-operand
	// local sink. Both accept a borrowed destination source, but UXTW folds the
	// conversion too and therefore emits one instruction instead of two.
	if node.deferredOp() == opAdd {
		if r := f.trySignedExtendAdd(node, left, right, dest); r != regNone {
			return r
		}
		if r := f.tryUxtwAdd(node, left, right, dest); r != regNone {
			return r
		}
	}

	// AArch64's integer ALU is genuinely three-operand.  When local.set gives
	// us a destination register and the left input is a borrowed pinned
	// local/global, use it as Rn directly instead of first copying it into Rd:
	//
	//   local.set $a (i32.add (local.get $b) (local.get $c))
	//
	// becomes ADD Wa, Wb, Wc rather than MOV Wa,Wb; ADD Wa,Wa,Wc.  This is the
	// lifetime-aware optimization that fits Railshot's direct compiler: the
	// source stays borrowed until this one instruction and
	// the destination's local lifetime begins immediately afterwards.  Restrict
	// it to concrete RHS values so we never change deferred evaluation order or
	// register-pressure behavior.
	if f.opt(optThreeOpSink) && dest != regNone && left.elemKind() == ekValue &&
		(left.st.kind == stLocalReg || left.st.kind == stGlobReg) &&
		(right.elemKind() == ekValue || (right.isDeferred() && (isUnary(right.deferredOp()) || isConvert(right.deferredOp())))) {
		if f.tryThreeOperandLocalSink(node, dest, left, right, w) {
			return dest
		}
	}

	// Scaled-index fusion: add(x, shl(y, k∈1..3)) → `ADD dest, x, y, LSL #k` (the
	// add-shifted-register form) — one instruction replacing shl+add. The common
	// AssemblyScript array-address shape (`base + (i << log2size)`).
	if node.deferredOp() == opAdd {
		if r := f.tryLeaScaledAdd(node, left, right, dest); r != regNone {
			return r
		}
	}

	// AArch64 arithmetic and logical register operations can shift their right
	// operand as part of the same instruction. This is a general tree cover for
	// `x op (y shift constant)`: it removes the separate shift without matching
	// any producer, constant mask, or workload-specific sequence. Keeping the
	// shifted subtree on the right preserves the ordinary condense path's
	// right-before-left realization order for deferred operands and therefore its
	// trap and register-pressure behavior.
	if r := f.tryShiftedRegisterALU(node, left, right, dest); r != regNone {
		return r
	}

	// Fold constant 1 +/- 2^k products into one shifted ADD/SUB. The
	// multiplier sits on the right after the commutative swap above.
	if node.deferredOp() == opMul {
		if r := f.tryLeaMul(node, left, right, dest); r != regNone {
			return r
		}
		if r := f.tryRegisterMultiply(node, left, right, dest); r != regNone {
			return r
		}
	}

	// AArch64 can preserve an old local value used as the RHS while computing a
	// new LHS, then write the final three-register result straight back into that
	// same local:
	//
	//     x = complex(y) | x    =>    ...complex into t; ORR x,t,x
	//
	// The old path parked x in a spill slot because condenseInto(left, x) would
	// overwrite it. Protecting x from allocation while the LHS condenses avoids
	// both the store and reload without a scratch copy. This shape is pervasive in
	// the unrolled BLAKE compression round.
	if f.opt(optOldDestRHSSink) && dest != regNone && right.elemKind() == ekValue &&
		(right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg) &&
		right.st.reg == dest {
		f.pinned = f.pinned.add(dest)
		lr, owned := f.materializeRead(left)
		f.pinned = f.pinned.remove(dest)
		f.aluRR3(node.deferredOp(), dest, lr, dest, w)
		if owned && lr != dest {
			f.release(lr)
		}
		f.stats.peep("old-dest-rhs-sink")
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		return dest
	}

	// Materialize the RHS into a safe, foldable operand BEFORE the LHS overwrites
	// dest: condense a deferred RHS to a fresh register, and copy a register RHS
	// out if it aliases dest.
	rightReleaseAfter := regNone
	pinnedRight := regNone
	if right.isDeferred() {
		rr := f.condense(right, regNone)
		// Computing the LHS next can clobber the just-condensed RHS register when it
		// writes into `dest` (a RHS that landed in dest is lost). Unlike x86, AArch64
		// has NO fixed-register ALU ops (mul/div/shift are all orthogonal), so there
		// is no RAX/RDX/RCX hard-target hazard to guard against — only the dest-alias
		// hazard remains. Relocate the RHS to a scratch clear of dest and pin it
		// across the LHS.
		if dest != regNone && rr == dest {
			avoid := maskOf(dest)
			if safe := f.allocRegOrNone(avoid); safe != regNone {
				f.a.MovReg64(safe, rr)
				f.release(rr)
				rr = safe
				f.pinned = f.pinned.add(rr)
				pinnedRight = rr
				replacement := elem{st: storage{kind: stReg, typ: node.st.typ, reg: rr}}
				replacement.setElemKind(ekValue)
				right = &replacement
				rightReleaseAfter = rr
			} else {
				// Nested hazards can exhaust the hazard-free registers (each level
				// pins one relocated RHS). Park this RHS in a tracked spill slot
				// instead — applyALU reloads it. `right` is the on-stack condensed
				// node, so the slot stays visible to the allocator until
				// consumeBlockBelow erases it.
				f.spill(right)
			}
		}
		// Otherwise leave `right` as the condensed on-stack node (do NOT detach into
		// a {stReg: rr} copy): computing the LHS can spill it under register pressure
		// — reached most readily via a load's inline bounds check (explicit mode),
		// whose allocReg reclaims rr — and applyALU then reloads it from its spill
		// slot. A detached copy would instead read rr after the spill freed and reused
		// it, silently reading a clobbered register (the inflate/flush_block
		// explicit-mode miscompile: the i64 bit-buffer OR). The on-stack node tracks
		// the spill; consumeBlockBelow erases it and applyALU releases its register.
		// Mirrors the spill-fallback in the relocate branch above.
	} else if right.st.kind == stMemRef && dest != regNone && right.st.reg == dest {
		if right.st.memBorrow() < 0 {
			// Keep the loaded RHS in dest and use the three-register form so the
			// LHS cannot overwrite it. This needs no relocation register or spill.
			f.materialize(right)
			f.pinned = f.pinned.add(dest)
			lr, owned := f.materializeRead(left)
			f.pinned = f.pinned.remove(dest)
			f.aluRR3(node.deferredOp(), dest, lr, dest, w)
			if owned && lr != dest {
				f.release(lr)
			}
			f.stats.peep("memref-dest-alias")
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			return dest
		}

		// A borrowed address loads into a different, allocator-tracked register.
		f.materialize(right)
		f.stats.peep("memref-dest-alias")
	} else if (right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg) && dest != regNone && right.st.reg == dest {
		// In-place self-update (e.g. `x = (a<<b) | x`): the old RHS lives in dest,
		// which computing the LHS will overwrite. Spill it to a slot so applyALU
		// reloads it from memory. Copying it into a scratch register and computing the
		// LHS through that scratch instead risks the scratch being reused under
		// register pressure (an unpinned copy → the guard-page miscompile), while
		// pinning the copy perturbs the allocator's register choices for unrelated
		// values (a two-consumer value desynced → a quicksort miscompile). Spilling
		// touches no register, so it is safe on both counts. (The inflate/flush_block
		// guard-page miscompile: `L11 = (…) | L11`.)
		f.spill(right)
	}

	// The existing three-operand constant cover can also produce a fresh
	// result. The left pin remains borrowed while the cover selects an
	// immediate encoding or materializes the constant in a separate register.
	if f.opt(optThreeOpSink) && dest == regNone && left.elemKind() == ekValue &&
		(left.st.kind == stLocalReg || left.st.kind == stGlobReg) && right.elemKind() == ekValue && right.st.kind == stConst {
		dest = f.allocReg(maskOf(left.st.reg))
		if node.deferredOp() == opAdd && leaRightOK(right) {
			// Preserve addDisp's ordinary shifted-immediate policy as well as
			// its independent source register.
			f.emitLeaAdd(dest, left.st.reg, right, w)
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
		} else if !f.tryThreeOperandLocalSink(node, dest, left, right, w) {
			panic("arm64: concrete constant result proof mismatch")
		}
		f.stats.peep("borrowed-immediate-result")
		return dest
	}

	// A newly produced result can also read a borrowed pin directly. The RHS
	// has already been realized in the ordinary evaluation order; reusing an
	// owned RHS register avoids both a pin copy and an extra temporary.
	if f.opt(optThreeOpSink) && dest == regNone && left.elemKind() == ekValue &&
		(left.st.kind == stLocalReg || left.st.kind == stGlobReg) && right.elemKind() == ekValue &&
		(right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg) {
		if right.st.kind == stReg {
			dest = right.st.reg
		} else {
			dest = f.allocReg(maskOf(left.st.reg, right.st.reg))
		}
		f.aluRR3(node.deferredOp(), dest, left.st.reg, right.st.reg, w)
		f.release(rightReleaseAfter)
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		f.stats.peep("borrowed-binary-result")
		return dest
	}

	if dest != regNone {
		if r := f.tryOwnedResultSink(node, left, right, dest); r != regNone {
			f.release(rightReleaseAfter)
			if pinnedRight != regNone {
				f.pinned = f.pinned.remove(pinnedRight)
			}
			return r
		}
	}

	if dest == regNone {
		// selectInstr forms (choose the cheapest emission):
		//  - LEA-style add:  `ADD dst, local, reg|#imm` computes local+x in one insn
		//    without clobbering the pinned local (which a two-source add accumulating
		//    in place would require a preceding copy for).
		//  - in-place: reuse an owned-register left as the destination, so the op
		//    accumulates in place with no preceding mov.
		if node.deferredOp() == opAdd && left.elemKind() == ekValue && (left.st.kind == stLocalReg || left.st.kind == stGlobReg) && leaRightOK(right) {
			dest = f.allocReg(0)
			f.emitLeaAdd(dest, left.st.reg, right, w)
			f.release(rightReleaseAfter)
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			return dest
		}
		if left.elemKind() == ekValue && left.st.kind == stReg {
			dest = left.st.reg // in-place accumulate (no mov)
		} else {
			dest = f.allocReg(0)
		}
	}
	f.pinned = f.pinned.add(dest)
	f.condenseInto(left, dest)
	if node.deferredOp() == opMul {
		f.applyMul(dest, right, w)
	} else {
		f.applyALU(aluTable[node.deferredOp()], dest, right, w)
	}
	f.pinned = f.pinned.remove(dest)
	if pinnedRight != regNone {
		f.pinned = f.pinned.remove(pinnedRight)
	}
	f.release(rightReleaseAfter)

	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return dest
}

// tryThreeOperandLocalSink emits a binary operation directly into a pinned
// local/global destination when its left input is another borrowed pinned value.
// A pure unary RHS is condensed to one owned scratch first, allowing patterns
// such as `a = b - clz(a)` to become `CLZ tmp,a; SUB a,b,tmp` without the
// otherwise-required `MOV a,b`. More general deferred trees retain the ordinary,
// fully pressure-aware condenseBinary path.
func (f *fn) tryThreeOperandLocalSink(node *elem, dest Reg, left, right *elem, w bool) bool {
	if shiftedIntegerMultiplyEnabled && node.deferredOp() == opMul && right.elemKind() == ekValue && right.st.kind == stConst {
		if shift, subtract, ok := f.selectShiftedIntegerMultiply(right.st, w); ok {
			f.shiftedIntegerMultiply(dest, left.st.reg, shift, subtract, w)
			f.stats.peep("local-3op-sink")
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			return true
		}
	}
	var rhs Reg
	ownedRHS := false
	if right.isDeferred() {
		if !isUnary(right.deferredOp()) && !isConvert(right.deferredOp()) {
			return false
		}
		// A 32-bit consumer needs only the low half of
		// wrap(x). Feed a concrete x directly to the W-form ALU; its W write
		// canonicalizes the result for free. This also covers an owned i64 result
		// such as trunc_sat before it is released below.
		rightArg := f.s.arg0(right)
		if !w && right.deferredOp() == opWrap && rightArg != nil && rightArg.elemKind() == ekValue &&
			(rightArg.st.kind == stReg || rightArg.st.kind == stLocalReg || rightArg.st.kind == stGlobReg) &&
			rightArg.st.reg != dest {
			rhs = rightArg.st.reg
			ownedRHS = rightArg.st.kind == stReg
			f.stats.peep("wrapped-binary-read")
		} else if !w && right.deferredOp() == opWrap && rightArg != nil && rightArg.isDeferred() &&
			(rightArg.deferredOp() == opZExt32 || rightArg.deferredOp() == opSExt32) {
			inner := f.s.arg0(rightArg)
			if inner != nil && inner.elemKind() == ekValue &&
				(inner.st.kind == stLocalReg || inner.st.kind == stGlobReg) {
				rhs = inner.st.reg
				f.stats.peep("extend-wrap-elim")
			} else {
				rhs = f.condense(right, regNone)
				ownedRHS = true
			}
		} else {
			// dest and the borrowed left source are pinned local/global registers, so
			// condenseUnary's allocator cannot select either. It realizes the old RHS
			// value before the destination local's lifetime is overwritten.
			rhs = f.condense(right, regNone)
			ownedRHS = true
		}
	} else {
		switch right.st.kind {
		case stConst:
			if f.aluImm3(node.deferredOp(), dest, left.st.reg, right.st.cval, w) {
				f.stats.peep("local-3op-sink")
				f.consumeBlockBelow(node)
				f.occupy(node, dest)
				return true
			}
			// MUL has no immediate encoding, and a non-encodable ALU immediate needs
			// one short-lived scratch.  The source local is still not copied.
			rhs, ownedRHS = f.intConstReadReg(right.st, maskOf(dest, left.st.reg))
		case stReg:
			rhs, ownedRHS = right.st.reg, true
		case stLocalReg, stGlobReg:
			rhs = right.st.reg
		default:
			return false
		}
	}

	f.aluRR3(node.deferredOp(), dest, left.st.reg, rhs, w)
	if ownedRHS {
		f.release(rhs)
	}
	f.stats.peep("local-3op-sink")
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return true
}

// shlByConst123 reports whether e is a deferred shl of node-typ t by a constant
// masked count in 1..3 (an add-shifted-encodable scale), returning the count.
func shlByConst123(s *stack, e *elem, t machineType) (int, bool) {
	if e == nil || e.elemKind() != ekDeferred || e.deferredOp() != opShl || e.st.typ != t {
		return 0, false
	}
	c := s.arg1(e)
	if c == nil || c.elemKind() != ekValue || c.st.kind != stConst {
		return 0, false
	}
	mask := int64(31)
	if t.is64() {
		mask = 63
	}
	if k := c.st.cval & mask; k >= 1 && k <= 3 {
		return int(k), true
	}
	return 0, false
}

// tryLeaScaledAdd lowers add(x, shl(y,k)) (either operand order) as a single
// add-shifted-register `ADD dest, x, y, LSL #k`. Returns the result register, or
// regNone when the shape doesn't match.
func (f *fn) tryLeaScaledAdd(node, left, right *elem, dest Reg) Reg {
	w := node.st.typ.is64()
	shl, other := right, left
	k, ok := shlByConst123(f.s, shl, node.st.typ)
	if !ok {
		shl, other = left, right
		if k, ok = shlByConst123(f.s, shl, node.st.typ); !ok {
			return regNone
		}
	}
	// Only fuse when both the base and the shifted value are already concrete
	// values: condensing a deferred operand here could clobber the other operand's
	// register under pressure. The AS address shape (local/global base + local
	// index) is concrete by the time the add is built.
	shlArg := f.s.arg0(shl)
	if other.elemKind() != ekValue || shlArg == nil || shlArg.elemKind() != ekValue {
		return regNone
	}
	// The index: read a pinned local in place (add-shifted never writes its
	// sources); anything else materializes into an owned register.
	y, yOwned := f.materializeRead(shlArg)
	f.pinned = f.pinned.add(y) // survive the base's materialization
	x, xOwned := f.materializeRead(other)
	f.pinned = f.pinned.remove(y)
	if dest == regNone {
		switch {
		case xOwned:
			dest = x // reuse the owned base in place
		case yOwned:
			dest = y
		default:
			dest = f.allocReg(0)
		}
	}
	f.stats.peep("lea-scaled-index")
	f.leaScaled(dest, x, y, uint8(k), 0, w)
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

// constShiftOperand recognizes an integer constant shift/rotate and returns
// the read-only value operand plus the AArch64 shifted-register modifier. Wasm
// masks constant counts to the lane width; rotl is represented by the equivalent
// ROR modifier with the complemented count.
func constShiftOperand(s *stack, e *elem, t machineType) (*elem, a64.RegShift, uint8, bool) {
	if e == nil || e.elemKind() != ekDeferred || e.st.typ != t {
		return nil, 0, 0, false
	}
	switch e.deferredOp() {
	case opShl, opShrU, opShrS, opRotl, opRotr:
	default:
		return nil, 0, 0, false
	}
	count := s.arg1(e)
	if count == nil || count.elemKind() != ekValue || count.st.kind != stConst {
		return nil, 0, 0, false
	}
	width := int64(32)
	if t.is64() {
		width = 64
	}
	k := uint8(count.st.cval & (width - 1))
	var kind a64.RegShift
	switch e.deferredOp() {
	case opShl:
		kind = a64.RegShiftLSL
	case opShrU:
		kind = a64.RegShiftLSR
	case opShrS:
		kind = a64.RegShiftASR
	case opRotl:
		kind = a64.RegShiftROR
		k = uint8((width - int64(k)) & (width - 1))
	case opRotr:
		kind = a64.RegShiftROR
	}
	return s.arg0(e), kind, k, true
}

// tryShiftedRegisterALU lowers `x op (y shift constant)` to one AArch64
// shifted-register instruction. ADD/SUB accept LSL/LSR/ASR; AND/ORR/EOR also
// accept ROR. Both source trees are realized read-only before selecting Rd, so
// an explicit local.set destination may safely alias either input.
func (f *fn) tryShiftedRegisterALU(node, left, right *elem, dest Reg) Reg {
	if !f.opt(optShiftedRegisterALU) {
		return regNone
	}
	op := node.deferredOp()
	switch op {
	case opAdd, opSub, opAnd, opOr, opXor:
	default:
		return regNone
	}
	shiftArg, kind, count, ok := constShiftOperand(f.s, right, node.st.typ)
	wrapped := false
	if !ok && node.st.typ == mtI32 && right.isDeferred() && right.deferredOp() == opWrap {
		// Only the final low word is observable. Shift at the original i64
		// width, combine in X registers, then canonicalize the i32 result.
		shiftArg, kind, count, ok = constShiftOperand(f.s, f.s.arg0(right), mtI64)
		wrapped = ok
		if wrapped && left.isDeferred() && left.deferredOp() == opWrap {
			left = f.s.arg0(left)
		}
	}
	// Commutative integer operations can use a shift from either operand.
	// Only swap across a concrete, nontrapping integer value: deferred RHS
	// arithmetic and memory reads retain the established evaluation order.
	if !ok && op.commutative() && left.isDeferred() && right.elemKind() == ekValue &&
		!right.st.typ.isXMM() && right.st.kind != stMemRef && right.st.kind != stFuncRef {
		// Keep an encodable add immediate in the immediate form. Commuting
		// it into Rn would materialize a constant and lengthen address chains.
		if op == opAdd && right.st.kind == stConst {
			value := right.st.cval
			if node.st.typ == mtI32 {
				value = int64(int32(value))
			}
			if value >= -0xfff && value <= 0xfff || f.shiftedAddSubImmediate(value) {
				return regNone
			}
		}
		shiftArg, kind, count, ok = constShiftOperand(f.s, left, node.st.typ)
		if ok {
			left, right = right, left
		}
	}
	if !ok || shiftArg == nil || ((op == opAdd || op == opSub) && kind == a64.RegShiftROR) {
		return regNone
	}

	// This matches condenseBinary's normal realization order: its deferred RHS
	// (the whole shift) is condensed before the LHS. Pin each realized source
	// while obtaining the other so allocator pressure cannot silently reuse it.
	savedPins := f.pinned
	rm, ownRM := f.materializeRead(shiftArg)
	f.pinned = f.pinned.add(rm)
	rn, ownRN := f.materializeRead(left)
	f.pinned = f.pinned.add(rn)
	rd := dest
	if rd == regNone {
		switch {
		case ownRN:
			rd = rn
		case ownRM:
			rd = rm
		default:
			rd = f.allocReg(maskOf(rn, rm))
		}
	}
	w32 := !node.st.typ.is64() && !wrapped
	switch op {
	case opAdd:
		f.a.AddShiftedReg(rd, rn, rm, kind, count, w32)
	case opSub:
		f.a.SubShiftedReg(rd, rn, rm, kind, count, w32)
	case opAnd:
		f.a.AndShiftedReg(rd, rn, rm, kind, count, w32)
	case opOr:
		f.a.OrrShiftedReg(rd, rn, rm, kind, count, w32)
	case opXor:
		f.a.EorShiftedReg(rd, rn, rm, kind, count, w32)
	}
	if wrapped {
		f.a.MovReg32(rd, rd)
		f.stats.peep("wrapped-shifted-register-alu")
	}
	f.pinned = savedPins
	if ownRN && rn != rd {
		f.release(rn)
	}
	if ownRM && rm != rd && rm != rn {
		f.release(rm)
	}
	f.stats.peep("shifted-register-alu")
	f.consumeBlockBelow(node)
	f.occupy(node, rd)
	return rd
}

// invertedOperand recognizes bitwise NOT expressed as XOR with all one bits.
func invertedOperand(s *stack, e *elem, typ machineType) *elem {
	if e == nil || !e.isDeferred() || e.deferredOp() != opXor || e.st.typ != typ {
		return nil
	}
	a, b := s.arg0(e), s.arg1(e)
	for _, pair := range [][2]*elem{{a, b}, {b, a}} {
		constant := pair[1]
		if constant.elemKind() == ekValue && constant.st.kind == stConst &&
			(typ == mtI32 && uint32(constant.st.cval) == ^uint32(0) || typ == mtI64 && constant.st.cval == -1) {
			return pair[0]
		}
	}
	return nil
}

func (f *fn) tryInvertedLogical(node, left, right *elem, dest Reg) Reg {
	if !f.opt(optInvertedLogical) {
		return regNone
	}
	switch node.deferredOp() {
	case opAnd, opOr, opXor:
	default:
		return regNone
	}
	inverted := invertedOperand(f.s, right, node.st.typ)
	if inverted == nil && right.elemKind() == ekValue && right.st.kind != stMemRef && !right.st.typ.isXMM() && right.st.kind != stFuncRef {
		inverted = invertedOperand(f.s, left, node.st.typ)
		if inverted != nil {
			left = right
		}
	}
	if inverted == nil {
		return regNone
	}
	savedPinned := f.pinned
	rm, ownRM := f.materializeRead(inverted)
	f.pinned = f.pinned.add(rm)
	rn, ownRN := f.materializeRead(left)
	f.pinned = f.pinned.add(rn)
	rd := dest
	if rd == regNone {
		if ownRN {
			rd = rn
		} else if ownRM {
			rd = rm
		} else {
			rd = f.allocReg(maskOf(rn, rm))
		}
	}
	switch node.deferredOp() {
	case opAnd:
		f.a.BicReg(rd, rn, rm, !node.st.typ.is64())
	case opOr:
		f.a.OrnReg(rd, rn, rm, !node.st.typ.is64())
	case opXor:
		f.a.EonReg(rd, rn, rm, !node.st.typ.is64())
	}
	f.pinned = savedPinned
	if ownRN && rn != rd {
		f.release(rn)
	}
	if ownRM && rm != rd && rm != rn {
		f.release(rm)
	}
	f.stats.peep("inverted-logical")
	f.consumeBlockBelow(node)
	f.occupy(node, rd)
	return rd
}

// tryUxtwAdd lowers i64.add(x, i64.extend_i32_u(y)) to a single extended-register
// add `ADD Xdest, Xx, Wy, UXTW`, folding the zero-extend into the add. UXTW reads
// only y's low 32 bits (zero-extended), which is exactly extend_i32_u's value, so
// y's upper bits are irrelevant — no separate zero-extend is needed. Both operands
// must be concrete: condensing a deferred operand here could clobber the other's
// register under pressure (the same hazard tryLeaScaledAdd guards against). Only
// the 64-bit add matches (extend_i32_u produces i64).
func (f *fn) tryUxtwAdd(node, left, right *elem, dest Reg) Reg {
	if !f.opt(optUXTWAdd) || !node.st.typ.is64() {
		return regNone
	}
	ext, other := right, left
	if !isZExt32Deferred(ext) {
		ext, other = left, right
		if !isZExt32Deferred(ext) {
			return regNone
		}
	}
	extArg := f.s.arg0(ext)
	if other.elemKind() != ekValue || extArg == nil || extArg.elemKind() != ekValue {
		return regNone
	}
	return f.emitExtendedAdd(node, other, extArg, dest, 0)
}

func (f *fn) trySignedExtendAdd(node, left, right *elem, dest Reg) Reg {
	other := left
	arg, bits := f.signedAddOperand(right)
	if arg == nil {
		other = right
		arg, bits = f.signedAddOperand(left)
	}
	if arg == nil || !readOnlyIntegerOperand(other) || bits == 32 && !node.st.typ.is64() {
		return regNone
	}
	return f.emitExtendedAdd(node, other, arg, dest, bits)
}

func (f *fn) signedAddOperand(value *elem) (*elem, uint8) {
	if !value.isDeferred() {
		return nil, 0
	}
	if value.deferredOp() == opWrap {
		value = f.s.arg0(value)
		if value == nil || !value.isDeferred() {
			return nil, 0
		}
	}
	var bits uint8
	switch value.deferredOp() {
	case opSExt8:
		bits = 8
	case opSExt16:
		bits = 16
	case opSExt32:
		bits = 32
	default:
		return nil, 0
	}
	arg := f.s.arg0(value)
	if arg == nil {
		return nil, 0
	}
	if bits < 32 && arg.isDeferred() && (arg.deferredOp() == opZExt32 || arg.deferredOp() == opSExt32) {
		arg = f.s.arg0(arg)
	}
	if readOnlyIntegerOperand(arg) {
		return arg, bits
	}
	// A multiplication of concrete register or frame operands has no side
	// effects, so it can be lowered before reading the addend.
	if arg != nil && arg.isDeferred() && arg.deferredOp() == opMul &&
		readOnlyIntegerOperand(f.s.arg0(arg)) && readOnlyIntegerOperand(f.s.arg1(arg)) {
		return arg, bits
	}
	return nil, 0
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

// tryLeaMul folds 1 +/- 2^k products into shifted arithmetic. It returns
// regNone for other constants. The multiplicand must be concrete: condensing a deferred
// operand here could clobber a register under the add-shifted (same hazard as
// tryLeaScaledAdd guards against).
func (f *fn) tryLeaMul(node, left, right *elem, dest Reg) Reg {
	if right.elemKind() != ekValue || right.st.kind != stConst {
		return regNone
	}
	w := node.st.typ.is64()
	shift, subtract, ok := f.selectShiftedIntegerMultiply(right.st, w)
	if !ok {
		return regNone
	}
	if left.elemKind() != ekValue {
		return regNone
	}
	x, xOwned := f.materializeRead(left) // add-shifted never writes its sources; a pinned local reads in place
	if dest == regNone {
		if xOwned {
			dest = x // reuse the owned multiplicand in place
		} else {
			dest = f.allocReg(0)
		}
	}
	f.shiftedIntegerMultiply(dest, x, shift, subtract, w)
	if xOwned && x != dest {
		f.release(x)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return dest
}

// leaRightOK reports whether the right add operand can be an add-shifted index /
// immediate displacement.
func leaRightOK(right *elem) bool {
	if right.elemKind() != ekValue {
		return false
	}
	switch right.st.kind {
	case stReg, stLocalReg, stGlobReg:
		return true
	case stConst:
		return fitsImm32(right.st.cval)
	}
	return false
}

// emitLeaAdd emits `dst = base + right` without writing base (a register-resident
// value that must be preserved): a constant folds via add/sub-immediate (or a
// materialized register for large displacements), a register via add-shifted with
// scale 0 (a plain reg-reg ADD). Releases an owned register right.
func (f *fn) emitLeaAdd(dst, base Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		f.leaDisp(dst, base, int32(right.st.cval), w)
	case stReg:
		f.leaScaled(dst, base, right.st.reg, 0, 0, w)
		f.release(right.st.reg)
	case stLocalReg, stGlobReg:
		f.leaScaled(dst, base, right.st.reg, 0, 0, w) // pinned local/global; never released
	}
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

// leaDisp lowers `lea dst,[base + disp]` to add/sub-immediate (or a copy when disp
// is zero).
func (f *fn) leaDisp(dst, base Reg, disp int32, w bool) {
	if disp == 0 && !(w && base == SP) {
		if !w {
			// Even an identity i32 addition produces a canonical W-register
			// result. External parameter carriers can have nonzero upper bits.
			f.a.MovReg32(dst, base)
		} else if dst != base {
			f.a.MovReg64(dst, base)
		}
		return
	}
	f.addDisp(dst, base, disp, w)
}

// addDisp emits `dst = base + disp` using the 12-bit add/sub-immediate form when
// the magnitude fits, else materializing the displacement in the backend scratch
// X16 and using the register form.
func (f *fn) addDisp(dst, base Reg, disp int32, w bool) {
	if w && base == SP {
		f.a.LeaSP(dst, disp)
		return
	}
	if f.shiftedAddSubImmediate(int64(disp)) || shiftedAddSubImmediateEnabled && f.opt(optOrdinaryShiftedImm) && fitsShiftedAddSubImmediate(int64(disp)) {
		magnitude := int64(disp)
		if magnitude < 0 {
			magnitude = -magnitude
		}
		if disp >= 0 {
			if w {
				f.a.AddImm64LSL12(dst, base, uint32(magnitude))
			} else {
				f.a.AddImm32LSL12(dst, base, uint32(magnitude))
			}
		} else if w {
			f.a.SubImm64LSL12(dst, base, uint32(magnitude))
		} else {
			f.a.SubImm32LSL12(dst, base, uint32(magnitude))
		}
		f.stats.peep("shifted-add-sub-immediate")
		return
	}
	switch {
	case disp >= 0 && disp <= 0xFFF:
		if w {
			f.a.AddImm64(dst, base, uint32(disp))
		} else {
			f.a.AddImm32(dst, base, uint32(disp))
		}
	case disp < 0 && disp >= -0xFFF:
		if w {
			f.a.SubImm64(dst, base, uint32(-disp))
		} else {
			f.a.SubImm32(dst, base, uint32(-disp))
		}
	default:
		if w {
			f.a.MovImm64(X16, uint64(int64(disp)))
			f.a.Add64(dst, base, X16)
		} else {
			f.a.MovImm64(X16, uint64(uint32(disp)))
			f.a.Add32(dst, base, X16)
		}
	}
}

// condenseShift lowers shl/shr_s/shr_u/rotl/rotr. A constant count folds to an
// immediate shift; a variable count uses AArch64's orthogonal LSLV/LSRV/ASRV/RORV
// (shift any register by any register, taken mod width) — so none of x86's "force
// the count into CL / spill RCX / pin RCX" dance is needed.
func (f *fn) condenseShift(node *elem, dest Reg) Reg {
	if r := f.tryBitfieldPair(node, dest); r != regNone {
		return r
	}
	w := node.st.typ.is64()
	digit := shiftDigit(node.deferredOp())
	left := f.s.arg0(node)
	right := f.s.arg1(node)

	if right.elemKind() == ekValue && right.st.kind == stConst {
		if left.elemKind() == ekValue && (left.st.kind == stReg || left.st.kind == stLocalReg || left.st.kind == stGlobReg) {
			source, owned := f.materializeRead(left)
			if dest == regNone {
				if owned {
					dest = source
				} else {
					dest = f.allocReg(maskOf(source))
				}
			}
			mask := int64(31)
			if w {
				mask = 63
			}
			f.shiftImmFrom(digit, dest, source, byte(right.st.cval&mask), w)
			if owned && source != dest {
				f.release(source)
			}
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			f.stats.peep("constant-shift-three-operand")
			return dest
		}

		if dest == regNone {
			dest = f.allocReg(0)
		}
		f.pinned = f.pinned.add(dest)
		f.condenseInto(left, dest)
		mask := int64(31)
		if w {
			mask = 63
		}
		f.shiftImm(digit, dest, byte(right.st.cval&mask), w)
		f.pinned = f.pinned.remove(dest)
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		return dest
	}

	if digit == shLSL || digit == shLSR || digit == shASR {
		return f.condenseVariableShift(node, dest, digit, w)
	}

	// Variable count. AArch64's shift-by-register ops are fully orthogonal, so any
	// register can hold the value and any register the count — no fixed-register
	// scratch avoidance is needed (unlike x86's RAX/RDX/RCX constraints). A pinned
	// local self-update can use its destination directly, matching condenseBinary's
	// in-place local-set path. Keep the scratch path when the count is that same
	// register: wasm requires the old count after the value destination is written.
	// Evaluate left before right (wasm order).
	val := regNone
	if dest != regNone && left.elemKind() == ekValue && left.st.kind == stLocalReg && left.st.reg == dest &&
		!(right.elemKind() == ekValue && right.st.kind == stLocalReg && right.st.reg == dest) {
		val = dest
	}
	if val == regNone {
		val = f.allocReg(0)
	}
	f.pinned = f.pinned.add(val)
	f.condenseInto(left, val)
	cnt := f.materialize(right)
	f.pinned = f.pinned.add(cnt)
	f.shiftVar(digit, val, cnt, w)
	f.pinned = f.pinned.remove(cnt)
	f.release(cnt)
	f.pinned = f.pinned.remove(val)
	result := val
	if dest != regNone && dest != val {
		f.a.MovReg64(dest, val)
		f.release(val)
		result = dest
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

// shiftImm emits a constant-count shift/rotate. rotl has no direct arm64 op:
// rotl(x,c) = ror(x, width-c), so it lowers to RorImm over the complemented count.
func (f *fn) shiftImm(k shiftKind, dst Reg, cnt byte, w bool) {
	f.shiftImmFrom(k, dst, dst, cnt, w)
}

func (f *fn) shiftImmFrom(k shiftKind, dst, src Reg, cnt byte, w bool) {
	ew := !w // encoder shift helpers use true for the 32-bit W-form.
	switch k {
	case shLSL:
		f.a.LslImm(dst, src, cnt, ew)
	case shLSR:
		f.a.LsrImm(dst, src, cnt, ew)
	case shASR:
		f.a.AsrImm(dst, src, cnt, ew)
	case shROR:
		f.a.RorImm(dst, src, cnt, ew)
	case shROL:
		width := byte(32)
		if w {
			width = 64
		}
		f.a.RorImm(dst, src, (width-cnt)&(width-1), ew) // rotl(x,c) = ror(x, width-c)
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
func (f *fn) asrv(d, n, m Reg, w bool) {
	if w {
		f.a.Asrv64(d, n, m)
	} else {
		f.a.Asrv32(d, n, m)
	}
}
func (f *fn) rorv(d, n, m Reg, w bool) {
	if w {
		f.a.Rorv64(d, n, m)
	} else {
		f.a.Rorv32(d, n, m)
	}
}

// tryIncrementIfZero folds i32.add(local, eqz(x)) into CMP and CINC. Reading
// the accumulator from a pinned local avoids materializing it before the test.
func (f *fn) tryIncrementIfZero(node, left, right *elem, dest Reg) Reg {
	if node.st.typ != mtI32 || left.elemKind() != ekValue || left.st.kind != stLocalReg ||
		!right.isDeferred() || right.deferredOp() != opEqz {
		return regNone
	}
	savedPinned := f.pinned
	accumulator := left.st.reg
	f.pinned = f.pinned.add(accumulator)
	tested, owned := f.materializeRead(f.s.arg0(right))
	if dest == regNone {
		dest = f.allocReg(maskOf(tested, accumulator))
	}
	f.cmpImm(tested, 0, right.st.typ.is64())
	f.a.Csinc32(dest, accumulator, accumulator, condNE)
	if owned && dest != tested {
		f.release(tested)
	}
	f.pinned = savedPinned
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return dest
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
		case stConst, stReg, stSlot, stLocalRef, stLocalReg, stGlobReg, stMemRef:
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

func (f *fn) sdiv(d, n, m Reg, w bool) {
	if w {
		f.a.Sdiv64(d, n, m)
	} else {
		f.a.Sdiv32(d, n, m)
	}
}
func (f *fn) udiv(d, n, m Reg, w bool) {
	if w {
		f.a.Udiv64(d, n, m)
	} else {
		f.a.Udiv32(d, n, m)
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
	case opAdd, opSub, opMul, opAnd, opOr, opXor:
		return pureMulAddOperand(s, s.arg0(e), budget-1) && pureMulAddOperand(s, s.arg1(e), budget-1)
	}
	return false
}

func isFusableMul(s *stack, e *elem) bool {
	if e == nil || e.elemKind() != ekDeferred || e.deferredOp() != opMul {
		return false
	}
	arg0, arg1 := s.arg0(e), s.arg1(e)
	return arg0 != nil && arg1 != nil &&
		(arg0.elemKind() == ekValue && arg1.elemKind() == ekValue ||
			pureMulAddOperand(s, arg0, 4) && pureMulAddOperand(s, arg1, 4))
}

// tryMulAddFuse fuses add(c, a*b) → MADD (d = c + a*b) and sub(c, a*b) → MSUB
// (d = c - a*b) into one instruction when the multiply is an un-condensed opMul
// node with value or bounded arithmetic operands. A separate shifted-affine
// cover also handles a*b - immediate. Returns the
// result register or regNone when the shape does not apply. Gated by
// WAGO_NO_MULADD as the A/B oracle.
func (f *fn) tryMulAddFuse(node *elem, dest Reg, w bool) Reg {
	if !f.opt(optMulAddFuse) {
		return regNone
	}
	var mul, addend *elem
	arg0, arg1 := f.s.arg0(node), f.s.arg1(node)
	switch node.deferredOp() {
	case opAdd:
		switch {
		case isFusableMul(f.s, arg1):
			mul, addend = arg1, arg0
		case isFusableMul(f.s, arg0):
			mul, addend = arg0, arg1
		}
	case opSub:
		if isFusableMul(f.s, arg1) { // c - a*b → MSUB
			mul, addend = arg1, arg0
		} else if isFusableMul(f.s, arg0) && arg1.elemKind() == ekValue && arg1.st.kind == stConst {
			mul, addend = arg0, arg1 // affine MUL-immediate-SUB cover only
		}
	}
	if mul == nil || (addend.elemKind() != ekValue && !pureMulAddOperand(f.s, addend, 4)) {
		return regNone
	}
	if result := f.tryMulAddAffineImmediate(node, mul, addend, dest, w); result != regNone {
		return result
	}
	if node.deferredOp() == opSub && f.s.arg0(node) == mul {
		return regNone
	}
	if result := f.tryShiftedMulAdd(node, mul, addend, dest, w); result != regNone {
		return result
	}
	// Three read-only sources; pin each so materializing the next (e.g. a load or
	// const) cannot reuse it.
	savedPinned := f.pinned
	// Realize the accumulator first: nested accumulations must not recurse
	// while both outer multiplicands consume the transient register floor.
	ra, ownRa := f.mulAddReadOperand(addend)
	f.pinned = f.pinned.add(ra)
	n, ownN := f.mulAddReadOperand(f.s.arg0(mul))
	f.pinned = f.pinned.add(n)
	m, ownM := f.mulAddReadOperand(f.s.arg1(mul))
	f.pinned = f.pinned.add(m)
	d := dest
	if d == regNone {
		d = f.allocReg(0)
	}
	if node.deferredOp() == opAdd {
		f.madd(d, n, m, ra, w)
	} else {
		f.msub(d, n, m, ra, w)
	}
	f.pinned = savedPinned
	if ownN {
		f.release(n)
	}
	if ownM && m != n {
		f.release(m)
	}
	if ownRa && ra != n && ra != m {
		f.release(ra)
	}
	f.stats.peep("mul-add-fuse")
	f.consumeBlockBelow(node)
	f.occupy(node, d)
	return d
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

// condenseInto materializes value/deferred elem e into the specific register dest
// (the target-hint / in-place path — the left spine of an accumulator writes
// straight into dest).
func (f *fn) condenseInto(e *elem, dest Reg) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}
	if e.isDeferred() {
		f.condense(e, dest)
		return
	}
	switch e.st.kind {
	case stReg:
		if e.st.reg != dest {
			f.a.MovReg64(dest, e.st.reg)
			f.release(e.st.reg)
		}
	case stConst:
		f.loadConst(dest, e.st)
	case stSlot:
		f.ld64(dest, SP, f.spillOff(e.st.slotIndex()))
	case stLocalRef:
		f.ld64(dest, SP, f.localOff(e.st.index()))
	case stLocalReg, stGlobReg:
		if e.st.reg != dest {
			f.a.MovReg64(dest, e.st.reg) // copy from the pinned local/global; never release it
		}
	case stMemRef:
		f.loadMemRef(dest, e) // emit the deferred load into dest
		f.releaseMemRef(e.st)
	}
	if regallocCheckEnabled {
		f.checkOccupy(e, dest, false)
	}
}

// applyALU emits `dest = dest <op> right`, folding the right operand: constants as
// immediates (add/sub 12-bit, or logical bitmask-immediate) when encodable, else
// materialized into a register; memory-resident operands are loaded first (no
// AArch64 memory operands); registers are used directly.
func (f *fn) applyALU(enc aluEnc, dest Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		if !f.aluImm(enc.op, dest, right.st.cval, w) {
			t, owned := f.intConstReadReg(right.st, maskOf(dest))
			f.aluRR(enc.op, dest, t, w)
			if owned {
				f.release(t)
			}
		}
	case stReg:
		f.aluRR(enc.op, dest, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg, stGlobReg:
		f.aluRR(enc.op, dest, right.st.reg, w) // pinned local/global; never release
	case stSlot:
		t := f.allocReg(maskOf(dest))
		f.ld64(t, SP, f.spillOff(right.st.slotIndex()))
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.aluRR(enc.op, dest, t, w)
		f.release(t)
	case stLocalRef:
		t := f.allocReg(maskOf(dest))
		f.ld64(t, SP, f.localOff(right.st.index()))
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.aluRR(enc.op, dest, t, w)
		f.release(t)
	case stMemRef:
		// arm64: no memory-operand ALU (memRefFoldable is always false) — load then reg-reg.
		r := f.memRefValue(right)
		f.aluRR(enc.op, dest, r, w)
		f.release(r)
		f.releaseMemRef(right.st)
	}
}

// aluRR emits the in-place reg-reg ALU op `dest = dest <op> src` (Rd==Rn==dest).
func (f *fn) aluRR(op wOp, dest, src Reg, w bool) {
	f.aluRR3(op, dest, dest, src, w)
}

// aluRR3 emits the three-register form `dest = left <op> right`.  Unlike the
// in-place convenience wrapper above, it preserves left; this is what lets a
// local.set sink consume a borrowed pinned local without a copy.
func (f *fn) aluRR3(op wOp, dest, left, right Reg, w bool) {
	switch op {
	case opAdd:
		if w {
			f.a.Add64(dest, left, right)
		} else {
			f.a.Add32(dest, left, right)
		}
	case opSub:
		if w {
			f.a.Sub64(dest, left, right)
		} else {
			f.a.Sub32(dest, left, right)
		}
	case opAnd:
		if w {
			f.a.And64(dest, left, right)
		} else {
			f.a.And32(dest, left, right)
		}
	case opOr:
		if w {
			f.a.Orr64(dest, left, right)
		} else {
			f.a.Orr32(dest, left, right)
		}
	case opXor:
		if w {
			f.a.Eor64(dest, left, right)
		} else {
			f.a.Eor32(dest, left, right)
		}
	case opMul:
		if w {
			f.a.Mul64(dest, left, right)
		} else {
			f.a.Mul32(dest, left, right)
		}
	}
}

// aluImm tries to fold a constant right operand as an AArch64 immediate: add/sub
// use the 12-bit add/sub-immediate form (with a negative value folding to the
// other op), the logical ops use the bitmask-immediate encoding (the encoder's
// AndImm/OrrImm/EorImm return ok=false when the constant is not a valid rotated run
// of ones). Returns false when no immediate form encodes the constant, so the
// caller materializes it in a register and uses the reg-reg form (replacing x86's
// single fitsImm32 gate).
func (f *fn) aluImm(op wOp, dest Reg, cval int64, w bool) bool {
	return f.aluImm3(op, dest, dest, cval, w)
}

// aluImm3 is aluImm with an independent left input. It is used for the same
// local-set sink as aluRR3, so immediate arithmetic retains the one-instruction
// form rather than first copying the source local into the destination.
func (f *fn) aluImm3(op wOp, dest, left Reg, cval int64, w bool) bool {
	if shiftedALUImmediateEnabled && !f.shiftedALUAddress && shiftedAddSubImmediateEnabled && f.opt(optOrdinaryShiftedImm) &&
		(op == opAdd || op == opSub) && fitsShiftedAddSubImmediate(cval) &&
		(len(f.ctrl) == 0 || f.ctrl[len(f.ctrl)-1].kind != cfIf) {
		// Preserve existing covers in direct conditional arms: changing an
		// arm's instruction count also moves joins and neighboring branch paths.
		// Other contexts remain eligible for the shorter value cover.
		// The borrowed local-set and in-place ALU paths have the same immediate
		// forms as address-style adds. Keep the source independent of dest.
		displacement := int32(cval)
		if op == opSub {
			displacement = -displacement
		}
		f.addDisp(dest, left, displacement, w)
		f.shiftedALUShortEnd = f.a.Len()
		return true
	}
	switch op {
	case opAdd:
		return f.addFoldImm3(dest, left, cval, w)
	case opSub:
		return f.addFoldImm3(dest, left, -cval, w) // left - cval == left + (-cval)
	case opAnd:
		if w {
			return f.a.AndImm64(dest, left, uint64(cval))
		}
		return f.a.AndImm32(dest, left, uint32(cval))
	case opOr:
		if w {
			return f.a.OrrImm64(dest, left, uint64(cval))
		}
		return f.a.OrrImm32(dest, left, uint32(cval))
	case opXor:
		if w {
			return f.a.EorImm64(dest, left, uint64(cval))
		}
		return f.a.EorImm32(dest, left, uint32(cval))
	}
	return false
}

// addFoldImm folds `dest = dest + v` (signed) into the 12-bit add/sub-immediate
// form: a non-negative v uses AddImm, a negative v uses SubImm of its magnitude.
// Returns false when |v| exceeds the 12-bit range.
func (f *fn) addFoldImm(dest Reg, v int64, w bool) bool {
	return f.addFoldImm3(dest, dest, v, w)
}

// addFoldImm3 emits `dest = base + v` when v fits AArch64's add/sub-immediate
// encoding. The in-place addFoldImm wrapper retains existing callers.
func (f *fn) addFoldImm3(dest, base Reg, v int64, w bool) bool {
	if f.shiftedAddSubImmediate(v) {
		magnitude := v
		if magnitude < 0 {
			magnitude = -magnitude
		}
		if v >= 0 {
			if w {
				f.a.AddImm64LSL12(dest, base, uint32(magnitude))
			} else {
				f.a.AddImm32LSL12(dest, base, uint32(magnitude))
			}
		} else if w {
			f.a.SubImm64LSL12(dest, base, uint32(magnitude))
		} else {
			f.a.SubImm32LSL12(dest, base, uint32(magnitude))
		}
		f.stats.peep("shifted-add-sub-immediate")
		return true
	}
	switch {
	case v >= 0 && v <= 0xFFF:
		if w {
			f.a.AddImm64(dest, base, uint32(v))
		} else {
			f.a.AddImm32(dest, base, uint32(v))
		}
		return true
	case v < 0 && v >= -0xFFF:
		if w {
			f.a.SubImm64(dest, base, uint32(-v))
		} else {
			f.a.SubImm32(dest, base, uint32(-v))
		}
		return true
	}
	return false
}

// applyMul emits `dest = dest * right`, folding the right operand. AArch64 has no
// multiply-immediate, so a constant is either the {3,5,9} add-shifted special case
// or materialized into a register; memory operands are loaded first.
func (f *fn) applyMul(dest Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		if shift, subtract, ok := f.selectShiftedIntegerMultiply(right.st, w); ok {
			f.shiftedIntegerMultiply(dest, dest, shift, subtract, w)
			return
		}
		t, owned := f.intConstReadReg(right.st, maskOf(dest))
		f.mulRR(dest, t, w)
		if owned {
			f.release(t)
		}
	case stReg:
		f.mulRR(dest, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg, stGlobReg:
		f.mulRR(dest, right.st.reg, w) // pinned local/global; never release
	case stSlot:
		t := f.allocReg(maskOf(dest))
		f.ld64(t, SP, f.spillOff(right.st.slotIndex()))
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.mulRR(dest, t, w)
		f.release(t)
	case stLocalRef:
		t := f.allocReg(maskOf(dest))
		f.ld64(t, SP, f.localOff(right.st.index()))
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.mulRR(dest, t, w)
		f.release(t)
	case stMemRef:
		// arm64: no memory-operand MUL (memRefFoldable is always false) — load then reg-reg.
		r := f.memRefValue(right)
		f.mulRR(dest, r, w)
		f.release(r)
		f.releaseMemRef(right.st)
	}
}

// mulRR emits the in-place low-half multiply `dest = dest * src` (MADD …,XZR).
func (f *fn) mulRR(dest, src Reg, w bool) {
	if w {
		f.a.Mul64(dest, dest, src)
	} else {
		f.a.Mul32(dest, dest, src)
	}
}

// Keep an immediately following compare away from the last word of a
// sixteen-byte block after a shorter arithmetic cover. This bounded emitter
// hint expires as soon as any other instruction is emitted.
func (f *fn) padCompareAfterShortALU() {
	if shiftedALUComparePaddingEnabled && !f.policy.CompactNative &&
		f.a.Len() == f.shiftedALUShortEnd && f.a.Len()&15 == 12 {
		f.a.Nop()
		f.stats.peep("short-alu-compare-padding")
	}
}

// cmpRR emits a register-register compare of the correct width (SUBS XZR,x,y).
func (f *fn) cmpRR(x, y Reg, w bool) {
	f.padCompareAfterShortALU()
	if w {
		f.a.CmpReg64(x, y)
	} else {
		f.a.CmpReg32(x, y)
	}
}

// cmpConst shares width-correct signed immediate admission between standalone
// comparisons and flags consumed directly by branches/selects.
func (f *fn) cmpConst(x Reg, st storage, wide bool) {
	cval := st.cval
	if !wide {
		cval = int64(int32(cval))
	}
	if f.fitsAddSubImmediate(cval) {
		f.cmpImmS(x, cval, wide)
		return
	}
	t, owned := f.intConstReadReg(st, maskOf(x))
	f.cmpRR(x, t, wide)
	if owned {
		f.release(t)
	}
}

// cmpImm emits a compare against a small unsigned 12-bit immediate (SUBS XZR,x,#imm).
func (f *fn) cmpImm(x Reg, imm uint32, w bool) {
	f.padCompareAfterShortALU()
	if w {
		f.a.CmpImm64(x, imm)
	} else {
		f.a.CmpImm32(x, imm)
	}
}

// cmpImmS emits a compare against a signed 12-bit immediate: a negative value uses
// CMN (compare-negative, ADDS XZR,x,#|v|) so the flags match `cmp x,#v`. The caller
// must have gated on fitsAddSubImmediate.
func (f *fn) cmpImmS(x Reg, cval int64, w bool) {
	f.padCompareAfterShortALU()
	if f.shiftedAddSubImmediate(cval) {
		magnitude := cval
		if magnitude < 0 {
			magnitude = -magnitude
		}
		if cval < 0 {
			if w {
				f.a.CmnImm64LSL12(x, uint32(magnitude))
			} else {
				f.a.CmnImm32LSL12(x, uint32(magnitude))
			}
		} else if w {
			f.a.CmpImm64LSL12(x, uint32(magnitude))
		} else {
			f.a.CmpImm32LSL12(x, uint32(magnitude))
		}
		f.stats.peep("shifted-add-sub-immediate")
		return
	}
	if cval < 0 {
		if w {
			f.a.CmnImm64(x, uint32(-cval))
		} else {
			f.a.CmnImm32(x, uint32(-cval))
		}
		return
	}
	f.cmpImm(x, uint32(cval), w)
}

// fitsAddSubImm12 reports whether v fits the 12-bit add/sub (compare) immediate in
// either sign — the AArch64 replacement for the amd64 fitsImm32 compare gate.
func fitsAddSubImm12(v int64) bool { return v >= -0xFFF && v <= 0xFFF }

func fitsShiftedAddSubImmediate(v int64) bool {
	if v < 0 {
		if v == -1<<63 {
			return false
		}
		v = -v
	}
	u := uint64(v)
	return u > 0xfff && u&0xfff == 0 && u>>12 <= 0xfff
}

func (f *fn) shiftedAddSubImmediate(v int64) bool {
	return shiftedAddSubImmediateEnabled &&
		f.policy.CompactNative &&
		fitsShiftedAddSubImmediate(v)
}

func (f *fn) fitsAddSubImmediate(v int64) bool {
	return fitsAddSubImm12(v) || f.shiftedAddSubImmediate(v)
}

// consumeBlockBelow unlinks every physical stack element of node's valent block
// that sits below node (its operand sub-trees), leaving node as the top.
func (f *fn) consumeBlockBelow(node *elem) {
	base := f.s.baseOfValentBlock(node)
	e := f.s.prev(node)
	for {
		prev := f.s.prev(e)
		isBase := e == base
		id := f.s.prev(e).next
		f.erase(e)
		f.s.recycle(id, e)
		if isBase {
			break
		}
		e = prev
	}
}

// memRefFoldable reports whether a deferred load may be folded directly as an
// ALU/CMP operand. AArch64 has no memory operands, so a deferred load can NEVER be
// folded — applyALU/applyMul/condenseCompare therefore always take their
// materialize→reg-reg path (see the arm64 CONTRACT §4a).
func memRefFoldable(st storage, w bool) bool { return false }

func fitsImm32(v int64) bool { return v >= -1<<31 && v < 1<<31 }

var _ = a64.X0 // ensure the a64 import is referenced even before the encoder methods land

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
