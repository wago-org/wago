// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

const minAssociativeNeed = 4

// tryAssociativeTree covers a bounded, trap-free tree of one associative integer
// operation as a single accumulator. The existing Valent height bound is its
// fuel: unlike the old fixed eight-leaf array, every tree the stack can defer is
// eligible, and the two bounded walks allocate no scratch storage. Destination-
// hinted trees keep the established local-sink alias handling.
func (f *fn) tryAssociativeTree(node *elem, dest Reg) Reg {
	if node.deferredOp() == opAdd {
		if r := f.tryAffineAddTree(node, dest); r != regNone {
			return r
		}
		if !associativeAddTreeEnabled {
			return regNone
		}
	}
	requestedDest := dest != regNone
	need := f.s.treeRegisterNeed(node)
	if !associativeOp(node.deferredOp()) || need < 3 {
		return regNone
	}
	// A linear accumulator extends the dependency chain for addition; keep
	// lower-pressure sums balanced. A destination hint already removes the
	// ordinary path's result copy, so require the same pressure for any op.
	if need < minAssociativeNeed && (requestedDest || node.deferredOp() == opAdd) {
		return regNone
	}
	n, first, _, ok := f.s.inspectAssociativeTree(node, node.deferredOp(), node.valueType())
	if !ok || n < 3 {
		return regNone
	}
	repeatedAlias := false
	if requestedDest {
		// A requested destination may still hold an input value. Select the one
		// flattened leaf that reads it as the accumulator seed. If several leaves
		// read dest only through borrowed local/global registers, preserve its old
		// value once and retarget the remaining reads to that pinned copy. Owned
		// register aliases stay on the ordinary path: changing those would also
		// require transferring allocator ownership.
		alias, count, replaceable := f.s.associativeDestLeaves(node, node.deferredOp(), node.valueType(), dest)
		if count > 1 && !replaceable {
			return regNone
		}
		if count != 0 {
			first = alias
		}
		repeatedAlias = count > 1
	}
	f.stats.peep("assoc-tree-candidate")
	if !f.opt(optAssocTree) {
		return regNone
	}
	aliasCopy := regNone
	savedReserved := f.reserved
	if repeatedAlias {
		aliasCopy = f.allocReg(maskOf(dest))
		f.moveInt(aliasCopy, dest, node.valueType())
		f.pinned = f.pinned.add(aliasCopy)
		f.reserved = f.reserved.add(aliasCopy)
		f.s.replaceAssociativeAliasLeaves(node, node.deferredOp(), node.valueType(), first, dest, aliasCopy)
	}

	// Start with the most expensive leaf; every remaining leaf is then consumed
	// directly into the accumulator, so no internal binary result stays live.
	if dest == regNone {
		if first.isValue() && first.st.kind == stReg {
			dest = first.st.reg
		} else {
			dest = f.allocReg(0)
		}
	}
	savedPinned := f.pinned
	f.pinned = f.pinned.add(dest)
	f.condenseInto(first, dest)
	// A nested condense targeting dest removes its own pin before returning;
	// restore the accumulator and alias-copy pins before materializing another leaf.
	f.pinned = f.pinned.union(savedPinned).add(dest)
	f.applyAssociativeLeaves(node, node.deferredOp(), node.valueType(), first, dest)
	f.pinned = savedPinned
	f.reserved = savedReserved
	if aliasCopy != regNone {
		f.pinned = f.pinned.remove(aliasCopy)
		f.stats.peep("assoc-tree-dest-repeat")
	}
	f.stats.peep("assoc-tree")
	if requestedDest {
		f.stats.peep("assoc-tree-dest")
	}
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	return dest
}

