// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"errors"
	"sync"
)

// ErrArenaExhausted signals that a mandatory Level-2 RailIR table reached its
// CapacitySpec bound and must fall back deterministically to Level 1 before
// publishing any native code.
var ErrArenaExhausted = errors.New("switchyard: arena capacity exhausted")

// ArenaTier identifies one of the three fixed phase-overlaid Level-2 arena sizes.
type ArenaTier uint8

const (
	ArenaTierMicro ArenaTier = iota
	ArenaTierStandard
	ArenaTierLarge
)

// CapacitySpec defines the exact checked upper bounds for one Level-2 RailIR arena.
type CapacitySpec struct {
	Tier           ArenaTier
	MaxNodes       int
	MaxBlocks      int
	MaxEdges       int
	MaxCross       int
	MaxExtraArgs   int
	MaxUseEvents   int
	MaxPhysTails   int
	MaxBranchUndo  int
	MaxLoops       int
	MaxLocals      int
	MaxHomes       int
	MaxEdits       int
	MaxSafepoints  int
	GVNSlots       int
	FactSlots      int
}

// MicroCapacitySpec: 91.25 KiB (93,440 B) all-in peak.
func MicroCapacitySpec() CapacitySpec {
	return CapacitySpec{
		Tier:          ArenaTierMicro,
		MaxNodes:      1024,
		MaxBlocks:     128,
		MaxEdges:      256,
		MaxCross:      192,
		MaxExtraArgs:  1024,
		MaxUseEvents:  3072,
		MaxPhysTails:  512,
		MaxBranchUndo: 512,
		MaxLoops:      16,
		MaxLocals:     128,
		MaxHomes:      128,
		MaxEdits:      512,
		MaxSafepoints: 64,
		GVNSlots:      256,
		FactSlots:     128,
	}
}

// StandardCapacitySpec: 395.50 KiB (404,992 B) all-in peak.
func StandardCapacitySpec() CapacitySpec {
	return CapacitySpec{
		Tier:          ArenaTierStandard,
		MaxNodes:      4096,
		MaxBlocks:     512,
		MaxEdges:      1024,
		MaxCross:      768,
		MaxExtraArgs:  4096,
		MaxUseEvents:  12288,
		MaxPhysTails:  2048,
		MaxBranchUndo: 2048,
		MaxLoops:      32,
		MaxLocals:     256,
		MaxHomes:      512,
		MaxEdits:      2048,
		MaxSafepoints: 256,
		GVNSlots:      512,
		FactSlots:     256,
	}
}

// LargeCapacitySpec: 891.00 KiB (912,384 B) all-in peak.
func LargeCapacitySpec() CapacitySpec {
	return CapacitySpec{
		Tier:          ArenaTierLarge,
		MaxNodes:      8192,
		MaxBlocks:     1024,
		MaxEdges:      2048,
		MaxCross:      1536,
		MaxExtraArgs:  8192,
		MaxUseEvents:  24576,
		MaxPhysTails:  4096,
		MaxBranchUndo: 4096,
		MaxLoops:      64,
		MaxLocals:     384,
		MaxHomes:      1024,
		MaxEdits:      4096,
		MaxSafepoints: 512,
		GVNSlots:      1024,
		FactSlots:     512,
	}
}

// ArenaSlice locates one 64-byte-aligned sub-table inside an overlaid Arena.
type ArenaSlice struct {
	Off  int
	Size int
}

// ArenaLayout holds the programmatically generated, 64-byte-aligned phase-overlaid
// offsets and exact per-phase byte totals for one CapacitySpec.
type ArenaLayout struct {
	Spec CapacitySpec

	// Byte totals per phase.
	PersistentBytes int
	Sweep1Bytes     int
	Sweep2Bytes     int
	Sweep3aBytes    int
	Sweep3bBytes    int
	PeakBytes       int

	// Persistent (Sweeps 1..3b)
	ValNodes       ArenaSlice
	SourceProv     ArenaSlice
	ExtraArgs      ArenaSlice
	BlockMeta      ArenaSlice
	CFGEdges       ArenaSlice
	LoopMeta       ArenaSlice
	RegionSeam     ArenaSlice
	SafepointTable ArenaSlice

	// Sweep 1 Only
	BindingsAndUndo ArenaSlice
	ForwardMap      ArenaSlice
	ProvisionalCov  ArenaSlice
	ScopedGVN       ArenaSlice
	DomFactTable    ArenaSlice
	LoopPreScan     ArenaSlice

	// Shared Sweep 2 -> Sweep 3b (retained through Sweep 3b!)
	ValueSidecar ArenaSlice

	// Shared Sweep 2 -> Sweep 3a (freed after Sweep 3a builds EdgeBundles)
	LiveInBits     ArenaSlice
	UsedInLoopBits ArenaSlice
	CrossMaps      ArenaSlice
	UseLists       ArenaSlice

	// Sweep 2 Transient Only
	Sweep2Scratch ArenaSlice

	// Shared Sweep 3a -> Sweep 3b (retained through slot packing & emission)
	PhysAssign  ArenaSlice
	EdgeBundles ArenaSlice
	HomeHulls   ArenaSlice

	// Sweep 3a Transient Only (144B full BlockSnapshots)
	BlockSnapshots ArenaSlice

	// Sweep 3b Transient Only
	Sweep3bScratch ArenaSlice
}

