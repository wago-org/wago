// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone

package wago

import (
	"encoding/binary"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	wruntime "github.com/wago-org/wago/src/core/runtime"
	goruntime "runtime"
	"slices"
	"sync/atomic"
	"unsafe"
)

// directLazyState coalesces the per-module runtime structs for direct-lazy
// compilation into a single heap allocation so cold starts touch one mspan
// size class instead of six. snapshot is placed first so runtime.SetFinalizer
// on &state.snapshot targets offset 0 of the allocation.
type directLazyState struct {
	snapshot  Compiled
	codeCache compiledCodeCache
	memo      validateMemo
	memoryDir compiledMemoryDirectory
	pre       preallocLazyInstance
	indexes   compiledCacheIndexes
	compact   compactActiveData
	lazyState compiledLazyState
	entryBuf  [16]int
	memDef    [1]memoryDef
}

func directValDesc(t wasm.ValType) (ValueTypeDescriptor, ValType, bool) {
	switch t {
	case wasm.I32:
		return ValueTypeDescriptor{Kind: ValueTypeI32}, ValI32, true
	case wasm.I64:
		return ValueTypeDescriptor{Kind: ValueTypeI64}, ValI64, true
	case wasm.F32:
		return ValueTypeDescriptor{Kind: ValueTypeF32}, ValF32, true
	case wasm.F64:
		return ValueTypeDescriptor{Kind: ValueTypeF64}, ValF64, true
	case wasm.V128:
		return ValueTypeDescriptor{Kind: ValueTypeV128}, ValV128, true
	default:
		return ValueTypeDescriptor{}, 0, false
	}
}

func directTypeDescriptorsPair(m *wasm.Module) ([]DefinedTypeDescriptor, []DefinedTypeDescriptor, bool) {
	n := len(m.Types)
	if n == 0 {
		return nil, nil, true
	}
	totalVal := 0
	for i := range m.Types {
		if len(m.Types[i].SubTypes) != 1 {
			return nil, nil, false
		}
		st := &m.Types[i].SubTypes[0]
		if !st.Final || len(st.Supers) != 0 || st.Comp.Kind != wasm.CompFunc {
			return nil, nil, false
		}
		totalVal += len(st.Comp.Params) + len(st.Comp.Results)
	}
	out := make([]DefinedTypeDescriptor, 2*n)
	vals := make([]ValueTypeDescriptor, 2*totalVal)
	at := 0
	for i := range m.Types {
		ft := &m.Types[i].SubTypes[0].Comp
		pStart := at
		for _, p := range ft.Params {
			d, _, ok := directValDesc(p)
			if !ok {
				return nil, nil, false
			}
			vals[at] = d
			vals[totalVal+at] = d
			at++
		}
		rStart := at
		for _, r := range ft.Results {
			d, _, ok := directValDesc(r)
			if !ok {
				return nil, nil, false
			}
			vals[at] = d
			vals[totalVal+at] = d
			at++
		}
		out[i] = DefinedTypeDescriptor{
			RecGroup: uint32(i),
			Final:    true,
			Kind:     CompositeTypeFunction,
			Params:   vals[pStart:rStart:rStart],
			Results:  vals[rStart:at:at],
		}
		out[n+i] = DefinedTypeDescriptor{
			RecGroup: uint32(i),
			Final:    true,
			Kind:     CompositeTypeFunction,
			Params:   vals[totalVal+pStart : totalVal+rStart : totalVal+rStart],
			Results:  vals[totalVal+rStart : totalVal+at : totalVal+at],
		}
	}
	return out[:n:n], out[n : 2*n : 2*n], true
}

// isDirectLazyCandidate reports whether m can use the compact direct lazy
// compilation finalizer. This is feature-agnostic (works for MVP, SIMD,
// bulk-memory, sign-ext, nontrapping-fptoint, multi-value, tail-call,
// mutable-globals, etc.) and only excludes structural features that require
// the cold full-staging compiler (GC, EH, Threads, MultiMemory, Memory64,
// Table64, imports, tables, elements, start, or guard-paged memory.grow).
func isDirectLazyCandidate(cfg *RuntimeConfig, m *wasm.Module, analysis *wasm.ValidatedModuleAnalysis, requirements *moduleRequirements, features frontend.Features, boundsMode BoundsCheckMode) bool {
	required := requirements.features
	const coldFeatures = CoreFeatureGC | CoreFeatureTypedFunctionReferences | CoreFeatureExceptionHandling |
		CoreFeatureThreads | CoreFeatureMultiMemory | CoreFeatureMemory64 | CoreFeatureTable64 | CoreFeatureReferenceTypes
	if compiledArchitecture == 4 || required&coldFeatures != 0 || required&^cfg.features != 0 ||
		(required.IsEnabled(CoreFeatureSIMD) && !features.SIMD) ||
		(required.IsEnabled(CoreFeatureTailCall) && !features.TailCalls) ||
		m.UsesCompactImports || len(m.Code) == 0 ||
		len(m.Imports) != 0 || m.TableCount() > 1 ||
		m.MemCount() > 1 || m.TagCount() != 0 ||
		analysis.Flags()&wasm.ValidatedFuncUsesRefFunc != 0 {
		return false
	}
	if len(m.Tables) == 1 {
		tt := m.Tables[0].Type
		if m.Tables[0].Init != nil || tt.Limits.Addr64 || tt.Ref != wasm.FuncRef.Ref() || tt.Limits.Min > 1<<20 || (tt.Limits.HasMax && tt.Limits.Max > uint64(maxInt())) {
			return false
		}
		for i := range m.Exports {
			if m.Exports[i].Index.Kind == wasm.ExternTable {
				return false
			}
		}
	}
	if len(m.Elements) != 0 {
		if requirements.elemStateCount != 0 {
			return false
		}
		for i := range m.Elements {
			e := &m.Elements[i]
			if e.Mode.Kind != wasm.ElemActive || e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
				return false
			}
		}
	}
	for _, custom := range m.Customs {
		if custom.Name == "metadata.code.branch_hint" {
			return false
		}
	}
	if m.MemCount() == 1 {
		if mt, ok := m.MemoryType(0); !ok || mt.Limits.Addr64 {
			return false
		}
	}
	for i := range m.Globals {
		if wasm.GlobalValueType(m.Globals[i].Type).Kind() == wasm.ValRef {
			return false
		}
	}
	return true
}

