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
	"sync"
	"sync/atomic"
)

// Module is the runtime-aware wrapper over a *Compiled: it carries the compiled
// code plus the plugin-derived view of the module (its imports, the
// capabilities it requires, and lightweight metadata). rt.Compile returns one;
// rt.Instantiate consumes one.
type Module struct {
	rt           *Runtime
	c            *Compiled
	compiledView *Compiled
	imports      []ImportSpec
	reqCaps      []Capability

	identity             atomic.Pointer[moduleIdentityToken]
	ownsCompiled         bool
	independentInstances bool
	lifeMu               sync.Mutex
	closed               atomic.Bool
	uses                 uint32
	usesDone             chan struct{}
	closeState           atomic.Pointer[moduleCloseState]
	closeCallbacks       atomic.Uint32
}

type moduleCloseState struct {
	done   chan struct{}
	result error
}

// ImportKind classifies what a module imports.
type ImportKind uint8

const (
	ImportFunc ImportKind = iota
	ImportGlobal
	ImportMemory
	ImportTable
	ImportTag
)

func (k ImportKind) String() string {
	switch k {
	case ImportGlobal:
		return "global"
	case ImportMemory:
		return "memory"
	case ImportTable:
		return "table"
	case ImportTag:
		return "tag"
	default:
		return "func"
	}
}

// ImportSpec describes one import a module declares, enriched with its exact
// structural type and, for function imports, capability/docs metadata from the
// plugin providing it. Index is the kind-specific Wasm index. Type/Mutable
// describe globals; Type/Min/Max/HasMax describe tables. Duplicate table/global
// declarations are preserved in declaration order. Provided reports whether the
// runtime currently has a binding for the key.
type ImportSpec struct {
	Module        string
	Name          string
	Kind          ImportKind
	Index         int
	Params        []ValType
	Results       []ValType
	ParamTypes    []ValueTypeDescriptor
	ResultTypes   []ValueTypeDescriptor
	Type          ValType
	ValueType     ValueTypeDescriptor
	HasValueType  bool
	Mutable       bool
	Min           uint64
	Max           uint64
	MemoryMin     uint64
	MemoryMax     uint64
	HasMax        bool
	Addr64        bool
	Shared        bool
	Capability    Capability
	HasCapability bool
	Docs          string
	Provided      bool
}

// Key returns the "module.name" import key.
func (s ImportSpec) Key() string { return s.Module + "." + s.Name }

func (s ImportSpec) bindingKey() string { return importBindingMapKey(s.Module, s.Name) }

func (c *Compiled) functionImportBindingKey(index int) string {
	if c == nil || index < 0 || index >= len(c.Imports) {
		return ""
	}
	ends, _, _, _, _ := c.importModuleEndSections()
	module, name := splitImportKeyAt(c.Imports[index], importModuleEndAt(ends, index))
	return importBindingMapKey(module, name)
}

func (c *Compiled) globalImportBindingKey(index int) string {
	if c == nil || index < 0 || index >= len(c.GlobalImports) {
		return ""
	}
	def := c.GlobalImports[index]
	return importBindingMapKey(def.Module, def.Name)
}

func (c *Compiled) memoryImportBindingKey(index int) string {
	def, ok := c.memoryImportAt(index)
	if !ok {
		return ""
	}
	_, _, ends, _, _ := c.importModuleEndSections()
	module, name := splitImportKeyAt(def.ImportKey, importModuleEndAt(ends, index))
	return importBindingMapKey(module, name)
}

func (c *Compiled) tableImportBindingKey(index int) string {
	def, ok := c.tableImportAt(index)
	if !ok {
		return ""
	}
	_, ends, _, _, _ := c.importModuleEndSections()
	module, name := splitImportKeyAt(def.Key, importModuleEndAt(ends, index))
	return importBindingMapKey(module, name)
}

