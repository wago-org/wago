// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package gc implements Wago's unified WasmGC runtime: shared 5-primitive
// Railshot ABI (MutatorCtx), Layer 0 bump-only stub, Layer 1 STW reference
// collector, Layer 2 SLUICE incremental zero-thread collector, and Layer 3
// DREDGE concurrent Green-Tea SIMD collector.
package gc

import (
	"os"
	"runtime"
	"strconv"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
)

// CollectorMode selects the collection algorithm for a Store.
// All modes execute identical Railshot machine code against MutatorCtx.
type CollectorMode uint8

const (
	// ModeSluice is the zero-thread ephemeral/embedded/CLI collector:
	// copying nursery, opt-in ResetEpoch(), incremental Yuasa SATB major GC,
	// inline decay scavenging.
	ModeSluice CollectorMode = iota
	// ModeDredge is the off-thread concurrent collector for persistent
	// workloads: Engine worker pool, concurrent Green-Tea SIMD SATB marking,
	// budgeted zero-read-barrier evacuation.
	ModeDredge
	// ModeSTW is the Layer 1 Stop-the-World reference collector (used as the
	// differential-fuzzing oracle for SLUICE and DREDGE).
	ModeSTW
	// ModeBumpOnly is the Layer 0 bump-only stub (no collection).
	ModeBumpOnly
)

func (m CollectorMode) String() string {
	switch m {
	case ModeSluice:
		return "SLUICE"
	case ModeDredge:
		return "DREDGE"
	case ModeSTW:
		return "STW"
	case ModeBumpOnly:
		return "BUMP-ONLY"
	default:
		return "UNKNOWN"
	}
}

// Config configures a Store or Engine collector. Zero values receive tuned defaults.
type Config struct {
	Mode CollectorMode

	// NurseryBlocks is the number of 32 KiB blocks in the nursery before Minor GC.
	// Default: 32 blocks (1 MiB) for DREDGE, 8 blocks (256 KiB) for SLUICE.
	NurseryBlocks int

	// NurseryBytes configures the nursery size in bytes when NurseryBlocks is 0
	// (rounded up to 32 KiB blocks). Can also be overridden via WAGO_GC_NURSERY_BYTES
	// or WAGO_GC_NURSERY_MB when neither NurseryBlocks nor NurseryBytes is set.
	NurseryBytes uint64

	// nurseryExplicit is set by Normalize when the caller or env explicitly chose
	// a fixed nursery size, disabling DREDGE adaptive nursery growth.
	nurseryExplicit bool

	// MajorTriggerBytes is the initial tenured live-bytes threshold to trigger
	// a major GC cycle. Default: 2 MiB.
	MajorTriggerBytes uint64

	// MajorGrowthFactor multiplies post-GC live bytes to set the next trigger.
	// Default: 2.0.
	MajorGrowthFactor float64

	// PacingRatio (SLUICE) is the ratio of mark bytes per allocated byte.
	// Default: 2.0.
	PacingRatio float64

	// EvacOccupiedLineThreshold selects pre-existing tenured blocks whose
	// OccupiedLines / 240 is below this ratio as evacuation candidates.
	// Default: 0.45.
	EvacOccupiedLineThreshold float64

	// EvacBudgetBytes caps total estimated live bytes in evacuation candidates.
	// Default: 512 KiB.
	EvacBudgetBytes uint64

	// MaxIncomingPerBlock aborts evacuation of a candidate block if more than
	// this many external slots point into it. Default: 4096.
	MaxIncomingPerBlock int

	// MaxIncomingTotal aborts further candidate incoming-slot recording globally.
	// Default: 32768.
	MaxIncomingTotal int

	// MaxEvacWork skips evacuation in Final Pause if surviving IncomingSlots +
	// CycleDirty cards exceed this work budget. Default: 65536.
	MaxEvacWork int

	// MaxTerminateRounds (K) caps concurrent SATB drain handshake rounds in
	// DREDGE before draining remaining refs inside the safepoint. Default: 4.
	MaxTerminateRounds int

	// WarmFloorBlocks is the minimum number of empty blocks kept committed in
	// the Store warm pool before decay scavenging. Default: 8 (256 KiB).
	WarmFloorBlocks int

	// DecayWindow is how long excess warm blocks remain idle before decommit.
	// Default: 500ms.
	DecayWindow time.Duration

	// WorkerCount is the number of Engine worker goroutines for DREDGE.
	// Default: max(1, GOMAXPROCS/4).
	WorkerCount int

	// Debug / stress toggles:
	VerifyAfterCollect bool
	ForceMajorOnMinor  bool
	DisableEvacuation  bool
	UsePureGoScanner   bool // differential test toggle for Green-Tea SIMD vs pure Go
}