func internDirectValueType(c *Compiled, v ValueTypeDescriptor) uint32 {
	for i := range c.ValueTypes {
		if c.ValueTypes[i] == v {
			return uint32(i)
		}
	}
	idx := uint32(len(c.ValueTypes))
	c.ValueTypes = append(c.ValueTypes, v)
	return idx
}

//go:noinline
func compileDirectLazy(
	cfg *RuntimeConfig,
	wasmBytes []byte,
	m *wasm.Module,
	validationAnalysis *wasm.ValidatedModuleAnalysis,
	requirements *moduleRequirements,
	features frontend.Features,
	workers int,
	boundsMode BoundsCheckMode,
) (*Compiled, bool, error) {
	types, snapTypes, ok := directTypeDescriptorsPair(m)
	if !ok {
		return nil, false, nil
	}
	elide := boundsMode == BoundsChecksSignalsBased
	pressureAt, pressure := compileMemoryPressure(len(wasmBytes))
	compileOptions := railshotCompileOptions{
		BitCountFeatures:     bitCountHostFeaturesSupported(),
		Workers:              workers,
		DeferCodeMapping:     true,
		ImportBindings:       make([]railshotImportBinding, m.ImportedFuncCount()),
		Optimizations:        cfg.optimizations,
		OptimizationSnapshot: cfg.optimizationSnapshot,
		OptimizationDeltas:   cfg.optimizationDeltas,
		ElideBoundsChecks:    elide,
		NoBoundsFacts:        cfg.noDeferBounds,
		Interruptible:        !wruntime.HostInterruptSupported(),
		MemoryPressureAt:     pressureAt,
		MemoryPressure:       pressure,
	}
	setCapturedOptimizationSelection(&compileOptions, cfg)
	railshotConfigureResourceLimits(cfg, &compileOptions)
	if compiledArchitecture == 4 || requirements.features.IsEnabled(CoreFeatureTailCall) {
		railshotConfigureNativeTail(requirements.features, cfg, &compileOptions)
	}
	state := new(directLazyState)
	var lazyState *compiledLazyState
	var err error
	totalBody := 0
	for i := range m.Code {
		totalBody += len(m.Code[i].BodyBytes)
	}
	canDefer := (m.Start == nil || isStartFunctionInfallible(m, int(*m.Start))) && (len(wasmBytes) < 256<<10 || totalBody*2 >= len(wasmBytes))
	if canDefer {
		lazyState, err = initDeferredCompiledLazyState(&state.lazyState, m, compileOptions, validationAnalysis, state.entryBuf[:])
		if err != nil {
			return nil, true, wrapContextError("compile", err)
		}
	} else {
		lazyState, err = newCompiledLazyState(m, compileOptions, validationAnalysis)
		if err != nil {
			return nil, true, wrapContextError("compile", err)
		}
	}
	if lazyState == nil {
		return nil, false, nil
	}
	lazyEntry, lazyInternal := lazyState.entrySlices()
	trapABI := railshotNativeContextTrapABI()
	c := &Compiled{
		nativeContextTrapABI:    trapABI,
		nativeTableContextABI:   trapABI,
		nativeTableReferenceABI: trapABI,
		codeCache:               &state.codeCache,
		validateMemo:            &state.memo,
		memoryDir:               &state.memoryDir,
	}
	state.indexes.lazy = lazyState
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&state.memo.compileIndexes)), unsafe.Pointer(&state.indexes))
	c.Entry = lazyEntry
	c.InternalEntry = lazyInternal
	c.preparedIsolatedTables = lazyState.preparedIsolatedTables()
	c.registerABIDisabled = goruntime.GOARCH == "riscv64" || (cfg.optimizations != nil && !cfg.optimizations["reg-abi"])
	c.Types = types
	c.Exports = make(map[string]int, len(m.Exports))
	c.Names = m.NameSec
	c.hasTableExportMetadata = true
	c.boundsMode = boundsMode
	c.independentInstances = cfg.independentInstances
	if buildfeatures.BulkMemoryOperations != 0 && goruntime.GOOS == "linux" && goruntime.GOARCH == "amd64" && preparedBoundedWrapperSchedulerSupported && requirements.features.IsEnabled(CoreFeatureBulkMemoryOperations) && (cfg.optimizations == nil || cfg.optimizations["prepared-bounded-entry"]) && !compileOptions.Interruptible {
		c.boundedBulkPlans = boundedBulkArgumentPlans(m)
	}
	c.requiredFeatures = requirements.features
	c.core1SegmentPreflight = !features.BulkMemory
	c.codeCache.setNativeStackBytes(cfg.nativeStackBytes)
	state.memo.memoryLimitPages = cfg.maxMemoryPages
	state.memo.maxInstanceMetadataBytes = cfg.maxInstanceMetadataBytes
	state.memo.snapshotLimit = cfg.maxCompiledMetadataBytes
	c.memoryDir.exactExports = true

	// Build Funcs and FuncTypeID directly from already-validated types using
	// doubled backing slices so the frozen snapshot shares no mutable slice cap.
	nFuncs := len(m.FuncTypes)
	funcABIValueCount := 0
	for _, typeIndex := range m.FuncTypes {
		if typeIndex.Rec || uint64(typeIndex.Index) >= uint64(len(types)) {
			_ = lazyState.close()
			return nil, false, nil
		}
		sig := &types[typeIndex.Index]
		funcABIValueCount += len(sig.Params) + len(sig.Results)
	}
	allFuncs := make([]FuncSig, 2*nFuncs)
	c.Funcs = allFuncs[:nFuncs:nFuncs]
	snapFuncs := allFuncs[nFuncs : 2*nFuncs : 2*nFuncs]
	funcABIValues := make([]ValType, 2*funcABIValueCount)
	funcABIAt := 0
	allTypeIDs := make([]uint64, 2*nFuncs)
	c.FuncTypeID = allTypeIDs[:nFuncs:nFuncs]
	snapTypeIDs := allTypeIDs[nFuncs : 2*nFuncs : 2*nFuncs]
	var typeKeys compiledFuncTypeKeyCache
	maxParams, maxResults := 0, 0
	for li, typeIndex := range m.FuncTypes {
		sig := &types[typeIndex.Index]
		pEnd := funcABIAt + len(sig.Params)
		pSlots := 0
		for j, p := range sig.Params {
			vt := ValType(p.Kind)
			funcABIValues[funcABIAt+j] = vt
			funcABIValues[funcABIValueCount+funcABIAt+j] = vt
			if vt == ValV128 {
				pSlots += 2
			} else {
				pSlots++
			}
		}
		if pSlots > maxParams {
			maxParams = pSlots
		}
		rEnd := pEnd + len(sig.Results)
		rSlots := 0
		for j, r := range sig.Results {
			vt := ValType(r.Kind)
			funcABIValues[pEnd+j] = vt
			funcABIValues[funcABIValueCount+pEnd+j] = vt
			if vt == ValV128 {
				rSlots += 2
			} else {
				rSlots++
			}
		}
		if rSlots > maxResults {
			maxResults = rSlots
		}
		c.Funcs[li] = FuncSig{
			Params:       funcABIValues[funcABIAt:pEnd:pEnd],
			Results:      funcABIValues[pEnd:rEnd:rEnd],
			TypeIndex:    typeIndex.Index,
			HasTypeIndex: true,
		}
		snapFuncs[li] = FuncSig{
			Params:       funcABIValues[funcABIValueCount+funcABIAt : funcABIValueCount+pEnd : funcABIValueCount+pEnd],
			Results:      funcABIValues[funcABIValueCount+pEnd : funcABIValueCount+rEnd : funcABIValueCount+rEnd],
			TypeIndex:    typeIndex.Index,
			HasTypeIndex: true,
		}
		funcABIAt = rEnd
		key, ok := typeKeys.key(m, typeIndex.Index)
		if !ok {
			_ = lazyState.close()
			return nil, false, nil
		}
		c.FuncTypeID[li] = key
		snapTypeIDs[li] = key
	}
	c.maxParamSlots = maxParams
	c.maxResultSlots = maxResults

	// Globals (i32/i64/f32/f64/v128 constant initializers).
	var snapGlobals []GlobalDef
	if len(m.Globals) != 0 {
		nGlob := len(m.Globals)
		allGlobals := make([]GlobalDef, 2*nGlob)
		c.Globals = allGlobals[:nGlob:nGlob]
		snapGlobals = allGlobals[nGlob : 2*nGlob : 2*nGlob]
		for i := range m.Globals {
			gDesc, abiType, ok := directValDesc(m.Globals[i].Type.Type)
			if !ok {
				_ = lazyState.close()
				return nil, false, nil
			}
			bits, v128, ok := evalDirectConstValue(m.Globals[i].Init, m.Globals[i].Type.Type)
			if !ok {
				_ = lazyState.close()
				return nil, false, nil
			}
			gd := GlobalDef{
				Type:           abiType,
				ValueTypeIndex: internDirectValueType(c, gDesc),
				HasValueType:   true,
				Mutable:        m.Globals[i].Type.Mutable,
				Bits:           bits,
				V128:           v128,
			}
			c.Globals[i] = gd
			snapGlobals[i] = gd
		}
	}

	// Exports.
	for i := range m.Exports {
		ex := &m.Exports[i]
		switch ex.Index.Kind {
		case wasm.ExternFunc:
			c.Exports[ex.Name] = int(ex.Index.Index)
		case wasm.ExternGlobal:
			if c.GlobalExports == nil {
				c.GlobalExports = make(map[string]int)
			}
			c.GlobalExports[ex.Name] = int(ex.Index.Index)
		case wasm.ExternMem:
			if c.memoryDir.exports == nil && !c.memoryDir.hasSingleExport && ex.Index.Index == 0 {
				c.memoryDir.singleExportName = ex.Name
				c.memoryDir.hasSingleExport = true
			} else {
				if c.memoryDir.exports == nil {
					c.memoryDir.exports = make(map[string]int, 2)
					if c.memoryDir.hasSingleExport {
						c.memoryDir.exports[c.memoryDir.singleExportName] = 0
						c.memoryDir.hasSingleExport = false
					}
				}
				c.memoryDir.exports[ex.Name] = int(ex.Index.Index)
			}
		default:
			_ = lazyState.close()
			return nil, false, nil
		}
	}

	// Table 0 (local non-exported funcref table).
	if len(m.Tables) == 1 {
		tt := m.Tables[0].Type
		c.HasTable = true
		c.TableSize = int(tt.Limits.Min)
		c.TableType = ValFuncRef
		c.TableValueTypeIndex = internDirectValueType(c, ValueTypeDescriptor{
			Kind: ValueTypeReference,
			Ref:  ReferenceTypeDescriptor{Nullable: true, Heap: HeapTypeDescriptor{Abstract: AbstractHeapFunc}},
		})
		c.TableHasValueType = true
		c.TableHasMax = tt.Limits.HasMax
		c.TableMax = tt.Limits.Min
		if tt.Limits.HasMax {
			c.TableMax = tt.Limits.Max
		}
		c.NeedsFuncRefDescs = true
	}

	// Active funcref element segments targeting table 0.
	fastLazyOK := !c.HasStart || c.startInfallible
	if len(m.Elements) != 0 {
		c.Elems = make([]ElemInit, 0, len(m.Elements))
		tableMin := uint64(c.TableSize)
		totalFuncs := uint64(len(c.Funcs))
		for i := range m.Elements {
			e := &m.Elements[i]
			off, _, ok := evalDirectConstValue(e.Mode.Offset, wasm.I32)
			if !ok {
				_ = lazyState.close()
				return nil, false, nil
			}
			var values []RefInit
			if len(e.Kind.Funcs) != 0 {
				values = make([]RefInit, len(e.Kind.Funcs))
				for j, fidx := range e.Kind.Funcs {
					values[j] = RefInit{FuncIndex: uint32(fidx)}
					if uint64(fidx) >= totalFuncs {
						fastLazyOK = false
					}
				}
			}
			if !c.HasTable || off+uint64(len(values)) > tableMin {
				fastLazyOK = false
			}
			c.Elems = append(c.Elems, ElemInit{
				TableIndex: 0,
				RefType:    ValFuncRef,
				Mode:       ElemModeActive,
				Offset:     OffsetInit{Base: uint32(off)},
				Values:     values,
			})
		}
	}

	// Local start function.
	if m.Start != nil {
		c.HasStart = true
		c.StartLocalFunc = int(*m.Start)
		c.startInfallible = isStartFunctionInfallible(m, c.StartLocalFunc)
		if !c.startInfallible {
			fastLazyOK = false
		}
	}

	// Memory 0.
	if len(m.Memories) == 1 {
		def := memoryDefFromWasm(m.Memories[0])
		state.memDef[0] = def
		c.memoryDir.defs = state.memDef[:1:1]
		c.HasMemory = true
		c.MemHasPageSize = def.HasPageSize
		c.MemPageSizeLog2 = def.PageSizeLog2
		if def.Min <= uint64(^uint32(0)) {
			c.MemMinPages = uint32(def.Min)
		}
		if def.effectivePageSizeLog2() == 0 {
			c.MemMaxPages = ^uint32(0)
		} else {
			c.MemMaxPages = 65536
		}
		c.MemHasMax = def.HasMax
		if def.HasMax && def.Max < uint64(c.MemMaxPages) {
			c.MemMaxPages = uint32(def.Max)
		}
		moduleFacts := requirements.moduleFacts
		memory0Observable := len(moduleFacts.MemoryGrowUsed) != 0 && (moduleFacts.MemoryGrowUsed[0] || moduleFacts.MemoryExported[0])
		if !memory0Observable {
			c.MemMaxPages = c.MemMinPages
		}
	}

	// Data segments (active + passive for bulk-memory).
	if requirements.dataStateCount > 0 {
		c.PassiveData = make([]PassiveDataInit, requirements.dataStateCount)
	}
	numData := m.NumDataSegments()
	if numData > 0 {
		activeData := 0
		var totalActiveBytes uint64
		for i := 0; i < numData; i++ {
			d := m.DataSegment(i)
			if d.Mode.Kind != wasm.DataPassive {
				activeData++
				totalActiveBytes += uint64(len(d.Init))
			}
		}
		// For modules with >= 8 active segments, populate state.compact
		// directly from m.DataSegment(i) without allocating a pointer-bearing
		// []DataInit slice. This avoids double-copying on Big Go and eliminates
		// O(N) interior-pointer scanning under TinyGo -gc=precise.
		if activeData >= 8 && totalActiveBytes <= uint64(^uint32(0)) && totalActiveBytes <= uint64(maxInt()) {
			records := make([]compactDataRecord, 0, activeData)
			dense := denseActiveDataEnabled && c.HasMemory && c.memoryImport == "" && c.memoryCount() == 1 && !c.threadedMemory0()
			var baseOff, lastOff uint64
			firstActive := true
			for i := 0; i < numData; i++ {
				d := m.DataSegment(i)
				if d.Mode.Kind == wasm.DataPassive {
					c.PassiveData[i] = PassiveDataInit{Bytes: append([]byte(nil), d.Init...)}
					continue
				}
				if d.Mode.Mem != 0 {
					_ = lazyState.close()
					return nil, false, nil
				}
				off, _, ok := evalDirectConstValue(d.Mode.Offset, wasm.I32)
				if !ok {
					_ = lazyState.close()
					return nil, false, nil
				}
				if !c.HasMemory || off > ^uint64(0)-uint64(len(d.Init)) || off+uint64(len(d.Init)) > uint64(c.MemMinPages)*c.memPageBytes() {
					fastLazyOK = false
				}
				if firstActive {
					baseOff = off
					lastOff = off
					firstActive = false
				}
				if dense {
					if off < lastOff {
						dense = false
					} else {
						lastOff = off + uint64(len(d.Init))
					}
				}
				records = append(records, compactDataRecord{memoryIndex: 0, offset: uint32(off), end: uint32(len(d.Init))})
			}
			span := lastOff - baseOff
			recordSavings := uint64(len(records)) * uint64(unsafe.Sizeof(DataInit{})-unsafe.Sizeof(compactDataRecord{}))
			useDense := dense && totalActiveBytes != 0 && span <= uint64(^uint32(0)) && span <= uint64(maxInt()) &&
				span-totalActiveBytes <= min(totalActiveBytes/8+4096, recordSavings)
			allocSize := int(totalActiveBytes)
			if useDense {
				allocSize = int(span)
			}
			nativeData := goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux"
			var data []byte
			var arena *wruntime.Arena
			if nativeData && allocSize >= minLargeActiveDataBytes {
				if a, err := wruntime.NewArena(allocSize); err == nil {
					arena = a
					data = a.AllocNoZero(allocSize)
					if useDense {
						clear(data)
					}
				}
			}
			if data == nil {
				data = make([]byte, allocSize)
			}
			nextOff := 0
			ri := 0
			for i := 0; i < numData; i++ {
				d := m.DataSegment(i)
				if d.Mode.Kind == wasm.DataPassive {
					continue
				}
				start := nextOff
				if useDense {
					start = int(uint64(records[ri].offset) - baseOff)
				}
				end := start + len(d.Init)
				copy(data[start:end], d.Init)
				records[ri].start = uint32(start)
				records[ri].end = uint32(end)
				nextOff = end
				ri++
			}
			state.compact = compactActiveData{
				records:     records,
				bytes:       data,
				arena:       arena,
				dense:       useDense,
				denseOffset: uint32(baseOff),
			}
			if arena != nil {
				state.compact.nativePayloadSize = allocSize
			}
			c.compactData = &state.compact
		} else {
			c.Data = make([]DataInit, 0, activeData)
			for i := 0; i < numData; i++ {
				d := m.DataSegment(i)
				if d.Mode.Kind == wasm.DataPassive {
					c.PassiveData[i] = PassiveDataInit{Bytes: append([]byte(nil), d.Init...)}
					continue
				}
				if d.Mode.Mem != 0 {
					_ = lazyState.close()
					return nil, false, nil
				}
				off, _, ok := evalDirectConstValue(d.Mode.Offset, wasm.I32)
				if !ok {
					_ = lazyState.close()
					return nil, false, nil
				}
				if !c.HasMemory || off > ^uint64(0)-uint64(len(d.Init)) || off+uint64(len(d.Init)) > uint64(c.MemMinPages)*c.memPageBytes() {
					fastLazyOK = false
				}
				c.Data = append(c.Data, DataInit{
					MemoryIndex: 0,
					Offset:      OffsetInit{Base: uint32(off)},
					Bytes:       d.Init,
				})
			}
		}
	}

	if c.HasStart && !c.StartIsImport && !c.startInfallible {
		if err := lazyState.ensureCompiledStart(c.StartLocalFunc); err != nil {
			_ = lazyState.close()
			if state.compact.arena != nil {
				_ = state.compact.arena.Close()
				state.compact.arena = nil
				state.compact.bytes = nil
			}
			return nil, true, wrapContextError("compile", err)
		}
	}
	lazyState.trimAfterMetadata(m)
	if guardPageBuilt && cfg.boundsChecks == BoundsChecksSignalsBased {
		c.codeCache.flags |= compiledCacheGuardMemory
	}
	if buildfeatures.TailCall != 0 && features.TailCalls || features.TypedTailCalls {
		c.codeCache.stagedFeatures |= CoreFeatureTailCall
	}
	installCompilerCompiledFinalizer(c)
	m.DropPostMetadataRetainedData()
	lazyState.compactCode(wasmBytes)
	if cfg.maxCompiledMetadataBytes == 0 && len(wasmBytes) < 4<<20 {
		published, err := publishDirectLazyCompiledBundle(c, state, snapTypes, snapFuncs, snapTypeIDs, snapGlobals, fastLazyOK)
		return published, true, err
	}
	published, err := publishCompilerCompiled(c)
	if state.compact.arena != nil {
		_ = state.compact.arena.Close()
		state.compact.arena = nil
		state.compact.bytes = nil
		c.compactData = nil
	}
	return published, true, err
}

