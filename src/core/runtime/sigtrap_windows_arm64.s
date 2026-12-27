// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build windows && arm64 && wago_guardpage

#include "textflag.h"

// Windows arm64 VEH ABI: R0=*EXCEPTION_POINTERS.
TEXT ·guardExceptionHandler(SB), NOSPLIT|NOFRAME, $0-0
	SUB	$64, RSP
	STP	(R19, R20), 0(RSP)
	STP	(R21, R22), 16(RSP)
	STP	(R23, R24), 32(RSP)
	STP	(R29, R30), 48(RSP)
	MOVD	R0, R19
	MOVD	0(R0), R20              // EXCEPTION_RECORD
	MOVWU	0(R20), R1
	MOVD	$0xc0000005, R2
	CMPW	R2, R1
	BNE	search
	MOVWU	24(R20), R1
	CMPW	$2, R1
	BLO	search
	MOVD	40(R20), R21            // fault address
	MOVD	8(R19), R22             // CONTEXT
	MOVD	$·guardRegions(SB), R23
	MOVD	$256, R24
scan:
	LDAR	(R23), R1
	CBZ	R1, next
	CMP	R1, R21
	BLO	next
	MOVD	8(R23), R1
	CMP	R1, R21
	BHS	next
	MOVD	16(R23), R9             // region.linMem (fault-address base)
	MOVD	216(R22), R1            // CONTEXT.X[26] primary linMem
	CBZ	R1, next
	MOVD	24(R23), R2             // region.ownerLinMem
	CBZ	R2, next
	CMP	R1, R2
	BEQ	matched
	CMN	$1, R2                  // GuardSharedOwner (^uintptr(0))?
	BNE	next
	MOVD	224(R22), R2            // CONTEXT.X[27] cached shared memory base
	CMP	R2, R9
	BNE	next
matched:
	MOVD	R21, R1
	SUB	R9, R1
	MOVD	-288(R9), R2
	CMP	R2, R1
	BHS	outofbounds

	AND	$-65536, R1
	ADD	R9, R1                  // allocation-aligned page
	MOVD	256(R22), R2            // saved SP
	SUB	$928, R2                // 16B header + 912B ARM64_NT_CONTEXT (16B aligned)
	MOVD	R1, 0(R2)               // page to commit
	MOVD	R22, R3                 // src = CONTEXT
	ADD	$16, R2, R4             // dst = &savedContext
	MOVD	$57, R5                 // 57 * 16 = 912 bytes
copyctx:
	LDP.P	16(R3), (R6, R7)
	STP.P	(R6, R7), 16(R4)
	SUB	$1, R5
	CBNZ	R5, copyctx
	// Clear CONTEXT_DEBUG_REGISTERS (0x8) so RtlRestoreContext restores
	// integer, control, and FP/SIMD state cleanly without touching debug regs.
	MOVWU	16(R2), R1
	AND	$-9, R1
	MOVW	R1, 16(R2)
	MOVD	R2, 256(R22)
	MOVD	$·guardCommitPage(SB), R1
	MOVD	R1, 264(R22)
	B	continued
outofbounds:
	MOVW	$3, R2
settrap:
	MOVD	216(R22), R1            // active primary linMem
	MOVD	-104(R1), R3
	CBZ	R3, search
	MOVW	R2, (R3)
	MOVD	R1, 80(R22)             // CONTEXT.X[9] for landing pad
	MOVD	·guardTrapExitHandlerJumpPC(SB), R1
	MOVD	R1, 264(R22)            // CONTEXT.Pc
continued:
	MOVD	$-1, R0
	B	done
next:
	ADD	$32, R23
	SUB	$1, R24
	CBNZ	R24, scan

	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require CONTEXT.X[19] (+160, gcCageBaseReg) == cageBase and CONTEXT.X[26] (+216) != 0.
	MOVD	$·gcGuardRegionsOverflow(SB), R4
	MOVD	$·gcGuardRegions(SB), R23
	MOVD	$256, R24
gcscan:
	LDAR	(R23), R1
	CBZ	R1, gcnext
	SUB	R1, R21, R2
	CMP	$65536, R2
	BHS	gcnext
	MOVD	160(R22), R2            // CONTEXT.X[19] (gcCageBaseReg)
	CMP	R1, R2
	BNE	gcnext
	MOVD	216(R22), R1            // CONTEXT.X[26] (primary linMem)
	CBZ	R1, search
	MOVW	$16, R2                 // TrapNullReference
	B	settrap
gcnext:
	ADD	$8, R23
	SUB	$1, R24
	CBNZ	R24, gcscan
	LDAR	(R4), R4                // next overflow *gcGuardSegment
	CBZ	R4, search
	ADD	$8, R4, R23             // &seg.entries[0]
	MOVD	$256, R24
	B	gcscan

search:
	MOVD	$0, R0
done:
	LDP	0(RSP), (R19, R20)
	LDP	16(RSP), (R21, R22)
	LDP	32(RSP), (R23, R24)
	LDP	48(RSP), (R29, R30)
	ADD	$64, RSP
	RET

// Entry SP points at {page, pad, saved ARM64_NT_CONTEXT}. Commit the 64 KiB
// page via VirtualAlloc, then tail-call RtlRestoreContext so every register
// (including X16, X17, X30, V0..V31, NZCV, SP, and faulting PC) is restored
// verbatim without clobbering any live guest register.
TEXT ·guardCommitPage(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	0(RSP), R0              // allocation-aligned page from VEH frame
	MOVD	$65536, R1
	MOVD	$0x1000, R2             // MEM_COMMIT
	MOVD	$4, R3                  // PAGE_READWRITE
	MOVD	·guardVirtualAllocPC(SB), R16
	BL	(R16)
	CBZ	R0, commitfailed
	ADD	$16, RSP, R0            // ContextRecord = &savedContext
	MOVD	$0, R1                  // ExceptionRecord = NULL
	MOVD	·guardRtlRestoreContextPC(SB), R16
	B	(R16)
commitfailed:
	MOVD	232(RSP), R26           // restore saved primary linMem (16 + CONTEXT.X[26])
	MOVD	-104(R26), R1
	CBZ	R1, commitsearch
	MOVW	$4, R2                  // TrapLinMemCouldNotExtend
	MOVW	R2, (R1)
	MOVD	R26, R9                 // landing pad requires primary linMem in X9
	B	·nativeTrapExitHandlerJump(SB)
commitsearch:
	BRK	$0

TEXT ·addrGuardExceptionHandler(SB), NOSPLIT, $0-8
	MOVD	$·guardExceptionHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET

TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	-24(R9), R10
	MOVD	R10, RSP
	MOVD	-32(R9), R10
	B	(R10)

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	MOVD	$·nativeTrapExitHandlerJump(SB), R0
	MOVD	R0, ret+0(FP)
	RET
