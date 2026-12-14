// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && arm64 && tinygo

package runtime

/*
#include <pthread.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/ucontext.h>

typedef struct {
	uintptr_t start;
	uintptr_t end;
} wago_exec_range;

typedef struct {
	uintptr_t trap;
	pthread_t tid;
	uintptr_t active;
	uint32_t acked;
} wago_interrupt_slot;

#define WAGO_MAX_EXEC_RANGES 4096
#define WAGO_MAX_INTERRUPT_SLOTS 64

static wago_exec_range wago_exec_ranges[WAGO_MAX_EXEC_RANGES];
static wago_interrupt_slot wago_interrupt_slots[WAGO_MAX_INTERRUPT_SLOTS];
static struct sigaction wago_interrupt_action;
static int wago_interrupt_installed = 0;

__attribute__((naked)) static void wago_interrupt_exit(void) {
	__asm__ volatile (
		"ldur x10, [x9, #-24]\n"
		"mov sp, x10\n"
		"ldur x10, [x9, #-32]\n"
		"br x10\n");
}

static void wago_interrupt_signal(int sig, siginfo_t *info, void *opaque) {
	(void)sig;
	(void)info;
	ucontext_t *context = (ucontext_t *)opaque;
	_STRUCT_ARM_THREAD_STATE64 *state = &context->uc_mcontext->__ss;
	uintptr_t pc = (uintptr_t)__darwin_arm_thread_state64_get_pc(*state);
	int in_code = 0;
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		uintptr_t s = __atomic_load_n(&wago_exec_ranges[i].start, __ATOMIC_ACQUIRE);
		if (s > 1 && pc >= s && pc < wago_exec_ranges[i].end) {
			in_code = 1;
			break;
		}
	}
	if (!in_code) {
		return;
	}
	uintptr_t owner = state->__x[26];
	if (owner < 104) {
		return;
	}
	uint32_t *cell = *(uint32_t **)(owner - 104);
	if (cell == NULL) {
		return;
	}
	if (__atomic_load_n(cell, __ATOMIC_ACQUIRE) != 12) {
		return;
	}
	uintptr_t trap_addr = (uintptr_t)cell;
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		if (__atomic_load_n(&wago_interrupt_slots[i].trap, __ATOMIC_ACQUIRE) == trap_addr) {
			__atomic_store_n(&wago_interrupt_slots[i].acked, 1, __ATOMIC_RELEASE);
		}
	}
	state->__x[9] = owner;
	__darwin_arm_thread_state64_set_pc_fptr(*state, &wago_interrupt_exit);
}

static int wago_ensure_interrupt_handler(void) {
	if (__atomic_load_n(&wago_interrupt_installed, __ATOMIC_ACQUIRE)) {
		return 0;
	}
	wago_interrupt_action.sa_sigaction = wago_interrupt_signal;
	wago_interrupt_action.sa_flags = SA_SIGINFO | SA_ONSTACK | SA_RESTART;
	sigfillset(&wago_interrupt_action.sa_mask);
	if (sigaction(SIGUSR2, &wago_interrupt_action, NULL) != 0) {
		return -1;
	}
	__atomic_store_n(&wago_interrupt_installed, 1, __ATOMIC_RELEASE);
	return 0;
}

static int wago_register_exec_range(uintptr_t start, uintptr_t end) {
	if (start <= 1) {
		return -1;
	}
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		uintptr_t expected = 0;
		if (__atomic_compare_exchange_n(&wago_exec_ranges[i].start, &expected, 1, 0, __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
			wago_exec_ranges[i].end = end;
			__atomic_store_n(&wago_exec_ranges[i].start, start, __ATOMIC_RELEASE);
			return 0;
		}
	}
	return -1;
}

static void wago_unregister_exec_range(uintptr_t start, uintptr_t end) {
	for (int i = 0; i < WAGO_MAX_EXEC_RANGES; i++) {
		if (__atomic_load_n(&wago_exec_ranges[i].start, __ATOMIC_ACQUIRE) == start &&
		    wago_exec_ranges[i].end == end) {
			wago_exec_ranges[i].end = 0;
			__atomic_store_n(&wago_exec_ranges[i].start, 0, __ATOMIC_RELEASE);
			return;
		}
	}
}

static int wago_begin_interrupt_slot(uintptr_t trap) {
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		uintptr_t expected = 0;
		if (__atomic_compare_exchange_n(&wago_interrupt_slots[i].trap, &expected, trap, 0, __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
			return i;
		}
	}
	return -1;
}

static void wago_enter_interrupt_slot(int idx) {
	if (idx < 0 || idx >= WAGO_MAX_INTERRUPT_SLOTS) return;
	__atomic_store_n(&wago_interrupt_slots[idx].acked, 0, __ATOMIC_RELAXED);
	wago_interrupt_slots[idx].tid = pthread_self();
	__atomic_store_n(&wago_interrupt_slots[idx].active, 1, __ATOMIC_RELEASE);
}

static void wago_leave_interrupt_slot(int idx) {
	if (idx < 0 || idx >= WAGO_MAX_INTERRUPT_SLOTS) return;
	__atomic_store_n(&wago_interrupt_slots[idx].active, 0, __ATOMIC_RELEASE);
}

static void wago_close_interrupt_slot(int idx) {
	if (idx < 0 || idx >= WAGO_MAX_INTERRUPT_SLOTS) return;
	__atomic_store_n(&wago_interrupt_slots[idx].active, 0, __ATOMIC_RELEASE);
	__atomic_store_n(&wago_interrupt_slots[idx].trap, 0, __ATOMIC_RELEASE);
}

static int wago_interrupt_trap_acked(uintptr_t trap) {
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		if (__atomic_load_n(&wago_interrupt_slots[i].trap, __ATOMIC_ACQUIRE) == trap &&
		    __atomic_load_n(&wago_interrupt_slots[i].acked, __ATOMIC_ACQUIRE) != 0) {
			return 1;
		}
	}
	return 0;
}

static int wago_signal_interrupt_trap(uintptr_t trap) {
	if (wago_ensure_interrupt_handler() != 0) {
		return 0;
	}
	int sent = 0;
	for (int i = 0; i < WAGO_MAX_INTERRUPT_SLOTS; i++) {
		if (__atomic_load_n(&wago_interrupt_slots[i].trap, __ATOMIC_ACQUIRE) == trap &&
		    __atomic_load_n(&wago_interrupt_slots[i].active, __ATOMIC_ACQUIRE) != 0) {
			pthread_kill(wago_interrupt_slots[i].tid, SIGUSR2);
			sent = 1;
		}
	}
	return sent;
}
*/
import "C"

