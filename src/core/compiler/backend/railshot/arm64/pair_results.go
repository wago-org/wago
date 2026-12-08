// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) placeDirectIntegerPair() {
	roots := f.rootsBottomToTop()
	previousPins := f.pinned
	f.pinned = f.pinned.add(X0).add(X1)
	var regs [2]Reg
	// Realize both results before overwriting either incoming argument register.
	for i := range regs {
		root := f.s.node(roots[i])
		reg := f.materialize(root)
		if reg == X0 || reg == X1 {
			safe := f.allocReg(maskOf(X0, X1))
			f.a.MovReg64(safe, reg)
			f.release(reg)
			f.occupy(root, safe)
			reg = safe
		}
		regs[i] = reg
		f.pinned = f.pinned.add(reg)
	}
	var writes regallocWriteMask
	if regallocCheckEnabled {
		writes = f.checkTerminalWrites()
	}
	for i, reg := range regs {
		if f.ft.Results[i] == wasm.I32 {
			f.a.MovReg32(Reg(i), reg)
		} else {
			f.a.MovReg64(Reg(i), reg)
		}
	}
	for i, reg := range regs {
		f.release(reg)
		f.erase(f.s.node(roots[i]))
	}
	if regallocCheckEnabled {
		f.checkRestoreWrites(writes)
	}
	f.pinned = previousPins
	f.stats.peep("direct-integer-pair-results")
}
