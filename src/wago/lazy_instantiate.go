// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"sync"
	"sync/atomic"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

const executionFlagLazyBacking uint32 = 1 << 31

var lazyInstanceStore = struct {
	mu sync.Mutex
	m  map[*Instance]*lazyInstanceBacking
}{
	m: make(map[*Instance]*lazyInstanceBacking, 8),
}

func (in *Instance) hasLazyBacking() bool {
	return in.executionFlags.Load()&executionFlagLazyBacking != 0
}

func (in *Instance) setLazyBacking(lb *lazyInstanceBacking) {
	if in.rt != nil {
		if pre := in.rt.preallocLazy.Load(); pre != nil && &pre.inst == in {
			for {
				old := in.executionFlags.Load()
				if old&executionFlagLazyBacking != 0 || in.executionFlags.CompareAndSwap(old, old|executionFlagLazyBacking) {
					return
				}
			}
		}
	}
	lazyInstanceStore.mu.Lock()
	if lazyInstanceStore.m == nil {
		lazyInstanceStore.m = make(map[*Instance]*lazyInstanceBacking, 8)
	}
	lazyInstanceStore.m[in] = lb
	lazyInstanceStore.mu.Unlock()
	for {
		old := in.executionFlags.Load()
		if old&executionFlagLazyBacking != 0 || in.executionFlags.CompareAndSwap(old, old|executionFlagLazyBacking) {
			return
		}
	}
}

func (in *Instance) loadLazyBacking() *lazyInstanceBacking {
	if in.rt != nil {
		if pre := in.rt.preallocLazy.Load(); pre != nil && &pre.inst == in {
			return &pre.lazy
		}
	}
	lazyInstanceStore.mu.Lock()
	lb := lazyInstanceStore.m[in]
	lazyInstanceStore.mu.Unlock()
	return lb
}

func (in *Instance) clearLazyBacking() bool {
	if !in.hasLazyBacking() {
		return false
	}
	if in.rt != nil {
		if pre := in.rt.preallocLazy.Load(); pre != nil && &pre.inst == in {
			for {
				old := in.executionFlags.Load()
				if old&executionFlagLazyBacking == 0 {
					return false
				}
				if in.executionFlags.CompareAndSwap(old, old&^executionFlagLazyBacking) {
					return true
				}
			}
		}
	}
	lazyInstanceStore.mu.Lock()
	_, ok := lazyInstanceStore.m[in]
	delete(lazyInstanceStore.m, in)
	lazyInstanceStore.mu.Unlock()
	for {
		old := in.executionFlags.Load()
		if old&executionFlagLazyBacking == 0 || in.executionFlags.CompareAndSwap(old, old&^executionFlagLazyBacking) {
			break
		}
	}
	return ok
}

type preallocLazyInstance struct {
	inst    Instance
	lazy    lazyInstanceBacking
	claimed atomic.Bool
}

// lazyInstanceBacking holds the validated instantiation parameters needed to
// materialize an instance's off-heap native backing (Engine, JobMemory, Arena,
// executable code mapping, and active data/element initialization) on first
// execution or host inspection.
type lazyInstanceBacking struct {
	mu           sync.Mutex
	mappingOwner *Compiled
	opts         InstantiateOptions
	imports      resolvedImports
	err          error
}

