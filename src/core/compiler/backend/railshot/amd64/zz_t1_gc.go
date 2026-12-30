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
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	x64 "github.com/wago-org/wago/src/core/encoder/amd64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
	"math"
	"sort"
)

const (
	gcArrayAllocDefault        uint32 = 16
	gcArrayGet                 uint32 = 17
	gcArrayGetS                uint32 = 18
	gcArrayGetU                uint32 = 19
	gcArraySet                 uint32 = 20
	gcArrayLen                 uint32 = 21
	gcArrayAllocFixed          uint32 = 22
	gcArrayAllocUniform        uint32 = 23
	gcArrayAllocData           uint32 = 24
	gcArrayAllocElem           uint32 = 25
	gcArrayDropElem            uint32 = 26
	gcArrayFill                uint32 = 27
	gcArrayCopy                uint32 = 28
	gcArrayInitData            uint32 = 29
	gcArrayInitElem            uint32 = 30
	gcArrayAllocFixedV128Spill uint32 = 31
	gcArrayAllocDefaultNative  uint32 = 32
	gcArrayAllocUniformNative  uint32 = 33
	gcArrayAllocFixedNative    uint32 = 34
	gcArrayCheckDefault        uint32 = 36
	gcArrayCheckUniform        uint32 = 37
	gcArrayCheckData           uint32 = 38
	gcArrayCheckFixed          uint32 = 39
)

func (f *zT1Body) emitGCArray(sub uint32, r *wasm.Reader) error {
	if !f.gcArrayHelpers {
		return fmt.Errorf("amd64: unsupported staged array opcode %d without GC array helpers", sub)
	}
	switch sub {
	case 6: // array.new typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: array.new type %d is unavailable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if valueType.Kind() != wasm.ValRef {
			if deadUse := f.checkedDeadGCConstructorUse(r, true); deadUse != checkedDeadGCNone {
				f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
				if err := f.callGCStructHelper(gcArrayCheckUniform, []wasm.ValType{valueType, wasm.I32, wasm.I32}, deadGCReservationResults(typeIndex, deadUse)); err != nil {
					return err
				}
				f.finishCheckedDeadGCConstructor(r, deadUse)
				return nil
			}
		}
		fill, fuseFill := f.matchGCArrayNewFill(r, typeIndex, field)
		if fuseFill {
			fill.replaceInitializer(f)
		}
		freshValue, freshOK := f.gcFreshArray16Candidate(typeIndex, field)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		helper := uint32(gcArrayAllocUniform)
		if f.gcV6ABI {
			f.v6ArrayType = typeIndex + 1
		} else {
			if layout, native := nativeGCArrayLayout(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc), f.m, typeIndex); native {
				length, bytes, static := nativeGCStaticArraySize(f.zT1Fn, layout)
				if !static || bytes <= uint64(gc.NativeArrayAllocMaxBytes) {
					f.nativeArrayAlloc = gcArrayAllocStubSite{typeIndex: typeIndex, count: length, mode: gcArrayNativeUniform, dynamic: !static}
					helper = gcArrayAllocUniformNative
				}
			}
		}
		if err := f.callGCStructHelper(helper, []wasm.ValType{valueType, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		if freshOK {
			f.setGCFreshStructFact(gcFreshStructFact{objectLocal: -1, typeIndex: typeIndex, value: freshValue})
		}
		if fuseFill {
			fill.finish(f, r)
		} else {
			f.skipProvedGCAllocationCast(r, typeIndex)
		}
		return nil
	case 10: // array.new_elem typeidx elemidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		elemIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Storage().Val().Kind() != wasm.ValRef {
			return fmt.Errorf("amd64: array.new_elem type %d is not a reference array", typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(elemIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if err := f.callGCStructHelper(gcArrayAllocElem, []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		return nil
	case 9: // array.new_data typeidx dataidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		dataIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: array.new_data type %d is unavailable", typeIndex)
		}
		if field.Storage().Val().Kind() == wasm.ValRef || (field.Storage().Packed() && field.Storage().Pack() != wasm.PackI8 && field.Storage().Pack() != wasm.PackI16) {
			return fmt.Errorf("amd64: array.new_data type %d has unsupported storage", typeIndex)
		}
		deadUse := f.checkedDeadGCConstructorUse(r, true)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(dataIndex)})
		if deadUse != checkedDeadGCNone {
			if err := f.callGCStructHelper(gcArrayCheckData, []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, deadGCReservationResults(typeIndex, deadUse)); err != nil {
				return err
			}
			f.finishCheckedDeadGCConstructor(r, deadUse)
			return nil
		}
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if err := f.callGCStructHelper(gcArrayAllocData, []wasm.ValType{wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		return nil
	case 8: // array.new_fixed typeidx length
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		count, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: array.new_fixed type %d is unavailable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if deadUse := f.checkedDeadGCConstructorUse(r, valueType.Kind() != wasm.ValRef); deadUse != checkedDeadGCNone {
			if err := f.reserveDeadGCFixedArrayConstructor(typeIndex, count, deadUse); err != nil {
				return err
			}
			f.finishCheckedDeadGCConstructor(r, deadUse)
			return nil
		}
		valueSlots := funcTypeSlots([]wasm.ValType{valueType})
		if uint64(count)*uint64(valueSlots)+2 > maxSyncHostSlots {
			result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
			return f.callGCArrayFixedSpill(typeIndex, count, result)
		}
		params := make([]wasm.ValType, 0, int(count)+2)
		for i := uint32(0); i < count; i++ {
			params = append(params, valueType)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(count)})
		params = append(params, wasm.I32, wasm.I32)
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		helper := uint32(gcArrayAllocFixed)
		if !f.gcV6ABI {
			if layout, native := nativeGCArrayLayout(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc), f.m, typeIndex); native {
				bytes := uint64(gc.PayloadOffset) + uint64(count)*uint64(layout.elemSize)
				bytes = (bytes + 7) &^ 7
				if bytes <= uint64(gc.NativeArrayAllocMaxBytes) {
					f.nativeArrayAlloc = gcArrayAllocStubSite{typeIndex: typeIndex, count: count, mode: gcArrayNativeFixed}
					helper = gcArrayAllocFixedNative
				}
			}
		}
		if err := f.callGCStructHelper(helper, params, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		return nil
	case 7: // array.new_default typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		if _, ok := f.stagedArrayType(typeIndex); !ok {
			return fmt.Errorf("amd64: array.new_default type %d is unavailable", typeIndex)
		}
		if deadUse := f.checkedDeadGCConstructorUse(r, true); deadUse != checkedDeadGCNone {
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
			if err := f.callGCStructHelper(gcArrayCheckDefault, []wasm.ValType{wasm.I32, wasm.I32}, deadGCReservationResults(typeIndex, deadUse)); err != nil {
				return err
			}
			f.finishCheckedDeadGCConstructor(r, deadUse)
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		helper := uint32(gcArrayAllocDefault)
		if f.gcV6ABI {
			f.v6ArrayType = typeIndex + 1
		} else if layout, native := nativeGCDefaultArrayLayout(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc), f.m, typeIndex); native && (!layout.ref || layout.nullable) {
			if length, bytes, static := nativeGCStaticArraySize(f.zT1Fn, layout); static && bytes <= uint64(gc.NativeLargeArrayAllocMaxBytes) {
				f.nativeArrayAlloc = gcArrayAllocStubSite{typeIndex: typeIndex, count: length, mode: gcArrayNativeDefault, large: bytes > uint64(gc.NativeArrayAllocMaxBytes)}
				helper = gcArrayAllocDefaultNative
			} else if !static {
				f.nativeArrayAlloc = gcArrayAllocStubSite{typeIndex: typeIndex, mode: gcArrayNativeDefault, dynamic: true}
				helper = gcArrayAllocDefaultNative
			}
		}
		if err := f.callGCStructHelper(helper, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		return nil
	case 11, 12, 13: // array.get / array.get_s / array.get_u
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: array.get type %d is unavailable", typeIndex)
		}
		helper := uint32(gcArrayGet)
		resultType := field.Storage().Val()
		if sub == 12 || sub == 13 {
			if !field.Storage().Packed() {
				return fmt.Errorf("amd64: array.get_s/u type %d is not packed", typeIndex)
			}
			resultType = wasm.I32
			if sub == 12 {
				helper = gcArrayGetS
			} else {
				helper = gcArrayGetU
			}
		} else if field.Storage().Packed() {
			return fmt.Errorf("amd64: plain array.get cannot access packed type %d", typeIndex)
		}
		if sub == 11 && f.tryForwardGCFreshArray16Get(typeIndex) {
			return nil
		}
		if f.gcV6ABI && f.emitV6DirectArrayGet(typeIndex, sub) {
			return nil
		}
		if !f.gcV6ABI && f.emitDirectGCArrayGet(typeIndex, helper, 0, 0, false) {
			return nil
		}
		if !f.gcV6ABI && sub == 11 && field.Storage().Val().Kind() == wasm.ValRef && gcFrameRefTypeInType(f.m, typeIndex, field.Storage().Val()) {
			if target, ok := f.stagedGCType(typeIndex); ok && target.Final {
				return f.emitNativeFinalArrayRefGet(typeIndex)
			}
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, wasm.I32}, []wasm.ValType{resultType})
	case 14: // array.set typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: array.set type %d is unavailable", typeIndex)
		}
		f.prepareGCFreshArraySet(field)
		if field.Mut() != wasm.Var {
			return fmt.Errorf("amd64: array.set type %d is immutable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if f.gcV6ABI && f.emitV6DirectArraySet(typeIndex) {
			return nil
		}
		if !f.gcV6ABI && f.emitDirectGCArraySet(typeIndex, 0, 0, false) {
			return nil
		}
		if !f.gcV6ABI {
			if target, found := f.stagedGCType(typeIndex); found && target.Final && field.Storage().Val().Kind() == wasm.ValRef && gcFrameRefTypeInType(f.m, typeIndex, field.Storage().Val()) {
				f.gcOpcodeBarrier = true
				f.stats.peep("gc-barrier-slow")
				return f.emitNativeCardSafeArrayRefSet(typeIndex, valueType)
			}
		}
		if field.Storage().Val().Kind() == wasm.ValRef {
			f.gcOpcodeBarrier = true
			f.stats.peep("gc-barrier-slow")
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if f.gcV6ABI {
			f.v6ArrayType = typeIndex + 1
		}
		return f.callGCStructHelper(gcArraySet, []wasm.ValType{object, wasm.I32, valueType, wasm.I32}, nil)
	case 15: // array.len
		if f.gcV6ABI && f.emitV6DirectArrayLen() {
			return nil
		}
		if !f.gcV6ABI {
			if typeIndex, ok := f.gcArrayLenParameterType(); ok && f.emitDirectGCArrayLen(typeIndex) {
				return nil
			}
		}
		object := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapArray), false))
		return f.callGCStructHelper(gcArrayLen, []wasm.ValType{object}, []wasm.ValType{wasm.I32})
	case 16: // array.fill typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var {
			return fmt.Errorf("amd64: array.fill type %d is unavailable or immutable", typeIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		helper := uint32(gcArrayFill)
		if f.gcV6ABI && f.emitV6DirectArrayFill(typeIndex) {
			return nil
		}
		if !f.gcV6ABI && (f.emitDirectGCArrayFill(typeIndex) || f.emitDynamicGCArrayFill(typeIndex)) {
			return nil
		}
		if field.Storage().Val().Kind() == wasm.ValRef && gcFrameRefTypeInType(f.m, typeIndex, field.Storage().Val()) {
			f.stats.peep("gc-barrier-slow")
			f.gcOpcodeBarrier = true
		} else {
			f.stats.peep("gc-barrier-none")
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, valueType, wasm.I32, wasm.I32}, nil)
	case 18: // array.init_data typeidx dataidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		dataIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var || (!field.Storage().Packed() && field.Storage().Val().Kind() == wasm.ValRef) {
			return fmt.Errorf("amd64: array.init_data type %d is unavailable", typeIndex)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(dataIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcArrayInitData, []wasm.ValType{object, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil)
	case 19: // array.init_elem typeidx elemidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		elemIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedArrayType(typeIndex)
		if !ok || field.Mut() != wasm.Var || field.Storage().Val().Kind() != wasm.ValRef {
			return fmt.Errorf("amd64: array.init_elem type %d is unavailable", typeIndex)
		}
		if gcFrameRefTypeInType(f.m, typeIndex, field.Storage().Val()) {
			f.gcOpcodeBarrier = true
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(elemIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		return f.callGCStructHelper(gcArrayInitElem, []wasm.ValType{object, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil)
	case 17: // array.copy dsttype srcType
		dstType, err := r.U32()
		if err != nil {
			return err
		}
		srcType, err := r.U32()
		if err != nil {
			return err
		}
		dstField, ok := f.stagedArrayType(dstType)
		if !ok || dstField.Mut() != wasm.Var {
			return fmt.Errorf("amd64: array.copy destination type %d is unavailable or immutable", dstType)
		}
		if _, ok := f.stagedArrayType(srcType); !ok {
			return fmt.Errorf("amd64: array.copy source type %d is unavailable", srcType)
		}
		if f.gcV6ABI && f.emitV6DirectArrayCopy(dstType, srcType) {
			return nil
		}
		if !f.gcV6ABI && (f.emitDirectGCArrayCopy(dstType, srcType) || f.emitDynamicGCArrayCopy(dstType, srcType)) {
			return nil
		}
		if dstField.Storage().Val().Kind() == wasm.ValRef && gcFrameRefTypeInType(f.m, dstType, dstField.Storage().Val()) {
			f.gcOpcodeBarrier = true
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(dstType)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(srcType)})
		dst := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: dstType}), false))
		src := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: srcType}), false))
		return f.callGCStructHelper(gcArrayCopy, []wasm.ValType{dst, wasm.I32, src, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, nil)
	default:
		return fmt.Errorf("amd64: unsupported staged array opcode %d", sub)
	}
}

