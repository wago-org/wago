// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"errors"
	"testing"
	"unsafe"
)

func TestComputeArenaLayoutExactAccounting(t *testing.T) {
	if got := unsafe.Sizeof(ValNode{}); got != 16 {
		t.Fatalf("ValNode size = %d, want 16", got)
	}
	if got := unsafe.Sizeof(ValueSidecar{}); got != 4 {
		t.Fatalf("ValueSidecar size = %d, want 4", got)
	}
	if got := unsafe.Sizeof(BlockMeta{}); got != 24 {
		t.Fatalf("BlockMeta size = %d, want 24", got)
	}
	if got := unsafe.Sizeof(LoopMeta{}); got != 32 {
		t.Fatalf("LoopMeta size = %d, want 32", got)
	}

	micro := ComputeArenaLayout(MicroCapacitySpec())
	if micro.PeakBytes != 93440 {
		t.Fatalf("Micro PeakBytes = %d, want 93440 (91.25 KiB)", micro.PeakBytes)
	}
	std := ComputeArenaLayout(StandardCapacitySpec())
	if std.PeakBytes != 404992 {
		t.Fatalf("Standard PeakBytes = %d, want 404992 (395.50 KiB)", std.PeakBytes)
	}
	lrg := ComputeArenaLayout(LargeCapacitySpec())
	if lrg.PeakBytes != 912384 {
		t.Fatalf("Large PeakBytes = %d, want 912384 (891.00 KiB)", lrg.PeakBytes)
	}

	// Verify ValueSidecar does not overlap Sweep3bScratch or Shared3a3b.
	if std.ValueSidecar.Off+std.ValueSidecar.Size > std.PhysAssign.Off {
		t.Fatalf("ValueSidecar overlaps PhysAssign")
	}
	if std.HomeHulls.Off+std.HomeHulls.Size > std.Sweep3bScratch.Off {
		t.Fatalf("HomeHulls overlaps Sweep3bScratch")
	}
}

func TestArenaPoolConcurrencyIn1280KiB(t *testing.T) {
	pool := NewArenaPool(DefaultArenaPoolBytes) // 1,280 KiB
	// 3x Standard fits (3 * 395.5 KiB = 1,186.5 KiB <= 1,280 KiB); 4th does not.
	var held [3]ArenaHandle
	for i := range held {
		h, ok := pool.TryAcquire(ArenaTierStandard)
		if !ok {
			t.Fatalf("Standard acquire %d failed unexpectedly", i)
		}
		held[i] = h
	}
	if _, ok := pool.TryAcquire(ArenaTierStandard); ok {
		t.Fatalf("4th Standard arena must not fit in 1.25 MiB pool")
	}
	for _, h := range held {
		pool.Release(h)
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("pool InUseBytes = %d after full release, want 0", pool.InUseBytes())
	}

	// 1x Large + 4x Micro fits (891 + 4*91.25 = 1,256 KiB <= 1,280 KiB); 5th Micro does not.
	lrg, ok := pool.TryAcquire(ArenaTierLarge)
	if !ok {
		t.Fatalf("Large acquire failed")
	}
	var micros [4]ArenaHandle
	for i := range micros {
		h, ok := pool.TryAcquire(ArenaTierMicro)
		if !ok {
			t.Fatalf("Micro acquire %d alongside Large failed", i)
		}
		micros[i] = h
	}
	if _, ok := pool.TryAcquire(ArenaTierMicro); ok {
		t.Fatalf("5th Micro alongside Large must not fit in 1.25 MiB pool")
	}
	for _, h := range micros {
		pool.Release(h)
	}
	pool.Release(lrg)
}

