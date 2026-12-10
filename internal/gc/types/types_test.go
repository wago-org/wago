// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package types

import "testing"

func TestWasmRefEncoding(t *testing.T) {
	if !IsNull(NullRef) || IsI31(NullRef) || IsHeapRef(NullRef) || IsExternVal(NullRef) {
		t.Fatal("NullRef classification mismatch")
	}
	// i31 round-trip
	for _, v := range []int32{0, 1, -1, 42, -1024, (1 << 30) - 1, -(1 << 30)} {
		r := EncodeI31(v)
		if !IsI31(r) || IsHeapRef(r) || IsExternVal(r) {
			t.Fatalf("i31(%d) = %#x misclassified", v, r)
		}
		if got := DecodeI31Signed(r); got != v {
			t.Fatalf("DecodeI31Signed(%d) = %d", v, got)
		}
	}
	// HeapRef boundaries
	for _, r := range []WasmRef{HeapRefMin, 0x0001_0000, HeapRefMax} {
		if !IsHeapRef(r) || IsI31(r) || IsExternVal(r) {
			t.Fatalf("heap ref %#x misclassified", r)
		}
	}
	// ExternVal round-trip
	for _, idx := range []uint32{0, 1, 4095, 100000} {
		r := EncodeExternVal(idx)
		if !IsExternVal(r) || IsHeapRef(r) || IsI31(r) {
			t.Fatalf("extern(%d) = %#x misclassified", idx, r)
		}
		if got := DecodeExternVal(r); got != idx {
			t.Fatalf("DecodeExternVal(%#x) = %d, want %d", r, got, idx)
		}
	}
	// Forwarding header round-trip
	ref := WasmRef(0x1234_5678)
	fwd := MakeForwardedHeader(ref)
	if !IsForwarded(fwd) || ForwardedRef(fwd) != ref {
		t.Fatalf("forwarding round-trip failed: fwd=%#x decoded=%#x", fwd, ForwardedRef(fwd))
	}
}

func TestTypeRegistrySubtypingLayoutAndReuse(t *testing.T) {
	reg := NewRegistry()

	// Build a 8-level subtype chain (exceeds SuperDisplay[6] to test SuperOverflow).
	var prev TypeID = InvalidTypeID
	ids := make([]TypeID, 8)
	for i := 0; i < 8; i++ {
		fields := make([]FieldSpec, i+1)
		for j := range fields {
			if j%2 == 0 {
				fields[j] = FieldSpec{Storage: StorageI32, Mutable: true}
			} else {
				fields[j] = FieldSpec{Storage: StorageGCWord, Mutable: true}
			}
		}
		d, err := reg.RegisterSingle(TypeSpec{
			Kind:   KindStruct,
			Super:  prev,
			Fields: fields,
		})
		if err != nil {
			t.Fatalf("RegisterSingle depth %d failed: %v", i, err)
		}
		ids[i] = d.ID
		prev = d.ID
	}

	// Verify subtype checks across full matrix.
	for i := 0; i < 8; i++ {
		di := reg.Lookup(ids[i])
		for j := 0; j < 8; j++ {
			dj := reg.Lookup(ids[j])
			want := i >= j
			if got := di.IsSubtypeOf(dj); got != want {
				t.Fatalf("depth %d IsSubtypeOf depth %d = %v, want %v", i, j, got, want)
			}
		}
	}

	// Verify subtype preserves supertype field offsets and pointer bitmap.
	d0 := reg.Lookup(ids[0])
	d1 := reg.Lookup(ids[1])
	if !d0.IsPointerFree() {
		t.Fatal("d0 (only i32) should be pointer-free")
	}
	if d1.IsPointerFree() {
		t.Fatal("d1 (has GCWord) should not be pointer-free")
	}
	if d0.Fields[0].Offset != 4 || d1.Fields[0].Offset != 4 || d1.Fields[1].Offset != 8 {
		t.Fatalf("unexpected field offsets: d0=%+v d1=%+v", d0.Fields, d1.Fields)
	}
	if d1.PtrBitmap != (uint64(1) << 2) { // offset 8 -> word 2
		t.Fatalf("unexpected PtrBitmap: %#x", d1.PtrBitmap)
	}

	// Verify rec group deduplication and TypeID recycling.
	h1, err := reg.RegisterGroup("canonical-pair", []TypeSpec{
		{Kind: KindArray, ElemStorage: StorageI8, ElemMutable: true, Final: true},
		{Kind: KindArray, ElemStorage: StorageGCWord, ElemMutable: true, Final: true},
	})
	if err != nil {
		t.Fatalf("RegisterGroup failed: %v", err)
	}
	h2, err := reg.RegisterGroup("canonical-pair", []TypeSpec{
		{Kind: KindArray, ElemStorage: StorageI8, ElemMutable: true, Final: true},
		{Kind: KindArray, ElemStorage: StorageGCWord, ElemMutable: true, Final: true},
	})
	if err != nil {
		t.Fatalf("RegisterGroup dedup failed: %v", err)
	}
	if h1.GroupID != h2.GroupID || h1.IDs[0] != h2.IDs[0] {
		t.Fatalf("expected deduplicated group, got %+v vs %+v", h1, h2)
	}
	if reg.ReleaseGroup(h1.GroupID) {
		t.Fatal("group should still have refcount 1")
	}
	if !reg.ReleaseGroup(h2.GroupID) {
		t.Fatal("group should be freed at refcount 0")
	}
	if reg.Lookup(h1.IDs[0]) != nil {
		t.Fatal("expected freed TypeID to clear Lookup")
	}
	// Next allocation should recycle freed TypeIDs.
	dReuse, err := reg.RegisterSingle(TypeSpec{Kind: KindStruct, Final: true})
	if err != nil {
		t.Fatalf("RegisterSingle reuse failed: %v", err)
	}
	if dReuse.ID != h1.IDs[0] && dReuse.ID != h1.IDs[1] {
		t.Fatalf("expected recycled TypeID from %v, got %d", h1.IDs, dReuse.ID)
	}
}
