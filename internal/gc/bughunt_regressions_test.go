// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"testing"
	"time"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

func TestBugHuntAllocArraySizeOverflowRejected(t *testing.T) {
	cfg := Config{Mode: ModeSTW}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	wt := registerWorkloadTypes(t, eng.Registry)
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.AllocArray(wt.refArrType.ID, 0x4000_0000); err == nil {
		t.Fatalf("AllocArray(0x4000_0000) succeeded; want overflow error")
	}
	if _, err := s.AllocPretenuredArray(wt.refArrType.ID, 0x4000_0000); err == nil {
		t.Fatalf("AllocPretenuredArray(0x4000_0000) succeeded; want overflow error")
	}
	if _, err := s.AllocArray(wt.refArrType.ID, 0xFFFF_FFFF); err == nil {
		t.Fatalf("AllocArray(0xFFFF_FFFF) succeeded; want overflow error")
	}
}

func TestBugHuntAbortedCandidateOutgoingPatch(t *testing.T) {
	cfg := Config{
		Mode:                      ModeSTW,
		NurseryBlocks:             1,
		MaxIncomingPerBlock:       1, // force candidate block A to abort on 2+ incoming refs
		EvacOccupiedLineThreshold: 0.99,
		EvacBudgetBytes:           4 << 20,
		VerifyAfterCollect:        true,
	}

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	wt := registerWorkloadTypes(t, eng.Registry)
	offLeft := wt.nodeType.Fields[1].Offset
	offRight := wt.nodeType.Fields[2].Offset
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var rootB, rootA types.WasmRef
	s.RegisterGlobalRoot(&rootB)
	s.RegisterGlobalRoot(&rootA)
	var extRoots [3]types.WasmRef
	for i := range extRoots {
		s.RegisterGlobalRoot(&extRoots[i])
	}

	bRef, err := s.AllocStruct(wt.nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.StructSetRef(bRef, offRight, types.WasmRef((777<<1)|1))
	rootB = bRef
	for i := 0; i < 2000; i++ {
		_, _ = s.AllocStruct(wt.nodeType.ID)
	}
	s.MinorGC()

	aRef, err := s.AllocStruct(wt.nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.StructSetRef(aRef, offLeft, rootB)
	rootA = aRef
	for i := 0; i < 2000; i++ {
		_, _ = s.AllocStruct(wt.nodeType.ID)
	}
	s.MinorGC()

	for i := range extRoots {
		eRef, err := s.AllocStruct(wt.nodeType.ID)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.StructSetRef(eRef, offLeft, rootA)
		extRoots[i] = eRef
	}
	s.MinorGC()

	// Cycle 1 establishes baseline; cycle 2 triggers evacuation with block A aborted and block B moved.
	s.CollectMajor()
	s.CollectMajor()

	gotB, err := s.StructGetRef(rootA, offLeft)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := s.StructGetRef(gotB, offRight)
	if err != nil || tag != types.WasmRef((777<<1)|1) {
		t.Fatalf("after aborted-candidate evac: A.left.right = %#x, err=%v; want i31(777)", tag, err)
	}
}

func TestBugHuntSluiceIncrementalSweepMidGrowth(t *testing.T) {
	cfg := Config{
		Mode:               ModeSluice,
		NurseryBlocks:      1,
		VerifyAfterCollect: true,
	}

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	wt := registerWorkloadTypes(t, eng.Registry)
	noPtrArr, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		Final:       true,
		ElemStorage: types.StorageI64,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ptrRoots := make([]types.WasmRef, 80)
	noPtrRoots := make([]types.WasmRef, 80)
	for i := range ptrRoots {
		r, err := s.AllocPretenuredArray(wt.refArrType.ID, 1800)
		if err != nil {
			t.Fatal(err)
		}
		ptrRoots[i] = r
		s.RegisterGlobalRoot(&ptrRoots[i])
	}
	for i := range noPtrRoots {
		r, err := s.AllocPretenuredArray(noPtrArr.ID, 900)
		if err != nil {
			t.Fatal(err)
		}
		noPtrRoots[i] = r
		s.RegisterGlobalRoot(&noPtrRoots[i])
	}

	s.startMajorCycleLocked()
	s.drainMarkWorkLocked(-1)
	s.finishMajorCycleLocked()

	s.sweepStepLocked(len(s.tenuredBlocks) + 5)

	for i := 0; i < 8; i++ {
		r, err := s.AllocPretenuredArray(wt.refArrType.ID, 1800)
		if err != nil {
			t.Fatal(err)
		}
		ptrRoots = append(ptrRoots, r)
		s.RegisterGlobalRoot(&ptrRoots[len(ptrRoots)-1])
	}

	s.finishAllSweepLocked()
}

func TestBugHuntDredgeEnterNativeParkAndAdaptiveRace(t *testing.T) {
	cfg := Config{
		Mode:        ModeDredge,
		DecayWindow: 5 * time.Millisecond,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	wt := registerWorkloadTypes(t, eng.Registry)
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	s.EnterNative()
	s.ParkForHostCall()
	s.UnparkFromHostCall()
	s.LeaveNative()

	for iter := 0; iter < 10; iter++ {
		s.EnterNative()
		for i := 0; i < 8000; i++ {
			_, _ = s.AllocStruct(wt.nodeType.ID)
		}
		s.LeaveNative()
		time.Sleep(time.Millisecond)
	}
}

func TestBugHuntDredgeLazyExternTabAndCollectMajorLockedRace(t *testing.T) {
	cfg := Config{
		Mode:              ModeDredge,
		NurseryBlocks:     1,
		MajorTriggerBytes: 64 << 10,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	wt := registerWorkloadTypes(t, eng.Registry)
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	roots := make([]types.WasmRef, 30)
	for i := range roots {
		r, err := s.AllocPretenuredArray(wt.refArrType.ID, 1500)
		if err != nil {
			t.Fatal(err)
		}
		roots[i] = r
		s.RegisterGlobalRoot(&roots[i])
	}

	s.EnterRunning()
	s.maybeStartMajorCycle(true)
	ext := s.NewExternVal("concurrent-extern")
	_ = s.ArraySetRef(roots[0], 0, ext)
	_ = s.ArraySetRef(roots[0], 0, types.NullRef)
	s.CollectMajorLocked()
	s.LeaveRunning()
}

// TestBumpFastSlabRewindAndCheckpoint verifies ModeBumpOnly's contiguous slab
// growth, inline large bump allocations (> 8192 B), O(1) clean-boundary rewind
// with overflow consolidation, pretenured const-expr allocation, and
// CheckpointBumpInit() card-isolated pinning & mutation-escape soundness.
func TestBumpFastSlabRewindAndCheckpoint(t *testing.T) {
	cfg := Config{Mode: ModeBumpOnly}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)
	noPtrArr, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		ElemStorage: types.StorageI32,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	nodeType, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind: types.KindStruct,
		Fields: []types.FieldSpec{
			{Storage: types.StorageI32, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 1. Pretenured const-expr allocation (pointer-free + pointer-bearing) must
	// not set DirtyGlobals or dirty tenured cards.
	var pretenuredGlobal types.WasmRef
	s.RegisterGlobalRoot(&pretenuredGlobal)
	s.SetPretenureAlloc(true)
	preArr, err := s.AllocArray(noPtrArr.ID, 4)
	if err != nil {
		t.Fatal(err)
	}
	if s.IsNurseryRef(preArr) {
		t.Fatalf("expected pretenured pointer-free array, got nursery ref")
	}
	if s.Ctx.BarrierFlags != 0 {
		t.Fatalf("pointer-free pretenured array should not set BarrierFlags, got %d", s.Ctx.BarrierFlags)
	}
	preInner, err := s.AllocStruct(nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	preOuter, err := s.AllocStruct(nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StructSetRef(preOuter, nodeType.Fields[1].Offset, preInner); err != nil {
		t.Fatal(err)
	}
	pretenuredGlobal = preOuter
	s.SetPretenureAlloc(false)
	if !s.canFastResetEpochLocked() {
		t.Fatalf("pretenured const-expr init should leave store clean for fast reset")
	}

	// 2. Large non-pretenured bump objects (> 8192 B) stay inline in bump slabs
	// without allocating LOS extents, and overflow consolidates on clean reset.
	s.EnterNative()
	bigNoPtr, err := s.AllocArrayRaw(noPtrArr.ID, 16384) // 64 KiB + header
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsNurseryRef(bigNoPtr) {
		t.Fatalf("expected large bump array to allocate inline in bump slab")
	}
	if len(s.losList) != 0 {
		t.Fatalf("expected zero LOS extents for 64 KiB inline bump array, got %d", len(s.losList))
	}
	// Overflow ptr slab across > 64 KiB of temporary structs.
	for i := 0; i < 6000; i++ {
		if _, err := s.AllocStruct(nodeType.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.bumpSlabs) == 0 {
		t.Fatalf("expected ptr bump slab overflow before clean boundary reset")
	}
	s.LeaveNativeCleanBoundary()
	if len(s.bumpSlabs) != 0 || s.Ctx.AllocPtr != s.bumpFloor {
		t.Fatalf("expected clean reset to consolidate overflow slabs and rewind AllocPtr (bumpSlabs=%d)", len(s.bumpSlabs))
	}
	chunksAfterConsolidate := eng.Cage.CommittedChunks()
	for iter := 0; iter < 10; iter++ {
		s.EnterNative()
		for i := 0; i < 6000; i++ {
			if _, err := s.AllocStruct(nodeType.ID); err != nil {
				t.Fatal(err)
			}
		}
		s.LeaveNativeCleanBoundary()
	}
	if got := eng.Cage.CommittedChunks(); got != chunksAfterConsolidate {
		t.Fatalf("expected flat committed chunks across clean iterations: got %d, want %d", got, chunksAfterConsolidate)
	}

	// 3. CheckpointBumpInit: simulate (start) allocating a mutable struct in the
	// bump slab and storing it into a global, then running clean requests (even
	// overflowing the slab!) followed by a mutating request that escapes a new
	// ephemeral node into the pinned struct.
	var startGlobal types.WasmRef
	s.RegisterGlobalRoot(&startGlobal)
	s.EnterNative()
	pinnedNode, err := s.AllocStruct(nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	pinnedAddr := eng.Cage.RefToAddr(pinnedNode)
	*(*uint32)(cage.Ptr(pinnedAddr + uintptr(nodeType.Fields[0].Offset))) = 0x12345678
	s.WriteGlobalRef(&startGlobal, pinnedNode)
	s.LeaveNative()

	s.CheckpointBumpInit()
	if s.Ctx.DirtyGlobals != 0 {
		t.Fatalf("CheckpointBumpInit should clear DirtyGlobals")
	}
	if s.bumpFloor%cage.CardSize != 0 {
		t.Fatalf("CheckpointBumpInit should card-align bumpFloor, got %#x", s.bumpFloor)
	}
	if !s.canFastResetEpochLocked() {
		t.Fatalf("store should be clean immediately after CheckpointBumpInit")
	}

	// Clean request that overflows the slab containing pinnedNode -> moves pinned
	// slab into bumpPinnedPtrSlabs while still rewinding ephemeral allocations.
	resetsBefore := s.Stats.EpochResetsFast
	s.EnterNative()
	for i := 0; i < 30000; i++ {
		r, err := s.AllocStruct(nodeType.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StructSetRef(r, nodeType.Fields[1].Offset, r); err != nil {
			t.Fatal(err)
		}
	}
	s.LeaveNativeCleanBoundary()
	if s.Stats.EpochResetsFast != resetsBefore+1 {
		t.Fatalf("clean request after CheckpointBumpInit should fast-reset")
	}
	if got := *(*uint32)(cage.Ptr(eng.Cage.RefToAddr(startGlobal) + uintptr(nodeType.Fields[0].Offset))); got != 0x12345678 {
		t.Fatalf("pinned start node clobbered: got %#x, want 0x12345678", got)
	}
	s.VerifyHeap("after clean overflow post-checkpoint")

	// Escaping request: mutate pinnedNode.field1 = ephemeralChild. Because
	// pinnedNode sits in a pinned card-tracked region, rewind MUST be blocked!
	s.EnterNative()
	ephemeralChild, err := s.AllocStruct(nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	childAddr := eng.Cage.RefToAddr(ephemeralChild)
	*(*uint32)(cage.Ptr(childAddr + uintptr(nodeType.Fields[0].Offset))) = 0xCAFEBABE
	if err := s.StructSetRef(startGlobal, nodeType.Fields[1].Offset, ephemeralChild); err != nil {
		t.Fatal(err)
	}
	resetsBeforeEscape := s.Stats.EpochResetsFast
	s.LeaveNativeCleanBoundary()
	if s.Stats.EpochResetsFast != resetsBeforeEscape {
		t.Fatalf("mutation of pinned bump node MUST block fast rewind!")
	}

	// Subsequent heavy allocations must NOT overwrite ephemeralChild.
	s.EnterNative()
	for i := 0; i < 20000; i++ {
		if _, err := s.AllocStruct(wt.nodeType.ID); err != nil {
			t.Fatal(err)
		}
	}
	s.LeaveNativeCleanBoundary()
	gotChild, err := s.StructGetRef(startGlobal, nodeType.Fields[1].Offset)
	if err != nil || gotChild != ephemeralChild {
		t.Fatalf("escaped child ref corrupted: got %#x err=%v, want %#x", gotChild, err, ephemeralChild)
	}
	if got := *(*uint32)(cage.Ptr(eng.Cage.RefToAddr(gotChild) + uintptr(nodeType.Fields[0].Offset))); got != 0xCAFEBABE {
		t.Fatalf("escaped child payload overwritten: got %#x, want 0xCAFEBABE", got)
	}
	s.VerifyHeap("after escape into pinned bump node")
}
