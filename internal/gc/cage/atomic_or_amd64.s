// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !race && !tinygo

#include "textflag.h"

// func atomicOrUint64Void(addr *uint64, mask uint64)
TEXT ·atomicOrUint64Void(SB), NOSPLIT|NOFRAME, $0-16
	MOVQ	addr+0(FP), AX
	MOVQ	mask+8(FP), BX
	LOCK
	ORQ	BX, (AX)
	RET
