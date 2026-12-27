// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"math"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	x64 "github.com/wago-org/wago/src/core/encoder/amd64"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"github.com/wago-org/wago/src/core/runtime/gc/native"
)

// directGCScalar describes a pointer-free scalar storage location that can be
// accessed without entering the parked Go helper. Reference writes and v128
// storage use separate checked barrier/vector paths.
// Keep the shared-leaf path available for differential qualification.
var gcInlineCastsEnabled bool

func (f *fn) inlineGCCastPreserveMask() uint8 {
	var mask uint8
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			mask |= 1 << (reg - R9)
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		if reg := globalRegValue(f.globalReg[global]); reg >= R9 && reg <= R11 {
			mask |= 1 << (reg - R9)
		}
	}
	return mask
}

type gcSharedStubKind uint8

const (
	gcSharedStubNone gcSharedStubKind = iota
	gcSharedStubResolveObject
	gcSharedStubResolveSubtypeObject
	gcSharedStubResolveBoundedObject
	gcSharedStubResolveArrayObject
	gcSharedStubTrustedFinalCast
	gcSharedStubDefinedCast
	gcSharedStubMax
)

type directGCScalar struct {
	size int
	typ  machineType
}

type nativeGCStructAllocField struct {
	offset   uint32
	size     uint32
	slot     uint32
	ref      bool
	nullable bool
}

type nativeGCArrayAllocLayout struct {
	elemSize    uint32
	elemAlign   uint32
	valueSlots  uint32
	ref         bool
	nullable    bool
	pointerFree bool
}

func nativeGCArrayLayout(enabled bool, m *wasm.Module, typeIndex uint32) (nativeGCArrayAllocLayout, bool) {
	return nativeGCArrayLayoutForMode(enabled, m, typeIndex, false)
}

func nativeGCDefaultArrayLayout(enabled bool, m *wasm.Module, typeIndex uint32) (nativeGCArrayAllocLayout, bool) {
	return nativeGCArrayLayoutForMode(enabled, m, typeIndex, true)
}

func nativeGCArrayLayoutForMode(enabled bool, m *wasm.Module, typeIndex uint32, typedDefault bool) (nativeGCArrayAllocLayout, bool) {
	if !enabled {
		return nativeGCArrayAllocLayout{}, false
	}
	st, found := nativeGCFlatType(m, typeIndex)
	if !found || !st.Final || st.Comp.Kind != wasm.CompArray {
		return nativeGCArrayAllocLayout{}, false
	}
	field := st.Comp.Array
	align, size, ok := nativeGCStorageLayout(m, typeIndex, field.Storage())
	if !ok || align == 0 || size == 0 {
		return nativeGCArrayAllocLayout{}, false
	}
	layout := nativeGCArrayAllocLayout{elemSize: size, elemAlign: align, valueSlots: 1, pointerFree: true}
	if size == 16 {
		layout.valueSlots = 2
	}
	if field.Storage().Val().Kind() == wasm.ValRef {
		heap := field.Storage().Val().Ref().Heap()
		abstract := heap.Kind() == wasm.HeapAbs && (heap.Abs() == wasm.HeapAny || heap.Abs() == wasm.HeapEq)
		if field.Storage().Packed() || size != 4 || (!abstract && (!typedDefault || !gcFrameRefTypeInType(m, typeIndex, field.Storage().Val()))) {
			return nativeGCArrayAllocLayout{}, false
		}
		layout.ref = true
		layout.nullable = field.Storage().Val().Ref().Nullable()
		layout.pointerFree = false
	} else if field.Storage().Val().Kind() != wasm.ValNum && field.Storage().Val().Kind() != wasm.ValVec {
		return nativeGCArrayAllocLayout{}, false
	}
	return layout, true
}

func nativeGCStructAllocLayout(m *wasm.Module, typeIndex uint32) (fields []nativeGCStructAllocField, objectSize, objectAlign uint32, pointerFree bool, ok bool) {
	st, found := nativeGCFlatType(m, typeIndex)
	if !found || st.Comp.Kind != wasm.CompStruct {
		return nil, 0, 0, false, false
	}
	fields = make([]nativeGCStructAllocField, 0, len(st.Comp.Fields))
	var off, slot uint32
	maxAlign := uint32(1)
	pointerFree = true
	for _, field := range st.Comp.Fields {
		align, size, valid := nativeGCStorageLayout(m, typeIndex, field.Storage())
		if !valid || field.Storage().Packed() || align == 0 || off > math.MaxUint32-(align-1) {
			return nil, 0, 0, false, false
		}
		off = (off + align - 1) &^ (align - 1)
		entry := nativeGCStructAllocField{offset: off, size: size, slot: slot}
		if field.Storage().Val().Kind() == wasm.ValRef {
			heap := field.Storage().Val().Ref().Heap()
			if size != 4 || !nativeGCCollectorRefStorage(m, typeIndex, field.Storage()) {
				return nil, 0, 0, false, false
			}
			switch heap.Kind() {
			case wasm.HeapAbs:
				if heap.Abs() != wasm.HeapAny && heap.Abs() != wasm.HeapEq {
					return nil, 0, 0, false, false
				}
			case wasm.HeapTypeIndex:
				target := heap.Type().Index
				if heap.Type().Rec {
					base, _, found := nativeGCRecGroup(m, typeIndex)
					if !found {
						return nil, 0, 0, false, false
					}
					target += base
				}
				if _, found := nativeGCFlatType(m, target); !found {
					return nil, 0, 0, false, false
				}
			default:
				return nil, 0, 0, false, false
			}
			entry.ref = true
			entry.nullable = field.Storage().Val().Ref().Nullable()
			pointerFree = false
		} else if field.Storage().Val().Kind() != wasm.ValNum && field.Storage().Val().Kind() != wasm.ValVec {
			return nil, 0, 0, false, false
		}
		fields = append(fields, entry)
		if off > math.MaxUint32-size {
			return nil, 0, 0, false, false
		}
		off += size
		if align > maxAlign {
			maxAlign = align
		}
		slot++
		if size == 16 {
			slot++
		}
		if slot+1 > 64 {
			return nil, 0, 0, false, false
		}
	}
	if off > math.MaxUint32-(maxAlign-1) {
		return nil, 0, 0, false, false
	}
	payload := (off + maxAlign - 1) &^ (maxAlign - 1)
	if payload > math.MaxUint32-gc.PayloadOffset-7 {
		return nil, 0, 0, false, false
	}
	objectSize = (payload + gc.PayloadOffset + 7) &^ 7
	if objectSize > gc.NativeAllocationChunkBytes {
		return nil, 0, 0, false, false
	}
	objectAlign = maxAlign
	if objectAlign < 8 {
		objectAlign = 8
	}
	return fields, objectSize, objectAlign, pointerFree, true
}

func directGCScalarStorage(st wasm.StorageType) (directGCScalar, bool) {
	if st.Packed() {
		switch st.Pack() {
		case wasm.PackI8:
			return directGCScalar{size: 1, typ: mtI32}, true
		case wasm.PackI16:
			return directGCScalar{size: 2, typ: mtI32}, true
		default:
			return directGCScalar{}, false
		}
	}
	if st.Val().Kind() != wasm.ValNum {
		return directGCScalar{}, false
	}
	switch st.Val().Num() {
	case wasm.NumI32:
		return directGCScalar{size: 4, typ: mtI32}, true
	case wasm.NumI64:
		return directGCScalar{size: 8, typ: mtI64}, true
	case wasm.NumF32:
		return directGCScalar{size: 4, typ: mtF32}, true
	case wasm.NumF64:
		return directGCScalar{size: 8, typ: mtF64}, true
	default:
		return directGCScalar{}, false
	}
}

func nativeGCStorageLayout(m *wasm.Module, containingType uint32, st wasm.StorageType) (align, size uint32, ok bool) {
	if st.Packed() {
		switch st.Pack() {
		case wasm.PackI8:
			return 1, 1, true
		case wasm.PackI16:
			return 2, 2, true
		default:
			return 0, 0, false
		}
	}
	switch st.Val().Kind() {
	case wasm.ValNum:
		switch st.Val().Num() {
		case wasm.NumI32, wasm.NumF32:
			return 4, 4, true
		case wasm.NumI64, wasm.NumF64:
			return 8, 8, true
		}
	case wasm.ValVec:
		return 16, 16, true
	case wasm.ValRef:
		h := st.Val().Ref().Heap()
		if h.Kind() == wasm.HeapAbs {
			switch h.Abs() {
			case wasm.HeapFunc, wasm.HeapNoFunc, wasm.HeapExtern, wasm.HeapNoExtern:
				return 8, 8, true
			default:
				return 4, 4, true
			}
		}
		if h.Kind() == wasm.HeapDefType {
			kind, valid := h.DefCompKind()
			if valid && kind == wasm.CompFunc {
				return 8, 8, true
			}
			return 4, 4, true
		}
		if h.Kind() == wasm.HeapTypeIndex {
			target := h.Type().Index
			if h.Type().Rec {
				base, _, found := nativeGCRecGroup(m, containingType)
				if !found {
					return 0, 0, false
				}
				target = base + target
			}
			if targetType, found := nativeGCFlatType(m, target); found && targetType.Comp.Kind == wasm.CompFunc {
				return 8, 8, true
			}
			return 4, 4, true
		}
	}
	return 0, 0, false
}

func nativeGCFlatType(m *wasm.Module, index uint32) (wasm.SubType, bool) {
	if m == nil {
		return wasm.SubType{}, false
	}
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			return group.SubTypes[index], true
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.SubType{}, false
}

func nativeGCRecGroup(m *wasm.Module, index uint32) (base, length uint32, ok bool) {
	if m == nil {
		return 0, 0, false
	}
	var cursor uint32
	for _, group := range m.Types {
		n := uint32(len(group.SubTypes))
		if index >= cursor && index < cursor+n {
			return cursor, n, true
		}
		cursor += n
	}
	return 0, 0, false
}

func nativeGCCollectorRefStorage(m *wasm.Module, containingType uint32, st wasm.StorageType) bool {
	if st.Packed() || st.Val().Kind() != wasm.ValRef {
		return false
	}
	heap := st.Val().Ref().Heap()
	if heap.Kind() == wasm.HeapAbs {
		switch heap.Abs() {
		case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
			return true
		default:
			return false
		}
	}
	if heap.Kind() == wasm.HeapDefType {
		kind, valid := heap.DefCompKind()
		if !valid {
			return false
		}
		return kind == wasm.CompStruct || kind == wasm.CompArray
	}
	if heap.Kind() == wasm.HeapTypeIndex {
		target := heap.Type().Index
		if heap.Type().Rec {
			base, _, found := nativeGCRecGroup(m, containingType)
			if !found {
				return false
			}
			target = base + target
		}
		type_, found := nativeGCFlatType(m, target)
		return found && (type_.Comp.Kind == wasm.CompStruct || type_.Comp.Kind == wasm.CompArray)
	}
	return false
}

func nativeGCStructFieldLayout(m *wasm.Module, typeIndex, fieldIndex uint32) (payloadOffset, size uint32, final bool, ok bool) {
	st, found := nativeGCFlatType(m, typeIndex)
	if !found || st.Comp.Kind != wasm.CompStruct || fieldIndex >= uint32(len(st.Comp.Fields)) {
		return 0, 0, false, false
	}
	var off uint32
	for i, field := range st.Comp.Fields {
		align, fieldSize, valid := nativeGCStorageLayout(m, typeIndex, field.Storage())
		if !valid || align == 0 || off > math.MaxUint32-(align-1) {
			return 0, 0, false, false
		}
		off = (off + align - 1) &^ (align - 1)
		if uint32(i) == fieldIndex {
			return off, fieldSize, st.Final, true
		}
		if off > math.MaxUint32-fieldSize {
			return 0, 0, false, false
		}
		off += fieldSize
	}
	return 0, 0, false, false
}

func directGCStructLayout(m *wasm.Module, typeIndex, fieldIndex uint32) (payloadOffset uint32, scalar directGCScalar, final bool, ok bool) {
	st, found := nativeGCFlatType(m, typeIndex)
	if !found || st.Comp.Kind != wasm.CompStruct || fieldIndex >= uint32(len(st.Comp.Fields)) {
		return 0, directGCScalar{}, false, false
	}
	scalar, ok = directGCScalarStorage(st.Comp.Fields[fieldIndex].Storage())
	if !ok {
		return 0, directGCScalar{}, false, false
	}
	var off uint32
	for i, field := range st.Comp.Fields {
		align, size, valid := nativeGCStorageLayout(m, typeIndex, field.Storage())
		if !valid || align == 0 || off > math.MaxUint32-(align-1) {
			return 0, directGCScalar{}, false, false
		}
		off = (off + align - 1) &^ (align - 1)
		if uint32(i) == fieldIndex {
			if uint64(gc.PayloadOffset)+uint64(off)+uint64(scalar.size) > math.MaxInt32 {
				return 0, directGCScalar{}, false, false
			}
			return off, scalar, st.Final, true
		}
		if off > math.MaxUint32-size {
			return 0, directGCScalar{}, false, false
		}
		off += size
	}
	return 0, directGCScalar{}, false, false
}

func directGCArrayLayout(m *wasm.Module, typeIndex uint32) (directGCScalar, bool, bool) {
	st, found := nativeGCFlatType(m, typeIndex)
	if !found || st.Comp.Kind != wasm.CompArray {
		return directGCScalar{}, false, false
	}
	scalar, ok := directGCScalarStorage(st.Comp.Array.Storage())
	return scalar, st.Final, ok
}

// buildModuleGCSharedStubs emits one compact module-owned island for every
// referenced noncollecting GC leaf family. Offsets are relative to the returned
// byte slice; callers add the island's module base before patching CALL rel32.
func buildModuleGCSharedStubs(relocs [][]callReloc) ([]byte, [gcSharedStubMax]int) {
	var used [gcSharedStubMax]bool
	for i := range relocs {
		for _, reloc := range relocs[i] {
			if reloc.gcStub > gcSharedStubNone && reloc.gcStub < gcSharedStubMax {
				used[reloc.gcStub] = true
			}
		}
	}
	var offsets [gcSharedStubMax]int
	for i := range offsets {
		offsets[i] = -1
	}
	if !used[gcSharedStubResolveObject] && !used[gcSharedStubResolveSubtypeObject] && !used[gcSharedStubResolveBoundedObject] && !used[gcSharedStubResolveArrayObject] && !used[gcSharedStubTrustedFinalCast] && !used[gcSharedStubDefinedCast] {
		return nil, offsets
	}
	a := &x64.Asm{}
	if used[gcSharedStubResolveArrayObject] {
		// The array-only leaf fits here. Avoid repeated byte-buffer growth for
		// modules that previously needed no shared resolver island.
		a.B = make([]byte, 0, 256)
	}
	for _, kind := range []gcSharedStubKind{gcSharedStubResolveObject, gcSharedStubResolveSubtypeObject, gcSharedStubResolveBoundedObject, gcSharedStubResolveArrayObject, gcSharedStubTrustedFinalCast, gcSharedStubDefinedCast} {
		if used[kind] {
			offsets[kind] = a.Len()
			switch kind {
			case gcSharedStubTrustedFinalCast:
				emitModuleGCTrustedFinalCastStub(a)
			case gcSharedStubDefinedCast:
				emitModuleGCDefinedCastStub(a)
			default:
				emitModuleGCResolveObjectStub(a, kind == gcSharedStubResolveSubtypeObject, kind == gcSharedStubResolveBoundedObject || kind == gcSharedStubResolveArrayObject, kind == gcSharedStubResolveArrayObject)
			}
		}
	}
	return a.B, offsets
}

func countGCSharedStubBodies(offsets [gcSharedStubMax]int) int {
	n := 0
	for _, offset := range offsets[1:] {
		if offset >= 0 {
			n++
		}
	}
	return n
}

