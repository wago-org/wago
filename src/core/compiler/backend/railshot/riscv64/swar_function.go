// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"encoding/binary"
	"fmt"
	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

const MaxVectorFunctionValues = 256
const maxSWARLocals = MaxVectorFunctionValues
const maxSWAROperands = MaxVectorFunctionValues + 1 // full indirect arguments plus table index

type swarPlan struct {
	locals, peak, codeBound, calls int
	allocations, importTails       int
	usesFP, usesTraps, usesLoops   bool
}

type swarSummary struct {
	swarPlan
	spillOffsets [maxSWAROperands + 1]int32
}

func (s *swarSummary) spillSlots() int {
	if s.spillOffsets[s.peak] != 0 {
		return int(s.spillOffsets[s.peak] / 8)
	}
	return s.peak * 2
}

// This private whole-function pilot consumes a frontend-validated function.
// It admits V128 and four scalar carriers, local/scalar/vector
// operations and select. An explicitly supplied nonshared memory32 descriptor
// also admits scalar/vector loads/stores and memory size/growth/copy/fill.
// FP and traps require their production bridges.
// Structured control uses exact classes and canonical branch homes; indexed
// signatures require an explicit type directory and loops require interruption.
// Module policy remains closed to SIMD. Direct calls require an explicit
// same-instance function directory and the production call bridge.
// Admission and emission walk every byte with identical bounded stack rules.
func walkSWARPairs(fn *wasm.Func, ft *wasm.CompType, memory32 bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithTypes(fn, ft, memory32, nil, emit)
}

func walkSWARPairsWithTypes(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types []*wasm.CompType, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithCalls(fn, ft, memory32, types, nil, emit)
}

func walkSWARPairsWithCalls(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithGlobals(fn, ft, memory32, types, functions, nil, emit)
}

func walkSWARPairsWithGlobals(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithData(fn, ft, memory32, types, functions, globals, 0, emit)
}

func walkSWARPairsWithData(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithTable(fn, ft, memory32, types, functions, globals, dataCount, nil, emit)
}

func walkSWARPairsWithTable(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithIndirectKeys(fn, ft, memory32, types, functions, globals, dataCount, table, nil, emit)
}

func walkSWARPairsWithIndirectKeys(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithElements(fn, ft, memory32, types, functions, globals, dataCount, table, typeKeys, 0, emit)
}

func walkSWARPairsWithElements(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount int, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithImports(fn, ft, memory32, types, functions, globals, dataCount, table, typeKeys, elementCount, 0, emit)
}

// importedFunctions is an explicit, immutable numeric/vector prefix of the actual
// validated function directory. Imports use live same-instance dynamic dispatch.
// The legacy entry keeps tables separate; the retained public profile can
// combine them while imported reference proxies remain unsupported.
func walkSWARPairsWithImports(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithImportMode(fn, ft, memory32, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, false, false, emit)
}

func walkSWARPairsWithImportMode(fn *wasm.Func, ft *wasm.CompType, memory32 bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable bool, emit *integerEmitter) (swarSummary, error) {
	count := 0
	if memory32 {
		count = 1
	}
	return walkSWARPairsWithMemoryMode(fn, ft, count, false, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, emit)
}
func walkSWARPairsWithMemoryMode(fn *wasm.Func, ft *wasm.CompType, memoryCount int, indexedMemories bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable bool, emit *integerEmitter) (swarSummary, error) {
	if memoryCount < 0 || memoryCount > MaxProductionMemories || !indexedMemories && memoryCount > 1 {
		return swarSummary{}, unsupported("SWAR memory count bound")
	}
	var memories [MaxProductionMemories]wasm.MemType
	return walkSWARPairsWithMemoryProfile(fn, ft, makeMemoryProfile(memories[:memoryCount], indexedMemories), types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, emit)
}
func walkSWARPairsWithMemoryProfile(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithTailMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, false, emit)
}
func walkSWARPairsWithTailMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithReferenceMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, false, emit)
}
func walkSWARPairsWithReferenceMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithImportTailMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, false, emit)
}

func walkSWARPairsWithImportTailMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithDynamicTailMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, false, emit)
}

func walkSWARPairsWithDynamicTailMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithTypedCallMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, false, emit)
}

func walkSWARPairsWithTypedCallMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithReferenceFunctionMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, false, emit)
}

func walkSWARPairsWithReferenceFunctionMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions bool, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithParkedReferenceMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, false, false, internalReferenceTypeDirectory{}, emit)
}

func walkSWARPairsWithParkedReferenceMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithExceptionMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar, rootedDirectory, nil, emit)
}

func walkSWARPairsWithExceptionMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, exceptionModule *wasm.Module, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithPluginMode(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar, rootedDirectory, exceptionModule, nil, emit)
}

func walkSWARPairsWithPluginMode(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, exceptionModule *wasm.Module, plugins *pluginInstructionDirectory, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithTableModule(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar, rootedDirectory, exceptionModule, plugins, nil, emit)
}

func walkSWARPairsWithTableModule(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, exceptionModule *wasm.Module, plugins *pluginInstructionDirectory, tableModule *wasm.Module, emit *integerEmitter) (swarSummary, error) {
	return walkSWARPairsWithOwnedExceptions(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar, rootedDirectory, exceptionModule, plugins, tableModule, false, emit)
}

func walkSWARPairsWithOwnedExceptions(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, exceptionModule *wasm.Module, plugins *pluginInstructionDirectory, tableModule *wasm.Module, ownedExceptions bool, emit *integerEmitter, primitiveTypes ...*sourceFunctionTypeDirectory) (swarSummary, error) {
	return walkSWARPairsWithAdmittedDirectories(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar, rootedDirectory, exceptionModule, plugins, tableModule, ownedExceptions, emit, false, false, primitiveTypes...)
}

