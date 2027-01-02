// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	goruntime "runtime"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

var errStandaloneModuleImports = errors.New("wago: standalone image does not support module imports")

// InstantiateOptions configures instance creation from a *Compiled.
type InstantiateOptions struct {
	railshotTailPolicy railshotInstantiateTailPolicy
	// MaxCompiledMetadataBytes bounds the frozen Go metadata snapshot. Zero
	// uses the source policy or the 256 MiB default; native instance storage
	// has a separate quota. A stricter limit also applies to an existing snapshot.
	MaxCompiledMetadataBytes uint64
	// InvokeCacheSlots is the number of export-resolution cache slots per
	// instance. Zero uses four; valid explicit values are 1 through 255.
	InvokeCacheSlots int
	Imports          *Imports
	GC               GCConfig
	store            *referenceStore
	startContext     context.Context

	ownedImports             bool // private Runtime resolution has transferred ownership
	resolvedImports          resolvedImports
	runtime                  *Runtime
	origin                   InstantiateOrigin
	pluginGC                 *GCConfig
	pluginGCImports          map[uint32]struct{}
	forceSyncHost            bool
	afterCreate              func(*Instance) error
	beforeStoreRegister      func(*Instance)
	moduleIdentity           ModuleIdentity
	operationReservation     pluginReservation
	runtimeReservation       *runtimeInstanceReservation
	independentInstances     bool
	hasExecutionPolicy       bool
	nativeStackBytes         uint64
	memoryLimitPages         uint32
	maxInstanceMetadataBytes uint64
	skipStart                bool
}

func (config *RuntimeConfig) instanceExecutionOptions(independentInstances bool) InstantiateOptions {
	return InstantiateOptions{
		railshotTailPolicy:       railshotInstanceTailPolicy(config),
		MaxCompiledMetadataBytes: config.maxCompiledMetadataBytes,
		independentInstances:     independentInstances,
		hasExecutionPolicy:       true,
		nativeStackBytes:         config.nativeStackBytes,
		memoryLimitPages:         config.maxMemoryPages,
		maxInstanceMetadataBytes: config.maxInstanceMetadataBytes,
	}
}

// Instantiable is the set of sources Instantiate accepts. The interface is
// sealed so only *Compiled implements it.
type Instantiable interface {
	instantiable()
}

func (*Compiled) instantiable() {}

// Instantiate creates a live instance from a *Compiled, wiring the module's
// imports from opts and running its start function.
//
// It accepts InstantiateOptions, Imports, nil, or no second argument. The Imports
// form keeps older callers source-compatible while the options struct remains the
// extensible form for newer code.
var (
	instantiatePathWarmed  atomic.Bool
	warmBoxedInterfaceSink atomic.Pointer[InstantiateOptions]
)

//go:noinline
func warmFastInstantiatePath() {
	if instantiatePathWarmed.Swap(true) {
		return
	}
	// Pre-warm the InstantiateOptions (scan mspan) in mcache so the first
	// value-boxed Instantiate(compiled, opts) call does not pay a cold 8KB
	// mcentral/mheap span refill. Clear immediately so nothing is retained.
	zero := new(InstantiateOptions)
	_ = isZeroInstantiateOptions(zero)
	warmBoxedInterfaceSink.Store(zero)
	warmBoxedInterfaceSink.Store(nil)
}

func Instantiate(source Instantiable, opts ...any) (*Instance, error) {
	if s, ok := source.(*Compiled); ok && s != nil && s.stackSwitching == nil && !codeProfileEnabled && !standaloneBareImage && !standaloneStopsBeforeInstance {
		defaultOpts := len(opts) == 0
		if !defaultOpts && len(opts) == 1 {
			switch v := opts[0].(type) {
			case nil:
				defaultOpts = true
			case InstantiateOptions:
				defaultOpts = isZeroInstantiateOptions(&v)
			case *InstantiateOptions:
				defaultOpts = v == nil || isZeroInstantiateOptions(v)
			case *Imports:
				defaultOpts = v == nil
			}
		}
		if defaultOpts && !s.requiredFeatures.IsEnabled(CoreFeatureGC) {
			if memo := s.loadValidateMemo(); memo != nil && memo.fastLazyEligible {
				if indexes := s.loadCompileIndexes(); indexes == nil || indexes.sealCode == nil {
					if cc := s.loadCodeCache(); cc != nil {
						cc.mu.Lock()
						if cc.closed {
							cc.mu.Unlock()
							return nil, errors.New("compiled module is closed")
						}
						cc.refs++
						cc.mu.Unlock()
						if pre := memo.preallocLazy.Swap(nil); pre != nil {
							goruntime.KeepAlive(s)
							return &pre.inst, nil
						}
						// Second+ instantiation on same *Compiled: allocate combined struct.
						snapshot := memo.executionView()
						var pair struct {
							inst Instance
							lazy lazyInstanceBacking
						}
						in := &pair.inst
						lb := &pair.lazy
						in.c = snapshot
						in.ownsMem = true
						in.syncMode = memo.fastLazySyncMode
						if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" &&
							snapshot.boundsMode == BoundsChecksSignalsBased && snapshot.HasMemory && snapshot.MemMaxPages > snapshot.MemMinPages {
							in.guardCommitPages = snapshot.MemMinPages + 1
						}
						if maxResultSlots := memo.fastLazyMaxResultSlots; maxResultSlots > 0 {
							if maxResultSlots <= len(in.resultInline) {
								in.resultVals = in.resultInline[:maxResultSlots:maxResultSlots]
							} else {
								in.resultVals = make([]uint64, maxResultSlots)
							}
						}
						flags := executionFlagLazyBacking
						if snapshot.independentInstances {
							flags |= executionFlagIndependent
						}
						lb.mappingOwner = s
						lb.opts.memoryLimitPages = memo.memoryLimitPages
						lb.opts.maxInstanceMetadataBytes = memo.maxInstanceMetadataBytes
						in.lazyBacking.Store(lb)
						in.executionFlags.Store(flags)
						goruntime.KeepAlive(s)
						return in, nil
					}
				}
			}
		}
	}
	instOpts, err := instantiateArgs(opts)
	if err != nil {
		return nil, err
	}
	switch s := source.(type) {
	case *Compiled:
		target, err := s.resolveCompiledForGCProfile(instOpts.GC.Profile)
		if err != nil {
			return nil, err
		}
		return instantiateCore(target, instOpts)
	case nil:
		return nil, errors.New("wago: Instantiate: nil source")
	default:
		return nil, fmt.Errorf("wago: Instantiate: unsupported source %T", source)
	}
}

func isZeroInstantiateOptions(opts *InstantiateOptions) bool {
	return opts.Imports == nil && len(opts.resolvedImports) == 0 &&
		opts.GC == (GCConfig{}) &&
		opts.MaxCompiledMetadataBytes == 0 && opts.InvokeCacheSlots == 0 &&
		opts.store == nil && opts.startContext == nil && opts.runtime == nil &&
		!opts.forceSyncHost && opts.afterCreate == nil && opts.beforeStoreRegister == nil &&
		opts.pluginGC == nil && opts.pluginGCImports == nil &&
		!opts.hasExecutionPolicy && opts.origin == InstantiateDirect &&
		opts.memoryLimitPages == 0 && opts.maxInstanceMetadataBytes == 0 &&
		opts.nativeStackBytes == 0 && opts.moduleIdentity == (ModuleIdentity{}) &&
		!opts.skipStart
}

func instantiateArgs(args []any) (InstantiateOptions, error) {
	switch len(args) {
	case 0:
		return InstantiateOptions{}, nil
	case 1:
		switch v := args[0].(type) {
		case nil:
			return InstantiateOptions{}, nil
		case InstantiateOptions:
			return v, nil
		case *InstantiateOptions:
			if v == nil {
				return InstantiateOptions{}, nil
			}
			return *v, nil
		case *Imports:
			return InstantiateOptions{Imports: v}, nil
		default:
			return InstantiateOptions{}, fmt.Errorf("wago: Instantiate options must be InstantiateOptions, *Imports, or nil, got %T", args[0])
		}
	default:
		return InstantiateOptions{}, fmt.Errorf("wago: Instantiate expects at most one options argument, got %d", len(args))
	}
}

