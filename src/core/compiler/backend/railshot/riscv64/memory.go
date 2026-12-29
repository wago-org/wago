// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"bytes"
	"fmt"

	"github.com/wago-org/wago/internal/buildfeatures"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	native "github.com/wago-org/wago/src/core/runtime/riscv64"
)

const TrapMemoryBounds = 5

type globalSpec struct {
	wide, mutable, reference, functionRef bool
	value                                 uint64
	typ                                   wasm.ValType
}
type functionSpec struct {
	params, results []bool
	key             uint64
	signature       *wasm.CompType
}
type memorySpec struct {
	min              uint32
	max              uint64
	hasMax, imported bool
	module, name     string
}
type moduleState struct {
	referenceDirectoryAdmitted bool // immutable module directory checked by the first integer fallback
	sourceFunctions            *sourceFunctionTypeDirectory
	production                 bool
	integerSourceLimit         int
	publicReferences           bool
	publicReferenceStores      bool
	exceptionModule            *wasm.Module
	localTailCalls             bool
	foreignTableCalls          bool
	importTailCalls            bool
	dynamicTailCalls           bool
	referenceCalls             bool
	// The exact public two-token boundary may pass one authenticated funcref
	// argument through call_ref in addition to the callable target reference.
	publicReferenceCarriers            bool
	publicDynamicHostReferenceCarriers bool
	// Exact GC/i31 qualification profiles.
	i31Core                           bool
	i31RefTest                        bool
	i31RefEq                          bool
	gcRefEq                           bool
	gcRefTestTable                    bool
	gcRefTestConcrete                 bool
	gcRefTestAbstract                 bool
	gcBrOnCastNullability             bool
	gcStructGet                       bool
	gcStructMutation                  bool
	gcStructNull                      bool
	gcStructPacked                    bool
	gcStructBasic                     bool
	gcStructGlobals                   bool
	gcArrayLocal                      bool
	gcArrayUniform                    bool
	gcArrayFixedLocal                 bool
	gcArrayFixedOfficial              bool
	gcArrayPackedData                 bool
	gcArrayReference                  bool
	gcArrayInitElem                   bool
	gcArrayInitData                   bool
	gcArrayInitDataWide               bool
	gcArrayFill                       bool
	gcArrayCopy                       bool
	gcRootedScalar                    bool
	gcTypeSubtypingRecursiveFunctions bool
	gcTypeSubtypingRefFuncGlobals     bool
	gcTypeSubtypingRuntimeCallCast    bool
	gcTypeSubtypingFinalityCallCast   bool
	gcTypeSubtypingTypedTableCall     bool
	gcTypeSubtypingRefTestSingle      bool
	gcTypeSubtypingRefTestVariant     uint8
	gcTypeSubtypingLink               uint8
	gcTypeSubtypingDuplicateRecursive bool
	// Private reference signatures use same-image direct calls. Descriptor calls
	// stay numeric; the flag alone never grants source/artifact admission.
	referenceFunctions      bool
	core3RefIsNullExecution bool
	declarationExternRefs   bool
	declarationNonnullRefs  bool
	importReferences        bool
	localMutableReferences  bool
	// Exact imported mutable-funcref writes use the parked ownership bridge.
	mutableFuncrefGlobalClear             bool
	mutableFuncrefGlobalSetSelf           bool
	mutableFuncrefGlobalCopy              bool
	mutableFuncrefGlobalMove              bool
	mutableFuncrefGlobalBidirectionalCopy bool
	mutableFuncrefGlobalLocalCopy         bool
	mutableFuncrefGlobalLocalPublish      bool
	mutableFuncrefGlobalLocalTransfer     bool
	mutableFuncrefGlobalLocalExport       bool
	mutableFuncrefGlobalLocalObserve      bool
	mutableFuncrefGlobalLocalCall         bool
	ownedTable                            bool
	ownedTableGrowth                      bool
	table64                               bool
	tableAddr64                           []bool
	// Compact reference tables store one authenticated opaque carrier per
	// eight-byte row. Funcref tables retain their 32-byte callable descriptor
	// rows. Keep physical layout independent from the table index width.
	tableCompactRef   []bool
	elementGCRef      []bool
	elementCount      int
	memory            *memorySpec
	memoryCount       int
	memories          []wasm.MemType
	indexedMemories   bool
	globals           []globalSpec
	data              []native.MemoryInitializer
	passiveData       [][]byte // all Wasm data indices; active entries are dropped/nil
	functions         []functionSpec
	importedFunctions int
	types             []functionSpec
	// recTypeDir preserves recursive-group boundaries for the generic rooted GC
	// profile with bounded O(1) flattened lookup.
	recTypeDir     internalReferenceTypeDirectory
	resultCapacity int
	capacity       int
	memoryExports  map[string]bool
	globalExports  map[string]int
}

func (s *moduleState) publicReferenceCarrierType(index uint32) bool {
	return s != nil && s.publicReferenceCarriers && (index == 0 || s.publicDynamicHostReferenceCarriers && index == 2)
}

