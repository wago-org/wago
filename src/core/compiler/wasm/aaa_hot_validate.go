// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func (v *moduleValidator) validateTableType(tt TableType) error {
	if !buildfeatures.ReferenceSignatures {
		heap := tt.Ref.Heap()
		if !tt.Ref.Nullable() || tt.Ref.Exact() || heap.Kind() != HeapAbs || heap.Abs() != HeapFunc {
			return v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
	} else if err := v.validateRefType(tt.Ref); err != nil {
		return err
	}
	if buildfeatures.Table64 == 0 && tt.Limits.Addr64 {
		return v.err(ErrUnsupportedFeature, "table64 is disabled in this build")
	}
	if buildfeatures.Table64 == 0 || !tt.Limits.Addr64 {
		// Table32 limits are u32 in the binary format; keep oversized values out
		// even though the shared Limits representation stores proposal limits as u64.
		if tt.Limits.Min > maxTable32Limit || (tt.Limits.HasMax && tt.Limits.Max > maxTable32Limit) {
			return v.err(ErrInvalidLimitRange, "table32 limit out of range")
		}
	}
	if tt.Limits.HasMax && tt.Limits.Max < tt.Limits.Min {
		return v.err(ErrInvalidLimitRange, "table max < min")
	}
	return nil
}

func (v *moduleValidator) validateRefType(rt RefType) error {
	return v.validateRefTypeInRecGroup(rt, -1)
}

func (v *moduleValidator) validateRefTypeInRecGroup(rt RefType, recGroup int) error {
	return v.validateHeapTypeInRecGroup(rt.Heap(), recGroup)
}

func (v *moduleValidator) validateHeapTypeInRecGroup(ht HeapType, recGroup int) error {
	switch ht.Kind() {
	case HeapAbs:
		switch ht.Abs() {
		case HeapString, HeapCont, HeapExn, HeapArray, HeapStruct, HeapI31, HeapEq, HeapAny,
			HeapExtern, HeapFunc, HeapNone, HeapNoExtern, HeapNoFunc, HeapNoExn, HeapNoCont:
			return nil
		}
		return v.err(ErrUnknownType, "heap type")
	case HeapTypeIndex:
		if !v.validTypeIdxInRecGroup(ht.Type(), recGroup) {
			return v.err(ErrUnknownType, "heap type")
		}
		return nil
	case HeapDefType:
		if _, _, _, valid := ht.Def(); !valid {
			return v.err(ErrUnknownType, "heap def type")
		}
		return nil
	default:
		return v.err(ErrUnknownType, "heap type")
	}
}

func (v *moduleValidator) globalProperties(idx uint32) (typ ValType, mutable bool, ok bool) {
	indexes := v.importsOfKind(ExternGlobal)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		return im.Type.value, im.Type.flags&externTypeMutable != 0, true
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.Globals) {
		return ValType{}, false, false
	}
	gt := v.m.Globals[local].Type
	return gt.Type, gt.Mutable, true
}

func (v *moduleValidator) tableType(idx uint32) (TableType, bool) {
	indexes := v.importsOfKind(ExternTable)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		return im.Type.TableType(), true
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.Tables) {
		return TableType{}, false
	}
	return v.m.Tables[local].Type, true
}

func (v *moduleValidator) validateConstExpr(e Expr, want ValType) error {
	return v.validateConstExprWithGlobalLimit(e, want, len(v.importsOfKind(ExternGlobal))+len(v.m.Globals))
}

func (v *moduleValidator) validateElem(e Elem) error {
	elemRef, err := v.validateElemPayload(e)
	if err != nil {
		return err
	}
	if e.Mode.Kind == ElemActive {
		tt, ok := v.tableType(uint32(e.Mode.Table))
		if !ok {
			return v.err(ErrUnknownTable, "elem")
		}
		if err := v.validateConstExpr(e.Mode.Offset, tableAddrType(tt)); err != nil {
			return err
		}
		// Active segments initialize a table directly, so their element reference
		// type must be assignment-compatible with the target table element type.
		if buildfeatures.ReferenceSignatures && !v.refSubtype(elemRef, tt.Ref) {
			return v.err(ErrTypeMismatch, "element type does not match table")
		}
	}
	return nil
}