// instanceBuilder owns the pre-commit state of one instantiation. Concrete
// fields keep unsafe/off-heap ownership visible; no generic cleanup stack is
// used on this allocation-sensitive path.
type instanceBuilder struct {
	//lint:ignore U1000 fields are used only by wago_profile builds; the ordinary placeholder is empty
	profileBuilderState
	c       *Compiled
	opts    InstantiateOptions
	imports resolvedImports

	instanceBuilderGCState
	success             bool
	registeredInstance  *Instance
	functionAttachments functionImportAttachments
	hostAttachments     hostFuncRefAttachments
	tableAttachments    tableImportAttachments
	globalAttachments   globalImportAttachments
	tagAttachments      tagImportAttachments
	moduleUse           moduleUseLease
}

type instanceCollectorState struct {
	collector          *gc.Collector
	domain             *gcStoreDomain
	typeMap            *gcTypeMapping
	domainID           uint64
	shared             bool
	constructionLocked bool
}

// A managed caller supplies its lease release operation with the logical owner.
type moduleUseLease struct {
	owner   *Module
	release func(*Module)
}

// instantiateCore maps code and applies explicit instance options.
func instantiateCore(c *Compiled, opts InstantiateOptions) (*Instance, error) {
	return instantiateCoreWithModuleLease(c, c, opts, moduleUseLease{})
}

func instantiateCoreWithModuleLease(c, mappingOwner *Compiled, opts InstantiateOptions, moduleUse moduleUseLease) (result *Instance, resultErr error) {
	// Zero-loop fast path for top-level wago.Instantiate(compiled) on
	// compiler-trusted, import-free, start-free modules whose lazy eligibility
	// was precomputed at compile publication time.
	if c != nil && c.stackSwitching == nil && mappingOwner != nil &&
		!codeProfileEnabled && !standaloneBareImage && !standaloneStopsBeforeInstance &&
		opts.Imports == nil && len(opts.resolvedImports) == 0 &&
		!opts.forceSyncHost && opts.afterCreate == nil && opts.beforeStoreRegister == nil &&
		opts.pluginGC == nil && opts.pluginGCImports == nil &&
		opts.MaxCompiledMetadataBytes == 0 && opts.maxInstanceMetadataBytes == 0 &&
		opts.memoryLimitPages == 0 && opts.nativeStackBytes == 0 &&
		opts.InvokeCacheSlots == 0 && opts.startContext == nil &&
		opts.runtime == nil && moduleUse.release == nil && !opts.skipStart {
		if memo := c.loadValidateMemo(); memo != nil && memo.fastLazyEligible {
			if snapshot := memo.executionView(); snapshot != nil {
				if indexes := mappingOwner.loadCompileIndexes(); indexes == nil || indexes.sealCode == nil {
					if err := mappingOwner.retainCodeRef(); err != nil {
						return nil, err
					}
					if !opts.hasExecutionPolicy {
						opts.memoryLimitPages = memo.memoryLimitPages
						opts.maxInstanceMetadataBytes = memo.maxInstanceMetadataBytes
					}
					var in *Instance
					var lb *lazyInstanceBacking
					if pre := memo.preallocLazy.Swap(nil); pre != nil {
						in = &pre.inst
						lb = &pre.lazy
					} else {
						var pair struct {
							inst Instance
							lazy lazyInstanceBacking
						}
						in = &pair.inst
						lb = &pair.lazy
					}
					in.c = snapshot
					in.ownsMem = true
					in.syncMode = memo.fastLazySyncMode
					in.moduleIdentity = opts.moduleIdentity
					if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" &&
						snapshot.boundsMode == BoundsChecksSignalsBased && snapshot.HasMemory && snapshot.MemMaxPages > snapshot.MemMinPages {
						in.guardCommitPages = snapshot.MemMinPages + 1
					}
					if maxResultSlots := memo.fastLazyMaxResultSlots; maxResultSlots > 0 {
						if maxResultSlots <= len(in.resultInline) {
							in.resultVals = in.resultInline[:maxResultSlots:maxResultSlots]
						} else {
							in.resultVals = make([]uint64, maxResultSlots)
						}
					}
					flags := executionFlagLazyBacking
					independentInstances := snapshot.independentInstances
					if opts.hasExecutionPolicy {
						independentInstances = opts.independentInstances
					}
					if independentInstances {
						flags |= executionFlagIndependent
					}
					lb.mappingOwner = mappingOwner
					lb.opts = opts
					in.lazyBacking.Store(lb)
					in.executionFlags.Store(flags)
					if opts.origin != InstantiateDirect {
						in.ensurePluginState().origin = opts.origin
					}
					goruntime.KeepAlive(c)
					return in, nil
				}
			}
		}
	}
	// Keep the deferred argument typed to avoid retaining its reflection metadata.
	defer func(compiled *Compiled) { goruntime.KeepAlive(compiled) }(c)
	// Keep validation, native linking, public lookup, and teardown on one binding set.
	imports := opts.resolvedImports
	if moduleImportsBuilt && !standaloneStopsBeforeInstance && !opts.ownedImports && opts.Imports != nil {
		var err error
		imports, err = opts.Imports.snapshot()
		if err != nil {
			return nil, wrapContextError("wago: finalize imports", err)
		}
	}
	b := instanceBuilder{c: c, opts: opts, imports: imports, moduleUse: moduleUse}
	if codeProfileEnabled {
		span := b.beginProfileInstantiation()
		defer finishProfileBoundary(span, &resultErr)
	}
	defer b.releaseModuleUse()
	if opts.InvokeCacheSlots < 0 || opts.InvokeCacheSlots > 255 {
		return nil, fmt.Errorf("wago: InvokeCacheSlots must be between 1 and 255 (or zero for default), got %d", opts.InvokeCacheSlots)
	}
	if opts.startContext != nil {
		if err := opts.startContext.Err(); err != nil {
			return nil, err
		}
	}
	if c == nil {
		return nil, errors.New("wago: instantiate: nil compiled module")
	}
	// Closed is an ownership state, not malformed metadata. Check it before
	// preflight/validation so Close remains the authoritative error even after it
	// has released and cleared the native-code view.
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	if c.stackSwitching != nil {
		ssInst, err := coldStackSwitchInstHook(c.stackSwitching, imports)
		if err != nil {
			return nil, err
		}
		return &Instance{c: c, stackSwitching: ssInst}, nil
	}
	if !moduleImportsBuilt && c.executionView().declaredImportCount() != 0 {
		return nil, errStandaloneModuleImports
	}
	if !hostFunctionImportsBuilt && c.NumImports != 0 {
		return nil, errors.New("wago: standalone image does not support function imports")
	}
	if compiledArchitecture == 4 || c.nativeReferenceCallABI || c.nativeReferenceControlABI || c.nativeReferenceFunctionABI || c.nativeTable64ABI != nativeTable64NoABI {
		if err := railshotValidateReferenceFunctionInstance(c, opts); err != nil {
			return nil, err
		}
	}
	if moduleImportsBuilt && compiledArchitecture == 4 && (len(imports) != 0 || c.declaredImportCount() != 0) {
		if err := railshotValidateResolvedImports(c, imports, opts.store); err != nil {
			return nil, err
		}
	}
	if opts.forceSyncHost {
		if !syncHostControlForImage {
			return nil, errors.New("synchronous host control exceeds the standalone runtime profile")
		}
		if _, err := runtime.HostCtrlFrameBytesForSlots(runtime.MaxHostArity); err != nil {
			return nil, wrapContextError("instantiate: synchronous host protocol", err)
		}
	}
	var err error
	c, err = c.freezeExecution(opts.MaxCompiledMetadataBytes)
	if err != nil {
		return nil, err
	}
	b.c = c
	// Bare launchers supply no storage bindings. Keep platform admission and
	// code mapping ahead of the existing missing-binding diagnostic.
	if buildfeatures.StandaloneUnboundStorageDiagnostic != "" {
		if err := mappingOwner.prepareCodeMapping(); err != nil {
			return nil, wrapContextError("wago: instantiate: map code", err)
		}
		return nil, errors.New(buildfeatures.StandaloneUnboundStorageDiagnostic)
	}
	if moduleImportsBuilt && buildfeatures.StandaloneUnboundTagImport == "" && c.declaredImportCount() != 0 {
		if err := c.preflightImportBindings(imports); err != nil {
			return nil, err
		}
	}
	if inst, ok, err := b.tryLazyInstantiate(mappingOwner); ok || err != nil {
		return inst, err
	}
	if err := mappingOwner.prepareCodeMapping(); err != nil {
		return nil, wrapContextError("wago: instantiate: map code", err)
	}
	return b.instantiate(mappingOwner)
}

