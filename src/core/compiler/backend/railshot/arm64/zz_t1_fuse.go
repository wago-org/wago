// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func pureCompareWord(w uint32) bool {
	reg := w & 0x7FE0FC1F
	imm := w & 0x7F00001F
	return reg == 0x6B00001F || reg == 0x2B00001F || imm == 0x7100001F || imm == 0x3100001F
}

func (p *compareAndPlan) collect(s *stack, e *elem, combOp wOp) bool {
	if e == nil || p.n == len(p.leaves) {
		return false
	}
	if e.isDeferred() && e.deferredOp() == combOp && e.st.typ == mtI32 {
		return p.collect(s, s.arg0(e), combOp) && p.collect(s, s.arg1(e), combOp)
	}
	if !e.isDeferred() || !isCompare(e.deferredOp()) ||
		!compareAndOperand(s.arg0(e)) || !compareAndOperand(s.arg1(e)) {
		return false
	}
	p.leaves[p.n] = e
	p.n++
	return true
}

// promoteWideImmFirst moves a leaf with a constant immediate outside CCMP's
// 5-bit [0..31] range (but encodable in CMP's 12-bit immediate) to leaves[0],
// avoiding a temporary MOVimm before CCMP. Safe because all leaves are pure
// concrete-value comparisons combined by a commutative AND/OR chain.
func (p *compareAndPlan) promoteWideImmFirst(s *stack) {
	if p.n < 2 {
		return
	}
	r0 := s.arg1(p.leaves[0])
	if r0.st.kind == stConst && (r0.st.cval < 0 || r0.st.cval > 31) {
		return
	}
	for i := 1; i < p.n; i++ {
		ri := s.arg1(p.leaves[i])
		if ri.st.kind == stConst && ri.st.cval > 31 && ri.st.cval <= 0xfff {
			p.leaves[0], p.leaves[i] = p.leaves[i], p.leaves[0]
			return
		}
	}
}

// tryCompareAndChain lowers a bounded tree of boolean comparison conjunctions
// or disjunctions to CMP; CCMP...; CSET. Every admitted operand is already a
// concrete, nontrapping integer value, so the cover changes neither evaluation
// effects nor trap order. The fixed plan keeps compilation work and memory bounded.
func (f *zT1Body) tryCompareAndChain(node *elem, dest Reg) Reg {
	combOp := node.deferredOp()
	if !compareAndChainEnabled || !f.opt(optGuardedTestCCMP) || node.st.typ != mtI32 || node.deferredDepth() < 2 || (combOp != opAnd && combOp != opOr) {
		return regNone
	}
	sc := f.scratchState()
	if sc.compareAndPlan == nil {
		sc.compareAndPlan = new(compareAndPlan)
	}
	p := sc.compareAndPlan
	if p.n != 0 {
		p = new(compareAndPlan)
	}
	result := regNone
	if p.collect(f.s, node, combOp) && p.n >= 2 {
		p.promoteWideImmFirst(f.s)
		result = f.emitCompareAndPlan(node, dest, p, combOp == opOr)
	}
	*p = compareAndPlan{}
	return result
}

// tryCompareAndChainToFlags lowers a comparison conjunction or disjunction
// directly to NZCV flags (CMP; CCMP...) without materializing a CSET boolean
// or follow-up TST.
func (f *zT1Body) tryCompareAndChainToFlags(node *elem) (Cond, bool) {
	combOp := node.deferredOp()
	if !compareAndChainEnabled || !f.opt(optGuardedTestCCMP) || node.st.typ != mtI32 || node.deferredDepth() < 2 || (combOp != opAnd && combOp != opOr) {
		return 0, false
	}
	sc := f.scratchState()
	if sc.compareAndPlan == nil {
		sc.compareAndPlan = new(compareAndPlan)
	}
	p := sc.compareAndPlan
	if p.n != 0 {
		p = new(compareAndPlan)
	}
	var cc Cond
	ok := false
	isOr := combOp == opOr
	if p.collect(f.s, node, combOp) && p.n >= 2 {
		p.promoteWideImmFirst(f.s)
		cc = f.emitCompareAndLeaf(p.leaves[0], 0, false, isOr)
		for _, leaf := range p.leaves[1:p.n] {
			gate := cc
			if isOr {
				gate = invertCond(cc)
			}
			cc = f.emitCompareAndLeaf(leaf, gate, true, isOr)
		}
		if isOr {
			f.stats.peep("compare-or-chain-flags")
		} else {
			f.stats.peep("compare-and-chain-flags")
		}
		ok = true
	}
	*p = compareAndPlan{}
	return cc, ok
}

func (facts valueFacts) has(want valueFacts) bool { return facts&want == want }

func (st storage) valueFacts() valueFacts { return valueFacts(st.meta) & valueFactMask }

func (st *storage) setValueFacts(facts valueFacts) {
	st.meta = st.meta&^uint8(valueFactMask) | uint8(facts&valueFactMask)
}

func (st storage) hasGCRoot() bool { return valueFacts(st.meta).has(storageGCRoot) }

func (st *storage) setGCRoot(root bool) {
	if root {
		st.meta |= uint8(storageGCRoot)
	} else {
		st.meta &^= uint8(storageGCRoot)
	}
}

func (f *zT1Body) factsForLocal(x int) valueFacts {
	// A serialized i32 parameter can arrive in a 64-bit carrier with high bits
	// set. Declared i32 locals have a stronger representation invariant: their
	// zero initializer is canonical, and setLocal canonicalizes any assignment
	// whose producer does not already write a W register. That invariant survives
	// control joins without assignment-version sidecars.
	if uint(x) >= uint(len(f.locals)) {
		return 0
	}
	facts := valueFacts(0)
	if f.canonicalI32Local(x) {
		facts |= factUpper32Zero
	}
	if f.localFactsEnabled {
		localFacts := f.locals[x].facts
		if localFacts&localFactEpochMask == f.localFactEpoch {
			facts |= localFacts & valueFactMask
		}
	}
	return facts
}

func (f *zT1Body) invalidateLocalWriteFacts(local int) {
	if f.frameForwardLocalLive && f.frameForwardLocal == local {
		f.frameForwardLocalLive = false
	}
	f.invalidatePrivateLocalConstant(local)
	f.invalidateBoundsCertFor(1, uint32(local))
}

func (f *zT1Fn) declaredI32Local(x int) bool {
	return f.opt(optValueFacts) && x >= f.nParams && uint(x) < uint(len(f.localType)) && f.localType[x] == mtI32
}

func (f *zT1Fn) canonicalI32Local(x int) bool {
	return f.declaredI32Local(x) || uint(x) < 64 && f.canonicalI32Params&(uint64(1)<<uint(x)) != 0
}

func (f *zT1Body) canonicalizeI32LocalAssignment(x int, reg Reg, facts valueFacts) {
	if f.canonicalI32Local(x) && !facts.has(factUpper32Zero) {
		f.a.MovReg32(reg, reg)
		f.stats.peep("local-i32-canonicalize")
	}
}