// callGCArrayFixedSpill handles fixed constructors whose flattened values do
// not fit in the inline synchronous control frame. The values are
// already resident in contiguous canonical foreign-stack spill slots. Pass one
// off-heap pointer to those slots, then discard the logical operands after the
// helper returns the constructed reference. The parked helper copies the bytes
// before native execution resumes; no Go pointer enters native state.
func (f *zT1Body) callGCArrayFixedSpill(typeIndex, count uint32, resultType wasm.ValType) error {
	roots := f.rootsBottomToTop()
	if uint64(count) > uint64(len(roots)) {
		return fmt.Errorf("amd64: array.new_fixed count %d exceeds operand depth %d", count, len(roots))
	}
	first := len(roots) - int(count)
	firstSlot := 0
	for i := 0; i < first; i++ {
		typ := roots[i].st.typ
		if roots[i].isDeferred() && roots[i].valueType() != mtNone {
			typ = roots[i].valueType()
		}
		firstSlot += typ.stackSlots()
	}
	f.flush()
	ptr := f.allocReg(0)
	f.a.LeaRsp(ptr, f.spillOff(firstSlot))
	f.pushReg(ptr, mtI64)
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(count)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	if err := f.callGCStructHelper(gcArrayAllocFixedV128Spill, []wasm.ValType{wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{resultType}); err != nil {
		return err
	}
	resultValue := f.popValue()
	// Removing constructor operands must not erase the helper result's root.
	resultIsRoot := resultValue.st.hasGCRoot()
	result := f.materialize(resultValue)
	for i := uint32(0); i < count; i++ {
		f.popValue()
	}
	value := f.pushReg(result, mtI64)
	f.setStackGCRoot(value, resultIsRoot)
	return nil
}

func nativeGCStaticArraySize(f *zT1Fn, layout nativeGCArrayAllocLayout) (length uint32, objectBytes uint64, ok bool) {
	if f == nil || f.s == nil {
		return 0, 0, false
	}
	value := f.s.back()
	if value != nil {
		value = f.s.prev(value) // trailing type-index constant was pushed before admission
	}
	if value == nil || !value.isValue() || value.st.kind != stConst || value.st.typ != mtI32 {
		return 0, 0, false
	}
	length = uint32(value.st.cval)
	objectBytes = uint64(gc.PayloadOffset) + uint64(length)*uint64(layout.elemSize)
	objectBytes = (objectBytes + 7) &^ 7
	return length, objectBytes, objectBytes <= uint64(^uint32(0))
}

func stagedArrayType(m *wasm.Module, typeIndex uint32) (wasm.FieldType, bool) {
	if m == nil {
		return wasm.FieldType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub.Comp.Array, sub.Comp.Kind == wasm.CompArray
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.FieldType{}, false
}

// gcArrayLenParameterType recovers only the root function's declared parameter
// type. Inlined locals use a separate index space and must keep the helper path.
func (f *zT1Body) gcArrayLenParameterType() (uint32, bool) {
	if !gcSharedStubsEnabled || f.inlineDepth != 0 || f.localBase != 0 || f.ft == nil {
		return 0, false
	}
	local, ok := gcLocalProvenance(f.s.back())
	if !ok || local < 0 || local >= len(f.ft.Params) {
		return 0, false
	}
	typ := f.ft.Params[local]
	if typ.Kind() != wasm.ValRef {
		return 0, false
	}
	heap := typ.Ref().Heap()
	if heap.Kind() != wasm.HeapTypeIndex || heap.Type().Rec {
		return 0, false
	}
	return heap.Type().Index, true
}

// Up to four numeric elements can be loaded before the stores without an overlap
// branch, payload buffer, or loop. Other copies use the bounded wide lowering
// when eligible, or retain the Go copy helper.
func (f *zT1Body) emitDirectGCArrayCopy(dstType, srcType uint32) bool {
	if !gcSharedStubsEnabled {
		return false
	}
	dstScalar, dstFinal, dstOK := f.directGCArrayLayout(dstType)
	srcScalar, srcFinal, srcOK := f.directGCArrayLayout(srcType)
	countRoot := f.s.back()
	if !dstOK || !srcOK || !dstFinal || !srcFinal || dstScalar != srcScalar ||
		countRoot == nil || countRoot.elemKind() != ekValue || countRoot.st.kind != stConst || countRoot.st.typ != mtI32 {
		return false
	}
	count := uint32(countRoot.st.cval)
	if count > 4 {
		return false
	}
	f.flush()
	oldFloor := f.spillFloor
	savedDst := f.allocSpillSlots(1)
	f.spillFloor = savedDst + 1
	f.popValue() // constant count
	srcIndexValue := f.popValue()
	srcValue := f.popValue()
	dstIndexValue := f.popValue()
	dstValue := f.popValue()

	// Resolve both typed objects before range checks, matching helper trap order.
	// The copy-only resolver also proves that ObjHeader.Size fits the handle.
	dst := f.emitSharedCheckedGCObjectPinned(dstValue, dstType, gc.PayloadOffset, gcSharedStubResolveBoundedObject)
	f.stats.addGCHandleResolution()
	f.a.Store64(RSP, f.spillOff(savedDst), dst)
	f.pinned = f.pinned.remove(dst)
	src := f.emitSharedCheckedGCObjectPinned(srcValue, srcType, gc.PayloadOffset, gcSharedStubResolveBoundedObject)
	f.stats.addGCHandleResolution()
	dst = f.allocReg(maskOf(src))
	f.a.Load64(dst, RSP, f.spillOff(savedDst))
	f.pinned = f.pinned.add(dst)
	dstIndex := f.materialize(dstIndexValue)
	f.a.MovRegReg32(dstIndex, dstIndex)
	f.pinned = f.pinned.add(dstIndex)
	srcIndex := f.materialize(srcIndexValue)
	f.a.MovRegReg32(srcIndex, srcIndex)
	f.pinned = f.pinned.add(srcIndex)
	tmp := f.allocReg(maskOf(dst, src, dstIndex, srcIndex))
	f.pinned = f.pinned.add(tmp)
	rangeTrap := condA
	if count == 1 {
		rangeTrap = condAE
	}
	for _, pair := range [2][2]Reg{{dst, dstIndex}, {src, srcIndex}} {
		if count >= 2 {
			// The zero-extended i32 index plus the small count cannot overflow 64 bits.
			// Keep the exclusive end for both logical and physical bounds.
			f.a.AluRI(0, pair[1], int32(count), true)
			f.a.Load32(tmp, pair[0], 8)
			f.a.Cmp64(pair[1], tmp)
			f.trapIf(condA, trapBuiltin)
		} else {
			f.a.Load32(tmp, pair[0], 8)
			f.a.Cmp32(pair[1], tmp)
			f.trapIf(rangeTrap, trapBuiltin)
		}
	}
	if count != 0 {
		required := int32(gc.PayloadOffset) + int32(count)*int32(dstScalar.size)
		if count >= 2 {
			required = int32(gc.PayloadOffset)
		}
		for _, pair := range [2][2]Reg{{dst, dstIndex}, {src, srcIndex}} {
			switch dstScalar.size {
			case 2:
				f.a.ShiftImm(4, pair[1], 1, true)
			case 4, 8:
				f.a.ImulRI(pair[1], int32(dstScalar.size), true)
			}
			f.a.AluRI(0, pair[1], required, true)
			f.a.Load32(tmp, pair[0], 4)
			f.a.Cmp64(pair[1], tmp)
			f.trapIf(condA, trapCastFailure)
		}
		// Address registers are separate from the cached base-object certificate.
		f.a.Add64(dstIndex, dst)
		f.a.Add64(srcIndex, src)
		firstDisp := -int32(count) * int32(dstScalar.size)
		if int32(count)*int32(dstScalar.size) == 16 {
			x := f.allocFReg(0)
			f.mov128LoadIdx(x, srcIndex, RSP, firstDisp)
			f.mov128StoreIdx(dstIndex, RSP, x, firstDisp)
			f.releaseF(x)
		} else {
			values := [4]Reg{tmp}
			used := maskOf(dst, src, dstIndex, srcIndex, tmp)
			for i := 1; i < int(count); i++ {
				values[i] = f.allocReg(used)
				used = used.add(values[i])
			}
			for i := range int(count) {
				disp := firstDisp + int32(i)*int32(dstScalar.size)
				f.a.LoadIdx(values[i], srcIndex, RSP, disp, dstScalar.size, false, dstScalar.size == 8)
			}
			for i := range int(count) {
				disp := firstDisp + int32(i)*int32(dstScalar.size)
				f.a.StoreIdx(dstIndex, RSP, values[i], disp, dstScalar.size)
			}
			for i := 1; i < int(count); i++ {
				f.release(values[i])
			}
		}
	}
	f.pinned = f.pinned.remove(tmp).remove(srcIndex).remove(dstIndex).remove(dst)
	f.release(tmp)
	f.release(srcIndex)
	f.release(dstIndex)
	f.release(dst)
	f.pinned = f.pinned.remove(src)
	f.spillFloor = oldFloor
	f.stats.peep("gc-array-native-copy")
	return true
}

// Bound both emitted code and compile work for the common short numeric fill.
const directGCArrayFillMaxStores = 16
const directGCArrayFillMaxBytes = 64

func directGCArrayFillCount(count uint32, size int) bool {
	return count <= directGCArrayFillMaxStores && uint64(count)*uint64(size) <= directGCArrayFillMaxBytes
}

func (f *zT1Body) emitDirectGCArrayFill(typeIndex uint32) bool {
	scalar, final, ok := f.directGCArrayLayout(typeIndex)
	countRoot := f.s.back()
	if !ok || !final || countRoot == nil || countRoot.elemKind() != ekValue || countRoot.st.kind != stConst || countRoot.st.typ != mtI32 {
		return false
	}
	count := uint32(countRoot.st.cval)
	if !directGCArrayFillCount(count, scalar.size) {
		return false
	}
	valueRoot := f.s.prev(f.s.baseOfValentBlock(countRoot))
	indexRoot := f.s.prev(f.s.baseOfValentBlock(valueRoot))
	local, hasLocal := gcLocalProvenance(f.s.prev(f.s.baseOfValentBlock(indexRoot)))
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	f.popValue() // constant count
	value := f.popValue()
	indexValue := f.popValue()
	object := f.popValue()
	bytes := count * uint32(scalar.size)
	required := uint32(gc.PayloadOffset) + bytes
	obj, done := f.emitDirectGCObject(object, typeIndex, uint32(gc.PayloadOffset), local, hasLocal)
	index := f.materialize(indexValue)
	f.a.MovRegReg32(index, index)
	f.pinned = f.pinned.add(index)
	tmp := f.allocReg(maskOf(obj, index))
	f.pinned = f.pinned.add(tmp)
	// Subtract before comparing so an i32 index/count sum cannot wrap.
	f.a.Load32(tmp, obj, 8)
	f.a.AluRI(cmpDigit, tmp, int32(count), false)
	f.trapIf(condB, trapBuiltin)
	f.a.AluRI(5, tmp, int32(count), false)
	f.a.Cmp32(index, tmp)
	f.trapIf(condA, trapBuiltin)
	if count != 0 {
		f.a.ImulRI(index, int32(scalar.size), true)
		// Prove the complete physical range before writing. Check the header
		// minimum explicitly: the inline resolver checks the handle extent.
		f.a.Load32(tmp, obj, 4)
		f.a.AluRI(cmpDigit, tmp, int32(required), false)
		f.trapIf(condB, trapCastFailure)
		f.a.AluRI(5, tmp, int32(required), true)
		f.a.Cmp64(index, tmp)
		f.trapIf(condA, trapCastFailure)
	}
	f.pinned = f.pinned.remove(tmp)
	f.release(tmp)
	if count != 0 {
		if scalar.typ.isFloat() {
			x := f.materializeF(value)
			for i := uint32(0); i < count; i++ {
				f.a.FStoreIdx(obj, index, x, int32(gc.PayloadOffset+i*uint32(scalar.size)), scalar.typ == mtF64)
			}
			f.releaseF(x)
		} else {
			r := f.materialize(value)
			for i := uint32(0); i < count; i++ {
				f.a.StoreIdx(obj, index, r, int32(gc.PayloadOffset+i*uint32(scalar.size)), scalar.size)
			}
			f.release(r)
		}
	} else {
		f.releaseDroppedValue(value)
	}
	f.pinned = f.pinned.remove(index)
	f.release(index)
	done()
	f.spillFloor = oldFloor
	f.stats.peep("gc-array-native-fill")
	return true
}

// emitDynamicGCArrayFill checks the complete logical and physical range before
// writing numeric elements. The kernel uses bounded code for all lengths.
func (f *zT1Body) emitDynamicGCArrayFill(typeIndex uint32) bool {
	scalar, final, ok := f.directGCArrayLayout(typeIndex)
	if !gcSharedStubsEnabled || !ok || !final {
		return false
	}
	f.flush()
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	count := f.popValue()
	value := f.popValue()
	index := f.popValue()
	object := f.popValue()
	countSlot, valueSlot, indexSlot := count.st.slotIndex(), value.st.slotIndex(), index.st.slotIndex()
	obj := f.emitSharedCheckedGCObjectPinned(object, typeIndex, gc.PayloadOffset, gcSharedStubResolveBoundedObject)
	f.stats.addGCHandleResolution()
	f.a.MovReg64(R8, obj)
	f.pinned = f.pinned.remove(obj)
	vec := f.allocFReg(0) // any spill must occur before the zero-count branch
	f.a.Load32(RCX, RSP, f.spillOff(countSlot))
	f.a.Load32(RDI, RSP, f.spillOff(indexSlot))
	// The sum of two zero-extended i32 values fits in 64 bits.
	f.a.MovReg64(RDX, RDI)
	f.a.Add64(RDX, RCX)
	f.a.Load32(RAX, R8, 8)
	f.a.Cmp64(RDX, RAX)
	f.trapIf(condA, trapBuiltin)
	f.a.TestSelf(RCX, false)
	zero := f.a.JccPlaceholder(condE)
	f.a.ImulRI(RDX, int32(scalar.size), true)
	f.a.AluRI(0, RDX, int32(gc.PayloadOffset), true)
	f.a.Load32(RAX, R8, 4)
	f.a.Cmp64(RDX, RAX)
	f.trapIf(condA, trapCastFailure)
	f.a.ImulRI(RDI, int32(scalar.size), true)
	f.a.Add64(RDI, R8)
	f.a.AluRI(0, RDI, int32(gc.PayloadOffset), true)
	f.a.ImulRI(RCX, int32(scalar.size), true)
	// Read raw scalar bits, including floating-point NaNs, from canonical slots.
	f.a.Load64(RAX, RSP, f.spillOff(valueSlot))
	switch scalar.size {
	case 1:
		f.a.AluRI(4, RAX, 0xff, false)
		f.a.MovImm64(RDX, 0x0101010101010101)
		f.a.IMul(RAX, RDX, true)
	case 2:
		f.a.AluRI(4, RAX, 0xffff, false)
		f.a.MovImm64(RDX, 0x0001000100010001)
		f.a.IMul(RAX, RDX, true)
	case 4:
		f.a.MovRegReg32(RAX, RAX)
		f.a.MovReg64(RDX, RAX)
		f.a.ShiftImm(4, RDX, 32, true)
		f.a.AluRR(0x09, RAX, RDX, true)
	}
	// Large fills use the fast string engine. Preserve the subword tail.
	f.a.AluRI(cmpDigit, RCX, 512, true)
	vector := f.a.JccPlaceholder(condB)
	f.a.MovReg64(RDX, RCX)
	f.a.AluRI(4, RDX, 7, true)
	f.a.ShiftImm(5, RCX, 3, true)
	f.a.RepStosq()
	f.a.MovReg64(RCX, RDX)
	stringTail := f.a.JmpPlaceholder()
	f.a.PatchRel32(vector, f.a.Len())
	f.a.MovGprToXmm(vec, RAX, true)
	f.a.Punpcklqdq(vec, vec)
	f.a.AluRI(cmpDigit, RCX, 64, true)
	short := f.a.JccPlaceholder(condB)
	loop64 := f.a.Len()
	for _, offset := range []int32{-16, -32, -48, -64} {
		f.mov128StoreIdx(RDI, RCX, vec, offset)
	}
	f.a.AluRI(5, RCX, 64, true)
	f.a.AluRI(cmpDigit, RCX, 64, true)
	f.a.PatchRel32(f.a.JccPlaceholder(condAE), loop64)
	f.a.PatchRel32(short, f.a.Len())
	f.a.AluRI(cmpDigit, RCX, 16, true)
	tail := f.a.JccPlaceholder(condB)
	loop16 := f.a.Len()
	f.mov128StoreIdx(RDI, RCX, vec, -16)
	f.a.AluRI(5, RCX, 16, true)
	f.a.AluRI(cmpDigit, RCX, 16, true)
	f.a.PatchRel32(f.a.JccPlaceholder(condAE), loop16)
	f.a.PatchRel32(tail, f.a.Len())
	f.a.PatchRel32(stringTail, f.a.Len())
	f.a.TestSelf(RCX, true)
	done := f.a.JccPlaceholder(condE)
	loopScalar := f.a.Len()
	f.a.StoreIdx(RDI, RCX, RAX, -int32(scalar.size), scalar.size)
	f.a.AluRI(5, RCX, int32(scalar.size), true)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loopScalar)
	f.a.PatchRel32(done, f.a.Len())
	f.a.PatchRel32(zero, f.a.Len())
	f.releaseF(vec)
	f.releaseDroppedValue(count)
	f.releaseDroppedValue(value)
	f.releaseDroppedValue(index)
	f.spillFloor = oldFloor
	f.stats.peep("gc-array-native-fill-dynamic")
	return true
}

func (f *zT1Body) gcArrayFillReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	return shared.MatchGCArrayFillReduction(
		code,
		len(f.localType),
		func(idx uint32) bool { return f.localType[idx] == mtI64 },
		func(idx uint32) bool { return f.localType[idx] == mtI32 },
		f.stagedArraySubtype,
	)
}

// gcFreshArray16Candidate reuses the compact fresh-struct fact for the exact
// uniform-array shape used by the public GC benchmarks. The component kind in
// the module type distinguishes array facts from struct facts without another
// retained tag or compiler field.
func (f *zT1Body) gcFreshArray16Candidate(typeIndex uint32, field wasm.FieldType) (storage, bool) {
	typ, ok := f.stagedGCType(typeIndex)
	if !ok || !typ.Final || typ.Comp.Kind != wasm.CompArray || field.Storage().Packed() {
		return storage{}, false
	}
	if valueType := field.Storage().Val(); valueType.Kind() != wasm.ValNum || valueType.Num() != wasm.NumI32 {
		return storage{}, false
	}
	if _, ok := directGCScalarStorage(field.Storage()); !ok {
		return storage{}, false
	}
	length := f.s.back()
	if length == nil || !length.isValue() || length.st.kind != stConst || length.st.typ != mtI32 || uint32(length.st.cval) != 16 {
		return storage{}, false
	}
	value := f.s.prev(f.s.baseOfValentBlock(length))
	if value == nil || !value.isValue() {
		return storage{}, false
	}
	forward := value.st
	switch forward.kind {
	case stLocalRef, stLocalReg:
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return storage{}, false
	}
	return forward, true
}

func (f *zT1Body) tryForwardGCFreshArray16Get(typeIndex uint32) bool {
	fact, ok := f.getGCFreshStructFact()
	if !ok || typeIndex != fact.typeIndex {
		f.invalidateGCFreshStructFact()
		return false
	}
	typ, ok := f.stagedGCType(typeIndex)
	if !ok || typ.Comp.Kind != wasm.CompArray {
		f.invalidateGCFreshStructFact()
		return false
	}
	index := f.s.back()
	object := f.s.prev(f.s.baseOfValentBlock(index))
	local, ok := gcLocalProvenance(object)
	if !ok || local != fact.objectLocal || !f.s.gcI32Mask15(index) {
		f.invalidateGCFreshStructFact()
		return false
	}
	f.dropValue() // bounded, nontrapping index mask
	f.dropValue() // unchanged fresh object local
	f.pushGCForwardedValue(fact.value)
	f.invalidateGCFreshStructFact()
	f.stats.peep("gc-fresh-array-get-forward")
	return true
}

func (s *stack) gcI32Mask15(root *elem) bool {
	if root == nil || !root.isDeferred() || root.deferredOp() != opAnd || root.valueType() != mtI32 {
		return false
	}
	return gcI32Mask15Leaves(s.child0(root), s.child1(root)) || gcI32Mask15Leaves(s.child1(root), s.child0(root))
}

func gcI32Mask15Leaves(value, mask *elem) bool {
	if value == nil || mask == nil || !value.isValue() || !mask.isValue() ||
		value.st.typ != mtI32 || mask.st.kind != stConst || mask.st.typ != mtI32 || uint32(mask.st.cval) != 15 {
		return false
	}
	return value.st.kind == stLocalRef || value.st.kind == stLocalReg
}

// A reference-array store can only retain the fresh numeric array as a value;
// it cannot mutate that array. Any scalar-array store may target it and kills
// the fact conservatively before lowering the write.
func (f *zT1Body) prepareGCFreshArraySet(target wasm.FieldType) {
	fact, ok := f.getGCFreshStructFact()
	if !ok {
		return
	}
	typ, found := f.stagedGCType(fact.typeIndex)
	if found && typ.Comp.Kind == wasm.CompArray && target.Storage().Val().Kind() != wasm.ValRef {
		f.invalidateGCFreshStructFact()
	}
}

// arrayLenShortcut consumes the already-canonical helper argument. Validation
// proved arrayref; the shared resolver checks representation, liveness and both
// handle/header extents. Failed checks retain the helper's precise traps.
func (f *zT1Body) arrayLenShortcut() int {
	f.a.Load64(RAX, R8, hcArgs)
	f.a.MovImm32(RCX, int32(gc.HeaderSize))
	if regallocCheckEnabled {
		f.checkCallClobber()
	}
	site := f.a.CallRel32()
	f.relocs = append(f.relocs, f.newGCStubCallReloc(site, gcSharedStubResolveArrayObject))
	f.stats.call("gcnative-leaf")
	f.a.TestSelf(RDX, false)
	f.stats.peep("gc-array-len-native")
	return f.a.JccPlaceholder(condE)
}

func (f *zT1Body) gcArrayReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, 0, false
		}
	}
	return shared.MatchGCArrayReduction(code, len(f.localType), f.stagedArraySubtype)
}

var gcPrivateSinkDropEnabled = true

func validateGCBodyViews(m *wasm.Module, views map[uint32]codegen.GCBodyView) error {
	for index, view := range views {
		local := int(index) - m.ImportedFuncCount()
		if local < 0 || local >= len(m.Code) {
			return fmt.Errorf("GC body view: function %d unavailable", index)
		}
		c := m.Code[local]
		if !view.BodyProof.Matches(c.BodyBytes) {
			return fmt.Errorf("GC body view: stale function %d body proof", index)
		}
		if len(view.Constructors) == 0 || len(view.Constructors) > 32 || len(view.Origins) == 0 || view.Origins[0].NewPC != 0 {
			return fmt.Errorf("GC body view: invalid record bounds")
		}
		for i, o := range view.Origins {
			if int(o.NewPC) >= len(c.BodyBytes) || (i > 0 && view.Origins[i-1].NewPC >= o.NewPC) {
				return fmt.Errorf("GC body view: unordered source origins")
			}
		}
		classifier := wasm.NewModuleInstructionClassifier(m, true)
		r := wasm.NewReader(c.BodyBytes)
		seen := 0
		sinks := map[uint32]bool{}
		for _, cert := range view.Constructors {
			sinks[cert.Sink] = true
		}
		for r.HasNext() {
			pc := uint32(r.Offset())
			op, e := r.Byte()
			if e != nil {
				return e
			}
			var im wasm.InstructionImmediate
			if e = classifier.ClassifyInto(r, op, &im); e != nil {
				return e
			}
			if (op == 0x20 || op == 0x22) && sinks[im.Index] {
				return fmt.Errorf("GC body view: sink local is read")
			}
			if cert, ok := view.Constructors[pc]; ok {
				if im.Kind != wasm.InstrStructNew || im.Index != cert.Type {
					return fmt.Errorf("GC body view: certificate is not its constructor")
				}
				next := *r
				set, e := next.Byte()
				if e != nil || set != 0x21 {
					return fmt.Errorf("GC body view: constructor has no sink")
				}
				slot, e := next.U32()
				if e != nil || slot != cert.Sink {
					return fmt.Errorf("GC body view: constructor sink mismatch")
				}
				seen++
			}
		}
		if seen != len(view.Constructors) {
			return fmt.Errorf("GC body view: certificate is not an instruction boundary")
		}
	}
	return nil
}