func (v *moduleValidator) validateElemPayload(e Elem) (RefType, error) {
	switch e.Kind.Kind {
	case ElemFuncs:
		for _, f := range e.Kind.Funcs {
			if uint(f) >= uint(len(v.importsOfKind(ExternFunc))+len(v.m.FuncTypes)) {
				return RefType{}, v.err(ErrUnknownFunc, "elem")
			}
		}
		return Ref(false, AbsHeap(HeapFunc), false), nil
	case ElemFuncExprs:
		if !buildfeatures.ReferenceSignatures {
			return RefType{}, v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
		for _, ex := range e.Kind.Exprs {
			if err := v.validateConstExpr(ex, FuncRef); err != nil {
				return RefType{}, err
			}
		}
		return FuncRef.Ref(), nil
	case ElemTypedExprs:
		if !buildfeatures.ReferenceSignatures {
			return RefType{}, v.err(ErrUnsupportedFeature, "reference-types is disabled in this build")
		}
		// Validate the declared element reference type even when the segment has no
		// initializer expressions; empty typed segments still carry type indexes.
		if err := v.validateRefType(e.Kind.Ref); err != nil {
			return RefType{}, err
		}
		for _, ex := range e.Kind.Exprs {
			if err := v.validateConstExpr(ex, RefVal(e.Kind.Ref)); err != nil {
				return RefType{}, err
			}
		}
		return e.Kind.Ref, nil
	default:
		return RefType{}, v.err(ErrTypeMismatch, "unknown element kind")
	}
}

func (v *funcValidator) localType(idx uint32) (ValType, bool) {
	// LocalType inlines here, keeping the common tiny-run case to one call.
	if len(v.localRuns) <= 2 {
		return LocalType(v.localParams, v.localRuns, idx)
	}
	if len(v.localRunEnds) != 0 {
		return LocalTypeIndexed(v.localParams, v.localRuns, v.localRunEnds, idx)
	}
	if uint64(idx) < uint64(len(v.localParams)) {
		return v.localParams[idx], true
	}
	if uint64(idx) >= v.localCount {
		return ValType{}, false
	}
	rem := uint64(idx) - uint64(len(v.localParams))
	// These two runs are cheaper to scan than index, even if previous late
	// lookups have already exhausted the scan budget.
	for _, run := range v.localRuns[:2] {
		if rem < uint64(run.Count) {
			return run.Type, true
		}
		rem -= uint64(run.Count)
	}
	// Pay for the index only after prior lookups have done comparable work.
	// At most O(runs) scanning precedes the O(runs) build, so repeated late
	// lookups still take O(runs + reads*log(runs)) total work.
	if v.localLookupWork >= 2*uint64(len(v.localRuns)) {
		v.indexLocalRuns()
		return LocalTypeIndexed(v.localParams, v.localRuns, v.localRunEnds, idx)
	}
	for i, run := range v.localRuns[2:] {
		if rem < uint64(run.Count) {
			v.localLookupWork += uint64(i + 1)
			return run.Type, true
		}
		rem -= uint64(run.Count)
	}
	return ValType{}, false
}

func (v *funcValidator) localIsInitialized(idx uint32, t ValType) bool {
	// Function parameters are initialized by the caller. Numeric, vector, and
	// nullable reference locals have a default value at function entry.
	if uint64(idx) < uint64(len(v.localParams)) || t.Kind() != ValRef || t.Ref().Nullable() {
		return true
	}
	_, ok := v.initializedLocals[idx]
	return ok
}

func (v *funcValidator) refSubtype(a, b RefType) bool {
	return v.moduleValidator.refSubtype(a, b)
}

func singleValTypeSlice(t ValType) []ValType {
	switch t.Kind() {
	case ValNum:
		switch t.Num() {
		case NumI32:
			return blockOutI32
		case NumI64:
			return blockOutI64
		case NumF32:
			return blockOutF32
		case NumF64:
			return blockOutF64
		}
	case ValVec:
		return blockOutV128
	}
	return []ValType{t}
}

func (v *funcValidator) blockSig(bt BlockType) (in, out []ValType, err error) {
	switch bt.Kind {
	case BlockVoid:
		return nil, nil, nil
	case BlockVal:
		if err := v.validateValType(bt.Val); err != nil {
			return nil, nil, err
		}
		return nil, singleValTypeSlice(bt.Val), nil
	case BlockTypeIndex:
		if buildfeatures.MultiValue == 0 {
			return nil, nil, v.verr(ErrUnsupportedFeature, "multi-value is disabled in this build")
		}
		ft := v.funcTypeFromTypeIdx(bt.Type)
		if ft == nil {
			return nil, nil, v.verr(ErrUnknownType, "block")
		}
		return ft.Params, ft.Results, nil
	}
	return nil, nil, v.verr(ErrUnknownType, "")
}