func (c *Compiled) tagImportBindingKey(index int) string {
	if c == nil || c.memoryDir == nil || index < 0 || index >= len(c.memoryDir.exceptionTags()) {
		return ""
	}
	_, _, _, ends, _ := c.importModuleEndSections()
	def := c.memoryDir.exceptionTags()[index]
	module, name := splitImportKeyAt(def.ImportKey, importModuleEndAt(ends, index))
	return importBindingMapKey(module, name)
}

// FunctionMetadata describes one function in Wasm function-index order.
type FunctionMetadata struct {
	Index        int
	Params       []ValType
	Results      []ValType
	ParamTypes   []ValueTypeDescriptor
	ResultTypes  []ValueTypeDescriptor
	ImportModule string
	ImportName   string
	Exports      []string
}

// GlobalMetadata describes one global in Wasm global-index order.
type GlobalMetadata struct {
	Index        int
	Type         ValType
	ValueType    ValueTypeDescriptor
	HasValueType bool
	Mutable      bool
	ImportModule string
	ImportName   string
	Exports      []string
}

// TableMetadata describes one table in Wasm table-index order. Min is the
// declared minimum. Max is the exact declared maximum when HasMax is true and
// zero otherwise; implementation growth reserves are intentionally not exposed
// as Wasm limits.
type TableMetadata struct {
	Index        int
	Type         ValType
	ValueType    ValueTypeDescriptor
	HasValueType bool
	Min          uint64
	Max          uint64
	HasMax       bool
	Addr64       bool
	ImportModule string
	ImportName   string
	Exports      []string
}

// MemoryMetadata describes one memory in Wasm memory-index order. Min and Max
// are declared page counts, not implementation reservation sizes.
type MemoryMetadata struct {
	Index        int
	Min          uint64
	Max          uint64
	HasMax       bool
	Addr64       bool
	Shared       bool
	ImportModule string
	ImportName   string
	Exports      []string
}

// TagMetadata describes one exception tag in Wasm tag-index order.
type TagMetadata struct {
	Index        int
	TypeIndex    uint32
	Params       []ValType
	ImportModule string
	ImportName   string
	Exports      []string
}

// ModuleMetadata is a deterministic, inspectable structural summary of a module.
type ModuleMetadata struct {
	ExportedFuncs        []string
	Types                []DefinedTypeDescriptor
	ExportedGlobals      []string
	ExportedTables       []string
	ExportedMemories     []string
	FuncImportCount      int
	RequiredFeatures     CoreFeatures
	RequiredCapabilities []Capability
	Functions            []FunctionMetadata
	Globals              []GlobalMetadata
	Tables               []TableMetadata
	Memories             []MemoryMetadata
	Tags                 []TagMetadata
}

type moduleBindings struct {
	rt                       *Runtime
	imports                  resolvedImports
	importMeta               pluginImportMetadata
	independentInstances     bool
	moduleIdentity           bool
	maxCompiledMetadataBytes uint64
}

// snapshotModuleBindingsLocked captures one immutable import-policy generation.
// The caller must hold rt.mu.
func (rt *Runtime) snapshotModuleBindingsLocked(hooks *hookRegistry) moduleBindings {
	cfg := rt.cfg
	if cfg == nil {
		cfg = NewRuntimeConfig()
	}
	bindings := moduleBindings{
		rt:                       rt,
		independentInstances:     cfg.IndependentInstanceExecution(),
		maxCompiledMetadataBytes: cfg.MaxCompiledMetadataBytes(),
	}
	if !standaloneBareImage {
		rt.importsShared = true
		bindings.imports = rt.imports
		bindings.importMeta = rt.importMeta
		bindings.moduleIdentity = hooks.needsModuleIdentity()
	}
	return bindings
}

// buildModule wraps a compiled module with the runtime's current binding
// generation. Callers that already hold rt.mu should snapshot directly instead.
func (rt *Runtime) buildModule(c *Compiled) (*Module, error) {
	rt.mu.Lock()
	var hooks *hookRegistry
	if pluginRuntimeBuilt {
		hooks = rt.loadHooks()
	}
	bindings := rt.snapshotModuleBindingsLocked(hooks)
	rt.mu.Unlock()
	return buildModule(c, bindings)
}

