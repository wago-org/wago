// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage

#include "textflag.h"

TEXT ·libcSigactionTrampoline(SB), NOSPLIT, $0-0
	JMP	libc_sigaction(SB)

TEXT ·addrLibcSigactionTrampoline(SB), NOSPLIT, $0-8
	MOVD	$·libcSigactionTrampoline(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// Darwin arm64 SA_SIGINFO handler: R0=signo, R1=*siginfo, R2=*ucontext.
// SDK-verified offsets:
//   siginfo.si_addr       = +24
//   ucontext.uc_mcontext  = +48
//   mcontext64.ss.x[26]   = +224
//   mcontext64.ss.pc      = +272
//   mcontext64.ss.flags   = +284
// guardRegion is {start@0, end@8, linMem@16, ownerLinMem@24}, 32 bytes.
TEXT ·guardSigHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	R0, R3                  // preserve signal arguments for chaining
	MOVD	R1, R4
	MOVD	R2, R5
	MOVD	24(R1), R8              // R8 = fault address

	// Fast check for full-context continuation resume trigger page.
	MOVD	·resumeTriggerPage(SB), R9
	CBZ	R9, normalGuard
	CMP	R9, R8
	BEQ	handleResumeFull

normalGuard:
	MOVD	$·guardRegions(SB), R10 // R10 = &guardRegions[0]
	MOVD	$256, R11               // R11 = slots remaining
	MOVD	$·guardRegionsOverflow(SB), R6
scan:
	LDAR	(R10), R9               // acquire region.start publication
	CBZ	R9, next
	CMP	R9, R8
	BLO	next                    // addr < start
	MOVD	8(R10), R9              // region.end
	CMP	R9, R8
	BHS	next                    // addr >= end

	MOVD	16(R10), R9             // region.linMem (fault-address base)
	MOVD	48(R2), R14             // ucontext.uc_mcontext
	MOVD	224(R14), R17           // saved X26 (primary linMem) — use caller-saved R17 to preserve callee-saved X26
	CBZ	R17, next
	MOVD	24(R10), R12            // region.ownerLinMem
	CBZ	R12, next
	CMP	R12, R17
	BEQ	matched
	CMN	$1, R12                 // GuardSharedOwner (^uintptr(0))?
	BNE	next
	MOVD	232(R14), R12           // saved X27 (cached shared memory base)
	CMP	R12, R9
	BNE	next
matched:

	// Bounds belong to the faulting reservation; X26 remains the active primary
	// linMem used for trap/unwind state.
	MOVD	R8, R12
	SUB	R9, R12                 // R12 = fault - region.linMem
	MOVD	-288(R9), R13           // authoritative region logical byte size
	CMP	R13, R12
	BHS	outofbounds             // curBytes <= off

	// Check hardware dirty-page tracking: if [region.linMem - 240] != 0 and
	// off < [region.linMem - 248], record the dirty host page bit and upgrade
	// only that single host page to PROT_READ|PROT_WRITE.
	MOVD	-240(R9), R10           // dirtyBitmapPtr
	CBZ	R10, lazyCommit64K
	MOVD	-248(R9), R13           // dirtyTrackedBytes
	CMP	R13, R12
	BHS	lazyCommit64K
	MOVD	-256(R9), R7            // dirtyPageShift (e.g. 14 for 16 KiB); keep R14 = uc_mcontext intact
	LSR	R7, R12, R13            // pageIdx = off >> pageShift
	LSR	$6, R13, R15            // wordIdx = pageIdx >> 6
	LSL	$3, R15, R15
	ADD	R15, R10, R10           // &bitmap[wordIdx]
	AND	$63, R13, R15
	MOVD	$1, R6
	LSL	R15, R6, R6             // bitMask = 1 << (pageIdx & 63)
dirtyBitLoop:
	LDAXR	(R10), R15
	ORR	R6, R15
	STLXR	R15, (R10), R11
	CBNZ	R11, dirtyBitLoop
	// Upgrade single host page to PROT_READ|PROT_WRITE.
	LSL	R7, R13, R0             // pageOff = pageIdx << pageShift
	ADD	R9, R0                  // pageAddr = region.linMem + pageOff
	MOVD	$1, R1
	LSL	R7, R1, R1              // pageSize = 1 << pageShift
	MOVD	$3, R2                  // PROT_READ|PROT_WRITE
	MOVD	$74, R16                // SYS_mprotect
	SVC	$0x80
	BCC	resume
	MOVW	$4, R13                 // TrapLinMemCouldNotExtend
	B	settrap

lazyCommit64K:
	// Grown-but-uncommitted page. Commit the containing 64 KiB wasm page and
	// return through libSystem's signal trampoline so the access is retried.
	// Align the reservation-relative offset because linMem is only host-page aligned.
	MOVD	R12, R0
	AND	$-65536, R0
	ADD	R9, R0
	MOVD	$65536, R1
	MOVD	$3, R2                  // PROT_READ|PROT_WRITE
	MOVD	$74, R16                // SYS_mprotect
	SVC	$0x80
	BCC	resume
	MOVW	$4, R13                 // TrapLinMemCouldNotExtend
	B	settrap
resume:
	RET

outofbounds:
	MOVW	$3, R13                 // TrapLinMemOutOfBounds
settrap:
	MOVD	-104(R17), R12          // basedata trap-cell pointer
	CBZ	R12, chain               // no active guarded call: not ours
	MOVW	R13, (R12)
	MOVD	R17, 88(R14)            // saved X9 = linMem for the landing pad
	MOVD	·guardTrapExitHandlerJumpPC(SB), R9
	MOVD	R9, 272(R14)            // saved PC = native trap-exit landing pad
	MOVWU	284(R14), R9
	ORR	$1, R9                  // NO_PTRAUTH for replacement PC
	MOVW	R9, 284(R14)
	RET

next:
	ADD	$32, R10
	SUB	$1, R11
	CBNZ	R11, scan
	LDAR	(R6), R6                // acquire next overflow *guardRegionSegment
	CBZ	R6, checkGCGuard
	ADD	$8, R6, R10             // &seg.entries[0]
	MOVD	$256, R11
	B	scan

checkGCGuard:
	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require saved X19 (gcCageBaseReg) == cageBase and active linMem in X26.
	MOVD	$·gcGuardRegions(SB), R10
	MOVD	$256, R11
	MOVD	$·gcGuardRegionsOverflow(SB), R6
gcscan:
	LDAR	(R10), R9               // acquire cageBase publication
	CBZ	R9, gcnext
	SUB	R9, R8, R12             // R12 = faultAddr - cageBase
	CMP	$65536, R12
	BHS	gcnext                  // outside [0, 64 KiB) null guard page
	MOVD	48(R2), R14             // ucontext.uc_mcontext
	MOVD	168(R14), R13           // saved X19 (gcCageBaseReg: 16 + 19*8)
	CMP	R9, R13
	BNE	gcnext                  // not Wasm JIT executing against this cage
	MOVD	224(R14), R17           // saved X26 (primary linMem)
	CBZ	R17, chain
	MOVW	$16, R13                // TrapNullReference
	B	settrap
gcnext:
	ADD	$8, R10
	SUB	$1, R11
	CBNZ	R11, gcscan
	LDAR	(R6), R6                // acquire next overflow *gcGuardSegment
	CBZ	R6, chain
	ADD	$8, R6, R10             // &seg.entries[0]
	MOVD	$256, R11
	B	gcscan

handleResumeFull:
	MOVD	48(R2), R14             // ucontext.uc_mcontext
	MOVD	272(R14), R9            // saved PC
	AND	$0x0000ffffffffffff, R9
	MOVD	·resumeTriggerPC(SB), R10
	CMP	R10, R9
	BNE	normalGuard
	MOVD	104(R14), R11           // saved X11 = *nativeActivation
	CBZ	R11, normalGuard

	// Copy X0..X27 (28 qwords = 14 pairs) from act.cont.X[0] (+64) to mcontext.ss.x[0] (+16).
	ADD	$64, R11, R9
	ADD	$16, R14, R10
	MOVD	$14, R12
resumeCopyGPR:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, resumeCopyGPR

	// Skip X28 (mcontext.ss.x[28] at +240) so current Go g is preserved.
	// Copy FP (X29), LR (X30), SP, PC.
	LDP	296(R11), (R13, R15)
	STP	(R13, R15), 248(R14)
	LDP	312(R11), (R13, R15)
	STP	(R13, R15), 264(R14)

	// Copy CPSR and set NO_PTRAUTH flag for restored PC.
	MOVWU	328(R11), R13
	MOVW	R13, 280(R14)
	MOVWU	284(R14), R13
	ORR	$1, R13
	MOVW	R13, 284(R14)

	// Copy V0..V31 (512 bytes = 32 pairs) from act.cont.V (+352) to mcontext.ns.v (+288).
	ADD	$352, R11, R9
	ADD	$288, R14, R10
	MOVD	$32, R12
resumeCopyVec:
	LDP.P	16(R9), (R13, R15)
	STP.P	(R13, R15), 16(R10)
	SUB	$1, R12
	CBNZ	R12, resumeCopyVec

	// Copy FPSR (+332 -> +800) and FPCR (+336 -> +804).
	MOVWU	332(R11), R13
	MOVW	R13, 800(R14)
	MOVWU	336(R11), R13
	MOVW	R13, 804(R14)

	// Publish act.state = actStateNative (1) before returning into guest code.
	MOVW	$1, R13
	ADD	$32, R11, R10
	STLRW	R13, (R10)
	RET

chain:
	// SIGBUS is 10 and SIGSEGV is 11 on Darwin. Preserve R0/R1/R2 so the old
	// SA_SIGINFO handler receives the original signal arguments.
	MOVD	R3, R0
	MOVD	R4, R1
	MOVD	R5, R2
	CMPW	$10, R0
	BEQ	chainbus
	MOVD	·guardOldSEGVHandler(SB), R9
	B	(R9)
chainbus:
	MOVD	·guardOldBUSHandler(SB), R9
	B	(R9)

TEXT ·addrGuardSigHandler(SB), NOSPLIT, $0-8
	MOVD	$·guardSigHandler(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// nativeTrapExitHandlerJump restores the foreign-stack save-area pointer and
// branches to enterNative's continuation. The handler passes linMem explicitly
// in saved X9 so replacement-PC return does not depend on X26 preservation.
TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	-24(R9), R10
	MOVD	R10, RSP
	MOVD	-32(R9), R10
	B	(R10)

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	MOVD	$·nativeTrapExitHandlerJump(SB), R0
	MOVD	R0, ret+0(FP)
	RET
