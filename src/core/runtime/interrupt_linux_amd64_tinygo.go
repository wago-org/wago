// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && tinygo

package runtime

/*
#define _GNU_SOURCE
#include <pthread.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <ucontext.h>

typedef struct {
	uintptr_t start;
	uintptr_t end;
} wago_exec_range;

typedef struct {
	uintptr_t trap;
	pthread_t tid;
	uintptr_t active;
} wago_interrupt_slot;

#define WAGO_MAX_EXEC_RANGES 4096
#define WAGO_MAX_INTERRUPT_SLOTS 64

static wago_exec_range wago_exec_ranges[WAGO_MAX_EXEC_RANGES];
static wago_interrupt_slot wago_interrupt_slots[WAGO_MAX_INTERRUPT_SLOTS];
static struct sigaction wago_interrupt_action;
static volatile int wago_interrupt_installed;

// Naked landing pad: RSP points at enterNative's parked return address,
// so RET jumps directly to its normal Go-context restoration epilogue.
__attribute__((naked))
static void wago_interrupt_exit(void) {
	__asm__ volatile("ret\n");
}

static void wago_interrupt_signal(int sig, siginfo_t *info, void *uctx) {
	(void)sig;
	(void)info;
	ucontext_t *uc = (ucontext_t *)uctx;
	uintptr_t pc = (uintptr_t)uc->uc_mcontext.gregs[REG_RIP];
	int in_wasm = 0;
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		uintptr_t s = __atomic_load_n(&wago_exec_ranges[i].start, __ATOMIC_ACQUIRE);
		uintptr_t e = __atomic_load_n(&wago_exec_ranges[i].end, __ATOMIC_RELAXED);
		if (s != 0 && pc >= s && pc < e) {
			in_wasm = 1;
			break;
		}
	}
	if (!in_wasm) {
		return;
	}
	uintptr_t linmem = (uintptr_t)uc->uc_mcontext.gregs[REG_RBX];
	if (linmem == 0) {
		return;
	}
	uintptr_t trap_ptr = *(uintptr_t *)(linmem - 104);
	if (trap_ptr == 0) {
		return;
	}
	int matched = 0;
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		if (__atomic_load_n(&wago_interrupt_slots[i].active, __ATOMIC_ACQUIRE) != 0 &&
		    __atomic_load_n(&wago_interrupt_slots[i].trap, __ATOMIC_RELAXED) == trap_ptr) {
			matched = 1;
			break;
		}
	}
	if (!matched) {
		return;
	}
	*(uint32_t *)trap_ptr = 12; // TrapInterrupted
	uc->uc_mcontext.gregs[REG_RSP] = (greg_t)(*(uintptr_t *)(linmem - 24));
	uc->uc_mcontext.gregs[REG_RIP] = (greg_t)(uintptr_t)&wago_interrupt_exit;
}

static int wago_interrupt_install(void) {
	if (__atomic_load_n(&wago_interrupt_installed, __ATOMIC_ACQUIRE)) {
		return 0;
	}
	struct sigaction sa;
	sa.sa_sigaction = wago_interrupt_signal;
	sigemptyset(&sa.sa_mask);
	sa.sa_flags = SA_SIGINFO | SA_RESTART;
	if (sigaction(SIGUSR2, &sa, &wago_interrupt_action) != 0) {
		return -1;
	}
	__atomic_store_n(&wago_interrupt_installed, 1, __ATOMIC_RELEASE);
	return 0;
}

static int wago_exec_range_add(uintptr_t start, uintptr_t end) {
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		uintptr_t zero = 0;
		if (__atomic_compare_exchange_n(&wago_exec_ranges[i].start, &zero, start, 0, __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
			__atomic_store_n(&wago_exec_ranges[i].end, end, __ATOMIC_RELEASE);
			return i;
		}
	}
	return -1;
}

static void wago_exec_range_del(uintptr_t start, uintptr_t end) {
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		if (__atomic_load_n(&wago_exec_ranges[i].start, __ATOMIC_ACQUIRE) == start &&
		    __atomic_load_n(&wago_exec_ranges[i].end, __ATOMIC_RELAXED) == end) {
			__atomic_store_n(&wago_exec_ranges[i].end, 0, __ATOMIC_RELAXED);
			__atomic_store_n(&wago_exec_ranges[i].start, 0, __ATOMIC_RELEASE);
			return;
		}
	}
}

static int wago_slot_acquire(uintptr_t trap) {
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		uintptr_t zero = 0;
		if (__atomic_compare_exchange_n(&wago_interrupt_slots[i].trap, &zero, trap, 0, __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
			wago_interrupt_slots[i].tid = pthread_self();
			__atomic_store_n(&wago_interrupt_slots[i].active, 1, __ATOMIC_RELEASE);
			return i;
		}
	}
	return -1;
}

static void wago_slot_release(int idx) {
	if (idx < 0 || idx >= WAGO_MAX_INTERRUPT_SLOTS) {
		return;
	}
	__atomic_store_n(&wago_interrupt_slots[idx].active, 0, __ATOMIC_RELEASE);
	__atomic_store_n(&wago_interrupt_slots[idx].trap, 0, __ATOMIC_RELEASE);
}

static void wago_slot_signal(uintptr_t trap) {
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		if (__atomic_load_n(&wago_interrupt_slots[i].active, __ATOMIC_ACQUIRE) != 0 &&
		    __atomic_load_n(&wago_interrupt_slots[i].trap, __ATOMIC_RELAXED) == trap) {
			pthread_kill(wago_interrupt_slots[i].tid, SIGUSR2);
		}
	}
}
*/
import "C"
import (
	"errors"
	"sync"
	"time"
	"unsafe"
)