// emitModuleGCResolveObjectStub implements the AMD64 noncollecting GC leaf ABI:
//
//	RAX compact object ref, EDX static module-local type, ECX required bytes
//	RAX resolved object header on success, EDX zero on success or trap code
//	clobbers RAX,RCX,RDX,RDI,R8 and flags; preserves R9-R11 explicitly
//	no Go transition, allocation, collection, root publication, or safepoint
//
// The compact reference remains in the caller's canonical local/stack root. A
// returned raw address is valid only until the caller's next invalidating edge.
// arrayOperand is used only for validator-proven arrayref operands. It skips
// the redundant static type relation, retaining the checked physical resolution.
// That mode writes the length to hcResults on success and returns R8=control
// frame on either path, so each caller needs only the status branch.
func emitModuleGCResolveObjectStub(a *x64.Asm, subtype, bounded, arrayOperand bool) {
	a.Push(R9)
	a.Push(R10)
	a.Push(R11)
	a.MovRegReg32(RDI, RCX) // required object extent

	a.TestSelf(RAX, true)
	nullFailure := a.JccPlaceholder(condE)
	a.MovReg64(R10, RAX)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	castFailures := []int{a.JccPlaceholder(condNE)}
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	castFailures = append(castFailures, a.JccPlaceholder(condNE))

	// Immutable view/type-map shape was proved at artifact load + instantiation.
	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	if !arrayOperand {
		a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
		a.ImulRI(RDX, 4, true)
		a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)
	}
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)

	// Validate handle range/liveness, space, backing extent, object extent,
	// and the canonical runtime type relation.
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	castFailures = append(castFailures, a.JccPlaceholder(condAE))
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)
	// Start the independent offset read before selecting the backing space.
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)

	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	castFailures = append(castFailures, a.JccPlaceholder(condE))
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	castFailures = append(castFailures, a.JccPlaceholder(condA))
	emitGCSelectIndexedSpace(a)
	a.Cmp32(RAX, R8)
	castFailures = append(castFailures, a.JccPlaceholder(condA))
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	castFailures = append(castFailures, a.JccPlaceholder(condA))
	a.Cmp32(RCX, RDI)
	castFailures = append(castFailures, a.JccPlaceholder(condB))

	a.Add64(R11, RAX)
	if bounded {
		a.Load32(R8, R11, 4)
		a.Cmp32(R8, RCX)
		castFailures = append(castFailures, a.JccPlaceholder(condA))
	}
	if !arrayOperand {
		a.Load32(RCX, R11, 0)
		a.Cmp32(RCX, RDX)
		if subtype {
			exact := a.JccPlaceholder(condE)
			// Validated struct subtypes preserve declared field layouts. Array
			// subtypes preserve the header length at offset 8.
			// The existing packed intervals store pre in the high dword, post in the low.
			a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
			a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
			a.AluRM(cmpRMcode, RCX, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
			castFailures = append(castFailures, a.JccPlaceholder(condAE))
			a.AluRM(cmpRMcode, RDX, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
			castFailures = append(castFailures, a.JccPlaceholder(condAE))
			a.Load64(R10, R8, gc.NativeViewSubtypeIntervalsOffset)
			a.TestSelf(R10, true)
			castFailures = append(castFailures, a.JccPlaceholder(condE))
			a.ImulRI(RCX, 8, true)
			a.LoadIdx(R9, R10, RCX, 0, 8, false, true)
			a.ImulRI(RDX, 8, true)
			a.LoadIdx(R10, R10, RDX, 0, 8, false, true)
			a.MovReg64(RAX, R9)
			a.ShiftImm(5, RAX, 32, true)
			a.MovReg64(RCX, R10)
			a.ShiftImm(5, RCX, 32, true)
			a.Cmp32(RAX, RCX)
			castFailures = append(castFailures, a.JccPlaceholder(condB))
			a.Cmp32(R9, R10)
			castFailures = append(castFailures, a.JccPlaceholder(condA))
			a.PatchRel32(exact, a.Len())
		} else {
			castFailures = append(castFailures, a.JccPlaceholder(condNE))
		}
	}
	a.Load32(RCX, R11, 4)
	a.Cmp32(RCX, RDI)
	castFailures = append(castFailures, a.JccPlaceholder(condB))
	a.MovReg64(RAX, R11)
	if arrayOperand {
		a.Load32(RAX, RAX, 8)
		a.Load64(R8, RBX, -offCustomCtx)
		a.Store64(R8, hcResults, RAX)
	}
	a.XorSelf32(RDX)
	done := a.JmpPlaceholder()

	nullAt := a.Len()
	a.MovImm32(RDX, int32(trapNullReference))
	a.XorSelf32(RAX)
	nullDone := a.JmpPlaceholder()

	castAt := a.Len()
	a.MovImm32(RDX, int32(trapCastFailure))
	a.XorSelf32(RAX)
	for _, branch := range castFailures {
		a.PatchRel32(branch, castAt)
	}
	a.PatchRel32(nullFailure, nullAt)
	finish := a.Len()
	a.PatchRel32(done, finish)
	a.PatchRel32(nullDone, finish)
	a.Pop(R11)
	a.Pop(R10)
	a.Pop(R9)
	if arrayOperand {
		a.Load64(R8, RBX, -offCustomCtx)
	}
	a.Ret()
}

// emitModuleGCTrustedFinalCastStub checks a non-nullable cast to a final type.
// RAX is a compact reference already proved to come from collector storage, and
// EDX is the module-local target type. The proof makes handle range, space,
// offset, and extent checks redundant. The leaf still rejects null, i31, and a
// different canonical type. It returns the original reference with EDX zero on
// success, or zero with EDX=trapCastFailure on failure.
// It clobbers RAX, RCX, RDX, RDI, R8, and flags, matching the shared leaf ABI.
func emitModuleGCTrustedFinalCastStub(a *x64.Asm) {
	emitGCTrustedFinalCastBody(a, true)
}

func emitGCTrustedFinalCastBody(a *x64.Asm, returnToCaller bool) {
	var failures []int
	failIf := func(cond Cond) { failures = append(failures, a.JccPlaceholder(cond)) }
	a.TestSelf(RAX, false)
	failIf(condE)
	a.TestImm(RAX, 1, false)
	failIf(condNE)

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(RCX, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, RCX, RDX, 0, 4, false, false)
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.Load64(RCX, R8, gc.NativeViewHandlesOffset)
	// Object references encode handle<<1. A 16-byte handle entry is therefore
	// addressed by ref<<3 without first recovering the handle index. Keep RAX
	// unchanged for the result and issue the independent object-offset load
	// before the space-descriptor chain.
	a.MovRegReg32(RDI, RAX)
	a.LeaScaled(RCX, RCX, RDI, 3, 0)
	a.Load32(RDI, RCX, gc.NativeHandleOffsetOffset)
	a.LoadIdx(RCX, RCX, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	if gc.NativeViewSpaceStride != 16 {
		panic("amd64: native GC space descriptor stride is not 16")
	}
	a.ShiftImm(4, RCX, 4, false)
	a.LoadIdx(R8, R8, RCX, gc.NativeViewSpacesOffset+gc.NativeSpaceBaseOffset, 8, false, true)
	a.Add64(R8, RDI)
	a.Load32(RCX, R8, 0)
	a.Cmp32(RCX, RDX)
	failIf(condNE)
	a.XorSelf32(RDX)
	done := a.JmpPlaceholder()

	failure := a.Len()
	a.MovImm32(RDX, int32(trapCastFailure))
	a.XorSelf32(RAX)
	for _, branch := range failures {
		a.PatchRel32(branch, failure)
	}
	finish := a.Len()
	a.PatchRel32(done, finish)
	if returnToCaller {
		a.Ret()
	}
}

// emitModuleGCDefinedCastStub checks a nullable or non-nullable cast to a
// defined collector type. It keeps the existing fail-closed compact-reference
// validation, but emits it once per module instead of once per function.
//
// RAX is the compact reference, EDX the module-local target type, ECX the
// nullable flag, and ESI the no-proper-subtype flag. It returns the original
// reference with EDX zero on success, or zero with EDX=trapCastFailure.
// R9-R11 are preserved so functions with pinned locals can call the same leaf.
func emitModuleGCDefinedCastStub(a *x64.Asm) {
	emitGCDefinedCastBody(a, true, 7, gcDefinedCheckDynamic, gcDefinedStaticTarget{})
}

type gcDefinedCheckMode uint8

const (
	gcDefinedCheckDynamic gcDefinedCheckMode = iota
	gcDefinedCheckExact
	gcDefinedCheckOpen
)

type gcDefinedStaticTarget struct {
	valid     bool
	typeIndex uint32
	typeCount uint32
	interval  uint64
}

func (f *fn) definedStaticTarget(typeIndex uint32) gcDefinedStaticTarget {
	if int(typeIndex) >= len(f.gcTypeLayouts) || f.gcTypeLayouts[typeIndex].Type == nil {
		return gcDefinedStaticTarget{}
	}
	return gcDefinedStaticTarget{
		valid:     true,
		typeIndex: typeIndex,
		typeCount: uint32(len(f.gcTypeLayouts)),
		interval:  f.gcTypeLayouts[typeIndex].SubtypeInterval,
	}
}

// emitGCLoadDefinedTarget loads the canonical target ID. An identity type map
// permits an immediate local index; all other instances use their checked map.
func emitGCLoadDefinedTarget(a *x64.Asm, target gcDefinedStaticTarget) {
	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	if target.valid {
		a.CmpImm32Mem(R8, gc.NativeInstanceViewIdentityTypesOffset, 1)
		dynamic := a.JccPlaceholder(condNE)
		a.MovImm32(RDX, int32(target.typeIndex))
		ready := a.JmpPlaceholder()
		a.PatchRel32(dynamic, a.Len())
		a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
		a.Load32(RDX, R10, int32(target.typeIndex*4))
		a.PatchRel32(ready, a.Len())
	} else {
		a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
		a.ImulRI(RDX, 4, true)
		a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)
	}
}

// emitGCSubtypeIntervalCheck checks actual against target. Eligible immutable
// identity snapshots bake the target bounds and load only the actual span.
// Nonidentity or extended snapshots retain the checked two-span path.
func emitGCSubtypeIntervalCheck(a *x64.Asm, actual, targetID Reg, target gcDefinedStaticTarget, invalidIf, mismatchIf func(Cond)) {
	var dynamicBuffer [2]int
	dynamic := dynamicBuffer[:0]
	staticDone := -1
	if target.valid {
		a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
		a.CmpImm32Mem(R8, gc.NativeInstanceViewIdentityTypesOffset, 1)
		dynamic = append(dynamic, a.JccPlaceholder(condNE))
		a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
		a.CmpImm32Mem(R8, gc.NativeViewSubtypeIntervalCountOffset, int32(target.typeCount))
		dynamic = append(dynamic, a.JccPlaceholder(condNE))
		a.MovRegReg32(RAX, actual)
		a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
		invalidIf(condAE)
		a.Load64(R10, R8, gc.NativeViewSubtypeIntervalsOffset)
		a.TestSelf(R10, true)
		invalidIf(condE)
		a.MovRegReg32(RAX, actual)
		a.ImulRI(RAX, 8, true)
		a.LoadIdx(R9, R10, RAX, 0, 8, false, true)
		a.MovReg64(RAX, R9)
		a.ShiftImm(5, RAX, 32, true)
		a.AluRI(cmpDigit, RAX, int32(target.interval>>32), false)
		mismatchIf(condB)
		a.AluRI(cmpDigit, R9, int32(target.interval), false)
		mismatchIf(condA)
		staticDone = a.JmpPlaceholder()
		for _, branch := range dynamic {
			a.PatchRel32(branch, a.Len())
		}
	}

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.MovRegReg32(RAX, actual)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
	invalidIf(condAE)
	a.MovRegReg32(RAX, targetID)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
	invalidIf(condAE)
	a.Load64(R10, R8, gc.NativeViewSubtypeIntervalsOffset)
	a.TestSelf(R10, true)
	invalidIf(condE)
	a.MovRegReg32(RAX, actual)
	a.ImulRI(RAX, 8, true)
	a.LoadIdx(R9, R10, RAX, 0, 8, false, true)
	a.MovRegReg32(RAX, targetID)
	a.ImulRI(RAX, 8, true)
	a.LoadIdx(R10, R10, RAX, 0, 8, false, true)
	a.MovReg64(RAX, R9)
	a.ShiftImm(5, RAX, 32, true)
	a.MovReg64(RCX, R10)
	a.ShiftImm(5, RCX, 32, true)
	a.Cmp32(RAX, RCX)
	mismatchIf(condB)
	a.Cmp32(R9, R10)
	mismatchIf(condA)
	if staticDone >= 0 {
		a.PatchRel32(staticDone, a.Len())
	}
}

func emitGCDefinedCastBody(a *x64.Asm, returnToCaller bool, preserveMask uint8, mode gcDefinedCheckMode, target gcDefinedStaticTarget) {
	for i := Reg(0); i < 3; i++ {
		if preserveMask&(1<<i) != 0 {
			a.Push(R9 + i)
		}
	}

	failures := make([]int, 0, 16)
	failIf := func(cond Cond) { failures = append(failures, a.JccPlaceholder(cond)) }

	// A foreign anyref token has a nonzero upper half and cannot satisfy a
	// defined collector type, even when its low half aliases a live handle.
	a.MovReg64(R10, RAX)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	failIf(condNE)

	a.MovRegReg32(RDI, RAX) // retain the original compact reference
	a.TestSelf(RAX, false)
	nonNull := a.JccPlaceholder(condNE)
	a.TestSelf(RCX, false)
	failIf(condE)
	nullSuccess := a.JmpPlaceholder()
	a.PatchRel32(nonNull, a.Len())

	a.TestImm(RAX, 1, false)
	failIf(condNE) // i31 cannot satisfy a defined struct or array target

	// Resolve the module-local target into the collector's canonical domain.
	emitGCLoadDefinedTarget(a, target)

	// Resolve and validate the compact handle against the current heap backing.
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	failIf(condAE)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)
	// Start the independent offset read before selecting the backing space.
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)

	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	failIf(condE)
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	failIf(condA)
	emitGCSelectIndexedSpace(a)
	a.Cmp32(RAX, R8)
	failIf(condA)
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	failIf(condA)
	a.AluRI(cmpDigit, RCX, int32(gc.HeaderSize), false)
	failIf(condB)

	a.Add64(R11, RAX)
	a.Load32(RCX, R11, 0) // actual canonical type ID
	a.Cmp32(RCX, RDX)
	identityDone := -1
	if mode == gcDefinedCheckExact {
		failIf(condNE)
	} else {
		identityDone = a.JccPlaceholder(condE)
		if mode == gcDefinedCheckDynamic {
			// Shared leaves read the target-mode flag supplied by each caller.
			a.TestSelf(RSI, false)
			failIf(condNE)
		}

		emitGCSubtypeIntervalCheck(a, RCX, RDX, target, failIf, failIf)
	}

	success := a.Len()
	if identityDone >= 0 {
		a.PatchRel32(identityDone, success)
	}
	a.PatchRel32(nullSuccess, success)
	a.MovRegReg32(RAX, RDI)
	a.XorSelf32(RDX)
	done := a.JmpPlaceholder()

	failure := a.Len()
	a.MovImm32(RDX, int32(trapCastFailure))
	a.XorSelf32(RAX)
	for _, branch := range failures {
		a.PatchRel32(branch, failure)
	}
	a.PatchRel32(done, a.Len())
	for i := 2; i >= 0; i-- {
		if preserveMask&(1<<i) != 0 {
			a.Pop(R9 + Reg(i))
		}
	}
	if returnToCaller {
		a.Ret()
	}
}

// R10 is the already range-checked space byte. Select that exact descriptor
// without a generation-specific branch. Return R11=base and R8D=bytes.
func emitGCSelectIndexedSpace(a *x64.Asm) {
	// The checked space byte is at most four, so the 32-bit shift produces
	// the exact widened byte offset for the fixed native descriptor stride.
	if gc.NativeViewSpaceStride != 16 {
		panic("amd64: native GC space descriptor stride is not 16")
	}
	a.ShiftImm(4, R10, 4, false)
	// R8 retains the view until the second load has evaluated its address.
	a.LoadIdx(R11, R8, R10, gc.NativeViewSpacesOffset+gc.NativeSpaceBaseOffset, 8, false, true)
	a.LoadIdx(R8, R8, R10, gc.NativeViewSpacesOffset+gc.NativeSpaceBytesOffset, 4, false, false)
}

func (f *fn) emitDirectGCObject(object *elem, localType, requiredBytes uint32, local int, hasLocal bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithStub(object, localType, requiredBytes, local, hasLocal, gcSharedStubNone, false)
}

func (f *fn) emitDirectGCObjectWithSubtype(object *elem, localType, requiredBytes uint32, local int, hasLocal, subtype, retain bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithSubtypeCache(object, localType, requiredBytes, local, hasLocal, subtype, retain, false, 0)
}

func (f *fn) emitDirectGCObjectWithSubtypeCache(object *elem, localType, requiredBytes uint32, local int, hasLocal, subtype, retain, spillCache bool, previousFloor int) (obj Reg, done func()) {
	kind := gcSharedStubNone
	if subtype {
		kind = gcSharedStubResolveSubtypeObject
	}
	return f.emitDirectGCObjectWithStubCache(object, localType, requiredBytes, local, hasLocal, kind, retain, spillCache, previousFloor)
}

// A nonzero kind selects a shared leaf without changing the ordinary exact
// resolver's crossover counts. Both paths can reuse the same extent proof.
func (f *fn) emitDirectGCObjectWithStub(object *elem, localType, requiredBytes uint32, local int, hasLocal bool, kind gcSharedStubKind, retain bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithStubCache(object, localType, requiredBytes, local, hasLocal, kind, retain, false, 0)
}

func (f *fn) emitDirectGCObjectWithStubCache(object *elem, localType, requiredBytes uint32, local int, hasLocal bool, kind gcSharedStubKind, retain, spillCache bool, previousFloor int) (obj Reg, done func()) {
	if gcResolveReuseEnabled && hasLocal && f.gcResolved.valid &&
		f.gcResolved.local == local && f.gcResolved.typeIndex == localType &&
		requiredBytes <= f.gcResolved.requiredBytes {
		// Consume the repeated compact local.get while retaining the compact local
		// itself as the exact root. No raw address is reconstructed.
		ref := f.materialize(object)
		f.release(ref)
		f.stats.addGCHandleResolutionReuse()
		f.stats.peep("gc-resolve-reuse")
		return f.materializeGCResolvedObject()
	}
	f.gcPureIfEndPC = 0
	if !retain {
		f.invalidateGCResolvedObject()
	}
	if kind == gcSharedStubNone && f.gcDeferResolver && f.gcHandleResolutions != 0 {
		f.gcSharedResolver = true
		f.gcDeferResolver = false
	}
	if kind != gcSharedStubNone {
		obj, done = f.emitSharedCheckedGCObject(object, localType, requiredBytes, kind)
	} else if f.gcSharedResolver {
		obj, done = f.emitSharedCheckedGCObject(object, localType, requiredBytes, gcSharedStubResolveObject)
	} else {
		obj, done = f.emitCheckedGCObject(object, localType, requiredBytes)
	}
	if kind == gcSharedStubNone {
		f.gcHandleResolutions++
	}
	f.stats.addGCHandleResolution()
	if retain || !gcResolveReuseEnabled || !hasLocal {
		return obj, done
	}
	cacheReg := f.gcResolvedRegister()
	if cacheReg == regNone {
		if spillCache {
			f.cacheGCResolvedObjectInSpill(local, localType, requiredBytes, obj, previousFloor)
			done()
			f.stats.peep("gc-resolve-spill-cache")
			return obj, func() {}
		}
		return obj, done
	}
	f.a.MovReg64(cacheReg, obj)
	done()
	f.pinned = f.pinned.add(cacheReg)
	f.gcResolved = gcResolvedObject{valid: true, local: local, typeIndex: localType, requiredBytes: requiredBytes, reg: cacheReg}
	return cacheReg, func() {}
}

func (f *fn) emitSharedCheckedGCObject(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind) (obj Reg, done func()) {
	obj = f.emitSharedCheckedGCObjectPinnedTrap(object, localType, requiredBytes, kind, trapNullReference)
	return obj, func() { f.pinned = f.pinned.remove(RAX) }
}

func (f *fn) emitSharedCheckedGCObjectPinned(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind) Reg {
	return f.emitSharedCheckedGCObjectPinnedTrap(object, localType, requiredBytes, kind, trapNullReference)
}

func (f *fn) emitSharedCheckedGCObjectPinnedTrap(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind, nullTrap uint32) Reg {
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	f.a.MovImm32(RDX, int32(localType))
	f.a.MovImm32(RCX, int32(requiredBytes))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.relocs = append(f.relocs, f.newGCStubCallReloc(site, kind))
	f.stats.call("gcnative-leaf")
	f.stats.peep("gc-shared-resolve-call")

	f.a.TestSelf(RDX, false)
	success := f.a.JccPlaceholder(condE)
	if nullTrap != trapCastFailure {
		f.a.AluRI(cmpDigit, RDX, int32(trapNullReference), false)
		f.trapIf(condE, nullTrap)
	}
	f.trapAlways(trapCastFailure)
	f.a.PatchRel32(success, f.a.Len())
	f.pinned = f.pinned.add(RAX)
	return RAX
}