func (b *instanceBuilder) canLazyMaterialize(mappingOwner *Compiled, syncMode bool) bool {
	if codeProfileEnabled || !functionCodeForImage || !jobMemoryForImage || !memoriesForImage || !arenaForImage {
		return false
	}
	if standaloneBareImage || standaloneStopsBeforeInstance {
		return false
	}
	c, opts := b.c, b.opts
	if c == nil || mappingOwner == nil {
		return false
	}
	if c.HasStart || c.NeedsFuncRefDescs {
		return false
	}
	if indexes := mappingOwner.loadCompileIndexes(); indexes != nil && indexes.sealCode != nil {
		return false
	}
	if opts.forceSyncHost || opts.afterCreate != nil || opts.beforeStoreRegister != nil || opts.pluginGC != nil || opts.pluginGCImports != nil {
		return false
	}
	if buildfeatures.StandaloneUnboundTagImport != "" {
		return false
	}
	if c.memoryCount() > 1 || c.threadedMemory0() {
		return false
	}
	if c.memoryImport != "" || c.tableImport != "" || len(c.GlobalImports) != 0 || c.tagImportCount() != 0 {
		return false
	}
	if len(c.extraTables) != 0 {
		return false
	}
	if len(c.Imports) != 0 {
		return false
	}
	if collectorRuntimeForImage {
		if compiledArchitecture == 4 || c.requiredFeatures&CoreFeatureGC != 0 {
			return false
		}
		if len(c.GCTypeDescs) != 0 && gc.HasHeapObjectTypes(c.GCTypeDescs) {
			return false
		}
		if cache := c.loadCodeCache(); cache != nil && (cache.gcMetadataFlags != 0 || cache.hasGCObjectProducts()) {
			if cache.hasGCObjectProducts() || cache.gcMetadataFlags&nativeGCMetadataABIMask() != 0 {
				return false
			}
		}
	}
	if gcExternConversionForImage && c.requiredFeatures&CoreFeatureGC != 0 && c.stagedGCStructProduct().requiresExternConversion() {
		return false
	}
	if referenceStoreForImage && opts.store == nil &&
		(c.requiredFeatures&(CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences) != 0 || len(c.GCTypeDescs) != 0) &&
		(c.usesGuestGlobalStoreHelper() || compiledManagedFunctionReachability(c) || compactExternConstructionForImage && compactExternConstructionNeeded(c)) {
		return false
	}
	if exceptionTagsForImage && c.requiredFeatures&CoreFeatureExceptionHandling != 0 && c.memoryDir != nil && len(c.memoryDir.exceptionTags()) != 0 {
		return false
	}
	if c.HasMemory && c.memoryDef(0).Addr64 {
		return false
	}
	// Globals must be pure constant scalar/v128 values so initialization cannot
	// fail or require runtime evaluation during instantiation.
	for i := range c.Globals {
		g := c.Globals[i]
		if g.HasInitGlobal || g.HasInitFunc || len(g.InitExpr) != 0 || isReferenceValType(g.Type) {
			return false
		}
	}
	// Validate active data segment bounds eagerly so OOB traps still fire at
	// Instantiate time, matching the WebAssembly specification.
	if activeDataForImage && c.activeDataCount() > 0 {
		if !c.HasMemory {
			return false
		}
		initialBytes, _ := c.memorySizeBytes()
		if denseActiveDataEnabled && c.compactData != nil && c.compactData.dense {
			start := uint64(c.compactData.denseOffset)
			length := uint64(len(c.compactData.bytes))
			if start > ^uint64(0)-length || start+length > uint64(initialBytes) {
				return false
			}
		} else {
			for seg := 0; seg < c.activeDataCount(); seg++ {
				d := c.activeDataAt(seg)
				if d.MemoryIndex != 0 || d.Offset.needsRuntimeOffset() {
					return false
				}
				off := uint64(d.Offset.Base)
				length := uint64(len(d.Bytes))
				if off > ^uint64(0)-length || off+length > uint64(initialBytes) {
					return false
				}
			}
		}
	}
	// Validate active element segment bounds eagerly so OOB traps still fire at
	// Instantiate time.
	if activeElementsForImage && len(c.Elems) > 0 {
		if !c.HasTable || c.TableAddr64 || c.HasTableInitFunc {
			return false
		}
		tableMin := uint64(c.TableSize)
		for seg := range c.Elems {
			el := c.Elems[seg]
			if el.TableIndex != 0 || el.Offset.needsRuntimeOffset() {
				return false
			}
			base := uint64(el.Offset.Base)
			end := base + uint64(len(el.Values))
			if end < base || end > tableMin {
				return false
			}
		}
	}
	return true
}

