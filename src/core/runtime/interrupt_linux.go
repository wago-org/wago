// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64) && !tinygo && !wago_target_tinygo

package runtime

import (
	"fmt"
	"math/rand/v2"
	"os"
	goruntime "runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	maxInterruptRequests       = 64
	maxExecutableCodeRanges    = 4096
	executableCodeBucketCount  = 1024
	maxInterruptLinearMemories = 4096
	interruptDeadlineRetry     = 50 * time.Microsecond
)

// interruptRequest is published only while a cold interruption request is
// broadcasting. Generated Wasm keeps its linear-memory base in a fixed
// register, so the signal handler obtains the active trap cell directly from
// the saved CPU context and needs no per-invocation activation.
type interruptRequest struct {
	trap  uintptr
	ack   uint32
	refs  uint32
	token uint64
}

type executableCodeRange struct {
	start uintptr
	end   uintptr
}

var (
	interruptRequests    [maxInterruptRequests]interruptRequest
	executableCodeRanges [maxExecutableCodeRanges]executableCodeRange
	// A zero count proves that this bucket has no live range.
	executableCodeBucketCounts [executableCodeBucketCount]uint16
	executableCodeRangeLimit   uint32
	executableCodeMu           sync.Mutex
	interruptLinearMemories    [maxInterruptLinearMemories]uintptr
	interruptLinearMemoryLimit uint32
	interruptLinearMemoryState uint32
	interruptLinearMemoryCount uint32
	interruptLinearMemoryPeak  uint32
	interruptLinearMemoryCache uint32
	interruptLinearMemoryMu    sync.Mutex

	interruptRequestMu       sync.Mutex
	interruptOldAction       interruptSigaction
	interruptOurAction       interruptSigaction
	interruptCookie          uint32
	interruptSequence        uint32
	interruptSignal          uint32
	interruptPreferredSignal uintptr // executableCodeMu protects the bounded hint
	interruptPreferredAction interruptSigaction
)

func init() {
	interruptLinearMemoryRegister = registerInterruptLinearMemory
	interruptLinearMemoryUnregister = unregisterInterruptLinearMemory
	interruptLinearMemoryCacheChange = changeInterruptLinearMemoryCacheLinux
	nativeMemoryStatsSnapshot = processNativeMemoryStatsLinux
}

func changeInterruptLinearMemoryCacheLinux(delta int32) {
	atomic.AddUint32(&interruptLinearMemoryCache, uint32(delta))
}

func processNativeMemoryStatsLinux() NativeMemoryStats {
	registered := atomic.LoadUint32(&interruptLinearMemoryCount)
	cached := atomic.LoadUint32(&interruptLinearMemoryCache)
	active := uint32(0)
	if cached <= registered {
		active = registered - cached
	}
	return NativeMemoryStats{
		Supported:      true,
		Active:         active,
		Cached:         cached,
		Registered:     registered,
		PeakRegistered: atomic.LoadUint32(&interruptLinearMemoryPeak),
		Capacity:       maxInterruptLinearMemories,
		ScanSpan:       atomic.LoadUint32(&interruptLinearMemoryLimit),
	}
}

