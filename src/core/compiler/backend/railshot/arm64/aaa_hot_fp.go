// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) fconstMask() regMask {
	var m regMask
	for _, c := range f.fconsts {
		m = m.add(c.reg)
	}
	return m
}

func (f *fn) blockedFRegs(avoid regMask) regMask {
	return avoid.union(f.fpinned).union(f.fpinnedLocalMask).union(f.freserved).union(f.fconstMask()).union(f.v128ConstMask())
}

// allocFReg returns a free V register, spilling the deepest float-resident stack
// value if none is free.
func (f *fn) allocFReg(avoid regMask) Reg {
	block := f.blockedFRegs(avoid)
	for _, r := range fpAllocRegs {
		if f.fregUser[r] == nilNodeID && !block.has(r) {
			return r
		}
	}
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && ((e.st.kind == stReg && e.st.typ.isXMM()) || e.st.kind == stFPSpill) && !block.has(e.st.reg) {
			r := e.st.reg
			f.spillF(e)
			return r
		}
	}
	panic("arm64: no V register available to spill")
}
