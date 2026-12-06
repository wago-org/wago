// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "os"

var conditionalNegationEnabled = os.Getenv("WAGO_ARM64_NO_CONDITIONAL_NEGATION") != "1"

func condNegWord(src, dst uint32, cc Cond) uint32 {
	return 0x5a800400 | src<<16 | uint32(cc)<<12 | src<<5 | dst
}
