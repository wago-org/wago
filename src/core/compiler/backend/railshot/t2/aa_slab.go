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

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

const (
	slabInitBytes = 32 << 10  // 32 KiB fallback heap slab
	slabMaxKeep   = 256 << 10 // 256 KiB max retained per pooled fallback slab

	coreAlign        = 64 << 10 // 64 KiB alignment (multiple of both 4 KiB and 16 KiB OS pages)
	coreBlocksCap    = MaxBlocks
	coreNodesCap     = MaxNodes
	corePhisCap      = 65536
	corePhiInputsCap = 524288
	coreExtraArgsCap = 262144
)

func roundUp64K(n int) int {
	return (n + coreAlign - 1) &^ (coreAlign - 1)
}

var (
	coreBlocksOff    = 0
	coreBlocksBytes  = roundUp64K(coreBlocksCap * int(unsafe.Sizeof(Block{})))
	coreNodesOff     = coreBlocksOff + coreBlocksBytes
	coreNodesBytes   = roundUp64K(coreNodesCap * int(unsafe.Sizeof(Node{})))
	corePhisOff      = coreNodesOff + coreNodesBytes
	corePhisBytes    = roundUp64K(corePhisCap * int(unsafe.Sizeof(PhiDesc{})))
	corePhiInputsOff = corePhisOff + corePhisBytes
	corePhiInBytes   = roundUp64K(corePhiInputsCap * int(unsafe.Sizeof(PhiInput{})))
	coreExtraArgsOff = corePhiInputsOff + corePhiInBytes
	coreExtraBytes   = roundUp64K(coreExtraArgsCap * int(unsafe.Sizeof(uint16(0))))
	coreArenaBytes   = coreExtraArgsOff + coreExtraBytes
)

// Slab is a single-owner bump allocator for pointer-free IR/compiler slices.
// On native targets it is backed by an off-heap mmap ScratchArena (zero Go GC
// pressure, zero RSS for untouched pages, MADV_DONTNEED reclaim). When an
// off-heap arena is unavailable, it falls back cleanly to a geometric heap slab.
type Slab struct {
	arena     *coreruntime.ScratchArena
	core      *coreruntime.ScratchArena
	wantCore  bool
	coreHW    [5]int // high-water byte counts for Blocks, Nodes, Phis, PhiInputs, ExtraArgs
	buf       []byte
	off       int
	highWater int
	gen       uint32
}

// SlabMark records a bump position for LIFO Rewind.
type SlabMark struct {
	arenaMark int
	off       int
	gen       uint32
}

func newSlab(withCore bool) *Slab {
	if !slabUseCoreArena {
		withCore = false
	}
	var s *Slab
	if a, err := coreruntime.NewScratchArena(slabArenaBytes); err == nil && a != nil {
		s = &Slab{arena: a, wantCore: withCore}
	} else {
		s = &Slab{buf: make([]byte, slabInitBytes), wantCore: withCore}
	}
	return s
}

// HasCore reports whether the dedicated off-heap core arena is already mapped.
func (s *Slab) HasCore() bool { return s != nil && s.core != nil }

// CoreSlices returns zero-length, full-capacity slices backed by fixed virtual
// offsets in the dedicated off-heap core arena so Blocks/Nodes/Phis/PhiInputs/ExtraArgs
// grow in place with zero copies and zero bump-allocator zombie pages.
func (s *Slab) CoreSlices() (blocks []Block, nodes []Node, phis []PhiDesc, phiInputs []PhiInput, extraArgs []uint16, ok bool) {
	if s == nil {
		return nil, nil, nil, nil, nil, false
	}
	if s.core == nil {
		if !s.wantCore {
			return nil, nil, nil, nil, nil, false
		}
		c, err := coreruntime.NewScratchArena(coreArenaBytes)
		if err != nil || c == nil {
			s.wantCore = false
			return nil, nil, nil, nil, nil, false
		}
		s.core = c
	}
	mem := s.core.RawBytes()
	if len(mem) < coreArenaBytes {
		return nil, nil, nil, nil, nil, false
	}
	base := unsafe.Pointer(&mem[0])
	blocks = unsafe.Slice((*Block)(unsafe.Add(base, coreBlocksOff)), coreBlocksCap)[:0]
	nodes = unsafe.Slice((*Node)(unsafe.Add(base, coreNodesOff)), coreNodesCap)[:0]
	phis = unsafe.Slice((*PhiDesc)(unsafe.Add(base, corePhisOff)), corePhisCap)[:0]
	phiInputs = unsafe.Slice((*PhiInput)(unsafe.Add(base, corePhiInputsOff)), corePhiInputsCap)[:0]
	extraArgs = unsafe.Slice((*uint16)(unsafe.Add(base, coreExtraArgsOff)), coreExtraArgsCap)[:0]
	return blocks, nodes, phis, phiInputs, extraArgs, true
}

