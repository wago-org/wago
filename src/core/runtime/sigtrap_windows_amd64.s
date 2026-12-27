// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows && amd64 && wago_guardpage

#include "textflag.h"

// Windows VEH ABI: CX=*EXCEPTION_POINTERS, return AX is
// EXCEPTION_CONTINUE_EXECUTION (-1) or EXCEPTION_CONTINUE_SEARCH (0).
TEXT ·guardExceptionHandler(SB), NOSPLIT|NOFRAME, $0-0
	PUSHQ	BX
	PUSHQ	R12
	PUSHQ	R13
	PUSHQ	R14
	PUSHQ	R15
	MOVQ	CX, R12
	MOVQ	0(CX), R13              // EXCEPTION_RECORD
	MOVL	0(R13), AX
	CMPL	AX, $0xc0000005         // EXCEPTION_ACCESS_VIOLATION
	JNE	search
	CMPL	24(R13), $2
	JCS	search
	MOVQ	40(R13), R14            // ExceptionInformation[1] fault address
	MOVQ	8(R12), R15             // CONTEXT
	LEAQ	·guardRegions(SB), R10
	MOVQ	$256, R11
scan:
	MOVQ	0(R10), R9
	TESTQ	R9, R9
	JZ	next
	CMPQ	R14, R9
	JCS	next
	MOVQ	8(R10), R9
	CMPQ	R14, R9
	JCC	next
	MOVQ	16(R10), BX             // region.linMem (fault-address base)
	MOVQ	24(R10), AX             // region.ownerLinMem
	TESTQ	AX, AX
	JZ	next
	CMPQ	144(R15), $0
	JE	next
	CMPQ	144(R15), AX            // CONTEXT.Rbx is the primary linMem
	JE	matched
	CMPQ	AX, $-1                 // GuardSharedOwner (^uintptr(0))?
	JNE	next
	CMPQ	240(R15), BX            // CONTEXT.R15 (+240) == region.linMem
	JNE	next
matched:
	MOVQ	R14, AX
	SUBQ	BX, AX
	MOVQ	-288(BX), CX
	CMPQ	CX, AX
	JLS	outofbounds

	// Arrange a return through guardCommitPage. Allocating directly inside VEH
	// leaves the reservation inaccessible on native Windows; the thunk runs only
	// after exception dispatch has restored ordinary execution.
	ANDQ	$-65536, AX
	LEAQ	(BX)(AX*1), AX
	MOVQ	152(R15), R11           // saved RSP
	SUBQ	$40, R11                // page + padding + retry PC
	MOVQ	AX, 0(R11)
	MOVQ	248(R15), AX            // faulting RIP
	MOVQ	AX, 32(R11)             // RET target after the commit
	MOVQ	R11, 152(R15)
	LEAQ	·guardCommitPage(SB), AX
	MOVQ	AX, 248(R15)
	JMP	continued
outofbounds:
	MOVL	$3, CX
settrap:
	MOVQ	144(R15), AX            // active primary linMem
	MOVQ	-104(AX), AX
	TESTQ	AX, AX
	JZ	search
	MOVL	CX, (AX)
	MOVQ	·guardTrapExitHandlerJumpPC(SB), AX
	MOVQ	AX, 248(R15)            // CONTEXT.Rip
continued:
	MOVQ	$-1, AX
	JMP	done
next:
	ADDQ	$32, R10
	DECQ	R11
	JNZ	scan

	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require CONTEXT.R12 (+216, gcCageBaseReg) == cageBase and CONTEXT.Rbx (+144) != 0.
	LEAQ	·gcGuardRegionsOverflow(SB), DX
	LEAQ	·gcGuardRegions(SB), R10
	MOVQ	$256, R11
gcscan:
	MOVQ	0(R10), R9
	TESTQ	R9, R9
	JZ	gcnext
	MOVQ	R14, AX
	SUBQ	R9, AX
	CMPQ	AX, $65536
	JAE	gcnext
	MOVQ	216(R15), AX            // CONTEXT.R12 (gcCageBaseReg)
	CMPQ	AX, R9
	JNE	gcnext
	MOVQ	144(R15), AX            // CONTEXT.Rbx (primary linMem)
	TESTQ	AX, AX
	JZ	search
	MOVL	$16, CX                 // TrapNullReference
	JMP	settrap
gcnext:
	ADDQ	$8, R10
	DECQ	R11
	JNZ	gcscan
	MOVQ	(DX), DX                // next overflow *gcGuardSegment
	TESTQ	DX, DX
	JZ	search
	LEAQ	8(DX), R10              // &seg.entries[0]
	MOVQ	$256, R11
	JMP	gcscan

search:
	XORL	AX, AX
done:
	POPQ	R15
	POPQ	R14
	POPQ	R13
	POPQ	R12
	POPQ	BX
	RET

