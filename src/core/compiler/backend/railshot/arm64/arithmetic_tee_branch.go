// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var arithmeticTeeBranchEnabled = os.Getenv("WAGO_ARM64_NO_ARITHMETIC_TEE_BRANCH") != "1"

func arithmeticFlagGapWord(w uint32) (writes uint32, ok bool) {
	// Scalar/vector unsigned-offset memory operations have no writeback or NZCV
	// effect. Integer loads write Rt; FP/vector loads write only the vector bank.
	if w&0x3b000000 == 0x39000000 && w>>22&3 <= 1 {
		if w&(1<<26) == 0 && w&(1<<22) != 0 {
			return uint32(1) << (w & 31) & 0x7fffffff, true
		}
		return 0, true
	}
	// A scalar FPR copy changes neither the integer result nor flags.
	if w&0xffbffc00 == 0x1e204000 {
		return 0, true
	}
	x, ok := guardedIntegerWord(w)
	return x.writes, ok && !x.flags && !x.readsFlags
}
