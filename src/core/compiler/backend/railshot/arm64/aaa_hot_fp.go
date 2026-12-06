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
)

func (f *fn) fconstMask() regMask {
	var m regMask
	for _, c := range f.fconsts {
		m = m.add(c.reg)
	}
	return m
}

func (f *fn) blockedFRegs(avoid regMask) regMask {
	return avoid.union(f.fpinned).union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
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
		if e.elemKind() == ekValue && e.st.kind == stReg && e.st.typ.isXMM() && !block.has(e.st.reg) {
			r := e.st.reg
			f.spillF(e)
			return r
		}
	}
	panic("arm64: no V register available to spill")
}

// emitFloatConstPool appends deduplicated scalar constants after the terminating
// code and patches every LDR literal site. The pool is opaque to the native
// finalizer, which still remaps each PC-relative load when it compacts code.
func (f *fn) emitFloatConstPool() error {
	if len(f.scratchState().floatPool) == 0 {
		return nil
	}
	poolStart := f.a.Len()
	if poolStart&7 != 0 {
		f.a.B = append(f.a.B, 0, 0, 0, 0)
	}
	for _, c := range f.scratchState().floatPool {
		off := f.a.Len()
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], c.bits)
		size := 4
		if c.f64 {
			size = 8
		}
		f.a.B = append(f.a.B, raw[:size]...)
		for head := c.head; head != 0; {
			s := f.scratchState().floatPoolSites[head-1]
			if !f.a.PatchLiteral19(int(s.off), off) {
				return fmt.Errorf("arm64: float literal at %d is out of range from load at %d", off, s.off)
			}
			head = s.next
		}
	}
	f.recordOpaqueData(poolStart, f.a.Len())
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.LiteralPoolBytes += f.a.Len() - poolStart
	}
	f.scratchState().floatPool = f.scratchState().floatPool[:0]
	f.scratchState().floatPoolSites = f.scratchState().floatPoolSites[:0]
	return nil
}