func align64(n int) int { return (n + 63) &^ 63 }

// ComputeArenaLayout generates the exact gap-free, 64-byte-aligned, phase-overlaid
// memory layout for spec.
func ComputeArenaLayout(spec CapacitySpec) ArenaLayout {
	l := ArenaLayout{Spec: spec}
	cw := ((spec.MaxCross + 63) / 64) * 8
	lw := ((spec.MaxLocals + 63) / 64) * 8

	alloc := func(cur *int, rawBytes int) ArenaSlice {
		sz := align64(rawBytes)
		s := ArenaSlice{Off: *cur, Size: sz}
		*cur += sz
		return s
	}

	// 1. Persistent across Sweeps 1..3b
	cur := 0
	l.ValNodes = alloc(&cur, spec.MaxNodes*16)
	l.SourceProv = alloc(&cur, spec.MaxNodes*4)
	l.ExtraArgs = alloc(&cur, spec.MaxExtraArgs*4)
	l.BlockMeta = alloc(&cur, spec.MaxBlocks*24)
	l.CFGEdges = alloc(&cur, spec.MaxEdges*12)
	l.LoopMeta = alloc(&cur, spec.MaxLoops*32)
	l.RegionSeam = alloc(&cur, 256*8)
	l.SafepointTable = alloc(&cur, spec.MaxSafepoints*16)
	l.PersistentBytes = cur

	// 2. Sweep 1 Only (overlays starting at PersistentBytes)
	s1 := l.PersistentBytes
	l.BindingsAndUndo = alloc(&s1, spec.MaxLocals*4+256*4+spec.MaxBranchUndo*8)
	l.ForwardMap = alloc(&s1, spec.MaxNodes*2)
	l.ProvisionalCov = alloc(&s1, spec.MaxNodes*8)
	l.ScopedGVN = alloc(&s1, spec.GVNSlots*16+spec.GVNSlots*2*8)
	l.DomFactTable = alloc(&s1, spec.FactSlots*16+spec.FactSlots*2*4)
	l.LoopPreScan = alloc(&s1, spec.MaxLoops*(lw+72))
	l.Sweep1Bytes = s1

	// 3. Shared Sweep 2 -> Sweep 3b (ValueSidecar placed right after Persistent)
	s23b := l.PersistentBytes
	l.ValueSidecar = alloc(&s23b, spec.MaxNodes*4)

	// 4. Shared Sweep 3a -> Sweep 3b (placed right after ValueSidecar so Sweep 3b
	// keeps ValueSidecar + Shared3a3b contiguous and frees Shared23a!)
	s3a3b := s23b
	l.PhysAssign = alloc(&s3a3b, spec.MaxNodes*4+spec.MaxPhysTails*4)
	l.EdgeBundles = alloc(&s3a3b, spec.MaxEdits*12)
	l.HomeHulls = alloc(&s3a3b, spec.MaxHomes*16)

	// 5. Shared Sweep 2 -> Sweep 3a (placed after Shared3a3b during Sweeps 2 & 3a;
	// Sweep 2 itself doesn't need Shared3a3b active, so Sweep 2 accounting counts
	// Persistent + Shared23b + Shared23a + Sweep2Only).
	s23aBase := s3a3b
	l.LiveInBits = alloc(&s23aBase, spec.MaxBlocks*cw)
	l.UsedInLoopBits = alloc(&s23aBase, spec.MaxLoops*cw)
	l.CrossMaps = alloc(&s23aBase, spec.MaxNodes*2+spec.MaxCross*2)
	l.UseLists = alloc(&s23aBase, spec.MaxNodes*4+spec.MaxUseEvents*4)
	shared23aBytes := s23aBase - s3a3b
	shared23bBytes := s23b - l.PersistentBytes
	shared3a3bBytes := s3a3b - s23b

	// 6. Sweep 2 Transient Only
	s2Only := align64(4*cw + spec.MaxCross*12)
	l.Sweep2Scratch = ArenaSlice{Off: s23aBase, Size: s2Only}
	l.Sweep2Bytes = l.PersistentBytes + shared23bBytes + shared23aBytes + s2Only

	// 7. Sweep 3a Transient Only (144B BlockSnapshots overlay Sweep2Scratch)
	s3aOnly := align64(spec.MaxBlocks * 144)
	l.BlockSnapshots = ArenaSlice{Off: s23aBase, Size: s3aOnly}
	l.Sweep3aBytes = l.PersistentBytes + shared23bBytes + shared3a3bBytes + shared23aBytes + s3aOnly

	// 8. Sweep 3b Transient Only (overlays Shared23a + BlockSnapshots!)
	s3bOnly := align64(spec.MaxHomes*8 + spec.MaxSafepoints*16 + 16*1024)
	l.Sweep3bScratch = ArenaSlice{Off: s3a3b, Size: s3bOnly}
	l.Sweep3bBytes = l.PersistentBytes + shared23bBytes + shared3a3bBytes + s3bOnly

	peak := l.Sweep1Bytes
	if l.Sweep2Bytes > peak {
		peak = l.Sweep2Bytes
	}
	if l.Sweep3aBytes > peak {
		peak = l.Sweep3aBytes
	}
	if l.Sweep3bBytes > peak {
		peak = l.Sweep3bBytes
	}
	l.PeakBytes = peak
	return l
}

