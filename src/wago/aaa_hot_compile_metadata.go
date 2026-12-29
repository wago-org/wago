// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"errors"
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// maxStagedEHTagParams bounds the payload words in the staged tag directory; it
// matches the backends' exception record payload capacity.
const maxStagedEHTagParams = 8

type compiledFuncTypeKeyCache struct {
	keys  [32]uint64
	types [32]uint32
}

func (c *compiledFuncTypeKeyCache) key(m *wasm.Module, typeIndex uint32) (uint64, bool) {
	slot := typeIndex % uint32(len(c.keys))
	if key := c.keys[slot]; key != 0 && c.types[slot] == typeIndex {
		return key, true
	}
	key, ok := m.StructuralTypeKeyChecked(typeIndex)
	if ok {
		c.keys[slot] = key
		c.types[slot] = typeIndex
	}
	return key, ok
}

// Numeric descriptors already carry the ABI category. Indexed reference
// descriptors use the flattened graph to select their ABI category.
func compiledSignatureABI(out []ValType, values []ValueTypeDescriptor, types []DefinedTypeDescriptor) error {
	numeric := [...]ValType{ValueTypeI32: ValI32, ValueTypeI64: ValI64, ValueTypeF32: ValF32, ValueTypeF64: ValF64, ValueTypeV128: ValV128}
	for i, value := range values {
		if value.Kind < ValueTypeKind(len(numeric)) {
			out[i] = numeric[value.Kind]
			continue
		}
		abi, ok := value.ABIType(types)
		if !ok {
			return fmt.Errorf("value %d: structural type is outside the current public ABI", i)
		}
		out[i] = abi
	}
	return nil
}

