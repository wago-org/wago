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

func (f *fn) storePinnedGlobalValue(g int, state Reg, cell Reg) {
	reg := globalRegValue(state)
	if globalRegIsFloat(state) {
		gt, _ := f.globalType(uint32(g))
		if wasm.EqualValType(wasm.GlobalValueType(gt), wasm.F64) {
			f.a.StrD(cell, 0, reg)
		} else {
			f.a.StrS(cell, 0, reg)
		}
	} else if f.globalIs64(g) {
		f.st64(cell, 0, reg)
	} else {
		f.st32(cell, 0, reg)
	}
}