// emitCheckedGCObject resolves one compact object handle through the stable
// versioned collector view and proves exact canonical type plus object bounds.
// The caller must have raised spillFloor so consumed operand slots cannot be
// reused. Returned obj is pinned scratch and must be released with done.
func (f *fn) emitCheckedGCObject(object *elem, localType, requiredBytes uint32) (obj Reg, done func()) {
	ref := f.materialize(object)
	f.pinned = f.pinned.add(ref)
	f.a.TestSelf(ref, true)
	f.trapIf(condE, trapNullReference)

	view := f.allocReg(maskOf(ref))
	f.pinned = f.pinned.add(view)
	tmp := f.allocReg(maskOf(ref, view))
	f.pinned = f.pinned.add(tmp)

	// Reject foreign 64-bit anyref words, i31 immediates, and malformed handles.
	f.a.MovReg64(tmp, ref)
	f.a.ShiftImm(5, tmp, 32, true)
	f.a.TestSelf(tmp, true)
	f.trapIf(condNE, trapCastFailure)
	f.a.MovRegReg32(tmp, ref)
	f.a.AluRI(4, tmp, 1, false)
	f.a.TestSelf(tmp, false)
	f.trapIf(condNE, trapCastFailure)

	// Instantiation has already proved the immutable instance/collector ABI and
	// exact module-local type-map shape. Reload only the immutable map pointer and
	// the mutable collector view; semantic handle/object checks remain below.
	f.a.Load64(view, RBX, -int32(abi.GCNativeViewPtrOffset))
	f.a.Load64(tmp, view, gc.NativeInstanceViewLocalTypesOffset)
	if uint64(localType)*4 > math.MaxInt32 {
		panic("amd64: native GC local type table displacement overflow")
	}
	f.a.Load32(tmp, tmp, int32(localType*4))

	oldFloor := f.spillFloor
	domainSlot := f.allocSpillSlots(2)
	f.spillFloor = domainSlot + 2
	f.a.StoreRsp32(f.spillOff(domainSlot), tmp)

	f.a.Load64(view, view, gc.NativeInstanceViewCollectorOffset)

	f.a.ShiftImm(5, ref, 1, false) // compact handle index
	// cmp ref,[view+HandleCount]; h >= count is invalid.
	f.a.AluRM(cmpRMcode, ref, view, gc.NativeViewHandleCountOffset, false)
	f.trapIf(condAE, trapCastFailure)
	f.a.Load64(tmp, view, gc.NativeViewHandlesOffset)
	f.a.ShiftImm(4, ref, 4, true)
	f.a.Add64(tmp, ref) // tmp = handle entry

	// Class and remembered bits are independent of the space byte.
	f.a.LoadIdx(ref, tmp, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	f.a.TestSelf(ref, false)
	f.trapIf(condE, trapCastFailure)
	f.a.AluRI(cmpDigit, ref, gc.NativeSpaceCount-1, false)
	f.trapIf(condA, trapCastFailure)
	f.a.ImulRI(ref, gc.NativeViewSpaceStride, true)
	f.a.LeaDisp(view, view, gc.NativeViewSpacesOffset)
	f.a.Add64(view, ref) // view = selected NativeSpaceView
	f.a.Load64(ref, view, gc.NativeSpaceBaseOffset)
	f.a.StoreRsp64(f.spillOff(domainSlot+1), ref) // stable heap base
	f.a.Load32(view, view, gc.NativeSpaceBytesOffset)

	// Validate entry range against the selected heap and against this access.
	f.a.Load32(ref, tmp, gc.NativeHandleOffsetOffset)
	f.a.Cmp32(ref, view)
	f.trapIf(condA, trapCastFailure)
	f.a.Sub32(view, ref) // bytes remaining from object offset
	f.a.Load32(ref, tmp, gc.NativeHandleSizeOffset)
	f.a.Cmp32(ref, view)
	f.trapIf(condA, trapCastFailure)
	f.a.AluRI(cmpDigit, ref, int32(requiredBytes), false)
	f.trapIf(condB, trapCastFailure)

	f.a.Load64(view, RSP, f.spillOff(domainSlot+1))
	f.a.Load32(tmp, tmp, gc.NativeHandleOffsetOffset)
	f.a.Add64(view, tmp) // view = object header
	f.a.Load32(ref, view, 0)
	f.a.LoadRsp32(tmp, f.spillOff(domainSlot))
	f.a.Cmp32(ref, tmp)
	f.trapIf(condNE, trapCastFailure)

	f.pinned = f.pinned.remove(ref)
	f.release(ref)
	f.pinned = f.pinned.remove(tmp)
	// tmp is scratch, not an occupied value.
	f.spillFloor = oldFloor
	return view, func() {
		f.pinned = f.pinned.remove(view)
	}
}

func (f *fn) emitNativeFinalCastArrayLen(typeIndex uint32, nullable bool) error {
	f.flush()
	object := f.popValue()
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	f.a.MovImm32(RDX, int32(typeIndex))
	if nullable {
		f.a.MovImm32(RCX, 1)
	} else {
		f.a.MovImm32(RCX, 0)
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcArrayLenStubSites = append(f.sc.gcArrayLenStubSites, site)
	f.stats.call("gcnative")
	f.pushReg(RAX, mtI32)
	return nil
}

func (f *fn) emitNativeDefinedCast(typeIndex uint32, nullable, exact, trustStored bool) error {
	top := f.s.back()
	trusted := gcSharedStubsEnabled && trustStored && f.opt(optValueFacts) && top != nil && top.isValue() && top.st.valueFacts().has(factGCStoredRef)
	f.flush()
	object := f.popValue()
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	f.a.MovImm32(RDX, int32(typeIndex))
	if trusted {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if gcInlineCastsEnabled {
			emitGCTrustedFinalCastBody(f.a, false)
			f.stats.peep("gc-inline-trusted-cast")
		} else {
			site := f.a.CallRel32()
			f.relocs = append(f.relocs, f.newGCStubCallReloc(site, gcSharedStubTrustedFinalCast))
			f.stats.call("gcnative-leaf")
		}
		f.stats.peep("gc-trusted-stored-cast")
		f.a.TestSelf(RDX, false)
		f.sc.gcTrustedCastFailSites = append(f.sc.gcTrustedCastFailSites, f.a.JccPlaceholder(condNE))
		result := f.pushReg(RAX, mtI64)
		result.st.setValueFacts(factGCStoredRef)
		f.setStackGCRoot(result, true)
		return nil
	}
	if nullable {
		f.a.MovImm32(RCX, 1)
	} else {
		f.a.MovImm32(RCX, 0)
	}
	noProperSubtype := exact
	if target, ok := f.stagedGCType(typeIndex); ok && target.Final {
		noProperSubtype = true
		if !exact {
			f.stats.peep("gc-final-defined-cast-exact")
		}
	}
	if noProperSubtype {
		f.a.MovImm32(RSI, 1)
	} else {
		f.a.MovImm32(RSI, 0)
	}
	mode := gcDefinedCheckOpen
	if noProperSubtype {
		mode = gcDefinedCheckExact
	}
	if gcSharedStubsEnabled {
		if regallocCheckEnabled {
			f.checkCallClobber()
		}
		if gcInlineCastsEnabled {
			emitGCDefinedCastBody(f.a, false, f.inlineGCCastPreserveMask(), mode, f.definedStaticTarget(typeIndex))
			f.stats.peep("gc-inline-defined-cast")
		} else {
			site := f.a.CallRel32()
			f.relocs = append(f.relocs, f.newGCStubCallReloc(site, gcSharedStubDefinedCast))
			f.stats.call("gcnative-leaf")
			f.stats.peep("gc-shared-defined-cast")
		}
		f.a.TestSelf(RDX, false)
		f.sc.gcTrustedCastFailSites = append(f.sc.gcTrustedCastFailSites, f.a.JccPlaceholder(condNE))
		result := f.pushReg(RAX, mtI64)
		f.setStackGCRoot(result, true)
		return nil
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcFinalCastStubSites = append(f.sc.gcFinalCastStubSites, site)
	f.stats.call("gcnative")
	result := f.pushReg(RAX, mtI64)
	f.setStackGCRoot(result, true)
	return nil
}

func (f *fn) emitNativeDefinedTest(typeIndex uint32, nullable bool) error {
	f.flush()
	object := f.popValue()
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	f.a.MovImm32(RDX, int32(typeIndex))
	if nullable {
		f.a.MovImm32(RCX, 1)
	} else {
		f.a.MovImm32(RCX, 0)
	}
	final := false
	if target, ok := f.stagedGCType(typeIndex); ok {
		final = target.Final
	}
	if final {
		f.a.MovImm32(RSI, 1)
	} else {
		f.a.MovImm32(RSI, 0)
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	if gcSharedStubsEnabled && gcInlineCastsEnabled {
		mode := gcDefinedCheckOpen
		if final {
			mode = gcDefinedCheckExact
		}
		f.emitNativeDefinedTypeCheck(true, false, mode, f.definedStaticTarget(typeIndex))
		f.stats.peep("gc-inline-defined-test")
	} else {
		site := f.a.CallRel32()
		f.sc.gcDefinedTestStubSites = append(f.sc.gcDefinedTestStubSites, site)
		f.stats.call("gcnative")
	}
	f.pushReg(RAX, mtI32)
	return nil
}

func (f *fn) emitNativeFinalCastStructFieldAddress(typeIndex, required uint32, nullable bool) error {
	f.flush()
	object := f.popValue()
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	if required > math.MaxInt32 {
		return fmt.Errorf("amd64: final struct field extent %d exceeds native immediate", required)
	}
	f.a.MovImm32(RDX, int32(typeIndex))
	f.a.MovImm32(RCX, int32(required))
	if nullable {
		f.a.MovImm32(RSI, 1)
	} else {
		f.a.MovImm32(RSI, 0)
	}
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcStructRefGetStubSites = append(f.sc.gcStructRefGetStubSites, site)
	f.stats.call("gcnative")
	return nil
}

// A final cast/get can retain the same transient raw-address certificate as an
// ordinary direct struct.get. The certificate is valid only for an unchanged
// source local, one final type, and the checked byte extent. Calls, allocation,
// control flow, and writes to the source local invalidate it centrally.
func (f *fn) emitNativeFinalCastStructResolvedFieldAddress(typeIndex, fieldOffset, fieldBytes uint32, nullable, cache bool) (Reg, error) {
	required64 := uint64(gc.PayloadOffset) + uint64(fieldOffset) + uint64(fieldBytes)
	if required64 > math.MaxInt32 {
		return regNone, fmt.Errorf("amd64: final struct field extent %d exceeds native immediate", required64)
	}
	required := uint32(required64)
	// Check this read's extent. A later wider read must perform its check at
	// its own source operation, after any intervening guard or trap.

	local, hasLocal := gcLocalProvenance(f.s.back())
	if gcResolveReuseEnabled && hasLocal && f.gcResolved.valid && !f.gcResolved.spill &&
		f.gcResolved.local == local && f.gcResolved.typeIndex == typeIndex && required <= f.gcResolved.requiredBytes {
		f.dropValue()
		f.stats.addGCHandleResolutionReuse()
		f.stats.peep("gc-final-cast-resolve-reuse")
		return f.gcResolved.reg, nil
	}

	f.invalidateGCResolvedObject()
	if err := f.emitNativeFinalCastStructFieldAddress(typeIndex, required, nullable); err != nil {
		return regNone, err
	}
	if !cache || !gcResolveReuseEnabled || !hasLocal {
		return RAX, nil
	}
	cacheReg := f.gcResolvedRegister()
	if cacheReg == regNone {
		return RAX, nil
	}
	f.a.MovReg64(cacheReg, RAX)
	f.pinned = f.pinned.add(cacheReg)
	f.gcResolved = gcResolvedObject{valid: true, local: local, typeIndex: typeIndex, requiredBytes: required, reg: cacheReg}
	f.stats.peep("gc-final-cast-resolve-cache")
	return cacheReg, nil
}

func (f *fn) emitNativeFinalCastStructRefGet(typeIndex, fieldOffset uint32, nullable, cache bool) error {
	obj, err := f.emitNativeFinalCastStructResolvedFieldAddress(typeIndex, fieldOffset, 4, nullable, cache)
	if err != nil {
		return err
	}
	resultReg := obj
	if obj != RAX {
		resultReg = f.allocReg(maskOf(obj))
	}
	f.a.Load32(resultReg, obj, int32(gc.PayloadOffset+fieldOffset))
	result := f.pushReg(resultReg, mtI64)
	result.st.setValueFacts(factGCStoredRef)
	f.setStackGCRoot(result, true)
	return nil
}

func (f *fn) emitNativeFinalCastStructScalarGet(typeIndex, fieldOffset uint32, scalar directGCScalar, signed, nullable, cache bool) error {
	obj, err := f.emitNativeFinalCastStructResolvedFieldAddress(typeIndex, fieldOffset, uint32(scalar.size), nullable, cache)
	if err != nil {
		return err
	}
	disp := int32(gc.PayloadOffset + fieldOffset)
	switch {
	case scalar.typ == mtV128:
		x := f.allocFReg(0)
		f.mov128LoadDisp(x, obj, disp)
		f.pushVReg(x)
	case scalar.typ.isFloat():
		x := f.allocFReg(0)
		f.a.FLoadDisp(x, obj, disp, scalar.typ == mtF64)
		f.pushFReg(x, scalar.typ)
	default:
		result := obj
		if obj != RAX {
			result = f.allocReg(maskOf(obj))
		}
		f.a.LoadIdx(result, obj, RSP, disp, scalar.size, signed, scalar.typ == mtI64)
		f.pushReg(result, scalar.typ)
	}
	return nil
}

// emitNativeOpenCastStructScalarGet resolves one dynamic cast to an open
// struct and immediately reads an inherited scalar field. The shared subtype
// resolver proves the canonical relation, complete object extent, and stable
// field layout before it returns the short-lived raw object address.
func (f *fn) emitNativeOpenCastStructScalarGet(typeIndex, fieldOffset uint32, scalar directGCScalar, signed, nullable, cache bool) error {
	required := uint64(gc.PayloadOffset) + uint64(fieldOffset) + uint64(scalar.size)
	if required > math.MaxInt32 {
		return fmt.Errorf("amd64: open struct field extent %d exceeds native immediate", required)
	}
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if layout.ObjectSize > math.MaxInt32 {
			return fmt.Errorf("amd64: open struct extent %d exceeds native immediate", layout.ObjectSize)
		}
		if layout.ObjectSize > uint32(required) {
			required = uint64(layout.ObjectSize)
		}
	} else if st, ok := f.stagedStructType(typeIndex); ok {
		for i := range st.Comp.Fields {
			field, _, found := f.gcStructFieldLayout(typeIndex, uint32(i))
			if !found {
				break
			}
			end := uint64(gc.PayloadOffset) + uint64(field.Offset) + uint64(field.Size)
			if end > math.MaxInt32 {
				return fmt.Errorf("amd64: open struct extent %d exceeds native immediate", end)
			}
			if end > required {
				required = end
			}
		}
	}
	local, hasLocal := gcLocalProvenance(f.s.back())
	if gcResolveReuseEnabled && hasLocal && f.gcResolved.valid &&
		f.gcResolved.local == local && f.gcResolved.typeIndex == typeIndex && uint32(required) <= f.gcResolved.requiredBytes {
		f.dropValue()
		f.stats.addGCHandleResolutionReuse()
		f.stats.peep("gc-open-cast-resolve-reuse")
		obj, done := f.materializeGCResolvedObject()
		err := f.emitOpenCastStructScalarLoad(obj, fieldOffset, scalar, signed)
		done()
		if !cache {
			f.invalidateGCResolvedObject()
		}
		return err
	}
	f.invalidateGCResolvedObject()
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	object := f.popValue()
	nullTrap := uint32(trapCastFailure)
	if nullable {
		nullTrap = trapNullReference
	}
	obj := f.emitSharedCheckedGCObjectPinnedTrap(object, typeIndex, uint32(required), gcSharedStubResolveSubtypeObject, nullTrap)
	done := func() { f.pinned = f.pinned.remove(RAX) }
	if cache && gcResolveReuseEnabled && hasLocal {
		if cacheReg := f.gcResolvedRegister(); cacheReg != regNone {
			f.a.MovReg64(cacheReg, obj)
			done()
			f.pinned = f.pinned.add(cacheReg)
			f.gcResolved = gcResolvedObject{valid: true, local: local, typeIndex: typeIndex, requiredBytes: uint32(required), reg: cacheReg}
			f.stats.peep("gc-open-cast-resolve-cache")
			obj = cacheReg
			done = func() {}
		} else {
			f.cacheGCResolvedObjectInSpill(local, typeIndex, uint32(required), obj, oldFloor)
			done()
			f.stats.peep("gc-open-cast-resolve-spill-cache")
			done = func() {}
		}
	}
	err := f.emitOpenCastStructScalarLoad(obj, fieldOffset, scalar, signed)
	done()
	if !f.gcResolved.valid || !f.gcResolved.spill {
		f.spillFloor = oldFloor
	}
	return err
}

func (f *fn) emitOpenCastStructScalarLoad(obj Reg, fieldOffset uint32, scalar directGCScalar, signed bool) error {
	disp := int32(gc.PayloadOffset + fieldOffset)
	switch {
	case scalar.typ == mtV128:
		x := f.allocFReg(0)
		f.mov128LoadDisp(x, obj, disp)
		f.pushVReg(x)
	case scalar.typ.isFloat():
		x := f.allocFReg(0)
		f.a.FLoadDisp(x, obj, disp, scalar.typ == mtF64)
		f.pushFReg(x, scalar.typ)
	default:
		result := f.allocReg(maskOf(obj))
		f.a.LoadIdx(result, obj, RSP, disp, scalar.size, signed, scalar.typ == mtI64)
		f.pushReg(result, scalar.typ)
	}
	return nil
}

func (f *fn) emitNativeBarrierSafeStructRefSet(typeIndex, fieldIndex, fieldOffset uint32, valueType wasm.ValType) error {
	var inlineLocals [16]locState
	savedLocals := inlineLocals[:]
	if len(f.pinnedLocals) > len(inlineLocals) {
		// Integer and floating-point pins share this snapshot. Their combined
		// count can exceed either register bank; use the existing frame-state
		// pool for wide functions while keeping small snapshots on the stack.
		pooledLocals := f.newLocStateBuf()
		savedLocals = pooledLocals
		defer f.freeLocStateBuf(pooledLocals)
	}
	for i, local := range f.pinnedLocals {
		savedLocals[i] = f.locals[local].state
	}
	f.flush()
	value := f.s.back()
	object := f.s.prev(value)
	if value == f.s.head || object == f.s.head || !value.isValue() || !object.isValue() || value.st.kind != stSlot || object.st.kind != stSlot {
		return fmt.Errorf("amd64: native nursery struct reference store lost canonical operands")
	}
	f.a.Load64(RAX, RSP, f.spillOff(object.st.slotIndex()))
	f.a.Load64(RSI, RSP, f.spillOff(value.st.slotIndex()))
	required := uint64(gc.PayloadOffset) + uint64(fieldOffset) + 4
	if required > math.MaxInt32 {
		return fmt.Errorf("amd64: final struct reference store extent %d exceeds native immediate", required)
	}
	f.a.MovImm32(RDX, int32(typeIndex))
	f.a.MovImm32(RCX, int32(required))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcStructRefSetStubSites = append(f.sc.gcStructRefSetStubSites, site)
	f.stats.call("gcnative")
	f.a.TestSelf(RAX, false)
	fallback := f.a.JccPlaceholder(condE)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(fallback, f.a.Len())
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
	objectType := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
	err := f.callGCStructHelper(gcStructSet, []wasm.ValType{objectType, valueType, wasm.I32, wasm.I32}, nil)
	f.reloadConditionalGCPinnedLocals(savedLocals[:len(f.pinnedLocals)])
	f.a.PatchRel32(done, f.a.Len())
	return err
}

func (f *fn) emitNativeCardSafeArrayRefSet(typeIndex uint32, valueType wasm.ValType) error {
	var inlineLocals [16]locState
	savedLocals := inlineLocals[:]
	if len(f.pinnedLocals) > len(inlineLocals) {
		// Integer and floating-point pins share this snapshot. Their combined
		// count can exceed either register bank; use the existing frame-state
		// pool for wide functions while keeping small snapshots on the stack.
		pooledLocals := f.newLocStateBuf()
		savedLocals = pooledLocals
		defer f.freeLocStateBuf(pooledLocals)
	}
	for i, local := range f.pinnedLocals {
		savedLocals[i] = f.locals[local].state
	}
	f.flush()
	value := f.s.back()
	index := f.s.prev(value)
	object := f.s.prev(index)
	if value == f.s.head || index == f.s.head || object == f.s.head || !value.isValue() || !index.isValue() || !object.isValue() || value.st.kind != stSlot || index.st.kind != stSlot || object.st.kind != stSlot {
		return fmt.Errorf("amd64: native nursery array reference store lost canonical operands")
	}
	f.a.Load64(RAX, RSP, f.spillOff(object.st.slotIndex()))
	f.a.Load64(RCX, RSP, f.spillOff(index.st.slotIndex()))
	f.a.Load64(RSI, RSP, f.spillOff(value.st.slotIndex()))
	f.a.MovImm32(RDX, int32(typeIndex))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcArrayRefSetStubSites = append(f.sc.gcArrayRefSetStubSites, site)
	f.stats.call("gcnative")
	f.a.TestSelf(RAX, false)
	fallback := f.a.JccPlaceholder(condE)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(fallback, f.a.Len())
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	objectType := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
	err := f.callGCStructHelper(gcArraySet, []wasm.ValType{objectType, wasm.I32, valueType, wasm.I32}, nil)
	f.reloadConditionalGCPinnedLocals(savedLocals[:len(f.pinnedLocals)])
	f.a.PatchRel32(done, f.a.Len())
	return err
}

// reloadConditionalGCPinnedLocals emits only on the cold helper fallback. The
// fast native edge preserved the registers but skipped the helper's spill code;
// restoring the pre-branch state makes both edges agree without hot-path stores.
func (f *fn) reloadConditionalGCPinnedLocals(saved []locState) {
	for i, local := range f.pinnedLocals {
		state := saved[i]
		if state == lsReg || state == lsStackReg {
			f.loadLocalReg(local, f.locals[local].reg, f.locals[local].isFloat)
		}
		f.locals[local].state = state
	}
}

func (f *fn) emitNativeFinalArrayRefGet(typeIndex uint32) error {
	f.flush()
	indexValue := f.popValue()
	object := f.popValue()
	ref := f.materialize(object)
	if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	f.release(ref)
	f.pinned = f.pinned.add(RAX)
	index := f.materialize(indexValue)
	if index != RCX {
		f.a.MovReg64(RCX, index)
	}
	f.release(index)
	f.pinned = f.pinned.remove(RAX)
	f.a.MovImm32(RDX, int32(typeIndex))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.sc.gcArrayRefGetSites = append(f.sc.gcArrayRefGetSites, site)
	f.stats.call("gcnative")
	result := f.pushReg(RAX, mtI64)
	f.setStackGCRoot(result, true)
	return nil
}

func (f *fn) emitNativeGCStubs() {
	if diagnosticsEnabled {
		before := f.a.Len()
		defer func() {
			n := f.a.Len() - before
			f.stats.addGCSharedStubBytes(n)
			f.stats.addGCHandleResolutionBytes(n)
		}()
	}
	for i, sites := range f.sc.gcCastArrayGetSites {
		if len(sites) == 0 {
			continue
		}
		entry := f.a.Len()
		f.emitNativeFinalCastArrayGetStub(1 << i)
		for _, site := range sites {
			f.a.PatchRel32(site, entry)
		}
	}
	for i, sites := range f.sc.gcTrustedCastGetSites {
		if len(sites) == 0 {
			continue
		}
		entry := f.a.Len()
		f.emitNativeTrustedFinalCastArrayGetStub(1 << i)
		for _, site := range sites {
			f.a.PatchRel32(site, entry)
		}
	}

	if len(f.sc.gcArrayAllocStubSites) != 0 {
		type arrayStubKey struct {
			typeIndex uint32
			count     uint32
			mode      gcArrayAllocMode
			dynamic   bool
			large     bool
		}
		stubs := make(map[arrayStubKey]int)
		for _, site := range f.sc.gcArrayAllocStubSites {
			key := arrayStubKey{typeIndex: site.typeIndex, count: site.count, mode: site.mode, dynamic: site.dynamic, large: site.large}
			stub, found := stubs[key]
			if !found {
				stub = f.a.Len()
				f.emitNativeArrayAllocStub(site)
				stubs[key] = stub
			}
			f.a.PatchRel32(site.site, stub)
		}
	}
	if len(f.sc.gcStructAllocStubSites) != 0 {
		type structStub struct {
			offset  int
			live    bool
			emitted bool
		}
		stubs := make(map[uint32]structStub)
		for _, site := range f.sc.gcStructAllocStubSites {
			stub := stubs[site.typeIndex]
			stub.live = stub.live || !site.dead
			stubs[site.typeIndex] = stub
		}
		for _, site := range f.sc.gcStructAllocStubSites {
			stub := stubs[site.typeIndex]
			if !stub.emitted {
				stub.offset = f.a.Len()
				f.emitNativeStructAllocStub(site.typeIndex, site.dead && !stub.live, false)
				stub.emitted = true
				stubs[site.typeIndex] = stub
			}
			f.a.PatchRel32(site.site, stub.offset)
		}
	}
	if len(f.sc.gcArrayLenStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeFinalCastArrayLenStub()
		for _, site := range f.sc.gcArrayLenStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
	if len(f.sc.gcFinalCastStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeDefinedCastStub()
		for _, site := range f.sc.gcFinalCastStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
	f.emitModuleGCTrustedFinalCastFailureStub()
	if len(f.sc.gcDefinedTestStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeDefinedTestStub()
		for _, site := range f.sc.gcDefinedTestStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
	if len(f.sc.gcArrayRefGetSites) != 0 {
		stub := f.a.Len()
		f.emitNativeFinalArrayRefGetStub()
		for _, site := range f.sc.gcArrayRefGetSites {
			f.a.PatchRel32(site, stub)
		}
	}
	if len(f.sc.gcStructRefGetStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeFinalCastStructRefResolverStub()
		for _, site := range f.sc.gcStructRefGetStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
	if len(f.sc.gcStructRefSetStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeBarrierSafeStructRefSetStub()
		for _, site := range f.sc.gcStructRefSetStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
	if len(f.sc.gcArrayRefSetStubSites) != 0 {
		stub := f.a.Len()
		f.emitNativeCardSafeArrayRefSetStub()
		for _, site := range f.sc.gcArrayRefSetStubSites {
			f.a.PatchRel32(site, stub)
		}
	}
}

func (f *fn) emitModuleGCTrustedFinalCastFailureStub() {
	sites := f.sc.gcTrustedCastFailSites
	if len(sites) == 0 {
		return
	}
	failure := f.a.Len()
	f.trapAlwaysUnknownPC(trapCastFailure)
	for _, site := range sites {
		f.a.PatchRel32(site, failure)
	}
}

// emitNativeArrayAllocStub consumes one generic native allocation reservation.
// Dynamic size arithmetic is widened by an explicit pre-shift bound, all
// reference initializers are validated before publication, and the complete
// payload is initialized before the handle's space byte becomes visible.
func (f *fn) emitNativeArrayAllocStub(site gcArrayAllocStubSite) {
	layout, ok := nativeGCArrayLayout(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc), f.m, site.typeIndex)
	if site.mode == gcArrayNativeDefault {
		layout, ok = nativeGCDefaultArrayLayout(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc), f.m, site.typeIndex)
	}
	if !ok || site.mode == gcArrayNativeNone {
		panic("amd64: invalid native array allocation layout")
	}
	dynamicLarge := site.dynamic && site.mode == gcArrayNativeDefault
	a := f.a
	controlReg, countReg, sizeReg := R12, R13, R14
	callee := [...]Reg{R12, R13, R14, R15}
	savedCallee := callee[:]
	if nativeGCArrayScratchEnabled && site.mode == gcArrayNativeUniform && layout.pointerFree && layout.elemSize == 4 && site.count == 16 {
		// This initializer uses SSE stores and needs no scalar payload loop or
		// reference validation. Its control frame, count, and size can stay in
		// caller-saved scratch registers throughout the allocation attempt.
		controlReg, countReg, sizeReg = RDI, RDX, RCX
		savedCallee = callee[3:]
	}
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	a.Push(R8)
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	for _, reg := range savedCallee {
		a.Push(reg)
	}
	a.MovReg64(controlReg, R8) // synchronous control frame
	fallback := make([]int, 0, 32+int(site.count))
	addFallback := func(branch int) { fallback = append(fallback, branch) }

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)

	emitSize := func() {
		if site.dynamic {
			countOffset := int32(hcArgs)
			if site.mode == gcArrayNativeUniform {
				countOffset += int32(layout.valueSlots * 8)
			}
			a.Load32(countReg, controlReg, countOffset)
		} else {
			a.MovImm32(countReg, int32(site.count))
		}
		maxLength := uint32((uint64(math.MaxUint32) - uint64(gc.PayloadOffset) - 7) / uint64(layout.elemSize))
		a.AluRI(cmpDigit, countReg, int32(maxLength), false)
		addFallback(a.JccPlaceholder(condA))
		a.MovRegReg32(sizeReg, countReg)
		switch layout.elemSize {
		case 2:
			a.ShiftImm(4, sizeReg, 1, false)
		case 4:
			a.ShiftImm(4, sizeReg, 2, false)
		case 8:
			a.ShiftImm(4, sizeReg, 3, false)
		case 16:
			a.ShiftImm(4, sizeReg, 4, false)
		}
		a.AluRI(0, sizeReg, int32(gc.PayloadOffset+7), false)
		a.AluRI(4, sizeReg, -8, false)
		a.Load32(RAX, R8, gc.NativeViewNurseryObjectMaxBytesOffset)
		a.TestSelf(RAX, false)
		addFallback(a.JccPlaceholder(condE))
	}
	if site.dynamic {
		emitSize()
		if !dynamicLarge {
			a.AluRI(cmpDigit, sizeReg, int32(gc.NativeArrayAllocMaxBytes), false)
			addFallback(a.JccPlaceholder(condA))
		}
	}

	stateOffset := int32(gc.NativeViewStructAllocStateOffset)
	epochOffset := int32(gc.NativeViewStructAllocEpochOffset)
	handleCapacity := int32(gc.NativeStructAllocHandleCapacity)
	if site.large {
		stateOffset = gc.NativeViewLargeArrayAllocStateOffset
		epochOffset = gc.NativeViewLargeArrayAllocEpochOffset
		handleCapacity = 1
	}
	if dynamicLarge {
		a.AluRI(cmpDigit, sizeReg, int32(gc.NativeArrayAllocMaxBytes), false)
		smallState := a.JccPlaceholder(condBE)
		a.AluRI(cmpDigit, sizeReg, int32(gc.NativeLargeArrayAllocMaxBytes), false)
		addFallback(a.JccPlaceholder(condA))
		a.Load64(R10, R8, gc.NativeViewLargeArrayAllocStateOffset)
		a.Load64(RAX, R8, gc.NativeViewLargeArrayAllocEpochOffset)
		a.MovImm32(RDI, 1)
		stateReady := a.JmpPlaceholder()
		a.PatchRel32(smallState, a.Len())
		a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
		a.Load64(RAX, R8, gc.NativeViewStructAllocEpochOffset)
		a.MovImm32(RDI, int32(gc.NativeStructAllocHandleCapacity))
		a.PatchRel32(stateReady, a.Len())
	} else {
		a.Load64(R10, R8, stateOffset)
		a.Load64(RAX, R8, epochOffset)
	}
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))
	a.TestSelf(RAX, true)
	addFallback(a.JccPlaceholder(condE))
	a.Load32(RDX, RAX, 0)
	a.Load32(RAX, R10, gc.NativeStructAllocEpochOffset)
	a.Cmp32(RAX, RDX)
	addFallback(a.JccPlaceholder(condNE))
	a.Load32(RCX, R10, gc.NativeStructAllocCursorOffset)
	a.Load32(RAX, R10, gc.NativeStructAllocCountOffset)
	if dynamicLarge {
		a.Cmp32(RAX, RDI)
	} else {
		a.AluRI(cmpDigit, RAX, handleCapacity, false)
	}
	addFallback(a.JccPlaceholder(condA))
	a.Cmp32(RCX, RAX)
	addFallback(a.JccPlaceholder(condAE))
	a.Load32(RSI, R10, gc.NativeStructAllocHandleBaseOffset)
	a.TestSelf(RSI, false)
	nonContiguousHandle := a.JccPlaceholder(condE)
	a.LeaScaledW(RSI, RSI, RCX, 0, 0, false)
	handleReady := a.JmpPlaceholder()
	a.PatchRel32(nonContiguousHandle, a.Len())
	a.LeaScaled(RAX, R10, RCX, 2, gc.NativeStructAllocHandlesOffset)
	a.Load32(RSI, RAX, 0)
	a.PatchRel32(handleReady, a.Len())
	a.TestSelf(RSI, false)
	addFallback(a.JccPlaceholder(condE))
	a.MovRegReg32(RAX, RSI)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)
	a.Load32(RAX, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 16, false)
	a.AluRI(4, RAX, 0xff, false)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condNE))
	if !site.dynamic {
		emitSize()
	}

	objectAlign := layout.elemAlign
	if objectAlign < 8 {
		objectAlign = 8
	}
	alignCursor := func() {
		a.AluRI(0, R15, int32(objectAlign-1), false)
		a.AluRI(4, R15, -int32(objectAlign), false)
	}
	// Struct batches own free identities without a private array chunk. Reuse
	// those identities and the nursery bump instead of canceling the batch at
	// every struct/array transition. Large arrays keep their exact reservation.
	directReady := -1
	var useChunk []int
	if !site.large {
		if dynamicLarge {
			a.AluRI(cmpDigit, RDI, 1, false)
			useChunk = append(useChunk, a.JccPlaceholder(condE))
		}
		a.CmpImm32Mem(R10, gc.NativeStructAllocChunkEndOffset, 0)
		useChunk = append(useChunk, a.JccPlaceholder(condNE))
		a.Load32(RAX, R8, gc.NativeViewNurseryObjectMaxBytesOffset)
		a.Cmp32(sizeReg, RAX)
		addFallback(a.JccPlaceholder(condAE))
		a.Load64(RAX, R8, gc.NativeViewNurseryBumpOffset)
		a.TestSelf(RAX, true)
		addFallback(a.JccPlaceholder(condE))
		a.Load32(R15, RAX, 0)
		alignCursor()
		a.Load32(RAX, R8, gc.NativeViewNurseryAllocBytesOffset)
		directReady = a.JmpPlaceholder()
	}
	for _, branch := range useChunk {
		a.PatchRel32(branch, a.Len())
	}
	a.Load32(R15, R10, gc.NativeStructAllocChunkCursorOffset)
	alignCursor()
	a.Load32(RAX, R10, gc.NativeStructAllocChunkEndOffset)
	if directReady >= 0 {
		a.PatchRel32(directReady, a.Len())
	}
	a.Cmp32(R15, RAX)
	addFallback(a.JccPlaceholder(condA))
	a.Sub32(RAX, R15)
	a.Cmp32(RAX, sizeReg)
	addFallback(a.JccPlaceholder(condB))
	// A large reservation has one owning handle. Publishing a smaller extent
	// would strand its tail, since reclamation derives ownership from that handle.
	if dynamicLarge {
		a.AluRI(cmpDigit, RDI, 1, false)
		smallReservation := a.JccPlaceholder(condNE)
		a.MovRegReg32(RDX, sizeReg)
		a.AluRI(0, RDX, 15, false)
		a.AluRI(4, RDX, -16, false)
		a.Cmp32(RAX, RDX)
		addFallback(a.JccPlaceholder(condNE))
		a.PatchRel32(smallReservation, a.Len())
	} else if site.large {
		a.MovRegReg32(RDX, sizeReg)
		a.AluRI(0, RDX, 15, false)
		a.AluRI(4, RDX, -16, false)
		a.Cmp32(RAX, RDX)
		addFallback(a.JccPlaceholder(condNE))
	}
	largeState := site.large
	if dynamicLarge {
		a.MovImm32(RDX, int32(gc.NativeSpaceNursery))
		a.AluRI(cmpDigit, RDI, 1, false)
		smallState := a.JccPlaceholder(condNE)
		a.Load32(RDX, R10, gc.NativeStructAllocChunkBumpOffset)
		a.ShiftImm(5, RDX, 16, false)
		a.AluRI(4, RDX, 0xff, false)
		a.PatchRel32(smallState, a.Len())
	} else if largeState {
		a.Load32(RDX, R10, gc.NativeStructAllocChunkBumpOffset)
		a.ShiftImm(5, RDX, 16, false)
		a.AluRI(4, RDX, 0xff, false)
	}
	if dynamicLarge || largeState {
		a.AluRI(cmpDigit, RDX, int32(gc.NativeSpaceLarge), false)
		throughputBase := a.JccPlaceholder(condE)
		a.Load64(R11, R8, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceNursery*gc.NativeViewSpaceStride+gc.NativeSpaceBaseOffset))
		baseReady := a.JmpPlaceholder()
		a.PatchRel32(throughputBase, a.Len())
		a.Load64(R11, R8, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceLarge*gc.NativeViewSpaceStride+gc.NativeSpaceBaseOffset))
		a.PatchRel32(baseReady, a.Len())
	} else {
		a.Load64(R11, R8, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceNursery*gc.NativeViewSpaceStride+gc.NativeSpaceBaseOffset))
	}
	a.TestSelf(R11, true)
	addFallback(a.JccPlaceholder(condE))
	a.Add64(R11, R15)
	a.Load64(RAX, R8, gc.NativeViewAllocationCountOffset)
	a.TestSelf(RAX, true)
	addFallback(a.JccPlaceholder(condE))

	emitValidateRef := func(slot uint32) {
		a.Load64(RAX, controlReg, hcArgs+int32(slot*8))
		a.MovReg64(RDX, RAX)
		a.ShiftImm(5, RDX, 32, true)
		a.TestSelf(RDX, true)
		addFallback(a.JccPlaceholder(condNE))
		a.TestSelf(RAX, false)
		nullOK := -1
		if layout.nullable {
			nullOK = a.JccPlaceholder(condE)
		} else {
			addFallback(a.JccPlaceholder(condE))
		}
		a.MovRegReg32(RDX, RAX)
		a.AluRI(4, RDX, 1, false)
		a.TestSelf(RDX, false)
		i31OK := a.JccPlaceholder(condNE)
		a.ShiftImm(5, RAX, 1, false)
		a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
		addFallback(a.JccPlaceholder(condAE))
		a.Load64(R10, R8, gc.NativeViewHandlesOffset)
		a.ShiftImm(4, RAX, 4, true)
		a.Add64(R10, RAX)
		a.Load32(RAX, R10, gc.NativeHandleMetadataOffset)
		a.ShiftImm(5, RAX, 16, false)
		a.AluRI(4, RAX, 0xff, false)
		a.TestSelf(RAX, false)
		addFallback(a.JccPlaceholder(condE))
		a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceTiny), false)
		addFallback(a.JccPlaceholder(condA))
		valid := a.Len()
		if nullOK >= 0 {
			a.PatchRel32(nullOK, valid)
		}
		a.PatchRel32(i31OK, valid)
	}
	if layout.ref {
		switch site.mode {
		case gcArrayNativeUniform:
			emitValidateRef(0)
		case gcArrayNativeFixed:
			for i := uint32(0); i < site.count; i++ {
				emitValidateRef(i)
			}
		}
	}

	// Write header and payload before publishing the handle's nursery space.
	a.Load64(RAX, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(RAX, RAX, gc.NativeInstanceViewLocalTypesOffset)
	a.Load32(RAX, RAX, int32(site.typeIndex*4))
	a.Store32(R11, 0, RAX)
	a.Store32(R11, 4, sizeReg)
	a.Store32(R11, 8, countReg)
	flags := uint32(gc.FlagTypeFastValid | gc.FlagTypeArray | gc.FlagTypeFinal)
	if layout.pointerFree {
		flags |= gc.FlagPointerFree
	}
	if dynamicLarge || largeState {
		a.AluRI(cmpDigit, RDX, int32(gc.NativeSpaceLarge), false)
		largeFlags := a.JccPlaceholder(condE)
		a.StoreImm32Mem(R11, 12, int32(flags))
		flagsReady := a.JmpPlaceholder()
		a.PatchRel32(largeFlags, a.Len())
		a.StoreImm32Mem(R11, 12, int32(flags|gc.FlagLarge))
		a.PatchRel32(flagsReady, a.Len())
		if dynamicLarge {
			a.AluRI(cmpDigit, RDI, 1, false)
			smallMetadata := a.JccPlaceholder(condNE)
			a.Load32(countReg, R10, gc.NativeStructAllocChunkBumpOffset)
			metadataReady := a.JmpPlaceholder()
			a.PatchRel32(smallMetadata, a.Len())
			a.MovImm32(countReg, int32(gc.NativeSpaceNursery)<<16)
			a.PatchRel32(metadataReady, a.Len())
		} else {
			a.Load32(countReg, R10, gc.NativeStructAllocChunkBumpOffset)
		}
	} else {
		a.StoreImm32Mem(R11, 12, int32(flags))
	}

	switch site.mode {
	case gcArrayNativeDefault:
		a.MovReg64(RDI, R11)
		a.LeaDisp(RDI, RDI, int32(gc.PayloadOffset))
		a.MovRegReg32(RCX, sizeReg)
		a.AluRI(5, RCX, int32(gc.PayloadOffset), false)
		a.TestSelf(RCX, false)
		zeroDone := a.JccPlaceholder(condE)
		a.AluRI(cmpDigit, RCX, 256, false)
		largeZero := a.JccPlaceholder(condAE)
		a.ShiftImm(5, RCX, 3, false)
		a.XorSelf32(RAX)
		zeroLoop := a.Len()
		a.Store64(RDI, 0, RAX)
		a.LeaDisp(RDI, RDI, 8)
		a.AluRI(5, RCX, 1, false)
		a.PatchRel32(a.JccPlaceholder(condNE), zeroLoop)
		zeroJoin := a.JmpPlaceholder()
		a.PatchRel32(largeZero, a.Len())
		a.XorSelf32(RAX)
		a.RepStosb()
		a.PatchRel32(zeroJoin, a.Len())
		a.PatchRel32(zeroDone, a.Len())
	case gcArrayNativeUniform:
		if layout.elemSize == 4 && site.count == 16 {
			// The synchronous helper boundary has already homed every live
			// floating-point value, so XMM0 is available as scratch here.
			// Broadcast the uniform i32 initializer and initialize the exact
			// 64-byte payload with four SSE2 stores.
			a.FLoadDisp(0, controlReg, hcArgs, false)
			a.Pshufd(0, 0, 0)
			for offset := int32(0); offset < 64; offset += 16 {
				a.MovdquStoreDisp(R11, int32(gc.PayloadOffset)+offset, 0)
			}
			break
		}
		a.MovReg64(RDI, R11)
		a.LeaDisp(RDI, RDI, int32(gc.PayloadOffset))
		a.MovRegReg32(RCX, countReg)
		if layout.elemSize != 4 {
			a.XorSelf32(RDX)
		}
		a.TestSelf(RCX, false)
		done := a.JccPlaceholder(condE)
		loop := a.Len()
		if layout.elemSize == 16 {
			a.Load64(RAX, controlReg, hcArgs)
			a.Store64(RDI, 0, RAX)
			a.Load64(RAX, controlReg, hcArgs+8)
			a.Store64(RDI, 8, RAX)
		} else if layout.elemSize == 8 {
			a.Load64(RAX, controlReg, hcArgs)
			a.Store64(RDI, 0, RAX)
		} else if layout.elemSize == 4 {
			a.Load32(RAX, controlReg, hcArgs)
			a.Store32(RDI, 0, RAX)
		} else {
			a.Load32(RAX, controlReg, hcArgs)
			a.StoreIdx(RDI, RDX, RAX, 0, int(layout.elemSize))
		}
		a.LeaDisp(RDI, RDI, int32(layout.elemSize))
		a.AluRI(5, RCX, 1, false)
		a.PatchRel32(a.JccPlaceholder(condNE), loop)
		a.PatchRel32(done, a.Len())
	case gcArrayNativeFixed:
		a.XorSelf32(RDX)
		for i := uint32(0); i < site.count; i++ {
			src := hcArgs + int32(i*layout.valueSlots*8)
			dst := int32(gc.PayloadOffset + i*layout.elemSize)
			switch layout.elemSize {
			case 1, 2:
				a.Load32(RAX, controlReg, src)
				a.StoreIdx(R11, RDX, RAX, dst, int(layout.elemSize))
			case 4:
				a.Load32(RAX, controlReg, src)
				a.Store32(R11, dst, RAX)
			case 8:
				a.Load64(RAX, controlReg, src)
				a.Store64(R11, dst, RAX)
			case 16:
				a.Load64(RAX, controlReg, src)
				a.Store64(R11, dst, RAX)
				a.Load64(RAX, controlReg, src+8)
				a.Store64(R11, dst+8, RAX)
			}
		}
	}

	a.Store32(R9, gc.NativeHandleOffsetOffset, R15)
	a.Store32(R9, gc.NativeHandleSizeOffset, sizeReg)
	a.StoreImm32Mem(R9, gc.NativeHandleCardSlotOffset, 0)
	a.MovRegReg32(RAX, R15)
	a.AluRR(0x01, RAX, sizeReg, false)
	if site.mode != gcArrayNativeDefault {
		a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
	}
	if !site.large {
		a.CmpImm32Mem(R10, gc.NativeStructAllocChunkEndOffset, 0)
		chunk := a.JccPlaceholder(condNE)
		a.Load64(RDX, R8, gc.NativeViewNurseryBumpOffset)
		a.Store32(RDX, 0, RAX)
		done := a.JmpPlaceholder()
		a.PatchRel32(chunk, a.Len())
		a.Store32(R10, gc.NativeStructAllocChunkCursorOffset, RAX)
		a.PatchRel32(done, a.Len())
	} else {
		a.Store32(R10, gc.NativeStructAllocChunkCursorOffset, RAX)
	}
	if site.mode == gcArrayNativeDefault && (site.dynamic || site.large) {
		a.Store32(R9, gc.NativeHandleMetadataOffset, countReg)
	} else {
		a.StoreImm32Mem(R9, gc.NativeHandleMetadataOffset, int32(gc.NativeSpaceNursery)<<16)
	}
	a.Load32(RDX, R10, gc.NativeStructAllocCursorOffset)
	a.AluRI(0, RDX, 1, false)
	a.Store32(R10, gc.NativeStructAllocCursorOffset, RDX)
	// Chunk-free batches reconcile all publications from Cursor at cancellation.
	// Updating the statistic here as well would count arrays twice.
	a.CmpImm32Mem(R10, gc.NativeStructAllocChunkEndOffset, 0)
	deferredCount := a.JccPlaceholder(condE)
	a.Load64(R10, R8, gc.NativeViewAllocationCountOffset)
	a.Load64(RAX, R10, 0)
	a.AluRI(0, RAX, 1, true)
	a.Store64(R10, 0, RAX)
	a.PatchRel32(deferredCount, a.Len())
	a.MovRegReg32(RAX, RSI)
	a.ShiftImm(4, RAX, 1, false)
	a.Store64(controlReg, hcResults, RAX)
	done := a.JmpPlaceholder()

	fallbackAt := a.Len()
	for _, branch := range fallback {
		a.PatchRel32(branch, fallbackAt)
	}
	a.MovImm32(RAX, 0)
	a.PatchRel32(done, a.Len())
	a.TestSelf(RAX, false)
	for i := len(savedCallee) - 1; i >= 0; i-- {
		a.Pop(savedCallee[i])
	}
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Pop(R8)
	a.Ret()
}