func (b *instanceBuilder) releaseModuleUse() {
	if lease := b.moduleUse; lease.release != nil {
		b.moduleUse = moduleUseLease{}
		lease.release(lease.owner)
	}
}

func (b *instanceBuilder) validateCompiled() error {
	if hostFunctionImportsBuilt || nativeCollectorFrameRootsBuilt && atomicWaitRuntimeBuilt {
		if err := b.c.validateImportBindingsWithPluginGC(b.imports, b.opts.store, b.opts.pluginGCImports); err != nil {
			return err
		}
	}
	return b.c.validateCached()
}

func (c *Compiled) allowsIndependentInstanceExecution(imports resolvedImports, enabled bool) bool {
	if !enabled {
		return false
	}
	if moduleImportsBuilt {
		if memoryImportsForImage && c.memoryImportCount() != 0 || tableImportsForImage && c.tableImportCount() != 0 || len(c.GlobalImports) != 0 {
			return false
		}
		for i := range c.Imports {
			if _, ok := imports[c.functionImportBindingKey(i)].(*InstanceExport); ok {
				return false
			}
		}
	}

	return true
}

func (c *Compiled) arenaNeedForImports(imports resolvedImports, syncMode bool) int {
	need := c.instantiateArenaNeed
	if !syncHostControlForImage {
		return need + railshotNativeTailArenaBytes(c)
	}
	baselineHostBytes := 0
	if c.needsPublicFuncrefHostReentry() || c.usesGCStructHelpers() || c.usesGCArrayHelpers() || c.needsOwnedExceptionReferences() || c.usesDynamicFuncRefTest() || c.usesAtomicWaitHelpers() || c.usesGuestGlobalStoreHelper() || c.hasLazyStubs() {
		baselineHostBytes = c.hostCtrlFrameBytes()
	} else if hostFunctionImportsBuilt && len(c.Imports) > 0 {
		baselineHostBytes = runtime.HostCallLogBytes
	}
	actualHostBytes := 0
	if syncMode {
		// Runtime instantiation always installs the synchronous control frame,
		// including for modules without function imports: public funcref calls and
		// nested runtime entry share the same parked-host context.
		actualHostBytes = c.hostCtrlFrameBytes()
	} else if hostFunctionImportsBuilt {
		for i := range c.Imports {
			if _, cross := imports[c.functionImportBindingKey(i)].(*InstanceExport); !cross {
				actualHostBytes = runtime.HostCallLogBytes
				break
			}
		}
	}
	if hostFunctionImportsBuilt {
		need += railshotNativeImportArenaBytes(c, imports)
	}
	return need - baselineHostBytes + actualHostBytes + railshotNativeTailArenaBytes(c)
}

func enforceMemoryPageQuota(c *Compiled, imports resolvedImports, limit uint32) error {
	if c == nil || limit == 0 {
		return nil
	}
	for i := 0; i < c.memoryCount(); i++ {
		def := c.memoryDef(i)
		pages := def.Min
		if memoryImportsForImage && def.ImportKey != "" {
			memory, ok := imports.memory(c.memoryImportBindingKey(i))
			if !ok {
				continue // the normal linker reports the missing import.
			}
			currentPages, ok := memory.currentPages()
			if !ok {
				continue // the normal linker reports the closed owner.
			}
			pages = uint64(currentPages)
		}
		if pages > uint64(limit) {
			return &runtime.ResourceLimitError{
				Resource:  fmt.Sprintf("memory %d live pages", i),
				Scope:     "instance",
				Requested: pages,
				Limit:     uint64(limit),
			}
		}
	}
	return nil
}

func (b *instanceBuilder) attachImports(cleanup *resourceCleanup, collector *gc.Collector, gcDomainID uint64) ([]*resolvedGlobalImport, error) {
	for i, displayKey := range b.c.Imports {
		key := b.c.functionImportBindingKey(i)
		switch value := b.imports[key].(type) {
		case *InstanceExport:
			if err := b.functionAttachments.attach(value); err != nil {
				return nil, fmt.Errorf("imported function %q: %w", displayKey, err)
			}
		case *HostFuncRef:
			if !referenceStoreForImage {
				return nil, fmt.Errorf("imported host funcref %q requires a reference store", displayKey)
			}
			if i >= len(b.c.importFuncSigs) {
				return nil, fmt.Errorf("imported host funcref %q has no signature", displayKey)
			}
			if err := b.hostAttachments.attach(value, b.opts.store, b.c.importFuncSigs[i], collector, gcDomainID, b.c, i); err != nil {
				return nil, fmt.Errorf("imported host funcref %q: %w", displayKey, err)
			}
		}
	}
	var importGlobals []*resolvedGlobalImport
	if globalImportsForImage {
		var err error
		importGlobals, err = b.attachGlobalImports(cleanup, collector, gcDomainID)
		if err != nil {
			return nil, err
		}
	}
	if tagImportsForImage {
		if err := b.attachTagImports(); err != nil {
			return nil, err
		}
	}
	return importGlobals, nil
}

func missingTagImportError(key string) error {
	return fmt.Errorf("imported tag %q must be an instance-exported *wago.Tag", key)
}

func (b *instanceBuilder) attachGlobalImports(cleanup *resourceCleanup, collector *gc.Collector, gcDomainID uint64) ([]*resolvedGlobalImport, error) {
	importGlobals, err := b.c.importedGlobals(b.imports)
	if err != nil {
		return nil, err
	}
	for i, imp := range b.c.GlobalImports {
		global := importGlobals[i].global
		if global == nil || (!isReferenceValType(imp.Type) && global.owner == nil) {
			continue
		}
		if b.c.compactExternFrameRoots() {
			if err := railshotAttachCompactExternHostGlobal(global, b.opts.store, collector); err != nil {
				return nil, err
			}
		}
		if err := b.globalAttachments.attach(global, b.opts.store, collector, cleanup); err != nil {
			return nil, fmt.Errorf("imported global %q.%q: %w", imp.Module, imp.Name, err)
		}
	}
	return importGlobals, nil
}

func (b *instanceBuilder) rollbackPreparedState() {
	var cleanup resourceCleanup
	if moduleImportsBuilt {
		cleanup.run(b.functionAttachments.detachAll)
		if referenceStoreForImage {
			cleanup.run(b.hostAttachments.detachAll)
		}
		if globalImportsForImage {
			cleanup.run(b.globalAttachments.detachAll)
		}
		if tableImportsForImage {
			cleanup.run(b.tableAttachments.detachAll)
		}
		if tagImportsForImage {
			b.rollbackTagImports(&cleanup)
		}
	}
	if referenceStoreForImage && b.registeredInstance != nil && b.registeredInstance.refStore != nil {
		cleanup.run(func() {
			b.registeredInstance.refStore.abortRegisteredInstance(b.registeredInstance)
		})
	}
	if collectorRuntimeForImage {
		b.rollbackCollector(&cleanup)
	}
	cleanup.finish()
}

type instanceConstructionCleanup struct {
	resourceCleanup
	primaryFailure bool // terminal observer/start failure stays primary
}

