// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build darwin && !tinygo

package runtime

import (
	"fmt"
	"math/bits"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// CoWMemoryBacking holds an immutable linear-memory image backed by an unlinked
// temporary file descriptor so Darwin's VM subsystem shares physical pages via
// MAP_PRIVATE|MAP_FIXED Copy-on-Write across forked instances.
type CoWMemoryBacking struct {
	mu       sync.RWMutex
	file     *os.File
	fallback []byte
	size     int
	maxPages uint32
	closed   bool
}

// NewCoWMemoryBacking captures src into an immutable kernel-shareable backing.
func NewCoWMemoryBacking(src []byte, maxPages uint32) (*CoWMemoryBacking, error) {
	b := &CoWMemoryBacking{
		size:     len(src),
		maxPages: maxPages,
	}
	if len(src) == 0 {
		return b, nil
	}
	// Create an unlinked temp file so the OS reclaims it automatically on close
	// or process crash while keeping its UBC page-cache inode alive for MAP_PRIVATE CoW.
	f, err := os.CreateTemp("", "wago-snap-*")
	if err == nil {
		_ = os.Remove(f.Name())
		if _, werr := f.Write(src); werr == nil {
			b.file = f
			return b, nil
		}
		_ = f.Close()
	}
	buf := make([]byte, len(src))
	copy(buf, src)
	b.fallback = buf
	return b, nil
}

// Size returns the captured logical linear-memory byte length.
func (b *CoWMemoryBacking) Size() int { return b.size }

// MaxPages returns the memory's maximum Wasm page limit.
func (b *CoWMemoryBacking) MaxPages() uint32 { return b.maxPages }

// CoWBacked reports whether this snapshot uses kernel Copy-on-Write mapping.
func (b *CoWMemoryBacking) CoWBacked() bool {
	b.mu.RLock()
	ok := !b.closed && b.file != nil
	b.mu.RUnlock()
	return ok
}

// Close releases the backing file descriptor. Existing MAP_PRIVATE mappings in
// forked instances retain kernel references to the backing pages and stay valid.
func (b *CoWMemoryBacking) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	b.fallback = nil
	if b.file != nil {
		f := b.file
		b.file = nil
		return f.Close()
	}
	return nil
}

// ReadBytes returns a fresh copy of the full snapshot linear-memory contents.
func (b *CoWMemoryBacking) ReadBytes() ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return nil, fmt.Errorf("runtime: CoW snapshot backing is closed")
	}
	out := make([]byte, b.size)
	if b.size == 0 {
		return out, nil
	}
	if b.file != nil {
		if _, err := b.file.ReadAt(out, 0); err != nil {
			return nil, fmt.Errorf("cow readAt: %w", err)
		}
		return out, nil
	}
	copy(out, b.fallback)
	return out, nil
}