func registerInterruptLinearMemory(linMem uintptr) error {
	if linMem == 0 {
		return fmt.Errorf("register interrupt linear memory: zero base")
	}
	interruptLinearMemoryMu.Lock()
	defer interruptLinearMemoryMu.Unlock()
	limit := int(atomic.LoadUint32(&interruptLinearMemoryLimit))
	firstHole := -1
	for i := 0; i < limit; i++ {
		registered := atomic.LoadUintptr(&interruptLinearMemories[i])
		if registered == linMem {
			return nil
		}
		if registered == 0 && firstHole < 0 {
			firstHole = i
		}
	}
	if firstHole < 0 {
		if limit == len(interruptLinearMemories) {
			return &ResourceLimitError{
				Resource:   "native memory mappings",
				Scope:      "process",
				Used:       uint64(atomic.LoadUint32(&interruptLinearMemoryCount)),
				Requested:  1,
				Limit:      maxInterruptLinearMemories,
				Suggestion: "close unused Instance or Memory values, inspect ProcessNativeMemoryStats, or use another process",
			}
		}
		firstHole = limit
	}
	atomic.StoreUintptr(&interruptLinearMemories[firstHole], linMem)
	count := atomic.AddUint32(&interruptLinearMemoryCount, 1)
	for peak := atomic.LoadUint32(&interruptLinearMemoryPeak); count > peak; peak = atomic.LoadUint32(&interruptLinearMemoryPeak) {
		if atomic.CompareAndSwapUint32(&interruptLinearMemoryPeak, peak, count) {
			break
		}
	}
	if firstHole == limit {
		atomic.StoreUint32(&interruptLinearMemoryLimit, uint32(limit+1))
	}
	return nil
}

func unregisterInterruptLinearMemory(linMem uintptr) {
	interruptLinearMemoryMu.Lock()
	defer interruptLinearMemoryMu.Unlock()
	// Set the writer gate before clearing entries. Signal readers that entered
	// earlier remain counted; later readers observe the gate and do not inspect
	// the registry. Reopening the gate publishes the cleared slots before Close
	// proceeds to unmap the memory.
	for {
		state := atomic.LoadUint32(&interruptLinearMemoryState)
		if atomic.CompareAndSwapUint32(&interruptLinearMemoryState, state, state|interruptLinearMemoryWriter) {
			break
		}
	}
	limit := int(atomic.LoadUint32(&interruptLinearMemoryLimit))
	removed := uint32(0)
	for i := 0; i < limit; i++ {
		if atomic.LoadUintptr(&interruptLinearMemories[i]) != linMem {
			continue
		}
		atomic.StoreUintptr(&interruptLinearMemories[i], 0)
		removed++
	}
	if removed != 0 {
		atomic.AddUint32(&interruptLinearMemoryCount, ^uint32(removed-1))
	}
	for limit > 0 && atomic.LoadUintptr(&interruptLinearMemories[limit-1]) == 0 {
		limit--
	}
	atomic.StoreUint32(&interruptLinearMemoryLimit, uint32(limit))
	for atomic.LoadUint32(&interruptLinearMemoryState)&interruptLinearMemoryReaders != 0 {
		goruntime.Gosched()
	}
	atomic.StoreUint32(&interruptLinearMemoryState, 0)
}

const (
	interruptLinearMemoryWriter  uint32 = 1 << 31
	interruptLinearMemoryReaders        = interruptLinearMemoryWriter - 1
)

//lint:ignore U1000 referenced from interrupt_linux_{amd64,arm64}.s
var interruptTrapPC uintptr

//lint:ignore U1000 referenced from interrupt_linux_{amd64,arm64}.s
var interruptOldHandler uintptr

const (
	_ = uint(unsafe.Sizeof(interruptRequest{}) - 24)
	_ = uint(24 - unsafe.Sizeof(interruptRequest{}))
	_ = uint(unsafe.Offsetof(interruptRequest{}.ack) - 8)
	_ = uint(8 - unsafe.Offsetof(interruptRequest{}.ack))
	_ = uint(unsafe.Sizeof(executableCodeRange{}) - 16)
	_ = uint(16 - unsafe.Sizeof(executableCodeRange{}))
	_ = uint(unsafe.Sizeof(interruptSigevent{}) - 64)
	_ = uint(64 - unsafe.Sizeof(interruptSigevent{}))
)

// Signals 32..34 belong to libc. Prefer a ignored signal, then a Go
// dispatcher that can safely share authenticated deliveries. Never replace an
// unrelated native handler. os/signal deliveries retain their original action.
type interruptSigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

