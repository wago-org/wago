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
	"github.com/wago-org/wago/src/core/runtime"
)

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

// condenseBinary handles the straight two-operand ALU ops (add/sub/and/or/xor)
// and mul: compute the left operand into dest, then fold the right operand in
// place (const→imm, memory→register load, reg→reg). AArch64 is three-operand, so
// the in-place accumulate is `op Rd,Rn,Rm` with Rd==Rn==dest.
func (f *fn) condenseBinary(node *elem, dest Reg) Reg {
	// Failed selectors leave the parent operation intact; successful ones return.
	operation := node.deferredOp()
	if operation == opAnd || operation == opOr {
		if r := f.tryCompareAndChain(node, dest); r != regNone {
			return r
		}
	}
	if r := f.tryLinearIntegerTree(node, dest); r != regNone {
		return r
	}
	if operation == opAnd {
		if r := f.tryBitfieldPair(node, dest); r != regNone {
			return r
		}
	}
	w := node.st.typ.is64()
	left := f.s.arg0(node)
	right := f.s.arg1(node)
	// Preserve WebAssembly left-to-right trap order before any path condenses
	// right ahead of left.
	if f.treeMayTrap(left) && f.treeMayTrap(right) {
		f.materialize(left)
	}
	if operation == opAdd {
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
	if operation.commutative() &&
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
	if operation == opAdd || operation == opSub {
		if r := f.tryMulAddFuse(node, dest, w); r != regNone {
			return r
		}
	}

	// Prefer the exact extended-register cover before the generic three-operand
	// local sink. Both accept a borrowed destination source, but UXTW folds the
	// conversion too and therefore emits one instruction instead of two.
	if operation == opAdd {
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
	if operation == opAdd {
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
	if operation == opMul {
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
		savedPinned := f.pinned
		f.pinned = f.pinned.add(dest)
		lr, owned := f.materializeRead(left)
		f.pinned = savedPinned
		f.aluRR3(operation, dest, lr, dest, w)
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
	savedPinned := f.pinned
	rightReleaseAfter := regNone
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
			f.pinned = savedPinned
			f.aluRR3(operation, dest, lr, dest, w)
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
		if operation == opAdd && leaRightOK(right) {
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
		f.aluRR3(operation, dest, left.st.reg, right.st.reg, w)
		f.pinned = savedPinned
		f.release(rightReleaseAfter)
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		f.stats.peep("borrowed-binary-result")
		return dest
	}

	if dest != regNone {
		if r := f.tryOwnedResultSink(node, left, right, dest); r != regNone {
			f.pinned = savedPinned
			f.release(rightReleaseAfter)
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
		if operation == opAdd && left.elemKind() == ekValue && (left.st.kind == stLocalReg || left.st.kind == stGlobReg) && leaRightOK(right) {
			dest = f.allocReg(0)
			f.emitLeaAdd(dest, left.st.reg, right, w)
			f.pinned = savedPinned
			f.release(rightReleaseAfter)
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			return dest
		}
		dest = f.materialize(left)
		f.pinned = f.pinned.add(dest)
	} else {
		f.pinned = f.pinned.add(dest)
		f.condenseInto(left, dest)
	}
	if operation == opMul {
		f.applyMul(dest, right, w)
	} else {
		f.applyALU(aluTable[operation], dest, right, w)
	}
	f.pinned = savedPinned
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
	// Swap when the right operand is a concrete, nontrapping integer value, OR
	// when the left shift's own argument is a concrete, nontrapping integer value
	// (so evaluating the deferred right subtree first cannot change trap/effect order).
	if !ok && op.commutative() && left.isDeferred() {
		canSwap := right.elemKind() == ekValue &&
			!right.st.typ.isXMM() && right.st.kind != stMemRef && right.st.kind != stFuncRef
		if canSwap && op == opAdd && right.st.kind == stConst {
			// Keep an encodable add immediate in the immediate form. Commuting
			// it into Rn would materialize a constant and lengthen address chains.
			value := right.st.cval
			if node.st.typ == mtI32 {
				value = int64(int32(value))
			}
			if value >= -0xfff && value <= 0xfff || f.shiftedAddSubImmediate(value) {
				return regNone
			}
		}
		if sArg, sKind, sCount, sOK := constShiftOperand(f.s, left, node.st.typ); sOK {
			leftPureVal := sArg != nil && sArg.elemKind() == ekValue &&
				!sArg.st.typ.isXMM() && sArg.st.kind != stMemRef && sArg.st.kind != stFuncRef
			if canSwap || leftPureVal {
				shiftArg, kind, count, ok = sArg, sKind, sCount, true
				left, right = right, left
			}
		}
	}
	if !ok || shiftArg == nil || ((op == opAdd || opSub == op) && kind == a64.RegShiftROR) {
		return regNone
	}
	// Pinning rm across a deferred LHS chains one pinned register per tree
	// level; under tight transient GP budgets, fall back to condenseBinary so
	// intermediate RHS values can spill instead of exhausting minTransientGP.
	if (left.isDeferred() || left.st.kind == stMemRef) && f.unblockedGPCount() <= 4 {
		return regNone
	}

	// This matches condenseBinary's normal realization order: its deferred RHS
	// (the whole shift) is condensed before the LHS. Pin each realized source
	// while obtaining the other so allocator pressure cannot silently reuse it.
	// Preserve left-to-right trap order before realizing shiftArg ahead of left.
	if f.treeMayTrap(left) && f.treeMayTrap(shiftArg) {
		f.materialize(left)
	}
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
	if (left.isDeferred() || left.st.kind == stMemRef) && f.unblockedGPCount() <= 4 {
		return regNone
	}
	if f.treeMayTrap(left) && f.treeMayTrap(inverted) {
		f.materialize(left)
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
		typ := mtI32
		if w {
			typ = mtI64
		}
		if cached, ok := f.cachedIntConst(storage{kind: stConst, typ: typ, cval: int64(disp)}); ok {
			if w {
				f.a.Add64(dst, base, cached)
			} else {
				f.a.Add32(dst, base, cached)
			}
			f.stats.peep("lea-cached-disp")
			return
		}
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

		mask := int64(31)
		if w {
			mask = 63
		}
		if dest == regNone {
			dest = f.materialize(left)
			f.shiftImm(digit, dest, byte(right.st.cval&mask), w)
		} else {
			savedPinned := f.pinned
			f.pinned = f.pinned.add(dest)
			f.condenseInto(left, dest)
			f.shiftImm(digit, dest, byte(right.st.cval&mask), w)
			f.pinned = savedPinned
		}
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
	savedPinned := f.pinned
	f.pinned = f.pinned.add(val)
	f.condenseInto(left, val)
	cnt := f.materialize(right)
	f.pinned = f.pinned.add(cnt)
	f.shiftVar(digit, val, cnt, w)
	f.pinned = savedPinned
	f.release(cnt)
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

func isFusableMul(s *stack, e *elem) bool {
	if e == nil || e.elemKind() != ekDeferred || e.deferredOp() != opMul {
		return false
	}
	arg0, arg1 := s.arg0(e), s.arg1(e)
	return arg0 != nil && arg1 != nil &&
		(arg0.elemKind() == ekValue && arg1.elemKind() == ekValue ||
			pureMulAddOperand(s, arg0, 8) && pureMulAddOperand(s, arg1, 8))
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
	if mul == nil || (addend.elemKind() != ekValue && !pureMulAddOperand(f.s, addend, 8)) {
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
	// Ensure enough unblocked transient GP registers remain to materialize the
	// three operands (plus nested mulAddReadOperand headroom) without exhausting
	// the transient GP floor.
	needGP := 3
	if addend.isDeferred() || f.s.arg0(mul).isDeferred() || f.s.arg1(mul).isDeferred() {
		needGP = 4
	}
	if f.unblockedGPCount() < needGP {
		return regNone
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
		switch {
		case ownN:
			d, ownN = n, false
		case ownM:
			d, ownM = m, false
		case ownRa:
			d, ownRa = ra, false
		default:
			d = f.allocReg(0)
		}
	}
	if node.deferredOp() == opAdd {
		f.madd(d, n, m, ra, w)
	} else {
		f.msub(d, n, m, ra, w)
	}
	f.pinned = savedPinned
	if ownN && n != d {
		f.release(n)
	}
	if ownM && m != n && m != d {
		f.release(m)
	}
	if ownRa && ra != n && ra != m && ra != d {
		f.release(ra)
	}
	f.stats.peep("mul-add-fuse")
	f.consumeBlockBelow(node)
	f.occupy(node, d)
	return d
}

// condenseInto materializes value/deferred elem e into the specific register dest
// (the target-hint / in-place path — the left spine of an accumulator writes
// straight into dest).
func (f *fn) condenseInto(e *elem, dest Reg) {
	if regallocCheckEnabled {
		f.checkUse(e)
	}
	if e.isDeferred() {
		result := f.condense(e, dest)
		// Some lowerings need a temporary when dest is also an operand (notably
		// division). The caller requested the value in dest, so finish that move
		// after the operands have been consumed.
		if result != dest {
			f.a.MovReg64(dest, result)
			f.release(result)
			f.invalidateFrameForwardReg(dest)
			f.regUser[dest] = f.s.id(e)
			e.st.reg = dest
		}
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
	case stFuncRef:
		f.ld64(dest, linMemReg, -int32(offFuncRefDescPtr))
		f.trapIfZero(dest, true, true, trapIndirectOOB)
		f.leaDisp(dest, dest, int32((e.st.index()+1)*runtime.FuncRefDescBytes), true)
	case stFPSpill:
		f.a.FmovToGpr(dest, e.st.reg, e.st.typ == mtI64)
		f.releaseF(e.st.reg)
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
	case stFPSpill:
		vr := right.st.reg
		t := f.allocReg(maskOf(dest))
		f.a.FmovToGpr(t, vr, right.st.typ == mtI64)
		f.fregUser[vr] = nilNodeID
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.aluRR(enc.op, dest, t, w)
		f.release(t)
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
		r := f.memRefValueAvoid(right, maskOf(dest))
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
	case stFPSpill:
		vr := right.st.reg
		t := f.allocReg(maskOf(dest))
		f.a.FmovToGpr(t, vr, right.st.typ == mtI64)
		f.fregUser[vr] = nilNodeID
		if regallocCheckEnabled {
			f.checkOccupy(right, t, false)
		}
		f.mulRR(dest, t, w)
		f.release(t)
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
		r := f.memRefValueAvoid(right, maskOf(dest))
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

func fitsImm32(v int64) bool { return v >= -1<<31 && v < 1<<31 }
