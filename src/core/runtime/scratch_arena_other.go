// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !((darwin && ((amd64 && !tinygo) || arm64)) || (linux && (amd64 || arm64 || (riscv64 && !tinygo && !wago_target_tinygo))))

package runtime

import (
	"fmt"
	"unsafe"
)

// ScratchArena is the portable fallback for Arena A on platforms without
// direct Unix mmap+madvise reclaim.
type ScratchArena struct {
	mem        []byte
	off        int
	highWater  int
	dirtyWater int
}

func NewScratchArena(capacity int) (*ScratchArena, error) {
	if capacity <= 0 {
		return nil, fmt.Errorf("jit: non-positive scratch arena capacity %d", capacity)
	}
	return &ScratchArena{mem: make([]byte, capacity)}, nil
}

func (a *ScratchArena) Alloc(n int) []byte { return a.AllocAligned(n, 8) }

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

func (a *ScratchArena) Used() int {
	if a == nil {
		return 0
	}
	return a.off
}

func (a *ScratchArena) HighWater() int {
	if a == nil {
		return 0
	}
	return a.highWater
}

func (a *ScratchArena) Capacity() int {
	if a == nil {
		return 0
	}
	return len(a.mem)
}

func (a *ScratchArena) Reset() {
	if a != nil {
		a.off = 0
	}
}

func (a *ScratchArena) Mark() int {
	if a == nil {
		return 0
	}
	return a.off
}

func (a *ScratchArena) Rewind(mark int) {
	if a != nil && mark >= 0 && mark <= a.off {
		a.off = mark
	}
}

func (a *ScratchArena) Reclaim() {
	if a != nil {
		a.off = 0
		a.highWater = 0
	}
}

func (a *ScratchArena) RawBytes() []byte             { return nil }
func (a *ScratchArena) ReclaimRange(off, length int) {}

func (a *ScratchArena) Close() error {
	if a != nil {
		a.mem = nil
		a.off = 0
		a.highWater = 0
		a.dirtyWater = 0
	}
	return nil
}
