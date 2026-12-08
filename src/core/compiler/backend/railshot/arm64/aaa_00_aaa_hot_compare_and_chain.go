// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (p *compareAndPlan) collect(s *stack, e *elem) bool {
	if e == nil || p.n == len(p.leaves) {
		return false
	}
	if e.isDeferred() && e.deferredOp() == opAnd && e.st.typ == mtI32 {
		return p.collect(s, s.arg0(e)) && p.collect(s, s.arg1(e))
	}
	if !e.isDeferred() || !isCompare(e.deferredOp()) ||
		!compareAndOperand(s.arg0(e)) || !compareAndOperand(s.arg1(e)) {
		return false
	}
	p.leaves[p.n] = e
	p.n++
	return true
}

// tryCompareAndChain lowers a bounded tree of boolean comparison conjunctions
// to CMP; CCMP...; CSET. Every admitted operand is already a concrete,
// nontrapping integer value, so the cover changes neither evaluation effects nor
// trap order. The fixed plan keeps compilation work and memory bounded.
func (f *fn) tryCompareAndChain(node *elem, dest Reg) Reg {
	if !compareAndChainEnabled || !f.opt(optGuardedTestCCMP) || node.st.typ != mtI32 || node.deferredDepth() < 2 {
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
	if p.collect(f.s, node) && p.n >= 2 {
		result = f.emitCompareAndPlan(node, dest, p)
	}
	*p = compareAndPlan{}
	return result
}

// tryCompareAndChainToFlags lowers a comparison conjunction directly to NZCV
// flags (CMP; CCMP...) without materializing a CSET boolean or follow-up TST.
func (f *fn) tryCompareAndChainToFlags(node *elem) (Cond, bool) {
	if !compareAndChainEnabled || !f.opt(optGuardedTestCCMP) || node.st.typ != mtI32 || node.deferredDepth() < 2 {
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
	if p.collect(f.s, node) && p.n >= 2 {
		cc = f.emitCompareAndLeaf(p.leaves[0], 0, false)
		for _, leaf := range p.leaves[1:p.n] {
			cc = f.emitCompareAndLeaf(leaf, cc, true)
		}
		f.stats.peep("compare-and-chain-flags")
		ok = true
	}
	*p = compareAndPlan{}
	return cc, ok
}
