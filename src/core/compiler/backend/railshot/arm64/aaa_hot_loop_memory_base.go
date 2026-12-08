// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Track four memory pages separately, sharing the existing four-register budget.
// First sighting scores zero; only repeated loop memory pages qualify.
func (s *byteBodyScanner) noteLoopMemoryBase(page int64, depth int, weight int64) {
	if page > 0xfff000 {
		return
	}
	for i := 0; i < int(s.loopMemoryBaseN); i++ {
		c := &s.loopMemoryBases[i]
		if c.typ() == 3 && c.bits == page {
			c.addScore(uint64(2 * weight * loopWeight(depth)))
			return
		}
	}
	if int(s.loopMemoryBaseN) == len(s.loopMemoryBases) {
		return
	}
	s.loopMemoryBases[s.loopMemoryBaseN] = newLoopIntConstCandidate(page, 0, 3)
	s.loopMemoryBaseN++
}

func (f *fn) loadLinearIdxUXTW(dst, index Reg, disp int32, size int, signed, wide bool) {
	base, disp := f.linearMemoryPage(disp)
	f.a.LoadIdxUXTW(dst, base, index, disp, size, signed, wide)
}

func (f *fn) storeLinearImmIdx(index Reg, disp, value int32, size int) {
	base, disp := f.linearMemoryPage(disp)
	f.a.StoreImmIdx(base, index, disp, value, size)
}
