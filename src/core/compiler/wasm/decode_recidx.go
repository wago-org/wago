// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func markRecursiveFieldTypeIndexes(ft *FieldType, base, limit uint32) {
	storage := ft.Storage()
	if storage.Packed() {
		return
	}
	*ft = NewFieldType(StorageVal(markRecursiveValTypeIndexes(storage.Val(), base, limit)), ft.Mut())
}

func markRecursiveRefTypeIndexes(rt RefType, base, limit uint32) RefType {
	heap := rt.Heap()
	if heap.Kind() != HeapTypeIndex {
		return rt
	}
	return rt.WithHeap(IndexedHeap(markRecursiveTypeIdx(heap.Type(), base, limit)))
}

func markRecursiveTypeIdx(idx TypeIdx, base, limit uint32) TypeIdx {
	if idx.Rec || idx.Index < base || idx.Index >= limit {
		return idx
	}
	return TypeIdx{Index: idx.Index - base, Rec: true}
}