func (f *zT1Body) certifiedDeadConstructor(typ uint32, r *wasm.Reader) bool {
	if len(f.gcBodyViews) == 0 || f.wasmPC < f.tracePCBase {
		return false
	}
	view, ok := f.gcBodyViews[f.traceFuncIdx]
	if !ok {
		return false
	}
	cert, ok := view.Constructors[f.wasmPC-f.tracePCBase]
	if !ok || cert.Type != typ {
		return false
	}
	next := *r
	op, e := next.Byte()
	if e != nil || op != 0x21 {
		return false
	}
	slot, e := next.U32()
	if e != nil || slot != cert.Sink {
		return false
	}
	f.stats.peep("gc-private-result-charge")
	return true
}

func (f *zT1Fn) gcBodySourcePC() (uint32, uint32) {
	view, ok := f.gcBodyViews[f.traceFuncIdx]
	if !ok || f.wasmPC < f.tracePCBase {
		return f.traceFuncIdx, f.wasmPC
	}
	pc := f.wasmPC - f.tracePCBase
	i := sort.Search(len(view.Origins), func(i int) bool { return view.Origins[i].NewPC > pc }) - 1
	if i < 0 {
		return f.traceFuncIdx, f.wasmPC
	}
	o := view.Origins[i]
	old := o.OldPC
	if o.Linear {
		old += pc - o.NewPC
	}
	return o.OldFunction, old
}

// certifiedUnreadGCSink is valid only after validateGCBodyViews has proved that
// no local.get or local.tee reads this sink anywhere in the exact certified body.
// The constructor and its trapping operands already ran; dropping the result
// avoids a store that cannot contribute to any later source value or GC root.
func (f *zT1Body) certifiedUnreadGCSink(local int) bool {
	if len(f.gcBodyViews) == 0 || local < f.localBase {
		return false
	}
	view, ok := f.gcBodyViews[f.traceFuncIdx]
	if !ok {
		return false
	}
	sourceLocal := uint32(local - f.localBase)
	for _, cert := range view.Constructors {
		if cert.Sink == sourceLocal {
			return true
		}
	}
	return false
}

type checkedDeadGCUse uint8

const (
	checkedDeadGCNone checkedDeadGCUse = iota
	checkedDeadGCImmediate
	checkedDeadGCNested
)

// checkedDeadGCConstructorUse recognizes constructors whose unreachable payload
// population can disappear only after a reservation helper preserves the real
// allocation plus size/segment/value traps. Immediate drops consume no future
// operand. Nested reservations are limited to payloads whose omitted writes
// cannot remove transitive roots before a later enclosing allocation.
func (f *zT1Body) checkedDeadGCConstructorUse(r *wasm.Reader, nestedPayloadSafe bool) checkedDeadGCUse {
	if !(buildfeatures.GC != 0 && f.opt(optDeadGCNew)) {
		return checkedDeadGCNone
	}
	if op, ok := r.Peek(); ok && op == 0x1a {
		return checkedDeadGCImmediate
	}
	if nestedPayloadSafe && f.gcConstructorFeedsDroppedTree(r) {
		return checkedDeadGCNested
	}
	return checkedDeadGCNone
}

func deadGCReservationResults(typeIndex uint32, use checkedDeadGCUse) []wasm.ValType {
	if use != checkedDeadGCNested {
		return nil
	}
	result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
	return []wasm.ValType{result}
}

func (f *zT1Body) reserveDeadGCStructConstructor(typeIndex uint32, operandN int, use checkedDeadGCUse) error {
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	if err := f.callGCStructHelper(gcStructReserveDead, []wasm.ValType{wasm.I32}, deadGCReservationResults(typeIndex, use)); err != nil {
		return err
	}
	if use == checkedDeadGCNested {
		f.discardGCConstructorOperandsBelowResult(operandN)
	} else {
		f.discardGCConstructorOperands(operandN)
	}
	return nil
}

func (f *zT1Body) reserveDeadGCFixedArrayConstructor(typeIndex, count uint32, use checkedDeadGCUse) error {
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(count)})
	if err := f.callGCStructHelper(gcArrayCheckFixed, []wasm.ValType{wasm.I32, wasm.I32}, deadGCReservationResults(typeIndex, use)); err != nil {
		return err
	}
	if use == checkedDeadGCNested {
		f.discardGCConstructorOperandsBelowResult(int(count))
	} else {
		f.discardGCConstructorOperands(int(count))
	}
	return nil
}

func (f *zT1Body) finishCheckedDeadGCConstructor(r *wasm.Reader, use checkedDeadGCUse) {
	if use == checkedDeadGCImmediate {
		op, err := r.Byte()
		if err != nil || op != 0x1a {
			panic("amd64: checked dead GC constructor lost following drop")
		}
	} else if use != checkedDeadGCNested {
		panic("amd64: invalid checked dead GC constructor use")
	}
	// The checked helper now performs the dropped allocation itself and therefore
	// records the constructor's real safepoint in callGCStructHelper.
	f.stats.peep("gc-dead-new")
	f.stats.peep("gc-dead-new-checked")
}

// gcConstructorFeedsDroppedTree recognizes a bounded postfix constructor tree.
// It tracks only how many values sit above the candidate; struct.new and
// array.new_fixed either combine that candidate into a new candidate or build a
// sibling value that a later container consumes. Dynamic array constructors are
// excluded because their checked dead path must validate the real initializer.
// Nested reservations retain their real compact result so every earlier child
// remains rooted across each later allocation exactly as in the source program.
func (f *zT1Body) gcConstructorFeedsDroppedTree(r *wasm.Reader) bool {
	look := *r
	above := 0
	const maxLookaheadInstructions = 32
	for range maxLookaheadInstructions {
		op, err := look.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x23, 0xd2: // local.get, global.get, ref.func
			if _, err := look.U32(); err != nil {
				return false
			}
			above++
		case 0x41: // i32.const
			if _, err := look.I32(); err != nil {
				return false
			}
			above++
		case 0x42: // i64.const
			if _, err := look.I64(); err != nil {
				return false
			}
			above++
		case 0x43: // f32.const
			if _, err := look.LEU32(); err != nil {
				return false
			}
			above++
		case 0x44: // f64.const
			if _, err := look.LEU64(); err != nil {
				return false
			}
			above++
		case 0xd0: // ref.null
			if _, _, err := readRefHeapTypeImmediate(&look); err != nil {
				return false
			}
			above++
		case 0xfd: // v128.const
			sub, err := look.U32()
			if err != nil || sub != 12 {
				return false
			}
			if _, err := look.Bytes(16); err != nil {
				return false
			}
			above++
		case 0xfb:
			sub, err := look.U32()
			if err != nil {
				return false
			}
			var operands int
			switch sub {
			case 0: // struct.new typeidx
				typeIndex, err := look.U32()
				if err != nil {
					return false
				}
				st, ok := f.stagedStructType(typeIndex)
				if !ok {
					return false
				}
				operands = len(st.Comp.Fields)
			case 1: // struct.new_default typeidx
				if _, err := look.U32(); err != nil {
					return false
				}
				operands = 0
			case 8: // array.new_fixed typeidx count
				if _, err := look.U32(); err != nil {
					return false
				}
				count, err := look.U32()
				if err != nil || uint64(count) > uint64(^uint(0)>>1) {
					return false
				}
				operands = int(count)
			default:
				return false
			}
			if operands > above {
				above = 0 // candidate was consumed and the constructor result replaces it.
			} else {
				above = above - operands + 1
			}
		case 0x1a: // drop
			if above == 0 {
				return true
			}
			above--
		default:
			return false
		}
	}
	return false
}

func (f *zT1Body) discardGCConstructorOperands(n int) {
	if n == 0 {
		return
	}
	roots := f.rootsBottomToTop()
	if n < 0 || n > len(roots) {
		panic("amd64: invalid dead GC constructor operand count")
	}
	dead := roots[len(roots)-n:]
	for _, root := range dead {
		if !f.treeDiscardable(root) {
			f.flush()
			for _, operand := range dead {
				f.erase(operand)
			}
			return
		}
	}
	for i := len(dead) - 1; i >= 0; i-- {
		f.discardTree(dead[i])
	}
}

func (f *zT1Body) discardGCConstructorOperandsBelowResult(n int) {
	if n == 0 {
		return
	}
	roots := f.rootsBottomToTop()
	if n < 0 || n+1 > len(roots) {
		panic("amd64: invalid dead GC constructor operand count")
	}
	dead := roots[len(roots)-n-1 : len(roots)-1]
	for _, root := range dead {
		if !f.treeDiscardable(root) {
			// Preserve deferred trap order. flush walks all roots bottom-to-top,
			// exactly like the constructor helper call this replaces.
			f.flush()
			for _, operand := range dead {
				f.erase(operand)
			}
			return
		}
	}
	for i := len(dead) - 1; i >= 0; i-- {
		f.discardTree(dead[i])
	}
}

// directGCScalar describes a pointer-free scalar storage location that can be
// accessed without entering the parked Go helper. Reference writes and v128
// storage use separate checked barrier/vector paths.
// Keep the shared-leaf path available for differential qualification.
var gcInlineCastsEnabled = true