func TestWorkControllerDeterminismAndCriticalPathSlicing(t *testing.T) {
	cands := []RegionCandidate{
		{FuncIdx: 0, BodyBytes: 200, EstNodes: 150, HasLoop: false, EstBenefit: 0},
		{FuncIdx: 1, BodyBytes: 1000, EstNodes: 300, HasLoop: true, EstBenefit: 5000},
		{FuncIdx: 2, BodyBytes: 20000, EstNodes: 6000, HasLoop: true, EstBenefit: 90000}, // oversized -> NeedsSlice
		{FuncIdx: 3, BodyBytes: 1200, EstNodes: 250, HasLoop: true, EstBenefit: 8000},
	}
	w := DefaultWorkWeights()
	planA := PlanModuleAdmission(cands, 8, w)
	planB := PlanModuleAdmission(cands, 8, w)
	for i := range planA {
		if planA[i] != planB[i] {
			t.Fatalf("non-deterministic admission at %d: %+v vs %+v", i, planA[i], planB[i])
		}
	}
	if planA[0].Level != PrecisionL0AcyclicDirect {
		t.Fatalf("loop-free func 0 expected L0, got %d", planA[0].Level)
	}
	if !planA[2].NeedsSlice || planA[2].Level != PrecisionL1LoopPlanned {
		t.Fatalf("oversized func 2 expected NeedsSlice=true at L1 shell, got %+v", planA[2])
	}
	if planA[3].Level != PrecisionL2RegionalSSA {
		t.Fatalf("high-benefit func 3 expected L2 admission, got %+v", planA[3])
	}
}

func TestRailIRTrapPredicatesLICMAndDSE(t *testing.T) {
	reg := NewRailRegion(MicroCapacitySpec())
	bEntry, _ := reg.AddBlock(BlockMeta{IDom: 0})
	bPre, _ := reg.AddBlock(BlockMeta{IDom: bEntry})
	bHdr, _ := reg.AddBlock(BlockMeta{IDom: bPre, LoopID: 1})
	loopID, _ := reg.AddLoop(LoopMeta{HeaderBlk: bHdr, PreheaderBlk: bPre, ParentLoop: 0xFFFF, Weight: 10})

	pArr, _ := reg.AddNode(ValNode{Op: RailOpParam, Width: 8, BlockID: bEntry, Flags: ValFlagIsGCRef}, false)
	pNum, _ := reg.AddNode(ValNode{Op: RailOpParam, Width: 4, BlockID: bEntry}, false)
	pDiv, _ := reg.AddNode(ValNode{Op: RailOpParam, Width: 4, BlockID: bEntry}, false)

	// div_s must require BOTH NoDivZero and NoSignedDivOverflow.
	divS, _ := reg.AddNode(ValNode{Op: RailOpDivS, Width: 4, BlockID: bHdr, Arg0: pNum, Arg1: pDiv}, false)
	reg.RecordFact(DomFact{Kind: FactNoDivZero, WitnessBlk: bEntry, Val0: pDiv})
	if reg.IsNonTrappingAt(divS, bPre) {
		t.Fatalf("div_s must NOT be non-trapping without NoSignedDivOverflow")
	}
	reg.RecordFact(DomFact{Kind: FactNoSignedDivOverflow, WitnessBlk: bEntry, Val0: pNum, Val1: pDiv})
	if !reg.IsNonTrappingAt(divS, bPre) {
		t.Fatalf("div_s should be non-trapping once both NoDivZero and NoSignedDivOverflow dominate")
	}

	// 5-part LICM: nullable array.len MUST NOT hoist above zero-trip guard without NonNull!
	arrLen, _ := reg.AddNode(ValNode{Op: RailOpArrayLen, Width: 4, BlockID: bHdr, Arg0: pArr, Flags: ValFlagImmutable}, false)
	if reg.CanHoistLoadToPreheader(arrLen, loopID, true, false, true, 2) {
		t.Fatalf("nullable array.len must NOT hoist to preheader without dominating NonNull or unconditional entry")
	}
	reg.RecordFact(DomFact{Kind: FactNonNull, WitnessBlk: bEntry, Val0: pArr})
	if !reg.CanHoistLoadToPreheader(arrLen, loopID, true, false, true, 2) {
		t.Fatalf("immutable array.len with dominating NonNull should hoist to preheader")
	}

	// Prior-witness overwrite DSE: S1 before S2 requires dominating NoOOB for S1.
	s1, _ := reg.AddNode(ValNode{Op: RailOpStore, Width: 4, BlockID: bHdr, Arg0: pNum, Aux: 8}, false)
	s2, _ := reg.AddNode(ValNode{Op: RailOpStore, Width: 4, BlockID: bHdr, Arg0: pNum, Aux: 8}, false)
	if reg.CanEliminateOverwrittenStore(s1, s2, false) {
		t.Fatalf("overwrite DSE must reject S1 without prior NoOOB witness")
	}
	reg.RecordFact(DomFact{Kind: FactNoOOB, WitnessBlk: bPre, Val0: pNum, Offset: 8, Width: 4})
	if !reg.CanEliminateOverwrittenStore(s1, s2, false) {
		t.Fatalf("overwrite DSE should allow deleting S1 once NoOOB dominates")
	}
	if reg.CanEliminateOverwrittenStore(s1, s2, true) {
		t.Fatalf("overwrite DSE must reject when intervening effect/read exists")
	}

	// ScopedGVN deduplicates pure Add in dominated block.
	a1, _ := reg.AddNode(ValNode{Op: RailOpAdd, Width: 4, BlockID: bPre, Arg0: pNum, Arg1: pDiv}, true)
	a2, _ := reg.AddNode(ValNode{Op: RailOpAdd, Width: 4, BlockID: bHdr, Arg0: pNum, Arg1: pDiv}, true)
	if a1 != a2 {
		t.Fatalf("ScopedGVN failed to deduplicate dominated pure add (%d != %d)", a1, a2)
	}
}