// ApplyCoWBacking maps or restores b into j, discarding any previously dirtied
// pages and restoring j's logical size caches.
func (j *JobMemory) ApplyCoWBacking(b *CoWMemoryBacking) error {
	if j == nil || b == nil {
		return fmt.Errorf("runtime: nil JobMemory or CoWMemoryBacking")
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return fmt.Errorf("runtime: CoW snapshot backing is closed")
	}

	snapBytes := b.size

	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()

	oldUsed := 0
	if cur := j.curBytes(); cur > 0 {
		oldUsed = roundUpPage(cur)
	}
	// Surgical dirty-page-only restore fast path: when j is already CoW-backed
	// by this exact snapshot with hardware dirty tracking active and unchanged
	// memory size, revert ONLY the pages actually dirtied (0 syscalls if read-only!).
	if j.reserveBase != 0 && j.cowSource == b && j.dirtyTracked == snapBytes && oldUsed == snapBytes && len(j.dirtyBitmap) > 0 && b.file != nil {
		dirtyCount := 0
		for wi := range j.dirtyBitmap {
			dirtyCount += bits.OnesCount64(atomic.LoadUint64(&j.dirtyBitmap[wi]))
		}
		if dirtyCount == 0 {
			return nil
		}
		if dirtyCount <= 16 {
			linBase := j.reserveBase + uintptr(j.linOff)
			ps := pageSize
			trackedPages := snapBytes / ps
			ok := true
			for wi := range j.dirtyBitmap {
				w := atomic.SwapUint64(&j.dirtyBitmap[wi], 0)
				for w != 0 {
					bit := bits.TrailingZeros64(w)
					idx := wi*64 + bit
					if idx < trackedPages {
						off := uintptr(idx * ps)
						_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, linBase+off, uintptr(ps),
							syscall.PROT_READ,
							syscall.MAP_PRIVATE|syscall.MAP_FIXED,
							b.file.Fd(), off)
						if errno != 0 {
							ok = false
							break
						}
					}
					w &= w - 1
				}
				if !ok {
					break
				}
			}
			if ok {
				return nil
			}
		}
	}
	j.clearDirtyTrackingLocked()
	if j.reserveBase != 0 {
		linBase := j.reserveBase + uintptr(j.linOff)
		snapAligned := 0
		if snapBytes > 0 {
			snapAligned = roundUpPage(snapBytes)
		}
		oldExtent := oldUsed
		if j.linLen > oldExtent {
			oldExtent = roundUpPage(j.linLen)
		}
		if oldExtent > snapAligned {
			tailSlice := unsafe.Slice((*byte)(offHeapPointer(linBase+uintptr(snapAligned))), oldExtent-snapAligned)
			if err := syscall.Mprotect(tailSlice, syscall.PROT_READ|syscall.PROT_WRITE); err == nil {
				_ = madviseDontNeed(tailSlice)
			}
			if err := syscall.Mprotect(tailSlice, syscall.PROT_NONE); err != nil {
				return fmt.Errorf("cow restore re-guard tail: %w", err)
			}
		}
		if snapBytes > 0 {
			if b.file != nil && linBase&uintptr(pageSize-1) == 0 && snapBytes&(pageSize-1) == 0 {
				_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, linBase, uintptr(snapBytes),
					syscall.PROT_READ|syscall.PROT_WRITE,
					syscall.MAP_PRIVATE|syscall.MAP_FIXED,
					b.file.Fd(), 0)
				if errno != 0 {
					return fmt.Errorf("cow mmap fixed: %w", errno)
				}
				j.cowBacked = true
				j.cowSource = b
			} else {
				if snapAligned > j.linLen {
					dst := unsafe.Slice((*byte)(offHeapPointer(linBase)), snapAligned)
					if err := syscall.Mprotect(dst, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
						return fmt.Errorf("cow restore commit: %w", err)
					}
				}
				dst := unsafe.Slice((*byte)(offHeapPointer(linBase)), snapBytes)
				if b.fallback != nil {
					copy(dst, b.fallback)
				} else if b.file != nil {
					if _, err := b.file.ReadAt(dst, 0); err != nil {
						return fmt.Errorf("cow restore read: %w", err)
					}
				}
				if snapAligned > snapBytes {
					clear(unsafe.Slice((*byte)(offHeapPointer(linBase+uintptr(snapBytes))), snapAligned-snapBytes))
				}
			}
		}
		j.mem = unsafe.Slice(&j.mem[0], j.linOff+snapBytes)
		j.linLen = snapBytes
		j.hostCommitted.Store(uint64(snapBytes))
		j.putU32(offActualLinMemByteSize, uint32(snapBytes))
		j.putU64(offActualLinMemByteSize64, uint64(snapBytes))
		j.putU32(offLinMemWasmSize, uint32(uint64(snapBytes)>>j.PageSizeLog2()))
		j.putU32(offMaxLinMemPages, b.maxPages)
		return nil
	}

	// Classic non-guarded JobMemory.
	if snapBytes > j.linLen {
		return fmt.Errorf("runtime: snapshot size %d exceeds classic JobMemory capacity %d", snapBytes, j.linLen)
	}
	linBase := uintptr(unsafe.Pointer(&j.mem[j.linOff]))
	if snapBytes > 0 {
		if b.file != nil && linBase&uintptr(pageSize-1) == 0 && snapBytes&(pageSize-1) == 0 {
			_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, linBase, uintptr(snapBytes),
				syscall.PROT_READ|syscall.PROT_WRITE,
				syscall.MAP_PRIVATE|syscall.MAP_FIXED,
				b.file.Fd(), 0)
			if errno != 0 {
				return fmt.Errorf("cow classic mmap fixed: %w", errno)
			}
			j.cowBacked = true
		} else {
			dst := j.mem[j.linOff : j.linOff+snapBytes]
			if b.fallback != nil {
				copy(dst, b.fallback)
			} else if b.file != nil {
				if _, err := b.file.ReadAt(dst, 0); err != nil {
					return fmt.Errorf("cow classic read: %w", err)
				}
			}
		}
	}
	if oldUsed > snapBytes && oldUsed <= j.linLen {
		clear(j.mem[j.linOff+snapBytes : j.linOff+oldUsed])
	}
	j.putU32(offActualLinMemByteSize, uint32(snapBytes))
	j.putU64(offActualLinMemByteSize64, uint64(snapBytes))
	j.putU32(offLinMemWasmSize, uint32(uint64(snapBytes)>>j.PageSizeLog2()))
	j.putU32(offMaxLinMemPages, b.maxPages)
	return nil
}
