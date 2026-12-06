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

func newValType(kind ValTypeKind, num NumType) ValType {
	return ValType{lo: uint64(kind)<<valKindShift | uint64(num)<<numTypeShift}
}

func RefVal(rt RefType) ValType {
	return ValType{lo: rt.lo | uint64(ValRef)<<valKindShift, hi: rt.hi}
}

func (v ValType) Kind() ValTypeKind { return ValTypeKind((v.lo & valKindMask) >> valKindShift) }

func (v ValType) Num() NumType { return NumType((v.lo & numTypeMask) >> numTypeShift) }

func (v ValType) Ref() RefType {
	return RefType{lo: v.lo &^ (valKindMask | numTypeMask | packedBit | packTypeMask | mutableBit), hi: v.hi}
}

func (o OptionalTypeIdx) Get() (TypeIdx, bool) {
	return TypeIdx{Index: uint32(o.bits), Rec: o.bits&optionalTypeIdxRec != 0}, o.bits&optionalTypeIdxPresent != 0
}

func (o OptionalTypeIdx) Present() bool { return o.bits&optionalTypeIdxPresent != 0 }

// NumDataSegments returns the number of decoded data segments, including
// compiler-private byte-backed views.
func (m *Module) NumDataSegments() int {
	if m.compactData != nil {
		return len(m.compactData)
	}
	return len(m.Data)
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

func (m *Module) ImportedFuncCount() int { return m.importCount(ExternFunc) }

// BranchHintsForFunc returns the ordered metadata hints for funcIndex. It does
// not allocate; most modules have no branch-hint section, and the section's
// function entries are already required to be sorted.
func (m *Module) BranchHintsForFunc(funcIndex uint32) []BranchHint {
	hints := m.BranchHints
	for len(hints) > 8 {
		mid := len(hints) / 2
		if hints[mid].FuncIndex < funcIndex {
			hints = hints[mid+1:]
		} else {
			hints = hints[:mid+1]
		}
	}
	for i := range hints {
		if hints[i].FuncIndex == funcIndex {
			return hints[i].Hints
		}
		if hints[i].FuncIndex > funcIndex {
			break
		}
	}
	return nil
}

func (m *Module) ImportedTableCount() int { return m.importCount(ExternTable) }

func (m *Module) ImportedMemCount() int { return m.importCount(ExternMem) }

func (m *Module) ImportedGlobalCount() int { return m.importCount(ExternGlobal) }

func (m *Module) ImportedTagCount() int { return m.importCount(ExternTag) }

//go:noinline
func (m *Module) importCount(k ExternKind) int {
	if m != nil && len(m.Imports) <= 32 {
		count := 0
		for i := range m.Imports {
			if m.Imports[i].Type.Kind == k {
				count++
			}
		}
		return count
	}
	imports := m.importIndex()
	if imports == nil {
		return 0
	}
	switch k {
	case ExternFunc:
		return len(imports.funcs)
	case ExternTable:
		return len(imports.tables)
	case ExternMem:
		return len(imports.memories)
	case ExternGlobal:
		return len(imports.globals)
	case ExternTag:
		return imports.tags
	default:
		return 0
	}
}

func (m *Module) FuncCount() int { return m.ImportedFuncCount() + len(m.FuncTypes) }

func (m *Module) TableCount() int { return m.ImportedTableCount() + len(m.Tables) }

func (m *Module) MemCount() int { return m.ImportedMemCount() + len(m.Memories) }

func (m *Module) GlobalCount() int { return m.ImportedGlobalCount() + len(m.Globals) }

func (m *Module) TagCount() int { return m.ImportedTagCount() + len(m.Tags) }

func (in *Instruction) Indices() []uint32 {
	if in.ext == nil {
		return nil
	}
	return in.ext.Indices
}

func (in *Instruction) ValTypes() []ValType {
	if in.ext == nil {
		return nil
	}
	return in.ext.ValTypes
}