func canonicalI32ParamMask(hints *funcHintView, localTypes []machineType, nParams int, enabled bool) uint64 {
	if !enabled || !hints.flags.has(hintTouchesMemory) {
		return 0
	}
	var mask uint64
	for i := 0; i < min(nParams, min(len(localTypes), min(len(hints.localScore), 64))); i++ {
		// One entry canonicalization replaces at least two direct scalar-load
		// address canonicalizations. Single-use parameters retain per-use lowering.
		if localTypes[i] == mtI32 && hints.localScore[i]&localScoreParamAddressReuse != 0 {
			mask |= uint64(1) << uint(i)
		}
	}
	return mask
}

func (f *zT1Body) setFactsForLocal(x int, facts valueFacts) {
	if uint(x) < 64 {
		bit := uint64(1) << uint(x)
		f.localConstMask &^= bit
		f.v6NullCheckedLocalMask &^= bit
		f.v6NotI31LocalMask &^= bit
		f.v6FreshNurseryLocalMask &^= bit
		f.v6ArrCheckedIdx1 &^= bit
		f.v6ArrCheckedIdx2 &^= bit
	}
	if int32(x+1) == f.v6ProvenTypeLocal {
		f.v6ProvenTypeLocal = 0
	}
	if int32(x+1) == f.v6LastRefTestLocal {
		f.v6LastRefTestNode = nilNodeID
		f.v6LastRefTestLocal = 0
		f.v6LastRefTestX15 = false
	}
	if f.localFactsEnabled && uint(x) < uint(len(f.locals)) {
		f.locals[x].facts = facts&valueFactMask&^factNonZero | f.localFactEpoch
	}
}

// clearLocalValueFacts ends the current straight-line assignment versions.
// A structured join can be reached by an edge compiled before the current
// fallthrough, so facts from only the fallthrough cannot survive that join.
// Roots are separate storage bits and remain untouched.
func (f *zT1Body) clearLocalValueFacts() {
	f.localConstMask = 0
	f.v6NullCheckedLocalMask = 0
	f.v6NotI31LocalMask = 0
	f.v6FreshNurseryLocalMask = 0
	f.v6FreshNurseryStackID = nilNodeID
	f.v6NonNullStackID = nilNodeID
	f.v6ArrCheckedIdx1 = 0
	f.v6ArrCheckedIdx2 = 0
	f.v6ProvenTypeLocal = 0
	f.v6LastRefTestNode = nilNodeID
	f.v6LastRefTestLocal = 0
	f.v6LastRefTestX15 = false
	f.v6LastCmpDepth = 0
	f.v6IfGuardDepth = 0
	f.v6PendingArrLen = 0
	f.v6NonNegMask = 0
	clear(f.v6ArrLenLocal[:])
	if !f.localFactsEnabled {
		return
	}
	f.localFactEpoch = (f.localFactEpoch + localFactEpochStep) & localFactEpochMask
	if f.localFactEpoch != 0 {
		return
	}
	// Prevent an old generation from becoming current again after the bounded
	// tag wraps. This full clear occurs only once per eight structured joins.
	for i := range f.locals {
		f.locals[i].facts = 0
	}
}

func (f *zT1Body) applyFactsForLocal(e *elem, x int) {
	facts := f.factsForLocal(x)
	e.st.setValueFacts(facts)
	if f.localFactsEnabled && uint(x) < uint(len(f.locals)) {
		localFacts := f.locals[x].facts
		if localFacts&localFactEpochMask == f.localFactEpoch && localFacts&valueFactMask != 0 {
			f.stats.peep("local-fact")
		}
	}
}

// deferredResultFacts returns only properties guaranteed by the Wasm operation
// and ARM64's W-register write semantics. Reads from locals, globals, memory, or
// unknown calls begin with no facts and cannot enter through this function.
func deferredResultFacts(op wOp, typ machineType) valueFacts {
	facts := deferredOpFacts[op]
	if typ != mtI32 && facts&deferredFactI32Only != 0 {
		return 0
	}
	return facts &^ deferredFactI32Only
}

// invertCond returns the condition that holds exactly when c does not. AArch64
// condition codes (like x86) are paired by their low bit.
func invertCond(c Cond) Cond { return c ^ 1 }

// isFusableCompare reports whether e is a deferred relational/eqz node whose flag
// result can be branched on directly.
func isFusableCompare(e *elem) bool {
	return e != nil && e.elemKind() == ekDeferred && (isCompare(e.deferredOp()) || isFloatCompare(e.deferredOp()) || e.deferredOp() == opEqz)
}

// isFusableCondition also accepts an i32 bitmask consumed for its truth value.
// local.tee must still use isFusableCompare: its stored value must stay intact.
func isFusableCondition(e *elem) bool {
	return isFusableCompare(e) || swarMaskTestEnabled && e != nil && e.isDeferred() && (e.deferredOp() == opAnd || e.deferredOp() == opOr) && e.st.typ == mtI32
}

func (f *zT1Body) tryMaskedEqzToFlags(node *elem) (Cond, bool) {
	if !swarMaskTestEnabled || node == nil {
		return 0, false
	}
	inner, cc := node, condNE
	if node.deferredOp() == opEqz {
		inner, cc = f.s.arg0(node), condE
	} else if masked, condition, ok := f.maskedZeroCompare(node); ok {
		inner, cc = masked, condition
		f.stats.peep("masked-zero-compare")
	} else if (node.deferredOp() != opAnd && node.deferredOp() != opOr) || node.st.typ != mtI32 {
		return 0, false
	}
	if inner == nil || !inner.isDeferred() || (inner.deferredOp() != opAnd && inner.deferredOp() != opOr) {
		return 0, false
	}
	if chainCC, ok := f.tryCompareAndChainToFlags(inner); ok {
		if cc == condE {
			chainCC = invertCond(chainCC)
		}
		f.consumeBlockBelow(node)
		return chainCC, true
	}
	if inner.deferredOp() != opAnd {
		return 0, false
	}
	left, right := f.s.arg0(inner), f.s.arg1(inner)
	if left.elemKind() == ekValue && left.st.kind == stConst {
		left, right = right, left
	}
	savedPinned := f.pinned
	wide := inner.st.typ.is64()
	if right.elemKind() == ekValue && right.st.kind == stConst {
		x, owned := f.materializeRead(left)
		f.pinned = f.pinned.add(x)
		c := uint64(right.st.cval)
		if !wide {
			c = uint64(uint32(c))
		}
		testOff := f.a.Len()
		emitted := false
		if wide {
			emitted = f.a.TstImm64(x, c)
		} else {
			emitted = f.a.TstImm32(x, uint32(c))
		}
		if !emitted {
			t, tempOwned := f.intConstReadReg(right.st, maskOf(x))
			f.a.TstReg(x, t, !wide)
			if tempOwned {
				f.release(t)
			}
		} else {
			_ = testOff
		}
		if owned {
			f.release(x)
		}
	} else {
		if left.isDeferred() && f.unblockedGPCount() < 5 {
			return 0, false
		}
		// Match the ordinary deferred RHS-first realization order.
		inverted := invertedOperand(f.s, right, inner.st.typ)
		source := right
		if inverted != nil {
			source = inverted
		}
		y, ownY := f.materializeRead(source)
		f.pinned = f.pinned.add(y)
		x, ownX := f.materializeRead(left)
		if inverted != nil {
			f.a.TstNotReg(x, y, !wide)
		} else {
			f.a.TstReg(x, y, !wide)
		}
		if ownX {
			f.release(x)
		}
		if ownY && y != x {
			f.release(y)
		}
	}
	f.pinned = savedPinned
	if node.deferredOp() == opEqz && right.elemKind() == ekValue && right.st.kind == stConst && right.st.cval != 0 {
		f.stats.peep("swar-mask-test")
	} else {
		f.stats.peep("mask-condition-test")
	}
	f.consumeBlockBelow(node)
	return cc, true
}

