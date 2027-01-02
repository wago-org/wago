// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone

package wago

import (
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
	wruntime "github.com/wago-org/wago/src/core/runtime"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

func compileWithValidatedModuleFull(
	cfg *RuntimeConfig,
	wasmBytes []byte,
	m *wasm.Module,
	validationAnalysis *wasm.ValidatedModuleAnalysis,
	requirements *moduleRequirements,
	features frontend.Features,
	validationFeatures wasm.ValidationFeatures,
	workers int,
	instructions pluginInstructions,
) (*Compiled, error) {
	if cfg != nil && cfg.optimizations == nil && optKnobMutated.Load() {
		cp := *cfg
		cp.initializeOptimizationDefaults()
		cfg = &cp
	}
	validationLimits := wasm.ValidationLimits{MaxFunctionLocals: cfg.maxFunctionLocals, MaxMemoriesPerModule: cfg.maxMemoriesPerModule}
	usePrivateGCView := wasmGCBuilt && goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux" &&
		cfg.codeProfile == nil && !hasPluginInstructions(instructions) && len(m.BranchHints) == 0 &&
		os.Getenv("WAGO_AMD64_NO_GC_CARRIER_ELISION") != "1" && gcOptionMayContainCarrier(m)
	if usePrivateGCView {
		for _, custom := range m.Customs {
			if custom.Name == "metadata.code.branch_hint" {
				usePrivateGCView = false
				break
			}
		}
	}
	return compileWithValidatedModuleInner(cfg, wasmBytes, m, validationAnalysis, requirements, features, validationFeatures, validationLimits, workers, instructions, usePrivateGCView, nil, wasmBytes)
}

//go:noinline
func classifyFullCompileValidationError(
	m *wasm.Module,
	wasmBytes []byte,
	decodeFeatures wasm.ValidationFeatures,
	features frontend.Features,
	deferredSyntax bool,
	valErr error,
) error {
	if deferredSyntax {
		if _, syntaxErr := wasm.DecodeModuleWithFeatures(wasmBytes, decodeFeatures); syntaxErr != nil {
			return wrapContextError("decode", syntaxErr)
		}
	}
	// Proposal-aware decoding can expose a structurally unsupported module to
	// validation before the validator has complete proposal subtyping rules.
	// Compile must still fail clearly as unsupported rather than mislabeling a
	// valid proposal module as an ordinary core type error.
	requirements := analyzeModuleRequirements(m)
	narrowFrontendFeatures(&features, requirements.features)
	if unsupported := frontend.RejectUnsupportedWithFeatures(m, features); unsupported != nil && isUnsupportedProposalError(unsupported) {
		return wrapContextError("compile", unsupported)
	}
	return wrapContextError("validate", valErr)
}

func compileWithFrontendFeaturesAndInstructionsFull(cfg *RuntimeConfig, wasmBytes []byte, features frontend.Features, instructions pluginInstructions) (*Compiled, error) {
	if cfg != nil && cfg.optimizations == nil && optKnobMutated.Load() {
		cp := *cfg
		cp.initializeOptimizationDefaults()
		cfg = &cp
	}
	railshotConfigureFrontendTable64(&features)
	if cfg.maxModuleBytes != 0 && uint64(len(wasmBytes)) > cfg.maxModuleBytes {
		return nil, &wruntime.ResourceLimitError{
			Resource:  "module bytes",
			Scope:     "compile",
			Requested: uint64(len(wasmBytes)),
			Limit:     cfg.maxModuleBytes,
		}
	}
	decodeFeatures := wasm.ValidationFeatures{MultiMemory: features.MultiMemory}
	source := wasmBytes
	var staged *wruntime.Arena
	if compilerInputStaging && !(lazyCompilationSupported && cfg.lazyCompilation) && !(tierUpCompilationSupported && cfg.tierUp) && len(wasmBytes) >= 128<<10 && len(wasmBytes) <= 1<<20 &&
		cfg.codeProfile == nil && !codegen.SourceChecks && !hasPluginInstructions(instructions) {
		staged, _ = wruntime.NewArena(len(wasmBytes))
		if staged != nil {
			defer staged.Close()
			source = staged.AllocNoZero(len(wasmBytes))
			source = source[:len(source):len(source)]
			copy(source, wasmBytes)
		}
	}
	var decodeScratch *wasm.CompilerDecodeScratch
	if retainCompilerDecodeScratch && !(lazyCompilationSupported && cfg.lazyCompilation) && !(tierUpCompilationSupported && cfg.tierUp) &&
		cfg.codeProfile == nil && !codegen.SourceChecks && !hasPluginInstructions(instructions) {
		decodeScratch = borrowCompilerDecodeScratch()
		defer returnCompilerDecodeScratch(decodeScratch)
	}
	m, deferredSyntax, err := decodeCompilerSource(source, decodeFeatures, decodeScratch)
	if err != nil {
		return nil, wrapContextError("decode", err)
	}
	workers := functionWorkersForModule(m, cfg.functionWorkers)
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
	usePrivateGCView := wasmGCBuilt && goruntime.GOARCH == "amd64" && goruntime.GOOS == "linux" &&
		cfg.codeProfile == nil && !hasPluginInstructions(instructions) && len(m.BranchHints) == 0 &&
		os.Getenv("WAGO_AMD64_NO_GC_CARRIER_ELISION") != "1" && gcOptionMayContainCarrier(m)
	if usePrivateGCView {
		for _, custom := range m.Customs {
			if custom.Name == "metadata.code.branch_hint" {
				usePrivateGCView = false
				break
			}
		}
	}
	if err := wasm.ValidateModuleWithAnalysis(m, validationFeatures, workers, validationLimits, &validationAnalysis); err != nil {
		return nil, classifyFullCompileValidationError(m, wasmBytes, decodeFeatures, features, deferredSyntax, err)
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
	return compileWithValidatedModuleInner(cfg, wasmBytes, m, &validationAnalysis, &requirements, features, validationFeatures, validationLimits, workers, instructions, usePrivateGCView, staged, source)
}

func compileWithValidatedModuleInner(
	cfg *RuntimeConfig,
	wasmBytes []byte,
	m *wasm.Module,
	validationAnalysis *wasm.ValidatedModuleAnalysis,
	requirements *moduleRequirements,
	features frontend.Features,
	validationFeatures wasm.ValidationFeatures,
	validationLimits wasm.ValidationLimits,
	workers int,
	instructions pluginInstructions,
	usePrivateGCView bool,
	staged *wruntime.Arena,
	source []byte,
) (*Compiled, error) {
	var err error
	requiredByModule := requirements.features
	if err := railshotAdmitSource(wasmBytes, m, requiredByModule); err != nil {
		return nil, wrapContextError("compile", err)
	}
	narrowFrontendFeatures(&features, requiredByModule)
	if buildfeatures.Threads != 0 && requiredByModule.IsEnabled(CoreFeatureThreads) {
		if err := validateThreadedExecutionBoundary(m, cfg.boundsChecks, validationAnalysis); err != nil {
			return nil, wrapContextError("compile", err)
		}
	}
	var customInstructions map[uint32]coreplugins.Instruction
	if pluginRuntimeBuilt {
		customInstructions, err = resolveInstructionLowerings(m, instructions)
		if err != nil {
			return nil, err
		}
	}
	atomicWaitHelpers := buildfeatures.Threads != 0 && (requirements.atomicWaitHelpers || threadedGrowthHelpers(m))
	var gcProd gcCompileProducts
	needGCProductScan := (buildfeatures.GC != 0 || referenceSignaturesBuilt) &&
		(requiredByModule.IsEnabled(CoreFeatureGC) ||
			requiredByModule.IsEnabled(CoreFeatureTypedFunctionReferences) ||
			requiredByModule.IsEnabled(CoreFeatureReferenceTypes) ||
			len(customInstructions) != 0)
	if needGCProductScan {
		gcProd, err = coldAnalyzeGCHook(cfg, wasmBytes, m, requirements, requiredByModule, features, customInstructions)
		if err != nil {
			return nil, err
		}
	}
	v6FastGC := gcProd.v6FastGC
	structuralProduct := gcProd.structuralProduct
	gcTypeSubtypingProduct := gcProd.gcTypeSubtypingProduct
	gcStructProduct := gcProd.gcStructProduct
	gcArrayProduct := gcProd.gcArrayProduct
	gcI31Product := gcProd.gcI31Product
	nullReferenceProduct := gcProd.nullReferenceProduct
	metadataOnlyTypes := gcProd.metadataOnlyTypes
	exactGCRootedScalarSource := gcProd.exactGCRootedScalarSource
	if buildfeatures.MultiMemory != 0 && features.MultiMemory && m.MemCount() > 1 {
		if !supportsMultiMemoryBackend(goruntime.GOOS, goruntime.GOARCH) {
			return nil, fmt.Errorf("compile: unsupported memory multi-memory staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
		}
	}
	if buildfeatures.TailCall != 0 && features.TailCalls && requiredByModule.IsEnabled(CoreFeatureTailCall) && !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !railshotNativeTailSource() && railshotStagedTailFeatures(cfg) == 0 {
		return nil, fmt.Errorf("compile: unsupported instruction tail-call staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
	}
	if buildfeatures.ExceptionHandling != 0 && features.ExceptionHandling {
		if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !railshotExceptionHandlingSource(m) {
			return nil, fmt.Errorf("compile: unsupported exception handling staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
		}
	}
	usesMemory64 := false
	for i := uint32(0); i < uint32(m.MemCount()); i++ {
		if mt, ok := m.MemoryType(i); ok && mt.Limits.Addr64 {
			usesMemory64 = true
		}
	}
	usesTable64 := false
	for i := uint32(0); i < uint32(m.TableCount()); i++ {
		if tt, ok := m.TableType(i); ok && tt.Limits.Addr64 {
			usesTable64 = true
		}
	}
	if buildfeatures.Table64 != 0 && features.Table64 && usesTable64 {
		if err := coldValidateTable64Hook(m); err != nil {
			return nil, err
		}
	}
	if buildfeatures.Memory64 != 0 && features.Memory64 && usesMemory64 {
		if !supportsMemory64Backend(goruntime.GOOS, goruntime.GOARCH) {
			return nil, fmt.Errorf("compile: unsupported memory memory64 staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
		}
		for i := uint32(0); i < uint32(m.MemCount()); i++ {
			_, ok := m.MemoryType(i)
			if !ok {
				return nil, fmt.Errorf("compile: staged memory64 memory %d type is unavailable", i)
			}
		}
	}
	moduleFacts := requirements.moduleFacts
	if err := frontend.RejectUnsupportedWithFeaturesFactsAndValidation(m, features, moduleFacts, validationAnalysis); err != nil {
		return nil, wrapContextError("compile", err)
	}
	gcOptChanged := false
	if buildfeatures.GC != 0 && requiredByModule.IsEnabled(CoreFeatureGC) && cfg.features.IsEnabled(CoreFeatureGC) && supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !(codeProfileEnabled && cfg.codeProfile != nil) {
		if coldOptimizeWasmGCHook(m) {
			validationAnalysis.RebindForOptimizedCodeInPlace(m)
			gcOptChanged = true
		}
	}
	var gcBodyViews map[uint32]codegen.GCBodyView
	if usePrivateGCView {
		optionView, viewErr := coldBuildGCOptionViewHk(m, cfg.maxFunctionLocals)
		if viewErr != nil {
			return nil, wrapContextError("private GC view", viewErr)
		}
		if optionView != nil {
			var updatedAnalysis wasm.ValidatedModuleAnalysis
			m, updatedAnalysis, err = optionView.applyEdits(m, validationAnalysis, validationFeatures, workers, validationLimits)
			*validationAnalysis = updatedAnalysis
			if err != nil {
				return nil, wrapContextError("private GC validation", err)
			}
			analyzeModuleRequirementsWithValidationInto(m, validationAnalysis, requirements)
			gcBodyViews = optionView.metadata()
		}
	}
	ownedExceptionReferences := buildfeatures.ExceptionHandling != 0 && requiredByModule.IsEnabled(CoreFeatureExceptionHandling) && railshotManagedExceptionReferences(m)
	gcMetadata, err := frontend.BuildCompileTypeMetadata(m, frontend.GCTypeMetadataOptions{OwnedExceptionReferences: ownedExceptionReferences})
	if err != nil {
		return nil, wrapContextError("gc descriptors", err)
	}
	gcDescs := gcMetadata.Descs
	var unsafeDirectTailImports []uint64
	if buildfeatures.TailCall != 0 && features.TailCalls && requiredByModule.IsEnabled(CoreFeatureTailCall) && m.ImportedFuncCount() > 0 {
		unsafeDirectTailImports, err = unsafeDirectTailImportBitset(m)
		if err != nil {
			return nil, wrapContextError("compile: direct imported tail metadata", err)
		}
	}
	// Architectures that always use the sync-host dispatcher can compile host
	// defaults up front; others defer returning imports until link time.
	boundsMode := effectiveCompileBoundsMode(cfg.boundsChecks, m)
	elide := boundsMode == BoundsChecksSignalsBased
	importedFuncs := m.ImportedFuncCount()
	dynamicBindings := make([]railshotImportBinding, importedFuncs)
	for i := range dynamicBindings {
		dynamicBindings[i] = railshotImportBinding{Dynamic: true, ImportIndex: uint32(i), EHTransfer: features.ExceptionHandling}
	}
	pressureAt, pressure := compileMemoryPressure(len(wasmBytes))
	genericGCExecution := gcStructProduct == stagedGCStructGeneric || (v6FastGC && gcStructProduct == stagedGCStructExtern) || gcArrayProduct == stagedGCArrayProductNewData || gcArrayProduct == stagedGCArrayProductNewElem || gcArrayProduct == stagedGCArrayProductGeneric
	collectorReferenceCallBoundary := needGCProductScan && nativeCollectorFrameRootsBuilt && moduleHasCollectorReferenceCallBoundary(m)
	gcAllocationSites := needGCProductScan && nativeCollectorFrameRootsBuilt && moduleHasGCAllocationSitesWithValidation(m, validationAnalysis)
	if gcOptChanged && needGCProductScan && nativeCollectorFrameRootsBuilt {
		gcAllocationSites = moduleHasGCAllocationSites(m)
	}
	// These exact source products retain their bounded persistent-root proof and
	// fixed artifact image. Generic collector calls use frame-root maps.
	boundedPersistentGCRoots := gcProd.boundedPersistentGCRoots
	opaqueExternFrames := nativeCollectorBuilt && compiledArchitecture == 4 && exactGCRootedScalarSource && len(m.Code) > 0 &&
		(requiredByModule.IsEnabled(CoreFeatureGC) || moduleHasOpaqueExternTable(m)) && moduleHasOpaqueExternSignatures(m) &&
		!genericGCExecution && !boundedPersistentGCRoots && !ownedExceptionReferences && !collectorReferenceCallBoundary && !moduleHasInternalCollectorReferenceFunctions(m)
	rootedReferenceDeclarations := opaqueExternFrames || compiledArchitecture == 4 && exactGCRootedScalarSource && (!metadataOnlyTypes || opaqueExternFrames) && gcStructProduct == 0 && gcArrayProduct == 0 && !gcAllocationSites && (opaqueExternFrames || moduleHasInternalCollectorReferenceFunctions(m) || collectorReferenceCallBoundary)
	exactNativeGCRoots := nativeCollectorFrameRootsBuilt && (genericGCExecution || collectorReferenceCallBoundary && !boundedPersistentGCRoots || ownedExceptionReferences || rootedReferenceDeclarations)
	functionEnvironmentFrames := nativeCollectorBuilt && compiledArchitecture == 4 && exactNativeGCRoots && !ownedExceptionReferences && !wasm.ModuleFunctionReferenceStorage(m) && wasm.ModuleFunctionReferenceCarriers(m)
	var gcFrameRootDiagnostic string
	var gcFrameRoots *shared.GCModuleFrameRootPlan
	gcOptAnalysis := validationAnalysis
	if nativeCollectorFrameRootsBuilt && exactNativeGCRoots {
		frameArg3 := genericGCExecution
		if compiledArchitecture != 4 {
			frameArg3 = v6FastGC
		}
		gcFrameRoots = coldNewGCFrameRootsHook(m, exactNativeGCRoots, frameArg3, &gcFrameRootDiagnostic, gcOptAnalysis, customInstructions)
	}
	indexedFunctionRefTest, indexedFunctionRefCast := requirements.indexedFuncRefTest, requirements.indexedFuncRefCast
	indexedFunctionRefOps := indexedFunctionRefTest || indexedFunctionRefCast
	foreignFunctionSubtypeHelpers := needGCProductScan && railshotFunctionSubtypeHelpers(m, validationAnalysis)
	dynamicFuncRefTest := foreignFunctionSubtypeHelpers || indexedFunctionRefTest && !gcTypeSubtypingProduct.usesRefTest() && !gcTypeSubtypingProduct.usesRuntimeFunctionIdentity()
	if compiledArchitecture == 4 && metadataOnlyTypes && !foreignFunctionSubtypeHelpers {
		// Collector-free RV64 function tests/casts compare canonical descriptor
		// keys directly. They need no collector type-ID array per instance.
		dynamicFuncRefTest = false
	}
	gcFunctionRefTest := gcTypeSubtypingProduct.usesRefTest() || gcTypeSubtypingProduct.usesRuntimeFunctionIdentity() || indexedFunctionRefOps || foreignFunctionSubtypeHelpers
	var gcCodeStats *railshotModuleStats
	if (compilerTelemetryEnabled && cfg.gcCodeTelemetry) || (codeProfileEnabled && cfg.codeProfile != nil) {
		gcCodeStats = new(railshotModuleStats)
	}
	syncHostSlots := wruntime.MaxHostArity
	if importedFuncs > 0 {
		syncHostSlots, err = moduleSyncHostSlotCapacity(m)
		if err != nil {
			return nil, wrapContextError("compile", err)
		}
	}
	gcStructHelpers := gcStructProduct.requiresHelpers()
	gcArrayHelpers := gcArrayHelpersRequired(gcArrayProduct, gcStructProduct)
	usesGCHelpers := ownedExceptionReferences || rootedReferenceDeclarations || gcStructHelpers || gcArrayHelpers
	if wasmGCBuilt && usesGCHelpers {
		gcSlots, err := gcSyncHostSlotCapacity(gcMetadata.Descs)
		if err != nil {
			return nil, wrapContextError("compile", err)
		}
		if gcSlots > syncHostSlots {
			syncHostSlots = gcSlots
		}
		if goruntime.GOARCH == "riscv64" && gcArrayProduct == stagedGCArrayProductGeneric {
			syncHostSlots = max(syncHostSlots, rv64GenericArrayFixedSlots)
		}
	}
	compileOptions := railshotCompileOptions{BitCountFeatures: bitCountHostFeaturesSupported(), Workers: workers, OptimizationLevel: cfg.optLevel, DeferCodeMapping: deferCodeMappingDefault, Optimizations: cfg.optimizations, OptimizationSnapshot: cfg.optimizationSnapshot, OptimizationDeltas: cfg.optimizationDeltas, ElideBoundsChecks: elide, NoBoundsFacts: cfg.noDeferBounds, ImportBindings: dynamicBindings, SyncHostCalls: atomicWaitHelpers || ownedExceptionReferences || foreignFunctionSubtypeHelpers, SyncHostSlots: syncHostSlots, GCTypeSubtypingRefTest: gcFunctionRefTest, GCStructHelpers: gcStructHelpers, GCArrayHelpers: gcArrayHelpers, GCV6ABI: v6FastGC, GCFrameRoots: gcFrameRoots, Interruptible: !wruntime.HostInterruptSupported(), MemoryPressureAt: pressureAt, MemoryPressure: pressure, CustomInstructions: customInstructions, Codegen: codegen.Options{Module: codegen.ModuleInfo{GCTypeDescs: gcMetadata.Descs, GCTypeLayouts: gcMetadata.Layouts}}, Stats: gcCodeStats, SourceMaps: codeProfileEnabled && cfg.codeProfile.IncludeSources(), UnwindMaps: codeProfileEnabled && cfg.codeProfile.IncludeUnwind(), Profile: codeProfileEnabled && cfg.codeProfile != nil}
	setCapturedOptimizationSelection(&compileOptions, cfg)
	if err := railshotConfigureCPUFeatures(cfg, &compileOptions); err != nil {
		return nil, wrapContextError("compile", err)
	}
	compileOptions.Codegen.Module.GCBodyViews = gcBodyViews
	railshotConfigureResourceLimits(cfg, &compileOptions)
	if needGCProductScan {
		gcProd.applyCompileOptions(m, &compileOptions)
	}
	railshotConfigureNativeTail(requiredByModule, cfg, &compileOptions)
	useLazy := !gcOptChanged && lazyCompilationEligible(
		cfg, m, validationAnalysis, requiredByModule, len(customInstructions),
		exactNativeGCRoots, gcAllocationSites, gcStructHelpers, gcArrayHelpers, atomicWaitHelpers,
	)
	useTierUp := !useLazy && !gcOptChanged && tierUpCompilationEligible(
		cfg, m, validationAnalysis, requiredByModule, len(customInstructions),
		exactNativeGCRoots, gcAllocationSites, gcStructHelpers, gcArrayHelpers, atomicWaitHelpers,
	)
	var hostSegmentProofs *shared.HostSegmentProofs
	if !useLazy && !useTierUp && cfg.optEnabled("prepared-bounded-entry") && len(customInstructions) == 0 && importedFuncs > 0 && importedFuncs <= 64 && len(m.Code) != 0 {
		hostSegmentProofs = railshotHostSegmentProofs(m, &compileOptions)
	}
	var growCallCapacity int
	var growCalls *shared.GrowCallSummary
	if !useLazy && !useTierUp && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" && boundsMode == BoundsChecksSignalsBased && len(m.Code) <= 4096 && validationAnalysis.ValidFor(m) && validationAnalysis.Flags()&wasm.ValidatedFuncUsesMemoryGrow != 0 {
		railshotGrowCallCapacity(&compileOptions, &growCallCapacity)
		if _, multipleMemories := m.MemoryType(1); !multipleMemories && workers <= 1 && validationAnalysis.Flags()&wasm.ValidatedFuncHasDirectCall != 0 {
			growCalls = railshotGrowCallSummary(m, &compileOptions)
		}
	}
	var lazyState *compiledLazyState
	var cm *railshotCompiledModule
	if useLazy {
		lazyState, err = newCompiledLazyState(m, compileOptions, validationAnalysis)
		if err != nil {
			return nil, wrapContextError("compile", err)
		}
		if lazyState != nil {
			lazyEntry, lazyInternal := lazyState.entrySlices()
			cm = &railshotCompiledModule{
				Entry:                  lazyEntry,
				InternalEntry:          lazyInternal,
				PreparedIsolatedTables: lazyState.preparedIsolatedTables(),
			}
		} else {
			useLazy = false
		}
	} else if useTierUp {
		lazyState, err = newCompiledTierUpState(m, compileOptions, validationAnalysis)
		if err != nil {
			return nil, wrapContextError("compile", err)
		}
		if lazyState != nil {
			lazyEntry, lazyInternal := lazyState.entrySlices()
			cm = &railshotCompiledModule{
				Entry:                  lazyEntry,
				InternalEntry:          lazyInternal,
				PreparedIsolatedTables: lazyState.preparedIsolatedTables(),
			}
		} else {
			useTierUp = false
		}
	}
	if !useLazy && !useTierUp {
		maybeTinyGoCompileGC(len(wasmBytes))
		railshotEnableStaging(&compileOptions)
		cm, err = compileValidatedModuleEager(m, compileOptions, validationAnalysis, validationFeatures)
		if err != nil {
			return nil, wrapContextError("compile", err)
		}
	}
	keepCodeImage := false
	defer func() {
		if cm.CodeImage != nil && !keepCodeImage {
			_ = cm.CodeImage.Close()
		}
		if lazyState != nil && !keepCodeImage {
			_ = lazyState.close()
		}
	}()
	if cfg.maxNativeCodeBytes != 0 && uint64(len(cm.Code)) > cfg.maxNativeCodeBytes {
		return nil, &wruntime.ResourceLimitError{
			Resource:  "native code bytes",
			Scope:     "compile",
			Requested: uint64(len(cm.Code)),
			Limit:     cfg.maxNativeCodeBytes,
		}
	}
	code, entry, internalEntry := cm.Code, cm.Entry, cm.InternalEntry
	if !useLazy && !useTierUp {
		if (goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64" && cfg.optEnabled("direct-go-host-import")) && importedFuncs > 0 && len(customInstructions) == 0 && len(internalEntry) != 0 {
			internalEntry[0] = int(uint(internalEntry[0]) | goHostDispatchTagMask)
		}
		// Native Go leaf lowering needs no guest segment proof. Potentially
		// unbounded execution retains syscall scheduling; bounded entry separately
		// requires the whole-module proof below and the per-instance native binding.
		// This compile-only selection is a rollback policy.
		if goruntime.GOARCH != "riscv64" && wruntime.NativeScalarLeafSupported && cfg.optEnabled("native-leaf-host") && importedFuncs > 0 && len(customInstructions) == 0 && len(internalEntry) != 0 {
			internalEntry[0] = int(uint(internalEntry[0]) | nativeScalarLeafMask)
		}
		boundedSegments := false
		if goruntime.GOARCH != "riscv64" && cfg.optEnabled("prepared-bounded-entry") && len(customInstructions) == 0 && len(internalEntry) != 0 {
			boundedSegments = boundedModuleHostCodeWithProofs(m, false, hostSegmentProofs)
			if boundedSegments {
				internalEntry[0] = int(uint(internalEntry[0]) | directHostSegmentsMask)
			}
		}
		if goruntime.GOARCH != "riscv64" && wruntime.NativeScalarLeafSupported && cfg.optEnabled("prepared-bounded-entry") && len(customInstructions) == 0 && boundedModuleHostCodeWithProofs(m, true, hostSegmentProofs) && len(internalEntry) != 0 {
			internalEntry[0] = int(uint(internalEntry[0]) | nativeScalarBoundedMask)
		}
		if (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64") && boundedSegments && integerHostModuleRegistersFor(m, goruntime.GOARCH == "arm64") {
			internalEntry[0] = int(uint(internalEntry[0]) | integerHostContextMask)
		}
	}
	for i := range internalEntry {
		if i>>6 < len(cm.DirectPrepared) && cm.DirectPrepared[i>>6]&(uint64(1)<<uint(i&63)) != 0 {
			internalEntry[i] = markDirectPreparedEntry(internalEntry[i])
			// Imported native leaves need a binding proof in addition to the whole
			// module bound. Isolated entry admission supplies that proof; arbitrary
			// Go bindings cannot select any direct register entry for this module.
			if uint(internalEntry[0])&nativeScalarBoundedMask != 0 {
				internalEntry[i] = markDirectPreparedBoundedEntry(internalEntry[i])
			}
		}
		if i>>6 < len(cm.DirectPreparedLight) && cm.DirectPreparedLight[i>>6]&(uint64(1)<<uint(i&63)) != 0 {
			internalEntry[i] = markDirectPreparedLightEntry(internalEntry[i])
		}
		if i>>6 < len(cm.DirectPreparedBounded) && cm.DirectPreparedBounded[i>>6]&(uint64(1)<<uint(i&63)) != 0 {
			internalEntry[i] = markDirectPreparedBoundedEntry(internalEntry[i])
		}
		if (directPreparedLightEntry(internalEntry[i]) || goruntime.GOARCH == "amd64") &&
			directPreparedEntry(internalEntry[i]) && directPreparedBoundedEntry(internalEntry[i]) &&
			len(m.Memories) == 0 && len(m.Globals) == 0 && len(m.Tables) == 0 && len(m.Imports) == 0 &&
			i < len(m.Code) && len(m.Code[i].Locals.Runs) == 0 && isPureLeafIntNoTrapBody(m.Code[i].BodyBytes) {
			internalEntry[i] = markDirectPreparedLeafEntry(internalEntry[i])
		}
	}
	if !useLazy && m.MemCount() > 0 && goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64" && boundsMode == BoundsChecksSignalsBased && validationAnalysis.ValidFor(m) {
		if _, multipleMemories := m.MemoryType(1); !multipleMemories {
			if len(m.Code) > 4096 && validationAnalysis.Flags()&wasm.ValidatedFuncUsesMemoryGrow != 0 {
				for i := range internalEntry {
					internalEntry[i] = markGuardedMemoryGrowEntry(internalEntry[i])
				}
			} else {
				grows, ok := growCalls.GrowingFunctions(m, validationAnalysis)
				growCalls.Release()
				if !ok {
					grows = guardedMemoryGrowFunctions(m, validationAnalysis, growCallCapacity)
				}
				for i, growsMemory := range grows {
					if growsMemory {
						internalEntry[i] = markGuardedMemoryGrowEntry(internalEntry[i])
					}
				}
			}
		}
	}

	typeConverter := newWasmTypeDescriptorConverter(m)
	types, err := typeConverter.typeDescriptors()
	if err != nil {
		return nil, wrapContextError("type metadata", err)
	}
	nativeGCABIVersion := uint32(0)
	if exactNativeGCRoots || gcStructHelpers || gcArrayHelpers {
		nativeGCABIVersion = gc.NativeABIVersion
	}
	c := newCompilerCompiled()
	c.ensureCompileIndexes().lazy = lazyState
	c.codeCache.recordGCHelperUses(cm.GCHelperUses)
	c.codeCache.recordAtomicHelperUses(cm.AtomicHelperUses)
	c.code = code
	c.Entry = entry
	c.InternalEntry = internalEntry
	c.registerABIDisabled = goruntime.GOARCH == "riscv64" || !cfg.optEnabled("reg-abi")
	c.NumImports = importedFuncs
	c.Types = types
	c.Exports = make(map[string]int, len(m.Exports))
	c.Names = m.NameSec
	c.hasTableExportMetadata = true
	c.boundsMode = boundsMode
	c.stagedTable64 = features.Table64 && usesTable64
	if usesTable64 {
		c.nativeTable64ABI = stagedNativeTable64ABI(m)
	}
	c.independentInstances = cfg.independentInstances
	c.preparedIsolatedTables = cm.PreparedIsolatedTables
	if buildfeatures.BulkMemoryOperations != 0 && goruntime.GOOS == "linux" && goruntime.GOARCH == "amd64" && preparedBoundedWrapperSchedulerSupported && requiredByModule.IsEnabled(CoreFeatureBulkMemoryOperations) && cfg.optEnabled("prepared-bounded-entry") &&
		len(customInstructions) == 0 && !compileOptions.Interruptible && !compileOptions.Profile && !compileOptions.SourceMaps && !usesGCHelpers {
		c.boundedBulkPlans = boundedBulkArgumentPlans(m)
	}
	c.GCTypeDescs = gcDescs
	c.requiredFeatures = requiredByModule
	c.dynamicImports = importedFuncs > 0
	if gcOptChanged {
		c.dynamicFuncrefEscape = referenceSignaturesBuilt && moduleDynamicFuncrefEscape(m)
	} else if validationAnalysis.ValidFor(m) {
		c.dynamicFuncrefEscape = referenceSignaturesBuilt && validationAnalysis.Flags()&wasm.ValidatedFuncDynamicReferenceCall != 0
	} else {
		c.dynamicFuncrefEscape = referenceSignaturesBuilt && moduleDynamicFuncrefEscapeWithValidation(m, validationAnalysis)
	}
	c.customInstructions = customInstructions
	c.requiresNotifyPending = cm.AtomicHelperUses&shared.AtomicHelperUsesNotifyPending != 0
	c.requiresARM64LSE = cm.RequiresARM64LSE
	c.requiredAMD64Features = shared.AMD64Features(cm.RequiredAMD64Features)
	c.requiredARM64Features = shared.ARM64Features(cm.RequiredARM64Features)
	c.syncHostSlots = uint16(syncHostSlots)
	c.hasGCCodeTelemetry = compilerTelemetryEnabled && cfg.gcCodeTelemetry
	c.core1SegmentPreflight = !features.BulkMemory
	if importedFuncs > 0 && cfg.optEnabled("prepared-bounded-entry") && len(customInstructions) == 0 && boundsMode == BoundsChecksExplicit {
		c.fixedSharedHostSegments = boundedFixedSharedHostSegments(m)
		c.fixedSharedHostInteger = (goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64") && c.fixedSharedHostSegments && integerHostModuleRegistersFor(m, true)
	}
	numCodeFuncs := len(m.Code)
	if !useLazy && !useTierUp && numCodeFuncs > 16 {
		// Release decoded function body wrappers and validation scratch before
		// constructing compiled metadata and the frozen execution snapshot.
		m.Code = nil
		validationAnalysis = nil
		maybeTinyGoCompileGC(len(wasmBytes))
	}
	c.codeCache.setNativeStackBytes(cfg.nativeStackBytes)
	if c.validateMemo != nil {
		c.validateMemo.memoryLimitPages = cfg.maxMemoryPages
		c.validateMemo.maxInstanceMetadataBytes = cfg.maxInstanceMetadataBytes
		c.validateMemo.snapshotLimit = cfg.maxCompiledMetadataBytes
	}
	if err := railshotStoreCompileMetadata(c, cm, cfg); err != nil {
		return nil, err
	}
	if cfg.maxNativeCodeBytes != 0 && railshotNativeCodeBytes(c) > cfg.maxNativeCodeBytes {
		return nil, &wruntime.ResourceLimitError{Resource: "native code bytes", Scope: "compile", Requested: railshotNativeCodeBytes(c), Limit: cfg.maxNativeCodeBytes}
	}
	c.memoryDir.exactExports = true
	c.memoryDir.staged = features.MultiMemory && (m.MemCount() > 1 || m.ImportedMemCount() > 0)
	c.memoryDir.stagedMemory64 = features.Memory64 && usesMemory64
	if compilerTelemetryEnabled && cfg.gcCodeTelemetry {
		c.gcCodeTelemetry = railshotGCNativeCodeTelemetry(gcCodeStats)
		c.gcCodeTelemetry.TotalBytes = uint64(len(code))
	}
	constExprCtx := &constExprCompileContext{module: m, types: c.Types, converter: typeConverter}
	if wasmGCBuilt && (gcStructProduct != 0 || gcArrayProduct != 0) {
		if err := c.compileGCInitializers(m, gcStructProduct, gcArrayProduct); err != nil {
			return nil, err
		}
	}

	if err := compileModuleMetadata(c, constExprCtx, features, requirements, unsafeDirectTailImports, gcArrayProduct, gcTypeSubtypingProduct, indexedFunctionRefOps); err != nil {
		return nil, err
	}
	if lazyState != nil {
		lazyState.trimAfterMetadata(m)
	} else {
		m.DropPostMetadataRetainedData()
		constExprCtx = nil
		typeConverter = wasmTypeDescriptorConverter{}
		maybeTinyGoCompileGC(len(wasmBytes))
	}
	compiled := c
	if (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64") && c.NumImports == 0 && cm.CodeImage == nil && lazyState == nil {
		// There is no non-Go resource to reclaim until the code is mapped.
		c.ensureCompileIndexes().pendingFinalizer = c
	} else {
		installCompilerCompiledFinalizer(c)
	}
	compiled.setPreparedGCInductions(cm.GCI31Inductions)
	compiled.codeCache.setNativeGCABIVersion(nativeGCABIVersion)
	if functionEnvironmentFrames {
		compiled.codeCache.gcMetadataFlags |= compiledGCMetadataFunctionFrames
	}
	if opaqueExternFrames {
		compiled.codeCache.gcMetadataFlags |= compiledGCMetadataOpaqueExternFrames
	}
	if cm.CodeImage != nil {
		var stagingFile *os.File
		if image, ok := cm.CodeImage.(*wruntime.CodeBuffer); ok {
			stagingFile, _ = image.DuplicateStagingFile()
		}
		mapping, base, err := cm.CodeImage.Take()
		if err != nil {
			if stagingFile != nil {
				_ = stagingFile.Close()
			}
			return nil, wrapContextError("compile: transfer code image", err)
		}
		if stagingFile != nil {
			compiled.retainCodeStagingFile(stagingFile)
		}
		if image, ok := cm.CodeImage.(*wruntime.CodeBuffer); compilerCodeStaging && ok && image.IsStaging() {
			compiled.retainCodeStaging(mapping)
		} else {
			compiled.codeCache.mem = mapping
			compiled.codeCache.base = base
			railshotRecordMappedCodeBytes(compiled, len(compiled.code))
			compiled.codeCache.flags |= compiledCacheWritableCode
		}
	}
	keepCodeImage = true
	if guardPageBuilt && cfg.boundsChecks == BoundsChecksSignalsBased {
		compiled.codeCache.flags |= compiledCacheGuardMemory
	}
	validGCFrameRoots := exactNativeGCRoots && nativeCollectorFrameRootsBuilt && validGCModuleFrameRootPlanKinds(gcFrameRoots, compiledArchitecture == 4 && (ownedExceptionReferences || functionEnvironmentFrames || genericGCExecution && wasm.ModuleFunctionReferenceStorage(m)), compiledArchitecture == 4)
	if nativeCollectorFrameRootsBuilt && (ownedExceptionReferences || compiledArchitecture == 4 && (genericGCExecution || collectorReferenceCallBoundary)) && numCodeFuncs == 0 && gcFrameRoots != nil && gcFrameRoots.FunctionCount() == 0 {
		validGCFrameRoots = true // State-only owned values have no native frame or return PC.
	}
	if validGCFrameRoots && numCodeFuncs != 0 && (gcAllocationSites || compiledArchitecture != 4 && genericGCExecution && !collectorReferenceCallBoundary) {
		hasAllocationSafepoint := false
		for function := 0; function < gcFrameRoots.FunctionCount(); function++ {
			plan := gcFrameRoots.Function(function)
			hasAllocationSafepoint = hasAllocationSafepoint || plan != nil && plan.SafepointCount() != 0
		}
		validGCFrameRoots = hasAllocationSafepoint
	}
	if exactNativeGCRoots && !validGCFrameRoots {
		diagnostic := "native backend did not produce complete exact root maps"
		if gcFrameRootDiagnostic != "" {
			diagnostic = gcFrameRootDiagnostic
		}
		compiled.setGCRootAdmissionFailure(diagnostic)
	}
	if validGCFrameRoots {
		compiled.setCompiledGCFrameRoots(gcFrameRoots, cm.GCDeadInductionLayouts)
	}
	if v6FastGC && numCodeFuncs > 0 && numCodeFuncs <= 16 {
		compiled.v6LeafNoCalls = computeV6LeafNoCalls(m)
	}
	if ownedExceptionReferences {
		compiled.setOwnedExceptionReferences(ownedExceptionReferences)
	}
	// GC/typed-reference admission follows validated source requirements; product
	// classifiers below select representations and optimized paths. Exception
	// modules with declared tags are inferred from persisted tag metadata, while
	// tag-free catch_all/try_table modules need an explicit compile-only marker.
	compiled.codeCache.stagedFeatures |= requiredByModule & (CoreFeatureGC | CoreFeatureTypedFunctionReferences)
	if requiredByModule.IsEnabled(CoreFeatureExceptionHandling) && m.TagCount() == 0 {
		compiled.codeCache.stagedFeatures |= CoreFeatureExceptionHandling
	}
	if features.TypedFunctionReferences {
		compiled.codeCache.stagedFeatures |= CoreFeatureTypedFunctionReferences
	}
	if buildfeatures.TailCall != 0 && features.TailCalls || features.TypedTailCalls {
		compiled.codeCache.stagedFeatures |= CoreFeatureTailCall
	}
	if nullReferenceProduct {
		compiled.codeCache.stagedFeatures |= CoreFeatureGC | CoreFeatureExceptionHandling
	}
	if structuralProduct != 0 {
		compiled.codeCache.stagedFeatures |= CoreFeatureGC
		compiled.codeCache.gcMetadataFlags |= compiledGCMetadataCollectorFreeStructural
	}
	if dynamicFuncRefTest {
		compiled.codeCache.flags |= compiledCacheDynamicFuncRefTest
	}
	if atomicWaitHelpers {
		compiled.codeCache.flags |= compiledCacheAtomicWaitHelpers
		if compiledArchitecture == 4 {
			compiled.needsFuncRefContextHeader = true
		}
	}
	if wasmGCBuilt && (gcTypeSubtypingProduct != 0 || gcStructProduct != 0 || gcArrayProduct != 0 || gcI31Product != 0) {
		cachedI31Product := gcI31Product
		if cachedI31Product != 0 && railshotExceptionHandlingSource(m) {
			cachedI31Product = 0
		}
		compiled.codeCache.setGCProducts(compiledGCProducts{
			gcTypeSubtypingProduct: gcTypeSubtypingProduct,
			gcStructProduct:        gcStructProduct,
			gcArrayProduct:         gcArrayProduct,
			gcI31Product:           cachedI31Product,
		})
	}
	if codeProfileEnabled && cfg.codeProfile != nil {
		if err := compiled.installCodeProfile(cfg, wasmBytes, gcCodeStats); err != nil {
			return nil, joinPrimary(err, compiled.Close())
		}
	}
	if rv64RootedReceiptsBuilt && (genericGCExecution || collectorReferenceCallBoundary || ownedExceptionReferences || rootedReferenceDeclarations) && validGCFrameRoots {
		receipt := new(rv64RootedReceipt)
		if err := rv64PopulateSourceReceipt(receipt, compiled); err != nil {
			return nil, joinPrimary(fmt.Errorf("compile: %w", err), compiled.Close())
		}
		receipt.noCollectingBodies = true
		for function := 0; function < gcFrameRoots.FunctionCount(); function++ {
			if gcFrameRoots.Function(function) != nil {
				receipt.noCollectingBodies = false
				break
			}
		}
		compiled.validateMemo.setRootedReceipt(receipt)
	}
	installRV64StorageFreeProof(compiled, m)
	if err := installRV64SourceExecutionContract(compiled); err != nil {
		return nil, joinPrimary(fmt.Errorf("compile: %w", err), compiled.Close())
	}
	if useLazy {
		if compiled.HasStart && !compiled.StartIsImport && !compiled.startInfallible {
			_ = lazyState.ensureCompiledStart(compiled.StartLocalFunc)
		}
		m.DropPostMetadataRetainedData()
		lazyState.compactCode(wasmBytes)
	}
	compiled.gcV6ABI = v6FastGC
	if !v6FastGC && buildfeatures.GC != 0 && requiredByModule.IsEnabled(CoreFeatureGC) && supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) {
		compiled.v6SourceBytes = append([]byte(nil), wasmBytes...)
		cfgCopy := *cfg
		compiled.v6CompileCfg = &cfgCopy
		compiled.v6VariantBox = &v6CompiledVariantBox{}
	}
	published, err := publishCompilerCompiled(compiled)
	if err != nil {
		return published, err
	}
	if staged == nil {
		return published, nil
	}
	// The compiler snapshot already owns its copy. Rebase the compatibility
	// view to the caller's original source before closing the temporary mapping.
	stageBase := uintptr(unsafe.Pointer(unsafe.SliceData(source)))
	for i := range published.Data {
		data := &published.Data[i]
		if data.Bytes == nil {
			continue
		}
		if cap(data.Bytes) == 0 {
			// An empty slice at the staged buffer's end need not carry
			// its original address. Keep the caller's original capacity.
			data.Bytes = wasmBytes[len(source):len(source)]
			continue
		}
		offset := uintptr(unsafe.Pointer(unsafe.SliceData(data.Bytes))) - stageBase
		if offset > uintptr(len(source)) || uintptr(len(data.Bytes)) > uintptr(len(source))-offset {
			return nil, joinPrimary(errors.New("compile: invalid staged data range"), published.Close())
		}
		data.Bytes = wasmBytes[int(offset) : int(offset)+len(data.Bytes)]
	}
	return published, nil
}

func tierUpCompilationEligible(
	cfg *RuntimeConfig,
	m *wasm.Module,
	_ *wasm.ValidatedModuleAnalysis,
	required CoreFeatures,
	customInstructionCount int,
	exactNativeGCRoots, gcAllocationSites, gcStructHelpers, gcArrayHelpers, atomicWaitHelpers bool,
) bool {
	wantTierUpPath := cfg.tierUp || cfg.optLevel == OptNone
	if !tierUpCompilationSupported || !wantTierUpPath || cfg.lazyCompilation ||
		cfg.boundsChecks == BoundsChecksExplicit ||
		codeProfileEnabled || customInstructionCount != 0 || codegen.SourceChecks ||
		exactNativeGCRoots || gcAllocationSites || gcStructHelpers || gcArrayHelpers || atomicWaitHelpers ||
		required.IsEnabled(CoreFeatureGC) || required.IsEnabled(CoreFeatureTypedFunctionReferences) || required.IsEnabled(CoreFeatureThreads) || required.IsEnabled(CoreFeatureExceptionHandling) ||
		cfg.maxNativeCodeBytes != 0 || cfg.gcCodeTelemetry || len(m.Code) == 0 {
		return false
	}
	// Tiny 1-2 function micro-modules (e.g. host-call benchmarks) compile faster
	// directly through the eager path and retain direct scalar/host-call fast paths.
	if len(m.Code) <= 2 {
		totalBody := 0
		for i := range m.Code {
			totalBody += len(m.Code[i].BodyBytes)
		}
		if totalBody <= 256 {
			return false
		}
	}
	for i := range m.Customs {
		if m.Customs[i].Name == ".debug_line" {
			return false
		}
	}
	return true
}

func lazyCompilationEligible(
	cfg *RuntimeConfig,
	m *wasm.Module,
	analysis *wasm.ValidatedModuleAnalysis,
	required CoreFeatures,
	customInstructionCount int,
	exactNativeGCRoots, gcAllocationSites, gcStructHelpers, gcArrayHelpers, atomicWaitHelpers bool,
) bool {
	if !lazyCompilationSupported || !cfg.lazyCompilation || cfg.functionWorkers > 1 ||
		codeProfileEnabled || customInstructionCount != 0 || codegen.SourceChecks ||
		exactNativeGCRoots || gcAllocationSites || gcStructHelpers || gcArrayHelpers || atomicWaitHelpers ||
		required.IsEnabled(CoreFeatureGC) || required.IsEnabled(CoreFeatureTypedFunctionReferences) || required.IsEnabled(CoreFeatureThreads) || required.IsEnabled(CoreFeatureExceptionHandling) ||
		m.ImportedTableCount() != 0 || analysis.Flags()&wasm.ValidatedFuncUsesRefFunc != 0 ||
		cfg.maxNativeCodeBytes != 0 || cfg.gcCodeTelemetry || len(m.Code) == 0 {
		return false
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternTable {
			return false
		}
	}
	for i := range m.Globals {
		if wasm.GlobalValueType(m.Globals[i].Type).Kind() == wasm.ValRef {
			return false
		}
	}
	for i := range m.Elements {
		if m.Elements[i].Kind.Kind != wasm.ElemFuncs {
			return false
		}
	}
	return true
}

// isPureLeafIntNoTrapBody proves from Wasm bytecode that a function uses only
// non-trapping integer instructions with no control-flow/loops/calls/memory/
// globals/floats and <= 8 locals, so it needs no foreign stack switch, no
// linear-memory register, no MXCSR save/restore, and cannot write to trap.
func isPureLeafIntNoTrapBody(body []byte) bool {
	if len(body) == 0 || len(body) > 128 {
		return false
	}
	r := wasm.NewReader(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch {
		case op == 0x01 || op == 0x0b || op == 0x0f || op == 0x1a || op == 0x1b:
			// nop, end, return, drop, select
		case op >= 0x20 && op <= 0x22:
			if _, err := r.U32(); err != nil {
				return false
			}
		case op == 0x41:
			if _, err := r.I32(); err != nil {
				return false
			}
		case op == 0x42:
			if _, err := r.I64(); err != nil {
				return false
			}
		case (op >= 0x45 && op <= 0x5a) || (op >= 0x67 && op <= 0x6c) ||
			(op >= 0x71 && op <= 0x7e) || (op >= 0x83 && op <= 0x8a) ||
			op == 0xa7 || op == 0xac || op == 0xad:
			// pure integer comparisons, arithmetic (excl. div/rem), bitwise, shifts, wraps/extends
		default:
			return false
		}
	}
	return true
}

func compileValidatedModuleEager(m *wasm.Module, options railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, features wasm.ValidationFeatures) (*railshotCompiledModule, error) {
	return railshotCompileValidatedModuleWith(m, options, analysis, features)
}