const (
	interruptSA_SIGINFO = 0x00000004
	interruptSA_ONSTACK = 0x08000000
)

func interruptRTSigaction(sig uintptr, act, old *interruptSigaction) error {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, sig,
		uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), 8, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func installInterruptHandler() error {
	if atomic.LoadUint32(&interruptSignal) != 0 {
		return nil
	}
	interruptTrapPC = addrNativeInterruptTrap()
	// Recheck the previously compatible OS action. This avoids rescanning every
	// real-time signal on sequential compile/close workloads without assuming that
	// another library left signal ownership unchanged while no mapping was live.
	if interruptPreferredSignal != 0 {
		var current interruptSigaction
		if err := interruptRTSigaction(interruptPreferredSignal, nil, &current); err != nil {
			return err
		}
		if current == interruptPreferredAction {
			return installInterruptAction(interruptPreferredSignal, current)
		}
	}
	for pass := 0; pass < 2; pass++ {
		for sig := uintptr(64); sig >= 35; sig-- {
			var old interruptSigaction
			if err := interruptRTSigaction(sig, nil, &old); err != nil {
				return err
			}
			vacant := old.handler == 1
			compatible := false
			if f := goruntime.FuncForPC(old.handler); f != nil {
				compatible = f.Name() == "runtime.sigtramp" || f.Name() == "runtime.cgoSigtramp"
			}
			if (pass == 0 && !vacant) || (pass == 1 && !compatible) {
				continue
			}
			return installInterruptAction(sig, old)
		}
	}
	return fmt.Errorf("no compatible real-time signal available for native interruption")
}

// Called under executableCodeMu after verifying that old is compatible.
func installInterruptAction(sig uintptr, old interruptSigaction) error {
	act := old
	act.handler = addrInterruptSigHandler()
	act.flags |= interruptSA_SIGINFO | interruptSA_ONSTACK
	if act.restorer == 0 {
		configureInterruptSigaction(&act)
	}
	interruptOldAction = old
	interruptOldHandler = old.handler
	interruptOurAction = act
	if err := interruptRTSigaction(sig, &act, nil); err != nil {
		return err
	}
	interruptPreferredSignal, interruptPreferredAction = sig, old
	atomic.StoreUint32(&interruptSignal, uint32(sig))
	return nil
}

func restoreInterruptHandler() {
	sig := atomic.LoadUint32(&interruptSignal)
	if sig == 0 {
		return
	}
	var current interruptSigaction
	if interruptRTSigaction(uintptr(sig), nil, &current) == nil && current == interruptOurAction {
		if interruptRTSigaction(uintptr(sig), &interruptOldAction, nil) != nil {
			return
		}
	}
	atomic.StoreUint32(&interruptSignal, 0)
}

func registerExecutableCode(mem []byte) error {
	if len(mem) == 0 {
		return fmt.Errorf("register executable code: empty mapping")
	}
	start := slicePtr(mem)
	end := start + uintptr(len(mem))
	executableCodeMu.Lock()
	defer executableCodeMu.Unlock()
	if err := installInterruptHandler(); err != nil {
		return fmt.Errorf("jit host interrupt: %w", err)
	}
	bucket := executableCodeBucket(start)
	checkDuplicate := executableCodeBucketCounts[bucket] != 0
	limit := int(atomic.LoadUint32(&executableCodeRangeLimit))
	firstHole := -1
	for i := 0; i < limit; i++ {
		r := &executableCodeRanges[i]
		registered := atomic.LoadUintptr(&r.start)
		if checkDuplicate && registered == start {
			if atomic.LoadUintptr(&r.end) != end {
				return fmt.Errorf("executable code range changed for mapping")
			}
			return nil
		}
		if registered == 0 && firstHole < 0 {
			firstHole = i
			if !checkDuplicate {
				break
			}
		}
	}
	if firstHole < 0 {
		if limit == len(executableCodeRanges) {
			return fmt.Errorf("executable code range table full (%d)", maxExecutableCodeRanges)
		}
		firstHole = limit
	}
	r := &executableCodeRanges[firstHole]
	atomic.StoreUintptr(&r.end, end)
	atomic.StoreUintptr(&r.start, start) // publish last
	if firstHole == limit {
		atomic.StoreUint32(&executableCodeRangeLimit, uint32(limit+1))
	}
	executableCodeBucketCounts[bucket]++
	return nil
}

