// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "math/bits"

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
	f                         *fn
	terms                     [8]linearIntegerTerm
	count, budget, operations int
	constant                  uint32
}

// emitLinearIntegerPair covers two surviving terms when their coefficients fit
// one ADD (shifted register). Collection has proved exact modular I32 arithmetic
// over current-local reads, so cancellation neither drops traps nor old values.
func (f *fn) emitLinearIntegerPair(node *elem, dest Reg, tree *linearIntegerTree) Reg {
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