// DefaultArenaPoolBytes is the 1.25 MiB (1,280 KiB) module-level Level-2 arena pool budget.
const DefaultArenaPoolBytes = 1280 * 1024

// ArenaHandle is a leased byte buffer from ArenaPool.
type ArenaHandle struct {
	Layout ArenaLayout
	Buf    []byte
}

// ArenaPool manages bounded, reusable Level-2 arenas under a strict byte budget.
// Acquisition is deterministic and blocking (never silently downgrades a frozen
// Level-2 task to Level 1 due to goroutine scheduling).
type ArenaPool struct {
	mu       sync.Mutex
	cond     *sync.Cond
	maxBytes int
	inUse    int
	free     [3][][]byte
	layouts  [3]ArenaLayout
}

// NewArenaPool creates a bounded reusable arena pool with maxBytes capacity
// (defaults to DefaultArenaPoolBytes = 1.25 MiB if maxBytes <= 0).
func NewArenaPool(maxBytes int) *ArenaPool {
	if maxBytes <= 0 {
		maxBytes = DefaultArenaPoolBytes
	}
	p := &ArenaPool{
		maxBytes: maxBytes,
		layouts: [3]ArenaLayout{
			ComputeArenaLayout(MicroCapacitySpec()),
			ComputeArenaLayout(StandardCapacitySpec()),
			ComputeArenaLayout(LargeCapacitySpec()),
		},
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// TryAcquire attempts a non-blocking acquire (so a worker can run ready Level-0/1
// jobs before blocking on a Level-2 arena).
func (p *ArenaPool) TryAcquire(tier ArenaTier) (ArenaHandle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	layout := p.layouts[tier]
	if p.inUse+layout.PeakBytes > p.maxBytes {
		return ArenaHandle{}, false
	}
	return p.takeLocked(tier, layout), true
}

// Acquire blocks deterministically until enough budget is available for tier.
func (p *ArenaPool) Acquire(tier ArenaTier) ArenaHandle {
	p.mu.Lock()
	defer p.mu.Unlock()
	layout := p.layouts[tier]
	for p.inUse+layout.PeakBytes > p.maxBytes {
		p.cond.Wait()
	}
	return p.takeLocked(tier, layout)
}

func (p *ArenaPool) takeLocked(tier ArenaTier, layout ArenaLayout) ArenaHandle {
	p.inUse += layout.PeakBytes
	var buf []byte
	if n := len(p.free[tier]); n > 0 {
		buf = p.free[tier][n-1]
		p.free[tier][n-1] = nil
		p.free[tier] = p.free[tier][:n-1]
	} else {
		buf = make([]byte, layout.PeakBytes)
	}
	return ArenaHandle{Layout: layout, Buf: buf}
}

// Release returns an acquired ArenaHandle to the pool and wakes waiting workers.
func (p *ArenaPool) Release(h ArenaHandle) {
	if len(h.Buf) == 0 {
		return
	}
	p.mu.Lock()
	tier := h.Layout.Spec.Tier
	p.inUse -= h.Layout.PeakBytes
	if p.inUse < 0 {
		p.inUse = 0
	}
	p.free[tier] = append(p.free[tier], h.Buf)
	p.cond.Broadcast()
	p.mu.Unlock()
}

// InUseBytes returns the currently leased arena byte total.
func (p *ArenaPool) InUseBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}