func (b *instanceBuilder) instantiate(mappingOwner *Compiled) (result *Instance, err error) {
	// The body boundary preserves a panic that started before failure teardown.
	// All deferred ownership classes share one journal, so later cleanup panics
	// cannot replace the first one and cannot skip another class's release.
	var body resourceCleanup
	var cleanup instanceConstructionCleanup
	body.run(func() { result, err = b.instantiateWithCleanup(mappingOwner, &cleanup) })
	body.finish()
	if cleanup.panicked && cleanup.primaryFailure {
		return nil, joinPrimary(err, fmt.Errorf("wago: instantiation cleanup: %w", ErrCallbackPanic))
	}
	cleanup.finish()
	return result, err
}

func (b *instanceBuilder) instantiateWithCleanup(mappingOwner *Compiled, cleanup *instanceConstructionCleanup) (result *Instance, err error) {
	return b.instantiateWithCleanupTarget(mappingOwner, cleanup, nil)
}

type importedFuncrefWrite struct {
	table *Table
	off   int
	value [runtime.TableEntryBytes]byte
}

// instantiateRollback consolidates all error/scope cleanup state for
// instantiateWithCleanupTarget so only one defer is registered across the
// entire function, avoiding massive per-return defer expansion in TinyGo.
type instantiateRollback struct {
	b                          *instanceBuilder
	c                          *Compiled
	cleanup                    *instanceConstructionCleanup
	target                     *Instance
	in                         *Instance
	gcExternConversion         *gcExternConversionState
	globalRefs                 *[]importGlobalReference
	finishGCDomainConstruction *func()
	collector                  *gc.Collector
	pretenureActive            *bool
	eng                        **runtime.Engine
	memoryAttachments          *memoryImportAttachments
	memoryObjs                 *[]*Memory
	memoryOwns                 *[]bool
	ownsControl                *bool
	ownsMem                    *bool
	jm                         **runtime.JobMemory
	memObj                     **Memory
	codeAcquired               bool
	tailInstance               **Instance
	thunkMem                   *[]byte
	nativeTagIDs               *[]byte
	ar                         **runtime.Arena
	finishMemoryContext        *func(bool)
	functionConstruction       **managedFunctionConstruction
	externConstruction         **compactExternConstruction
	importedFuncrefWrites      *[]importedFuncrefWrite
	hostControlRegistered      bool
	retainProducerRoots        bool
	constructionPhase          uint8 // 0=none, 1=before retainProducerRoots, 2=after retainProducerRoots
	rollbackPreparedState      bool
}

//go:noinline
func (rb *instantiateRollback) runNonPanicCleanup() {
	b := rb.b
	cleanup := rb.cleanup
	if rb.retainProducerRoots && !b.success && retainProducerRootsInImportedContainersForFinalization(rb.in) {
		b.success = true
		_ = rb.in.Close()
	}
	if rb.hostControlRegistered && !b.success {
		in := rb.in
		cleanup.run(func() { unregisterHostControl(in) })
	}
	if rb.importedFuncrefWrites != nil && !b.success {
		writes := *rb.importedFuncrefWrites
		for i := len(writes) - 1; i >= 0; i-- {
			write := &writes[i]
			write.table.mu.Lock()
			if !write.table.closed && write.off+runtime.TableEntryBytes <= len(write.table.desc) {
				entry := write.table.desc[write.off : write.off+runtime.TableEntryBytes]
				if bytes.Equal(entry, write.value[:]) {
					clear(entry)
				}
			}
			write.table.mu.Unlock()
		}
	}
	if rb.externConstruction != nil && *rb.externConstruction != nil {
		(*rb.externConstruction).close()
	}
	if rb.functionConstruction != nil && *rb.functionConstruction != nil {
		(*rb.functionConstruction).close()
	}
	if rb.finishMemoryContext != nil && *rb.finishMemoryContext != nil {
		(*rb.finishMemoryContext)(false)
	}
	if rb.codeAcquired && !b.success {
		if nativeTailForImage && *rb.tailInstance != nil {
			ti := *rb.tailInstance
			cleanup.run(func() { railshotReleaseNativeTail(ti) })
		}
		if hostFunctionImportsBuilt && *rb.thunkMem != nil {
			tm := *rb.thunkMem
			c := rb.c
			cleanup.run(func() { _ = c.releaseOwnedCodeMapping(tm) })
		}
		if rb.target == nil {
			cleanup.run(rb.c.releaseCode)
		}
		if exceptionTagsForImage {
			tags := *rb.nativeTagIDs
			c := rb.c
			cleanup.run(func() { releaseNativeExceptionTags(c, tags) })
		}
		if arenaForImage {
			ar := *rb.ar
			cleanup.run(func() { runtime.ReleaseArena(ar) })
		}
	}
	if jobMemoryForImage && !b.success {
		if multiMemoryRuntimeBuilt && rb.memoryObjs != nil {
			objs, owns := *rb.memoryObjs, *rb.memoryOwns
			for i := len(objs) - 1; i >= 1; i-- {
				if objs[i] != nil && owns[i] {
					memory := objs[i]
					owns[i] = false
					cleanup.run(func() { runtime.ReleaseJobMemory(memory.jobMemory()) })
				}
			}
		}
		if rb.ownsControl != nil && *rb.ownsControl {
			*rb.ownsControl = false
			jm := *rb.jm
			cleanup.run(func() {
				if memoriesForImage {
					_ = runtime.ReleaseJobMemory(jm)
				} else {
					_ = jm.Close()
				}
			})
		}
		if memoriesForImage && rb.ownsMem != nil && *rb.ownsMem {
			*rb.ownsMem = false
			mo := *rb.memObj
			cleanup.run(func() { runtime.ReleaseJobMemory(mo.jobMemory()) })
		}
	}
	if memoryImportsForImage && rb.memoryAttachments != nil && !b.success {
		cleanup.run(rb.memoryAttachments.detachAll)
	}
	if functionCodeForImage && rb.eng != nil && *rb.eng != nil && !b.success {
		eng := *rb.eng
		cleanup.run(func() { runtime.ReleaseEngine(eng) })
	}
	if collectorRuntimeForImage && rb.pretenureActive != nil && *rb.pretenureActive {
		*rb.pretenureActive = false
		rb.collector.SetPretenureAlloc(false)
	}
	if rb.finishGCDomainConstruction != nil && *rb.finishGCDomainConstruction != nil {
		(*rb.finishGCDomainConstruction)()
	}
	if globalImportsForImage && rb.globalRefs != nil && !b.success {
		refs := *rb.globalRefs
		cleanup.run(func() { railshotReleaseGlobalReferences(refs) })
	}
	if rb.rollbackPreparedState && !b.success {
		cleanup.run(b.rollbackPreparedState)
	}
	if gcExternConversionForImage && rb.gcExternConversion != nil && !b.success {
		conv := rb.gcExternConversion
		cleanup.run(func() { _ = conv.close() })
	}
}