func walkSWARPairsWithAdmittedDirectories(fn *wasm.Func, ft *wasm.CompType, profile memoryProfile, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, foreignTableCalls, borrowedTable, localTailCalls, localMutableReferences, importTailCalls, dynamicTailCalls, referenceCalls, referenceFunctions, parkedMutableReferenceGlobals, gcRootedScalar bool, rootedDirectory internalReferenceTypeDirectory, exceptionModule *wasm.Module, plugins *pluginInstructionDirectory, tableModule *wasm.Module, ownedExceptions bool, emit *integerEmitter, directoriesAdmitted, publicData bool, primitiveTypes ...*sourceFunctionTypeDirectory) (swarSummary, error) {
	primitive := buildfeatures.ReferenceSignatures && len(primitiveTypes) != 0 && primitiveTypes[0] != nil
	mutationModule := tableModule
	if mutationModule == nil {
		mutationModule = exceptionModule
	}

	resolveTable := func(index uint32) (wasm.TableType, bool) {
		if foreignTableCalls && tableModule != nil {
			return tableModule.TableType(index)
		}
		if index == 0 && table != nil {
			return *table, true
		}
		return wasm.TableType{}, false
	}
	tableClass := func(typ wasm.TableType) swarClass {
		if typ.Limits.Addr64 {
			return swarI64
		}
		return swarI32
	}
	if dynamicTailCalls && (!importTailCalls || !foreignTableCalls || !localTailCalls) {
		return swarSummary{}, unsupported("private dynamic tail walker contract")
	}
	memoryCount, indexedMemories := profile.count, profile.indexed

	if importedFunctions < 0 || importedFunctions > MaxFunctionImports || importedFunctions > len(functions) || importedFunctions != 0 && (table != nil && !foreignTableCalls || len(functions) == importedFunctions) {
		return swarSummary{}, unsupported("SWAR import prefix bound/defined functions/table")
	}
	if elementCount < 0 || elementCount > MaxOwnedElementSegments || elementCount != 0 && table == nil && !foreignTableCalls {
		return swarSummary{}, unsupported("SWAR owned element directory bound/table")
	}
	if typeKeys != nil && (table == nil && !gcRootedScalar || len(typeKeys) != len(types) || len(types) == 0 || len(functions) == 0) {
		return swarSummary{}, unsupported("SWAR indirect type identity directory/owner")
	}
	if !foreignTableCalls {
		if err := swarOwnedTableType(table); err != nil {
			return swarSummary{}, err
		}
	}
	privateRefs := table != nil || foreignTableCalls || gcRootedScalar || exceptionModule != nil || plugins.hasCustom()
	if referenceFunctions && !privateRefs {
		return swarSummary{}, unsupported("private reference functions require same-image direct calls")
	}
	publicReferenceCarriers := parkedMutableReferenceGlobals && len(types) != 0 && publicReferenceVectorCarrierTarget(types[0])
	publicPrimitiveGlobals := buildfeatures.ReferenceSignatures && foreignTableCalls && tableModule != nil && admitPublicPrimitiveReferenceModule(tableModule, true)
	referenceTypes := internalReferenceTypes{sourceDirectory: sourceFunctionTypeDirectory{module: tableModule}, exception: exceptionModule != nil, publicReferences: referenceFunctions || publicPrimitiveGlobals, swar: types, rootedDirectory: rootedDirectory, gcRootedScalar: gcRootedScalar, publicReferenceCarriers: publicReferenceCarriers}
	functionClass := func(typ wasm.ValType) swarClass {
		if referenceFunctions || gcRootedScalar || exceptionModule != nil {
			return swarControlClass(typ, referenceTypes, true, referenceCalls)
		}
		if plugins.hasCustom() && (wasm.EqualValType(typ, wasm.FuncRef) || wasm.EqualValType(typ, wasm.ExternRef)) {
			return swarFuncRef
		}
		return swarClassOf(typ)
	}
	globalReference := func(global wasm.GlobalType) bool {
		return gcRootedScalar && wasm.ExternReferenceType(global.Type) || buildfeatures.ReferenceSignatures && foreignTableCalls && (!global.Mutable || localMutableReferences || publicPrimitiveGlobals) && internalFunctionReferenceWithTypes(global.Type, referenceCalls, referenceTypes)
	}

	descriptorRefs := privateRefs
	if dataCount < 0 || dataCount > 256 && !publicData {
		return swarSummary{}, unsupported("SWAR passive data directory bound")
	}
	if len(globals) > productionGlobalLimit(tableModule != nil && foreignTableCalls) {
		return swarSummary{}, unsupported("SWAR global directory bound")
	}
	if len(functions) > MaxModuleFunctions || len(types) > MaxTypeDeclarations {
		return swarSummary{}, unsupported("SWAR directory byte bound")
	}
	if !directoriesAdmitted {
		for _, global := range globals {
			if !swarCarrierType(global.Type) && !globalReference(global) {
				return swarSummary{}, unsupported("SWAR global carrier")
			}
		}
		for i, typ := range functions {
			if plugins != nil {
				if _, custom := plugins.instructions[uint32(i)]; custom {
					continue
				}
			}
			if referenceFunctions || gcRootedScalar || exceptionModule != nil {
				if err := admitSWARControlSignature(typ, referenceTypes, true, referenceCalls); err != nil {
					return swarSummary{}, err
				}
			} else if err := swarCallSignature(typ); err != nil {
				return swarSummary{}, err
			}
			if i < importedFunctions {
				if err := swarImportSignature(typ); err != nil && !((gcRootedScalar || publicPrimitiveGlobals) && admitSWARControlSignature(typ, referenceTypes, true, referenceCalls) == nil) {
					return swarSummary{}, err
				}
			}
		}
		for _, typ := range types {
			if typ == nil && (gcRootedScalar || primitive) {
				continue
			}
			if err := admitSWARControlSignature(typ, referenceTypes, privateRefs, privateRefs && referenceCalls); err != nil && !plugins.physicalSignature(typ) {
				return swarSummary{}, err
			}
		}
	}

	if fn == nil || ft == nil || ft.Kind != wasm.CompFunc || len(ft.Params) > maxSWARLocals || len(ft.Results) > maxSWARLocals {
		return swarSummary{}, unsupported("SWAR signature bound")
	}
	for _, types := range [][]wasm.ValType{ft.Params, ft.Results} {
		for _, typ := range types {
			if functionClass(typ) == swarInvalid {
				return swarSummary{}, unsupported("SWAR pilot carrier type")
			}
		}
	}
	var localClasses [maxSWARLocals]swarClass
	var paramSlots [maxSWARLocals]int
	incomingSlots := 0
	for i, typ := range ft.Params {
		paramSlots[i] = incomingSlots
		localClasses[i] = functionClass(typ)
		incomingSlots++
		if localClasses[i] == swarV128 {
			incomingSlots++
		}
	}
	nlocals := len(ft.Params)
	for _, run := range fn.Locals.Runs {
		if (!swarCarrierType(run.Type) && !(buildfeatures.ReferenceSignatures && privateRefs && internalFunctionReferenceWithTypes(run.Type, referenceCalls, referenceTypes))) || uint64(run.Count) > uint64(maxSWARLocals-nlocals) {
			return swarSummary{}, unsupported("SWAR local type/bound")
		}
		for i := uint32(0); i < run.Count; i++ {
			localClasses[nlocals] = swarClassOf(run.Type)
			if buildfeatures.ReferenceSignatures && privateRefs && internalFunctionReferenceWithTypes(run.Type, referenceCalls, referenceTypes) {
				localClasses[nlocals] = swarFuncRef
			}
			nlocals++
		}
	}
	if len(fn.BodyBytes) == 0 || len(fn.BodyBytes) > 64<<10 {
		return swarSummary{}, unsupported("SWAR body bound")
	}
	r := wasm.ReaderFrom(fn.BodyBytes)
	h, peak, budget := 0, 0, 0
	usesFP, usesTraps := false, false
	calls, allocations := 0, 0
	header := 16
	if len(functions) != 0 {
		header = callFrameHeader
	}
	// Covers bounded parameter expansion, frame/zero initialization, compact
	// result serialization and framing. Per-op bounds include escaped homes
	// and cold trap islands. Admission computes this before allocating code.
	importTails := 0
	codeBound := 64 << 10
	reserve := func(size int) error {
		if size > MaxCodeBytes-codeBound {
			return unsupported("SWAR emitted code budget")
		}
		codeBound += size
		return nil
	}
	left, right, mask := swarPair{enc.X5, enc.X6}, swarPair{enc.X7, enc.X9}, swarPair{enc.X10, enc.X11}
	local := func(i int) int32 { return int32(header + 16*i) }
	ehBytes := 0
	if buildfeatures.ExceptionHandling != 0 && exceptionModule != nil {
		classifier := wasm.NewModuleInstructionClassifier(exceptionModule, true)
		shape, err := shared.ScanEHFrameShape(&classifier, fn.BodyBytes)
		if err != nil {
			return swarSummary{}, err
		}
		ehBytes = shape.TryRecords*exceptionRecordBytes + shape.RootRecords*exceptionRootBytes
		if ownedExceptions {
			allocations += shape.RootRecords
		}
	}
	var homeWidths [maxSWAROperands]int32
	var physicalOffsets []int32
	if emit != nil {
		physicalOffsets = emit.customSpillOffsets
	}
	spillBytes := func(i int) int32 {
		if physicalOffsets != nil {
			return physicalOffsets[i]
		}
		return int32(16 * i)
	}
	spill := func(i int) int32 { return int32(header+16*nlocals+ehBytes) + spillBytes(i) }
	helperBase := func(i int) int { return int(spillBytes(i) / 8) }
	var stackClasses [maxSWAROperands]swarClass
	liveRefs := func(base int) []bool {
		if base == 0 {
			return nil
		}
		roots := make([]bool, helperBase(base))
		for i := 0; i < base; i++ {
			roots[helperBase(i)] = stackClasses[i] == swarFuncRef
		}
		return roots
	}
	hiddenRefs := func(base int) []bool {
		if !gcRootedScalar {
			return nil
		}
		return liveRefs(base)
	}
	var flow swarFlow
	recordHome := func(index int, class swarClass) {
		if custom, ok := plugins.customType(class); ok {
			homeWidths[index] = max(homeWidths[index], custom.Size())
		}
	}
	push := func(class swarClass) error {
		if h >= maxSWAROperands {
			return unsupported("SWAR operand bound")
		}
		stackClasses[h] = class
		if flow.live {
			recordHome(h, class)
		}
		h++
		if flow.live {
			peak = max(peak, h)
		}
		return nil
	}
	flow = swarFlow{recordHome: recordHome, helperBase: helperBase, hiddenRefs: liveRefs, ownedExceptions: ownedExceptions, plugins: plugins, depth: 1, live: true, h: &h, peak: &peak, budget: &budget, classes: &stackClasses, spill: spill, reserve: reserve, emit: emit, types: types, referenceTypes: referenceTypes, privateRefs: privateRefs, typedRefs: referenceCalls, exceptionModule: exceptionModule}
	flow.frames = flow.frameStorage[:]
	flow.frames[0] = swarControl{kind: 0xff, entry: true}
	for _, typ := range ft.Results {
		flow.frames[0].results = append(flow.frames[0].results, functionClass(typ))
	}
	// The shared frame helper copies compact serialized argument cells first.
	// Expand padded local homes backwards so a one-cell scalar cannot overwrite
	// the still unread halves of a later vector argument.
	if emit != nil && incomingSlots != len(ft.Params)*2 {
		for i := len(ft.Params) - 1; i >= 0; i-- {
			src := int32(header + 8*paramSlots[i])
			if localClasses[i] == swarV128 {
				emit.swarLoad(src, left)
				emit.swarStore(local(i), left)
			} else {
				emit.Load(5, src, !localClasses[i].narrow())
				emit.Store(local(i), 5, true)
				emit.Store(local(i)+8, uint8(enc.Zero), true)
			}
		}
	}
	emitter := emit
	for r.HasNext() {
		emit = emitter
		if !flow.live {
			emit = nil
		}
		if emitter != nil && len(emitter.a.B) > codeBound {
			return swarSummary{}, fmt.Errorf("rv64: SWAR body exceeded its admitted bound")
		}
		if emitter != nil && emitter.mode.production {
			emitter.sourcePC = uint32(fn.LocalDeclBytes) + uint32(r.Offset())
			emitter.profileOpcode(emitter.sourcePC)
		}
		budget++
		if budget > integerBudget {
			return swarSummary{}, unsupported("SWAR instruction budget")
		}
		op, err := r.Byte()
		if err != nil {
			return swarSummary{}, err
		}
		if emit != nil {
			emit.startExpressionInstruction(op, spill, true)
		}
		if !flow.live && emitter != nil && emitter.mode.gcFramePlan() != nil {
			if err := emitter.recordDeadGCFrameSites(&profile.classifier, r, op); err != nil {
				return swarSummary{}, err
			}
		}
		if op != 0xfd && op != 0xfc && op != 0x01 && op != 0x0b && op != 0x1a {
			bound := 256
			_, _, _, _, integer := integerOpcode(op)
			if op == 0x1b || op == 0x1c || integer {
				bound = 512
			}
			if _, floating := swarScalarFloatOpcode(op); floating {
				bound = 1024
			}
			if err := reserve(bound); err != nil {
				return swarSummary{}, err
			}
		}
		if buildfeatures.RISCV64CollectorFrameRoots && (gcRootedScalar || ownedExceptions) && (op == 0x24 || op == 0x26 || op == 0xfc) {
			probe := r
			var imm wasm.InstructionImmediate
			if err := profile.classifier.ClassifyInto(&probe, op, &imm); err != nil {
				return swarSummary{}, err
			}
			if wasm.ExternPersistentMutation(mutationModule, imm.Kind, imm.Index, imm.Index2) {
				allocations++
			}
		}
		switch op {
		case 0x01: // nop
		case 0xd5, 0xd6:
			if buildfeatures.TypedFunctionReferences == 0 {
				return swarSummary{}, unsupported("typed-function-references is disabled in this build")
			}
			label, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if !privateRefs || !referenceCalls {
				return swarSummary{}, unsupported("SWAR reference branch profile")
			}
			if err := flow.referenceBranch(label, op == 0xd6); err != nil {
				return swarSummary{}, err
			}
		case 0x00, 0x02, 0x03, 0x04, 0x05, 0x08, 0x0a, 0x1f, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f:
			done, trap, err := flow.instruction(op, &r)
			if err != nil {
				return swarSummary{}, err
			}
			usesTraps = usesTraps || trap
			if !done {
				continue
			}
			emit = emitter // A live root-label join can follow a dead source tail.
			if r.HasNext() || h != len(ft.Results) {
				return swarSummary{}, unsupported("SWAR terminal stack/bytes")
			}
			for j, typ := range ft.Results {
				if stackClasses[j] != functionClass(typ) {
					return swarSummary{}, unsupported("SWAR result carrier class")
				}
			}
			if flow.live && emit != nil {
				out := int32(0)
				for j := 0; j < h; j++ {
					emit.swarLoad(spill(j), left)
					if stackClasses[j].narrow() {
						emit.NormalizeI32(5)
					}
					emit.a.Ld(enc.Scratch1, enc.SP, 8)
					baseRegister, byteOffset := emit.addressAt(enc.Scratch1, out, enc.Scratch0)
					emit.a.Sd(left.low, baseRegister, byteOffset)
					out += 8
					if stackClasses[j] == swarV128 {
						baseRegister, byteOffset := emit.addressAt(enc.Scratch1, out, enc.Scratch0)
						emit.a.Sd(left.high, baseRegister, byteOffset)
						out += 8
					}
				}
			}
			summary := swarSummary{swarPlan: swarPlan{locals: nlocals, peak: peak, codeBound: codeBound, calls: calls, allocations: allocations, importTails: importTails, usesFP: usesFP, usesTraps: usesTraps, usesLoops: flow.usesLoops}}
			if plugins.hasCustom() {
				for i := 0; i < peak; i++ {
					width := max(int32(16), homeWidths[i])
					if int64(summary.spillOffsets[i])+int64(width) > MaxFrameBytes {
						return swarSummary{}, unsupported("SWAR custom frame bound")
					}
					summary.spillOffsets[i+1] = summary.spillOffsets[i] + width
				}
			}
			return summary, nil
		case 0x10:
			index, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if uint64(index) >= uint64(len(functions)) {
				return swarSummary{}, unsupported("SWAR direct call directory/index")
			}
			sig := functions[index]
			calls++
			budget += len(sig.Params) + len(sig.Results)
			if calls > maxFunctionCallSites || budget > integerBudget {
				return swarSummary{}, unsupported("SWAR direct call count/transfer budget")
			}
			callBound := 128
			if index < uint32(importedFunctions) {
				callBound = 1024 // dynamic guards and their source-attributed cold islands
				usesTraps = true
			}
			if err := reserve(128*(len(sig.Params)+len(sig.Results)) + callBound); err != nil {
				return swarSummary{}, err
			}
			var customCall bool
			var custom railcore.CustomInstruction
			if plugins != nil {
				custom, customCall = plugins.instructions[index]
			}
			params := make([]swarClass, len(sig.Params))
			for i, typ := range sig.Params {
				params[i] = functionClass(typ)
				if customCall && len(custom.CustomInputs) != 0 && !custom.CustomInputs[i].IsZero() {
					params[i] = plugins.classes[custom.CustomInputs[i]]
				}
			}
			if err := flow.prepareDead(params...); err != nil {
				return swarSummary{}, err
			}
			base := h - len(params)
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR direct call operand underflow")
			}
			for i, class := range params {
				if stackClasses[base+i] != class {
					if stackClasses[base+i] >= swarCustomBase || class >= swarCustomBase {
						return swarSummary{}, fmt.Errorf("rv64: incompatible custom type at input %d", i)
					}
					return swarSummary{}, unsupported("SWAR direct call carrier class")
				}
			}
			if base+len(sig.Results) > len(stackClasses) {
				return swarSummary{}, unsupported("SWAR direct call result operand bound")
			}
			if emit != nil {
				if index < uint32(importedFunctions) {
					emit.swarImportCall(index, sig, base, spill, hiddenRefs(base))
				} else {
					emit.swarDirectCall(index-uint32(importedFunctions), sig, base, spill, hiddenRefs(base))
				}
			}
			h = base
			for _, typ := range sig.Results {
				class := functionClass(typ)
				if customCall && custom.CustomOutput != nil {
					class = plugins.classes[*custom.CustomOutput]
				}
				if err := push(class); err != nil {
					return swarSummary{}, err
				}
			}
		case 0x12:
			if buildfeatures.TailCall == 0 {
				return swarSummary{}, unsupported("tail calls are disabled in this build")
			}
			index, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if !localTailCalls || uint64(index) >= uint64(len(functions)) || index < uint32(importedFunctions) && !importTailCalls {
				return swarSummary{}, unsupported("SWAR defined local tail target required")
			}
			sig := functions[index]
			importedTail := index < uint32(importedFunctions)
			if importedTail {
				importTails++
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
			}
			if referenceFunctions || gcRootedScalar {
				if err := admitReferenceTailResults(ft, sig, primitive || gcRootedScalar); err != nil {
					return swarSummary{}, err
				}
			} else if err := admitSWARLocalTailSignature(ft, sig); err != nil {
				return swarSummary{}, err
			}
			calls++
			// Vector arguments/results consume two compact cells each.
			budget += swarSignatureSlots(sig.Params) + swarSignatureSlots(sig.Results)
			if calls > maxFunctionCallSites || budget > integerBudget {
				return swarSummary{}, unsupported("SWAR local tail count/transfer budget")
			}
			if err := reserve(128*len(sig.Params) + 128); err != nil {
				return swarSummary{}, err
			}
			var params [maxSWARLocals]swarClass
			for i, typ := range sig.Params {
				params[i] = functionClass(typ)
			}
			if err := flow.prepareDead(params[:len(sig.Params)]...); err != nil {
				return swarSummary{}, err
			}
			base := h - len(sig.Params)
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR local tail operand underflow")
			}
			for i, class := range params[:len(sig.Params)] {
				if stackClasses[base+i] != class {
					return swarSummary{}, unsupported("SWAR local tail carrier class")
				}
			}
			if emit != nil && (!importedTail || flow.live) {
				if buildfeatures.ExceptionHandling != 0 && flow.live {
					emit.restoreExceptionHandlers(0)
				}
				if importedTail {
					emit.importTailCall(index, sig, base, spill, 16)
				} else {
					emit.swarLocalTailCall(index-uint32(importedFunctions), sig, base, spill)
				}
			}
			flow.usesLoops = true // A pure tail cycle needs the cooperative entry poll.
			flow.live = false
			flow.frames[flow.depth-1].unreachable = true
			h = flow.floor()
		case 0x14, 0x15:
			if buildfeatures.TailCall == 0 && op == 0x15 {
				return swarSummary{}, unsupported("tail calls are disabled in this build")
			}
			if buildfeatures.TypedFunctionReferences == 0 {
				return swarSummary{}, unsupported("typed-function-references is disabled in this build")
			}
			tail := buildfeatures.TailCall != 0 && op == 0x15
			typeIndex, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			// A typed descriptor belongs to the retained owner scope. Proper tails
			// additionally authenticate it through the entry-owned factory.
			if (tail && (!dynamicTailCalls || referenceFunctions && !referenceCalls) || !tail && !referenceCalls) || !foreignTableCalls || !privateRefs || uint64(typeIndex) >= uint64(len(types)) {
				return swarSummary{}, unsupported("SWAR typed call requires its retained reference profile")
			}
			sig := types[typeIndex]
			referenceCarrierCall := publicReferenceCarriers && typeIndex == 0 && publicReferenceVectorCarrierTarget(sig) ||
				gcRootedScalar && referenceCallCarriesCollector(sig) ||
				primitive && primitiveReferenceTargetWithTypes(sig, referenceTypes, true)
			if tail {
				if referenceFunctions || gcRootedScalar {
					if err := swarCallSignature(sig); err != nil && !referenceCarrierCall {
						return swarSummary{}, err
					}
					if err := admitReferenceTailResults(ft, sig, primitive || gcRootedScalar); err != nil {
						return swarSummary{}, err
					}
				} else if err := admitSWARLocalTailSignature(ft, sig); err != nil {
					return swarSummary{}, err
				}
				importTails++
			} else {
				if err := swarCallSignature(sig); err != nil && !referenceCarrierCall {
					return swarSummary{}, err
				}
				if err := reserve(nativeTableCallCodeBound(swarSignatureSlots(sig.Params), swarSignatureSlots(sig.Results))); err != nil {
					return swarSummary{}, err
				}
			}
			calls++
			budget += swarSignatureSlots(sig.Params) + swarSignatureSlots(sig.Results) + 1
			if calls > maxFunctionCallSites || budget > integerBudget {
				return swarSummary{}, unsupported("SWAR typed call count/transfer budget")
			}
			transferValues := len(sig.Params)
			if !tail {
				transferValues += len(sig.Results)
			}
			if err := reserve(128*transferValues + 1024); err != nil {
				return swarSummary{}, err
			}
			var operands [maxSWARLocals + 1]swarClass
			for n, typ := range sig.Params {
				operands[n] = functionClass(typ)
			}
			operands[len(sig.Params)] = swarFuncRef
			if err := flow.prepareDead(operands[:len(sig.Params)+1]...); err != nil {
				return swarSummary{}, err
			}
			base := h - len(sig.Params) - 1
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR typed tail operand underflow")
			}
			for n, class := range operands[:len(sig.Params)+1] {
				if stackClasses[base+n] != class {
					return swarSummary{}, unsupported("SWAR typed tail carrier class")
				}
			}
			usesTraps = true
			if emit != nil && flow.live {
				if tail {
					if buildfeatures.ExceptionHandling != 0 {
						emit.restoreExceptionHandlers(0)
					}
					emit.dynamicReferenceTailCall(typeIndex, sig, base, h-1, spill, 16)
				} else {
					key := wasm.StructuralFuncTypeKey(sig)
					if gcRootedScalar && uint64(typeIndex) < uint64(len(typeKeys)) {
						key = typeKeys[typeIndex]
					}
					emit.referenceCall(sig, key, base, h-1, spill, 16, hiddenRefs(base), typeIndex)
				}
			}
			if tail {
				flow.usesLoops = true
				flow.live = false
				flow.frames[flow.depth-1].unreachable = true
				h = flow.floor()
			} else {
				h = base
				for _, typ := range sig.Results {
					if err := push(functionClass(typ)); err != nil {
						return swarSummary{}, err
					}
				}
			}
		case 0x11, 0x13:
			if buildfeatures.TailCall == 0 && op == 0x13 {
				return swarSummary{}, unsupported("tail calls are disabled in this build")
			}
			typeIndex, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			tableIndex, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			resolvedTable, tableOK := resolveTable(tableIndex)
			if !tableOK || typeKeys == nil || uint64(typeIndex) >= uint64(len(types)) {
				return swarSummary{}, unsupported("SWAR indirect signature/table identity")
			}
			sig := types[typeIndex]
			if err := swarCallSignature(sig); err != nil && !(gcRootedScalar && referenceCallCarriesCollector(sig)) && !(primitive && primitiveReferenceTargetWithTypes(sig, referenceTypes, true)) {
				return swarSummary{}, err
			}
			tail := buildfeatures.TailCall != 0 && op == 0x13
			if tail {
				if !localTailCalls || !dynamicTailCalls && (foreignTableCalls || importedFunctions != 0) {
					return swarSummary{}, unsupported("SWAR owned defined indirect tail profile required")
				}
				if referenceFunctions || gcRootedScalar {
					err = admitReferenceTailResults(ft, sig, primitive || gcRootedScalar)
				} else {
					err = admitSWARLocalTailSignature(ft, sig)
				}
				if err != nil {
					return swarSummary{}, err
				}
				if dynamicTailCalls {
					importTails++
				}
			}
			calls++
			budget += len(sig.Params) + len(sig.Results) + 1
			if calls > maxFunctionCallSites || budget > integerBudget {
				return swarSummary{}, unsupported("SWAR indirect call count/transfer budget")
			}
			transferValues := len(sig.Params)
			if !tail {
				transferValues += len(sig.Results)
			}
			if err := reserve(128*transferValues + 1024); err != nil {
				return swarSummary{}, err
			}
			if foreignTableCalls {
				if err := reserve(nativeTableCallCodeBound(swarSignatureSlots(sig.Params), swarSignatureSlots(sig.Results))); err != nil {
					return swarSummary{}, err
				}
			}
			var operandStorage [maxSWARLocals + 1]swarClass
			operands := operandStorage[:len(sig.Params)+1]
			for i, typ := range sig.Params {
				operands[i] = functionClass(typ)
			}
			operands[len(sig.Params)] = tableClass(resolvedTable)
			if err := flow.prepareDead(operands...); err != nil {
				return swarSummary{}, err
			}
			base := h - len(operands)
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR indirect call operand underflow")
			}
			for i, class := range operands {
				if stackClasses[base+i] != class {
					return swarSummary{}, unsupported("SWAR indirect call carrier class")
				}
			}
			usesTraps = true
			if emit != nil {
				if tail {
					if buildfeatures.ExceptionHandling != 0 && flow.live {
						emit.restoreExceptionHandlers(0)
					}
					if dynamicTailCalls && flow.live {
						emit.dynamicIndirectTailCall(typeIndex, sig, typeKeys[typeIndex], base, h-1, resolvedTable.Limits.Addr64, tableIndex, spill, 16)
					} else if !dynamicTailCalls {
						emit.localIndirectTailCall(sig, typeKeys[typeIndex], base, h-1, spill)
					}
				} else {
					emit.swarIndirectCallAt(sig, typeKeys[typeIndex], base, h-1, resolvedTable.Limits.Addr64, tableIndex, spill, hiddenRefs(base), typeIndex)
				}
			}
			if tail {
				flow.usesLoops = true
				flow.live = false
				flow.frames[flow.depth-1].unreachable = true
				h = flow.floor()
				continue
			}
			h = base
			for _, typ := range sig.Results {
				if err := push(functionClass(typ)); err != nil {
					return swarSummary{}, err
				}
			}
		case 0x23, 0x24:
			index, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if uint64(index) >= uint64(len(globals)) {
				return swarSummary{}, unsupported("SWAR global directory/index")
			}
			global := globals[index]
			class := swarGlobalClass(global.Type)
			reference := globalReference(global)
			if reference {
				class = swarFuncRef
			}
			if op == 0x24 {
				if !global.Mutable {
					return swarSummary{}, unsupported("SWAR immutable global write")
				}
				if err := flow.prepareDead(class); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != class {
					return swarSummary{}, unsupported("SWAR global write carrier/underflow")
				}
				h--
				functionGlobal := global.Type.Kind() == wasm.ValRef && (tableModule != nil && wasm.FunctionReferenceType(tableModule, global.Type) || tableModule == nil && (global.Type.Ref().Heap().Kind() == wasm.HeapTypeIndex || global.Type.Ref().Heap() == wasm.AbsHeap(wasm.HeapFunc) || global.Type.Ref().Heap() == wasm.AbsHeap(wasm.HeapNoFunc)))
				indexedGlobalStore := reference && (publicPrimitiveGlobals || gcRootedScalar) && functionGlobal
				externGlobalStore := buildfeatures.RISCV64CollectorFrameRoots && gcRootedScalar && wasm.ExternReferenceType(global.Type)
				parkedGlobalStore := buildfeatures.ReferenceSignatures && (externGlobalStore || indexedGlobalStore || reference && parkedMutableReferenceGlobals && index == 0)
				if parkedGlobalStore {
					calls++
					if calls > maxFunctionCallSites {
						return swarSummary{}, unsupported("SWAR mutable funcref store helper count")
					}
					if err := reserve(1024); err != nil {
						return swarSummary{}, err
					}
				}
				if emit != nil && flow.live {
					if parkedGlobalStore {
						if externGlobalStore {
							emit.storeExternGlobal(spill(h), index, emit.externPersistentRoots(wasm.InstrGlobalSet, index, 0, hiddenRefs(h+1))...)
						} else if indexedGlobalStore {
							emit.storeGuestGlobalIndexedAt(spill(h), index)
						} else {
							emit.storeGuestGlobalAt(spill(h))
						}
						continue
					}
					emit.Load(5, spill(h), !class.narrow())
					if class == swarV128 {
						emit.Load(6, spill(h)+8, true)
					}
					emit.swarGlobal(index, class, true)
				}
			} else {
				if err := push(class); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarGlobal(index, class, false)
					emit.Store(spill(h-1), 5, true)
					emit.Store(spill(h-1)+8, 6, true)
				}
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40:
			if memoryCount == 0 {
				return swarSummary{}, unsupported("SWAR scalar memory without resource")
			}
			var imm wasm.InstructionImmediate
			if err := profile.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return swarSummary{}, err
			}
			memoryIndex := imm.MemIndex
			if op == 0x3f || op == 0x40 {
				memoryIndex = imm.Index
			}
			if uint64(memoryIndex) >= uint64(memoryCount) || !indexedMemories && (memoryIndex != 0 || imm.HasMemIndex) {
				return swarSummary{}, unsupported("SWAR scalar memory index/offset")
			}
			address64 := profile.wide(memoryIndex)
			addressClass := swarI32
			if address64 {
				addressClass = swarI64
			}
			if err := reserve(768); err != nil { // 1024 including the opcode's base bound.
				return swarSummary{}, err
			}
			if op == 0x3f || op == 0x40 {
				if op == 0x40 {
					if err := flow.prepareDead(addressClass); err != nil {
						return swarSummary{}, err
					}
					if h == flow.floor() || stackClasses[h-1] != addressClass {
						return swarSummary{}, unsupported("SWAR memory grow delta carrier")
					}
					h--
				}
				if op == 0x40 && profile.shared {
					if !foreignTableCalls {
						return swarSummary{}, unsupported("SWAR shared grow requires cooperative bridge")
					}
					calls++
					if calls > maxFunctionCallSites {
						return swarSummary{}, unsupported("SWAR shared grow helper count")
					}
				}
				if err := push(addressClass); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					if op == 0x40 {
						emit.Load(5, spill(h-1), address64)
					}
					emit.memorySizeGrowTypedAt(memoryIndex, op == 0x40, address64, profile.pageLog(memoryIndex))
					emit.Store(spill(h-1), 5, true)
					emit.Store(spill(h-1)+8, uint8(enc.Zero), true)
				}
				continue
			}
			size, wide, signed, store, _ := memoryOpcode(op)
			if imm.MemAlign > uint32(swarMemoryAlignment(size)) {
				return swarSummary{}, unsupported("SWAR scalar memory alignment")
			}
			class := swarI32
			if wide {
				class = swarI64
			}
			if op == 0x2a || op == 0x38 {
				class = swarF32
			} else if op == 0x2b || op == 0x39 {
				class = swarF64
			}
			inputs := []swarClass{addressClass}
			if store {
				inputs = append(inputs, class)
			}
			if err := flow.prepareDead(inputs...); err != nil {
				return swarSummary{}, err
			}
			base := h - len(inputs)
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR scalar memory operand underflow")
			}
			for i, input := range inputs {
				if stackClasses[base+i] != input {
					return swarSummary{}, unsupported("SWAR scalar memory carrier class")
				}
			}
			usesTraps = true
			if emit != nil {
				emit.memoryExpressions(base, address64, wide, store, true, spill)
				emit.memoryAccessTypedAt(memoryIndex, imm.MemOffset, size, wide, signed, store, address64)
				if !store {
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
			}
			h = base
			if !store {
				if err := push(class); err != nil {
					return swarSummary{}, err
				}
			}
		case 0x1a:
			if err := flow.prepareDead(swarUnknown); err != nil {
				return swarSummary{}, err
			}
			if h == flow.floor() {
				return swarSummary{}, unsupported("SWAR drop underflow")
			}
			h--
			if emit != nil {
				emit.expressions.Take(h)
			}
		case 0x20, 0x21, 0x22:
			index, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if uint64(index) >= uint64(nlocals) {
				return swarSummary{}, unsupported("SWAR local index")
			}
			if op == 0x20 {
				if err := push(localClasses[index]); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					class := localClasses[index]
					if class == swarI32 || class == swarI64 {
						emit.pushExpression(h-1, shared.ExpressionFrame, class == swarI64, int64(local(int(index))))
					} else {
						emit.swarLoad(local(int(index)), left)
						emit.swarStore(spill(h-1), left)
					}
				}
			} else {
				if err := flow.prepareDead(localClasses[index]); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != localClasses[index] {
					return swarSummary{}, unsupported("SWAR local write carrier class/underflow")
				}
				if emit != nil {
					home := local(int(index))
					class := localClasses[index]
					stored := false
					if class == swarI32 || class == swarI64 {
						stored = emit.storeLocalExpression(home, h-1, class == swarI64, true, op == 0x22, spill)
					} else {
						emit.flushExpressions(spill, true)
					}
					if !stored {
						emit.swarLoad(spill(h-1), left)
						emit.swarStore(home, left)
					}
				}
				if op == 0x21 {
					h--
				}
			}
		case 0x41, 0x42, 0x43, 0x44:
			class, bits := swarI32, uint64(0)
			switch op {
			case 0x41:
				value, err := r.I32()
				if err != nil {
					return swarSummary{}, err
				}
				bits = uint64(uint32(value))
			case 0x42:
				value, err := r.I64()
				if err != nil {
					return swarSummary{}, err
				}
				class, bits = swarI64, uint64(value)
			case 0x43:
				value, err := r.Bytes(4)
				if err != nil {
					return swarSummary{}, err
				}
				class, bits = swarF32, uint64(binary.LittleEndian.Uint32(value))
			case 0x44:
				value, err := r.Bytes(8)
				if err != nil {
					return swarSummary{}, err
				}
				class, bits = swarF64, binary.LittleEndian.Uint64(value)
			}
			if err := push(class); err != nil {
				return swarSummary{}, err
			}
			if emit != nil {
				if class == swarI32 || class == swarI64 {
					emit.pushExpression(h-1, shared.ExpressionConstant, class == swarI64, int64(bits))
					continue
				}
				if class.narrow() {
					emit.a.Constant32(left.low, uint32(bits))
				} else {
					emit.a.Constant64(left.low, int64(bits))
				}
				emit.a.Addi(left.high, enc.Zero, 0)
				emit.swarStore(spill(h-1), left)
			}
		case 0x1b, 0x1c:
			class := swarInvalid
			if op == 0x1c {
				count, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				if count != 1 {
					return swarSummary{}, unsupported("SWAR select type count")
				}
				typ, err := internalSelectType(&r, privateRefs && referenceCalls, referenceTypes)
				if err != nil {
					return swarSummary{}, err
				}
				class = swarByteClass(typ)
				if privateRefs && (buildfeatures.ReferenceSignatures && typ == 0x70 || plugins.hasCustom() && typ == 0x6f) {
					class = swarFuncRef
				}
				if class == swarInvalid {
					return swarSummary{}, unsupported("SWAR select carrier")
				}
			}
			if !flow.live {
				if op == 0x1b {
					if err := flow.prepareDead(swarUnknown, swarUnknown, swarI32); err != nil {
						return swarSummary{}, err
					}
					class = stackClasses[h-3]
					if class == swarUnknown {
						class = stackClasses[h-2]
					}
				}
				if err := flow.prepareDead(class, class, swarI32); err != nil {
					return swarSummary{}, err
				}
			}
			if h-flow.floor() < 3 || stackClasses[h-1] != swarI32 {
				return swarSummary{}, unsupported("SWAR select condition class/underflow")
			}
			if op == 0x1b {
				class = stackClasses[h-3]
				if class == swarInvalid || class == swarFuncRef {
					return swarSummary{}, unsupported("SWAR untyped select carrier")
				}
			}
			if op == 0x1c && stackClasses[h-3] >= swarCustomBase && plugins.physicalClass(stackClasses[h-3]) == class {
				class = stackClasses[h-3]
			}
			if stackClasses[h-3] != class || stackClasses[h-2] != class {
				return swarSummary{}, unsupported("SWAR select carrier class/underflow")
			}
			if custom, ok := plugins.customType(class); ok {
				if emit != nil {
					emit.Load(28, spill(h-1), false)
					keep := emit.a.BranchLong(enc.NE, enc.X28, enc.Zero)
					for cell := int32(0); cell < custom.Size(); cell += 8 {
						emit.Load(5, spill(h-2)+cell, true)
						emit.Store(spill(h-3)+cell, 5, true)
					}
					if err := emit.Patch(keep, emit.Position()); err != nil {
						return swarSummary{}, err
					}
				}
				stackClasses[h-3] = class
				h -= 2
				continue
			}
			if emit != nil {
				emit.Load(28, spill(h-1), false)
				other := emit.a.BranchLong(enc.EQ, enc.X28, enc.Zero)
				emit.swarLoad(spill(h-3), left)
				end := emit.Jump()
				if err := emit.Patch(other, emit.Position()); err != nil {
					return swarSummary{}, err
				}
				emit.swarLoad(spill(h-2), left)
				if err := emit.Patch(end, emit.Position()); err != nil {
					return swarSummary{}, err
				}
				emit.swarStore(spill(h-3), left)
			}
			h -= 2
		case 0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0x25, 0x26:
			if !buildfeatures.ReferenceSignatures || !privateRefs {
				return swarSummary{}, unsupported("SWAR reference instruction without public reference profile")
			}
			if err := reserve(1024); err != nil {
				return swarSummary{}, err
			}
			switch op {
			case 0xd0:
				heap, err := r.S33()
				if err != nil {
					return swarSummary{}, err
				}
				genericRootedNull := gcRootedScalar && (heap >= 0 && (referenceTypes.rootedStruct(uint32(heap)) || referenceTypes.rootedArray(uint32(heap)) || referenceTypes.function(uint32(heap))) || rootedAbstractObjectHeapS33(heap) || heap == -20 || heap == -16 || heap == -13 || heap == -17 || heap == -14)
				exceptionNull := exceptionModule != nil && (heap == -23 || heap == -12 || heap == -16 || heap == -13 || heap == -17 || heap == -14 || heap >= 0 && referenceTypes.function(uint32(heap)))
				primitiveNull := foreignTableCalls && (rootedAbstractObjectHeapS33(heap) || heap == -20) || publicPrimitiveGlobals && (heap == -13 || heap == -17 || heap == -14)
				if heap != -16 && !primitiveNull && !genericRootedNull && !exceptionNull && (!(dynamicTailCalls && !referenceFunctions || referenceCalls) || heap < 0 || !referenceTypes.function(uint32(heap))) {
					return swarSummary{}, unsupported("SWAR private nullable abstract funcref only")
				}
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.Store(spill(h-1), uint8(enc.Zero), true)
					emit.Store(spill(h-1)+8, uint8(enc.Zero), true)
				}
			case 0xd1:
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR ref.is_null operand class/underflow")
				}
				if emit != nil {
					emit.Load(5, spill(h-1), true)
					emit.a.Sltiu(enc.X5, enc.X5, 1)
					emit.Store(spill(h-1), 5, true)
					emit.Store(spill(h-1)+8, uint8(enc.Zero), true)
				}
				stackClasses[h-1] = swarI32
			case 0xd4:
				if buildfeatures.TypedFunctionReferences == 0 {
					return swarSummary{}, unsupported("typed-function-references is disabled in this build")
				}
				if !referenceCalls {
					return swarSummary{}, unsupported("SWAR ref.as_non_null requires private typed-reference profile")
				}
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR ref.as_non_null operand class/underflow")
				}
				usesTraps = true
				if emit != nil {
					emit.referenceAsNonNull(spill(h - 1))
				}
			case 0xd2:
				index, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				if !descriptorRefs || uint64(index) < uint64(importedFunctions) && !foreignTableCalls || uint64(index) >= uint64(len(functions)) {
					return swarSummary{}, unsupported("SWAR ref.func index/profile")
				}
				usesTraps = true
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.functionReference(index)
					emit.Store(spill(h-1), 5, true)
					emit.Store(spill(h-1)+8, uint8(enc.Zero), true)
				}
			case 0xd3:
				if !gcRootedScalar {
					return swarSummary{}, unsupported("SWAR ref.eq outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef, swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 2
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR ref.eq operand carrier")
				}
				if emit != nil {
					emit.Load(5, spill(base), true)
					emit.Load(6, spill(base+1), true)
					emit.a.Xor(enc.X5, enc.X5, enc.X6)
					emit.a.Sltiu(enc.X5, enc.X5, 1)
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarI32); err != nil {
					return swarSummary{}, err
				}
			case 0x25, 0x26:
				index, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				resolvedTable, tableOK := resolveTable(index)
				if !tableOK {
					return swarSummary{}, unsupported("SWAR owned table index")
				}
				arity := 1
				operands := [2]swarClass{tableClass(resolvedTable), swarFuncRef}
				if op == 0x26 {
					arity = 2
				}
				if err := flow.prepareDead(operands[:arity]...); err != nil {
					return swarSummary{}, err
				}
				base := h - arity
				if base < flow.floor() || stackClasses[base] != tableClass(resolvedTable) || arity == 2 && stackClasses[base+1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR table operand class/underflow")
				}
				usesTraps = true
				collectorTable := buildfeatures.RISCV64CollectorFrameRoots && (gcRootedScalar && (rv64CollectorFrameRefType(tableModule, wasm.RefVal(resolvedTable.Ref)) || wasm.ExternReferenceType(wasm.RefVal(resolvedTable.Ref)) || exceptionReferenceType(wasm.RefVal(resolvedTable.Ref))) || ownedExceptions && exceptionReferenceType(wasm.RefVal(resolvedTable.Ref)))
				if arity == 2 && collectorTable {
					calls++
					if calls > maxFunctionCallSites {
						return swarSummary{}, unsupported("SWAR GC table store helper count")
					}
				}
				if emit != nil {
					if arity == 2 && collectorTable {
						emit.gcObjectTableSetAt(spill(base), spill(base+1), index, emit.externPersistentRoots(wasm.InstrTableSet, index, 0, hiddenRefs(h))...)
					} else {
						if arity == 2 {
							emit.Load(28, spill(base+1), true)
						}
						emit.Load(5, spill(base), resolvedTable.Limits.Addr64)
						compact := collectorTable || wasm.ExternReferenceType(wasm.RefVal(resolvedTable.Ref)) || exceptionReferenceType(wasm.RefVal(resolvedTable.Ref))
						emit.privateTableEntry(index, compact)
						if arity == 1 {
							offset := int32(24)
							if compact {
								offset = 0
							}
							emit.a.Ld(enc.X5, enc.X6, offset)
							emit.Store(spill(base), 5, true)
							emit.Store(spill(base)+8, uint8(enc.Zero), true)
						} else {
							if compact {
								emit.a.Sd(enc.X28, enc.X6, 0)
							} else {
								emit.storePrivateReference()
							}
						}
					}
				}
				h = base
				if arity == 1 {
					if err := push(swarFuncRef); err != nil {
						return swarSummary{}, err
					}
				}
			}
		case 0xfc:
			sub, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if buildfeatures.BulkMemoryOperations != 0 && buildfeatures.ReferenceTypes != 0 && (sub == 12 || sub == 13) {
				index, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				if sub == 12 && table == nil || uint64(index) >= uint64(elementCount) {
					return swarSummary{}, unsupported("SWAR owned element index/table")
				}
				usesTraps = true
				if sub == 13 {
					if err := reserve(512); err != nil {
						return swarSummary{}, err
					}
					collectorElement := (gcRootedScalar || ownedExceptions) && tableModule != nil && uint64(index) < uint64(len(tableModule.Elements)) && tableModule.Elements[index].Kind.Kind == wasm.ElemTypedExprs && (rv64CollectorFrameRefType(tableModule, wasm.RefVal(tableModule.Elements[index].Kind.Ref)) || wasm.ExternReferenceType(wasm.RefVal(tableModule.Elements[index].Kind.Ref)) || exceptionReferenceType(wasm.RefVal(tableModule.Elements[index].Kind.Ref)))
					if collectorElement {
						calls++
						if calls > maxFunctionCallSites {
							return swarSummary{}, unsupported("SWAR elem.drop helper count")
						}
					}
					if emit != nil {
						if collectorElement {
							emit.gcObjectElementDrop(index)
						} else {
							emit.privateElementDrop(index)
						}
					}
					continue
				}
				tableIndex, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				resolvedTable, tableOK := resolveTable(tableIndex)
				if !tableOK {
					return swarSummary{}, unsupported("SWAR table.init table index")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if err := flow.prepareDead(tableClass(resolvedTable), swarI32, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 3
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR table.init operand underflow")
				}
				for i := 0; i < 3; i++ {
					want := swarI32
					if i == 0 {
						want = tableClass(resolvedTable)
					}
					if stackClasses[base+i] != want {
						return swarSummary{}, unsupported("SWAR table.init carrier class")
					}
				}
				flow.usesLoops = true
				collectorTable := buildfeatures.RISCV64CollectorFrameRoots && (gcRootedScalar && (rv64CollectorFrameRefType(tableModule, wasm.RefVal(resolvedTable.Ref)) || wasm.ExternReferenceType(wasm.RefVal(resolvedTable.Ref)) || exceptionReferenceType(wasm.RefVal(resolvedTable.Ref))) || ownedExceptions && exceptionReferenceType(wasm.RefVal(resolvedTable.Ref)))
				if collectorTable {
					calls++
					if calls > maxFunctionCallSites {
						return swarSummary{}, unsupported("SWAR table.init helper count")
					}
				}
				if emit != nil {
					if collectorTable {
						emit.swarCompactGCArguments(base, 3, spill)
						emit.gcObjectTableInit(helperBase(base), index, tableIndex, emit.externPersistentRoots(wasm.InstrTableInit, index, tableIndex, hiddenRefs(h))...)
					} else {
						emit.Load(6, spill(base), resolvedTable.Limits.Addr64)
						emit.Load(7, spill(base+1), false)
						emit.Load(5, spill(base+2), false)
						emit.privateTableInitAt(index, tableIndex, wasm.ExternReferenceType(wasm.RefVal(resolvedTable.Ref)) || exceptionReferenceType(wasm.RefVal(resolvedTable.Ref)))
					}
				}
				h = base
				continue
			}
			if buildfeatures.ReferenceTypes != 0 && sub >= 14 && sub <= 17 && (sub != 14 || buildfeatures.BulkMemoryOperations != 0) {
				index, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				resolvedTable, tableOK := resolveTable(index)
				if !tableOK || sub == 15 && !foreignTableCalls && !borrowedTable && !resolvedTable.Limits.HasMax && resolvedTable.Limits.Min > MaxOwnedTableEntries/2 {
					return swarSummary{}, unsupported("SWAR owned table mutation/reserve")
				}
				sourceIndex, sourceTable := index, resolvedTable
				if sub == 14 {
					sourceIndex, err = r.U32()
					if err != nil {
						return swarSummary{}, err
					}
					sourceTable, tableOK = resolveTable(sourceIndex)
					if !tableOK {
						return swarSummary{}, unsupported("SWAR bulk table index")
					}
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				wide, sourceWide := resolvedTable.Limits.Addr64, sourceTable.Limits.Addr64
				isCompactTableRef := func(ref wasm.RefType) bool {
					t := wasm.RefVal(ref)
					return wasm.ExternReferenceType(t) || exceptionReferenceType(t) ||
						gcRootedScalar && rv64CollectorFrameRefType(tableModule, t)
				}
				compact := isCompactTableRef(resolvedTable.Ref)
				if compact != isCompactTableRef(sourceTable.Ref) {
					return swarSummary{}, unsupported("SWAR copy reference layout")
				}
				countClass := tableClass(resolvedTable)
				if sub == 14 && !sourceWide {
					countClass = swarI32
				}
				var operandStorage [3]swarClass
				operands := operandStorage[:0]
				switch sub {
				case 14:
					operands = append(operands, tableClass(resolvedTable), tableClass(sourceTable), countClass)
				case 15:
					operands = append(operands, swarFuncRef, countClass)
				case 17:
					operands = append(operands, tableClass(resolvedTable), swarFuncRef, countClass)
				}
				if err := flow.prepareDead(operands...); err != nil {
					return swarSummary{}, err
				}
				base := h - len(operands)
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR bulk table operand underflow")
				}
				for i, class := range operands {
					if stackClasses[base+i] != class {
						return swarSummary{}, unsupported("SWAR bulk table carrier class")
					}
				}
				usesTraps = true
				flow.usesLoops = flow.usesLoops || sub != 16
				collectorTable := buildfeatures.RISCV64CollectorFrameRoots && (gcRootedScalar && (rv64CollectorFrameRefType(tableModule, wasm.RefVal(resolvedTable.Ref)) || wasm.ExternReferenceType(wasm.RefVal(resolvedTable.Ref)) || exceptionReferenceType(wasm.RefVal(resolvedTable.Ref))) || ownedExceptions && exceptionReferenceType(wasm.RefVal(resolvedTable.Ref)))
				if collectorTable && sub != 16 {
					calls++
					if calls > maxFunctionCallSites {
						return swarSummary{}, unsupported("SWAR bulk table helper count")
					}
				}
				if collectorTable && sub != 16 {
					if emit != nil {
						switch sub {
						case 14:
							emit.swarCompactGCArguments(base, len(operands), spill)
							if buildfeatures.BulkMemoryOperations != 0 {
								emit.gcObjectTableCopy(helperBase(base), index, sourceIndex, emit.externPersistentRoots(wasm.InstrTableCopy, index, sourceIndex, hiddenRefs(h))...)
							}
						case 15:
							emit.swarCompactGCArguments(base, len(operands), spill)
							emit.gcObjectTableGrow(helperBase(base), index, emit.externPersistentRoots(wasm.InstrTableGrow, index, 0, hiddenRefs(h))...)
						case 17:
							// Do not compact into spill(base)+16, which is the rooted
							// fill-value slot spill(base+1) live across the helper safepoint.
							emit.gcObjectTableFillAt(spill(base), spill(base+1), spill(base+2), index, emit.externPersistentRoots(wasm.InstrTableFill, index, 0, hiddenRefs(h))...)
						}
						if sub == 15 {
							emit.Store(spill(base)+8, uint8(enc.Zero), true)
						}
					}
					h = base
					if sub == 15 {
						if err := push(tableClass(resolvedTable)); err != nil {
							return swarSummary{}, err
						}
					}
					continue
				}
				if emit != nil {
					switch sub {
					case 14, 17:
						emit.Load(6, spill(base), wide)
						emit.Load(7, spill(base+1), sub == 17 || sourceWide)
						emit.Load(5, spill(base+2), countClass == swarI64)
						if buildfeatures.BulkMemoryOperations != 0 && sub == 14 {
							emit.privateTableCopyBetween(index, sourceIndex, compact)
						} else {
							emit.privateTableFillAt(index, compact)
						}
					case 15:
						emit.Load(7, spill(base), true)
						emit.Load(5, spill(base+1), wide)
						emit.privateTableGrowAt(spill(base+1), wide, index, compact)
					case 16:
						emit.privateTableDescriptor(enc.X6, index)
						emit.trap(trapTableBounds, emit.a.BranchLong(enc.EQ, enc.X6, enc.Zero))
						emit.a.Lwu(enc.X5, enc.X6, 0)
					}
					if sub == 15 || sub == 16 {
						emit.Store(spill(base), 5, true)
						emit.Store(spill(base)+8, uint8(enc.Zero), true)
					}
				}
				h = base
				if sub == 15 || sub == 16 {
					if err := push(tableClass(resolvedTable)); err != nil {
						return swarSummary{}, err
					}
				}
				continue
			}
			dataOffset := int32(0)
			if buildfeatures.BulkMemoryOperations != 0 && (sub == 8 || sub == 9) {
				index, err := r.U32()
				if err != nil {
					return swarSummary{}, err
				}
				if uint64(index) >= uint64(dataCount) {
					return swarSummary{}, unsupported("SWAR passive data index")
				}
				dataOffset = int32(index) * 16
				if sub == 9 {
					if err := reserve(512); err != nil {
						return swarSummary{}, err
					}
					if emit != nil {
						emit.dataDrop(dataOffset)
					}
					continue
				}
			}
			if buildfeatures.BulkMemoryOperations != 0 && (sub == 8 || sub == 10 || sub == 11) {
				if memoryCount == 0 {
					return swarSummary{}, unsupported("SWAR bulk memory without resource")
				}
				indices := 1
				if sub == 10 {
					indices = 2
				}
				memoryIndices := [2]uint32{}
				for i := 0; i < indices; i++ {
					index, err := r.U32()
					if err != nil {
						return swarSummary{}, err
					}
					if uint64(index) >= uint64(memoryCount) || !indexedMemories && index != 0 {
						return swarSummary{}, unsupported("SWAR bulk memory index")
					}
					memoryIndices[i] = index
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				kind := wasm.InstrMemoryFill
				if sub == 10 {
					kind = wasm.InstrMemoryCopy
				} else if sub == 8 {
					kind = wasm.InstrMemoryInit
				}
				widths := profile.bulkWidths(kind, memoryIndices[0], memoryIndices[1])
				classes := [3]swarClass{swarI32, swarI32, swarI32}
				for i, wide := range widths {
					if wide {
						classes[i] = swarI64
					}
				}
				if err := flow.prepareDead(classes[:]...); err != nil {
					return swarSummary{}, err
				}
				base := h - 3
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR bulk memory operand underflow")
				}
				for i := 0; i < 3; i++ {
					if stackClasses[base+i] != classes[i] {
						return swarSummary{}, unsupported("SWAR bulk memory carrier class")
					}
				}
				usesTraps, flow.usesLoops = true, true
				if emit != nil {
					for i := 0; i < 3; i++ {
						emit.Load(uint8(5+i), spill(base+i), widths[i])
					}
					emit.memoryBulkAt(kind, dataOffset, memoryIndices[0], memoryIndices[1])
				}
				h = base
				continue
			}
			if buildfeatures.NonTrappingFloatToIntConversion == 0 {
				return swarSummary{}, unsupported("SWAR non-conversion prefixed scalar lowering is pending")
			}
			conversion, ok := swarSaturatingFloatOpcode(sub)
			if !ok {
				return swarSummary{}, unsupported("SWAR non-conversion prefixed scalar lowering is pending")
			}
			if err := reserve(1024); err != nil {
				return swarSummary{}, err
			}
			if err := flow.prepareDead(conversion.input); err != nil {
				return swarSummary{}, err
			}
			if h == flow.floor() || stackClasses[h-1] != conversion.input {
				return swarSummary{}, unsupported("SWAR saturating scalar conversion carrier class/underflow")
			}
			usesFP = true
			if emit != nil {
				emit.Load(5, spill(h-1), !conversion.input.narrow())
				emit.floatTruncSaturating(conversion.input == swarF64, conversion.output == swarI64, sub&1 != 0)
				emit.Store(spill(h-1), 5, true)
				emit.Store(spill(h-1)+8, uint8(enc.Zero), true)
			}
			stackClasses[h-1] = conversion.output
		case 0xfb:
			if buildfeatures.GC == 0 {
				return swarSummary{}, unsupported("gc is disabled in this build")
			}
			var imm wasm.InstructionImmediate
			if err := profile.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return swarSummary{}, err
			}
			if !gcRootedScalar && !(primitive && (imm.Kind == wasm.InstrRefTest || imm.Kind == wasm.InstrRefCast)) {
				return swarSummary{}, unsupported("SWAR GC instruction outside generic rooted profile")
			}
			if (gcRootedScalar || ownedExceptions) && wasm.OpaqueStorageMutation(mutationModule, imm.Kind, imm.Index, imm.Index2) {
				allocations++
			}

			switch imm.Kind {
			case wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
				if !imm.HasHeapType || !imm.HasHeapType2 || uint64(imm.Index) >= uint64(flow.depth) {
					return swarSummary{}, unsupported("SWAR branch cast outside generic rooted profile")
				}
				if _, ok := referenceTypes.rootedObjectHeap(imm.HeapType); !ok {
					return swarSummary{}, unsupported("SWAR branch cast source heap outside generic rooted profile")
				}
				heap, ok := referenceTypes.rootedObjectHeap(imm.HeapType2)
				if !ok {
					return swarSummary{}, unsupported("SWAR branch cast target heap outside generic rooted profile")
				}
				fr := &flow.frames[flow.depth-1-int(imm.Index)]
				values := fr.results
				if fr.kind == 0x03 {
					values = fr.params
				}
				if len(values) == 0 || values[len(values)-1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR branch cast label must end in a reference")
				}
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR branch cast reference carrier")
				}
				h--
				prefix := values[:len(values)-1]
				if err := flow.prepareDead(prefix...); err != nil {
					return swarSummary{}, err
				}
				base := h - len(prefix)
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR branch cast payload underflow")
				}
				for i, class := range prefix {
					if stackClasses[base+i] != class {
						return swarSummary{}, unsupported("SWAR branch cast payload carrier")
					}
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(128*len(values) + 1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.gcObjectRefTestBranch(helperBase(h), heap, imm.Cast.TargetNullable)
				}
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				skip := -1
				if emit != nil {
					condition := enc.EQ
					if imm.Kind == wasm.InstrBrOnCastFail {
						condition = enc.NE
					}
					skip = emit.a.BranchLong(condition, enc.X5, enc.Zero)
				}
				if err := flow.branch(imm.Index, true); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					if err := emit.Patch(skip, emit.Position()); err != nil {
						return swarSummary{}, err
					}
				}
			case wasm.InstrStructNew:
				fields, ok := referenceTypes.rootedStructFields(imm.Index)
				if !ok || len(fields) > 255 {
					return swarSummary{}, unsupported("SWAR struct.new outside generic rooted profile")
				}
				var storage [255]swarClass
				for i, field := range fields {
					class := functionClass(field.Storage().Val())
					if referenceTypes.rootedStructFieldReference(imm.Index, uint32(i)) {
						class = swarFuncRef
					}
					if class == swarInvalid || class == swarV128 {
						return swarSummary{}, unsupported("SWAR struct.new field carrier")
					}
					storage[i] = class
				}
				if err := flow.prepareDead(storage[:len(fields)]...); err != nil {
					return swarSummary{}, err
				}
				base := h - len(fields)
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR struct.new operand underflow")
				}
				for i, class := range storage[:len(fields)] {
					if stackClasses[base+i] != class {
						return swarSummary{}, unsupported("SWAR struct.new field carrier")
					}
				}
				calls++
				allocations++
				budget += len(fields)
				if calls > maxFunctionCallSites || budget > integerBudget {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(128*len(fields) + 1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, len(fields), spill)
					emit.gcStructAllocation(helperBase(base), imm.Index, len(fields), fields, hiddenRefs(base))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrStructNewDefault:
				if !referenceTypes.rootedStructDefaultable(imm.Index) {
					return swarSummary{}, unsupported("SWAR struct.new_default outside generic rooted profile")
				}
				calls++
				allocations++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				base := h
				if emit != nil {
					emit.gcDefaultAllocation(gcStructAllocDefault, helperBase(base), false, imm.Index, hiddenRefs(base))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU:
				field, ok := referenceTypes.rootedStructFieldStorage(imm.Index, imm.Index2)
				packed := ok && field.Packed()
				valid := ok && (packed && imm.Kind != wasm.InstrStructGet || !packed && imm.Kind == wasm.InstrStructGet)
				if !valid {
					return swarSummary{}, unsupported("SWAR struct.get outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR struct.get reference carrier")
				}
				reference := referenceTypes.rootedStructFieldReference(imm.Index, imm.Index2)
				class := functionClass(field.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR struct.get result carrier")
				}
				wide := !packed && (scalarWide(field.Val()) || reference)
				helper := uint32(gcStructGet)
				if packed && imm.Kind == wasm.InstrStructGetS {
					helper = gcStructGetS
				} else if packed {
					helper = gcStructGetU
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 1, spill)
					emit.gcStructGetScalar(helperBase(base), imm.Index, imm.Index2, helper, wide)
					if !wide {
						emit.Load(5, spill(base), false)
						emit.Store(spill(base), 5, true)
					}
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(class); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrStructSet:
				field, ok := referenceTypes.rootedStructFieldStorage(imm.Index, imm.Index2)
				if !ok || !referenceTypes.mutableStructField(imm.Index, imm.Index2) {
					return swarSummary{}, unsupported("SWAR struct.set outside generic rooted profile")
				}
				reference := referenceTypes.rootedStructFieldReference(imm.Index, imm.Index2)
				class := functionClass(field.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR struct.set field carrier")
				}
				if err := flow.prepareDead(swarFuncRef, class); err != nil {
					return swarSummary{}, err
				}
				base := h - 2
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != class {
					return swarSummary{}, unsupported("SWAR struct.set operand carrier")
				}
				wide := !field.Packed() && (scalarWide(field.Val()) || reference)
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 2, spill)
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcStructSetScalar(helperBase(base), imm.Index, imm.Index2, wide, hiddenRefs(h))
					} else {
						emit.gcStructSetScalar(helperBase(base), imm.Index, imm.Index2, wide)
					}
				}
				h = base
			case wasm.InstrArrayNew:
				storage, _, ok := referenceTypes.rootedArrayStorage(imm.Index)
				if !ok {
					return swarSummary{}, unsupported("SWAR array.new outside generic rooted profile")
				}
				reference := referenceTypes.rootedArrayElementReference(imm.Index)
				class := functionClass(storage.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR array.new element carrier")
				}
				if err := flow.prepareDead(class, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 2
				if base < flow.floor() || stackClasses[base] != class || stackClasses[base+1] != swarI32 {
					return swarSummary{}, unsupported("SWAR array.new operand carrier")
				}
				wide := !storage.Packed() && (scalarWide(storage.Val()) || reference)
				calls++
				allocations++
				budget += 2
				if calls > maxFunctionCallSites || budget > integerBudget {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(128*2 + 1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 2, spill)
					emit.gcUniformArrayAllocation(helperBase(base), imm.Index, wide, hiddenRefs(base))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrArrayNewFixed:
				storage, _, ok := referenceTypes.rootedArrayStorage(imm.Index)
				if !ok || imm.Index2 > maxRootedScalarArrayFixed {
					return swarSummary{}, unsupported("SWAR array.new_fixed outside generic rooted profile/bound")
				}
				reference := referenceTypes.rootedArrayElementReference(imm.Index)
				class := functionClass(storage.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR array.new_fixed element carrier")
				}
				count := int(imm.Index2)
				var elements [maxRootedScalarArrayFixed]swarClass
				for i := range count {
					elements[i] = class
				}
				if err := flow.prepareDead(elements[:count]...); err != nil {
					return swarSummary{}, err
				}
				base := h - count
				if base < flow.floor() {
					return swarSummary{}, unsupported("SWAR array.new_fixed operand underflow")
				}
				for i := base; i < h; i++ {
					if stackClasses[i] != class {
						return swarSummary{}, unsupported("SWAR array.new_fixed element carrier")
					}
				}
				wide := !storage.Packed() && (scalarWide(storage.Val()) || reference)
				calls++
				allocations++
				budget += count
				if calls > maxFunctionCallSites || budget > integerBudget {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(128*count + 1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, count, spill)
					emit.gcFixedArrayAllocation(helperBase(base), imm.Index, imm.Index2, wide, hiddenRefs(base))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrArrayNewDefault:
				if !referenceTypes.rootedArrayDefaultable(imm.Index) {
					return swarSummary{}, unsupported("SWAR array.new_default outside generic rooted profile")
				}
				if err := flow.prepareDead(swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarI32 {
					return swarSummary{}, unsupported("SWAR array.new_default length carrier")
				}
				calls++
				allocations++
				budget++
				if calls > maxFunctionCallSites || budget > integerBudget {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 1, spill)
					emit.gcDefaultAllocation(gcArrayAllocDefault, helperBase(base), true, imm.Index, hiddenRefs(base))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrArrayNewData, wasm.InstrArrayNewElem:
				_, _, array := referenceTypes.rootedArrayStorage(imm.Index)
				reference := array && referenceTypes.rootedArrayElementReference(imm.Index)
				data := imm.Kind == wasm.InstrArrayNewData
				if !array || data == reference || data && uint64(imm.Index2) >= uint64(dataCount) || !data && uint64(imm.Index2) >= uint64(elementCount) {
					return swarSummary{}, unsupported("SWAR segment array allocation outside generic rooted profile")
				}
				if err := flow.prepareDead(swarI32, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 2
				if base < flow.floor() || stackClasses[base] != swarI32 || stackClasses[base+1] != swarI32 {
					return swarSummary{}, unsupported("SWAR segment array allocation operand carrier")
				}
				calls++
				allocations++
				budget += 2
				if calls > maxFunctionCallSites || budget > integerBudget {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(128*2 + 1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 2, spill)
					if data {
						emit.gcDataArrayAllocation(helperBase(base), imm.Index, imm.Index2, hiddenRefs(base))
					} else {
						emit.gcElementArrayAllocation(helperBase(base), imm.Index, imm.Index2, hiddenRefs(base))
					}
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU:
				storage, _, ok := referenceTypes.rootedArrayStorage(imm.Index)
				packed := ok && storage.Packed()
				if !ok || packed && imm.Kind == wasm.InstrArrayGet || !packed && imm.Kind != wasm.InstrArrayGet {
					return swarSummary{}, unsupported("SWAR array.get outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 2
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarI32 {
					return swarSummary{}, unsupported("SWAR array.get operand carrier")
				}
				reference := referenceTypes.rootedArrayElementReference(imm.Index)
				class := functionClass(storage.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR array.get result carrier")
				}
				wide := !packed && (scalarWide(storage.Val()) || reference)
				helper := uint32(gcArrayGet)
				if packed && imm.Kind == wasm.InstrArrayGetS {
					helper = gcArrayGetS
				} else if packed {
					helper = gcArrayGetU
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 2, spill)
					emit.gcArrayGetScalar(helperBase(base), imm.Index, helper, wide)
					if !wide {
						emit.Load(5, spill(base), false)
						emit.Store(spill(base), 5, true)
					}
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(class); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrArraySet:
				storage, mutable, ok := referenceTypes.rootedArrayStorage(imm.Index)
				if !ok || !mutable {
					return swarSummary{}, unsupported("SWAR array.set outside generic rooted profile")
				}
				reference := referenceTypes.rootedArrayElementReference(imm.Index)
				class := functionClass(storage.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR array.set element carrier")
				}
				if err := flow.prepareDead(swarFuncRef, swarI32, class); err != nil {
					return swarSummary{}, err
				}
				base := h - 3
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarI32 || stackClasses[base+2] != class {
					return swarSummary{}, unsupported("SWAR array.set operand carrier")
				}
				wide := !storage.Packed() && (scalarWide(storage.Val()) || reference)
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 3, spill)
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcArraySetScalar(helperBase(base), imm.Index, wide, hiddenRefs(h))
					} else {
						emit.gcArraySetScalar(helperBase(base), imm.Index, wide)
					}
				}
				h = base
			case wasm.InstrArrayFill:
				storage, mutable, ok := referenceTypes.rootedArrayStorage(imm.Index)
				if !ok || !mutable {
					return swarSummary{}, unsupported("SWAR array.fill outside generic rooted profile")
				}
				reference := referenceTypes.rootedArrayElementReference(imm.Index)
				class := functionClass(storage.Val())
				if reference {
					class = swarFuncRef
				}
				if class == swarInvalid || class == swarV128 {
					return swarSummary{}, unsupported("SWAR array.fill element carrier")
				}
				if err := flow.prepareDead(swarFuncRef, swarI32, class, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 4
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarI32 || stackClasses[base+2] != class || stackClasses[base+3] != swarI32 {
					return swarSummary{}, unsupported("SWAR array.fill operand carrier")
				}
				wide := !storage.Packed() && (scalarWide(storage.Val()) || reference)
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 4, spill)
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcArrayFillScalar(helperBase(base), imm.Index, wide, hiddenRefs(h))
					} else {
						emit.gcArrayFillScalar(helperBase(base), imm.Index, wide)
					}
				}
				h = base
			case wasm.InstrArrayCopy:
				destinationStorage, destinationMutable, destinationArray := referenceTypes.rootedArrayStorage(imm.Index)
				sourceStorage, _, sourceArray := referenceTypes.rootedArrayStorage(imm.Index2)
				if !destinationArray || !destinationMutable || !sourceArray || destinationStorage != sourceStorage {
					return swarSummary{}, unsupported("SWAR array.copy outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef, swarI32, swarFuncRef, swarI32, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 5
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarI32 || stackClasses[base+2] != swarFuncRef || stackClasses[base+3] != swarI32 || stackClasses[base+4] != swarI32 {
					return swarSummary{}, unsupported("SWAR array.copy operand carrier")
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 5, spill)
					emit.gcArrayCopyScalar(helperBase(base), imm.Index, imm.Index2)
				}
				h = base
			case wasm.InstrArrayInitData, wasm.InstrArrayInitElem:
				_, mutable, array := referenceTypes.rootedArrayStorage(imm.Index)
				reference := array && referenceTypes.rootedArrayElementReference(imm.Index)
				data := imm.Kind == wasm.InstrArrayInitData
				if !array || !mutable || data == reference || data && uint64(imm.Index2) >= uint64(dataCount) || !data && uint64(imm.Index2) >= uint64(elementCount) {
					return swarSummary{}, unsupported("SWAR segment array initialization outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef, swarI32, swarI32, swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 4
				if base < flow.floor() || stackClasses[base] != swarFuncRef || stackClasses[base+1] != swarI32 || stackClasses[base+2] != swarI32 || stackClasses[base+3] != swarI32 {
					return swarSummary{}, unsupported("SWAR segment array initialization operand carrier")
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 4, spill)
					if data {
						emit.gcArrayInitializeData(helperBase(base), imm.Index, imm.Index2)
					} else {
						if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
							emit.gcArrayInitializeElements(helperBase(base), imm.Index, imm.Index2, hiddenRefs(h))
						} else {
							emit.gcArrayInitializeElements(helperBase(base), imm.Index, imm.Index2)
						}
					}
				}
				h = base
			case wasm.InstrArrayLen:
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR array.len reference carrier")
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 1, spill)
					emit.gcArrayLength(helperBase(base))
					emit.Load(5, spill(base), false)
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				h = base
				if err := push(swarI32); err != nil {
					return swarSummary{}, err
				}
			case wasm.InstrRefTest, wasm.InstrRefCast:
				if primitive && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec {
					target := imm.HeapType.Type().Index
					if signature, ok := primitiveTypes[0].function(target); ok && primitiveReferenceTargetWithTypes(signature, referenceTypes, true) {
						if primitiveTypes[0].needsSubtypeHelper(target) {
							calls++
							if calls > maxFunctionCallSites {
								return swarSummary{}, unsupported("SWAR function subtype helper count")
							}
						}
						if err := flow.prepareDead(swarFuncRef); err != nil {
							return swarSummary{}, err
						}
						base := h - 1
						if base < flow.floor() || stackClasses[base] != swarFuncRef {
							return swarSummary{}, unsupported("SWAR function reference test/cast operand")
						}
						keys, ok := primitiveTypes[0].subtypeKeys(target)
						if !ok {
							return swarSummary{}, unsupported("SWAR function reference subtype key bound")
						}
						if err := reserve(1024 + 48*len(keys)); err != nil {
							return swarSummary{}, err
						}
						if emit != nil && flow.live {
							if imm.Kind == wasm.InstrRefTest {
								emit.functionReferenceTestAt(base, keys, imm.Subopcode == 21, spill, target)
							} else {
								emit.functionReferenceCastAt(base, keys, imm.Subopcode == 23, spill, target)
							}
							emit.Store(spill(base)+8, uint8(enc.Zero), true)
						}
						if imm.Kind == wasm.InstrRefTest {
							stackClasses[base] = swarI32
						}
						break
					}
				}
				if !imm.HasHeapType {
					return swarSummary{}, unsupported("SWAR reference test/cast heap")
				}
				heap, ok := referenceTypes.rootedObjectHeap(imm.HeapType)
				if !ok && imm.HeapType == wasm.AbsHeap(wasm.HeapI31) {
					heap, ok = -20, true
				}
				if !ok {
					return swarSummary{}, unsupported("SWAR reference test/cast outside generic rooted profile")
				}
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR reference test/cast operand carrier")
				}
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR GC helper call count/slot budget")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 1, spill)
					if imm.Kind == wasm.InstrRefTest {
						emit.gcObjectRefTest(helperBase(base), heap, imm.Subopcode == 21)
						emit.Load(5, spill(base), false)
						emit.Store(spill(base), 5, true)
					} else {
						emit.gcObjectRefCast(helperBase(base), heap, imm.Subopcode == 23, imm.Cast.SourceNullable)
					}
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				if imm.Kind == wasm.InstrRefTest {
					stackClasses[base] = swarI32
				}
			case wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny:
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR extern conversion reference carrier")
				}
				calls++
				allocations++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR extern conversion helper count")
				}
				if err := reserve(1024); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.swarCompactGCArguments(base, 1, spill)
					helper := uint32(gcAnyConvertExtern)
					if imm.Kind == wasm.InstrExternConvertAny {
						helper = gcExternConvertAny
					}
					emit.gcObjectConversion(helperBase(base), helper, hiddenRefs(h))
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
			case wasm.InstrRefI31:
				if err := flow.prepareDead(swarI32); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarI32 {
					return swarSummary{}, unsupported("SWAR ref.i31 operand carrier")
				}
				if emit != nil {
					emit.Load(5, spill(base), false)
					emit.i31Wrap()
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				stackClasses[base] = swarFuncRef
			case wasm.InstrI31GetS, wasm.InstrI31GetU:
				if err := flow.prepareDead(swarFuncRef); err != nil {
					return swarSummary{}, err
				}
				base := h - 1
				if base < flow.floor() || stackClasses[base] != swarFuncRef {
					return swarSummary{}, unsupported("SWAR i31.get operand carrier")
				}
				usesTraps = true
				if emit != nil {
					emit.Load(5, spill(base), true)
					emit.i31Get(imm.Kind == wasm.InstrI31GetS)
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
				stackClasses[base] = swarI32
			default:
				return swarSummary{}, unsupported("SWAR GC opcode lowering is pending")
			}
		case 0xfe:
			if buildfeatures.Threads == 0 {
				return swarSummary{}, unsupported("threads is disabled in this build")
			}
			d, err := shared.DecodeAtomic(&r)
			if err != nil {
				return swarSummary{}, err
			}
			if !foreignTableCalls || !indexedMemories {
				return swarSummary{}, unsupported("SWAR atomics require the public production ABI")
			}
			if d.Class == shared.AtomicFence {
				if emit != nil {
					emit.atomicFence()
				}
				continue
			}
			if memoryCount != 1 || profile.wide(0) || d.MemoryIndex != 0 || uint32(d.Size) != uint32(1)<<d.Align {
				return swarSummary{}, unsupported("SWAR atomic memory32 index/alignment")
			}
			var inputs [3]swarClass
			inputs[0] = swarI32
			count := 1
			result := swarI32
			if d.ResultSize == 8 {
				result = swarI64
			}
			switch d.Class {
			case shared.AtomicStore, shared.AtomicRMW:
				count = 2
				inputs[1] = result
			case shared.AtomicCmpxchg:
				count = 3
				inputs[1], inputs[2] = result, result
			case shared.AtomicNotify:
				count = 2
				inputs[1] = swarI32
			case shared.AtomicWait:
				count = 3
				inputs[1], inputs[2] = swarI32, swarI64
				if d.Size == 8 {
					inputs[1] = swarI64
				}
			}
			if err = flow.prepareDead(inputs[:count]...); err != nil {
				return swarSummary{}, err
			}
			base := h - count
			if base < flow.floor() {
				return swarSummary{}, unsupported("SWAR atomic operand underflow")
			}
			for i, input := range inputs[:count] {
				if stackClasses[base+i] != input {
					return swarSummary{}, unsupported("SWAR atomic operand carrier")
				}
			}
			usesTraps = true
			wait := d.Class == shared.AtomicNotify || d.Class == shared.AtomicWait
			if wait {
				calls++
				if calls > maxFunctionCallSites {
					return swarSummary{}, unsupported("SWAR atomic helper count")
				}
			}
			if err = reserve(1024); err != nil {
				return swarSummary{}, err
			}
			if emit != nil {
				if wait {
					emit.atomicWaitCall(d, base, spill)
				} else {
					emit.atomicMemory(d, base, spill)
				}
				if d.Class != shared.AtomicStore {
					emit.Load(5, spill(base), d.ResultSize == 8)
					emit.Store(spill(base), 5, true)
					emit.Store(spill(base)+8, uint8(enc.Zero), true)
				}
			}
			h = base
			if d.Class != shared.AtomicStore {
				if err = push(result); err != nil {
					return swarSummary{}, err
				}
			}
		case 0xfd:
			if buildfeatures.SIMD == 0 {
				return swarSummary{}, unsupported("simd is disabled in this build")
			}
			immediateReader := r
			kind, err := r.U32()
			if err != nil {
				return swarSummary{}, err
			}
			if buildfeatures.RelaxedSIMD == 0 && kind >= 256 && kind <= 275 {
				return swarSummary{}, unsupported("relaxed-simd is disabled in this build")
			}
			var maddWidth uint8
			var maddNegative, madd bool
			if buildfeatures.RelaxedSIMD != 0 {
				if core, ok := swarRelaxedCoreOpcode(kind); ok {
					kind = core
				}
				maddWidth, maddNegative, madd = swarRelaxedMaddOpcode(kind)
			}
			relaxedDot := buildfeatures.RelaxedSIMD != 0 && (kind == 274 || kind == 275)
			bound := 512
			_, memoryOp := swarMemoryOpcode(kind)
			if memoryOp || kind == 130 || kind == 186 || relaxedDot || madd {
				bound = 1024
			} else if _, ok := swarFloatConversionOpcode(kind); ok {
				bound = 1024
			} else if _, _, ok := swarFloatRoundOpcode(kind); ok {
				bound = 1024
			} else if _, _, _, ok := swarFloatMinMaxOpcode(kind); ok {
				bound = 1024
			} else if kind == 13 {
				bound = 768
			} else if kind == 14 {
				bound = 2048
			} else if _, _, ok := swarComparisonOpcode(kind); ok {
				bound = 1024
			} else if _, _, ok := swarNarrowOpcode(kind); ok {
				bound = 2048
			} else if _, _, ok := swarSaturationOpcode(kind); ok {
				bound = 2048
			} else if _, _, ok := swarProductOpcode(kind); ok {
				bound = 1024
			} else if _, _, ok := swarShiftOpcode(kind); ok {
				bound = 768
			} else if _, operation, ok := swarUnaryOpcode(kind); ok && (operation == swarAbs || operation == swarNeg) {
				bound = 768
			}
			if err := reserve(bound); err != nil {
				return swarSummary{}, err
			}
			if relaxedDot {
				arity := 2
				if kind == 275 {
					arity = 3
				}
				if err := flow.prepareRepeatedDead(swarV128, arity); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < arity || stackClasses[h-arity] != swarV128 || stackClasses[h-arity+1] != swarV128 || (arity == 3 && stackClasses[h-1] != swarV128) {
					return swarSummary{}, unsupported("SWAR relaxed dot carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-arity), left)
					emit.swarLoad(spill(h-arity+1), right)
					if arity == 3 {
						emit.swarLoad(spill(h-1), swarPair{enc.X12, enc.X13})
					}
					emit.swarRelaxedDot(kind)
					emit.swarStore(spill(h-arity), left)
				}
				h -= arity - 1
				continue
			}
			if madd {
				usesFP = true
				if err := flow.prepareDead(swarV128, swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 3 || stackClasses[h-3] != swarV128 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR relaxed multiply-add carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-3), left)
					emit.swarLoad(spill(h-2), right)
					emit.swarLoad(spill(h-1), swarPair{enc.X12, enc.X13})
					emit.swarRelaxedMadd(maddWidth, maddNegative)
					emit.swarStore(spill(h-3), left)
				}
				h -= 2
				continue
			}
			if _, ok := swarFloatConversionOpcode(kind); ok {
				usesFP = true
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 1 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR floating conversion carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-1), left)
					emit.swarFloatConvert(kind)
					emit.swarStore(spill(h-1), left)
				}
				continue
			}
			if width, mode, ok := swarFloatRoundOpcode(kind); ok {
				usesFP = true
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 1 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR floating rounding carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-1), left)
					emit.swarFloatRound(width, mode)
					emit.swarStore(spill(h-1), left)
				}
				continue
			}
			if width, maximum, pseudo, ok := swarFloatMinMaxOpcode(kind); ok {
				usesFP = true
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR floating min/max carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarFloatMinMax(width, maximum, pseudo)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, operation, unary, ok := swarFloatMathOpcode(kind); ok {
				usesFP = usesFP || operation >= swarFloatSqrt
				arity := 2
				if unary {
					arity = 1
				}
				if err := flow.prepareRepeatedDead(swarV128, arity); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < arity || stackClasses[h-arity] != swarV128 || (!unary && stackClasses[h-1] != swarV128) {
					return swarSummary{}, unsupported("SWAR floating arithmetic carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-arity), left)
					if !unary {
						emit.swarLoad(spill(h-1), right)
					}
					emit.swarFloatMath(width, operation)
					emit.swarStore(spill(h-arity), left)
				}
				h -= arity - 1
				continue
			}
			if width, relation, ok := swarFloatComparisonOpcode(kind); ok {
				usesFP = true
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR floating comparison carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarFloatCompare(width, relation)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, signed, high, ok := swarExtmultiplyOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR extmultiply carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarExtmultiply(width, signed, high)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, signed, ok := swarNarrowOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR narrowing carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarNarrow(width, signed)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, signed, high, pairwise, ok := swarWidenOpcode(kind); ok {
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR widening carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-1), swarPair{enc.X6, enc.X7})
					emit.swarWiden(width, signed, high, pairwise)
					emit.swarStore(spill(h-1), swarPair{enc.X6, enc.X7})
				}
				continue
			}
			if kind == 98 {
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR popcount carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-1), swarPair{enc.X6, enc.X7})
					emit.swarPopcnt()
					emit.swarStore(spill(h-1), swarPair{enc.X6, enc.X7})
				}
				continue
			}
			if kind == 130 || kind == 186 {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR special multiply carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarSpecialMultiply(kind)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, operation, ok := swarSaturationOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR saturation carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarSaturate(width, operation)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, operation, ok := swarProductOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR multiply/minmax carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarProduct(width, operation)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, operation, ok := swarUnaryOpcode(kind); ok {
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR unary carrier class/underflow")
				}
				scalar := operation == swarAllTrue || operation == swarBitmask
				if emit != nil {
					emit.swarLoad(spill(h-1), swarPair{enc.X6, enc.X7})
					emit.swarUnary(width, operation)
					if scalar {
						emit.a.Addi(enc.X6, enc.Zero, 0)
						emit.swarStore(spill(h-1), swarPair{enc.X5, enc.X6})
					} else {
						emit.swarStore(spill(h-1), swarPair{enc.X6, enc.X7})
					}
				}
				stackClasses[h-1] = swarV128
				if scalar {
					stackClasses[h-1] = swarI32
				}
				continue
			}
			if kind == 13 || kind == 14 {
				var indices [16]byte
				if kind == 13 {
					bytes, err := r.Bytes(16)
					if err != nil {
						return swarSummary{}, err
					}
					copy(indices[:], bytes)
					for _, index := range indices {
						if index >= 32 {
							return swarSummary{}, unsupported("SWAR shuffle byte index")
						}
					}
				}
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR permutation carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					if kind == 13 {
						emit.swarShuffle(indices)
					} else {
						emit.swarSwizzle()
					}
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, relation, ok := swarComparisonOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR comparison carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarCompare(width, relation)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, subtract, ok := swarAddSubOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarV128); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR arithmetic carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), left)
					emit.swarLoad(spill(h-1), right)
					emit.swarAddSub(width, subtract)
					emit.swarStore(spill(h-2), left)
				}
				h--
				continue
			}
			if width, direction, ok := swarShiftOpcode(kind); ok {
				if err := flow.prepareDead(swarV128, swarI32); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < 2 || stackClasses[h-2] != swarV128 || stackClasses[h-1] != swarI32 {
					return swarSummary{}, unsupported("SWAR shift carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-2), swarPair{enc.X6, enc.X7})
					emit.Load(5, spill(h-1), false)
					emit.swarShift(width, direction)
					emit.swarStore(spill(h-2), swarPair{enc.X6, enc.X7})
				}
				h--
				continue
			}
			if kind >= 15 && kind <= 20 {
				class, width := swarI32, uint8(8<<(kind-15))
				switch kind {
				case 18:
					class, width = swarI64, 64
				case 19:
					class, width = swarF32, 32
				case 20:
					class, width = swarF64, 64
				}
				if err := flow.prepareDead(class); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != class {
					return swarSummary{}, unsupported("SWAR splat carrier class/underflow")
				}
				if emit != nil {
					emit.Load(5, spill(h-1), !class.narrow())
					emit.swarSplat(width)
					emit.swarStore(spill(h-1), swarPair{enc.X6, enc.X7})
				}
				stackClasses[h-1] = swarV128
				continue
			}
			if kind >= 21 && kind <= 34 {
				lane, err := r.Byte()
				if err != nil {
					return swarSummary{}, err
				}
				class, width := swarI32, uint8(8)
				if kind >= 24 {
					width = 16
				}
				if kind >= 27 {
					width = 32
				}
				if kind == 29 || kind == 30 {
					class, width = swarI64, 64
				} else if kind == 31 || kind == 32 {
					class, width = swarF32, 32
				} else if kind == 33 || kind == 34 {
					class, width = swarF64, 64
				}
				if lane >= 128/width {
					return swarSummary{}, unsupported("SWAR lane immediate bound")
				}
				replace := kind == 23 || kind == 26 || kind == 28 || kind == 30 || kind == 32 || kind == 34
				arity := 1
				if replace {
					arity = 2
				}
				operands := [2]swarClass{swarV128, class}
				if err := flow.prepareDead(operands[:arity]...); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < arity || stackClasses[h-arity] != swarV128 || (replace && stackClasses[h-1] != class) {
					return swarSummary{}, unsupported("SWAR lane carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-arity), swarPair{enc.X6, enc.X7})
					if replace {
						emit.Load(5, spill(h-1), !class.narrow())
						emit.swarReplace(width, lane)
						emit.swarStore(spill(h-2), swarPair{enc.X6, enc.X7})
					} else {
						emit.swarExtract(width, lane, kind == 21 || kind == 24)
						emit.a.Addi(enc.X6, enc.Zero, 0)
						emit.swarStore(spill(h-1), swarPair{enc.X5, enc.X6})
					}
				}
				if replace {
					h--
				} else {
					stackClasses[h-1] = class
				}
				continue
			}
			if maxAlign, ok := swarMemoryOpcode(kind); ok {
				if memoryCount == 0 {
					return swarSummary{}, unsupported("SWAR memory32 descriptor is required")
				}
				var memoryIndex uint32
				var offset uint64
				laneOp := kind >= 84 && kind <= 91
				lane := byte(0)
				if indexedMemories {
					var imm wasm.InstructionImmediate
					if err := profile.classifier.ClassifyInto(&immediateReader, op, &imm); err != nil {
						return swarSummary{}, err
					}
					memoryIndex, offset = imm.MemIndex, imm.MemOffset
					if uint64(memoryIndex) >= uint64(memoryCount) || imm.MemAlign > maxAlign {
						return swarSummary{}, unsupported("SWAR indexed memarg")
					}
					r = immediateReader
					if laneOp {
						lane = fn.BodyBytes[r.Offset()-1]
					}
				} else {
					align, err := r.U32()
					if err != nil {
						return swarSummary{}, err
					}
					if align > maxAlign {
						return swarSummary{}, unsupported("SWAR memarg alignment/index")
					}
					off, err := r.U32()
					if err != nil {
						return swarSummary{}, err
					}
					offset = uint64(off)
					if laneOp {
						lane, err = r.Byte()
						if err != nil {
							return swarSummary{}, err
						}
					}
				}
				if laneOp && uint32(lane) >= 16>>maxAlign {
					return swarSummary{}, unsupported("SWAR memory lane index")
				}
				address64 := profile.wide(memoryIndex)
				addressClass := swarI32
				if address64 {
					addressClass = swarI64
				}
				store := kind == 11 || (kind >= 88 && kind <= 91)
				arity := 1
				if store || laneOp {
					arity = 2
				}
				operands := [2]swarClass{addressClass, swarV128}
				if err := flow.prepareDead(operands[:arity]...); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < arity || stackClasses[h-arity] != addressClass || ((store || laneOp) && stackClasses[h-1] != swarV128) {
					return swarSummary{}, unsupported("SWAR memory carrier class/underflow")
				}
				if emit != nil {
					if store || laneOp {
						emit.swarLoad(spill(h-1), swarPair{enc.X6, enc.X7})
					}
					emit.Load(5, spill(h-arity), address64)
					if kind == 0 || kind == 11 {
						emit.swarMemoryTypedAt(memoryIndex, offset, store, address64)
					} else if laneOp {
						emit.swarLaneMemoryTypedAt(memoryIndex, offset, uint8(8<<maxAlign), lane, store, address64)
					} else if kind >= 7 && kind <= 10 {
						emit.swarSplatMemoryTypedAt(memoryIndex, offset, uint8(8<<maxAlign), address64)
					} else {
						emit.swarPartialLoadTypedAt(memoryIndex, offset, kind, address64)
					}
					if !store {
						emit.swarStore(spill(h-arity), swarPair{enc.X6, enc.X7})
					}
				}
				if store {
					h -= 2
				} else {
					h -= arity - 1
					stackClasses[h-1] = swarV128
				}
				continue
			}
			if kind == 12 {
				literal, err := r.Bytes(16)
				if err != nil {
					return swarSummary{}, err
				}
				if err := push(swarV128); err != nil {
					return swarSummary{}, err
				}
				if emit != nil {
					emit.a.Constant64(left.low, int64(binary.LittleEndian.Uint64(literal)))
					emit.a.Constant64(left.high, int64(binary.LittleEndian.Uint64(literal[8:])))
					emit.swarStore(spill(h-1), left)
				}
				continue
			}
			if kind == 83 {
				if err := flow.prepareDead(swarV128); err != nil {
					return swarSummary{}, err
				}
				if h == flow.floor() || stackClasses[h-1] != swarV128 {
					return swarSummary{}, unsupported("SWAR any_true carrier class/underflow")
				}
				if emit != nil {
					emit.swarLoad(spill(h-1), left)
					emit.a.Or(left.low, left.low, left.high)
					emit.a.Sltu(left.low, enc.Zero, left.low)
					emit.a.Addi(left.high, enc.Zero, 0)
					emit.swarStore(spill(h-1), left)
				}
				stackClasses[h-1] = swarI32
				continue
			}
			var semantic wasm.InstrKind
			arity := 2
			switch kind {
			case 77:
				semantic, arity = wasm.InstrV128Not, 1
			case 78:
				semantic = wasm.InstrV128And
			case 79:
				semantic = wasm.InstrV128Andnot
			case 80:
				semantic = wasm.InstrV128Or
			case 81:
				semantic = wasm.InstrV128Xor
			case 82:
				semantic, arity = wasm.InstrV128Bitselect, 3
			default:
				return swarSummary{}, unsupported("SWAR opcode lowering is pending")
			}
			if err := flow.prepareRepeatedDead(swarV128, arity); err != nil {
				return swarSummary{}, err
			}
			if h-flow.floor() < arity {
				return swarSummary{}, unsupported("SWAR bit operation underflow")
			}
			for j := h - arity; j < h; j++ {
				if stackClasses[j] != swarV128 {
					return swarSummary{}, unsupported("SWAR bit operation carrier class")
				}
			}
			if emit != nil {
				emit.swarLoad(spill(h-arity), left)
				if arity > 1 {
					emit.swarLoad(spill(h-arity+1), right)
				}
				if arity > 2 {
					emit.swarLoad(spill(h-1), mask)
				}
				emit.swarBits(semantic, left, left, right, mask)
				emit.swarStore(spill(h-arity), left)
			}
			h -= arity - 1
		default:
			if scalar, ok := swarScalarFloatOpcode(op); ok {
				arity := 2
				if scalar.unary {
					arity = 1
				}
				if err := flow.prepareRepeatedDead(scalar.input, arity); err != nil {
					return swarSummary{}, err
				}
				if h-flow.floor() < arity {
					return swarSummary{}, unsupported("SWAR scalar FP underflow")
				}
				for j := h - arity; j < h; j++ {
					if stackClasses[j] != scalar.input {
						return swarSummary{}, unsupported("SWAR scalar FP carrier class")
					}
				}
				usesFP = usesFP || scalar.fp
				usesTraps = usesTraps || scalar.trapping
				if emit != nil {
					emit.Load(5, spill(h-arity), !scalar.input.narrow())
					if !scalar.unary {
						emit.Load(6, spill(h-1), !scalar.input.narrow())
					}
					emit.floatOperation(op)
					if scalar.output.narrow() {
						emit.NormalizeI32(5)
					}
					emit.Store(spill(h-arity), 5, true)
					emit.Store(spill(h-arity)+8, uint8(enc.Zero), true)
				}
				h -= arity - 1
				stackClasses[h-1] = scalar.output
				continue
			}
			operation, wide, unary, resultWide, ok := integerOpcode(op)
			if !ok {
				return swarSummary{}, unsupported("SWAR control/call/scalar lowering is pending")
			}
			arity, class := 2, swarI32
			if unary {
				arity = 1
			}
			if wide {
				class = swarI64
			}
			if err := flow.prepareRepeatedDead(class, arity); err != nil {
				return swarSummary{}, err
			}
			if h-flow.floor() < arity {
				return swarSummary{}, unsupported("SWAR scalar integer underflow")
			}
			for j := h - arity; j < h; j++ {
				if stackClasses[j] != class {
					return swarSummary{}, unsupported("SWAR scalar integer carrier class")
				}
			}
			trapping := integerDivision(operation)
			usesTraps = usesTraps || trapping
			if emit != nil {
				if !trapping {
					emit.applyExpression(operation, wide, unary, resultWide, h-arity, spill, true)
				} else {
					emit.Load(5, spill(h-arity), wide)
					emit.Load(6, spill(h-1), wide)
					emit.emitDivision(operation, wide)
					emit.Store(spill(h-arity), 5, true)
					emit.Store(spill(h-arity)+8, uint8(enc.Zero), true)
				}
			}
			h -= arity - 1
			stackClasses[h-1] = swarI32
			if resultWide {
				stackClasses[h-1] = swarI64
			}
		}
	}
	return swarSummary{}, fmt.Errorf("rv64: missing SWAR function end")
}