func (s *moduleState) tableWidth(index uint32) (wide bool, ok bool) {
	if s == nil || !s.ownedTable {
		return false, false
	}
	if len(s.tableAddr64) == 0 {
		return s.table64, index == 0
	}
	if uint64(index) >= uint64(len(s.tableAddr64)) {
		return false, false
	}
	return s.tableAddr64[index], true
}

func (s *moduleState) tableCompactReference(index uint32) (compact bool, ok bool) {
	if s == nil || !s.ownedTable {
		return false, false
	}
	// Legacy private fixtures and single-table pilots predate the layout
	// directory; their only admitted representation is the funcref descriptor.
	if len(s.tableCompactRef) == 0 {
		_, ok = s.tableWidth(index)
		return false, ok
	}
	if uint64(index) >= uint64(len(s.tableCompactRef)) {
		return false, false
	}
	return s.tableCompactRef[index], true
}

func (s *moduleState) gcElementReference(index uint32) bool {
	return s != nil && uint64(index) < uint64(len(s.elementGCRef)) && s.elementGCRef[index]
}

func plainConst(expr wasm.Expr, wide bool) (uint64, error) {
	r := wasm.ReaderFrom(expr.BodyBytes)
	op, err := r.Byte()
	if err != nil {
		return 0, unsupported("empty constant expression")
	}
	var v uint64
	if wide && op == 0x42 {
		x, e := r.I64()
		v, err = uint64(x), e
	} else if !wide && op == 0x41 {
		x, e := r.I32()
		v, err = uint64(uint32(x)), e
	} else {
		return 0, unsupported("nonliteral initializer")
	}
	if err != nil {
		return 0, err
	}
	end, err := r.Byte()
	if err != nil || end != 0x0b || r.HasNext() {
		return 0, unsupported("extended initializer")
	}
	return v, nil
}

// admitStateOnlyExternrefGlobals recognizes a bounded directory containing at
// least one immutable null externref global plus optional immutable literal
// scalar globals in an otherwise empty public module. This declaration-only
// profile does not enable executable externref carriers, imports, mutation, or
// non-null reference ownership. Externref initializers may only copy null from
// an earlier immutable externref global; scalar initializer chains remain out
// of scope.
func admitStateOnlyExternrefGlobals(m *wasm.Module, production, public bool) bool {
	if !production || !public || len(m.Imports) != 0 || len(m.Types) != 0 || len(m.FuncTypes) != 0 || len(m.Code) != 0 || len(m.Globals) == 0 || len(m.Globals) > 256 || len(m.Exports) > 256 || m.Start != nil {
		return false
	}
	if len(m.Tables) != 0 || len(m.Memories) != 0 || len(m.Elements) != 0 || len(m.Tags) != 0 || len(m.StringRefs) != 0 || len(m.Data) != 0 || m.DataCount != nil || m.BranchHints != nil || m.UsesCompactImports {
		return false
	}
	for _, export := range m.Exports {
		if export.Index.Kind != wasm.ExternGlobal || uint64(export.Index.Index) >= uint64(len(m.Globals)) {
			return false
		}
	}
	hasExternref := false
	for i, g := range m.Globals {
		if g.Type.Mutable || len(g.Init.Instrs) != 0 {
			return false
		}
		if wasm.EqualValType(g.Type.Type, wasm.ExternRef) {
			hasExternref = true
			if bytes.Equal(g.Init.BodyBytes, []byte{0xd0, 0x6f, 0x0b}) {
				continue
			}
			if admitGlobalExpression(g.Init, m, wasm.ExternRef, i) == nil {
				continue
			}
			return false
		}
		if !scalarType(g.Type.Type, true) {
			return false
		}
		if _, err := plainScalarConst(g.Init, g.Type.Type, true); err != nil {
			return false
		}
	}
	return hasExternref
}

