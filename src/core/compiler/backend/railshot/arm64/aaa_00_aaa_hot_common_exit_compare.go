// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

func pureCompareWord(w uint32) bool {
	reg := w & 0x7FE0FC1F
	imm := w & 0x7F00001F
	return reg == 0x6B00001F || reg == 0x2B00001F || imm == 0x7100001F || imm == 0x3100001F
}
