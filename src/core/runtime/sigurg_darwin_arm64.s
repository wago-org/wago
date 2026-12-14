// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_target_tinygo

#include "textflag.h"

// Darwin arm64 SA_SIGINFO SIGURG handler: R0=signo, R1=*siginfo, R2=*ucontext.
//
// Fast path: if interrupted PC is not in a registered Wago executable code
// range, or interrupted SP is not inside an active Engine's foreign stack
// [act.stackBase, act.foreignTop) with act.state == actStateNative (1),
// tail-branch directly to Go's original SIGURG handler.
//
// Yield path: invoke Go's original SIGURG handler ONCE via BL so Go's
// preemption accounting (m.preemptGen, m.signalPending, pendingPreemptSignals)
// and os/signal.Notify remain intact. Then verify PC is unchanged, atomically
// claim actStateNative -> actStateYielding, snapshot the complete mcontext64
// into act.cont, publish actStateYielded, and redirect mcontext.pc to
// sigurgYieldLandPC with X9 = active X26 (linMem).
TEXT ·sigurgYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	// Extract stripped interrupted PC, guest SP, and active X26 (linMem) from mcontext64.
	MOVD	48(R2), R14             // ucontext.uc_mcontext
	MOVD	272(R14), R8            // mcontext.ss.pc
	AND	$0x0000ffffffffffff, R8
	MOVD	224(R14), R12           // mcontext.ss.x[26] = linMem
	CBZ	R12, sigurgTailChain
	MOVD	264(R14), R7            // mcontext.ss.sp = foreign stack SP
	CBZ	R7, sigurgTailChain

	// Verify PC lies in a registered Wago executable code range (base + overflow segments).
	MOVD	$·darwinExecCodeOverflow(SB), R6
	MOVD	$·darwinExecutableCodeRangeLimit(SB), R10
	LDARW	(R10), R11
	CBZ	R11, sigurgRangeNextSeg
	MOVD	$·darwinExecutableCodeRanges(SB), R10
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
sigurgRangeNextSeg:
	LDAR	(R6), R6                // next overflow *darwinExecCodeSegment
	CBZ	R6, sigurgTailChain
	ADD	$8, R6, R10
	LDARW	(R10), R11              // seg.limit
	CBZ	R11, sigurgRangeNextSeg
	ADD	$16, R6, R10            // &seg.entries[0]
	B	sigurgRangeLoop

sigurgRangeFound:
	// Enter signal-reader section so Engine.Close() cannot munmap any act while
	// we inspect [act.stackBase, act.foreignTop).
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
	BLO	sigurgSlotNext          // sp < stackBase
	MOVD	8(R11), R13             // act.foreignTop
	CMP	R13, R7
	BHS	sigurgSlotNext          // sp >= foreignTop
	MOVD	56(R11), R13            // act.linMem
	CMP	R12, R13                // verify X26 == act.linMem (basedata -24/-32 valid)
	BNE	sigurgNoMatch
	ADD	$32, R11, R15
	LDARW	(R15), R13              // act.state
	CMPW	$1, R13                 // actStateNative == 1
	BEQ	sigurgMatchFound
	B	sigurgNoMatch           // SP matched this Engine, but it is not in actStateNative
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
	// Save callee-saved regs + FP/LR on the signal stack before calling Go's handler.
	SUB	$48, RSP
	STP	(R29, R30), 0(RSP)
	STP	(R19, R20), 16(RSP)
	STP	(R21, R22), 32(RSP)

	MOVD	R2, R19                 // ucontext
	MOVD	R8, R20                 // origPC (stripped)
	MOVD	R11, R21                // *nativeActivation (owned by this thread's running Engine)
	MOVD	R12, R22                // linMem (X26)

	// Invoke Go's original SIGURG handler once with original (R0, R1, R2).
	MOVD	·sigurgOldHandler(SB), R10
	BL	(R10)

	// Re-verify mcontext.pc is still origPC (Go did not rewrite it).
	MOVD	48(R19), R14            // ucontext.uc_mcontext
	MOVD	272(R14), R8
	AND	$0x0000ffffffffffff, R8
	CMP	R20, R8
	BNE	sigurgDone

	// Atomically claim capture: act.state CAS(1 -> 2).
	ADD	$32, R21, R10
	MOVW	$2, R11                 // actStateYielding
sigurgCasLoop:
	LDAXRW	(R10), R13
	CMPW	$1, R13                 // actStateNative
	BNE	sigurgCasFail
	STLXRW	R11, (R10), R15
	CBNZ	R15, sigurgCasLoop
	B	sigurgCapture

sigurgCasFail:
	CLREX
	B	sigurgDone

