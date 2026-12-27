// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"encoding/binary"
	"sync"
	"testing"

	"github.com/wago-org/wago/internal/gc/cage"
	v6types "github.com/wago-org/wago/internal/gc/types"
)

// Regression tests for [MATRIX-2], [GC-DEEP-6], [GC-DEEP-8], [RT3-6], [GC-DEEP-5],
// [GC-DEEP-4], [GC-DEEP-9], [RT3-5], [GC-DEEP-3], [RV64-RT-1], [RT3-7], [RV64-RT-4].
func TestV6NativeInstanceViewValidateAddTypesAndClose(t *testing.T) {
	stDesc, err := NewStructDesc(0, []StorageKind{StorageI32})
	if err != nil {
		t.Fatal(err)
	}
	stDesc.Final = false
	c, err := NewCollector(Config{Profile: ProfileSluice}, []TypeDesc{stDesc})
	if err != nil {
		t.Fatal(err)
	}
	var zeroCollector NativeCollectorView
	view := BuildV6NativeInstanceView(c, &zeroCollector, []TypeID{0})
	if err := ValidateNativeInstanceView(view, c, 1); err != nil {
		c.Close()
		t.Fatalf("ValidateNativeInstanceView failed: %v", err)
	}

	// Add a subtype and confirm nativeView & instance view stay valid.
	subDesc, err := NewStructDesc(1, []StorageKind{StorageI32, StorageI64})
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	subDesc.HasSuper = true
	subDesc.Super = 0
	if err := c.AddTypes([]TypeDesc{subDesc}); err != nil {
		c.Close()
		t.Fatalf("AddTypes: %v", err)
	}
	if err := ValidateNativeInstanceView(view, c, 1); err != nil {
		c.Close()
		t.Fatalf("ValidateNativeInstanceView after AddTypes failed: %v", err)
	}

	// Closing the view removes it from c.v6.views ([GC-DEEP-8]).
	view.Close()
	if len(c.v6.views) != 0 {
		c.Close()
		t.Fatalf("expected 0 views retained after view.Close(), got %d", len(c.v6.views))
	}

	nv := c.NativeView()
	genBefore := nv.RefreshGeneration
	c.Close()
	if nv.SubtypeIntervals != 0 || nv.SubtypeIntervalCount != 0 || nv.RefreshGeneration <= genBefore {
		t.Fatalf("expected Close to zero NativeView pointers and bump RefreshGeneration: %+v (prev gen=%d)", *nv, genBefore)
	}
	if err := ValidateNativeInstanceView(view, c, 1); err == nil {
		t.Fatalf("expected ValidateNativeInstanceView to fail on closed collector")
	}
	// [RT3-7]: NewStructWords on closed collector must return error, not panic.
	if _, err := c.NewStructWordsPrevalidatedWithRootScratch(0, []uint64{42}, nil, nil); err == nil {
		t.Fatalf("expected error from NewStructWords on closed collector")
	}
}