// flushBelow materializes every operand strictly below node's valent block into
// its canonical frame slots (v128 values use two adjacent slots), leaving node's
// block on top untouched. Returns the number of flushed operands. Used before emitting a
// fused compare so the subsequent branch's moveSlots reads canonical slots and no
// flag-clobbering flush happens between the CMP and the B.cond.
func (f *zT1Body) flushBelow(node *elem) int {
	return f.flushBelowSkipping(node, 0)
}

func (f *zT1Body) flushBelowSkipping(node *elem, skipMask uint64) int {
	f.stats.addFlushBelow()
	f.invalidateGlobalsCache() // a following call would clobber the cached cell-ptr register
	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	base := f.s.baseOfValentBlock(node)
	// Most flushes have only a few live operands. Keep those IDs on this
	// call's stack so nested materialization can use its own scratch.
	var inlineBelow [8]nodeID
	below := inlineBelow[:0]
	belowSlots := 0
	for id := base.prev; id != sentinelNodeID; {
		cur := f.s.node(id)
		below = append(below, id)
		belowSlots += rootMachineType(cur).stackSlots()
		id = f.s.baseOfValentBlock(cur).prev
	}
	for i, j := 0, len(below)-1; i < j; i, j = i+1, j-1 {
		below[i], below[j] = below[j], below[i]
	}
	if regallocCheckEnabled {
		f.checkBeginFlushMasked(below, skipMask)
		defer f.checkEndFlush()
	}
	// Canonical stores must not overwrite any live prefix, condition or argument
	// source. New allocator spills during materialization need the same floor.
	oldFloor := f.spillFloor
	f.spillFloor = max(oldFloor, belowSlots)
	f.stageFlushSpills(belowSlots, below)

	slot := 0
	for i, id := range below {
		root := f.s.node(id)
		typ := rootMachineType(root)
		f.stats.addFlushBelowRoot(root.elemKind() == ekDeferred)
		if i < 64 && skipMask&(uint64(1)<<uint(i)) != 0 {
			slot += typ.stackSlots()
			continue
		}
		if root.elemKind() == ekValue && root.st.kind == stSlot && root.st.slotIndex() == slot && root.st.typ == typ {
			slot += typ.stackSlots()
			continue
		}
		if typ == mtV128 {
			x := f.materializeV128(root)
			f.a.StrQ(SP, f.spillOff(slot), x)
			f.releaseF(x)
			f.replaceStorage(root, storage{kind: stSlot, typ: mtV128, aux: uint32(slot)})
			slot += 2
			continue
		}
		if root.elemKind() == ekValue && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
			if root.st.typ.isFloat() {
				f.fst(SP, f.spillOff(slot), root.st.reg, true)
			} else {
				f.st64(SP, f.spillOff(slot), root.st.reg)
			}
			f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
			slot++
			continue
		}
		if root.elemKind() == ekValue && typ.isFloat() {
			x := f.materializeF(root)
			f.fst(SP, f.spillOff(slot), x, true)
			f.releaseF(x)
			f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
			slot++
			continue
		}
		r := f.materialize(root)
		f.st64(SP, f.spillOff(slot), r)
		f.release(r)
		f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
		slot++
	}
	if slot > f.maxSpill {
		f.maxSpill = slot
	}
	f.spillFloor = oldFloor
	return len(below)
}

