// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && amd64 && tinygo && wago_guardpage

package runtime

/*
#define _GNU_SOURCE
#include <errno.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <ucontext.h>

typedef struct {
	uintptr_t start, end, memory, owner;
} wago_guard_region;

typedef struct wago_guard_segment {
	uintptr_t next;
	wago_guard_region entries[256];
} wago_guard_segment;

typedef struct wago_gc_segment {
	uintptr_t next;
	uintptr_t entries[256];
} wago_gc_segment;

static wago_guard_region *wago_regions;
static const uintptr_t *wago_regions_overflow;
static const uintptr_t *wago_gc_regions;
static const uintptr_t *wago_gc_regions_overflow;
static struct sigaction wago_guard_action, wago_previous_segv, wago_previous_bus;

// Restore the native entry frame recorded by enterNative and return directly to
// it. RBX holds the faulting frame's pinned linMem after sigreturn.
__attribute__((naked)) static void wago_guard_exit(void) {
	__asm__ volatile (
		"movq -24(%rbx), %rsp\n"
		"ret\n");
}

// Commit one 64-KiB guest page via raw SYS_mprotect (10) without entering
// TinyGo or libc on the interrupted native stack.
static int wago_commit_page(uintptr_t address) {
	long ret;
	register uintptr_t rdi __asm__("rdi") = address;
	register uintptr_t rsi __asm__("rsi") = 65536;
	register uintptr_t rdx __asm__("rdx") = 3; // PROT_READ|PROT_WRITE
	__asm__ volatile ("syscall"
		: "=a"(ret)
		: "a"(10), "r"(rdi), "r"(rsi), "r"(rdx)
		: "rcx", "r11", "memory");
	return ret < 0 ? 1 : 0;
}

static void wago_guard_signal(int sig, siginfo_t *info, void *opaque) {
	ucontext_t *context = (ucontext_t *)opaque;
	greg_t *gregs = context->uc_mcontext.gregs;
	uintptr_t address = (uintptr_t)info->si_addr;
	uintptr_t owner = (uintptr_t)gregs[REG_RBX];
	uintptr_t shared_base = (uintptr_t)gregs[REG_R15];
	const wago_guard_region *entries = wago_regions;
	const uintptr_t *next_ptr = wago_regions_overflow;
	while (entries != NULL) {
		for (int i = 0; i < 256; i++) {
			const wago_guard_region *region = &entries[i];
			uintptr_t start = __atomic_load_n(&region->start, __ATOMIC_ACQUIRE);
			if (!start || address < start || address >= region->end) {
				continue;
			}
			if (owner != region->owner && !(region->owner == ~(uintptr_t)0 && owner != 0 && shared_base == region->memory)) {
				continue;
			}
			uintptr_t offset = address - region->memory;
			uint32_t trap = 3; // TrapLinMemOutOfBounds
			if (offset < *(uint64_t *)(region->memory - 288)) {
				if (!wago_commit_page(region->memory + (offset & ~(uintptr_t)65535))) {
					return;
				}
				trap = 4; // TrapLinMemCouldNotExtend
			}
			uint32_t *cell = *(uint32_t **)(owner - 104);
			if (cell == NULL) {
				entries = NULL;
				next_ptr = NULL;
				break;
			}
			*cell = trap;
			gregs[REG_RIP] = (greg_t)(uintptr_t)&wago_guard_exit;
			return;
		}
		if (next_ptr == NULL) {
			break;
		}
		uintptr_t seg_addr = __atomic_load_n(next_ptr, __ATOMIC_ACQUIRE);
		if (seg_addr == 0) {
			break;
		}
		wago_guard_segment *seg = (wago_guard_segment *)seg_addr;
		entries = seg->entries;
		next_ptr = &seg->next;
	}
	if (wago_gc_regions != NULL && owner != 0) {
		uintptr_t cage_reg = (uintptr_t)gregs[REG_R12];
		const uintptr_t *gc_entries = wago_gc_regions;
		const uintptr_t *gc_next_ptr = wago_gc_regions_overflow;
		while (gc_entries != NULL) {
			for (int i = 0; i < 256; i++) {
				uintptr_t cage = __atomic_load_n(&gc_entries[i], __ATOMIC_ACQUIRE);
				if (cage == 0 || address < cage || address - cage >= 65536 || cage_reg != cage) {
					continue;
				}
				uint32_t *cell = *(uint32_t **)(owner - 104);
				if (cell == NULL) {
					gc_entries = NULL;
					gc_next_ptr = NULL;
					break;
				}
				*cell = 16; // TrapNullReference
				gregs[REG_RIP] = (greg_t)(uintptr_t)&wago_guard_exit;
				return;
			}
			if (gc_next_ptr == NULL) {
				break;
			}
			uintptr_t seg_addr = __atomic_load_n(gc_next_ptr, __ATOMIC_ACQUIRE);
			if (seg_addr == 0) {
				break;
			}
			wago_gc_segment *seg = (wago_gc_segment *)seg_addr;
			gc_entries = seg->entries;
			gc_next_ptr = &seg->next;
		}
	}
	const struct sigaction *previous = sig == SIGBUS ? &wago_previous_bus : &wago_previous_segv;
	if (previous->sa_flags & SA_RESETHAND) {
		struct sigaction dfl = {0};
		dfl.sa_handler = SIG_DFL;
		sigaction(sig, &dfl, NULL);
	}
	if (previous->sa_flags & SA_SIGINFO) {
		if (previous->sa_sigaction != NULL) {
			previous->sa_sigaction(sig, info, opaque);
		}
	} else if ((uintptr_t)previous->sa_handler > 1) {
		previous->sa_handler(sig);
	} else {
		// Previous disposition was SIG_DFL or SIG_IGN: restore, unblock, and re-raise.
		sigaction(sig, previous, NULL);
		sigset_t unblock;
		sigemptyset(&unblock);
		sigaddset(&unblock, sig);
		sigprocmask(SIG_UNBLOCK, &unblock, NULL);
		raise(sig);
	}
}

static int wago_install_guard(void *regions, void *regions_overflow, void *gc_regions, void *gc_regions_overflow) {
	wago_guard_action.sa_sigaction = wago_guard_signal;
	wago_guard_action.sa_flags = SA_SIGINFO | SA_ONSTACK | SA_RESTART;
	sigemptyset(&wago_guard_action.sa_mask);
	if (sigaction(SIGSEGV, NULL, &wago_previous_segv) ||
	    sigaction(SIGBUS, NULL, &wago_previous_bus)) {
		return errno;
	}
	wago_regions = (wago_guard_region *)regions;
	wago_regions_overflow = (const uintptr_t *)regions_overflow;
	wago_gc_regions = (const uintptr_t *)gc_regions;
	wago_gc_regions_overflow = (const uintptr_t *)gc_regions_overflow;
	if (sigaction(SIGSEGV, &wago_guard_action, NULL)) {
		return errno;
	}
	if (sigaction(SIGBUS, &wago_guard_action, NULL)) {
		int saved_errno = errno;
		sigaction(SIGSEGV, &wago_previous_segv, NULL);
		return saved_errno;
	}
	return 0;
}
*/
import "C"