// emitNativeStructAllocStub consumes one collector-reserved handle identity and
// advances the private nursery-chunk cursor only after every constructor reference
// has been validated. It writes the result directly to the synchronous control frame and
// returns nonzero in RAX on success; zero selects the ordinary rooted helper.
// Site-local emission falls through with those flags, while shared emission
// returns to the patched call site.
func (f *fn) emitNativeStructAllocStub(typeIndex uint32, dead, inline bool) {
	f.emitNativeStructAlloc(typeIndex, dead, inline, -1, -1)
}

// emitNativeStructAllocSlots reads constructor fields from canonical operand
// slots and writes the compact result over the first argument slot. The caller
// keeps those slots live until the fallback branch has marshaled them.
func (f *fn) emitNativeStructAllocSlots(typeIndex uint32, dead bool, argSlot, resultSlot int) {
	f.emitNativeStructAlloc(typeIndex, dead, true, argSlot, resultSlot)
}

func (f *fn) emitNativeStructAlloc(typeIndex uint32, dead, inline bool, argSlot, resultSlot int) {
	plan, ok := f.nativeGCStructAllocLayout(typeIndex)
	if !ok {
		panic("amd64: invalid native struct allocation layout")
	}
	fields, objectSize, objectAlign, pointerFree := plan.fields, plan.objectSize, plan.objectAlign, plan.pointerFree
	if dead {
		f.emitNativeDeadStructChargeStub(typeIndex, objectSize, objectAlign, inline, argSlot, resultSlot)
		return
	}
	st, ok := f.stagedStructType(typeIndex)
	if !ok || len(st.Comp.Fields) != len(fields) {
		panic("amd64: invalid native struct field types")
	}
	var typedTargets []uint32
	var typedFinal []bool
	for i, field := range st.Comp.Fields {
		storage := field.Storage()
		if storage.Val().Kind() != wasm.ValRef || storage.Val().Ref().Heap().Kind() != wasm.HeapTypeIndex {
			continue
		}
		if typedTargets == nil {
			typedTargets = make([]uint32, len(fields))
			typedFinal = make([]bool, len(fields))
		}
		target := storage.Val().Ref().Heap().Type().Index
		if storage.Val().Ref().Heap().Type().Rec {
			if layout, found := f.gcTypeLayout(typeIndex, wasm.CompStruct); found {
				target += layout.RecBase
			} else if base, _, found := nativeGCRecGroup(f.m, typeIndex); found {
				target += base
			} else {
				panic("amd64: native struct reference has no recursive group")
			}
		}
		typedTargets[i] = target
		targetType, found := f.stagedGCType(target)
		if !found || (targetType.Comp.Kind != wasm.CompStruct && targetType.Comp.Kind != wasm.CompArray) {
			panic("amd64: native struct reference target is not a collector type")
		}
		typedFinal[i] = targetType.Final
	}
	a := f.a
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	if typedTargets != nil {
		a.Push(R12)
	}
	a.Push(R8)
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	stackDelta := int32(8)
	if typedTargets != nil {
		stackDelta += 8
	}
	for _, yes := range preserve {
		if yes {
			stackDelta += 8
		}
	}
	directSlots := argSlot >= 0
	if !directSlots {
		a.MovReg64(RDI, R8) // retain the synchronous control frame
	}
	loadArg32 := func(dst Reg, slot uint32) {
		if directSlots {
			a.Load32(dst, RSP, f.spillOff(argSlot+int(slot))+stackDelta)
		} else {
			a.Load32(dst, RDI, hcArgs+int32(slot*8))
		}
	}
	loadArg64 := func(dst Reg, slot uint32) {
		if directSlots {
			a.Load64(dst, RSP, f.spillOff(argSlot+int(slot))+stackDelta)
		} else {
			a.Load64(dst, RDI, hcArgs+int32(slot*8))
		}
	}
	fallback := make([]int, 0, 20+len(fields)*2)
	addFallback := func(site int) { fallback = append(fallback, site) }

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.Load32(RDX, R10, int32(typeIndex*4))
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)

	// A constructor may consume a batch prepared for a smaller type.
	// Respect this collector's large-object threshold before publication.
	a.CmpImm32Mem(R8, gc.NativeViewNurseryObjectMaxBytesOffset, int32(objectSize))
	addFallback(a.JccPlaceholder(condBE))
	a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))
	// Batch cancellation clears Count before any identity can return to reuse.
	// Execution is serialized, so a bounded live cursor also proves that this
	// state belongs to the current reservation without a separate epoch load.
	a.Load32(RCX, R10, gc.NativeStructAllocCursorOffset)
	a.Load32(RAX, R10, gc.NativeStructAllocCountOffset)
	a.AluRI(cmpDigit, RAX, gc.NativeStructAllocHandleCapacity, false)
	addFallback(a.JccPlaceholder(condA))
	a.Cmp32(RCX, RAX)
	addFallback(a.JccPlaceholder(condAE))
	a.LeaScaled(RAX, R10, RCX, 2, gc.NativeStructAllocHandlesOffset)
	// The current epoch and bounded cursor select an identity that
	// reserveNativeHandles removed from reuse and published only after it was
	// nonzero, in range, and free. No Go allocation can run before fallback
	// cancels the batch, so use that exclusive destination directly.
	a.Load32(RSI, RAX, 0)
	a.MovRegReg32(RAX, RSI)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)

	a.Load64(RAX, R8, gc.NativeViewNurseryBumpOffset)
	a.TestSelf(RAX, true)
	addFallback(a.JccPlaceholder(condE))
	a.Load32(RCX, RAX, 0)
	if objectAlign > 1 {
		a.AluRI(0, RCX, int32(objectAlign-1), false)
		a.AluRI(4, RCX, -int32(objectAlign), false)
	}
	a.Load32(RAX, R8, gc.NativeViewNurseryAllocBytesOffset)
	a.Cmp32(RCX, RAX)
	addFallback(a.JccPlaceholder(condA))
	a.Sub32(RAX, RCX)
	a.AluRI(cmpDigit, RAX, int32(objectSize), false)
	addFallback(a.JccPlaceholder(condB))
	a.Load64(R11, R8, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceNursery*gc.NativeViewSpaceStride+gc.NativeSpaceBaseOffset))
	a.TestSelf(R11, true)
	addFallback(a.JccPlaceholder(condE))
	a.Add64(R11, RCX)
	a.Load64(RAX, R8, gc.NativeViewAllocationCountOffset)
	a.TestSelf(RAX, true)
	addFallback(a.JccPlaceholder(condE))
	if typedTargets != nil {
		a.MovRegReg32(R12, RCX) // keep the nursery cursor while checking field types
	}

	for i, field := range fields {
		if !field.CollectorRef {
			continue
		}
		typed := typedTargets != nil && st.Comp.Fields[i].Storage().Val().Ref().Heap().Kind() == wasm.HeapTypeIndex
		loadArg64(RAX, field.Slot)
		a.MovReg64(RDX, RAX)
		a.ShiftImm(5, RDX, 32, true)
		a.TestSelf(RDX, true)
		addFallback(a.JccPlaceholder(condNE))
		a.TestSelf(RAX, false)
		nullOK := -1
		if field.Nullable {
			nullOK = a.JccPlaceholder(condE)
		} else {
			addFallback(a.JccPlaceholder(condE))
		}
		a.MovRegReg32(RDX, RAX)
		a.AluRI(4, RDX, 1, false)
		a.TestSelf(RDX, false)
		i31OK := -1
		if typed {
			addFallback(a.JccPlaceholder(condNE))
		} else {
			i31OK = a.JccPlaceholder(condNE)
		}
		a.ShiftImm(5, RAX, 1, false)
		a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
		addFallback(a.JccPlaceholder(condAE))
		a.Load64(R10, R8, gc.NativeViewHandlesOffset)
		a.ShiftImm(4, RAX, 4, true)
		a.Add64(R10, RAX)
		a.Load32(RAX, R10, gc.NativeHandleMetadataOffset)
		a.ShiftImm(5, RAX, 16, false)
		a.AluRI(4, RAX, 0xff, false)
		a.TestSelf(RAX, false)
		addFallback(a.JccPlaceholder(condE))
		a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceTiny), false)
		addFallback(a.JccPlaceholder(condA))
		if typed {
			// Verify that a host-supplied or stale reference cannot enter the
			// object through the native path.
			a.ImulRI(RAX, gc.NativeViewSpaceStride, true)
			a.Add64(RAX, R8)
			a.Load32(RDX, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBytesOffset))
			a.Load32(RCX, R10, gc.NativeHandleOffsetOffset)
			a.Cmp32(RCX, RDX)
			addFallback(a.JccPlaceholder(condAE))
			a.Sub32(RDX, RCX)
			a.Load32(R10, R10, gc.NativeHandleSizeOffset)
			a.Cmp32(R10, RDX)
			addFallback(a.JccPlaceholder(condA))
			a.AluRI(cmpDigit, R10, int32(gc.HeaderSize), false)
			addFallback(a.JccPlaceholder(condB))
			a.Load64(RAX, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBaseOffset))
			a.TestSelf(RAX, true)
			addFallback(a.JccPlaceholder(condE))
			a.Add64(RAX, RCX)
			a.Load32(RAX, RAX, 0)
			a.Load64(RDX, RBX, -int32(abi.GCNativeViewPtrOffset))
			a.Load64(RDX, RDX, gc.NativeInstanceViewLocalTypesOffset)
			a.Load32(RDX, RDX, int32(typedTargets[i]*4))
			if typedFinal[i] {
				a.Cmp32(RAX, RDX)
				addFallback(a.JccPlaceholder(condNE))
			} else {
				a.MovRegReg32(R10, RAX)
				a.AluRM(cmpRMcode, R10, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
				addFallback(a.JccPlaceholder(condAE))
				a.MovRegReg32(R10, RDX)
				a.AluRM(cmpRMcode, R10, R8, gc.NativeViewSubtypeIntervalCountOffset, false)
				addFallback(a.JccPlaceholder(condAE))
				a.Load64(R10, R8, gc.NativeViewSubtypeIntervalsOffset)
				a.TestSelf(R10, true)
				addFallback(a.JccPlaceholder(condE))
				a.ImulRI(RAX, 8, true)
				a.LoadIdx(RAX, R10, RAX, 0, 8, false, true)
				a.ImulRI(RDX, 8, true)
				a.LoadIdx(RDX, R10, RDX, 0, 8, false, true)
				a.MovReg64(RCX, RAX)
				a.ShiftImm(5, RCX, 32, true)
				a.MovReg64(R10, RDX)
				a.ShiftImm(5, R10, 32, true)
				a.Cmp32(RCX, R10)
				addFallback(a.JccPlaceholder(condB))
				a.Cmp32(RAX, RDX)
				addFallback(a.JccPlaceholder(condA))
			}
		}
		valid := a.Len()
		if nullOK >= 0 {
			a.PatchRel32(nullOK, valid)
		}
		if i31OK >= 0 {
			a.PatchRel32(i31OK, valid)
		}
	}
	if typedTargets != nil {
		a.MovRegReg32(RCX, R12)
	}

	// Complete object bytes before publishing the handle's nursery-space byte.
	a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
	a.Load32(RDX, R10, gc.NativeStructAllocCursorOffset)
	a.Load64(RAX, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(RAX, RAX, gc.NativeInstanceViewLocalTypesOffset)
	a.Load32(RAX, RAX, int32(typeIndex*4))
	a.Store32(R11, 0, RAX)
	a.StoreImm32Mem(R11, 4, int32(objectSize))
	a.StoreImm32Mem(R11, 8, 0)
	flags := uint32(gc.FlagTypeFastValid | gc.FlagTypeStruct)
	if st.Final {
		flags |= gc.FlagTypeFinal
	}
	if pointerFree {
		flags |= gc.FlagPointerFree
	}
	a.StoreImm32Mem(R11, 12, int32(flags))
	if !dead {
		for _, field := range fields {
			disp := int32(gc.PayloadOffset + field.Offset)
			switch field.Size {
			case 4:
				loadArg32(RAX, field.Slot)
				a.Store32(R11, disp, RAX)
			case 8:
				loadArg64(RAX, field.Slot)
				a.Store64(R11, disp, RAX)
			case 16:
				loadArg64(RAX, field.Slot)
				a.Store64(R11, disp, RAX)
				loadArg64(RAX, field.Slot+1)
				a.Store64(R11, disp+8, RAX)
			default:
				panic("amd64: unsupported native struct field size")
			}
		}
	}
	a.Store32(R9, gc.NativeHandleOffsetOffset, RCX)
	a.StoreImm32Mem(R9, gc.NativeHandleSizeOffset, int32(objectSize))
	a.StoreImm32Mem(R9, gc.NativeHandleCardSlotOffset, 0)
	a.Load64(RAX, R8, gc.NativeViewNurseryBumpOffset)
	a.MovRegReg32(R10, RCX)
	a.AluRI(0, R10, int32(objectSize), false)
	a.Store32(RAX, 0, R10)
	a.StoreImm32Mem(R9, gc.NativeHandleMetadataOffset, int32(gc.NativeSpaceNursery)<<16)
	a.AluRI(0, RDX, 1, false)
	a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
	a.Store32(R10, gc.NativeStructAllocCursorOffset, RDX)
	// Struct-only batches defer counting to reconciliation. Array batches count
	// their publications immediately, including structs using their identities.
	a.CmpImm32Mem(R10, gc.NativeStructAllocChunkEndOffset, 0)
	deferredCount := a.JccPlaceholder(condE)
	a.Load64(R10, R8, gc.NativeViewAllocationCountOffset)
	a.Load64(RAX, R10, 0)
	a.AluRI(0, RAX, 1, true)
	a.Store64(R10, 0, RAX)
	a.PatchRel32(deferredCount, a.Len())
	a.MovRegReg32(RAX, RSI)
	a.ShiftImm(4, RAX, 1, false)
	if directSlots {
		a.Store64(RSP, f.spillOff(resultSlot)+stackDelta, RAX)
	} else {
		a.Store64(RDI, hcResults, RAX)
	}
	done := a.JmpPlaceholder()

	fallbackAt := a.Len()
	for _, site := range fallback {
		a.PatchRel32(site, fallbackAt)
	}
	a.MovImm32(RAX, 0)
	a.PatchRel32(done, a.Len())
	a.TestSelf(RAX, false) // RET and POP preserve flags for the caller's JNE
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Pop(R8)
	if typedTargets != nil {
		a.Pop(R12)
	}
	if !inline {
		a.Ret()
	}
}

