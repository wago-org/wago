// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func multiplyCompareWords(mul, cmp uint32) bool {
	return mul&0x7fe0fc00 == 0x1b007c00 && cmp&0x7fe0fc1f == 0x6b00001f &&
		(mul^cmp)&0x80000000 == 0 && cmp>>5&31 == mul&31
}