// Normalize fills zero fields in Config with defaults.
func (c Config) Normalize() Config {
	if c.NurseryBlocks > 0 {
		c.nurseryExplicit = true
	}
	if c.NurseryBlocks <= 0 && c.NurseryBytes > 0 {
		blocks := int((c.NurseryBytes + cage.ChunkSize - 1) / cage.ChunkSize)
		if blocks < 1 {
			blocks = 1
		}
		c.NurseryBlocks = blocks
		c.nurseryExplicit = true
	}
	if c.NurseryBlocks <= 0 {
		if env := os.Getenv("WAGO_GC_NURSERY_BYTES"); env != "" {
			if n, err := strconv.ParseUint(env, 10, 64); err == nil && n > 0 {
				blocks := int((n + cage.ChunkSize - 1) / cage.ChunkSize)
				if blocks < 1 {
					blocks = 1
				}
				c.NurseryBlocks = blocks
				c.nurseryExplicit = true
			}
		} else if env := os.Getenv("WAGO_GC_NURSERY_MB"); env != "" {
			if mb, err := strconv.ParseUint(env, 10, 64); err == nil && mb > 0 {
				c.NurseryBlocks = int(mb * (1024 * 1024 / cage.ChunkSize))
				c.nurseryExplicit = true
			}
		}
	}
	if c.NurseryBlocks <= 0 {
		// 1 MiB demand-paged nursery (starts at 64 KiB; ResetEpoch trims excess
		// blocks back to the warm pool): matches V8 young-gen and eliminates
		// minor-GC stalls on allocation-heavy workloads without inflating idle RSS.
		c.NurseryBlocks = 32
	}
	if c.MajorTriggerBytes == 0 {
		// 2 MiB default major trigger (> 1 MiB nursery): avoids firing a
		// synchronous major GC immediately after a single nursery promotion on
		// allocation-heavy workloads while keeping heap overhead bounded.
		c.MajorTriggerBytes = 2 * 1024 * 1024
	}
	if c.MajorGrowthFactor <= 1.0 {
		c.MajorGrowthFactor = 2.0
	}
	if c.PacingRatio <= 0 {
		c.PacingRatio = 2.0
	}
	if c.EvacOccupiedLineThreshold <= 0 || c.EvacOccupiedLineThreshold > 1.0 {
		if c.Mode == ModeDredge {
			c.EvacOccupiedLineThreshold = 0.35
		} else {
			c.EvacOccupiedLineThreshold = 0.45
		}
	}
	if c.EvacBudgetBytes == 0 {
		if c.Mode == ModeDredge {
			c.EvacBudgetBytes = 256 * 1024 // 256 KiB: keep concurrent Final Pause ultra-short
		} else {
			c.EvacBudgetBytes = 512 * 1024 // 512 KiB
		}
	}
	if c.MaxIncomingPerBlock <= 0 {
		c.MaxIncomingPerBlock = 4096
	}
	if c.MaxIncomingTotal <= 0 {
		c.MaxIncomingTotal = 32768
	}
	if c.MaxEvacWork <= 0 {
		c.MaxEvacWork = 65536
	}
	if c.MaxTerminateRounds <= 0 {
		c.MaxTerminateRounds = 4
	}
	if c.WarmFloorBlocks <= 0 {
		c.WarmFloorBlocks = 2 // 64 KiB post-decay warm floor
	}
	if c.DecayWindow <= 0 {
		c.DecayWindow = cage.DefaultDecayWindow
	}
	if c.WorkerCount <= 0 {
		if env := os.Getenv("WAGO_GC_WORKERS"); env != "" {
			if n, err := strconv.Atoi(env); err == nil && n > 0 {
				c.WorkerCount = n
			}
		}
	}
	if c.WorkerCount <= 0 {
		n := runtime.GOMAXPROCS(0) / 4
		if n < 1 {
			n = 1
		}
		c.WorkerCount = n
	}
	return c
}

