// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && (amd64 || arm64 || (riscv64 && !wago_target_tinygo))

package runtime

import (
	"fmt"
	"math/bits"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	linuxMFDCloexec      = 0x0001
	linuxMFDAllowSealing = 0x0002
	linuxFAddSeals       = 1033
	linuxFSealSeal       = 0x0001
	linuxFSealShrink     = 0x0002
	linuxFSealGrow       = 0x0004
	linuxFSealWrite      = 0x0008
)

func linuxMemfdCreateSyscall() uintptr {
	switch goruntime.GOARCH {
	case "amd64":
		return 319
	case "arm64", "riscv64":
		return 279
	default:
		return 0
	}
}

// CoWMemoryBacking holds an immutable linear-memory image backed by a sealed
// Linux memfd (with automatic byte-slice fallback if memfd_create is blocked).
// Mapping it into a JobMemory via MAP_PRIVATE|MAP_FIXED shares physical RAM
// across arbitrarily many forked instances until a guest writes to a page.
type CoWMemoryBacking struct {
	mu       sync.RWMutex
	fd       int
	fallback []byte
	size     int
	maxPages uint32
	closed   bool
}

// NewCoWMemoryBacking captures src into an immutable kernel-shareable backing.
func NewCoWMemoryBacking(src []byte, maxPages uint32) (*CoWMemoryBacking, error) {
	b := &CoWMemoryBacking{
		fd:       -1,
		size:     len(src),
		maxPages: maxPages,
	}
	if len(src) == 0 {
		return b, nil
	}
	sysno := linuxMemfdCreateSyscall()
	if sysno != 0 {
		name := []byte("wago-snap\x00")
		fd, _, errno := syscall.Syscall(sysno, uintptr(unsafe.Pointer(&name[0])),
			linuxMFDCloexec|linuxMFDAllowSealing, 0)
		if errno == 0 {
			if err := writeAllFD(int(fd), src); err == nil {
				seals := uintptr(linuxFSealSeal | linuxFSealShrink | linuxFSealGrow | linuxFSealWrite)
				_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, linuxFAddSeals, seals)
				b.fd = int(fd)
				return b, nil
			}
			_ = syscall.Close(int(fd))
		}
	}
	// Fallback when memfd_create is unavailable (e.g. strict seccomp).
	buf := make([]byte, len(src))
	copy(buf, src)
	b.fallback = buf
	return b, nil
}

func writeAllFD(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := syscall.Write(fd, data)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Size returns the captured logical linear-memory byte length.
func (b *CoWMemoryBacking) Size() int { return b.size }

// MaxPages returns the memory's maximum Wasm page limit.
func (b *CoWMemoryBacking) MaxPages() uint32 { return b.maxPages }

// CoWBacked reports whether this snapshot uses kernel Copy-on-Write mapping.
func (b *CoWMemoryBacking) CoWBacked() bool {
	b.mu.RLock()
	ok := !b.closed && b.fd >= 0
	b.mu.RUnlock()
	return ok
}

// Close releases the underlying memfd. Existing MAP_PRIVATE mappings in forked
// instances retain kernel references to the backing pages and remain valid.
func (b *CoWMemoryBacking) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	b.fallback = nil
	if b.fd >= 0 {
		fd := b.fd
		b.fd = -1
		return syscall.Close(fd)
	}
	return nil
}

func readAllFD(fd int, dst []byte) error {
	off := int64(0)
	for int(off) < len(dst) {
		n, err := syscall.Pread(fd, dst[off:], off)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return fmt.Errorf("cow pread: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("cow pread: unexpected EOF at %d/%d", off, len(dst))
		}
		off += int64(n)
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
	if b.fd >= 0 {
		if err := readAllFD(b.fd, out); err != nil {
			return nil, err
		}
		return out, nil
	}
	copy(out, b.fallback)
	return out, nil
}

// ApplyCoWBacking maps or restores b into j, discarding any previously dirtied
// pages and restoring j's logical size caches. For guarded memories, pages
// grown beyond b.size are re-guarded with PROT_NONE and reclaimed.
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
	maxBytes := int(uint64(b.maxPages) << j.PageSizeLog2())
	if maxBytes < snapBytes {
		maxBytes = snapBytes
	}

	j.hostViewMu.Lock()
	defer j.hostViewMu.Unlock()

	oldUsed := 0
	if cur := j.curBytes(); cur > 0 {
		oldUsed = roundUpPage(cur)
	}
	// Surgical dirty-page-only restore fast path: when j is already CoW-backed
	// by this exact snapshot with hardware dirty tracking active and unchanged
	// memory size, revert ONLY the pages actually dirtied (0 syscalls if read-only!).
	if j.reserveBase != 0 && j.cowSource == b && j.dirtyTracked == snapBytes && oldUsed == snapBytes && len(j.dirtyBitmap) > 0 && b.fd >= 0 {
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
							uintptr(b.fd), off)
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
			tail := linBase + uintptr(snapAligned)
			tailLen := uintptr(oldExtent - snapAligned)
			if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, tail, tailLen, syscall.PROT_NONE); errno != 0 {
				return fmt.Errorf("cow restore re-guard tail: %w", errno)
			}
			_, _, _ = syscall.Syscall(syscall.SYS_MADVISE, tail, tailLen, syscall.MADV_DONTNEED)
		}
		if snapBytes > 0 {
			if b.fd >= 0 && linBase&uintptr(pageSize-1) == 0 && snapBytes&(pageSize-1) == 0 {
				_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, linBase, uintptr(snapBytes),
					syscall.PROT_READ|syscall.PROT_WRITE,
					syscall.MAP_PRIVATE|syscall.MAP_FIXED,
					uintptr(b.fd), 0)
				if errno != 0 {
					return fmt.Errorf("cow mmap fixed: %w", errno)
				}
				j.cowBacked = true
				j.cowSource = b
			} else {
				if snapAligned > j.linLen {
					if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, linBase, uintptr(snapAligned), syscall.PROT_READ|syscall.PROT_WRITE); errno != 0 {
						return fmt.Errorf("cow restore commit: %w", errno)
					}
				}
				dst := unsafe.Slice((*byte)(offHeapPointer(linBase)), snapBytes)
				if b.fd >= 0 {
					if err := readAllFD(b.fd, dst); err != nil {
						return err
					}
				} else {
					copy(dst, b.fallback)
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
		if b.fd >= 0 && linBase&uintptr(pageSize-1) == 0 && snapBytes&(pageSize-1) == 0 {
			_, _, errno := syscall.Syscall6(syscall.SYS_MMAP, linBase, uintptr(snapBytes),
				syscall.PROT_READ|syscall.PROT_WRITE,
				syscall.MAP_PRIVATE|syscall.MAP_FIXED,
				uintptr(b.fd), 0)
			if errno != 0 {
				return fmt.Errorf("cow classic mmap fixed: %w", errno)
			}
			j.cowBacked = true
		} else {
			dst := j.mem[j.linOff : j.linOff+snapBytes]
			if b.fd >= 0 {
				if err := readAllFD(b.fd, dst); err != nil {
					return err
				}
			} else {
				copy(dst, b.fallback)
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
