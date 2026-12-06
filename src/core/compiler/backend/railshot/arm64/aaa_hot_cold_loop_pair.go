// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func coldLoopMove64(word uint32) (Reg, Reg, bool) {
	return Reg(word & 31), Reg(word >> 16 & 31), word&0xffe0ffe0 == 0xaa0003e0
}