func compileSWARPairs(fn *wasm.Func, ft *wasm.CompType, mode emissionMode) ([]byte, FunctionInfo, error) {
	return compileSWARPairsWithMemory(fn, ft, nil, mode)
}

// memory must describe the caller's validated single nonshared memory32 and
// its production JobMemory home. This private entry never admits a module.
func compileSWARPairsWithMemory(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, mode emissionMode) ([]byte, FunctionInfo, error) {
	return compileSWARPairsWithTypes(fn, ft, memory, nil, mode)
}

// types is the caller's immutable frontend-validated, flattened function-type
// directory. Indexed signatures are never guessed from the current function.
func compileSWARPairsWithTypes(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types []*wasm.CompType, mode emissionMode) ([]byte, FunctionInfo, error) {
	code, info, _, err := compileSWARPairsWithCalls(fn, ft, memory, types, nil, mode)
	return code, info, err
}

// functions contains only the current instance's defined functions. Imports,
// cross-instance entries, executable pointers and guessed signatures are absent.
// All entries must be admitted by the module owner before publishing this code.
func compileSWARPairsWithCalls(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithGlobals(fn, ft, memory, types, functions, nil, mode)
}

// globals is the immutable declared type directory for the owner's aliased
// scalar (8-byte) and vector (16-byte) cells behind JobMemory.GlobalsPtr.
// This private helper does not admit global initializers or module state.
func compileSWARPairsWithGlobals(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithData(fn, ft, memory, types, functions, globals, 0, mode)
}

