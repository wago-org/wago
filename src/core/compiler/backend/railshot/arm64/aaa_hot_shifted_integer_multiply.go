// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func (f *fn) shiftedIntegerMultiply(dst, src Reg, shift uint8, subtract, wide bool) {
	if subtract {
		f.a.SubShiftedReg(dst, src, src, a64.RegShiftLSL, shift, !wide)
	} else {
		f.a.AddShifted(dst, src, src, shift, !wide)
	}
}