// publishDirectLazyCompiledBundle is the lock-free, defer-free, zero-wrapper
// publication fast path for directLazyState modules. It populates
// state.snapshot in-place using pre-allocated disjoint slices while preserving
// full metadata immutability.
func publishDirectLazyCompiledBundle(
	c *Compiled,
	state *directLazyState,
	snapTypes []DefinedTypeDescriptor,
	snapFuncs []FuncSig,
	snapTypeIDs []uint64,
	snapGlobals []GlobalDef,
	fastLazyOK bool,
) (*Compiled, error) {
	indexes := &state.indexes
	indexes.valueTypeIndex = nil
	if indexes.pendingFinalizer != nil {
		indexes.pendingFinalizer = c
	}
	memo := &state.memo
	nativeData := goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux"

	snapshot := &state.snapshot
	*snapshot = *c
	snapshot.Funcs = snapFuncs
	snapshot.Types = snapTypes
	if len(c.ValueTypes) != 0 {
		snapshot.ValueTypes = slices.Clone(c.ValueTypes)
	}
	snapshot.Exports = cloneExportMap(c.Exports)
	if nameSectionForImage {
		snapshot.Names = cloneCompiledNames(c.Names)
	} else {
		snapshot.Names = nil
	}
	snapshot.Globals = snapGlobals
	snapshot.GlobalExports = cloneExportMap(c.GlobalExports)
	snapshot.FuncTypeID = snapTypeIDs
	if len(c.Elems) != 0 {
		var elems packedCloneStorage[ElemInit]
		elems.values = make([]ElemInit, len(c.Elems))
		refCount := 0
		for i := range c.Elems {
			refCount += len(c.Elems[i].Values)
		}
		var refInits packedCloneStorage[RefInit]
		if refCount > 0 {
			refInits.values = make([]RefInit, refCount)
		}
		var emptyBytes packedCloneStorage[byte]
		snapshot.Elems = cloneCompiledElems(c.Elems, &elems, &refInits, &emptyBytes)
	}
	if c.compactData != nil {
		snapshot.Data = nil
		snapshot.compactData = c.compactData
	} else if plan, compact := planCompactActiveData(c); compact {
		snapshot.Data = nil
		snapshot.compactData = &state.compact
		cloneCompactActiveData(snapshot.compactData, c, plan, nativeData)
	} else {
		snapshot.compactData = nil
		if len(c.Data) != 0 {
			snapshot.Data = slices.Clone(c.Data)
			totalBytes := 0
			for i := range c.Data {
				totalBytes += len(c.Data[i].Bytes)
			}
			var payload packedCloneStorage[byte]
			if totalBytes > 0 {
				payload.values = make([]byte, totalBytes)
			}
			for i := range snapshot.Data {
				snapshot.Data[i].Bytes = payload.clone(c.Data[i].Bytes)
			}
		}
	}
	if len(c.PassiveData) != 0 {
		snapshot.PassiveData = slices.Clone(c.PassiveData)
		totalBytes := 0
		for i := range c.PassiveData {
			totalBytes += len(c.PassiveData[i].Bytes)
		}
		var payload packedCloneStorage[byte]
		if totalBytes > 0 {
			payload.values = make([]byte, totalBytes)
		}
		for i := range snapshot.PassiveData {
			snapshot.PassiveData[i].Bytes = payload.clone(c.PassiveData[i].Bytes)
		}
	}

	snapshotBytes, err := snapshotMetadataBytes(snapshot, 0)
	if err != nil {
		if state.compact.arena != nil {
			_ = state.compact.arena.Close()
			state.compact.arena = nil
			state.compact.bytes = nil
		}
		return nil, joinPrimary(err, c.Close())
	}
	memo.snapshotBytes = snapshotBytes
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&memo.execution)), unsafe.Pointer(snapshot))
	memo.compilerTrusted = true
	if fastLazyOK && !codeProfileEnabled && functionCodeForImage && jobMemoryForImage && memoriesForImage && arenaForImage &&
		!standaloneBareImage && !standaloneStopsBeforeInstance && buildfeatures.StandaloneUnboundTagImport == "" &&
		memo.memoryLimitPages == 0 && memo.maxInstanceMetadataBytes == 0 {
		if _, err1 := wruntime.SlotBytes(snapshot.maxParamSlots); err1 == nil {
			if _, err2 := wruntime.SlotBytes(snapshot.maxResultSlots); err2 == nil {
				maxResultSlots := snapshot.maxResultSlots
				memo.fastLazyMaxResultSlots = maxResultSlots
				memo.fastLazyEligible = true
				memo.fastLazySyncMode = syncHostControlForImage && snapshot.needsPublicFuncrefHostReentry()
				pre := &state.pre
				pre.inst.c = snapshot
				pre.inst.ownsMem = true
				if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" &&
					snapshot.boundsMode == BoundsChecksSignalsBased && snapshot.HasMemory && snapshot.MemMaxPages > snapshot.MemMinPages {
					pre.inst.guardCommitPages = snapshot.MemMinPages + 1
				}
				if maxResultSlots > 0 {
					if maxResultSlots <= len(pre.inst.resultInline) {
						pre.inst.resultVals = pre.inst.resultInline[:maxResultSlots:maxResultSlots]
					} else {
						pre.inst.resultVals = make([]uint64, maxResultSlots)
					}
				}
				flags := executionFlagLazyBacking
				if snapshot.independentInstances {
					flags |= executionFlagIndependent
				}
				pre.lazy.mappingOwner = c
				pre.inst.lazyBacking.Store(&pre.lazy)
				pre.inst.executionFlags.Store(flags)
				memo.preallocLazy.Store(pre)
				warmFastInstantiatePath()
			}
		}
	} else if fastLazyOK {
		c.computeFastLazyEligibility(memo, snapshot)
	}
	if snapshot.compactData != nil && snapshot.compactData.arena != nil && indexes.pendingFinalizer != nil {
		indexes.pendingFinalizer = nil
		goruntime.SetFinalizer(c, finalizeCompiled)
	}
	return c, nil
}