func admitStateMode(m *wasm.Module, production bool) (moduleState, error) {
	return admitStatePolicy(m, production, false, false, false)
}
func admitStatePolicy(m *wasm.Module, production, hostImports, publicExports, importedTables bool) (moduleState, error) {
	return admitStatePolicyCore(m, production, hostImports, publicExports, importedTables, false)
}
func admitStatePolicyCore(m *wasm.Module, production, hostImports, publicExports, importedTables, skipGCRefProbes bool) (moduleState, error) {
	s := moduleState{publicReferences: production && publicExports && importedTables, production: production, memoryExports: make(map[string]bool), globalExports: make(map[string]int)}
	if production && publicExports && admitPublicTypeDeclarations(m) {
		return s, nil
	}
	var gcRootedScalar bool
	var legacyGC legacyGCStateProducts
	var legacyI31 bool
	var i31RefEq bool
	if !skipGCRefProbes {
		gcRootedScalar = admitRV64GCRootedScalarModule(m)
		if buildfeatures.GC != 0 {
			legacyGC = admitLegacyGCStateProducts(m)
		}
		legacyI31 = buildfeatures.GC != 0 && legacyGC.i31Core
		i31RefEq = gcRootedScalar || buildfeatures.GC != 0 && (admitRV64ImmediateReferenceModule(m) || legacyI31 && (admitRV64I31RefEqPilot(m) || legacyGC.refEq))
		s.mutableFuncrefGlobalClear = admitMutableFunctionGlobalClear(m)
		s.mutableFuncrefGlobalSetSelf = admitMutableFunctionGlobalSetSelf(m)
		s.mutableFuncrefGlobalCopy = admitMutableFunctionGlobalCopy(m)
		s.mutableFuncrefGlobalMove = admitMutableFunctionGlobalMove(m)
		s.mutableFuncrefGlobalBidirectionalCopy = admitMutableFunctionGlobalBidirectionalCopy(m)
		s.mutableFuncrefGlobalLocalCopy = admitMutableFunctionGlobalLocalCopy(m)
		s.mutableFuncrefGlobalLocalPublish = admitMutableFunctionGlobalLocalPublish(m)
		s.mutableFuncrefGlobalLocalTransfer = admitMutableFunctionGlobalLocalTransfer(m)
		s.mutableFuncrefGlobalLocalExport = admitMutableFunctionGlobalLocalExport(m)
		s.mutableFuncrefGlobalLocalObserve = admitMutableFunctionGlobalLocalObserve(m)
		s.mutableFuncrefGlobalLocalCall = admitMutableFunctionGlobalLocalCall(m)
		s.publicReferenceStores = buildfeatures.ReferenceSignatures && s.publicReferences && (gcRootedScalar || admitPublicPrimitiveReferenceModule(m, false) || admitPublicPrimitiveReferenceModule(m, true))
	}
	s.importReferences = production && (importedTables || gcRootedScalar)
	if production && gcRootedScalar {
		// Rooted admission proves every compact reference global and every
		// width-sensitive use. Mutable local and imported GC cells therefore use
		// the ordinary shared 64-bit global slot, not the funcref park bridge.
		s.localMutableReferences = true
	}
	if !skipGCRefProbes && production && publicExports && importedTables {
		mutableFunctionGlobals, err := admitLocalMutableFunctionGlobals(m)
		if err != nil {
			return s, err
		}
		s.localMutableReferences = s.publicReferenceStores || s.localMutableReferences || mutableFunctionGlobals || admitMutableFunctionGlobalGet(m) || s.mutableFuncrefGlobalClear || s.mutableFuncrefGlobalSetSelf || s.mutableFuncrefGlobalCopy || s.mutableFuncrefGlobalMove || s.mutableFuncrefGlobalBidirectionalCopy || s.mutableFuncrefGlobalLocalCopy || s.mutableFuncrefGlobalLocalPublish || s.mutableFuncrefGlobalLocalTransfer || s.mutableFuncrefGlobalLocalExport || s.mutableFuncrefGlobalLocalObserve || s.mutableFuncrefGlobalLocalCall
	}
	s.indexedMemories = production && publicExports
	var tableErr error
	s.ownedTable, tableErr = admitTableProfileCore(m, production, importedTables, skipGCRefProbes)
	s.elementCount = len(m.Elements)
	if gcRootedScalar {
		s.elementGCRef = make([]bool, len(m.Elements))
		for index := range m.Elements {
			elem := &m.Elements[index]
			s.elementGCRef[index] = elem.Kind.Kind == wasm.ElemTypedExprs && rootedScalarTableReference(wasm.RefVal(elem.Kind.Ref), m)
		}
	}
	if s.ownedTable {
		s.tableAddr64 = make([]bool, m.TableCount())
		s.tableCompactRef = make([]bool, m.TableCount())
		for index := range s.tableAddr64 {
			t, _ := m.TableType(uint32(index))
			s.tableAddr64[index] = t.Limits.Addr64
			elem := wasm.RefVal(t.Ref)
			s.tableCompactRef[index] = wasm.ExternReferenceType(elem) || exceptionReferenceType(elem) || gcRootedScalar && rootedScalarTableReference(elem, m) || (legacyGC.refTestTable || legacyGC.refTestConcrete) && wasm.EqualValType(elem, wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapStruct), false))) || legacyI31 && (immediateCollectorType(elem) || wasm.EqualValType(elem, wasm.I31Ref) || isI31CoreRef(elem) || wasm.EqualValType(elem, wasm.AnyRef) || i31RefEq && wasm.EqualValType(elem, wasm.EqRef))
			if index == 0 {
				// The frontend reserves max(1024,2*min) for observable no-max growth.
				s.table64 = t.Limits.Addr64
				s.ownedTableGrowth = importedTables || t.Limits.HasMax || t.Limits.Min <= MaxOwnedTableEntries/2
			}
		}
	}
	if tableErr != nil {
		return s, tableErr
	}
	maxImports := 1
	if production {
		maxImports = productionImportLimit(publicExports)
	} // 256 globals and one memory
	maxMemories := 1
	if s.indexedMemories {
		maxMemories = MaxProductionMemories
	}
	if len(m.Imports) > maxImports || len(m.Memories) > maxMemories {
		return s, unsupported("import/memory count bound")
	}
	for _, im := range m.Imports {
		switch im.Type.Kind {
		case wasm.ExternFunc:
			if !production || !hostImports || s.ownedTable && !importedTables {
				return s, unsupported("function imports require qualified dynamic bindings and retained table contexts")
			}
			s.importedFunctions++
		case wasm.ExternTable:
			if !production || !importedTables || !s.ownedTable {
				return s, unsupported("imported table requires the retained public table ABI")
			}
		case wasm.ExternMem:
			s.memoryCount++
			if s.memoryCount > maxMemories {
				return s, unsupported("multiple memories")
			}
			t := im.Type.MemType()
			s.memories = append(s.memories, t)
			if err := admitMemoryType(t, production, publicExports); err != nil {
				return s, err
			}
			if s.memory == nil {
				s.memory = &memorySpec{min: uint32(t.Limits.Min), max: t.Limits.Max, hasMax: t.Limits.HasMax, imported: true, module: im.Module, name: im.Name}
			}
		case wasm.ExternGlobal:
			if !production {
				return s, unsupported("isolated global import")
			}
			g := im.Type.GlobalType()
			reference := publicExports && (importedTables || admitStateOnlyMutableFunctionGlobalImport(m) || admitMutableFunctionGlobalGet(m) || s.mutableFuncrefGlobalClear || s.mutableFuncrefGlobalSetSelf || s.mutableFuncrefGlobalCopy || s.mutableFuncrefGlobalMove || s.mutableFuncrefGlobalBidirectionalCopy || s.mutableFuncrefGlobalLocalCopy || s.mutableFuncrefGlobalLocalPublish || s.mutableFuncrefGlobalLocalTransfer) && admitImportedFunctionGlobal(m, g)
			collectorReference := gcRootedScalar && rootedScalarTableReference(g.Type, m)
			if !scalarType(g.Type, true) && !reference && !collectorReference {
				return s, unsupported("nonscalar global import")
			}
			s.globals = append(s.globals, globalSpec{wide: reference || collectorReference || scalarWide(g.Type), mutable: g.Mutable, reference: collectorReference || reference && wasm.EqualValType(g.Type, wasm.ExternRef), typ: g.Type})
		default:
			return s, unsupported("nonmemory/nonglobal import")
		}
	}
	for _, t := range m.Memories {
		s.memories = append(s.memories, t)
		s.memoryCount++
		if s.memoryCount > maxMemories {
			return s, unsupported("multiple memories")
		}
		if err := admitMemoryType(t, production, publicExports); err != nil {
			return s, err
		}
		if s.memory == nil {
			s.memory = &memorySpec{min: uint32(t.Limits.Min), max: t.Limits.Max, hasMax: t.Limits.HasMax}
		}
	}
	if len(s.globals)+len(m.Globals) > productionGlobalLimit(production && publicExports) || len(m.Data) > native.MaxDataSegments && !(production && publicExports) {
		return s, unsupported("state count bound")
	}
	importedGlobals := len(s.globals)
	stateOnlyExternrefs := !skipGCRefProbes && buildfeatures.ReferenceTypes != 0 && admitStateOnlyExternrefGlobals(m, production, publicExports)
	var aggregateParser *rootedScalarReferenceInitializer
	if gcRootedScalar {
		aggregateParser = newRootedScalarReferenceInitializer(m)
	}
	immediate := !skipGCRefProbes && buildfeatures.GC != 0 && production && publicExports && admitRV64ImmediateReferenceModule(m)
	for i, g := range m.Globals {
		if buildfeatures.ReferenceSignatures && production && publicExports && abstractCollectorNullInitializer(g) || immediate && immediateCollectorType(g.Type.Type) && immediateReferenceInitializer(g.Init, m) {
			s.globals = append(s.globals, globalSpec{wide: true, reference: true, mutable: g.Type.Mutable, typ: g.Type.Type})
			continue
		}
		if gcRootedScalar && g.Type.Type.Kind() == wasm.ValRef {
			if !admitPrimitiveReferenceGlobalInitializer(g, m, importedGlobals+i) && !rootedScalarReferenceGlobalInitializer(g, aggregateParser, importedGlobals+i) {
				return s, unsupported("generic rooted reference global initializer")
			}
			s.globals = append(s.globals, globalSpec{wide: true, reference: true, mutable: g.Type.Mutable, typ: g.Type.Type})
			continue
		}
		if s.publicReferenceStores && g.Type.Type.Kind() == wasm.ValRef && !wasm.EqualValType(g.Type.Type, wasm.FuncRef) && !wasm.EqualValType(g.Type.Type, wasm.ExternRef) {
			if !admitPrimitiveReferenceGlobalInitializer(g, m, importedGlobals+i) {
				return s, unsupported("typed reference global requires a compatible initializer")
			}
			s.globals = append(s.globals, globalSpec{wide: true, reference: true, mutable: g.Type.Mutable, typ: g.Type.Type})
			continue
		}
		if s.mutableFuncrefGlobalLocalCall && i == 0 {
			s.globals = append(s.globals, globalSpec{wide: true, reference: true, mutable: true, typ: g.Type.Type})
			continue
		}
		if _, ok := privateIndexedFunctionGlobal(g, m); ok {
			if !production || !publicExports {
				return s, unsupported("private indexed reference global requires the public typed-reference profile")
			}
			s.globals = append(s.globals, globalSpec{wide: true, reference: true, typ: g.Type.Type})
			continue
		}
		if legacyGC.typeSubtypingRefFuncGlobals && g.Type.Type.Kind() == wasm.ValRef {
			s.globals = append(s.globals, globalSpec{wide: true, typ: g.Type.Type})
			continue
		}
		if legacyGC.extern && g.Type.Type.Kind() == wasm.ValRef {
			// The exact classifier pins both conversion initializers to null.
			s.globals = append(s.globals, globalSpec{wide: true, typ: g.Type.Type})
			continue
		}
		if (legacyGC.structPacked || legacyGC.structBasic || legacyGC.structNumericGlobals || legacyGC.arrayFixedOfficial || legacyGC.arrayPackedData || legacyGC.arrayReference || legacyGC.arrayInitElem || legacyGC.arrayInitData || legacyGC.arrayFill || legacyGC.arrayCopy) && g.Type.Type.Kind() == wasm.ValRef {
			s.globals = append(s.globals, globalSpec{wide: true, mutable: g.Type.Mutable, typ: g.Type.Type})
			continue
		}
		if legacyI31 && (isI31CoreRef(g.Type.Type) || wasm.EqualValType(g.Type.Type, wasm.I31Ref) || wasm.EqualValType(g.Type.Type, wasm.AnyRef)) {
			v, err := i31CoreGlobalValue(g.Init)
			if err != nil {
				return s, err
			}
			s.globals = append(s.globals, globalSpec{wide: true, mutable: g.Type.Mutable, value: v, typ: g.Type.Type})
			continue
		}
		if wasm.EqualValType(g.Type.Type, wasm.ExternRef) {
			if !stateOnlyExternrefs && (!s.publicReferences || !admitPrimitiveReferenceGlobalInitializer(g, m, importedGlobals+i)) {
				return s, unsupported("externref global requires a validated nullable initializer")
			}
			s.globals = append(s.globals, globalSpec{wide: true, mutable: g.Type.Mutable, reference: true, typ: g.Type.Type})
			continue
		}
		if wasm.EqualValType(g.Type.Type, wasm.FuncRef) {
			if !publicExports || !importedTables {
				return s, unsupported("reference global requires retained public table")
			}
			if !admitPrimitiveReferenceGlobalInitializer(g, m, len(s.globals)) {
				if err := admitLocalFunctionGlobal(g, m, len(s.globals), s.localMutableReferences); err != nil {
					return s, err
				}
			}
			s.globals = append(s.globals, globalSpec{wide: true, mutable: g.Type.Mutable, typ: g.Type.Type})
			continue
		}
		w := scalarWide(g.Type.Type)
		if !scalarType(g.Type.Type, production) {
			return s, unsupported("noninteger global")
		}
		available := s.globals[:importedGlobals]
		if publicExports {
			available = s.globals
		}
		v, err := admittedPublicScalarConst(g.Init, g.Type.Type, production, publicExports, available)
		if err != nil {
			return s, err
		}
		s.globals = append(s.globals, globalSpec{wide: w, mutable: g.Type.Mutable, value: v, typ: g.Type.Type})
	}
	for i := range s.globals {
		s.globals[i].functionRef = wasm.FunctionReferenceType(m, s.globals[i].typ)
	}
	for _, d := range m.Data {
		if d.Mode.Kind == wasm.DataPassive {
			s.passiveData = append(s.passiveData, d.Init)
			continue
		}
		if s.memory == nil || d.Mode.Kind != wasm.DataActive || uint64(d.Mode.Mem) >= uint64(s.memoryCount) || !s.indexedMemories && d.Mode.Mem != 0 {
			return s, unsupported("indexed/unsupported active data")
		}
		available := s.globals[:importedGlobals]
		if publicExports {
			available = s.globals
		}
		off, err := admittedPublicScalarConst(d.Mode.Offset, wasm.MemoryAddrType(s.memories[d.Mode.Mem]), production, publicExports, available)
		if err != nil {
			return s, err
		}
		if d.Mode.Mem == 0 && !s.memories[0].Limits.Addr64 {
			s.data = append(s.data, native.MemoryInitializer{Offset: uint32(off), Bytes: d.Init})
		}
		s.passiveData = append(s.passiveData, nil)
	}
	tableExports := 0
	for _, ex := range m.Exports {
		switch ex.Index.Kind {
		case wasm.ExternFunc:
			if ex.Index.Index < uint32(s.importedFunctions) && !(production && hostImports) {
				return s, unsupported("imported-function reexport lowering is pending")
			}
		case wasm.ExternMem:
			s.memoryExports[ex.Name] = true
		case wasm.ExternGlobal:
			if uint64(ex.Index.Index) < uint64(len(s.globals)) && wasm.EqualValType(s.globals[ex.Index.Index].typ, wasm.FuncRef) {
				if err := admitReferenceGlobalExport(m, ex.Index.Index); err != nil {
					return s, err
				}
			}
			s.globalExports[ex.Name] = int(ex.Index.Index)
		case wasm.ExternTable:
			if !production || !publicExports || !s.ownedTable || uint64(ex.Index.Index) >= uint64(len(s.tableAddr64)) {
				return s, unsupported("table export requires the public owned table profile")
			}
			tableExports++
			if tableExports > MaxModuleExports {
				return s, unsupported("owned table export count bound")
			}
		default:
			return s, unsupported("noninteger state export")
		}
	}
	if production && publicExports && (gcRootedScalar || sourceNeedsFunctionTypeDirectory(m)) {
		directory, err := newSourceFunctionTypeDirectory(m)
		if err != nil {
			return s, err
		}
		s.sourceFunctions = &directory
	}
	flatTypeIndex := uint32(0)
	for _, rec := range m.Types {
		for subtypeIndex := range rec.SubTypes {
			ft := &rec.SubTypes[subtypeIndex].Comp
			if s.sourceFunctions != nil && ft.Kind == wasm.CompFunc {
				ft, _ = s.sourceFunctions.function(flatTypeIndex)
			}
			fn := functionSpec{params: make([]bool, len(ft.Params)), results: make([]bool, len(ft.Results)), signature: ft}
			if ft.Kind == wasm.CompFunc && (s.ownedTable || s.importReferences || legacyGC.typeSubtypingRefTestSingle || gcRootedScalar) && !((legacyGC.typeSubtypingDeclarations || legacyGC.typeSubtypingRefFuncGlobals || legacyGC.typeSubtypingStructLink || legacyGC.typeSubtypingStructProjectionLink || legacyGC.typeSubtypingStructMismatchLink || legacyGC.typeSubtypingCrossGroupMismatchLink || legacyGC.typeSubtypingTransitiveMismatchLink || legacyGC.typeSubtypingIndependentStructLink || legacyGC.typeSubtypingExtendedProjectionLink || legacyGC.typeSubtypingDuplicateRecursiveLink || legacyGC.typeSubtypingRefTestSingle || gcRootedScalar || legacyGC.refEq || legacyGC.refTestTable || legacyGC.refTestConcrete || legacyGC.refTestAbstract || legacyGC.structGet || legacyGC.structMutation || legacyGC.structNull || legacyGC.structPacked || legacyGC.structBasic || legacyGC.structNumericGlobals || legacyGC.arrayLocal || legacyGC.arrayUniform || legacyGC.arrayFixedLocal || legacyGC.arrayFixedOfficial || legacyGC.arrayPackedData || legacyGC.arrayReference || legacyGC.arrayInitElem || legacyGC.arrayInitData || legacyGC.arrayFill || legacyGC.arrayCopy) && ft.Kind != wasm.CompFunc) {
				var ok bool
				fn.key, ok = m.StructuralTypeKeyChecked(flatTypeIndex)
				if !ok {
					return s, unsupported("bounded table signature identity")
				}
			}
			for k, t := range ft.Params {
				fn.params[k] = scalarWide(t) || (gcRootedScalar || legacyGC.typeSubtypingReferenceFunctions || legacyGC.typeSubtypingRefFuncGlobals) && t.Kind() == wasm.ValRef || legacyI31 && (isI31CoreRef(t) || (legacyGC.refTestAbstract || legacyGC.brOnCastNullability || legacyGC.structPacked || legacyGC.structBasic || legacyGC.arrayFixedOfficial || legacyGC.arrayPackedData || legacyGC.arrayReference || legacyGC.arrayInitElem || legacyGC.arrayInitData || legacyGC.arrayFill || legacyGC.arrayCopy) && t.Kind() == wasm.ValRef)
			}
			for k, t := range ft.Results {
				fn.results[k] = scalarWide(t) || (gcRootedScalar || legacyGC.typeSubtypingReferenceFunctions || legacyGC.typeSubtypingRefFuncGlobals) && t.Kind() == wasm.ValRef || legacyI31 && (isI31CoreRef(t) || (legacyGC.refTestAbstract || legacyGC.brOnCastNullability || legacyGC.structPacked || legacyGC.structBasic || legacyGC.arrayFixedOfficial || legacyGC.arrayPackedData || legacyGC.arrayReference || legacyGC.arrayInitElem || legacyGC.arrayInitData || legacyGC.arrayFill || legacyGC.arrayCopy) && t.Kind() == wasm.ValRef)
			}
			s.types = append(s.types, fn)
			flatTypeIndex++
		}
	}
	if s.importedFunctions > MaxFunctionImports || s.importedFunctions+len(m.Code) > MaxModuleFunctions && !(production && publicExports) {
		return s, unsupported("aggregate function count bound")
	}
	for _, im := range m.Imports {
		if im.Type.Kind == wasm.ExternFunc {
			fn := s.types[im.Type.FuncType().Index]
			s.capacity = max(s.capacity, len(fn.params))
			s.resultCapacity = max(s.resultCapacity, len(fn.results))
			s.functions = append(s.functions, fn)
		}
	}
	for j := range m.Code {
		ft, _ := m.LocalFuncType(j)
		s.capacity = max(s.capacity, len(ft.Params))
		s.resultCapacity = max(s.resultCapacity, len(ft.Results))
		s.functions = append(s.functions, s.types[m.FuncTypes[j].Index])
	}
	return s, nil
}