// dataCount names the immutable directory shape of owned passive descriptors.
func compileSWARPairsWithData(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithTable(fn, ft, memory, types, functions, globals, dataCount, nil, mode)
}

// table is an immutable declaration for a trusted live owned table and canonical
// function descriptors. References remain internal local/control values; public
// signatures, globals, table instantiation and indirect calls remain gated.
func compileSWARPairsWithTable(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithIndirectKeys(fn, ft, memory, types, functions, globals, dataCount, table, nil, mode)
}

// typeKeys must be the immutable checked identities for the exact flattened
// frontend type directory. Neither hashes nor signature provenance are guessed.
func compileSWARPairsWithIndirectKeys(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithElements(fn, ft, memory, types, functions, globals, dataCount, table, typeKeys, 0, mode)
}

// elementCount names immutable original indices of a trusted live owned16-byte
// descriptor directory; payloads are complete same-instance canonical32B rows.
func compileSWARPairsWithElements(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount int, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return compileSWARPairsWithImports(fn, ft, memory, types, functions, globals, dataCount, table, typeKeys, elementCount, 0, mode)
}

// Like the other private helpers, this requires an already validated immutable
// module profile and live owner-provided dispatch/context directories. It does
// not admit imports in either private module pilot or the public SIMD pipeline.
func compileSWARPairsWithImports(fn *wasm.Func, ft *wasm.CompType, memory *wasm.MemType, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	var memories []wasm.MemType
	if memory != nil {
		memories = []wasm.MemType{*memory}
	}
	return compileSWARPairsWithMemories(fn, ft, memories, false, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, mode)
}
func compileSWARPairsWithMemories(fn *wasm.Func, ft *wasm.CompType, memories []wasm.MemType, indexedMemories bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	var scratch functionEmissionScratch
	return emitSWARPairs(fn, ft, memories, indexedMemories, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, mode, nil, &scratch)
}