func compileWithFrontendFeaturesAndInstructions(cfg *RuntimeConfig, wasmBytes []byte, features frontend.Features, instructions pluginInstructions) (*Compiled, error) {
	railshotConfigureFrontendTable64(&features)
	if cfg.maxModuleBytes != 0 && uint64(len(wasmBytes)) > cfg.maxModuleBytes {
		return nil, &wruntime.ResourceLimitError{
			Resource:  "module bytes",
			Scope:     "compile",
			Requested: uint64(len(wasmBytes)),
			Limit:     cfg.maxModuleBytes,
		}
	}
	// Fast path for pure Wasm 1.0 (MVP) modules with lazy compilation enabled
	// and no plugins/profiling/staging. Keeps hot compile instructions on a few
	// contiguous pages instead of faulting cold GC/EH/Threads/Table64 paths.
	if lazyCompilationSupported && cfg.lazyCompilation && cfg.functionWorkers <= 1 &&
		!codeProfileEnabled && cfg.codeProfile == nil && !codegen.SourceChecks &&
		!hasPluginInstructions(instructions) && cfg.maxNativeCodeBytes == 0 && !cfg.gcCodeTelemetry {
		return compileWithFrontendFeaturesFastPath(cfg, wasmBytes, features, instructions)
	}
	return compileWithFrontendFeaturesAndInstructionsFull(cfg, wasmBytes, features, instructions)
}