func prepareModuleImage(c *Compiled, maxMetadataBytes uint64) (*Compiled, error) {
	snapshot, err := c.freezeExecution(maxMetadataBytes)
	if err != nil {
		return nil, err
	}
	if !moduleImportsBuilt && snapshot.declaredImportCount() != 0 {
		return nil, errStandaloneModuleImports
	}
	return snapshot, nil
}

func buildModule(c *Compiled, bindings moduleBindings) (*Module, error) {
	snapshot, err := prepareModuleImage(c, bindings.maxCompiledMetadataBytes)
	if err != nil {
		return nil, err
	}
	m := &Module{rt: bindings.rt, c: snapshot, compiledView: c, independentInstances: bindings.independentInstances}
	if !standaloneBareImage && bindings.moduleIdentity {
		m.identity.Store(&moduleIdentityToken{})
	}
	// Generated bare images use the linked import diagnostics.
	if moduleImportsBuilt && !standaloneBareImage {
		m.describeImports(bindings, snapshot.declaredImportCount())
	}
	return m, nil
}

func (m *Module) describeImports(bindings moduleBindings, importCount int) {
	c := m.c
	m.imports = make([]ImportSpec, 0, importCount)

	funcModuleEnds, tableModuleEnds, memoryModuleEnds, tagModuleEnds, _ := c.importModuleEndSections()
	var capSeen map[Capability]bool
	if pluginRuntimeBuilt {
		capSeen = map[Capability]bool{}
	}
	for i, key := range c.Imports { // function imports, in "module.name" form
		mod, name := splitImportKeyAt(key, importModuleEndAt(funcModuleEnds, i))
		spec := ImportSpec{Module: mod, Name: name, Kind: ImportFunc, Index: i}
		if i < len(c.importFuncSigs) {
			spec.Params = c.importFuncSigs[i].Params
			spec.Results = c.importFuncSigs[i].Results
			if c.importFuncSigs[i].HasTypeIndex {
				if validateFuncSignature(c.importFuncSigs[i], c.Types) == nil {
					spec.ParamTypes, spec.ResultTypes, _ = exactFuncSignatureView(c.importFuncSigs[i], c.Types)
				}
			} else {
				spec.ParamTypes, spec.ResultTypes, _ = exactFuncSignature(c.importFuncSigs[i], c.Types)
			}
		}
		if pluginRuntimeBuilt {
			bindingKey := importBindingMapKey(mod, name)
			meta := lookupPluginImport(bindings.importMeta, bindingKey)
			if _, ok := bindings.imports[bindingKey]; ok && registeredImportMatches(meta, mod, name) {
				spec.Provided = true
			}
			if meta != nil && registeredImportMatches(meta, mod, name) {
				spec.Capability, spec.HasCapability = meta.cap, meta.hasCap
				spec.Docs = meta.docs
				if meta.hasCap && !capSeen[meta.cap] {
					capSeen[meta.cap] = true
					m.reqCaps = append(m.reqCaps, meta.cap)
				}
			}
		}
		m.imports = append(m.imports, spec)
	}
	for i := 0; globalImportsForImage && i < len(c.GlobalImports); i++ {
		gi := c.GlobalImports[i]
		key := importBindingMapKey(gi.Module, gi.Name)
		exact, exactErr := exactValueType(gi.Type, gi.HasValueType, gi.ValueTypeIndex, c.ValueTypes, c.Types)
		m.imports = append(m.imports, ImportSpec{
			Module: gi.Module, Name: gi.Name, Kind: ImportGlobal, Index: i,
			Type: gi.Type, ValueType: exact, HasValueType: exactErr == nil, Mutable: gi.Mutable, Provided: pluginRuntimeBuilt && bindings.imports[key] != nil,
		})
	}
	for i := 0; memoryImportsForImage && i < c.memoryImportCount(); i++ {
		def, _ := c.memoryImportAt(i)
		mod, name := splitImportKeyAt(def.ImportKey, importModuleEndAt(memoryModuleEnds, i))
		m.imports = append(m.imports, ImportSpec{
			Module: mod, Name: name, Kind: ImportMemory, Index: i,
			MemoryMin: def.Min, MemoryMax: def.Max, HasMax: def.HasMax, Addr64: def.Addr64, Shared: def.Shared,
			Provided: pluginRuntimeBuilt && bindings.imports[importBindingMapKey(mod, name)] != nil,
		})
	}
	for i := 0; tableImportsForImage && i < c.tableImportCount(); i++ {
		def, _ := c.tableImportAt(i)
		mod, name := splitImportKeyAt(def.Key, importModuleEndAt(tableModuleEnds, i))
		exact, exactErr := exactValueType(def.Type, def.HasValueType, def.ValueTypeIndex, c.ValueTypes, c.Types)
		m.imports = append(m.imports, ImportSpec{
			Module: mod, Name: name, Kind: ImportTable, Index: i,
			Type: def.Type, ValueType: exact, HasValueType: exactErr == nil, Min: def.Min, Max: def.Max, HasMax: def.HasMax, Addr64: def.Addr64,
			Provided: pluginRuntimeBuilt && bindings.imports[importBindingMapKey(mod, name)] != nil,
		})
	}
	if tagImportsForImage && c.memoryDir != nil {
		for i := 0; i < c.tagImportCount(); i++ {
			def := c.memoryDir.exceptionTags()[i]
			mod, name := splitImportKeyAt(def.ImportKey, importModuleEndAt(tagModuleEnds, i))
			sig := c.Types[def.TypeIndex]
			params, _ := valTypesFromDescriptors(sig.Params, c.Types)
			m.imports = append(m.imports, ImportSpec{Module: mod, Name: name, Kind: ImportTag, Index: i, Params: params, ParamTypes: sig.Params, Provided: pluginRuntimeBuilt && bindings.imports[importBindingMapKey(mod, name)] != nil})
		}
	}
}

