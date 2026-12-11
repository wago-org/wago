// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && (wago_guardpage || !wago_target_tinygo)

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
	MOVD	$·guardRegions(SB), R10 // R10 = &guardRegions[0]
	MOVD	$256, R11               // R11 = slots remaining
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
	MOVD	224(R14), R26           // saved X26 (primary linMem)
	MOVD	24(R10), R12            // region.ownerLinMem
	CMP	R12, R26
	BNE	next                    // not this reservation's wasm fault

	// Bounds belong to the faulting reservation; X26 remains the active primary
	// linMem used for trap/unwind state.
	MOVD	R8, R12
	SUB	R9, R12                 // R12 = fault - region.linMem
	MOVD	-288(R9), R13           // authoritative region logical byte size
	CMP	R13, R12
	BHS	outofbounds             // curBytes <= off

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
	MOVD	-104(R26), R12          // basedata trap-cell pointer
	CBZ	R12, chain               // no active guarded call: not ours
	MOVW	R13, (R12)
	MOVD	R26, 88(R14)            // saved X9 = linMem for the landing pad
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

	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require saved X19 (gcCageBaseReg) == cageBase and active linMem in X26.
	MOVD	$·gcGuardRegions(SB), R10
	MOVD	$256, R11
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
	MOVD	224(R14), R26           // saved X26 (primary linMem)
	CBZ	R26, chain
	MOVW	$16, R13                // TrapNullReference
	B	settrap
gcnext:
	ADD	$8, R10
	SUB	$1, R11
	CBNZ	R11, gcscan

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
