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
	"sort"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
)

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

func (f *fn) emitFB(r *wasm.Reader) error {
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

func (f *fn) setGCFreshStructFact(fact gcFreshStructFact) {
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

func (f *fn) getGCFreshStructFact() (gcFreshStructFact, bool) {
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

func (f *fn) gcFreshStructCandidate(st wasm.SubType) (storage, bool) {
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
		if len(f.intervalLast) == f.nLocals {
			return storage{}, false
		}
		forward.kind = stLocalRef
		forward.reg = regNone
	default:
		return storage{}, false
	}
	return forward, true
}

func (f *fn) prepareGCFreshStructFact(op byte) {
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

func (f *fn) prepareGCFreshStructFB(sub uint32) {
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

func (f *fn) bindOrInvalidateGCFreshStructLocal(local int) {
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

func (f *fn) invalidateGCFreshStructFact() {
	f.gcSubtypeProofN &^= gcFreshStructFactMode
}

func (f *fn) tryForwardGCFreshStructGet(typeIndex, fieldIndex uint32) bool {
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
func (f *fn) tryForwardGCConstructorGet(r *wasm.Reader, sourceType uint32, source wasm.SubType) (storage, wasm.Reader, bool) {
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
		if len(f.intervalLast) == f.nLocals {
			return storage{}, wasm.Reader{}, false
		}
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

func (f *fn) cachedGCSubtypeProof(source, target uint32) bool {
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

func (f *fn) emitGCI31Test(sub uint32, r *wasm.Reader) error {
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

func (f *fn) emitGCI31Cast(sub uint32, r *wasm.Reader) error {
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
			if fused, err := f.tryFuseFinalCastArrayGet(uint32(heap), sub == 23, r); fused || err != nil {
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

func (f *fn) tryFuseCastStructGet(typeIndex uint32, nullable, exactTarget bool, r *wasm.Reader) (bool, error) {
	if done, err := f.tryGCTrappingGuard(typeIndex, nullable, r); done || err != nil {
		return done, err
	}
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

func (f *fn) tryFuseFinalCastArrayLen(typeIndex uint32, nullable bool, r *wasm.Reader) (bool, error) {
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

func (f *fn) emitDynamicFunctionSubtypeTest(targetType uint32, nullable bool) error {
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

func (f *fn) emitLocalFunctionSubtypeIdentityCheck(value Reg, targetType uint32, nullable, exactTarget bool, trapCode uint32) {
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

func (f *fn) emitGCBranchCast(sub uint32, r *wasm.Reader) error {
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
	original := f.pushReg(value, mtI64) // original identity for either selected edge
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

func (f *fn) tryFuseI31RoundTrip(r *wasm.Reader) bool {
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

func (f *fn) emitGCI31(sub uint32) error {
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

func (f *fn) callGCStructHelper(helper uint32, params, results []wasm.ValType) error {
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

func (f *fn) recordGCFrameSafepoint(paramCount int) uint32 {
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

func (f *fn) gcFrameLocal(index int) bool {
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
func (f *fn) pushGCForwardedValue(value storage) {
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