// emitNativeDeadStructChargeStub preserves the allocation side effects of a
// compiler-proven unreachable struct without publishing an object handle. The
// full aligned nursery charge keeps collection and bounded-resource behavior;
// the ordinary rooted helper remains the fallback at every boundary.
func (f *fn) emitNativeDeadStructChargeStub(typeIndex, objectSize, objectAlign uint32, inline bool, argSlot, resultSlot int) {
	a := f.a
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		reg := globalRegValue(f.globalReg[global])
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	a.Push(R8)
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	stackDelta := int32(8)
	for _, yes := range preserve {
		if yes {
			stackDelta += 8
		}
	}
	directSlots := resultSlot >= 0
	if !directSlots {
		a.MovReg64(RDI, R8)
	}
	fallback := make([]int, 0, 12)
	addFallback := func(site int) { fallback = append(fallback, site) }

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)

	// The only reference-bearing dead shape admitted by the private view is
	// (i32, nullable eqref). Keep the original constructor's compact-reference
	// checks, and send every failure to the full initialized rooted helper.
	st, _ := f.stagedStructType(typeIndex)
	refs := false
	for _, field := range st.Comp.Fields {
		refs = refs || field.Storage().Val().Kind() == wasm.ValRef
	}
	if refs {
		if len(st.Comp.Fields) != 2 || !wasm.EqualValType(st.Comp.Fields[0].Storage().Val(), wasm.I32) || !wasm.EqualValType(st.Comp.Fields[1].Storage().Val(), wasm.EqRef) {
			panic("unsupported checked dead struct shape")
		}
		if argSlot >= 0 {
			a.Load64(RAX, RSP, f.spillOff(argSlot+1)+stackDelta)
		} else {
			a.Load64(RAX, RDI, hcArgs+8)
		}
		a.MovReg64(RDX, RAX)
		a.ShiftImm(5, RDX, 32, true)
		a.TestSelf(RDX, true)
		addFallback(a.JccPlaceholder(condNE))
		a.TestSelf(RAX, false)
		nullOK := a.JccPlaceholder(condE)
		a.MovRegReg32(RDX, RAX)
		a.AluRI(4, RDX, 1, false)
		a.TestSelf(RDX, false)
		i31OK := a.JccPlaceholder(condNE)
		a.ShiftImm(5, RAX, 1, false)
		a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
		addFallback(a.JccPlaceholder(condAE))
		a.Load64(R10, R8, gc.NativeViewHandlesOffset)
		a.ShiftImm(4, RAX, 4, true)
		a.Add64(R10, RAX)
		a.Load32(RAX, R10, gc.NativeHandleMetadataOffset)
		a.ShiftImm(5, RAX, 16, false)
		a.AluRI(4, RAX, 0xff, false)
		a.TestSelf(RAX, false)
		addFallback(a.JccPlaceholder(condE))
		a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceTiny), false)
		addFallback(a.JccPlaceholder(condA))
		a.PatchRel32(nullOK, a.Len())
		a.PatchRel32(i31OK, a.Len())
	}
	a.CmpImm32Mem(R8, gc.NativeViewNurseryObjectMaxBytesOffset, int32(objectSize))
	addFallback(a.JccPlaceholder(condBE))

	// Batch cancellation clears Count before any identity can return to reuse.
	// A nonempty bounded batch therefore proves that this collector configuration
	// still permits native nursery allocation even though dead charges leave its
	// handle cursor untouched.
	a.Load64(R10, R8, gc.NativeViewStructAllocStateOffset)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))
	a.Load32(RAX, R10, gc.NativeStructAllocCountOffset)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.AluRI(cmpDigit, RAX, gc.NativeStructAllocHandleCapacity, false)
	addFallback(a.JccPlaceholder(condA))

	a.Load64(R9, R8, gc.NativeViewNurseryBumpOffset)
	a.TestSelf(R9, true)
	addFallback(a.JccPlaceholder(condE))
	a.Load32(RCX, R9, 0)
	if objectAlign > 1 {
		a.AluRI(0, RCX, int32(objectAlign-1), false)
		a.AluRI(4, RCX, -int32(objectAlign), false)
	}
	a.Load32(RDX, R8, gc.NativeViewNurseryAllocBytesOffset)
	a.Cmp32(RCX, RDX)
	addFallback(a.JccPlaceholder(condA))
	a.Sub32(RDX, RCX)
	a.AluRI(cmpDigit, RDX, int32(objectSize), false)
	addFallback(a.JccPlaceholder(condB))
	a.Load64(R10, R8, gc.NativeViewAllocationCountOffset)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))

	a.MovRegReg32(RDX, RCX)
	a.AluRI(0, RDX, int32(objectSize), false)
	a.Store32(R9, 0, RDX)
	a.Load64(RAX, R10, 0)
	a.AluRI(0, RAX, 1, true)
	a.Store64(R10, 0, RAX)
	a.Load64(RAX, R10, gc.NativeAllocationMinorCollectionsOffset)
	a.Load64(RDX, R10, gc.NativeAllocationFullCollectionsOffset)
	a.Add64(RAX, RDX)
	a.Load64(RDX, R8, gc.NativeViewDeadNurseryCycleOffset)
	a.Cmp64(RAX, RDX)
	currentCycle := a.JccPlaceholder(condE)
	a.XorSelf32(RDX)
	a.Store32(R10, gc.NativeAllocationDeadObjectsOffset, RDX)
	a.Store64(R8, gc.NativeViewDeadNurseryCycleOffset, RAX)
	a.PatchRel32(currentCycle, a.Len())
	a.Load32(RAX, R10, gc.NativeAllocationDeadObjectsOffset)
	a.AluRI(0, RAX, 1, false)
	a.Store32(R10, gc.NativeAllocationDeadObjectsOffset, RAX)
	a.XorSelf32(RDX)
	if directSlots {
		a.Store64(RSP, f.spillOff(resultSlot)+stackDelta, RDX)
	} else {
		a.Store64(RDI, hcResults, RDX)
	}
	a.MovImm32(RAX, 1)
	done := a.JmpPlaceholder()

	fallbackAt := a.Len()
	for _, site := range fallback {
		a.PatchRel32(site, fallbackAt)
	}
	a.MovImm32(RAX, 0)
	a.PatchRel32(done, a.Len())
	a.TestSelf(RAX, false)
	for i := 2; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Pop(R8)
	if !inline {
		a.Ret()
	}
}

