// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	goruntime "runtime"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// publishCompilerCompiled freezes the execution view of a freshly compiled
// module before returning it to the caller, then hands out the canonical
// ownership.
func publishCompilerCompiled(c *Compiled) (*Compiled, error) {
	indexes := c.loadCompileIndexes()
	if indexes != nil {
		indexes.valueTypeIndex = nil
	}
	published := c
	if indexes != nil && indexes.pendingFinalizer != nil {
		indexes.pendingFinalizer = published
	}
	snapshot, err := freezeCompiledWithNativeData(published, 0, goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux")
	if err != nil {
		return nil, joinPrimary(err, published.Close())
	}
	if memo := published.loadValidateMemo(); memo != nil {
		memo.compilerTrusted = true
		published.computeFastLazyEligibility(memo, snapshot)
	}
	if snapshot.compactData != nil && snapshot.compactData.arena != nil && indexes != nil && indexes.pendingFinalizer != nil {
		indexes.pendingFinalizer = nil
		setCompiledFinalizer(published, finalizeCompiled)
	}
	return published, nil
}

// publishDirectLazyCompiled is the lock-free, defer-free publication fast path
// for freshly constructed direct-lazy modules whose metadata is well under the
// default snapshot limit.
func publishDirectLazyCompiled(c *Compiled, fastLazyOK bool) (*Compiled, error) {
	indexes := c.loadCompileIndexes()
	if indexes != nil {
		indexes.valueTypeIndex = nil
		if indexes.pendingFinalizer != nil {
			indexes.pendingFinalizer = c
		}
	}
	c.ensureCodeCache()
	memo := c.loadValidateMemo()
	if memo == nil {
		memo = &validateMemo{}
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&c.validateMemo)), unsafe.Pointer(memo))
	}
	nativeData := goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux"
	snapshot := cloneCompiledMetadataWithDataPolicy(c, true, nativeData)
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&memo.execution)), unsafe.Pointer(snapshot))
	memo.compilerTrusted = true
	if fastLazyOK && !codeProfileEnabled && functionCodeForImage && jobMemoryForImage && memoriesForImage && arenaForImage &&
		!standaloneBareImage && !standaloneStopsBeforeInstance && buildfeatures.StandaloneUnboundTagImport == "" &&
		memo.memoryLimitPages == 0 && memo.maxInstanceMetadataBytes == 0 {
		if _, err1 := runtime.SlotBytes(snapshot.maxParamSlots); err1 == nil {
			if _, err2 := runtime.SlotBytes(snapshot.maxResultSlots); err2 == nil {
				maxResultSlots := snapshot.maxResultSlots
				memo.fastLazyMaxResultSlots = maxResultSlots
				memo.fastLazyEligible = true
				memo.fastLazySyncMode = false
				pre := &preallocLazyInstance{}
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
	if snapshot.compactData != nil && snapshot.compactData.arena != nil && indexes != nil && indexes.pendingFinalizer != nil {
		indexes.pendingFinalizer = nil
		setCompiledFinalizer(c, finalizeCompiled)
	}
	return c, nil
}

// freezeExecution captures metadata before compiler/loader publication, or on
// the first use of a hand-built Compiled. Code ownership and validation are
// shared. Mutable public metadata is deeply copied.
func (c *Compiled) freezeExecution(limit uint64) (*Compiled, error) {
	return freezeCompiledWithNativeData(c, limit, false)
}

func freezeCompiledWithNativeData(c *Compiled, limit uint64, nativeData bool) (*Compiled, error) {
	if c == nil {
		return nil, fmt.Errorf("compiled module is nil")
	}
	c.ensureCodeCache()
	c.codeCache.mu.Lock()
	defer c.codeCache.mu.Unlock()
	memo := c.loadValidateMemo()
	if memo == nil {
		memo = &validateMemo{}
		atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&c.validateMemo)), unsafe.Pointer(memo))
	}
	if c.codeCache.closed {
		return nil, fmt.Errorf("compiled module is closed")
	}
	if limit == 0 {
		limit = memo.snapshotLimit
	}
	limit = normalizeSnapshotLimit(limit)
	size := memo.snapshotBytes
	snapshot := memo.executionView()
	if (standaloneBareImage || snapshot != nil) && size > limit {
		return nil, snapshotLimitError(limit)
	}
	if snapshot != nil {
		return snapshot, nil
	}
	if !nameSectionForImage && c.Names != nil {
		return nil, fmt.Errorf("compiled metadata invalid: name section exceeds the standalone runtime profile")
	}
	if standaloneBareImage {
		// The compiler sizes the snapshot for this image before emitting it.
		// A generated image without that size cannot satisfy the quota.
		if size == 0 {
			return nil, fmt.Errorf("compiled metadata invalid: standalone snapshot size is missing")
		}
		if err := c.validateCompactData(); err != nil {
			return nil, err
		}
		// The generated launcher privately owns the image and its metadata.
		// Keep the execution header separate from the finalizable code owner.
		snapshot = new(Compiled)
		*snapshot = *c
	} else {
		var plan compiledClonePlan
		var err error
		size, err = planCompiledSnapshot(c, limit, &plan)
		if err != nil {
			return nil, err
		}
		snapshot = cloneCompiledMetadataFromPlan(c, plan, nativeData)
	}
	if compiledArchitecture == 4 {
		if err := railshotInitializeExecutionSnapshot(snapshot); err != nil {
			return nil, joinPrimary(err, snapshot.closeNativeActiveData())
		}
	}
	memo.snapshotBytes = size
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&memo.execution)), unsafe.Pointer(snapshot))
	return snapshot, nil
}

