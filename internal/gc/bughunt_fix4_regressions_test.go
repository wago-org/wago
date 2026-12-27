// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// Regression test for [GC-CORE-1]: markRefInBlock must not underflow when
// curBlkBase is not 32 KiB-aligned and addr < curBlkBase shares upper bits.
func TestParallelMarkRefInBlockUnalignedBaseNoUnderflow(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeDredge, WorkerCount: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:   types.KindStruct,
		Fields: []types.FieldSpec{{Storage: types.StorageI32, Mutable: true}},
	})
	if err != nil {
		t.Fatalf("RegisterSingle: %v", err)
	}

	s, err := eng.NewStore(Config{Mode: ModeDredge, VerifyAfterCollect: true})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer s.Close()

	// Allocate two objects in separate tenured blocks so obj1 is at a lower address
	// than blk2. Even if blk2 is not 32KiB-aligned and shares upper bits with obj1,
	// markRefInBlock must treat obj1 as out-of-block instead of underflowing off.
	s.SetPretenureAlloc(true)
	r1, err := s.AllocStruct(nodeDesc.ID)
	if err != nil {
		t.Fatalf("AllocStruct r1: %v", err)
	}
	// Force allocation of a second tenured block.
	blk2, err := s.allocBlockFromWarmOrCage(0, cage.ChunkTenured)
	if err != nil {
		t.Fatalf("allocBlockFromWarmOrCage: %v", err)
	}
	s.tenuredBlocks = append(s.tenuredBlocks, blk2)
	s.currentCycle = 1

	p := &parallelMarkState{
		s:      s,
		deques: make([]workerDeque, 1),
	}
	p.wakeCond = sync.NewCond(&p.wakeMu)

	// Simulate an unaligned curBlkBase above r1's address within the same 32KiB xor window.
	r1Addr := eng.Cage.RefToAddr(r1)
	fakeCurBlkBase := r1Addr + 64
	selfDirty := false
	p.markRefInBlock(0, r1, blk2, fakeCurBlkBase, &selfDirty)
	if selfDirty {
		t.Fatalf("expected cross-block markRef fallback, not intra-block mark with underflow")
	}
}

// Regression test for [GC-CORE-2]: CollectMajorLocked must flush s.satbLocal
// so objects whose last reference was logged in satbLocal stay alive.
func TestCollectMajorLockedFlushesSATBLocal(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeSluice})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	boxDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind: types.KindStruct,
		Fields: []types.FieldSpec{
			{Storage: types.StorageGCWord, Mutable: true},
			{Storage: types.StorageI32, Mutable: true},
		},
	})
	if err != nil {
		t.Fatalf("RegisterSingle: %v", err)
	}

	s, err := eng.NewStore(Config{Mode: ModeSluice, DisableEvacuation: true, VerifyAfterCollect: true})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer s.Close()

	s.SetPretenureAlloc(true)
	child, err := s.AllocStruct(boxDesc.ID)
	if err != nil {
		t.Fatalf("AllocStruct child: %v", err)
	}
	parent, err := s.AllocStruct(boxDesc.ID)
	if err != nil {
		t.Fatalf("AllocStruct parent: %v", err)
	}
	if err := s.StructSetRef(parent, boxDesc.Fields[0].Offset, child); err != nil {
		t.Fatalf("StructSetRef: %v", err)
	}
	parentSlot := parent
	s.RegisterGlobalRoot(&parentSlot)

	// Start a major cycle (child is NOT in rootSnapshot directly; only reachable
	// via parent). Overwrite parent's field to null -> logs child into s.satbLocal
	// (without overflowing satbLocal into satbQueue!).
	s.mu.Lock()
	s.startMajorCycleLocked()
	if err := s.StructSetRef(parentSlot, boxDesc.Fields[0].Offset, types.NullRef); err != nil {
		s.mu.Unlock()
		t.Fatalf("StructSetRef null: %v", err)
	}
	// Finish major cycle synchronously via CollectMajorLocked.
	// Without FlushSATBLocal, child would be unmarked and swept!
	s.CollectMajorLocked()
	s.mu.Unlock()

	if !s.IsCheckedRefLive(child) {
		t.Fatalf("expected child logged in satbLocal to survive CollectMajorLocked")
	}
}

