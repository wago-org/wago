// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// TestImmixGT500ConcurrentStores verifies Section 6 Layer 3 gate:
// 500+ concurrent Stores sharing one Engine worker pool with Running, Parked,
// and Idle handshakes under -tags=gcverify.
func TestImmixGT500ConcurrentStores(t *testing.T) {
	cfg := Config{
		Mode:              ModeDredge,
		NurseryBlocks:     2,
		MajorTriggerBytes: 32 * 1024,
		MajorGrowthFactor: 1.5,
		WorkerCount:       4,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)

	const numStores = 512
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64) // cap simultaneous active goroutines while creating 512 Stores
	for sid := 0; sid < numStores; sid++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(id int) {
			defer wg.Done()
			defer func() { <-sem }()
			st, err := eng.NewStore(cfg)
			if err != nil {
				t.Errorf("store %d: %v", id, err)
				return
			}
			defer st.Close()
			var root types.WasmRef
			st.RegisterGlobalRoot(&root)
			st.EnterRunning()
			for i := 0; i < 60; i++ {
				if i%8 == 0 {
					st.CheckSafepoint()
				}
				if i%23 == 0 {
					st.ParkForHostCall()
					st.UnparkFromHostCall()
				}
				r, err := st.AllocStruct(wt.nodeType.ID)
				if err != nil {
					t.Errorf("store %d alloc: %v", id, err)
					st.LeaveRunning()
					return
				}
				if types.IsHeapRef(root) {
					_ = st.StructSetRef(r, wt.nodeType.Fields[1].Offset, root)
				}
				st.WriteGlobalRef(&root, r)
			}
			st.LeaveRunning()
		}(sid)
	}
	wg.Wait()
}

// TestConcurrentPromotionDuringMarking stresses Invariants 5, 8, and 9:
// mutator continuously allocates in nursery, triggers Minor GC promotions into
// fresh AllocCycle == currentCycle chunks published via publishChunks, and
// writes those promoted refs into pre-existing tenured objects while the
// DREDGE worker concurrently scans them.
func TestConcurrentPromotionDuringMarking(t *testing.T) {
	cfg := Config{
		Mode:               ModeDredge,
		NurseryBlocks:      1, // aggressive Minor GCs during marking
		MajorTriggerBytes:  32 * 1024,
		MajorGrowthFactor:  1.15,
		MaxTerminateRounds: 2,
		WorkerCount:        2,
		VerifyAfterCollect: true,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)
	st, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed a long-lived tenured backbone of 256 nodes.
	backbone := make([]types.WasmRef, 256)
	for i := range backbone {
		st.RegisterGlobalRoot(&backbone[i])
	}
	st.EnterRunning()
	for i := range backbone {
		r, err := st.AllocStruct(wt.nodeType.ID)
		if err != nil {
			st.LeaveRunning()
			t.Fatal(err)
		}
		st.WriteGlobalRef(&backbone[i], r)
	}
	st.LeaveRunning()
	st.MinorGC() // promote backbone to tenured

	// Rapidly allocate young objects, link them into tenured backbone, trigger
	// promotions + concurrent marking simultaneously.
	rng := rand.New(rand.NewSource(999111))
	st.EnterRunning()
	for step := 0; step < 3000; step++ {
		if step%8 == 0 {
			st.CheckSafepoint()
		}
		young, err := st.AllocStruct(wt.nodeType.ID)
		if err != nil {
			st.LeaveRunning()
			t.Fatal(err)
		}
		// Write young ref into a tenured backbone node (SATB + dual-bit card mark).
		idx := rng.Intn(len(backbone))
		_ = st.StructSetRef(backbone[idx], wt.nodeType.Fields[1].Offset, young)
		// Also allocate garbage to force frequent Minor GCs during active marking.
		if _, err := st.AllocArray(wt.byteArrType.ID, 256); err != nil {
			st.LeaveRunning()
			t.Fatal(err)
		}
	}
	st.LeaveRunning()
	st.CollectMajor()
	st.mu.Lock()
	st.VerifyHeap("post concurrent promotion stress")
	st.mu.Unlock()
	if st.Stats.MajorCycles == 0 || st.Stats.MinorCollections == 0 {
		t.Fatalf("expected both minor and major collections, got stats=%+v", st.Stats)
	}
}

