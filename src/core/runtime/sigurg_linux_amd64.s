// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

#include "textflag.h"

// Linux amd64 SA_SIGINFO SIGURG handler: DI=signo, SI=*siginfo, DX=*ucontext.
//
// Verified Linux amd64 ucontext offsets:
//   uc_mcontext.gregs = +40 (18 qwords: R8..R15, RDI, RSI, RBP, RBX, RDX, RAX, RCX, RSP, RIP, EFL)
//   saved RSP         = +160
//   saved RIP         = +168
//   uc_mcontext.fpregs = +224 -> fpstate.mxcsr (+24), fpstate._xmm (+160),
//                                xstate.sw_reserved.magic1 (+464), xstate_hdr.xfeatures (+512), xstate.ymmh (+576)
TEXT ·sigurgYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	168(DX), R8             // R8 = saved RIP
	MOVQ	160(DX), R9             // R9 = saved RSP (foreign stack SP)
	TESTQ	R9, R9
	JZ	sigurgTailChain

	// Verify RIP lies in a registered Wago executable code range.
	MOVL	·executableCodeRangeLimit(SB), CX
	TESTL	CX, CX
	JZ	sigurgTailChain
	LEAQ	·executableCodeRanges(SB), R10
sigurgRangeLoop:
	MOVQ	0(R10), AX              // range.start
	TESTQ	AX, AX
	JZ	sigurgRangeNext
	CMPQ	R8, AX
	JCS	sigurgRangeNext
	MOVQ	8(R10), AX              // range.end
	CMPQ	R8, AX
	JCS	sigurgRangeFound
sigurgRangeNext:
	ADDQ	$16, R10
	DECL	CX
	JNZ	sigurgRangeLoop
	JMP	sigurgTailChain

sigurgRangeFound:
	// Enter signal-reader section so Engine.Close() cannot munmap any act.
	LOCK
	INCL	·activeNativeReaders(SB)

	// Look up matching nativeActivation by foreign SP in [act.stackBase, act.foreignTop).
	LEAQ	·activeNativeOverflow(SB), AX
	MOVL	·activeNativeLimit(SB), CX
	TESTL	CX, CX
	JZ	sigurgSlotNextSeg
	LEAQ	·activeNativeSlots(SB), R10
sigurgSlotLoop:
	MOVQ	0(R10), R11             // *nativeActivation
	TESTQ	R11, R11
	JZ	sigurgSlotNext
	CMPQ	R9, 0(R11)              // sp < act.stackBase
	JCS	sigurgSlotNext
	CMPQ	R9, 8(R11)              // sp >= act.foreignTop
	JCC	sigurgSlotNext
	MOVQ	56(R11), R10            // R10 = act.linMem
	TESTQ	R10, R10
	JZ	sigurgNoMatch
	CMPL	32(R11), $1             // act.state == actStateNative
	JE	sigurgMatchFound
	JMP	sigurgNoMatch
sigurgSlotNext:
	ADDQ	$8, R10
	DECL	CX
	JNZ	sigurgSlotLoop
sigurgSlotNextSeg:
	MOVQ	0(AX), AX               // next overflow *activeNativeSegment
	TESTQ	AX, AX
	JZ	sigurgNoMatch
	MOVL	8(AX), CX               // seg.limit
	TESTL	CX, CX
	JZ	sigurgSlotNextSeg
	LEAQ	16(AX), R10             // &seg.entries[0]
	JMP	sigurgSlotLoop

sigurgNoMatch:
	LOCK
	DECL	·activeNativeReaders(SB)

sigurgTailChain:
	MOVQ	·sigurgOldHandler(SB), AX
	JMP	AX

sigurgMatchFound:
	// Establish aligned frame and save System V callee-saved registers.
	PUSHQ	BP
	MOVQ	SP, BP
	ANDQ	$-16, SP
	SUBQ	$48, SP
	MOVQ	BX,   0(SP)
	MOVQ	R12,  8(SP)
	MOVQ	R13, 16(SP)
	MOVQ	R14, 24(SP)
	MOVQ	R15, 32(SP)

	MOVQ	DX, R12                 // ucontext
	MOVQ	R8, R13                 // origRIP
	MOVQ	R11, R14                // *nativeActivation
	MOVQ	R10, R15                // act.linMem

	// Invoke Go's original SIGURG handler once with original (DI, SI, DX).
	MOVQ	·sigurgOldHandler(SB), AX
	CALL	AX

	// Re-verify RIP is still origRIP (Go did not rewrite it).
	CMPQ	168(R12), R13
	JNE	sigurgDone

	// Atomically claim capture: act.state CAS(1 -> 2).
	MOVL	$1, AX
	MOVL	$2, CX
	LOCK
	CMPXCHGL CX, 32(R14)
	JNE	sigurgDone

	// Snapshot GRegs[0..17] (18 qwords) from ucontext+40 to act+64.
	LEAQ	40(R12), R9
	LEAQ	64(R14), R10
	MOVQ	$18, CX
