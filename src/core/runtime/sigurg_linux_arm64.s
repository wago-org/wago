// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins

#include "textflag.h"

// Linux arm64 SA_SIGINFO SIGURG handler: R0=signo, R1=*siginfo, R2=*ucontext.
//
// Linux arm64 ucontext offsets:
//   sigcontext.regs[0..30] = +184 + i*8 (regs[9]=+256, regs[11]=+272, regs[26]=+392, regs[28]=+408)
//   sigcontext.sp          = +432
//   sigcontext.pc          = +440
//   sigcontext.pstate      = +448
//   sigcontext.__reserved  = +464 (fpsimd_context magic 0x46508001: fpsr=+8, fpcr=+12, vregs=+16)
TEXT ·sigurgYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	440(R2), R8             // sigcontext.pc
	MOVD	432(R2), R7             // sigcontext.sp (foreign stack SP)
	CBZ	R7, sigurgTailChain

	// Verify PC lies in a registered Wago executable code range.
	MOVD	$·executableCodeRangeLimit(SB), R10
	LDARW	(R10), R11
	CBZ	R11, sigurgTailChain
	MOVD	$·executableCodeRanges(SB), R10
sigurgRangeLoop:
	LDAR	(R10), R13              // range.start
	CBZ	R13, sigurgRangeNext
	CMP	R13, R8
	BLO	sigurgRangeNext
	MOVD	8(R10), R13             // range.end
	CMP	R13, R8
	BLO	sigurgRangeFound
sigurgRangeNext:
	ADD	$16, R10
	SUB	$1, R11
	CBNZ	R11, sigurgRangeLoop
	B	sigurgTailChain

sigurgRangeFound:
	// Enter signal-reader section so Engine.Close() cannot munmap any act.
	MOVD	$·activeNativeReaders(SB), R10
sigurgIncReaders:
	LDAXRW	(R10), R13
	ADDW	$1, R13
	STLXRW	R13, (R10), R15
	CBNZ	R15, sigurgIncReaders

	// Look up matching nativeActivation by foreign SP in [act.stackBase, act.foreignTop).
	MOVD	$·activeNativeOverflow(SB), R6
	MOVD	$·activeNativeLimit(SB), R10
	LDARW	(R10), R9
	CBZ	R9, sigurgSlotNextSeg
	MOVD	$·activeNativeSlots(SB), R10
sigurgSlotLoop:
	LDAR	(R10), R11              // *nativeActivation
	CBZ	R11, sigurgSlotNext
	MOVD	0(R11), R13             // act.stackBase
	CMP	R13, R7
	BLO	sigurgSlotNext
	MOVD	8(R11), R13             // act.foreignTop
	CMP	R13, R7
	BHS	sigurgSlotNext
	MOVD	56(R11), R12            // act.linMem
	CBZ	R12, sigurgNoMatch
	ADD	$32, R11, R15
	LDARW	(R15), R13              // act.state
	CMPW	$1, R13                 // actStateNative == 1
	BEQ	sigurgMatchFound
	B	sigurgNoMatch
sigurgSlotNext:
	ADD	$8, R10
	SUB	$1, R9
	CBNZ	R9, sigurgSlotLoop
sigurgSlotNextSeg:
	LDAR	(R6), R6                // next overflow *activeNativeSegment
	CBZ	R6, sigurgNoMatch
	ADD	$8, R6, R10
	LDARW	(R10), R9               // seg.limit
	CBZ	R9, sigurgSlotNextSeg
	ADD	$16, R6, R10            // &seg.entries[0]
	B	sigurgSlotLoop

sigurgNoMatch:
	MOVD	$·activeNativeReaders(SB), R10
sigurgDecReadersNoMatch:
	LDAXRW	(R10), R13
	SUBW	$1, R13
	STLXRW	R13, (R10), R15
	CBNZ	R15, sigurgDecReadersNoMatch

sigurgTailChain:
	MOVD	·sigurgOldHandler(SB), R10
	B	(R10)

sigurgMatchFound:
	SUB	$48, RSP
	STP	(R29, R30), 0(RSP)
	STP	(R19, R20), 16(RSP)
	STP	(R21, R22), 32(RSP)

	MOVD	R2, R19                 // ucontext
	MOVD	R8, R20                 // origPC
	MOVD	R11, R21                // *nativeActivation
	MOVD	R12, R22                // act.linMem

	// Invoke Go's original SIGURG handler once with original (R0, R1, R2).
	MOVD	·sigurgOldHandler(SB), R10
	BL	(R10)

	// Re-verify sigcontext.pc is still origPC.
	MOVD	440(R19), R8
	CMP	R20, R8
	BNE	sigurgDone

	// Atomically claim capture: act.state CAS(1 -> 2).
	ADD	$32, R21, R10
	MOVW	$2, R11
sigurgCasLoop:
	LDAXRW	(R10), R13
	CMPW	$1, R13
	BNE	sigurgCasFail
	STLXRW	R11, (R10), R15
	CBNZ	R15, sigurgCasLoop
	B	sigurgCapture

sigurgCasFail:
	CLREX
	B	sigurgDone