func executableCodeBucket(start uintptr) uint16 {
	return uint16((uint64(start>>12) * 0x9e3779b97f4a7c15) >> 54)
}

func unregisterExecutableCode(mem []byte) {
	if len(mem) == 0 {
		return
	}
	start := slicePtr(mem)
	executableCodeMu.Lock()
	defer executableCodeMu.Unlock()
	for i := range executableCodeRanges {
		r := &executableCodeRanges[i]
		if atomic.LoadUintptr(&r.start) == start {
			atomic.StoreUintptr(&r.start, 0) // disable before unmapping
			atomic.StoreUintptr(&r.end, 0)
			executableCodeBucketCounts[executableCodeBucket(start)]--
			limit := int(atomic.LoadUint32(&executableCodeRangeLimit))
			for limit > 0 && atomic.LoadUintptr(&executableCodeRanges[limit-1].start) == 0 {
				limit--
			}
			atomic.StoreUint32(&executableCodeRangeLimit, uint32(limit))
			if limit == 0 {
				restoreInterruptHandler()
			}
			return
		}
	}
}

// RequestInterrupt publishes the ordinary interruption trap, then broadcasts
// authenticated queued deliveries on the negotiated signal to process threads. Only a thread whose saved PC
// is generated Wasm and whose fixed linear-memory register names this trap cell
// rewrites its CPU context; all other deliveries return immediately.
func RequestInterrupt(trap []byte) {
	storeTrap(trap, uint32(TrapInterrupted))
	if len(trap) < 4 {
		return
	}
	requestInterruptPointer(slicePtr(trap))
	goruntime.KeepAlive(trap)
}

func requestInterruptPointer(trapPtr uintptr) bool {
	sig := atomic.LoadUint32(&interruptSignal)
	if sig == 0 {
		return false
	}
	request := acquireInterruptRequest(trapPtr)
	if request == nil {
		return false
	}
	atomic.StoreUint32(&request.ack, 0)
	broadcastInterruptSignal(sig, request.token)
	for attempt := 0; attempt < 64 && atomic.LoadUint32(&request.ack) == 0; attempt++ {
		goruntime.Gosched()
	}
	acknowledged := atomic.LoadUint32(&request.ack) != 0
	releaseInterruptRequest(request, trapPtr)
	return acknowledged
}

// renewInterruptCookie runs under interruptRequestMu with no live requests.
// Keep the cookie distinct across an idle rollover so a queued old token cannot
// identify a new request after its sequence number is reused.
func renewInterruptCookie() error {
	old := atomic.LoadUint32(&interruptCookie)
	cookie := rand.Uint32() | 1
	if cookie == old {
		cookie += 2
	} // odd, nonzero, and distinct even on wrap
	atomic.StoreUint32(&interruptCookie, cookie)
	return nil
}