func (b *instanceBuilder) tryLazyInstantiate(mappingOwner *Compiled) (*Instance, bool, error) {
	c, opts, imports := b.c, b.opts, b.imports
	if c == nil || len(c.Imports) != 0 || c.HasStart || opts.forceSyncHost {
		return nil, false, nil
	}
	if !opts.hasExecutionPolicy && c.validateMemo != nil {
		if opts.memoryLimitPages == 0 {
			opts.memoryLimitPages = c.validateMemo.memoryLimitPages
		}
		if opts.maxInstanceMetadataBytes == 0 {
			opts.maxInstanceMetadataBytes = c.validateMemo.maxInstanceMetadataBytes
		}
	}
	syncMode := syncHostControlForImage && c.importsRequireSync(imports, opts.forceSyncHost)
	if !b.canLazyMaterialize(mappingOwner, syncMode) {
		return nil, false, nil
	}
	compilerTrusted := c.validateMemo != nil && c.validateMemo.compilerTrusted
	if !compilerTrusted || opts.maxInstanceMetadataBytes != 0 {
		if err := b.validateCompiled(); err != nil {
			return nil, true, err
		}
		if syncMode {
			if _, err := runtime.HostCtrlFrameBytesForSlots(int(c.syncHostSlots)); err != nil {
				return nil, true, wrapContextError("instantiate: synchronous host protocol", err)
			}
		}
		arenaNeed := c.arenaNeedForImports(imports, syncMode)
		if c.memoryCount() == 1 && opts.memoryLimitPages != 0 {
			if arenaNeed > maxInt()-abi.MemoryDirEntryBytes {
				return nil, true, errors.New("instance metadata footprint overflows memory policy directory")
			}
			arenaNeed += abi.MemoryDirEntryBytes
		}
		metadataNeed := arenaNeed
		if hostFunctionImportsBuilt {
			metadataNeed += railshotNativeImportMetadataBytes(c, imports)
			if metadataNeed < arenaNeed {
				return nil, true, errors.New("instance metadata footprint overflows native import certificates")
			}
		}
		if opts.maxInstanceMetadataBytes != 0 && uint64(metadataNeed) > opts.maxInstanceMetadataBytes {
			return nil, true, &runtime.ResourceLimitError{
				Resource:  "instance metadata bytes",
				Scope:     "instance",
				Requested: uint64(metadataNeed),
				Limit:     opts.maxInstanceMetadataBytes,
			}
		}
		// Validate slot sizes eagerly so malformed metadata fails at Instantiate time.
		if _, err := runtime.SlotBytes(c.maxParamSlots); err != nil {
			return nil, true, wrapContextError("compiled metadata invalid", err)
		}
		if _, err := runtime.SlotBytes(c.maxResultSlots); err != nil {
			return nil, true, wrapContextError("compiled metadata invalid", err)
		}
	}
	if err := enforceMemoryPageQuota(c, imports, opts.memoryLimitPages); err != nil {
		return nil, true, err
	}
	// Validate stack size eagerly so invalid stack limits fail at Instantiate time.
	stackBytes := opts.nativeStackBytes
	if stackBytes == 0 {
		stackBytes = c.nativeStackBytes()
	}
	if stackBytes == 0 {
		stackBytes = runtime.DefaultNativeStackBytes
	}
	if stackBytes < runtime.MinNativeStackBytes || stackBytes > runtime.MaxNativeStackBytes || stackBytes&15 != 0 {
		return nil, false, nil
	}

	if err := mappingOwner.retainCodeRef(); err != nil {
		return nil, true, err
	}
	b.releaseModuleUse()

	in := &Instance{
		c:              c,
		ownsMem:        true,
		imports:        imports,
		syncMode:       syncMode,
		rt:             opts.runtime,
		moduleIdentity: opts.moduleIdentity,
	}
	if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" && c.boundsMode == BoundsChecksSignalsBased && c.HasMemory && c.MemMaxPages > c.MemMinPages {
		in.guardCommitPages = c.MemMinPages + 1
	}
	maxResultSlots := 0
	if c.validateMemo != nil && c.validateMemo.compilerTrusted {
		maxResultSlots = c.validateMemo.fastLazyMaxResultSlots
	} else {
		maxResultSlots = c.maxResultSlots
	}
	if maxResultSlots > 0 {
		if maxResultSlots <= len(in.resultInline) {
			in.resultVals = in.resultInline[:maxResultSlots:maxResultSlots]
		} else {
			in.resultVals = make([]uint64, maxResultSlots)
		}
	}
	independentInstances := c.independentInstances
	if opts.hasExecutionPolicy {
		independentInstances = opts.independentInstances
	}
	if c.allowsIndependentInstanceExecution(imports, independentInstances) {
		in.executionFlags.Store(executionFlagIndependent)
	}
	in.setLazyBacking(&lazyInstanceBacking{
		mappingOwner: mappingOwner,
		opts:         opts,
		imports:      imports,
	})
	if opts.origin != InstantiateDirect {
		in.ensurePluginState().origin = opts.origin
	}
	if opts.runtime != nil {
		if err := opts.runtime.attachInstance(in, opts.runtimeReservation); err != nil {
			in.clearLazyBacking()
			c.releaseCode()
			return nil, true, err
		}
	}
	b.success = true
	return in, true, nil
}

func (in *Instance) ensureMaterialized() error {
	if !in.hasLazyBacking() {
		return nil
	}
	lb := in.loadLazyBacking()
	if lb == nil {
		return nil
	}
	lb.mu.Lock()
	defer lb.mu.Unlock()
	if !in.hasLazyBacking() {
		return nil
	}
	if lb.err != nil {
		return lb.err
	}
	b := instanceBuilder{
		c:       in.c,
		opts:    lb.opts,
		imports: lb.imports,
	}
	var cleanup instanceConstructionCleanup
	var body resourceCleanup
	var err error
	body.run(func() {
		_, err = b.instantiateWithCleanupTarget(lb.mappingOwner, &cleanup, in)
	})
	body.finish()
	if cleanup.panicked && cleanup.primaryFailure {
		err = joinPrimary(err, fmt.Errorf("wago: instantiation cleanup: %w", ErrCallbackPanic))
	}
	cleanup.finish()
	if err != nil {
		lb.err = err
		return err
	}
	// Clear the flag last (atomic release) so subsequent callers observe all
	// materialized fields without locking.
	in.clearLazyBacking()
	return nil
}