import (
	"fmt"
	"sync"
	"time"
	"unsafe"
)

type interruptActivation struct {
	slot int
}

func beginInterruptActivation(trap []byte) (*interruptActivation, error) {
	if len(trap) < 4 {
		return nil, nil
	}
	slot := int(C.wago_begin_interrupt_slot(C.uintptr_t(uintptr(unsafe.Pointer(&trap[0])))))
	if slot < 0 {
		return nil, fmt.Errorf("wago: interrupt activation table full")
	}
	return &interruptActivation{slot: slot}, nil
}

func (a *interruptActivation) enterWasm(uintptr) {
	if a == nil {
		return
	}
	C.wago_enter_interrupt_slot(C.int(a.slot))
}

func (a *interruptActivation) leaveWasm() {
	if a == nil {
		return
	}
	C.wago_leave_interrupt_slot(C.int(a.slot))
}

func (a *interruptActivation) close() {
	if a == nil {
		return
	}
	C.wago_close_interrupt_slot(C.int(a.slot))
}

func registerExecutableCode(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	start := uintptr(unsafe.Pointer(&mem[0]))
	if C.wago_register_exec_range(C.uintptr_t(start), C.uintptr_t(start+uintptr(len(mem)))) != 0 {
		return fmt.Errorf("wago: executable code range table full")
	}
	return nil
}

func unregisterExecutableCode(mem []byte) {
	if len(mem) == 0 {
		return
	}
	start := uintptr(unsafe.Pointer(&mem[0]))
	C.wago_unregister_exec_range(C.uintptr_t(start), C.uintptr_t(start+uintptr(len(mem))))
}

func RequestInterrupt(trap []byte) {
	if len(trap) < 4 {
		return
	}
	storeTrap(trap, uint32(TrapInterrupted))
	C.wago_signal_interrupt_trap(C.uintptr_t(uintptr(unsafe.Pointer(&trap[0]))))
}

const _ = uint(TrapInterrupted-12) + uint(12-TrapInterrupted)

func RequestInterruptAsync(trap []byte) func() {
	if len(trap) < 4 {
		return func() {}
	}
	storeTrap(trap, uint32(TrapInterrupted))
	trapPtr := uintptr(unsafe.Pointer(&trap[0]))
	done := make(chan struct{})
	stopped := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(stopped)
		retry := time.NewTicker(50 * time.Microsecond)
		defer retry.Stop()
		for {
			C.wago_signal_interrupt_trap(C.uintptr_t(trapPtr))
			if C.wago_interrupt_trap_acked(C.uintptr_t(trapPtr)) != 0 {
				return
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

func SetInterruptDeadline(trap []byte, deadline time.Time) (func(), error) {
	return func() {}, nil
}

func HostInterruptSupported() bool { return true }
