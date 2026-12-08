// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func nativeLoopConstWord(w uint32) (x guardedIntegerEffects, ok bool) {
	// Scalar, non-writeback integer memory operations. They remain in place;
	// every real address and data operand participates in the register proof.
	reg := func(r uint32) uint32 { return uint32(1) << r & 0x7fffffff }
	if w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 && w>>22&3 <= 1 {
		x.reads = reg(w >> 5 & 31)
		if w&(1<<22) != 0 {
			x.writes = reg(w & 31)
		} else {
			x.reads |= reg(w & 31)
		}
		return x, true
	}
	if w&0x3fe00c00 == 0x38200800 || w&0x3fe00c00 == 0x38600800 {
		x.reads = reg(w>>5&31) | reg(w>>16&31)
		if w&(1<<22) != 0 {
			x.writes = reg(w & 31)
		} else {
			x.reads |= reg(w & 31)
		}
		return x, true
	}
	if w&0xffe0fc00 == 0x9bc07c00 || w&0xffe0fc00 == 0x9b407c00 {
		return guardedIntegerEffects{reads: reg(w>>5&31) | reg(w>>16&31), writes: reg(w & 31), wide: true}, true
	}
	return guardedIntegerWord(w)
}

func nativeLoopConstExitWord(w uint32) (guardedIntegerEffects, bool) {
	if x, ok := nativeLoopConstWord(w); ok {
		return x, true
	}
	return linearSpanExitWord(w)
}