func (memo *validateMemo) executionView() *Compiled {
	if memo == nil {
		return nil
	}
	return (*Compiled)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&memo.execution))))
}

func (c *Compiled) executionView() *Compiled {
	if snapshot := c.loadValidateMemo().executionView(); snapshot != nil {
		return snapshot
	}
	return c
}

func cloneCompiledMetadata(c *Compiled) *Compiled {
	return cloneCompiledMetadataWithDataPolicy(c, false, false)
}

func cloneCompiledExecutionMetadata(c *Compiled) *Compiled {
	return cloneCompiledMetadataWithDataPolicy(c, true, false)
}

type compiledClonePlan struct {
	activeData                compactActiveDataPlan
	valTypes, refInits, bytes int
	compactData               bool
}

func cloneCompiledMetadataWithDataPolicy(c *Compiled, compactExecution, nativeData bool) *Compiled {
	var plan compiledClonePlan
	if compactExecution {
		plan.activeData, plan.compactData = planCompactActiveData(c)
	}
	for i := range c.Funcs {
		plan.valTypes += len(c.Funcs[i].Params) + len(c.Funcs[i].Results)
	}
	for i := range c.importFuncSigs {
		plan.valTypes += len(c.importFuncSigs[i].Params) + len(c.importFuncSigs[i].Results)
	}
	countElems := func(elems []ElemInit) {
		for i := range elems {
			plan.bytes += len(elems[i].Offset.Expr)
			plan.refInits += len(elems[i].Values)
			for j := range elems[i].Values {
				plan.bytes += len(elems[i].Values[j].Expr)
			}
		}
	}
	for i := range c.Globals {
		plan.bytes += len(c.Globals[i].InitExpr)
	}
	countElems(c.Elems)
	countElems(c.passiveElems)
	if !plan.compactData {
		if cd := c.compactData; cd != nil {
			for _, r := range cd.records {
				plan.bytes += int(r.end - r.start)
			}
		} else {
			for i := range c.Data {
				plan.bytes += len(c.Data[i].Bytes) + len(c.Data[i].Offset.Expr)
			}
		}
	}
	for i := range c.PassiveData {
		plan.bytes += len(c.PassiveData[i].Bytes)
	}
	return cloneCompiledMetadataFromPlan(c, plan, nativeData)
}

