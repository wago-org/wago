// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"crypto/sha256"
	"encoding/binary"
)

// invalidateTypeAnalysisCaches starts a fresh validation view. Modules are
// immutable while a validation result is consumed, but callers may edit a
// module and validate it again; clear pointer-based indexes at that boundary so
// same-slice edits cannot leave stale subtype pointers or structural keys.
func (m *Module) invalidateTypeAnalysisCaches() {
	if m == nil {
		return
	}
	moduleTypeIndexDirectoryMu.Lock()
	m.typeIndexDirectory = nil
	moduleTypeIndexDirectoryMu.Unlock()
	moduleImportIndexDirectoryMu.Lock()
	m.importIndexDirectory = nil
	moduleImportIndexDirectoryMu.Unlock()

	structuralTypeCacheInitMu.Lock()
	if cache := m.structuralTypeCache; cache != nil {
		cache.mu.Lock()
		cache.owner, cache.groups, cache.flat = nil, 0, 0
		cache.keys = nil
		cache.groupDigests = nil
		cache.mu.Unlock()
	}
	structuralTypeCacheInitMu.Unlock()
}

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

// importEntry resolves an index in one import kind, or returns its local index.
// The measured crossover for cold directories is between 32 and 64 imports.
func (m *Module) importEntry(kind ExternKind, idx uint32) (entry int, local uint64) {
	if len(m.Imports) <= 32 {
		remaining := uint64(idx)
		for i := range m.Imports {
			if m.Imports[i].Type.Kind == kind {
				if remaining == 0 {
					return i, 0
				}
				remaining--
			}
		}
		return -1, remaining
	}
	directory := m.importIndex()
	var indexes []uint32
	switch kind {
	case ExternFunc:
		indexes = directory.funcs
	case ExternTable:
		indexes = directory.tables
	case ExternMem:
		indexes = directory.memories
	case ExternGlobal:
		indexes = directory.globals
	}
	if uint64(idx) < uint64(len(indexes)) {
		return int(indexes[idx]), 0
	}
	return -1, uint64(idx) - uint64(len(indexes))
}