// TestEvacuationAndAbortPaths exercises candidate selection, candidate-to-candidate
// forwarding, IncomingSlots patching, and MaxEvacWork abort behavior.
func TestEvacuationAndAbortPaths(t *testing.T) {
	for _, maxWork := range []int{65536, 1} {
		cfg := Config{
			Mode:                      ModeSluice,
			NurseryBlocks:             2,
			MajorTriggerBytes:         32 * 1024,
			MajorGrowthFactor:         1.2,
			EvacOccupiedLineThreshold: 0.90,
			EvacBudgetBytes:           256 * 1024,
			MaxEvacWork:               maxWork,
			VerifyAfterCollect:        true,
		}
		eng, err := NewEngine(cfg)
		if err != nil {
			t.Fatal(err)
		}
		wt := registerWorkloadTypes(t, eng.Registry)
		st, err := eng.NewStore(cfg)
		if err != nil {
			eng.Close()
			t.Fatal(err)
		}

		// Allocate 300 nodes, promote, then drop 80% to create sparse blocks -> EvacCandidates.
		roots := make([]types.WasmRef, 300)
		for i := range roots {
			st.RegisterGlobalRoot(&roots[i])
		}
		st.EnterRunning()
		for i := range roots {
			r, err := st.AllocStruct(wt.nodeType.ID)
			if err != nil {
				st.LeaveRunning()
				t.Fatal(err)
			}
			addr := eng.Cage.RefToAddr(r)
			*(*int32)(cage.Ptr(addr + uintptr(wt.nodeType.Fields[0].Offset))) = int32(i + 1)
			if i > 0 {
				_ = st.StructSetRef(r, wt.nodeType.Fields[1].Offset, roots[i-1])
			}
			st.WriteGlobalRef(&roots[i], r)
		}
		st.LeaveRunning()
		st.CollectMajor() // cycle 1: marks and establishes OccupiedLines

		// Drop 80% of roots so blocks become sparse.
		st.EnterRunning()
		for i := range roots {
			if i%5 != 0 {
				st.WriteGlobalRef(&roots[i], types.NullRef)
			}
		}
		st.LeaveRunning()
		st.CollectMajor() // cycle 2: sweeps sparse blocks -> low OccupiedLines
		st.CollectMajor() // cycle 3: selects EvacCandidates and evacuates (or aborts if maxWork == 1)

		// Verify all surviving roots still have exact node IDs.
		st.mu.Lock()
		st.VerifyHeap("post evacuation")
		for i := range roots {
			if i%5 == 0 {
				addr := eng.Cage.RefToAddr(roots[i])
				got := *(*int32)(cage.Ptr(addr + uintptr(wt.nodeType.Fields[0].Offset)))
				if got != int32(i+1) {
					st.mu.Unlock()
					t.Fatalf("maxWork=%d: root %d corrupted: got id %d want %d", maxWork, i, got, i+1)
				}
			}
		}
		st.mu.Unlock()
		st.Close()
		eng.Close()
	}
}

// TestDifferentialMultiSeedFuzz runs deterministic differential fuzzing across
// multiple seeds comparing STW (oracle), SLUICE, DREDGE (SIMD), and DREDGE
// (pure-Go scanner) under -tags=gcverify.
func TestDifferentialMultiSeedFuzz(t *testing.T) {
	seeds := []int64{101, 202, 303, 404, 505, 606}
	for _, seed := range seeds {
		sumSTW := runDeterministicGraphWorkload(t, ModeSTW, seed, 1500, 2.0)
		sumEpoch := runDeterministicGraphWorkload(t, ModeSluice, seed, 1500, 0.5)
		sumImmix := runDeterministicGraphWorkload(t, ModeDredge, seed, 1500, 2.0)
		if sumSTW != sumEpoch || sumSTW != sumImmix {
			t.Fatalf("seed %d checksum mismatch: stw=%#x epoch=%#x immix=%#x", seed, sumSTW, sumEpoch, sumImmix)
		}
	}
}

// TestWarmPoolDecayScavenging verifies Section 3.7 gradual decay scavenging
// decommits excess idle warm blocks after DecayWindow while keeping WarmFloorBlocks.
func TestWarmPoolDecayScavenging(t *testing.T) {
	cfg := Config{
		Mode:            ModeSluice,
		NurseryBlocks:   16,
		WarmFloorBlocks: 2,
		DecayWindow:     20 * time.Millisecond,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)
	st, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Allocate enough ephemeral garbage to fill 10 nursery blocks, then ResetEpoch.
	st.EnterRunning()
	for i := 0; i < 600; i++ {
		if _, err := st.AllocArray(wt.byteArrType.ID, 512); err != nil {
			st.LeaveRunning()
			t.Fatal(err)
		}
	}
	st.LeaveRunning()
	st.ResetEpoch()

	// Wait past DecayWindow and trigger ResetEpoch again -> excess warm blocks decommit!
	time.Sleep(35 * time.Millisecond)
	st.ResetEpoch()
	st.ResetEpoch()
	if st.Stats.BlocksDecommitted == 0 {
		t.Fatalf("expected idle warm blocks to be decommitted after DecayWindow, got 0")
	}
}