func cloneCompiledMetadataFromPlan(c *Compiled, plan compiledClonePlan, nativeData bool) *Compiled {
	var entries packedCloneStorage[int]
	if !c.usesJITArena() && len(c.Entry)+len(c.InternalEntry) > 0 {
		entries.values = make([]int, len(c.Entry)+len(c.InternalEntry))
	}
	var funcSigs packedCloneStorage[FuncSig]
	if len(c.Funcs) > 0 {
		funcSigs.values = make([]FuncSig, len(c.Funcs))
	}
	var valTypes packedCloneStorage[ValType]
	// Deduplicate private execution-snapshot FuncSig param/result slices by
	// TypeIndex so large modules do not allocate hundreds of thousands of
	// identical ValType entries.
	dedupValTypes := 0
	var seenType []bool
	if len(c.Types) > 0 && len(c.Funcs) > len(c.Types) {
		seenType = make([]bool, len(c.Types))
		for i := range c.Funcs {
			sig := &c.Funcs[i]
			if sig.HasTypeIndex && int(sig.TypeIndex) < len(seenType) {
				if !seenType[sig.TypeIndex] {
					seenType[sig.TypeIndex] = true
					dedupValTypes += len(sig.Params) + len(sig.Results)
				}
			} else {
				dedupValTypes += len(sig.Params) + len(sig.Results)
			}
		}
		if dedupValTypes < plan.valTypes {
			plan.valTypes = dedupValTypes
		} else {
			seenType = nil
		}
	}
	if plan.valTypes > 0 {
		valTypes.values = make([]ValType, plan.valTypes)
	}
	var elems packedCloneStorage[ElemInit]
	if len(c.Elems) > 0 {
		elems.values = make([]ElemInit, len(c.Elems))
	}
	var refInits packedCloneStorage[RefInit]
	if plan.refInits > 0 {
		refInits.values = make([]RefInit, plan.refInits)
	}
	var bytes packedCloneStorage[byte]
	if plan.bytes > 0 {
		bytes.values = make([]byte, plan.bytes)
	}

	shareCompactData := plan.compactData && c.compactData != nil && len(c.Data) == 0 && (!nativeData || c.compactData.arena != nil || plan.activeData.size < minLargeActiveDataBytes)
	var out *Compiled
	if plan.compactData && !shareCompactData {
		owner := &struct {
			compiled Compiled
			data     compactActiveData
		}{compiled: *c}
		out = &owner.compiled
		out.compactData = &owner.data
	} else {
		out = new(Compiled)
		*out = *c
	}
	if c.usesJITArena() {
		out.Entry = c.Entry
		out.InternalEntry = c.InternalEntry
	} else {
		out.Entry = entries.clone(c.Entry)
		out.InternalEntry = entries.clone(c.InternalEntry)
	}
	if seenType != nil {
		out.Funcs = cloneFuncSigsDedup(c.Funcs, len(c.Types), &funcSigs, &valTypes)
	} else {
		out.Funcs = cloneFuncSigs(c.Funcs, &funcSigs, &valTypes)
	}
	out.importFuncSigs = c.importFuncSigs
	out.Types, out.ValueTypes = cloneDefinedTypeDescriptorsAndValues(c.Types, c.ValueTypes)
	if len(c.Imports) != 0 {
		out.Imports = make([]string, len(c.Imports))
		copy(out.Imports, c.Imports)
	}
	out.Exports = cloneExportMap(c.Exports)
	if nameSectionForImage {
		out.Names = cloneCompiledNames(c.Names)
	} else {
		out.Names = nil
	}
	if len(c.GlobalImports) != 0 {
		out.GlobalImports = make([]GlobalImportDef, len(c.GlobalImports))
		copy(out.GlobalImports, c.GlobalImports)
	}
	if len(c.Globals) != 0 {
		out.Globals = make([]GlobalDef, len(c.Globals))
		copy(out.Globals, c.Globals)
	}
	for i := range out.Globals {
		out.Globals[i].InitExpr = bytes.clone(c.Globals[i].InitExpr)
	}
	out.GlobalExports = cloneExportMap(c.GlobalExports)
	if len(c.FuncTypeID) != 0 {
		out.FuncTypeID = make([]uint64, len(c.FuncTypeID))
		copy(out.FuncTypeID, c.FuncTypeID)
	}
	out.Elems = cloneCompiledElems(c.Elems, &elems, &refInits, &bytes)
	out.passiveElems = c.passiveElems
	if shareCompactData {
		out.Data = nil
		c.compactData.refs.Add(1)
		out.compactData = c.compactData
	} else if plan.compactData {
		out.Data = nil
		cloneCompactActiveData(out.compactData, c, plan.activeData, nativeData)
	} else {
		out.compactData = nil
		if c.compactData != nil {
			out.Data = make([]DataInit, c.activeDataCount())
		} else if len(c.Data) != 0 {
			out.Data = make([]DataInit, len(c.Data))
			copy(out.Data, c.Data)
		}
		for i := range out.Data {
			var d DataInit
			if c.compactData == nil {
				d = c.Data[i]
			} else {
				r := c.compactData.records[i]
				d = DataInit{MemoryIndex: r.memoryIndex, Offset: OffsetInit{Base: r.offset}, Bytes: c.compactData.bytes[r.start:r.end:r.end]}
			}
			out.Data[i] = d
			out.Data[i].Bytes = bytes.clone(d.Bytes)
			out.Data[i].Offset.Expr = bytes.clone(d.Offset.Expr)
		}
	}
	if len(c.PassiveData) != 0 {
		out.PassiveData = make([]PassiveDataInit, len(c.PassiveData))
		copy(out.PassiveData, c.PassiveData)
	}
	for i := range out.PassiveData {
		out.PassiveData[i].Bytes = bytes.clone(c.PassiveData[i].Bytes)
	}
	if len(c.GCTypeDescs) != 0 {
		out.GCTypeDescs = make([]gc.TypeDesc, len(c.GCTypeDescs))
		copy(out.GCTypeDescs, c.GCTypeDescs)
		gcFieldCount := 0
		for i := range c.GCTypeDescs {
			gcFieldCount += len(c.GCTypeDescs[i].Fields)
		}
		if gcFieldCount != 0 {
			gcFields := packedCloneStorage[gc.FieldDesc]{values: make([]gc.FieldDesc, gcFieldCount)}
			for i := range out.GCTypeDescs {
				out.GCTypeDescs[i].Fields = gcFields.clone(c.GCTypeDescs[i].Fields)
			}
		}
	}
	return out
}