func (f *zT1Body) inlineGCCastPreserveMask() uint8 {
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
	gcSharedStubTailAdapterReturnVoid
	gcSharedStubTailAdapterReturnGP
	gcSharedStubTailAdapterReturnF32
	gcSharedStubTailAdapterReturnF64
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

func (f *zT1Body) definedStaticTarget(typeIndex uint32) gcDefinedStaticTarget {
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

func (f *zT1Body) emitDirectGCObject(object *elem, localType, requiredBytes uint32, local int, hasLocal bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithStub(object, localType, requiredBytes, local, hasLocal, gcSharedStubNone, false)
}

func (f *zT1Body) emitDirectGCObjectWithSubtype(object *elem, localType, requiredBytes uint32, local int, hasLocal, subtype, retain bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithSubtypeCache(object, localType, requiredBytes, local, hasLocal, subtype, retain, false, 0)
}

func (f *zT1Body) emitDirectGCObjectWithSubtypeCache(object *elem, localType, requiredBytes uint32, local int, hasLocal, subtype, retain, spillCache bool, previousFloor int) (obj Reg, done func()) {
	kind := gcSharedStubNone
	if subtype {
		kind = gcSharedStubResolveSubtypeObject
	}
	return f.emitDirectGCObjectWithStubCache(object, localType, requiredBytes, local, hasLocal, kind, retain, spillCache, previousFloor)
}

// A nonzero kind selects a shared leaf without changing the ordinary exact
// resolver's crossover counts. Both paths can reuse the same extent proof.
func (f *zT1Body) emitDirectGCObjectWithStub(object *elem, localType, requiredBytes uint32, local int, hasLocal bool, kind gcSharedStubKind, retain bool) (obj Reg, done func()) {
	return f.emitDirectGCObjectWithStubCache(object, localType, requiredBytes, local, hasLocal, kind, retain, false, 0)
}

func (f *zT1Body) emitDirectGCObjectWithStubCache(object *elem, localType, requiredBytes uint32, local int, hasLocal bool, kind gcSharedStubKind, retain, spillCache bool, previousFloor int) (obj Reg, done func()) {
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

func (f *zT1Body) emitSharedCheckedGCObject(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind) (obj Reg, done func()) {
	obj = f.emitSharedCheckedGCObjectPinnedTrap(object, localType, requiredBytes, kind, trapNullReference)
	return obj, func() { f.pinned = f.pinned.remove(RAX) }
}

func (f *zT1Body) emitSharedCheckedGCObjectPinned(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind) Reg {
	return f.emitSharedCheckedGCObjectPinnedTrap(object, localType, requiredBytes, kind, trapNullReference)
}

func (f *zT1Body) emitSharedCheckedGCObjectPinnedTrap(object *elem, localType, requiredBytes uint32, kind gcSharedStubKind, nullTrap uint32) Reg {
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
func (f *zT1Body) emitCheckedGCObject(object *elem, localType, requiredBytes uint32) (obj Reg, done func()) {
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

func (f *zT1Body) emitNativeFinalCastArrayLen(typeIndex uint32, nullable bool) error {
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

func (f *zT1Body) emitNativeDefinedCast(typeIndex uint32, nullable, exact, trustStored bool) error {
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

func (f *zT1Body) emitNativeDefinedTest(typeIndex uint32, nullable bool) error {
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

func (f *zT1Body) emitNativeFinalCastStructFieldAddress(typeIndex, required uint32, nullable bool) error {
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
func (f *zT1Body) emitNativeFinalCastStructResolvedFieldAddress(typeIndex, fieldOffset, fieldBytes uint32, nullable, cache bool) (Reg, error) {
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

func (f *zT1Body) emitNativeFinalCastStructRefGet(typeIndex, fieldOffset uint32, nullable, cache bool) error {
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

func (f *zT1Body) emitNativeFinalCastStructScalarGet(typeIndex, fieldOffset uint32, scalar directGCScalar, signed, nullable, cache bool) error {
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
func (f *zT1Body) emitNativeOpenCastStructScalarGet(typeIndex, fieldOffset uint32, scalar directGCScalar, signed, nullable, cache bool) error {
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

func (f *zT1Body) emitOpenCastStructScalarLoad(obj Reg, fieldOffset uint32, scalar directGCScalar, signed bool) error {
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

func (f *zT1Body) emitNativeBarrierSafeStructRefSet(typeIndex, fieldIndex, fieldOffset uint32, valueType wasm.ValType) error {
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

func (f *zT1Body) emitNativeCardSafeArrayRefSet(typeIndex uint32, valueType wasm.ValType) error {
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
func (f *zT1Body) reloadConditionalGCPinnedLocals(saved []locState) {
	for i, local := range f.pinnedLocals {
		state := saved[i]
		if state == lsReg || state == lsStackReg {
			f.loadLocalReg(local, f.locals[local].reg, f.locals[local].isFloat)
		}
		f.locals[local].state = state
	}
}

func (f *zT1Body) emitNativeFinalArrayRefGet(typeIndex uint32) error {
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

func (f *zT1Body) emitNativeGCStubs() {
	if diagnosticsEnabled {
		before := f.a.Len()
		defer func() {
			n := f.a.Len() - before
			f.stats.addGCSharedStubBytes(n)
			f.stats.addGCHandleResolutionBytes(n)
		}()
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

func (f *zT1Body) emitModuleGCTrustedFinalCastFailureStub() {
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
func (f *zT1Body) emitNativeArrayAllocStub(site gcArrayAllocStubSite) {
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
func (f *zT1Body) emitNativeStructAllocStub(typeIndex uint32, dead, inline bool) {
	f.emitNativeStructAlloc(typeIndex, dead, inline, -1, -1)
}

// emitNativeStructAllocSlots reads constructor fields from canonical operand
// slots and writes the compact result over the first argument slot. The caller
// keeps those slots live until the fallback branch has marshaled them.
func (f *zT1Body) emitNativeStructAllocSlots(typeIndex uint32, dead bool, argSlot, resultSlot int) {
	f.emitNativeStructAlloc(typeIndex, dead, true, argSlot, resultSlot)
}

func (f *zT1Body) emitNativeStructAlloc(typeIndex uint32, dead, inline bool, argSlot, resultSlot int) {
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
func (f *zT1Body) emitNativeDeadStructChargeStub(typeIndex, objectSize, objectAlign uint32, inline bool, argSlot, resultSlot int) {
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
func (f *zT1Body) rejectForeignAnyref(fail func(Cond)) {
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
func (f *zT1Body) emitNativeGCRestoreTrapTails(traps []gcNativeLeafTrap, preserve [3]bool, parentSaved bool) {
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
func (f *zT1Body) emitNativeFinalCastArrayLenStub() {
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
func (f *zT1Body) emitNativeDefinedCastStub() { f.emitNativeDefinedTypeCheckStub(false) }

// emitNativeDefinedTestStub returns the dynamic defined-type test result without
// entering Go. Invalid compact references remain fail-closed traps.
func (f *zT1Body) emitNativeDefinedTestStub() { f.emitNativeDefinedTypeCheckStub(true) }

// emitNativeDefinedTypeCheckStub consumes EAX=compact reference,
// EDX=module-local target type, ECX=nullable flag, and ESI=no-proper-subtype
// flag. Exact casts and ordinary casts to final types both set ESI. Test mode
// returns zero/one in EAX; cast mode returns the original compact reference.
func (f *zT1Body) emitNativeDefinedTypeCheckStub(test bool) {
	f.emitNativeDefinedTypeCheck(test, true, gcDefinedCheckDynamic, gcDefinedStaticTarget{})
}

func (f *zT1Body) emitNativeDefinedTypeCheck(test, returnToCaller bool, mode gcDefinedCheckMode, target gcDefinedStaticTarget) {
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
func (f *zT1Body) emitNativeFinalArrayRefGetStub() {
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
func (f *zT1Body) emitNativeFinalCastStructRefResolverStub() {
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
func (f *zT1Body) emitNativeBarrierSafeStructRefSetStub() {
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
func (f *zT1Body) emitNativeCardSafeArrayRefSetStub() {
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

func (f *zT1Body) emitDirectGCStructGet(reader *wasm.Reader, typeIndex, fieldIndex uint32, helper uint32) bool {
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

func (f *zT1Body) emitDirectGCStructSet(typeIndex, fieldIndex uint32) bool {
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

func (f *zT1Body) emitDirectGCArrayLen(typeIndex uint32) bool {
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

func (f *zT1Body) emitDirectGCArrayGet(typeIndex uint32, helper uint32, knownIndex, knownLength uint32, logicalBoundsProven bool) bool {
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

func (f *zT1Body) emitDirectGCArraySet(typeIndex, knownIndex, knownLength uint32, logicalBoundsProven bool) bool {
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

// gcI31Reduction proves a whole unsigned induction sum. The i31 identity is
// immediately consumed; no allocation, trap, call, or externally visible store
// can be removed. Local indexes are inferred, not tied to a particular module.
func (f *zT1Body) gcI31Reduction(code []byte) bool {
	if f.interruptible || f.localBase != 0 || len(f.customInstructions) != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Params[0] != wasm.I32 || f.ft.Results[0] != wasm.I32 {
		return false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return false
		}
	}
	r := wasm.ReaderFrom(code)
	op := func(want byte) bool { b, err := r.Byte(); return err == nil && b == want }
	imm := func(want uint32) bool { x, err := r.U32(); return err == nil && x == want }
	local := func() (uint32, bool) {
		if !op(0x20) {
			return 0, false
		}
		x, err := r.U32()
		return x, err == nil && int(x) < len(f.localType)
	}
	if !op(0x03) || !op(0x40) {
		return false
	}
	acc, ok := local()
	if !ok || acc == 0 {
		return false
	}
	counter, ok := local()
	if !ok || counter == 0 || counter == acc {
		return false
	}
	if !op(0xfb) || !imm(28) || !op(0xfb) || !imm(30) || !op(0x6a) || !op(0x21) || !imm(acc) {
		return false
	}
	x, ok := local()
	if !ok || x != counter || !op(0x41) {
		return false
	}
	step, err := r.I32()
	if err != nil || step != 1 {
		return false
	}
	if !op(0x6a) || !op(0x21) || !imm(counter) {
		return false
	}
	x, ok = local()
	if !ok || x != counter {
		return false
	}
	x, ok = local()
	if !ok || x != 0 {
		return false
	}
	if !op(0x49) || !op(0x0d) || !imm(0) || !op(0x0b) {
		return false
	}
	x, ok = local()
	if !ok || x != acc || !op(0x0b) {
		return false
	}
	_, more := r.Peek()
	return !more
}

const maxGCIfAllocationCastLookahead = 256

// gcIfReferenceResult rejects numeric machine-I64 results before the bounded
// instruction scan. blockType has already validated this signature; decoding a
// copy retains the full WebAssembly value type without allocating storage.
func (f *zT1Body) gcIfReferenceResult(signature wasm.Reader) bool {
	block, err := signature.BlockType()
	if err != nil {
		return false
	}
	switch block.Kind {
	case wasm.BlockVal:
		return block.Val.Kind() == wasm.ValRef
	case wasm.BlockTypeIndex:
		ft, ok := f.m.TypeFunc(block.Type.Index)
		return ok && len(ft.Params) == 0 && len(ft.Results) == 1 && ft.Results[0].Kind() == wasm.ValRef
	default:
		return false
	}
}

// provedGCIfAllocationCast recognizes an if whose two fallthrough arms end in
// struct constructors, followed immediately by a non-nullable upcast. Nested
// control and branches are rejected so every path reaching the join has one of
// the two proved constructor types. The fixed byte bound limits compile work.
func (f *zT1Body) provedGCIfAllocationCast(reader *wasm.Reader) bool {
	r := *reader
	start := r.Offset()
	var source [2]uint32
	for arm := range 2 {
		constructor := false
		for {
			if r.Offset()-start >= maxGCIfAllocationCastLookahead {
				return false
			}
			op, err := r.Byte()
			if err != nil {
				return false
			}
			if op == 0x05 {
				if arm != 0 || !constructor {
					return false
				}
				break
			}
			if op == 0x0b {
				if arm != 1 || !constructor {
					return false
				}
				break
			}
			// A nested construct can transfer an arbitrary declared result to
			// this if. Direct label branches can bypass the terminal constructor.
			if op == 0x02 || op == 0x03 || op == 0x04 || op == 0x1f {
				return false
			}
			var imm wasm.InstructionImmediate
			if err := f.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return false
			}
			switch imm.Kind {
			case wasm.InstrBr, wasm.InstrBrIf, wasm.InstrBrTable,
				wasm.InstrBrOnNull, wasm.InstrBrOnNonNull,
				wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
				return false
			case wasm.InstrStructNew, wasm.InstrStructNewDefault:
				constructor = true
				source[arm] = imm.Index
			default:
				constructor = false
			}
		}
	}
	if r.Offset()-start >= maxGCIfAllocationCastLookahead {
		return false
	}
	op, err := r.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	sub, err := r.U32()
	if err != nil || sub != 22 {
		return false
	}
	target, exact, err := readRefHeapTypeImmediate(&r)
	if err != nil || target < 0 || exact || r.Offset()-start > maxGCIfAllocationCastLookahead {
		return false
	}
	return f.constructorSubtypeProof(source[0], uint32(target)) &&
		f.constructorSubtypeProof(source[1], uint32(target))
}

func consumeProvedGCIfAllocationCast(reader *wasm.Reader) bool {
	r := *reader
	op, err := r.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	sub, err := r.U32()
	if err != nil || sub != 22 {
		return false
	}
	target, exact, err := readRefHeapTypeImmediate(&r)
	if err != nil || target < 0 || exact {
		return false
	}
	*reader = r
	return true
}

func (f *zT1Body) pushGCInductionCount() {
	if r, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: r, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
}

// Allocation is the sole remaining effect of these whole-function proofs.
// Do-while inputs of zero still charge one allocation. The helper retains the
// ordinary collector policies and can yield to Go for unbounded batch work.
func (f *zT1Body) emitGCInductionReservation(helper uint32, descriptor uint64, descriptorType wasm.ValType) error {
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	f.sc.directPrepared = false
	f.pushGCInductionCount()
	count := f.materialize(f.popValue())
	f.a.MovRegReg32(count, count)
	one := f.allocReg(maskOf(count))
	f.a.MovImm32(one, 1)
	f.a.AluRI(7, count, 0, false)
	f.a.Cmovcc(x64.CondE, count, one, false)
	f.release(one)
	f.pushReg(count, mtI32)
	f.pushValue(storage{kind: stConst, typ: mtOf(descriptorType), cval: int64(descriptor)})
	return f.callGCStructHelper(helper, []wasm.ValType{wasm.I32, descriptorType}, nil)
}

func (f *zT1Body) emitGCInductionSum(i31 bool) error {
	f.pushGCInductionCount()
	result := f.materialize(f.popValue())
	f.a.MovRegReg32(result, result)
	correction := Reg(0)
	if i31 {
		correction = f.allocReg(maskOf(result))
		f.a.MovRegReg32(correction, result)
		f.a.ShiftImm(4, correction, 31, false)
		f.a.AluRR(0x21, correction, result, false)
	}
	avoid := maskOf(result)
	if i31 {
		avoid |= maskOf(correction)
	}
	previous := f.allocReg(avoid)
	f.a.MovReg64(previous, result)
	f.a.AluRI(5, previous, 1, true)
	f.a.IMul(result, previous, true)
	f.release(previous)
	f.a.ShiftImm(5, result, 1, true)
	if i31 {
		f.a.AluRR(0x31, result, correction, false)
		f.release(correction)
	} else {
		f.a.MovRegReg32(result, result)
	}
	f.pushReg(result, mtI32)
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}

func (f *zT1Body) emitGCI31Reduction() error {
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	f.gcI31Induction = f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry)
	f.stats.peep("gc-i31-induction-reduction")
	return f.emitGCInductionSum(true)
}
func (f *zT1Body) emitGCStructReduction(typeIndex uint32) error {
	if err := f.emitGCInductionReservation(gcStructReserveDeadBatch, uint64(typeIndex), wasm.I32); err != nil {
		return err
	}
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) && ok && layout.NativeAlloc && layout.PointerFree && layout.ObjectSize <= 4095 {
		f.gcDeadBatchLayout = uint64(layout.ObjectSize) | uint64(max(layout.Align, 8))<<32
	}
	f.stats.peep("gc-struct-induction-reduction")
	return f.emitGCInductionSum(false)
}
func (f *zT1Body) emitGCArrayReduction(typeIndex, length uint32) error {
	if err := f.emitGCInductionReservation(gcArrayReserveDeadBatch, uint64(typeIndex)<<32|uint64(length), wasm.I64); err != nil {
		return err
	}
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok && gc.NativeDeadBatchSupported && layout.Type.Final && layout.PointerFree && layout.ElemLayout.DirectAccess && layout.ElemLayout.Size == 4 && f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) {
		f.gcDeadBatchLayout = uint64(gc.Align8(gc.PayloadOffset+length*4)) | uint64(8)<<32
	}
	f.stats.peep("gc-array-induction-reduction")
	return f.emitGCInductionSum(false)
}

func (f *zT1Body) gcTypeLayout(typeIndex uint32, kind wasm.CompTypeKind) (codegen.GCTypeLayout, bool) {
	if int(typeIndex) >= len(f.gcTypeLayouts) {
		return codegen.GCTypeLayout{}, false
	}
	layout := f.gcTypeLayouts[typeIndex]
	return layout, layout.Type != nil && layout.Type.Comp.Kind == kind
}

func (f *zT1Body) stagedGCType(typeIndex uint32) (wasm.SubType, bool) {
	if int(typeIndex) < len(f.gcTypeLayouts) && f.gcTypeLayouts[typeIndex].Type != nil {
		return *f.gcTypeLayouts[typeIndex].Type, true
	}
	return nativeGCFlatType(f.m, typeIndex)
}

func (f *zT1Body) stagedStructType(typeIndex uint32) (wasm.SubType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		return *layout.Type, true
	}
	return stagedStructType(f.m, typeIndex)
}

func (f *zT1Body) stagedStructField(typeIndex, fieldIndex uint32) (wasm.FieldType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if int(fieldIndex) >= len(layout.Type.Comp.Fields) {
			return wasm.FieldType{}, false
		}
		return layout.Type.Comp.Fields[fieldIndex], true
	}
	return stagedStructField(f.m, typeIndex, fieldIndex)
}

func (f *zT1Body) stagedArraySubtype(typeIndex uint32) (wasm.SubType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		return *layout.Type, true
	}
	return stagedArraySubtype(f.m, typeIndex)
}

func (f *zT1Body) stagedArrayType(typeIndex uint32) (wasm.FieldType, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		return layout.Type.Comp.Array, true
	}
	return stagedArrayType(f.m, typeIndex)
}

func (f *zT1Body) gcStructFieldLayout(typeIndex, fieldIndex uint32) (codegen.GCFieldLayout, bool, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if int(fieldIndex) >= len(layout.FieldLayout) {
			return codegen.GCFieldLayout{}, false, false
		}
		return layout.FieldLayout[fieldIndex], layout.Type.Final, true
	}
	off, size, final, ok := nativeGCStructFieldLayout(f.m, typeIndex, fieldIndex)
	field, found := stagedStructField(f.m, typeIndex, fieldIndex)
	return codegen.GCFieldLayout{Offset: off, Size: size, CollectorRef: found && nativeGCCollectorRefStorage(f.m, typeIndex, field.Storage())}, final, ok
}

type nativeGCStructAllocPlan struct {
	fields      []codegen.GCFieldLayout
	objectSize  uint32
	objectAlign uint32
	pointerFree bool
}

func (f *zT1Body) nativeGCStructAllocLayout(typeIndex uint32) (nativeGCStructAllocPlan, bool) {
	if !(buildfeatures.GC != 0 && f.opt(optGCNativeAlloc)) {
		return nativeGCStructAllocPlan{}, false
	}
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if !layout.NativeAlloc {
			return nativeGCStructAllocPlan{}, false
		}
		align := layout.Align
		if align < 8 {
			align = 8
		}
		return nativeGCStructAllocPlan{fields: layout.FieldLayout, objectSize: layout.ObjectSize, objectAlign: align, pointerFree: layout.PointerFree}, true
	}
	fields, size, align, pointerFree, ok := nativeGCStructAllocLayout(f.m, typeIndex)
	if !ok {
		return nativeGCStructAllocPlan{}, false
	}
	layoutFields := make([]codegen.GCFieldLayout, len(fields))
	for i, field := range fields {
		layoutFields[i] = codegen.GCFieldLayout{Offset: field.offset, Size: field.size, Slot: field.slot, Nullable: field.nullable, CollectorRef: field.ref}
	}
	return nativeGCStructAllocPlan{fields: layoutFields, objectSize: size, objectAlign: align, pointerFree: pointerFree}, true
}

func (f *zT1Body) directGCStructLayout(typeIndex, fieldIndex uint32) (uint32, directGCScalar, bool, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); ok {
		if int(fieldIndex) >= len(layout.FieldLayout) {
			return 0, directGCScalar{}, false, false
		}
		scalar, ok := directGCScalarStorage(layout.Type.Comp.Fields[fieldIndex].Storage())
		if !ok {
			return 0, directGCScalar{}, false, false
		}
		return layout.FieldLayout[fieldIndex].Offset, scalar, layout.Type.Final, true
	}
	return directGCStructLayout(f.m, typeIndex, fieldIndex)
}

func (f *zT1Body) directGCArrayLayout(typeIndex uint32) (directGCScalar, bool, bool) {
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		scalar, ok := directGCScalarStorage(layout.Type.Comp.Array.Storage())
		return scalar, layout.Type.Final, ok
	}
	return directGCArrayLayout(f.m, typeIndex)
}

// Vector access shares the scalar resolver and bounds checks. Keep its layout
// separate so scalar fill/copy emitters cannot accidentally admit 16-byte values.
func (f *zT1Body) directGCArrayAccessLayout(typeIndex uint32) (directGCScalar, bool, bool) {
	if scalar, final, ok := f.directGCArrayLayout(typeIndex); ok {
		return scalar, final, true
	}
	target, ok := f.stagedArraySubtype(typeIndex)
	if !ok || target.Comp.Array.Storage().Packed() || target.Comp.Array.Storage().Val() != wasm.V128 {
		return directGCScalar{}, false, false
	}
	return directGCScalar{size: 16, typ: mtV128}, target.Final, true
}

const (
	maxGCLocalTypeFacts          = 8
	maxGCLocalTypeFactSuperDepth = 64
)

type gcReferenceFactFlags uint8

const (
	gcReferenceFactValid gcReferenceFactFlags = 1 << iota
	gcReferenceFactNullable
	gcReferenceFactExact
)

// gcReferenceTypeFact is a compact, allocation-free description of a proved
// indexed reference value. Recursive-local type indexes are excluded because
// they need their defining recursion-group owner to resolve correctly.
type gcReferenceTypeFact struct {
	typeIndex uint32
	flags     gcReferenceFactFlags
}

func gcReferenceFact(typ wasm.ValType) (gcReferenceTypeFact, bool) {
	if typ.Kind() != wasm.ValRef {
		return gcReferenceTypeFact{}, false
	}
	ref := typ.Ref()
	heap := ref.Heap()
	if heap.Kind() != wasm.HeapTypeIndex || heap.Type().Rec {
		return gcReferenceTypeFact{}, false
	}
	flags := gcReferenceFactValid
	if ref.Nullable() {
		flags |= gcReferenceFactNullable
	}
	if ref.Exact() {
		flags |= gcReferenceFactExact
	}
	return gcReferenceTypeFact{typeIndex: heap.Type().Index, flags: flags}, true
}

func (fact gcReferenceTypeFact) valid() bool {
	return fact.flags&gcReferenceFactValid != 0
}

func (fact gcReferenceTypeFact) provesCast(m *wasm.Module, sub uint32, target int64, exact bool) bool {
	if !fact.valid() || m == nil || target < 0 || uint64(target) > uint64(^uint32(0)) || sub != 22 && sub != 23 {
		return false
	}
	if sub == 22 && fact.flags&gcReferenceFactNullable != 0 {
		return false
	}
	targetIndex := uint32(target)
	if exact {
		return fact.flags&gcReferenceFactExact != 0 && fact.typeIndex == targetIndex
	}
	if fact.typeIndex == targetIndex {
		return true
	}
	return m.DeclaredTypeSubtype(fact.typeIndex, targetIndex, maxGCLocalTypeFactSuperDepth)
}

// gcLocalTypeFacts is a bounded straight-line map. Replacement is FIFO only
// after all eight entries are live. The common path scans at most eight scalar
// entries and never allocates.
type gcLocalTypeFact struct {
	local uint32
	fact  gcReferenceTypeFact
}

type gcLocalTypeFacts struct {
	entries [maxGCLocalTypeFacts]gcLocalTypeFact
	n       uint8
	next    uint8
}

func (facts *gcLocalTypeFacts) get(local int) (gcReferenceTypeFact, bool) {
	if local < 0 {
		return gcReferenceTypeFact{}, false
	}
	for i := uint8(0); i < facts.n; i++ {
		entry := facts.entries[i]
		if entry.local == uint32(local) {
			return entry.fact, entry.fact.valid()
		}
	}
	return gcReferenceTypeFact{}, false
}

func (facts *gcLocalTypeFacts) set(local int, fact gcReferenceTypeFact) {
	if local < 0 || !fact.valid() {
		facts.remove(local)
		return
	}
	for i := uint8(0); i < facts.n; i++ {
		if facts.entries[i].local == uint32(local) {
			facts.entries[i].fact = fact
			return
		}
	}
	entry := gcLocalTypeFact{local: uint32(local), fact: fact}
	if facts.n < maxGCLocalTypeFacts {
		facts.entries[facts.n] = entry
		facts.n++
		return
	}
	facts.entries[facts.next] = entry
	facts.next = (facts.next + 1) % maxGCLocalTypeFacts
}

func (facts *gcLocalTypeFacts) remove(local int) {
	if local < 0 {
		return
	}
	for i := uint8(0); i < facts.n; i++ {
		if facts.entries[i].local != uint32(local) {
			continue
		}
		facts.n--
		facts.entries[i] = facts.entries[facts.n]
		facts.entries[facts.n] = gcLocalTypeFact{}
		facts.next = 0
		return
	}
}

func (facts *gcLocalTypeFacts) clear() {
	facts.n = 0
	facts.next = 0
}

func (f *zT1Body) gcLocalTypeFactsEnabled() bool {
	return f.gcStructHelpers && f.opt(optValueFacts)
}

func (f *zT1Body) loadGCLocalTypeFact(local int) (gcReferenceTypeFact, bool) {
	if !f.gcLocalTypeFactsEnabled() {
		return gcReferenceTypeFact{}, false
	}
	fact, ok := f.gcLocalTypeFacts.get(local)
	if ok {
		f.stats.peep("gc-local-type-fact-load")
	}
	return fact, ok
}

func (f *zT1Body) storeGCLocalTypeFact(local int, fact gcReferenceTypeFact) {
	if !f.gcLocalTypeFactsEnabled() {
		return
	}
	f.gcLocalTypeFacts.set(local, fact)
	if fact.valid() {
		f.stats.peep("gc-local-type-fact-store")
	}
}

func (f *zT1Body) invalidateGCLocalTypeFact(local int) {
	if f.gcLocalTypeFactsEnabled() {
		f.gcLocalTypeFacts.remove(local)
	}
}

func (f *zT1Body) clearGCLocalTypeFacts() {
	f.gcLocalTypeFacts.clear()
	f.gcPendingReference = gcReferenceTypeFact{}
}

func (f *zT1Body) prepareGCLocalTypeFacts(op byte) {
	switch op {
	case 0x00, 0x02, 0x03, 0x04, 0x05, 0x08, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x1f:
		f.clearGCLocalTypeFacts()
		return
	case 0x21, 0x22, 0xfb:
		return
	default:
		f.gcPendingReference = gcReferenceTypeFact{}
	}
}

func (f *zT1Body) setPendingGCReference(typ wasm.ValType) {
	if !f.gcLocalTypeFactsEnabled() {
		f.gcPendingReference = gcReferenceTypeFact{}
		return
	}
	fact, ok := gcReferenceFact(typ)
	if !ok {
		f.gcPendingReference = gcReferenceTypeFact{}
		return
	}
	f.gcPendingReference = fact
}

func (f *zT1Body) setPendingGCCastReference(sub uint32, target int64, exact bool) {
	if !f.gcLocalTypeFactsEnabled() {
		f.gcPendingReference = gcReferenceTypeFact{}
		return
	}
	if target < 0 || uint64(target) > uint64(^uint32(0)) || sub != 22 && sub != 23 {
		f.gcPendingReference = gcReferenceTypeFact{}
		return
	}
	flags := gcReferenceFactValid
	if sub == 23 {
		flags |= gcReferenceFactNullable
	}
	if exact {
		flags |= gcReferenceFactExact
	}
	f.gcPendingReference = gcReferenceTypeFact{typeIndex: uint32(target), flags: flags}
}

// Carry only an existing certificate through a completely inspected if. Neither
// arm can create or replace a certificate, change any local, collect, or branch.
// Sixteen attempts of at most 64 bytes / 32 operations bound compile work even
// for large, adversarial bodies. Inline readers and custom instruction semantics
// are deliberately excluded.
func (f *zT1Body) prepareGCPureIf(reader *wasm.Reader, op byte, minCtrl int) {
	if op != 0x04 || !f.gcResolved.valid || f.gcResolved.spill || f.unreachable || minCtrl != 0 ||
		f.moduleEH || len(f.customInstructions) != 0 || f.gcPureIfSites >= 16 {
		return
	}
	f.gcPureIfSites++
	r := *reader
	window, err := r.Bytes(min(64, r.BytesLeft()))
	if err != nil {
		return
	}
	r = wasm.ReaderFrom(window)
	typ, err := r.Byte()
	if err != nil || typ != 0x40 {
		return
	}
	// Only void ifs are admitted: integer results use a fixed merge register.
	seenElse := false
	for ops := 0; ops < 32 && r.Offset() < 64; ops++ {
		pc := uint64(f.tracePCBase) + uint64(reader.Offset()) + uint64(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x0b:
			if pc == 0 || pc > uint64(^uint32(0)) {
				return
			}
			f.gcPureIfEndPC = uint32(pc)
			f.stats.peep("gc-resolve-pure-if")
			return
		case 0x05:
			if seenElse {
				return
			}
			seenElse = true
		case 0x20:
			_, err = r.U32()
		case 0x41:
			_, err = r.I32()
		case 0x42:
			_, err = r.I64()
		case 0x1a,
			0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
			0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
			0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a:
		default:
			return
		}
		if err != nil {
			return
		}
	}
}

// emitNullI31Reference handles only null and compact i31 words. Objects retain
// the helper's handle validation; high-bit words retain foreign-owner checks.
// Only successful casts bypass Go, so failures need no extra native trap stub.
func (f *zT1Body) emitNullI31Reference(sub uint32, heap int64) error {
	// Both edges need the same stack and pin homes before a conditional call.
	f.flush()
	f.spillAllLocalsForCall()
	f.storePinnedGlobals(false)
	slot := f.s.back().st.slotIndex()
	ref := f.allocReg(0)
	tag := f.allocReg(maskOf(ref))
	f.a.Load64(ref, RSP, f.spillOff(slot))
	foreign := -1
	var object int
	if heap == -15 && sub == 23 { // only null can pass a nullable none cast
		f.a.TestSelf(ref, true)
		object = f.a.JccPlaceholder(condNE)
	} else {
		f.a.MovRegReg32(tag, ref)
		f.a.Cmp64(tag, ref)
		foreign = f.a.JccPlaceholder(condNE)
		f.a.AluRI(4, tag, 1, false)
		if sub == 22 { // only compact i31 can pass the non-nullable cast
			object = f.a.JccPlaceholder(condE)
		} else {
			i31 := f.a.JccPlaceholder(condNE)
			f.a.TestSelf(ref, true)
			object = f.a.JccPlaceholder(condNE)
			f.a.PatchRel32(i31, f.a.Len())
		}
	}
	if sub < 22 {
		if heap == -15 {
			f.a.MovImm32(tag, 0)
		}
		if sub == 21 {
			f.a.TestSelf(ref, true)
			f.a.SetccReg(condE, ref)
			f.a.AluRR(aluTable[opOr].rr, tag, ref, false)
		}
		f.a.MovRegReg32(RAX, tag)
	} else if ref != RAX {
		f.a.MovReg64(RAX, ref)
	}
	done := f.a.JmpPlaceholder()
	f.release(tag)
	f.release(ref)
	if foreign >= 0 {
		f.a.PatchRel32(foreign, f.a.Len())
	}
	f.a.PatchRel32(object, f.a.Len())
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(sub & 1)})
	f.pushValue(storage{kind: stConst, typ: mtI32})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	helper, result := uint32(gcStructRefTest), wasm.I32
	if sub >= 22 {
		helper, result = gcStructRefCast, anyref
	}
	if err := f.callGCStructHelper(helper, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{result}); err != nil {
		return err
	}
	output := f.popValue()
	gcRoot := output.st.hasGCRoot()
	value := f.materialize(output)
	if value != RAX {
		if sub < 22 {
			f.a.MovRegReg32(RAX, value)
		} else {
			f.a.MovReg64(RAX, value)
		}
	}
	f.release(value)
	f.setStackGCRoot(f.pushReg(RAX, mtOf(result)), gcRoot)
	f.a.PatchRel32(done, f.a.Len())
	f.stats.peep("gc-null-i31-ref")
	return nil
}

// A successful ordinary allocation returns a non-null reference whose dynamic
// type is the allocated absolute type. An immediately following ordinary cast
// to a proved supertype therefore preserves the value and cannot trap. Decode
// on a copy so every rejected or malformed candidate leaves the source untouched.
func consumeProvedGCAllocationCast(m *wasm.Module, r *wasm.Reader, typeIndex uint32) bool {
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	sub, err := next.U32()
	if err != nil || sub != 22 { // non-nullable ref.cast only
		return false
	}
	target, exact, err := readRefHeapTypeImmediate(&next)
	if err != nil || exact || target < 0 || uint64(target) > uint64(^uint32(0)) {
		return false
	}
	actual := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false)
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: uint32(target)}), false)
	if !m.ReferenceTypeSubtype(actual, required) {
		return false
	}
	*r = next
	return true
}

func (f *zT1Body) skipProvedGCAllocationCast(r *wasm.Reader, typeIndex uint32) {
	if !consumeProvedGCAllocationCast(f.m, r, typeIndex) {
		return
	}
	// Match the state transitions that emitFB would perform for subopcode 22.
	f.prepareGCResolvedFB(22)
	f.prepareGCFreshStructFB(22)
	f.stats.peep("gc-allocation-cast-elide")
}

// A successful direct call with one non-null indexed reference result already
// proves the result's declared type. An adjacent ordinary cast to that type or
// a supertype therefore preserves the value and cannot trap. Recursive-local
// result indexes need their owning recursion group, so reject them here.
func consumeProvedGCReferenceCast(m *wasm.Module, r *wasm.Reader, actual wasm.RefType) bool {
	if m == nil {
		return false
	}
	heap := actual.Heap()
	if actual.Nullable() || heap.Kind() != wasm.HeapTypeIndex || heap.Type().Rec {
		return false
	}
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	sub, err := next.U32()
	if err != nil || sub != 22 { // non-nullable ref.cast only
		return false
	}
	target, exact, err := readRefHeapTypeImmediate(&next)
	if err != nil || exact || target < 0 || uint64(target) > uint64(^uint32(0)) {
		return false
	}
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: uint32(target)}), false)
	if !m.ReferenceTypeSubtype(actual, required) {
		return false
	}
	*r = next
	return true
}

func consumeProvedGCCallResultCast(m *wasm.Module, r *wasm.Reader, ft *wasm.CompType) bool {
	return ft != nil && len(ft.Results) == 1 && ft.Results[0].Kind() == wasm.ValRef &&
		consumeProvedGCReferenceCast(m, r, ft.Results[0].Ref())
}

func (f *zT1Body) finishProvedGCCallResultCast(r *wasm.Reader, ft *wasm.CompType, err error) error {
	if err != nil {
		return err
	}
	if ft != nil && len(ft.Results) == 1 {
		f.setPendingGCReference(ft.Results[0])
	}
	if !consumeProvedGCCallResultCast(f.m, r, ft) {
		return nil
	}
	// Match the state transitions that emitFB would perform for subopcode 22.
	f.prepareGCResolvedFB(22)
	f.prepareGCFreshStructFB(22)
	f.stats.peep("gc-call-result-cast-elide")
	return nil
}

func (f *zT1Body) skipProvedGCFieldResultCast(r *wasm.Reader, result wasm.ValType) {
	if result.Kind() != wasm.ValRef || !consumeProvedGCReferenceCast(f.m, r, result.Ref()) {
		return
	}
	// Match the state transitions that emitFB would perform for subopcode 22.
	f.prepareGCResolvedFB(22)
	f.prepareGCFreshStructFB(22)
	f.stats.peep("gc-field-result-cast-elide")
}

// A successful collector cast preserves the reference and proves the same
// adjacent cast cannot fail. Keep the first check and expose any following
// access to the ordinary cast/load fusion. No source call or root mask is lost.
func (f *zT1Body) skipIdenticalGCCasts(r *wasm.Reader, sub uint32, heap int64, exact bool) {
	for {
		if op, ok := r.Peek(); !ok || op != 0xfb {
			return
		}
		next := *r
		_, _ = next.Byte()
		other, err := next.U32()
		if err != nil || other != sub {
			return
		}
		target, targetExact, err := readRefHeapTypeImmediate(&next)
		if err != nil || target != heap || targetExact != exact {
			return
		}
		*r = next
		f.stats.peep("gc-identical-cast-elide")
	}
}

// gcResolvedObject is a transient raw-address certificate. Unlike collector
// roots, it never survives a call, allocation, or unknown effect. A bounded,
// effect-free if may retain an unchanged entry certificate.
type gcResolvedObject struct {
	valid         bool
	local         int
	typeIndex     uint32
	requiredBytes uint32
	reg           Reg
	spill         bool
	spillSlot     int
	previousFloor int
	inputTop      bool
}

// prepareGCResolvedObject is the central invalidation gate. Apart from proven
// pure void ifs, only
// noncollecting integer operations, local reads, and assignments to other
// locals retain the transient address. Assigning its source local invalidates
// it in setLocal. Calls, other control boundaries, and unknown effects drop it.
func (f *zT1Body) prepareGCResolvedObject(op byte) {
	if !f.gcResolved.valid {
		return
	}
	if f.gcResolved.inputTop && op != 0xfb {
		f.gcResolved.inputTop = false
	}
	if f.gcPureIfEndPC != 0 && f.wasmPC > f.gcPureIfEndPC {
		f.gcPureIfEndPC = 0
	}
	if f.gcPureIfEndPC != 0 && f.wasmPC <= f.gcPureIfEndPC && (op == 0x04 || op == 0x05 || op == 0x0b) {
		return
	}
	switch op {
	case 0x1a, 0x20, 0x21, 0x22, 0x41, 0x42, 0x43, 0x44, 0xfb,
		0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
		0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
		0x7c, 0x7d, 0x7e, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a:
		return
	default:
		f.invalidateGCResolvedObject()
	}
}

func (f *zT1Body) prepareGCResolvedFB(sub uint32) {
	if !f.gcResolved.valid {
		return
	}
	if f.gcResolved.inputTop && sub != 2 && sub != 3 && sub != 4 {
		f.gcResolved.inputTop = false
	}
	switch sub {
	case 2, 3, 4, 5, 11, 12, 13, 14, 15:
		return
	default:
		f.invalidateGCResolvedObject()
	}
}

func (f *zT1Body) invalidateGCResolvedObject() {
	f.gcPureIfEndPC = 0
	if !f.gcResolved.valid {
		return
	}
	if f.gcResolved.spill {
		end := f.gcResolved.spillSlot + 1
		if f.spillFloor != end {
			panic("amd64: GC resolved-address spill invalidated under another spill-floor owner")
		}
		f.spillFloor = f.gcResolved.previousFloor
	} else {
		f.pinned = f.pinned.remove(f.gcResolved.reg)
	}
	f.gcResolved = gcResolvedObject{}
}

// cacheGCResolvedObjectInSpill retains a raw address in one compiler-frame
// slot when register pressure blocks the preferred register certificate. The
// caller supplies the floor that preceded its temporary operand staging so
// invalidation can release the complete reservation.
func (f *zT1Body) cacheGCResolvedObjectInSpill(local int, typeIndex, requiredBytes uint32, obj Reg, previousFloor int) {
	slot := f.allocSpillSlot()
	f.a.Store64(RSP, f.spillOff(slot), obj)
	f.spillFloor = slot + 1
	f.gcResolved = gcResolvedObject{
		valid:         true,
		local:         local,
		typeIndex:     typeIndex,
		requiredBytes: requiredBytes,
		reg:           regNone,
		spill:         true,
		spillSlot:     slot,
		previousFloor: previousFloor,
	}
}

// materializeGCResolvedObject returns the cached raw address for one field
// access. Spill-backed certificates borrow and pin a temporary register only
// for that access; the frame slot remains the certificate owner.
func (f *zT1Body) materializeGCResolvedObject() (Reg, func()) {
	if !f.gcResolved.spill {
		return f.gcResolved.reg, func() {}
	}
	r := f.allocReg(0)
	f.a.Load64(r, RSP, f.spillOff(f.gcResolved.spillSlot))
	f.pinned = f.pinned.add(r)
	return r, func() {
		f.pinned = f.pinned.remove(r)
		f.release(r)
	}
}

func (f *zT1Body) gcResolvedRegister() Reg {
	block := f.pinned.union(f.pinnedLocalMask).union(f.reserved)
	for _, reg := range [...]Reg{RBP, R12, R13, R14} {
		if f.regUser[reg] == nil && !block.has(reg) {
			return reg
		}
	}
	return regNone
}

// Borrowed reads and owned snapshots can identify the current local value.
// Assignment must clear the marker on outstanding owned snapshots.
func gcLocalProvenance(e *elem) (int, bool) {
	if e == nil || !e.isValue() {
		return 0, false
	}
	switch e.st.kind {
	case stLocalRef, stLocalReg:
		return e.st.index(), true
	case stReg:
		// Materializing a local or a proved identity cast keeps the exact value
		// but turns its storage into an owned register. aux=local+1 is the
		// explicit provenance marker; ordinary computed registers keep aux zero.
		if e.st.aux != 0 {
			return int(e.st.aux - 1), true
		}
	}
	return 0, false
}

func markGCLocalProvenance(e *elem, local int) {
	if e != nil && e.isValue() && e.st.kind == stReg && local >= 0 {
		e.st.aux = uint32(local + 1)
	}
}

func (f *zT1Body) invalidateGCLoadFactsForLocal(local int) {
	if f.gcResolved.valid && f.gcResolved.local == local {
		f.invalidateGCResolvedObject()
	}
	if !f.gcStructHelpers {
		return
	}
	// Collector references use i64 storage. Numeric locals of another width
	// cannot own an object-address certificate.
	if uint(local) < uint(len(f.localType)) && f.localType[local] != mtI64 {
		return
	}
	// Owned values retain the old value after assignment, but no longer name
	// the current local. Clear their identity even without a cached address or
	// a pending borrowed local read. The register-owner table has fixed size.
	marker := uint32(local + 1)
	for _, e := range f.regUser[:] {
		if e != nil && e.st.kind == stReg && e.st.aux == marker {
			e.st.aux = 0
		}
	}
}

func (f *zT1Body) invalidateGCMutableLoadFacts() {
	f.invalidateGCResolvedObject()
	f.invalidateGCFreshStructFact()
}

const maxStaticGCDeclaredLocalRuns = 8

// The declared type of a parameter remains valid after local.set. Restrict the
// proof to absolute type indexes; recursive-local indexes need their own owner.
func staticGCParameterCast(m *wasm.Module, ft *wasm.CompType, local int, sub uint32, heap int64, exact bool) bool {
	if m == nil || ft == nil || local < 0 || local >= len(ft.Params) || heap < 0 || heap > int64(^uint32(0)) {
		return false
	}
	return staticGCReferenceTypeCast(m, ft.Params[local], sub, uint32(heap), exact)
}

// A declared local retains its validation type across every assignment. Bound
// the compact run scan so adversarial local declarations cannot add unbounded
// work at each cast site.
func staticGCDeclaredLocalCast(m *wasm.Module, ft *wasm.CompType, runs []wasm.LocalRun, local int, sub uint32, heap int64, exact bool) bool {
	if m == nil || ft == nil || local < len(ft.Params) || local < 0 || len(runs) > maxStaticGCDeclaredLocalRuns ||
		heap < 0 || heap > int64(^uint32(0)) {
		return false
	}
	source, ok := wasm.LocalType(ft.Params, runs, uint32(local))
	return ok && staticGCReferenceTypeCast(m, source, sub, uint32(heap), exact)
}

func staticGCReferenceTypeCast(m *wasm.Module, source wasm.ValType, sub, heap uint32, exact bool) bool {
	if source.Kind() != wasm.ValRef {
		return false
	}
	ref := source.Ref()
	typ := ref.Heap()
	if typ.Kind() != wasm.HeapTypeIndex || typ.Type().Rec || typ.Type().Index != heap ||
		(sub != 22 && sub != 23) || sub == 22 && ref.Nullable() {
		return false
	}
	target, ok := m.TypeSubType(heap)
	return ok && (target.Comp.Kind == wasm.CompStruct || target.Comp.Kind == wasm.CompArray) &&
		(!exact || target.Final || ref.Exact())
}

// Match a short forwarding body without allocating a plan or changing its
// source reader. It must pass each parameter once, in order, with only proved
// no-op casts before one same-module call. The destination signature is equal.
func (f *zT1Body) gcForwardCallTarget(global uint32, ft *wasm.CompType) (uint32, *wasm.CompType, bool) {
	if !f.opt(optInline) || f.policy.CompactNative || f.moduleEH || profileEnabled || f.inlineDepth != 0 || ft == nil ||
		len(ft.Params) < 1 || len(ft.Params) > 2 || len(ft.Results) != 1 ||
		ft.Params[0].Kind() != wasm.ValRef || len(ft.Params) == 2 && ft.Params[1] != wasm.I32 ||
		ft.Results[0].Kind() != wasm.ValRef && !isIntValType(ft.Results[0]) {
		return 0, nil, false
	}
	local := int(global) - f.importedFunctionCount()
	if local < 0 || local >= len(f.m.Code) {
		return 0, nil, false
	}
	if _, custom := f.customInstructions[global]; custom {
		return 0, nil, false
	}
	body := &f.m.Code[local]
	if len(body.Locals.Runs) != 0 || len(body.BodyBytes) == 0 || len(body.BodyBytes) > 64 {
		return 0, nil, false
	}
	r := wasm.ReaderFrom(body.BodyBytes)
	casts := 0
	for i := range ft.Params {
		op, err := r.Byte()
		if err != nil || op != 0x20 {
			return 0, nil, false
		}
		index, err := r.U32()
		if err != nil || index != uint32(i) {
			return 0, nil, false
		}
		if op, ok := r.Peek(); ok && op == 0xfb {
			_, _ = r.Byte()
			sub, err := r.U32()
			if err != nil || sub != 22 && sub != 23 {
				return 0, nil, false
			}
			heap, exact, err := readRefHeapTypeImmediate(&r)
			if err != nil || !staticGCParameterCast(f.m, ft, i, sub, heap, exact) {
				return 0, nil, false
			}
			casts++
		}
	}
	op, err := r.Byte()
	if err != nil || op != 0x10 || casts == 0 {
		return 0, nil, false
	}
	target, err := r.U32()
	if err != nil || target == global || int(target) < f.importedFunctionCount() {
		return 0, nil, false
	}
	if _, custom := f.customInstructions[target]; custom {
		return 0, nil, false
	}
	next, ok := f.functionSignature(target)
	if !ok || len(next.Params) != len(ft.Params) || len(next.Results) != len(ft.Results) {
		return 0, nil, false
	}
	if !equalGCForwardTypes(ft.Params, next.Params) || !equalGCForwardTypes(ft.Results, next.Results) {
		return 0, nil, false
	}
	op, err = r.Byte()
	return target, next, err == nil && op == 0x0b && r.BytesLeft() == 0
}

func equalGCForwardTypes(source, destination []wasm.ValType) bool {
	for i, typ := range source {
		if !wasm.EqualValType(typ, destination[i]) ||
			typ.Kind() == wasm.ValRef && typ.Ref().Heap().Kind() == wasm.HeapTypeIndex && typ.Ref().Heap().Type().Rec {
			return false
		}
	}
	return true
}

// GC helpers reuse the synchronous parked-Go dispatcher. The high dispatch bit
// separates internal helpers from real Wasm function imports and public host
// funcref dispatch. These values are mirrored at the src/wago dispatcher
// boundary; they are compile-only ABI constants, not serialized product data.
const (
	gcStructDispatchBit       uint32 = 1 << 30
	gcStructAllocDefault             = 1
	gcStructGet                      = 2
	gcStructSet                      = 3
	gcStructGetS                     = 4
	gcStructGetU                     = 5
	gcStructRefTest                  = 6
	gcStructTableSet                 = 7
	gcAnyConvertExtern               = 8
	gcExternConvertAny               = 9
	gcStructRefCast                  = 10
	gcStructAllocOne                 = 11
	gcStructFinalCastGet             = 12
	gcStructFinalCastArrayLen        = 13
	gcFuncRefTest                    = 14
	gcStructReserveDead              = 15
	gcStructReserveDeadNative        = 40 // dead reservation followed by native batch preparation
	gcStructReserveDeadBatch         = 42
	gcArrayReserveDeadBatch          = 43
	gcSATBFlush                      = 44
)

func (f *zT1Body) emitFB(r *wasm.Reader) error {
	before := f.a.Len()
	sub, err := r.U32()
	if err != nil {
		return err
	}
	// Ref.cast lowering needs its decoded source and target before it can decide
	// whether a proved no-op declared-local cast may retain the certificate.
	if sub != 22 && sub != 23 {
		f.prepareGCResolvedFB(sub)
		f.gcPendingReference = gcReferenceTypeFact{}
	}
	f.prepareGCFreshStructFB(sub)
	f.gcOpcodeBarrier = false
	defer func() { f.recordGCOpcodeBytes(sub, f.a.Len()-before) }()
	if sub >= 6 && sub <= 19 {
		return f.emitGCArray(sub, r)
	}
	if sub == 20 || sub == 21 {
		return f.emitGCI31Test(sub, r)
	}
	if sub == 22 || sub == 23 {
		return f.emitGCI31Cast(sub, r)
	}
	if sub == 24 || sub == 25 {
		return f.emitGCBranchCast(sub, r)
	}
	if sub >= 28 && sub <= 30 {
		if sub == 28 && f.tryFuseI31RoundTrip(r) {
			return nil
		}
		return f.emitGCI31(sub)
	}
	if sub == 26 || sub == 27 {
		if f.gcV6ABI {
			// Unified v6 WasmRef ABI: anyref and externref share the exact same
			// 32-bit WasmRef encoding inside Wasm; conversion is a zero-insn identity.
			f.markTopGCReference()
			f.stats.peep("gc-v6-extern-convert-noop")
			return nil
		}
		if !f.gcStructHelpers {
			return fmt.Errorf("amd64: unsupported staged extern conversion opcode %d without GC helpers", sub)
		}
		if sub == 26 {
			return f.callGCStructHelper(gcAnyConvertExtern, []wasm.ValType{wasm.ExternRef}, []wasm.ValType{wasm.AnyRef})
		}
		if next, ok := r.Peek(); ok && next == 0x1a {
			// The converted identity cannot escape an immediate drop. Keep the
			// operand's traps and other effects, but do not create a collector
			// root for a word that Wasm never observes.
			f.materializePendingTraps()
			f.dropValue()
			_, _ = r.Byte() // validated immediate drop
			f.stats.peep("gc-dead-extern-convert")
			return nil
		}
		return f.callGCStructHelper(gcExternConvertAny, []wasm.ValType{wasm.AnyRef}, []wasm.ValType{wasm.ExternRef})
	}
	if !f.gcStructHelpers {
		return fmt.Errorf("amd64: unsupported 0xfb opcode %d without staged GC struct helpers", sub)
	}
	switch sub {
	case 0: // struct.new typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		st, ok := f.stagedStructType(typeIndex)
		if !ok {
			return fmt.Errorf("amd64: struct.new type %d is unavailable", typeIndex)
		}
		fieldN := len(st.Comp.Fields)
		nestedPayloadSafe := true
		for _, field := range st.Comp.Fields {
			if field.Storage().Val().Kind() == wasm.ValRef {
				nestedPayloadSafe = false
				break
			}
		}
		if deadUse := f.checkedDeadGCConstructorUse(r, nestedPayloadSafe); deadUse != checkedDeadGCNone {
			if err := f.reserveDeadGCStructConstructor(typeIndex, fieldN, deadUse); err != nil {
				return err
			}
			f.finishCheckedDeadGCConstructor(r, deadUse)
			return nil
		}
		params := make([]wasm.ValType, 0, fieldN+1)
		for _, field := range st.Comp.Fields {
			valueType := field.Storage().Val()
			if field.Storage().Packed() {
				valueType = wasm.I32
			}
			params = append(params, valueType)
		}
		forward, forwardReader, forwardOK := f.tryForwardGCConstructorGet(r, typeIndex, st)
		_, native := f.nativeGCStructAllocLayout(typeIndex)
		canReplace := native && buildfeatures.GC != 0 && f.opt(optDeadGCNew)
		var selection [3]storage
		var selectionReader wasm.Reader
		selectionOK := false
		if canReplace {
			selection, selectionReader, selectionOK = f.tryForwardGCConstructorIf(r, typeIndex, st)
		}
		scalarReplacement := canReplace && (forwardOK || selectionOK) && gcStructHasOnlyDirectScalars(st)
		freshValue, freshOK := f.gcFreshStructCandidate(st)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		params = append(params, wasm.I32)
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if f.gcV6ABI {
			f.v6StructType = typeIndex + 1
		} else if native {
			f.nativeStructAllocType = typeIndex + 1
			f.nativeStructAllocVirtual = f.certifiedDeadConstructor(typeIndex, r)
			f.nativeStructAllocDead = scalarReplacement || f.nativeStructAllocVirtual
		}
		if err := f.callGCStructHelper(gcStructAllocOne, params, []wasm.ValType{result}); err != nil {
			return err
		}

		f.markTopGCReference()
		if selectionOK {
			f.dropValue()
			for _, value := range selection {
				f.pushGCForwardedValue(value)
			}
			f.emitSelect()
			*r = selectionReader
			f.stats.peep("gc-constructor-if-scalar-replace")
		} else if forwardOK {
			f.dropValue()
			f.pushGCForwardedValue(forward)
			*r = forwardReader
			if scalarReplacement {
				f.stats.peep("gc-constructor-scalar-replace")
			} else {
				f.stats.peep("gc-constructor-get-forward")
			}
		} else if freshOK {
			f.setGCFreshStructFact(gcFreshStructFact{
				objectLocal: -1,
				typeIndex:   typeIndex,
				value:       freshValue,
			})
		}
		f.skipProvedGCAllocationCast(r, typeIndex)
		return nil
	case 1: // struct.new_default typeidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		if !f.gcV6ABI {
			if grouped, err := f.tryDeadGCDefaultGroup(r, typeIndex); grouped || err != nil {
				return err
			}
		}
		if _, ok := f.stagedStructType(typeIndex); !ok {
			return fmt.Errorf("amd64: struct.new_default type %d is unavailable", typeIndex)
		}
		if deadUse := f.checkedDeadGCConstructorUse(r, true); deadUse != checkedDeadGCNone {
			if err := f.reserveDeadGCStructConstructor(typeIndex, 0, deadUse); err != nil {
				return err
			}
			f.finishCheckedDeadGCConstructor(r, deadUse)
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		result := wasm.RefVal(wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if f.gcV6ABI {
			f.v6StructType = typeIndex + 1
		}
		if err := f.callGCStructHelper(gcStructAllocDefault, []wasm.ValType{wasm.I32}, []wasm.ValType{result}); err != nil {
			return err
		}
		f.markTopGCReference()
		return nil
	case 2, 3, 4: // struct.get / struct.get_s / struct.get_u typeidx fieldidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		fieldIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedStructField(typeIndex, fieldIndex)
		if !ok {
			return fmt.Errorf("amd64: struct.get type %d field %d is unavailable", typeIndex, fieldIndex)
		}
		helper := uint32(gcStructGet)
		resultType := field.Storage().Val()
		if sub == 3 || sub == 4 {
			if !field.Storage().Packed() {
				return fmt.Errorf("amd64: struct.get_s/u type %d field %d is not packed", typeIndex, fieldIndex)
			}
			resultType = wasm.I32
			if sub == 3 {
				helper = gcStructGetS
			} else {
				helper = gcStructGetU
			}
		} else if field.Storage().Packed() {
			return fmt.Errorf("amd64: plain struct.get cannot access packed type %d field %d", typeIndex, fieldIndex)
		}
		if sub == 2 && f.tryForwardGCFreshStructGet(typeIndex, fieldIndex) {
			return nil
		}
		if f.gcV6ABI && f.emitV6DirectStructGet(typeIndex, fieldIndex, sub) {
			f.skipProvedGCFieldResultCast(r, resultType)
			return nil
		}
		if !f.gcV6ABI && f.emitDirectGCStructGet(r, typeIndex, fieldIndex, helper) {
			f.skipProvedGCFieldResultCast(r, resultType)
			return nil
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if err := f.callGCStructHelper(helper, []wasm.ValType{object, wasm.I32, wasm.I32}, []wasm.ValType{resultType}); err != nil {
			return err
		}
		f.skipProvedGCFieldResultCast(r, resultType)
		return nil
	case 5: // struct.set typeidx fieldidx
		typeIndex, err := r.U32()
		if err != nil {
			return err
		}
		fieldIndex, err := r.U32()
		if err != nil {
			return err
		}
		field, ok := f.stagedStructField(typeIndex, fieldIndex)
		if !ok {
			return fmt.Errorf("amd64: struct.set type %d field %d is unavailable", typeIndex, fieldIndex)
		}
		if field.Mut() != wasm.Var {
			return fmt.Errorf("amd64: struct.set type %d field %d is immutable", typeIndex, fieldIndex)
		}
		valueType := field.Storage().Val()
		if field.Storage().Packed() {
			valueType = wasm.I32
		}
		if f.gcV6ABI && f.emitV6DirectStructSet(typeIndex, fieldIndex) {
			return nil
		}
		if !f.gcV6ABI && f.emitDirectGCStructSet(typeIndex, fieldIndex) {
			return nil
		}
		if field.Storage().Val().Kind() == wasm.ValRef {
			if !f.gcV6ABI {
				if layout, final, layoutOK := f.gcStructFieldLayout(typeIndex, fieldIndex); layoutOK && final && layout.CollectorRef && layout.Size == 4 {
					f.gcOpcodeBarrier = true
					f.stats.peep("gc-barrier-slow")
					return f.emitNativeBarrierSafeStructRefSet(typeIndex, fieldIndex, layout.Offset, field.Storage().Val())
				}
			}
			f.gcOpcodeBarrier = true
			f.stats.peep("gc-barrier-slow")
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
		object := wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIndex}), false))
		if f.gcV6ABI {
			f.v6StructType = typeIndex + 1
			f.v6StructField = fieldIndex
		}
		return f.callGCStructHelper(gcStructSet, []wasm.ValType{object, valueType, wasm.I32, wasm.I32}, nil)
	default:
		return fmt.Errorf("amd64: unsupported staged 0xfb opcode %d", sub)
	}
}

func gcStructHasOnlyDirectScalars(st wasm.SubType) bool {
	for _, field := range st.Comp.Fields {
		if field.Storage().Packed() {
			return false
		}
		if _, ok := directGCScalarStorage(field.Storage()); !ok {
			return false
		}
	}
	return true
}

type gcFreshStructFact struct {
	value       storage
	objectLocal int
	typeIndex   uint32
}

// The three spare bytes in each fixed subtype-cache entry hold one byte from
// each fresh-struct index. This keeps established subtype proofs intact and
// does not enlarge the per-function compiler state or allocate storage.
const gcFreshStructFactMode uint8 = 1 << 7

func (f *zT1Body) setGCFreshStructFact(fact gcFreshStructFact) {
	objectLocal := ^uint32(0)
	if fact.objectLocal >= 0 {
		objectLocal = uint32(fact.objectLocal)
	}
	indices := [...]uint32{fact.typeIndex, objectLocal, uint32(fact.value.index())}
	for i := range f.gcSubtypeProofs {
		for j, index := range indices {
			f.gcSubtypeProofs[i].fresh[j] = byte(index >> (8 * i))
		}
	}
	f.gcSubtypeProofN |= gcFreshStructFactMode
}

func (f *zT1Body) getGCFreshStructFact() (gcFreshStructFact, bool) {
	if f.gcSubtypeProofN&gcFreshStructFactMode == 0 {
		return gcFreshStructFact{}, false
	}
	var indices [3]uint32
	for i := range f.gcSubtypeProofs {
		for j := range indices {
			indices[j] |= uint32(f.gcSubtypeProofs[i].fresh[j]) << (8 * i)
		}
	}
	objectLocal := int(indices[1])
	if indices[1] == ^uint32(0) {
		objectLocal = -1
	}
	sourceLocal := indices[2]
	if int(sourceLocal) >= len(f.localType) {
		f.invalidateGCFreshStructFact()
		return gcFreshStructFact{}, false
	}
	value := storage{kind: stLocalRef, typ: f.localType[sourceLocal], aux: sourceLocal}
	return gcFreshStructFact{value: value, objectLocal: objectLocal, typeIndex: indices[0]}, true
}

func (f *zT1Body) gcFreshStructCandidate(st wasm.SubType) (storage, bool) {
	if len(st.Comp.Fields) != 1 {
		return storage{}, false
	}
	field := st.Comp.Fields[0]
	if field.Storage().Packed() {
		return storage{}, false
	}
	if _, ok := directGCScalarStorage(field.Storage()); !ok {
		return storage{}, false
	}
	value := f.s.back()
	if value == nil || !value.isValue() {
		return storage{}, false
	}
	forward := value.st
	switch forward.kind {
	case stLocalRef, stLocalReg:
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return storage{}, false
	}
	return forward, true
}

func (f *zT1Body) prepareGCFreshStructFact(op byte) {
	fact, ok := f.getGCFreshStructFact()
	if !ok {
		return
	}
	if fact.objectLocal < 0 {
		if op != 0x21 && op != 0x22 {
			f.invalidateGCFreshStructFact()
		}
		return
	}
	switch op {
	case 0x20, 0x23, 0x41, 0x71, 0xfb:
		return
	default:
		f.invalidateGCFreshStructFact()
	}
}

func (f *zT1Body) prepareGCFreshStructFB(sub uint32) {
	if _, ok := f.getGCFreshStructFact(); !ok {
		return
	}
	switch sub {
	case 2, 11, 14: // scalar get or a root-array store.
		return
	default:
		f.invalidateGCFreshStructFact()
	}
}

func (f *zT1Body) bindOrInvalidateGCFreshStructLocal(local int) {
	fact, ok := f.getGCFreshStructFact()
	if !ok {
		return
	}
	if fact.objectLocal < 0 {
		fact.objectLocal = local
		f.setGCFreshStructFact(fact)
		return
	}
	if fact.objectLocal == local ||
		(fact.value.kind == stLocalRef && fact.value.index() == local) {
		f.invalidateGCFreshStructFact()
	}
}

func (f *zT1Body) invalidateGCFreshStructFact() {
	f.gcSubtypeProofN &^= gcFreshStructFactMode
}

func (f *zT1Body) tryForwardGCFreshStructGet(typeIndex, fieldIndex uint32) bool {
	fact, ok := f.getGCFreshStructFact()
	if !ok || fieldIndex != 0 || typeIndex != fact.typeIndex {
		f.invalidateGCFreshStructFact()
		return false
	}
	local, ok := gcLocalProvenance(f.s.back())
	if !ok || local != fact.objectLocal {
		f.invalidateGCFreshStructFact()
		return false
	}
	f.dropValue()
	f.pushGCForwardedValue(fact.value)
	f.invalidateGCFreshStructFact()
	f.stats.peep("gc-fresh-struct-get-forward")
	return true
}

// tryForwardGCConstructorGet recognizes an adjacent cast and scalar field read
// from a freshly allocated struct. It returns only constants and direct local
// reads, which can be read again after the allocation helper without retaining
// a register or compiler object snapshot across the call.
func (f *zT1Body) tryForwardGCConstructorGet(r *wasm.Reader, sourceType uint32, source wasm.SubType) (storage, wasm.Reader, bool) {
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return storage{}, wasm.Reader{}, false
	}
	sub, err := next.U32()
	if err != nil || (sub != 22 && sub != 23) {
		return storage{}, wasm.Reader{}, false
	}
	target, exact, err := readRefHeapTypeImmediate(&next)
	if err != nil || target < 0 {
		return storage{}, wasm.Reader{}, false
	}
	if op, err = next.Byte(); err != nil || op != 0xfb {
		return storage{}, wasm.Reader{}, false
	}
	get, err := next.U32()
	if err != nil || get != 2 { // plain struct.get only; packed reads need extension
		return storage{}, wasm.Reader{}, false
	}
	accessType, err := next.U32()
	if err != nil {
		return storage{}, wasm.Reader{}, false
	}
	fieldIndex, err := next.U32()
	if err != nil || int(fieldIndex) >= len(source.Comp.Fields) {
		return storage{}, wasm.Reader{}, false
	}
	field, ok := f.stagedStructField(accessType, fieldIndex)
	if !ok || field.Storage().Packed() {
		return storage{}, wasm.Reader{}, false
	}
	_, scalar := directGCScalarStorage(field.Storage())
	if !scalar {
		return storage{}, wasm.Reader{}, false
	}
	fieldN := len(source.Comp.Fields)
	if fieldN > f.depth() {
		return storage{}, wasm.Reader{}, false
	}
	value := f.s.back()
	for i := fieldN - 1; i > int(fieldIndex); i-- {
		value = f.s.prev(f.s.baseOfValentBlock(value))
	}
	if !value.isValue() {
		return storage{}, wasm.Reader{}, false
	}
	forward := value.st
	switch forward.kind {
	case stConst:
	case stLocalRef, stLocalReg:
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return storage{}, wasm.Reader{}, false
	}
	if exact {
		if uint32(target) != sourceType {
			return storage{}, wasm.Reader{}, false
		}
	} else {
		if !f.cachedGCSubtypeProof(sourceType, uint32(target)) {
			return storage{}, wasm.Reader{}, false
		}
	}
	if !f.cachedGCSubtypeProof(sourceType, accessType) {
		return storage{}, wasm.Reader{}, false
	}
	return forward, next, true
}

type gcSubtypeProof struct {
	source uint32
	target uint32
	result bool
	fresh  [3]byte
}

func (f *zT1Body) cachedGCSubtypeProof(source, target uint32) bool {
	proofN := f.gcSubtypeProofN &^ gcFreshStructFactMode
	for i := uint8(0); i < proofN; i++ {
		proof := f.gcSubtypeProofs[i]
		if proof.source == source && proof.target == target {
			return proof.result
		}
	}
	if f.gcSubtypeProofN&gcFreshStructFactMode != 0 || proofN == uint8(len(f.gcSubtypeProofs)) {
		return false
	}
	actual := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: source}), false)
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: target}), false)
	result := f.m.ReferenceTypeSubtype(actual, required)
	f.gcSubtypeProofs[proofN] = gcSubtypeProof{source: source, target: target, result: result}
	f.gcSubtypeProofN = proofN + 1
	return result
}

func (f *zT1Body) emitGCI31Test(sub uint32, r *wasm.Reader) error {
	heap, err := r.S33()
	if err != nil {
		return err
	}
	nullable := sub == 21
	if heap >= 0 {
		top := f.s.back()
		if top != nil && top.isValue() && top.st.kind == stConst && top.st.cval == 0 {
			f.popValue()
			matched := int64(0)
			if nullable {
				matched = 1
			}
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: matched})
			return nil
		}
		if _, targetIsFunc := f.m.TypeFunc(uint32(heap)); targetIsFunc && top != nil && top.isValue() && top.st.kind == stFuncRef && top.st.aux >= uint32(f.m.ImportedFuncCount()) {
			if sourceType, ok := f.m.FuncTypeIndex(top.st.aux); ok {
				f.popValue()
				actual := wasm.Ref(false, wasm.IndexedHeap(sourceType), false)
				required := wasm.Ref(nullable, wasm.IndexedHeap(wasm.TypeIdx{Index: uint32(heap)}), false)
				matched := int64(0)
				if f.m.ReferenceTypeSubtype(actual, required) {
					matched = 1
				}
				f.pushValue(storage{kind: stConst, typ: mtI32, cval: matched})
				return nil
			}
		}
	}
	_, targetIsFunc := f.m.TypeFunc(uint32(heap))
	if f.gcTypeSubtypingRefTest && heap >= 0 && targetIsFunc {
		return f.emitDynamicFunctionSubtypeTest(uint32(heap), nullable)
	}
	if f.gcV6ABI && f.gcStructHelpers && f.emitV6DirectRefTest(heap, nullable) {
		return nil
	}
	if !f.gcV6ABI && f.gcStructHelpers && heap >= 0 {
		if target, ok := f.stagedGCType(uint32(heap)); ok && (target.Comp.Kind == wasm.CompStruct || target.Comp.Kind == wasm.CompArray) {
			return f.emitNativeDefinedTest(uint32(heap), nullable)
		}
	}
	if heap == -16 || heap == -17 || heap == -13 || heap == -14 { // func, extern, nofunc, noextern
		value := f.materialize(f.popValue())
		if heap == -16 || heap == -17 {
			if nullable {
				f.a.MovImm32(value, 1)
			} else {
				f.a.TestSelf(value, true)
				f.a.SetccReg(condNE, value)
			}
		} else if nullable {
			f.a.TestSelf(value, true)
			f.a.SetccReg(condE, value)
		} else {
			f.a.AluRR(aluTable[opXor].rr, value, value, false)
		}
		f.pushReg(value, mtI32)
		return nil
	}
	if f.gcStructHelpers && (heap == -20 || heap == -15) {
		return f.emitNullI31Reference(sub, heap)
	}
	if f.gcStructHelpers {
		value := f.materialize(f.popValue())
		f.pushReg(value, mtI64)
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
		if nullable {
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
		} else {
			f.pushValue(storage{kind: stConst, typ: mtI32})
		}
		f.pushValue(storage{kind: stConst, typ: mtI32}) // ref.test does not admit exact heap markers
		anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
		return f.callGCStructHelper(gcStructRefTest, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32})
	}
	value := f.materialize(f.popValue())
	switch heap {
	case -20, -19, -18: // i31, eq, any: this exact product contains only null or tagged i31 values.
		tag := f.allocReg(maskOf(value))
		f.a.MovRegReg32(tag, value)
		f.a.AluRI(4, tag, 1, false)
		if nullable {
			f.a.TestSelf(value, true)
			f.a.SetccReg(condE, value)
			f.a.AluRR(aluTable[opOr].rr, value, tag, false)
		} else {
			f.a.MovRegReg32(value, tag)
		}
		f.release(tag)
	case -21, -22, -15: // struct, array, none: null matches only the nullable form; i31 never matches.
		if nullable {
			f.a.TestSelf(value, true)
			f.a.SetccReg(condE, value)
		} else {
			f.a.AluRR(aluTable[opXor].rr, value, value, false)
		}
	default:
		return fmt.Errorf("amd64: staged ref.test heap %d is outside the null/i31 slice", heap)
	}
	f.pushReg(value, mtI32)
	return nil
}

func (f *zT1Body) emitGCI31Cast(sub uint32, r *wasm.Reader) error {
	heap, exactTarget, err := readRefHeapTypeImmediate(r)
	if err != nil {
		return err
	}
	sourceFact := f.gcPendingReference
	f.setPendingGCCastReference(sub, heap, exactTarget)
	sourceLocal, hasSourceLocal := gcLocalProvenance(f.s.back())
	finalTarget := false
	objectTarget := false
	structTarget := false
	if heap >= 0 {
		if target, ok := f.stagedGCType(uint32(heap)); ok {
			finalTarget = target.Final
			objectTarget = target.Comp.Kind == wasm.CompStruct || target.Comp.Kind == wasm.CompArray
			structTarget = target.Comp.Kind == wasm.CompStruct
		}
	}
	originalSourceLocal := hasSourceLocal && sourceLocal >= 0 && sourceLocal < f.nLocals
	staticDeclaredLocal := f.gcStructHelpers && objectTarget && originalSourceLocal && sourceLocal >= f.nParams &&
		staticGCDeclaredLocalCast(f.m, f.ft, f.localRuns, sourceLocal, sub, heap, exactTarget)
	staticLocalFlow := f.gcStructHelpers && objectTarget && sourceFact.provesCast(f.m, sub, heap, exactTarget)
	if f.gcStructHelpers && objectTarget && sourceFact.valid() {
		f.stats.peep("gc-local-type-cast-candidate")
		if !staticLocalFlow {
			switch {
			case sub == 22 && sourceFact.flags&gcReferenceFactNullable != 0:
				f.stats.peep("gc-local-type-cast-retained-null")
			case exactTarget:
				f.stats.peep("gc-local-type-cast-retained-exact")
			default:
				f.stats.peep("gc-local-type-cast-retained-subtype")
			}
		}
	}
	reuseResolvedStruct := f.gcStructHelpers && structTarget && sub == 22 && !exactTarget &&
		hasSourceLocal && f.gcResolved.valid && f.gcResolved.local == sourceLocal && f.gcResolved.typeIndex == uint32(heap)
	if !staticDeclaredLocal && !staticLocalFlow && !reuseResolvedStruct {
		// Opcode preparation defers ref.cast invalidation until its immediate and
		// source are known. Every cast except this proved no-op keeps the ordinary
		// transient-address invalidation rule.
		f.invalidateGCResolvedObject()
	}
	f.materializePendingTraps()
	if f.gcStructHelpers && objectTarget {
		f.skipIdenticalGCCasts(r, sub, heap, exactTarget)
	}
	if f.gcStructHelpers && heap >= 0 {
		if staticLocalFlow {
			f.markTopGCReference()
			f.stats.peep("gc-local-type-cast-elide")
			return nil
		}
		if staticDeclaredLocal {
			f.markTopGCReference()
			if reuseResolvedStruct {
				f.gcResolved.inputTop = true
			}
			f.stats.peep("gc-static-local-cast-elide")
			return nil
		}
		if !f.gcV6ABI {
			if fused, err := f.tryFuseCastStructGet(uint32(heap), sub == 23, exactTarget, r); fused || err != nil {
				// The fused read replaces the cast result with a projected value.
				// Its type is independent of the container's successful cast.
				f.gcPendingReference = gcReferenceTypeFact{}
				return err
			}
			if fused, err := f.tryFuseFinalCastArrayLen(uint32(heap), sub == 23, r); fused || err != nil {
				// The fused read replaces the cast result with a projected value.
				// Its type is independent of the container's successful cast.
				f.gcPendingReference = gcReferenceTypeFact{}
				return err
			}
		}
		if reuseResolvedStruct {
			f.invalidateGCResolvedObject()
		}
		if objectTarget && originalSourceLocal && sourceLocal < f.nParams &&
			staticGCParameterCast(f.m, f.ft, sourceLocal, sub, heap, exactTarget) {
			f.markTopGCReference()
			stat := "gc-static-param-cast-elide"
			if f.inlineDepth != 0 {
				stat = "gc-static-cast-call-elide"
			}
			f.stats.peep(stat)
			return nil
		}
		if f.gcV6ABI && !exactTarget && f.emitV6DirectRefCast(heap, sub == 23) {
			return nil
		}
		if !f.gcV6ABI {
			if target, ok := f.stagedGCType(uint32(heap)); ok && (target.Comp.Kind == wasm.CompStruct || target.Comp.Kind == wasm.CompArray) {
				trustStored := finalTarget && sub == 22 && !exactTarget
				if err := f.emitNativeDefinedCast(uint32(heap), sub == 23, exactTarget, trustStored); err != nil {
					return err
				}
				if sub == 22 {
					if finalTarget || exactTarget {
						f.markTopGCReference()
					}
					if hasSourceLocal {
						markGCLocalProvenance(f.s.back(), sourceLocal)
					}
				}
				return nil
			}
		}
	}
	if f.gcTypeSubtypingRefTest && heap >= 0 {
		if _, targetIsFunc := f.m.TypeFunc(uint32(heap)); targetIsFunc {
			value := f.materialize(f.popValue())
			f.emitLocalFunctionSubtypeIdentityCheck(value, uint32(heap), sub == 23, exactTarget, trapCastFailure)
			f.pushReg(value, mtI64)
			return nil
		}
	}
	if f.gcV6ABI && f.gcStructHelpers && !exactTarget && f.emitV6DirectRefCast(heap, sub == 23) {
		return nil
	}
	if f.gcStructHelpers && (heap == -20 || heap == -15 && sub == 23) {
		return f.emitNullI31Reference(sub, heap)
	}
	if f.gcStructHelpers {
		value := f.materialize(f.popValue())
		f.pushReg(value, mtI64)
		f.pushValue(storage{kind: stConst, typ: mtI64, cval: heap})
		if sub == 23 {
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
		} else {
			f.pushValue(storage{kind: stConst, typ: mtI32})
		}
		exact := int64(0)
		if exactTarget {
			exact = 1
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: exact})
		anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
		if err := f.callGCStructHelper(gcStructRefCast, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{anyref}); err != nil {
			return err
		}
		if finalTarget && sub == 22 {
			f.markTopGCReference()
			if hasSourceLocal {
				markGCLocalProvenance(f.s.back(), sourceLocal)
			}
		}
		return nil
	}
	switch heap {
	case -16, -17, -23, -13, -14, -12: // func, extern, exn and their bottoms
		// Validation keeps the operand inside the target's hierarchy: the top
		// admits every non-null value and the bottom admits only null.
		value := f.materialize(f.popValue())
		bottom := heap == -13 || heap == -14 || heap == -12
		f.a.TestSelf(value, true)
		switch {
		case bottom && sub == 23:
			f.trapIf(condNE, trapCastFailure)
		case bottom:
			f.trapAlways(trapCastFailure)
		case sub == 22:
			f.trapIf(condE, trapCastFailure)
		}
		f.pushReg(value, mtI64)
		return nil
	}
	if heap != -20 { // i31
		return fmt.Errorf("amd64: staged ref.cast heap %d is not i31", heap)
	}
	value := f.materialize(f.popValue())
	tag := f.allocReg(maskOf(value))
	var nullableDone int
	if sub == 23 {
		f.a.TestSelf(value, true)
		nullableDone = f.a.JccPlaceholder(condE)
	} else {
		f.a.TestSelf(value, true)
		f.trapIf(condE, trapCastFailure)
	}
	f.a.MovRegReg32(tag, value)
	f.a.AluRI(4, tag, 1, false)
	f.a.TestSelf(tag, false)
	f.trapIf(condE, trapCastFailure)
	if sub == 23 {
		f.a.PatchRel32(nullableDone, f.a.Len())
	}
	f.release(tag)
	f.pushReg(value, mtI64)
	return nil
}

func (f *zT1Body) tryFuseCastStructGet(typeIndex uint32, nullable, exactTarget bool, r *wasm.Reader) (bool, error) {
	st, ok := f.stagedStructType(typeIndex)
	if !ok {
		return false, nil
	}
	if exactTarget && !st.Final {
		return false, nil
	}
	start := r.Offset()
	op, err := r.Byte()
	if err != nil {
		return false, nil
	}
	if op != 0xfb {
		_ = r.JumpTo(start)
		return false, nil
	}
	sub, err := r.U32()
	if err != nil {
		return false, err
	}
	if sub < 2 || sub > 4 {
		_ = r.JumpTo(start)
		return false, nil
	}
	accessType, err := r.U32()
	if err != nil {
		return false, err
	}
	fieldIndex, err := r.U32()
	if err != nil {
		return false, err
	}
	field, ok := f.stagedStructField(accessType, fieldIndex)
	if !ok || accessType != typeIndex || (sub == 2) == field.Storage().Packed() {
		_ = r.JumpTo(start)
		return false, nil
	}
	scalar, direct := directGCScalarStorage(field.Storage())
	if !field.Storage().Packed() && field.Storage().Val() == wasm.V128 {
		scalar, direct = directGCScalar{size: 16, typ: mtV128}, true
	}
	if direct {
		layout, final, layoutOK := f.gcStructFieldLayout(typeIndex, fieldIndex)
		if !layoutOK || layout.Size != uint32(scalar.size) {
			return false, fmt.Errorf("amd64: cast/load field %d.%d has inconsistent layout", typeIndex, fieldIndex)
		}
		if !final {
			if !gcSharedStubsEnabled {
				_ = r.JumpTo(start)
				return false, nil
			}
			f.stats.peep("open-cast-scalar-get-fuse")
			local, hasLocal := gcLocalProvenance(f.s.back())
			cache := hasLocal && f.cacheGCCastStructAddress(r, local, typeIndex)
			return true, f.emitNativeOpenCastStructScalarGet(typeIndex, layout.Offset, scalar, sub == 3, nullable, cache)
		}
		f.stats.peep("final-cast-scalar-get-fuse")
		local, hasLocal := gcLocalProvenance(f.s.back())
		cache := hasLocal && f.cacheGCCastStructAddress(r, local, typeIndex)
		return true, f.emitNativeFinalCastStructScalarGet(typeIndex, layout.Offset, scalar, sub == 3, nullable, cache)
	}
	if !st.Final {
		_ = r.JumpTo(start)
		return false, nil
	}
	if layout, final, layoutOK := f.gcStructFieldLayout(typeIndex, fieldIndex); layoutOK && layout.CollectorRef {
		if final && layout.Size == 4 {
			f.stats.peep("final-cast-struct-get-fuse")
			local, hasLocal := gcLocalProvenance(f.s.back())
			cache := hasLocal && f.cacheGCCastStructAddress(r, local, typeIndex)
			if err := f.emitNativeFinalCastStructRefGet(typeIndex, layout.Offset, nullable, cache); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	resultType := field.Storage().Val()
	if field.Storage().Packed() {
		resultType = wasm.I32
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(fieldIndex)})
	if nullable {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(sub - 2)})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	f.stats.peep("final-cast-struct-get-fuse")
	if err := f.callGCStructHelper(gcStructFinalCastGet, []wasm.ValType{anyref, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, []wasm.ValType{resultType}); err != nil {
		return true, err
	}
	return true, nil
}

func (f *zT1Body) tryFuseFinalCastArrayLen(typeIndex uint32, nullable bool, r *wasm.Reader) (bool, error) {
	st, ok := f.stagedArraySubtype(typeIndex)
	if !ok || !st.Final {
		return false, nil
	}
	start := r.Offset()
	op, err := r.Byte()
	if err != nil {
		return false, nil
	}
	if op != 0xfb {
		_ = r.JumpTo(start)
		return false, nil
	}
	sub, err := r.U32()
	if err != nil {
		return false, err
	}
	if sub != 15 {
		_ = r.JumpTo(start)
		return false, nil
	}
	f.stats.peep("final-cast-array-len-fuse")
	if err := f.emitNativeFinalCastArrayLen(typeIndex, nullable); err != nil {
		return true, err
	}
	return true, nil
}

func (f *zT1Body) emitDynamicFunctionSubtypeTest(targetType uint32, nullable bool) error {
	subtypes, ok := f.m.FunctionSubtypeTypeIndexes(targetType)
	if !ok {
		return fmt.Errorf("amd64: function ref.test target type %d is unavailable", targetType)
	}
	var inlineLocals [16]locState
	savedLocals := inlineLocals[:]
	if len(f.pinnedLocals) > len(inlineLocals) {
		// The snapshot includes both integer and floating-point pins. Keep the
		// pooled slice separate so the inline buffer stays on the stack.
		pooledLocals := f.newLocStateBuf()
		savedLocals = pooledLocals
		defer f.freeLocStateBuf(pooledLocals)
	}
	for i, local := range f.pinnedLocals {
		savedLocals[i] = f.locals[local].state
	}
	f.flush()
	value := f.s.back()
	if value == f.s.head || !value.isValue() || value.st.kind != stSlot {
		return fmt.Errorf("amd64: dynamic function ref.test lost canonical operand")
	}
	f.a.Load64(RAX, RSP, f.spillOff(value.st.slotIndex()))
	f.a.TestSelf(RAX, true)
	nullSite := f.a.JccPlaceholder(condE)
	f.a.Load64(RCX, RBX, -int32(offFuncRefDescPtr))
	f.cmpRR(RAX, RCX, true)
	unknownSites := []int{f.a.JccPlaceholder(condBE)}
	f.a.MovReg64(R8, RCX)
	f.a.LeaDisp(R8, R8, int32((f.m.ImportedFuncCount()+len(f.m.FuncTypes)+1)*runtime.FuncRefDescBytes))
	f.cmpRR(RAX, R8, true)
	unknownSites = append(unknownSites, f.a.JccPlaceholder(condAE))
	f.a.AluRR(aluTable[opSub].rr, RAX, RCX, true)
	f.a.XorSelf32(RDX)
	f.a.MovImm32(RSI, runtime.FuncRefDescBytes)
	f.a.Div(RSI, true)
	f.a.TestSelf(RDX, true)
	unknownSites = append(unknownSites, f.a.JccPlaceholder(condNE))
	f.a.AluRI(aluTable[opSub].digit, RAX, 1, true)
	f.a.Load64(RCX, RCX, runtime.TableEntryCodePtrOffset)
	f.a.TestSelf(RCX, true)
	unknownSites = append(unknownSites, f.a.JccPlaceholder(condE))
	f.a.LeaScaled(RDX, RCX, RAX, 2, 0)
	f.a.Load32(RAX, RDX, 0)
	trueSites := make([]int, 0, len(subtypes)+1)
	for _, typeIndex := range subtypes {
		f.a.AluRI(cmpDigit, RAX, int32(typeIndex), false)
		trueSites = append(trueSites, f.a.JccPlaceholder(condE))
	}
	f.a.AluRI(cmpDigit, RAX, -1, false)
	unknownSites = append(unknownSites, f.a.JccPlaceholder(condE))
	falseSite := f.a.JmpPlaceholder()
	trueLabel := f.a.Len()
	if nullable {
		f.a.PatchRel32(nullSite, trueLabel)
	}
	for _, site := range trueSites {
		f.a.PatchRel32(site, trueLabel)
	}
	f.a.MovImm32(RAX, 1)
	classified := f.a.JmpPlaceholder()
	falseLabel := f.a.Len()
	if !nullable {
		f.a.PatchRel32(nullSite, falseLabel)
	}
	f.a.PatchRel32(falseSite, falseLabel)
	f.a.MovImm32(RAX, 0)
	classifiedFalse := f.a.JmpPlaceholder()
	unknownLabel := f.a.Len()
	for _, site := range unknownSites {
		f.a.PatchRel32(site, unknownLabel)
	}
	f.a.MovImm32(RAX, 2)
	classDone := f.a.Len()
	f.a.PatchRel32(classified, classDone)
	f.a.PatchRel32(classifiedFalse, classDone)
	f.a.AluRI(cmpDigit, RAX, 2, false)
	known := f.a.JccPlaceholder(condNE)

	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(targetType)})
	if nullable {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	funcref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapFunc), false))
	if err := f.callGCStructHelper(gcFuncRefTest, []wasm.ValType{funcref, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}); err != nil {
		return err
	}
	f.reloadConditionalGCPinnedLocals(savedLocals[:len(f.pinnedLocals)])
	f.flush()
	result := f.s.back()
	if result == f.s.head || !result.isValue() || result.st.kind != stSlot {
		return fmt.Errorf("amd64: dynamic function ref.test lost canonical result")
	}
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(known, f.a.Len())
	f.a.Store32(RSP, f.spillOff(result.st.slotIndex()), RAX)
	f.a.PatchRel32(done, f.a.Len())
	return nil
}