sigurgCapture:
	// Copy X0..X28, FP (X29) (30 qwords = 15 pairs) from mcontext+16 to act+64.
	ADD	$16, R14, R9
	ADD	$64, R21, R10
	MOVD	$15, R12
sigurgCopyGPR:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, sigurgCopyGPR

	// LR (X30) at mcontext+256 -> act+304, and SP at mcontext+264 -> act+312.
	LDP	256(R14), (R13, R15)
	STP	(R13, R15), 304(R21)

	// Stripped origPC -> act.cont.PC (+320).
	MOVD	R20, 320(R21)

	// CPSR (+280 -> +328), FPSR (+800 -> +332), FPCR (+804 -> +336).
	MOVWU	280(R14), R13
	MOVW	R13, 328(R21)
	MOVWU	800(R14), R13
	MOVW	R13, 332(R21)
	MOVWU	804(R14), R13
	MOVW	R13, 336(R21)

	// Copy V0..V31 (512 bytes = 32 pairs) from mcontext+288 to act+352.
	ADD	$288, R14, R9
	ADD	$352, R21, R10
	MOVD	$32, R12
sigurgCopyVec:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, sigurgCopyVec

	// Increment act.yieldCount (+40).
	MOVD	40(R21), R13
	ADD	$1, R13
	MOVD	R13, 40(R21)

	// Publish act.state = actStateYielded (3) with release ordering.
	MOVW	$3, R13
	ADD	$32, R21, R10
	STLRW	R13, (R10)

	// Redirect mcontext to yield landing pad (darwinNativeInterruptTrap) with X9 = linMem.
	MOVD	R22, 88(R14)            // saved X9 = linMem
	MOVD	·sigurgYieldLandPC(SB), R13
	MOVD	R13, 272(R14)           // saved PC = landing pad
	MOVWU	284(R14), R13
	ORR	$1, R13                 // NO_PTRAUTH
	MOVW	R13, 284(R14)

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

// Test-only SIGUSR2 handler (Milestone 1): identical SP-based capture and
// redirect without calling Go's SIGURG handler.
TEXT ·sigusr2TestYieldHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	48(R2), R14             // ucontext.uc_mcontext
	MOVD	272(R14), R8
	AND	$0x0000ffffffffffff, R8
	MOVD	224(R14), R12           // X26 = linMem
	CBZ	R12, usr2Done
	MOVD	264(R14), R7            // guest SP
	CBZ	R7, usr2Done

	MOVD	$·darwinExecCodeOverflow(SB), R6
	MOVD	$·darwinExecutableCodeRangeLimit(SB), R10
	LDARW	(R10), R11
	CBZ	R11, usr2RangeNextSeg
	MOVD	$·darwinExecutableCodeRanges(SB), R10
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
usr2RangeNextSeg:
	LDAR	(R6), R6
	CBZ	R6, usr2Done
	ADD	$8, R6, R10
	LDARW	(R10), R11
	CBZ	R11, usr2RangeNextSeg
	ADD	$16, R6, R10
	B	usr2RangeLoop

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
	MOVD	0(R11), R13             // act.stackBase
	CMP	R13, R7
	BLO	usr2SlotNext
	MOVD	8(R11), R13             // act.foreignTop
	CMP	R13, R7
	BHS	usr2SlotNext
	MOVD	56(R11), R13            // act.linMem
	CMP	R12, R13
	BNE	usr2DecReaders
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
	ADD	$16, R14, R9
	ADD	$64, R11, R10
	MOVD	$15, R15
usr2CopyGPR:
	LDP.P	16(R9), (R13, R0)
	STP.P	(R13, R0), 16(R10)
	SUB	$1, R15
	CBNZ	R15, usr2CopyGPR

	LDP	256(R14), (R13, R0)
	STP	(R13, R0), 304(R11)
	MOVD	R8, 320(R11)
	MOVWU	280(R14), R13
	MOVW	R13, 328(R11)
	MOVWU	800(R14), R13
	MOVW	R13, 332(R11)
	MOVWU	804(R14), R13
	MOVW	R13, 336(R11)

	ADD	$288, R14, R9
	ADD	$352, R11, R10
	MOVD	$32, R15
usr2CopyVec:
	LDP.P	16(R9), (R13, R0)
	STP.P	(R13, R0), 16(R10)
	SUB	$1, R15
	CBNZ	R15, usr2CopyVec

	MOVD	40(R11), R13
	ADD	$1, R13
	MOVD	R13, 40(R11)

	MOVW	$3, R13
	ADD	$32, R11, R10
	STLRW	R13, (R10)

	MOVD	R12, 88(R14)
	MOVD	·sigurgYieldLandPC(SB), R13
	MOVD	R13, 272(R14)
	MOVWU	284(R14), R13
	ORR	$1, R13
	MOVW	R13, 284(R14)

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
