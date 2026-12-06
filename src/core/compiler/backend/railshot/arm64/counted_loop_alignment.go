// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

var countedLoopBodyAlignEnabled = true

// A zero-test header alone is also used by pointer-chasing loops. Only align
// the post-test body when its sole backedge is the countdown latch emitted by
// tryCountedLoopLatch; otherwise preserve ordinary header alignment.
func (f *fn) countedLoopBodyHasLatch(r wasm.Reader, counter int) bool {
	if r.BytesLeft() > 4096 {
		return false
	}
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil || op < 0x20 {
			return false
		}
		if f.classifier.ClassifyInto(&r, op, &imm) != nil {
			return false
		}
		if op == 0x20 && int(imm.Index) == counter {
			if _, ok := inspectCountedLoopLatchTail(&r, counter); ok {
				return true
			}
		}
	}
	return false
}
