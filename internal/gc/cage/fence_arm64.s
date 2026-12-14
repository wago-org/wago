// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo

#include "textflag.h"

// func StoreStoreFence()
TEXT ·StoreStoreFence(SB), NOSPLIT|NOFRAME, $0-0
	// DMB ISHST (Inner Shareable store-store barrier, encoding 0xD5033ABF)
	WORD $0xD5033ABF
	RET