func (c *Compiled) declaredImportCount() int {
	tableCount := 0
	if tableImportsForImage {
		tableCount = c.tableImportCount()
	}
	memoryCount := 0
	if memoryImportsForImage {
		memoryCount = c.memoryImportCount()
	}
	return len(c.Imports) + len(c.GlobalImports) + memoryCount + tableCount + c.tagImportCount()
}

// registeredImportMatches verifies plugin declaration metadata.
func registeredImportMatches(meta *registeredImport, module, name string) bool {
	return meta == nil || meta.module == module && meta.name == name
}

func (h *hookRegistry) needsModuleIdentity() bool {
	if !pluginRuntimeBuilt || h == nil {
		return false
	}
	return len(h.afterCompile) != 0 || len(h.onModuleClose) != 0 ||
		h.hasInstantiationHooks() ||
		len(h.beforeClose) != 0 || len(h.afterClose) != 0
}

func (m *Module) moduleIdentity() ModuleIdentity {
	if m == nil {
		return ModuleIdentity{}
	}
	return ModuleIdentity{value: m.identity.Load()}
}

// Compiled returns the underlying low-level compiled module.
func (m *Module) Compiled() *Compiled {
	if m == nil {
		return nil
	}
	if m.compiledView != nil {
		return m.compiledView
	}
	return m.c
}

// Exports returns the module's exported function names, sorted.
func (m *Module) Exports() []string {
	if m == nil || m.c == nil {
		return nil
	}
	return m.c.ExportedFunctions()
}

// HasFunctionExport reports whether the module exports a function with name.
func (m *Module) HasFunctionExport(name string) bool {
	if m == nil || m.c == nil {
		return false
	}
	_, ok := m.c.executionView().Exports[name]
	return ok
}

// Imports returns caller-owned snapshots of the module's declared imports with
// plugin-derived metadata. Mutating the result does not affect the Module.
func (m *Module) Imports() []ImportSpec {
	if m == nil {
		return nil
	}
	return cloneImportSpecs(m.imports)
}