// Regression test for [GC-CORE-3], [GC-DEEP-2], [GC2-7]:
// ModeDredge EnterNative vs tryDecayWarmPool / returnBlockToWarmPool races, and
// preserving zeroed AllocLimit/NoPtrLimit while Poll == 1.
func TestDredgeEnterNativeDecayRaceAndPollLimit(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeDredge, WorkerCount: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	s, err := eng.NewStore(Config{
		Mode:            ModeDredge,
		WarmFloorBlocks: 1,
		DecayWindow:     time.Nanosecond,
		NurseryBlocks:   4,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer s.Close()

	// Test 1: storeNurseryLimit must not overwrite zeroed AllocLimit/NoPtrLimit while Poll == 1.
	atomic.StoreUint32(&s.Ctx.Poll, 1)
	atomic.StoreUintptr(&s.Ctx.AllocLimit, 0)
	atomic.StoreUintptr(&s.Ctx.NoPtrLimit, 0)
	s.storeNurseryLimit(&s.Ctx.AllocLimit, 0x12340000)
	s.storeNurseryLimit(&s.Ctx.NoPtrLimit, 0x56780000)
	if got := atomic.LoadUintptr(&s.Ctx.AllocLimit); got != 0 {
		t.Fatalf("AllocLimit overwritten while Poll==1: got %#x, want 0", got)
	}
	if got := atomic.LoadUintptr(&s.Ctx.NoPtrLimit); got != 0 {
		t.Fatalf("NoPtrLimit overwritten while Poll==1: got %#x, want 0", got)
	}
	atomic.StoreUint32(&s.Ctx.Poll, 0)

	// Test 2: Concurrent EnterNative + returnBlockToWarmPool vs tryDecayWarmPool under -race.
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				s.tryDecayWarmPool(time.Now().Add(time.Hour).UnixNano())
			}
		}
	}()

	for i := 0; i < 64; i++ {
		s.EnterNative()
		b1, err := s.allocBlockFromWarmOrCage(s.currentCycle, cage.ChunkNursery)
		if err != nil {
			s.LeaveNative()
			t.Fatalf("allocBlockFromWarmOrCage b1: %v", err)
		}
		b2, err := s.allocBlockFromWarmOrCage(s.currentCycle, cage.ChunkNursery)
		if err != nil {
			s.LeaveNative()
			t.Fatalf("allocBlockFromWarmOrCage b2: %v", err)
		}
		now := time.Now().Add(-time.Second).UnixNano()
		s.returnBlockToWarmPool(b1, now)
		s.returnBlockToWarmPool(b2, now)
		s.LeaveNative()
	}
	close(done)
	wg.Wait()
}