type packedCloneStorage[T any] struct {
	values []T
	next   int
}

func (p *packedCloneStorage[T]) clone(in []T) []T {
	if in == nil {
		return nil
	}
	if len(in) == 0 {
		return make([]T, 0)
	}
	end := p.next + len(in)
	out := p.values[p.next:end:end]
	copy(out, in)
	p.next = end
	return out
}

func cloneFuncSigs(in []FuncSig, funcs *packedCloneStorage[FuncSig], valTypes *packedCloneStorage[ValType]) []FuncSig {
	out := funcs.clone(in)
	for i := range out {
		out[i].Params = valTypes.clone(in[i].Params)
		out[i].Results = valTypes.clone(in[i].Results)
	}
	return out
}

func cloneFuncSigsDedup(in []FuncSig, nTypes int, funcs *packedCloneStorage[FuncSig], valTypes *packedCloneStorage[ValType]) []FuncSig {
	out := funcs.clone(in)
	type cachedSig struct {
		params, results []ValType
		ready           bool
	}
	cache := make([]cachedSig, nTypes)
	for i := range out {
		sig := &in[i]
		if sig.HasTypeIndex && int(sig.TypeIndex) < nTypes {
			cs := &cache[sig.TypeIndex]
			if !cs.ready {
				cs.params = valTypes.clone(sig.Params)
				cs.results = valTypes.clone(sig.Results)
				cs.ready = true
			}
			out[i].Params = cs.params
			out[i].Results = cs.results
		} else {
			out[i].Params = valTypes.clone(sig.Params)
			out[i].Results = valTypes.clone(sig.Results)
		}
	}
	return out
}

