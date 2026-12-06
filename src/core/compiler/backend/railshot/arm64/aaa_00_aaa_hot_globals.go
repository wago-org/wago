// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

// invalidateGlobalsCache drops the cached global cell pointer (unpins its
// register). Called from flush, so the cache never spans a call/control boundary.
func (f *fn) invalidateGlobalsCache() {
	if f.globalCellReg != regNone {
		f.pinned = f.pinned.remove(f.globalCellReg)
		f.globalCellReg = regNone
		if regallocCheckEnabled {
			checkGlobalCell(f)
		}
	}
}
