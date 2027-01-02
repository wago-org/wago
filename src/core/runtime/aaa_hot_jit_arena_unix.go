// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux && (((amd64 || arm64) && (!tinygo || !wago_minimal)) || (riscv64 && !tinygo && !wago_target_tinygo))) || (darwin && amd64 && (!tinygo || !wago_minimal))

package runtime

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

const defaultJITArenaSlabBytes = 4 << 20 // 4 MiB virtual reservation (0 RSS until touched)

type jitSlab struct {
	mem  []byte
	used int // always page-aligned after each published batch so prior RX pages stay untouched
}

// JITArena is Railshot v2's incremental Executable Arena B on Linux
// (amd64/arm64/riscv64) and Darwin AMD64. It reserves contiguous virtual
// slabs (0 physical RSS until written) and publishes each batch onto fresh
// page-aligned ranges flipped RW -> RX (plus icache sync on arm64/riscv64),
// keeping previously published code permanently RX and at fixed addresses.
type JITArena struct {
	mu       sync.Mutex
	slabSize int
	slabs    []jitSlab
	total    int
	closed   bool
}

// NewJITArena creates an incremental executable arena. If slabBytes <= 0,
// defaultJITArenaSlabBytes (4 MiB virtual) is used. No physical pages are
// touched until Publish / Emit is called.
func NewJITArena(slabBytes int) (*JITArena, error) {
	if slabBytes <= 0 {
		slabBytes = defaultJITArenaSlabBytes
	}
	slabSize := roundUpPage(slabBytes)
	return &JITArena{slabSize: slabSize}, nil
}

func (a *JITArena) allocSlabLocked(minBytes int) (*jitSlab, error) {
	size := a.slabSize
	if minBytes > size {
		size = roundUpPage(minBytes)
	}
	mem, err := mmapCodeRW(size)
	if err != nil {
		return nil, fmt.Errorf("jit: map arena (%d bytes): %w", size, err)
	}
	preferSmallCodePages(mem)
	if err := registerExecutableCode(mem); err != nil {
		_ = munmap(mem)
		return nil, fmt.Errorf("jit: register arena: %w", err)
	}
	a.slabs = append(a.slabs, jitSlab{mem: mem})
	return &a.slabs[len(a.slabs)-1], nil
}

func (a *JITArena) ensureSpaceLocked(need int) (*jitSlab, int, error) {
	if len(a.slabs) > 0 {
		s := &a.slabs[len(a.slabs)-1]
		start := s.used
		if start+need <= len(s.mem) {
			return s, start, nil
		}
	}
	s, err := a.allocSlabLocked(need)
	if err != nil {
		return nil, 0, err
	}
	return s, 0, nil
}

// Emit invokes writeFn with a writable destination slice of at least maxBytes,
// flips the touched page range to RX (with icache sync where required), and
// returns the stable executable entry address.
func (a *JITArena) Emit(maxBytes, _ int, writeFn func(dst []byte) (int, error)) (addr uintptr, written int, err error) {
	if maxBytes <= 0 {
		return 0, 0, fmt.Errorf("jit: non-positive emit reservation %d", maxBytes)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, 0, fmt.Errorf("jit: arena closed")
	}
	slab, start, err := a.ensureSpaceLocked(maxBytes)
	if err != nil {
		return 0, 0, err
	}
	dst := slab.mem[start : start+maxBytes : start+maxBytes]
	n, werr := writeFn(dst)
	if werr == nil && (n < 0 || n > maxBytes) {
		werr = fmt.Errorf("jit: emit wrote %d bytes (limit %d)", n, maxBytes)
	}
	if werr != nil {
		return 0, 0, werr
	}
	if n > 0 {
		endPage := start + roundUpPage(n)
		if endPage > len(slab.mem) {
			endPage = len(slab.mem)
		}
		if err := protectCodeRX(slab.mem[start:endPage]); err != nil {
			return 0, 0, fmt.Errorf("jit: protect RX: %w", err)
		}
		addr = uintptr(unsafe.Pointer(&slab.mem[start]))
		slab.used = endPage
		a.total += n
	}
	return addr, n, nil
}

// PublishBytes copies machine code directly into Arena B, flips the touched
// pages to RX, and returns its stable executable address.
func (a *JITArena) PublishBytes(code []byte, align int) (uintptr, error) {
	if len(code) == 0 {
		return 0, fmt.Errorf("jit: empty code publish")
	}
	addr, _, err := a.Emit(len(code), align, func(dst []byte) (int, error) {
		return copy(dst, code), nil
	})
	return addr, err
}