// condenseToFlags emits a relational/eqz node's CMP (no Cset), consumes the node
// and its operands, and returns the condition code that is true when the
// comparison holds. The CMP must be the last flag-affecting instruction before
// the branch, so callers flush everything below first.
func (f *zT1Body) condenseToFlags(node *elem) Cond {
	f.stats.peep("cmp-branch-fuse")
	// eqz over a fusable compare fuses by INVERTING the branch condition rather than
	// materializing the inner boolean (the Cset+CMP an `eqz(a<b)` otherwise
	// costs): `eqz(a<b)` branches on !(a<b) directly. Nested eqz peels too
	// (`eqz(eqz(x))` → x, double inversion). Each peel just unlinks the wrapper elem
	// (its operand sits directly below it); the inner node's CMP is still emitted
	// LAST by the logic below, so flag safety is unchanged. This is the dominant
	// missed-fusion on branch-dense code (esbuild ~20k `relop;eqz;br` sites). Gated by
	// the stFlags kill switch (WAGO_NO_STFLAGS) as the A/B oracle.
	invert := false
	if f.opt(optSTFlags) {
		for node.deferredOp() == opEqz && isFusableCompare(f.s.arg0(node)) {
			inner := f.s.arg0(node)
			f.erase(node) // drop the eqz wrapper; `inner` becomes the top of the block
			f.stats.peep("eqz-fold")
			node = inner
			invert = !invert
		}
	}
	if cc, ok := f.tryMaskedEqzToFlags(node); ok {
		f.erase(node)
		if invert {
			cc = invertCond(cc)
		}
		return cc
	}
	applyInvert := func(cc Cond) Cond {
		if invert {
			return invertCond(cc)
		}
		return cc
	}
	if node.deferredOp() == opAnd || node.deferredOp() == opOr {
		r := f.condense(node, regNone)
		f.a.CmpImm32(r, 0)
		f.release(r)
		f.erase(node)
		return applyInvert(condNE)
	}
	if isFloatCompare(node.deferredOp()) {
		cc := f.emitFloatCompareFlags(node)
		f.erase(node)
		f.stats.peep("float-branch-fuse")
		return applyInvert(cc)
	}
	w := node.st.typ.is64()
	if node.deferredOp() == opEqz {
		// CMP #0 does not write its operand, so a register-resident value (a pinned
		// local — e.g. a loop counter — or an owned temp) is tested in place with no
		// copy, mirroring the relational path below.
		a := f.s.arg0(node)
		var L Reg
		ownedL := false
		switch {
		case a.elemKind() == ekValue && (a.st.kind == stLocalReg || a.st.kind == stGlobReg):
			L = a.st.reg
		case a.elemKind() == ekValue && a.st.kind == stReg:
			L, ownedL = a.st.reg, true
		default:
			L, ownedL = f.materialize(a), true
		}
		// eqz → CMP L, #0 (SUBS XZR,L,#0); condE (CondEQ) holds when L == 0. A
		// branch consumer could equivalently use CBZ/CBNZ, but the compare keeps
		// parity with the relational path so the caller's B.cond is uniform.
		if w {
			f.a.CmpImm64(L, 0)
		} else {
			f.a.CmpImm32(L, 0)
		}
		if ownedL {
			f.release(L)
		}
		f.consumeBlockBelow(node)
		f.erase(node)
		return applyInvert(condE)
	}
	cc := applyInvert(condOf(node.deferredOp()))
	// CMP does not write its left operand, so a register-resident left (an owned
	// temp or a pinned local) can be compared in place — no copy needed.
	left := f.s.arg0(node)
	var L Reg
	ownedL := false
	switch {
	case left.elemKind() == ekValue && (left.st.kind == stLocalReg || left.st.kind == stGlobReg):
		L = left.st.reg
	case left.elemKind() == ekValue && left.st.kind == stReg:
		L, ownedL = left.st.reg, true
	default:
		L, ownedL = f.materialize(left), true
	}
	f.pinned = f.pinned.add(L)
	right := f.s.arg1(node)
	if right.isDeferred() {
		// condense rewrites the existing operand node in place; keep that owner
		// instead of allocating a duplicate register-value node.
		f.condense(right, regNone)
	}
	switch right.st.kind {
	case stConst:
		f.cmpConst(L, right.st, w)
	case stReg:
		f.cmpRR(L, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg, stGlobReg:
		f.cmpRR(L, right.st.reg, w)
	case stFPSpill:
		vr := right.st.reg
		t := f.allocReg(maskOf(L))
		f.a.FmovToGpr(t, vr, right.st.typ == mtI64)
		f.fregUser[vr] = nilNodeID
		f.cmpRR(L, t, w)
		f.release(t)
	case stSlot:
		// arm64 has no memory operand: LDR the spilled value, then compare reg-reg.
		t := f.allocReg(maskOf(L))
		f.ld64(t, SP, f.spillOff(right.st.slotIndex()))
		f.cmpRR(L, t, w)
		f.release(t)
	case stLocalRef:
		// arm64 has no memory operand: LDR the local from its frame slot, then compare.
		t := f.allocReg(maskOf(L))
		f.ld64(t, SP, f.localOff(right.st.index()))
		f.cmpRR(L, t, w)
		f.release(t)
	case stMemRef:
		// A deferred linear-memory load can NEVER be folded as a CMP operand on
		// arm64 (memRefFoldable is always false, §4a), so we always materialize the
		// value into a register first, then compare register-register.
		r := f.memRefValue(right)
		f.cmpRR(L, r, w)
		f.release(r)
		f.releaseMemRef(right.st)
	}
	f.pinned = f.pinned.remove(L)
	if ownedL {
		f.release(L)
	}
	f.consumeBlockBelow(node)
	f.erase(node)
	return cc
}

// condenseSimpleEqzOperand consumes an eqz whose operand is already a concrete
// value and returns that value in a register. Branch consumers can then select
// CBZ/CBNZ directly without materializing NZCV. Deferred arithmetic/mask trees
// stay on condenseToFlags so their existing fused covers remain authoritative.
func (f *zT1Body) condenseSimpleEqzOperand(node *elem) (reg Reg, owned, wide, ok bool) {
	if node == nil || node.deferredOp() != opEqz {
		return 0, false, false, false
	}
	a := f.s.arg0(node)
	if a == nil || a.elemKind() != ekValue {
		return 0, false, false, false
	}
	switch {
	case a.st.kind == stLocalReg || a.st.kind == stGlobReg:
		reg = a.st.reg
	case a.st.kind == stReg:
		reg, owned = a.st.reg, true
	default:
		reg, owned = f.materialize(a), true
	}
	wide = a.st.typ.is64()
	f.consumeBlockBelow(node)
	f.erase(node)
	return reg, owned, wide, true
}

// brIfSimpleEqz selects CBZ directly for an empty branch edge. The branch has
// exactly the same integer-width test and target as `<integer>.eqz; br_if`, and
// convergence/flush work remains before the test just as in brIfFused.
func (f *zT1Body) brIfSimpleEqz(r *wasm.Reader, top *elem, labelIdx uint32) (bool, error) {
	if !f.opt(optZeroBranch) || top == nil || top.deferredOp() != opEqz {
		return false, nil
	}
	fi := len(f.ctrl) - 1 - int(labelIdx)
	if fi < 0 {
		return false, errBadLabel
	}
	// A handler restore makes the edge nonempty; use the guarded fused path.
	if f.branchHandlerRecord(fi) >= 0 {
		return false, nil
	}
	fr := &f.ctrl[fi]
	if fr.branchArity() != 0 || (fr.kind != cfLoop && fr.kind != cfBlock && fr.kind != cfIf) {
		return false, nil
	}
	loopHeader := false
	counter := -1
	if f.opt(optCountedLoopLatch) && !f.loopInterruptible() && (!f.usesCalls || f.inCallFreeLoop()) && labelIdx == 1 && len(f.ctrl) >= 2 && fi == len(f.ctrl)-2 {
		loop := &f.ctrl[len(f.ctrl)-1]
		counter, loopHeader = localAddressKey(f.s.arg0(top))
		loopHeader = loopHeader && loop.kind == cfLoop && loop.paramN == 0 && loop.resultN == 0 &&
			fr.kind == cfBlock && fr.branchArity() == 0 && f.a.Len() == loop.controlSite
	}
	mark := f.a.Len()
	canDefer := f.callFreeLoopExit(fi)
	var saved packedLocStates
	if canDefer {
		saved, canDefer = f.snapshotLocalStates()
	}
	f.convergeBranchLocals(fr)
	var coldEdgeCode []byte
	if canDefer && f.a.Len() != mark {
		coldEdgeCode = append(coldEdgeCode, f.a.B[mark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(mark)
		}
		f.truncateNativeCode(mark)
		f.restoreLocalStates(saved)
	}
	if f.conditionalBoundsEligible() {
		defer f.restoreConditionalBounds(f.conditionalBoundsSnapshot(-1))
	}
	f.flushBelow(top)
	reg, owned, wide, ok := f.condenseSimpleEqzOperand(top)
	if !ok {
		return false, nil
	}
	var site int
	if wide {
		site = f.a.Cbz64(reg)
	} else {
		site = f.a.Cbz32(reg)
	}
	if owned {
		f.release(reg)
	}
	if len(coldEdgeCode) != 0 {
		f.appendFrameColdEdge(fr, coldEdge{site: site, code: coldEdgeCode})
		fr.set(ctrlEndReachable, true)
		f.stats.peep("callfree-loop-exit-cold")
	} else if fr.kind == cfLoop {
		if !f.a.PatchBranch19(site, fr.controlSite) {
			return false, fmt.Errorf("arm64: direct eqz loop branch out of range")
		}
	} else {
		f.appendFrameEnd(fr, site, true)
		fr.set(ctrlEndReachable, true)
	}
	f.stats.peep("zero-branch")
	if loopHeader {
		loop := &f.ctrl[len(f.ctrl)-1]
		_, isFloat, pinned := f.pinReg(counter)
		if pinned && !isFloat {
			f.tryHoistLinearSumBounds(r, counter)
			f.ensureCtrlMerge(loop).setCountedLoop(counter)
		}
	}
	// Keep the next function's entry address unchanged. The removed CMP was hot;
	// this replacement word is emitted after every reachable return and trap tail.
	f.phasePadWords++
	return true, nil
}

// brIfFused lowers `<compare> br_if L` as CMP + conditional branch.
func (f *zT1Body) brIfFused(top *elem, labelIdx uint32) error {
	return f.brIfFusedSet(top, labelIdx, -1)
}

// brIfFusedSet is brIfFused with an optional `local.tee` destination: setLocal
// is a register-pinned i32 local, or -1. CSET is flag-transparent, so storing
// the compare result between CMP and B.cond keeps the flags live and avoids
// rematerializing/re-comparing the boolean.
func (f *zT1Body) brIfFusedSet(top *elem, labelIdx uint32, setLocal int) error {
	fi := len(f.ctrl) - 1 - int(labelIdx)
	if fi < 0 {
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	reconcileMark := f.a.Len()
	canDefer := f.callFreeLoopExit(fi)
	var saved packedLocStates
	if canDefer {
		saved, canDefer = f.snapshotLocalStates()
	}
	f.convergeBranchLocals(fr) // before the compare: loads/stores stay clear of the flags window
	var coldEdgeCode []byte
	if canDefer && f.a.Len() != reconcileMark {
		coldEdgeCode = append(coldEdgeCode, f.a.B[reconcileMark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(reconcileMark)
		}
		f.truncateNativeCode(reconcileMark)
		f.restoreLocalStates(saved)
	}
	if f.conditionalBoundsEligible() {
		defer f.restoreConditionalBounds(f.conditionalBoundsSnapshot(setLocal))
	}
	k := f.flushBelow(top)
	if f.opt(optBranchFold) && fr.kind == cfLoop && len(coldEdgeCode) == 0 && setLocal < 0 &&
		fr.branchArity() == 0 && !fr.has(ctrlRegMerge1) && f.ehTryDepth == 0 &&
		f.tryEmitLoopBitBranch(top, fr) {
		return nil
	}
	cc := f.condenseToFlags(top)
	if setLocal >= 0 {
		f.setFusedCompareLocal(setLocal, cc)
	}
	a := fr.branchArity()
	// Emit the edge and measure it. The edge helpers emit only LDR/STR/MOV, which
	// are position-independent AND leave NZCV untouched — so the compare's flags
	// stay live across them and the bytes can be relocated below.
	mark := f.a.Len()
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, k)
	} else {
		f.moveBranchValues(fr, k, a)
	}
	f.restoreBranchHandlers(fi)
	if len(coldEdgeCode) != 0 {
		coldEdgeCode = append(coldEdgeCode, f.a.B[mark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(mark)
		}
		f.truncateNativeCode(mark)
		site := f.a.Bcond(cc)
		f.appendFrameColdEdge(fr, coldEdge{site: site, code: coldEdgeCode})
		fr.set(ctrlEndReachable, true)
		f.stats.peep("callfree-loop-exit-cold")
		return nil
	}
	if f.a.Len() == mark {
		// Empty edge: branch straight to the target when the compare holds — one
		// instruction, no skip branch, no padding NOP in the loop body.
		if f.opt(optBranchFold) && f.condBranchJump(fr, cc) {
			return nil
		}
		over := f.a.Bcond(invertCond(cc))
		f.branchJump(fr)
		f.patchBranch19(over, f.a.Len())
		return nil
	}
	if f.branchHintUnlikely && fr.kind != cfLoop {
		// The compare already produced NZCV. Keep the hinted false path as the
		// fall-through and defer only the true-edge reconciliation to the target
		// frame, preserving the flags window at the source branch.
		edge := append([]byte(nil), f.a.B[mark:]...)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.rewindProfileEmission(mark)
		}
		f.truncateNativeCode(mark)
		site := f.a.Bcond(cc)
		f.appendFrameColdEdge(fr, coldEdge{site: site, code: edge})
		return nil
	}
	// Non-empty edge: insert the skip guard right after the CMP (keeping the flag
	// window tight) by relocating the edge bytes up one word.
	f.scratchState().edgeScratch = append(f.scratchState().edgeScratch[:0], f.a.B[mark:]...)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rewindProfileEmission(mark)
	}
	f.truncateNativeCode(mark)
	over := f.a.Bcond(invertCond(cc)) // fall through when the compare is false
	f.a.B = append(f.a.B, f.scratchState().edgeScratch...)
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len())
	return nil
}