func (f *zT1Body) emitLocalFunctionSubtypeIdentityCheck(value Reg, targetType uint32, nullable, exactTarget bool, trapCode uint32) {
	success := make([]int, 0, f.m.ImportedFuncCount()+len(f.m.FuncTypes)+1)
	base := f.allocReg(maskOf(value))
	candidate := f.allocReg(maskOf(value, base))
	if nullable {
		f.a.TestSelf(value, true)
		success = append(success, f.a.JccPlaceholder(condE))
	}
	f.a.Load64(base, RBX, -int32(offFuncRefDescPtr))
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: targetType}), exactTarget)
	total := f.m.ImportedFuncCount() + len(f.m.FuncTypes)
	for functionIndex := 0; functionIndex < total; functionIndex++ {
		sourceType, ok := f.m.FuncTypeIndex(uint32(functionIndex))
		if !ok || !f.m.ReferenceTypeSubtype(wasm.Ref(false, wasm.IndexedHeap(sourceType), false), required) {
			continue
		}
		f.a.MovReg64(candidate, base)
		f.a.LeaDisp(candidate, candidate, int32((functionIndex+1)*runtime.FuncRefDescBytes))
		f.cmpRR(value, candidate, true)
		success = append(success, f.a.JccPlaceholder(condE))
		if functionIndex < f.m.ImportedFuncCount() {
			f.a.Load64(candidate, candidate, runtime.TableEntryRefSlotOffset)
			f.cmpRR(value, candidate, true)
			success = append(success, f.a.JccPlaceholder(condE))
		}
	}
	f.trapAlways(trapCode)
	done := f.a.Len()
	for _, site := range success {
		f.a.PatchRel32(site, done)
	}
	f.release(candidate)
	f.release(base)
}

