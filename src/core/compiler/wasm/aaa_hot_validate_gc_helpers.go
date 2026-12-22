// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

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
		case CompCont:
			return a.Heap().Abs() == HeapNoCont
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
		case CompCont:
			return absHeapSubtype(HeapCont, b.Heap().Abs())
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
