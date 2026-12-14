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

func TestEngineCloseWithQueuedStoresDoesNotDeadlock(t *testing.T) {
	cfg := Config{
		Mode:        ModeDredge,
		WorkerCount: 1,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stores := make([]*Store, 64)
	for i := range stores {
		s, err := eng.NewStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = s
	}
	// Queue all 64 stores onto workCh, then immediately close the Engine.
	for _, s := range stores {
		eng.enqueueCycle(s)
	}
	done := make(chan error, 1)
	go func() {
		done <- eng.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Engine.Close returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Engine.Close deadlocked with queued stores")
	}
}

func TestMixedAbortedAndEvacuatedCandidates(t *testing.T) {
	cfg := Config{
		Mode:               ModeSluice,
		VerifyAfterCollect: true,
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

	s.EnterRunning()
	// Allocate two objects in separate tenured blocks via Minor GCs.
	objA, err := s.AllocStruct(wt.nodeType.ID)
	if err != nil {
		s.LeaveRunning()
		t.Fatal(err)
	}
	hA := s.PushRoot(objA)
	s.minorGC()

	// Force a fresh second tenured block by marking a second object in a new block.
	objB, err := s.AllocStruct(wt.nodeType.ID)
	if err != nil {
		s.LeaveRunning()
		t.Fatal(err)
	}
	hB := s.PushRoot(objB)
	s.minorGC()

	refA, _ := s.RootTable.Get(hA)
	refB, _ := s.RootTable.Get(hB)
	_ = s.StructSetRef(refA, wt.nodeType.Fields[1].Offset, refB)

	// Start a major cycle, mark both blocks as candidates, abort block A only.
	s.startMajorCycleLocked()
	blkA := s.Engine.Cage.BlockAt(s.Engine.Cage.AddrToChunk(s.Engine.Cage.RefToAddr(refA)))
	blkB := s.Engine.Cage.BlockAt(s.Engine.Cage.AddrToChunk(s.Engine.Cage.RefToAddr(refB)))
	if blkA != blkB {
		blkA.IsEvacCandidate = 1
		blkA.EvacAbort = 1
		blkB.IsEvacCandidate = 1
		blkB.EvacAbort = 0
		s.evacCandidates = append(s.evacCandidates[:0], blkA, blkB)
	}
	s.drainMarkWorkLocked(1 << 30)
	s.finishMajorCycleLocked()

	// Verify refA survived in place and its field still points to valid relocated refB.
	liveA, _ := s.RootTable.Get(hA)
	liveB, _ := s.RootTable.Get(hB)
	gotB, err := s.StructGetRef(liveA, wt.nodeType.Fields[1].Offset)
	if err != nil || gotB != liveB {
		s.LeaveRunning()
		t.Fatalf("aborted candidate outgoing ref = %#x (err=%v), want %#x", gotB, err, liveB)
	}
	s.LeaveRunning()
}

func TestAbortedCandidateForwardsDistinctEvacuatedBlock(t *testing.T) {
	cfg := Config{
		Mode:               ModeSluice,
		VerifyAfterCollect: true,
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

	s.EnterRunning()
	defer s.LeaveRunning()

	// Allocate refA directly into its own tenured block, then fill/rotate to ensure
	// refB lands in a distinct tenured block.
	objA, err := s.AllocPretenuredStruct(wt.nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	hA := s.PushRoot(objA)
	blkA := s.Engine.Cage.BlockAt(s.Engine.Cage.AddrToChunk(s.Engine.Cage.RefToAddr(objA)))

	// Force a fresh tenured block for objB by resetting the hole cursor.
	s.holeBlock = nil
	s.holeCursor = 0
	s.holeLimit = 0
	s.partialBlocks = nil
	objB, err := s.AllocPretenuredStruct(wt.nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	hB := s.PushRoot(objB)
	blkB := s.Engine.Cage.BlockAt(s.Engine.Cage.AddrToChunk(s.Engine.Cage.RefToAddr(objB)))
	if blkA == blkB {
		t.Fatalf("expected distinct tenured blocks, both in chunk %d", blkA.ChunkIdx)
	}
	if err := s.StructSetRef(objA, wt.nodeType.Fields[1].Offset, objB); err != nil {
		t.Fatal(err)
	}

	s.startMajorCycleLocked()
	blkA.IsEvacCandidate = 1
	blkA.EvacAbort = 1
	blkB.IsEvacCandidate = 1
	blkB.EvacAbort = 0
	s.evacCandidates = append(s.evacCandidates[:0], blkA, blkB)
	s.drainMarkWorkLocked(1 << 30)
	s.finishMajorCycleLocked()

	liveA, _ := s.RootTable.Get(hA)
	liveB, _ := s.RootTable.Get(hB)
	if liveA != objA {
		t.Fatalf("aborted candidate object moved: got %#x want %#x", liveA, objA)
	}
	if liveB == objB {
		t.Fatalf("evacuated candidate object did not move: still %#x", liveB)
	}
	gotB, err := s.StructGetRef(liveA, wt.nodeType.Fields[1].Offset)
	if err != nil || gotB != liveB {
		t.Fatalf("aborted candidate outgoing ref = %#x (err=%v), want %#x", gotB, err, liveB)
	}
}

func TestAllocArrayOverflowRejected(t *testing.T) {
	cfg := Config{Mode: ModeSluice}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)
	arrDesc := wt.refArrType
	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	s.EnterRunning()
	defer s.LeaveRunning()

	for _, length := range []uint32{0x4000_0000, 0x7FFF_FFFF, 0xFFFF_FFFF} {
		if ref, err := s.AllocArray(arrDesc.ID, length); err != cage.ErrInvalidSize || ref != types.NullRef {
			t.Fatalf("AllocArray(%#x) = (%#x, %v), want (NullRef, ErrInvalidSize)", length, ref, err)
		}
		if ref, err := s.AllocPretenuredArray(arrDesc.ID, length); err != cage.ErrInvalidSize || ref != types.NullRef {
			t.Fatalf("AllocPretenuredArray(%#x) = (%#x, %v), want (NullRef, ErrInvalidSize)", length, ref, err)
		}
	}
}