// RequiredCapabilities returns the capabilities the module's function imports
// require, deduplicated in first-seen order.
func (m *Module) RequiredCapabilities() []Capability {
	if m == nil {
		return nil
	}
	return append([]Capability(nil), m.reqCaps...)
}

// Metadata returns a deterministic structural summary for inspection/CLI use.
func (m *Module) Metadata() ModuleMetadata {
	if m == nil || m.c == nil {
		return ModuleMetadata{}
	}
	c := m.c
	funcModuleEnds, tableModuleEnds, memoryModuleEnds, _, _ := c.importModuleEndSections()
	functionExports := exportsByIndex(c.Exports, c.NumImports+len(c.Funcs))
	functions := make([]FunctionMetadata, c.NumImports+len(c.Funcs))
	for i := range functions {
		functions[i] = c.functionMetadata(i, functionExports[i], funcModuleEnds)
	}

	globalExports := exportsByIndex(c.GlobalExports, len(c.Globals))
	globals := make([]GlobalMetadata, len(c.Globals))
	for i, def := range c.Globals {
		exact, exactErr := exactValueType(def.Type, def.HasValueType, def.ValueTypeIndex, c.ValueTypes, c.Types)
		globals[i] = GlobalMetadata{Index: i, Type: def.Type, ValueType: exact, HasValueType: exactErr == nil, Mutable: def.Mutable, Exports: globalExports[i]}
		if i < len(c.GlobalImports) {
			globals[i].ImportModule = c.GlobalImports[i].Module
			globals[i].ImportName = c.GlobalImports[i].Name
		}
	}

	tableExports := exportsByIndex(c.tableExports, c.tableCount())
	tables := make([]TableMetadata, c.tableCount())
	for i := range tables {
		def := c.tableDef(i)
		exact, exactErr := exactValueType(c.tableElementType(i), def.HasValueType, def.ValueTypeIndex, c.ValueTypes, c.Types)
		tables[i] = TableMetadata{Index: i, Type: c.tableElementType(i), ValueType: exact, HasValueType: exactErr == nil, Addr64: def.Addr64, Exports: tableExports[i]}
		if imp, ok := c.tableImportAt(i); ok {
			tables[i].ImportModule, tables[i].ImportName = splitImportKeyAt(imp.Key, importModuleEndAt(tableModuleEnds, i))
			tables[i].Min, tables[i].Max, tables[i].HasMax = imp.Min, imp.Max, imp.HasMax
			continue
		}
		def = c.tableDef(i)
		tables[i].Min, tables[i].HasMax = uint64(def.Size), def.HasMax
		if def.HasMax {
			tables[i].Max = def.Max
		}
	}

	memoryExports := exportsByIndex(c.memoryExportMap(), c.memoryCount())
	memories := make([]MemoryMetadata, c.memoryCount())
	for i := range memories {
		def := c.memoryDef(i)
		memories[i] = MemoryMetadata{Index: i, Min: def.Min, Max: def.Max, HasMax: def.HasMax, Addr64: def.Addr64, Shared: def.Shared, Exports: memoryExports[i]}
		if def.ImportKey != "" {
			memories[i].ImportModule, memories[i].ImportName = splitImportKeyAt(def.ImportKey, importModuleEndAt(memoryModuleEnds, i))
		}
	}

	return ModuleMetadata{
		ExportedFuncs:        c.ExportedFunctions(),
		Types:                cloneDefinedTypeDescriptors(c.Types),
		ExportedGlobals:      c.ExportedGlobals(),
		ExportedTables:       sortedKeys(c.tableExports),
		ExportedMemories:     sortedKeys(c.memoryExportMap()),
		FuncImportCount:      len(c.Imports),
		RequiredFeatures:     compiledStructuralRequiredFeatures(c),
		RequiredCapabilities: m.RequiredCapabilities(),
		Functions:            functions,
		Globals:              globals,
		Tables:               tables,
		Memories:             memories,
		Tags:                 c.tagMetadata(false),
	}
}