// computeFastLazyEligibility precomputes at compile-publication time whether
// this module qualifies for the zero-syscall fast lazy instantiation path using
// only direct field checks so compilation latency is unaffected.
func (c *Compiled) computeFastLazyEligibility(memo *validateMemo, s *Compiled) {
	if codeProfileEnabled || !functionCodeForImage || !jobMemoryForImage || !memoriesForImage || !arenaForImage {
		return
	}
	if standaloneBareImage || standaloneStopsBeforeInstance || buildfeatures.StandaloneUnboundTagImport != "" {
		return
	}
	if s == nil || len(s.Imports) != 0 || s.HasStart || s.NeedsFuncRefDescs {
		return
	}
	if s.memoryImport != "" || s.tableImport != "" || len(s.GlobalImports) != 0 || len(s.extraTables) != 0 {
		return
	}
	if s.memoryCount() > 1 || s.threadedMemory0() || (s.HasMemory && s.memoryDef(0).Addr64) {
		return
	}
	if exceptionTagsForImage && s.memoryDir != nil && len(s.memoryDir.exceptionTags()) != 0 {
		return
	}
	if compiledArchitecture == 4 || s.requiredFeatures&CoreFeatureGC != 0 || gc.HasHeapObjectTypes(s.GCTypeDescs) {
		return
	}
	if cache := s.loadCodeCache(); cache != nil && (cache.hasGCObjectProducts() ||
		cache.gcMetadataFlags&nativeGCMetadataABIMask() != 0) {
		return
	}
	for i := range s.Globals {
		g := s.Globals[i]
		if g.HasInitGlobal || g.HasInitFunc || len(g.InitExpr) != 0 || isReferenceValType(g.Type) {
			return
		}
	}
	if activeDataForImage && s.activeDataCount() > 0 {
		if !s.HasMemory {
			return
		}
		initialBytes := uint64(s.MemMinPages) * 65536
		if denseActiveDataEnabled && s.compactData != nil && s.compactData.dense {
			start := uint64(s.compactData.denseOffset)
			length := uint64(len(s.compactData.bytes))
			if start > ^uint64(0)-length || start+length > initialBytes {
				return
			}
		} else {
			for seg := 0; seg < s.activeDataCount(); seg++ {
				d := s.activeDataAt(seg)
				if d.MemoryIndex != 0 || d.Offset.needsRuntimeOffset() {
					return
				}
				off := uint64(d.Offset.Base)
				length := uint64(len(d.Bytes))
				if off > ^uint64(0)-length || off+length > initialBytes {
					return
				}
			}
		}
	}
	if activeElementsForImage && len(s.Elems) > 0 {
		if !s.HasTable || s.TableAddr64 || s.HasTableInitFunc {
			return
		}
		tableMin := uint64(s.TableSize)
		for seg := range s.Elems {
			el := s.Elems[seg]
			if el.TableIndex != 0 || el.Offset.needsRuntimeOffset() {
				return
			}
			base := uint64(el.Offset.Base)
			end := base + uint64(len(el.Values))
			if end < base || end > tableMin {
				return
			}
		}
	}
	maxResultSlots := s.maxResultSlots
	if maxResultSlots == 0 {
		for i := range s.Funcs {
			slots := 0
			for _, t := range s.Funcs[i].Results {
				if t == ValV128 {
					slots += 2
				} else {
					slots++
				}
			}
			if slots > maxResultSlots {
				maxResultSlots = slots
			}
		}
	}
	memo.fastLazyMaxResultSlots = maxResultSlots
	memo.fastLazyEligible = true
	memo.fastLazySyncMode = syncHostControlForImage && s.needsPublicFuncrefHostReentry()
}

