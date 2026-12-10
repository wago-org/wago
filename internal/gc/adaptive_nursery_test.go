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
	"github.com/wago-org/wago/internal/gc/roots"
	"github.com/wago-org/wago/internal/gc/types"
)

func TestDredgeAdaptiveNurseryGrowsAndShrinks(t *testing.T) {
	cfg := Config{Mode: ModeDredge}
	cfg.DecayWindow = time.Millisecond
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

	if s.cfg.NurseryBlocks != 32 {
		t.Fatalf("initial NurseryBlocks = %d, want 32", s.cfg.NurseryBlocks)
	}

	// Trigger >= 5 Minor GCs via nursery churn (all garbage) to grow nursery
	// from 32 -> 64 blocks.
	s.EnterRunning()
	for i := 0; i < 10; i++ {
		for j := 0; j < 20000; j++ {
			if _, err := s.AllocStruct(wt.nodeType.ID); err != nil {
				s.LeaveRunning()
				t.Fatal(err)
			}
		}
		if s.Stats.MinorCollections >= 5 && s.cfg.NurseryBlocks > 32 {
			break
		}
	}
	grownBlocks := s.cfg.NurseryBlocks
	minorCount := s.Stats.MinorCollections
	s.LeaveRunning()

	if grownBlocks <= 32 {
		t.Fatalf("expected adaptive nursery growth > 32 blocks after %d Minor GCs, got %d",
			minorCount, grownBlocks)
	}

	// Reset nursery to empty (simulating idle request boundary) and trigger decay.
	s.ResetEpoch()
	time.Sleep(5 * time.Millisecond)
	s.tryDecayWarmPool(time.Now().UnixNano())

	s.mu.Lock()
	shrunkBlocks := s.cfg.NurseryBlocks
	s.mu.Unlock()
	if shrunkBlocks != 32 {
		t.Fatalf("expected adaptive nursery to shrink back to 32 blocks on idle decay, got %d", shrunkBlocks)
	}
}

func TestExplicitNurseryDoesNotAdaptivelyGrow(t *testing.T) {
	cfg := Config{Mode: ModeDredge}
	cfg.NurseryBytes = 2 << 20 // 2 MiB explicit
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	s, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.cfg.NurseryBlocks != 64 {
		t.Fatalf("initial explicit NurseryBlocks = %d, want 64", s.cfg.NurseryBlocks)
	}
	s.EnterRunning()
	for i := 0; i < 6; i++ {
		s.minorGC()
	}
	s.LeaveRunning()
	if s.cfg.NurseryBlocks != 64 {
		t.Fatalf("explicit NurseryBlocks changed to %d, want fixed 64", s.cfg.NurseryBlocks)
	}
}

func TestDredgeParallelMinorGCPromotion(t *testing.T) {
	cfg := Config{
		Mode:               ModeDredge,
		WorkerCount:        4,
		NurseryBytes:       4 << 20, // 4 MiB nursery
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

	// Build 512 rooted subtrees (4,096 live nursery objects) with shared DAG
	// edges to exercise atomic CAS forwarding contention across 4 workers.
	s.EnterRunning()
	offID := wt.nodeType.Fields[0].Offset
	offNext := wt.nodeType.Fields[1].Offset
	offAux := wt.nodeType.Fields[2].Offset

	setID := func(r types.WasmRef, v int32) {
		*(*int32)(cage.Ptr(s.Engine.Cage.RefToAddr(r) + uintptr(offID))) = v
	}
	getID := func(r types.WasmRef) int32 {
		return *(*int32)(cage.Ptr(s.Engine.Cage.RefToAddr(r) + uintptr(offID)))
	}

	rootHandles := make([]roots.RootHandle, 512)
	sharedLeaf, err := s.AllocStruct(wt.nodeType.ID)
	if err != nil {
		s.LeaveRunning()
		t.Fatal(err)
	}
	setID(sharedLeaf, 999)
	for i := range rootHandles {
		head, err := s.AllocStruct(wt.nodeType.ID)
		if err != nil {
			s.LeaveRunning()
			t.Fatal(err)
		}
		setID(head, int32(i))
		cur := head
		for d := 0; d < 7; d++ {
			nxt, err := s.AllocStruct(wt.nodeType.ID)
			if err != nil {
				s.LeaveRunning()
				t.Fatal(err)
			}
			setID(nxt, int32(i*10+d+1))
			_ = s.StructSetRef(nxt, offAux, sharedLeaf)
			_ = s.StructSetRef(cur, offNext, nxt)
			cur = nxt
		}
		rootHandles[i] = s.PushRoot(head)
	}

	// Trigger Minor GC -> len(promoQueue) == 512 >= 256 -> parallel Cheney promotion!
	s.minorGC()

	// Verify every single chain and shared leaf survived intact with exact values.
	for i, h := range rootHandles {
		cur, ok := s.RootTable.Get(h)
		if !ok {
			s.LeaveRunning()
			t.Fatalf("root %d missing", i)
		}
		if got := getID(cur); got != int32(i) {
			s.LeaveRunning()
			t.Fatalf("root %d id = %d, want %d", i, got, i)
		}
		for d := 0; d < 7; d++ {
			cur, _ = s.StructGetRef(cur, offNext)
			if got := getID(cur); got != int32(i*10+d+1) {
				s.LeaveRunning()
				t.Fatalf("root %d depth %d id = %d, want %d", i, d, got, i*10+d+1)
			}
			leaf, _ := s.StructGetRef(cur, offAux)
			if got := getID(leaf); got != 999 {
				s.LeaveRunning()
				t.Fatalf("shared leaf id = %d, want 999", got)
			}
		}
	}
	s.LeaveRunning()
}