// rejectForeignAnyref fails a defined struct/array test or cast whose operand
// in RAX is not a compact collector reference. Such a word is a foreign anyref
// (any.convert_extern of a host externref), which no defined type admits. The
// stubs otherwise inspect only EAX, so its random low half could read as null,
// alias a live handle, or fail handle validation with a trap in test mode.
// Clobbers R10, which every caller preserves or treats as scratch.
func (f *fn) rejectForeignAnyref(fail func(Cond)) {
	f.a.MovReg64(R10, RAX)
	f.a.ShiftImm(5, R10, 32, true) // shr r10, 32
	f.a.TestSelf(R10, true)
	fail(condNE)
}

// gcNativeLeafTrap records a branch out of a leaf that has saved pin values.
type gcNativeLeafTrap struct {
	site int
	code uint32
}

// Keep successful leaves unchanged. Cold exits must unwind private saves before
// the enclosing trap tail writes dirty global pins back to their cells.
func (f *fn) emitNativeGCRestoreTrapTails(traps []gcNativeLeafTrap, preserve [3]bool, parentSaved bool) {
	for _, code := range [...]uint32{trapCastFailure, trapNullReference, trapBuiltin} {
		found := false
		for _, failure := range traps {
			if failure.code == code {
				f.a.PatchRel32(failure.site, f.a.Len())
				found = true
			}
		}
		if !found {
			continue
		}
		if parentSaved {
			f.a.Pop(RDX)
		}
		for i := len(preserve) - 1; i >= 0; i-- {
			if preserve[i] {
				f.a.Pop(R9 + Reg(i))
			}
		}
		f.trapAlwaysUnknownPC(code)
	}
}

// emitNativeFinalCastArrayLenStub emits one per-function checked native stub.
// Inputs are EAX=compact reference, EDX=module-local final array type, and
// ECX=cast-null flag. The result is returned in EAX. Only caller-saved registers
// are clobbered; callers home pinned caller-saved locals before entering.
func (f *fn) emitNativeFinalCastArrayLenStub() {
	a := f.a
	var traps []gcNativeLeafTrap
	trapIf := func(cond Cond, code uint32) { traps = append(traps, gcNativeLeafTrap{a.JccPlaceholder(cond), code}) }
	// R9-R11 may hold extended pinned locals or value-pinned globals. Preserve
	// only the registers this function actually reserves.
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	f.rejectForeignAnyref(func(cond Cond) { trapIf(cond, trapCastFailure) })
	a.TestSelf(RAX, false)
	nonNull := a.JccPlaceholder(condNE)
	a.TestSelf(RCX, false)
	trapIf(condE, trapCastFailure)
	traps = append(traps, gcNativeLeafTrap{a.JmpPlaceholder(), trapNullReference})
	a.PatchRel32(nonNull, a.Len())

	// i31 immediates cannot satisfy a defined array cast.
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	trapIf(condNE, trapCastFailure)

	// Instantiation proved the immutable view ABI and local type-map shape.
	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)

	// Resolve and semantically validate the compact handle through current backing.
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	trapIf(condAE, trapCastFailure)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)

	// Select the current backing space and validate the handle range.
	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	trapIf(condE, trapCastFailure)
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	trapIf(condA, trapCastFailure)
	emitGCSelectIndexedSpace(a)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, R8)
	trapIf(condA, trapCastFailure)
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	trapIf(condA, trapCastFailure)
	a.AluRI(cmpDigit, RCX, int32(gc.HeaderSize), false)
	trapIf(condB, trapCastFailure)

	// Exact final type equality proves the object is the statically known array.
	a.Add64(R11, RAX)
	a.Load32(RCX, R11, 0)
	a.Cmp32(RCX, RDX)
	trapIf(condNE, trapCastFailure)
	a.Load32(RAX, R11, 8)
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Ret()
	f.emitNativeGCRestoreTrapTails(traps, preserve, false)
}

// emitNativeDefinedCastStub validates one defined collector cast through exact
// canonical identity or the collector's immutable subtype interval table.
func (f *fn) emitNativeDefinedCastStub() { f.emitNativeDefinedTypeCheckStub(false) }

// emitNativeDefinedTestStub returns the dynamic defined-type test result without
// entering Go. Invalid compact references remain fail-closed traps.
func (f *fn) emitNativeDefinedTestStub() { f.emitNativeDefinedTypeCheckStub(true) }

// emitNativeDefinedTypeCheckStub consumes EAX=compact reference,
// EDX=module-local target type, ECX=nullable flag, and ESI=no-proper-subtype
// flag. Exact casts and ordinary casts to final types both set ESI. Test mode
// returns zero/one in EAX; cast mode returns the original compact reference.
func (f *fn) emitNativeDefinedTypeCheckStub(test bool) {
	f.emitNativeDefinedTypeCheck(test, true, gcDefinedCheckDynamic, gcDefinedStaticTarget{})
}