import (
	"fmt"
	"syscall"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

const (
	_ = uint(abi.ActualLinMemByteSize64Offset - 288)
	_ = uint(288 - abi.ActualLinMemByteSize64Offset)
	_ = uint(abi.TrapCellPtrOffset - 104)
	_ = uint(104 - abi.TrapCellPtrOffset)
	_ = uint(offTrapStackReentry - 24)
	_ = uint(24 - offTrapStackReentry)
	_ = uint(TrapLinMemOutOfBounds - 3)
	_ = uint(3 - TrapLinMemOutOfBounds)
	_ = uint(TrapLinMemCouldNotExtend - 4)
	_ = uint(4 - TrapLinMemCouldNotExtend)
	_ = uint(maxGuardRegions - 256)
	_ = uint(256 - maxGuardRegions)
)

func installLinuxAMD64GuardHandler() error {
	if errno := C.wago_install_guard(
		unsafe.Pointer(&guardRegions[0]),
		unsafe.Pointer(&guardRegionsOverflow),
		unsafe.Pointer(&gcGuardRegions[0]),
		unsafe.Pointer(&gcGuardRegionsOverflow),
	); errno != 0 {
		return fmt.Errorf("install TinyGo Linux amd64 guard handler: %w", syscall.Errno(errno))
	}
	return nil
}
