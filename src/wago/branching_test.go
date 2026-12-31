// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchingCheckpointForkCompareAndAncestry(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	ctx := context.Background()

	mod, err := rt.Compile(buildSnapshotStateModule(4))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	store := NewCheckpointStore(mod)
	defer store.Close()

	inst, err := rt.Instantiate(ctx, mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	baseInfo, err := store.Checkpoint("base", inst)
	if err != nil {
		t.Fatal(err)
	}
	if baseInfo.ID.IsZero() || !baseInfo.ParentID.IsZero() {
		t.Fatalf("unexpected base info: %+v", baseInfo)
	}

	// Fork scenario A: mutate memory + global.
	branchA, err := store.Fork(ctx, "base")
	if err != nil {
		t.Fatal(err)
	}
	defer branchA.Close()
	if _, err := branchA.Invoke("write_mem", I32(128), I32(0x11223344)); err != nil {
		t.Fatal(err)
	}
	if _, err := branchA.Invoke("set_g0", I32(10)); err != nil {
		t.Fatal(err)
	}
	infoA, deltaA, err := store.CommitDelta("scenario-a", "base", branchA)
	if err != nil {
		t.Fatal(err)
	}
	if infoA.ParentID != baseInfo.ID || deltaA.BaseStateID() != baseInfo.ID {
		t.Fatalf("parent/base mismatch: parent=%s deltaBase=%s want=%s", infoA.ParentID.Short(), deltaA.BaseStateID().Short(), baseInfo.ID.Short())
	}

	// Fork scenario B from base: mutate different memory + swap table.
	branchB, err := store.Fork(ctx, baseInfo.ID.Short())
	if err != nil {
		t.Fatal(err)
	}
	defer branchB.Close()
	if _, err := branchB.Invoke("write_mem", I32(65536), I32(0x55667788)); err != nil {
		t.Fatal(err)
	}
	if _, err := branchB.Invoke("swap_tbl"); err != nil {
		t.Fatal(err)
	}
	infoB, _, err := store.CommitDelta("scenario-b", "base", branchB)
	if err != nil {
		t.Fatal(err)
	}

	// Compare scenario-a vs scenario-b.
	diffAB, err := store.Diff("scenario-a", "scenario-b")
	if err != nil {
		t.Fatal(err)
	}
	if diffAB.Equal() {
		t.Fatal("expected scenario-a and scenario-b to differ")
	}
	if len(diffAB.MemoryRuns) != 2 {
		t.Fatalf("expected 2 memory diff runs, got %d (%s)", len(diffAB.MemoryRuns), diffAB.String())
	}
	if len(diffAB.Globals) != 1 {
		t.Fatalf("expected 1 global diff, got %d", len(diffAB.Globals))
	}
	if len(diffAB.Tables) != 1 || len(diffAB.Tables[0].Entries) != 2 {
		t.Fatalf("expected 1 table diff with 2 entries, got %+v", diffAB.Tables)
	}
	if !strings.Contains(diffAB.String(), "table[0][0]") {
		t.Fatalf("unexpected diff string:\n%s", diffAB.String())
	}

	// CompareInstances matches Compare.
	instDiff, err := CompareInstances(branchA, branchB)
	if err != nil {
		t.Fatal(err)
	}
	if instDiff.FromID != infoA.ID || instDiff.ToID != infoB.ID || len(instDiff.MemoryRuns) != 2 {
		t.Fatalf("CompareInstances mismatch: %+v", instDiff)
	}

	// Ancestry chain: scenario-a -> base.
	chain, err := store.Ancestry("scenario-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 2 || chain[0].ID != infoA.ID || chain[1].ID != baseInfo.ID {
		t.Fatalf("unexpected ancestry: %+v", chain)
	}

	// Portable .wags + .wagd save/load + ancestry rejection.
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.wags")
	deltaPath := filepath.Join(dir, "a.wagd")
	if err := store.SaveCheckpoint("base", basePath); err != nil {
		t.Fatal(err)
	}
	if err := deltaA.SaveFile(deltaPath); err != nil {
		t.Fatal(err)
	}

	store2 := NewCheckpointStore(mod)
	defer store2.Close()
	loadedBase, err := store2.LoadCheckpoint("base", basePath)
	if err != nil {
		t.Fatal(err)
	}
	if loadedBase.ID != baseInfo.ID {
		t.Fatalf("loaded base ID %s != %s", loadedBase.ID.Short(), baseInfo.ID.Short())
	}
	appliedA, err := store2.ApplyDeltaFile("a", "base", deltaPath)
	if err != nil {
		t.Fatal(err)
	}
	if appliedA.ID != infoA.ID {
		t.Fatalf("applied delta ID %s != %s", appliedA.ID.Short(), infoA.ID.Short())
	}
	// Applying deltaA onto appliedA (wrong parent) must fail.
	if _, err := store2.ApplyDeltaFile("bad", "a", deltaPath); err == nil {
		t.Fatal("expected ApplyDeltaFile on wrong parent to fail")
	}
}

func BenchmarkCheckpointForkDiff(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	ctx := context.Background()

	mod, err := rt.Compile(buildSnapshotStateModule(16)) // 1 MiB heap
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(ctx, mod)
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()

	base, err := inst.Snapshot()
	if err != nil {
		b.Fatal(err)
	}
	defer base.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		forked, err := base.Fork(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := forked.Invoke("write_mem", I32(128), I32(int32(i+1))); err != nil {
			_ = forked.Close()
			b.Fatal(err)
		}
		d, err := base.Diff(forked)
		if err != nil {
			_ = forked.Close()
			b.Fatal(err)
		}
		_ = d.Stats()
		_ = forked.Close()
	}
}
