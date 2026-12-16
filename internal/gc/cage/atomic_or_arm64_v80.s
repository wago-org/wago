// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (!darwin || wago_cpu_baseline || wago_no_cpu_lse) && arm64 && !race && !tinygo

#include "textflag.h"

// Baseline ARMv8.0 LL/SC implementation (runs on all ARM64 CPUs without
// requiring ARMv8.1 LSE).

// func atomicOrUint64(addr *uint64, mask uint64) uint64
TEXT ·atomicOrUint64(SB), NOSPLIT|NOFRAME, $0-24
	MOVD	addr+0(FP), R0
	MOVD	mask+8(FP), R1
again:
	LDAXR	(R0), R2
	ORR	R1, R2, R3
	STLXR	R3, (R0), R4
	CBNZ	R4, again
	MOVD	R2, ret+16(FP)
	RET

// func atomicOrUint64Void(addr *uint64, mask uint64)
TEXT ·atomicOrUint64Void(SB), NOSPLIT|NOFRAME, $0-16
	MOVD	addr+0(FP), R0
	MOVD	mask+8(FP), R1
again:
	LDAXR	(R0), R2
	ORR	R1, R2, R3
	STLXR	R3, (R0), R4
	CBNZ	R4, again
	RET