// tryEmitLoopBitBranch lowers single-bit or sign-bit loop backedges
// (`x <s 0`, `x >=s 0`, `(x & (1<<k)) == 0`, `(x & (1<<k)) != 0`) into a single
// ARM64 TBZ or TBNZ instruction when the backward offset fits in imm14 (±32 KiB).
func (f *zT1Body) tryEmitLoopBitBranch(top *elem, fr *ctrlFrame) bool {
	if !top.isDeferred() {
		return false
	}
	// Quick distance pre-check before materializing operands (leave headroom for materialization).
	if f.a.Len()-fr.controlSite > 32000 {
		return false
	}
	var src *elem
	var bit uint8
	var nonZero bool
	matchAndSingleBit := func(e *elem) (*elem, uint8, bool) {
		if e == nil || !e.isDeferred() || e.deferredOp() != opAnd {
			return nil, 0, false
		}
		a, b := f.s.arg0(e), f.s.arg1(e)
		if a == nil || b == nil {
			return nil, 0, false
		}
		if a.elemKind() == ekValue && a.st.kind == stConst && !(b.elemKind() == ekValue && b.st.kind == stConst) {
			a, b = b, a
		}
		if b.elemKind() != ekValue || b.st.kind != stConst {
			return nil, 0, false
		}
		var mask uint64
		if e.st.typ.is64() {
			mask = uint64(b.st.cval)
		} else {
			mask = uint64(uint32(b.st.cval))
		}
		if mask == 0 || mask&(mask-1) != 0 {
			return nil, 0, false
		}
		var k uint8
		for (mask >> k) != 1 {
			k++
		}
		return a, k, true
	}
	switch top.deferredOp() {
	case opLtS, opGeS:
		lhs, rhs := f.s.arg0(top), f.s.arg1(top)
		if lhs == nil || rhs == nil || rhs.elemKind() != ekValue || rhs.st.kind != stConst || rhs.st.cval != 0 {
			return false
		}
		src = lhs
		if lhs.st.typ.is64() {
			bit = 63
		} else {
			bit = 31
		}
		nonZero = top.deferredOp() == opLtS
	case opEqz:
		arg := f.s.arg0(top)
		s, k, ok := matchAndSingleBit(arg)
		if !ok {
			return false
		}
		src, bit, nonZero = s, k, false
	case opEq, opNe:
		lhs, rhs := f.s.arg0(top), f.s.arg1(top)
		if lhs == nil || rhs == nil {
			return false
		}
		if lhs.elemKind() == ekValue && lhs.st.kind == stConst && lhs.st.cval == 0 {
			lhs, rhs = rhs, lhs
		}
		if rhs.elemKind() != ekValue || rhs.st.kind != stConst || rhs.st.cval != 0 {
			return false
		}
		s, k, ok := matchAndSingleBit(lhs)
		if !ok {
			return false
		}
		src, bit, nonZero = s, k, top.deferredOp() == opNe
	default:
		return false
	}
	reg, owned := f.materializeRead(src)
	deltaBytes := fr.controlSite - f.a.Len()
	if deltaBytes&3 != 0 || deltaBytes < -32768 || deltaBytes > 32764 {
		// Rare: materialization pushed us past ±32 KiB. Emit standard TST/CMP + B.cond.
		if top.deferredOp() == opLtS || top.deferredOp() == opGeS {
			if src.st.typ.is64() {
				f.a.CmpImm64(reg, 0)
			} else {
				f.a.CmpImm32(reg, 0)
			}
			cc := condGE
			if nonZero {
				cc = condL
			}
			f.branchJumpCondFallback(fr, cc)
		} else {
			if bit >= 32 {
				f.a.TstImm64(reg, uint64(1)<<bit)
			} else {
				f.a.TstImm32(reg, uint32(1)<<bit)
			}
			cc := condE
			if nonZero {
				cc = condNE
			}
			f.branchJumpCondFallback(fr, cc)
		}
		if owned {
			f.release(reg)
		}
		f.consumeBlockBelow(top)
		f.erase(top)
		return true
	}
	deltaWords := int32(deltaBytes >> 2)
	if nonZero {
		f.a.TbnzTo(reg, bit, deltaWords)
	} else {
		f.a.TbzTo(reg, bit, deltaWords)
	}
	if owned {
		f.release(reg)
	}
	f.stats.peep("loop-bit-branch")
	f.consumeBlockBelow(top)
	f.erase(top)
	return true
}

