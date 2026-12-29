// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && !tinygo && (wago_guardpage || (!wago_target_tinygo && !wago_no_guardpage))

#include "textflag.h"

// guardSigHandler is a SA_SIGINFO signal handler (C ABI: DI=signo, SI=*siginfo,
// DX=*ucontext). Pure asm, no Go calls, no g use — runs on the signal alt-stack.
// It derives everything per-fault (no per-call shared state): scan the live
// reservation table for one containing the fault address, confirm the faulting
// frame's pinned linMem owns that reservation, then record a wasm out-of-bounds trap
// in the frame's *trap and redirect the saved RIP to the matching native trap
// exit. Anything else chains to Go's saved handler.
//
// Linux amd64 ucontext: uc_mcontext.gregs at +40; REG_RBP=10 -> +120,
// REG_RBX=11 -> +128, REG_RSP=15 -> +160, REG_RIP=16 -> +168. guardRegion is
// {start@0, end@8, linMem@16, ownerLinMem@24}, 32 bytes.
TEXT ·guardSigHandler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	DX, R12                 // preserve *ucontext across mprotect arguments
	MOVQ	16(SI), R8              // R8 = siginfo->si_addr (fault address)

	// Fast check for full-context continuation resume trigger page.
	MOVQ	·resumeTriggerPage(SB), R9
	TESTQ	R9, R9
	JZ	normalGuard
	CMPQ	R8, R9
	JE	handleResumeFull

normalGuard:
	LEAQ	·guardRegions(SB), R10  // R10 = &guardRegions[0]
	MOVQ	$256, R11               // R11 = slots left (maxGuardRegions)
	LEAQ	·guardRegionsOverflow(SB), CX
scan:
	MOVQ	0(R10), R9              // region.start
	TESTQ	R9, R9
	JZ	next                    // free slot
	CMPQ	R8, R9
	JCS	next                    // addr < start
	MOVQ	8(R10), R9              // region.end
	CMPQ	R8, R9
	JCC	next                    // addr >= end

	// addr is inside this reservation. The x64 ABI pins linMem in RBX and keeps
	// the trap cell pointer at [linMem-TrapCellPtrOffset]. A mismatched RBX chains
	// without dereferencing arbitrary frame memory.
	MOVQ	16(R10), R9             // region.linMem (fault-address base)
	MOVQ	24(R10), R13            // region.ownerLinMem (active primary)
	TESTQ	R13, R13
	JZ	next
	MOVQ	128(R12), AX            // AX = saved RBX (x64 primary linMem)
	TESTQ	AX, AX
	JZ	next
	CMPQ	AX, R13
	JE	matched
	CMPQ	R13, $-1                // GuardSharedOwner (^uintptr(0))?
	JNE	next
	CMPQ	96(R12), R9             // saved R15 (REG_R15=7 -> +96) == region.linMem
	JNE	next
matched:
	MOVQ	AX, CX                  // CX = linMem
	// Fault is in this reservation's wasm memory. Lazily commit a grown-but-
	// uncommitted page (off < current logical size), else trap a genuinely
	// out-of-range access. R9 is the faulting memory base; CX is the active
	// primary linMem used for trap/unwind state.
	MOVQ	R8, AX
	SUBQ	R9, AX                  // AX = off (fault - region.linMem)
	MOVQ	-288(R9), R13           // R13 = authoritative region curBytes (u64)
	CMPQ	R13, AX
	JLS	dotrap                  // curBytes <= off -> out of range -> trap
	// Check hardware dirty-page tracking: if [region.linMem - 240] != 0 and
	// off < [region.linMem - 248], set the dirty host page bit atomically and
	// upgrade only that single host page to PROT_READ|PROT_WRITE.
	MOVQ	-240(R9), R11           // dirtyBitmapPtr
	TESTQ	R11, R11
	JZ	lazyCommit64K
	CMPQ	AX, -248(R9)            // off < dirtyTrackedBytes
	JAE	lazyCommit64K
	MOVQ	CX, R10                 // SYSCALL clobbers CX; retain primary linMem
	MOVQ	-256(R9), CX            // CX = dirtyPageShift (e.g. 12 for 4 KiB)
	MOVQ	AX, R13
	SHRQ	CL, R13                 // R13 = pageIdx = off >> pageShift
	LOCK
	BTSQ	R13, (R11)              // atomically set bit pageIdx in dirtyBitmap
	SHLQ	CL, R13                 // R13 = pageOff = pageIdx << pageShift
	LEAQ	(R9)(R13*1), DI         // pageAddr
	MOVQ	$1, SI
	SHLQ	CL, SI                  // pageSize = 1 << pageShift
	MOVQ	$3, DX                  // PROT_READ|PROT_WRITE
	MOVQ	$10, AX                 // SYS_mprotect
	SYSCALL
	TESTQ	AX, AX
	JGE	resume
	MOVQ	R10, CX
	MOVL	$4, R13                 // TrapLinMemCouldNotExtend
	JMP	settrap