// InstantiateOptions binds the single explicitly named nonshared memory import.
// All other imports stay unsupported; binding does not transfer creator ownership.
type InstantiateOptions struct {
	ImportedMemory           *native.LinearMemory
	ImportModule, ImportName string
}

func (s *moduleState) bindMemory(opts InstantiateOptions) (*native.LinearMemory, *native.MemoryLease, bool, error) {
	if s.memory == nil || !s.memory.imported {
		if opts.ImportedMemory != nil || opts.ImportModule != "" || opts.ImportName != "" {
			return nil, nil, false, fmt.Errorf("rv64: unexpected memory import")
		}
		if s.memory == nil {
			return nil, nil, false, nil
		}
		m, err := native.NewLinearMemoryWithLimits(s.memory.min, s.memory.max, s.memory.hasMax)
		if err != nil {
			return m, nil, true, err
		}
		l, err := m.Lease()
		return m, l, true, err
	}
	ms := s.memory
	if opts.ImportModule != ms.module || opts.ImportName != ms.name || opts.ImportedMemory == nil {
		return nil, nil, false, fmt.Errorf("rv64: missing named memory import %q.%q", ms.module, ms.name)
	}
	l, err := opts.ImportedMemory.LeaseFor(ms.min, ms.max, ms.hasMax)
	return opts.ImportedMemory, l, false, err
}
func (i *Instance) ReadMemory(name string, off uint32, dst []byte) error {
	if i == nil {
		return native.ErrClosed
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed || i.compiled == nil {
		return native.ErrClosed
	}
	if !i.compiled.state.memoryExports[name] {
		return fmt.Errorf("rv64: unknown memory export %q", name)
	}
	return i.lease.Read(off, dst)
}
func (i *Instance) WriteMemory(name string, off uint32, src []byte) error {
	if i == nil {
		return native.ErrClosed
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed || i.compiled == nil {
		return native.ErrClosed
	}
	if !i.compiled.state.memoryExports[name] {
		return fmt.Errorf("rv64: unknown memory export %q", name)
	}
	return i.lease.Write(off, src)
}
func (i *Instance) Global(name string) (uint64, error) {
	if i == nil {
		return 0, native.ErrClosed
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed || i.compiled == nil {
		return 0, native.ErrClosed
	}
	idx, ok := i.compiled.state.globalExports[name]
	if !ok {
		return 0, fmt.Errorf("rv64: unknown global export %q", name)
	}
	v, err := i.context.Global(idx)
	if !i.compiled.state.globals[idx].wide {
		v = uint64(uint32(v))
	}
	return v, err
}

func memoryOpcode(op byte) (size int, wide, signed, store, ok bool) {
	switch op {
	case 0x28, 0x2a:
		return 4, false, false, false, true
	case 0x29, 0x2b:
		return 8, true, false, false, true
	case 0x2c:
		return 1, false, true, false, true
	case 0x2d:
		return 1, false, false, false, true
	case 0x2e:
		return 2, false, true, false, true
	case 0x2f:
		return 2, false, false, false, true
	case 0x30:
		return 1, true, true, false, true
	case 0x31:
		return 1, true, false, false, true
	case 0x32:
		return 2, true, true, false, true
	case 0x33:
		return 2, true, false, false, true
	case 0x34:
		return 4, true, true, false, true
	case 0x35:
		return 4, true, false, false, true
	case 0x36, 0x38:
		return 4, false, false, true, true
	case 0x37, 0x39:
		return 8, true, false, true, true
	case 0x3a:
		return 1, false, false, true, true
	case 0x3b:
		return 2, false, false, true, true
	case 0x3c:
		return 1, true, false, true, true
	case 0x3d:
		return 2, true, false, true, true
	case 0x3e:
		return 4, true, false, true, true
	}
	return 0, false, false, false, false
}
func (f *integerEmitter) contextAddress(offset int32) (enc.Reg, int32) {
	if offset <= 2047 {
		return enc.X24, offset
	}
	f.a.Constant64(enc.Scratch1, int64(offset))
	f.a.Add(enc.Scratch1, enc.X24, enc.Scratch1)
	return enc.Scratch1, 0
}
func (f *integerEmitter) global(index uint32, wide, store bool) {
	if f.mode.production {
		f.productionGlobal(index, wide, store)
		return
	}
	base, off := f.contextAddress(int32(8 + index*8))
	if store {
		if wide {
			f.a.Sd(enc.X5, base, off)
		} else {
			f.a.Sw(enc.X5, base, off)
		}
	} else {
		if wide {
			f.a.Ld(enc.X5, base, off)
		} else {
			f.a.Lwu(enc.X5, base, off)
		}
	}
}

// Before the first byte access, use unsigned 64-bit EA and subtraction guards.
// The unaligned path uses only byte instructions and little-endian assembly.
func (f *integerEmitter) memoryAccess(offset uint64, size int, wide, signed, store bool) {
	f.memoryAccessAt(0, offset, size, wide, signed, store)
}
func (f *integerEmitter) memoryAccessAt(index uint32, offset uint64, size int, wide, signed, store bool) {
	f.memoryAccessTypedAt(index, offset, size, wide, signed, store, false)
}
func (f *integerEmitter) memoryAccessTypedAt(index uint32, offset uint64, size int, wide, signed, store, address64 bool) {
	if size != 1 && size != 2 && size != 4 && size != 8 {
		f.err = fmt.Errorf("rv64: invalid scalar memory footprint")
		return
	}
	f.swarMemoryAddressTypedAt(index, offset, uint8(size), address64)
	if f.err != nil || f.a.Err() != nil {
		return
	}
	if store {
		if size == 1 {
			f.a.Sb(enc.X6, enc.X5, 0)
			return
		}
		// Aligned fast path: single native Sh/Sw/Sd for naturally aligned stores;
		// unaligned accesses fall back to the byte-by-byte store loop.
		f.a.Andi(enc.X28, enc.X5, int32(size-1))
		unaligned := f.a.Len()
		f.a.Branch(enc.NE, enc.X28, enc.Zero, 0)
		switch size {
		case 2:
			f.a.Sh(enc.X6, enc.X5, 0)
		case 4:
			f.a.Sw(enc.X6, enc.X5, 0)
		case 8:
			f.a.Sd(enc.X6, enc.X5, 0)
		}
		doneSite := f.a.Len()
		f.a.Branch(enc.EQ, enc.Zero, enc.Zero, 0)
		if err := f.a.PatchBranch(unaligned, f.a.Len()); err != nil {
			f.err = err
		}
		for j := 0; j < size; j++ {
			f.a.Sb(enc.X6, enc.X5, int32(j))
			if j+1 < size {
				f.a.Srli(enc.X6, enc.X6, 8)
			}
		}
		if err := f.a.PatchBranch(doneSite, f.a.Len()); err != nil {
			f.err = err
		}
		return
	}
	if size == 1 {
		f.a.Lbu(enc.X5, enc.X5, 0)
		if signed {
			f.a.Slli(enc.X5, enc.X5, 56)
			f.a.Srai(enc.X5, enc.X5, 56)
			if !wide {
				f.NormalizeI32(5)
			}
		}
		return
	}
	// Aligned fast path: single native Lhu/Lw/Lwu/Ld for naturally aligned loads;
	// unaligned accesses fall back to the byte-by-byte load loop.
	f.a.Andi(enc.X28, enc.X5, int32(size-1))
	unaligned := f.a.Len()
	f.a.Branch(enc.NE, enc.X28, enc.Zero, 0)
	switch size {
	case 2:
		f.a.Lhu(enc.X5, enc.X5, 0)
		if signed {
			f.a.Slli(enc.X5, enc.X5, 48)
			f.a.Srai(enc.X5, enc.X5, 48)
			if !wide {
				f.NormalizeI32(5)
			}
		}
	case 4:
		if signed && wide {
			f.a.Lw(enc.X5, enc.X5, 0)
		} else {
			f.a.Lwu(enc.X5, enc.X5, 0)
		}
	case 8:
		f.a.Ld(enc.X5, enc.X5, 0)
	}
	doneSite := f.a.Len()
	f.a.Branch(enc.EQ, enc.Zero, enc.Zero, 0)
	if err := f.a.PatchBranch(unaligned, f.a.Len()); err != nil {
		f.err = err
	}
	f.Constant(6, 0, true)
	for j := 0; j < size; j++ {
		f.a.Lbu(enc.X7, enc.X5, int32(j))
		if j != 0 {
			f.a.Slli(enc.X7, enc.X7, uint8(j*8))
		}
		f.a.Or(enc.X6, enc.X6, enc.X7)
	}
	f.Move(5, 6, true)
	if signed {
		shift := uint8(64 - size*8)
		f.a.Slli(enc.X5, enc.X5, shift)
		f.a.Srai(enc.X5, enc.X5, shift)
	}
	if !wide {
		f.NormalizeI32(5)
	}
	if err := f.a.PatchBranch(doneSite, f.a.Len()); err != nil {
		f.err = err
	}
}
func (f *integerEmitter) memorySizeGrowTypedAt(index uint32, grow, address64 bool, pageLog uint8) {
	if f.err != nil || f.a.Err() != nil {
		return
	}
	if buildfeatures.Memory64 != 0 && address64 && !f.mode.production {
		f.err = unsupported("private memory64 growth")
		return
	}
	if f.mode.production {
		f.productionMemorySizeGrowTypedAt(index, grow, address64, pageLog)
		return
	}
	f.a.Ld(enc.X28, enc.X24, 0)
	f.a.Ld(enc.X6, enc.X28, 8)
	if pageLog != 0 {
		f.a.Srli(enc.X6, enc.X6, pageLog)
	}
	if !grow {
		f.Move(5, 6, false)
		return
	}
	f.a.Ld(enc.X7, enc.X28, 16)
	if pageLog != 0 {
		f.a.Srli(enc.X7, enc.X7, pageLog)
	}
	f.a.Sub(enc.X7, enc.X7, enc.X6)
	fail := f.a.BranchLong(enc.LTU, enc.X7, enc.X5)
	f.a.Add(enc.X5, enc.X5, enc.X6)
	if pageLog != 0 {
		f.a.Slli(enc.X5, enc.X5, pageLog)
	}
	f.a.Sd(enc.X5, enc.X28, 8)
	f.Move(5, 6, false)
	end := f.Jump()
	if err := f.Patch(fail, f.Position()); err != nil {
		f.err = err
	}
	f.Constant(5, -1, false)
	if err := f.Patch(end, f.Position()); err != nil {
		f.err = err
	}
}
