// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"fmt"
	"slices"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

type swarModuleImage struct {
	profileModuleState
	code                          []byte
	functions                     []FunctionInfo
	globals                       []swarGlobalInitializer
	data                          [][]byte
	activeData                    []swarActiveData
	memory                        *wasm.MemType
	table                         *wasm.TableType
	elements                      []swarElement
	publicInitializers            bool // shared runtime owns global and data initialization
	publicTables                  bool // shared runtime owns initializer metadata; private owner must not bind this image
	functionKeys                  []uint64
	hosts                         []swarHostSignature
	hostCode                      []byte
	hostEntries                   []int
	finalizedReferenceImportTails []tailImportPlan
	referenceImportTailsFinalized bool
}

type swarModulePolicy uint8

const (
	swarModulePlain swarModulePolicy = iota
	swarModuleTables
	swarModuleHosts
)

// This lowering image owns a bounded source snapshot and admits every
// function before allocating code. The production adapter additionally applies
// shared compiler options; public admission and instance setup are separate. Only defined functions, their exports, inert metadata
// bounded ordinary wasm32 memories, numeric globals and active/passive data are supported.
// Private images retain literal state for the idle execution owners; the public
// runtime owns its initializer metadata and resolves imported-global reads.
// The execution owner must provide matching call arenas and JobMemory layout.
func compileSWARModule(data []byte, mode emissionMode) (*swarModuleImage, error) {
	return compileSWARModulePolicy(data, mode, swarModulePlain)
}

// This explicit private policy additionally owns one bounded table and legacy
// elements. It does not change the default pilot or public feature admission.
func compileSWARTableModule(data []byte, mode emissionMode) (*swarModuleImage, error) {
	return compileSWARModulePolicy(data, mode, swarModuleTables)
}

// This separate private policy permits numeric/vector function imports, with defined
// mixed functions and owned synchronous dispatch. Tables stay closed; public reexports use owned native bridges.
func compileSWARHostModule(data []byte, mode emissionMode) (*swarModuleImage, error) {
	return compileSWARModulePolicy(data, mode, swarModuleHosts)
}

func compileSWARModulePolicy(data []byte, mode emissionMode, policy swarModulePolicy) (*swarModuleImage, error) {
	if mode.referenceFunctions || !mode.production || len(data) > MaxModuleBytes || policy > swarModuleHosts {
		return nil, unsupported("SWAR module production/source bound")
	}
	owned := append([]byte(nil), data...)
	if err := admitSWARWirePolicy(owned, policy); err != nil {
		return nil, err
	}
	decoded, err := wasm.DecodeModuleByteBackedWithLimits(owned, wasm.ValidationFeatures{}, wasm.DecodeLimits{MaxTypes: MaxTypeDeclarations, MaxMetadataBytes: 16 << 20})
	if err != nil {
		return nil, err
	}
	return compileSWARDecodedModule(decoded.Module, mode, policy)
}

// Private decoded-module adapter for the compiler pipeline prerequisite. The
// caller owns immutable source while this call validates and lowers it; every
// retained image/state payload is copied. Wire provenance still requires the
// separate binary admission above (empty sections cannot be recovered here).
// Public integration must additionally enforce source, artifact and CPU admission.
func compileSWARDecodedModule(m *wasm.Module, mode emissionMode, policy swarModulePolicy) (*swarModuleImage, error) {
	return compileSWARDecodedModuleProfile(m, mode, policy, swarStateProfile{})
}

type swarStateProfile struct {
	validation           *wasm.ValidatedModuleAnalysis
	codeStaging          *coreruntime.CodeBuffer
	moduleByteLimit      int
	maxFunctionLocals    uint32
	publicInitializers   bool
	publicStarts         bool
	exports              bool
	importedMemory       bool
	indexedMemories      bool
	importedGlobals      bool
	importedTable        bool
	functionTableImports bool // public retained controls only; private pilots stay separate
	gcFrameRoots         *shared.GCModuleFrameRootPlan
	integerState         *moduleState
	integerFunctions     []bool
}