// tryAffineAddTree folds a pure associative sum whose nonconstant leaves all
// read the same pinned integer into one LEA. This covers expressions such as
// (x+a)+(x+b)+(x+c) as 3*x+(a+b+c), preserving Wasm's wrapping arithmetic.
func (f *fn) tryAffineAddTree(node *elem, dest Reg) Reg {
	if !f.opt(optAssocTree) || node.valueType() != mtI32 && node.valueType() != mtI64 {
		return regNone
	}
	reg, count, constant, ok := f.s.inspectAffineAddTree(node, node.valueType(), regNone, 0, 0)
	if !ok || count < 2 {
		return regNone
	}
	var scale uint8
	switch count {
	case 2:
		scale = 0
	case 3:
		scale = 1
	case 5:
		scale = 2
	case 9:
		scale = 3
	default:
		return regNone
	}
	if node.valueType() == mtI32 {
		constant = int64(int32(uint32(constant)))
	}
	if !fitsImm32(constant) {
		return regNone
	}
	if dest == regNone {
		dest = f.allocReg(maskOf(reg))
	}
	f.a.LeaScaledW(dest, reg, reg, scale, int32(constant), node.valueType().is64())
	f.stats.peep("assoc-affine-add")
	f.consumeBlockBelow(node)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	return dest
}

func (s *stack) inspectAffineAddTree(e *elem, typ machineType, reg Reg, count int, constant int64) (Reg, int, int64, bool) {
	if e.isDeferred() && e.deferredOp() == opAdd && e.valueType() == typ {
		reg, count, constant, ok := s.inspectAffineAddTree(s.child0(e), typ, reg, count, constant)
		if !ok {
			return regNone, 0, 0, false
		}
		return s.inspectAffineAddTree(s.child1(e), typ, reg, count, constant)
	}
	if !e.isValue() || e.st.typ != typ {
		return regNone, 0, 0, false
	}
	switch e.st.kind {
	case stConst:
		return reg, count, constant + e.st.cval, true
	case stLocalReg, stGlobReg:
		if reg != regNone && reg != e.st.reg {
			return regNone, 0, 0, false
		}
		return e.st.reg, count + 1, constant, true
	default:
		return regNone, 0, 0, false
	}
}

// associativeDestLeaves counts flattened leaves whose subtree reads dest and
// reports whether all matching reads are borrowed pinned locals/globals. One
// aliasing leaf can safely seed an in-place accumulator. Several replaceable
// reads can share one saved copy without changing allocator ownership.
func (s *stack) associativeDestLeaves(e *elem, op wOp, typ machineType, dest Reg) (leaf *elem, count int, replaceable bool) {
	if e.isDeferred() && e.deferredOp() == op && e.valueType() == typ {
		left, ln, ld := s.associativeDestLeaves(s.child0(e), op, typ, dest)
		right, rn, rd := s.associativeDestLeaves(s.child1(e), op, typ, dest)
		if ln != 0 {
			return left, ln + rn, ld && rd
		}
		return right, rn, rd
	}
	if s.treeUsesReg(e, dest) {
		return e, 1, s.treeRegReplaceable(e, dest)
	}
	return nil, 0, true
}

func (s *stack) treeRegReplaceable(e *elem, reg Reg) bool {
	if e == nil {
		return true
	}
	if e.isValue() {
		switch e.st.kind {
		case stReg:
			return e.st.reg != reg
		case stLocalReg, stGlobReg:
			return true
		default:
			return true
		}
	}
	return e.isDeferred() &&
		s.treeRegReplaceable(s.child0(e), reg) && s.treeRegReplaceable(s.child1(e), reg)
}

func (s *stack) replaceAssociativeAliasLeaves(e *elem, op wOp, typ machineType, first *elem, from, to Reg) {
	if e.isDeferred() && e.deferredOp() == op && e.valueType() == typ {
		s.replaceAssociativeAliasLeaves(s.child0(e), op, typ, first, from, to)
		s.replaceAssociativeAliasLeaves(s.child1(e), op, typ, first, from, to)
		return
	}
	if e == first {
		return
	}
	s.replaceBorrowedTreeReg(e, from, to)
}