func cloneExportMap(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneCompiledElems(in []ElemInit, elems *packedCloneStorage[ElemInit], refInits *packedCloneStorage[RefInit], bytes *packedCloneStorage[byte]) []ElemInit {
	out := elems.clone(in)
	for i := range out {
		out[i].Offset.Expr = bytes.clone(in[i].Offset.Expr)
		out[i].Values = refInits.clone(in[i].Values)
		for j := range out[i].Values {
			out[i].Values[j].Expr = bytes.clone(in[i].Values[j].Expr)
		}
	}
	return out
}

func cloneCompiledNames(in *wasm.NameSec) *wasm.NameSec {
	if in == nil {
		return nil
	}
	out := *in
	nameCount := len(in.FunctionNames) + len(in.TypeNames) + len(in.TableNames) + len(in.MemoryNames) +
		len(in.GlobalNames) + len(in.ElementNames) + len(in.DataNames) + len(in.TagNames)
	indirectCount := len(in.LocalNames) + len(in.LabelNames) + len(in.FieldNames)
	for _, names := range []wasm.IndirectNameMap{in.LocalNames, in.LabelNames, in.FieldNames} {
		for i := range names {
			nameCount += len(names[i].Names)
		}
	}
	names := packedCloneStorage[wasm.NameAssoc]{values: make([]wasm.NameAssoc, nameCount)}
	indirects := packedCloneStorage[wasm.IndirectNameAssoc]{values: make([]wasm.IndirectNameAssoc, indirectCount)}
	if in.ModuleName != nil {
		name := *in.ModuleName
		out.ModuleName = &name
	}
	out.FunctionNames = names.clone(in.FunctionNames)
	out.TypeNames = names.clone(in.TypeNames)
	out.TableNames = names.clone(in.TableNames)
	out.MemoryNames = names.clone(in.MemoryNames)
	out.GlobalNames = names.clone(in.GlobalNames)
	out.ElementNames = names.clone(in.ElementNames)
	out.DataNames = names.clone(in.DataNames)
	out.TagNames = names.clone(in.TagNames)
	cloneIndirect := func(in wasm.IndirectNameMap) wasm.IndirectNameMap {
		out := indirects.clone(in)
		for i := range out {
			out[i].Names = names.clone(in[i].Names)
		}
		return out
	}
	out.LocalNames = cloneIndirect(in.LocalNames)
	out.LabelNames = cloneIndirect(in.LabelNames)
	out.FieldNames = cloneIndirect(in.FieldNames)
	return &out
}

// Empty internal entries retain the legacy wrapper-only representation. Every
// present directory must cover all local functions. Only fresh compiler output
// may carry the direct-prepared marker; wire offsets are always non-negative.
func (c *Compiled) validateInternalEntries() error {
	if len(c.InternalEntry) != 0 && len(c.InternalEntry) != len(c.Entry) {
		return fmt.Errorf("compiled metadata invalid: InternalEntry length %d != Entry length %d", len(c.InternalEntry), len(c.Entry))
	}
	for i, entry := range c.InternalEntry {
		off := internalEntryOffset(entry)
		if off < 0 || off >= len(c.code) {
			return fmt.Errorf("compiled metadata invalid: InternalEntry[%d] offset %d out of code range %d", i, off, len(c.code))
		}
	}
	return nil
}