func (b *instanceBuilder) canInstantiateDirectWasm1(target *Instance) bool {
	c, opts := b.c, b.opts
	if target != nil || c == nil || c.stackSwitching != nil || c.usesJITArena() ||
		c.HasStart || c.NumImports != 0 || len(c.Imports) != 0 || c.memoryImport != "" ||
		(c.memoryDir != nil && len(c.memoryDir.defs) > 1) ||
		c.ImportedGlobalCount() != 0 || (len(c.Globals) != 0 && !globalsForImage) ||
		(len(c.PassiveData) != 0 && !passiveDataForImage) || len(c.passiveElems) != 0 ||
		(core1DataPreflightForImage && c.core1SegmentPreflight) ||
		(c.memoryDir != nil && len(c.memoryDir.exceptionTags()) != 0) ||
		c.requiredFeatures&(CoreFeatureGC|CoreFeatureThreads|CoreFeatureExceptionHandling|CoreFeatureMemory64|CoreFeatureCustomPageSizes|CoreFeatureMultiMemory) != 0 ||
		(c.memoryDir != nil && len(c.memoryDir.defs) > 0 && c.memoryDir.defs[0].Addr64) ||
		c.needsFuncRefContextHeader || c.NeedsFuncRefDescs ||
		(guestGlobalStoreForImage && railshotUsesGuestGlobalStoreHelper(c)) ||
		compiledManagedFunctionReachability(c) || c.stagedGCStructProduct().requiresExternConversion() ||
		gc.HasHeapObjectTypes(c.GCTypeDescs) ||
		opts.runtime != nil || opts.store != nil || opts.afterCreate != nil || opts.beforeStoreRegister != nil ||
		opts.origin != InstantiateDirect || opts.pluginGC != nil || opts.forceSyncHost ||
		opts.memoryLimitPages != 0 || opts.maxInstanceMetadataBytes != 0 || opts.InvokeCacheSlots != 0 ||
		opts.startContext != nil || len(b.imports) != 0 ||
		codeProfileEnabled || (compiledArchitecture == 4 && nativeTailForImage) || buildfeatures.StandaloneUnboundTagImport != "" ||
		!functionCodeForImage || !jobMemoryForImage || !arenaForImage {
		return false
	}
	if c.HasTable {
		if !tablesForImage || c.tableCount() != 1 || c.tableImportCount() != 0 || len(c.tableExports) != 0 ||
			(core1ElementPreflightForImage && c.core1SegmentPreflight) {
			return false
		}
		td := c.tableDef(0)
		if td.Addr64 || (td.Type != 0 && td.Type != ValFuncRef) || td.HasInitFunc || c.tableEntryBytes(0) != runtime.TableEntryBytes {
			return false
		}
		for _, fidx := range c.Exports {
			if fidx >= 0 && fidx < len(c.Funcs) {
				for _, p := range c.Funcs[fidx].Params {
					if p != ValI32 && p != ValI64 && p != ValF32 && p != ValF64 && p != ValV128 {
						return false
					}
				}
				for _, r := range c.Funcs[fidx].Results {
					if r != ValI32 && r != ValI64 && r != ValF32 && r != ValF64 && r != ValV128 {
						return false
					}
				}
			}
		}
		for _, el := range c.Elems {
			if el.TableIndex != 0 || (el.RefType != 0 && el.RefType != ValFuncRef) || el.Offset.needsRuntimeOffset() {
				return false
			}
			for _, v := range el.Values {
				if v.HasGlobal || len(v.Expr) != 0 || v.I31Wrap || v.RepeatPrevious {
					return false
				}
			}
		}
	}
	for _, g := range c.Globals {
		if g.HasInitFunc || g.HasInitGlobal || len(g.InitExpr) != 0 {
			return false
		}
		switch g.Type {
		case ValI32, ValI64, ValF32, ValF64, ValV128:
		default:
			return false
		}
	}
	if !opts.hasExecutionPolicy && c.validateMemo != nil && (c.validateMemo.memoryLimitPages != 0 || c.validateMemo.maxInstanceMetadataBytes != 0) {
		return false
	}
	if cache := c.loadCodeCache(); cache != nil && (cache.hasGCObjectProducts() || cache.gcMetadataFlags&nativeGCMetadataABIMask() != 0) {
		return false
	}
	return true
}

