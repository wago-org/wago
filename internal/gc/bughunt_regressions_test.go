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
