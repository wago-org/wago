// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import gc "github.com/wago-org/wago/src/core/runtime/gc/native"

func (in *Instance) gcRefMatchesValueType(ref gc.Ref, required ValueTypeDescriptor) bool {
	if !collectorObjectTokensBuilt || in == nil || required.Kind != ValueTypeReference {
		return false
	}
	if !wasmGCBuilt && (required.Ref.Heap.Defined || required.Ref.Heap.Abstract != AbstractHeapExn && required.Ref.Heap.Abstract != AbstractHeapNoExn) {
		return false
	}
	if ref.IsNull() {
		return required.Ref.Nullable
	}
	if ref.IsI31() {
		if !wasmGCBuilt || required.Ref.Heap.Defined {
			return false
		}
		switch required.Ref.Heap.Abstract {
		case AbstractHeapAny, AbstractHeapEq, AbstractHeapI31:
			return true
		default:
			return false
		}
	}
	if in.gc == nil {
		return false
	}
	if in.gc.V6IsExternValRef(ref) {
		return in.gc.V6ValidExternVal(ref) && !required.Ref.Heap.Defined && required.Ref.Heap.Abstract == AbstractHeapAny
	}
	if matched, handled := ownedExceptionReferenceMatches(in.gc, ref, required); handled {
		return matched
	}
	return wasmGCBuilt && in.gcHeapRefMatchesValueType(ref, required)
}

func (in *Instance) gcHeapRefMatchesValueType(ref gc.Ref, required ValueTypeDescriptor) bool {
	if matched, handled := compactForeignAnyMatches(in.gc, ref, required); handled {
		return matched
	}
	var target gc.RefTestTarget
	target.Nullable = required.Ref.Nullable
	if required.Ref.Heap.Defined {
		domain, ok := in.gcDomainType(required.Ref.Heap.TypeIndex)
		if !ok {
			return false
		}
		target.Kind, target.Type, target.Exact = gc.RefTestDefined, domain, required.Ref.Exact
	} else {
		switch required.Ref.Heap.Abstract {
		case AbstractHeapAny:
			target.Kind = gc.RefTestAny
		case AbstractHeapEq:
			target.Kind = gc.RefTestEq
		case AbstractHeapI31:
			target.Kind = gc.RefTestI31
		case AbstractHeapStruct:
			target.Kind = gc.RefTestStruct
		case AbstractHeapArray:
			target.Kind = gc.RefTestArray
		case AbstractHeapNone:
			target.Kind = gc.RefTestNone
		default:
			return false
		}
	}
	matched, err := in.gc.RefTest(ref, target)
	return err == nil && matched
}

// gcRefMatchesValueTypeWithTypes resolves required defined-type indexes against
// requiredTypes when required originates from a foreign HostFuncRef signature
// whose type table differs from in.c.Types.
func (in *Instance) gcRefMatchesValueTypeWithTypes(ref gc.Ref, required ValueTypeDescriptor, requiredTypes []DefinedTypeDescriptor) bool {
	if required.Kind != ValueTypeReference || !required.Ref.Heap.Defined || len(requiredTypes) == 0 ||
		(in != nil && in.c != nil && len(in.c.Types) == len(requiredTypes) && &in.c.Types[0] == &requiredTypes[0]) {
		return in.gcRefMatchesValueType(ref, required)
	}
	if !collectorObjectTokensBuilt || !wasmGCBuilt || in == nil || in.gc == nil {
		return false
	}
	if ref.IsNull() {
		return required.Ref.Nullable
	}
	if ref.IsI31() || in.gc.V6IsExternValRef(ref) {
		return false
	}
	if _, handled := ownedExceptionReferenceMatches(in.gc, ref, required); handled {
		return false
	}
	if _, handled := compactForeignAnyMatches(in.gc, ref, required); handled {
		return false
	}
	actualDomainType, err := in.gc.ObjectType(ref)
	if err != nil {
		return false
	}
	var actualTypes []DefinedTypeDescriptor
	var actualIndex uint32
	if localType, ok := in.gcLocalType(actualDomainType); ok && in.c != nil && int(localType) < len(in.c.Types) {
		actualTypes, actualIndex = in.c.Types, localType
	} else if in.refStore != nil {
		in.refStore.mu.Lock()
		if domain := in.refStore.gcTopologyLocked().domainForCollectorLocked(in.gc); domain != nil && int(actualDomainType) < len(domain.typeReps) {
			rep := domain.typeReps[actualDomainType]
			actualTypes, actualIndex = rep.types, rep.index
		}
		in.refStore.mu.Unlock()
	}
	if len(actualTypes) == 0 || int(actualIndex) >= len(actualTypes) {
		return false
	}
	actual := ValueTypeDescriptor{
		Kind: ValueTypeReference,
		Ref:  ReferenceTypeDescriptor{Exact: true, Heap: HeapTypeDescriptor{Defined: true, TypeIndex: actualIndex}},
	}
	return valueTypeSubtype(actual, actualTypes, required, requiredTypes)
}
