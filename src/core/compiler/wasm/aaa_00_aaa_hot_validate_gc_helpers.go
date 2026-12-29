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
func valTypeHasRecIdx(t ValType) bool {
	if t.Kind() != ValRef {
		return false
	}
	h := t.Ref().Heap()
	return h.Kind() == HeapTypeIndex && h.Type().Rec
}

func compTypeHasRecIdx(ct *CompType) bool {
	switch ct.Kind {
	case CompFunc:
		for _, t := range ct.Params {
			if valTypeHasRecIdx(t) {
				return true
			}
		}
		for _, t := range ct.Results {
			if valTypeHasRecIdx(t) {
				return true
			}
		}
	case CompStruct:
		for _, f := range ct.Fields {
			if !f.Storage().Packed() && valTypeHasRecIdx(f.Storage().Val()) {
				return true
			}
		}
	case CompArray:
		return !ct.Array.Storage().Packed() && valTypeHasRecIdx(ct.Array.Storage().Val())
	case CompCont:
		return ct.ContFuncRec
	}
	return false
}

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
	if idx.Index < 16 {
		if v.compCacheMask&(1<<idx.Index) != 0 {
			e := v.compCacheSmall[idx.Index]
			return e.ct, e.ok
		}
	} else if e, hit := v.compCache[idx.Index]; hit {
		return e.ct, e.ok
	}
	st, recGroup, ok := v.subtypeByTypeIdxWithRecGroup(idx)
	entry := compCacheEntry{ok: ok}
	if ok {
		if !compTypeHasRecIdx(&st.Comp) {
			entry.ct = &st.Comp
		} else {
			ct := v.resolveCompTypeRecIndexes(st.Comp, recGroup)
			entry.ct = &ct
		}
	}
	if !v.compCacheFrozen {
		if idx.Index < 16 {
			v.compCacheSmall[idx.Index] = entry
			v.compCacheMask |= 1 << idx.Index
		} else {
			if v.compCache == nil {
				v.compCache = make(map[uint32]compCacheEntry)
			}
			v.compCache[idx.Index] = entry
		}
	}
	return entry.ct, entry.ok
}