var (
	interruptInstallOnce sync.Once
	interruptInstallErr  error
)

func ensureInterruptHandler() error {
	interruptInstallOnce.Do(func() {
		if C.wago_interrupt_install() != 0 {
			interruptInstallErr = errors.New("wago: install SIGUSR2 interrupt handler failed")
		}
	})
	return interruptInstallErr
}

type interruptActivation struct {
	slot int
}

func beginInterruptActivation(trap []byte) (*interruptActivation, error) {
	if len(trap) < 4 {
		return nil, nil
	}
	if err := ensureInterruptHandler(); err != nil {
		return nil, err
	}
	slot := int(C.wago_slot_acquire(C.uintptr_t(uintptr(unsafe.Pointer(&trap[0])))))
	return &interruptActivation{slot: slot}, nil
}

func (a *interruptActivation) enterWasm(uintptr) {}
func (a *interruptActivation) leaveWasm()        {}

func (a *interruptActivation) close() {
	if a == nil || a.slot < 0 {
		return
	}
	C.wago_slot_release(C.int(a.slot))
	a.slot = -1
}

func registerExecutableCode(code []byte) error {
	if len(code) == 0 {
		return nil
	}
	start := uintptr(unsafe.Pointer(&code[0]))
	end := start + uintptr(len(code))
	C.wago_exec_range_add(C.uintptr_t(start), C.uintptr_t(end))
	return nil
}

func unregisterExecutableCode(code []byte) {
	if len(code) == 0 {
		return
	}
	start := uintptr(unsafe.Pointer(&code[0]))
	end := start + uintptr(len(code))
	C.wago_exec_range_del(C.uintptr_t(start), C.uintptr_t(end))
}

func RequestInterrupt(trap []byte) {
	storeTrap(trap, uint32(TrapInterrupted))
	if len(trap) >= 4 {
		C.wago_slot_signal(C.uintptr_t(uintptr(unsafe.Pointer(&trap[0]))))
	}
}

func RequestInterruptAsync(trap []byte) func() {
	stop := make(chan struct{})
	var once sync.Once
	cancel := func() { once.Do(func() { close(stop) }) }
	RequestInterrupt(trap)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				RequestInterrupt(trap)
			}
		}
	}()
	return cancel
}

func SetInterruptDeadline(trap []byte, deadline time.Time) (func(), error) {
	if len(trap) < 4 {
		return func() {}, nil
	}
	if err := ensureInterruptHandler(); err != nil {
		return nil, err
	}
	var cancelAsync func()
	var mu sync.Mutex
	stopped := false
	timer := time.AfterFunc(time.Until(deadline), func() {
		mu.Lock()
		if !stopped {
			cancelAsync = RequestInterruptAsync(trap)
		}
		mu.Unlock()
	})
	return func() {
		timer.Stop()
		mu.Lock()
		stopped = true
		c := cancelAsync
		mu.Unlock()
		if c != nil {
			c()
		}
	}, nil
}

// HostInterruptSupported reports whether this build can asynchronously unwind
// a running Wasm activation without cooperative loop safepoints.
func HostInterruptSupported() bool { return true }
