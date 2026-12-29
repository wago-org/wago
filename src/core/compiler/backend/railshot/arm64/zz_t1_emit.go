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
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"math/bits"
)

// Match two deferred operations only. The operand arena already gives these
// nodes a single consumer; no use lists or extra compiler storage are needed.
func (f *zT1Body) tryBitfieldPair(node *elem, dest Reg) Reg {
	op := node.deferredOp()
	if op != opAnd && op != opShl && op != opShrS && op != opShrU {
		return regNone
	}
	left, right := f.s.arg0(node), f.s.arg1(node)
	if op == opAnd && left.elemKind() == ekValue && left.st.kind == stConst {
		left, right = right, left
	}
	if right.elemKind() != ekValue || right.st.kind != stConst || left.elemKind() != ekDeferred || left.st.typ != node.st.typ {
		return regNone
	}
	innerOp := left.deferredOp()
	if innerOp != opAnd && innerOp != opShl && innerOp != opShrU {
		return regNone
	}
	src, constant := f.s.arg0(left), f.s.arg1(left)
	if innerOp == opAnd && src.elemKind() == ekValue && src.st.kind == stConst {
		src, constant = constant, src
	}
	if constant.elemKind() != ekValue || constant.st.kind != stConst {
		return regNone
	}
	width := uint64(32)
	if node.st.typ.is64() {
		width = 64
	}
	countMask := width - 1
	var immr, imms uint64
	signed := false
	lowMaskWidth := func(v int64) int {
		m := uint64(v)
		if width == 32 {
			m = uint64(uint32(v))
		}
		if m == 0 || m&(m+1) != 0 {
			return 0
		}
		return bits.OnesCount64(m)
	}
	switch {
	case op == opAnd && innerOp == opShrU:
		n := lowMaskWidth(right.st.cval)
		shift := uint64(constant.st.cval) & countMask
		if n == 0 || shift == 0 {
			return regNone
		}
		immr = shift
		imms = min(width-1, shift+uint64(n)-1)
	case op == opShrU && innerOp == opAnd:
		// Bits below the shift are discarded. The remaining mask must be a
		// nonzero contiguous low field. Truncate before shifting for i32.
		mask := uint64(constant.st.cval)
		if width == 32 {
			mask = uint64(uint32(mask))
		}
		shift := uint64(right.st.cval) & countMask
		n := lowMaskWidth(int64(mask >> shift))
		if shift == 0 || n == 0 {
			return regNone
		}
		immr = shift
		imms = shift + uint64(n) - 1
		f.stats.peep("bitfield-mask-before-shift")
	case op == opAnd && innerOp == opShl:
		mask := uint64(right.st.cval)
		if width == 32 {
			mask = uint64(uint32(mask))
		}
		shift := uint64(constant.st.cval) & countMask
		n := lowMaskWidth(int64(mask >> shift))
		if shift == 0 || n == 0 {
			return regNone
		}
		immr = (width - shift) & countMask
		imms = min(width-shift, uint64(n)) - 1
	case op == opShl && innerOp == opAnd:
		n := lowMaskWidth(constant.st.cval)
		shift := uint64(right.st.cval) & countMask
		if n == 0 || shift == 0 {
			return regNone
		}
		immr = (width - shift) & countMask
		imms = min(width-shift, uint64(n)) - 1
	case (op == opShrS || op == opShrU) && innerOp == opShl:
		l := uint64(constant.st.cval) & countMask
		r := uint64(right.st.cval) & countMask
		if l == 0 || r == 0 {
			return regNone
		}
		immr = (r - l) & countMask
		imms = width - l - 1
		signed = op == opShrS
	default:
		return regNone
	}
	saved := f.pinned
	source, owned := f.materializeRead(src)
	f.pinned = f.pinned.add(source)
	if dest == regNone {
		if owned {
			dest = source
		} else {
			dest = f.allocReg(maskOf(source))
		}
	}
	f.a.Bitfield(dest, source, uint8(immr), uint8(imms), signed, width == 32)
	f.pinned = saved
	if owned && source != dest {
		f.release(source)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	f.stats.peep("bitfield-pair")
	return dest
}

// condense emits the deferred node's value into a register. dest is a target
// register the result must land in (target hint, e.g. a local's register) or
// regNone to pick a fresh one. Returns the register now holding the value and
// converts `node` into that value on the stack (its operands are consumed).
func (f *zT1Body) condense(node *elem, dest Reg) Reg {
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
func (f *zT1Body) condenseBinary(node *elem, dest Reg) Reg {
	// Failed selectors leave the parent operation intact; successful ones return.
	operation := node.deferredOp()
	w := node.st.typ.is64()
	left := f.s.arg0(node)
	right := f.s.arg1(node)
	// Preserve WebAssembly left-to-right trap order before any path condenses
	// right ahead of left.
	if f.treeMayTrap(left) && f.treeMayTrap(right) {
		f.materialize(left)
	}
	if !f.coldLarge {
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
		if operation == opAdd {
			if r := f.tryIncrementIfZero(node, left, right, dest); r != regNone {
				return r
			}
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

	if !f.coldLarge {
		if r := f.tryInvertedLogical(node, left, right, dest); r != regNone {
			return r
		}
		if operation == opAdd || operation == opSub {
			if r := f.tryMulAddFuse(node, dest, w); r != regNone {
				return r
			}
		}
		if operation == opAdd {
			if r := f.trySignedExtendAdd(node, left, right, dest); r != regNone {
				return r
			}
			if r := f.tryUxtwAdd(node, left, right, dest); r != regNone {
				return r
			}
		}
		if f.opt(optThreeOpSink) && dest != regNone && left.elemKind() == ekValue &&
			(left.st.kind == stLocalReg || left.st.kind == stGlobReg) &&
			(right.elemKind() == ekValue || (right.isDeferred() && (isUnary(right.deferredOp()) || isConvert(right.deferredOp())))) {
			if f.tryThreeOperandLocalSink(node, dest, left, right, w) {
				return dest
			}
		}
		if operation == opAdd {
			if r := f.tryLeaScaledAdd(node, left, right, dest); r != regNone {
				return r
			}
		}
		if r := f.tryShiftedRegisterALU(node, left, right, dest); r != regNone {
			return r
		}
		if operation == opMul {
			if r := f.tryLeaMul(node, left, right, dest); r != regNone {
				return r
			}
			if r := f.tryRegisterMultiply(node, left, right, dest); r != regNone {
				return r
			}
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
func (f *zT1Body) tryThreeOperandLocalSink(node *elem, dest Reg, left, right *elem, w bool) bool {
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
func (f *zT1Body) tryLeaScaledAdd(node, left, right *elem, dest Reg) Reg {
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
func (f *zT1Body) tryShiftedRegisterALU(node, left, right *elem, dest Reg) Reg {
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

func (f *zT1Body) tryInvertedLogical(node, left, right *elem, dest Reg) Reg {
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
func (f *zT1Body) tryUxtwAdd(node, left, right *elem, dest Reg) Reg {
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

func (f *zT1Body) trySignedExtendAdd(node, left, right *elem, dest Reg) Reg {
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

func (f *zT1Body) signedAddOperand(value *elem) (*elem, uint8) {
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
func (f *zT1Body) tryLeaMul(node, left, right *elem, dest Reg) Reg {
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
func (f *zT1Body) emitLeaAdd(dst, base Reg, right *elem, w bool) {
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
func (f *zT1Fn) leaDisp(dst, base Reg, disp int32, w bool) {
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
func (f *zT1Fn) addDisp(dst, base Reg, disp int32, w bool) {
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
func (f *zT1Body) condenseShift(node *elem, dest Reg) Reg {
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
func (f *zT1Body) shiftImm(k shiftKind, dst Reg, cnt byte, w bool) {
	f.shiftImmFrom(k, dst, dst, cnt, w)
}

func (f *zT1Body) shiftImmFrom(k shiftKind, dst, src Reg, cnt byte, w bool) {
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
func (f *zT1Body) tryIncrementIfZero(node, left, right *elem, dest Reg) Reg {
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
func (f *zT1Body) tryMulAddFuse(node *elem, dest Reg, w bool) Reg {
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
func (f *zT1Body) condenseInto(e *elem, dest Reg) {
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
func (f *zT1Body) applyALU(enc aluEnc, dest Reg, right *elem, w bool) {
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
func (f *zT1Body) aluRR(op wOp, dest, src Reg, w bool) {
	f.aluRR3(op, dest, dest, src, w)
}

// aluRR3 emits the three-register form `dest = left <op> right`.  Unlike the
// in-place convenience wrapper above, it preserves left; this is what lets a
// local.set sink consume a borrowed pinned local without a copy.
func (f *zT1Body) aluRR3(op wOp, dest, left, right Reg, w bool) {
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
func (f *zT1Body) aluImm(op wOp, dest Reg, cval int64, w bool) bool {
	return f.aluImm3(op, dest, dest, cval, w)
}

// aluImm3 is aluImm with an independent left input. It is used for the same
// local-set sink as aluRR3, so immediate arithmetic retains the one-instruction
// form rather than first copying the source local into the destination.
func (f *zT1Body) aluImm3(op wOp, dest, left Reg, cval int64, w bool) bool {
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
func (f *zT1Body) addFoldImm3(dest, base Reg, v int64, w bool) bool {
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
func (f *zT1Body) applyMul(dest Reg, right *elem, w bool) {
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
func (f *zT1Body) mulRR(dest, src Reg, w bool) {
	if w {
		f.a.Mul64(dest, dest, src)
	} else {
		f.a.Mul32(dest, dest, src)
	}
}

// Keep an immediately following compare away from the last word of a
// sixteen-byte block after a shorter arithmetic cover. This bounded emitter
// hint expires as soon as any other instruction is emitted.
func (f *zT1Fn) padCompareAfterShortALU() {
	if shiftedALUComparePaddingEnabled && !f.policy.CompactNative &&
		f.a.Len() == f.shiftedALUShortEnd && f.a.Len()&15 == 12 {
		f.a.Nop()
		f.stats.peep("short-alu-compare-padding")
	}
}

// cmpRR emits a register-register compare of the correct width (SUBS XZR,x,y).
func (f *zT1Fn) cmpRR(x, y Reg, w bool) {
	f.padCompareAfterShortALU()
	if w {
		f.a.CmpReg64(x, y)
	} else {
		f.a.CmpReg32(x, y)
	}
}

// cmpConst shares width-correct signed immediate admission between standalone
// comparisons and flags consumed directly by branches/selects.
func (f *zT1Body) cmpConst(x Reg, st storage, wide bool) {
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
func (f *zT1Fn) cmpImm(x Reg, imm uint32, w bool) {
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
func (f *zT1Fn) cmpImmS(x Reg, cval int64, w bool) {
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

func (f *zT1Fn) shiftedAddSubImmediate(v int64) bool {
	return shiftedAddSubImmediateEnabled &&
		f.policy.CompactNative &&
		fitsShiftedAddSubImmediate(v)
}

func (f *zT1Body) fitsAddSubImmediate(v int64) bool {
	return fitsAddSubImm12(v) || f.shiftedAddSubImmediate(v)
}

// consumeBlockBelow unlinks every physical stack element of node's valent block
// that sits below node (its operand sub-trees), leaving node as the top.
func (f *zT1Body) consumeBlockBelow(node *elem) {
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

// Arithmetic is collected modulo 2^32. Borrowed current-local reads have no
// observable effects; captured older reads, globals, memory, and trapping nodes
// fall back. Fixed scratch and a node budget bound planning cost.
func (w *linearIntegerTree) collect(e *elem, scale uint32) bool {
	if e == nil || w.budget == 0 || e.st.typ != mtI32 {
		return false
	}
	w.budget--
	if e.elemKind() == ekValue {
		if e.st.kind == stConst {
			w.constant += uint32(e.st.cval) * scale
			return true
		}
		if e.st.kind != stLocalReg && e.st.kind != stLocalRef {
			return false
		}
		for i := 0; i < w.count; i++ {
			t := &w.terms[i]
			if t.index == e.st.aux {
				t.coefficient += scale
				t.reads++
				return true
			}
		}
		if w.count == len(w.terms) {
			return false
		}
		w.terms[w.count] = linearIntegerTerm{source: e, coefficient: scale, index: e.st.aux, reads: 1}
		w.count++
		return true
	}
	if !e.isDeferred() {
		return false
	}
	a, b := w.f.s.arg0(e), w.f.s.arg1(e)
	w.operations++
	switch e.deferredOp() {
	case opAdd:
		return w.collect(a, scale) && w.collect(b, scale)
	case opSub:
		return w.collect(a, scale) && w.collect(b, -scale)
	case opMul:
		if a != nil && a.elemKind() == ekValue && a.st.kind == stConst {
			a, b = b, a
		}
		if b == nil || b.elemKind() != ekValue || b.st.kind != stConst {
			return false
		}
		return w.collect(a, scale*uint32(b.st.cval))
	case opShl:
		if b == nil || b.elemKind() != ekValue || b.st.kind != stConst {
			return false
		}
		return w.collect(a, scale<<(uint32(b.st.cval)&31))
	}
	return false
}

func (f *zT1Body) tryLinearIntegerTree(node *elem, dest Reg) Reg {
	if !f.opt(optLinearIntegerTree) || !f.hasLoop || node.st.typ != mtI32 || node.deferredDepth() < 2 || (node.deferredOp() != opAdd && node.deferredOp() != opSub) || len(f.customInstructions) != 0 {
		return regNone
	}
	sc := f.scratchState()
	if sc.linearTreePlan == nil {
		sc.linearTreePlan = new(linearIntegerTree)
	}
	w := sc.linearTreePlan
	if w.f != nil {
		// Register allocation during an accepted cover can condense another
		// tree. A nested attempt must not replace the active plan.
		w = new(linearIntegerTree)
	}
	*w = linearIntegerTree{f: f.zT1Fn, budget: 64}
	result := f.tryLinearIntegerPlan(node, dest, w)
	*w = linearIntegerTree{}
	return result
}

func (f *zT1Body) tryLinearIntegerPlan(node *elem, dest Reg, w *linearIntegerTree) Reg {
	if !w.collect(node, 1) {
		return regNone
	}
	nonzero, duplicate := 0, false
	for _, t := range w.terms[:w.count] {
		if t.coefficient != 0 {
			nonzero++
		}
		duplicate = duplicate || t.reads > 1
	}
	if duplicate && nonzero == 2 && w.operations >= 3 && w.constant == 0 {
		if result := f.emitLinearIntegerPair(node, dest, w); result != regNone {
			return result
		}
	}
	// Require repeated sources and at least three eliminated arithmetic nodes.
	if node.deferredDepth() < 4 || !duplicate || w.operations < nonzero*2+3 {
		return regNone
	}
	// Keep every surviving borrowed source live while materializing stack locals.
	// Reserve room for those loads plus the result and coefficient before emitting
	// anything: unlike the original tree, this cover holds all sources at once.
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	needed := 2
	for _, t := range w.terms[:w.count] {
		if t.coefficient == 0 {
			continue
		}
		if t.source.st.kind == stLocalReg {
			blocked = blocked.add(t.source.st.reg)
		} else {
			needed++
		}
	}
	available := 0
	for _, r := range gpAlloc {
		if !blocked.has(r) {
			available++
		}
	}
	if available < needed {
		return regNone
	}
	savedPins := f.pinned
	for i := 0; i < w.count; i++ {
		t := &w.terms[i]
		if t.coefficient == 0 {
			continue
		}
		t.reg, t.owned = f.materializeRead(t.source)
		f.pinned = f.pinned.add(t.reg)
	}
	result := dest
	for _, t := range w.terms[:w.count] {
		if t.coefficient != 0 && t.reg == result {
			result = regNone
			break
		}
	}
	if result == regNone {
		result = f.allocReg(0)
	}
	f.a.MovImm32(result, int32(w.constant))
	coefficient := regNone
	for _, t := range w.terms[:w.count] {
		c := t.coefficient
		if c == 0 {
			continue
		}
		switch {
		case c == 1:
			f.a.Add32(result, result, t.reg)
		case c == ^uint32(0):
			f.a.Sub32(result, result, t.reg)
		case c&(c-1) == 0:
			f.a.AddShifted(result, result, t.reg, uint8(bits.TrailingZeros32(c)), true)
		default:
			if coefficient == regNone {
				coefficient = f.allocReg(maskOf(result))
			}
			f.a.MovImm32(coefficient, int32(c))
			f.a.Madd32(result, t.reg, coefficient, result)
		}
	}
	if coefficient != regNone {
		f.release(coefficient)
	}
	if dest != regNone && result != dest {
		f.a.MovReg32(dest, result)
		f.release(result)
		result = dest
	}
	f.pinned = savedPins
	for _, t := range w.terms[:w.count] {
		if t.coefficient != 0 && t.owned && t.reg != result {
			f.release(t.reg)
		}
	}
	f.stats.peep("linear-integer-tree")
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

func discountShiftedImmediateHint(consumer byte, value int64) bool {
	if !shiftedImmediateHintFilterEnabled || !shiftedAddSubImmediateEnabled || !ordinaryShiftedImmediateEnabled || !fitsShiftedAddSubImmediate(value) {
		return false
	}
	return consumer == 0x6a || consumer == 0x6b || consumer == 0x7c || consumer == 0x7d
}

// Reuse the existing scan's direct-load reuse bit as a cost hint, not as a
// semantic assertion about every value ever assigned to a mutable local.
func reusedAddressLocalMaskForHints(h *funcHintView) uint64 {
	if !shiftedALUImmediateEnabled || !h.flags.has(hintTouchesMemory) {
		return 0
	}
	var mask uint64
	for i, score := range h.localScore[:min(len(h.localScore), 64)] {
		if score&localScoreParamAddressReuse != 0 {
			mask |= uint64(1) << uint(i)
		}
	}
	return mask
}

// The ordinary RHS realization has already completed before this cover runs.
// Both remaining inputs are concrete registers, so the ALU can read them before
// writing a distinct requested result without first copying the owned left.
func (f *zT1Body) tryOwnedResultSink(node, left, right *elem, dest Reg) Reg {
	op := node.deferredOp()
	switch op {
	case opAdd, opSub, opOr, opXor:
	default:
		return regNone
	}
	if !ownedResultSinkEnabled || !f.opt(optThreeOpSink) || dest == regNone ||
		left.elemKind() != ekValue || left.st.kind != stReg || left.st.reg == dest ||
		right.elemKind() != ekValue {
		return regNone
	}
	switch right.st.kind {
	case stReg, stLocalReg, stGlobReg:
	default:
		return regNone
	}
	f.aluRR3(op, dest, left.st.reg, right.st.reg, node.st.typ.is64())
	f.release(left.st.reg)
	if right.st.kind == stReg && right.st.reg != dest {
		f.release(right.st.reg)
	}
	f.stats.peep("owned-result-sink")
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	return dest
}

// threadJumpTables rewrites br_table jump-table offsets that point to pure
// unconditional B trampolines so BR jumps directly to the final case target,
// eliminating the second branch on every VM/parser dispatch.
func (f *zT1Body) threadJumpTables() {
	sc := f.scratchState()
	if len(sc.reuseData) == 0 {
		return
	}
	b := f.a.B
	n := len(b) &^ 3
	for _, r := range sc.reuseData {
		if !r.jump || r.start < 0 || r.end > n || r.start >= r.end {
			continue
		}
		for pos := r.start; pos+4 <= r.end; pos += 4 {
			off := int(int32(binary.LittleEndian.Uint32(b[pos:])))
			target := r.start + off
			cur := target
			for hop := 0; hop < 4 && cur >= 0 && cur+4 <= n; hop++ {
				w := binary.LittleEndian.Uint32(b[cur:])
				if w>>26 != 0x05 {
					break
				}
				imm26 := int32(w<<6) >> 6
				next := cur + int(imm26)*4
				if next < 0 || next >= n || next == cur {
					break
				}
				cur = next
			}
			if cur != target {
				binary.LittleEndian.PutUint32(b[pos:], uint32(int32(cur-r.start)))
				f.stats.peep("br-table-direct-target")
			}
		}
	}
}

// spStoreImm / spLoadImm decode an unsigned-offset SP-relative STR/LDR of a full
// 32- or 64-bit GPR, returning the transferred register, the byte offset, and
// whether it is 64-bit.
func spStoreImm(w uint32) (rt Reg, off int, w64, ok bool) {
	switch {
	case w&0xFFC00000 == 0xF9000000: // STR Xt,[SP,#imm]
		w64 = true
	case w&0xFFC00000 == 0xB9000000: // STR Wt,[SP,#imm]
	default:
		return 0, 0, false, false
	}
	if (w>>5)&0x1F != 31 { // base must be SP
		return 0, 0, false, false
	}
	scale := 4
	if w64 {
		scale = 8
	}
	return Reg(w & 0x1F), int((w>>10)&0xFFF) * scale, w64, true
}

func spLoadImm(w uint32) (rt Reg, off int, w64, ok bool) {
	switch {
	case w&0xFFC00000 == 0xF9400000: // LDR Xt,[SP,#imm]
		w64 = true
	case w&0xFFC00000 == 0xB9400000: // LDR Wt,[SP,#imm]
	default:
		return 0, 0, false, false
	}
	if (w>>5)&0x1F != 31 {
		return 0, 0, false, false
	}
	scale := 4
	if w64 {
		scale = 8
	}
	return Reg(w & 0x1F), int((w>>10)&0xFFF) * scale, w64, true
}

// rdWord/wrWord read and write a little-endian 32-bit instruction word.
func rdWord(b []byte, pc int) uint32 {
	return binary.LittleEndian.Uint32(b[pc:])
}

func wrWord(b []byte, pc int, w uint32) {
	binary.LittleEndian.PutUint32(b[pc:], w)
}

func branchTarget(pc int, w uint32) (int, bool) {
	if w&0x1c000000 != 0x14000000 {
		return 0, false
	}
	return decodeBranchTarget(pc, w)
}

func decodeBranchTarget(pc int, w uint32) (int, bool) {
	switch {
	case w&0xFC000000 == 0x14000000, w&0xFC000000 == 0x94000000: // B / BL (imm26)
		d := int(w & 0x03FFFFFF)
		if d&(1<<25) != 0 {
			d -= 1 << 26
		}
		return pc + d*4, true
	case w&0xFF000010 == 0x54000000: // B.cond (imm19)
		return pc + imm19(w)*4, true
	case w&0x7E000000 == 0x34000000: // CBZ/CBNZ (imm19)
		return pc + imm19(w)*4, true
	case w&0x7E000000 == 0x36000000: // TBZ/TBNZ (imm14)
		d := int((w >> 5) & 0x3FFF)
		if d&(1<<13) != 0 {
			d -= 1 << 14
		}
		return pc + d*4, true
	}
	return 0, false
}

func imm19(w uint32) int {
	d := int((w >> 5) & 0x7FFFF)
	if d&(1<<18) != 0 {
		d -= 1 << 19
	}
	return d
}

func (f *zT1Fn) truncateNativeCode(n int)            { f.a.B = f.a.B[:n] }
func (f *zT1Body) recordRepeatedWasmStores(int, int) {}

var (
	repeatedStoreRegionEnabled   = true
	repeatedNativeAddressEnabled = true
	takenZeroBranchEnabled       = true
	guardedBooleanXorEnabled     = true
	csetLineageEnabled           = true
	arithmeticTeeBranchEnabled   = true
	affineSwapForwardEnabled     = true
	wideReciprocalReuseEnabled   = true
)

type guardedIntegerEffects struct {
	reads, writes           uint32
	wide, flags, readsFlags bool
	copy                    bool
}

func guardedIntegerWord(w uint32) (x guardedIntegerEffects, ok bool) {
	x.wide = w&0x80000000 != 0
	reg := func(r uint32) uint32 { return (uint32(1) << r) & 0x7fffffff }
	rd, rn, rm := w&31, w>>5&31, w>>16&31
	x.writes = reg(rd)
	switch {
	case w == nopWord:
		x.writes = 0
	case w&0x1f800000 == 0x12800000:
		op := w >> 29 & 3
		if op == 1 || !x.wide && w>>21&3 > 1 {
			return x, false
		}
		if op == 3 {
			x.reads = reg(rd)
		}
	case w&0x1f000000 == 0x0a000000:
		if !x.wide && w>>10&63 >= 32 {
			return x, false
		}
		x.reads, x.flags = reg(rn)|reg(rm), w>>29&3 == 3
		x.copy = w&0x7fe0ffe0 == 0x2a0003e0
	case w&0x1f800000 == 0x12000000:
		if rd == 31 && w>>29&3 != 3 {
			return x, false
		}
		if !x.wide && w&(1<<22) != 0 {
			return x, false
		}
		encoded := (w>>22&1)<<6 | (^w >> 10 & 63)
		level := uint32(0)
		for encoded > 1 {
			encoded >>= 1
			level++
		}
		if level < 1 || w>>10&((1<<level)-1) == (1<<level)-1 {
			return x, false
		}
		x.reads, x.flags = reg(rn), w>>29&3 == 3
	case w&0x1f800000 == 0x11000000:
		if rn == 31 || rd == 31 && w&(1<<29) == 0 {
			return x, false
		}
		x.reads, x.flags = reg(rn), w&(1<<29) != 0
	case w&0x1f200000 == 0x0b000000:
		if w>>22&3 == 3 || !x.wide && w>>10&63 >= 32 {
			return x, false
		}
		x.reads, x.flags = reg(rn)|reg(rm), w&(1<<29) != 0
	case w&0x7fe00000 == 0x1b000000:
		x.reads = reg(rn) | reg(rm) | reg(w>>10&31)
	case w&0x1f800000 == 0x13000000:
		if w>>29&3 == 3 || (w>>22&1 != w>>31) || !x.wide && (w>>16&63 >= 32 || w>>10&63 >= 32) {
			return x, false
		}
		x.reads = reg(rn)
		if w>>29&3 == 1 {
			x.reads |= reg(rd)
		}
	case w&0x7fff0fe0 == 0x1a9f07e0:
		x.readsFlags = true
	case w&0x1fe00000 == 0x1a800000:
		if w&(1<<29) != 0 || w&(1<<11) != 0 {
			return x, false
		}
		x.readsFlags = true
		x.reads = reg(rn) | reg(rm)
	default:
		return x, false
	}
	return x, true
}

// Finish independent pure products after the caller has realized pending
// effects in bytecode order. This reduces live factors on a crowded operand
// stack. Exclude the current address/value root to preserve its consumer cover.
// The walk and pure arithmetic cover have fixed bounds; no trapping operation
// moves across another effect.
func (f *zT1Body) finishCrowdedProducts() {
	var roots [64]*elem
	n := 0
	for root := f.s.back(); root != f.s.head && root != nil && n < len(roots); root = f.s.prev(f.s.baseOfValentBlock(root)) {
		roots[n] = root
		n++
	}
	if n < 2 {
		return
	}
	for i := n - 1; i > 0; i-- {
		root := roots[i]
		if root.isDeferred() && root.deferredOp() == opMul && pureMulAddOperand(f.s, root, 4) {
			f.materialize(root)
			f.stats.peep("crowded-product-finish")
		}
	}
}

// MUL reads both sources before writing its destination. Concrete register
// operands therefore need no private copy, including two reads of the same pin.
// Leave deferred and memory operands on the established realization path.
func (f *zT1Body) tryRegisterMultiply(node, left, right *elem, dest Reg) Reg {
	if !f.opt(optThreeOpSink) {
		return regNone
	}
	for _, e := range []*elem{left, right} {
		if e.elemKind() != ekValue {
			return regNone
		}
		switch e.st.kind {
		case stReg, stLocalReg, stGlobReg:
		default:
			return regNone
		}
	}
	savedPins := f.pinned
	rn, ownRN := f.materializeRead(left)
	f.pinned = f.pinned.add(rn)
	rm, ownRM := f.materializeRead(right)
	f.pinned = f.pinned.add(rm)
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
	f.aluRR3(opMul, rd, rn, rm, node.st.typ.is64())
	f.pinned = savedPins
	if ownRN && rn != rd {
		f.release(rn)
	}
	if ownRM && rm != rd && rm != rn {
		f.release(rm)
	}
	f.stats.peep("register-multiply")
	f.consumeBlockBelow(node)
	f.occupy(node, rd)
	return rd
}

// scanSelectGroup proves one unchanged bitmask controls a bounded pure update
// chain. A private reader and fixed-size abstract stack keep compile work bounded.
func (f *zT1Body) scanSelectGroup(reader *wasm.Reader, destination int) (selectGroupPlan, bool) {
	r := *reader
	var values [16]selectGroupValue
	values[0] = selectGroupValue{kind: 1, local: destination}
	depth, updates, totalCost := 1, 0, 0
	maskLocal := -1
	union := uint32(0)
	pending := false
	for instructions := 0; instructions < 200 && r.HasNext(); instructions++ {
		op, err := r.Byte()
		if err != nil {
			break
		}
		switch op {
		case 0x20:
			x, err := r.U32()
			if err != nil || int(x) >= f.nLocals || f.localType[x] != mtI32 || depth == len(values) {
				return selectGroupPlan{}, false
			}
			values[depth] = selectGroupValue{kind: 1, local: int(x)}
			depth++
		case 0x41:
			v, err := r.I32()
			if err != nil || depth == len(values) {
				return selectGroupPlan{}, false
			}
			values[depth] = selectGroupValue{kind: 2, mask: uint32(v)}
			depth++
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78:
			if depth < 2 || pending {
				return selectGroupPlan{}, false
			}
			a, b := values[depth-2], values[depth-1]
			cost := 1
			if op == 0x6c {
				cost = 4
			}
			value := selectGroupValue{kind: 4, cost: a.cost + b.cost + cost}
			if op == 0x71 {
				if a.kind == 2 {
					a, b = b, a
				}
				if a.kind == 1 && b.kind == 2 && b.mask != 0 {
					value.kind = 3
					value.local = a.local
					value.mask = b.mask
				}
			}
			values[depth-2] = value
			depth--
		case 0x1b:
			if depth != 3 || pending {
				return selectGroupPlan{}, false
			}
			yes, no, condition := values[0], values[1], values[2]
			if no.kind != 1 || no.local != destination || condition.kind != 3 || condition.local == destination {
				return selectGroupPlan{}, false
			}
			if maskLocal >= 0 && maskLocal != condition.local {
				return selectGroupPlan{}, false
			}
			maskLocal = condition.local
			union |= condition.mask
			totalCost += yes.cost
			updates++
			depth = 1
			values[0] = selectGroupValue{kind: 5}
			pending = true
		case 0x21, 0x22:
			x, err := r.U32()
			if err != nil || int(x) != destination || !pending || depth != 1 {
				return selectGroupPlan{}, false
			}
			pending = false
			if op == 0x21 {
				if updates >= 3 && totalCost >= 24 && bits.OnesCount32(union) >= 6 {
					return selectGroupPlan{end: r.Offset(), maskLocal: maskLocal, mask: union}, true
				}
				return selectGroupPlan{}, false
			}
			values[0] = selectGroupValue{kind: 1, local: destination}
		default:
			return selectGroupPlan{}, false
		}
	}
	return selectGroupPlan{}, false
}

func (f *zT1Body) beginSelectGroup(reader *wasm.Reader) {
	if !f.opt(optSelectGroupGuard) || f.selectGroupEnd != 0 || f.unreachable || f.usesCalls || f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 {
		return
	}
	top := f.s.back()
	if top == nil || top.elemKind() != ekValue || top.st.kind != stLocalReg || top.st.typ != mtI32 {
		return
	}
	destination := top.st.index()
	if destination < f.nParams || !f.canonicalI32Local(destination) {
		return
	}
	if _, floating, pinned := f.pinReg(destination); !pinned || floating {
		return
	}
	plan, okay := f.scanSelectGroup(reader, destination)
	if !okay {
		return
	}
	maskReg, floating, pinned := f.pinReg(plan.maskLocal)
	if !pinned || floating {
		return
	}
	// A pinned declared local may still represent a lazy zero. The guard
	// reads it before the first local.get in the group can recover it.
	f.recoverLocal(plan.maskLocal)
	f.flushBelow(top)
	f.invalidateGlobalsCache()
	f.invalidateStoreForward()
	f.invalidateBoundsCert()
	f.emitSelectGroupGuard(plan, maskReg, destination)
}

// ARM64 shifted arithmetic covers 1 +/- 2^k at the operation's wrapping width.
// Keep the existing 3/5/9 selection as the same-binary qualification control.
func shiftedIntegerMultiplyForm(value int64, wide bool) (shift uint8, subtract, ok bool) {
	switch value {
	case 3:
		return 1, false, true
	case 5:
		return 2, false, true
	case 9:
		return 3, false, true
	}
	if !shiftedIntegerMultiplyEnabled {
		return 0, false, false
	}
	c := uint64(value)
	if !wide {
		c = uint64(uint32(c))
	}
	plus, minus := c-1, uint64(1)-c
	if !wide {
		plus = uint64(uint32(plus))
		minus = uint64(uint32(minus))
	}
	if plus != 0 && plus&(plus-1) == 0 {
		return uint8(bits.TrailingZeros64(plus)), false, true
	}
	if minus != 0 && minus&(minus-1) == 0 {
		return uint8(bits.TrailingZeros64(minus)), true, true
	}
	return 0, false, false
}

// selectEvenShiftedIntegerMultiply handles even small multipliers of the form
// ((1 +/- 2^k) << postShift) such as 6, 10, 12, 14, 18, 20, 24, 48, 96, 192.
// These lower to two 1-cycle shifted ALU instructions with zero scratch register
// instead of MOV imm + 3-cycle MUL.
func (f *zT1Body) selectEvenShiftedIntegerMultiply(st storage, wide bool) (shift, postShift uint8, subtract, ok bool) {
	if !shiftedIntegerMultiplyEnabled {
		return 0, 0, false, false
	}
	if _, cached := f.cachedIntConst(st); cached {
		return 0, 0, false, false
	}
	c := uint64(st.cval)
	if !wide {
		c = uint64(uint32(c))
	}
	if c < 6 || c&1 != 0 {
		return 0, 0, false, false
	}
	tz := uint8(bits.TrailingZeros64(c))
	odd := c >> tz
	if odd < 3 {
		return 0, 0, false, false
	}
	// Check odd == 1 + 2^k (e.g. 3, 5, 9, 17) or odd == 2^k - 1? Note: shiftedIntegerMultiply
	// computes x +/- (x << k). For subtract=true, shiftedIntegerMultiply emits SUB dst, x, x, LSL #k
	// which is x * (1 - 2^k), NOT x * (2^k - 1). So only handle odd == 1 + 2^k (subtract=false).
	plus := odd - 1
	if plus != 0 && plus&(plus-1) == 0 {
		k := uint8(bits.TrailingZeros64(plus))
		maxShift := uint8(31)
		if wide {
			maxShift = 63
		}
		if k <= maxShift && tz <= maxShift {
			return k, tz, false, true
		}
	}
	return 0, 0, false, false
}

// A cached multiplier already costs no materialization. Keep its MUL unless
// the coefficient belongs to the established short-shift forms: replacing it
// with a longer shifted ADD can contend with the loop's other integer work.
func (f *zT1Body) selectShiftedIntegerMultiply(st storage, wide bool) (shift uint8, subtract, ok bool) {
	if st.cval != 3 && st.cval != 5 && st.cval != 9 {
		if _, cached := f.cachedIntConst(st); cached {
			return 0, false, false
		}
	}
	return shiftedIntegerMultiplyForm(st.cval, wide)
}

// msub emits `d = ra - n*m` (MSUB), the remainder computation dividend - quot*divisor.
func (f *zT1Body) msub(d, n, m, ra Reg, w bool) {
	if w {
		f.a.Msub64(d, n, m, ra)
	} else {
		f.a.Msub32(d, n, m, ra)
	}
}

// planAffineSum proves the entire function computes a modular affine sum
// starting at zero. Only local reads, constants and nontrapping arithmetic
// may occur before the two recognized local writes and conditional backedge.
func (f *zT1Body) planAffineSum(code []byte) (affineSumPlan, bool) {
	if len(code) < 22 || len(code) > 128 || !f.opt(optLinearIntegerTree) ||
		f.localBase != 0 || len(f.customInstructions) != 0 ||
		f.nParams != 1 || f.ft.Params[0] != wasm.I32 ||
		len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return affineSumPlan{}, false
	}
	r := wasm.ReaderFrom(code)
	var stack [6]affineExpression
	var locals [2]uint32
	top := 0
	for {
		op, err := r.Byte()
		if err != nil {
			return affineSumPlan{}, false
		}
		switch op {
		case 0x20: // local.get
			index, err := r.U32()
			if err != nil || index == 0 || uint64(index) >= uint64(len(f.localType)) || f.localType[index] != mtI32 || top == len(stack) {
				return affineSumPlan{}, false
			}
			slot := 0
			if locals[0] != 0 && locals[0] != index {
				slot++
			}
			if locals[slot] != 0 && locals[slot] != index {
				return affineSumPlan{}, false
			}
			locals[slot] = index
			stack[top] = affineExpression{}
			stack[top].coefficients[slot] = 1
			top++
		case 0x23: // global.get
			index, err := r.U32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			value, ok := f.immutableGlobalValue(index)
			if !ok || value.typ != mtI32 {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value.cval)}
			top++
		case 0x41: // i32.const
			value, err := r.I32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value)}
			top++
		case 0x6a, 0x6b, 0x6c: // add, sub, mul
			if top < 2 {
				return affineSumPlan{}, false
			}
			top--
			value, ok := combineAffine(op, stack[top-1], stack[top])
			if !ok {
				return affineSumPlan{}, false
			}
			stack[top-1] = value
		case 0x71: // and may introduce a parity-controlled affine term
			return f.planParityAffineSum(code)
		case 0x21: // local.set
			accumulator, err := r.U32()
			if err != nil || top != 1 || accumulator == 0 {
				return affineSumPlan{}, false
			}
			counter, ok := f.readAffineSumLatch(&r, accumulator)
			if !ok {
				return affineSumPlan{}, false
			}
			expression := stack[0]
			var scale, accum uint32
			for slot, index := range locals {
				switch index {
				case 0:
				case accumulator:
					accum = expression.coefficients[slot]
				case counter:
					scale = expression.coefficients[slot]
				default:
					return affineSumPlan{}, false
				}
			}
			if accum != 1 {
				return affineSumPlan{}, false
			}
			return affineSumPlan{scale: scale, bias: expression.constant}, true
		default:
			return affineSumPlan{}, false
		}
	}
}

func (f *zT1Body) planAffineTailSum(code []byte) (affineSumPlan, bool) {
	if !f.opt(optLinearIntegerTree) || f.localBase != 0 || len(f.customInstructions) != 0 ||
		!affineTailSignature(f.ft) ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return affineSumPlan{}, false
	}
	return inspectAffineTailSum(code, f.traceFuncIdx)
}

func affineTailSignature(ft *wasm.CompType) bool {
	return ft != nil && len(ft.Params) == 2 && ft.Params[0] == wasm.I32 && ft.Params[1] == wasm.I32 &&
		len(ft.Results) == 1 && ft.Results[0] == wasm.I32
}

// Recognize f(n, acc) = if n == 0 then acc else f(n-1, acc + scale*n + bias).
// Only nontrapping i32 arithmetic can contribute to the recursive arguments.
func inspectAffineTailSum(code []byte, self uint32) (affineSumPlan, bool) {
	if len(code) > 128 {
		return affineSumPlan{}, false
	}
	r := wasm.ReaderFrom(code)
	op, err := r.Byte()
	if err != nil || op != 0x20 {
		return affineSumPlan{}, false
	}
	index, err := r.U32()
	if err != nil || index != 0 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x45 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x04 {
		return affineSumPlan{}, false
	}
	blockType, err := r.Byte()
	if err != nil || blockType != 0x7f {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x20 {
		return affineSumPlan{}, false
	}
	index, err = r.U32()
	if err != nil || index != 1 {
		return affineSumPlan{}, false
	}
	op, err = r.Byte()
	if err != nil || op != 0x05 {
		return affineSumPlan{}, false
	}
	var stack [6]affineExpression
	top := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			break
		}
		switch op {
		case 0x20:
			index, err := r.U32()
			if err != nil || index > 1 || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{}
			stack[top].coefficients[index] = 1
			top++
		case 0x41:
			value, err := r.I32()
			if err != nil || top == len(stack) {
				return affineSumPlan{}, false
			}
			stack[top] = affineExpression{constant: uint32(value)}
			top++
		case 0x6a, 0x6b, 0x6c:
			if top < 2 {
				return affineSumPlan{}, false
			}
			top--
			value, ok := combineAffine(op, stack[top-1], stack[top])
			if !ok {
				return affineSumPlan{}, false
			}
			stack[top-1] = value
		case 0x12:
			target, err := r.U32()
			if err != nil || target != self || top != 2 ||
				stack[0] != (affineExpression{coefficients: [2]uint32{1, 0}, constant: ^uint32(0)}) ||
				stack[1].coefficients[1] != 1 {
				return affineSumPlan{}, false
			}
			endIf, err := r.Byte()
			if err != nil || endIf != 0x0b {
				return affineSumPlan{}, false
			}
			endFunction, err := r.Byte()
			if err != nil || endFunction != 0x0b || r.HasNext() {
				return affineSumPlan{}, false
			}
			// Convert the sum over [1, n] to the emitter's [0, n).
			scale := stack[1].coefficients[0]
			return affineSumPlan{scale: scale, bias: stack[1].constant + scale}, true
		default:
			return affineSumPlan{}, false
		}
	}
	return affineSumPlan{}, false
}

// Concrete read-only operands retain result allocation and every unproved trap.
func (f *zT1Body) condenseBorrowedDivRem(node *elem, dest Reg) Reg {
	w := node.st.typ.is64()
	signed := node.deferredOp() == opDivS || node.deferredOp() == opRemS
	wantRem := node.deferredOp() == opRemS || node.deferredOp() == opRemU
	left := f.s.arg0(node)
	right := f.s.arg1(node)

	// Divisor and dividend into ordinary registers (SDIV/UDIV read both without
	// clobbering either).
	previousPins := f.pinned
	aliasSafe := f.inlineTailLoopFrame != 0
	divisor, divisorOwned := f.readDivRemOperand(right, dest)
	f.pinned = f.pinned.add(divisor)
	dividend, dividendOwned := f.readDivRemOperand(left, dest)
	f.pinned = f.pinned.add(dividend)

	if right == f.s.node(f.guardedNonzeroDivisor) {
		f.stats.peep("guarded-div-rem")
	} else if f.inlineTailLoopFrame != 0 && right.st.valueFacts().has(factNonZero) {
		f.stats.peep("inline-divisor-known-nonzero")
	} else {
		f.trapIfZero(divisor, w, true, trapDivZero)
	}

	// The result register: honor the caller hint when it is free of the operand
	// registers, else a fresh temp (the remainder path also needs a scratch quotient
	// distinct from result).
	result := dest
	if result == regNone || !aliasSafe && (result == divisor || result == dividend) {
		result = f.allocReg(maskOf(divisor, dividend))
	}

	if aliasSafe && result != regNone && (result == divisor || result == dividend) {
		f.stats.peep("inline-div-rem-destination")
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
		f.sdiv(X16, dividend, divisor, w)
		f.msub(result, X16, divisor, dividend, w) // rem = dividend - q*divisor
		f.patchBranch26(done, f.a.Len())
	case !wantRem: // div_u
		f.udiv(result, dividend, divisor, w)
	default: // rem_u
		f.udiv(X16, dividend, divisor, w)
		f.msub(result, X16, divisor, dividend, w) // rem = dividend - q*divisor
	}

	f.pinned = previousPins
	if divisorOwned {
		f.release(divisor)
	}
	if dividendOwned && dividend != divisor {
		f.release(dividend)
	}
	if !divisorOwned || !dividendOwned {
		f.stats.peep("borrowed-div-rem")
	}

	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

// Keep the new cover on concrete source reads. Deferred evaluation continues
// using the established destination-directed lowering and allocation order.
func (f *zT1Body) canBorrowDivRemOperands(node *elem) bool {
	left, right := f.s.arg0(node), f.s.arg1(node)
	if left == nil || right == nil || left.elemKind() != ekValue || right.elemKind() != ekValue {
		return false
	}
	return left.st.kind == stLocalReg || left.st.kind == stGlobReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg
}

// Match a pure quotient/max/min packet whose three assignments overwrite the
// same local. Consuming the final assignment is essential: otherwise the local
// would retain max(q, lo), while only the operand stack contained the clamp.
func (f *zT1Body) tryBoundedSignedQuotient(reader *wasm.Reader) bool {
	if f.unreachable || f.localBase != 0 || len(f.customInstructions) != 0 {
		return false
	}
	r := *reader
	op := func(want byte) bool { v, err := r.Byte(); return err == nil && v == want }
	if !op(0x22) {
		return false
	}
	x, err := r.U32()
	if err != nil || int(x) >= f.nLocals || f.localType[x] != mtI32 {
		return false
	}
	local := func(code byte) bool {
		if !op(code) {
			return false
		}
		y, err := r.U32()
		return err == nil && y == x
	}
	constant := func() (int32, bool) {
		if !op(0x41) {
			return 0, false
		}
		v, err := r.I32()
		return v, err == nil
	}
	lo, ok := constant()
	if !ok || !local(0x20) {
		return false
	}
	loAgain, ok := constant()
	if !ok || loAgain != lo || !op(0x4a) || !op(0x1b) || !local(0x22) {
		return false
	}
	hi, ok := constant()
	if !ok || !local(0x20) {
		return false
	}
	hiAgain, ok := constant()
	if !ok || hiAgain != hi || !op(0x48) || !op(0x1b) {
		return false
	}
	final, err := r.Byte()
	if err != nil || (final != 0x21 && final != 0x22) {
		return false
	}
	y, err := r.U32()
	if err != nil || y != x || lo > 0 || hi < 0 || lo >= hi || lo < -4095 || int64(hi)-int64(lo) > 4095 {
		return false
	}

	f.materializePendingTraps()
	// Preserve all older aliases of the destination before its first assignment.
	f.realizeLocalRefs(int(x), nil)
	previousPins := f.pinned
	right := f.popValue()
	divisor, divisorOwned := f.materializeRead(right)
	f.pinned = f.pinned.add(divisor)
	left := f.popValue()
	dividend, dividendOwned := f.materializeRead(left)
	f.pinned = f.pinned.add(dividend)
	// Write a non-aliasing pinned destination directly, as ordinary local.set
	// sinks do. The old local version has already been preserved above.
	result, floating, pinned := f.pinReg(int(x))
	if !pinned || floating || result == divisor || result == dividend {
		result = f.allocReg(maskOf(divisor, dividend))
	}
	f.pinned = f.pinned.add(result)
	u := f.allocReg(maskOf(divisor, dividend, result))
	f.pinned = f.pinned.add(u)
	product := f.allocReg(maskOf(divisor, dividend, result, u))

	// For d>0 and lo<=0<=hi, widened i32 products cannot overflow i64.
	// Unsigned(n-lo*d) < (hi-lo)*d proves the ordinary quotient is in range.
	// Outside this interval, the sign of n selects the exact saturation bound.
	f.padCompareAfterShortALU()
	f.a.CmpImm32(divisor, 0)
	nonPositive := f.a.Bcond(condLE)
	f.a.Sxtw(u, dividend)
	f.a.MovImm32(result, -lo)
	f.a.Smull(product, divisor, result)
	f.a.Add64(u, u, product)
	f.a.MovImm32(result, hi-lo)
	f.a.Smull(product, divisor, result)
	f.a.CmpReg64(u, product)
	inside := f.a.Bcond(condB)
	f.a.MovImm32(result, lo)
	f.a.MovImm32(product, hi)
	f.a.CmpImm32(dividend, 0)
	f.a.Csel32(result, result, product, condL)
	saturated := f.a.Branch()
	f.patchBranch19(inside, f.a.Len())
	f.a.Sdiv32(result, dividend, divisor)
	divided := f.a.Branch()

	// Preserve zero and signed-overflow traps even when the clamp would hide
	// their result. Every negative denominator follows the original division.
	f.patchBranch19(nonPositive, f.a.Len())
	f.cmpImm(divisor, 0, false)
	f.trapIf(condE, trapDivZero)
	f.cmpImmS(divisor, -1, false)
	noOverflow := f.a.Bcond(condNE)
	f.cmpIntMin(dividend, false)
	f.trapIf(condE, trapDivOverflow)
	f.patchBranch19(noOverflow, f.a.Len())
	f.a.Sdiv32(result, dividend, divisor)
	f.a.MovImm32(product, lo)
	f.a.CmpReg32(result, product)
	f.a.Csel32(result, result, product, condG)
	f.a.MovImm32(product, hi)
	f.a.CmpReg32(result, product)
	f.a.Csel32(result, result, product, condL)
	f.patchBranch26(saturated, f.a.Len())
	f.patchBranch26(divided, f.a.Len())
	f.pinned = previousPins
	f.release(u)
	f.release(product)
	if divisorOwned {
		f.release(divisor)
	}
	if dividendOwned && dividend != divisor {
		f.release(dividend)
	}
	e := f.pushReg(result, mtI32)
	e.st.setValueFacts(factUpper32Zero)
	*reader = r
	if x < 64 {
		f.localWritten |= 1 << x
	}
	f.setLocal(reader, int(x), final == 0x22)
	f.stats.peep("bounded-signed-quotient")
	return true
}

// condenseConvert lowers the integer width conversions (wrap / sign- & zero-
// extend). Each reads the source register and writes the converted value; the
// source register can be reused when there is no target hint.
func (f *zT1Body) condenseConvert(node *elem, dest Reg) Reg {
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

func (f *zT1Body) signMaskWrapSource(node *elem) *elem {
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
func (f *zT1Body) leaScaled(dst, base, idx Reg, scale uint8, disp int32, w bool) {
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
func (f *zT1Body) shiftVar(k shiftKind, dst, cnt Reg, w bool) {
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

func (f *zT1Body) lslv(d, n, m Reg, w bool) {
	if w {
		f.a.Lslv64(d, n, m)
	} else {
		f.a.Lslv32(d, n, m)
	}
}

func (f *zT1Body) lsrv(d, n, m Reg, w bool) {
	if w {
		f.a.Lsrv64(d, n, m)
	} else {
		f.a.Lsrv32(d, n, m)
	}
}

func (f *zT1Body) rorv(d, n, m Reg, w bool) {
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
func (f *zT1Body) condenseCompare(node *elem, dest Reg) Reg {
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
			r := f.memRefValueAvoid(right, maskOf(L))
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
func (f *zT1Body) condenseUnary(node *elem, dest Reg) Reg {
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
func (f *zT1Body) condenseDivRem(node *elem, dest Reg) Reg {
	if f.opt(optBorrowedDivRem) && f.canBorrowDivRemOperands(node) {
		return f.condenseBorrowedDivRem(node, dest)
	}
	w := node.st.typ.is64()
	signed := node.deferredOp() == opDivS || node.deferredOp() == opRemS
	wantRem := node.deferredOp() == opRemS || node.deferredOp() == opRemU
	left := f.s.arg0(node)
	right := f.s.arg1(node)

	// Preserve left-to-right trap order before evaluating the divisor.
	if f.treeMayTrap(left) {
		f.materialize(left)
	}

	// Divisor and dividend into ordinary registers (SDIV/UDIV read both without
	// clobbering either).
	savedPinned := f.pinned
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
	// registers, else a fresh temp.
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
		f.sdiv(X16, dividend, divisor, w)
		f.msub(result, X16, divisor, dividend, w) // rem = dividend - q*divisor
		f.patchBranch26(done, f.a.Len())
	case !wantRem: // div_u
		f.udiv(result, dividend, divisor, w)
	default: // rem_u
		f.udiv(X16, dividend, divisor, w)
		f.msub(result, X16, divisor, dividend, w) // rem = dividend - q*divisor
	}

	f.pinned = savedPinned
	f.release(divisor)
	f.release(dividend)

	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

func (f *zT1Body) udiv(d, n, m Reg, w bool) {
	if w {
		f.a.Udiv64(d, n, m)
	} else {
		f.a.Udiv32(d, n, m)
	}
}

// madd emits `d = ra + n*m` (MADD), the fused multiply-add.
func (f *zT1Body) madd(d, n, m, ra Reg, w bool) {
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
func (f *zT1Body) mulAddReadOperand(e *elem) (Reg, bool) {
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

// Unlike popValue, these operands remain on the stack until all reads are
// protected. Regional homes are leases: erasing a borrowed reference before
// pinning its physical register would let another operand evict its value.
// The caller passes the declared destination width: a deferred comparison
// records its input width, although its result is always I32.
func (f *zT1Body) emitIntegerSelectLocalRead(a, b, cond *elem, dest Reg, wide bool) {
	saved := f.pinned
	f.pinned = f.pinned.add(dest)
	c, ownC := f.selectSinkRead(cond)
	f.pinned = f.pinned.add(c)
	br, ownB := f.selectSinkRead(b)
	f.pinned = f.pinned.add(br)
	ar, ownA := f.selectSinkRead(a)
	f.pinned = f.pinned.add(ar)
	f.a.CmpImm32(c, 0)
	f.a.Csel(dest, br, ar, condE, wide)
	f.pinned = saved
	if ownC {
		f.release(c)
	}
	if ownB {
		f.release(br)
	}
	if ownA {
		f.release(ar)
	}
	f.erase(cond)
	f.erase(b)
	f.erase(a)
	if !ownC || !ownB || !ownA {
		f.stats.peep("integer-select-local-read")
	}
}

// Capture x op (x shift constant), in either operand order, before x is
// overwritten. The initial five records are pure integer operations on the same old
// local; no load, trap, or other pending source effect moves with this cover.
// The existing shifted-register selector chooses and emits the native form.
// The caller checks the local, type and function eligibility shared with the
// square recognizer.
func (f *zT1Body) snapshotLocalShiftedBinary(first *elem, local int) *elem {
	if !localShiftSnapshotEnabled {
		return nil
	}
	second := f.s.next(first)
	constant := f.s.next(second)
	shift := f.s.next(constant)
	root := f.s.next(shift)
	plain, shifted := first, second
	shiftFirst := second != f.s.head && second.elemKind() == ekValue && second.st.kind == stConst
	if shiftFirst {
		constant = second
		shift = f.s.next(constant)
		second = f.s.next(shift)
		root = f.s.next(second)
		plain, shifted = second, first
	}
	if second == f.s.head || second.elemKind() != ekValue || second.st.kind != stLocalReg || second.st.aux != uint32(local) || second.st.reg != first.st.reg || second.st.typ != first.st.typ {
		return nil
	}
	if constant == f.s.head || constant.elemKind() != ekValue || constant.st.kind != stConst || constant.st.typ != first.st.typ {
		return nil
	}
	if shift == f.s.head || !shift.isDeferred() || shift.st.typ != first.st.typ || f.s.arg0(shift) != shifted || f.s.arg1(shift) != constant {
		return nil
	}
	switch shift.deferredOp() {
	case opShl, opShrU, opShrS:
	default:
		return nil
	}
	if root == f.s.head || !root.isDeferred() || root.st.typ != first.st.typ {
		return nil
	}
	left, right := plain, shift
	if shiftFirst {
		left, right = shift, plain
	}
	if f.s.arg0(root) != left || f.s.arg1(root) != right {
		return nil
	}

	switch root.deferredOp() {
	case opAdd, opSub, opAnd, opOr, opXor:
	default:
		return nil
	}
	// Capturing early changes temporary live ranges and the schedule ahead of
	// the old local's overwrite. Reserve its result register, then require half
	// the allocatable GP file to remain free without spills or pin eviction.
	// Higher-pressure code retains the
	// established leaf snapshots and delayed arithmetic schedule.
	needed := 1 + (len(gpAlloc)+1)/2
	free := 0
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	for _, r := range gpAlloc {
		if f.regUser[r] == nilNodeID && !blocked.has(r) {
			free++
		}
		if !diagnosticsEnabled && free >= needed {
			break
		}
	}
	if diagnosticsEnabled && f.stats != nil {
		f.stats.peep(fmt.Sprintf("local-shift-snapshot-free-%d", free))
	}
	if free < needed {
		f.stats.peep("local-shift-snapshot-pressure")
		return nil
	}
	// Keep a short pure suffix with its captured input. Materializing
	// only the shifted binary can otherwise leave another copy at the suffix's
	// later sink, and retains a wider value than that sink needs.
suffix:
	for i := 0; i < 2; i++ {
		operand := f.s.next(root)
		parent := operand
		if parent != f.s.head && parent.isDeferred() && f.s.arg1(parent) == root {
			// A concrete left sibling precedes this captured block physically.
			// Preserve its source operand order, including SUB and shifts.
			operand = f.s.arg0(parent)
		} else {
			if operand == f.s.head || operand.elemKind() != ekValue {
				break
			}
			parent = f.s.next(operand)
			if parent == f.s.head || !parent.isDeferred() || f.s.arg0(parent) != root || f.s.arg1(parent) != operand {
				break
			}
		}
		if operand == nil || operand.elemKind() != ekValue || operand.st.typ != root.st.typ || parent.st.typ != root.st.typ {
			break
		}
		switch operand.st.kind {
		case stConst, stReg, stLocalReg, stGlobReg:
		default:
			break suffix
		}

		switch parent.deferredOp() {
		case opAdd, opSub, opMul, opAnd, opOr, opXor, opShl, opShrU, opShrS:
			root = parent
			f.stats.peep("local-shift-snapshot-consumer")
		default:
			break suffix
		}
	}

	f.condense(root, regNone)
	f.stats.peep("local-shift-snapshot")
	return root
}

// Capture a pure pending square before its borrowed local is overwritten. This
// replaces two independent old-local snapshots with one owned multiplication
// result; the result remains an ordinary spillable operand-stack node.
// The caller checks the local, type and function eligibility shared with the
// shifted-binary recognizer.
func (f *zT1Body) snapshotLocalSquare(first *elem, local int) *elem {
	if !localSquareSnapshotEnabled {
		return nil
	}
	second := f.s.next(first)
	if second == f.s.head || second.elemKind() != ekValue || second.st.kind != stLocalReg || second.st.aux != uint32(local) || second.st.reg != first.st.reg || second.st.typ != first.st.typ {
		return nil
	}
	root := f.s.next(second)
	if root == f.s.head || !root.isDeferred() || root.deferredOp() != opMul || f.s.arg0(root) != first || f.s.arg1(root) != second || root.st.typ != first.st.typ {
		return nil
	}
	input, owned := f.materializeRead(first)
	pins := f.pinned
	f.pinned = f.pinned.add(input)
	result := f.allocReg(maskOf(input))
	f.aluRR3(opMul, result, input, input, root.st.typ == mtI64)
	f.pinned = pins
	if owned {
		f.release(input)
	}
	f.consumeBlockBelow(root)
	f.occupy(root, result)
	f.stats.peep("local-square-snapshot")
	return root
}

// x*(2^k+1)+c needs no multiply or materialized constants when c is an
// add/sub immediate. Two dependent ADDs have a shorter latency chain than MADD
// and avoid the literal-register setup. All operations retain lane wraparound.
func (f *zT1Body) tryMulAddAffineImmediate(node, mul, addend *elem, dest Reg, w bool) Reg {
	if (node.deferredOp() != opAdd && (node.deferredOp() != opSub || f.s.arg0(node) != mul)) || addend.elemKind() != ekValue || addend.st.kind != stConst {
		return regNone
	}
	add := addend.st.cval
	if !w {
		add = int64(int32(add))
	}
	if node.deferredOp() == opSub {
		add = -add
	}
	if !f.fitsAddSubImmediate(add) {
		return regNone
	}
	source, constant := f.s.arg0(mul), f.s.arg1(mul)
	if constant.elemKind() != ekValue || constant.st.kind != stConst {
		source, constant = constant, source
	}
	if constant.elemKind() != ekValue || constant.st.kind != stConst || source.elemKind() != ekValue {
		return regNone
	}
	factor := uint64(constant.st.cval)
	if !w {
		factor = uint64(uint32(factor))
	}
	if factor <= 2 || (factor-1)&(factor-2) != 0 {
		return regNone
	}
	shift := uint8(bits.TrailingZeros64(factor - 1))
	previousPins := f.pinned
	reg, owned := f.materializeRead(source)
	f.pinned = f.pinned.add(reg)
	result := dest
	if result == regNone {
		if owned {
			result = reg
		} else {
			result = f.allocReg(maskOf(reg))
		}
	}
	f.a.AddShifted(result, reg, reg, shift, !w)
	if add != 0 && !f.aluImm(opAdd, result, add, w) {
		panic("proved affine immediate was not encodable")
	}
	f.pinned = previousPins
	if owned && result != reg {
		f.release(reg)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	f.stats.peep("mul-add-affine-immediate")
	return result
}

// A coefficient 1+2^k needs no multiplier register. Form its product with one
// shifted add, then add/subtract the accumulator. All arithmetic wraps at the
// Wasm width, including coefficients whose signed carrier has its high bit set.
func (f *zT1Body) tryShiftedMulAdd(node, mul, addend *elem, dest Reg, wide bool) Reg {
	source, constant := f.s.arg0(mul), f.s.arg1(mul)
	if source.elemKind() == ekValue && source.st.kind == stConst {
		source, constant = constant, source
	}
	if constant.elemKind() != ekValue || constant.st.kind != stConst {
		return regNone
	}
	coefficient := uint64(constant.st.cval)
	if !wide {
		coefficient = uint64(uint32(coefficient))
	}
	if coefficient <= 2 || (coefficient-1)&(coefficient-2) != 0 {
		return regNone
	}
	needGP := 3
	if addend.isDeferred() || source.isDeferred() {
		needGP = 4
	}
	if f.unblockedGPCount() < needGP {
		return regNone
	}
	saved := f.pinned
	ra, ownRa := f.mulAddReadOperand(addend)
	f.pinned = f.pinned.add(ra)
	x, ownX := f.mulAddReadOperand(source)
	f.pinned = f.pinned.add(x)
	d := dest
	if d == regNone {
		if ownX && x != ra {
			d, ownX = x, false
		} else {
			d = f.allocReg(0)
		}
	}
	product := d
	if product == ra {
		// The accumulator is still needed after forming the product. This
		// also covers x==ra==destination without overwriting the old value.
		product = f.allocReg(maskOf(d))
	}
	f.a.AddShifted(product, x, x, uint8(bits.TrailingZeros64(coefficient-1)), !wide)
	if node.deferredOp() == opSub {
		if wide {
			f.a.Sub64(d, ra, product)
		} else {
			f.a.Sub32(d, ra, product)
		}
	} else if wide {
		f.a.Add64(d, product, ra)
	} else {
		f.a.Add32(d, product, ra)
	}
	f.pinned = saved
	if product != d {
		f.release(product)
	}
	if ownX {
		f.release(x)
	}
	if ownRa && ra != x {
		f.release(ra)
	}
	f.stats.peep("mul-add-shifted-product")
	f.stats.peep("mul-add-fuse")
	f.consumeBlockBelow(node)
	f.occupy(node, d)
	return d
}

func (f *zT1Body) tryPureSelectSinkGuard(a, b, cond *elem, x int, dest Reg, wide bool) bool {
	if !f.opt(optSelectSinkPureGuard) || len(f.customInstructions) != 0 || (!a.isDeferred() && !b.isDeferred()) || x < f.nParams || (wide && f.gcFrameLocal(x)) || (!wide && !f.canonicalI32Local(x)) || f.usesCalls || (!isFusableCondition(cond) && rootMachineType(cond) != mtI32) {
		return false
	}
	keepsDest := func(e *elem) bool {
		return e.elemKind() == ekValue && e.st.kind == stLocalReg && e.st.index() == x && e.st.reg == dest
	}
	work, keep := a, b
	skipTrue := false
	if !keepsDest(b) || !a.isDeferred() {
		if !keepsDest(a) || !b.isDeferred() {
			return false
		}
		work, keep = b, a
		skipTrue = true
	}
	cost, ok := pureSelectSinkCost(f.s, work, 5)
	if !ok || cost < 5 {
		return false
	}
	if f.s.prev(f.s.baseOfValentBlock(a)) != f.s.head {
		f.flushBelow(a)
	} else {
		f.invalidateGlobalsCache()
		f.invalidateBoundsCert()
	}
	f.invalidateStoreForward()
	cc := condNE
	if isFusableCondition(cond) {
		cc = f.condenseToFlags(cond)
	} else {
		// The condition still executes unconditionally, including any load or
		// trap it contains. Only the proven pure integer arm moves past it.
		condition, owned := f.materializeRead(cond)
		f.a.CmpImm32(condition, 0)
		if owned {
			f.release(condition)
		}
		f.erase(cond)
	}
	skipCond := invertCond(cc)
	if skipTrue {
		skipCond = cc
	}
	skip := f.a.Bcond(skipCond)

	f.condenseInto(work, dest)
	f.release(dest)
	f.erase(work)
	f.erase(keep)
	f.patchBranch19(skip, f.a.Len())
	f.invalidateGlobalsCache()
	f.invalidateStoreForward()
	f.invalidateBoundsCert()
	f.stats.peep("select-sink-pure-guard")
	return true
}

func (f *zT1Body) selectSinkRead(e *elem) (Reg, bool) {
	if f.opt(optSelectSourceRead) {
		if e.elemKind() == ekValue && e.st.kind == stConst {
			return f.intConstReadReg(e.st, f.pinned)
		}
		return f.materializeRead(e)
	}
	return f.materialize(e), true
}

// Temporarily number a protected select constant so its comparison need not
// materialize the same value again. The caller restores the old cache extent.
func (f *zT1Body) selectSinkPublishConst(st storage, r Reg) {
	if st.kind != stConst || (st.typ != mtI32 && st.typ != mtI64) || int(f.iconstN) >= len(f.iconsts) {
		return
	}
	v := st.cval
	if st.typ == mtI32 {
		v = int64(int32(v))
	}
	if f.fitsAddSubImmediate(v) {
		return
	}
	if _, found := f.cachedIntConst(st); found {
		return
	}
	f.iconsts[f.iconstN] = intConstReg{typ: st.typ, bits: st.cval, reg: r}
	f.iconstN++
	f.stats.peep("select-const-reuse")
}

// Fuse a - select(0,b,compare(a,b)) before select becomes an eager sink.
// All repeated operands are stable local reads and all other operands are
// constants, so no trapping or effectful expression is reordered or skipped.
// SUBS computes both the wrapped difference and comparison flags; CSEL chooses
// the original minuend or difference. Both inputs remain read-only.
func (f *zT1Body) trySelectSubtract(r *wasm.Reader) (bool, error) {
	if !f.opt(optSelectSubtract) {
		return false, nil
	}
	op, ok := r.Peek()
	if !ok || op != 0x6b && op != 0x7d {
		return false, nil
	}
	typ := mtI32
	if op == 0x7d {
		typ = mtI64
	}
	cond := f.s.back()
	if cond == nil || !cond.isDeferred() || cond.deferredOp() < opEq || cond.deferredOp() > opGeU || cond.st.typ != typ {
		return false, nil
	}
	b := f.s.prev(f.s.baseOfValentBlock(cond))
	if b == f.s.head {
		return false, nil
	}
	a := f.s.prev(f.s.baseOfValentBlock(b))
	if a == f.s.head {
		return false, nil
	}
	minuend := f.s.prev(f.s.baseOfValentBlock(a))
	if minuend == f.s.head {
		return false, nil
	}
	zero, other := a, b
	isZero := func(e *elem) bool {
		return e.elemKind() == ekValue && e.st.kind == stConst && e.st.typ == typ && e.st.cval == 0
	}
	zeroTrue := isZero(a)
	if !zeroTrue {
		zero, other = b, a
		if !isZero(zero) {
			return false, nil
		}
	}
	if !isSelectLocal(minuend) || !isSelectLocal(other) || minuend.st.typ != typ || other.st.typ != typ {
		return false, nil
	}
	left, right := f.s.arg0(cond), f.s.arg1(cond)
	cc := condOf(cond.deferredOp())
	if sameSelectLocal(left, minuend) && sameSelectLocal(right, other) {
	} else if sameSelectLocal(left, other) && sameSelectLocal(right, minuend) {
		cc = reverseSelectCompare(cc)
	} else {
		return false, nil
	}
	if !zeroTrue {
		cc = invertCond(cc)
	}
	// A following pinned assignment can consume the CSEL result directly.
	// Realize older reads below this complete expression before its pin changes.
	scan := *r
	if _, err := scan.Byte(); err != nil {
		return false, err
	}
	sink, tee, dest := -1, false, regNone
	if next, ok := scan.Peek(); ok && (next == 0x21 || next == 0x22) {
		candidate := scan
		_, _ = candidate.Byte()
		index, err := candidate.U32()
		if err != nil {
			return false, err
		}
		local := int(index) + f.localBase
		if local >= 0 && local < f.nLocals && f.localType[local] == typ {
			if pr, floating, pinned := f.pinReg(local); pinned && !floating {
				sink, tee, dest = local, next == 0x22, pr
				scan = candidate
				f.realizeLocalRefs(local, f.s.baseOfValentBlock(minuend))
			}
		}
	}
	*r = scan
	saved := f.pinned
	x, ownX := f.materializeRead(minuend)
	f.pinned = f.pinned.add(x)
	y, ownY := f.materializeRead(other)
	f.pinned = f.pinned.add(y)
	out := f.allocReg(0)
	if typ == mtI64 {
		f.a.Subs64(out, x, y)
	} else {
		f.a.Subs32(out, x, y)
	}
	if dest == regNone {
		dest = out
	}
	f.a.Csel(dest, x, out, cc, typ == mtI64)
	f.pinned = saved
	f.consumeBlockBelow(cond)
	f.erase(cond)
	f.erase(b)
	f.erase(a)
	f.erase(minuend)
	if ownX {
		f.release(x)
	}
	if ownY && (!ownX || x != y) {
		f.release(y)
	}
	if dest != out {
		f.release(out)
	}
	result := f.pushReg(dest, typ)
	if typ == mtI32 {
		result.st.setValueFacts(factUpper32Zero)
	}
	if sink >= 0 {
		if sink < 64 {
			f.localWritten |= uint64(1) << sink
		}
		f.setLocal(r, sink, tee)
	}
	f.stats.peep("select-subtract")
	return true, nil
}

func (f *zT1Body) shiftedIntegerMultiply(dst, src Reg, shift uint8, subtract, wide bool) {
	if subtract {
		f.a.SubShiftedReg(dst, src, src, a64.RegShiftLSL, shift, !wide)
	} else {
		f.a.AddShifted(dst, src, src, shift, !wide)
	}
}

// Use the three explicit register operands of LSLV/LSRV/ASRV. A borrowed
// source or count need not be copied, even when the destination aliases it.
func (f *zT1Body) condenseVariableShift(node *elem, dest Reg, kind shiftKind, wide bool) Reg {
	left, right := f.s.arg0(node), f.s.arg1(node)
	f.materializeRead(left)
	saved := f.pinned
	count, countOwned := f.materializeRead(right)
	f.pinned = saved.add(count)
	source, sourceOwned := f.materializeRead(left)
	f.pinned = f.pinned.add(source)
	if dest == regNone {
		if sourceOwned {
			dest = source
		} else if countOwned {
			dest = count
		} else {
			dest = f.allocReg(maskOf(source, count))
		}
	}
	switch kind {
	case shLSL:
		f.lslv(dest, source, count, wide)
	case shLSR:
		f.lsrv(dest, source, count, wide)
	case shASR:
		f.asrv(dest, source, count, wide)
	}
	f.pinned = saved
	if sourceOwned && source != dest {
		f.release(source)
	}
	if countOwned && count != dest && count != source {
		f.release(count)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	f.stats.peep("variable-shift-three-operand")
	return dest
}

type affineSumPlan struct {
	scale, bias       uint32
	oddScale, oddBias uint32 // adjustments on odd counter values
}

type affineExpression struct {
	coefficients [2]uint32
	constant     uint32
}

func (v affineExpression) isConstant() bool {
	return v.coefficients == [2]uint32{}
}

func (v affineExpression) times(scale uint32) affineExpression {
	return affineExpression{
		coefficients: [2]uint32{v.coefficients[0] * scale, v.coefficients[1] * scale},
		constant:     v.constant * scale,
	}
}

func combineAffine(op byte, a, b affineExpression) (affineExpression, bool) {
	if op == 0x6c {
		if a.isConstant() {
			a, b = b, a
		}
		if !b.isConstant() {
			return affineExpression{}, false
		}
		return a.times(b.constant), true
	}
	if op == 0x6b {
		b = b.times(^uint32(0))
	}
	return affineExpression{
		coefficients: [2]uint32{a.coefficients[0] + b.coefficients[0], a.coefficients[1] + b.coefficients[1]},
		constant:     a.constant + b.constant,
	}, true
}

// planParityAffineSum matches acc += (i&1 != 0 ? odd(i) : even(i)). Arms
// may read the induction local and apply wrapping constant arithmetic.
func (f *zT1Body) planParityAffineSum(code []byte) (affineSumPlan, bool) {
	r := wasm.ReaderFrom(code)
	opIs := func(want byte) bool { op, err := r.Byte(); return err == nil && op == want }
	localGet := func() (uint32, bool) {
		if !opIs(0x20) {
			return 0, false
		}
		index, err := r.U32()
		return index, err == nil && index != 0 && uint64(index) < uint64(len(f.localType)) && f.localType[index] == mtI32
	}
	acc, ok := localGet()
	if !ok {
		return affineSumPlan{}, false
	}
	index, ok := localGet()
	if !ok || index == acc || !opIs(0x41) {
		return affineSumPlan{}, false
	}
	mask, err := r.I32()
	if err != nil || mask != 1 || !opIs(0x71) || !opIs(0x04) || !opIs(0x7f) {
		return affineSumPlan{}, false
	}
	odd, ok := readParityAffineArm(&r, index, 0x05)
	if !ok {
		return affineSumPlan{}, false
	}
	even, ok := readParityAffineArm(&r, index, 0x0b)
	if !ok || !opIs(0x6a) || !opIs(0x21) {
		return affineSumPlan{}, false
	}
	written, err := r.U32()
	if err != nil || written != acc {
		return affineSumPlan{}, false
	}
	counter, ok := f.readAffineSumLatch(&r, acc)
	if !ok || counter != index {
		return affineSumPlan{}, false
	}
	return affineSumPlan{
		scale: even.coefficients[0], bias: even.constant,
		oddScale: odd.coefficients[0] - even.coefficients[0], oddBias: odd.constant - even.constant,
	}, true
}

func readParityAffineArm(r *wasm.Reader, index uint32, end byte) (affineExpression, bool) {
	var stack [6]affineExpression
	depth := 0
	for {
		op, err := r.Byte()
		if err != nil {
			return affineExpression{}, false
		}
		if op == end {
			return stack[0], depth == 1
		}
		switch op {
		case 0x20:
			local, err := r.U32()
			if err != nil || local != index || depth == len(stack) {
				return affineExpression{}, false
			}
			stack[depth] = affineExpression{coefficients: [2]uint32{1}}
			depth++
		case 0x41:
			constant, err := r.I32()
			if err != nil || depth == len(stack) {
				return affineExpression{}, false
			}
			stack[depth] = affineExpression{constant: uint32(constant)}
			depth++
		case 0x6a, 0x6b, 0x6c:
			if depth < 2 {
				return affineExpression{}, false
			}
			depth--
			result, ok := combineAffine(op, stack[depth-1], stack[depth])
			if !ok {
				return affineExpression{}, false
			}
			stack[depth-1] = result
		default:
			return affineExpression{}, false
		}
	}
}

func (f *zT1Body) readAffineSumLatch(r *wasm.Reader, accumulator uint32) (uint32, bool) {
	opIs := func(want byte) bool { op, err := r.Byte(); return err == nil && op == want }
	immIs := func(want uint32) bool { value, err := r.U32(); return err == nil && value == want }
	if !opIs(0x20) {
		return 0, false
	}
	counter, err := r.U32()
	if err != nil || counter == 0 || counter == accumulator || uint64(counter) >= uint64(len(f.localType)) || f.localType[counter] != mtI32 {
		return 0, false
	}
	if !opIs(0x41) {
		return 0, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !opIs(0x6a) {
		return 0, false
	}
	assignment, err := r.Byte()
	if err != nil || !immIs(counter) {
		return 0, false
	}
	switch assignment {
	case 0x21: // local.set followed by local.get
		if !opIs(0x20) || !immIs(counter) {
			return 0, false
		}
	case 0x22: // local.tee
	default:
		return 0, false
	}
	return counter, opIs(0x20) && immIs(0) && opIs(0x49) &&
		opIs(0x0d) && immIs(0) && opIs(0x0b) &&
		opIs(0x20) && immIs(accumulator) && opIs(0x0b) && !r.HasNext()
}

func (f *zT1Body) affineSumInput(index uint32) Reg {
	input := storage{kind: stLocalRef, typ: mtI32, aux: index}
	if reg, _, ok := f.pinReg(int(index)); ok {
		f.recoverLocal(int(index))
		input.kind, input.reg = stLocalReg, reg
	}
	f.pushValue(input)
	return f.materialize(f.popValue())
}

func (f *zT1Body) emitAffineSum(plan affineSumPlan, tail bool) error {
	// The entry retains its ordinary cancellation check. This replacement
	// executes a bounded instruction sequence with no loop or side effects.
	count := f.affineSumInput(0)
	if tail {
		f.a.MovReg32(count, count)
	} else {
		// The recognized loop body runs once even if the bound is zero.
		f.cmpImm(count, 0, false)
		f.a.Csinc32(count, count, ZR, condNE)
	}

	// The product for the triangular number fits for every nonzero u32.
	// At zero, multiplying by zero also gives the right value.
	sum := f.allocReg(maskOf(count))
	if plan.scale == 0 {
		f.a.MovImm32(sum, 0)
	} else {
		f.a.SubImm64(sum, count, 1)
		f.a.Mul64(sum, sum, count)
		f.a.LsrImm(sum, sum, 1, false)
		if plan.scale != 1 {
			scale := f.allocReg(maskOf(count) | maskOf(sum))
			f.a.MovImm32(scale, int32(plan.scale))
			f.a.Mul32(sum, sum, scale)
			f.release(scale)
		}
	}
	if plan.bias != 0 {
		bias := f.allocReg(maskOf(count) | maskOf(sum))
		f.a.MovImm32(bias, int32(plan.bias))
		f.a.Madd32(sum, count, bias, sum)
		f.release(bias)
	}
	if plan.oddScale != 0 || plan.oddBias != 0 {
		// The first m odd numbers sum to m², where m = floor(count/2).
		f.a.LsrImm32(count, count, 1)
		coefficient := f.allocReg(maskOf(count, sum))
		if plan.oddScale != 0 {
			square := f.allocReg(maskOf(count, sum, coefficient))
			f.a.Mul32(square, count, count)
			f.a.MovImm32(coefficient, int32(plan.oddScale))
			f.a.Madd32(sum, square, coefficient, sum)
			f.release(square)
		}
		if plan.oddBias != 0 {
			f.a.MovImm32(coefficient, int32(plan.oddBias))
			f.a.Madd32(sum, count, coefficient, sum)
		}
		f.release(coefficient)
		f.stats.peep("parity-affine-sum-loop")
	}
	f.a.MovReg32(sum, sum)
	f.release(count)
	if tail {
		f.pinned = f.pinned.add(sum)
		initial := f.affineSumInput(1)
		f.a.Add32(sum, sum, initial)
		f.release(initial)
		f.pinned = f.pinned.remove(sum)
		f.stats.peep("affine-sum-tail")
	} else {
		f.stats.peep("affine-sum-loop")
	}
	f.pushReg(sum, mtI32)
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}

var borrowedDivRemEnabled = true

// A caller-provided result register must be honored even when it aliases a
// borrowed source. Move that source into owned storage before reading the next
// operand; condenseInto relies on the requested destination being written.
func (f *zT1Body) readDivRemOperand(e *elem, dest Reg) (Reg, bool) {
	// The inlined tail sink consumes all sources before publishing its result.
	// SDIV/UDIV and MSUB read their operands before writing an aliased target.
	if f.inlineTailLoopFrame != 0 {
		return f.materializeRead(e)
	}
	r, owned := f.materializeRead(e)
	if r != dest {
		return r, owned
	}
	copy := f.allocReg(maskOf(r))
	f.a.MovReg64(copy, r)
	if owned {
		f.release(r)
	}
	f.occupy(e, copy)
	return copy, true
}

var boundedSignedQuotientEnabled = true

var conditionalNegationEnabled = true

func condNegWord(src, dst uint32, cc Cond) uint32 {
	return 0x5a800400 | src<<16 | uint32(cc)<<12 | src<<5 | dst
}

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

func (f *zT1Body) emitExtendedAdd(node, other, extArg *elem, dest Reg, signedBits uint8) Reg {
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

func (f *zT1Body) asrv(d, n, m Reg, w bool) {
	if w {
		f.a.Asrv64(d, n, m)
	} else {
		f.a.Asrv32(d, n, m)
	}
}

func (f *zT1Body) sdiv(d, n, m Reg, w bool) {
	if w {
		f.a.Sdiv64(d, n, m)
	} else {
		f.a.Sdiv32(d, n, m)
	}
}

// cmpIntMin compares the dividend against the type's most-negative value
// (INT_MIN), for the div_s overflow check. AArch64 has no large compare immediate,
// so INT_MIN is materialized in the backend scratch X16 (all value registers are
// live here) and compared register-register.
func (f *zT1Fn) cmpIntMin(dividend Reg, w bool) {
	if w {
		f.a.MovImm64(X16, 0x8000000000000000)
		f.a.CmpReg64(dividend, X16)
	} else {
		f.a.MovImm64(X16, uint64(uint32(0x80000000))) // 32-bit INT_MIN
		f.a.CmpReg32(dividend, X16)
	}
}

// addFoldImm folds `dest = dest + v` (signed) into the 12-bit add/sub-immediate
// form: a non-negative v uses AddImm, a negative v uses SubImm of its magnitude.
// Returns false when |v| exceeds the 12-bit range.
func (f *zT1Body) addFoldImm(dest Reg, v int64, w bool) bool {
	return f.addFoldImm3(dest, dest, v, w)
}

// memRefFoldable reports whether a deferred load may be folded directly as an
// ALU/CMP operand. AArch64 has no memory operands, so a deferred load can NEVER be
// folded — applyALU/applyMul/condenseCompare therefore always take their
// materialize→reg-reg path (see the arm64 CONTRACT §4a).
func memRefFoldable(st storage, w bool) bool { return false }

var _ = a64.X0 // ensure the a64 import is referenced even before the encoder methods land

func foldBin(op wOp, a, b int64, w bool) int64 { return shared.FoldBin(shared.IntOp(op), a, b, w) }
func foldable(op wOp) bool                     { return shared.Foldable(shared.IntOp(op)) }
func foldCompare(op wOp, a, b int64, w bool) int64 {
	return shared.FoldCompare(shared.IntOp(op), a, b, w)
}

func foldUnaryConst(op wOp, a int64, typ machineType) (int64, machineType, bool) {
	v, wide, ok := shared.FoldUnaryConst(shared.IntOp(op), a, typ.is64())
	if !ok {
		return 0, mtI32, false
	}
	if wide {
		return v, mtI64, true
	}
	return v, mtI32, true
}

var integerSelectLocalReadEnabled = true

var linearIntegerTreeEnabled = true

type linearIntegerTerm struct {
	source      *elem
	coefficient uint32
	index       uint32
	reads       int
	reg         Reg
	owned       bool
}
type linearIntegerTree struct {
	f                         *zT1Fn
	terms                     [8]linearIntegerTerm
	count, budget, operations int
	constant                  uint32
}

// emitLinearIntegerPair covers two surviving terms when their coefficients fit
// one ADD (shifted register). Collection has proved exact modular I32 arithmetic
// over current-local reads, so cancellation neither drops traps nor old values.
func (f *zT1Body) emitLinearIntegerPair(node *elem, dest Reg, tree *linearIntegerTree) Reg {
	var base, index *linearIntegerTerm
	for i := 0; i < tree.count; i++ {
		term := &tree.terms[i]
		if term.coefficient == 0 {
			continue
		}
		if base == nil && term.coefficient == 1 {
			base = term
		} else {
			index = term
		}
	}
	if base == nil || index == nil || index.coefficient == 0 || index.coefficient&(index.coefficient-1) != 0 {
		return regNone
	}
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	needed := 1
	for _, term := range []*linearIntegerTerm{base, index} {
		if term.source.st.kind == stLocalReg {
			blocked = blocked.add(term.source.st.reg)
		} else {
			needed++
		}
	}
	available := 0
	for _, reg := range gpAlloc {
		if !blocked.has(reg) {
			available++
		}
	}
	if available < needed {
		return regNone
	}
	saved := f.pinned
	a, ownA := f.materializeRead(base.source)
	f.pinned = f.pinned.add(a)
	b, ownB := f.materializeRead(index.source)
	f.pinned = f.pinned.add(b)
	result := dest
	if result == regNone {
		result = f.allocReg(0)
	}
	f.a.AddShifted(result, a, b, uint8(bits.TrailingZeros32(index.coefficient)), true)
	f.pinned = saved
	if ownA && a != result {
		f.release(a)
	}
	if ownB && b != a && b != result {
		f.release(b)
	}
	f.stats.peep("linear-integer-pair")
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

var localShiftSnapshotEnabled = true

var localSquareSnapshotEnabled = true

var ordinaryShiftedImmediateEnabled = true

var shiftedALUComparePaddingEnabled = true

var shiftedALUImmediateEnabled = true

// Prefer scarce immutable leases for constants without an immediate form.
var shiftedImmediateHintFilterEnabled = true

var ownedResultSinkEnabled = true

// branchFoldEnabled gates the post-assembly double-branch peephole. On by
// default; WAGO_ARM64_NOBRFOLD=1 disables it for A/B measurement.
var branchFoldEnabled = true

// storeLoadFwdEnabled gates the adjacent store→load forwarding peephole. On by
// default; WAGO_ARM64_NOSTLDFWD=1 disables it for A/B measurement.
var storeLoadFwdEnabled = true

const (
	nopWord = 0xD503201F // NOP (HINT #0)
)

type singleBitTestSite struct {
	off int
	reg Reg
	bit uint8
}

// foldBranchPairs rewrites the `B.cond +8 ; B target` double-branch idiom into a
// single `B.invcond target ; NOP`, in place over the finalized function code.
//
// The idiom is emitted all over the backend: every `br_if` to a structured
// label, every linear `br_table` case, every eqz loop exit lowers to a
// conditional branch that *skips* an unconditional branch to the real target
// (the skip keeps the edge's value-move/converge code, if any, on the taken
// path). When that edge carries no code the two branches collapse to one:
// inverting the condition and pointing it straight at the target removes a
// taken branch and its control dependency.
//
// The rewrite is size-preserving (the freed slot becomes a NOP), so it runs
// after every branch has been patched and never perturbs another offset. It is
// correct as long as nothing branches *into* the middle word (the unconditional
// B that becomes a NOP): an external entrant would otherwise see a NOP where it
// expected a branch. We prove that by collecting every PC-relative branch
// target first and only folding pairs whose middle word is not among them.

// forwardStoreLoads rewrites an SP-relative store immediately followed by a load
// of the same slot at the same width — `STR Xs,[SP,#k] ; LDR Xd,[SP,#k]` — into
// the store plus `MOV Xd,Xs` (or a NOP when Xd==Xs), forwarding the just-stored
// value instead of round-tripping it through memory. The store is kept: a later
// read of the slot must still see it. Emitted around inlined-call arg staging and
// call-adjacent spills, where a value is flushed to its canonical slot and then
// reloaded on the very next instruction.
//
// Correct because the two instructions are adjacent (nothing rewrites the slot or
// SP between them) and only fired when nothing branches to the load: an external
// entrant that skipped the store must genuinely load from memory.

// finalizerOpaqueAt decodes the marker-map representation used by validation.
// Production compaction scans scratch.finalFragments through an ordered cursor
// so it does not pay these hash probes for every emitted word.
func finalizerOpaqueAt(markers map[int]bool, pc int, opaque *bool) bool {
	if markers[finalizerMarkerKey(pc, markerJumpDataEnd)] || markers[finalizerMarkerKey(pc, markerOpaqueDataEnd)] || markers[finalizerMarkerKey(pc, markerPluginEnd)] {
		*opaque = false
	}
	if markers[finalizerMarkerKey(pc, markerJumpDataStart)] || markers[finalizerMarkerKey(pc, markerOpaqueDataStart)] || markers[finalizerMarkerKey(pc, markerPluginStart)] {
		*opaque = true
	}
	return *opaque
}

var crowdedProductsEnabled = true

var selectGroupEnabled = true

type selectGroupValue struct {
	kind  uint8 // 1 local, 2 constant, 3 mask, 4 expression, 5 selected value
	local int
	mask  uint32
	cost  int
}

type selectGroupPlan struct {
	end, maskLocal int
	mask           uint32
}

func (f *zT1Body) emitSelectGroupGuard(plan selectGroupPlan, maskReg Reg, destination int) {
	if plan.mask == ^uint32(0) {
		// The union covers the whole word: no mask materialization is needed.
		if f.opt(optZeroBranch) {
			f.selectGroupSite = f.a.Cbz32(maskReg)
		} else {
			f.cmpImm(maskReg, 0, false)
			f.selectGroupSite = f.a.Bcond(condE)
		}
	} else {
		if !f.a.TstImm32(maskReg, plan.mask) {
			temporary, owned := f.intConstReadReg(storage{kind: stConst, typ: mtI32, cval: int64(plan.mask)}, maskOf(maskReg))
			f.a.TstReg(maskReg, temporary, true)
			if owned {
				f.release(temporary)
			}
		}
		f.selectGroupSite = f.a.Bcond(condE)
	}
	f.selectGroupEnd = plan.end
	f.selectGroupLocal = destination
	f.stats.peep("select-group-guard")
}

func (f *zT1Body) finishSelectGroup(offset int) {
	if f.selectGroupEnd == 0 || offset != f.selectGroupEnd {
		return
	}
	f.patchBranch19(f.selectGroupSite, f.a.Len())
	f.setFactsForLocal(f.selectGroupLocal, 0)
	f.invalidateStoreForward()
	f.invalidateBoundsCert()
	f.selectGroupEnd = 0
}

var selectSinkPureGuardEnabled = true

// Pure integer work can be skipped when a select keeps its destination local.
// Trapping loads/divides and unsupported nodes decline. The bounded weighted
// cost avoids branching around a single cheap operation.
func pureSelectSinkCost(s *stack, e *elem, budget int) (int, bool) {
	if e == nil || budget <= 0 || (e.st.typ != mtI32 && e.st.typ != mtI64) {
		return 0, false
	}
	if e.elemKind() == ekValue {
		switch e.st.kind {
		case stConst, stReg, stSlot, stLocalRef, stLocalReg, stGlobReg:
			return 0, true
		}
		return 0, false
	}
	if !e.isDeferred() {
		return 0, false
	}
	cost := 1
	switch e.deferredOp() {
	case opMul:
		cost = 4
	case opAdd, opSub, opAnd, opOr, opXor, opShl, opShrS, opShrU, opRotl, opRotr:
	default:
		return 0, false
	}
	a, ok := pureSelectSinkCost(s, s.arg0(e), budget-1)
	if !ok {
		return 0, false
	}
	b, ok := pureSelectSinkCost(s, s.arg1(e), budget-1)
	return a + b + cost, ok
}

var selectSourceReadEnabled = true

var selectSubtractEnabled = true

func isSelectLocal(e *elem) bool {
	return e != nil && e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stLocalRef) && !e.st.hasGCRoot()
}

func sameSelectLocal(a, b *elem) bool {
	return isSelectLocal(a) && isSelectLocal(b) && a.st.typ == b.st.typ && a.st.aux == b.st.aux
}

func reverseSelectCompare(cc Cond) Cond {
	switch cc {
	case condL:
		return condG
	case condG:
		return condL
	case condLE:
		return condGE
	case condGE:
		return condLE
	case condB:
		return condA
	case condA:
		return condB
	case condBE:
		return condAE
	case condAE:
		return condBE
	}
	return cc // EQ/NE are symmetric.
}

var shiftedIntegerMultiplyEnabled = true

// wideArithmetic realizes each input before overwriting either result register.
// Input registers remain pinned while other deferred trees are materialized.
// The carry chain is adjacent, with no allocation or loads between its halves.
func (f *zT1Body) wideArithmetic(sub uint32) {
	// Resolve earlier trapping expressions in source order before popping inputs.
	f.materializePendingTraps()
	saved := f.pinned
	count := 2
	if sub <= 20 {
		count = 4
	}
	var regs [4]Reg
	for i := count - 1; i >= 0; i-- {
		e := f.popValue()
		regs[i] = f.materialize(e)
		f.pinned = f.pinned.add(regs[i])
	}
	lo, hi := regs[0], regs[1]
	switch sub {
	case 19:
		f.a.Adds64(lo, lo, regs[2])
		f.a.Adc64(hi, hi, regs[3])
	case 20:
		f.a.Subs64(lo, lo, regs[2])
		f.a.Sbc64(hi, hi, regs[3])
	case 21, 22:
		// High must be computed before the low result destroys the left input.
		hi = f.allocReg(0)
		f.pinned = f.pinned.add(hi)
		if sub == 21 {
			f.a.Smulh(hi, regs[0], regs[1])
		} else {
			f.a.Umulh(hi, regs[0], regs[1])
		}
		f.a.Mul64(lo, regs[0], regs[1])
	}
	f.pinned = saved
	for i := 0; i < count; i++ {
		if regs[i] != lo && regs[i] != hi {
			f.release(regs[i])
		}
	}
	f.pushReg(lo, mtI64)
	f.pushReg(hi, mtI64)
}
