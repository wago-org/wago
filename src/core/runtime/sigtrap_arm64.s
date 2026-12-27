// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && arm64 && wago_guardpage

#include "textflag.h"

// Linux arm64 ucontext offsets used below:
//   siginfo.si_addr = +16
//   ucontext.uc_mcontext = +176
//   sigcontext.regs[26] = uc_mcontext + 8 + 26*8 = +392
//   sigcontext.pc = uc_mcontext + 8 + 31*8 + 8 = +440
// guardRegion is {start@0, end@8, linMem@16, ownerLinMem@24}, 32 bytes.
TEXT ·guardSigHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	R2, R15                 // preserve *ucontext across mprotect arguments
	MOVD	16(R1), R8              // R8 = siginfo->si_addr (fault address)

	// Fast check for full-context continuation resume trigger page.
	MOVD	·resumeTriggerPage(SB), R9
	CBZ	R9, normalGuard
	CMP	R9, R8
	BEQ	handleResumeFull

normalGuard:
	MOVD	$·guardRegions(SB), R10 // R10 = &guardRegions[0]
	MOVD	$256, R11               // R11 = slots left (maxGuardRegions)
	MOVD	$·guardRegionsOverflow(SB), R6
scan:
	LDAR	(R10), R9               // acquire region.start publication
	CBZ	R9, next                // free slot
	CMP	R9, R8
	BLO	next                    // addr < start
	MOVD	8(R10), R9              // region.end
	CMP	R9, R8
	BHS	next                    // addr >= end

	MOVD	16(R10), R9             // region.linMem (fault-address base)
	MOVD	24(R10), R14            // region.ownerLinMem (active primary)
	CBZ	R14, next
	MOVD	392(R15), R26           // saved X26 (arm64 primary linMem)
	CBZ	R26, next
	CMP	R14, R26
	BEQ	matched
	CMN	$1, R14                 // GuardSharedOwner (^uintptr(0))?
	BNE	next
	MOVD	400(R15), R14           // saved X27 (cached shared memory base)
	CMP	R14, R9
	BNE	next
matched:

	// off and curBytes belong to the faulting reservation, while X26 remains
	// the active primary linMem used for trap/unwind state.
	MOVD	R8, R12
	SUB	R9, R12                 // R12 = off (fault - region.linMem)
	MOVD	-288(R9), R13           // R13 = authoritative region curBytes (u64)
	CMP	R13, R12
	BHS	dotrap                  // curBytes <= off -> out of range -> trap

	// Check hardware dirty-page tracking: if [region.linMem - 240] != 0 and
	// off < [region.linMem - 248], record dirty host page bit and upgrade
	// only that single host page to PROT_READ|PROT_WRITE.
	MOVD	-240(R9), R10           // dirtyBitmapPtr
	CBZ	R10, lazyCommit64K
	MOVD	-248(R9), R13           // dirtyTrackedBytes
	CMP	R13, R12
	BHS	lazyCommit64K
	MOVD	-256(R9), R14           // dirtyPageShift
	LSR	R14, R12, R13           // pageIdx = off >> pageShift
	LSR	$6, R13, R6             // wordIdx = pageIdx >> 6
	LSL	$3, R6, R6
	ADD	R6, R10, R10            // &bitmap[wordIdx]
	AND	$63, R13, R6
	MOVD	$1, R11
	LSL	R6, R11, R11            // bitMask
dirtyBitLoop:
	LDAXR	(R10), R6
	ORR	R11, R6
	STLXR	R6, (R10), R0
	CBNZ	R0, dirtyBitLoop
	LSL	R14, R13, R0            // pageOff
	ADD	R9, R0                  // pageAddr
	MOVD	$1, R1
	LSL	R14, R1, R1             // pageSize
	MOVD	$3, R2                  // PROT_READ|PROT_WRITE
	MOVD	$226, R8                // SYS_mprotect
	SVC
	CMP	$0, R0
	BGE	resume
	MOVW	$4, R13                 // TrapLinMemCouldNotExtend
	B	settrap

lazyCommit64K:
	// Commit the complete wasm page. Align the reservation-relative offset so
	// a merely host-page-aligned linMem cannot move the mprotect range backward.
	MOVD	R12, R0
	AND	$-65536, R0
	ADD	R9, R0
	MOVD	$65536, R1
	MOVD	$3, R2                  // PROT_READ|PROT_WRITE
	MOVD	$226, R8                // SYS_mprotect
	SVC
	CMP	$0, R0
	BGE	resume
	MOVW	$4, R13                 // TrapLinMemCouldNotExtend
	B	settrap
resume:
	RET                             // -> kernel signal return: retry access

dotrap:
	MOVW	$3, R13                 // TrapLinMemOutOfBounds
settrap:
	MOVD	-104(R26), R12          // R12 = trap cell pointer
	MOVW	R13, (R12)
	MOVD	R26, 256(R15)           // saved X9 = linMem for the landing pad
	MOVD	·guardTrapExitHandlerJumpPC(SB), R9
	MOVD	R9, 440(R15)            // saved PC = nativeTrapExitHandlerJump
	RET                             // -> kernel signal return -> nativeTrapExitHandlerJump

