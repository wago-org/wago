// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo

#include "textflag.h"

TEXT ·libcPthreadJITWriteProtectTrampoline(SB), NOSPLIT, $0-0
	JMP	libc_pthread_jit_write_protect_np(SB)

TEXT ·addrLibcPthreadJITWriteProtectTrampoline(SB), NOSPLIT, $0-8
	MOVD	$·libcPthreadJITWriteProtectTrampoline(SB), R0
	MOVD	R0, ret+0(FP)
	RET

TEXT ·libcSysIcacheInvalidateTrampoline(SB), NOSPLIT, $0-0
	JMP	libc_sys_icache_invalidate(SB)

TEXT ·addrLibcSysIcacheInvalidateTrampoline(SB), NOSPLIT, $0-8
	MOVD	$·libcSysIcacheInvalidateTrampoline(SB), R0
	MOVD	R0, ret+0(FP)
	RET