// ReclaimCore returns physical pages touched by Blocks/Nodes/Phis/PhiInputs/ExtraArgs
// when they exceed threshold (or whenever > 0 if threshold == 0).
func (s *Slab) ReclaimCore(nBlocks, nNodes, nPhis, nPhiInputs, nExtraArgs, threshold int) {
	if s == nil || s.core == nil {
		return
	}
	used := [5]int{
		nBlocks * int(unsafe.Sizeof(Block{})),
		nNodes * int(unsafe.Sizeof(Node{})),
		nPhis * int(unsafe.Sizeof(PhiDesc{})),
		nPhiInputs * int(unsafe.Sizeof(PhiInput{})),
		nExtraArgs * int(unsafe.Sizeof(uint16(0))),
	}
	offs := [5]int{coreBlocksOff, coreNodesOff, corePhisOff, corePhiInputsOff, coreExtraArgsOff}
	for i := 0; i < 5; i++ {
		if used[i] > s.coreHW[i] {
			s.coreHW[i] = used[i]
		}
		if s.coreHW[i] > 0 && s.coreHW[i] >= threshold {
			s.core.ReclaimRange(offs[i], s.coreHW[i])
			s.coreHW[i] = 0
		}
	}
}

// Reset rewinds the slab to offset 0 for reuse by the next function.
func (s *Slab) Reset() {
	if s.arena != nil {
		s.arena.Reset()
		return
	}
	s.off = 0
}

// ReclaimIfLarge returns physical pages to the OS (via MADV_DONTNEED) if the
// slab's high-water mark reached threshold bytes; otherwise it resets to 0.
func (s *Slab) ReclaimIfLarge(threshold int) {
	if s == nil {
		return
	}
	if s.arena != nil {
		if s.arena.HighWater() >= threshold {
			s.arena.Reclaim()
		} else {
			s.arena.Reset()
		}
		return
	}
	s.off = 0
	if len(s.buf) > threshold {
		s.buf = make([]byte, slabInitBytes)
		s.highWater = 0
		s.gen++
	}
}

// Used returns the current byte offset in the slab.
func (s *Slab) Used() int {
	if s.arena != nil {
		return s.arena.Mark()
	}
	return s.off
}

// HighWater returns the peak byte offset reached by this slab.
func (s *Slab) HighWater() int {
	if s.arena != nil {
		return s.arena.HighWater()
	}
	return s.highWater
}

// Mark returns the current allocation cursor for paired Rewind.
func (s *Slab) Mark() SlabMark {
	if s == nil {
		return SlabMark{}
	}
	if s.arena != nil {
		return SlabMark{arenaMark: s.arena.Mark()}
	}
	return SlabMark{off: s.off, gen: s.gen}
}

// Rewind restores the slab cursor to m.
func (s *Slab) Rewind(m SlabMark) {
	if s == nil {
		return
	}
	if s.arena != nil {
		s.arena.Rewind(m.arenaMark)
		return
	}
	if m.gen == s.gen && m.off <= s.off {
		s.off = m.off
	} else if m.off == 0 {
		s.off = 0
	}
}

