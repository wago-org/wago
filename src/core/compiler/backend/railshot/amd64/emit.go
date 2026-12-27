// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/encoder/amd64"
	"github.com/wago-org/wago/src/core/runtime"
)

// The condense engine: materialize a deferred-action valent block into machine
// code, with target hints (compute the result straight into a destination
// register and reuse operand registers in place). Ported from WARP's
// condenseValentBlock / emitDeferredAction / selectInstr operand folding.

// aluEnc holds the x86 encoding bytes for a binary integer ALU op, matching the
// amd64 encoder's opcode/digit conventions: rr = reg,reg form; rm = reg,mem
// form; digit = /n extension for reg,imm.
type aluEnc struct {
	rr, rm, digit byte
	comm          bool
}

// unitAdjust emits a one-step register adjustment. INC/DEC preserve every flag
// these direct backend sites consume (ZF, or no flags at all), while saving one
// byte over ADD/SUB r,1. Keep the choice compaction-only so ordinary code retains
// its measured flag-writing and front-end behavior.
func (f *fn) unitAdjust(reg Reg, w, increment bool) {
	if f.policy.CompactNative {
		if increment {
			f.a.Inc(reg, w)
		} else {
			f.a.Dec(reg, w)
		}
		f.stats.peep("inc-dec-direct")
		return
	}
	digit := byte(5)
	if increment {
		digit = 0
	}
	f.a.AluRI(digit, reg, 1, w)
}

var aluTable = [...]aluEnc{
	opAdd: {0x01, 0x03, 0, true},
	opSub: {0x29, 0x2B, 5, false},
	opAnd: {0x21, 0x23, 4, true},
	opOr:  {0x09, 0x0B, 1, true},
	opXor: {0x31, 0x33, 6, true},
}

// x86 CMP encodings (used by the compare path): reg,imm via /7; reg,r/m via 0x3B.
const (
	cmpDigit  = 7
	cmpRMcode = 0x3B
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
	panic("amd64: unsupported deferred op")
}

