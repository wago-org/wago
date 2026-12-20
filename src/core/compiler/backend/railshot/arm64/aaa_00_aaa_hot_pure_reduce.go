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

// Process groups of four, merge 64-bit lane sums, and restore every modified
// scalar local. Up to three remaining iterations enter the unchanged scalar
// body. Scalar backedges skip the vector prefix and its initialization.
func (f *fn) emitPureReduce(r *wasm.Reader) {
	if !f.opt(optPureReduceVector) || f.pureReduce != nil || f.dotLoop != nil || f.usesCalls || f.loopInterruptible() || f.moduleEH || f.preserveCallerPins || f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 {
		return
	}
	if f.nLocals <= 32 {
		wide := false
		onlyInt := true
		for _, typ := range f.localType[:f.nLocals] {
			if typ != mtI32 && typ != mtI64 {
				onlyInt = false
				break
			}
			if typ == mtI64 {
				wide = true
			}
		}
		if onlyInt && wide {
			f.emitPureReduceBody(r)
			if f.pureReduce != nil {
				return
			}
		}
	}
	f.emitPureLaneLoop(r)
}

func (f *fn) finishPureReduce(depth int) {
	state := f.pureReduce
	if state == nil || state.depth != depth {
		return
	}
	f.patchBranch19(state.site, f.a.Len())
	for local := 0; local < f.nLocals && local < 64; local++ {
		if state.written&(uint64(1)<<uint(local)) != 0 {
			f.setFactsForLocal(local, 0)
		}
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.pureReduce = nil
}