func gcAnyHierarchyHeap(m *wasm.Module, heap int64) bool {
	if heap >= 0 {
		sub, ok := nativeGCFlatType(m, uint32(heap))
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	switch heap {
	case -18, -19, -20, -21, -22, -15: // any, eq, i31, struct, array, none
		return true
	default:
		return false
	}
}

func (f *zT1Body) emitGCBranchCast(sub uint32, r *wasm.Reader) error {
	if !f.gcStructHelpers {
		return fmt.Errorf("amd64: unsupported staged branch cast without GC helpers")
	}
	flags, err := r.Byte()
	if err != nil {
		return err
	}
	if flags > 3 {
		return fmt.Errorf("amd64: invalid staged branch-cast flags %d", flags)
	}
	depth, err := r.U32()
	if err != nil {
		return err
	}
	if _, _, err := readRefHeapTypeImmediate(r); err != nil { // validated source reference type
		return err
	}
	target, exactTarget, err := readRefHeapTypeImmediate(r)
	if err != nil {
		return err
	}
	isGCAny := gcAnyHierarchyHeap(f.m, target)
	f.materializePendingTraps()
	value := f.materialize(f.popValue())
	copyReg := f.allocReg(maskOf(value))
	f.a.MovReg64(copyReg, value)
	original := f.pushReg(value, mtI64)    // original identity for either selected edge
	copyValue := f.pushReg(copyReg, mtI64) // copied helper operand
	if isGCAny {
		f.markGCReference(original)
		f.markGCReference(copyValue)
	}
	if target >= 0 {
		if _, targetIsFunc := f.m.TypeFunc(uint32(target)); targetIsFunc {
			if err := f.emitDynamicFunctionSubtypeTest(uint32(target), flags&2 != 0); err != nil {
				return err
			}
			return f.brOnCastResult(depth, sub == 24)
		}
	}
	if target == -16 || target == -17 || target == -23 || target == -13 || target == -14 || target == -12 {
		ref := f.materialize(f.popValue())
		if target == -16 || target == -17 || target == -23 {
			if flags&2 != 0 {
				f.a.MovImm32(ref, 1)
			} else {
				f.a.TestSelf(ref, true)
				f.a.SetccReg(condNE, ref)
			}
		} else if flags&2 != 0 {
			f.a.TestSelf(ref, true)
			f.a.SetccReg(condE, ref)
		} else {
			f.a.AluRR(aluTable[opXor].rr, ref, ref, false)
		}
		f.pushReg(ref, mtI32)
		return f.brOnCastResult(depth, sub == 24)
	}
	if f.gcV6ABI && !exactTarget && f.gcStructHelpers && f.emitV6DirectRefTest(target, flags&2 != 0) {
		return f.brOnCastResult(depth, sub == 24)
	}
	if !f.gcV6ABI && !exactTarget && target >= 0 {
		if typ, ok := f.stagedGCType(uint32(target)); ok && (typ.Comp.Kind == wasm.CompStruct || typ.Comp.Kind == wasm.CompArray) {
			if err := f.emitNativeDefinedTest(uint32(target), flags&2 != 0); err != nil {
				return err
			}
			return f.brOnCastResult(depth, sub == 24)
		}
	}
	if target == -20 || target == -15 { // i31 or none
		// Canonicalize the prefix before the match register leaves the stack.
		f.flush()
		ref := f.materialize(f.popValue())
		if target == -20 {
			tag := f.allocReg(maskOf(ref))
			f.a.MovReg64(tag, ref)
			f.a.ShiftImm(5, tag, 32, true)
			f.a.TestSelf(tag, true)
			f.a.SetccReg(condE, tag)
			f.a.AluRR(aluTable[opAnd].rr, tag, ref, false)
			f.a.AluRI(4, tag, 1, false)
			if flags&2 != 0 {
				f.a.TestSelf(ref, true)
				f.a.SetccReg(condE, ref)
				f.a.AluRR(aluTable[opOr].rr, tag, ref, false)
			}
			f.release(ref)
			f.pushReg(tag, mtI32)
		} else {
			if flags&2 != 0 {
				f.a.TestSelf(ref, true)
				f.a.SetccReg(condE, ref)
			} else {
				f.a.MovImm32(ref, 0)
			}
			f.pushReg(ref, mtI32)
		}
		return f.brOnCastResult(depth, sub == 24)
	}
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: target})
	if flags&2 != 0 {
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
	} else {
		f.pushValue(storage{kind: stConst, typ: mtI32})
	}
	exact := int64(0)
	if exactTarget {
		exact = 1
	}
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: exact})
	anyref := wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false))
	if err := f.callGCStructHelper(gcStructRefTest, []wasm.ValType{anyref, wasm.I64, wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}); err != nil {
		return err
	}
	return f.brOnCastResult(depth, sub == 24)
}