func TestV6ArrayCopyStorageValidationBeforeZeroLength(t *testing.T) {
	arrI32, _ := NewArrayDesc(0, StorageI32)
	arrF32, _ := NewArrayDesc(1, StorageF32)
	arrRef, _ := NewArrayDesc(2, StorageRef)
	arrRefNull, _ := NewArrayDesc(3, StorageRefNull)
	c, err := NewCollector(Config{Profile: ProfileSluice}, []TypeDesc{arrI32, arrF32, arrRef, arrRefNull})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	aI32, err := c.NewArrayDefault(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	aF32, err := c.NewArrayDefault(1, 2)
	if err != nil {
		t.Fatal(err)
	}
	aRef, err := c.NewArray(2, 2, RefValue(aI32))
	if err != nil {
		t.Fatal(err)
	}
	aRefNull, err := c.NewArrayDefault(3, 2)
	if err != nil {
		t.Fatal(err)
	}

	// Zero-length copies between incompatible storage kinds MUST fail ([RT3-6]/[GC-DEEP-5]).
	if err := c.ArrayCopy(aI32, 0, aF32, 0, 0); err == nil {
		t.Fatalf("expected error for zero-length i32 <- f32 ArrayCopy")
	}
	if err := c.ArrayCopy(aRef, 0, aRefNull, 0, 0); err == nil {
		t.Fatalf("expected error for zero-length non-null ref <- nullable ref ArrayCopy")
	}
	if err := c.ArrayCopy(aI32, 0, aRef, 0, 0); err == nil {
		t.Fatalf("expected error for zero-length i32 <- ref ArrayCopy")
	}
	// Compatible reference widening (nullable <- non-null) still succeeds.
	if err := c.ArrayCopy(aRefNull, 0, aRef, 0, 2); err != nil {
		t.Fatalf("compatible nullable <- non-null ArrayCopy failed: %v", err)
	}
}

func TestV6LookupDescStrictValidation(t *testing.T) {
	stDesc, _ := NewStructDesc(0, []StorageKind{StorageI64, StorageI64})
	bigArr, _ := NewArrayDesc(1, StorageI64)
	c, err := NewCollector(Config{Profile: ProfileSluice}, []TypeDesc{stDesc, bigArr})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Tenured interior & BlockHeader offset rejection.
	c.SetPretenureAlloc(true)
	tenured, err := c.NewStructDefault(0)
	if err != nil {
		t.Fatal(err)
	}
	tAddr := c.v6.engine.Cage.RefToAddr(v6types.WasmRef(tenured))
	tBlk := c.v6.engine.Cage.BlockAt(c.v6.engine.Cage.AddrToChunk(tAddr))
	// Interior +8 offset has no AllocBit -> must be rejected.
	interiorTenured := Ref(c.v6.engine.Cage.AddrToRef(tAddr + 8))
	if _, err := c.ObjectType(interiorTenured); err == nil {
		t.Fatalf("expected interior tenured ref to be rejected")
	}
	// BlockHeader offset 0 -> must be rejected.
	headerRef := Ref(c.v6.engine.Cage.AddrToRef(c.v6.engine.Cage.ChunkAddr(tBlk.ChunkIdx)))
	if _, err := c.ObjectType(headerRef); err == nil {
		t.Fatalf("expected BlockHeader ref to be rejected")
	}

	// LOS interior & LOSTail rejection.
	losRef, err := c.NewArrayDefault(1, 5000) // > 32KiB -> multi-chunk LOS
	if err != nil {
		t.Fatal(err)
	}
	losAddr := c.v6.engine.Cage.RefToAddr(v6types.WasmRef(losRef))
	if _, err := c.ObjectType(Ref(c.v6.engine.Cage.AddrToRef(losAddr + 8))); err == nil {
		t.Fatalf("expected LOSHead interior ref to be rejected")
	}
	if _, err := c.ObjectType(Ref(c.v6.engine.Cage.AddrToRef(losAddr + cage.ChunkSize))); err == nil {
		t.Fatalf("expected ChunkLOSTail ref to be rejected")
	}
}

func TestV6ArrayInitWordsAndStructPrevalidation(t *testing.T) {
	arrV128, _ := NewArrayDesc(0, StorageV128)
	arrRef, _ := NewArrayDesc(1, StorageRef)
	stRef, _ := NewStructDesc(2, []StorageKind{StorageRef})
	stPayload, _ := NewStructDesc(3, []StorageKind{StorageI64, StorageI64})
	c, err := NewCollector(Config{Profile: ProfileSluice}, []TypeDesc{arrV128, arrRef, stRef, stPayload})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// [GC-DEEP-9]: StorageV128 2-word init & odd-word rejection.
	va, err := c.NewArrayDefault(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ArrayInitWords(va, 0, []uint64{1, 2, 3}); err == nil {
		t.Fatalf("expected odd word count error for StorageV128 ArrayInitWords")
	}
	if err := c.ArrayInitWords(va, 0, []uint64{0x11, 0x22, 0x33, 0x44}); err != nil {
		t.Fatalf("ArrayInitWords StorageV128 failed: %v", err)
	}
	v0, err := c.ArrayGet(va, 0)
	if err != nil || v0.Bits != 0x11 || v0.BitsHi != 0x22 {
		t.Fatalf("elem 0 = %+v, err=%v", v0, err)
	}
	v1, err := c.ArrayGet(va, 1)
	if err != nil || v1.Bits != 0x33 || v1.BitsHi != 0x44 {
		t.Fatalf("elem 1 = %+v, err=%v", v1, err)
	}

	// [GC-DEEP-9]: Non-null ref array init must not mutate earlier elements before rejecting null.
	ra, err := c.NewArray(1, 2, RefValue(va))
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.NewStructDefault(3)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ArrayInitWords(ra, 0, []uint64{uint64(other), 0}); err == nil {
		t.Fatalf("expected null rejection in non-null ref ArrayInitWords")
	}
	got0, err := c.ArrayGet(ra, 0)
	if err != nil || got0.Ref != va {
		t.Fatalf("ArrayInitWords mutated element 0 before error: got %v, want %v", got0.Ref, va)
	}

	// [GC-DEEP-9]: Pre-validate struct fields before AllocStruct.
	allocsBefore := c.Stats().Allocations
	if _, err := c.NewStructWithRoots(2, []Value{RefValue(Null())}, nil); err == nil {
		t.Fatalf("expected error for null in non-null struct field (NewStructWithRoots)")
	}
	if _, err := c.NewStructWordsPrevalidatedWithRootScratch(2, []uint64{0}, nil, nil); err == nil {
		t.Fatalf("expected error for null in non-null struct field (NewStructWords)")
	}
	if c.Stats().Allocations != allocsBefore {
		t.Fatalf("failed struct construction incremented allocations from %d to %d", allocsBefore, c.Stats().Allocations)
	}

	// [RV64-RT-1]: StructPayloadReadOnly returns exact field bytes.
	if err := c.StructSet(other, 0, Value{Kind: StorageI64, Bits: 0x0102030405060708}); err != nil {
		t.Fatal(err)
	}
	if err := c.StructSet(other, 1, Value{Kind: StorageI64, Bits: 0x1122334455667788}); err != nil {
		t.Fatal(err)
	}
	payload, err := c.StructPayloadReadOnly(other, 3)
	if err != nil {
		t.Fatalf("StructPayloadReadOnly failed: %v", err)
	}
	if len(payload) < 16 {
		t.Fatalf("unexpected payload length %d", len(payload))
	}
	if got := binary.LittleEndian.Uint64(payload[0:8]); got != 0x0102030405060708 {
		t.Fatalf("payload[0:8] = %#x, want 0x0102030405060708", got)
	}
	if got := binary.LittleEndian.Uint64(payload[8:16]); got != 0x1122334455667788 {
		t.Fatalf("payload[8:16] = %#x, want 0x1122334455667788", got)
	}
	if _, err := c.StructPayloadReadOnly(other, 2); err == nil {
		t.Fatalf("expected type mismatch error from StructPayloadReadOnly")
	}
}

// Regression test for [RT3-5], [GC-DEEP-3], [GC-DEEP-10]: concurrent DREDGE
// accessors and Stats() remain race-free under -race.
func TestV6DredgeAccessorsAndStatsRaceFree(t *testing.T) {
	stDesc, _ := NewStructDesc(0, []StorageKind{StorageI32})
	arrDesc, _ := NewArrayDesc(1, StorageRefNull)
	c, err := NewCollector(Config{Profile: ProfileDredge}, []TypeDesc{stDesc, arrDesc})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.EnableCheckedHandles(); err != nil {
		t.Fatal(err)
	}

	sObj, err := c.NewStructDefault(0)
	if err != nil {
		t.Fatal(err)
	}
	slot := Root(sObj)
	aObj, err := c.NewRefArrayWithRoots(1, 4, &slot, nil)
	if err != nil {
		t.Fatal(err)
	}
	roots := RefSliceRoots{slot.GetRef(), aObj}
	// Pin roots via global slots so background cycles keep them alive.
	g0 := c.NewGlobalSlot(roots[0])
	g1 := c.NewGlobalSlot(roots[1])

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 4; i++ {
			c.V6Store().CollectMajor()
		}
	}()

	for i := 0; i < 64; i++ {
		sr := c.GlobalSlot(g0)
		ar := c.GlobalSlot(g1)
		if _, err := c.ObjectType(sr); err != nil {
			t.Errorf("ObjectType: %v", err)
		}
		if _, _, _, err := c.StructGetTyped(sr, 0, true, 0); err != nil {
			t.Errorf("StructGetTyped: %v", err)
		}
		if _, _, err := c.StructSetTyped(sr, 0, true, 0, Value{Kind: StorageI32, Bits: uint64(i)}); err != nil {
			t.Errorf("StructSetTyped: %v", err)
		}
		if _, _, _, err := c.ArrayLenTyped(ar, 1, true); err != nil {
			t.Errorf("ArrayLenTyped: %v", err)
		}
		if _, _, _, err := c.ArrayGetTyped(ar, 1, true, 0); err != nil {
			t.Errorf("ArrayGetTyped: %v", err)
		}
		if _, _, err := c.ArraySetTyped(ar, 1, true, 0, RefValue(sr)); err != nil {
			t.Errorf("ArraySetTyped: %v", err)
		}
		if _, err := c.CheckedIdentity(sr); err != nil {
			t.Errorf("CheckedIdentity: %v", err)
		}
		_ = c.Stats()
	}
	wg.Wait()
}