//go:noinline
func compileWithFrontendFeaturesFastPath(cfg *RuntimeConfig, wasmBytes []byte, features frontend.Features, instructions pluginInstructions) (*Compiled, error) {
	validationFeatures := wasm.ValidationFeatures{
		CompactImports:       features.CompactImports || features.MultiMemory,
		MultiMemory:          features.MultiMemory,
		ExtendedConstGlobals: features.ExtendedConstGlobals,
		GCConstExpr:          features.GCStructProducts || features.GCArrayProducts || features.GCI31Products,
		CustomPageSizes:      features.CustomPageSizes,
		StackSwitching:       features.StackSwitching,
	}
	var validationAnalysis wasm.ValidatedModuleAnalysis
	validationLimits := wasm.ValidationLimits{MaxFunctionLocals: cfg.maxFunctionLocals, MaxMemoriesPerModule: cfg.maxMemoriesPerModule}
	decodeFeatures := wasm.ValidationFeatures{MultiMemory: features.MultiMemory}
	m, deferredSyntax, err := decodeCompilerSource(wasmBytes, decodeFeatures, nil)
	if err != nil {
		return nil, wrapContextError("decode", err)
	}
	workers := functionWorkersForModule(m, cfg.functionWorkers)
	if err := wasm.ValidateModuleWithAnalysis(m, validationFeatures, workers, validationLimits, &validationAnalysis); err != nil {
		if deferredSyntax {
			if _, syntaxErr := wasm.DecodeModuleWithFeatures(wasmBytes, decodeFeatures); syntaxErr != nil {
				return nil, wrapContextError("decode", syntaxErr)
			}
		}
		requirements := analyzeModuleRequirements(m)
		narrowFrontendFeatures(&features, requirements.features)
		if unsupported := frontend.RejectUnsupportedWithFeatures(m, features); unsupported != nil && isUnsupportedProposalError(unsupported) {
			return nil, wrapContextError("compile", unsupported)
		}
		return nil, wrapContextError("validate", err)
	}
	if moduleUsesStackSwitching(m) {
		return compileStackSwitchingModule(cfg, wasmBytes, m)
	}
	var requirements moduleRequirements
	analyzeModuleRequirementsWithValidationInto(m, &validationAnalysis, &requirements)
	if buildfeatures.Custom {
		required := requirements.features
		if m.UsesCompactImports {
			required |= CoreFeatureCompactImports
		}
		if err := checkCompiledFeatures(required); err != nil {
			return nil, err
		}
	}
	narrowFrontendFeatures(&features, requirements.features)
	boundsMode := effectiveCompileBoundsMode(cfg.boundsChecks, m)
	skipDirectLazyForGCOpt := buildfeatures.GC != 0 && requirements.features.IsEnabled(CoreFeatureGC) && cfg.features.IsEnabled(CoreFeatureGC) &&
		validationAnalysis.Flags()&(wasm.ValidatedFuncHasDirectCall|wasm.ValidatedFuncHasLoop) != 0 && supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH)
	if !skipDirectLazyForGCOpt && isDirectLazyCandidate(cfg, m, &validationAnalysis, &requirements, features, boundsMode) {
		if compiled, handled, err := compileDirectLazy(cfg, wasmBytes, m, &validationAnalysis, &requirements, features, workers, boundsMode); handled {
			return compiled, err
		}
	}
	return compileWithValidatedModuleFull(cfg, wasmBytes, m, &validationAnalysis, &requirements, features, validationFeatures, workers, instructions)
}

