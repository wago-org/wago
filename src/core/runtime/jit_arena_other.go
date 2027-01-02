// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)) && !((darwin && (arm64 || amd64) && (!tinygo || !wago_minimal)) || (linux && (((amd64 || arm64) && (!tinygo || !wago_minimal)) || (riscv64 && !tinygo && !wago_target_tinygo))))

package runtime

import (
	"fmt"
	"sync"
	"unsafe"
)

// JITArena portable fallback for non-Darwin-ARM64 targets.
type JITArena struct {
	mu     sync.Mutex
	chunks [][]byte
	total  int
	closed bool
}

func NewJITArena(int) (*JITArena, error) {
	return &JITArena{}, nil
}

func (a *JITArena) Emit(maxBytes, _ int, writeFn func(dst []byte) (int, error)) (uintptr, int, error) {
	if maxBytes <= 0 {
		return 0, 0, fmt.Errorf("jit: non-positive emit reservation %d", maxBytes)
	}
	buf := make([]byte, maxBytes)
	n, err := writeFn(buf)
	if err != nil {
		return 0, 0, err
	}
	if n <= 0 || n > maxBytes {
		return 0, 0, fmt.Errorf("jit: emit wrote %d bytes (limit %d)", n, maxBytes)
	}
	addr, err := a.PublishBytes(buf[:n], 16)
	return addr, n, err
}

func (a *JITArena) PublishBytes(code []byte, _ int) (uintptr, error) {
	if len(code) == 0 {
		return 0, fmt.Errorf("jit: empty code publish")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, fmt.Errorf("jit: arena closed")
	}
	mem, err := mmapExec(code)
	if err != nil {
		return 0, err
	}
	a.chunks = append(a.chunks, mem)
	a.total += len(code)
	return uintptr(unsafe.Pointer(&mem[0])), nil
}

func (a *JITArena) ReserveBase() (uintptr, error) {
	return 0, fmt.Errorf("jit: contiguous MAP_JIT slab unsupported on this platform")
}

func (a *JITArena) Base() uintptr { return 0 }

func (a *JITArena) PublishBatchAtOffset(int, int, func([]byte, int) (int, error)) (int, int, error) {
	return 0, 0, fmt.Errorf("jit: contiguous MAP_JIT slab unsupported on this platform")
}

func (a *JITArena) PatchWordAt(int, uint32) error {
	return fmt.Errorf("jit: contiguous MAP_JIT slab unsupported on this platform")
}

func (a *JITArena) UsedBytes() int {
	a.mu.Lock()
	n := a.total
	a.mu.Unlock()
	return n
}

func (a *JITArena) SlabCount() int {
	a.mu.Lock()
	n := len(a.chunks)
	a.mu.Unlock()
	return n
}

func (a *JITArena) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	var firstErr error
	for _, mem := range a.chunks {
		if err := munmap(mem); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	a.chunks = nil
	a.total = 0
	return firstErr
}