// LocalCount returns the size of the wasm local index space for parameters plus
// compact declared-local runs. The overflow result is true only if the uint64
// count wrapped; callers with smaller frame limits must still enforce them.
func LocalCount(params []ValType, runs []LocalRun) (count uint64, overflow bool) {
	count = uint64(len(params))
	for _, run := range runs {
		if ^uint64(0)-count < uint64(run.Count) {
			return 0, true
		}
		count += uint64(run.Count)
	}
	return count, false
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

// MemoryType resolves a memory index across imported memories followed by local
// definitions without materializing a parallel index.
//
//go:noinline
func (m *Module) MemoryType(idx uint32) (MemType, bool) {
	if m == nil {
		return MemType{}, false
	}
	entry, local := m.importEntry(ExternMem, idx)
	if entry >= 0 {
		return m.Imports[entry].Type.MemType(), true
	}
	if local >= uint64(len(m.Memories)) {
		return MemType{}, false
	}
	return m.Memories[int(local)], true
}

// FuncTypeIndex returns the declared type index for a global function index.
func (m *Module) FuncTypeIndex(idx uint32) (TypeIdx, bool) {
	if m == nil {
		return TypeIdx{}, false
	}
	entry, local := m.importEntry(ExternFunc, idx)
	if entry >= 0 {
		return m.Imports[entry].Type.FuncType(), true
	}
	if local >= uint64(len(m.FuncTypes)) {
		return TypeIdx{}, false
	}
	return m.FuncTypes[int(local)], true
}

// FuncSignature returns the function signature for a global function index.
//
//go:noinline
func (m *Module) FuncSignature(idx uint32) (*CompType, bool) {
	typeIdx, ok := m.FuncTypeIndex(idx)
	if !ok {
		return nil, false
	}
	return m.typeFunc(typeIdx)
}

// LocalFuncType returns the stored function signature for a local
// (non-imported) function index. The returned pointer aliases module storage and
// may contain recursive-local TypeIdx values for signatures decoded inside
// recursive type groups. Use ResolvedLocalFuncType when callers need flattened
// module type indexes.
func (m *Module) LocalFuncType(localIdx int) (*CompType, bool) {
	if localIdx < 0 || localIdx >= len(m.FuncTypes) {
		return nil, false
	}
	return m.typeFunc(m.FuncTypes[localIdx])
}

func (m *Module) subtypeByTypeIdx(idx TypeIdx) (*SubType, bool) {
	st, _, ok := m.subtypeByTypeIdxWithRecGroup(idx)
	return st, ok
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

//go:noinline
func (m *Module) subtypeByTypeIdxWithRecGroup(idx TypeIdx) (*SubType, int, bool) {
	if idx.Rec {
		return nil, 0, false
	}
	if len(m.Types) <= 8 {
		remaining := uint64(idx.Index)
		for group := range m.Types {
			if remaining < uint64(len(m.Types[group].SubTypes)) {
				return &m.Types[group].SubTypes[remaining], group, true
			}
			remaining -= uint64(len(m.Types[group].SubTypes))
		}
		return nil, 0, false
	}
	directory := m.typeIndex()
	if uint64(idx.Index) >= uint64(len(directory.flat)) {
		return nil, 0, false
	}
	ref := directory.flat[idx.Index]
	return ref.st, ref.recGroup, true
}

//go:noinline
func (m *Module) typeFunc(idx TypeIdx) (*CompType, bool) {
	st, ok := m.subtypeByTypeIdx(idx)
	if !ok || st.Comp.Kind != CompFunc {
		return nil, false
	}
	return &st.Comp, true
}

// ResolveTypeFunc writes the function signature at a flattened module type
// index to dst. Non-recursive parameter and result slices alias immutable
// module storage; recursive-local indexes are resolved into exact owned slices.
// Callers must not mutate aliased slices and must not retain them beyond m.
//
//go:noinline
func (m *Module) ResolveTypeFunc(typeIdx uint32, dst *CompType) bool {
	return m.resolveTypeFunc(TypeIdx{Index: typeIdx}, dst, true)
}

func (m *Module) resolveTypeFunc(idx TypeIdx, dst *CompType, aliasNonRecursive bool) bool {
	st, recGroup, ok := m.subtypeByTypeIdxWithRecGroup(idx)
	if !ok || st.Comp.Kind != CompFunc || dst == nil {
		return false
	}
	if aliasNonRecursive && !funcTypeHasRecIndexes(&st.Comp) {
		*dst = st.Comp
	} else {
		*dst = m.resolveCompTypeRecIndexes(st.Comp, recGroup)
	}
	return true
}

func funcTypeHasRecIndexes(ct *CompType) bool {
	for _, t := range ct.Params {
		if t.Kind() == ValRef && t.Ref().Heap().Kind() == HeapTypeIndex && t.Ref().Heap().Type().Rec {
			return true
		}
	}
	for _, t := range ct.Results {
		if t.Kind() == ValRef && t.Ref().Heap().Kind() == HeapTypeIndex && t.Ref().Heap().Type().Rec {
			return true
		}
	}
	return false
}

// TypeFunc returns the stored function type at a flattened module type index.
// The returned pointer aliases module storage and may contain recursive-local
// TypeIdx values for signatures decoded inside recursive type groups. Use
// ResolvedTypeFunc when callers need flattened module type indexes.
func (m *Module) TypeFunc(typeIdx uint32) (*CompType, bool) {
	return m.typeFunc(TypeIdx{Index: typeIdx})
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

// StructuralTypeKeyChecked is stable across modules with equivalent indexed or
// recursive graphs. It bounds canonicalization work and shares completed group
// digests in the module-local type-key cache. The boolean is false for a
// non-function type, malformed graph, or a graph exceeding the work limit.
func (m *Module) StructuralTypeKeyChecked(typeIdx uint32) (uint64, bool) {
	sub, group, ok := m.subtypeByTypeIdxWithRecGroup(TypeIdx{Index: typeIdx})
	if !ok || sub.Comp.Kind != CompFunc {
		return 0, false
	}
	ft := &sub.Comp
	if compTypeHasIndexedReferences(ft) || len(m.Types[group].SubTypes) > 1 || !sub.Final || len(sub.Supers) != 0 || sub.Metadata.Describes.Present() || sub.Metadata.Descriptor.Present() {
		return m.structuralIndexedFuncTypeKey(typeIdx)
	}
	return StructuralFuncTypeKey(ft), true
}

func StructuralFuncTypeKey(ft *CompType) uint64 {
	const smallSignatureValues = 16
	const maxInlineValues = 512
	count := len(ft.Params) + len(ft.Results)
	if count <= smallSignatureValues {
		// TinyGo can place buffers passed to SHA-256 in the heap.
		// Keep the common native signatures small even on that path.
		var encoded [9 + 4*smallSignatureValues]byte
		return hashStructuralFuncType(ft, encoded[:])
	}
	if count > maxInlineValues {
		return hashStructuralFuncType(ft, make([]byte, 9+4*count))
	}
	var encoded [9 + 4*maxInlineValues]byte
	return hashStructuralFuncType(ft, encoded[:])
}

func hashStructuralFuncType(ft *CompType, encoded []byte) uint64 {
	binary.LittleEndian.PutUint32(encoded, uint32(len(ft.Params)))
	offset := encodeStructuralFuncValues(encoded, 4, ft.Params)
	encoded[offset] = 0xfe
	binary.LittleEndian.PutUint32(encoded[offset+1:], uint32(len(ft.Results)))
	end := encodeStructuralFuncValues(encoded, offset+5, ft.Results)
	sum := sha256.Sum256(encoded[:end])
	return binary.LittleEndian.Uint64(sum[:8])
}

func encodeStructuralFuncValues(encoded []byte, offset int, types []ValType) int {
	for _, t := range types {
		encoded[offset] = byte(t.Kind())
		offset++
		switch t.Kind() {
		case ValNum:
			encoded[offset] = byte(t.Num())
			offset++
		case ValRef:
			flags := byte(0)
			rt := t.Ref()
			if rt.Nullable() {
				flags |= 1
			}
			if rt.Exact() {
				flags |= 2
			}
			encoded[offset] = flags
			encoded[offset+1] = byte(rt.Heap().Kind())
			encoded[offset+2] = byte(rt.Heap().Abs())
			offset += 3
		}
	}
	return offset
}
