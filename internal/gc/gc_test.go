// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

func TestGreenTeaSIMDMatchesPureGo(t *testing.T) {
	rng := rand.New(rand.NewSource(12345))
	for iter := 0; iter < 500; iter++ {
		var mark, scanGo, scanSIMD, todoGo, todoSIMD [cage.BitmapWords]uint64
		for i := 0; i < cage.BitmapWords; i++ {
			mark[i] = rng.Uint64()
			s := rng.Uint64()
			scanGo[i] = s
			scanSIMD[i] = s
		}
		anyGo := computeTodoPureGo(&todoGo, &mark, &scanGo)
		anySIMD := computeTodoSIMD(&todoSIMD, &mark, &scanSIMD)
		if (anyGo != 0) != (anySIMD != 0) {
			t.Fatalf("iter %d: any mismatch: go=%#x simd=%#x", iter, anyGo, anySIMD)
		}
		if todoGo != todoSIMD {
			t.Fatalf("iter %d: todo mismatch", iter)
		}
		if scanGo != scanSIMD {
			t.Fatalf("iter %d: scanned mismatch", iter)
		}
	}
}

type workloadTypes struct {
	nodeType      *types.TypeDesc // struct { id i32, left ref, right ref, aux ref }
	bigStructType *types.TypeDesc // > 256B struct (exercises PtrBitmapExt)
	refArrType    *types.TypeDesc // array of ref
	byteArrType   *types.TypeDesc // pointer-free byte array
	tableArrType  *types.TypeDesc // synthetic table array of ref
}

