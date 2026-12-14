// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build riscv64 && !tinygo

#include "textflag.h"

// func StoreStoreFence()
TEXT ·StoreStoreFence(SB), NOSPLIT|NOFRAME, $0-0
	// FENCE W, W (pred=0x1, succ=0x1 -> 0x0110000F)
	WORD $0x0110000F
	RET
