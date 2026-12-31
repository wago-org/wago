// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (darwin && ((amd64 && !tinygo) || arm64)) || (linux && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo)))

package runtime

import (
	"fmt"
	goruntime "runtime"
	"sync"
	"unsafe"
)

const maxCachedScratchArenaBytes = 8 << 20

type cachedScratchSlot struct {
	mem        []byte
	dirtyWater int
}

var scratchArenaCache struct {
	mu    sync.Mutex
	slots [2]cachedScratchSlot
}

func acquireScratchArenaMem(capacity int) ([]byte, int, error) {
	need := roundUpPage(capacity)
	if enableMmapReuseCache && need <= maxCachedScratchArenaBytes {
		scratchArenaCache.mu.Lock()
		bestIdx := -1
		for i := range scratchArenaCache.slots {
			m := scratchArenaCache.slots[i].mem
			if len(m) >= need && (bestIdx < 0 || len(m) < len(scratchArenaCache.slots[bestIdx].mem)) {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			slot := scratchArenaCache.slots[bestIdx]
			scratchArenaCache.slots[bestIdx] = cachedScratchSlot{}
			scratchArenaCache.mu.Unlock()
			return slot.mem, slot.dirtyWater, nil
		}
		scratchArenaCache.mu.Unlock()
	}
	mem, err := mmapRW(capacity)
	return mem, 0, err
}

func releaseScratchArenaMem(mem []byte, dirtyWater int) error {
	if len(mem) == 0 {
		return nil
	}
	if enableMmapReuseCache && len(mem) <= maxCachedScratchArenaBytes {
		scratchArenaCache.mu.Lock()
		replaceIdx := -1
		for i := range scratchArenaCache.slots {
			if scratchArenaCache.slots[i].mem == nil {
				replaceIdx = i
				break
			}
			if len(mem) > len(scratchArenaCache.slots[i].mem) && (replaceIdx < 0 || len(scratchArenaCache.slots[i].mem) < len(scratchArenaCache.slots[replaceIdx].mem)) {
				replaceIdx = i
			}
		}
		if replaceIdx >= 0 {
			prev := scratchArenaCache.slots[replaceIdx].mem
			scratchArenaCache.slots[replaceIdx] = cachedScratchSlot{mem: mem, dirtyWater: dirtyWater}
			scratchArenaCache.mu.Unlock()
			if prev != nil {
				return munmap(prev)
			}
			return nil
		}
		scratchArenaCache.mu.Unlock()
	}
	return munmap(mem)
}

// ScratchArena is Railshot v2's off-heap Arena A: a zero-Go-pointer bump
// allocator over anonymous mmap memory. Reset is O(1) between functions and
// Reclaim returns physical pages to the OS after compile bursts.
type ScratchArena struct {
	mem        []byte
	off        int
	highWater  int
	dirtyWater int
}

// NewScratchArena reserves an off-heap scratch arena of at least capacity bytes.
// Physical pages are not faulted until written.
func NewScratchArena(capacity int) (*ScratchArena, error) {
	if capacity <= 0 {
		return nil, fmt.Errorf("jit: non-positive scratch arena capacity %d", capacity)
	}
	mem, dirtyWater, err := acquireScratchArenaMem(capacity)
	if err != nil {
		return nil, err
	}
	return &ScratchArena{mem: mem, dirtyWater: dirtyWater}, nil
}

// Alloc reserves n bytes aligned to 8 bytes. Returns nil if capacity is exceeded.
func (a *ScratchArena) Alloc(n int) []byte {
	return a.AllocAligned(n, 8)
}

// AllocAligned reserves n bytes aligned to align (must be a power of two).
// Returns nil if the arena does not have enough remaining capacity.
func (a *ScratchArena) AllocAligned(n, align int) []byte {
	if a == nil || n < 0 {
		return nil
	}
	if align <= 1 {
		align = 1
	}
	mask := align - 1
	start := (a.off + mask) &^ mask
	end := start + n
	if end < start || end > len(a.mem) {
		return nil
	}
	a.off = end
	if end > a.highWater {
		a.highWater = end
	}
	if end > a.dirtyWater {
		a.dirtyWater = end
	}
	return a.mem[start:end:end]
}

// AllocAlignedZeroed reserves n zeroed bytes aligned to align. Bytes beyond
// dirtyWater are freshly mapped zero pages from the OS and need no clearing.
func (a *ScratchArena) AllocAlignedZeroed(n, align int) []byte {
	if a == nil || n < 0 {
		return nil
	}
	prevDirty := a.dirtyWater
	buf := a.AllocAligned(n, align)
	if buf == nil {
		return nil
	}
	start := a.off - n
	if start < prevDirty {
		zeroEnd := n
		if prevDirty-start < zeroEnd {
			zeroEnd = prevDirty - start
		}
		clear(buf[:zeroEnd])
	}
	return buf
}

// TryExtend grows the most recently allocated slice in-place by extra bytes if
// endPtr matches the arena's current bump tip and capacity allows.
func (a *ScratchArena) TryExtend(endPtr uintptr, extra int) bool {
	if a == nil || extra <= 0 || len(a.mem) == 0 || a.off <= 0 || a.off > len(a.mem) {
		return false
	}
	tip := uintptr(unsafe.Pointer(&a.mem[0])) + uintptr(a.off)
	if endPtr != tip {
		return false
	}
	end := a.off + extra
	if end < a.off || end > len(a.mem) {
		return false
	}
	a.off = end
	if end > a.highWater {
		a.highWater = end
	}
	if end > a.dirtyWater {
		a.dirtyWater = end
	}
	return true
}

// Used returns the current bump offset in bytes.
func (a *ScratchArena) Used() int {
	if a == nil {
		return 0
	}
	return a.off
}

// HighWater returns the peak byte offset touched since the last Reclaim.
func (a *ScratchArena) HighWater() int {
	if a == nil {
		return 0
	}
	return a.highWater
}

// Capacity returns the total virtual byte reservation of the arena.
func (a *ScratchArena) Capacity() int {
	if a == nil {
		return 0
	}
	return len(a.mem)
}

// Reset rewinds the bump pointer to 0 in O(1) without unmapping or syscalls.
func (a *ScratchArena) Reset() {
	if a == nil {
		return
	}
	a.off = 0
}

// Mark returns the current bump offset for a subsequent Rewind.
func (a *ScratchArena) Mark() int {
	if a == nil {
		return 0
	}
	return a.off
}

// Rewind restores the bump pointer to an earlier Mark without syscalls.
func (a *ScratchArena) Rewind(mark int) {
	if a != nil && mark >= 0 && mark <= a.off {
		a.off = mark
	}
}

// Reclaim resets the arena and returns all touched physical pages to the OS.
// On Darwin this re-maps anonymous pages via MAP_FIXED (zeroing and dropping
// resident RSS immediately); on Linux it uses MADV_DONTNEED.
func (a *ScratchArena) Reclaim() {
	if a == nil || len(a.mem) == 0 {
		return
	}
	a.off = 0
	reclaimEnd := a.highWater
	if (goruntime.GOOS == "linux" || goruntime.GOOS == "darwin") && a.dirtyWater > reclaimEnd {
		reclaimEnd = a.dirtyWater
	}
	if reclaimEnd == 0 {
		return
	}
	end := roundUpPage(reclaimEnd)
	if end > len(a.mem) {
		end = len(a.mem)
	}
	if end > 0 {
		if err := madviseFreeReusable(a.mem[:end]); err == nil {
			a.highWater = 0
			if goruntime.GOOS == "linux" || goruntime.GOOS == "darwin" {
				a.dirtyWater = 0
			}
		}
	} else {
		a.highWater = 0
	}
}

// RawBytes returns the underlying virtual mapping for fixed-offset sub-arenas.
func (a *ScratchArena) RawBytes() []byte {
	if a == nil {
		return nil
	}
	return a.mem
}

// ReclaimRange returns physical pages covering [off, off+length) to the OS.
// Callers must pass page-aligned off (or accept rounding down to a page boundary).
func (a *ScratchArena) ReclaimRange(off, length int) {
	if a == nil || len(a.mem) == 0 || length <= 0 || off < 0 || off >= len(a.mem) {
		return
	}
	end := roundUpPage(off + length)
	if end > len(a.mem) {
		end = len(a.mem)
	}
	if end > off {
		_ = madviseFreeReusable(a.mem[off:end])
	}
}

// Close unmaps the scratch arena and releases all virtual and physical memory.
func (a *ScratchArena) Close() error {
	if a == nil || len(a.mem) == 0 {
		return nil
	}
	mem := a.mem
	dirty := a.dirtyWater
	a.mem = nil
	a.off = 0
	a.highWater = 0
	a.dirtyWater = 0
	return releaseScratchArenaMem(mem, dirty)
}
