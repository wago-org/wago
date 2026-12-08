// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// globalCellPtr returns a register holding &global[x]'s cell (the pointer at
// [[linMemReg-GlobalsPtrOffset] + x*8]), caching it across a straight-line run. Both the
// array base and each cell pointer are loop-invariant, so a hot global reloads
// neither after its first access: the value load/store then reads/writes [cellReg]
// directly. Single-entry — a different global evicts the previous one. On arm64 the
// div/shift ops are fully orthogonal (SDIV/UDIV/LSLV/…), so — unlike amd64, which
// had to keep this pinned register clear of the fixed-role RAX/RCX/RDX (clobbered
// without consulting the operand model) — no allocation mask is needed. Invalidated
// at every flush, so it never spans a call or control-flow boundary; the pointer
// never changes, so re-deriving it after a boundary is always correct.
func (f *fn) globalCellPtr(x uint32) Reg {
	if f.globalCellReg != regNone && f.globalCellIdx == x {
		return f.globalCellReg
	}
	f.invalidateGlobalsCache()                         // evict a stale cell for a different global
	r := f.allocReg(0)                                 // no fixed-register ALU roles on arm64
	f.ld64(r, linMemReg, -int32(abi.GlobalsPtrOffset)) // r = slot array (base), used transiently
	f.ld64(r, r, int32(x*8))                           // r = &global[x]
	f.pinned = f.pinned.add(r)
	f.globalCellReg, f.globalCellIdx = r, x
	if regallocCheckEnabled {
		checkGlobalCell(f)
	}
	return r
}
