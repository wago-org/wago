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
