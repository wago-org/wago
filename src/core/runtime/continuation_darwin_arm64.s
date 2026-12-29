// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins && !wago_no_guardpage

#include "textflag.h"
#include "standalone_registers.h"

// func resumeNativeFullRaw(act, foreignStackTop, linMem uintptr)
//
// Refreshes the current Go execution context into the 176-byte foreign-stack
// save area (shared with enterNativeRaw and resumeNativeRaw), updates basedata
// re-entry cells, marks act.state = actStateResuming (4), and faults
// synchronously on resumeTriggerPage so guardSigHandler restores the complete
// NativeContinuation via kernel sigreturn (ERET) while preserving current g.
TEXT ·resumeNativeFullRaw(SB), NOSPLIT, $0-24
	MOVD act+0(FP), R11
	MOVD foreignStackTop+8(FP), R10
	MOVD linMem+16(FP), R12

	SUB  $176, R10, R10
	MOVD RSP, R13
	MOVD R13, 0(R10)
	MOVD R26, 64(R10)
	STP  (R29, R30), 88(R10)

	MOVD R10, -24(R12)
	BL   resumeFullTrigger

afterResumeFull:
	MOVD RSP, R11
	MOVD 64(R11), R26
	LDP  88(R11), (R29, R30)
	MOVD 0(R11), R11
	MOVD R11, RSP
	RET

resumeFullTrigger:
	MOVD  R30, R13
	MOVD  R13, -32(R12)
	MOVW  $4, R13
	ADD   $32, R11, R14
	STLRW R13, (R14)
	MOVD  ·resumeTriggerPage(SB), R10
	B     ·resumeNativeFullTrigger(SB)

// func resumeNativeIntFullRaw(act, foreignStackTop, linMem, _a, _b, _c, _d uintptr) uintptr
//
// Matches enterNativeIntRaw's exact $0-64 frame (return slot at +56(FP)) and
// 112-byte foreign-stack save area so normal return (via afterNativeIntCall)
// and trap/yield unwind (via afterResumeIntFull) both return R0 cleanly.
TEXT ·resumeNativeIntFullRaw(SB), NOSPLIT, $0-64
	MOVD act+0(FP), R11
	MOVD foreignStackTop+8(FP), R10
	MOVD linMem+16(FP), R12

	SUB  $112, R10, R10
	MOVD RSP, R13
	MOVD R13, 0(R10)
	STP  (R19, R20), 8(R10)
	STP  (R21, R22), 24(R10)
	STP  (R23, R24), 40(R10)
	STP  (R25, R26), 56(R10)
	STP  (R27, g), 72(R10)
	STP  (R29, R30), 88(R10)

	MOVD R10, -24(R12)
	BL   resumeIntFullTrigger

afterResumeIntFull:
	MOVD RSP, R11
	LDP  8(R11), (R19, R20)
	LDP  24(R11), (R21, R22)
	LDP  40(R11), (R23, R24)
	LDP  56(R11), (R25, R26)
	MOVD 72(R11), R27
	LDP  88(R11), (R29, R30)
	MOVD 0(R11), R11
	MOVD R11, RSP
#ifdef WAGO_INT_FIXED_RESULT
	MOVD R0, ret+56(FP)
#else
	MOVD ZR, ret+56(FP)
#endif
	RET

resumeIntFullTrigger:
	MOVD  R30, R13
	MOVD  R13, -32(R12)
	MOVW  $4, R13
	ADD   $32, R11, R14
	STLRW R13, (R14)
	MOVD  ·resumeTriggerPage(SB), R10
	B     ·resumeNativeFullTrigger(SB)

// func resumeNativeIntLightFullRaw(act, foreignStackTop, linMem, _a, _b, _c, _d uintptr) uintptr
//
// Matches enterNativeIntLightRaw's exact $0-64 frame (return slot at +56(FP))
// and 32-byte foreign-stack save area.
TEXT ·resumeNativeIntLightFullRaw(SB), NOSPLIT, $0-64
	MOVD act+0(FP), R11
	MOVD foreignStackTop+8(FP), R10
	MOVD linMem+16(FP), R12

	SUB  $32, R10, R10
	MOVD RSP, R13
	MOVD R13, 0(R10)
	MOVD R26, 8(R10)
	STP  (R29, R30), 16(R10)

	MOVD R10, -24(R12)
	BL   resumeIntLightFullTrigger

afterResumeIntLightFull:
	MOVD RSP, R11
	MOVD 8(R11), R26
	LDP  16(R11), (R29, R30)
	MOVD 0(R11), R11
	MOVD R11, RSP
#ifdef WAGO_INT_FIXED_RESULT
	MOVD R0, ret+56(FP)
#else
	MOVD ZR, ret+56(FP)
#endif
	RET

resumeIntLightFullTrigger:
	MOVD  R30, R13
	MOVD  R13, -32(R12)
	MOVW  $4, R13
	ADD   $32, R11, R14
	STLRW R13, (R14)
	MOVD  ·resumeTriggerPage(SB), R10
	B     ·resumeNativeFullTrigger(SB)

// Faulting instruction authenticated by guardSigHandler (si_addr ==
// resumeTriggerPage && pc == resumeTriggerPC). R11 holds *nativeActivation.
TEXT ·resumeNativeFullTrigger(SB), NOSPLIT|NOFRAME, $0-0
	MOVD (R10), R12
	RET

TEXT ·addrResumeNativeFullTrigger(SB), NOSPLIT, $0-8
	MOVD $·resumeNativeFullTrigger(SB), R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·addrLibcPthreadSelf(SB), NOSPLIT, $0-8
	MOVD $libc_pthread_self(SB), R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·addrLibcPthreadKill(SB), NOSPLIT, $0-8
	MOVD $libc_pthread_kill(SB), R0
	MOVD R0, ret+0(FP)
	RET
