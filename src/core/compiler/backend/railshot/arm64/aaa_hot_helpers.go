// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) ld32(rt, base Reg, disp int32) {
	if uint32(disp) <= 0xfff*4 && disp&3 == 0 {
		f.a.Load32(rt, base, uint32(disp))
		return
	}
	f.ldst(false, 4, rt, base, disp)
}