func TestRailIRCapacityExhaustionDeterministicFallback(t *testing.T) {
	spec := MicroCapacitySpec()
	spec.MaxNodes = 4
	spec.MaxBlocks = 2
	spec.MaxLoops = 1
	reg := NewRailRegion(spec)

	if _, err := reg.AddBlock(BlockMeta{}); err != nil {
		t.Fatalf("block 0 failed: %v", err)
	}
	if _, err := reg.AddBlock(BlockMeta{}); err != nil {
		t.Fatalf("block 1 failed: %v", err)
	}
	if _, err := reg.AddBlock(BlockMeta{}); !errors.Is(err, ErrArenaExhausted) {
		t.Fatalf("expected ErrArenaExhausted on MaxBlocks, got %v", err)
	}
	if _, err := reg.AddLoop(LoopMeta{}); err != nil {
		t.Fatalf("loop 0 failed: %v", err)
	}
	if _, err := reg.AddLoop(LoopMeta{}); !errors.Is(err, ErrArenaExhausted) {
		t.Fatalf("expected ErrArenaExhausted on MaxLoops, got %v", err)
	}
	for i := 0; i < 3; i++ { // node 0 is sentinel, so 3 nodes fill MaxNodes=4
		if _, err := reg.AddNode(ValNode{Op: RailOpConst, Aux: uint32(i)}, false); err != nil {
			t.Fatalf("node %d failed: %v", i, err)
		}
	}
	if _, err := reg.AddNode(ValNode{Op: RailOpConst, Aux: 99}, false); !errors.Is(err, ErrArenaExhausted) {
		t.Fatalf("expected ErrArenaExhausted on MaxNodes, got %v", err)
	}
}

func TestComputeLoopForestLivenessAlg73(t *testing.T) {
	// Block 0 (preheader): defines v0 (bit 0)
	// Block 1 (loop 0 header): uses v0, branches to 2 or 3
	// Block 2 (loop 0 body): uses v1 (bit 1), loops back to 1
	// Block 3 (exit): uses v0
	succs := [][]int{{1}, {2, 3}, {1}, {}}
	blockLoop := []int{-1, 0, 0, -1}
	loopHeader := []int{1}
	loopParent := []int{-1}
	useBits := []uint64{0, 1 << 0, 1 << 1, 1 << 0}
	defBits := []uint64{1 << 0, 0, 0, 0}

	liveIn := ComputeLoopForestLiveness(4, succs, blockLoop, loopHeader, loopParent, useBits, defBits)
	// v0 must be live-in at header (1), body (2, via Pass 2 loop propagation!), and exit (3).
	if liveIn[1]&(1<<0) == 0 || liveIn[2]&(1<<0) == 0 || liveIn[3]&(1<<0) == 0 {
		t.Fatalf("v0 expected live-in across loop 0 and exit, got liveIn=%v", liveIn)
	}
	// v1 must be live-in at body (2) and header (1).
	if liveIn[1]&(1<<1) == 0 || liveIn[2]&(1<<1) == 0 {
		t.Fatalf("v1 expected live-in at header and body, got liveIn=%v", liveIn)
	}
}
