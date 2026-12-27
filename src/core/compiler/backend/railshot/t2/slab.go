// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	goruntime "runtime"
	"sync"
	"unsafe"
)

const (
	slabInitBytes = 32 << 10 // 32 KiB initial contiguous slab
	slabMaxKeep   = 4 << 20  // 4 MiB max retained per pooled slab
)

// Slab is a single-owner contiguous geometric bump allocator for pointer-free
// IR/compiler slices. Allocations return plain Go slices pointing into buf;
// when buf grows, earlier slices remain valid under Go GC / TinyGo bdwgc until
// the function finishes and the slab resets, after which subsequent functions
// allocate at zero-alloc bump-pointer speed with zero per-lookup indirection.
type Slab struct {
	buf       []byte
	off       int
	highWater int
	gen       uint32
}

// SlabMark records a bump position for LIFO Rewind.
type SlabMark struct {
	off int
	gen uint32
}

func newSlab() *Slab {
	return &Slab{buf: make([]byte, slabInitBytes)}
}

// Reset rewinds the slab to offset 0 for reuse by the next function.
func (s *Slab) Reset() {
	s.off = 0
}

// HighWater returns the peak byte offset reached by this slab.
func (s *Slab) HighWater() int {
	return s.highWater
}

// Mark returns the current allocation cursor for paired Rewind.
func (s *Slab) Mark() SlabMark {
	if s == nil {
		return SlabMark{}
	}
	return SlabMark{off: s.off, gen: s.gen}
}

// Rewind restores the slab cursor to m if the backing buffer has not grown
// since m was taken. If the buffer grew, earlier slices live in the old buffer
// and keeping the current cursor is strictly safe.
func (s *Slab) Rewind(m SlabMark) {
	if s == nil {
		return
	}
	if m.gen == s.gen && m.off <= s.off {
		s.off = m.off
	} else if m.off == 0 {
		s.off = 0
	}
}

// AllocAligned reserves n unzeroed bytes aligned to align (power of 2).
func (s *Slab) AllocAligned(n, align int) []byte {
	if s == nil || n <= 0 {
		return nil
	}
	if align < 1 {
		align = 1
	}
	mask := align - 1
	aligned := (s.off + mask) &^ mask
	end := aligned + n
	if end > len(s.buf) {
		newCap := len(s.buf) * 2
		if newCap < slabInitBytes {
			newCap = slabInitBytes
		}
		for newCap < n+align {
			newCap *= 2
		}
		// Allocate a fresh contiguous buffer; any already-returned slices still
		// safely reference the old buffer until the function finishes.
		s.buf = make([]byte, newCap)
		s.gen++
		aligned = 0
		end = n
	}
	s.off = end
	if end > s.highWater {
		s.highWater = end
	}
	return s.buf[aligned:end:end]
}

// AllocAlignedZeroed reserves n zeroed bytes aligned to align (power of 2).
func (s *Slab) AllocAlignedZeroed(n, align int) []byte {
	b := s.AllocAligned(n, align)
	if len(b) > 0 {
		clear(b)
	}
	return b
}

// SlabMake allocates a zeroed slice of n pointer-free T elements from s.
func SlabMake[T any](s *Slab, n int) []T {
	if n <= 0 {
		return nil
	}
	var zero T
	elemSize := int(unsafe.Sizeof(zero))
	align := int(unsafe.Alignof(zero))
	if s != nil && elemSize > 0 && n <= (1<<30)/elemSize {
		if buf := s.AllocAlignedZeroed(n*elemSize, align); len(buf) > 0 {
			return unsafe.Slice((*T)(unsafe.Pointer(&buf[0])), n)
		}
	}
	return make([]T, n)
}

// SlabMakeNoZero allocates an unzeroed slice of n pointer-free T elements from s.
// Callers must initialize every element before reading.
func SlabMakeNoZero[T any](s *Slab, n int) []T {
	if n <= 0 {
		return nil
	}
	var zero T
	elemSize := int(unsafe.Sizeof(zero))
	align := int(unsafe.Alignof(zero))
	if s != nil && elemSize > 0 && n <= (1<<30)/elemSize {
		if buf := s.AllocAligned(n*elemSize, align); len(buf) > 0 {
			return unsafe.Slice((*T)(unsafe.Pointer(&buf[0])), n)
		}
	}
	return make([]T, n)
}

// SlabCap allocates a length-0 slice with capacity capN of pointer-free T elements from s.
func SlabCap[T any](s *Slab, capN int) []T {
	if capN <= 0 {
		return nil
	}
	return SlabMakeNoZero[T](s, capN)[:0]
}

type slabPair struct {
	main *Slab
	tmp  *Slab
}

var slabPool struct {
	mu    sync.Mutex
	pairs []slabPair
}

func slabPoolMax() int {
	n := goruntime.GOMAXPROCS(0)
	if n < 2 {
		return 2
	}
	if n > 16 {
		return 16
	}
	return n
}

// AcquireSlabPair returns a reset (main, tmp) geometric slab pair from the pool.
func AcquireSlabPair() (main, tmp *Slab) {
	slabPool.mu.Lock()
	if n := len(slabPool.pairs); n > 0 {
		p := slabPool.pairs[n-1]
		slabPool.pairs[n-1] = slabPair{}
		slabPool.pairs = slabPool.pairs[:n-1]
		main, tmp = p.main, p.tmp
	}
	slabPool.mu.Unlock()
	if main != nil {
		main.Reset()
	} else {
		main = newSlab()
	}
	if tmp != nil {
		tmp.Reset()
	} else {
		tmp = newSlab()
	}
	return main, tmp
}

// ReleaseSlabPair returns a (main, tmp) slab pair to the pool, shrinking any
// oversized buffers (> 4 MiB) so giant functions do not pin memory permanently.
func ReleaseSlabPair(main, tmp *Slab) {
	shrink := func(s *Slab) {
		if s == nil {
			return
		}
		if len(s.buf) > slabMaxKeep {
			s.buf = make([]byte, slabInitBytes)
			s.gen++
			s.highWater = 0
		}
		s.off = 0
	}
	shrink(main)
	shrink(tmp)
	if main != nil && tmp != nil {
		maxKeep := slabPoolMax()
		slabPool.mu.Lock()
		if len(slabPool.pairs) < maxKeep {
			slabPool.pairs = append(slabPool.pairs, slabPair{main: main, tmp: tmp})
			slabPool.mu.Unlock()
			return
		}
		slabPool.mu.Unlock()
	}
}
