// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"fmt"
	"sync"
	"testing"

	"github.com/wago-org/wago/internal/gc/cage"
	"github.com/wago-org/wago/internal/gc/types"
)

// buildParallelGraph builds a balanced fan-out graph of `trees` roots, each a
// binary tree of depth `depth`, promoted into tenured space so major GC has
// plenty of pointer-bearing blocks to mark and sweep in parallel.
func buildParallelGraphMode(tb testing.TB, mode CollectorMode, workers, trees, depth int) (*Engine, *Store, *types.WasmRef) {
	tb.Helper()
	cfg := Config{
		Mode:        mode,
		WorkerCount: workers,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		tb.Fatalf("NewEngine: %v", err)
	}
	nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:  types.KindStruct,
		Final: true,
		Fields: []types.FieldSpec{
			{Storage: types.StorageI32, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
			{Storage: types.StorageGCWord, Mutable: true},
		},
	})
	if err != nil {
		tb.Fatalf("RegisterSingle node: %v", err)
	}
	arrDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
		Kind:        types.KindArray,
		Final:       true,
		ElemStorage: types.StorageGCWord,
		ElemMutable: true,
	})
	if err != nil {
		tb.Fatalf("RegisterSingle arr: %v", err)
	}

	st, err := eng.NewStore(cfg)
	if err != nil {
		tb.Fatalf("NewStore: %v", err)
	}
	rootsArr := new(types.WasmRef)
	st.RegisterGlobalRoot(rootsArr)

	valOff := uintptr(nodeDesc.Fields[0].Offset)
	leftOff := nodeDesc.Fields[1].Offset
	rightOff := nodeDesc.Fields[2].Offset

	st.EnterRunning()
	arr, err := st.AllocPretenuredArray(arrDesc.ID, uint32(trees))
	if err != nil {
		st.LeaveRunning()
		tb.Fatalf("AllocPretenuredArray: %v", err)
	}
	*rootsArr = arr

	var makeTree func(d int, val uint32) types.WasmRef
	makeTree = func(d int, val uint32) types.WasmRef {
		ref, err := st.AllocStruct(nodeDesc.ID)
		if err != nil {
			tb.Fatalf("AllocStruct: %v", err)
		}
		if d == 0 {
			*(*uint32)(cage.Ptr(eng.Cage.RefToAddr(ref) + valOff)) = val
			return ref
		}
		h := st.PushRoot(ref)
		left := makeTree(d-1, val*2+1)
		lh := st.PushRoot(left)
		right := makeTree(d-1, val*2+2)
		ref, _ = st.RootTable.Get(h)
		left, _ = st.RootTable.Get(lh)
		addr := eng.Cage.RefToAddr(ref)
		*(*uint32)(cage.Ptr(addr + valOff)) = val
		_ = st.StructSetRef(ref, leftOff, left)
		_ = st.StructSetRef(ref, rightOff, right)
		st.PopRoot(lh)
		st.PopRoot(h)
		return ref
	}

	for i := 0; i < trees; i++ {
		tr := makeTree(depth, uint32(i+1))
		_ = st.ArraySetRef(*rootsArr, uint32(i), tr)
	}
	st.MinorGCLocked()
	st.LeaveRunning()
	return eng, st, rootsArr
}

func buildParallelGraph(tb testing.TB, workers, trees, depth int) (*Engine, *Store, *types.WasmRef) {
	return buildParallelGraphMode(tb, ModeDredge, workers, trees, depth)
}

func TestDredgeParallelMarkAndSweepCorrectness(t *testing.T) {
	for _, workers := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			eng, st, rootsArr := buildParallelGraph(t, workers, 32, 10) // ~65,536 live nodes across ~40 tenured blocks
			defer func() {
				st.Close()
				eng.Close()
			}()

			// Run multiple major cycles (evacuation + parallel mark + parallel sweep).
			for cycle := 0; cycle < 3; cycle++ {
				st.CollectMajor()
			}
			if st.Stats.MajorCycles < 3 {
				t.Fatalf("expected >= 3 major cycles, got %d", st.Stats.MajorCycles)
			}
			if *rootsArr == 0 {
				t.Fatalf("root array became null")
			}
		})
	}
}