func (f *zT1Body) tryFuseI31RoundTrip(r *wasm.Reader) bool {
	next := *r
	op, err := next.Byte()
	if err != nil || op != 0xfb {
		return false
	}
	get, err := next.U32()
	if err != nil || (get != 29 && get != 30) {
		return false
	}
	// The tagged intermediate never escapes, so it cannot be null. Keep
	// earlier input traps in order before extracting the low 31 integer bits.
	f.materializePendingTraps()
	value := f.materialize(f.popValue())
	if get == 29 {
		f.a.ShiftImm(4, value, 1, false)
		f.a.ShiftImm(7, value, 1, false)
	} else {
		f.a.AluRI(4, value, 0x7fffffff, false)
	}
	f.pushReg(value, mtI32)
	*r = next
	f.stats.peep("i31-roundtrip")
	return true
}

func (f *zT1Body) emitGCI31(sub uint32) error {
	// Materializing the input can trap even though ref.i31 itself cannot.
	// Preserve earlier deferred traps before evaluating that input.
	f.materializePendingTraps()
	value := f.materialize(f.popValue())
	switch sub {
	case 28: // ref.i31
		f.a.ShiftImm(4, value, 1, false) // low 31 bits << 1; 32-bit write clears the upper half
		f.a.AluRI(1, value, 1, false)    // tag immediate with low bit 1
		result := f.pushReg(value, mtI64)
		f.markGCReference(result)
	case 29: // i31.get_s
		f.a.TestSelf(value, true)
		f.trapIf(condE, trapNullReference)
		f.a.ShiftImm(7, value, 1, false) // arithmetic shift sign-extends bit 30
		f.pushReg(value, mtI32)
	case 30: // i31.get_u
		f.a.TestSelf(value, true)
		f.trapIf(condE, trapNullReference)
		f.a.ShiftImm(5, value, 1, false)
		f.pushReg(value, mtI32)
	default:
		return fmt.Errorf("amd64: unsupported staged i31 opcode %d", sub)
	}
	return nil
}