sigurgCapture:
	// Copy X0..X29 (30 qwords = 15 pairs) from ucontext+184 to act+64.
	ADD	$184, R19, R9
	ADD	$64, R21, R10
	MOVD	$15, R12
sigurgCopyGPR:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, sigurgCopyGPR

	// LR (X30) at +424 -> act+304, SP at +432 -> act+312.
	LDP	424(R19), (R13, R15)
	STP	(R13, R15), 304(R21)

	// origPC -> act.cont.PC (+320), pstate (+448) -> act.cont.CPSR (+328).
	MOVD	R20, 320(R21)
	MOVWU	448(R19), R13
	MOVW	R13, 328(R21)

	// Walk sigcontext.__reserved (+464) for fpsimd_context (magic 0x46508001).
	ADD	$464, R19, R9
	MOVD	$0x46508001, R14
sigurgFindFPSIMD:
	MOVWU	0(R9), R12
	CBZ	R12, sigurgPublish
	MOVWU	4(R9), R13
	CBZ	R13, sigurgPublish
	CMPW	R14, R12
	BEQ	sigurgFoundFPSIMD
	ADD	R13, R9
	B	sigurgFindFPSIMD

sigurgFoundFPSIMD:
	MOVWU	8(R9), R13              // fpsr
	MOVW	R13, 332(R21)
	MOVWU	12(R9), R13             // fpcr
	MOVW	R13, 336(R21)
	ADD	$16, R9, R9             // vregs[0]
	ADD	$352, R21, R10          // act.cont.V
	MOVD	$32, R12
sigurgCopyVec:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, sigurgCopyVec

sigurgPublish:
	MOVD	40(R21), R13
	ADD	$1, R13
	MOVD	R13, 40(R21)

	MOVW	$3, R13
	ADD	$32, R21, R10
	STLRW	R13, (R10)

	// Redirect sigcontext to nativeInterruptTrap with X9 = act.linMem.
	MOVD	R22, 256(R19)           // saved X9 = linMem
	MOVD	·sigurgYieldLandPC(SB), R13
	MOVD	R13, 440(R19)           // saved PC = landing pad

sigurgDone:
	MOVD	$·activeNativeReaders(SB), R10
sigurgDecReadersDone:
	LDAXRW	(R10), R13
	SUBW	$1, R13
	STLXRW	R13, (R10), R15
	CBNZ	R15, sigurgDecReadersDone

	LDP	32(RSP), (R21, R22)
	LDP	16(RSP), (R19, R20)
	LDP	0(RSP), (R29, R30)
	ADD	$48, RSP
	RET

TEXT ·addrSigurgYieldHandler(SB), NOSPLIT, $0-8
	MOVD	$·sigurgYieldHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// Test-only SIGUSR2 handler: identical SP-based capture without calling Go's handler.
TEXT ·sigusr2TestYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	440(R2), R8
	MOVD	432(R2), R7
	CBZ	R7, usr2Done

	MOVD	$·executableCodeRangeLimit(SB), R10
	LDARW	(R10), R11
	CBZ	R11, usr2Done
	MOVD	$·executableCodeRanges(SB), R10
usr2RangeLoop:
	LDAR	(R10), R13
	CBZ	R13, usr2RangeNext
	CMP	R13, R8
	BLO	usr2RangeNext
	MOVD	8(R10), R13
	CMP	R13, R8
	BLO	usr2RangeFound
usr2RangeNext:
	ADD	$16, R10
	SUB	$1, R11
	CBNZ	R11, usr2RangeLoop
	RET

usr2RangeFound:
	MOVD	$·activeNativeReaders(SB), R10
usr2IncReaders:
	LDAXRW	(R10), R13
	ADDW	$1, R13
	STLXRW	R13, (R10), R15
	CBNZ	R15, usr2IncReaders

	MOVD	$·activeNativeOverflow(SB), R6
	MOVD	$·activeNativeLimit(SB), R10
	LDARW	(R10), R9
	CBZ	R9, usr2SlotNextSeg
	MOVD	$·activeNativeSlots(SB), R10
usr2SlotLoop:
	LDAR	(R10), R11
	CBZ	R11, usr2SlotNext
	MOVD	0(R11), R13
	CMP	R13, R7
	BLO	usr2SlotNext
	MOVD	8(R11), R13
	CMP	R13, R7
	BHS	usr2SlotNext
	MOVD	56(R11), R12
	CBZ	R12, usr2DecReaders
	ADD	$32, R11, R15
	LDARW	(R15), R13
	CMPW	$1, R13
	BEQ	usr2MatchFound
	B	usr2DecReaders
usr2SlotNext:
	ADD	$8, R10
	SUB	$1, R9
	CBNZ	R9, usr2SlotLoop
usr2SlotNextSeg:
	LDAR	(R6), R6
	CBZ	R6, usr2DecReaders
	ADD	$8, R6, R10
	LDARW	(R10), R9
	CBZ	R9, usr2SlotNextSeg
	ADD	$16, R6, R10
	B	usr2SlotLoop

usr2MatchFound:
	ADD	$32, R11, R10
	MOVW	$2, R9
