// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// msub emits `d = ra - n*m` (MSUB), the remainder computation dividend - quot*divisor.
func (f *fn) msub(d, n, m, ra Reg, w bool) {
	if w {
		f.a.Msub64(d, n, m, ra)
	} else {
		f.a.Msub32(d, n, m, ra)
	}
}
