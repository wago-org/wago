// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

var atomicStaticBoundsEnabled = true

// The bounds check still evaluates the address and traps before the access.
// Removing a redundant alignment test never changes the atomic instruction.
func (f *fn) provesAtomicAlignment(offset uint64, size int) bool {
	address := f.s.back()
	mask := uint64(size - 1)
	if value, ok := atomicAddressConst(address); ok {
		return (value+offset)&mask == 0
	}
	if offset&mask != 0 || address == nil || !address.isDeferred() {
		return false
	}
	if op := address.deferredOp(); op == opZExt32 || op == opSExt32 {
		address = f.s.arg0(address)
	}
	if address == nil || !address.isDeferred() {
		return false
	}
	switch address.deferredOp() {
	case opShl:
		value, known := atomicAddressConst(f.s.arg1(address))
		widthMask := uint64(31)
		if address.st.typ == mtI64 {
			widthMask = 63
		}
		return known && value&widthMask >= uint64(bits.TrailingZeros64(uint64(size)))
	case opAnd, opMul:
		value, known := atomicAddressConst(f.s.arg1(address))
		if !known {
			value, known = atomicAddressConst(f.s.arg0(address))
		}
		return known && value&mask == 0
	default:
		return false
	}
}

func atomicAddressConst(e *elem) (uint64, bool) {
	if e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return 0, false
	}
	return uint64(e.st.cval), true
}

func (f *fn) staticAtomicAddr(memoryIndex uint32, offset uint64, size int) (Reg, bool) {
	if memoryIndex != 0 || !(buildfeatures.Threads != 0 && f.opt(optAtomicStaticBounds)) {
		return regNone, false
	}
	e := f.s.back()
	mt, ok := f.memoryType(0)
	if !ok || e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return regNone, false
	}
	ea, ok := shared.ProvenAtomicAddress(mt, uint32(e.st.cval), offset, size)
	if !ok {
		return regNone, false
	}
	f.materializePendingTraps()
	f.dropValue()
	addr := f.allocReg(0)
	if !f.threadedMemory0 {
		f.a.MovReg64(addr, linMemReg)
	} else if base := f.cachedSharedMemoryBase(); base != regNone {
		f.a.MovReg64(addr, base)
	} else {
		f.ld64(addr, linMemReg, -int32(offMemoryDirPtr))
		f.ld64(addr, addr, 0)
	} // memory zero backing base
	if ea != 0 {
		if ea <= 0x7fffffff {
			f.addDisp(addr, addr, int32(ea), true)
		} else {
			t := f.allocReg(maskOf(addr))
			f.a.MovImm64(t, ea)
			f.a.Add64(addr, addr, t)
			f.release(t)
		}
	}
	f.stats.peep("atomic-static-bounds")
	return addr, true
}