func (b *instanceBuilder) instantiateDirectWasm1(mappingOwner *Compiled) (*Instance, error) {
	c, opts := b.c, b.opts
	if c.validateMemo == nil || !c.validateMemo.compilerTrusted || c.instantiateArenaNeed == 0 {
		if err := coldValidateCompiledHook(b); err != nil {
			return nil, err
		}
	}
	arenaNeed := c.instantiateArenaNeed
	stackBytes := opts.nativeStackBytes
	if stackBytes == 0 {
		stackBytes = c.nativeStackBytes()
	}
	if stackBytes == 0 {
		stackBytes = runtime.DefaultNativeStackBytes
	}
	eng, err := runtime.AcquireEngineWithStackBytes(stackBytes)
	if err != nil {
		return nil, err
	}
	var jm *runtime.JobMemory
	var memObj *Memory
	var ownsMem, ownsControl bool
	if !memoriesForImage || !c.HasMemory {
		jm, err = runtime.NewInstanceControlMemory()
		if err != nil {
			runtime.ReleaseEngine(eng)
			return nil, wrapContextError("allocate instance control", err)
		}
		ownsControl = true
	} else {
		initialBytes, maxBytes := c.memorySizeBytes()
		pageLog := c.memPageSizeLog2()
		if pageLog == 16 && guardedMemoryForImage && (c.boundsMode == BoundsChecksSignalsBased || c.prefersGuardMemory()) {
			jm, err = newGuardedJobMemory(initialBytes, maxBytes)
		} else {
			jm, err = runtime.AcquireJobMemoryGrowableWithPageSize(initialBytes, maxBytes, pageLog)
		}
		if err != nil {
			runtime.ReleaseEngine(eng)
			return nil, err
		}
		memObj, ownsMem = &Memory{jm: jm}, true
	}
	cleanupMem := func() {
		if ownsMem && memObj != nil {
			_ = memObj.Close()
		} else if ownsControl && jm != nil {
			_ = jm.Close()
		}
		runtime.ReleaseEngine(eng)
	}
	var ar *runtime.Arena
	if arenaNeed != 0 {
		ar, err = runtime.AcquireArena(arenaNeed)
		if err != nil {
			cleanupMem()
			return nil, err
		}
	}
	base, err := mappingOwner.acquireCode()
	if err != nil {
		runtime.ReleaseArena(ar)
		cleanupMem()
		return nil, err
	}
	var nativeContextPtr uintptr
	var nativeContext []byte
	if retainedNativeContextForImage {
		nativeContext = ar.AllocNoZero(railshotNativeInvocationContextBytes)
		clear(nativeContext[runtime.InstanceContextBytes:])
		nativeContextPtr = uintptr(unsafe.Pointer(&nativeContext[0]))
	}
	var globals []byte
	var globalCells []*Global
	if globalsForImage && len(c.Globals) > 0 {
		globalCells = make([]*Global, len(c.Globals))
		localCellBytes := 0
		for i := range c.Globals {
			localCellBytes += globalCellSize(c.Globals[i].Type)
		}
		ptrTableBytes := 8 * len(c.Globals)
		globalsSlab := ar.Alloc(ptrTableBytes + localCellBytes)
		globals = globalsSlab[:ptrTableBytes]
		localCellOff := ptrTableBytes
		localCells := make([]Global, len(c.Globals))
		for i, g := range c.Globals {
			cell := &localCells[i]
			cellSz := globalCellSize(g.Type)
			cell.Type, cell.Mutable, cell.cell = g.Type, g.Mutable, globalsSlab[localCellOff:localCellOff+cellSz:localCellOff+cellSz]
			localCellOff += cellSz
			writeGlobalObject(cell, g.Type, g.Bits)
			if buildfeatures.SIMD != 0 && g.Type == ValV128 {
				writeGlobalObjectV128(cell, g.V128)
			}
			globalCells[i] = cell
			binary.LittleEndian.PutUint64(globals[i*8:], uint64(uintptr(unsafe.Pointer(&cell.cell[0]))))
		}
		if len(c.Entry) > 0 {
			jm.SetGlobalsPtr(uintptr(unsafe.Pointer(&globals[0])))
		}
	}
	var passiveDataDesc []byte
	if passiveDataForImage && len(c.PassiveData) > 0 {
		desc := ar.Alloc(runtime.PassiveDataDescBytes * len(c.PassiveData))
		for i, d := range c.PassiveData {
			off := i * runtime.PassiveDataDescBytes
			if len(d.Bytes) != 0 {
				binary.LittleEndian.PutUint64(desc[off:], uint64(uintptr(unsafe.Pointer(&d.Bytes[0]))))
			}
			binary.LittleEndian.PutUint32(desc[off+8:], uint32(len(d.Bytes)))
		}
		jm.SetPassiveDataPtr(uintptr(unsafe.Pointer(&desc[0])))
		passiveDataDesc = desc
	}
	var funcRefDescs []byte
	var tableDesc []byte
	var tableDescPtr uintptr
	if tablesForImage && c.HasTable {
		// Allocate descriptor arena for local functions (slot 0 = null sentinel).
		nFuncs := len(c.FuncTypeID)
		funcRefDescs = ar.Alloc((nFuncs + 1) * runtime.FuncRefDescBytes)
		selfLinMem := uint64(jm.LinMemBase())
		regABIEnabled := !c.registerABIDisabled
		for fidx := 0; fidx < nFuncs; fidx++ {
			if railshotNonCallableFunction(c, fidx) {
				continue
			}
			off := (fidx + 1) * runtime.FuncRefDescBytes
			entryOff := c.Entry[fidx]
			internal := entryOff
			if fidx < len(c.InternalEntry) {
				internal = internalEntryOffset(c.InternalEntry[fidx])
			}
			localRegABI := regABIEnabled && funcSigLocalRegABI(c.Funcs[fidx])
			stagedTailRegABI := regABIEnabled && c.stagedFeatures().IsEnabled(CoreFeatureTailCall) && (localRegABI || funcSigReferenceResultRegABI(c.Funcs[fidx]))
			if internal == entryOff && (localRegABI || stagedTailRegABI) {
				continue
			}
			code := uint64(base) + uint64(entryOff)
			kind := abi.FuncRefEntryLocalWrapper
			localInternalRegABI := regABIEnabled && funcSigIntRegABI(c.Funcs[fidx])
			if goruntime.GOARCH == "arm64" {
				localInternalRegABI = localRegABI || (regABIEnabled && c.gcV6ABI && funcSigV6RefRegABI(c.Funcs[fidx]))
			} else if goruntime.GOARCH == "amd64" {
				localInternalRegABI = localInternalRegABI || (regABIEnabled && funcSigAMD64ScalarRegABI(c.Funcs[fidx])) || (regABIEnabled && c.gcV6ABI && funcSigV6RefRegABI(c.Funcs[fidx]))
			}
			if internal != entryOff && (localInternalRegABI || stagedTailRegABI) {
				code = uint64(base) + uint64(internal)
				kind = abi.FuncRefEntryInternal
			}
			taggedHome, ok := abi.TagFuncRefHome(selfLinMem, kind)
			if !ok {
				c.releaseCode()
				runtime.ReleaseArena(ar)
				cleanupMem()
				return nil, fmt.Errorf("instantiate: function %d home pointer collides with descriptor entry tags", fidx)
			}
			binary.LittleEndian.PutUint64(funcRefDescs[off+runtime.TableEntryCodePtrOffset:], code)
			binary.LittleEndian.PutUint64(funcRefDescs[off+runtime.TableEntryHomeLinMemOffset:], taggedHome)
			binary.LittleEndian.PutUint64(funcRefDescs[off+runtime.TableEntrySigKeyOffset:], c.funcTypeKey(fidx))
			binary.LittleEndian.PutUint64(funcRefDescs[off+runtime.TableEntryRefSlotOffset:], uint64(uintptr(unsafe.Pointer(&funcRefDescs[off]))))
			binary.LittleEndian.PutUint64(funcRefDescs[off+runtime.FuncRefContextOffset:], uint64(nativeContextPtr))
		}
		jm.SetFuncRefDesc(uintptr(unsafe.Pointer(&funcRefDescs[0])))

		td := c.tableDef(0)
		capacity := c.tableRuntimeCapacity(0)
		tableDesc = ar.Alloc(8 + capacity*runtime.TableEntryBytes)
		binary.LittleEndian.PutUint32(tableDesc, uint32(td.Size))
		binary.LittleEndian.PutUint32(tableDesc[4:], uint32(capacity))
		for seg, el := range c.Elems {
			elemBase := uint64(el.Offset.Base)
			end := elemBase + uint64(len(el.Values))
			if end < elemBase || end > uint64(td.Size) {
				c.releaseCode()
				runtime.ReleaseArena(ar)
				cleanupMem()
				return nil, fmt.Errorf("active element segment %d out of bounds on table 0: offset %d + length %d > table size %d", seg, elemBase, len(el.Values), td.Size)
			}
			for k, value := range el.Values {
				off := 8 + (int(elemBase)+k)*runtime.TableEntryBytes
				if value.Null || value.FuncIndex == nullFuncRefIndex {
					clear(tableDesc[off : off+runtime.TableEntryBytes])
					continue
				}
				payload := int(value.FuncIndex) + 1
				if payload > 0 && payload < nFuncs+1 {
					srcOff := payload * runtime.FuncRefDescBytes
					copy(tableDesc[off:off+runtime.TableEntryBytes], funcRefDescs[srcOff:srcOff+runtime.TableEntryBytes])
				}
			}
		}
		tableDescPtr = uintptr(unsafe.Pointer(&tableDesc[0]))
		jm.SetTablePtr(tableDescPtr)
	}
	if activeDataForImage && c.activeDataCount() > 0 && ownsMem {
		if err := c.initializeOwnedActiveData(jm, globalCells); err != nil {
			c.releaseCode()
			runtime.ReleaseArena(ar)
			cleanupMem()
			return nil, err
		}
	}
	argsBytes, err := runtime.SlotBytes(c.maxParamSlots)
	if err != nil {
		c.releaseCode()
		runtime.ReleaseArena(ar)
		cleanupMem()
		return nil, wrapContextError("compiled metadata invalid", err)
	}
	resultsBytes, err := runtime.SlotBytes(c.maxResultSlots)
	if err != nil {
		c.releaseCode()
		runtime.ReleaseArena(ar)
		cleanupMem()
		return nil, wrapContextError("compiled metadata invalid", err)
	}
	serArgs := ar.Alloc(argsBytes)
	results := ar.Alloc(resultsBytes)
	trap := ar.Alloc(runtime.TrapBufferBytes)
	if err := jm.BindTrapCell(trap); err != nil {
		c.releaseCode()
		runtime.ReleaseArena(ar)
		cleanupMem()
		return nil, wrapContextError("bind trap cell", err)
	}
	if retainedNativeContextForImage {
		if controlOnlyNativeContextForImage {
			clear(nativeContext[:runtime.InstanceContextBytes])
			binary.LittleEndian.PutUint64(nativeContext, uint64(jm.CustomCtx()))
		} else {
			jm.CaptureInstanceContextBytes(nativeContext)
		}
	}
	in := &Instance{
		c: c, eng: eng, jm: jm, memory: memObj, ownsMem: ownsMem, ar: ar, base: base,
		globals: globals, globalCells: globalCells, passiveDataDesc: passiveDataDesc,
		tableDescPtr: tableDescPtr, tableDescLen: len(tableDesc), funcRefDescs: funcRefDescs,
		serArgs: serArgs, results: results, trap: trap,
		nativeContext:  nativeContextPtr,
		moduleIdentity: opts.moduleIdentity,
	}
	if guardedGrowthForImage && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" && c.boundsMode == BoundsChecksSignalsBased && c.HasMemory && c.MemMaxPages > c.MemMinPages {
		in.guardCommitPages = c.MemMinPages + 1
	}
	if c.maxResultSlots <= len(in.resultInline) {
		in.resultVals = in.resultInline[:c.maxResultSlots:c.maxResultSlots]
	} else {
		in.resultVals = make([]uint64, c.maxResultSlots)
	}
	independentInstances := c.independentInstances
	if opts.hasExecutionPolicy {
		independentInstances = opts.independentInstances
	}
	if c.allowsIndependentInstanceExecution(nil, independentInstances) {
		in.executionFlags.Store(executionFlagIndependent)
	}
	b.registeredInstance = in
	b.success = true
	return in, nil
}

func (b *instanceBuilder) instantiateWithCleanupTarget(mappingOwner *Compiled, cleanup *instanceConstructionCleanup, target *Instance) (*Instance, error) {
	if b.canInstantiateDirectWasm1(target) {
		return b.instantiateDirectWasm1(mappingOwner)
	}
	return coldInstantiateFullHook(b, mappingOwner, cleanup, target)
}

