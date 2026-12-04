// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/internal/buildfeatures"

var bulkCopyVectorEnabled = true
var bulkMemoryLoopsEnabled = true

// Load the complete source before writing any destination bytes. Overlapping
// final vectors stay inside the checked span, including for unaligned lengths.
func (f *fn) emitBulkCopyVector(n int, srcBase, src, dstBase, dst Reg) bool {
	if n < 16 || !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkCopyVector)) {
		return false
	}
	tail := n & 15
	exactTail := tail == 1 || tail == 2 || tail == 4 || tail == 8
	count := (n + 15) / 16
	if exactTail {
		count = n / 16
	}
	avoid := f.blockedFRegs(0)
	free := 0
	for _, r := range fpAllocRegs {
		if !avoid.has(r) {
			free++
		}
	}
	if free < count {
		return false
	}
	var regs [4]Reg
	var offsets [4]int32
	for i := 0; i < count; i++ {
		off := i * 16
		if !exactTail && i == count-1 {
			off = n - 16
		}
		offsets[i] = int32(off)
		regs[i] = f.allocFReg(avoid)
		avoid = avoid.add(regs[i])
		f.a.LdrQIdx(regs[i], srcBase, src, offsets[i])
	}
	tailReg := regNone
	if exactTail {
		tailReg = f.allocReg(maskOf(srcBase, src, dstBase, dst))
		f.a.LoadIdx(tailReg, srcBase, src, int32(count*16), tail, false, tail == 8)
	}
	for i := 0; i < count; i++ {
		f.a.StrQIdx(dstBase, dst, regs[i], offsets[i])
		f.releaseF(regs[i])
	}
	if tailReg != regNone {
		f.a.StoreIdx(dstBase, dst, tailReg, int32(count*16), tail)
		f.release(tailReg)
		f.stats.peep("memcopy-vector-exact-tail")
	}
	f.stats.peep("memcopy-vector")
	return true
}
