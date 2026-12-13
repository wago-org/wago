// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func (m *Module) typeIndex() *moduleTypeIndexDirectory {
	if m == nil {
		return nil
	}
	var owner *RecType
	if len(m.Types) != 0 {
		owner = &m.Types[0]
	}
	moduleTypeIndexDirectoryMu.RLock()
	directory := m.typeIndexDirectory
	if directory != nil && directory.owner == owner && directory.groups == len(m.Types) {
		moduleTypeIndexDirectoryMu.RUnlock()
		return directory
	}
	moduleTypeIndexDirectoryMu.RUnlock()

	moduleTypeIndexDirectoryMu.Lock()
	defer moduleTypeIndexDirectoryMu.Unlock()
	directory = m.typeIndexDirectory
	if directory != nil && directory.owner == owner && directory.groups == len(m.Types) {
		return directory
	}
	directory = &moduleTypeIndexDirectory{owner: owner, groups: len(m.Types), bases: make([]int, len(m.Types)+1)}
	total := 0
	for group := range m.Types {
		total += len(m.Types[group].SubTypes)
	}
	directory.flat = make([]moduleSubTypeRef, 0, total)
	total = 0
	for group := range m.Types {
		directory.bases[group] = total
		for member := range m.Types[group].SubTypes {
			directory.flat = append(directory.flat, moduleSubTypeRef{st: &m.Types[group].SubTypes[member], recGroup: group})
		}
		total += len(m.Types[group].SubTypes)
	}
	directory.bases[len(m.Types)] = total
	m.typeIndexDirectory = directory
	return directory
}

// LocalType resolves a wasm local index without expanding run-length encoded
// declared locals, keeping validation/build/codegen memory proportional to local
// runs rather than potentially enormous local counts.
func LocalType(params []ValType, runs []LocalRun, idx uint32) (ValType, bool) {
	if uint64(idx) < uint64(len(params)) {
		return params[idx], true
	}
	rem := uint64(idx) - uint64(len(params))
	for _, run := range runs {
		if rem < uint64(run.Count) {
			return run.Type, true
		}
		rem -= uint64(run.Count)
	}
	return ValType{}, false
}

// GlobalValueType returns the canonical global value type.
func GlobalValueType(gt GlobalType) ValType { return gt.Type }

// TableType resolves a table index across imported tables followed by local
// definitions without materializing a parallel index. The module validator,
// frontend support pass, and direct backend use the same declaration order.
//
//go:noinline
func (m *Module) TableType(idx uint32) (TableType, bool) {
	if m == nil {
		return TableType{}, false
	}
	entry, local := m.importEntry(ExternTable, idx)
	if entry >= 0 {
		return m.Imports[entry].Type.TableType(), true
	}
	if local >= uint64(len(m.Tables)) {
		return TableType{}, false
	}
	return m.Tables[int(local)].Type, true
}

// TypeSubType returns the stored subtype at a flattened module type index.
// The returned pointer aliases immutable module storage. The module's cached
// type directory keeps lookup constant-time for nontrivial recursive-group
// directories.
func (m *Module) TypeSubType(typeIdx uint32) (*SubType, bool) {
	if m == nil {
		return nil, false
	}
	return m.subtypeByTypeIdx(TypeIdx{Index: typeIdx})
}

// TypeFunc returns the stored function type at a flattened module type index.
// The returned pointer aliases module storage and may contain recursive-local
// TypeIdx values for signatures decoded inside recursive type groups. Use
// ResolvedTypeFunc when callers need flattened module type indexes.
func (m *Module) TypeFunc(typeIdx uint32) (*CompType, bool) {
	return m.typeFunc(TypeIdx{Index: typeIdx})
}

// AppendFuncType appends a final standalone function type to m.Types, clears
// cached type directories, and returns its flattened TypeIdx.
func (m *Module) AppendFuncType(params, results []ValType) TypeIdx {
	idx := uint32(m.flattenedTypeCount())
	m.Types = append(m.Types, RecType{
		SubTypes: []SubType{{
			Final: true,
			Comp: CompType{
				Kind:    CompFunc,
				Params:  params,
				Results: results,
			},
		}},
	})
	m.typeIndexDirectory = nil
	m.structuralTypeCache = nil
	return TypeIdx{Index: idx}
}

// GlobalTypeByIndex returns the declared type for a wasm global index.
func (m *Module) GlobalTypeByIndex(idx uint32) (GlobalType, bool) {
	if m == nil {
		return GlobalType{}, false
	}
	entry, local := m.importEntry(ExternGlobal, idx)
	if entry >= 0 {
		return m.Imports[entry].Type.GlobalType(), true
	}
	if local >= uint64(len(m.Globals)) {
		return GlobalType{}, false
	}
	return m.Globals[int(local)].Type, true
}