func (f *fn) emitNativeDefinedTypeCheck(test, returnToCaller bool, mode gcDefinedCheckMode, target gcDefinedStaticTarget) {
	a := f.a
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}

	castFailures := make([]int, 0, 16)
	castFailure := func(cond Cond) { castFailures = append(castFailures, a.JccPlaceholder(cond)) }

	mismatches := make([]int, 0, 3)
	failIf := func(cond Cond) {
		if test {
			mismatches = append(mismatches, a.JccPlaceholder(cond))
		} else {
			castFailure(cond)
		}
	}

	f.rejectForeignAnyref(failIf)
	a.TestSelf(RAX, false)
	nonNull := a.JccPlaceholder(condNE)
	if test {
		a.MovRegReg32(RAX, RCX)
	} else {
		a.TestSelf(RCX, false)
		castFailure(condE)
	}
	nullDone := a.JmpPlaceholder()
	a.PatchRel32(nonNull, a.Len())

	if !test {
		a.MovRegReg32(RDI, RAX) // retain the original compact reference
	}
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	failIf(condNE) // i31 cannot satisfy a defined struct/array target

	// Resolve the module-local target into the collector's canonical domain.
	emitGCLoadDefinedTarget(a, target)

	// Resolve and validate the compact handle against the current heap backing.
	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	castFailure(condAE)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)

	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	castFailure(condE)
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	castFailure(condA)
	emitGCSelectIndexedSpace(a)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, R8)
	castFailure(condA)
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	castFailure(condA)
	a.AluRI(cmpDigit, RCX, int32(gc.HeaderSize), false)
	castFailure(condB)

	a.Add64(R11, RAX)
	a.Load32(RCX, R11, 0) // actual canonical type ID

	// Canonical identity proves every defined cast/test, including ordinary
	// casts to final types. Only unequal identities need the cold interval table.
	// The handle and object extent checks above still run on both paths.
	a.Cmp32(RCX, RDX)
	identityDone := -1
	if mode == gcDefinedCheckExact {
		failIf(condNE)
	} else {
		identityDone = a.JccPlaceholder(condE)
		if mode == gcDefinedCheckDynamic {
			a.TestSelf(RSI, false)
			failIf(condNE)
		}
		emitGCSubtypeIntervalCheck(a, RCX, RDX, target, castFailure, failIf)
	}

	successAt := a.Len()
	if identityDone >= 0 {
		a.PatchRel32(identityDone, successAt)
	}
	if test {
		a.MovImm32(RAX, 1)
	} else {
		a.MovRegReg32(RAX, RDI)
	}
	done := a.JmpPlaceholder()
	if test {
		mismatchAt := a.Len()
		a.MovImm32(RAX, 0)
		for _, branch := range mismatches {
			a.PatchRel32(branch, mismatchAt)
		}
	}
	finish := a.Len()
	a.PatchRel32(nullDone, finish)
	a.PatchRel32(done, finish)
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	doneCheck := -1
	if returnToCaller {
		a.Ret()
	} else {
		doneCheck = a.JmpPlaceholder()
	}

	// The trap tail publishes dirty global pins. Restore saved values before
	// entering it; resolver scratch must never become observable global state.
	for _, site := range castFailures {
		a.PatchRel32(site, a.Len())
	}
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	f.trapAlwaysUnknownPC(trapCastFailure)
	if doneCheck >= 0 {
		a.PatchRel32(doneCheck, a.Len())
	}
}

// emitNativeFinalArrayRefGetStub loads one collector reference from a final
// typed array. EAX is the compact object, EDX the local type, and ECX the index.
func (f *fn) emitNativeFinalArrayRefGetStub() {
	a := f.a
	var traps []gcNativeLeafTrap
	trapIf := func(cond Cond, code uint32) { traps = append(traps, gcNativeLeafTrap{a.JccPlaceholder(cond), code}) }
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	a.TestSelf(RAX, false)
	trapIf(condE, trapNullReference)
	a.MovRegReg32(RSI, RCX)
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	trapIf(condNE, trapCastFailure)

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)

	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	trapIf(condAE, trapCastFailure)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)

	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	trapIf(condE, trapCastFailure)
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	trapIf(condA, trapCastFailure)
	emitGCSelectIndexedSpace(a)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, R8)
	trapIf(condA, trapCastFailure)
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	trapIf(condA, trapCastFailure)
	a.AluRI(cmpDigit, RCX, int32(gc.PayloadOffset), false)
	trapIf(condB, trapCastFailure)

	a.Add64(R11, RAX)
	a.Load32(RCX, R11, 0)
	a.Cmp32(RCX, RDX)
	trapIf(condNE, trapCastFailure)
	a.Load32(R10, R11, 8)
	a.Cmp32(RSI, R10)
	trapIf(condAE, trapBuiltin)
	a.ImulRI(RSI, 4, true)
	a.Load32(R10, R11, 4)
	a.MovReg64(R8, RSI)
	a.AluRI(0, R8, int32(gc.PayloadOffset)+4, true)
	a.Load32(RDX, R9, gc.NativeHandleSizeOffset)
	a.Cmp64(R8, RDX)
	trapIf(condA, trapCastFailure)
	a.Cmp64(R8, R10)
	trapIf(condA, trapCastFailure)
	a.LoadIdx(RAX, R11, RSI, int32(gc.PayloadOffset), 4, false, false)
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Ret()
	f.emitNativeGCRestoreTrapTails(traps, preserve, false)
}

// emitNativeFinalCastStructRefResolverStub validates a final cast and returns
// the resolved object-header pointer. Inputs are EAX=compact reference,
// EDX=module-local final struct type, ECX=minimum object extent, and
// ESI=cast-null flag. The call site immediately performs one constant-offset
// field load before any safepoint can relocate the object.
func (f *fn) emitNativeFinalCastStructRefResolverStub() {
	a := f.a
	var castFailures []int
	castFailure := func(cond Cond) {
		castFailures = append(castFailures, a.JccPlaceholder(cond))
	}
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	a.MovRegReg32(RDI, RCX) // preserve required extent
	f.rejectForeignAnyref(castFailure)
	a.TestSelf(RAX, false)
	nonNull := a.JccPlaceholder(condNE)
	a.TestSelf(RSI, false)
	castFailure(condE)
	nullFailure := a.JmpPlaceholder()
	a.PatchRel32(nonNull, a.Len())

	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	castFailure(condNE)

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)

	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	castFailure(condAE)
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)

	a.LoadIdx(R10, R9, RSP, gc.NativeHandleSpaceOffset, 1, false, false)
	a.TestSelf(R10, false)
	castFailure(condE)
	a.AluRI(cmpDigit, R10, gc.NativeSpaceCount-1, false)
	castFailure(condA)
	emitGCSelectIndexedSpace(a)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, R8)
	castFailure(condA)
	a.Sub32(R8, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R8)
	castFailure(condA)
	a.Cmp32(RCX, RDI)
	castFailure(condB)

	a.Add64(R11, RAX)
	a.Load32(RCX, R11, 0)
	a.Cmp32(RCX, RDX)
	castFailure(condNE)
	a.Load32(RCX, R11, 4)
	a.Cmp32(RCX, RDI)
	castFailure(condB)
	a.MovReg64(RSI, R11)
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.MovReg64(RAX, RSI)
	a.Ret()

	// The function's trap tail writes dirty global pins back to their cells.
	// Restore this leaf's saved registers before entering that tail: R9-R11
	// now contain resolver scratch, including native addresses. Keep failure
	// restores after Ret so the successful instruction sequence stays unchanged.
	for _, failure := range []struct {
		sites []int
		code  uint32
	}{{castFailures, trapCastFailure}, {[]int{nullFailure}, trapNullReference}} {
		for _, site := range failure.sites {
			a.PatchRel32(site, a.Len())
		}
		for i := len(preserve) - 1; i >= 0; i-- {
			if preserve[i] {
				a.Pop(R9 + Reg(i))
			}
		}
		f.trapAlwaysUnknownPC(failure.code)
	}
}

// emitNativeBarrierSafeStructRefSetStub resolves an exact final struct in
// Throughput nursery, old, or large space. Nursery stores need no barrier;
// old/large stores proceed only for non-young children or an already remembered
// parent with a card covering the field. Tiny and stores that must grow
// metadata use the exact Go helper fallback. The checked store returns EAX=1;
// EAX=0 selects that fallback.
func (f *fn) emitNativeBarrierSafeStructRefSetStub() {
	a := f.a
	var traps []gcNativeLeafTrap
	trapIf := func(cond Cond, code uint32) { traps = append(traps, gcNativeLeafTrap{a.JccPlaceholder(cond), code}) }
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	var fallback [32]int
	nfallback := 0
	addFallback := func(site int) { fallback[nfallback], nfallback = site, nfallback+1 }

	a.MovReg64(R10, RAX)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condNE))
	a.MovReg64(R10, RSI)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condNE))

	a.MovRegReg32(RDI, RSI) // compact child
	a.MovRegReg32(RSI, RCX) // required parent extent

	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	addFallback(a.JccPlaceholder(condNE))

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)

	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)
	a.Load32(R10, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, R10, 16, false)
	a.AluRI(4, R10, 0xff, false)
	a.AluRI(cmpDigit, R10, int32(gc.NativeSpaceNursery), false)
	addFallback(a.JccPlaceholder(condB))
	a.AluRI(cmpDigit, R10, int32(gc.NativeSpaceLarge), false)
	addFallback(a.JccPlaceholder(condA))

	// Nursery, old, and large objects all have directly addressable metadata.
	// Tiny remains helper-bound because its incremental barrier is stateful.
	a.MovRegReg32(RAX, R10)
	a.ImulRI(RAX, gc.NativeViewSpaceStride, true)
	a.LoadIdx(R11, R8, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBaseOffset), 8, false, true)
	a.LoadIdx(RCX, R8, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBytesOffset), 4, false, false)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, RCX)
	addFallback(a.JccPlaceholder(condA))
	a.Add64(R11, RAX)
	a.Sub32(RCX, RAX)
	a.Load32(RAX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RAX, RCX)
	addFallback(a.JccPlaceholder(condA))
	a.Cmp32(RAX, RSI)
	addFallback(a.JccPlaceholder(condB))
	a.Load32(RCX, R11, 0)
	a.Cmp32(RCX, RDX)
	addFallback(a.JccPlaceholder(condNE))
	a.Load32(RCX, R11, 4)
	a.Cmp32(RCX, RSI)
	trapIf(condB, trapCastFailure)
	// Retain the parent-space byte through object validation, then use it as the
	// host-first generational barrier. Nursery initialization avoids resolving
	// the trusted compact child and old-to-young stores avoid reloading space.
	a.AluRI(cmpDigit, R10, int32(gc.NativeSpaceNursery), false)
	parentIsYoung := a.JccPlaceholder(condE)

	// Null and i31 children are valid anyref values. Object children must name a
	// live handle in this exact collector before the direct store is admitted.
	a.TestSelf(RDI, false)
	childValid := a.JccPlaceholder(condE)
	a.MovRegReg32(RAX, RDI)
	a.AluRI(4, RAX, 1, false)
	a.TestSelf(RAX, false)
	childI31 := a.JccPlaceholder(condNE)
	a.MovRegReg32(RAX, RDI)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R10, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R10, RAX)
	a.Load32(RAX, R10, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 16, false)
	a.AluRI(4, RAX, 0xff, false)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	// Old/large parents may bypass the Go barrier for a young child only
	// when remembered membership and card coverage both hold.
	a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceNursery), false)
	childIsNursery := a.JccPlaceholder(condE)
	a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceLarge), false)
	addFallback(a.JccPlaceholder(condE)) // large children may still be young-in-place
	childNotYoung := a.JmpPlaceholder()
	a.PatchRel32(childIsNursery, a.Len())
	a.Load32(RAX, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 24, false)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	// Remembered membership alone does not cover the whole object: the Go
	// barrier may have recorded only a different field's card. Require this
	// field's payload byte to lie in the existing head range, as array.set does.
	// Otherwise the helper records or coalesces the missing range.
	a.Load32(RAX, R9, gc.NativeHandleCardSlotOffset)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.AluRI(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewObjectCardCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R10, R8, gc.NativeViewObjectCardsOffset)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))
	a.ImulRI(RAX, gc.NativeObjectCardStride, true)
	a.Add64(R10, RAX)
	// Recover the parent handle index from its validated handle-entry address.
	a.MovReg64(RDX, R9)
	a.Load64(RAX, R8, gc.NativeViewHandlesOffset)
	a.AluRR(aluTable[opSub].rr, RDX, RAX, true)
	a.ShiftImm(5, RDX, 4, true)
	a.Load32(RAX, R10, gc.NativeObjectCardHandleOffset)
	a.Cmp32(RAX, RDX)
	addFallback(a.JccPlaceholder(condNE))
	a.MovRegReg32(RCX, RSI)
	a.AluRI(5, RCX, int32(gc.PayloadOffset)+4, false)
	a.Load32(RAX, R10, gc.NativeObjectCardStartOffset)
	a.Cmp32(RCX, RAX)
	addFallback(a.JccPlaceholder(condB))
	a.Load32(RAX, R10, gc.NativeObjectCardEndOffset)
	a.Cmp32(RCX, RAX)
	addFallback(a.JccPlaceholder(condA))
	a.PatchRel32(childValid, a.Len())
	a.PatchRel32(childI31, a.Len())
	a.PatchRel32(childNotYoung, a.Len())
	a.PatchRel32(parentIsYoung, a.Len())
	a.Add64(R11, RSI)
	a.Store32(R11, -4, RDI)
	a.MovImm32(RCX, 1)
	done := a.JmpPlaceholder()

	fallbackAt := a.Len()
	for i := 0; i < nfallback; i++ {
		a.PatchRel32(fallback[i], fallbackAt)
	}
	a.MovImm32(RCX, 0)
	a.PatchRel32(done, a.Len())
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.MovReg64(RAX, RCX)
	a.Ret()
	f.emitNativeGCRestoreTrapTails(traps, preserve, false)
}

// emitNativeCardSafeArrayRefSetStub extends nursery stores to Throughput
// old/large arrays only when remembered membership and an existing object card
// are already present. It may widen that stable card interval in place, but it
// never grows collector metadata; cardless, unremembered, and Tiny stores retain
// the exact helper fallback.
func (f *fn) emitNativeCardSafeArrayRefSetStub() {
	a := f.a
	var traps []gcNativeLeafTrap
	trapIf := func(cond Cond, code uint32) { traps = append(traps, gcNativeLeafTrap{a.JccPlaceholder(cond), code}) }
	var preserve [3]bool
	for _, local := range f.pinnedLocals {
		if reg := f.locals[local].reg; reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		state := f.globalReg[global]
		reg := globalRegValue(state)
		if reg >= R9 && reg <= R11 {
			preserve[reg-R9] = true
		}
	}
	for i, yes := range preserve {
		if yes {
			a.Push(R9 + Reg(i))
		}
	}
	a.Push(RAX) // compact parent for object-card identity validation
	var fallback [32]int
	nfallback := 0
	addFallback := func(site int) { fallback[nfallback], nfallback = site, nfallback+1 }

	a.MovReg64(R10, RAX)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condNE))
	a.MovReg64(R10, RSI)
	a.ShiftImm(5, R10, 32, true)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condNE))

	a.MovRegReg32(RDI, RSI) // compact child
	a.MovRegReg32(RSI, RCX) // array index

	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.MovRegReg32(R10, RAX)
	a.AluRI(4, R10, 1, false)
	a.TestSelf(R10, false)
	addFallback(a.JccPlaceholder(condNE))

	a.Load64(R8, RBX, -int32(abi.GCNativeViewPtrOffset))
	a.Load64(R10, R8, gc.NativeInstanceViewLocalTypesOffset)
	a.ImulRI(RDX, 4, true)
	a.LoadIdx(RDX, R10, RDX, 0, 4, false, false)

	a.Load64(R8, R8, gc.NativeInstanceViewCollectorOffset)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R9, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R9, RAX)
	a.Load32(R10, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, R10, 16, false)
	a.AluRI(4, R10, 0xff, false)
	a.AluRI(cmpDigit, R10, int32(gc.NativeSpaceNursery), false)
	addFallback(a.JccPlaceholder(condB))
	a.AluRI(cmpDigit, R10, int32(gc.NativeSpaceLarge), false)
	addFallback(a.JccPlaceholder(condA))

	a.MovRegReg32(RAX, R10)
	a.ImulRI(RAX, gc.NativeViewSpaceStride, true)
	a.LoadIdx(R11, R8, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBaseOffset), 8, false, true)
	a.LoadIdx(R10, R8, RAX, int32(gc.NativeViewSpacesOffset+gc.NativeSpaceBytesOffset), 4, false, false)
	a.Load32(RAX, R9, gc.NativeHandleOffsetOffset)
	a.Cmp32(RAX, R10)
	addFallback(a.JccPlaceholder(condA))
	a.Sub32(R10, RAX)
	a.Load32(RCX, R9, gc.NativeHandleSizeOffset)
	a.Cmp32(RCX, R10)
	addFallback(a.JccPlaceholder(condA))
	a.AluRI(cmpDigit, RCX, int32(gc.PayloadOffset), false)
	addFallback(a.JccPlaceholder(condB))
	a.Add64(R11, RAX)
	a.Load32(R10, R11, 0)
	a.Cmp32(R10, RDX)
	addFallback(a.JccPlaceholder(condNE))
	a.Load32(R10, R11, 8)
	a.Cmp32(RSI, R10)
	trapIf(condAE, trapBuiltin)
	a.ImulRI(RSI, 4, true)
	a.MovReg64(R10, RSI)
	a.AluRI(0, R10, int32(gc.PayloadOffset)+4, true)
	a.Cmp64(R10, RCX)
	trapIf(condA, trapCastFailure)
	a.Load32(RCX, R11, 4)
	a.Cmp64(R10, RCX)
	trapIf(condA, trapCastFailure)
	a.MovRegReg32(RCX, RSI)
	a.ShiftImm(5, RCX, 2, false) // restore the logical array index for card metadata
	// Like V8's host-first write barrier, reject the generational case from the
	// parent alone. Compact children are trusted JIT values, and a nursery parent
	// cannot create an old-to-young edge, so avoid resolving the child handle.
	a.Load32(RAX, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 16, false)
	a.AluRI(4, RAX, 0xff, false)
	a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceNursery), false)
	parentNursery := a.JccPlaceholder(condE)

	a.TestSelf(RDI, false)
	childValid := a.JccPlaceholder(condE)
	a.MovRegReg32(RAX, RDI)
	a.AluRI(4, RAX, 1, false)
	a.TestSelf(RAX, false)
	childI31 := a.JccPlaceholder(condNE)
	a.MovRegReg32(RAX, RDI)
	a.ShiftImm(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewHandleCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R10, R8, gc.NativeViewHandlesOffset)
	a.ShiftImm(4, RAX, 4, true)
	a.Add64(R10, RAX)
	a.Load32(RAX, R10, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 16, false)
	a.AluRI(4, RAX, 0xff, false)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceNursery), false)
	childIsNursery := a.JccPlaceholder(condE)
	a.AluRI(cmpDigit, RAX, int32(gc.NativeSpaceLarge), false)
	addFallback(a.JccPlaceholder(condE)) // large children may still be young-in-place
	childNotYoung := a.JmpPlaceholder()
	a.PatchRel32(childIsNursery, a.Len())
	// A nursery child behind an old/large parent requires established remembered
	// membership before the native path may update an existing card.
	a.Load32(RAX, R9, gc.NativeHandleMetadataOffset)
	a.ShiftImm(5, RAX, 24, false)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))

	cardCheck := a.Len()
	a.PatchRel32(childValid, cardCheck)
	a.PatchRel32(childI31, cardCheck)
	a.PatchRel32(childNotYoung, cardCheck)

	// Old/large arrays may proceed only when the helper has already allocated a
	// valid fixed-card range covering this payload byte. A store in another card
	// falls back so Go can append or coalesce linked metadata without relocating it
	// under native code.
	a.Load32(RAX, R9, gc.NativeHandleCardSlotOffset)
	a.TestSelf(RAX, false)
	addFallback(a.JccPlaceholder(condE))
	a.AluRI(5, RAX, 1, false)
	a.AluRM(cmpRMcode, RAX, R8, gc.NativeViewObjectCardCountOffset, false)
	addFallback(a.JccPlaceholder(condAE))
	a.Load64(R10, R8, gc.NativeViewObjectCardsOffset)
	a.TestSelf(R10, true)
	addFallback(a.JccPlaceholder(condE))
	a.ImulRI(RAX, gc.NativeObjectCardStride, true)
	a.Add64(R10, RAX)
	a.Load32(RAX, R10, gc.NativeObjectCardHandleOffset)
	a.Load32(RDX, RSP, 0)
	a.ShiftImm(5, RDX, 1, false)
	a.Cmp32(RAX, RDX)
	addFallback(a.JccPlaceholder(condNE))
	a.Load32(RAX, R10, gc.NativeObjectCardStartOffset)
	a.Cmp32(RSI, RAX)
	addFallback(a.JccPlaceholder(condB))
	a.Load32(RAX, R10, gc.NativeObjectCardEndOffset)
	a.Cmp32(RSI, RAX)
	addFallback(a.JccPlaceholder(condA))

	store := a.Len()
	a.PatchRel32(parentNursery, store)
	a.StoreIdx(R11, RSI, RDI, int32(gc.PayloadOffset), 4)
	a.MovImm32(RAX, 1)
	done := a.JmpPlaceholder()

	fallbackAt := a.Len()
	for i := 0; i < nfallback; i++ {
		a.PatchRel32(fallback[i], fallbackAt)
	}
	a.MovImm32(RAX, 0)
	a.PatchRel32(done, a.Len())
	a.Pop(RDX)
	for i := len(preserve) - 1; i >= 0; i-- {
		if preserve[i] {
			a.Pop(R9 + Reg(i))
		}
	}
	a.Ret()
	f.emitNativeGCRestoreTrapTails(traps, preserve, true)
}