// All segments in a privately owned, single-memory instance can use the
// same host view. No guest runs while the initializer is being applied.
func (c *Compiled) initializeOwnedActiveData(jm *runtime.JobMemory, globals []*Global) error {
	lin, err := jm.HostBytesChecked()
	if err != nil {
		return fmt.Errorf("active data segment %d memory %d host access: %w", 0, 0, err)
	}
	if denseActiveDataEnabled {
		if data := c.compactData; data != nil && data.dense {
			start := uint64(data.denseOffset)
			end := start + uint64(len(data.bytes))
			if end <= uint64(len(lin)) {
				copy(lin[int(start):int(end)], data.bytes)
				return nil
			}
		}
	}
	memory64 := c.memoryDir != nil && len(c.memoryDir.defs) != 0 && c.memoryDir.defs[0].Addr64
	if cd := c.compactData; cd != nil {
		for seg, r := range cd.records {
			if r.memoryIndex != 0 {
				return fmt.Errorf("active data segment %d memory index %d is unavailable", seg, r.memoryIndex)
			}
			d := DataInit{MemoryIndex: r.memoryIndex, Offset: OffsetInit{Base: r.offset}, Bytes: cd.bytes[r.start:r.end:r.end]}
			if err := c.applyActiveData(lin, d, seg, memory64, globals); err != nil {
				return err
			}
		}
		return nil
	}
	for seg, d := range c.Data {
		if d.MemoryIndex != 0 {
			return fmt.Errorf("active data segment %d memory index %d is unavailable", seg, d.MemoryIndex)
		}
		if err := c.applyActiveData(lin, d, seg, memory64, globals); err != nil {
			return err
		}
	}
	return nil
}

func (c *Compiled) applyActiveData(lin []byte, d DataInit, seg int, memory64 bool, globalCells []*Global) error {
	off := uint64(d.Offset.Base)
	if d.Offset.needsRuntimeOffset() {
		value, err := activeSegmentOffset(c, globalCells, d.Offset, constExprDataOffset, memory64)
		if err != nil {
			return wrapContextError("data offset", err)
		}
		off = value
	}
	length := uint64(len(d.Bytes))
	if off > ^uint64(0)-length {
		return fmt.Errorf("active data segment %d out of bounds on memory %d: offset %d + length %d overflows u64", seg, d.MemoryIndex, off, length)
	}
	end := off + length
	if end > uint64(len(lin)) {
		return fmt.Errorf("active data segment %d out of bounds on memory %d: offset %d + length %d > memory size %d", seg, d.MemoryIndex, off, length, len(lin))
	}
	copy(lin[int(off):int(end)], d.Bytes)
	return nil
}

func callImportedStart(fn syncHostBinding, caller instanceHostModule) (err error) {
	defer caller.scope.end(caller.generation, caller.parentGeneration)
	completed := false
	defer func() {
		recovered := recover()
		if !completed || recovered != nil {
			switch value := recovered.(type) {
			case HostTrap:
				err = value.Err
				if err == nil {
					err = fmt.Errorf("wago: host trapped without an error")
				}
			case *HostTrap:
				if value == nil || value.Err == nil {
					err = fmt.Errorf("wago: host trapped without an error")
				} else {
					err = value.Err
				}
			case HostExit:
				err = &ExitError{Code: value.Code}
			case *HostExit:
				if value == nil {
					err = errors.New("host start panicked with a nil *HostExit")
				} else {
					err = &ExitError{Code: value.Code}
				}
			case error:
				err = wrapContextError("host start panicked", value)
			default:
				err = fmt.Errorf("host start panicked: %v", value)
			}
		}
	}()
	fn.call(caller, nil, nil)
	completed = true
	return nil
}

func (c *Compiled) needsPublicFuncrefHostReentry() bool {
	if c == nil {
		return false
	}
	for _, sig := range c.Funcs {
		if hasValType(sig.Params, ValFuncRef) {
			return true
		}
	}
	if tablesForImage && c.hasFuncrefTable() {
		if c.hasTableExportMetadata {
			for _, tableIdx := range c.tableExports {
				if c.tableElementType(tableIdx) == ValFuncRef {
					return true
				}
			}
		} else if c.HasTable && c.tableElementType(0) == ValFuncRef {
			return true
		}
	}
	for i := range c.Globals {
		if c.Globals[i].Type == ValFuncRef {
			return true
		}
	}
	return false
}

// localRegABIMaxGPRegs matches len(intArgRegs) in the amd64/arm64 Railshot
// backends. Internal Wasm-to-Wasm register-ABI calls always use up to 8 GP
// argument registers, even on builds (such as TinyGo) where host-to-Wasm
// preparedDirectWideMaxArgs is smaller.
const localRegABIMaxGPRegs = 8

func funcSigLocalRegABI(sig FuncSig) bool {
	if len(sig.Results) > localRegABIMaxGPRegs && !(preparedDirectFloatSupported && len(sig.Results) <= 8 && preparedDirectFloatSignature(sig)) ||
		len(sig.Results) > 2 && !preparedDirectWideSupported {
		return false
	}
	gp, fp := 0, 0
	for _, t := range sig.Params {
		switch t {
		case ValI32, ValI64:
			gp++
		case ValF32, ValF64:
			fp++
		default:
			return false
		}
	}
	if gp > localRegABIMaxGPRegs || fp > 8 {
		return false
	}
	for _, t := range sig.Results {
		if t != ValI32 && t != ValI64 && t != ValF32 && t != ValF64 {
			return false
		}
	}
	if len(sig.Results) == 2 && !preparedDirectFloatSupported {
		return (sig.Results[0] == ValI32 || sig.Results[0] == ValI64) &&
			(sig.Results[1] == ValI32 || sig.Results[1] == ValI64)
	}
	if len(sig.Results) > 2 {
		allInt, allFloat := fp == 0, preparedDirectFloatSupported && gp == 0 && len(sig.Results) <= 8
		resGP, resFP := 0, 0
		for _, t := range sig.Results {
			allInt = allInt && (t == ValI32 || t == ValI64)
			allFloat = allFloat && (t == ValF32 || t == ValF64)
			if t == ValF32 || t == ValF64 {
				resFP++
			} else {
				resGP++
			}
		}
		mixed := preparedDirectFloatSupported && len(sig.Results) <= 4 && resGP > 0 && resFP > 0 && resGP <= 2 && resFP <= 2
		return allInt || allFloat || mixed
	}
	return true
}

func funcSigV6RefRegABI(sig FuncSig) bool {
	if len(sig.Results) > 1 {
		return false
	}
	gp, fp := 0, 0
	for _, t := range sig.Params {
		switch t {
		case ValI32, ValI64, ValFuncRef, ValExternRef, ValAnyRef, ValExnRef, ValI31Ref:
			gp++
		case ValF32, ValF64:
			fp++
		default:
			return false
		}
	}
	if gp > 8 || fp > 8 {
		return false
	}
	for _, t := range sig.Results {
		switch t {
		case ValI32, ValI64, ValF32, ValF64, ValFuncRef, ValExternRef, ValAnyRef, ValExnRef, ValI31Ref:
		default:
			return false
		}
	}
	return true
}

func funcSigReferenceResultRegABI(sig FuncSig) bool {
	if len(sig.Results) != 1 || sig.Results[0] != ValFuncRef {
		return false
	}
	gp, fp := 0, 0
	for _, t := range sig.Params {
		switch t {
		case ValI32, ValI64:
			gp++
		case ValF32, ValF64:
			fp++
		default:
			return false
		}
	}
	return gp <= 7 && fp <= 8
}

func funcSigAMD64ScalarRegABI(sig FuncSig) bool {
	if len(sig.Results) > 1 {
		return false
	}
	gp, fp := 0, 0
	for _, t := range sig.Params {
		switch t {
		case ValI32, ValI64:
			gp++
		case ValF32, ValF64:
			fp++
		default:
			return false
		}
	}
	if gp > 8 || fp > 8 {
		return false
	}
	for _, t := range sig.Results {
		switch t {
		case ValI32, ValI64, ValF32, ValF64:
		default:
			return false
		}
	}
	return true
}

