// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func (f *fn) linearMemoryPage(disp int32) (Reg, int32) {
	if f.opt(optLoopMemoryBase) && disp >= 0x1000 {
		page := int64(disp &^ 0xfff)
		for i := 0; i < int(f.iconstN); i++ {
			c := f.iconsts[i]
			if c.address && c.bits == page {
				f.stats.peep("loop-memory-base-hit")
				return c.reg, disp & 0xfff
			}
		}
	}
	return linMemReg, disp
}

func (f *fn) loadLinearIdx(dst, index Reg, disp int32, size int, signed, wide bool) {
	base, disp := f.linearMemoryPage(disp)
	f.a.LoadIdx(dst, base, index, disp, size, signed, wide)
}

func (f *fn) storeLinearIdx(index, value Reg, disp int32, size int) {
	base, disp := f.linearMemoryPage(disp)
	f.a.StoreIdx(base, index, value, disp, size)
}