sigurgCopyGPR:
	MOVQ	0(R9), AX
	MOVQ	AX, 0(R10)
	ADDQ	$8, R9
	ADDQ	$8, R10
	DECQ	CX
	JNZ	sigurgCopyGPR

	// Snapshot FP/SIMD state if ucontext.uc_mcontext.fpregs (+224) is present.
	MOVL	$0, 212(R14)            // act.cont.HasYMM = 0
	MOVQ	224(R12), R9
	TESTQ	R9, R9
	JZ	sigurgPublish
	MOVL	24(R9), AX              // fpstate.mxcsr
	MOVL	AX, 208(R14)            // act.cont.MXCSR (64 + 144)
	LEAQ	160(R9), R10            // fpstate._xmm
	LEAQ	224(R14), R8            // act.cont.XMM (64 + 160)
	MOVQ	$32, CX
sigurgCopyXMM:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	sigurgCopyXMM

	// Snapshot upper YMM halves if XSAVE header is present and YMM bit is active.
	CMPL	464(R9), $0x46505853    // FP_XSTATE_MAGIC1
	JNE	sigurgPublish
	TESTQ	$4, 512(R9)             // xstate_hdr.xfeatures & XFEATURE_MASK_YMM
	JZ	sigurgPublish
	MOVL	$1, 212(R14)            // act.cont.HasYMM = 1
	LEAQ	576(R9), R10            // xstate.ymmh
	LEAQ	480(R14), R8            // act.cont.YMMH (64 + 416)
	MOVQ	$32, CX
sigurgCopyYMMH:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	sigurgCopyYMMH

sigurgPublish:
	INCQ	40(R14)                 // act.yieldCount++
	MOVL	$3, 32(R14)             // act.state = actStateYielded

	// Redirect ucontext to yield landing pad (nativeInterruptTrap = RET)
	// with RSP = [act.linMem - 24] (trampoline trap re-entry SP).
	MOVQ	-24(R15), AX
	MOVQ	AX, 160(R12)            // saved RSP
	MOVQ	·sigurgYieldLandPC(SB), AX
	MOVQ	AX, 168(R12)            // saved RIP

sigurgDone:
	LOCK
	DECL	·activeNativeReaders(SB)

	MOVQ	32(SP), R15
	MOVQ	24(SP), R14
	MOVQ	16(SP), R13
	MOVQ	 8(SP), R12
	MOVQ	 0(SP), BX
	MOVQ	BP, SP
	POPQ	BP
	RET

TEXT ·addrSigurgYieldHandler(SB), NOSPLIT, $0-8
	LEAQ	·sigurgYieldHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

// Test-only SIGUSR2 handler: identical SP-based capture and redirect without
// calling Go's SIGURG handler.
TEXT ·sigusr2TestYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	168(DX), R8
	MOVQ	160(DX), R9
	TESTQ	R9, R9
	JZ	usr2Done

	MOVL	·executableCodeRangeLimit(SB), CX
	TESTL	CX, CX
	JZ	usr2Done
	LEAQ	·executableCodeRanges(SB), R10
usr2RangeLoop:
	MOVQ	0(R10), AX
	TESTQ	AX, AX
	JZ	usr2RangeNext
	CMPQ	R8, AX
	JCS	usr2RangeNext
	MOVQ	8(R10), AX
	CMPQ	R8, AX
	JCS	usr2RangeFound
usr2RangeNext:
	ADDQ	$16, R10
	DECL	CX
	JNZ	usr2RangeLoop
	RET

usr2RangeFound:
	LOCK
	INCL	·activeNativeReaders(SB)

	LEAQ	·activeNativeOverflow(SB), AX
	MOVL	·activeNativeLimit(SB), CX
	TESTL	CX, CX
	JZ	usr2SlotNextSeg
	LEAQ	·activeNativeSlots(SB), R10
usr2SlotLoop:
	MOVQ	0(R10), R11
	TESTQ	R11, R11
	JZ	usr2SlotNext
	CMPQ	R9, 0(R11)
	JCS	usr2SlotNext
	CMPQ	R9, 8(R11)
	JCC	usr2SlotNext
	MOVQ	56(R11), R10            // act.linMem
	TESTQ	R10, R10
	JZ	usr2DecReaders
	CMPL	32(R11), $1
	JE	usr2MatchFound
	JMP	usr2DecReaders