func evalDirectConstValue(e wasm.Expr, want wasm.ValType) (uint64, V128, bool) {
	body := e.BodyBytes
	if len(body) == 0 {
		return 0, V128{}, false
	}
	// Fast zero-alloc path for i32.const <u32/i32 LEB128> end (covers 99.9% of
	// active data/element segment offsets and avoids wasm.NewReader heap
	// allocation under TinyGo -opt=z).
	if want == wasm.I32 && body[0] == 0x41 && len(body) >= 3 && body[len(body)-1] == 0x0b {
		n := len(body)
		if n == 3 && body[1] < 0x80 {
			v := int32(body[1])
			if v&0x40 != 0 {
				v |= ^0x7f
			}
			return uint64(uint32(v)), V128{}, true
		}
		if n <= 7 {
			var res uint32
			var shift uint
			ok := true
			for i := 1; i < n-1; i++ {
				b := body[i]
				res |= uint32(b&0x7f) << shift
				shift += 7
				if b < 0x80 {
					if i != n-2 {
						ok = false
					} else if shift < 32 && b&0x40 != 0 {
						res |= ^uint32(0) << shift
					} else if i == 5 && (b&0x78 != 0 && b&0x78 != 0x78) {
						ok = false
					}
					break
				}
				if i == n-2 {
					ok = false
				}
			}
			if ok {
				return uint64(res), V128{}, true
			}
		}
	}
	if len(body) != 0 {
		r := wasm.NewReader(body)
		op, err := r.Byte()
		if err != nil {
			return 0, V128{}, false
		}
		var bits uint64
		var v128 V128
		switch op {
		case 0x41: // i32.const
			if want != wasm.I32 {
				return 0, V128{}, false
			}
			v, err := r.I32()
			if err != nil {
				return 0, V128{}, false
			}
			bits = uint64(uint32(v))
		case 0x42: // i64.const
			if want != wasm.I64 {
				return 0, V128{}, false
			}
			v, err := r.I64()
			if err != nil {
				return 0, V128{}, false
			}
			bits = uint64(v)
		case 0x43: // f32.const
			if want != wasm.F32 {
				return 0, V128{}, false
			}
			v, err := r.LEU32()
			if err != nil {
				return 0, V128{}, false
			}
			bits = uint64(v)
		case 0x44: // f64.const
			if want != wasm.F64 {
				return 0, V128{}, false
			}
			v, err := r.LEU64()
			if err != nil {
				return 0, V128{}, false
			}
			bits = v
		case 0xfd: // SIMD prefix: v128.const (0x0c)
			if want != wasm.V128 {
				return 0, V128{}, false
			}
			sub, err := r.U32()
			if err != nil || sub != 0x0c {
				return 0, V128{}, false
			}
			lo, err := r.LEU64()
			if err != nil {
				return 0, V128{}, false
			}
			hi, err := r.LEU64()
			if err != nil {
				return 0, V128{}, false
			}
			binary.LittleEndian.PutUint64(v128[0:8], lo)
			binary.LittleEndian.PutUint64(v128[8:16], hi)
		default:
			return 0, V128{}, false
		}
		end, err := r.Byte()
		if err != nil || end != 0x0b || r.BytesLeft() != 0 {
			return 0, V128{}, false
		}
		return bits, v128, true
	}
	return 0, V128{}, false
}
