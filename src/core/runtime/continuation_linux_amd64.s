// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

#include "textflag.h"
#include "standalone_registers.h"

// func resumeNativeFullRaw(act, foreignStackTop, linMem uintptr)
//
// Refreshes the current Go execution context into the 64-byte foreign-stack
// save area (shared with enterNativeRaw and resumeNativeRaw), updates
// [linMem-24], marks act.state = actStateResuming (4), and faults synchronously
// on resumeTriggerPage so guardSigHandler / resumeSigHandler restores the
// complete NativeContinuation via kernel rt_sigreturn.
TEXT ·resumeNativeFullRaw(SB), NOSPLIT, $0-24
	MOVQ act+0(FP), R11
	MOVQ foreignStackTop+8(FP), R10
	MOVQ linMem+16(FP), SI

	SUBQ $64, R10
	MOVQ SP,   0(R10)
	MOVQ BP,   8(R10)
	MOVQ BX,  16(R10)
	MOVQ R12, 24(R10)
	MOVQ R13, 32(R10)
	MOVQ R14, 40(R10)
	MOVQ R15, 48(R10)
	STMXCSR   56(R10)
	MOVL $0x1f80, 60(R10)
	LDMXCSR   60(R10)

	MOVQ R10, SP
	XORL BP, BP
	LEAQ -8(R10), AX
	MOVQ AX, -24(SI)

	CALL ·resumeFullTrigger(SB)

afterResumeFull:
	LDMXCSR   56(SP)
	MOVQ  8(SP), BP
	MOVQ 16(SP), BX
	MOVQ 24(SP), R12
	MOVQ 32(SP), R13
	MOVQ 40(SP), R14
	MOVQ 48(SP), R15
	MOVQ  0(SP), SP
	PXOR X15, X15
	RET

// func resumeNativeIntFullRaw(act, foreignStackTop, linMem, _a, _b, _c, _d uintptr) uintptr
//
// Matches enterNativeIntRaw's exact $0-64 frame (return slot at +56(FP)) and
// 32-byte foreign-stack save area so normal return and trap/yield unwind both
// return RAX cleanly.
TEXT ·resumeNativeIntFullRaw(SB), NOSPLIT, $0-64
	MOVQ act+0(FP), R11
	MOVQ foreignStackTop+8(FP), R10
	MOVQ linMem+16(FP), SI

	SUBQ $32, R10
	MOVQ SP,  0(R10)
	MOVQ BX,  8(R10)
	MOVQ BP, 16(R10)
	STMXCSR  24(R10)
	MOVL $0x1f80, 28(R10)
	LDMXCSR  28(R10)

	MOVQ R10, SP
	XORL BP, BP
	LEAQ -8(R10), AX
	MOVQ AX, -24(SI)

	CALL ·resumeFullTrigger(SB)

afterResumeIntFull:
#ifdef WAGO_INT_FIXED_RESULT
	MOVQ AX, DI
#else
	XORL DI, DI
#endif
	LDMXCSR  24(SP)
	MOVQ 16(SP), BP
	MOVQ  8(SP), BX
	MOVQ  0(SP), SP
	PXOR X15, X15
	MOVQ DI, ret+56(FP)
	RET

TEXT ·resumeFullTrigger(SB), NOSPLIT|NOFRAME, $0-0
	MOVL $4, 32(R11)                // actStateResuming
	MOVQ ·resumeTriggerPage(SB), R10
	JMP  ·resumeNativeFullTrigger(SB)

// Faulting instruction authenticated by guardSigHandler / resumeSigHandler
// (si_addr == resumeTriggerPage && rip == resumeTriggerPC).
// R11 holds *nativeActivation.
TEXT ·resumeNativeFullTrigger(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ (R10), R12
	RET

TEXT ·addrResumeNativeFullTrigger(SB), NOSPLIT, $0-8
	LEAQ ·resumeNativeFullTrigger(SB), AX
	MOVQ AX, ret+0(FP)
	RET