func acquireInterruptRequest(trapPtr uintptr) *interruptRequest {
	if trapPtr == 0 {
		return nil
	}
	interruptRequestMu.Lock()
	defer interruptRequestMu.Unlock()
	start := int((trapPtr >> 4) & (maxInterruptRequests - 1))
	firstEmpty := -1
	for probe := 0; probe < maxInterruptRequests; probe++ {
		idx := (start + probe) & (maxInterruptRequests - 1)
		request := &interruptRequests[idx]
		owner := atomic.LoadUintptr(&request.trap)
		if owner == trapPtr {
			atomic.AddUint32(&request.refs, 1)
			return request
		}
		if owner == 0 && firstEmpty < 0 {
			firstEmpty = idx
		}
	}
	if firstEmpty < 0 {
		return nil
	}
	request := &interruptRequests[firstEmpty]
	if interruptSequence == ^uint32(0) {
		for i := range interruptRequests {
			if atomic.LoadUintptr(&interruptRequests[i].trap) != 0 {
				return nil
			}
		}
		if err := renewInterruptCookie(); err != nil {
			return nil
		}
		interruptSequence = 0
	} else if atomic.LoadUint32(&interruptCookie) == 0 {
		// Mapping code does not create any authenticated requests.
		// Draw the cookie before publishing the first token.
		if err := renewInterruptCookie(); err != nil {
			return nil
		}
	}
	interruptSequence++
	atomic.StoreUint64(&request.token, uint64(atomic.LoadUint32(&interruptCookie))<<32|uint64(interruptSequence))
	atomic.AddUint32(&request.refs, 1)
	// Writers hold interruptRequestMu. Publish only after the token is
	// ready for the asynchronous handler, including when a slot is reused.
	atomic.StoreUintptr(&request.trap, trapPtr)
	return request
}

func releaseInterruptRequest(request *interruptRequest, trapPtr uintptr) {
	interruptRequestMu.Lock()
	defer interruptRequestMu.Unlock()
	if atomic.AddUint32(&request.refs, ^uint32(0)) == 0 {
		atomic.CompareAndSwapUintptr(&request.trap, trapPtr, 0)
	}
}

type interruptSiginfo struct {
	signo int32
	errno int32
	code  int32
	_     int32
	pid   int32
	uid   uint32
	value uint64
	_     [96]byte
}

func broadcastInterruptSignal(sig uint32, token uint64) {
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return
	}
	pid := syscall.Getpid()
	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err == nil {
			info := interruptSiginfo{signo: int32(sig), code: -1, pid: int32(pid), uid: uint32(syscall.Getuid()), value: token}
			_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_TGSIGQUEUEINFO, uintptr(pid), uintptr(tid), uintptr(sig), uintptr(unsafe.Pointer(&info)), 0, 0)
		}
	}
}

// RequestInterruptAsync covers the narrow check-to-native-entry race for
// lifecycle interruption. A trap published during a host park is consumed at
// the host boundary, so retries need only span native entry/exit transitions;
// a host call that never returns still requires process isolation.
func RequestInterruptAsync(trap []byte) func() {
	storeTrap(trap, uint32(TrapInterrupted))
	if len(trap) < 4 {
		return func() {}
	}
	trapPtr := slicePtr(trap)
	done := make(chan struct{})
	stopped := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(stopped)
		var request *interruptRequest
		defer func() {
			if request != nil {
				releaseInterruptRequest(request, trapPtr)
			}
			goruntime.KeepAlive(trap)
		}()
		retry := time.NewTicker(50 * time.Microsecond)
		defer retry.Stop()
		for {
			// A queued delivery must retain its authenticated token until the
			// retry owner finishes. Reacquiring every tick invalidates signals
			// that the kernel has queued but has not delivered yet.
			if request == nil {
				request = acquireInterruptRequest(trapPtr)
				if request != nil {
					atomic.StoreUint32(&request.ack, 0)
				}
			}
			if request != nil {
				if sig := atomic.LoadUint32(&interruptSignal); sig != 0 {
					broadcastInterruptSignal(sig, request.token)
					for yield := 0; yield < 64 && atomic.LoadUint32(&request.ack) == 0; yield++ {
						goruntime.Gosched()
					}
					if atomic.LoadUint32(&request.ack) != 0 {
						return
					}
				}
			}
			select {
			case <-done:
				return
			case <-retry.C:
			}
		}
	}()
	return func() {
		stopOnce.Do(func() { close(done) })
		<-stopped
	}
}