// FunctionExports returns metadata for exported functions in function-index
// order. Export names are sorted within each function.
func (m *Module) FunctionExports() []FunctionMetadata {
	if m == nil || m.c == nil || len(m.c.Exports) == 0 {
		return nil
	}
	c := m.c
	ends, _, _, _, _ := c.importModuleEndSections()
	exports := make(map[int][]string, len(c.Exports))
	for _, name := range sortedKeys(c.Exports) {
		index := c.Exports[name]
		if index >= 0 && index < c.NumImports+len(c.Funcs) {
			exports[index] = append(exports[index], name)
		}
	}
	indices := make([]int, 0, len(exports))
	for index := range exports {
		indices = append(indices, index)
	}
	for i := 1; i < len(indices); i++ {
		x := indices[i]
		j := i - 1
		for j >= 0 && indices[j] > x {
			indices[j+1] = indices[j]
			j--
		}
		indices[j+1] = x
	}
	functions := make([]FunctionMetadata, 0, len(indices))
	for _, index := range indices {
		functions = append(functions, c.functionMetadata(index, exports[index], ends))
	}
	return functions
}

func (c *Compiled) functionMetadata(index int, exports []string, importEnds []uint64) FunctionMetadata {
	f := FunctionMetadata{Index: index, Exports: exports}
	var sig FuncSig
	if index < c.NumImports {
		if index < len(c.Imports) {
			f.ImportModule, f.ImportName = splitImportKeyAt(c.Imports[index], importModuleEndAt(importEnds, index))
		}
		if index >= len(c.importFuncSigs) {
			return f
		}
		sig = c.importFuncSigs[index]
	} else {
		sig = c.Funcs[index-c.NumImports]
	}
	f.Params = append([]ValType(nil), sig.Params...)
	f.Results = append([]ValType(nil), sig.Results...)
	f.ParamTypes, f.ResultTypes, _ = exactFuncSignature(sig, c.Types)
	return f
}

// TagExports returns metadata for exported exception tags in tag-index order.
// Export names are sorted within each tag.
func (m *Module) TagExports() []TagMetadata {
	if m == nil || m.c == nil {
		return nil
	}
	return m.c.tagMetadata(true)
}

func (c *Compiled) tagMetadata(exportedOnly bool) []TagMetadata {
	if c.memoryDir == nil || len(c.memoryDir.exceptionTags()) == 0 || exportedOnly && len(c.memoryDir.exceptionTagExports()) == 0 {
		return nil
	}
	_, _, _, ends, _ := c.importModuleEndSections()
	exports := exportsByIndex(c.memoryDir.exceptionTagExports(), len(c.memoryDir.exceptionTags()))
	count := len(c.memoryDir.exceptionTags())
	if exportedOnly && len(c.memoryDir.exceptionTagExports()) < count {
		count = len(c.memoryDir.exceptionTagExports())
	}
	tags := make([]TagMetadata, 0, count)
	for i, tag := range c.memoryDir.exceptionTags() {
		if exportedOnly && len(exports[i]) == 0 {
			continue
		}
		md := TagMetadata{Index: i, TypeIndex: tag.TypeIndex, Exports: exports[i]}
		if tag.ImportKey != "" {
			md.ImportModule, md.ImportName = splitImportKeyAt(tag.ImportKey, importModuleEndAt(ends, i))
		}
		if int(tag.TypeIndex) < len(c.Types) && c.Types[tag.TypeIndex].Kind == CompositeTypeFunction {
			md.Params, _ = valTypesFromDescriptors(c.Types[tag.TypeIndex].Params, c.Types)
		}
		tags = append(tags, md)
	}
	return tags
}

func exportsByIndex(exports map[string]int, count int) [][]string {
	if count == 0 {
		return nil
	}
	out := make([][]string, count)
	for _, name := range sortedKeys(exports) {
		index := exports[name]
		if index >= 0 && index < count {
			out[index] = append(out[index], name)
		}
	}
	return out
}