// guardCommitPage runs outside exception dispatch with the faulting register
// file restored. Preserve every Windows-volatile register the compiler can keep
// live across a memory access, commit one Wasm page, then RET to the faulting
// instruction saved by VEH. Entry SP points at {page, pad[3], retryPC}.
TEXT ·guardCommitPage(SB), NOSPLIT|NOFRAME, $0-0
	// Preserve flags before alignment changes them, and preserve a pointer to
	// the synthetic VEH frame independently of the aligned call frame.
	LEAQ	-16(SP), SP
	MOVQ	R11, 0(SP)
	PUSHFQ
	POPQ	R11
	MOVQ	R11, 8(SP)
	MOVQ	SP, R11
	ANDQ	$-32, SP
	SUBQ	$640, SP                // shadow(32) + GP/flags(64) + YMM0..15(512) + framePtr(32)
	MOVQ	AX, 32(SP)
	MOVQ	CX, 40(SP)
	MOVQ	DX, 48(SP)
	MOVQ	R8, 56(SP)
	MOVQ	R9, 64(SP)
	MOVQ	R10, 72(SP)
	MOVQ	0(R11), AX             // original R11
	MOVQ	AX, 80(SP)
	MOVQ	8(R11), AX             // original flags
	MOVQ	AX, 88(SP)
	LEAQ	16(R11), R11           // original synthetic frame
	MOVQ	R11, 608(SP)
	CMPL	·guardHasAVX(SB), $0
	JNE	saveYMM
	MOVOU	X0, 96(SP)
	MOVOU	X1, 112(SP)
	MOVOU	X2, 128(SP)
	MOVOU	X3, 144(SP)
	MOVOU	X4, 160(SP)
	MOVOU	X5, 176(SP)
	JMP	doVirtualAlloc
saveYMM:
	VMOVDQU	Y0, 96(SP)
	VMOVDQU	Y1, 128(SP)
	VMOVDQU	Y2, 160(SP)
	VMOVDQU	Y3, 192(SP)
	VMOVDQU	Y4, 224(SP)
	VMOVDQU	Y5, 256(SP)
	VMOVDQU	Y6, 288(SP)
	VMOVDQU	Y7, 320(SP)
	VMOVDQU	Y8, 352(SP)
	VMOVDQU	Y9, 384(SP)
	VMOVDQU	Y10, 416(SP)
	VMOVDQU	Y11, 448(SP)
	VMOVDQU	Y12, 480(SP)
	VMOVDQU	Y13, 512(SP)
	VMOVDQU	Y14, 544(SP)
	VMOVDQU	Y15, 576(SP)
	VZEROUPPER
doVirtualAlloc:
	MOVQ	0(R11), CX              // allocation-aligned page from VEH frame
	MOVQ	$65536, DX
	MOVQ	$0x1000, R8            // MEM_COMMIT
	MOVQ	$4, R9                 // PAGE_READWRITE
	MOVQ	·guardVirtualAllocPC(SB), AX
	CALL	AX
	TESTQ	AX, AX
	JZ	commitfailed
	CMPL	·guardHasAVX(SB), $0
	JNE	restoreYMM
	MOVOU	96(SP), X0
	MOVOU	112(SP), X1
	MOVOU	128(SP), X2
	MOVOU	144(SP), X3
	MOVOU	160(SP), X4
	MOVOU	176(SP), X5
	JMP	restoreRegs
restoreYMM:
	VMOVDQU	96(SP), Y0
	VMOVDQU	128(SP), Y1
	VMOVDQU	160(SP), Y2
	VMOVDQU	192(SP), Y3
	VMOVDQU	224(SP), Y4
	VMOVDQU	256(SP), Y5
	VMOVDQU	288(SP), Y6
	VMOVDQU	320(SP), Y7
	VMOVDQU	352(SP), Y8
	VMOVDQU	384(SP), Y9
	VMOVDQU	416(SP), Y10
	VMOVDQU	448(SP), Y11
	VMOVDQU	480(SP), Y12
	VMOVDQU	512(SP), Y13
	VMOVDQU	544(SP), Y14
	VMOVDQU	576(SP), Y15
restoreRegs:
	MOVQ	88(SP), AX
	PUSHQ	AX
	POPFQ
	MOVQ	32(SP), AX
	MOVQ	40(SP), CX
	MOVQ	48(SP), DX
	MOVQ	56(SP), R8
	MOVQ	64(SP), R9
	MOVQ	72(SP), R10
	MOVQ	80(SP), R11
	MOVQ	608(SP), SP            // restore synthetic frame independently of alignment
	LEAQ	32(SP), SP             // retry PC; leave restored flags unchanged
	RET
commitfailed:
	MOVQ	-104(BX), AX
	TESTQ	AX, AX
	JZ	commitsearch
	MOVL	$4, (AX)                // TrapLinMemCouldNotExtend
	JMP	·nativeTrapExitHandlerJump(SB)
commitsearch:
	INT	$3                      // impossible without an active guarded call

TEXT ·addrGuardExceptionHandler(SB), NOSPLIT, $0-8
	LEAQ	·guardExceptionHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	-24(BX), SP
	RET

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	LEAQ	·nativeTrapExitHandlerJump(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