// BenchmarkDredgeParallelSingleStoreScaling measures single-Store major GC cycle
// time across SLUICE (0 workers) and DREDGE (1 -> 2 -> 4 -> 8 -> 16 workers)
// on a ~8.4 MiB retained object graph (524,224 live nodes).
func BenchmarkDredgeParallelSingleStoreScaling(b *testing.B) {
	b.Run("workers=0_SLUICE", func(b *testing.B) {
		eng, st, _ := buildParallelGraphMode(b, ModeSluice, 0, 64, 12)
		defer func() {
			st.Close()
			eng.Close()
		}()
		st.CollectMajor()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st.CollectMajor()
		}
		b.StopTimer()
	})
	for _, workers := range []int{1, 2, 4, 8, 16} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			// 64 trees of depth 12 = 64 * 8,191 = 524,224 live nodes (~8.4 MiB live across ~300 blocks)
			eng, st, _ := buildParallelGraph(b, workers, 64, 12)
			defer func() {
				st.Close()
				eng.Close()
			}()
			st.CollectMajor()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				st.CollectMajor()
			}
			b.StopTimer()
		})
	}
}

// BenchmarkDredgeMultiStoreScaling measures 8 concurrent DREDGE Stores sharing
// one Engine collecting simultaneously as WorkerCount scales 1 -> 2 -> 4 -> 8 -> 16.
func BenchmarkDredgeMultiStoreScaling(b *testing.B) {
	const numStores = 8
	for _, workers := range []int{1, 2, 4, 8, 16} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			cfg := Config{
				Mode:        ModeDredge,
				WorkerCount: workers,
			}
			eng, err := NewEngine(cfg)
			if err != nil {
				b.Fatalf("NewEngine: %v", err)
			}
			defer eng.Close()
			nodeDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
				Kind:  types.KindStruct,
				Final: true,
				Fields: []types.FieldSpec{
					{Storage: types.StorageI32, Mutable: true},
					{Storage: types.StorageGCWord, Mutable: true},
					{Storage: types.StorageGCWord, Mutable: true},
				},
			})
			if err != nil {
				b.Fatal(err)
			}
			arrDesc, err := eng.Registry.RegisterSingle(types.TypeSpec{
				Kind:        types.KindArray,
				Final:       true,
				ElemStorage: types.StorageGCWord,
				ElemMutable: true,
			})
			if err != nil {
				b.Fatal(err)
			}
			valOff := uintptr(nodeDesc.Fields[0].Offset)
			leftOff := nodeDesc.Fields[1].Offset
			rightOff := nodeDesc.Fields[2].Offset

			stores := make([]*Store, numStores)
			for si := 0; si < numStores; si++ {
				st, err := eng.NewStore(cfg)
				if err != nil {
					b.Fatal(err)
				}
				stores[si] = st
				rootsArr := new(types.WasmRef)
				st.RegisterGlobalRoot(rootsArr)
				st.EnterRunning()
				arr, err := st.AllocPretenuredArray(arrDesc.ID, 16)
				if err != nil {
					b.Fatal(err)
				}
				*rootsArr = arr
				var makeTree func(d int, val uint32) types.WasmRef
				makeTree = func(d int, val uint32) types.WasmRef {
					ref, err := st.AllocStruct(nodeDesc.ID)
					if err != nil {
						b.Fatal(err)
					}
					if d == 0 {
						*(*uint32)(cage.Ptr(eng.Cage.RefToAddr(ref) + valOff)) = val
						return ref
					}
					h := st.PushRoot(ref)
					left := makeTree(d-1, val*2+1)
					lh := st.PushRoot(left)
					right := makeTree(d-1, val*2+2)
					ref, _ = st.RootTable.Get(h)
					left, _ = st.RootTable.Get(lh)
					*(*uint32)(cage.Ptr(eng.Cage.RefToAddr(ref) + valOff)) = val
					_ = st.StructSetRef(ref, leftOff, left)
					_ = st.StructSetRef(ref, rightOff, right)
					st.PopRoot(lh)
					st.PopRoot(h)
					return ref
				}
				for t := 0; t < 16; t++ {
					tr := makeTree(11, uint32(t+1)) // 16 * 4095 = 65,520 live nodes per Store
					_ = st.ArraySetRef(*rootsArr, uint32(t), tr)
				}
				st.MinorGCLocked()
				st.LeaveRunning()
				st.CollectMajor()
			}
			defer func() {
				for _, st := range stores {
					st.Close()
				}
			}()

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				wg.Add(numStores)
				for si := 0; si < numStores; si++ {
					st := stores[si]
					go func() {
						defer wg.Done()
						st.CollectMajor()
					}()
				}
				wg.Wait()
			}
			b.StopTimer()
		})
	}
}
