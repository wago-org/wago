// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && amd64 && wago_guardpage && !tinygo && !wago_target_tinygo

#include "textflag.h"

TEXT ·libcSigactionTrampoline(SB), NOSPLIT, $0-0
	JMP	libc_sigaction(SB)

TEXT ·addrLibcSigactionTrampoline(SB), NOSPLIT, $0-8
	LEAQ	·libcSigactionTrampoline(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

// Darwin amd64 SA_SIGINFO handler: DI=signo, SI=*siginfo, DX=*ucontext.
// SDK-verified offsets:
//   siginfo.si_addr       = +24
//   ucontext.uc_mcontext  = +48
//   mcontext64.ss.rbx     = +24 (16-byte exception state + 8)
//   mcontext64.ss.rip     = +144 (16-byte exception state + 128)
// guardRegion is {start@0, end@8, linMem@16, ownerLinMem@24}, 32 bytes.
TEXT ·guardSigHandler(SB), NOSPLIT|NOFRAME, $0-0
	// Preserve every callee-saved register we use. libSystem's signal trampoline
	// is an ordinary C caller even though sigreturn later restores the faulting
	// register image.
	SUBQ	$40, SP
	MOVQ	BX, 0(SP)
	MOVQ	R12, 8(SP)
	MOVQ	R13, 16(SP)
	MOVQ	R14, 24(SP)
	MOVQ	R15, 32(SP)
	MOVQ	DI, R12                 // preserve signal arguments for chaining
	MOVQ	SI, R13
	MOVQ	DX, R14
	MOVQ	24(SI), R8              // fault address
	LEAQ	·guardRegionsOverflow(SB), DX
	LEAQ	·guardRegions(SB), R10
	MOVQ	$256, R11
scan:
	MOVQ	0(R10), R9              // acquire on x86 (TSO)
	TESTQ	R9, R9
	JZ	next
	CMPQ	R8, R9
	JCS	next                    // addr < start
	MOVQ	8(R10), R9
	CMPQ	R8, R9
	JCC	next                    // addr >= end

	MOVQ	16(R10), BX             // region.linMem (fault-address base)
	MOVQ	48(R14), R15            // ucontext.uc_mcontext
	MOVQ	24(R10), AX             // region.ownerLinMem
	TESTQ	AX, AX
	JZ	next
	CMPQ	24(R15), $0
	JE	next
	CMPQ	24(R15), AX             // saved RBX is the primary linMem
	JE	matched
	CMPQ	AX, $-1                 // GuardSharedOwner (^uintptr(0))?
	JNE	next
	CMPQ	136(R15), BX            // saved R15 (+136) == region.linMem
	JNE	next
matched:

	MOVQ	R8, AX
	SUBQ	BX, AX                  // fault - linMem
	MOVQ	-288(BX), CX            // authoritative current logical byte size
	CMPQ	CX, AX
	JLS	outofbounds             // curBytes <= off

	// Commit a grown-but-uncommitted 64 KiB wasm page and retry the access.
	// Align the reservation-relative offset because linMem is only host-page aligned.
	ANDQ	$-65536, AX
	LEAQ	(BX)(AX*1), DI
	MOVQ	$65536, SI
	MOVQ	$3, DX                  // PROT_READ|PROT_WRITE
	// Use libSystem rather than issuing SYSCALL directly. Rosetta's signal
	// context bookkeeping requires its libc transition when an x86 handler
	// changes page protection.
	CALL	libc_mprotect(SB)
	TESTQ	AX, AX
	JZ	resume
	MOVL	$4, CX                  // TrapLinMemCouldNotExtend
	JMP	settrap
resume:
	MOVQ	32(SP), R15
	MOVQ	24(SP), R14
	MOVQ	16(SP), R13
	MOVQ	8(SP), R12
	MOVQ	0(SP), BX
	ADDQ	$40, SP
	RET

outofbounds:
	MOVL	$3, CX                  // TrapLinMemOutOfBounds
settrap:
	MOVQ	24(R15), AX             // active primary linMem from saved RBX
	MOVQ	-104(AX), AX            // basedata trap-cell pointer
	TESTQ	AX, AX
	JZ	chain
	MOVL	CX, (AX)
	MOVQ	·guardTrapExitHandlerJumpPC(SB), AX
	MOVQ	AX, 144(R15)            // saved RIP = native trap-exit landing pad
	MOVQ	32(SP), R15
	MOVQ	24(SP), R14
	MOVQ	16(SP), R13
	MOVQ	8(SP), R12
	MOVQ	0(SP), BX
	ADDQ	$40, SP
	RET

next:
	ADDQ	$32, R10
	DECQ	R11
	JNZ	scan
	MOVQ	(DX), DX                // next overflow *guardRegionSegment
	TESTQ	DX, DX
	JZ	gcguard
	LEAQ	8(DX), R10              // &seg.entries[0]
	MOVQ	$256, R11
	JMP	scan

gcguard:
	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require saved R12 (gcCageBaseReg, mcontext64.ss.r12 = +112) == cageBase
	// and active linMem in saved RBX (+24).
	LEAQ	·gcGuardRegionsOverflow(SB), DX
	LEAQ	·gcGuardRegions(SB), R10
	MOVQ	$256, R11
gcscan:
	MOVQ	0(R10), R9
	TESTQ	R9, R9
	JZ	gcnext
	MOVQ	R8, AX
	SUBQ	R9, AX
	CMPQ	AX, $65536
	JAE	gcnext
	MOVQ	48(R14), R15            // ucontext.uc_mcontext
	MOVQ	112(R15), AX            // saved R12 (gcCageBaseReg)
	CMPQ	AX, R9
	JNE	gcnext
	MOVQ	24(R15), AX             // saved RBX (primary linMem)
	TESTQ	AX, AX
	JZ	chain
	MOVL	$16, CX                 // TrapNullReference
	JMP	settrap
gcnext:
	ADDQ	$8, R10
	DECQ	R11
	JNZ	gcscan
	MOVQ	(DX), DX                // next overflow *gcGuardSegment
	TESTQ	DX, DX
	JZ	chain
	LEAQ	8(DX), R10              // &seg.entries[0]
	MOVQ	$256, R11
	JMP	gcscan

chain:
	MOVQ	R12, DI
	MOVQ	R13, SI
	MOVQ	R14, DX
	MOVQ	32(SP), R15
	MOVQ	24(SP), R14
	MOVQ	16(SP), R13
	MOVQ	8(SP), R12
	MOVQ	0(SP), BX
	ADDQ	$40, SP
	MOVQ	$10, AX                 // SIGBUS
	CMPQ	DI, AX
	JEQ	chainbus
	MOVQ	·guardOldSEGVHandler(SB), AX
	JMP	AX
chainbus:
	MOVQ	·guardOldBUSHandler(SB), AX
	JMP	AX

TEXT ·addrGuardSigHandler(SB), NOSPLIT, $0-8
	LEAQ	·guardSigHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	-24(BX), SP
	RET

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	LEAQ	·nativeTrapExitHandlerJump(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
