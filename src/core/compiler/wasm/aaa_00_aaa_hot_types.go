// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors


package wasm

func newValType(kind ValTypeKind, num NumType) ValType {
	return ValType{lo: uint64(kind)<<valKindShift | uint64(num)<<numTypeShift}
}

func (v ValType) Kind() ValTypeKind { return ValTypeKind((v.lo & valKindMask) >> valKindShift) }

func (v ValType) Num() NumType { return NumType((v.lo & numTypeMask) >> numTypeShift) }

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

func (m *Module) TableCount() int { return m.ImportedTableCount() + len(m.Tables) }

func (m *Module) MemCount() int { return m.ImportedMemCount() + len(m.Memories) }

func (m *Module) GlobalCount() int { return m.ImportedGlobalCount() + len(m.Globals) }

func (m *Module) TagCount() int { return m.ImportedTagCount() + len(m.Tags) }

func (in *Instruction) ValTypes() []ValType {
	if in.ext == nil {
		return nil
	}
	return in.ext.ValTypes
}