func (s *stack) replaceBorrowedTreeReg(e *elem, from, to Reg) {
	if e == nil {
		return
	}
	if e.isValue() {
		if (e.st.kind == stLocalReg || e.st.kind == stGlobReg) && e.st.reg == from {
			e.st.reg = to
		}
		return
	}
	if e.isDeferred() {
		s.replaceBorrowedTreeReg(s.child0(e), from, to)
		s.replaceBorrowedTreeReg(s.child1(e), from, to)
	}
}

func (s *stack) treeUsesReg(e *elem, reg Reg) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		switch e.st.kind {
		case stReg, stLocalReg, stGlobReg:
			return e.st.reg == reg
		}
		return false
	}
	return e.isDeferred() &&
		(s.treeUsesReg(s.child0(e), reg) || s.treeUsesReg(s.child1(e), reg))
}

// treeAccumulatorSafe is stricter than reorder safety: every covered leaf may
// be condensed while the accumulator is live. Variable shifts are excluded
// because their fixed RCX role can evict an accumulator that landed in RCX.
func (s *stack) treeAccumulatorSafe(e *elem) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		switch e.st.kind {
		case stConst, stReg, stSlot, stLocalRef, stLocalReg, stGlobalRef, stGlobReg:
			return true
		default:
			return false
		}
	}
	if !e.isDeferred() {
		return false
	}
	if isShift(e.deferredOp()) {
		if e.child1ID() == 0 || !s.child1(e).isValue() || s.child1(e).st.kind != stConst {
			return false
		}
	} else if !(isBinALU(e.deferredOp()) || isCompare(e.deferredOp()) || isUnary(e.deferredOp()) || isConvert(e.deferredOp())) {
		return false
	}
	return s.treeAccumulatorSafe(s.child0(e)) && (e.child1ID() == 0 || s.treeAccumulatorSafe(s.child1(e)))
}

func associativeOp(op wOp) bool {
	switch op {
	case opAdd, opAnd, opOr, opXor:
		return true
	}
	return false
}

// inspectAssociativeTree validates accumulator safety and returns the leaf with
// the greatest stored register need. Work is bounded by maxDeferDepth.
func (s *stack) inspectAssociativeTree(e *elem, op wOp, typ machineType) (n int, first *elem, need int16, ok bool) {
	if e.isDeferred() && e.deferredOp() == op && e.valueType() == typ {
		ln, lf, lneed, lok := s.inspectAssociativeTree(s.child0(e), op, typ)
		rn, rf, rneed, rok := s.inspectAssociativeTree(s.child1(e), op, typ)
		if !lok || !rok {
			return 0, nil, 0, false
		}
		if rneed > lneed {
			lf, lneed = rf, rneed
		}
		return ln + rn, lf, lneed, true
	}
	if !s.treeAccumulatorSafe(e) {
		return 0, nil, 0, false
	}
	return 1, e, s.treeRegisterNeed(e), true
}

func (f *fn) applyAssociativeLeaves(e *elem, op wOp, typ machineType, first *elem, dest Reg) {
	if e.isDeferred() && e.deferredOp() == op && e.valueType() == typ {
		f.applyAssociativeLeaves(f.s.child0(e), op, typ, first, dest)
		f.applyAssociativeLeaves(f.s.child1(e), op, typ, first, dest)
		return
	}
	if e == first {
		return
	}
	if e.isDeferred() {
		// Nested lowering may temporarily pin and then unpin one of this cover's
		// protected registers. regMask is not reference-counted, so restore the
		// complete outer set before another leaf can allocate over it.
		protected := f.pinned
		f.condense(e, regNone)
		f.pinned = f.pinned.union(protected)
	}
	f.applyALU(aluTable[op], dest, e, typ.is64())
	if e.isValue() && e.st.kind == stReg {
		// applyALU already released e.st.reg; clear the consumed register
		// marker so later leaves' allocReg spill scans cannot spill this
		// already-consumed node instead of the register's new live owner.
		e.st.kind = stConst
		e.st.reg = regNone
	}
}
