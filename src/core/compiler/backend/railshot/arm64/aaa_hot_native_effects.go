// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func linearSpanWord(w uint32) (x guardedIntegerEffects, ok bool) {
	if w&0xffe0fc00 == 0xbc606800 || w&0xffe0fc00 == 0xfc606800 || w&0xffe0fc00 == 0xbc206800 || w&0xffe0fc00 == 0xfc206800 {
		x.reads = (uint32(1)<<(w>>5&31) | uint32(1)<<(w>>16&31)) & 0x7fffffff
		return x, true
	}
	switch w & 0xffc00000 {
	case 0xbd000000, 0xbd400000, 0xfd000000, 0xfd400000:
		x.reads = uint32(1) << (w >> 5 & 31) & 0x7fffffff
		return x, true
	}
	switch w & 0xffa0fc00 {
	case 0x1e200800, 0x1e202800, 0x1e203800:
		return x, true // scalar MUL/ADD/SUB
	}
	return guardedIntegerWord(w)
}

// Exit analysis also understands ordinary frame loads/stores and unwind SP
// copies. Unknown instructions and unresolved call/tail relocations decline.
func linearSpanExitWord(w uint32) (x guardedIntegerEffects, ok bool) {
	if x, ok = linearSpanWord(w); ok {
		return
	}
	if (w&0x3b000000 == 0x39000000 || w&0x3b200c00 == 0x38000000) && w&(1<<26) == 0 && w>>22&3 <= 1 {
		x = guardedIntegerEffects{reads: uint32(1) << (w >> 5 & 31) & 0x7fffffff}
		if w&(1<<22) != 0 {
			x.writes = uint32(1) << (w & 31) & 0x7fffffff
		} else {
			x.reads |= uint32(1) << (w & 31) & 0x7fffffff
		}
		return x, true
	}
	if w&0xffc00000 == 0x91000000 { // ADD-immediate, including an unwind SP copy.
		return guardedIntegerEffects{reads: uint32(1) << (w >> 5 & 31) & 0x7fffffff, writes: uint32(1) << (w & 31) & 0x7fffffff}, true
	}
	return x, false
}
