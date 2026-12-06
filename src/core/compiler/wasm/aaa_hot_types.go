// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func AbsHeap(abs AbsHeapType) HeapType {
	return HeapType{lo: uint64(HeapAbs)<<heapKindShift | uint64(abs)<<heapAbsShift}
}

func (h HeapType) Kind() HeapTypeKind { return HeapTypeKind((h.lo >> heapKindShift) & heapKindMask) }

func (h HeapType) Abs() AbsHeapType { return AbsHeapType((h.lo & heapAbsMask) >> heapAbsShift) }

func (h HeapType) Type() TypeIdx {
	return TypeIdx{Index: uint32(h.hi), Rec: h.lo&typeRecBit != 0}
}

func AbsRef(abs AbsHeapType) RefType {
	h := AbsHeap(abs)
	return RefType{lo: h.lo | nullableBit | bareBit, hi: h.hi}
}

func Ref(nullable bool, heap HeapType, exact bool) RefType {
	lo := heap.lo
	if nullable {
		lo |= nullableBit
	}
	if exact {
		lo |= exactBit
	}
	return RefType{lo: lo, hi: heap.hi}
}

func (rt RefType) Nullable() bool { return rt.lo&nullableBit != 0 }

func (rt RefType) Exact() bool { return rt.lo&exactBit != 0 }

func (rt RefType) Heap() HeapType {
	return HeapType{lo: rt.lo & (heapKindMask | heapAbsMask | typeRecBit | defPresentBit | defKindMask | defKindValidBit), hi: rt.hi}
}

func RefVal(rt RefType) ValType {
	return ValType{lo: rt.lo | uint64(ValRef)<<valKindShift, hi: rt.hi}
}

func (v ValType) Ref() RefType {
	return RefType{lo: v.lo &^ (valKindMask | numTypeMask | packedBit | packTypeMask | mutableBit), hi: v.hi}
}

// DataSegment returns a value view of one data segment. Its byte slices borrow
// the same immutable input storage as ordinary byte-backed decoded modules.
func (m *Module) DataSegment(index int) Data {
	if m.compactData == nil {
		return m.Data[index]
	}
	r := m.compactData[index]
	d := Data{Mode: DataMode{Kind: r.kind, Mem: MemIdx(r.memory)}, Init: m.compactDataBytes[r.initStart:r.initEnd]}
	if r.kind == DataActive {
		d.Mode.Offset.BodyBytes = m.compactDataBytes[r.offsetStart:r.offsetEnd]
	}
	return d
}

func (m *Module) FuncCount() int { return m.ImportedFuncCount() + len(m.FuncTypes) }

func (in *Instruction) Indices() []uint32 {
	if in.ext == nil {
		return nil
	}
	return in.ext.Indices
}