// Production integrates qualified state with current public lifecycles.
// Private pilots retain their original import/export policy.
func compileSWARDecodedModuleProfile(m *wasm.Module, mode emissionMode, policy swarModulePolicy, state swarStateProfile) (*swarModuleImage, error) {
	codeLimit := MaxCodeBytes
	if state.publicStarts {
		codeLimit = MaxPublicCodeBytes
	}
	if mode.dynamicTailCalls && (!mode.importTailCalls || !mode.invocationContext || !mode.foreignTableCalls) {
		return nil, unsupported("private SWAR dynamic tails require invocation/foreign factory contract")
	}
	if mode.importTailCalls && (!mode.localTailCalls || mode.tailPlans == nil || len(*mode.tailPlans) != 0 || mode.tailSiteBase > tailRAMaxSites) {
		return nil, unsupported("private SWAR imported-tail plan contract")
	}
	if mode.localTailCalls && (!mode.production || !mode.interruptible) {
		return nil, unsupported("SWAR local tails require cooperative production")
	}
	if m == nil || !mode.production || policy > swarModuleHosts {
		return nil, unsupported("SWAR decoded module production/policy")
	}
	if len(state.integerFunctions) != 0 && len(state.integerFunctions) != len(m.Code) {
		return nil, unsupported("hybrid integer function directory")
	}
	if mode.referenceFunctions && mode.exceptionModule == nil {
		if !mode.interruptible || !mode.foreignTableCalls || !mode.invocationContext || !state.publicStarts || !state.exports || mode.dynamicTailCalls && (!mode.localTailCalls || !mode.importTailCalls) {
			return nil, unsupported("closed reference SWAR module requires private cooperative production")
		}
		if err := admitProductionReferenceFunctionModule(m, true); err != nil {
			return nil, err
		}
	}
	budgetModule := m
	if mode.exceptionModule != nil {
		budgetModule = exceptionAdmissionProjection(m)
	}
	if err := admitSWARDecodedBudgetReferencesLimit(pluginBudgetModule(budgetModule, mode.customInstructions), state.publicStarts, state.publicStarts, mode.referenceCalls, mode.gcRootedScalar, state.moduleByteLimit); err != nil {
		return nil, err
	}
	if state.publicStarts {
		if err := admitProductionStart(m); err != nil {
			return nil, err
		}
	}
	if m.UsesCompactImports && !state.publicStarts {
		return nil, unsupported("compact imports require public production")
	}
	tables, hosts := policy == swarModuleTables, policy == swarModuleHosts
	hosts = hosts || tables && state.functionTableImports && state.publicStarts && state.exports && mode.interruptible && mode.foreignTableCalls
	mode.borrowedTable = state.importedTable && mode.foreignTableCalls && mode.interruptible && m.ImportedTableCount() != 0
	var err error
	localLimit := uint32(maxSWARLocals)
	if state.publicStarts {
		localLimit = state.maxFunctionLocals
		if localLimit == 0 {
			localLimit = wasm.DefaultMaxFunctionLocals
		}
		for index := range m.Code {
			typ, ok := m.LocalFuncType(index)
			if !ok {
				return nil, unsupported("SWAR function signature")
			}
			count := uint64(len(typ.Params))
			for _, run := range m.Code[index].Locals.Runs {
				count += uint64(run.Count)
			}
			if count > uint64((MaxFrameBytes-callFrameHeader)/16) {
				return nil, unsupported("SWAR local frame exceeds stack-fence headroom")
			}
		}
	}
	validationFeatures := wasm.ValidationFeatures{CompactImports: state.publicStarts, ExtendedConstGlobals: state.publicInitializers, MultiMemory: state.indexedMemories, GCConstExpr: mode.gcRootedScalar}
	validationLimits := wasm.ValidationLimits{MaxFunctionLocals: localLimit}
	if !state.validation.ValidatedWithConfig(m, validationFeatures, validationLimits) {
		if err := wasm.ValidateModuleWithConfig(m, validationFeatures, 1, validationLimits); err != nil {
			return nil, err
		}
	}
	tableLimit := 1
	if state.publicStarts && state.exports {
		tableLimit = MaxModuleTables
	}
	if len(m.Code) == 0 && (!state.publicStarts || !state.exports) || len(m.Code) > MaxModuleFunctions && !state.publicStarts || len(m.FuncTypes) != len(m.Code) || len(m.Types) > MaxTypeDeclarations && !state.publicStarts || len(m.Imports) > productionImportLimit(state.publicStarts) || len(m.Tables) > tableLimit || len(m.Globals) > productionGlobalLimit(state.publicStarts) || len(m.Tags) != 0 && mode.exceptionModule == nil || len(m.StringRefs) != 0 || m.Start != nil && !state.publicStarts || len(m.Elements) > productionElementSegmentLimit(state.publicStarts) || len(m.Data) > 256 && !state.publicStarts || !state.publicStarts && m.BranchHints != nil || len(m.Memories) > MaxProductionMemories {
		return nil, unsupported("SWAR module state/features/function bound")
	}
	imported, memoryImports, globalImports := 0, 0, 0
	for _, im := range m.Imports {
		switch im.Type.Kind {
		case wasm.ExternTag:
			if mode.exceptionModule == nil {
				return nil, unsupported("SWAR tag source proof")
			}
		case wasm.ExternFunc:
			if !hosts {
				return nil, unsupported("SWAR module import policy")
			}
			imported++
		case wasm.ExternTable:
			if !tables || !state.importedTable || !mode.interruptible || !mode.foreignTableCalls {
				return nil, unsupported("SWAR imported table requires the retained public table ABI")
			}
		case wasm.ExternMem:
			if !state.importedMemory {
				return nil, unsupported("SWAR module scalar function imports only")
			}
			memoryImports++
		case wasm.ExternGlobal:
			reference := state.exports && state.publicInitializers && (state.importedTable && mode.foreignTableCalls || admitStateOnlyMutableFunctionGlobalImport(m) || admitMutableFunctionGlobalGet(m) || admitMutableFunctionGlobalClear(m) || admitMutableFunctionGlobalSetSelf(m) || admitMutableFunctionGlobalCopy(m) || admitMutableFunctionGlobalMove(m) || admitMutableFunctionGlobalBidirectionalCopy(m) || admitMutableFunctionGlobalLocalCopy(m) || admitMutableFunctionGlobalLocalPublish(m) || admitMutableFunctionGlobalLocalTransfer(m)) && admitImportedFunctionGlobal(m, im.Type.GlobalType())
			reference = reference || mode.gcRootedScalar && wasm.ExternReferenceType(im.Type.GlobalType().Type) || mode.ownedExceptionReferences && exceptionReferenceType(im.Type.GlobalType().Type)
			if !state.importedGlobals || swarClassOf(im.Type.GlobalType().Type) == swarInvalid && !reference {
				return nil, unsupported("SWAR numeric global import profile")
			}
			globalImports++
		default:
			return nil, unsupported("SWAR module scalar function imports only")
		}
	}
	// Only the public retained profile combines function imports and tables.
	// Function indices count only function imports, never state imports.
	maxMemories := 1
	if state.indexedMemories {
		maxMemories = MaxProductionMemories
	}
	if memoryImports+len(m.Memories) > maxMemories {
		return nil, unsupported("SWAR imported memory profile")
	}
	if imported+len(m.Code) == 0 && !state.publicStarts || imported > MaxFunctionImports || imported+len(m.Code) > MaxModuleFunctions && !state.publicStarts || imported != 0 && !mode.interruptible {
		return nil, unsupported("SWAR module aggregate functions/host bridge")
	}
	if !tables && (len(m.Tables) != 0 || len(m.Elements) != 0 && !mode.gcRootedScalar) {
		return nil, unsupported("SWAR default table/element policy")
	}
	var table *wasm.TableType
	var elements []swarElement
	var typeKeys, functionKeys []uint64
	if tables {
		ownedTable, err := admitTableProfile(budgetModule, true, state.importedTable && mode.interruptible && mode.foreignTableCalls)
		if err != nil {
			return nil, err
		}
		if ownedTable {
			resolved, _ := m.TableType(0)
			table = &resolved
			if !mode.foreignTableCalls {
				if err := swarOwnedTableType(table); err != nil {
					return nil, err
				}
			}
			if !mode.foreignTableCalls {
				elements, err = swarModuleElements(m.Elements)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	for _, custom := range m.Customs {
		// Metadata bytes and structured branch hints were bounded and validated
		// before this pass. Private profiles retain their narrow allowlist.
		if !state.publicStarts && custom.Name != "name" && custom.Name != "producers" {
			return nil, unsupported("SWAR custom section " + custom.Name)
		}
	}
	publicReferenceCarriers := mode.referenceFunctions && admitMutableFunctionGlobalLocalCall(m) && publicReferenceVectorCarrierTarget(&m.Types[0].SubTypes[0].Comp)
	var rootedDirectory internalReferenceTypeDirectory
	if mode.gcRootedScalar {
		var ok bool
		rootedDirectory, ok = newInternalReferenceTypeDirectory(m.Types)
		if !ok {
			return nil, unsupported("SWAR rooted type directory")
		}
		mode.gcRootedDirectory = &rootedDirectory
	}
	sourceDirectory, err := newSourceFunctionTypeDirectory(m)
	if err != nil {
		return nil, err
	}
	primitiveDeclarations := state.publicStarts && admitPublicPrimitiveReferenceModule(m, true)
	if primitiveDeclarations || mode.gcRootedScalar {
		mode.primitiveTailTypes = &sourceDirectory
	}
	referenceTypes := internalReferenceTypes{sourceDirectory: sourceDirectory, exception: mode.exceptionModule != nil, publicReferences: mode.referenceFunctions, decoded: m.Types, rootedDirectory: rootedDirectory, decodedSWAR: true, publicReferenceCarriers: publicReferenceCarriers, gcRootedScalar: mode.gcRootedScalar}
	flatCount := 0
	for _, group := range m.Types {
		flatCount += len(group.SubTypes)
	}
	types := make([]*wasm.CompType, flatCount)
	flatIndex := uint32(0)
	for _, rec := range m.Types {
		if len(rec.SubTypes) != 1 && !state.publicStarts {
			return nil, unsupported("SWAR recursive type group")
		}
		for subtypeIndex := range rec.SubTypes {
			sub := &rec.SubTypes[subtypeIndex]
			index := flatIndex
			flatIndex++
			if (mode.gcRootedScalar || primitiveDeclarations) && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray) {
				continue
			}
			if (!state.publicStarts && (!sub.Final || sub.HasPrefix || len(sub.Supers) != 0)) || sub.Metadata.Describes.Present() || sub.Metadata.Descriptor.Present() {
				return nil, unsupported("SWAR type metadata")
			}
			signature, callable := sourceDirectory.function(index)
			if !callable {
				return nil, unsupported("SWAR function type directory")
			}
			if err := admitSWARControlSignature(signature, referenceTypes, state.publicStarts, mode.referenceCalls); err != nil && !mode.customInstructions.physicalSignature(signature) {
				return nil, err
			}
			types[index] = signature
		}
	}
	for _, ex := range m.Exports {
		if state.exports && tables && table != nil && ex.Index.Kind == wasm.ExternTable && uint64(ex.Index.Index) < uint64(m.TableCount()) {
			continue
		}
		if state.exports && ex.Index.Kind == wasm.ExternGlobal && uint64(ex.Index.Index) < uint64(globalImports+len(m.Globals)) {
			typ, _ := m.GlobalTypeByIndex(ex.Index.Index)
			if wasm.EqualValType(typ.Type, wasm.FuncRef) {
				if err := admitReferenceGlobalExport(m, ex.Index.Index); err != nil {
					return nil, err
				}
			}
			continue
		}
		if state.exports && ex.Index.Kind == wasm.ExternMem && uint64(ex.Index.Index) < uint64(memoryImports+len(m.Memories)) {
			continue
		}
		if ex.Index.Kind == wasm.ExternTag && mode.exceptionModule != nil {
			continue
		}
		if ex.Index.Kind != wasm.ExternFunc || (uint64(ex.Index.Index) < uint64(imported) && !state.exports) || uint64(ex.Index.Index) >= uint64(imported+len(m.Code)) {
			return nil, unsupported("SWAR module export shape")
		}
	}
	memories := make([]wasm.MemType, memoryImports+len(m.Memories))
	for i := range memories {
		resolved, ok := m.MemoryType(uint32(i))
		if !ok {
			return nil, unsupported("SWAR memory index")
		}
		if err := admitMemoryType(resolved, true, state.indexedMemories); err != nil {
			return nil, err
		}
		memories[i] = resolved
	}
	memoryProfile := makeMemoryProfile(memories, state.indexedMemories)
	var memory *wasm.MemType
	if len(memories) != 0 {
		memory = &memories[0]
	}
	var dataSegments [][]byte
	var activeData []swarActiveData
	var globals []swarGlobalInitializer
	if state.publicInitializers {
		if err := admitSWARPublicInitializersWithMemories(budgetModule, memories, mode.gcRootedScalar); err != nil {
			return nil, err
		}
	} else {
		var err error
		dataSegments, activeData, err = swarModuleData(m.Data, memory)
		if err != nil {
			return nil, err
		}
		globals, err = swarLiteralGlobals(m.Globals)
		if err != nil {
			return nil, err
		}
	}
	mode.localMutableReferences, err = admitLocalMutableFunctionGlobals(m)
	if err != nil {
		return nil, err
	}
	mode.localMutableReferences = mode.localMutableReferences || mode.ownedExceptionReferences || admitMutableFunctionGlobalGet(m) || admitMutableFunctionGlobalClear(m) || admitMutableFunctionGlobalSetSelf(m) || admitMutableFunctionGlobalCopy(m) || admitMutableFunctionGlobalMove(m) || admitMutableFunctionGlobalBidirectionalCopy(m) || admitMutableFunctionGlobalLocalCopy(m) || admitMutableFunctionGlobalLocalPublish(m) || admitMutableFunctionGlobalLocalTransfer(m) || admitMutableFunctionGlobalLocalExport(m) || admitMutableFunctionGlobalLocalObserve(m) || admitMutableFunctionGlobalLocalCall(m)
	mode.parkedMutableReferenceGlobals = admitMutableFunctionGlobalLocalCall(m)
	if mode.localMutableReferences && !(state.publicInitializers && state.exports && mode.foreignTableCalls && mode.interruptible) {
		return nil, unsupported("mutable reference globals require the retained cooperative public profile")
	}
	globalTypes := make([]wasm.GlobalType, globalImports+len(m.Globals))
	for i := range globalTypes {
		globalTypes[i], _ = m.GlobalTypeByIndex(uint32(i))
	}
	functions := make([]*wasm.CompType, imported+len(m.Code))
	hostSignatures := make([]swarHostSignature, imported)
	functionImport := 0
	for entry, im := range m.Imports {
		if im.Type.Kind != wasm.ExternFunc {
			continue
		}
		ft, ok := m.ImportFuncType(entry)
		if state.publicStarts {
			index, found := m.FuncTypeIndex(uint32(functionImport))
			ft, ok = sourceDirectory.function(index.Index)
			ok = ok && found
		}
		plugin := false
		if mode.customInstructions != nil {
			_, plugin = mode.customInstructions.instructions[uint32(functionImport)]
		}
		referenceImport := (mode.gcRootedScalar || primitiveDeclarations) && admitSWARControlSignature(ft, referenceTypes, true, mode.referenceCalls) == nil
		if !ok || swarImportSignature(ft) != nil && !plugin && !referenceImport {
			return nil, unsupported("SWAR module imported carrier signature")
		}
		functions[functionImport] = ft
		hostSignatures[functionImport] = swarHostSignature{custom: plugin, rooted: mode.gcRootedScalar, primitive: primitiveDeclarations && referenceImport, params: append([]wasm.ValType(nil), ft.Params...), results: append([]wasm.ValType(nil), ft.Results...)}
		functionImport++
	}
	for i := range m.Code {
		ft, ok := m.LocalFuncType(i)
		if state.publicStarts && i < len(m.FuncTypes) {
			ft, ok = sourceDirectory.function(m.FuncTypes[i].Index)
		}
		if !ok {
			return nil, unsupported("SWAR module function binding")
		}
		if mode.referenceFunctions || mode.gcRootedScalar || mode.exceptionModule != nil {
			if err := admitSWARControlSignature(ft, internalReferenceTypes{sourceDirectory: sourceDirectory, exception: mode.exceptionModule != nil, publicReferences: mode.referenceFunctions, swar: types, rootedDirectory: rootedDirectory, gcRootedScalar: mode.gcRootedScalar, publicReferenceCarriers: publicReferenceCarriers}, true, mode.referenceCalls); err != nil {
				return nil, err
			}
		} else if err := swarCallSignature(ft); err != nil {
			return nil, unsupported("SWAR module function type")
		}
		functions[imported+i] = ft
	}
	if table != nil || mode.gcRootedScalar {
		typeKeys = make([]uint64, len(types))
		for i := range typeKeys {
			if primitiveDeclarations && types[i] == nil {
				continue
			}
			if mode.gcRootedScalar {
				sub, _, _, ok := rootedDirectory.lookup(uint32(i))
				if !ok {
					return nil, unsupported("SWAR rooted table type directory")
				}
				if sub.Comp.Kind != wasm.CompFunc {
					continue
				}
			}
			key, ok := m.StructuralTypeKeyChecked(uint32(i))
			if !ok {
				return nil, unsupported("SWAR checked table type identity")
			}
			typeKeys[i] = key
		}
	}
	if table != nil {
		functionKeys = make([]uint64, len(functions))
		for i, ft := range functions {
			// Preserve every physical ordinal. Private signatures have no callable
			// descriptor row and never enter the numeric-only key constructor.
			if mode.referenceFunctions && swarCallSignature(ft) != nil {
				continue
			}
			functionKeys[i] = wasm.StructuralFuncTypeKey(ft)
		}
	}
	if mode.invocationContext {
		for _, signature := range functions {
			if signature == nil {
				continue
			}
			mode.moduleArgumentSlots = max(mode.moduleArgumentSlots, uint16(swarSignatureSlots(signature.Params)))
			mode.moduleResultSlots = max(mode.moduleResultSlots, uint16(swarSignatureSlots(signature.Results)))
		}
	}
	integerCount := 0
	for _, selected := range state.integerFunctions {
		if selected {
			integerCount++
		}
	}
	integerPlans := make([]integerSummary, 0, integerCount)
	var vectorPlans []swarPlan
	// Plugin functions retain variable-width spill offsets in worker scratch.
	// Ordinary functions need only their compact admission summary.
	if !mode.customInstructions.hasCustom() {
		vectorPlans = make([]swarPlan, 0, len(m.Code)-integerCount)
	}
	mode.swarPublicData = state.publicStarts && state.publicInitializers
	bound := 0
	importTailCount := 0
	for i := range m.Code {
		if len(state.integerFunctions) != 0 && state.integerFunctions[i] {
			if state.integerState == nil {
				return nil, unsupported("hybrid integer module state")
			}
			summary, err := walkInteger(&m.Code[i], functions[imported+i], state.integerState, nil)
			if err != nil {
				return nil, fmt.Errorf("rv64: hybrid integer function %d: %w", i, err)
			}
			integerPlans = append(integerPlans, summary)
			state.integerState.referenceDirectoryAdmitted = true
			continue
		}
		summary, err := walkSWARPairsWithAdmittedDirectories(&m.Code[i], functions[imported+i], memoryProfile, types, functions, globalTypes, len(m.Data), table, typeKeys, len(m.Elements), imported, mode.foreignTableCalls, mode.borrowedTable, mode.localTailCalls, mode.localMutableReferences, mode.importTailCalls, mode.dynamicTailCalls, mode.referenceCalls, mode.referenceFunctions, mode.parkedMutableReferenceGlobals, mode.gcRootedScalar, rootedDirectory, mode.exceptionModule, mode.customInstructions, mode.tableModuleSource, mode.ownedExceptionReferences, nil, mode.swarDirectoriesAdmitted, mode.swarPublicData, mode.primitiveTailTypes)
		if err != nil {
			return nil, fmt.Errorf("rv64: SWAR function %d: %w", i, err)
		}
		mode.swarDirectoriesAdmitted = true
		if vectorPlans != nil {
			vectorPlans = append(vectorPlans, summary.swarPlan)
		}
		importTailCount += summary.importTails
		if mode.importTailCalls && importTailCount > tailRAMaxSites-int(mode.tailSiteBase) {
			return nil, unsupported("private SWAR imported-tail module site bound")
		}
		if summary.usesLoops && !mode.interruptible {
			return nil, unsupported("SWAR module loops require interruption bridge")
		}
		if summary.codeBound > codeLimit-bound-15 {
			return nil, unsupported("SWAR module aggregate code bound")
		}
		bound += summary.codeBound + 15
	}
	// Host signatures remain bounded independently of the public module size.
	// Keep the private thunk generator's budget and apply the final module
	// quota after layout; large local directories do not enlarge host code.
	hostCode, hostEntries, err := swarHostThunks(hostSignatures, min(MaxCodeBytes, codeLimit-bound))
	if err != nil {
		return nil, err
	}
	image := &swarModuleImage{profileModuleState: mode.moduleProfile(), publicInitializers: state.publicInitializers, functions: make([]FunctionInfo, len(m.Code)), globals: globals, data: dataSegments, activeData: activeData, elements: elements, functionKeys: functionKeys, hosts: hostSignatures, hostCode: hostCode, hostEntries: hostEntries}
	if memory != nil {
		ownedMemory := *memory
		image.memory = &ownedMemory
	}
	if table != nil {
		ownedTable := *table
		image.table = &ownedTable
		image.publicTables = mode.foreignTableCalls
	}
	var calls []directCall
	var emissionScratch functionEmissionScratch
	for i := range m.Code {
		functionMode := mode
		functionMode.profileMode = mode.newFunctionProfile(&m.Code[i], uint32(imported+i))
		functionMode.functionIndex = uint32(imported + i)
		functionMode.entryPC = uint32(m.Code[i].LocalDeclBytes)
		if state.gcFrameRoots != nil {
			functionMode.gcFrameRoots = state.gcFrameRoots.Function(i)
		}
		padding := (-len(image.code)) & 15
		entry := len(image.code) + padding
		remaining := codeLimit - len(image.hostCode) - entry
		if state.codeStaging != nil {
			if err := emissionScratch.borrowFunctionCode(state.codeStaging, padding, len(m.Code[i].BodyBytes), remaining, functionMode.customInstructions != nil); err != nil {
				return nil, err
			}
		}
		var code []byte
		var info FunctionInfo
		var relocations []directCall
		if len(state.integerFunctions) != 0 && state.integerFunctions[i] {
			code, info, relocations, err = emitIntegerFunction(&m.Code[i], functions[imported+i], state.integerState, integerPlans[0], functionMode, &emissionScratch)
			integerPlans = integerPlans[1:]
		} else {
			var plan *swarPlan
			if len(vectorPlans) != 0 {
				plan = &vectorPlans[0]
				vectorPlans = vectorPlans[1:]
			}
			code, info, relocations, err = emitSWARPairs(&m.Code[i], functions[imported+i], memories, state.indexedMemories, types, functions, globalTypes, len(m.Data), table, typeKeys, len(m.Elements), imported, functionMode, plan, &emissionScratch)
		}
		if err != nil {
			return nil, fmt.Errorf("rv64: SWAR function %d: %w", i, err)
		}
		if len(code) > remaining {
			return nil, unsupported("SWAR module image bound")
		}
		info.Entry, info.CodeBytes = entry, len(code)
		if err := image.retainProfile(&info); err != nil {
			return nil, err
		}
		image.functions[i] = info
		for j := range relocations {
			relocations[j].site += info.Entry
		}
		calls = append(calls, relocations...)
		if state.codeStaging != nil {
			image.code, err = emissionScratch.commitFunctionCode(state.codeStaging, image.code, code, padding)
			if err != nil {
				return nil, err
			}
		} else {
			image.code = append(append(image.code, moduleCodePadding[:padding]...), code...)
			emissionScratch.code = retainFunctionCodeScratch(emissionScratch.code, code)
		}
	}
	// SWAR functions normally relocate only to other functions. The exact
	// mutable-reference profiles additionally use the same parked host bridge as
	// scalar lowering. Keep those thunks in the guest image so every transfer is
	// still image-relative and becomes callable only with the rest of the image.
	type swarHelperBridge struct {
		helper    uint32
		slots     int
		safepoint uint32
	}
	helperEntries := make(map[swarHelperBridge]int, 12)
	bridges := []swarHelperBridge{{helper: gcExternGlobalSet, slots: 2}, {helper: gcStructAllocDefault, slots: 1}, {helper: gcStructAllocOne, slots: 2}, {helper: gcStructAllocOne, slots: 4}, {helper: gcStructGet, slots: 3}, {helper: gcStructSet, slots: 4}, {helper: gcStructGetS, slots: 3}, {helper: gcStructGetU, slots: 3}, {helper: gcStructRefTest, slots: 4}, {helper: gcFunctionSubtypeTest, slots: 3}, {helper: gcStructRefCast, slots: 4}, {helper: gcStructTableSet, slots: 3}, {helper: gcAnyConvertExtern, slots: 1}, {helper: gcExternConvertAny, slots: 1}, {helper: gcArrayAllocDefault, slots: 2}, {helper: gcArrayAllocFixed, slots: 4}, {helper: gcArrayAllocFixed, slots: 5}, {helper: gcArrayAllocUniform, slots: 3}, {helper: gcArrayAllocData, slots: 4}, {helper: gcArrayAllocElem, slots: 4}, {helper: gcArrayDropElem, slots: 1}, {helper: gcArrayFill, slots: 5}, {helper: gcArrayCopy, slots: 7}, {helper: gcArrayGet, slots: 3}, {helper: gcArrayGetS, slots: 3}, {helper: gcArrayGetU, slots: 3}, {helper: gcArraySet, slots: 4}, {helper: gcArrayLen, slots: 1}, {helper: gcArrayInitData, slots: 6}, {helper: gcArrayInitElem, slots: 6}, {helper: gcTableFill, slots: 4}, {helper: gcTableCopy, slots: 5}, {helper: gcTableGrow, slots: 3}, {helper: gcTableInit, slots: 5}, {helper: gcTableElemDrop, slots: 1}, {helper: guestGlobalClear}, {helper: guestGlobalStore, slots: 1}, {helper: guestGlobalStoreIndexed, slots: 2}}
	if mode.ownedExceptionReferences {
		bridges = append(bridges, swarHelperBridge{helper: gcExceptionPayload, slots: 1})
	}
	for _, call := range calls {
		if call.helper == 0 || call.safepoint == 0 {
			continue
		}
		slots, ok := gcAllocHelperSlots(call.helper, call.helperSlots)
		if !ok {
			return nil, unsupported("missing canonical SWAR GC helper bridge shape")
		}
		key := swarHelperBridge{helper: call.helper, slots: slots, safepoint: call.safepoint}
		if !slices.Contains(bridges, key) {
			bridges = append(bridges, key)
		}
	}
	for _, helper := range bridges {
		used := false
		for _, call := range calls {
			used = used || call.helper == helper.helper && call.safepoint == helper.safepoint && (call.helper != gcArrayAllocFixed && call.helper != gcStructAllocOne || call.helperSlots == helper.slots)
		}
		if !used {
			continue
		}
		padding := (-len(image.code)) & 15
		paramSlots, resultSlots := helper.slots, 1
		if helper.helper == gcExternGlobalSet || helper.helper == gcStructSet || helper.helper == gcStructTableSet || helper.helper == gcArraySet || helper.helper == gcArrayDropElem || helper.helper == gcArrayFill || helper.helper == gcArrayCopy || helper.helper == gcArrayInitData || helper.helper == gcArrayInitElem || helper.helper == gcTableFill || helper.helper == gcTableCopy || helper.helper == gcTableInit || helper.helper == gcTableElemDrop {
			resultSlots = 0
		}
		dispatch := guestGlobalStoreDispatch
		if helper.helper != guestGlobalClear && helper.helper != guestGlobalStore && helper.helper != guestGlobalStoreIndexed {
			payload, ok := shared.EncodeGCDispatch(helper.helper, helper.safepoint)
			if !ok {
				return nil, unsupported("SWAR GC helper dispatch encoding")
			}
			dispatch = gcStructDispatchBit | payload
		} else {
			resultSlots = 0
		}
		stub := HostIndirectOwnedSyncThunk(dispatch, paramSlots, resultSlots)
		if len(stub) == 0 || padding > codeLimit-len(image.hostCode)-len(image.code) || len(stub) > codeLimit-len(image.hostCode)-len(image.code)-padding {
			return nil, unsupported("SWAR mutable funcref helper image bound")
		}
		key := helper
		if key.helper != gcArrayAllocFixed && key.helper != gcStructAllocOne {
			key.slots = 0
		}
		helperEntries[key] = len(image.code) + padding
		image.code, err = appendModuleCode(state.codeStaging, image.code, stub, padding)
		if err != nil {
			return nil, err
		}
	}
	image.code, err = appendAtomicHelpers(state.codeStaging, image.code, calls)
	if err != nil {
		return nil, err
	}
	a := enc.Asm{B: image.code}
	for _, call := range calls {
		if call.atomicHelper != 0 {
			continue
		}
		target := 0
		if call.helper != 0 {
			var ok bool
			keySlots := 0
			if call.helper == gcArrayAllocFixed || call.helper == gcStructAllocOne {
				keySlots = call.helperSlots
			}
			target, ok = helperEntries[swarHelperBridge{helper: call.helper, slots: keySlots, safepoint: call.safepoint}]
			if !ok {
				return nil, unsupported("SWAR internal helper bridge")
			}
		} else {
			if uint64(call.callee) >= uint64(len(image.functions)) {
				return nil, unsupported("SWAR direct call relocation target")
			}
			target = image.functions[call.callee].Entry
		}
		if err := a.PatchLong(call.site, int64(target)); err != nil {
			return nil, fmt.Errorf("rv64: SWAR direct relocation: %w", err)
		}
	}
	if mode.referenceFunctions && mode.importTailCalls {
		image.finalizedReferenceImportTails = slices.Clone(*mode.tailPlans)
		image.referenceImportTailsFinalized = true
	}
	return image, nil
}

func admitSWARDecodedBudget(m *wasm.Module) error {
	return admitSWARDecodedBudgetProfile(m, false)
}

func admitSWARDecodedBudgetProfile(m *wasm.Module, publicStarts bool) error {
	return admitSWARDecodedBudgetReferences(m, publicStarts, false, false, false)
}
func admitSWARDecodedBudgetReferences(m *wasm.Module, publicStarts, referencesAllowed, typed, rootedScalar bool) error {
	limit := MaxModuleBytes
	if publicStarts {
		limit = MaxPublicCodeBytes
	}
	return admitSWARDecodedBudgetReferencesLimit(m, publicStarts, referencesAllowed, typed, rootedScalar, limit)
}

func admitSWARDecodedBudgetReferencesLimit(m *wasm.Module, publicStarts, referencesAllowed, typed, rootedScalar bool, limit int) error {
	maxMemories := 1
	maxTables := 1
	if publicStarts {
		maxMemories = MaxProductionMemories
		maxTables = MaxModuleTables
	}
	if m.UsesCompactImports && !publicStarts {
		return unsupported("compact imports require public production")
	}
	// Count and byte budgets precede validation, metadata expansion and payload
	// copies. Decoded callers do not necessarily retain a bounded source blob.
	if len(m.Code) == 0 && !publicStarts || len(m.Code) > MaxModuleFunctions && !publicStarts || len(m.FuncTypes) != len(m.Code) || len(m.Types) > MaxTypeDeclarations && !publicStarts || len(m.Imports) > productionImportLimit(publicStarts) || len(m.Tables) > maxTables || len(m.Memories) > maxMemories || len(m.Globals) > productionGlobalLimit(publicStarts) || len(m.Data) > 256 && !publicStarts || len(m.Elements) > productionElementSegmentLimit(publicStarts) || len(m.Exports) > MaxModuleExports || len(m.Tags) != 0 || len(m.StringRefs) != 0 || m.Start != nil && !publicStarts || !publicStarts && m.BranchHints != nil {
		return unsupported("SWAR module state/features/function bound")
	}
	globalCount, functionCount, memoryCount := len(m.Globals), 0, len(m.Memories)
	for _, im := range m.Imports {
		switch im.Type.Kind {
		case wasm.ExternGlobal:
			globalCount++
		case wasm.ExternFunc:
			functionCount++
		case wasm.ExternMem:
			memoryCount++
		}
	}
	if functionCount+len(m.Code) == 0 && !publicStarts {
		return unsupported("SWAR module state/features/function bound")
	}
	if functionCount > MaxFunctionImports {
		return unsupported("SWAR function import bound")
	}
	if memoryCount > maxMemories {
		return unsupported("SWAR aggregate memory bound")
	}
	if globalCount > productionGlobalLimit(publicStarts) {
		return unsupported("SWAR aggregate global bound")
	}
	remaining := limit
	if remaining == 0 {
		remaining = MaxModuleBytes
	}
	consume := func(n int) bool {
		if n > remaining {
			return false
		}
		remaining -= n
		return true
	}
	if err := chargeDeclaredTypeBytes(m, &remaining); err != nil {
		return err
	}
	publicReferenceCarriers := referencesAllowed && admitMutableFunctionGlobalLocalCall(m) && publicReferenceVectorCarrierTarget(&m.Types[0].SubTypes[0].Comp)
	var rootedDirectory internalReferenceTypeDirectory
	if rootedScalar {
		var ok bool
		rootedDirectory, ok = newInternalReferenceTypeDirectory(m.Types)
		if !ok {
			return unsupported("SWAR rooted type directory")
		}
	}
	sourceDirectory, err := newSourceFunctionTypeDirectory(m)
	if err != nil {
		return err
	}
	primitiveDeclarations := publicStarts && admitPublicPrimitiveReferenceModule(m, true)
	declaredTypes := internalReferenceTypes{sourceDirectory: sourceDirectory, publicReferences: publicStarts, decoded: m.Types, rootedDirectory: rootedDirectory, decodedSWAR: true, publicReferenceCarriers: publicReferenceCarriers, gcRootedScalar: rootedScalar}
	flatIndex := uint32(0)
	for _, group := range m.Types {
		if len(group.SubTypes) != 1 && !publicStarts {
			return unsupported("SWAR decoded numeric function types")
		}
		for subtypeIndex := range group.SubTypes {
			sub := &group.SubTypes[subtypeIndex]
			index := flatIndex
			flatIndex++
			if (rootedScalar || primitiveDeclarations) && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray) {
				continue
			}
			signature, callable := sourceDirectory.function(index)
			if !callable || admitSWARControlSignature(signature, declaredTypes, referencesAllowed, typed) != nil {
				return unsupported("SWAR decoded numeric function types")
			}
			if (!publicStarts && (!sub.Final || sub.HasPrefix || len(sub.Supers) != 0)) || len(sub.Comp.Fields) != 0 || sub.Metadata.Describes.Present() || sub.Metadata.Descriptor.Present() {
				return unsupported("SWAR decoded type metadata")
			}
		}
	}
	for _, fn := range m.Code {
		if fn.BodyBytes == nil || len(fn.Body.Instrs) != 0 || len(fn.Body.BodyBytes) != 0 || len(fn.BodyBytes) > 64<<10 && !publicStarts || len(fn.Locals.Runs) > maxSWARLocals || fn.LocalDeclBytes > MaxModuleBytes || !consume(len(fn.BodyBytes)) || !consume(int(fn.LocalDeclBytes)) {
			return unsupported("SWAR decoded byte-backed function bound")
		}
	}
	rootedModule := admitRV64GCRootedScalarModule(m)
	for _, table := range m.Tables {
		// Bound expressions before normal validation scans declared functions.
		if table.Init != nil {
			if !publicStarts || !consume(len(table.Init.BodyBytes)) {
				return unsupported("SWAR decoded table initializer")
			}
			if rootedModule && rootedScalarTableReference(wasm.RefVal(table.Type.Ref), m) && rootedScalarAggregateElementExpression(*table.Init, table.Type.Ref, m) {
				continue
			}
			if _, err := admitTableInitializer(*table.Init, m, table.Type.Ref); err != nil {
				return err
			}
		}
	}
	for _, global := range m.Globals {
		if global.Init.BodyBytes == nil || len(global.Init.Instrs) != 0 || !consume(len(global.Init.BodyBytes)) {
			return unsupported("SWAR decoded global initializer byte bound")
		}
	}
	if publicStarts && !consumeDirectoryBytes(len(m.Data), 16, &remaining) {
		return unsupported("SWAR decoded data directory bound")
	}
	for _, data := range m.Data {
		if len(data.Mode.Offset.Instrs) != 0 || !consume(len(data.Mode.Offset.BodyBytes)) || !consume(len(data.Init)) {
			return unsupported("SWAR decoded data byte bound")
		}
	}
	elementEntries := 0
	for _, element := range m.Elements {
		if len(element.Mode.Offset.Instrs) != 0 || !consume(len(element.Mode.Offset.BodyBytes)) {
			return unsupported("SWAR decoded element offset byte bound")
		}
		if len(element.Kind.Funcs) > MaxOwnedTableEntries-elementEntries || len(element.Kind.Exprs) > MaxOwnedTableEntries-elementEntries-len(element.Kind.Funcs) || !consume(len(element.Kind.Funcs)*4) {
			return unsupported("SWAR decoded element payload bound")
		}
		elementEntries += len(element.Kind.Funcs) + len(element.Kind.Exprs)
		switch element.Kind.Kind {
		case wasm.ElemFuncs:
			if len(element.Kind.Exprs) != 0 {
				return unsupported("SWAR legacy expression payload")
			}
		case wasm.ElemFuncExprs, wasm.ElemTypedExprs:
			if !publicStarts || len(element.Kind.Funcs) != 0 {
				return unsupported("SWAR public element expressions required")
			}
			aggregate := rootedModule && element.Kind.Kind == wasm.ElemTypedExprs && rootedScalarTableReference(wasm.RefVal(element.Kind.Ref), m)
			for _, expr := range element.Kind.Exprs {
				if !aggregate || !rootedScalarAggregateElementExpression(expr, element.Kind.Ref, m) {
					if _, err := elementInitializerExpression(expr, m, element.Mode.Kind, publicStarts); err != nil {
						return err
					}
				}
				if !consume(len(expr.BodyBytes)) {
					return unsupported("SWAR element expression byte budget")
				}
			}
		default:
			return unsupported("SWAR element payload kind")
		}
	}
	if err := admitPublicBranchHints(m, publicStarts, &remaining); err != nil {
		return err
	}
	return admitSWARDecodedMetadataBudget(m, &remaining)
}

// Reject unsupported sections even when empty. A decoded module alone cannot
// distinguish absent unsupported features from present empty feature sections.
func admitSWARWirePolicy(data []byte, policy swarModulePolicy) error {
	if len(data) < 8 || string(data[:8]) != "\x00asm\x01\x00\x00\x00" {
		return fmt.Errorf("rv64: invalid SWAR module header")
	}
	r := wasm.ReaderFrom(data[8:])
	for r.HasNext() {
		id, err := r.Byte()
		if err != nil {
			return err
		}
		size, err := r.U32()
		if err != nil || uint64(size) > uint64(r.BytesLeft()) {
			return fmt.Errorf("rv64: truncated SWAR section")
		}
		switch id {
		case 0, 3, 5, 6, 7, 10, 11, 12:
		case 1:
			start := 8 + r.Offset()
			types := wasm.ReaderFrom(data[start : start+int(size)])
			count, err := types.U32()
			if err != nil || count > MaxTypeDeclarations {
				return unsupported("SWAR wire type count")
			}
			for range count {
				kind, err := types.Byte()
				if err != nil || kind != 0x60 {
					return unsupported("SWAR plain numeric type grammar")
				}
				for range 2 {
					n, err := types.U32()
					if err != nil || n > maxSWARLocals {
						return unsupported("SWAR wire signature bound")
					}
					for range n {
						typ, err := types.Byte()
						if err != nil || typ < 0x7b || typ > 0x7f {
							return unsupported("SWAR wire numeric carrier")
						}
					}
				}
			}
			if types.HasNext() {
				return fmt.Errorf("rv64: trailing SWAR type bytes")
			}
		case 2:
			if policy != swarModuleHosts {
				return unsupported("SWAR function import section")
			}
		case 4, 9:
			if policy != swarModuleTables {
				return unsupported(fmt.Sprintf("SWAR section %d", id))
			}
		default:
			return unsupported(fmt.Sprintf("SWAR section %d", id))
		}
		if err := r.JumpTo(r.Offset() + int(size)); err != nil {
			return err
		}
	}
	return nil
}