// Keep metadata construction separate from native compilation so its temporary
// descriptors and validation paths do not inflate the native compile function.
//
//go:noinline
func compileModuleMetadata(c *Compiled, constExprCtx *constExprCompileContext, features frontend.Features, requirements *moduleRequirements, unsafeDirectTailImports []uint64, gcArrayProduct stagedGCArrayProduct, gcTypeSubtypingProduct stagedGCTypeSubtypingProduct, indexedFunctionRefOps bool) error {
	m, typeConverter := constExprCtx.module, constExprCtx.converter
	importedFuncs := c.NumImports
	moduleFacts := requirements.moduleFacts
	if importedFuncs > 0 {
		c.importFuncSigs = make([]FuncSig, importedFuncs)
		functionIndex := 0
		for importIndex := range m.Imports {
			if m.Imports[importIndex].Type.Kind != wasm.ExternFunc {
				continue
			}
			typeIdx := m.Imports[importIndex].Type.FuncType()
			var ft wasm.CompType
			if !m.ResolveTypeFunc(typeIdx.Index, &ft) {
				functionIndex++
				continue
			}
			params, err := typeConverter.abiTypes(ft.Params, c.Types)
			if err != nil {
				return fmt.Errorf("imported function %d params: %w", functionIndex, err)
			}
			results, err := typeConverter.abiTypes(ft.Results, c.Types)
			if err != nil {
				return fmt.Errorf("imported function %d results: %w", functionIndex, err)
			}
			unsafeCrossTail := false
			word := functionIndex >> 6
			if word < len(unsafeDirectTailImports) {
				unsafeCrossTail = unsafeDirectTailImports[word]&(uint64(1)<<uint(functionIndex&63)) != 0
			}
			c.importFuncSigs[functionIndex] = FuncSig{Params: params, Results: results, TypeIndex: typeIdx.Index, HasTypeIndex: true, unsafeCrossTail: unsafeCrossTail}
			functionIndex++
		}
	}
	importedTables := m.ImportedTableCount()
	importedMemories := m.ImportedMemCount()
	importedTags := m.ImportedTagCount()
	if importNameCount := importedFuncs + importedTables + importedMemories + importedTags; importNameCount != 0 {
		c.validateMemo.importModuleEnds = make([]uint64, importNameCount)
	}
	var valueTypes valueTypeInterner
	var additionalTableImports []tableImportDef
	if importedTables > 1 {
		additionalTableImports = make([]tableImportDef, 0, importedTables-1)
	}
	tableImportIndex := 0
	funcImportIndex := 0
	memoryImportIndex := 0
	tagImportIndex := 0
	for i := range m.Imports {
		im := &m.Imports[i]
		switch im.Type.Kind {
		case wasm.ExternFunc:
			c.Imports = append(c.Imports, im.Module+"."+im.Name)
			c.validateMemo.importModuleEnds[funcImportIndex] = exactImportModuleEnd(im.Module)
			funcImportIndex++
		case wasm.ExternGlobal:
			exact, err := typeConverter.valueType(im.Type.GlobalType().Type, -1)
			if err != nil {
				return fmt.Errorf("global import %q.%q type: %w", im.Module, im.Name, err)
			}
			typeIndex := valueTypes.internCompiled(c, exact)
			abiType, err := typeConverter.abiType(im.Type.GlobalType().Type, c.Types)
			if err != nil {
				return fmt.Errorf("global import %q.%q ABI type: %w", im.Module, im.Name, err)
			}
			imp := GlobalImportDef{Module: im.Module, Name: im.Name, Type: abiType, ValueTypeIndex: typeIndex, HasValueType: true, Mutable: im.Type.GlobalType().Mutable}
			c.GlobalImports = append(c.GlobalImports, imp)
			c.Globals = append(c.Globals, GlobalDef{Type: imp.Type, ValueTypeIndex: typeIndex, HasValueType: true, Mutable: imp.Mutable})
		case wasm.ExternMem:
			def := memoryDefFromWasm(im.Type.MemType())
			def.ImportKey = im.Module + "." + im.Name
			c.validateMemo.importModuleEnds[importedFuncs+importedTables+memoryImportIndex] = exactImportModuleEnd(im.Module)
			memoryImportIndex++
			c.memoryDir.defs = append(c.memoryDir.defs, def)
			if c.memoryImport == "" {
				c.memoryImport = def.ImportKey
			}
		case wasm.ExternTable:
			exact, err := typeConverter.valueType(wasm.RefVal(im.Type.TableType().Ref), -1)
			if err != nil {
				return fmt.Errorf("table import %q.%q type: %w", im.Module, im.Name, err)
			}
			abiType, err := typeConverter.abiType(wasm.RefVal(im.Type.TableType().Ref), c.Types)
			if err != nil {
				return fmt.Errorf("table import %q.%q ABI type: %w", im.Module, im.Name, err)
			}
			def := tableImportDef{Key: im.Module + "." + im.Name, Type: abiType, ValueTypeIndex: valueTypes.internCompiled(c, exact), HasValueType: true, Addr64: im.Type.TableType().Limits.Addr64}
			c.validateMemo.importModuleEnds[importedFuncs+tableImportIndex] = exactImportModuleEnd(im.Module)
			min := im.Type.TableType().Limits.Min
			if min > uint64(maxInt()) {
				return fmt.Errorf("table import %q.%q minimum %d overflows int", im.Module, im.Name, min)
			}
			def.Min = min
			if im.Type.TableType().Limits.HasMax {
				max := im.Type.TableType().Limits.Max
				if max > uint64(maxInt()) {
					return fmt.Errorf("table import %q.%q maximum %d overflows int", im.Module, im.Name, max)
				}
				def.Max = max
				def.HasMax = true
			}
			if tableImportIndex == 0 {
				c.tableImport = def.Key
				c.tableImportMin = int(def.Min)
				c.tableImportMax = int(def.Max)
				c.tableImportHasMax = def.HasMax
				c.TableAddr64 = def.Addr64
			} else {
				additionalTableImports = append(additionalTableImports, def)
			}
			tableImportIndex++
		case wasm.ExternTag:
			if err := c.memoryDir.appendExceptionTag(compiledTagDef{ImportKey: im.Module + "." + im.Name, TypeIndex: im.Type.TagType().Type.Index}); err != nil {
				return err
			}
			c.validateMemo.importModuleEnds[importedFuncs+importedTables+importedMemories+tagImportIndex] = exactImportModuleEnd(im.Module)
			tagImportIndex++
		}
	}
	if features.ExceptionHandling {
		for i := range m.Tags {
			if err := c.memoryDir.appendExceptionTag(compiledTagDef{TypeIndex: m.Tags[i].Type.Index}); err != nil {
				return err
			}
		}
	}
	// Code generation checks tag payloads only where a tag is thrown or caught.
	// Reject every declared tag the bounded tag directory cannot represent here,
	// so an unused one fails compilation clearly instead of instance validation.
	for i, tag := range c.memoryDir.exceptionTags() {
		if int(tag.TypeIndex) < len(c.Types) && c.Types[tag.TypeIndex].Kind == CompositeTypeFunction {
			if n := len(c.Types[tag.TypeIndex].Params); n > maxStagedEHTagParams {
				return fmt.Errorf("bounded exception handling supports at most %d tag parameters; tag %d has %d", maxStagedEHTagParams, i, n)
			}
		}
	}
	// The flattened descriptors already resolve recursive-local references.
	// Deduplicate ABI param/result slices per Wasm function type so large
	// modules with tens of thousands of functions share compact backing storage.
	type typeABISig struct {
		params, results []ValType
		ready           bool
	}
	typeSigs := make([]typeABISig, len(c.Types))
	funcABIValueCount := 0
	for li, typeIndex := range m.FuncTypes {
		if typeIndex.Rec || uint64(typeIndex.Index) >= uint64(len(c.Types)) || c.Types[typeIndex.Index].Kind != CompositeTypeFunction {
			return fmt.Errorf("function %d: unknown type", li)
		}
		if !typeSigs[typeIndex.Index].ready {
			typeSigs[typeIndex.Index].ready = true
			signature := &c.Types[typeIndex.Index]
			funcABIValueCount += len(signature.Params) + len(signature.Results)
		}
	}
	c.Funcs = make([]FuncSig, len(m.FuncTypes))
	funcABIValues := make([]ValType, funcABIValueCount)
	funcABIValueAt := 0
	for i := range typeSigs {
		typeSigs[i].ready = false
	}
	for li, typeIndex := range m.FuncTypes {
		ts := &typeSigs[typeIndex.Index]
		if !ts.ready {
			signature := &c.Types[typeIndex.Index]
			paramsEnd := funcABIValueAt + len(signature.Params)
			params := funcABIValues[funcABIValueAt:paramsEnd:paramsEnd]
			if err := compiledSignatureABI(params, signature.Params, c.Types); err != nil {
				return fmt.Errorf("function %d params: %w", li, err)
			}
			resultsEnd := paramsEnd + len(signature.Results)
			results := funcABIValues[paramsEnd:resultsEnd:resultsEnd]
			if err := compiledSignatureABI(results, signature.Results, c.Types); err != nil {
				return fmt.Errorf("function %d results: %w", li, err)
			}
			ts.params = params
			ts.results = results
			ts.ready = true
			funcABIValueAt = resultsEnd
		}
		c.Funcs[li] = FuncSig{Params: ts.params, Results: ts.results, TypeIndex: typeIndex.Index, HasTypeIndex: true}
	}
	for i := range m.Globals {
		gcGlobal := false
		if wasmGCBuilt {
			globalIndex := len(c.GlobalImports) + i
			_, gcStructGlobal := c.gcStructGlobalInit(globalIndex)
			_, gcArrayGlobal := c.gcArrayGlobalInit(globalIndex)
			gcGlobal = gcStructGlobal || gcArrayGlobal
		}
		v := constExprResult{GlobalIndex: -1, FuncIndex: -1}
		if !gcGlobal {
			var err error
			v, err = evalConstExprWithContext(m.Globals[i].Init, m.Globals[i].Type.Type, constExprCtx)
			if err != nil {
				return fmt.Errorf("global %d initializer: %w", i, err)
			}
		}
		exact, err := typeConverter.valueType(m.Globals[i].Type.Type, -1)
		if err != nil {
			return fmt.Errorf("global %d type: %w", i, err)
		}
		abiType, err := typeConverter.abiType(m.Globals[i].Type.Type, c.Types)
		if err != nil {
			return fmt.Errorf("global %d ABI type: %w", i, err)
		}
		g := GlobalDef{Type: abiType, ValueTypeIndex: valueTypes.internCompiled(c, exact), HasValueType: true, Mutable: m.Globals[i].Type.Mutable}
		applyGlobalInit(&g, v.Init())
		if c.nativeReferenceFunctionABI && len(g.InitExpr) != 0 {
			// This closed profile retains only the authoritative initializer form.
			// Numeric evaluation with unresolved globals produces placeholder bits.
			g.Bits, g.V128 = 0, V128{}
		}
		c.Globals = append(c.Globals, g)
	}
	for i := range m.Exports {
		switch m.Exports[i].Index.Kind {
		case wasm.ExternFunc:
			c.Exports[m.Exports[i].Name] = int(m.Exports[i].Index.Index)
		case wasm.ExternGlobal:
			if c.GlobalExports == nil {
				c.GlobalExports = make(map[string]int)
			}
			c.GlobalExports[m.Exports[i].Name] = int(m.Exports[i].Index.Index)
		case wasm.ExternTable:
			if c.tableExports == nil {
				c.tableExports = make(map[string]int)
			}
			c.tableExports[m.Exports[i].Name] = int(m.Exports[i].Index.Index)
		case wasm.ExternMem:
			if c.memoryDir.exports == nil {
				c.memoryDir.exports = make(map[string]int)
			}
			c.memoryDir.exports[m.Exports[i].Name] = int(m.Exports[i].Index.Index)
		case wasm.ExternTag:
			if err := c.memoryDir.setExceptionTagExport(m.Exports[i].Name, int(m.Exports[i].Index.Index)); err != nil {
				return err
			}
		}
	}

	tableShapes, err := frontend.SupportedTableRuntimeShapesFromFacts(m, moduleFacts)
	if err != nil {
		return wrapContextError("compile", err)
	}
	c.HasTable = len(tableShapes) != 0
	if len(tableShapes) != 0 {
		c.TableSize = tableShapes[0].Size
		tt, ok := m.TableType(0)
		if !ok {
			return errors.New("table 0 type unavailable")
		}
		c.TableType, err = typeConverter.abiType(wasm.RefVal(tt.Ref), c.Types)
		if err != nil {
			return wrapContextError("table 0 ABI type", err)
		}
		exact, err := typeConverter.valueType(wasm.RefVal(tt.Ref), -1)
		if err != nil {
			return wrapContextError("table 0 type", err)
		}
		c.TableValueTypeIndex = valueTypes.internCompiled(c, exact)
		c.TableHasValueType = true
		c.TableAddr64 = tt.Limits.Addr64
		if c.tableImport == "" {
			c.TableHasMax = tt.Limits.HasMax
			c.TableMax = uint64(tableShapes[0].Capacity)
			if tt.Limits.HasMax {
				c.TableMax = tt.Limits.Max
			}
		}
	}
	if len(tableShapes) > 1 {
		c.extraTables = make([]tableDef, len(tableShapes)-1)
		for i := 1; i < len(tableShapes); i++ {
			tt, ok := m.TableType(uint32(i))
			if !ok {
				return fmt.Errorf("table %d type unavailable", i)
			}
			exact, err := typeConverter.valueType(wasm.RefVal(tt.Ref), -1)
			if err != nil {
				return fmt.Errorf("table %d type: %w", i, err)
			}
			abiType, err := typeConverter.abiType(wasm.RefVal(tt.Ref), c.Types)
			if err != nil {
				return fmt.Errorf("table %d ABI type: %w", i, err)
			}
			persistedMax := uint64(tableShapes[i].Capacity)
			if tt.Limits.HasMax {
				persistedMax = tt.Limits.Max
			}
			c.extraTables[i-1] = tableDef{Size: tableShapes[i].Size, Max: persistedMax, Type: abiType, ValueTypeIndex: valueTypes.internCompiled(c, exact), HasValueType: true, HasMax: tt.Limits.HasMax, Addr64: tt.Limits.Addr64}
		}
		for i, def := range additionalTableImports {
			c.extraTables[i] = tableDef{ImportKey: def.Key, Size: int(def.Min), Max: def.Max, Type: def.Type, ValueTypeIndex: def.ValueTypeIndex, HasValueType: def.HasValueType, ImportHasMax: def.HasMax, Addr64: def.Addr64}
		}
	}
	if err := railshotStoreTableCapacities(c, tableShapes); err != nil {
		return err
	}
	// Dynamic call_ref dispatch and cold EH restoration need only descriptor zero:
	// its arena-stable instance-context cell exists even when the module has no
	// local ref.func/table descriptor payloads. Key EH to the analyzed required
	// feature so tag-free try_table/catch_all modules receive the header too.
	c.needsFuncRefContextHeader = moduleFacts.UsesCallRef || requirements.features.IsEnabled(CoreFeatureExceptionHandling) || railshotNeedsImportContextHeader(c)
	c.NeedsFuncRefDescs = frontend.RequiresFuncRefDescriptorsFromFacts(m, moduleFacts) || wasmGCBuilt && gcTypeSubtypingProduct.usesLinkFunctionIdentity() || indexedFunctionRefOps
	if referenceSignaturesBuilt {
		if err := compileTableInitializers(c, constExprCtx, importedTables); err != nil {
			return err
		}
	} else {
		for i := range m.Tables {
			if m.Tables[i].Init != nil {
				return fmt.Errorf("table %d initializer requires reference support", importedTables+i)
			}
		}
	}
	for i := range m.Memories {
		c.memoryDir.defs = append(c.memoryDir.defs, memoryDefFromWasm(m.Memories[i]))
	}
	if len(c.memoryDir.defs) > 0 {
		memory0 := c.memoryDir.defs[0]
		c.HasMemory = true
		c.MemHasPageSize = memory0.HasPageSize
		c.MemPageSizeLog2 = memory0.PageSizeLog2
		if memory0.Min <= uint64(^uint32(0)) {
			c.MemMinPages = uint32(memory0.Min)
		}
		if memory0.effectivePageSizeLog2() == 0 {
			c.MemMaxPages = ^uint32(0)
		} else {
			c.MemMaxPages = 65536 // full memory32 reservation ceiling
			if memory0.Addr64 {
				c.MemMaxPages = 65535 // staged memory64 keeps its finite product ceiling
			} else if !memory0.HasMax && memory0.Min < 65536 && memory0.ImportKey == "" {
				// Unbounded local 32-bit memories cap growth at 65535 pages (4 GiB - 64 KiB)
				// so non-wrapping guard-page address folding (memBelow4GiB) is 100% sound.
				// Explicit Min==65536 or Max==65536 declarations keep the full 65536 pages.
				c.MemMaxPages = 65535
			}
		}
		c.MemHasMax = memory0.HasMax
		if memory0.HasMax && memory0.Max < uint64(c.MemMaxPages) {
			c.MemMaxPages = uint32(memory0.Max)
		}
		// Pin a local memory-0 reservation to its initial size only when this
		// module never grows or exports it. Exact declared limits remain in the
		// directory for inspection, policy, linking, and codec round trips.
		memory0Observable := len(moduleFacts.MemoryGrowUsed) != 0 && (moduleFacts.MemoryGrowUsed[0] || moduleFacts.MemoryExported[0])
		if memory0.ImportKey == "" && !memory0Observable {
			c.MemMaxPages = c.MemMinPages
		}
	}
	if m.Start != nil {
		c.HasStart = true
		if int(*m.Start) < importedFuncs {
			// Imported start: run the imported function's host binding at instantiate
			// (validation guarantees () -> ()).
			c.StartIsImport = true
			c.StartImportIdx = int(*m.Start)
		} else {
			c.StartLocalFunc = int(*m.Start) - importedFuncs // validated local & () -> ()
			c.startInfallible = isStartFunctionInfallible(m, c.StartLocalFunc)
		}
	}
	// Function descriptors back every executable funcref table. Table 0 keeps the
	// direct runtime slot; later table indexes use the bounded directory.
	c.FuncTypeID = make([]uint64, importedFuncs+len(m.FuncTypes))
	var typeKeys compiledFuncTypeKeyCache
	funcTypeIDAt := 0
	for i := range m.Imports {
		if m.Imports[i].Type.Kind == wasm.ExternFunc {
			typeIndex := m.Imports[i].Type.FuncType().Index
			key, ok := typeKeys.key(m, typeIndex)
			if !ok {
				return fmt.Errorf("import function type %d exceeds bounded native identity", typeIndex)
			}
			c.FuncTypeID[funcTypeIDAt] = key
			funcTypeIDAt++
		}
	}
	for li := range m.FuncTypes {
		typeIndex := m.FuncTypes[li].Index
		key, ok := typeKeys.key(m, typeIndex)
		if !ok {
			return fmt.Errorf("function type %d exceeds bounded native identity", typeIndex)
		}
		c.FuncTypeID[funcTypeIDAt] = key
		funcTypeIDAt++
	}
	elemStateCount, dataStateCount := requirements.elemStateCount, requirements.dataStateCount
	if elemStateCount > 0 {
		// table.init/elem.drop immediates address the module's original element
		// index space. Active/declarative slots remain zero-length (dropped).
		c.passiveElems = make([]ElemInit, elemStateCount)
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		var refType ValType
		var exactType ValueTypeDescriptor
		var values []RefInit
		if gcArrayProduct == stagedGCArrayProductReferenceElements && c.memoryDir.gcArrayElement() != nil && uint32(i) == c.memoryDir.gcArrayElement().SegmentIndex {
			var err error
			exactType, err = typeConverter.valueType(wasm.RefVal(e.Kind.Ref), -1)
			if err != nil {
				return fmt.Errorf("element %d type: %w", i, err)
			}
			refType, err = typeConverter.abiType(wasm.RefVal(e.Kind.Ref), c.Types)
			if err != nil {
				return fmt.Errorf("element %d ABI type: %w", i, err)
			}
		} else {
			var err error
			refType, exactType, values, err = elementPayloads(m, c.Types, constExprCtx, e)
			if err != nil {
				return fmt.Errorf("element %d: %w", i, err)
			}
		}
		hasValueType := e.Kind.Kind != wasm.ElemFuncs
		var valueTypeIndex uint32
		// Closed RV64 source proof checks even discarded declarative literals.
		// A final declaration without a drop slot has no retained type binding;
		// avoid creating an orphan pool entry in that selected profile only.
		if hasValueType && !(c.nativeReferenceFunctionABI && e.Mode.Kind == wasm.ElemDeclarative && i >= len(c.passiveElems)) {
			valueTypeIndex = valueTypes.internCompiled(c, exactType)
		}
		init := ElemInit{TableIndex: uint32(e.Mode.Table), RefType: refType, ValueTypeIndex: valueTypeIndex, HasValueType: hasValueType, Mode: elemModeFromWasm(e.Mode.Kind), Values: values}
		if i < len(c.passiveElems) {
			state := init
			if e.Mode.Kind != wasm.ElemPassive {
				state.Values = nil // active/declarative segments start dropped
			}
			c.passiveElems[i] = state
		}
		switch e.Mode.Kind {
		case wasm.ElemPassive, wasm.ElemDeclarative:
			continue
		case wasm.ElemActive:
			want := wasm.I32
			table64 := false
			if tt, ok := m.TableType(uint32(e.Mode.Table)); ok && tt.Limits.Addr64 {
				want = wasm.I64
				table64 = true
			}
			base, err := evalConstExprWithContext(e.Mode.Offset, want, constExprCtx)
			if err != nil {
				return fmt.Errorf("element %d offset: %w", i, err)
			}
			if table64 {
				// OffsetInit's compact Base/HasGlobal forms are i32-only. Preserve the
				// validated i64 expression so codec version 4 and later retain every bit.
				if len(e.Mode.Offset.BodyBytes) != 0 {
					init.Offset.Expr = append([]byte(nil), e.Mode.Offset.BodyBytes...)
				} else {
					encoded, err := wasm.EncodeExpr(e.Mode.Offset)
					if err != nil {
						return fmt.Errorf("element %d offset encode: %w", i, err)
					}
					init.Offset.Expr = encoded
				}
			} else {
				applyElemOffset(&init, base.Init())
			}
			// Preserve even empty active segments: the offset must still be bounds-
			// checked against the actual table length at instantiation time.
			c.Elems = append(c.Elems, init)
		}
	}
	if dataStateCount > 0 {
		// memory.init/data.drop immediates address the module's original data
		// index space. Active slots remain zero-length (dropped).
		c.PassiveData = make([]PassiveDataInit, dataStateCount)
	}
	// Active data dominates metadata in Go-produced modules (esbuild has tens of
	// thousands of segments). Reserve once instead of geometrically copying the
	// growing descriptor slice.
	activeData := 0
	for i := 0; i < m.NumDataSegments(); i++ {
		if m.DataSegment(i).Mode.Kind != wasm.DataPassive {
			activeData++
		}
	}
	if activeData >= minCompactActiveData && !c.nativeReferenceFunctionABI && !standaloneBareImage {
		ok, err := compileDirectCompactActiveData(c, constExprCtx, activeData)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	c.Data = make([]DataInit, 0, activeData)
	for i := 0; i < m.NumDataSegments(); i++ {
		d := m.DataSegment(i)
		if d.Mode.Kind == wasm.DataPassive {
			c.PassiveData[i] = PassiveDataInit{Bytes: append([]byte(nil), d.Init...)}
			continue
		}
		want := wasm.I32
		memory64 := false
		if mt, ok := m.MemoryType(uint32(d.Mode.Mem)); ok && mt.Limits.Addr64 {
			want = wasm.I64
			memory64 = true
		}
		off, err := evalConstExprWithContext(d.Mode.Offset, want, constExprCtx)
		if err != nil {
			return fmt.Errorf("data %d offset: %w", i, err)
		}
		segBytes := d.Init
		if len(segBytes) > 0 && cap(segBytes) >= 256<<10 && len(segBytes)*4 <= cap(segBytes) {
			// Detach tiny active data segments from oversized wasmBytes buffers
			// (e.g. multi-MB DWARF/name custom sections) so GC can reclaim wasmBytes.
			segBytes = append([]byte(nil), segBytes...)
		}
		init := DataInit{MemoryIndex: uint32(d.Mode.Mem), Bytes: segBytes}
		if memory64 {
			// OffsetInit's compact Base/HasGlobal forms are intentionally i32-only.
			// Preserve the already validated i64 program in the existing Expr field so
			// codec version 4 and later retain the existing expression field while instantiation preserves all 64 address bits.
			if len(d.Mode.Offset.BodyBytes) != 0 {
				init.Offset.Expr = append([]byte(nil), d.Mode.Offset.BodyBytes...)
			} else {
				encoded, err := wasm.EncodeExpr(d.Mode.Offset)
				if err != nil {
					return fmt.Errorf("data %d offset encode: %w", i, err)
				}
				init.Offset.Expr = encoded
			}
		} else {
			applyDataOffset(&init, off.Init())
			if c.nativeReferenceFunctionABI && len(init.Offset.Expr) != 0 {
				init.Offset.Base = 0
			}
		}
		c.Data = append(c.Data, init)
	}
	return nil
}

func compileTableInitializers(c *Compiled, constExprCtx *constExprCompileContext, importedTables int) error {
	m := constExprCtx.module
	for i := range m.Tables {
		tableIndex := importedTables + i
		if m.Tables[i].Init == nil {
			continue
		}
		initBody := m.Tables[i].Init.BodyBytes
		if len(initBody) == 0 {
			initBody, _ = wasm.EncodeExpr(*m.Tables[i].Init)
		}
		if wasmGCBuilt && c.addI31TableInitializer(tableIndex, initBody, wasm.RefVal(m.Tables[i].Type.Ref), constExprCtx) {
			continue
		}
		if isRefNullConstExpr(initBody) {
			// Table storage starts zeroed, which is null for every reference
			// representation, so a null initializer of any heap type is a no-op.
			continue
		}
		payload, err := funcrefExprPayload(*m.Tables[i].Init)
		if err != nil {
			body := m.Tables[i].Init.BodyBytes
			if len(body) == 0 {
				body, _ = wasm.EncodeExpr(*m.Tables[i].Init)
			}
			r := wasm.NewReader(body)
			op, opErr := r.Byte()
			globalIndex, indexErr := r.U32()
			end, endErr := r.Byte()
			if opErr != nil || op != 0x23 || indexErr != nil || endErr != nil || end != 0x0b || r.BytesLeft() != 0 {
				// Core 3 table initializers are general constant expressions. Reuse
				// the element-segment evaluator. The spec evaluates the initializer
				// once and stores that one reference in every slot, so an expression
				// payload is evaluated for slot 0 only and repeated: an allocating
				// initializer must yield one shared object, not one per slot.
				def := c.tableDef(tableIndex)
				seg := wasm.Elem{Kind: wasm.ElemKind{Kind: wasm.ElemTypedExprs, Ref: m.Tables[i].Type.Ref, Exprs: []wasm.Expr{*m.Tables[i].Init}}}
				_, _, inits, exprErr := elementPayloads(m, c.Types, constExprCtx, &seg)
				if exprErr != nil || len(inits) != 1 {
					return fmt.Errorf("table %d initializer: %w", tableIndex, err)
				}
				values := make([]RefInit, def.Size)
				for j := range values {
					if j > 0 && len(inits[0].Expr) != 0 {
						values[j] = RefInit{RepeatPrevious: true}
						continue
					}
					values[j] = inits[0]
				}
				c.Elems = append(c.Elems, ElemInit{TableIndex: uint32(tableIndex), RefType: def.Type, ValueTypeIndex: def.ValueTypeIndex, HasValueType: def.HasValueType, Mode: ElemModeActive, Values: values})
				continue
			}
			def := c.tableDef(tableIndex)
			values := make([]RefInit, def.Size)
			for j := range values {
				values[j] = RefInit{GlobalIndex: globalIndex, HasGlobal: true}
			}
			c.Elems = append(c.Elems, ElemInit{TableIndex: uint32(tableIndex), RefType: def.Type, ValueTypeIndex: def.ValueTypeIndex, HasValueType: def.HasValueType, Mode: ElemModeActive, Values: values})
			continue
		}
		if payload == nullFuncRefIndex {
			continue
		}
		if tableIndex == 0 {
			c.HasTableInitFunc = true
			c.TableInitFunc = payload
		} else {
			c.extraTables[tableIndex-1].HasInitFunc = true
			c.extraTables[tableIndex-1].InitFunc = payload
		}
	}
	return nil
}

// isRefNullConstExpr reports whether body is exactly `ref.null <heaptype> end`.
func isRefNullConstExpr(body []byte) bool {
	r := wasm.NewReader(body)
	if op, err := r.Byte(); err != nil || op != 0xd0 {
		return false
	}
	if _, _, err := r.RefHeapType(); err != nil {
		return false
	}
	end, err := r.Byte()
	return err == nil && end == 0x0b && r.BytesLeft() == 0
}

func funcrefExprPayload(e wasm.Expr) (uint32, error) {
	payload, err := wasm.ParseFuncrefElementExpr(e)
	if err != nil {
		return 0, err
	}
	if payload.Null {
		return nullFuncRefIndex, nil
	}
	return payload.FuncIndex, nil
}

func elementPayloads(m *wasm.Module, types []DefinedTypeDescriptor, constExprCtx *constExprCompileContext, e *wasm.Elem) (ValType, ValueTypeDescriptor, []RefInit, error) {
	switch e.Kind.Kind {
	case wasm.ElemFuncs:
		out := make([]RefInit, len(e.Kind.Funcs))
		for i, fidx := range e.Kind.Funcs {
			out[i] = RefInit{FuncIndex: uint32(fidx)}
		}
		exact, err := valueTypeDescriptorInModule(m, wasm.RefVal(wasm.Ref(false, wasm.AbsHeap(wasm.HeapFunc), false)))
		if err != nil {
			return 0, ValueTypeDescriptor{}, nil, err
		}
		return ValFuncRef, exact, out, nil
	case wasm.ElemFuncExprs, wasm.ElemTypedExprs:
		refType := ValFuncRef
		exact, _ := valueTypeDescriptorFromValType(refType)
		if e.Kind.Kind == wasm.ElemTypedExprs {
			var err error
			exact, err = valueTypeDescriptorInModule(m, wasm.RefVal(e.Kind.Ref))
			if err != nil {
				return 0, ValueTypeDescriptor{}, nil, err
			}
			refType, err = valTypeFromWasmInModule(m, wasm.RefVal(e.Kind.Ref), types)
			if err != nil {
				return 0, ValueTypeDescriptor{}, nil, err
			}
		}
		out := make([]RefInit, len(e.Kind.Exprs))
		for i, ex := range e.Kind.Exprs {
			body := ex.BodyBytes
			if len(body) == 0 {
				var err error
				body, err = wasm.EncodeExpr(ex)
				if err != nil {
					return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d encode: %w", i, err)
				}
			}
			r := wasm.NewReader(body)
			if op, err := r.Byte(); err == nil && op == 0x23 {
				globalIndex, readErr := r.U32()
				end, endErr := r.Byte()
				if readErr == nil && endErr == nil && end == 0x0b && r.BytesLeft() == 0 {
					gt, ok := m.GlobalTypeByIndex(globalIndex)
					if !ok || gt.Mutable {
						return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d has invalid global.get initializer", i)
					}
					globalType, err := valueTypeDescriptorInModule(m, gt.Type)
					if err != nil || !valueTypeSubtype(globalType, types, exact, types) {
						return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d global type does not match segment type", i)
					}
					out[i] = RefInit{GlobalIndex: globalIndex, HasGlobal: true}
					continue
				}
			}
			if wasmGCBuilt && refType == ValI31Ref {
				if err := lowerI31ElementInitializer(body, wasm.RefVal(e.Kind.Ref), constExprCtx, i, &out[i]); err != nil {
					return 0, ValueTypeDescriptor{}, nil, err
				}
				continue
			}
			result, exprErr := evalConstExprBytesWithContext(body, wasm.RefVal(e.Kind.Ref), constExprCtx)
			if exprErr == nil {
				if len(result.Expr) != 0 {
					out[i] = RefInit{Expr: append([]byte(nil), result.Expr...)}
					continue
				}
				// Core 3 element expressions may use a null from any reference
				// hierarchy. The Release 2 fallback parser only covers func/extern.
				if isNullReferenceConstExprResult(result) {
					out[i] = RefInit{Null: true}
					continue
				}
				// A direct ref.i31 evaluates to tagged bits. Preserve its semantic
				// expression when the declared segment type is a supertype such as
				// anyref; FuncIndex is reserved for function-reference payloads here.
				if wasmGCBuilt && isI31ReferenceConstExprResult(result) {
					out[i] = RefInit{Expr: append([]byte(nil), body...)}
					continue
				}
			}
			payload, err := wasm.ParseElementExpr(ex)
			if err != nil {
				return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d: %w", i, err)
			}
			payloadType, err := valueTypeDescriptorInModule(m, wasm.RefVal(payload.RefType))
			if err != nil {
				return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d type: %w", i, err)
			}
			payloadABI, ok := payloadType.ABIType(types)
			if !ok || payloadABI != refType {
				return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("expression %d type does not match segment ABI type %s", i, refType)
			}
			out[i] = RefInit{FuncIndex: payload.FuncIndex, Null: payload.Null}
		}
		return refType, exact, out, nil
	default:
		return 0, ValueTypeDescriptor{}, nil, fmt.Errorf("unsupported element kind %d", e.Kind.Kind)
	}
}

func isNullReferenceConstExprResult(result constExprResult) bool {
	return result.vtype.Kind() == wasm.ValRef && result.bits == 0 && result.GlobalIndex < 0 && result.FuncIndex < 0
}

func isI31ReferenceConstExprResult(result constExprResult) bool {
	return isI31RefType(result.vtype) && result.bits != 0 && result.GlobalIndex < 0 && result.FuncIndex < 0
}