usr2SlotNext:
	ADDQ	$8, R10
	DECL	CX
	JNZ	usr2SlotLoop
usr2SlotNextSeg:
	MOVQ	0(AX), AX
	TESTQ	AX, AX
	JZ	usr2DecReaders
	MOVL	8(AX), CX
	TESTL	CX, CX
	JZ	usr2SlotNextSeg
	LEAQ	16(AX), R10
	JMP	usr2SlotLoop

usr2MatchFound:
	MOVL	$1, AX
	MOVL	$2, CX
	LOCK
	CMPXCHGL CX, 32(R11)
	JNE	usr2DecReaders

	// Save R10 (act.linMem) in SI (no longer needed).
	MOVQ	R10, SI

	LEAQ	40(DX), R9
	LEAQ	64(R11), R10
	MOVQ	$18, CX
usr2CopyGPR:
	MOVQ	0(R9), AX
	MOVQ	AX, 0(R10)
	ADDQ	$8, R9
	ADDQ	$8, R10
	DECQ	CX
	JNZ	usr2CopyGPR

	MOVL	$0, 212(R11)
	MOVQ	224(DX), R9
	TESTQ	R9, R9
	JZ	usr2Publish
	MOVL	24(R9), AX
	MOVL	AX, 208(R11)
	LEAQ	160(R9), R10
	LEAQ	224(R11), R8
	MOVQ	$32, CX
usr2CopyXMM:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	usr2CopyXMM

	CMPL	464(R9), $0x46505853
	JNE	usr2Publish
	TESTQ	$4, 512(R9)
	JZ	usr2Publish
	MOVL	$1, 212(R11)
	LEAQ	576(R9), R10
	LEAQ	480(R11), R8
	MOVQ	$32, CX
usr2CopyYMMH:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	usr2CopyYMMH

usr2Publish:
	INCQ	40(R11)
	MOVL	$3, 32(R11)
	MOVQ	-24(SI), AX
	MOVQ	AX, 160(DX)
	MOVQ	·sigurgYieldLandPC(SB), AX
	MOVQ	AX, 168(DX)

usr2DecReaders:
	LOCK
	DECL	·activeNativeReaders(SB)
usr2Done:
	RET

TEXT ·addrSigusr2TestYieldHandler(SB), NOSPLIT, $0-8
	LEAQ	·sigusr2TestYieldHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

// Standalone SIGSEGV handler used only when guardSigHandler is not built
// (e.g. -tags wago_no_guardpage). Handles only resumeTriggerPage faults and
// tail-chains every other SIGSEGV to Go's original handler.
TEXT ·resumeSegvHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	16(SI), R8              // si_addr
	MOVQ	·resumeTriggerPage(SB), R9
	TESTQ	R9, R9
	JZ	resumeSegvChain
	CMPQ	R8, R9
	JNE	resumeSegvChain
	MOVQ	168(DX), R9             // saved RIP
	CMPQ	R9, ·resumeTriggerPC(SB)
	JNE	resumeSegvChain
	MOVQ	64(DX), R11             // saved R11 = *nativeActivation
	TESTQ	R11, R11
	JZ	resumeSegvChain

	LEAQ	64(R11), R9
	LEAQ	40(DX), R10
	MOVQ	$18, CX
rsegvCopyGPR:
	MOVQ	0(R9), AX
	MOVQ	AX, 0(R10)
	ADDQ	$8, R9
	ADDQ	$8, R10
	DECQ	CX
	JNZ	rsegvCopyGPR

	MOVQ	224(DX), R9
	TESTQ	R9, R9
	JZ	rsegvPublish
	MOVL	208(R11), AX
	MOVL	AX, 24(R9)
	LEAQ	224(R11), R10
	LEAQ	160(R9), R8
	MOVQ	$32, CX
rsegvCopyXMM:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	rsegvCopyXMM

	CMPL	464(R9), $0x46505853
	JNE	rsegvPublish
	ORQ	$2, 512(R9)             // xstate_hdr.xfeatures |= XFEATURE_MASK_SSE

	CMPL	212(R11), $0
	JE	rsegvPublish
	ORQ	$4, 512(R9)
	LEAQ	480(R11), R10
	LEAQ	576(R9), R8
	MOVQ	$32, CX
rsegvCopyYMMH:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	rsegvCopyYMMH

rsegvPublish:
	MOVL	$1, 32(R11)
	RET

resumeSegvChain:
	MOVQ	·resumeSegvOldHandler(SB), AX
	JMP	AX

TEXT ·addrResumeSegvHandler(SB), NOSPLIT, $0-8
	LEAQ	·resumeSegvHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