// Close ends this runtime-bound module's lifecycle and notifies module-close
// observers exactly once. Modules returned by Runtime.Compile or AdoptModule own
// their Compiled value; Runtime.Module wrappers borrow caller-owned code. Existing
// instances retain executable mappings until they close. Close calls made while
// module-close observers are active return without self-waiting; callers after
// observer completion receive the published final result.
func (m *Module) Close() (err error) {
	if m == nil {
		return nil
	}
	state, owner := m.beginClose()
	if !owner {
		if m.closeCallbacks.Load() != 0 {
			return nil
		}
		<-state.done
		return state.result
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if panicErr, ok := recovered.(error); ok {
				err = joinPrimary(err, fmt.Errorf("wago: module close panicked: %w", panicErr))
			} else {
				err = joinPrimary(err, fmt.Errorf("wago: module close panicked: %v", recovered))
			}
		}
		state.result = err
		close(state.done)
	}()
	return m.closeOwned()
}

func (m *Module) beginClose() (*moduleCloseState, bool) {
	if active := m.closeState.Load(); active != nil {
		return active, false
	}
	candidate := &moduleCloseState{done: make(chan struct{})}
	if m.closeState.CompareAndSwap(nil, candidate) {
		return candidate, true
	}
	return m.closeState.Load(), false
}

func (m *Module) closeOwned() error {
	m.lifeMu.Lock()
	m.closed.Store(true)
	var usesDone <-chan struct{}
	if m.uses != 0 {
		m.usesDone = make(chan struct{})
		usesDone = m.usesDone
	}
	m.lifeMu.Unlock()
	if usesDone != nil {
		<-usesDone
	}

	var errs []error
	if pluginRuntimeBuilt {
		if hooks, end := m.rt.beginModuleCloseCallbacks(); end != nil {
			defer end()
			if len(hooks.onModuleClose) != 0 {
				event := ModuleCloseEvent{Module: moduleView(m)}
				m.closeCallbacks.Add(1)
				for i := len(hooks.onModuleClose) - 1; i >= 0; i-- {
					observer := hooks.onModuleClose[i]
					if err := callHookSafely("ModuleCloseObserver", func() { observer(event) }); err != nil {
						errs = append(errs, err)
					}
				}
				m.closeCallbacks.Add(^uint32(0))
			}
		}
	}
	m.identity.Store(nil)
	if m.ownsCompiled {
		compiled := m.Compiled()
		if compiled != nil {
			errs = append(errs, compiled.Close())
		}
		if m.c != nil && m.c != compiled {
			errs = append(errs, m.c.Close())
		}
	}
	return errors.Join(errs...)
}

// beginUse admits one operation that reads the compiled module. Admission is
// atomic with Close publishing the module's closed state.
func (m *Module) beginUse() bool {
	if m == nil {
		return false
	}
	m.lifeMu.Lock()
	defer m.lifeMu.Unlock()
	if m.closed.Load() {
		return false
	}
	m.uses++
	return true
}

func (m *Module) endUse() {
	m.lifeMu.Lock()
	if m.uses == 0 {
		m.lifeMu.Unlock()
		panic("wago: module use lease underflow")
	}
	m.uses--
	if m.uses == 0 && m.usesDone != nil {
		close(m.usesDone)
		m.usesDone = nil
	}
	m.lifeMu.Unlock()
}

