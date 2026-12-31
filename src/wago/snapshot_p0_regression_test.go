// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
)

func TestPreinitPreservesTableMutations(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	orig := buildSnapshotStateModule(4)
	preinited, err := Preinit(orig, "swap_tbl")
	if err != nil {
		t.Fatalf("Preinit(swap_tbl): %v", err)
	}

	for i, src := range [][]byte{orig, preinited} {
		mod, err := rt.Compile(src)
		if err != nil {
			t.Fatalf("case %d compile: %v", i, err)
		}
		defer mod.Close()
		inst, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("case %d instantiate: %v", i, err)
		}
		defer inst.Close()
		if i == 0 {
			if _, err := inst.Invoke("swap_tbl"); err != nil {
				t.Fatalf("case 0 swap_tbl: %v", err)
			}
		}
		res0, err := inst.Invoke("call_tbl", I32(0))
		if err != nil {
			t.Fatalf("case %d call_tbl(0): %v", i, err)
		}
		if got := AsI32(res0[0]); got != 222 {
			t.Fatalf("case %d call_tbl(0) = %d, want 222", i, got)
		}
		res1, err := inst.Invoke("call_tbl", I32(1))
		if err != nil {
			t.Fatalf("case %d call_tbl(1): %v", i, err)
		}
		if got := AsI32(res1[0]); got != 111 {
			t.Fatalf("case %d call_tbl(1) = %d, want 111", i, got)
		}
	}
}

func TestSnapshotDeltaCapturesWritesBeforeDirtyTracking(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	ctx := context.Background()

	mod, err := rt.Compile(buildSnapshotStateModule(4))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	baseInst, err := rt.Instantiate(ctx, mod)
	if err != nil {
		t.Fatal(err)
	}
	defer baseInst.Close()

	baseSnap, err := baseInst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer baseSnap.Close()

	worker, err := baseSnap.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()

	// Mutate BEFORE enabling hardware dirty tracking.
	if _, err := worker.Invoke("write_mem", I32(64), I32(42)); err != nil {
		t.Fatal(err)
	}
	if err := worker.EnableDirtyTracking(); err != nil {
		t.Skipf("dirty tracking unsupported on this platform: %v", err)
	}
	defer worker.DisableDirtyTracking()

	// Mutate another page AFTER enabling hardware dirty tracking.
	if _, err := worker.Invoke("write_mem", I32(65536), I32(99)); err != nil {
		t.Fatal(err)
	}

	delta, err := baseSnap.Diff(worker)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if delta.Stats().HardwareTracked {
		t.Fatalf("expected full diff fallback when writes occurred before EnableDirtyTracking")
	}

	mergedSnap, err := baseSnap.WithDelta(delta)
	if err != nil {
		t.Fatalf("WithDelta: %v", err)
	}
	defer mergedSnap.Close()

	restored, err := mergedSnap.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork mergedSnap: %v", err)
	}
	defer restored.Close()

	for _, off := range []int32{64, 65536} {
		wantRes, err := worker.Invoke("read_mem", I32(off))
		if err != nil {
			t.Fatal(err)
		}
		gotRes, err := restored.Invoke("read_mem", I32(off))
		if err != nil {
			t.Fatal(err)
		}
		if AsI32(gotRes[0]) != AsI32(wantRes[0]) {
			t.Errorf("offset %d: got %d, want %d", off, AsI32(gotRes[0]), AsI32(wantRes[0]))
		}
	}
}

func TestSnapshotDeltaRejectsUnrelatedBase(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()
	ctx := context.Background()

	mod, err := rt.Compile(buildSnapshotStateModule(4))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	baseInst, err := rt.Instantiate(ctx, mod)
	if err != nil {
		t.Fatal(err)
	}
	defer baseInst.Close()

	snapA, err := baseInst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snapA.Close()

	worker, err := snapA.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()

	if _, err := worker.Invoke("write_mem", I32(64), I32(42)); err != nil {
		t.Fatal(err)
	}
	rawDelta, err := func() ([]byte, error) {
		d, err := snapA.Diff(worker)
		if err != nil {
			return nil, err
		}
		return d.MarshalBinary()
	}()
	if err != nil {
		t.Fatal(err)
	}
	delta, err := UnmarshalSnapshotDelta(rawDelta)
	if err != nil {
		t.Fatal(err)
	}

	// Create an unrelated sibling snapshot with different state.
	if _, err := baseInst.Invoke("write_mem", I32(65536), I32(99)); err != nil {
		t.Fatal(err)
	}
	snapB, err := baseInst.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snapB.Close()

	if bad, err := snapB.WithDelta(delta); err == nil {
		_ = bad.Close()
		t.Fatalf("expected WithDelta on unrelated sibling snapshot to fail, but it succeeded")
	}

	// Applying the same deserialized delta to its true parent snapA must succeed.
	good, err := snapA.WithDelta(delta)
	if err != nil {
		t.Fatalf("WithDelta on true parent snapA failed: %v", err)
	}
	defer good.Close()
}

func TestRouterNoDiscontinuityAt96To97Funcs(t *testing.T) {
	var tiers [2]t2.Tier
	for idx, n := range []int{96, 97} {
		infos := make([]t2.FuncRouteInfo, n)
		infos[0] = t2.FuncRouteInfo{
			BodyLen: 60 << 10,
			Flags:   t2.RouteHasLoop | t2.RouteExportHot | t2.RouteExportRoot,
		}
		for i := 1; i < n; i++ {
			infos[i].BodyLen = 1024
		}
		infos[1].BodyLen += uint32((97 - n) * 1024)
		plan := t2.PlanModuleTiers(infos, false)
		tiers[idx] = plan.Tiers[0]
	}
	if tiers[0] != tiers[1] {
		t.Fatalf("routing discontinuity at n=96->97 for 60 KiB loop: n=96 got %s, n=97 got %s", tiers[0], tiers[1])
	}
	if tiers[0] != t2.TierT2 {
		t.Fatalf("expected 60 KiB loop to route to T2, got %s", tiers[0])
	}
}