func funcSigIntRegABI(sig FuncSig) bool {
	// Up to two integer results ride the register ABI (RAX/RDX on amd64, X0/X1 on
	// arm64); the int-only check below covers both result types.
	if len(sig.Results) > 2 || len(sig.Params) > 8 {
		return false
	}
	for _, t := range sig.Params {
		if t != ValI32 && t != ValI64 {
			return false
		}
	}
	for _, t := range sig.Results {
		if t != ValI32 && t != ValI64 {
			return false
		}
	}
	return true
}

// buildHostFuncThunks resolves wrapper-ABI targets for every host-bound import.
// Ordinary targets are immutable and shared with the Compiled code image;
// HostFuncRef dispatch indexes remain instance-specific.
const noHostThunkOffset = -1

func hostThunkAddr(fidx int, sharedBase uintptr, sharedOffsets []int, ownedAddr map[uint32]uint64) (uint64, bool) {
	if ownedAddr != nil {
		if addr := ownedAddr[uint32(fidx)]; addr != 0 {
			return addr, true
		}
	}
	if fidx >= 0 && fidx < len(sharedOffsets) && sharedOffsets[fidx] != noHostThunkOffset {
		return uint64(sharedBase) + uint64(sharedOffsets[fidx]), true
	}
	return 0, false
}

func buildHostFuncThunks(c *Compiled, imports resolvedImports, syncMode bool, arena *runtime.Arena, callerHome, callerContext uintptr, construction *railshotNativeImportConstruction) (sharedBase uintptr, sharedOffsets []int, ownedAddr map[uint32]uint64, ownedMem []byte, err error) {
	railshotInitNativeImportConstruction(construction, c, imports)
	var blob []byte
	offs := map[uint32]int{}
	needsShared := false
	for fidx := 0; fidx < c.NumImports; fidx++ {
		displayKey := c.Imports[fidx]
		key := c.functionImportBindingKey(fidx)
		if export, isCross := imports[key].(*InstanceExport); isCross {
			code, handled, nativeErr := railshotNativeImportCode(c, export, arena, callerHome, callerContext, fidx, construction)
			if nativeErr != nil {
				return 0, nil, nil, nil, nativeErr
			}
			if handled {
				blob = railshotAlignNativeImportBlob(blob)
				offs[uint32(fidx)] = len(blob)
				railshotRecordNativeImportSpan(construction, fidx, len(blob), len(code))
				blob = append(blob, code...)
			}
			continue // cross-instance funcref, not a host function
		}
		if referenceStoreForImage && syncMode {
			if owner, ok := imports[key].(*HostFuncRef); ok && owner != nil {
				if _, direct := owner.directNumericBinding(); direct && !railshotRequiresPrivateOwnedHostThunk(c) {
					needsShared = true
					continue
				}
				if fidx >= len(c.importFuncSigs) {
					return 0, nil, nil, nil, fmt.Errorf("import %q wrapper signature is missing", displayKey)
				}
				sig := c.importFuncSigs[fidx]
				paramSlots, slotErr := valTypesSlots(sig.Params)
				if slotErr != nil {
					return 0, nil, nil, nil, fmt.Errorf("import %q wrapper params: %w", displayKey, slotErr)
				}
				resultSlots, slotErr := valTypesSlots(sig.Results)
				if slotErr != nil {
					return 0, nil, nil, nil, fmt.Errorf("import %q wrapper results: %w", displayKey, slotErr)
				}
				owner.mu.Lock()
				dispatchIndex := owner.dispatchIndex
				owner.mu.Unlock()
				if binding, ok := owner.dispatchBinding(c, fidx); ok {
					dispatchIndex = binding.dispatchIndex
				}
				blob = railshotAlignNativeImportBlob(blob)
				offs[uint32(fidx)] = len(blob)
				code, err := railshotOwnedHostThunk(construction, fidx, hostFuncRefDispatchBit|dispatchIndex, paramSlots, resultSlots)
				if err != nil {
					return 0, nil, nil, nil, err
				}
				railshotRecordNativeImportSpan(construction, fidx, len(blob), len(code))
				blob = append(blob, code...)
				continue
			}
			needsShared = true
			continue
		}
		if !isHostCallback(imports[key]) {
			if imports[key] != nil {
				return 0, nil, nil, nil, fmt.Errorf("import %q is %T; async host wrappers require wago.I32HostEvent", displayKey, imports[key])
			}
		}
		needsShared = true
	}
	if needsShared {
		sharedBase, sharedOffsets, err = c.sharedHostFuncThunks(syncMode)
		if err != nil {
			return 0, nil, nil, nil, err
		}
	}
	if len(blob) == 0 {
		return sharedBase, sharedOffsets, nil, nil, nil
	}
	mem, base, err := c.mapPrivateThunkCode(blob)
	if err != nil {
		return 0, nil, nil, nil, wrapContextError("host import wrapper thunk", err)
	}
	railshotFinishNativeImportConstruction(construction, mem, base, len(blob))
	c.registerProfileThunks(base, mem[:len(blob)], offs)
	addr := make(map[uint32]uint64, len(offs))
	for fidx, o := range offs {
		addr[fidx] = uint64(base) + uint64(o)
	}
	return sharedBase, sharedOffsets, addr, mem, nil
}

func (c *Compiled) sharedHostFuncThunks(syncMode bool) (uintptr, []int, error) {
	if c.NumImports == 0 {
		return 0, nil, nil
	}
	cacheIndex := 0
	if syncMode {
		cacheIndex = 1
	}
	cc := c.codeCache
	cc.mu.Lock()
	defer cc.mu.Unlock()
	memo := c.loadValidateMemo()
	if memo == nil {
		return 0, nil, errors.New("shared host import wrapper thunk: validation metadata is missing")
	}
	if err := c.releaseFailedPublicationMappingsLocked(); err != nil {
		return 0, nil, wrapContextError("release failed host import wrapper thunks", err)
	}
	cache := &memo.hostThunks[cacheIndex]
	if cache.mem != nil {
		return cache.base, cache.offsets, nil
	}
	offsets := make([]int, c.NumImports)
	var construction railshotHostThunkConstruction
	if syncMode {
		railshotInitHostThunkConstruction(&construction, c)
	}
	var blob []byte
	for fidx := 0; fidx < c.NumImports; fidx++ {
		offsets[fidx] = noHostThunkOffset
		if syncMode {
			if fidx >= len(c.importFuncSigs) {
				return 0, nil, fmt.Errorf("import %q wrapper signature is missing", c.Imports[fidx])
			}
			sig := c.importFuncSigs[fidx]
			paramSlots, err := valTypesSlots(sig.Params)
			if err != nil {
				return 0, nil, fmt.Errorf("import %q wrapper params: %w", c.Imports[fidx], err)
			}
			resultSlots, err := valTypesSlots(sig.Results)
			if err != nil {
				return 0, nil, fmt.Errorf("import %q wrapper results: %w", c.Imports[fidx], err)
			}
			blob = railshotAlignNativeImportBlob(blob)
			offsets[fidx] = len(blob)
			code, err := railshotCertifiedHostThunk(&construction, fidx, uint32(fidx), paramSlots, resultSlots, false)
			if err != nil {
				return 0, nil, err
			}
			railshotRecordHostThunkSpan(&construction, fidx, len(blob))
			blob = append(blob, code...)
			continue
		}
		offsets[fidx] = len(blob)
		blob = append(blob, railshotHostIndirectThunk(uint32(fidx))...)
	}
	mem, base, err := c.mapThunkCode(blob)
	if err != nil {
		cache.mem, cache.base, cache.offsets = mem, 0, nil
		return 0, nil, wrapContextError("shared host import wrapper thunk", err)
	}
	if codeProfileEnabled {
		profileOffsets := make(map[uint32]int, len(offsets))
		for i, off := range offsets {
			if off >= 0 {
				profileOffsets[uint32(i)] = off
			}
		}
		c.registerProfileThunks(base, mem[:len(blob)], profileOffsets)
	}
	cache.mem, cache.base, cache.offsets = mem, base, offsets
	railshotFinishHostThunkConstruction(&construction, len(blob))
	cache.railshotHostThunkConstruction = construction
	return base, offsets, nil
}
