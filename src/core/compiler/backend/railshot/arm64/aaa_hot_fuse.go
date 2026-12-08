// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// setFusedCompareLocal writes the compare result held in NZCV to pinned local
// x after the branch edge has already been converged. In a call-making
// function that convergence fixed the target's view of x (possibly memory-only
// after a call) before the new value existed, so the value is also written
// through to the slot; CSET and STR both leave NZCV intact. Without calls,
// edges never record slot state and the register alone carries the value.
func (f *fn) setFusedCompareLocal(x int, cc Cond) {
	reg := f.locals[x].reg
	f.a.Cset32(reg, cc)
	if f.usesCalls {
		f.storeLocalReg(x, reg, false)
		f.locals[x].state = lsStackReg
		return
	}
	f.markLocalDirty(x)
}
