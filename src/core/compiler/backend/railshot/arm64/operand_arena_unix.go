// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && (darwin || linux)

package arm64

import (
	"runtime"
	"sync/atomic"
	"syscall"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

var pooledOperandArena atomic.Pointer[operandArena]

// Match the AMD64 amortization threshold. This is data scratch, so Darwin
// needs an anonymous read-write mapping without MAP_JIT. On standard Go
// (!tinygo), keep small/medium modules on the reusable Go scratch slice to
// avoid per-module mmap/munmap syscalls (which dominate fast T1 compiles).
func shouldMapOperands(bodyBytes int) bool {
	if retainIdleControlStorage {
		return bodyBytes >= 512<<10
	}
	if runtime.GOOS == "linux" {
		return bodyBytes >= 16<<10
	}
	return bodyBytes >= 8<<10
}

func newOperandArena() *operandArena {
	if a := pooledOperandArena.Swap(nil); a != nil && len(a.mapping) == int(shared.MaxRetainedStackArenaBytes) {
		a.used = 0
		return a
	}
	return newOperandArenaWithLimit(shared.MaxRetainedStackArenaBytes)
}

func newOperandArenaWithLimit(limit uint64) *operandArena {
	mapping, err := syscall.Mmap(-1, 0, int(limit),
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil
	}
	return &operandArena{mapping: mapping}
}

func (arena *operandArena) close() {
	if arena == nil || len(arena.mapping) == 0 {
		return
	}
	if len(arena.mapping) == int(shared.MaxRetainedStackArenaBytes) {
		arena.used = 0
		if pooledOperandArena.CompareAndSwap(nil, arena) {
			return
		}
	}
	if err := syscall.Munmap(arena.mapping); err != nil {
		setOperandArenaFinalizer(arena, finalizeOperandArena)
		return
	}
	arena.mapping = nil
}

func finalizeOperandArena(arena *operandArena) { _ = syscall.Munmap(arena.mapping) }