func (f *zT1Body) branchJumpCondFallback(fr *ctrlFrame, cc Cond) {
	if f.condBranchJump(fr, cc) {
		return
	}
	over := f.a.Bcond(invertCond(cc))
	f.branchJump(fr)
	f.patchBranch19(over, f.a.Len())
}

// Explicit equality/inequality with zero has the same Z-flag predicate as eqz
// or a direct bitmask condition. Admit only a literal typed zero; the existing
// mask lowering retains RHS-first realization and all memory/trap checks.
func (f *zT1Body) maskedZeroCompare(node *elem) (*elem, Cond, bool) {
	if !maskedZeroCompareEnabled || node == nil || !node.isDeferred() || node.st.typ != mtI32 && node.st.typ != mtI64 || node.deferredOp() != opEq && node.deferredOp() != opNe {
		return nil, 0, false
	}
	a, b := f.s.arg0(node), f.s.arg1(node)
	zero := func(e *elem) bool {
		if e == nil || e.elemKind() != ekValue || e.st.kind != stConst || e.st.typ != node.st.typ {
			return false
		}
		if node.st.typ == mtI32 {
			return uint32(e.st.cval) == 0
		}
		return e.st.cval == 0
	}
	inner := a
	if !zero(b) {
		if !zero(a) {
			return nil, 0, false
		}
		inner = b
	}
	if inner == nil || !inner.isDeferred() || inner.deferredOp() != opAnd || inner.st.typ != node.st.typ {
		return nil, 0, false
	}
	cc := condE
	if node.deferredOp() == opNe {
		cc = condNE
	}
	return inner, cc, true
}

// The proof excludes every local written inside a loop. Outside loops, any
// definition ends the fact for later source reads, including definitions in
// another control arm. Entry-level constant assignments can establish it anew.
func (f *zT1Body) invalidatePrivateLocalConstant(local int) {
	for i := 0; i < int(f.privateLocalConstN); i++ {
		if f.privateLocalConsts[i].local == uint32(local) {
			f.privateLocalConstN--
			f.privateLocalConsts[i] = f.privateLocalConsts[f.privateLocalConstN]
			return
		}
	}
}

func multiplyCompareWords(mul, cmp uint32) bool {
	return mul&0x7fe0fc00 == 0x1b007c00 && cmp&0x7fe0fc1f == 0x6b00001f &&
		(mul^cmp)&0x80000000 == 0 && cmp>>5&31 == mul&31
}

// An owned local.tee result still names the assigned local when its canonical
// frame store and physical carrier are unchanged. Reuse the bounded native
// write/alias proof, and separately reject semantic writes that emitted no word.
func (f *zT1Body) teeAddressLocal(e *elem) (uint32, bool) {
	if !teeAddressCertEnabled || !f.boundsFacts || !f.frameForwardLocalLive || f.localBase != 0 || e == nil || e.elemKind() != ekValue || e.st.kind != stReg {
		return 0, false
	}
	local := f.frameForwardLocal
	if local < 0 || local >= f.nLocals || f.localType[local] != e.st.typ || f.localOff(local) != f.frameForwardOff {
		return 0, false
	}
	reg, ok := f.frameForwardSource(f.frameForwardOff)
	if !ok || reg != e.st.reg {
		return 0, false
	}
	f.stats.peep("tee-address-certificate")
	return uint32(local), true
}

func compareAndOperand(e *elem) bool {
	if e == nil || e.elemKind() != ekValue || e.st.typ.isFloat() || e.st.typ.isV128() {
		return false
	}
	switch e.st.kind {
	case stConst, stReg, stSlot, stLocalRef, stLocalReg, stGlobReg:
		return true
	default:
		return false
	}
}

// falseNZCV returns flags for which c is false. A conditional compare installs
// these flags when the preceding comparison failed, making the final condition
// represent the conjunction accumulated so far.
func falseNZCV(c Cond) uint8 {
	switch c {
	case condE, condAE, condA, condLE:
		return 0
	case condNE:
		return 4 // Z=1
	case condB:
		return 2 // C=1
	case condBE:
		return 2 // C=1, Z=0
	case condL:
		return 0 // N=V
	case condGE:
		return 8 // N!=V
	case condG:
		return 4 // Z=1
	default:
		panic("arm64: unsupported compare condition")
	}
}

func (f *zT1Body) compareAndRead(e *elem, avoid regMask) (Reg, bool) {
	if e.st.kind == stConst {
		st := e.st
		if st.typ == mtI32 {
			st.cval = int64(int32(st.cval))
		}
		return f.intConstReadReg(st, avoid)
	}
	return f.materializeRead(e)
}