next:
	ADD	$32, R10
	SUB	$1, R11
	CBNZ	R11, scan
	LDAR	(R6), R6
	CBZ	R6, checkGCGuard
	ADD	$8, R6, R10
	MOVD	$256, R11
	B	scan

checkGCGuard:
	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Linux arm64 sigcontext.regs[19] = 176 + 8 + 19*8 = +336.
	MOVD	$·gcGuardRegions(SB), R10
	MOVD	$256, R11
	MOVD	$·gcGuardRegionsOverflow(SB), R6
gcscan:
	LDAR	(R10), R9               // acquire cageBase publication
	CBZ	R9, gcnext
	SUB	R9, R8, R12             // R12 = faultAddr - cageBase
	CMP	$65536, R12
	BHS	gcnext
	MOVD	336(R15), R13           // saved X19 (gcCageBaseReg)
	CMP	R9, R13
	BNE	gcnext
	MOVD	392(R15), R26           // saved X26 (primary linMem)
	CBZ	R26, gcchain
	MOVD	-104(R26), R12          // basedata trap-cell pointer
	CBZ	R12, gcchain
	MOVW	$16, R13                // TrapNullReference
	B	settrap
gcnext:
	ADD	$8, R10
	SUB	$1, R11
	CBNZ	R11, gcscan
	LDAR	(R6), R6
	CBZ	R6, gcchain
	ADD	$8, R6, R10
	MOVD	$256, R11
	B	gcscan
gcchain:
	CMPW	$7, R0                  // SIGBUS=7, SIGSEGV=11 on Linux
	BEQ	chainbus
	MOVD	·guardOldSEGVHandler(SB), R9
	B	(R9)
chainbus:
	MOVD	·guardOldBUSHandler(SB), R9
	B	(R9)

handleResumeFull:
	MOVD	440(R15), R9            // sigcontext.pc
	MOVD	·resumeTriggerPC(SB), R10
	CMP	R10, R9
	BNE	normalGuard
	MOVD	272(R15), R11           // sigcontext.regs[11] = *nativeActivation
	CBZ	R11, normalGuard

	// Copy X0..X27 (28 qwords = 14 pairs) from act+64 to sigcontext.regs[0..27] (+184).
	ADD	$64, R11, R9
	ADD	$184, R15, R10
	MOVD	$14, R12
resumeCopyGPR:
	LDP.P	16(R9), (R13, R14)
	STP.P	(R13, R14), 16(R10)
	SUB	$1, R12
	CBNZ	R12, resumeCopyGPR

	// Skip X28 (sigcontext.regs[28] at +408) to preserve current Go g.
	// Copy FP (X29), LR (X30), SP, PC.
	LDP	296(R11), (R13, R14)
	STP	(R13, R14), 416(R15)
	LDP	312(R11), (R13, R14)
	STP	(R13, R14), 432(R15)

	// Copy CPSR (u32 -> u64 pstate at +448).
	MOVWU	328(R11), R13
	MOVD	R13, 448(R15)

	// Walk sigcontext.__reserved (+464) to locate fpsimd_context (magic 0x46508001).
	ADD	$464, R15, R9
	MOVD	$0x46508001, R14
resumeFindFPSIMD:
	MOVWU	0(R9), R12              // ctx.magic
	CBZ	R12, resumePublish
	MOVWU	4(R9), R13              // ctx.size
	CBZ	R13, resumePublish
	CMPW	R14, R12
	BEQ	resumeFoundFPSIMD
	ADD	R13, R9
	B	resumeFindFPSIMD

resumeFoundFPSIMD:
	MOVWU	332(R11), R13           // act.cont.FPSR
	MOVW	R13, 8(R9)
	MOVWU	336(R11), R13           // act.cont.FPCR
	MOVW	R13, 12(R9)
	ADD	$352, R11, R10          // act.cont.V
	ADD	$16, R9, R9             // fpsimd_context.vregs
	MOVD	$32, R12
resumeCopyVec:
	LDP.P	16(R10), (R13, R14)
	STP.P	(R13, R14), 16(R9)
	SUB	$1, R12
	CBNZ	R12, resumeCopyVec

resumePublish:
	MOVW	$1, R13
	ADD	$32, R11, R10
	STLRW	R13, (R10)
	RET

// nativeTrapExitHandlerJump is the arm64/WARP landing pad. The signal handler
// places the faulting linMem in saved X9 before sigreturn; do not depend on the
// platform signal trampoline preserving native code's pinned X26 when replacing
// the PC. [X9-24] is enterNative's save-area SP and [X9-32] its continuation.
TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	-24(R9), R10
	MOVD	R10, RSP
	MOVD	-32(R9), R10
	B	(R10)

TEXT ·addrGuardSigHandler(SB), NOSPLIT, $0-8
	MOVD	$·guardSigHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	MOVD	$·nativeTrapExitHandlerJump(SB), R0
	MOVD	R0, ret+0(FP)
	RET
