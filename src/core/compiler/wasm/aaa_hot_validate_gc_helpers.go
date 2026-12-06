// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func (v *moduleValidator) validateDeclaredSubtype(st *SubType, gi, si int) error {
	if len(st.Supers) > 1 {
		return v.err(ErrTypeMismatch, "multiple supertypes")
	}
	for _, sup := range st.Supers {
		if !v.validTypeIdxInRecGroup(sup, gi) {
			return v.err(ErrUnknownType, "supertype")
		}
		if sup.Rec && sup.Index >= uint32(si) {
			return v.err(ErrTypeMismatch, "supertype must precede subtype")
		}
	}
	if describes, present := st.Metadata.Describes.Get(); present && !v.validTypeIdxInRecGroup(describes, gi) {
		return v.err(ErrUnknownType, "describes")
	}
	if descriptor, present := st.Metadata.Descriptor.Get(); present && !v.validTypeIdxInRecGroup(descriptor, gi) {
		return v.err(ErrUnknownType, "descriptor")
	}
	return nil
}

func (v *moduleValidator) funcTypeFromTypeIdx(idx TypeIdx) *CompType {
	ct, ok := v.resolvedCompType(idx)
	if !ok || ct.Kind != CompFunc {
		return nil
	}
	return ct
}

// resolvedCompType returns the rec-index-resolved CompType for a type index,
// memoized by flat index. The returned pointer is shared and must be treated as
// read-only. Recursive (in-rec-group) indexes have no flat index and resolve to
// no subtype here, exactly as subtypeByTypeIdxWithRecGroup did before caching.
func (v *moduleValidator) resolvedCompType(idx TypeIdx) (*CompType, bool) {
	if idx.Rec {
		return nil, false
	}
	if v.plainFunctionTypes {
		if uint64(idx.Index) >= uint64(len(v.m.Types)) {
			return nil, false
		}
		return &v.m.Types[idx.Index].SubTypes[0].Comp, true
	}
	if e, hit := v.compCache[idx.Index]; hit {
		return e.ct, e.ok
	}
	st, recGroup, ok := v.subtypeByTypeIdxWithRecGroup(idx)
	entry := compCacheEntry{ok: ok}
	if ok {
		ct := v.resolveCompTypeRecIndexes(st.Comp, recGroup)
		entry.ct = &ct
	}
	if !v.compCacheFrozen {
		if v.compCache == nil {
			v.compCache = make(map[uint32]compCacheEntry)
		}
		v.compCache[idx.Index] = entry
	}
	return entry.ct, entry.ok
}

func (v *moduleValidator) refSubtype(a, b RefType) bool {
	if !b.Nullable() && a.Nullable() {
		return false
	}
	if a.Heap().Kind() == heapBottom {
		return true
	}
	if v.heapTypeEquivalent(a.Heap(), b.Heap()) {
		if b.Exact() && !a.Exact() {
			return false
		}
		return true
	}
	if a.Heap().Kind() == HeapTypeIndex && b.Heap().Kind() == HeapTypeIndex {
		return !b.Exact() && v.typeIdxSuperSubtype(a.Heap().Type(), b.Heap().Type())
	}
	if a.Heap().Kind() == HeapAbs && b.Heap().Kind() == HeapTypeIndex {
		ct, ok := v.compTypeFromTypeIdx(b.Heap().Type())
		if !ok {
			return false
		}
		switch ct.Kind {
		case CompFunc:
			return a.Heap().Abs() == HeapNoFunc
		case CompStruct, CompArray:
			return a.Heap().Abs() == HeapNone
		}
	}
	if a.Heap().Kind() == HeapTypeIndex && b.Heap().Kind() == HeapAbs {
		ct, ok := v.compTypeFromTypeIdx(a.Heap().Type())
		if !ok {
			return false
		}
		switch ct.Kind {
		case CompStruct:
			return absHeapSubtype(HeapStruct, b.Heap().Abs())
		case CompArray:
			return absHeapSubtype(HeapArray, b.Heap().Abs())
		case CompFunc:
			return absHeapSubtype(HeapFunc, b.Heap().Abs())
		}
	}
	if a.Heap().Kind() == HeapAbs && b.Heap().Kind() == HeapAbs {
		return absHeapSubtype(a.Heap().Abs(), b.Heap().Abs())
	}
	return false
}

func (v *moduleValidator) heapTypeEquivalent(a, b HeapType) bool {
	if equalHeapType(a, b) {
		return true
	}
	return a.Kind() == HeapTypeIndex && b.Kind() == HeapTypeIndex && v.typeIdxEquivalent(a.Type(), b.Type())
}