func (f *zT1Body) emitCompareAndLeaf(node *elem, gate Cond, conditional, isOr bool) Cond {
	left, right := f.s.arg0(node), f.s.arg1(node)
	wide := node.st.typ.is64()
	cc := condOf(node.deferredOp())
	nzcv := falseNZCV(cc)
	if isOr {
		nzcv = falseNZCV(invertCond(cc))
	}

	// Keep the ordinary comparison's immediate form for the first leaf. Later
	// leaves use CCMP's five-bit immediate when possible and otherwise obtain a
	// temporary constant register through the existing constant loader.
	if right.st.kind == stConst && (!conditional || right.st.cval >= 0 && right.st.cval <= 31) {
		l, ownL := f.compareAndRead(left, f.pinned)
		f.pinned = f.pinned.add(l)
		if conditional {
			f.a.CcmpImm(l, uint8(right.st.cval), nzcv, gate, !wide)
		} else {
			f.cmpConst(l, right.st, wide)
		}
		f.pinned = f.pinned.remove(l)
		if ownL {
			f.release(l)
		}
		return cc
	}

	saved := f.pinned
	r, ownR := f.compareAndRead(right, f.pinned)
	f.pinned = f.pinned.add(r)
	l, ownL := f.compareAndRead(left, f.pinned)
	f.pinned = f.pinned.add(l)
	if conditional {
		f.a.CcmpReg(l, r, nzcv, gate, !wide)
	} else {
		f.cmpRR(l, r, wide)
	}
	f.pinned = saved
	if ownL {
		f.release(l)
	}
	if ownR && r != l {
		f.release(r)
	}
	return cc
}

func (f *zT1Body) emitCompareAndPlan(node *elem, dest Reg, p *compareAndPlan, isOr bool) Reg {
	cc := f.emitCompareAndLeaf(p.leaves[0], 0, false, isOr)
	for _, leaf := range p.leaves[1:p.n] {
		gate := cc
		if isOr {
			gate = invertCond(cc)
		}
		cc = f.emitCompareAndLeaf(leaf, gate, true, isOr)
	}
	result := dest
	if result == regNone {
		result = f.allocReg(0)
	}
	f.a.Cset32(result, cc)
	if isOr {
		f.stats.peep("compare-or-chain")
	} else {
		f.stats.peep("compare-and-chain")
	}
	f.stats.peep("compare-setcc")
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	return result
}

func (st storage) hasEHRoot() bool { return valueFacts(st.meta).has(storageEHRoot) }

// setFusedCompareLocal writes the compare result held in NZCV to pinned local
// x after the branch edge has already been converged. In a call-making
// function that convergence fixed the target's view of x (possibly memory-only
// after a call) before the new value existed, so the value is also written
// through to the slot; CSET and STR both leave NZCV intact. Without calls,
// edges never record slot state and the register alone carries the value.
func (f *zT1Body) setFusedCompareLocal(x int, cc Cond) {
	reg := f.locals[x].reg
	f.a.Cset32(reg, cc)
	if f.usesCalls {
		f.storeLocalReg(x, reg, false)
		f.locals[x].state = lsStackReg
		return
	}
	f.markLocalDirty(x)
}

func (f *zT1Body) privateLocalConstant(x uint32) (storage, bool) {
	for i := 0; i < int(f.privateLocalConstN); i++ {
		c := f.privateLocalConsts[i]
		if c.local == x {
			return storage{kind: stConst, typ: c.typ, cval: c.bits}, true
		}
	}
	return storage{}, false
}

var guardedTestCCMPEnabled = true

var commonExitCompareEnabled = true

var compareAndChainEnabled = true

const maxCompareAndLeaves = 16

type compareAndPlan struct {
	leaves [maxCompareAndLeaves]*elem
	n      int
}

// valueFacts is bounded semantic provenance carried directly by a Valent node.
// It shares one metadata byte with GC/EH root state, so facts neither allocate
// nor enlarge the operand-stack arena. Facts describe the value, not its current
// register or slot, and therefore survive materialization and spills.
type valueFacts uint8

const (
	factUpper32Zero valueFacts = 1 << iota
	factBoolean
	storageGCRoot
	storageEHRoot
	factNonZero
	valueFactMask      = factUpper32Zero | factBoolean | factNonZero
	localFactEpochStep = valueFacts(1 << 5)
	localFactEpochMask = valueFacts(7 << 5)
)

func (st *storage) setEHRoot(root bool) {
	if root {
		st.meta |= uint8(storageEHRoot)
	} else {
		st.meta &^= uint8(storageEHRoot)
	}
}

const deferredFactI32Only valueFacts = 1 << 7

// Unknown operations retain no facts. The extra table bit restricts ordinary
// integer results to W-register lowering and never enters operand metadata.
var deferredOpFacts = [256]valueFacts{
	opAdd:    factUpper32Zero | deferredFactI32Only,
	opSub:    factUpper32Zero | deferredFactI32Only,
	opAnd:    factUpper32Zero | deferredFactI32Only,
	opOr:     factUpper32Zero | deferredFactI32Only,
	opXor:    factUpper32Zero | deferredFactI32Only,
	opShl:    factUpper32Zero | deferredFactI32Only,
	opShrU:   factUpper32Zero | deferredFactI32Only,
	opShrS:   factUpper32Zero | deferredFactI32Only,
	opRotl:   factUpper32Zero | deferredFactI32Only,
	opRotr:   factUpper32Zero | deferredFactI32Only,
	opMul:    factUpper32Zero | deferredFactI32Only,
	opDivU:   factUpper32Zero | deferredFactI32Only,
	opDivS:   factUpper32Zero | deferredFactI32Only,
	opRemU:   factUpper32Zero | deferredFactI32Only,
	opRemS:   factUpper32Zero | deferredFactI32Only,
	opClz:    factUpper32Zero | deferredFactI32Only,
	opCtz:    factUpper32Zero | deferredFactI32Only,
	opPopcnt: factUpper32Zero | deferredFactI32Only,
	opWrap:   factUpper32Zero,
	opZExt32: factUpper32Zero,
	opEq:     factUpper32Zero | factBoolean,
	opNe:     factUpper32Zero | factBoolean,
	opLtS:    factUpper32Zero | factBoolean,
	opLtU:    factUpper32Zero | factBoolean,
	opGtS:    factUpper32Zero | factBoolean,
	opGtU:    factUpper32Zero | factBoolean,
	opLeS:    factUpper32Zero | factBoolean,
	opLeU:    factUpper32Zero | factBoolean,
	opGeS:    factUpper32Zero | factBoolean,
	opGeU:    factUpper32Zero | factBoolean,
	opEqz:    factUpper32Zero | factBoolean,
	opFEq:    factUpper32Zero | factBoolean,
	opFNe:    factUpper32Zero | factBoolean,
	opFLt:    factUpper32Zero | factBoolean,
	opFGt:    factUpper32Zero | factBoolean,
	opFLe:    factUpper32Zero | factBoolean,
	opFGe:    factUpper32Zero | factBoolean,
}

var maskedZeroCompareEnabled = true

var privateConstantsEnabled = true

type privateLocalConstant struct {
	bits  int64
	local uint32
	typ   machineType
}

// Initializers retain source offsets so the proof can be consumed without
// changing the native global read, arithmetic, or local register carrier.
type privateConstantInitializer struct {
	offset        int
	local, global uint32
	value         storage
}

// Bound the inventory and byte walk. Imported and exported globals remain
// observable cells. A private defined literal can change only through a module
// instruction; scan the entire sole function, including unreachable code.
func (f *zT1Body) provePrivateConstants() (globals, stableLocals uint64) {
	m := f.m
	if !privateConstantsEnabled || !f.opt(optValueFacts) || m == nil || len(m.Code) != 1 || m.ImportedFuncCount() != 0 ||
		m.GlobalCount() == 0 || m.GlobalCount() > 64 || len(m.Exports) > 128 || len(f.customInstructions) != 0 ||
		len(m.Code[0].BodyBytes) == 0 || len(m.Code[0].BodyBytes) > 16<<10 {
		return 0, 0
	}
	base := m.ImportedGlobalCount()
	for i, g := range m.Globals {
		if _, ok := privateGlobalLiteral(g); ok {
			globals |= uint64(1) << uint(base+i)
		}
	}
	for _, e := range m.Exports {
		if e.Index.Kind == wasm.ExternGlobal {
			globals &^= uint64(1) << e.Index.Index
		}
	}
	if globals == 0 {
		return 0, 0
	}
	var writes, loopWrites uint64
	type sourceOp struct {
		op    byte
		index uint32
		bits  int64
	}
	var previous [3]sourceOp
	var loops [256]bool
	depth, loopDepth := 0, 0
	r := wasm.ReaderFrom(m.Code[0].BodyBytes)
	for r.HasNext() {
		op, err := r.Byte()
		// Prefix extensions retain their ordinary semantics and analysis. In
		// particular, future shared-global writes must not enter this proof.
		if err != nil || op >= 0xfb {
			return 0, 0
		}
		var bits int64
		var index uint32
		switch {
		case op == 0x41:
			v, e := r.I32()
			if e != nil {
				return 0, 0
			}
			bits = int64(v)
		case op == 0x42:
			v, e := r.I64()
			if e != nil {
				return 0, 0
			}
			bits = v
		case op >= 0x20 && op <= 0x24:
			index, err = r.U32()
			if err != nil {
				return 0, 0
			}
		case op >= 0x45 && op <= 0xc4:
			// Numeric scalar operations have no immediates.
		default:
			// Only local/global instructions contribute an index to this
			// proof; those are decoded above. Other instructions need only
			// advance the reader, including module-width memory immediates.
			if err := f.classifier.SkipImmediate(&r, op); err != nil {
				return 0, 0
			}
		}
		if (op == 0x21 || op == 0x22) && depth == 0 && int(f.privateInitializerN) < len(f.privateInitializers) && previous[0].op == 0x23 {
			if global, ok := privateGlobalLiteralAt(m, previous[0].index, globals); ok {
				integer32 := global.typ == mtI32 && previous[1].op == 0x41 && (previous[2].op == 0x6a || previous[2].op == 0x6b)
				integer64 := global.typ == mtI64 && previous[1].op == 0x42 && (previous[2].op == 0x7c || previous[2].op == 0x7d)
				if integer32 || integer64 {
					if previous[2].op == 0x6b || previous[2].op == 0x7d {
						global.cval = int64(uint64(global.cval) - uint64(previous[1].bits))
					} else {
						global.cval = int64(uint64(global.cval) + uint64(previous[1].bits))
					}
					if integer32 {
						global.cval = int64(int32(global.cval))
					}
					f.privateInitializers[f.privateInitializerN] = privateConstantInitializer{offset: r.Offset(), local: index, global: previous[0].index, value: global}
					f.privateInitializerN++
				}
			}
		}
		previous[0], previous[1], previous[2] = previous[1], previous[2], sourceOp{op: op, index: index, bits: bits}
		switch op {
		case 0x02, 0x03, 0x04, 0x06, 0x1f:
			if depth == len(loops) {
				return 0, 0
			}
			loops[depth] = op == 0x03
			depth++
			if op == 0x03 {
				loopDepth++
			}
		case 0x0b:
			if depth > 0 {
				depth--
				if loops[depth] {
					loopDepth--
				}
			}
		case 0x24:
			globals &^= uint64(1) << index
		case 0x21, 0x22:
			bit := uint64(1) << index
			if loopDepth != 0 {
				loopWrites |= bit
			}
			writes |= bit
		}
	}
	return globals, writes &^ loopWrites
}

func privateGlobalLiteral(g wasm.Global) (storage, bool) {
	typ := mtI32
	if wasm.EqualValType(wasm.GlobalValueType(g.Type), wasm.I64) {
		typ = mtI64
	} else if !wasm.EqualValType(wasm.GlobalValueType(g.Type), wasm.I32) {
		return storage{}, false
	}
	var value int64
	if len(g.Init.BodyBytes) != 0 {
		r := wasm.ReaderFrom(g.Init.BodyBytes)
		op, err := r.Byte()
		if err != nil {
			return storage{}, false
		}
		if typ == mtI32 && op == 0x41 {
			v, e := r.I32()
			err = e
			value = int64(v)
		} else if typ == mtI64 && op == 0x42 {
			value, err = r.I64()
		} else {
			return storage{}, false
		}
		if err != nil {
			return storage{}, false
		}
		end, e := r.Byte()
		if e != nil || end != 0x0b || r.HasNext() {
			return storage{}, false
		}
	} else {
		if len(g.Init.Instrs) != 1 {
			return storage{}, false
		}
		i := g.Init.Instrs[0]
		if typ == mtI32 && i.Kind == wasm.InstrI32Const {
			value = int64(i.I32)
		} else if typ == mtI64 && i.Kind == wasm.InstrI64Const {
			value = i.I64
		} else {
			return storage{}, false
		}
	}
	return storage{kind: stConst, typ: typ, cval: value}, true
}

func privateGlobalLiteralAt(m *wasm.Module, index uint32, mask uint64) (storage, bool) {
	if index >= 64 || mask&(uint64(1)<<index) == 0 {
		return storage{}, false
	}
	return privateGlobalLiteral(m.Globals[int(index)-m.ImportedGlobalCount()])
}

func (f *zT1Body) rememberPrivateLocalConstant(x int, reader *wasm.Reader) {
	if reader == nil || f.privateGlobalConsts == 0 || f.localBase != 0 || f.unreachable || len(f.ctrl) != 1 || x < f.nParams || x >= 64 || f.privateStableLocals&(uint64(1)<<uint(x)) == 0 || int(f.privateLocalConstN) == len(f.privateLocalConsts) {
		return
	}
	for i := 0; i < int(f.privateInitializerN); i++ {
		init := f.privateInitializers[i]
		if init.local != uint32(x) || init.offset != reader.Offset() || f.privateGlobalConsts&(uint64(1)<<init.global) == 0 {
			continue
		}
		f.privateLocalConsts[f.privateLocalConstN] = privateLocalConstant{local: uint32(x), typ: init.value.typ, bits: init.value.cval}
		f.privateLocalConstN++
		f.stats.peep("private-local-constant-fact")
		return
	}
}

var teeAddressCertEnabled = true