lazyCommit64K:
	// Commit the complete 64 KiB wasm page containing the fault. Align the
	// reservation-relative offset, not the absolute address: mmap guarantees
	// linMem is host-page aligned but not necessarily 64-KiB aligned.
	MOVQ	CX, R10                 // SYSCALL clobbers CX; retain primary linMem
	ANDQ	$-65536, AX             // wasm-page-aligned offset from region.linMem
	LEAQ	(R9)(AX*1), DI
	MOVQ	$65536, SI
	MOVQ	$3, DX                  // PROT_READ|PROT_WRITE
	MOVQ	$10, AX                 // SYS_mprotect
	SYSCALL
	TESTQ	AX, AX
	JGE	resume
	MOVQ	R10, CX                 // restore primary linMem for trap publication
	MOVL	$4, R13                 // TrapLinMemCouldNotExtend
	JMP	settrap
resume:
	RET                             // -> restorer -> rt_sigreturn: retry (now committed)
dotrap:
	MOVL	$3, R13                 // TrapLinMemOutOfBounds
settrap:
	// Record the selected wasm trap and redirect RIP.
	// The trap cell moved off the stack into basedata: [linMem-TrapCellPtrOffset]
	// holds the trap-cell POINTER (CX is still linMem here) and the code is written
	// through it, exactly as emitTrap does. (It was [RSP+0] under the pre-basedata
	// ABI.) TrapCellPtrOffset is asserted == 104 in sigtrap_linux_amd64.go.
	MOVQ	-104(CX), CX            // CX = trap cell pointer = [linMem - 104]
	MOVL	R13, (CX)
	MOVQ	·guardTrapExitHandlerJumpPC(SB), R9
	MOVQ	R9, 168(R12)            // saved RIP = nativeTrapExitHandlerJump
	RET                             // -> restorer -> rt_sigreturn -> nativeTrapExit
next:
	ADDQ	$32, R10                // sizeof(guardRegion)
	DECQ	R11
	JNZ	scan
	MOVQ	0(CX), CX               // next overflow *guardRegionSegment
	TESTQ	CX, CX
	JZ	checkGCGuard
	LEAQ	8(CX), R10              // &seg.entries[0]
	MOVQ	$256, R11
	JMP	scan

checkGCGuard:
	// Check v6 WasmGC 64 KiB null guard page: [cageBase, cageBase + 65536).
	// Require saved R12 (gcCageBaseReg, +72 in Linux ucontext) == cageBase
	// and active linMem in saved RBX (+128).
	LEAQ	·gcGuardRegions(SB), R10
	MOVQ	$256, R11
	LEAQ	·gcGuardRegionsOverflow(SB), CX
gcscan:
	MOVQ	0(R10), R9              // cageBase
	TESTQ	R9, R9
	JZ	gcnext
	MOVQ	R8, AX
	SUBQ	R9, AX                  // AX = faultAddr - cageBase
	CMPQ	AX, $65536
	JAE	gcnext                  // outside [0, 64 KiB) null guard page
	MOVQ	72(R12), AX             // saved R12 (gcCageBaseReg)
	CMPQ	AX, R9
	JNE	gcnext                  // not Wasm JIT executing against this cage
	MOVQ	128(R12), CX            // saved RBX (primary linMem)
	TESTQ	CX, CX
	JZ	gcchain
	MOVQ	-104(CX), AX            // basedata trap-cell pointer
	TESTQ	AX, AX
	JZ	gcchain
	MOVL	$16, R13                // TrapNullReference
	JMP	settrap