func registerWorkloadTypes(t *testing.T, reg *types.Registry) workloadTypes {
	t.Helper()
	node, err := reg.RegisterSingle(types.TypeSpec{
		Kind:  types.KindStruct,
		Final: true,
		Fields: []types.FieldSpec{
			{Storage: types.StorageI32, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Big struct with 80 fields (> 320 bytes, exercises PtrBitmapExt)
	bigFields := make([]types.FieldSpec, 80)
	for i := range bigFields {
		if i%5 == 0 {
			bigFields[i] = types.FieldSpec{Storage: types.StorageGCWord, Mutable: true}
		} else {
			bigFields[i] = types.FieldSpec{Storage: types.StorageI32, Mutable: true}
		}
	}
	bigStruct, err := reg.RegisterSingle(types.TypeSpec{
		Kind:   types.KindStruct,
		Final:  true,
		Fields: bigFields,
	})
	if err != nil {
		t.Fatal(err)
	}
	refArr, err := reg.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		Final:       true,
		ElemStorage: types.StorageGCWord,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	byteArr, err := reg.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		Final:       true,
		ElemStorage: types.StorageI8,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tableArr, err := reg.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		Final:       true,
		ElemStorage: types.StorageGCWord,
		ElemMutable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return workloadTypes{
		nodeType:      node,
		bigStructType: bigStruct,
		refArrType:    refArr,
		byteArrType:   byteArr,
		tableArrType:  tableArr,
	}
}

// runDeterministicGraphWorkload runs a rich randomized graph-mutation, bulk-op,
// LOS, table.grow, extern handle, and i31 workload and returns a deterministic
// checksum of reachable node IDs so STW, SLUICE, and DREDGE can be compared.
func runDeterministicGraphWorkload(t *testing.T, mode CollectorMode, seed int64, ops int, pacing float64) uint64 {
	t.Helper()
	cfg := Config{
		Mode:                      mode,
		NurseryBlocks:             4,
		MajorTriggerBytes:         64 * 1024,
		MajorGrowthFactor:         1.5,
		PacingRatio:               pacing,
		EvacOccupiedLineThreshold: 0.60,
		EvacBudgetBytes:           256 * 1024,
		VerifyAfterCollect:        true,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine(%v): %v", mode, err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)
	store, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore(%v): %v", mode, err)
	}
	defer store.Close()

	rng := rand.New(rand.NewSource(seed))
	const numGlobals = 32
	globals := make([]types.WasmRef, numGlobals)
	for i := range globals {
		store.RegisterGlobalRoot(&globals[i])
	}
	var tableRef types.WasmRef
	store.RegisterTableRoot(&tableRef)

	store.EnterRunning()
	running := true
	defer func() {
		if running {
			store.LeaveRunning()
		}
	}()
	var initErr error
	tableRef, initErr = store.AllocPretenuredArray(wt.tableArrType.ID, 8)
	if initErr != nil {
		t.Fatal(initErr)
	}

	nextID := int32(1)
	setNodeID := func(ref types.WasmRef, id int32) {
		addr := eng.Cage.RefToAddr(ref)
		*(*int32)(unsafe.Pointer(addr + uintptr(wt.nodeType.Fields[0].Offset))) = id
	}
	getNodeID := func(ref types.WasmRef) int32 {
		addr := eng.Cage.RefToAddr(ref)
		return *(*int32)(unsafe.Pointer(addr + uintptr(wt.nodeType.Fields[0].Offset)))
	}

	for step := 0; step < ops; step++ {
		if mode == ModeDredge && step%16 == 0 {
			store.CheckSafepoint()
		}
		action := rng.Intn(10)
		switch action {
		case 0, 1, 2: // Allocate node and link into globals
			ref, err := store.AllocStruct(wt.nodeType.ID)
			if err != nil {
				t.Fatal(err)
			}
			setNodeID(ref, nextID)
			nextID++
			gIdx := rng.Intn(numGlobals)
			old := globals[gIdx]
			if types.IsHeapRef(old) && store.TypeOf(old) == wt.nodeType {
				_ = store.StructSetRef(ref, wt.nodeType.Fields[1].Offset, old)
			}
			store.WriteGlobalRef(&globals[gIdx], ref)

		case 3: // Mutate existing node child pointers (exercises write barrier + SATB)
			g1 := globals[rng.Intn(numGlobals)]
			g2 := globals[rng.Intn(numGlobals)]
			if types.IsHeapRef(g1) && store.TypeOf(g1) == wt.nodeType {
				field := wt.nodeType.Fields[1+rng.Intn(3)].Offset
				_ = store.StructSetRef(g1, field, g2)
			}

		case 4: // Allocate big struct (> 256B, PtrBitmapExt)
			ref, err := store.AllocStruct(wt.bigStructType.ID)
			if err != nil {
				t.Fatal(err)
			}
			gSrc := globals[rng.Intn(numGlobals)]
			// Write to a field beyond 256 bytes
			lastRefField := wt.bigStructType.Fields[75].Offset
			_ = store.StructSetRef(ref, lastRefField, gSrc)
			store.WriteGlobalRef(&globals[rng.Intn(numGlobals)], ref)

		case 5: // Allocate small or LOS ref array + ArrayFillRef / ArrayCopyRef
			length := uint32(16)
			if rng.Intn(5) == 0 {
				length = 2500 // 10,008 B -> LOS extent!
			}
			arr, err := store.AllocArray(wt.refArrType.ID, length)
			if err != nil {
				t.Fatal(err)
			}
			gVal := globals[rng.Intn(numGlobals)]
			if err := store.ArrayFillRef(arr, 0, gVal, min(length, 32)); err != nil {
				t.Fatal(err)
			}
			if length > 2048 && types.IsHeapRef(gVal) {
				store.MarkLOSInitializedCards(arr, types.ArrayPayloadOffset, types.ArrayPayloadOffset+32*4)
			}
			if length >= 16 {
				if err := store.ArrayCopyRef(arr, 8, arr, 0, 8); err != nil {
					t.Fatal(err)
				}
			}
			store.WriteGlobalRef(&globals[rng.Intn(numGlobals)], arr)

		case 6: // Allocate pointer-free byte array (small + LOS)
			length := uint32(64 + rng.Intn(512))
			if rng.Intn(8) == 0 {
				length = 12000 // LOS pointer-free
			}
			arr, err := store.AllocArray(wt.byteArrType.ID, length)
			if err != nil {
				t.Fatal(err)
			}
			store.WriteGlobalRef(&globals[rng.Intn(numGlobals)], arr)

		case 7: // Allocate ExternVal handle and i31ref
			ext := store.NewExternVal(step)
			i31 := types.EncodeI31(int32(step))
			gIdx := rng.Intn(numGlobals)
			if types.IsHeapRef(globals[gIdx]) && store.TypeOf(globals[gIdx]) == wt.nodeType {
				_ = store.StructSetRef(globals[gIdx], wt.nodeType.Fields[2].Offset, ext)
				_ = store.StructSetRef(globals[gIdx], wt.nodeType.Fields[3].Offset, i31)
			} else {
				store.WriteGlobalRef(&globals[gIdx], ext)
			}

		case 8: // table.grow and table.set
			curLen, _ := store.ArrayLen(tableRef)
			if curLen < 128 && rng.Intn(4) == 0 {
				if _, err := store.TableGrowRef(&tableRef, wt.tableArrType.ID, 8, globals[rng.Intn(numGlobals)], 256); err != nil {
					t.Fatal(err)
				}
			} else if curLen > 0 {
				_ = store.ArraySetRef(tableRef, uint32(rng.Intn(int(curLen))), globals[rng.Intn(numGlobals)])
			}

		case 9: // Drop a global to generate garbage and encourage evacuation
			store.WriteGlobalRef(&globals[rng.Intn(numGlobals)], types.NullRef)
		}
	}
	running = false
	store.LeaveRunning()

	// Force final collection & verify heap integrity.
	store.CollectMajor()
	store.mu.Lock()
	store.VerifyHeap("final")

	// Compute deterministic checksum of reachable node IDs and extern values.
	var sum uint64
	visited := make(map[types.WasmRef]bool)
	var walk func(r types.WasmRef)
	walk = func(r types.WasmRef) {
		if types.IsNull(r) {
			return
		}
		if types.IsI31(r) {
			sum = sum*31 + uint64(uint32(types.DecodeI31Signed(r)))
			return
		}
		if types.IsExternVal(r) {
			v, ok := store.GetExternVal(r)
			if !ok {
				t.Fatalf("dangling extern handle %#x", r)
			}
			sum = sum*31 + uint64(v.(int))
			return
		}
		if visited[r] {
			return
		}
		visited[r] = true
		desc := store.TypeOf(r)
		if desc == wt.nodeType {
			sum = sum*31 + uint64(uint32(getNodeID(r)))
		}
		store.visitObjectRefSlots(eng.Cage.RefToAddr(r), func(slot *types.WasmRef) {
			walk(*slot)
		})
	}
	for _, g := range globals {
		walk(g)
	}
	walk(tableRef)
	store.mu.Unlock()
	return sum
}

func TestDifferentialSTWvsEpochvsImmixGT(t *testing.T) {
	const seed = 20261209
	const ops = 4000

	sumSTW := runDeterministicGraphWorkload(t, ModeSTW, seed, ops, 2.0)
	sumEpoch := runDeterministicGraphWorkload(t, ModeSluice, seed, ops, 2.0)
	sumEpochLowPace := runDeterministicGraphWorkload(t, ModeSluice, seed, ops, 0.5)
	sumImmix := runDeterministicGraphWorkload(t, ModeDredge, seed, ops, 2.0)

	if sumSTW != sumEpoch {
		t.Fatalf("STW vs SLUICE checksum mismatch: %#x != %#x", sumSTW, sumEpoch)
	}
	if sumSTW != sumEpochLowPace {
		t.Fatalf("STW vs SLUICE(pace=0.5) checksum mismatch: %#x != %#x", sumSTW, sumEpochLowPace)
	}
	if sumSTW != sumImmix {
		t.Fatalf("STW vs DREDGE checksum mismatch: %#x != %#x", sumSTW, sumImmix)
	}
}

func TestResetEpochFastAndEscapePaths(t *testing.T) {
	cfg := Config{
		Mode:               ModeSluice,
		NurseryBlocks:      8,
		VerifyAfterCollect: true,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Verify SLUICE-only Engine spawns zero background goroutines.
	gBefore := runtime.NumGoroutine()
	store, err := eng.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if gAfter := runtime.NumGoroutine(); gAfter > gBefore {
		t.Fatalf("SLUICE Engine spawned background goroutines: before=%d after=%d", gBefore, gAfter)
	}

	wt := registerWorkloadTypes(t, eng.Registry)
	var globalRoot types.WasmRef
	store.RegisterGlobalRoot(&globalRoot)

	// 1. Ephemeral allocation with zero escape -> ResetEpoch fast path!
	store.EnterRunning()
	for i := 0; i < 200; i++ {
		if _, err := store.AllocStruct(wt.nodeType.ID); err != nil {
			t.Fatal(err)
		}
	}
	store.LeaveRunning()
	store.ResetEpoch()
	if store.Stats.EpochResetsFast != 1 || store.Stats.EpochResetsEscape != 0 {
		t.Fatalf("expected 1 fast reset, got fast=%d escape=%d", store.Stats.EpochResetsFast, store.Stats.EpochResetsEscape)
	}

	// 2. Escape via global -> ResetEpoch escape path promotes survivor!
	store.EnterRunning()
	ref, err := store.AllocStruct(wt.nodeType.ID)
	if err != nil {
		t.Fatal(err)
	}
	store.WriteGlobalRef(&globalRoot, ref)
	store.LeaveRunning()
	store.ResetEpoch()
	if store.Stats.EpochResetsEscape != 1 {
		t.Fatalf("expected 1 escape reset, got %d", store.Stats.EpochResetsEscape)
	}
	if store.IsNurseryRef(globalRoot) {
		t.Fatal("escaped global ref should have been promoted out of nursery")
	}
}

func TestImmixGTConcurrentStoresAndParkedHandshakes(t *testing.T) {
	cfg := Config{
		Mode:               ModeDredge,
		NurseryBlocks:      2,
		MajorTriggerBytes:  32 * 1024,
		MajorGrowthFactor:  1.25,
		MaxTerminateRounds: 2,
		WorkerCount:        4,
		VerifyAfterCollect: true,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	wt := registerWorkloadTypes(t, eng.Registry)

	// Run 64 concurrent Stores sharing the Engine worker pool (testing Running,
	// Parked host callbacks, and Idle handshakes).
	const numStores = 64
	var wg sync.WaitGroup
	for sid := 0; sid < numStores; sid++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			st, err := eng.NewStore(cfg)
			if err != nil {
				t.Errorf("store %d: %v", id, err)
				return
			}
			defer st.Close()
			var root types.WasmRef
			st.RegisterGlobalRoot(&root)
			st.EnterRunning()
			for i := 0; i < 300; i++ {
				if i%10 == 0 {
					st.CheckSafepoint()
				}
				if i%37 == 0 {
					// Simulate parked host import callback.
					st.ParkForHostCall()
					time.Sleep(50 * time.Microsecond)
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
			// Idle handshake: trigger CollectMajor while Store is Idle.
			st.CollectMajor()
		}(sid)
	}
	wg.Wait()
}