// ReserveBase ensures the first slab is mapped (0 physical RSS until written)
// and returns its fixed base address.
func (a *JITArena) ReserveBase() (uintptr, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, fmt.Errorf("jit: arena closed")
	}
	if len(a.slabs) == 0 {
		if _, err := a.allocSlabLocked(a.slabSize); err != nil {
			return 0, err
		}
	}
	return uintptr(unsafe.Pointer(&a.slabs[0].mem[0])), nil
}

// Base returns the base address of the primary slab, or 0 if unmapped.
func (a *JITArena) Base() uintptr {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.slabs) == 0 || len(a.slabs[0].mem) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&a.slabs[0].mem[0]))
}

// PublishBatchAtOffset writes a batch of functions onto a fresh page-aligned
// range of the primary contiguous slab, lets writeFn patch intra-batch and
// cross-batch relocations inside [startOff, startOff+written), then flips the
// newly written pages to RX (with icache sync where required). Previously
// published pages remain RX throughout.
func (a *JITArena) PublishBatchAtOffset(needBytes, _ int, writeFn func(slab []byte, startOff int) (written int, err error)) (startOff int, written int, err error) {
	if needBytes <= 0 {
		return 0, 0, fmt.Errorf("jit: non-positive batch reservation %d", needBytes)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, 0, fmt.Errorf("jit: arena closed")
	}
	if len(a.slabs) == 0 {
		if _, err := a.allocSlabLocked(max(a.slabSize, roundUpPage(needBytes))); err != nil {
			return 0, 0, err
		}
	}
	s := &a.slabs[0]
	start := s.used
	if start+needBytes > len(s.mem) {
		return 0, 0, fmt.Errorf("jit: primary slab exhausted (%d + %d > %d)", start, needBytes, len(s.mem))
	}
	n, werr := writeFn(s.mem, start)
	if werr == nil && (n < 0 || start+n > len(s.mem)) {
		werr = fmt.Errorf("jit: batch wrote %d bytes past slab limit %d", n, len(s.mem)-start)
	}
	if werr != nil {
		return 0, 0, werr
	}
	if n > 0 {
		endPage := start + roundUpPage(n)
		if endPage > len(s.mem) {
			endPage = len(s.mem)
		}
		if err := protectCodeRX(s.mem[start:endPage]); err != nil {
			return 0, 0, fmt.Errorf("jit: protect batch RX: %w", err)
		}
		s.used = endPage
		a.total += n
	}
	return start, n, nil
}

// PatchWordAt overwrites a 4-byte aligned instruction word at byte offset off
// in the primary slab under W^X protection toggling.
func (a *JITArena) PatchWordAt(off int, word uint32) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || len(a.slabs) == 0 {
		return fmt.Errorf("jit: arena unavailable")
	}
	s := &a.slabs[0]
	if off < 0 || off&3 != 0 || off+4 > len(s.mem) {
		return fmt.Errorf("jit: invalid patch offset %d", off)
	}
	ps := os.Getpagesize()
	pageStart := (off / ps) * ps
	pageEnd := pageStart + ps
	if pageEnd > len(s.mem) {
		pageEnd = len(s.mem)
	}
	page := s.mem[pageStart:pageEnd]
	if err := syscall.Mprotect(page, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return err
	}
	*(*uint32)(unsafe.Pointer(&s.mem[off])) = word
	if err := protectCodeRX(page); err != nil {
		return err
	}
	return nil
}

// PublishedSpan returns a read-only slice over the contiguous published bytes
// of the primary slab together with its base address.
func (a *JITArena) PublishedSpan() ([]byte, uintptr) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || len(a.slabs) == 0 {
		return nil, 0
	}
	s := &a.slabs[0]
	if len(s.mem) == 0 {
		return nil, 0
	}
	base := uintptr(unsafe.Pointer(&s.mem[0]))
	n := s.used
	if n > len(s.mem) {
		n = len(s.mem)
	}
	return s.mem[:n:n], base
}

// UsedBytes returns the total number of executable bytes published so far.
func (a *JITArena) UsedBytes() int {
	a.mu.Lock()
	n := a.total
	a.mu.Unlock()
	return n
}

// SlabCount returns the number of slabs currently mapped.
func (a *JITArena) SlabCount() int {
	a.mu.Lock()
	n := len(a.slabs)
	a.mu.Unlock()
	return n
}

// Close unmaps all slabs owned by this arena.
func (a *JITArena) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	var firstErr error
	for i := range a.slabs {
		unregisterExecutableCode(a.slabs[i].mem)
		if err := munmap(a.slabs[i].mem); err != nil && firstErr == nil {
			firstErr = err
		}
		a.slabs[i].mem = nil
		a.slabs[i].used = 0
	}
	a.slabs = nil
	a.total = 0
	return firstErr
}