func (f *fn) emitDirectGCStructGet(reader *wasm.Reader, typeIndex, fieldIndex uint32, helper uint32) bool {
	off, scalar, final, ok := f.directGCStructLayout(typeIndex, fieldIndex)
	collectorRef := false
	if !ok && helper == gcStructGet {
		// A read changes no edge and needs no write barrier. Keep this separate
		// from scalar storage so reference writes and opaque func/extern fields
		// retain their checked helper/barrier paths.
		field, fieldFinal, found := f.gcStructFieldLayout(typeIndex, fieldIndex)
		if found && field.CollectorRef && field.Size == 4 && field.Offset <= math.MaxInt32-gc.PayloadOffset-4 {
			off, scalar, final, ok = field.Offset, directGCScalar{size: 4, typ: mtI64}, fieldFinal, true
			collectorRef = true
		}
	}
	if !ok || (!final && !gcSharedStubsEnabled) {
		return false
	}
	local, hasLocal := gcLocalProvenance(f.s.back())
	if !hasLocal && f.gcResolved.valid && f.gcResolved.inputTop {
		local, hasLocal = f.gcResolved.local, true
	}
	if f.gcResolved.valid {
		f.gcResolved.inputTop = false
	}
	spillCache := hasLocal && f.cacheGCCastStructAddress(reader, local, typeIndex)
	required := gc.PayloadOffset + off + uint32(scalar.size)
	if spillCache {
		if layout, found := f.gcTypeLayout(typeIndex, wasm.CompStruct); found {
			if layout.ObjectSize <= math.MaxInt32 && layout.ObjectSize > required {
				required = layout.ObjectSize
			}
		} else if st, found := f.stagedStructType(typeIndex); found {
			for i := range st.Comp.Fields {
				field, _, ok := f.gcStructFieldLayout(typeIndex, uint32(i))
				if !ok {
					break
				}
				end := uint64(gc.PayloadOffset) + uint64(field.Offset) + uint64(field.Size)
				if end > math.MaxInt32 {
					break
				}
				if uint32(end) > required {
					required = uint32(end)
				}
			}
		}
	}
	var obj Reg
	var done func()
	oldFloor := f.spillFloor
	raisedFloor := false
	if gcResolveReuseEnabled && hasLocal && f.gcResolved.valid &&
		f.gcResolved.local == local && f.gcResolved.typeIndex == typeIndex && required <= f.gcResolved.requiredBytes {
		// The unchanged local and complete extent are already checked. No call
		// or new trap needs a canonical operand image on this path.
		f.dropValue()
		obj, done = f.materializeGCResolvedObject()
		f.stats.addGCHandleResolutionReuse()
		f.stats.peep("gc-resolve-reuse")
		f.stats.peep("gc-resolve-reuse-no-flush")
	} else {
		retain := f.retainGCResolvedAddress(reader, local, hasLocal)
		if !retain && f.gcResolved.valid {
			f.invalidateGCResolvedObject()
		}
		f.flush()
		oldFloor = f.spillFloor
		f.spillFloor = f.curSpillSlot()
		raisedFloor = true
		object := f.popValue()
		obj, done = f.emitDirectGCObjectWithSubtypeCache(object, typeIndex, required, local, hasLocal, !final,
			retain, spillCache, oldFloor)
	}
	disp := int32(gc.PayloadOffset + off)
	if scalar.typ.isFloat() {
		x := f.allocFReg(0)
		f.a.FLoadDisp(x, obj, disp, scalar.typ == mtF64)
		done()
		if f.gcResolved.valid && f.gcResolved.spill && !spillCache {
			f.invalidateGCResolvedObject()
		}
		if raisedFloor && (!f.gcResolved.valid || !f.gcResolved.spill) {
			f.spillFloor = oldFloor
		}
		f.pushFReg(x, scalar.typ)
		return true
	}
	result := f.allocReg(maskOf(obj))
	signed := helper == gcStructGetS
	f.a.LoadIdx(result, obj, RSP, disp, scalar.size, signed, scalar.typ == mtI64 && !collectorRef)
	done()
	if f.gcResolved.valid && f.gcResolved.spill && !spillCache {
		f.invalidateGCResolvedObject()
	}
	if raisedFloor && (!f.gcResolved.valid || !f.gcResolved.spill) {
		f.spillFloor = oldFloor
	}
	f.pushReg(result, scalar.typ)
	if collectorRef {
		// Publish the loaded compact child as a root, without assigning it the
		// parent's local provenance or retaining its raw address as a value.
		f.markTopGCReference()
	}
	return true
}

func (f *fn) emitDirectGCStructSet(typeIndex, fieldIndex uint32) bool {
	off, scalar, final, ok := f.directGCStructLayout(typeIndex, fieldIndex)
	if !ok || (!final && !gcSharedStubsEnabled) {
		return false
	}
	valueRoot := f.s.back()
	local, hasLocal := gcLocalProvenance(f.s.prev(f.s.baseOfValentBlock(valueRoot)))
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	value := f.popValue()
	object := f.popValue()
	required := gc.PayloadOffset + off + uint32(scalar.size)
	obj, done := f.emitDirectGCObjectWithSubtype(object, typeIndex, required, local, hasLocal, !final, false)
	disp := int32(gc.PayloadOffset + off)
	if scalar.typ.isFloat() {
		x := f.materializeF(value)
		f.a.FStoreDisp(obj, disp, x, scalar.typ == mtF64)
		f.releaseF(x)
	} else {
		r := f.materialize(value)
		f.a.StoreIdx(obj, RSP, r, disp, scalar.size)
		f.release(r)
	}
	done()
	f.spillFloor = oldFloor
	return true
}

func (f *fn) emitDirectGCArrayLen(typeIndex uint32) bool {
	var final bool
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		final = layout.Type.Final
	} else if target, ok := f.stagedArraySubtype(typeIndex); ok {
		// Legacy low-level tests may omit compiler-only #365 layouts. Production
		// compilation always takes the precomputed metadata branch above.
		final = target.Final
	} else {
		return false
	}
	kind := gcSharedStubResolveObject
	if !final {
		kind = gcSharedStubResolveSubtypeObject
	}
	local, hasLocal := gcLocalProvenance(f.s.back())
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	object := f.popValue()
	obj, done := f.emitDirectGCObjectWithStub(object, typeIndex, gc.HeaderSize, local, hasLocal, kind, false)
	result := f.allocReg(maskOf(obj))
	f.a.Load32(result, obj, 8)
	done()
	f.spillFloor = oldFloor
	f.pushReg(result, mtI32)
	return true
}

func (f *fn) emitDirectGCArrayGet(typeIndex uint32, helper uint32, knownIndex, knownLength uint32, logicalBoundsProven bool) bool {
	scalar, final, ok := f.directGCArrayAccessLayout(typeIndex)
	if !ok || !final {
		return false
	}
	indexRoot := f.s.back()
	local, hasLocal := gcLocalProvenance(f.s.prev(f.s.baseOfValentBlock(indexRoot)))
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	indexValue := f.popValue()
	object := f.popValue()
	constantOffset := uint64(gc.PayloadOffset) + uint64(knownIndex)*uint64(scalar.size)
	constantExtent := constantOffset + uint64(scalar.size)
	if logicalBoundsProven && constantExtent <= math.MaxInt32 {
		obj, done := f.emitDirectGCObject(object, typeIndex, uint32(constantExtent), local, hasLocal)
		tmp := f.allocReg(maskOf(obj))
		f.a.Load32(tmp, obj, 8)
		f.a.AluRI(cmpDigit, tmp, int32(knownLength), false)
		f.trapIf(condNE, trapCastFailure)
		f.release(tmp)
		disp := int32(constantOffset)
		f.stats.peep("gc-array-known-bounds")
		f.stats.peep("gc-array-const-index")
		if scalar.typ == mtV128 {
			x := f.allocFReg(0)
			f.mov128LoadDisp(x, obj, disp)
			done()
			f.spillFloor = oldFloor
			f.pushVReg(x)
			return true
		}
		if scalar.typ.isFloat() {
			x := f.allocFReg(0)
			f.a.FLoadDisp(x, obj, disp, scalar.typ == mtF64)
			done()
			f.spillFloor = oldFloor
			f.pushFReg(x, scalar.typ)
			return true
		}
		result := f.allocReg(maskOf(obj))
		f.a.LoadIdx(result, obj, RSP, disp, scalar.size, helper == gcArrayGetS, scalar.typ == mtI64)
		done()
		f.spillFloor = oldFloor
		f.pushReg(result, scalar.typ)
		return true
	}

	obj, done := f.emitDirectGCObject(object, typeIndex, gc.PayloadOffset, local, hasLocal)
	index := f.materialize(indexValue)
	f.a.MovRegReg32(index, index) // Wasm i32 indexes ignore dirty host-result high bits.
	f.pinned = f.pinned.add(index)
	tmp := f.allocReg(maskOf(obj, index))
	f.pinned = f.pinned.add(tmp)
	f.a.Load32(tmp, obj, 8) // ObjHeader.Aux array length
	if logicalBoundsProven {
		f.a.AluRI(cmpDigit, tmp, int32(knownLength), false)
		f.trapIf(condNE, trapCastFailure)
		f.stats.peep("gc-array-known-bounds")
	} else {
		f.a.Cmp32(index, tmp)
		f.trapIf(condAE, trapBuiltin)
	}
	f.a.ImulRI(index, int32(scalar.size), true)
	// Defend against corrupted Aux metadata as well as the logical index check:
	// payload offset + scaled index + element width must fit the object header size.
	f.a.Load32(tmp, obj, 4)
	end := f.allocReg(maskOf(obj, index, tmp))
	f.pinned = f.pinned.add(end)
	f.a.MovReg64(end, index)
	f.a.AluRI(0, end, int32(gc.PayloadOffset)+int32(scalar.size), true)
	f.a.Cmp64(end, tmp)
	f.trapIf(condA, trapCastFailure)
	if scalar.typ == mtV128 {
		x := f.allocFReg(0)
		f.mov128LoadIdx(x, obj, index, int32(gc.PayloadOffset))
		f.pinned = f.pinned.remove(end)
		f.pinned = f.pinned.remove(tmp)
		f.pinned = f.pinned.remove(index)
		f.release(index)
		done()
		f.spillFloor = oldFloor
		f.pushVReg(x)
		return true
	}
	if scalar.typ.isFloat() {
		x := f.allocFReg(0)
		f.a.FLoadIdx(x, obj, index, int32(gc.PayloadOffset), scalar.typ == mtF64)
		f.pinned = f.pinned.remove(end)
		f.pinned = f.pinned.remove(tmp)
		f.pinned = f.pinned.remove(index)
		f.release(index)
		done()
		f.spillFloor = oldFloor
		f.pushFReg(x, scalar.typ)
		return true
	}
	f.pinned = f.pinned.remove(tmp)
	f.pinned = f.pinned.remove(end)
	result := end
	signed := helper == gcArrayGetS
	f.a.LoadIdx(result, obj, index, int32(gc.PayloadOffset), scalar.size, signed, scalar.typ == mtI64)
	f.pinned = f.pinned.remove(index)
	f.release(index)
	done()
	f.spillFloor = oldFloor
	f.pushReg(result, scalar.typ)
	return true
}

func (f *fn) emitDirectGCArraySet(typeIndex, knownIndex, knownLength uint32, logicalBoundsProven bool) bool {
	scalar, final, ok := f.directGCArrayAccessLayout(typeIndex)
	if !ok || !final {
		return false
	}
	valueRoot := f.s.back()
	indexRoot := f.s.prev(f.s.baseOfValentBlock(valueRoot))
	local, hasLocal := gcLocalProvenance(f.s.prev(f.s.baseOfValentBlock(indexRoot)))
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	value := f.popValue()
	indexValue := f.popValue()
	object := f.popValue()
	constantOffset := uint64(gc.PayloadOffset) + uint64(knownIndex)*uint64(scalar.size)
	constantExtent := constantOffset + uint64(scalar.size)
	if logicalBoundsProven && constantExtent <= math.MaxInt32 {
		obj, done := f.emitDirectGCObject(object, typeIndex, uint32(constantExtent), local, hasLocal)
		tmp := f.allocReg(maskOf(obj))
		f.a.Load32(tmp, obj, 8)
		f.a.AluRI(cmpDigit, tmp, int32(knownLength), false)
		f.trapIf(condNE, trapCastFailure)
		f.release(tmp)
		disp := int32(constantOffset)
		f.stats.peep("gc-array-known-bounds")
		f.stats.peep("gc-array-const-index")
		if scalar.typ == mtV128 {
			x := f.materializeV128(value)
			f.mov128StoreDisp(obj, disp, x)
			f.releaseF(x)
		} else if scalar.typ.isFloat() {
			x := f.materializeF(value)
			f.a.FStoreDisp(obj, disp, x, scalar.typ == mtF64)
			f.releaseF(x)
		} else {
			r := f.materialize(value)
			f.a.StoreIdx(obj, RSP, r, disp, scalar.size)
			f.release(r)
		}
		done()
		f.spillFloor = oldFloor
		return true
	}

	obj, done := f.emitDirectGCObject(object, typeIndex, gc.PayloadOffset, local, hasLocal)
	index := f.materialize(indexValue)
	f.a.MovRegReg32(index, index) // Wasm i32 indexes ignore dirty host-result high bits.
	f.pinned = f.pinned.add(index)
	tmp := f.allocReg(maskOf(obj, index))
	f.pinned = f.pinned.add(tmp)
	f.a.Load32(tmp, obj, 8)
	if logicalBoundsProven {
		f.a.AluRI(cmpDigit, tmp, int32(knownLength), false)
		f.trapIf(condNE, trapCastFailure)
		f.stats.peep("gc-array-known-bounds")
	} else {
		f.a.Cmp32(index, tmp)
		f.trapIf(condAE, trapBuiltin)
	}
	f.a.ImulRI(index, int32(scalar.size), true)
	f.a.Load32(tmp, obj, 4)
	end := f.allocReg(maskOf(obj, index, tmp))
	f.pinned = f.pinned.add(end)
	f.a.MovReg64(end, index)
	f.a.AluRI(0, end, int32(gc.PayloadOffset)+int32(scalar.size), true)
	f.a.Cmp64(end, tmp)
	f.trapIf(condA, trapCastFailure)
	f.pinned = f.pinned.remove(end)
	f.pinned = f.pinned.remove(tmp)
	if scalar.typ == mtV128 {
		x := f.materializeV128(value)
		f.mov128StoreIdx(obj, index, x, int32(gc.PayloadOffset))
		f.releaseF(x)
	} else if scalar.typ.isFloat() {
		x := f.materializeF(value)
		f.a.FStoreIdx(obj, index, x, int32(gc.PayloadOffset), scalar.typ == mtF64)
		f.releaseF(x)
	} else {
		r := f.materialize(value)
		f.a.StoreIdx(obj, index, r, int32(gc.PayloadOffset), scalar.size)
		f.release(r)
	}
	f.pinned = f.pinned.remove(index)
	f.release(index)
	done()
	f.spillFloor = oldFloor
	return true
}