// Stats tracks collection telemetry for a Store.
type Stats struct {
	MinorCollections    uint64
	MajorCycles         uint64
	EpochResetsFast     uint64
	EpochResetsEscape   uint64
	EvacuatedBlocks     uint64
	EvacuatedObjects    uint64
	EvacAborts          uint64
	BlocksDecommitted   uint64
	BytesAllocated      uint64
	TenuredLiveBytes    uint64
	ExternHandlesSwept  uint64
	TerminateRoundsLast int
}

// MutatorCtx is the shared Railshot GC ABI structure pinned in MUTATOR_CTX
// (R13 on amd64, X20 on arm64, X19 on riscv64). Field offsets are fixed ABI
// constants (Section 4.2).
type MutatorCtx struct {
	CageBase      uintptr    // 0: mirrored in CAGE_BASE register
	AllocPtr      uintptr    // 8: pointer-bearing nursery cursor
	AllocLimit    uintptr    // 16: pointer-bearing nursery limit
	NoPtrAllocPtr uintptr    // 24: pointer-free nursery cursor
	NoPtrLimit    uintptr    // 32: pointer-free nursery limit
	SATBCur       uintptr    // 40: write cursor in local SATB chunk
	SATBEnd       uintptr    // 48: end of local SATB chunk
	FuncTable     uintptr    // 56: Store function table base (call_ref)
	Poll          uint32     // 64: inline poll word (1-load safepoint check)
	MarkActive    uint32     // 68: 1 while SATB logging is active (written only in safepoints)
	DirtyGlobals  uint32     // 72: set on global.set of any/extern/exn
	BarrierFlags  uint32     // 76: bit 0 = HasTenured (any tenured/LOS exists), bit 1 = MarkActive
	CardTableBase uintptr    // 80: precomputed CageBase - CardTableSize
	InlineHeaders [16]uint32 // 88: single-instance cached HeaderWords (zeroed if >1 view)
}

// Fixed MutatorCtx ABI offsets for Railshot codegen.
const (
	CtxOffCageBase       = 0
	CtxOffAllocPtr       = 8
	CtxOffAllocLimit     = 16
	CtxOffNoPtrAllocPtr  = 24
	CtxOffNoPtrLimit     = 32
	CtxOffSATBCur        = 40
	CtxOffSATBEnd        = 48
	CtxOffFuncTable      = 56
	CtxOffPoll           = 64
	CtxOffMarkActive     = 68
	CtxOffDirtyGlobals   = 72
	CtxOffBarrierFlags   = 76
	CtxOffCardTableBase  = 80
	CtxOffInlineHeaders  = 88
	CtxInlineHeaderCount = 16
	CtxSize              = 152
)

// Compile-time ABI offset verification.
var (
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.CageBase) - CtxOffCageBase]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.AllocPtr) - CtxOffAllocPtr]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.AllocLimit) - CtxOffAllocLimit]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.NoPtrAllocPtr) - CtxOffNoPtrAllocPtr]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.NoPtrLimit) - CtxOffNoPtrLimit]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.SATBCur) - CtxOffSATBCur]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.SATBEnd) - CtxOffSATBEnd]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.FuncTable) - CtxOffFuncTable]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.Poll) - CtxOffPoll]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.MarkActive) - CtxOffMarkActive]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.DirtyGlobals) - CtxOffDirtyGlobals]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.BarrierFlags) - CtxOffBarrierFlags]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.CardTableBase) - CtxOffCardTableBase]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(MutatorCtx{}.InlineHeaders) - CtxOffInlineHeaders]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(MutatorCtx{}) - CtxSize]struct{}{}
)