// AllocAligned reserves n unzeroed bytes aligned to align (power of 2).
//
//go:noinline
func (s *Slab) AllocAligned(n, align int) []byte {
	if s == nil || n <= 0 {
		return nil
	}
	if s.arena != nil {
		if b := s.arena.AllocAligned(n, align); b != nil {
			return b
		}
		return make([]byte, n)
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
//
//go:noinline
func (s *Slab) AllocAlignedZeroed(n, align int) []byte {
	if s == nil || n <= 0 {
		return nil
	}
	if s.arena != nil {
		if b := s.arena.AllocAlignedZeroed(n, align); b != nil {
			return b
		}
		return make([]byte, n)
	}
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

// SlabAppendOne appends v to dst, growing inside s instead of spilling to the
// Go heap when len(dst) == cap(dst). T must be pointer-free.
func SlabAppendOne[T any](s *Slab, dst []T, v T) []T {
	if len(dst) < cap(dst) {
		return append(dst, v)
	}
	return slabAppendOneSlow(s, dst, v)
}

//go:noinline
func slabAppendOneSlow[T any](s *Slab, dst []T, v T) []T {
	if s == nil {
		return append(dst, v)
	}
	oldCap := cap(dst)
	newCap := oldCap * 2
	if oldCap >= 64 {
		newCap = oldCap + oldCap/2
	}
	if newCap < 8 {
		newCap = 8
	}
	if oldCap > 0 {
		var zero T
		elemSize := int(unsafe.Sizeof(zero))
		extra := (newCap - oldCap) * elemSize
		basePtr := unsafe.Pointer(unsafe.SliceData(dst))
		endPtr := uintptr(basePtr) + uintptr(oldCap)*uintptr(elemSize)
		if s.arena != nil {
			if s.arena.TryExtend(endPtr, extra) {
				ext := unsafe.Slice((*T)(basePtr), newCap)
				ext[len(dst)] = v
				return ext[:len(dst)+1]
			}
		} else if len(s.buf) > 0 && s.off > 0 && s.off+extra <= len(s.buf) &&
			endPtr == uintptr(unsafe.Pointer(&s.buf[0]))+uintptr(s.off) {
			s.off += extra
			if s.off > s.highWater {
				s.highWater = s.off
			}
			ext := unsafe.Slice((*T)(basePtr), newCap)
			ext[len(dst)] = v
			return ext[:len(dst)+1]
		}
	}
	next := SlabMakeNoZero[T](s, newCap)
	copy(next, dst)
	next[len(dst)] = v
	return next[:len(dst)+1]
}

// SlabAppendSlice appends src to dst inside s without spilling to the Go heap.
// T must be pointer-free.
func SlabAppendSlice[T any](s *Slab, dst []T, src []T) []T {
	n := len(src)
	if n == 0 {
		return dst
	}
	if len(dst)+n <= cap(dst) {
		return append(dst, src...)
	}
	return slabAppendSliceSlow(s, dst, src)
}

//go:noinline
func slabAppendSliceSlow[T any](s *Slab, dst []T, src []T) []T {
	need := len(dst) + len(src)
	if s == nil {
		return append(dst, src...)
	}
	oldCap := cap(dst)
	newCap := oldCap * 2
	if oldCap >= 64 {
		newCap = oldCap + oldCap/2
	}
	if newCap < need {
		newCap = need
	}
	if newCap < 8 {
		newCap = 8
	}
	if oldCap > 0 {
		var zero T
		elemSize := int(unsafe.Sizeof(zero))
		extra := (newCap - oldCap) * elemSize
		basePtr := unsafe.Pointer(unsafe.SliceData(dst))
		endPtr := uintptr(basePtr) + uintptr(oldCap)*uintptr(elemSize)
		if s.arena != nil {
			if s.arena.TryExtend(endPtr, extra) {
				ext := unsafe.Slice((*T)(basePtr), newCap)
				copy(ext[len(dst):], src)
				return ext[:need]
			}
		} else if len(s.buf) > 0 && s.off > 0 && s.off+extra <= len(s.buf) &&
			endPtr == uintptr(unsafe.Pointer(&s.buf[0]))+uintptr(s.off) {
			s.off += extra
			if s.off > s.highWater {
				s.highWater = s.off
			}
			ext := unsafe.Slice((*T)(basePtr), newCap)
			copy(ext[len(dst):], src)
			return ext[:need]
		}
	}
	next := SlabMakeNoZero[T](s, newCap)
	copy(next, dst)
	copy(next[len(dst):], src)
	return next[:need]
}

// SlabAppend appends elems to dst inside s without spilling to the Go heap.
// T must be pointer-free.
func SlabAppend[T any](s *Slab, dst []T, elems ...T) []T {
	return SlabAppendSlice(s, dst, elems)
}

// SlabU16_1 returns a 1-element []uint16 allocated on s.
func SlabU16_1(s *Slab, a uint16) []uint16 {
	out := SlabMakeNoZero[uint16](s, 1)
	out[0] = a
	return out
}

// SlabU16_2 returns a 2-element []uint16 allocated on s.
func SlabU16_2(s *Slab, a, b uint16) []uint16 {
	out := SlabMakeNoZero[uint16](s, 2)
	out[0] = a
	out[1] = b
	return out
}

// SlabPrependU16 prepends prefix elements before dst, allocating the result on s.
func SlabPrependU16(s *Slab, prefix, dst []uint16) []uint16 {
	out := SlabMakeNoZero[uint16](s, len(prefix)+len(dst))
	copy(out, prefix)
	copy(out[len(prefix):], dst)
	return out
}

// SlabPrependOneU16 prepends v before dst, allocating the result on s.
func SlabPrependOneU16(s *Slab, v uint16, dst []uint16) []uint16 {
	out := SlabMakeNoZero[uint16](s, 1+len(dst))
	out[0] = v
	copy(out[1:], dst)
	return out
}

// SlabOwnU16 returns src unchanged if it already resides inside s.arena (or s
// has no off-heap arena), otherwise copies src onto s so off-heap Blocks never
// retain pointers into the Go/TinyGo GC heap.
func SlabOwnU16(s *Slab, src []uint16) []uint16 {
	if len(src) == 0 || s == nil || s.arena == nil {
		return src
	}
	raw := s.arena.RawBytes()
	if len(raw) > 0 {
		lo := uintptr(unsafe.Pointer(&raw[0]))
		hi := lo + uintptr(len(raw))
		p := uintptr(unsafe.Pointer(unsafe.SliceData(src)))
		if p >= lo && p < hi {
			return src
		}
	}
	return SlabAppendSlice(s, nil, src)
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
	if n < 4 {
		return 4
	}
	if n > 32 {
		return 32
	}
	return n
}

// AcquireSlabPair returns a pooled (main, tmp) slab pair ready for compiling one function.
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
		main = newSlab(true)
	}
	if tmp != nil {
		tmp.Reset()
	} else {
		tmp = newSlab(false)
	}
	return main, tmp
}

// ReleaseSlabPair returns a (main, tmp) slab pair to the pool, reclaiming
// oversized physical pages so peak RSS stays bounded.
func ReleaseSlabPair(main, tmp *Slab) {
	reclaim := func(s *Slab) {
		if s == nil {
			return
		}
		if s.core != nil {
			s.ReclaimCore(0, 0, 0, 0, 0, 0)
		}
		if s.arena != nil {
			if s.arena.HighWater() >= min(slabReclaimThreshold, 64<<10) {
				s.arena.Reclaim()
			} else {
				s.arena.Reset()
			}
			return
		}
		s.off = 0
		if len(s.buf) > slabMaxKeep {
			s.buf = make([]byte, slabInitBytes)
			s.highWater = 0
			s.gen++
		}
	}
	reclaim(main)
	reclaim(tmp)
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
	if main != nil && main.arena != nil {
		_ = main.arena.Close()
	}
	if main != nil && main.core != nil {
		_ = main.core.Close()
	}
	if tmp != nil && tmp.arena != nil {
		_ = tmp.arena.Close()
	}
}