// Regression test for [GC-DEEP-1]: multi-store SATB cross-store heap isolation
// and deferring FreeNurserySlab / DecommitBlock while s.cycleActive == true.
func TestMultiStoreSATBIsolationAndCycleActiveQuarantine(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeDredge, WorkerCount: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:   types.KindStruct,
		Fields: []types.FieldSpec{{Storage: types.StorageI32, Mutable: true}},
	})
	if err != nil {
		t.Fatalf("RegisterSingle: %v", err)
	}
	bigArrDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		ElemStorage: types.StorageI64,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatalf("RegisterSingle bigArr: %v", err)
	}

	sA, err := eng.NewStore(Config{Mode: ModeSluice, WarmFloorBlocks: 0, DecayWindow: time.Nanosecond})
	if err != nil {
		t.Fatalf("NewStore A: %v", err)
	}
	defer sA.Close()
	sB, err := eng.NewStore(Config{Mode: ModeSluice})
	if err != nil {
		t.Fatalf("NewStore B: %v", err)
	}
	defer sB.Close()

	// Allocate a tenured small object and a LOS object owned by Store B.
	sB.SetPretenureAlloc(true)
	bSmall, err := sB.AllocStruct(nodeDesc.ID)
	if err != nil {
		t.Fatalf("sB AllocStruct: %v", err)
	}
	bLOS, err := sB.AllocArray(bigArrDesc.ID, 2048) // > 8192 bytes -> LOS
	if err != nil {
		t.Fatalf("sB AllocArray LOS: %v", err)
	}

	// Start a major cycle on Store A and inject Store B's refs into Store A's markRef
	// and parallelMarkState.markRef. Store A MUST ignore them because StoreID != sA.ID.
	sA.mu.Lock()
	sA.startMajorCycleLocked()
	if sA.markRef(bSmall) {
		sA.mu.Unlock()
		t.Fatalf("Store A markRef erroneously marked Store B small object")
	}
	if sA.markRef(bLOS) {
		sA.mu.Unlock()
		t.Fatalf("Store A markRef erroneously marked Store B LOS object")
	}
	p := &parallelMarkState{s: sA, deques: make([]workerDeque, 1)}
	p.wakeCond = sync.NewCond(&p.wakeMu)
	p.markRef(0, bSmall)
	p.markRef(0, bLOS)

	bSmallAddr := eng.Cage.RefToAddr(bSmall)
	bBlk := eng.Cage.BlockAt(eng.Cage.AddrToChunk(bSmallAddr))
	if bBlk.HasMarkBit(bSmallAddr - uintptr(unsafe.Pointer(bBlk))) {
		sA.mu.Unlock()
		t.Fatalf("Store B block MarkBit was corrupted by Store A marker")
	}
	bLOSHdr := eng.Cage.LookupLOSHead(eng.Cage.RefToAddr(bLOS))
	if bLOSHdr.Marked != 0 || bLOSHdr.MarkState.Load() != 0 {
		sA.mu.Unlock()
		t.Fatalf("Store B LOS Marked was corrupted by Store A marker")
	}

	// Verify decayWarmPoolLocked does not decommit blocks while sA.cycleActive == true.
	wb, err := sA.allocBlockFromWarmOrCage(sA.currentCycle, cage.ChunkNursery)
	if err != nil {
		sA.mu.Unlock()
		t.Fatalf("allocBlockFromWarmOrCage: %v", err)
	}
	sA.returnBlockToWarmPool(wb, 1)
	if dec := sA.decayWarmPoolLocked(time.Now().UnixNano(), 10); dec != 0 {
		sA.mu.Unlock()
		t.Fatalf("decayWarmPoolLocked decommitted %d blocks while cycleActive==true", dec)
	}

	// Verify resetNurseryLocked quarantines replaced nursery slabs while cycleActive == true.
	start, end, chunk, err := eng.Cage.AllocNurserySlab(sA.currentCycle, 2)
	if err != nil {
		sA.mu.Unlock()
		t.Fatalf("AllocNurserySlab: %v", err)
	}
	sA.nurserySlabStart, sA.nurserySlabEnd = start, end
	sA.nurserySlabChunk, sA.nurserySlabChunks = chunk, 2
	sA.cfg.NurseryBlocks = 4
	sA.nurseryWantGrow = true
	sA.resetNurseryLocked()
	if len(sA.quarantineSlabs) != 1 || sA.quarantineSlabs[0].chunk != chunk {
		sA.mu.Unlock()
		t.Fatalf("expected old nursery slab chunk %d to be quarantined during cycleActive, got %+v", chunk, sA.quarantineSlabs)
	}
	if kind := cage.EntryKind(eng.Cage.LoadChunkEntry(chunk)); kind != cage.ChunkNursery {
		sA.mu.Unlock()
		t.Fatalf("quarantined nursery slab chunk %d freed prematurely: kind=%v", chunk, kind)
	}
	sA.finishMajorCycleLocked()
	sA.finishAllSweepLocked()
	if len(sA.quarantineSlabs) != 0 {
		sA.mu.Unlock()
		t.Fatalf("expected quarantineSlabs drained after cycle end, got %d", len(sA.quarantineSlabs))
	}
	if kind := cage.EntryKind(eng.Cage.LoadChunkEntry(chunk)); kind != cage.ChunkFree {
		sA.mu.Unlock()
		t.Fatalf("expected quarantined nursery slab chunk %d freed after cycle end, got kind=%v", chunk, kind)
	}
	sA.mu.Unlock()
}

