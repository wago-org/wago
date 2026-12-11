// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

const (
	// CageNullGuardBytes is the size of the PROT_NONE null-guard prefix at the
	// base of the WasmGC cage (64 KiB).
	CageNullGuardBytes uint32 = 65536

	// MaxSmallNurseryObjectBytes is the static upper bound for copying-nursery
	// allocation (objects > 8 KiB go directly to Direct-LOS and must NEVER be
	// stamped FactFreshNursery).
	MaxSmallNurseryObjectBytes uint64 = 8192
)

// FullFootprintNullGuardOK reports whether a hardware PROT_NONE cage null guard
// safely covers the entire [offset, offset + accessWidth) access footprint,
// including 8-byte scalars and 16-byte v128 accesses near the 64 KiB boundary.
func FullFootprintNullGuardOK(offset, accessWidth uint32) bool {
	if accessWidth == 0 {
		return false
	}
	end := uint64(offset) + uint64(accessWidth)
	return end <= uint64(CageNullGuardBytes)
}

// FreshNurseryEligible reports whether a newly allocated WasmGC object of
// totalSizeBytes is guaranteed to reside in the copying nursery (<= 8 KiB,
// excluding Direct-LOS and pretenured objects) and therefore eligible for
// FactFreshNursery provenance until the next safepoint.
func FreshNurseryEligible(totalSizeBytes uint64) bool {
	return totalSizeBytes > 0 && totalSizeBytes <= MaxSmallNurseryObjectBytes
}

// GCBarrierPlan captures the separated card-mark and SATB pre-write barrier
// decisions for a WasmGC reference store.
type GCBarrierPlan struct {
	EmitCardMark bool
	EmitSATB     bool
}

// PlanGCWriteBarrier enforces Switchyard's SATB vs. Card-Mark separation:
//   - Initializing stores into a proved fresh unescaped nursery object elide
//     both card marks and SATB barriers.
//   - Overwriting stores on non-fresh objects may coalesce the card-mark write
//     within the same GC epoch ONLY while preserving the independent SATB
//     pre-write old-value logging barrier whenever SLUICE/DREDGE SATB marking
//     is active.
func PlanGCWriteBarrier(isFreshNursery, isInitStore, satbActive, cardAlreadyDirtySameEpoch bool) GCBarrierPlan {
	if isFreshNursery && isInitStore {
		return GCBarrierPlan{EmitCardMark: false, EmitSATB: false}
	}
	return GCBarrierPlan{
		EmitCardMark: !cardAlreadyDirtySameEpoch,
		EmitSATB:     satbActive,
	}
}

// DerivedRefRecord describes an interior derived pointer live across a cold
// slow-path safepoint for base + delta re-derivation after moving GC.
type DerivedRefRecord struct {
	BaseRefReg    PhysReg // register holding the rooted 32-bit WasmRef
	DerivedPtrReg PhysReg // register holding CAGE_BASE + Decode(BaseRef) + delta
}

// ComputeDerivedDelta computes the signed byte offset delta of a derived
// interior pointer relative to its decoded base object before GC runs.
func ComputeDerivedDelta(cageBase uintptr, baseRef uint32, derivedPtr uintptr) int64 {
	decodedBase := cageBase + (uintptr(baseRef) << 2)
	return int64(derivedPtr) - int64(decodedBase)
}

// RederiveDerivedPtr recomputes the interior pointer after a relocating GC
// updates baseRefNew (and handles nested callback GCs scanning outer save frames).
func RederiveDerivedPtr(cageBase uintptr, baseRefNew uint32, delta int64) uintptr {
	decodedNew := cageBase + (uintptr(baseRefNew) << 2)
	return uintptr(int64(decodedNew) + delta)
}