gcnext:
	ADDQ	$8, R10
	DECQ	R11
	JNZ	gcscan
	MOVQ	0(CX), CX               // next overflow *gcGuardSegment
	TESTQ	CX, CX
	JZ	gcchain
	LEAQ	8(CX), R10              // &seg.entries[0]
	MOVQ	$256, R11
	JMP	gcscan
gcchain:
	CMPL	DI, $7                  // SIGBUS=7, SIGSEGV=11 on Linux
	JE	chainbus
	MOVQ	·guardOldSEGVHandler(SB), AX
	JMP	AX
chainbus:
	MOVQ	·guardOldBUSHandler(SB), AX
	JMP	AX

handleResumeFull:
	MOVQ	168(R12), R9            // saved RIP
	CMPQ	R9, ·resumeTriggerPC(SB)
	JNE	normalGuard
	MOVQ	64(R12), R11            // saved R11 = *nativeActivation
	TESTQ	R11, R11
	JZ	normalGuard

	// Copy GRegs[0..17] (18 qwords = 144 bytes) from act+64 to ucontext+40.
	LEAQ	64(R11), R9
	LEAQ	40(R12), R10
	MOVQ	$18, CX
resumeCopyGPR:
	MOVQ	0(R9), AX
	MOVQ	AX, 0(R10)
	ADDQ	$8, R9
	ADDQ	$8, R10
	DECQ	CX
	JNZ	resumeCopyGPR

	// Restore FP/SIMD state if ucontext.uc_mcontext.fpregs (+224) is present.
	MOVQ	224(R12), R9
	TESTQ	R9, R9
	JZ	resumePublish
	MOVL	208(R11), AX            // act.cont.MXCSR (64 + 144)
	MOVL	AX, 24(R9)              // fpstate.mxcsr
	LEAQ	224(R11), R10           // act.cont.XMM (64 + 160)
	LEAQ	160(R9), R8             // fpstate._xmm
	MOVQ	$32, CX
resumeCopyXMM:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	resumeCopyXMM

	// Mark SSE state present in XSAVE header if present so XRSTOR does not
	// reset XMM0..XMM15 to zero when the trigger frame had clean SSE state.
	CMPL	464(R9), $0x46505853    // FP_XSTATE_MAGIC1
	JNE	resumePublish
	ORQ	$2, 512(R9)             // xstate_hdr.xfeatures |= XFEATURE_MASK_SSE

	// Restore upper YMM halves if captured.
	CMPL	212(R11), $0            // act.cont.HasYMM (64 + 148)
	JE	resumePublish
	ORQ	$4, 512(R9)             // xstate_hdr.xfeatures |= XFEATURE_MASK_YMM
	LEAQ	480(R11), R10           // act.cont.YMMH (64 + 416)
	LEAQ	576(R9), R8             // xstate.ymmh
	MOVQ	$32, CX
resumeCopyYMMH:
	MOVQ	0(R10), AX
	MOVQ	AX, 0(R8)
	ADDQ	$8, R10
	ADDQ	$8, R8
	DECQ	CX
	JNZ	resumeCopyYMMH

resumePublish:
	// Publish act.state = actStateNative (1) before returning into guest code.
	MOVL	$1, 32(R11)
	RET

// guardSigRestorer invokes rt_sigreturn (syscall 15) to restore the (rewritten)
// signal context. Referenced as sa_restorer with SA_RESTORER.
TEXT ·guardSigRestorer(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	$15, AX
	SYSCALL

// nativeTrapExitHandlerJump is the x64/WARP landing pad. RBX is still the
// faulting frame's linMem after sigreturn; [RBX-24] is the trampoline-recorded
// re-entry SP. Restoring it and RETing jumps straight back to enterNative.
TEXT ·nativeTrapExitHandlerJump(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	-24(BX), SP
	RET

TEXT ·addrGuardSigHandler(SB), NOSPLIT, $0-8
	LEAQ	·guardSigHandler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

TEXT ·addrGuardSigRestorer(SB), NOSPLIT, $0-8
	LEAQ	·guardSigRestorer(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

TEXT ·addrNativeTrapExitHandlerJump(SB), NOSPLIT, $0-8
	LEAQ	·nativeTrapExitHandlerJump(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