usr2CasLoop:
	LDAXRW	(R10), R13
	CMPW	$1, R13
	BNE	usr2CasFail
	STLXRW	R9, (R10), R15
	CBNZ	R15, usr2CasLoop
	B	usr2Capture
usr2CasFail:
	CLREX
	B	usr2DecReaders

usr2Capture:
	ADD	$184, R2, R9
	ADD	$64, R11, R10
	MOVD	$15, R15
usr2CopyGPR:
	LDP.P	16(R9), (R13, R0)
	STP.P	(R13, R0), 16(R10)
	SUB	$1, R15
	CBNZ	R15, usr2CopyGPR

	LDP	424(R2), (R13, R0)
	STP	(R13, R0), 304(R11)
	MOVD	R8, 320(R11)
	MOVWU	448(R2), R13
	MOVW	R13, 328(R11)

	ADD	$464, R2, R9
	MOVD	$0x46508001, R14
usr2FindFPSIMD:
	MOVWU	0(R9), R13
	CBZ	R13, usr2Publish
	MOVWU	4(R9), R0
	CBZ	R0, usr2Publish
	CMPW	R14, R13
	BEQ	usr2FoundFPSIMD
	ADD	R0, R9
	B	usr2FindFPSIMD

usr2FoundFPSIMD:
	MOVWU	8(R9), R13
	MOVW	R13, 332(R11)
	MOVWU	12(R9), R13
	MOVW	R13, 336(R11)
	ADD	$16, R9, R9
	ADD	$352, R11, R10
	MOVD	$32, R15
usr2CopyVec:
	LDP.P	16(R9), (R13, R0)
	STP.P	(R13, R0), 16(R10)
	SUB	$1, R15
	CBNZ	R15, usr2CopyVec

usr2Publish:
	MOVD	40(R11), R13
	ADD	$1, R13
	MOVD	R13, 40(R11)

	MOVW	$3, R13
	ADD	$32, R11, R10
	STLRW	R13, (R10)

	MOVD	R12, 256(R2)
	MOVD	·sigurgYieldLandPC(SB), R13
	MOVD	R13, 440(R2)

usr2DecReaders:
	MOVD	$·activeNativeReaders(SB), R10
usr2DecLoop:
	LDAXRW	(R10), R13
	SUBW	$1, R13
	STLXRW	R13, (R10), R15
	CBNZ	R15, usr2DecLoop
usr2Done:
	RET

TEXT ·addrSigusr2TestYieldHandler(SB), NOSPLIT, $0-8
	MOVD	$·sigusr2TestYieldHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// Standalone SIGSEGV handler used when guardSigHandler is not built.
TEXT ·resumeSegvHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	16(R1), R8              // si_addr
	MOVD	·resumeTriggerPage(SB), R9
	CBZ	R9, resumeSegvChain
	CMP	R9, R8
	BNE	resumeSegvChain
	MOVD	440(R2), R9             // sigcontext.pc
	MOVD	·resumeTriggerPC(SB), R10
	CMP	R10, R9
	BNE	resumeSegvChain
	MOVD	272(R2), R11            // sigcontext.regs[11] = *nativeActivation
	CBZ	R11, resumeSegvChain

	ADD	$64, R11, R9
	ADD	$184, R2, R10
	MOVD	$14, R12
rsegvCopyGPR:
	LDP.P	16(R9), (R13, R14)
	STP.P	(R13, R14), 16(R10)
	SUB	$1, R12
	CBNZ	R12, rsegvCopyGPR

	// Skip X28 (+408) to preserve current Go g.
	LDP	296(R11), (R13, R14)
	STP	(R13, R14), 416(R2)
	LDP	312(R11), (R13, R14)
	STP	(R13, R14), 432(R2)
	MOVWU	328(R11), R13
	MOVD	R13, 448(R2)

	ADD	$464, R2, R9
	MOVD	$0x46508001, R14
rsegvFindFPSIMD:
	MOVWU	0(R9), R12
	CBZ	R12, rsegvPublish
	MOVWU	4(R9), R13
	CBZ	R13, rsegvPublish
	CMPW	R14, R12
	BEQ	rsegvFoundFPSIMD
	ADD	R13, R9
	B	rsegvFindFPSIMD

rsegvFoundFPSIMD:
	MOVWU	332(R11), R13
	MOVW	R13, 8(R9)
	MOVWU	336(R11), R13
	MOVW	R13, 12(R9)
	ADD	$352, R11, R10
	ADD	$16, R9, R9
	MOVD	$32, R12
rsegvCopyVec:
	LDP.P	16(R10), (R13, R14)
	STP.P	(R13, R14), 16(R9)
	SUB	$1, R12
	CBNZ	R12, rsegvCopyVec

rsegvPublish:
	MOVW	$1, R13
	ADD	$32, R11, R10
	STLRW	R13, (R10)
	RET

resumeSegvChain:
	MOVD	·resumeSegvOldHandler(SB), R9
	B	(R9)

TEXT ·addrResumeSegvHandler(SB), NOSPLIT, $0-8
	MOVD	$·resumeSegvHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET
