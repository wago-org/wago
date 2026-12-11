// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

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
func (f *fn) tryCompareAndChain(node *elem, dest Reg) Reg {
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
func (f *fn) tryCompareAndChainToFlags(node *elem) (Cond, bool) {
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