// tryFastLazyInstantiate handles the common direct Runtime.Instantiate(ctx, mod)
// path with no options and no module imports in a single Runtime lock and zero
// off-heap syscalls, falling back to instantiateOrigin for any non-trivial case.
func (rt *Runtime) tryFastLazyInstantiate(ctx context.Context, mod *Module) (*Instance, bool, error) {
	if standaloneBareImage || standaloneStopsBeforeInstance || codeProfileEnabled {
		return nil, false, nil
	}
	if !functionCodeForImage || !jobMemoryForImage || !memoriesForImage || !arenaForImage {
		return nil, false, nil
	}
	if len(mod.imports) != 0 || rt.cfg.instanceLimits != nil || rt.callerResolverActive.Load() {
		return nil, false, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
	}
	if !mod.beginUse() {
		return nil, false, nil
	}
	mappingOwner := mod.c
	if mod.compiledView != nil {
		mappingOwner = mod.compiledView
	}
	memo := mod.c.loadValidateMemo()
	if memo == nil || !memo.fastLazyEligible {
		mod.endUse()
		return nil, false, nil
	}
	if indexes := mappingOwner.loadCompileIndexes(); indexes != nil && indexes.sealCode != nil {
		mod.endUse()
		return nil, false, nil
	}
	c := memo.executionView()
	if c == nil {
		mod.endUse()
		return nil, false, nil
	}
	if rt.cfg.maxInstanceMetadataBytes != 0 {
		mod.endUse()
		return nil, false, nil
	}
	if rt.cfg.maxMemoryPages != 0 && c.HasMemory && uint64(c.MemMinPages) > uint64(rt.cfg.maxMemoryPages) {
		mod.endUse()
		return nil, false, nil
	}
	stackBytes := rt.cfg.nativeStackBytes
	if stackBytes == 0 {
		stackBytes = c.nativeStackBytes()
	}
	if stackBytes != 0 && (stackBytes < runtime.MinNativeStackBytes || stackBytes > runtime.MaxNativeStackBytes || stackBytes&15 != 0) {
		mod.endUse()
		return nil, false, nil
	}
	if err := mappingOwner.retainCodeRef(); err != nil {
		mod.endUse()
		return nil, false, nil
	}
	mod.endUse()

	var in *Instance
	var lb *lazyInstanceBacking
	if pre := rt.preallocLazy.Load(); pre != nil && pre.claimed.CompareAndSwap(false, true) {
		in = &pre.inst
		lb = &pre.lazy
	} else {
		in = &Instance{}
		lb = &lazyInstanceBacking{}
	}
	in.c = c
	in.ownsMem = true
	in.syncMode = memo.fastLazySyncMode
	in.rt = rt
	in.moduleIdentity = mod.moduleIdentity()
	if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" && c.boundsMode == BoundsChecksSignalsBased && c.HasMemory && c.MemMaxPages > c.MemMinPages {
		in.guardCommitPages = c.MemMinPages + 1
	}
	maxResultSlots := 0
	if c.validateMemo != nil && c.validateMemo.compilerTrusted {
		maxResultSlots = c.validateMemo.fastLazyMaxResultSlots
	} else {
		maxResultSlots = c.maxResultSlots
	}
	if maxResultSlots > 0 {
		if maxResultSlots <= len(in.resultInline) {
			in.resultVals = in.resultInline[:maxResultSlots:maxResultSlots]
		} else {
			in.resultVals = make([]uint64, maxResultSlots)
		}
	}
	flags := executionFlagLazyBacking
	if mod.independentInstances {
		flags |= executionFlagIndependent
	}
	in.executionFlags.Store(flags)

	lb.mappingOwner = mappingOwner
	lb.opts = rt.cfg.instanceExecutionOptions(mod.independentInstances)
	lb.opts.startContext = ctx
	lb.opts.ownedImports = true
	lb.opts.store = rt.references()
	lb.opts.runtime = rt
	lb.opts.origin = InstantiateDirect
	lb.opts.moduleIdentity = in.moduleIdentity
	if in.rt == nil || rt.preallocLazy.Load() == nil || &rt.preallocLazy.Load().inst != in {
		in.setLazyBacking(lb)
	}

	rt.mu.Lock()
	if rt.state != runtimeReady || rt.loadHooks().hasInstantiationHooks() || rt.callerResolverActive.Load() || rt.cfg.instanceLimits != nil {
		rt.mu.Unlock()
		in.clearLazyBacking()
		c.releaseCode()
		return nil, false, nil
	}
	rt.instanceSequence++
	if rt.firstInst == nil {
		rt.firstInst = in
		rt.firstInstSeq = rt.instanceSequence
	} else {
		if rt.instances == nil {
			rt.instances = make(map[*Instance]uint64, 4)
		}
		rt.instances[in] = rt.instanceSequence
	}
	rt.mu.Unlock()

	if ctx != nil && ctx.Err() != nil {
		err := joinPrimary(ctx.Err(), in.closeAndWait())
		return nil, true, err
	}
	return in, true, nil
}