func emitSWARPairs(fn *wasm.Func, ft *wasm.CompType, memories []wasm.MemType, indexedMemories bool, types, functions []*wasm.CompType, globals []wasm.GlobalType, dataCount int, table *wasm.TableType, typeKeys []uint64, elementCount, importedFunctions int, mode emissionMode, admitted *swarPlan, scratch *functionEmissionScratch) ([]byte, FunctionInfo, []directCall, error) {
	if mode.referenceFunctions && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("private reference functions require production frame ABI")
	}
	if mode.localTailCalls && (!mode.production || !mode.interruptible) {
		return nil, FunctionInfo{}, nil, unsupported("SWAR local tails require cooperative production")
	}
	if len(memories) > MaxProductionMemories || !indexedMemories && len(memories) > 1 || indexedMemories && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR indexed memory profile")
	}

	if importedFunctions != 0 && (!mode.production || !mode.interruptible) {
		return nil, FunctionInfo{}, nil, unsupported("SWAR host calls require production interruption/park bridge")
	}
	if table != nil && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR owned table requires production owner")
	}
	if dataCount != 0 && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR passive data requires production owner")
	}
	if len(globals) != 0 && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR globals require production owner")
	}
	if len(functions) != 0 && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR direct calls require production bridge")
	}
	for _, memory := range memories {
		if !mode.production {
			return nil, FunctionInfo{}, nil, unsupported("SWAR production memory32 resource")
		}
		if err := admitMemoryType(memory, true, indexedMemories); err != nil {
			return nil, FunctionInfo{}, nil, err
		}
	}
	profile := makeMemoryProfile(memories, indexedMemories)
	rootedDirectory := mode.rootedTypeDirectory()
	var summary swarSummary
	var err error
	if admitted != nil && !mode.customInstructions.hasCustom() {
		summary.swarPlan = *admitted
	} else {
		summary, err = walkSWARPairsWithAdmittedDirectories(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, mode.foreignTableCalls, mode.borrowedTable, mode.localTailCalls, mode.localMutableReferences, mode.importTailCalls, mode.dynamicTailCalls, mode.referenceCalls, mode.referenceFunctions, mode.parkedMutableReferenceGlobals, mode.gcRootedScalar, rootedDirectory, mode.exceptionModule, mode.customInstructions, mode.tableModuleSource, mode.ownedExceptionReferences, nil, mode.swarDirectoriesAdmitted, mode.swarPublicData, mode.primitiveTailTypes)
		if err != nil {
			return nil, FunctionInfo{}, nil, err
		}
	}
	if summary.usesFP && !mode.production {
		// The isolated integer bridge does not preserve accrued FP flags/FCSR.
		return nil, FunctionInfo{}, nil, unsupported("SWAR FP requires production FCSR bridge")
	}
	if summary.usesLoops && (!mode.production || !mode.interruptible) {
		return nil, FunctionInfo{}, nil, unsupported("SWAR loops require production interruption bridge")
	}
	if summary.usesTraps && !mode.production {
		return nil, FunctionInfo{}, nil, unsupported("SWAR traps require production trap bridge")
	}
	f := scratch.startFunction(summary.locals*2, mode)
	if mode.customInstructions.hasCustom() {
		f.customSpillOffsets = append([]int32(nil), summary.spillOffsets[:summary.peak+1]...)
	}
	if len(functions) != 0 {
		f.header = callFrameHeader
	}
	ehSlots := 0
	if buildfeatures.ExceptionHandling != 0 {
		f.exception, err = newExceptionFrame(mode.exceptionModule, fn, f.LocalOffset(summary.locals*2))
		if err != nil {
			return nil, FunctionInfo{}, nil, err
		}
		if f.exception != nil {
			ehSlots = f.exception.slots()
			f.spillPrefix = int32(ehSlots * 8)
		}
	}
	if err := f.prepareCollectorOperands(fn, true); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	frame, err := checkedFrameBytes(f.frameHeader(), summary.locals*2, summary.spillSlots()+ehSlots)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	f.frameBytes = frame
	if err := f.initializeGCFrameRoots(summary.locals, 2, summary.allocations); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	if buildfeatures.ExceptionHandling != 0 {
		f.initializeExceptionRoots()
	}
	actual, err := walkSWARPairsWithAdmittedDirectories(fn, ft, profile, types, functions, globals, dataCount, table, typeKeys, elementCount, importedFunctions, mode.foreignTableCalls, mode.borrowedTable, mode.localTailCalls, mode.localMutableReferences, mode.importTailCalls, mode.dynamicTailCalls, mode.referenceCalls, mode.referenceFunctions, mode.parkedMutableReferenceGlobals, mode.gcRootedScalar, rootedDirectory, mode.exceptionModule, mode.customInstructions, mode.tableModuleSource, mode.ownedExceptionReferences, f, mode.swarDirectoriesAdmitted, mode.swarPublicData, mode.primitiveTailTypes)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	if actual != summary {
		return nil, FunctionInfo{}, nil, fmt.Errorf("rv64: SWAR admission changed")
	}
	if err := f.finishSWARGCFrameRoots(summary.allocations); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	f.profileUnknown()
	if len(f.traps) != 0 {
		end := f.Jump()
		for _, tr := range f.traps {
			if err := f.Patch(tr.site, f.Position()); err != nil {
				return nil, FunctionInfo{}, nil, err
			}
			f.profileCold(tr.sourcePC)
			f.emitProductionTrap(productionTrapCode(tr.code), tr.sourcePC)
		}
		if err := f.Patch(end, f.Position()); err != nil {
			return nil, FunctionInfo{}, nil, err
		}
	}
	if f.err != nil {
		return nil, FunctionInfo{}, nil, f.err
	}
	if f.a.Err() != nil {
		return nil, FunctionInfo{}, nil, f.a.Err()
	}
	if err := f.finishProfileBody(); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	widths := make([]bool, summary.locals*2)
	for i := range widths {
		widths[i] = true
	}
	params, results := swarSignatureSlots(ft.Params), swarSignatureSlots(ft.Results)
	info := FunctionInfo{Params: params, Results: results, SpillSlots: summary.spillSlots(), FrameHeaderBytes: f.frameHeader(), DirectCalls: len(f.calls), Fallback: true, mode: mode}
	code, info, err := frameOwnedFunction(f.a.B, widths, params, summary.spillSlots()+ehSlots, true, -1, info, f.calls)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	if info.FrameBytes != f.frameBytes {
		return nil, FunctionInfo{}, nil, fmt.Errorf("rv64: SWAR tail frame layout changed")
	}
	if len(code) > summary.codeBound {
		return nil, FunctionInfo{}, nil, fmt.Errorf("rv64: SWAR code exceeded its admitted bound")
	}
	return code, info, f.calls, nil
}

func swarCarrierType(typ wasm.ValType) bool {
	return swarClassOf(typ) != swarInvalid
}
func swarSignatureSlots(types []wasm.ValType) int {
	slots := len(types)
	for _, typ := range types {
		if wasm.EqualValType(typ, wasm.V128) {
			slots++
		}
	}
	return slots
}