// Regression test for [GC-CORE-6] & [GC-DEEP-7]: concurrent DREDGE CollectMajor
// loops cleanly under contention and updates EvacAborts without data races.
func TestDredgeCollectMajorContentionAndEvacAbortsRaceFree(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeDredge, WorkerCount: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:   types.KindStruct,
		Fields: []types.FieldSpec{{Storage: types.StorageGCWord, Mutable: true}},
	})
	if err != nil {
		t.Fatalf("RegisterSingle: %v", err)
	}

	s, err := eng.NewStore(Config{
		Mode:                      ModeDredge,
		MaxIncomingPerBlock:       1,
		EvacOccupiedLineThreshold: 0.99,
		EvacBudgetBytes:           1 << 20,
		MajorTriggerBytes:         1 << 20,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer s.Close()

	// Build a tenured target object with multiple incoming refs from another tenured block
	// to force EvacAbort during concurrent marking.
	s.EnterNative()
	s.SetPretenureAlloc(true)
	target, err := s.AllocStruct(nodeDesc.ID)
	if err != nil {
		s.LeaveNative()
		t.Fatalf("AllocStruct target: %v", err)
	}
	roots := make([]types.WasmRef, 0, 12)
	// Force target into its own block by finishing a cycle first, then creating a second block.
	roots = append(roots, target)
	s.RegisterRootSource(func(visit func(*types.WasmRef)) {
		for i := range roots {
			visit(&roots[i])
		}
	})
	s.LeaveNative()
	s.CollectMajor()

	s.EnterNative()
	s.holeBlock = nil
	s.holeCursor, s.holeLimit = 0, 0
	s.partialBlocks = nil
	for i := 0; i < 8; i++ {
		holder, err := s.AllocStruct(nodeDesc.ID)
		if err != nil {
			s.LeaveNative()
			t.Fatalf("AllocStruct holder: %v", err)
		}
		if err := s.StructSetRef(holder, nodeDesc.Fields[0].Offset, roots[0]); err != nil {
			s.LeaveNative()
			t.Fatalf("StructSetRef: %v", err)
		}
		roots = append(roots, holder)
	}
	s.LeaveNative()

	// Run two concurrent CollectMajor calls to exercise the CAS loop in [GC-DEEP-7].
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			s.CollectMajor()
		}()
	}
	wg.Wait()

	s.mu.Lock()
	cycles := s.Stats.MajorCycles
	s.mu.Unlock()
	if cycles < 3 {
		t.Fatalf("expected >= 3 major cycles after 3 CollectMajor calls, got %d", cycles)
	}
}

// Regression test for [GC-DEEP-11]: VerifyHeap checks single-block curNursery
// bump bounds and verifyBeforeFinalPause checks LineMarks.
func TestVerifyCoreSingleBlockNurseryAndLineMarks(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeSluice})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:   types.KindStruct,
		Fields: []types.FieldSpec{{Storage: types.StorageI32, Mutable: true}},
	})
	if err != nil {
		t.Fatalf("RegisterSingle: %v", err)
	}

	// Case 1: single-block curNursery unwound ref triggers VerifyHeap panic.
	s1, err := eng.NewStore(Config{Mode: ModeSluice, VerifyAfterCollect: true})
	if err != nil {
		t.Fatalf("NewStore s1: %v", err)
	}
	defer s1.Close()

	blk, err := s1.allocBlockFromWarmOrCage(0, cage.ChunkNursery)
	if err != nil {
		t.Fatalf("allocBlockFromWarmOrCage: %v", err)
	}
	s1.nurseryBlocks = append(s1.nurseryBlocks, blk)
	s1.curNursery = blk
	objAddr := cage.BlockPayloadStart(blk)
	s1.initObjectAt(objAddr, nodeDesc, nodeDesc.Size, 0, false, true)
	dangling := eng.Cage.AddrToRef(objAddr)
	// Rewind AllocPtr back to BlockPayloadStart so objAddr >= AllocPtr!
	s1.Ctx.AllocPtr = objAddr
	s1.RegisterGlobalRoot(&dangling)

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		s1.VerifyHeap("single-block nursery bounds test")
	}()
	if !panicked {
		t.Fatalf("expected VerifyHeap to panic on unwound ref in single-block curNursery")
	}

	// Case 2: verifyBeforeFinalPause catches missing LineMarks on marked tenured object.
	s2, err := eng.NewStore(Config{Mode: ModeSluice, VerifyAfterCollect: true})
	if err != nil {
		t.Fatalf("NewStore s2: %v", err)
	}
	defer s2.Close()

	s2.SetPretenureAlloc(true)
	tenuredRef, err := s2.AllocStruct(nodeDesc.ID)
	if err != nil {
		t.Fatalf("AllocStruct: %v", err)
	}
	s2.RegisterGlobalRoot(&tenuredRef)
	s2.mu.Lock()
	s2.startMajorCycleLocked()
	s2.drainMarkWorkLocked(-1)
	// Intentionally clear LineMarks while keeping MarkBits set.
	tAddr := eng.Cage.RefToAddr(tenuredRef)
	tBlk := eng.Cage.BlockAt(eng.Cage.AddrToChunk(tAddr))
	clear(tBlk.LineMarks[:])

	panicked = false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		s2.verifyBeforeFinalPause()
	}()
	s2.mu.Unlock()
	if !panicked {
		t.Fatalf("expected verifyBeforeFinalPause to panic on missing LineMarks")
	}
}
