// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"errors"
)

// Profile selects a supported allocator/runtime preset.
type Profile uint8

const (
	// ProfileSluice selects the SLUICE zero-thread collector (default): copying
	// nursery, opt-in ResetEpoch(), incremental Yuasa SATB major GC, inline decay.
	ProfileSluice Profile = iota
	// ProfileDredge selects the DREDGE concurrent collector: Engine worker
	// pool, concurrent Green-Tea SIMD SATB marking, budgeted evacuation.
	ProfileDredge
	// ProfileBump selects the bump-only allocator (no collection).
	ProfileBump
)

// IsV6Profile reports whether p selects one of the v6 cage-based collectors.
func (p Profile) IsV6Profile() bool {
	return p == ProfileSluice || p == ProfileDredge || p == ProfileBump
}

// AllocatorKind selects the heap allocator family after Config normalization.
type AllocatorKind uint8

const (
	AllocatorPagedSizeClass AllocatorKind = iota
	AllocatorTinyFixedBlock
)

// RuntimeKind selects the GC runtime family after Config normalization.
type RuntimeKind uint8

const (
	RuntimeGenerational RuntimeKind = iota
	RuntimeIncrementalMarkSweep
)

type Config struct {
	// NurseryBytes fixes Eden capacity when nonzero. On AMD64 the default starts
	// at 64 KiB and can grow to 2 MiB after sustained survival pressure.
	NurseryBytes uint32
	// SurvivorBytes is the capacity of each of two bounded Throughput survivor
	// semispaces. Zero selects half the normalized Eden capacity. It is ignored
	// when DisableMovingNursery is set.
	SurvivorBytes uint32
	// MinorPauseTargetMicros opts adaptive tenuring into a wall-clock pause
	// target. Zero keeps adaptation deterministic from occupancy and old-space
	// pressure alone and performs no release-build clock reads.
	MinorPauseTargetMicros uint32
	OldBlockBytes          uint32
	LargeObjectBytes       uint32
	StressNurseryBytes     uint32
	TinyHeapBytes          uint32
	TinyBlockBytes         uint32
	// TinyStepBudget is the number of Step calls performed after an allocation
	// when TinyStepEveryAlloc is enabled. It does not scale one Step's internal
	// object-scan work vector.
	TinyStepBudget uint32
	// TinyPacingStepLimit bounds ordinary allocation-debt work before one
	// allocation. Near-exhaustion assistance may use up to eight times this
	// value, capped by the collector's fixed hard maximum. Zero selects one.
	TinyPacingStepLimit uint32
	ThroughputHeapBytes uint32
	ThroughputPageBytes uint32
	// ThroughputClassLimit is zero for the default or exactly one of the
	// built-in throughput size classes. Values between classes are rejected rather
	// than rounded. Objects above the limit use large-span allocation.
	ThroughputClassLimit uint32

	// Profile selects the heap profile. The zero value preserves the default
	// throughput collector behavior.
	Profile   Profile
	Allocator AllocatorKind
	Runtime   RuntimeKind

	CollectEveryAlloc    bool
	ForceMajorEveryMinor bool
	VerifyAfterCollect   bool
	PoisonFreed          bool
	StressBarriers       bool
	DisableMovingNursery bool
	// DisableCollection keeps every object in the bounded throughput heap and
	// returns an allocation error on exhaustion. It is used by general WasmGC
	// code until native frame roots can be published at every safepoint.
	DisableCollection     bool
	TinyCollectEveryAlloc bool
	TinyStepEveryAlloc    bool
}

type Stats struct {
	Allocations            uint64
	MinorCollections       uint64
	FullCollections        uint64
	MinorObjectsScanned    uint64
	MinorRememberedScanned uint64
	// YoungBytesCopied includes evacuation and nursery-growth relocation copies.
	YoungBytesCopied uint64
	PromotedBytes    uint64
	// LiveObjects is computed when Stats returns a snapshot. Internally, this
	// slot counts compiler-proven unreachable objects whose native allocation
	// charged nursery bytes without publishing a handle.
	LiveObjects       uint32
	TenuringThreshold uint8
}

type spaceKind uint8

const (
	spaceFree spaceKind = iota
	spaceNursery
	spaceOld
	spaceLarge
	spaceTiny
)

type handleEntry struct {
	off, size  uint32
	cardSlot   uint32 // one-based index in Collector.objectCards
	class      uint16
	space      spaceKind
	remembered bool
}

type Collector struct {
	cfg                   Config
	nativeView            *NativeCollectorView
	nativeStructAlloc     nativeStructAllocState
	nativeLargeArrayAlloc nativeLargeArrayAllocState
	types                 []TypeDesc
	subtypeIntervals      []uint64 // packed DFS [pre, post] interval by canonical TypeID
	globalSlots           []Ref
	tableSlots            []Ref
	stats                 Stats
	closed                bool
	checkedEnabled        bool
	v6Gen                 uint64
	checkedGen            map[Ref]uint64
	v6                    *v6State
}

const defaultNursery = 64 << 10
const defaultLarge = 32 << 10

var errCollectorClosed = errors.New("gc: collector closed")

func NewCollector(config Config, types []TypeDesc) (*Collector, error) {
	if err := ValidateNativeABI(); err != nil {
		return nil, err
	}
	explicitNursery := config.NurseryBytes != 0 || config.StressNurseryBytes != 0
	var err error
	config, err = normalizeConfig(config)
	if err != nil {
		return nil, err
	}
	if !explicitNursery {
		config.NurseryBytes = 0
	}
	return newV6Collector(config, types)
}

// Close releases heap backing storage and makes live heap operations return
// errCollectorClosed. It is idempotent; Stats remains safe for post-close
// counters, while unchecked root-slot reads return null after slots are released.
func (c *Collector) Close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	if c.v6 != nil {
		c.v6Close()
	}
	if c.nativeView != nil {
		gen := c.nativeView.RefreshGeneration + 1
		*c.nativeView = NativeCollectorView{RefreshGeneration: gen}
	}
	c.notifyCollectorClosed()
}

// AddTypes appends immutable Runtime-domain type descriptors without relocating
// live objects. Callers serialize this with native readers, allocation, and
// collection. IDs must be new, and any appended supertype must already exist
// or appear in the same append batch. Successful type growth invalidates all
// existing TypeCanonicalization maps; callers must build new maps before use.
func (c *Collector) AddTypes(types []TypeDesc) error {
	if c == nil || c.closed {
		return errCollectorClosed
	}
	if len(types) == 0 {
		return nil
	}
	return c.v6AddTypes(types)
}

// CollectsOnAllocation reports whether allocation may trigger collection.
func (c *Collector) CollectsOnAllocation() bool {
	return c != nil && !c.cfg.DisableCollection
}

// Profile reports the collector's immutable barrier/allocation profile.
func (c *Collector) Profile() Profile {
	if c == nil {
		return ProfileSluice
	}
	return c.cfg.Profile
}

func (c *Collector) errIfClosed() error {
	if c.closed {
		return errCollectorClosed
	}
	return nil
}

func (c *Collector) desc(id TypeID) (TypeDesc, error) {
	if err := c.errIfClosed(); err != nil {
		return TypeDesc{}, err
	}
	if int(id) >= len(c.types) {
		return TypeDesc{}, errors.New("gc: unknown type")
	}
	return c.types[id], nil
}

// Stats returns collection/allocation counters. It remains safe after Close.
func (c *Collector) Stats() Stats {
	if c == nil || c.v6 == nil {
		return Stats{}
	}
	return c.v6Stats()
}
