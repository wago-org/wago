// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && !tinygo && !wago_target_tinygo && !wago_standalone_no_plugins && !wago_no_guardpage

package runtime

import (
	"fmt"
	"os"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

// Activation lifecycle states (shared between Go and signal-handler assembly).
const (
	actStateIdle     uint32 = 0
	actStateNative   uint32 = 1
	actStateYielding uint32 = 2
	actStateYielded  uint32 = 3
	actStateResuming uint32 = 4
	actStateTerminal uint32 = 5
)

// engineActivationReserveBytes is reserved at the top of Engine.stack on
// Darwin ARM64 to store the Engine's durable nativeActivation off-heap on the
// same page as the foreign-stack save area (zero Engine size growth, zero Go
// heap allocations, zero extra RSS pages).
const engineActivationReserveBytes = 1024

// NativeContinuation holds the complete architectural state of an interrupted
// ARM64 guest instruction so execution can be resumed bit-identically.
//
// Offsets are hardcoded in sigtrap_darwin_arm64.s and sigurg_darwin_arm64.s;
// compile-time assertions below enforce exact layout agreement.
type NativeContinuation struct {
	X    [31]uint64    // offset 0..247:   X0..X28, FP (X29), LR (X30)
	SP   uint64        // offset 248..255: guest SP
	PC   uint64        // offset 256..263: interrupted guest PC
	CPSR uint32        // offset 264..267: NZCV + processor status
	FPSR uint32        // offset 268..271: FP status register
	FPCR uint32        // offset 272..275: FP control register
	_pad [3]uint32     // offset 276..287: pad to 16-byte alignment for V
	V    [32][2]uint64 // offset 288..799: V0..V31 (32 x 128-bit NEON regs)
}

// nativeActivation is the durable, Engine-owned record for a resumable native
// execution. Located off-heap at Engine.stackTop and registered once for the
// lifetime of the Engine; signal handlers authenticate it by checking that
// mcontext.ss.sp lies in [stackBase, foreignTop) and state == actStateNative.
type nativeActivation struct {
	stackBase  uintptr            // offset 0:  low bound of Engine's foreign stack
	foreignTop uintptr            // offset 8:  exclusive high bound (Engine.stackTop)
	trapPtr    uintptr            // offset 16: trap buffer pointer
	generation uint64             // offset 24: monotonic segment generation
	state      uint32             // offset 32: actState* (same-thread plain writes, CAS in handler)
	slotIdx    int32              // offset 36: registered slot index in activeNativeSlots (-1 if overflow)
	yieldCount uint64             // offset 40: number of yields captured
	_pad1      uint64             // offset 48
	linMem     uintptr            // offset 56: diagnostic / test linear-memory base
	cont       NativeContinuation // offset 64: 800-byte full machine context
}

// Compile-time layout assertions for assembly consumers.
const (
	_ = uint(unsafe.Offsetof(NativeContinuation{}.X) - 0)
	_ = uint(0 - unsafe.Offsetof(NativeContinuation{}.X))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.SP) - 248)
	_ = uint(248 - unsafe.Offsetof(NativeContinuation{}.SP))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.PC) - 256)
	_ = uint(256 - unsafe.Offsetof(NativeContinuation{}.PC))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.CPSR) - 264)
	_ = uint(264 - unsafe.Offsetof(NativeContinuation{}.CPSR))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.FPSR) - 268)
	_ = uint(268 - unsafe.Offsetof(NativeContinuation{}.FPSR))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.FPCR) - 272)
	_ = uint(272 - unsafe.Offsetof(NativeContinuation{}.FPCR))
	_ = uint(unsafe.Offsetof(NativeContinuation{}.V) - 288)
	_ = uint(288 - unsafe.Offsetof(NativeContinuation{}.V))
	_ = uint(unsafe.Sizeof(NativeContinuation{}) - 800)
	_ = uint(800 - unsafe.Sizeof(NativeContinuation{}))

	_ = uint(unsafe.Offsetof(nativeActivation{}.stackBase) - 0)
	_ = uint(0 - unsafe.Offsetof(nativeActivation{}.stackBase))
	_ = uint(unsafe.Offsetof(nativeActivation{}.foreignTop) - 8)
	_ = uint(8 - unsafe.Offsetof(nativeActivation{}.foreignTop))
	_ = uint(unsafe.Offsetof(nativeActivation{}.trapPtr) - 16)
	_ = uint(16 - unsafe.Offsetof(nativeActivation{}.trapPtr))
	_ = uint(unsafe.Offsetof(nativeActivation{}.generation) - 24)
	_ = uint(24 - unsafe.Offsetof(nativeActivation{}.generation))
	_ = uint(unsafe.Offsetof(nativeActivation{}.state) - 32)
	_ = uint(32 - unsafe.Offsetof(nativeActivation{}.state))
	_ = uint(unsafe.Offsetof(nativeActivation{}.yieldCount) - 40)
	_ = uint(40 - unsafe.Offsetof(nativeActivation{}.yieldCount))
	_ = uint(unsafe.Offsetof(nativeActivation{}.cont) - 64)
	_ = uint(64 - unsafe.Offsetof(nativeActivation{}.cont))
)