// splitImportKey splits a "module.name" key at the first dot.
func splitImportKey(key string) (module, name string) {
	for i := 0; i < len(key); i++ {
		if key[i] == '.' {
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}

// exactImportModuleEnd encodes one plus the module-name byte length so zero can
// retain the legacy first-dot interpretation for hand-built Compiled values.
func exactImportModuleEnd(module string) uint64 { return uint64(len(module)) + 1 }

func importModuleEndAt(ends []uint64, index int) uint64 {
	if index < 0 || index >= len(ends) {
		return 0
	}
	return ends[index]
}

func splitImportKeyAt(key string, moduleEnd uint64) (module, name string) {
	if validateImportModuleEnd(key, moduleEnd) == nil && moduleEnd != 0 {
		i := int(moduleEnd - 1)
		return key[:i], key[i+1:]
	}
	return splitImportKey(key)
}

func validateImportModuleEnd(key string, moduleEnd uint64) error {
	if moduleEnd == 0 { // Legacy hand-built Compiled metadata.
		return nil
	}
	separator := moduleEnd - 1
	if separator >= uint64(len(key)) || key[separator] != '.' {
		return fmt.Errorf("module-name end %d does not identify the import-key separator", moduleEnd)
	}
	return nil
}

// importModuleEndSections returns exact-name sidecars in their persisted order.
// A false result identifies a legacy hand-built Compiled value or malformed
// private metadata; callers retain the historical first-dot fallback in either
// case, while validation rejects malformed non-empty sidecars.
func (c *Compiled) importModuleEndSections() (functions, tables, memories, tags []uint64, exact bool) {
	if c == nil {
		return nil, nil, nil, nil, false
	}
	var ends []uint64
	if memo := c.loadValidateMemo(); memo != nil {
		ends = memo.importModuleEnds
	}
	functionCount := len(c.Imports)
	tableCount := 0
	if tableImportsForImage {
		tableCount = c.tableImportCount()
	}
	memoryCount := 0
	if memoryImportsForImage {
		memoryCount = c.memoryImportCount()
	}
	tagCount := c.tagImportCount()
	total := functionCount + tableCount + memoryCount + tagCount
	if total == 0 {
		return nil, nil, nil, nil, len(ends) == 0
	}
	if len(ends) != total {
		return nil, nil, nil, nil, false
	}
	tableStart := functionCount
	memoryStart := tableStart + tableCount
	tagStart := memoryStart + memoryCount
	return ends[:tableStart], ends[tableStart:memoryStart], ends[memoryStart:tagStart], ends[tagStart:], true
}

func (c *Compiled) validateImportModuleEnds() error {
	memo := c.loadValidateMemo()
	if memo == nil || len(memo.importModuleEnds) == 0 {
		return nil
	}
	if !moduleImportsBuilt {
		return errors.New("compiled metadata invalid: import names exceed the standalone runtime profile")
	}
	functionEnds, tableEnds, memoryEnds, tagEnds, exact := c.importModuleEndSections()
	if !exact {
		want := len(c.Imports) + c.tagImportCount()
		if memoryImportsForImage {
			want += c.memoryImportCount()
		}
		if tableImportsForImage {
			want += c.tableImportCount()
		}
		return fmt.Errorf("compiled metadata invalid: import module-name ends length %d != non-global import count %d", len(memo.importModuleEnds), want)
	}
	for i, key := range c.Imports {
		if err := validateImportModuleEnd(key, functionEnds[i]); err != nil {
			return fmt.Errorf("compiled metadata invalid: function import %d: %w", i, err)
		}
	}
	if tableImportsForImage {
		for i := range tableEnds {
			def, _ := c.tableImportAt(i)
			if err := validateImportModuleEnd(def.Key, tableEnds[i]); err != nil {
				return fmt.Errorf("compiled metadata invalid: table import %d: %w", i, err)
			}
		}
	}
	if memoryImportsForImage {
		for i := range memoryEnds {
			def, _ := c.memoryImportAt(i)
			if err := validateImportModuleEnd(def.ImportKey, memoryEnds[i]); err != nil {
				return fmt.Errorf("compiled metadata invalid: memory import %d: %w", i, err)
			}
		}
	}
	if tagImportsForImage && c.memoryDir != nil {
		for i := range tagEnds {
			if err := validateImportModuleEnd(c.memoryDir.exceptionTags()[i].ImportKey, tagEnds[i]); err != nil {
				return fmt.Errorf("compiled metadata invalid: tag import %d: %w", i, err)
			}
		}
	}
	return nil
}