// condenseConvert lowers the integer width conversions (wrap / sign- & zero-
// extend). Each reads the source register and writes the converted value; the
// source register can be reused when there is no target hint.
func (f *fn) condenseConvert(node *elem, dest Reg) Reg {
	// Redundant zero-extend elimination: i64.extend_i32_u of a value already in
	// clean zero-upper form (an i32 produced by a 32-bit instruction, which zeroes
	// the upper 32 bits on x86-64) is a no-op. The semantic fact survives bounded
	// Valent materialization and spills, but local/global reads and signed loads
	// begin unknown and therefore cannot trigger this consumer.
	cleanZExt := node.deferredOp() == opZExt32 && f.s.child0(node).st.valueFacts().has(factUpper32Zero)
	src, srcOwned := f.materializeRead(f.s.child0(node))
	result := dest
	if result == regNone {
		if srcOwned {
			result = src
		} else {
			result = f.allocReg(maskOf(src))
		}
	}
	switch node.deferredOp() {
	case opZExt32:
		if cleanZExt && result == src {
			f.stats.peep("ext-elim") // upper 32 already zero; the mov would be a no-op
			break
		}
		f.a.MovRegReg32(result, src) // 32-bit mov zero-extends into the full register
	case opWrap:
		f.a.MovRegReg32(result, src)
	case opSExt32:
		f.a.Movsxd(result, src)
	case opSExt8:
		if buildfeatures.SignExtensionOps != 0 {
			f.a.Movsx8(result, src, node.valueType().is64())
		}
	case opSExt16:
		if buildfeatures.SignExtensionOps != 0 {
			f.a.Movsx16(result, src, node.valueType().is64())
		}
	}
	if srcOwned && result != src {
		f.release(src)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.setDeferredOp(opNone)
	return result
}

// condenseBinary handles the straight two-operand ALU ops (add/sub/and/or/xor)
// and mul: compute the left operand into dest, then fold the right operand in
// place (const→imm, memory→r/m, reg→reg).
func (f *fn) condenseBinary(node *elem, dest Reg) Reg {
	w := node.valueType().is64()
	left := f.s.child0(node)
	right := f.s.child1(node)
	// A target hint may also hold a pending RHS load's address. Compute through
	// the ordinary allocator before writing that target, keeping both memory
	// reads in their original order and the RHS address live until it is used.
	if dest != regNone && right.isValue() && right.st.kind == stMemRef && right.st.reg == dest {
		result := f.condenseBinary(node, regNone)
		if result != dest {
			f.moveInt(dest, result, node.st.typ)
			f.release(result)
			f.occupy(node, dest)
		}
		return dest
	}
	op := node.deferredOp()
	comm := op.commutative()
	// Integer subtraction from zero is modular negation. Reuse the operand's
	// owned register, copying borrowed locals through ordinary materialization.
	if dest == regNone && op == opSub && left.isValue() &&
		left.st.kind == stConst && left.st.cval == 0 {
		r := f.materialize(right)
		f.a.Neg(r, w)
		f.consumeBlockBelow(node)
		f.occupy(node, r)
		node.setDeferredOp(opNone)
		f.stats.peep("negate-zero-sub")
		return r
	}
	// Keep trapping children in bytecode order. The tracked left value stays
	// spillable while the right subtree claims fixed registers.
	if right.isDeferred() && !f.s.treeReorderSafe(right) && !f.s.treeReorderSafe(left) {
		f.materialize(left)
	}
	if r := f.tryXorByteMask(node, left, right, dest); r != regNone {
		return r
	}
	if r := f.tryLinearIntegerPair(node, dest); r != regNone {
		return r
	}

	// The two-address lowering below evaluates right before left. For a
	// commutative, non-trapping tree, make the child with the larger bounded
	// register need the right child so it is condensed first and only its result
	// stays live while the cheaper child is emitted. This is the local
	// Sethi-Ullman choice, applied directly to Valent's existing tree.
	// Regional local registers are assigned from bytecode-order lifetimes. Keep
	// their expression evaluation in bytecode order: commuting a deferred tree
	// can extend a local read across an interval eviction and observe a reused
	// register. The ordinary allocator has no such position-based ownership.
	if len(f.intervalReg) == 0 && comm && left.isDeferred() &&
		f.s.treeRegisterNeed(left) > f.s.treeRegisterNeed(right) &&
		f.s.treeReorderSafe(left) && f.s.treeReorderSafe(right) {
		f.stats.peep("tree-order-candidate")
		if f.opt(optTreeOrder) {
			left, right = right, left
			f.stats.peep("tree-order")
		}
	}

	// Commutative reassociation (selectInstr): swap operands so the cheaper form
	// falls out. (1) a constant left folds as an immediate rather than being loaded
	// into dest. (2) a memory left (spill slot / frame local / deferred load) with an
	// owned-register right accumulates into that register and folds the memory as an
	// r/m operand — `add rr,[m]` — instead of loading [m] into dest then adding rr
	// (the mirror of the memory-on-the-right case already folded by applyALU).
	if comm && left.isValue() {
		swapConst := left.st.kind == stConst && !(right.isValue() && right.st.kind == stConst)
		swapMem := commuteMemLeftEnabled && right.isValue() && right.st.kind == stReg &&
			(left.st.kind == stSlot || left.st.kind == stLocalRef || left.st.kind == stMemRef)
		if swapConst || swapMem {
			left, right = right, left
			if swapMem {
				f.stats.peep("commute-mem-left")
			}
		}
	}

	// Scaled-index fusion: add(x, shl(y, k∈1..3)) → `lea dest,[x + y*2ᵏ]` — one
	// instruction replacing shl+add. The common AssemblyScript array-address
	// shape (`base + (i << log2size)`).
	if op == opAdd {
		if r := f.tryLeaScaledAdd(node, left, right, dest); r != regNone {
			return r
		}
	}

	// Strength-reduce x * {3,5,9} to a single LEA `[x + x*{2,4,8}]` (base == index
	// == x), replacing an IMUL by a small constant. The multiplier sits on the
	// right after the commutative swap above.
	if op == opMul {
		if r := f.tryLeaMul(node, left, right, dest); r != regNone {
			return r
		}
		if r := f.tryMulConstThreeOp(node, left, right, dest, w); r != regNone {
			return r
		}
	}

	if r := f.tryAssociativeTree(node, dest); r != regNone {
		return r
	}

	// A commutative self-update does not need to preserve the old destination in
	// a spill slot. Make it the accumulator and evaluate the other operand first:
	//
	//     dest = left op dest  ->  dest = dest op left
	//
	// The register is already occupied, so ordinary allocation cannot reuse it.
	// Exclude x86's fixed-role registers: a div/rem/shift inside the other operand
	// may claim one of those directly even while it is occupied.
	fixedDest := dest == RAX || dest == RDX || dest == RCX
	fixedDestSafe := f.s.fixedSelfUpdateAccumulatorSafe(dest, left, f.opt(optCommuteFixedSelfUpdate))
	commuteSelfUpdate := comm && dest != regNone && fixedDestSafe &&
		right.isValue() &&
		(right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg) &&
		right.st.reg == dest
	if commuteSelfUpdate {
		f.stats.peep("commute-self-update-candidate")
	}
	if f.opt(optCommuteSelfUpdate) && commuteSelfUpdate {
		// Preserve the old destination while evaluating the original left operand,
		// then consume that value directly into the destination. This is the same
		// native order as swapping the operands, but it avoids routing the common
		// self-update case through the generic RHS relocation and LHS sink logic.
		savedPinned := f.pinned
		f.pinned = f.pinned.add(dest)
		if left.isDeferred() {
			f.condense(left, regNone)
		}
		if op == opMul {
			f.applyMul(dest, left, w)
		} else {
			if regallocCheckEnabled {
				checkNativeSourceALUBefore(f, node, right, left)
			}
			f.applyALU(aluTable[op], dest, left, w)
			if regallocCheckEnabled {
				checkNativeSourceALUAfter(f)
			}
		}
		f.pinned = savedPinned
		f.stats.peep("commute-self-update")
		if fixedDest {
			f.stats.peep("commute-fixed-self-update")
		}
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		node.setDeferredOp(opNone)
		return dest
	}

	// Materialize the RHS into a safe, foldable operand BEFORE the LHS overwrites
	// dest: condense a deferred RHS to a fresh register, and copy a register RHS
	// out if it aliases dest.
	savedPinned := f.pinned
	rightReleaseAfter := regNone
	if right.isDeferred() {
		rr := f.condense(right, regNone)
		// Computing the LHS next can clobber the just-condensed RHS register: it
		// writes into `dest` (so a RHS that landed in dest is lost — e.g. a div
		// consumer passes dest=RAX and the RHS div result also lands in RAX), and a
		// deferred LHS may be a div/rem or shift that hard-targets RAX/RDX or RCX
		// regardless of dest and pins. In either case the LHS op spills its own
		// node, not this detached operand, so the corruption goes silently. Relocate
		// the RHS to a scratch register clear of all those and pin it across the LHS.
		fixedHazard := left.isDeferred() && (rr == RAX || rr == RDX || rr == RCX)
		if fixedHazard || (dest != regNone && rr == dest) {
			avoid := maskOf(RAX, RDX, RCX)
			if dest != regNone {
				avoid = avoid.union(maskOf(dest))
			}
			if safe := f.allocRegOrNone(avoid); safe != regNone {
				f.moveInt(safe, rr, node.valueType())
				f.release(rr)
				rr = safe
				f.pinned = f.pinned.add(rr)
				// Keep the relocated value owned by its existing operand-stack node.
				// The register is pinned until the LHS has been condensed, so normal
				// allocation cannot spill it; tracking the owner still makes any
				// forced spill update the operand consumed below instead of leaving a
				// detached register copy. Reusing the arena node also avoids one heap
				// allocation for every relocation.
				f.occupy(right, rr)
				f.stats.peep("rhs-relocate")
				rightReleaseAfter = rr
			} else {
				// Nested hazards can exhaust the hazard-free registers (each level
				// pins one relocated RHS). Park this RHS in a tracked spill slot
				// instead — the ALU folds it back as an r/m operand. `right` is the
				// on-stack condensed node, so the slot stays visible to the
				// allocator until consumeBlockBelow erases it.
				f.spill(right)
			}
		}
		// Otherwise leave `right` as the condensed on-stack node (do NOT detach into
		// a {stReg: rr} copy): computing the LHS can spill it under register pressure
		// — reached most readily via a load's inline bounds check (explicit mode),
		// whose allocReg reclaims rr — and applyALU then folds it back from its spill
		// slot. A detached copy would instead read rr after the spill freed and reused
		// it, silently reading a clobbered register (the inflate/flush_block
		// explicit-mode miscompile: the i64 bit-buffer OR). The on-stack node tracks
		// the spill; consumeBlockBelow erases it and applyALU releases its register.
		// Mirrors the spill-fallback in the relocate branch above.
	} else if (right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg) && dest != regNone && right.st.reg == dest {
		// In-place self-update (e.g. `x = (a<<b) | x`): the old RHS lives in dest,
		// which computing the LHS will overwrite. Spill it to a slot so applyALU
		// folds it from memory. Copying it into a scratch register and computing the
		// LHS through that scratch instead risks the scratch being reused under
		// register pressure (an unpinned copy → the guard-page miscompile), while
		// pinning the copy perturbs the allocator's register choices for unrelated
		// values (a two-consumer value desynced → a quicksort miscompile). Spilling
		// touches no register, so it is safe on both counts and folds as an r/m
		// operand. (The inflate/flush_block guard-page miscompile: `L11 = (…) | L11`.)
		f.spill(right)
	}

	// A deferred RHS can become an owned register only after the early operand
	// selection above. Reconsider that newly available form without reordering
	// either subtree: accumulate in its register and fold the private frame read.
	// Guest-memory operands are excluded here; their trap order stays unchanged.
	// Canonical frame carriers may retain a wider type than their consumer. Keep
	// their existing materialization path so folded reads preserve input width.
	if lateFrameCommuteEnabled && dest == regNone && node.deferredOp().commutative() &&
		left.isValue() && left.valueType() == node.valueType() &&
		right.isValue() && right.st.kind == stReg &&
		(left.st.kind == stSlot || left.st.kind == stLocalRef) {
		left, right = right, left
		f.stats.peep("late-frame-commute")
	}

	if dest == regNone {
		// selectInstr forms (choose the cheapest emission):
		//  - LEA add:  `lea dst, [local + reg|imm]` computes local+x in one insn
		//    without clobbering the pinned local (which reg-reg add would require a
		//    preceding copy for).
		//  - in-place: reuse an owned-register left as the destination, so the op
		//    accumulates in place with no preceding mov.
		if node.deferredOp() == opAdd && left.isValue() && ((left.st.kind == stLocalReg && f.locals[left.st.index()].state != lsMem) || left.st.kind == stGlobReg) && leaRightOK(right) && !(right.st.kind == stLocalReg && f.locals[right.st.index()].state == lsMem) {
			avoid := maskOf(left.st.reg)
			if right.st.kind == stReg || right.st.kind == stLocalReg || right.st.kind == stGlobReg {
				avoid = avoid.add(right.st.reg)
			}
			if leaDest := f.allocRegOrNone(avoid); leaDest != regNone {
				f.emitLeaAdd(leaDest, left.st.reg, right, w)
				f.pinned = savedPinned
				f.release(rightReleaseAfter)
				f.consumeBlockBelow(node)
				f.occupy(node, leaDest)
				node.setDeferredOp(opNone)
				return leaDest
			}
		}
		if left.isValue() && left.st.kind == stReg {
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
		if regallocCheckEnabled {
			checkNativeSourceALUBefore(f, node, left, right)
		}
		f.applyALU(aluTable[node.deferredOp()], dest, right, w)
		if regallocCheckEnabled {
			checkNativeSourceALUAfter(f)
		}
	}
	f.pinned = savedPinned
	f.release(rightReleaseAfter)

	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	return dest
}

func (s *stack) fixedSelfUpdateAccumulatorSafe(dest Reg, other *elem, enabled bool) bool {
	if dest != RAX && dest != RDX && dest != RCX {
		return true
	}
	return enabled && s.treeAccumulatorSafe(other)
}

// tryXorByteMask lowers `(x ^ i32.load8_u(...)) & 255` with an 8-bit XOR.
// MOVZX has already cleared the destination's upper bits, so XORing only its low
// byte produces the masked result directly and removes the 32-bit AND. CRC table
// indices use this twice per inner iteration.
func (f *fn) tryXorByteMask(node, left, right *elem, dest Reg) Reg {
	if node.deferredOp() != opAnd || node.valueType() != mtI32 {
		return regNone
	}
	var xor *elem
	switch {
	case right.isValue() && right.st.kind == stConst && right.st.cval == 255:
		xor = left
	case left.isValue() && left.st.kind == stConst && left.st.cval == 255:
		xor = right
	default:
		return regNone
	}
	if xor == nil || !xor.isDeferred() || xor.deferredOp() != opXor || xor.valueType() != mtI32 {
		return regNone
	}
	byteArg, other := f.s.child0(xor), f.s.child1(xor)
	isByteLoad := func(e *elem) bool {
		return e != nil && e.isValue() && e.st.kind == stMemRef &&
			e.st.typ == mtI32 && e.st.memSize() == 1 && !e.st.memSigned()
	}
	if !isByteLoad(byteArg) {
		byteArg, other = other, byteArg
		if !isByteLoad(byteArg) {
			return regNone
		}
	}
	if other == nil || !other.isValue() {
		return regNone
	}
	// The byte load may be the left operand. Only commute it past values whose
	// materialization cannot trap, preserving Wasm's left-to-right trap order.
	switch other.st.kind {
	case stReg, stLocalReg, stGlobReg, stLocalRef, stGlobalRef, stSlot, stConst:
	default:
		return regNone
	}
	src, owned := f.materializeRead(other)
	f.pinned = f.pinned.add(src)
	out := dest
	if out == regNone || out == src {
		out = f.allocReg(maskOf(src))
	}
	f.condenseInto(byteArg, out) // movzx preserves a zero upper 24 bits.
	f.a.AluRR8(0x30, out, src)   // xor out.low8, src.low8
	f.pinned = f.pinned.remove(src)
	if owned {
		f.release(src)
	}
	if dest != regNone && out != dest {
		f.a.MovRegReg32(dest, out)
		f.release(out)
		out = dest
	}
	f.stats.peep("xor-byte-mask")
	f.consumeBlockBelow(node)
	f.occupy(node, out)
	node.setDeferredOp(opNone)
	return out
}

// shlByConst123 reports whether e is a deferred shl of node-typ t by a constant
// masked count in 1..3 (an LEA-encodable scale), returning the count.
func (s *stack) shlByConst123(e *elem, t machineType) (int, bool) {
	if e == nil || !e.isDeferred() || e.deferredOp() != opShl || e.valueType() != t {
		return 0, false
	}
	c := s.child1(e)
	if c == nil || !c.isValue() || c.st.kind != stConst {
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

// leaOperandSafe reports whether e can be materialized while another LEA input
// is pinned. Keep this deliberately narrow: straight ALU trees and constant
// shifts honor the allocator's pinned set, while div/rem and variable shifts
// reserve fixed RAX/RDX/RCX roles that can displace an already-materialized
// input. Values (including deferred memory loads) are safe.
func (s *stack) leaOperandSafe(e *elem) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return true
	}
	if !e.isDeferred() {
		return false
	}
	if isBinALU(e.deferredOp()) {
		return s.leaOperandSafe(s.child0(e)) && s.leaOperandSafe(s.child1(e))
	}
	if isShift(e.deferredOp()) && e.child1ID() != 0 && s.child1(e).isValue() && s.child1(e).st.kind == stConst {
		return s.leaOperandSafe(s.child0(e))
	}
	return false
}

// tryLeaScaledAdd lowers add(x, shl(y,k)) (either operand order) as a single
// scaled-index LEA. Returns the result register, or regNone when the shape
// doesn't match.
func (f *fn) tryLeaScaledAdd(node, left, right *elem, dest Reg) Reg {
	w := node.valueType().is64()
	shl := right
	k, ok := f.s.shlByConst123(shl, node.valueType())
	if !ok {
		shl = left
		if k, ok = f.s.shlByConst123(shl, node.valueType()); !ok {
			return regNone
		}
	}
	other := left
	if shl == left {
		other = right
	}
	if shl.child0ID() == 0 {
		return regNone
	}

	// Materialize nested ALU address expressions too, but reject any subtree that
	// can reserve fixed registers underneath the other live input. Materialize the
	// base and the unshifted index in original Wasm operand order so deferred loads
	// retain precise trap ordering.
	if !f.s.leaOperandSafe(other) || !f.s.leaOperandSafe(f.s.child0(shl)) {
		return regNone
	}
	firstElem, secondElem := other, f.s.child0(shl)
	if shl == left {
		firstElem, secondElem = f.s.child0(shl), other
	}
	first, firstOwned := f.materializeRead(firstElem)
	f.pinned = f.pinned.add(first)
	second, secondOwned := f.materializeRead(secondElem)
	f.pinned = f.pinned.remove(first)
	x, xOwned, y, yOwned := first, firstOwned, second, secondOwned
	if shl == left {
		x, xOwned, y, yOwned = second, secondOwned, first, firstOwned
	}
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
	f.a.LeaScaledW(dest, x, y, uint8(k), 0, w)
	if yOwned && y != dest {
		f.release(y)
	}
	if xOwned && x != dest {
		f.release(x)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	return dest
}

// tryLeaMul lowers x * {3,5,9} as a single LEA `dest = [x + x*{2,4,8}]` (base ==
// index == x), replacing an IMUL by a small constant. Returns regNone when the
// shape doesn't match. The multiplicand must be concrete: condensing a deferred
// operand here could hard-clobber RAX/RDX/RCX under the LEA (same hazard as
// tryLeaScaledAdd guards against).
func (f *fn) tryLeaMul(node, left, right *elem, dest Reg) Reg {
	if !right.isValue() || right.st.kind != stConst {
		return regNone
	}
	var scaleLog uint8
	switch right.st.cval {
	case 3:
		scaleLog = 1
	case 5:
		scaleLog = 2
	case 9:
		scaleLog = 3
	default:
		return regNone
	}
	if !left.isValue() {
		return regNone
	}
	w := node.valueType().is64()
	x, xOwned := f.materializeRead(left) // LEA never writes its sources; a pinned local reads in place
	if dest == regNone {
		if xOwned {
			dest = x // reuse the owned multiplicand in place
		} else {
			dest = f.allocReg(0)
		}
	}
	f.a.LeaScaledW(dest, x, x, scaleLog, 0, w)
	if xOwned && x != dest {
		f.release(x)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	return dest
}

// leaRightOK reports whether the right add operand can be an LEA index/displacement.
func leaRightOK(right *elem) bool {
	if !right.isValue() {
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

// emitLeaAdd emits `dst = base + right` via LEA (base is a register-resident value
// that must be preserved). Releases an owned register right.
func (f *fn) emitLeaAdd(dst, base Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		f.a.LeaDispW(dst, base, int32(right.st.cval), w)
	case stReg:
		f.a.LeaScaledW(dst, base, right.st.reg, 0, 0, w)
		f.release(right.st.reg)
	case stLocalReg, stGlobReg:
		f.a.LeaScaledW(dst, base, right.st.reg, 0, 0, w) // pinned local/global; never released
	default:
		panic("amd64: emitLeaAdd unsupported right storage")
	}
}

// condenseShift lowers shl/shr_s/shr_u/rotl/rotr. A constant count folds to an
// immediate shift; a variable count must live in CL (x86 constraint), so it is
// forced into RCX and the value is shifted by CL.
func (f *fn) condenseShift(node *elem, dest Reg) Reg {
	if r, ok := f.tryPredicateShift(node, dest); ok {
		return r
	}
	w := node.valueType().is64()
	digit := shiftDigit(node.deferredOp())
	left := f.s.child0(node)
	right := f.s.child1(node)
	savedPinned := f.pinned

	if right.isValue() && right.st.kind == stConst {
		if f.bmi2Rorx && (node.deferredOp() == opRotr || node.deferredOp() == opRotl) {
			mask := int64(31)
			if w {
				mask = 63
			}
			count := right.st.cval & mask
			if node.deferredOp() == opRotl {
				count = (-count) & mask
			}
			if dest != regNone {
				f.pinned = f.pinned.add(dest)
			}
			src, owned := f.materializeRead(left)
			if dest == regNone {
				f.pinned = f.pinned.add(src)
				dest = f.allocReg(maskOf(src))
				f.pinned = savedPinned
			}
			f.a.Rorx(dest, src, byte(count), w)
			if owned && src != dest {
				f.release(src)
			}
			f.pinned = savedPinned
			f.consumeBlockBelow(node)
			f.occupy(node, dest)
			node.setDeferredOp(opNone)
			f.stats.peep("bmi2-rorx")
			return dest
		}
		if dest == regNone {
			// Evaluate the full source before choosing the destructive destination.
			// A deferred source can borrow several regional locals; reserving a
			// destination first may evict one before its use. An owned result can
			// be reused; a borrowed source still needs a protected copy.
			src, owned := f.materializeRead(left)
			if shiftOwnedDestinationEnabled && owned {
				dest = src
				f.stats.peep("shift-owned-destination")
			} else {
				f.pinned = f.pinned.add(src)
				dest = f.allocReg(maskOf(src))
				f.pinned = savedPinned
			}
		}
		f.pinned = f.pinned.add(dest)
		f.condenseInto(left, dest)
		mask := int64(31)
		if w {
			mask = 63
		}
		f.a.ShiftImm(digit, dest, byte(right.st.cval&mask), w)
		f.pinned = savedPinned
		f.consumeBlockBelow(node)
		f.occupy(node, dest)
		node.setDeferredOp(opNone)
		return dest
	}

	// Keep the left operand spillable while evaluating the count.
	f.materialize(left)
	cnt := f.materialize(right)
	if cnt != RCX {
		f.spillIfUsed(RCX)
		f.moveInt(RCX, cnt, node.valueType())
		f.release(cnt)
	}
	f.pinned = f.pinned.add(RCX)
	val := f.materialize(left)
	f.a.ShiftCL(digit, val, w)
	f.pinned = savedPinned
	f.release(RCX)
	result := val
	if dest != regNone && dest != val {
		f.moveInt(dest, val, node.valueType())
		f.release(val)
		result = dest
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.setDeferredOp(opNone)
	return result
}

// condenseCompare lowers the relational ops and eqz to a CMP/TEST + SETcc,
// producing a 0/1 i32 result. (Fusing compares directly into branches is a later
// optimization; Phase 1 materializes the boolean.)
func (f *fn) condenseCompare(node *elem, dest Reg) Reg {
	foldedCC, folded := f.tryMemoryCompareToFlags(node)
	if !folded {
		foldedCC, folded = f.tryMaskedPredicateToFlags(node)
	}
	if folded {
		result := dest
		if result == regNone {
			result = f.allocReg(0)
		}
		f.stats.peep("compare-setcc")
		f.a.SetccReg(foldedCC, result)
		f.occupy(node, result)
		node.st.typ = mtI32
		node.setDeferredOp(opNone)
		return result
	}
	w := node.valueType().is64()
	left := f.s.child0(node)

	// cmp/test read the left comparand read-only, so a borrowed pinned-local/global
	// register can feed the compare in place — no copy — provided nothing between
	// the read and the compare writes it. That holds for eqz and for a constant
	// right operand (the compare is emitted immediately, the only intervening emit
	// being a const load into a fresh temp). For any other right operand we keep the
	// copy: a deferred right could be condensed here and clobber, and comparing the
	// live pinned register afterwards would read a post-write value. When L is a
	// borrowed register the trailing setcc must not clobber it, so the boolean lands
	// in a separate register (dest or a fresh temp) instead of reusing L.
	inPlaceOK := node.deferredOp() == opEqz ||
		(f.s.child1(node).isValue() && f.s.child1(node).st.kind == stConst)
	var L Reg
	ownL := true
	if inPlaceOK {
		L, ownL = f.materializeRead(left)
	} else {
		L = f.materialize(left)
		// Evaluate left first, but keep it spillable while the right subtree
		// reserves fixed registers. Reload its current location afterwards.
		if f.s.child1(node).isDeferred() {
			f.condense(f.s.child1(node), regNone)
			L = f.materialize(left)
		}
	}
	f.pinned = f.pinned.add(L)

	var cc Cond
	if node.deferredOp() == opEqz {
		cc = condE
		f.a.TestSelf(L, w)
	} else {
		cc = condOf(node.deferredOp())
		right := f.s.child1(node)
		if regallocCheckEnabled {
			f.checkUse(right)
		}
		switch right.st.kind {
		case stConst:
			if fitsImm32(right.st.cval) {
				f.a.AluRI(cmpDigit, L, int32(right.st.cval), w)
			} else {
				t := f.allocReg(maskOf(L))
				f.loadConst(t, right.st)
				f.cmpRR(L, t, w)
				f.release(t)
			}
		case stReg:
			f.cmpRR(L, right.st.reg, w)
			f.release(right.st.reg)
		case stLocalReg:
			if f.locals[right.st.index()].state == lsMem {
				f.a.AluRM(cmpRMcode, L, RSP, f.localAddr(right.st.index()), w)
			} else {
				f.cmpRR(L, right.st.reg, w) // pinned local; never release
			}
		case stGlobReg:
			f.cmpRR(L, right.st.reg, w) // pinned global; never release
		case stSlot:
			if regallocCheckEnabled {
				f.checkFoldedUse(right)
			}
			f.a.AluRM(cmpRMcode, L, RSP, f.spillOff(right.st.slotIndex()), w)
		case stLocalRef:
			if regallocCheckEnabled {
				f.checkFoldedUse(right)
			}
			f.a.AluRM(cmpRMcode, L, RSP, f.localAddr(right.st.index()), w)
		case stMemRef:
			if memRefFoldable(right.st, w) && !f.memRefBorrowInMem(right.st) {
				if regallocCheckEnabled {
					f.checkConsumeMemRef(right)
				}
				f.a.AluIdx(cmpRMcode, L, RBX, right.st.reg, right.st.memDisp(), w)
			} else {
				// A narrow/wide mismatch needs a register value. Preserve a pinned
				// local whose register is only borrowed as the load address.
				r := f.memRefValue(right, maskOf(L))
				f.cmpRR(L, r, w)
				f.release(r)
			}
			f.releaseMemRef(right.st)
		}
	}
	f.pinned = f.pinned.remove(L)

	// Choose the register the setcc boolean lands in. If we own L (a scratch temp),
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
	f.a.SetccReg(cc, result)
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.st.typ = mtI32 // relational result is always i32
	node.setDeferredOp(opNone)
	return result
}

// condenseUnary selects native bit-count instructions or baseline AMD64 code.
func (f *fn) condenseUnary(node *elem, dest Reg) Reg {
	w := node.valueType().is64()
	// lzcnt/tzcnt/popcnt read their source read-only, so a register-resident source
	// (a pinned local or owned temp) can feed the op directly — no copy.
	arg := f.s.child0(node)
	var src Reg
	srcOwned := true
	if arg.isValue() && ((arg.st.kind == stLocalReg && f.locals[arg.st.index()].state != lsMem) || arg.st.kind == stGlobReg) {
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
		if f.a.BitCountState&shared.BitCountLZCNT != 0 {
			f.a.Lzcnt(result, src, w)
			f.a.BitCountState |= shared.BitCountLZCNT << 4
		} else {
			f.a.Bsr(result, src, w)
			zero := f.a.JccPlaceholder(amd64.CondE)
			width := int32(32)
			if w {
				width = 64
			}
			f.a.AluRI(6, result, width-1, false) // index XOR (width-1) = clz
			end := f.a.JmpPlaceholder()
			f.a.PatchRel32(zero, f.a.Len())
			f.a.MovImm32(result, width)
			f.a.PatchRel32(end, f.a.Len())
		}
	case opCtz:
		if f.a.BitCountState&shared.BitCountTZCNT != 0 {
			f.a.Tzcnt(result, src, w)
			f.a.BitCountState |= shared.BitCountTZCNT << 4
		} else {
			f.a.Bsf(result, src, w)
			nonzero := f.a.JccPlaceholder(amd64.CondNE)
			width := int32(32)
			if w {
				width = 64
			}
			f.a.MovImm32(result, width)
			f.a.PatchRel32(nonzero, f.a.Len())
		}
	case opPopcnt:
		if f.a.BitCountState&shared.BitCountPOPCNT != 0 {
			f.a.Popcnt(result, src, w)
			f.a.BitCountState |= shared.BitCountPOPCNT << 4
		} else {
			f.popcntSWAR(result, src, w)
		}
	}
	if srcOwned && result != src {
		f.release(src)
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.setDeferredOp(opNone)
	return result
}

// popcntSWAR counts bits with two register temporaries and no runtime helper.
func (f *fn) popcntSWAR(result, src Reg, w bool) {
	if result != src {
		if w {
			f.a.MovReg64(result, src)
		} else {
			f.a.MovRegReg32(result, src)
		}
	}
	tmp := f.allocReg(maskOf(result, src))
	defer f.release(tmp)
	var mask Reg
	if w {
		mask = f.allocReg(maskOf(result, src, tmp))
		defer f.release(mask)
	}
	f.swarShift(tmp, result, 1, w)
	f.swarAnd(tmp, mask, 0x5555555555555555, w, true)
	f.a.AluRR(0x29, result, tmp, w)
	f.swarShift(tmp, result, 2, w)
	f.swarAnd(result, mask, 0x3333333333333333, w, true)
	f.swarAnd(tmp, mask, 0x3333333333333333, w, false)
	f.a.AluRR(0x01, result, tmp, w)
	f.swarShift(tmp, result, 4, w)
	f.a.AluRR(0x01, result, tmp, w)
	f.swarAnd(result, mask, 0x0f0f0f0f0f0f0f0f, w, true)
	if w {
		f.a.MovImm64(mask, 0x0101010101010101)
		f.a.IMul(result, mask, true)
		f.a.ShiftImm(5, result, 56, true)
	} else {
		f.a.ImulRI(result, 0x01010101, false)
		f.a.ShiftImm(5, result, 24, false)
	}
}

//go:noinline
func (f *fn) swarShift(dst, src Reg, count byte, w bool) {
	f.a.AluRR(0x89, dst, src, w)
	f.a.ShiftImm(5, dst, count, w)
}

//go:noinline
func (f *fn) swarAnd(dst, mask Reg, value uint64, w, load bool) {
	if w {
		if load {
			f.a.MovImm64(mask, value)
		}
		f.a.AluRR(0x21, dst, mask, true)
	} else {
		f.a.AluRI(4, dst, int32(value), false)
	}
}

// condenseDivRem lowers div_s/div_u/rem_s/rem_u using x86's fixed RDX:RAX / RAX
// (quotient) / RDX (remainder) registers, with the two wasm-mandated integer
// division traps: divide-by-zero (all four ops) and the signed INT_MIN/-1
// overflow (div_s only; rem_s must instead yield 0 without faulting).
var borrowedDivRemEnabled = true

func (f *fn) condenseDivRem(node *elem, dest Reg) Reg {
	if r, ok := f.tryDivRemConstPair(node, dest); ok {
		return r
	}
	w := node.valueType().is64()
	signed := node.deferredOp() == opDivS || node.deferredOp() == opRemS
	wantRem := node.deferredOp() == opRemS || node.deferredOp() == opRemU
	left := f.s.child0(node)
	right := f.s.child1(node)

	// Constant divisor: strength-reduce to shifts / multiply-high, avoiding idiv.
	if right.isValue() && right.st.kind == stConst {
		if r, ok := f.tryDivByConst(node, dest, right.st.cval); ok {
			return r
		}
	}

	if !f.s.treeReorderSafe(right) && !f.s.treeReorderSafe(left) {
		f.materialize(left)
	}

	// Reserve RAX (dividend/quotient) and RDX (high half/remainder).
	f.spillIfUsed(RAX)
	f.spillIfUsed(RDX)
	f.pinned = f.pinned.add(RAX)
	f.pinned = f.pinned.add(RDX)

	// Divisor into any non-RAX/RDX register: those hold the dividend and the
	// high-half/remainder during the divide, so the divisor must live elsewhere or
	// Cdq/XorSelf32 would corrupt it. materialize does not honor that constraint —
	// and if `right` is itself a div/rem its result lands in RAX/RDX and its own
	// reservation clears our pins — so re-assert RAX/RDX and relocate if needed.
	// DIV reads its divisor without writing it. Concrete pinned operands outside
	// the fixed dividend/result pair can stay in their local/global home.
	divisor, divisorOwned := regNone, true
	if f.opt(optBorrowedDivRem) && right.isValue() && (right.st.kind == stLocalReg || right.st.kind == stGlobReg) && right.st.reg != RAX && right.st.reg != RDX {
		divisor, divisorOwned = f.materializeRead(right)
		f.stats.peep("divisor-local-borrow")
	} else {
		divisor = f.materialize(right)
	}
	f.pinned = f.pinned.add(RAX)
	f.pinned = f.pinned.add(RDX)
	if divisor == RAX || divisor == RDX || (divisor == RCX && left.isDeferred()) {
		avoid := regMask(0)
		if left.isDeferred() {
			avoid = maskOf(RCX)
		}
		safe := f.allocReg(avoid) // avoids pinned RAX/RDX and RCX when left may shift
		f.a.MovReg64(safe, divisor)
		if divisorOwned {
			f.release(divisor)
		}
		f.occupy(right, safe)
		divisor = safe
		divisorOwned = true
	}
	f.pinned = f.pinned.add(divisor)

	// Dividend into RAX.
	f.condenseInto(left, RAX)

	// Divide-by-zero traps for every division op.
	f.a.TestSelf(divisor, w)
	f.trapIf(condE, trapDivZero)

	switch {
	case signed && !wantRem: // div_s: INT_MIN / -1 would raise #DE — trap it as overflow
		f.a.AluRI(7, divisor, -1, w) // cmp divisor, -1
		noOvf := f.a.JccPlaceholder(condNE)
		f.cmpIntMin(w) // cmp dividend (RAX), INT_MIN
		f.trapIf(condE, trapDivOverflow)
		f.a.PatchRel32(noOvf, f.a.Len())
		f.a.Cdq(w) // sign-extend RAX → RDX:RAX
		f.a.Idiv(divisor, w)
	case signed: // rem_s: x % -1 == 0, computed directly to avoid the #DE on INT_MIN/-1
		f.a.AluRI(7, divisor, -1, w) // cmp divisor, -1
		notM1 := f.a.JccPlaceholder(condNE)
		f.a.XorSelf32(RDX) // remainder is 0
		done := f.a.JmpPlaceholder()
		f.a.PatchRel32(notM1, f.a.Len())
		f.a.Cdq(w)
		f.a.Idiv(divisor, w)
		f.a.PatchRel32(done, f.a.Len())
	default: // div_u / rem_u
		f.a.XorSelf32(RDX) // zero RDX (clears upper 64 too)
		unit := -1
		if wantRem && f.opt(optBranchFold) {
			f.a.AluRI(7, divisor, 1, w)
			unit = f.a.JccPlaceholder(condE)
		}
		f.a.Div(divisor, w)
		if unit >= 0 {
			f.a.PatchRel32(unit, f.a.Len())
			f.stats.peep("rem-unit-divisor")
		}
	}

	src := RAX
	if wantRem {
		src = RDX
	}
	f.pinned = f.pinned.remove(RAX)
	f.pinned = f.pinned.remove(RDX)
	f.pinned = f.pinned.remove(divisor)
	if divisorOwned {
		f.release(divisor)
	}

	result := src
	if dest != regNone && dest != src {
		result = dest
		f.moveInt(dest, src, node.valueType())
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.setDeferredOp(opNone)
	return result
}

// cmpIntMin compares the dividend in RAX against the type's most-negative value
// (INT_MIN), for the div_s overflow check. The 32-bit INT_MIN fits an imm32; the
// 64-bit one uses the already-reserved RDX, which Cdq overwrites next. Do not
// allocate here: a spill inside this conditional guard would be skipped when
// the divisor is not -1, leaving the merged allocator state incorrect.
func (f *fn) cmpIntMin(w bool) {
	if w {
		f.a.MovImm64(RDX, 0x8000000000000000)
		f.a.AluRR(0x39, RAX, RDX, true) // cmp rax, INT64_MIN
	} else {
		f.a.AluRI(7, RAX, int32(-2147483648), false) // cmp eax, INT_MIN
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
			f.moveInt(dest, e.st.reg, e.st.typ)
			f.release(e.st.reg)
		}
	case stConst:
		f.loadConst(dest, e.st)
	case stFuncRef:
		f.a.Load64(dest, RBX, -int32(offFuncRefDescPtr))
		f.a.TestSelf(dest, true)
		f.trapIf(condE, trapIndirectOOB)
		f.a.LeaDisp(dest, dest, int32((e.st.aux+1)*runtime.FuncRefDescBytes))
	case stSlot:
		if f.opt(optCanonicalI32) && e.st.typ == mtI32 {
			f.a.Load32(dest, RSP, f.spillOff(e.st.slotIndex()))
		} else {
			f.a.Load64(dest, RSP, f.spillOff(e.st.slotIndex()))
		}
	case stLocalRef:
		f.loadFrameInt(dest, f.localAddr(e.st.index()), e.st.typ)
	case stLocalReg:
		if f.locals[e.st.index()].state == lsMem {
			f.loadFrameInt(dest, f.localAddr(e.st.index()), e.st.typ)
		} else if e.st.reg != dest {
			f.moveInt(dest, e.st.reg, e.st.typ) // copy from the pinned local; never release it
		}
	case stGlobReg:
		if e.st.reg != dest {
			f.moveInt(dest, e.st.reg, e.st.typ) // copy from the pinned global; never release it
		}
	case stMemRef:
		f.loadMemRef(dest, e) // emit the deferred load into dest
		f.releaseMemRef(e.st)
	}
	if regallocCheckEnabled {
		f.checkOccupy(e, dest, false)
	}
}

// applyALU emits `dest = dest <op> right`, folding the right operand: constants
// as immediates, memory-resident operands as an r/m read, registers as reg-reg.
func (f *fn) applyALU(enc aluEnc, dest Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		// `i64.and x, mask` for any mask confined to the low 32 bits is exactly
		// `and r32, imm32`: the 32-bit destination write clears the upper half. This
		// saves REX.W for small masks and avoids a temporary register for masks with
		// bit 31 set, which the 64-bit sign-extended immediate form cannot encode.
		// ZF/PF/CF/OF remain exact. SF can reflect bit 31 instead of bit 63, but no
		// current ALU-result consumer reads SF; signed relations emit their own CMP.
		// Select this only at final emission so tree scheduling, associative covering,
		// and higher-level SWAR recognition retain their original shapes.
		if f.policy.CompactNative &&
			(enc == aluTable[opAdd] || enc == aluTable[opSub]) && (right.st.cval == 1 || right.st.cval == -1) {
			increment := enc == aluTable[opAdd] && right.st.cval == 1 || enc == aluTable[opSub] && right.st.cval == -1
			if increment {
				f.a.Inc(dest, w)
			} else {
				f.a.Dec(dest, w)
			}
			f.stats.peep("inc-dec")
		} else if f.opt(optI64Mask32) && w && enc == aluTable[opAnd] && isI64Low32Mask(right) {
			f.a.AluRI(enc.digit, dest, int32(uint32(right.st.cval)), false)
			f.stats.peep("i64-mask32")
		} else if fitsImm32(right.st.cval) {
			f.a.AluRI(enc.digit, dest, int32(right.st.cval), w)
		} else {
			t, owned := f.intConstReadReg(right.st, maskOf(dest))
			f.a.AluRR(enc.rr, dest, t, w)
			if owned {
				f.release(t)
			}
		}
	case stReg:
		f.a.AluRR(enc.rr, dest, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg:
		if f.locals[right.st.index()].state == lsMem {
			f.a.AluRM(enc.rm, dest, RSP, f.localAddr(right.st.index()), w)
		} else {
			f.a.AluRR(enc.rr, dest, right.st.reg, w) // pinned local; never release
		}
	case stGlobReg:
		f.a.AluRR(enc.rr, dest, right.st.reg, w) // pinned global; never release
	case stSlot:
		if regallocCheckEnabled {
			f.checkFoldedUse(right)
		}
		f.a.AluRM(enc.rm, dest, RSP, f.spillOff(right.st.slotIndex()), w)
	case stLocalRef:
		if regallocCheckEnabled {
			f.checkFoldedUse(right)
		}
		f.a.AluRM(enc.rm, dest, RSP, f.localAddr(right.st.index()), w)
	case stMemRef:
		if memRefFoldable(right.st, w) && !f.memRefBorrowInMem(right.st) {
			if regallocCheckEnabled {
				f.checkConsumeMemRef(right)
			}
			f.a.AluIdx(enc.rm, dest, RBX, right.st.reg, right.st.memDisp(), w) // op dest, [mem]
			f.releaseMemRef(right.st)
		} else {
			r := f.memRefValue(right, maskOf(dest))
			f.a.AluRR(enc.rr, dest, r, w)
			f.release(r)
			f.releaseMemRef(right.st)
		}
	}
}

func isI64Low32Mask(e *elem) bool {
	return e != nil && e.isValue() && e.st.kind == stConst &&
		e.st.typ == mtI64 && uint64(e.st.cval) <= 0xffffffff
}

// applyMul emits `dest = dest * right` (imul), folding the right operand.
// tryMulConstThreeOp folds a borrowed register source into a general constant
// multiply via the three-operand IMUL (dest = src * imm), avoiding the mov
// src→dest that condenseInto + two-operand ImulRI would emit. The commutative
// swap has already put the constant on the right; {3,5,9} and powers of two are
// handled earlier (LEA / shl at pushBinOp), so only a general imm32 source reaches
// here. Gated by WAGO_NO_MUL3.
func (f *fn) tryMulConstThreeOp(node, left, right *elem, dest Reg, w bool) Reg {
	if !mul3opEnabled {
		return regNone
	}
	if !(left.isValue() && ((left.st.kind == stLocalReg && f.locals[left.st.index()].state != lsMem) || left.st.kind == stGlobReg)) {
		return regNone
	}
	if !(right.isValue() && right.st.kind == stConst) || !fitsImm32(right.st.cval) {
		return regNone
	}
	src := left.st.reg
	d := dest
	if d == regNone {
		d = f.allocReg(maskOf(src))
	}
	f.a.ImulRRI(d, src, int32(right.st.cval), w)
	f.stats.peep("mul3-imm")
	f.consumeBlockBelow(node)
	f.occupy(node, d)
	node.setDeferredOp(opNone)
	return d
}

func (f *fn) applyMul(dest Reg, right *elem, w bool) {
	if regallocCheckEnabled {
		f.checkUse(right)
	}
	switch right.st.kind {
	case stConst:
		// x*{3,5,9} → one-cycle LEA [x+x*{2,4,8}] (powers of two already became
		// shifts at pushBinOp).
		switch right.st.cval {
		case 3, 5, 9:
			f.a.LeaScaledW(dest, dest, dest, uint8(log2u(uint64(right.st.cval-1))), 0, w)
			return
		}
		if fitsImm32(right.st.cval) {
			f.a.ImulRI(dest, int32(right.st.cval), w)
		} else {
			t, owned := f.intConstReadReg(right.st, maskOf(dest))
			f.a.IMul(dest, t, w)
			if owned {
				f.release(t)
			}
		}
	case stReg:
		f.a.IMul(dest, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg:
		if f.locals[right.st.index()].state == lsMem {
			f.a.ImulRM(dest, RSP, f.localAddr(right.st.index()), w)
		} else {
			f.a.IMul(dest, right.st.reg, w) // pinned local; never release
		}
	case stGlobReg:
		f.a.IMul(dest, right.st.reg, w) // pinned global; never release
	case stSlot:
		if regallocCheckEnabled {
			f.checkFoldedUse(right)
		}
		f.a.ImulRM(dest, RSP, f.spillOff(right.st.slotIndex()), w)
	case stLocalRef:
		if regallocCheckEnabled {
			f.checkFoldedUse(right)
		}
		f.a.ImulRM(dest, RSP, f.localAddr(right.st.index()), w)
	case stMemRef:
		if memRefFoldable(right.st, w) && !f.memRefBorrowInMem(right.st) {
			if regallocCheckEnabled {
				f.checkConsumeMemRef(right)
			}
			f.a.ImulIdx(dest, RBX, right.st.reg, right.st.memDisp(), w)
			f.releaseMemRef(right.st)
		} else {
			r := f.memRefValue(right, maskOf(dest))
			f.a.IMul(dest, r, w)
			f.release(r)
			f.releaseMemRef(right.st)
		}
	}
}

// cmpRR emits a register-register compare of the correct width.
func (f *fn) cmpRR(x, y Reg, w bool) {
	if w {
		f.a.Cmp64(x, y)
	} else {
		f.a.Cmp32(x, y)
	}
}

// consumeBlockBelow unlinks every physical stack element of node's valent block
// that sits below node (its operand sub-trees), leaving node as the top.
func (f *fn) consumeBlockBelow(node *elem) {
	base := f.s.baseOfValentBlock(node)
	e := f.s.prev(node)
	for {
		prev := f.s.prev(e)
		isBase := e == base
		f.erase(e)
		if isBase {
			break
		}
		e = prev
	}
}

func fitsImm32(v int64) bool { return v >= -1<<31 && v < 1<<31 }