type interruptSigevent struct {
	value  uint64
	signo  int32
	notify int32
	tid    int32
	_      [44]byte
}

type interruptTimespec struct {
	sec  int64
	nsec int64
}

type interruptItimerspec struct {
	interval interruptTimespec
	value    interruptTimespec
}

// SetInterruptDeadline takes the slow path only for a context carrying an
// actual deadline. Pinning that invocation lets a per-thread kernel timer keep
// working even while Go is stopped for GC; ordinary calls execute none of this.
func SetInterruptDeadline(trap []byte, deadline time.Time) (func(), error) {
	if len(trap) < 4 || deadline.IsZero() {
		return func() {}, nil
	}
	goruntime.LockOSThread()
	trapPtr := slicePtr(trap)
	request := acquireInterruptRequest(trapPtr)
	if request == nil {
		goruntime.UnlockOSThread()
		return nil, &ResourceLimitError{Resource: "native deadline requests", Scope: "process", Used: maxInterruptRequests, Requested: 1, Limit: maxInterruptRequests, Suggestion: "reduce concurrent deadline calls"}
	}
	sig := atomic.LoadUint32(&interruptSignal)
	if sig == 0 {
		releaseInterruptRequest(request, trapPtr)
		goruntime.UnlockOSThread()
		return func() {}, nil
	}
	event := interruptSigevent{
		value:  request.token,
		signo:  int32(sig),
		notify: 4, // SIGEV_THREAD_ID
		tid:    int32(syscall.Gettid()),
	}
	var timerID int32
	_, _, errno := syscall.RawSyscall(syscall.SYS_TIMER_CREATE, 1, /* CLOCK_MONOTONIC */
		uintptr(unsafe.Pointer(&event)), uintptr(unsafe.Pointer(&timerID)))
	if errno != 0 {
		releaseInterruptRequest(request, trapPtr)
		goruntime.UnlockOSThread()
		return nil, fmt.Errorf("create native deadline timer: %w", errno)
	}
	delay := time.Until(deadline)
	if delay <= 0 {
		delay = time.Nanosecond
	}
	spec := interruptItimerspec{
		interval: interruptTimespec{
			sec:  int64(interruptDeadlineRetry / time.Second),
			nsec: int64(interruptDeadlineRetry % time.Second),
		},
		value: interruptTimespec{
			sec:  int64(delay / time.Second),
			nsec: int64(delay % time.Second),
		},
	}
	_, _, errno = syscall.RawSyscall6(syscall.SYS_TIMER_SETTIME, uintptr(uint32(timerID)), 0,
		uintptr(unsafe.Pointer(&spec)), 0, 0, 0)
	if errno != 0 {
		_, _, _ = syscall.RawSyscall(syscall.SYS_TIMER_DELETE, uintptr(uint32(timerID)), 0, 0)
		releaseInterruptRequest(request, trapPtr)
		goruntime.UnlockOSThread()
		return nil, fmt.Errorf("arm native deadline timer: %w", errno)
	}
	return func() {
		deleteInterruptTimer(timerID)
		releaseInterruptRequest(request, trapPtr)
		goruntime.UnlockOSThread()
		goruntime.KeepAlive(trap)
	}, nil
}

// Deleting the timer stops future expirations. A queued late expiration carries
// its old request token, so it cannot interrupt a later use of the same trap.
// Do not drain the signal queue: it also carries unrelated host deliveries.
func deleteInterruptTimer(timerID int32) {
	_, _, _ = syscall.RawSyscall(syscall.SYS_TIMER_DELETE, uintptr(uint32(timerID)), 0, 0)
}

func HostInterruptSupported() bool { return true }

//lint:ignore U1000 entry point referenced from assembly
func interruptSigHandler()

//lint:ignore U1000 landing pad referenced from assembly
func nativeInterruptTrap()

func addrInterruptSigHandler() uintptr
func addrNativeInterruptTrap() uintptr