// Variables read by sigtrap_darwin_arm64.s and continuation_darwin_arm64.s.
// resumeTriggerPage and resumeTriggerPC live in sigtrap_darwin.go so
// sigtrap_darwin_arm64.s links cleanly when wago_standalone_no_plugins omits
// the SIGURG scheduler.
//
//lint:ignore U1000 referenced from assembly
var (
	resumeTriggerMem  []byte
	resumeTriggerOnce sync.Once
	resumeTriggerErr  error
)

func ensureResumeTrigger() error {
	resumeTriggerOnce.Do(func() {
		if err := InstallGuardTrapHandler(); err != nil {
			resumeTriggerErr = fmt.Errorf("install guard handler for resume trigger: %w", err)
			return
		}
		pageSize := syscall.Getpagesize()
		mem, err := syscall.Mmap(-1, 0, pageSize, syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
		if err != nil {
			resumeTriggerErr = fmt.Errorf("mmap resume trigger page: %w", err)
			return
		}
		resumeTriggerMem = mem
		atomic.StoreUintptr(&resumeTriggerPC, addrResumeNativeFullTrigger())
		atomic.StoreUintptr(&resumeTriggerPage, uintptr(unsafe.Pointer(&mem[0])))
	})
	return resumeTriggerErr
}

// Assembly entry points in continuation_darwin_arm64.s.
func resumeNativeFullRaw(act, foreignStackTop, linMem uintptr)
func resumeNativeIntFullRaw(act, foreignStackTop, linMem, _a, _b, _c, _d uintptr) uintptr
func resumeNativeIntLightFullRaw(act, foreignStackTop, linMem, _a, _b, _c, _d uintptr) uintptr
func addrResumeNativeFullTrigger() uintptr
func addrLibcPthreadSelf() uintptr
func addrLibcPthreadKill() uintptr

//go:cgo_import_dynamic libc_pthread_self pthread_self "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_pthread_kill pthread_kill "/usr/lib/libSystem.B.dylib"

func darwinPthreadSelf() uintptr {
	r, _, _ := syscall6(addrLibcPthreadSelf(), 0, 0, 0, 0, 0, 0)
	return r
}

func darwinPthreadKill(tid uintptr, sig syscall.Signal) int32 {
	r, _, _ := syscall6(addrLibcPthreadKill(), tid, uintptr(sig), 0, 0, 0, 0)
	return int32(r)
}

//go:nosplit
func resumeNativeFullSyscall(act *nativeActivation, foreignStackTop, linMem uintptr) {
	nativeEnterSyscall()
	resumeNativeFullRaw(uintptr(unsafe.Pointer(act)), foreignStackTop, linMem)
	nativeExitSyscall()
}

// Growable, signal-safe registry of live Engine nativeActivations.
// Registered once in NewEngineWithStackBytes and unregistered with reader
// quiescence in Engine.Close() before munmap(e.stack).
const maxActiveNativeSlots = 4096

type activeNativeSegment struct {
	next    uintptr // offset 0: atomic *activeNativeSegment
	limit   uint32  // offset 8: atomic high-water count in entries
	_pad    uint32
	entries [maxActiveNativeSlots]uintptr // offset 16
}

const (
	_ = uint(unsafe.Offsetof(activeNativeSegment{}.next) - 0)
	_ = uint(0 - unsafe.Offsetof(activeNativeSegment{}.next))
	_ = uint(unsafe.Offsetof(activeNativeSegment{}.limit) - 8)
	_ = uint(8 - unsafe.Offsetof(activeNativeSegment{}.limit))
	_ = uint(unsafe.Offsetof(activeNativeSegment{}.entries) - 16)
	_ = uint(16 - unsafe.Offsetof(activeNativeSegment{}.entries))
)

//lint:ignore U1000 referenced from assembly
var (
	activeNativeSlots    [maxActiveNativeSlots]uintptr
	activeNativeLimit    uint32
	activeNativeOverflow uintptr // atomic pointer to first overflow *activeNativeSegment
	activeNativeReaders  uint32  // atomic reader count for safe munmap quiescence in Engine.Close
	activeNativeSegments []*activeNativeSegment
	activeNativeFree     []int // O(1) free-list of global slot IDs (segIdx*maxActiveNativeSlots + idx)
	activeNativeNext     int   // monotonic high-water global slot ID
	activeNativeMu       sync.Mutex
)

func publishActiveNative(act *nativeActivation) int {
	ptr := uintptr(unsafe.Pointer(act))
	activeNativeMu.Lock()
	defer activeNativeMu.Unlock()

	var id int
	if n := len(activeNativeFree); n > 0 {
		id = activeNativeFree[n-1]
		activeNativeFree = activeNativeFree[:n-1]
	} else {
		id = activeNativeNext
		segIdx := id / maxActiveNativeSlots
		if segIdx > len(activeNativeSegments) {
			seg := new(activeNativeSegment)
			segPtr := uintptr(unsafe.Pointer(seg))
			if n := len(activeNativeSegments); n == 0 {
				activeNativeSegments = append(activeNativeSegments, seg)
				atomic.StoreUintptr(&activeNativeOverflow, segPtr)
			} else {
				prev := activeNativeSegments[n-1]
				activeNativeSegments = append(activeNativeSegments, seg)
				atomic.StoreUintptr(&prev.next, segPtr)
			}
		}
		activeNativeNext++
	}

	segIdx, idx := id/maxActiveNativeSlots, id%maxActiveNativeSlots
	if segIdx == 0 {
		atomic.StoreUintptr(&activeNativeSlots[idx], ptr)
		if uint32(idx+1) > atomic.LoadUint32(&activeNativeLimit) {
			atomic.StoreUint32(&activeNativeLimit, uint32(idx+1))
		}
	} else {
		seg := activeNativeSegments[segIdx-1]
		atomic.StoreUintptr(&seg.entries[idx], ptr)
		if uint32(idx+1) > atomic.LoadUint32(&seg.limit) {
			atomic.StoreUint32(&seg.limit, uint32(idx+1))
		}
	}
	return id
}

func retireActiveNative(id int, act *nativeActivation) {
	if id < 0 {
		return
	}
	ptr := uintptr(unsafe.Pointer(act))
	activeNativeMu.Lock()
	segIdx, idx := id/maxActiveNativeSlots, id%maxActiveNativeSlots
	if segIdx == 0 {
		if idx < maxActiveNativeSlots && atomic.LoadUintptr(&activeNativeSlots[idx]) == ptr {
			atomic.StoreUintptr(&activeNativeSlots[idx], 0)
			activeNativeFree = append(activeNativeFree, id)
		}
	} else if segIdx-1 < len(activeNativeSegments) {
		seg := activeNativeSegments[segIdx-1]
		if idx < maxActiveNativeSlots && atomic.LoadUintptr(&seg.entries[idx]) == ptr {
			atomic.StoreUintptr(&seg.entries[idx], 0)
			activeNativeFree = append(activeNativeFree, id)
		}
	}
	activeNativeMu.Unlock()
	// Wait for any in-flight signal handler scanning activeNativeSlots to finish
	// before Engine.Close() unmaps the foreign stack containing act.
	for atomic.LoadUint32(&activeNativeReaders) != 0 {
		goruntime.Gosched()
	}
}

func (e *Engine) registerNativeActivation() {
	if e == nil || len(e.stack) == 0 || e.stackTop == 0 {
		return
	}
	act := (*nativeActivation)(offHeapPointer(e.stackTop))
	act.stackBase = slicePtr(e.stack)
	act.foreignTop = e.stackTop
	atomic.StoreUint32(&act.state, actStateIdle)
	act.yieldCount = 0
	act.slotIdx = int32(publishActiveNative(act))
}

func (e *Engine) unregisterNativeActivation() {
	if e == nil || len(e.stack) == 0 || e.stackTop == 0 {
		return
	}
	act := (*nativeActivation)(offHeapPointer(e.stackTop))
	atomic.StoreUint32(&act.state, actStateIdle)
	retireActiveNative(int(act.slotIdx), act)
}

var (
	pRetainingModeState atomic.Uint32 // 0=uninit, 1=enabled, 2=fallback(syscall)
	pRetainingModeOnce  sync.Once
)

func pRetainingSchedulerEnabled() bool {
	if s := pRetainingModeState.Load(); s != 0 {
		return s == 1
	}
	pRetainingModeOnce.Do(func() {
		if os.Getenv("WAGO_SCHEDULER") == "syscall" || !asyncPreemptCapableDarwin() {
			pRetainingModeState.Store(2)
			return
		}
		if err := InstallSigurgYieldHandler(); err != nil {
			pRetainingModeState.Store(2)
			return
		}
		pRetainingModeState.Store(1)
	})
	return pRetainingModeState.Load() == 1
}

// callResumableSyscall is the Milestone 1 entry/yield/resume loop using the
// established syscall scheduling wrapper.
func (e *Engine) callResumableSyscall(act *nativeActivation, code, serArgs, linMem, trap, results uintptr) error {
	if err := ensureResumeTrigger(); err != nil {
		return err
	}
	// Route through Engine's registered off-heap activation so the signal
	// handler's foreign-stack check [stackBase, foreignTop) matches e.stack.
	engAct := (*nativeActivation)(offHeapPointer(e.stackTop))
	engAct.linMem = linMem
	engAct.trapPtr = trap
	engAct.yieldCount = 0
	atomic.StoreUint32(&engAct.state, actStateNative)

	enterNative(code, serArgs, linMem, trap, results, e.stackTop)
	for atomic.LoadUint32(&engAct.state) == actStateYielded {
		goruntime.Gosched()
		resumeNativeFullSyscall(engAct, e.stackTop, linMem)
	}
	atomic.StoreUint32(&engAct.state, actStateIdle)
	act.yieldCount = engAct.yieldCount
	goruntime.KeepAlive(e)
	return nil
}

// callResumableP is the Milestone 2 direct test entry point.
func (e *Engine) callResumableP(act *nativeActivation, code, serArgs, linMem, trap, results uintptr) error {
	if !asyncPreemptCapableDarwin() || InstallSigurgYieldHandler() != nil {
		enterNative(code, serArgs, linMem, trap, results, e.stackTop)
		return nil
	}
	engAct := (*nativeActivation)(offHeapPointer(e.stackTop))
	engAct.linMem = linMem
	engAct.trapPtr = trap
	engAct.yieldCount = 0
	atomic.StoreUint32(&engAct.state, actStateNative)

	enterNativeRaw(code, serArgs, linMem, trap, results, e.stackTop)
	if atomic.LoadUint32(&engAct.state) == actStateYielded {
		e.finishYieldLoop(engAct, e.stackTop, linMem, trap)
	}
	atomic.StoreUint32(&engAct.state, actStateIdle)
	act.yieldCount = engAct.yieldCount
	goruntime.KeepAlive(e)
	return nil
}

func (e *Engine) enterNative(code, serArgs, linMem, trap, results uintptr) {
	if linMem == 0 || !pRetainingSchedulerEnabled() {
		enterNative(code, serArgs, linMem, trap, results, e.stackTop)
		return
	}
	act := (*nativeActivation)(offHeapPointer(e.stackTop))
	act.linMem = linMem
	atomic.StoreUint32(&act.state, actStateNative)
	enterNativeRaw(code, serArgs, linMem, trap, results, e.stackTop)
	if atomic.LoadUint32(&act.state) == actStateYielded {
		e.finishYieldLoop(act, e.stackTop, linMem, trap)
	}
	atomic.StoreUint32(&act.state, actStateIdle)
}

//go:noinline
func (e *Engine) finishYieldLoop(act *nativeActivation, stackTop, linMem, trap uintptr) {
	for atomic.LoadUint32(&act.state) == actStateYielded {
		if trap != 0 && TrapCode(atomic.LoadUint32((*uint32)(offHeapPointer(trap)))) != TrapNone {
			return
		}
		goruntime.Gosched()
		if trap != 0 && TrapCode(atomic.LoadUint32((*uint32)(offHeapPointer(trap)))) != TrapNone {
			return
		}
		resumeNativeFullRaw(uintptr(unsafe.Pointer(act)), stackTop, linMem)
	}
}

func (e *Engine) resumeNative(ctrl, stackTop uintptr) {
	if ctrl == 0 || !pRetainingSchedulerEnabled() {
		resumeNative(ctrl, stackTop)
		return
	}
	linMem := *(*uintptr)(offHeapPointer(ctrl + 80))
	if linMem < abi.TrapCellPtrOffset {
		resumeNative(ctrl, stackTop)
		return
	}
	act := (*nativeActivation)(offHeapPointer(stackTop))
	act.linMem = linMem
	atomic.StoreUint32(&act.state, actStateNative)
	resumeNativeRaw(ctrl, stackTop)
	if atomic.LoadUint32(&act.state) == actStateYielded {
		trapPtr := *(*uintptr)(offHeapPointer(linMem - abi.TrapCellPtrOffset))
		e.finishYieldLoop(act, stackTop, linMem, trapPtr)
	}
	atomic.StoreUint32(&act.state, actStateIdle)
}

func (e *Engine) enterNativeInt(code, linMem, a0, a1, a2, a3 uintptr) uintptr {
	if linMem < abi.TrapCellPtrOffset || !pRetainingSchedulerEnabled() {
		return enterNativeInt(code, linMem, a0, a1, a2, a3, e.stackTop)
	}
	act := (*nativeActivation)(offHeapPointer(e.stackTop))
	act.linMem = linMem
	atomic.StoreUint32(&act.state, actStateNative)
	res := enterNativeIntRaw(code, linMem, a0, a1, a2, a3, e.stackTop)
	if atomic.LoadUint32(&act.state) == actStateYielded {
		trapPtr := *(*uintptr)(offHeapPointer(linMem - abi.TrapCellPtrOffset))
		res = e.finishIntYieldLoop(act, e.stackTop, linMem, trapPtr, false)
	}
	atomic.StoreUint32(&act.state, actStateIdle)
	return res
}

func (e *Engine) enterNativeIntLight(code, linMem, a0, a1, a2, a3 uintptr) uintptr {
	if linMem < abi.TrapCellPtrOffset || !pRetainingSchedulerEnabled() {
		return enterNativeIntLight(code, linMem, a0, a1, a2, a3, e.stackTop)
	}
	act := (*nativeActivation)(offHeapPointer(e.stackTop))
	act.linMem = linMem
	atomic.StoreUint32(&act.state, actStateNative)
	res := enterNativeIntLightRaw(code, linMem, a0, a1, a2, a3, e.stackTop)
	if atomic.LoadUint32(&act.state) == actStateYielded {
		trapPtr := *(*uintptr)(offHeapPointer(linMem - abi.TrapCellPtrOffset))
		res = e.finishIntYieldLoop(act, e.stackTop, linMem, trapPtr, true)
	}
	atomic.StoreUint32(&act.state, actStateIdle)
	return res
}

//go:noinline
func (e *Engine) finishIntYieldLoop(act *nativeActivation, stackTop, linMem, trapPtr uintptr, light bool) uintptr {
	var res uintptr
	for atomic.LoadUint32(&act.state) == actStateYielded {
		if trapPtr != 0 && TrapCode(atomic.LoadUint32((*uint32)(offHeapPointer(trapPtr)))) != TrapNone {
			return 0
		}
		goruntime.Gosched()
		if trapPtr != 0 && TrapCode(atomic.LoadUint32((*uint32)(offHeapPointer(trapPtr)))) != TrapNone {
			return 0
		}
		if light {
			res = resumeNativeIntLightFullRaw(uintptr(unsafe.Pointer(act)), stackTop, linMem, 0, 0, 0, 0)
		} else {
			res = resumeNativeIntFullRaw(uintptr(unsafe.Pointer(act)), stackTop, linMem, 0, 0, 0, 0)
		}
	}
	return res
}