func (f *zT1Body) callGCStructHelper(helper uint32, params, results []wasm.ValType) error {
	// Every parked helper may run collector work, so the transient raw resolver
	// certificate does not survive it.
	f.invalidateGCResolvedObject()
	before := f.a.Len()
	defer func() {
		n := f.a.Len() - before
		f.stats.addGCHelperCallBytes(n)
		if gcHelperMayAllocate(helper) {
			f.stats.addGCAllocationBytes(n)
		}
		switch helper {
		case gcStructSet, gcStructTableSet, gcArraySet, gcArrayFill, gcArrayCopy, gcArrayInitData, gcArrayInitElem:
			f.stats.addGCBarrierBytes(n)
		}
	}()
	safepoint := uint32(0)
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && gcHelperMayAllocate(helper) {
		safepoint = f.recordGCFrameSafepoint(len(params))
	}
	payload, ok := shared.EncodeGCDispatch(helper, safepoint)
	if !ok {
		if f.gcFrameRoots != nil {
			f.gcFrameRoots.Exact = false
		}
		payload = helper
	}
	ft := &wasm.CompType{Kind: wasm.CompFunc, Params: params, Results: results}
	if err := f.callHostSync(int(gcStructDispatchBit|payload), ft); err != nil {
		return err
	}
	f.gcHelperUses |= shared.GCHelperUseBit(helper)
	if len(results) == 1 {
		f.setPendingGCReference(results[0])
	}
	return nil
}

func (f *zT1Body) recordGCFrameSafepoint(paramCount int) uint32 {
	plan := f.gcFrameRoots
	id := plan.SafepointBase + uint32(plan.SafepointCount()+1)
	if id == 0 || id > shared.GCSafepointIDMax {
		plan.Exact = false
		return 0
	}
	roots := f.rootsBottomToTop()
	if paramCount < 0 || paramCount > len(roots) {
		plan.Exact = false
		return id
	}
	siteIndex := plan.SafepointCount()
	if siteIndex >= plan.AllocationMaskCount() {
		plan.Exact = false
		return id
	}
	builder := plan.BeginSafepoint()
	if !plan.VisitLiveLocals(siteIndex, false, func(root int) {
		builder.AppendOffset(plan.Locals[root].Offset)
	}) {
		builder.Abort()
		plan.Exact = false
		return id
	}
	hidden := len(roots) - paramCount
	slot := 0
	for i, root := range roots {
		if i < hidden && root.isValue() && root.st.hasGCRoot() {
			off := f.spillOff(slot)
			if off < 0 {
				builder.Abort()
				plan.Exact = false
				return id
			}
			builder.AppendOffset(uint32(off))
		}
		slot += rootMachineType(root).stackSlots()
	}
	for _, off := range plan.FixedOffsets() {
		builder.AppendOffset(off + uint32(f.calleeSaveBytes))
	}
	offsets, ok := builder.Offsets()
	if !ok {
		builder.Abort()
		plan.Exact = false
		return id
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	if !builder.Commit() {
		builder.Abort()
		plan.Exact = false
		return id
	}
	f.stats.addGCRootMapBytes(8 + len(offsets)*4)
	return id
}

func gcFrameRefType(m *wasm.Module, t wasm.ValType) bool {
	if t.Kind() != wasm.ValRef {
		return false
	}
	heap := t.Ref().Heap()
	switch heap.Kind() {
	case wasm.HeapAbs:
		switch heap.Abs() {
		case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
			return true
		default:
			return false
		}
	case wasm.HeapDefType:
		kind, valid := heap.DefCompKind()
		if !valid {
			return true
		}
		return kind == wasm.CompStruct || kind == wasm.CompArray
	case wasm.HeapTypeIndex:
		if heap.Type().Rec {
			return true
		}
		index := heap.Type().Index
		for _, group := range m.Types {
			if index < uint32(len(group.SubTypes)) {
				kind := group.SubTypes[index].Comp.Kind
				return kind == wasm.CompStruct || kind == wasm.CompArray
			}
			index -= uint32(len(group.SubTypes))
		}
		return true
	default:
		return true
	}
}

func gcFrameRefTypeInType(m *wasm.Module, ownerTypeIndex uint32, t wasm.ValType) bool {
	if t.Kind() != wasm.ValRef {
		return false
	}
	heap := t.Ref().Heap()
	if heap.Kind() == wasm.HeapTypeIndex && heap.Type().Rec {
		base, _, found := nativeGCRecGroup(m, ownerTypeIndex)
		if !found {
			return true
		}
		sub, ok := nativeGCFlatType(m, base+heap.Type().Index)
		if !ok {
			return true
		}
		return sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray
	}
	return gcFrameRefType(m, t)
}

func (f *zT1Body) gcFrameLocal(index int) bool {
	if index < 0 || index/64 >= len(f.gcLocalTypes) {
		return false
	}
	return f.gcLocalTypes[index/64]&(uint64(1)<<uint(index%64)) != 0
}

func gcHelperMayAllocate(helper uint32) bool {
	switch helper {
	case gcStructAllocDefault, gcStructAllocOne, gcStructReserveDead, gcStructReserveDeadNative, gcStructReserveDeadBatch, gcArrayReserveDeadBatch,
		gcArrayAllocDefault, gcArrayAllocFixed, gcArrayAllocUniform,
		gcArrayAllocData, gcArrayAllocElem, gcArrayAllocFixedV128Spill,
		gcArrayAllocDefaultNative, gcArrayAllocUniformNative, gcArrayAllocFixedNative,
		gcArrayCheckDefault, gcArrayCheckUniform, gcArrayCheckData, gcArrayCheckFixed:
		return true
	default:
		return false
	}
}

func stagedStructType(m *wasm.Module, typeIndex uint32) (wasm.SubType, bool) {
	if m == nil {
		return wasm.SubType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub, sub.Comp.Kind == wasm.CompStruct
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.SubType{}, false
}

func stagedArraySubtype(m *wasm.Module, typeIndex uint32) (wasm.SubType, bool) {
	if m == nil {
		return wasm.SubType{}, false
	}
	index := typeIndex
	for _, group := range m.Types {
		if index < uint32(len(group.SubTypes)) {
			sub := group.SubTypes[index]
			return sub, sub.Comp.Kind == wasm.CompArray
		}
		index -= uint32(len(group.SubTypes))
	}
	return wasm.SubType{}, false
}

func stagedStructField(m *wasm.Module, typeIndex, fieldIndex uint32) (wasm.FieldType, bool) {
	sub, ok := stagedStructType(m, typeIndex)
	if !ok || fieldIndex >= uint32(len(sub.Comp.Fields)) {
		return wasm.FieldType{}, false
	}
	return sub.Comp.Fields[fieldIndex], true
}

// Forwarded local reads occur after allocation, which may either preserve dirty
// pins or spill them through a helper. Recover from the current local state.
func (f *zT1Body) pushGCForwardedValue(value storage) {
	if value.kind == stLocalRef {
		x := int(value.aux)
		if reg, _, pinned := f.pinReg(x); pinned {
			f.recoverLocal(x)
			value.kind, value.reg = stLocalReg, reg
		} else if f.localConstZero(x) {
			value = zeroStorage(value.typ)
		}
	}
	f.pushValue(value)
}

// gcStructReduction proves a complete, effect-free unsigned induction sum whose
// per-iteration scalar comes from an immediately consumed fresh struct. Only
// allocation remains observable. The narrow whole-function proof excludes
// escaping identities, changed roots, interrupts, traps and intermediate stores.
func (f *zT1Body) gcStructReduction(code []byte) (uint32, bool) {
	if !f.gcStructHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, false
		}
	}
	return shared.MatchGCStructReduction(code, len(f.localType), f.stagedStructType, f.constructorSubtypeProof)
}

// Reduced functions have no native loop or guest call. Publish their segment
// bound after ordinary call-graph resolution: callers of the original looping
// body must not inherit this separate reduced-entry contract.
func mergeGCReducedBounds(ordinary, reduced []uint64) []uint64 {
	if len(ordinary) == 0 {
		return reduced
	}
	for i, bits := range reduced {
		ordinary[i] |= bits
	}
	return ordinary
}

func (f *zT1Body) constructorSubtypeProof(source, target uint32) bool {
	actual := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: source}), false)
	required := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: target}), false)
	return f.m.ReferenceTypeSubtype(actual, required)
}

func (f *zT1Body) recordGCOpcodeBytes(sub uint32, n int) {
	if n <= 0 || !diagnosticsEnabled || f.stats == nil {
		return
	}
	f.stats.GCCodeBytes.RecordOpcodeBytes(sub, n, false, f.gcOpcodeBarrier)
}
