// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone

package wago

import (
	"bytes"
	"fmt"
	goruntime "runtime"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

type gcCompileProducts struct {
	v6FastGC                  bool
	structuralProduct         stagedStructuralTypeProduct
	gcTypeSubtypingProduct    stagedGCTypeSubtypingProduct
	gcStructProduct           stagedGCStructProduct
	gcArrayProduct            stagedGCArrayProduct
	gcI31Product              stagedGCI31Product
	nullReferenceProduct      bool
	metadataOnlyTypes         bool
	generalI31Source          bool
	exactGCRootedScalarSource bool
	boundedPersistentGCRoots  bool

	exactI31CoreSource                                 bool
	exactGCRefEqSource                                 bool
	exactGCRefTestTableSource                          bool
	exactGCRefTestConcreteSource                       bool
	exactGCRefTestAbstractSource                       bool
	exactGCExternSource                                bool
	exactGCRefCastAbstractSource                       bool
	exactGCRefCastConcreteSource                       bool
	exactGCBrOnCastAbstractSource                      bool
	exactGCBrOnCastFailAbstractSource                  bool
	exactGCBrOnCastConcreteSource                      bool
	exactGCBrOnCastFailConcreteSource                  bool
	exactGCBrOnCastNullabilitySource                   bool
	exactGCBrOnCastFailNullabilitySource               bool
	gcTypeSubtypingDeclarationsSourceVariant           uint8
	gcTypeSubtypingRecursiveFunctionsSourceVariant     uint8
	gcTypeSubtypingRefFuncGlobalsSourceVariant         uint8
	gcTypeSubtypingRefTestSingleSourceVariant          uint8
	gcTypeSubtypingLinkSourceVariant                   uint8
	gcTypeSubtypingFinalityLinkSourceVariant           uint8
	gcTypeSubtypingStructLinkSourceVariant             uint8
	gcTypeSubtypingStructProjectionLinkSourceVariant   uint8
	gcTypeSubtypingStructMismatchLinkSourceVariant     uint8
	gcTypeSubtypingIndependentStructLinkSourceVariant  uint8
	gcTypeSubtypingExtendedProjectionLinkSourceVariant uint8
	gcTypeSubtypingDuplicateRecursiveLinkSourceVariant uint8
	gcTypeSubtypingExtendedRecursiveLinkSourceVariant  uint8
	gcTypeSubtypingCrossGroupMismatchLinkSourceVariant uint8
	gcTypeSubtypingTransitiveMismatchLinkSourceVariant uint8
	exactGCTypeSubtypingRuntimeCallCastSource          bool
	exactGCTypeSubtypingRuntimeFinalityCallCastSource  bool
	exactGCTypeSubtypingRuntimeTypedTableCallSource    bool
	exactGCTypeSubtypingNonFlatExportSource            bool
	exactGCStructGetSource                             bool
	exactGCStructMutationSource                        bool
	exactGCStructNullSource                            bool
	exactGCStructPackedSource                          bool
	exactGCStructBasicSource                           bool
	exactGCStructNumericGlobalsSource                  bool
	exactGCArrayLocalSource                            bool
	exactGCArrayUniformSource                          bool
	exactGCArrayFixedLocalSource                       bool
	exactGCArrayFixedOfficialSource                    bool
	exactGCArrayDefaultOfficialSource                  bool
	exactGCArrayPackedDataSource                       bool
	exactGCArrayReferenceSource                        bool
	exactGCArrayInitElemSource                         bool
	exactGCArrayInitDataSource                         bool
	exactGCArrayFillSource                             bool
	exactGCArrayCopySource                             bool
}

type zColdCompile struct{}

//go:noinline
func (zColdCompile) analyzeGCCompileProducts(
	cfg *RuntimeConfig,
	wasmBytes []byte,
	m *wasm.Module,
	requirements *moduleRequirements,
	requiredByModule CoreFeatures,
	features frontend.Features,
	customInstructions map[uint32]coreplugins.Instruction,
) (gcCompileProducts, error) {
	var out gcCompileProducts
	v6FastGC := buildfeatures.GC != 0 && cfg.gcProfile.IsV6Profile() && supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && compiledArchitecture != 4 && requiredByModule.IsEnabled(CoreFeatureGC)
	hasGCOrTypedRef := buildfeatures.GC != 0 && !v6FastGC && (requiredByModule.IsEnabled(CoreFeatureGC) || requiredByModule.IsEnabled(CoreFeatureTypedFunctionReferences))
	exactI31CoreSource := hasGCOrTypedRef && railshotI31CoreSource(wasmBytes)
	exactGCRefEqSource := hasGCOrTypedRef && railshotGCRefEqSource(wasmBytes)
	exactGCRefTestTableSource := hasGCOrTypedRef && railshotGCRefTestTableSource(wasmBytes)
	exactGCRefTestConcreteSource := hasGCOrTypedRef && railshotGCRefTestConcreteSource(wasmBytes)
	exactGCRefTestAbstractSource := hasGCOrTypedRef && railshotGCRefTestAbstractSource(wasmBytes)
	exactGCExternSource := hasGCOrTypedRef && railshotGCExternSource(wasmBytes)
	exactGCRefCastAbstractSource := hasGCOrTypedRef && railshotGCRefCastAbstractSource(wasmBytes)
	exactGCRefCastConcreteSource := hasGCOrTypedRef && railshotGCRefCastConcreteSource(wasmBytes)
	exactGCBrOnCastAbstractSource := hasGCOrTypedRef && railshotGCBrOnCastAbstractSource(wasmBytes)
	exactGCBrOnCastFailAbstractSource := hasGCOrTypedRef && railshotGCBrOnCastFailAbstractSource(wasmBytes)
	exactGCBrOnCastConcreteSource := hasGCOrTypedRef && railshotGCBrOnCastConcreteSource(wasmBytes)
	exactGCBrOnCastFailConcreteSource := hasGCOrTypedRef && railshotGCBrOnCastFailConcreteSource(wasmBytes)
	exactGCBrOnCastNullabilitySource := hasGCOrTypedRef && railshotGCBrOnCastNullabilitySource(wasmBytes)
	exactGCBrOnCastFailNullabilitySource := hasGCOrTypedRef && railshotGCBrOnCastFailNullabilitySource(wasmBytes)
	var (
		gcTypeSubtypingDeclarationsSourceVariant           uint8
		gcTypeSubtypingRecursiveFunctionsSourceVariant     uint8
		gcTypeSubtypingRefFuncGlobalsSourceVariant         uint8
		gcTypeSubtypingRefTestSingleSourceVariant          uint8
		gcTypeSubtypingLinkSourceVariant                   uint8
		gcTypeSubtypingFinalityLinkSourceVariant           uint8
		gcTypeSubtypingStructLinkSourceVariant             uint8
		gcTypeSubtypingStructProjectionLinkSourceVariant   uint8
		gcTypeSubtypingStructMismatchLinkSourceVariant     uint8
		gcTypeSubtypingIndependentStructLinkSourceVariant  uint8
		gcTypeSubtypingExtendedProjectionLinkSourceVariant uint8
		gcTypeSubtypingDuplicateRecursiveLinkSourceVariant uint8
		gcTypeSubtypingExtendedRecursiveLinkSourceVariant  uint8
		gcTypeSubtypingCrossGroupMismatchLinkSourceVariant uint8
		gcTypeSubtypingTransitiveMismatchLinkSourceVariant uint8
	)
	if hasGCOrTypedRef {
		gcTypeSubtypingDeclarationsSourceVariant = railshotGCTypeSubtypingDeclarationsSource(wasmBytes)
		gcTypeSubtypingRecursiveFunctionsSourceVariant = railshotGCTypeSubtypingRecursiveFunctionsSource(wasmBytes)
		gcTypeSubtypingRefFuncGlobalsSourceVariant = railshotGCTypeSubtypingRefFuncGlobalsSource(wasmBytes)
		gcTypeSubtypingRefTestSingleSourceVariant = railshotGCTypeSubtypingRefTestSingleSource(wasmBytes)
		gcTypeSubtypingLinkSourceVariant = railshotGCTypeSubtypingLinkSource(wasmBytes)
		gcTypeSubtypingFinalityLinkSourceVariant = railshotGCTypeSubtypingFinalityLinkSource(wasmBytes)
		gcTypeSubtypingStructLinkSourceVariant = railshotGCTypeSubtypingStructLinkSource(wasmBytes)
		gcTypeSubtypingStructProjectionLinkSourceVariant = railshotGCTypeSubtypingStructProjectionLinkSource(wasmBytes)
		gcTypeSubtypingStructMismatchLinkSourceVariant = railshotGCTypeSubtypingStructMismatchLinkSource(wasmBytes)
		gcTypeSubtypingIndependentStructLinkSourceVariant = railshotGCTypeSubtypingIndependentStructLinkSource(wasmBytes)
		gcTypeSubtypingExtendedProjectionLinkSourceVariant = railshotGCTypeSubtypingExtendedProjectionLinkSource(wasmBytes)
		gcTypeSubtypingDuplicateRecursiveLinkSourceVariant = railshotGCTypeSubtypingDuplicateRecursiveLinkSource(wasmBytes)
		gcTypeSubtypingExtendedRecursiveLinkSourceVariant = railshotGCTypeSubtypingExtendedRecursiveLinkSource(wasmBytes)
		gcTypeSubtypingCrossGroupMismatchLinkSourceVariant = railshotGCTypeSubtypingCrossGroupMismatchLinkSource(wasmBytes)
		gcTypeSubtypingTransitiveMismatchLinkSourceVariant = railshotGCTypeSubtypingTransitiveMismatchLinkSource(wasmBytes)
	}
	exactGCTypeSubtypingRuntimeCallCastSource := hasGCOrTypedRef && railshotGCTypeSubtypingRuntimeCallCastSource(wasmBytes)
	exactGCTypeSubtypingRuntimeFinalityCallCastSource := hasGCOrTypedRef && railshotGCTypeSubtypingRuntimeFinalityCallCastSource(wasmBytes)
	exactGCTypeSubtypingRuntimeTypedTableCallSource := hasGCOrTypedRef && railshotGCTypeSubtypingRuntimeTypedTableCallSource(wasmBytes)
	exactGCTypeSubtypingNonFlatExportSource := hasGCOrTypedRef && railshotGCTypeSubtypingNonFlatExportSource(wasmBytes)
	exactGCRootedScalarSource := !v6FastGC && (hasGCOrTypedRef || requiredByModule.IsEnabled(CoreFeatureReferenceTypes)) && railshotGCRootedScalarSource(wasmBytes)
	exactGCStructGetSource := hasGCOrTypedRef && railshotGCStructGetSource(wasmBytes)
	exactGCStructMutationSource := hasGCOrTypedRef && railshotGCStructMutationSource(wasmBytes)
	exactGCStructNullSource := hasGCOrTypedRef && railshotGCStructNullSource(wasmBytes)
	exactGCStructPackedSource := hasGCOrTypedRef && railshotGCStructPackedSource(wasmBytes)
	exactGCStructBasicSource := hasGCOrTypedRef && railshotGCStructBasicSource(wasmBytes)
	exactGCStructNumericGlobalsSource := hasGCOrTypedRef && railshotGCStructNumericGlobalsSource(wasmBytes)
	exactGCArrayLocalSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayLocalSource(wasmBytes)
	exactGCArrayUniformSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayUniformSource(wasmBytes)
	exactGCArrayFixedLocalSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayFixedLocalSource(wasmBytes)
	exactGCArrayFixedOfficialSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayFixedOfficialSource(wasmBytes)
	exactGCArrayDefaultOfficialSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayDefaultOfficialSource(wasmBytes)
	exactGCArrayPackedDataSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayPackedDataSource(wasmBytes)
	exactGCArrayReferenceSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayReferenceSource(wasmBytes)
	exactGCArrayInitElemSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayInitElemSource(wasmBytes)
	exactGCArrayInitDataSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayInitDataSource(wasmBytes)
	exactGCArrayFillSource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayFillSource(wasmBytes)
	exactGCArrayCopySource := compiledArchitecture != 4 && hasGCOrTypedRef && railshotGCArrayCopySource(wasmBytes)
	if buildfeatures.GC != 0 && !exactGCRootedScalarSource && len(customInstructions) != 0 {
		exactGCRootedScalarSource = railshotGCRootedScalarCustomModule(m, customInstructions)
	}
	structuralProduct := stagedStructuralTypeProduct(0)
	gcTypeSubtypingProduct := stagedGCTypeSubtypingProduct(0)
	gcStructProduct := stagedGCStructProduct(0)
	gcArrayProduct := stagedGCArrayProduct(0)
	gcI31Product := stagedGCI31Product(0)
	nullReferenceProduct := false
	metadataOnlyTypes := false
	generalI31Source := false
	if v6FastGC {
		// v6 GC (SLUICE / DREDGE) uses one unified generic ABI on complete Core 3
		// backends, bypassing legacy staged-product recognizers and SHA-256 witnesses.
		hasArrayType := false
		for i := range m.Types {
			for j := range m.Types[i].SubTypes {
				if m.Types[i].SubTypes[j].Comp.Kind == wasm.CompArray {
					hasArrayType = true
					break
				}
			}
			if hasArrayType {
				break
			}
		}
		if hasArrayType {
			gcArrayProduct = stagedGCArrayProductGeneric
		}
		if bytes.Contains(wasmBytes, []byte{0xfb, 0x1a}) || bytes.Contains(wasmBytes, []byte{0xfb, 0x1b}) {
			if moduleUsesGCExternConversion(m) {
				gcStructProduct = stagedGCStructExtern
			}
		}
		if gcStructProduct == 0 && (moduleHasGCHeapType(m) || requirements.arm64GCRefTestHelper || bytes.IndexByte(wasmBytes, 0xfb) >= 0) {
			gcStructProduct = stagedGCStructGeneric
		}
	} else {
		metadataOnlyTypes = railshotTypeDeclarationsSource(m) || railshotPrimitiveFunctionGraphSource(m)
		// Validation already proves whether any GC feature is present. Ordinary
		// modules cannot contain i31 operations, so avoid the collector-free i31
		// classifier's repeated body walks for those modules.
		generalI31Source = buildfeatures.GC != 0 && (compiledArchitecture == 4 && railshotGeneralI31Module(m) || supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && compilerGCProductAnalysisNeeded(requiredByModule) && generalCollectorFreeI31Module(m))
		if buildfeatures.GC != 0 && features.StructuralTypeProducts && hasStructuralHeapTypes(m) && !metadataOnlyTypes && !exactGCRootedScalarSource {
			// Structural execution is shape-proven; historical suite hashes no longer
			// define the product boundary now that Core 3 support is complete.
			if product, shapeErr := stagedStructuralTypeProductShape(m); shapeErr == nil {
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) {
					return out, fmt.Errorf("compile: unsupported collector-free structural product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
				structuralProduct = product
			}
		}
		if buildfeatures.GC != 0 && features.GCTypeSubtypingProducts && requiredByModule.IsEnabled(CoreFeatureGC) && !metadataOnlyTypes && !exactGCRootedScalarSource {
			// Core 3 type-subtyping execution is no longer tied to hashes of the
			// historical spec fixtures. The structural classifier remains deliberately
			// strict because it selects the collector-free function-identity lowering,
			// but any module with that proven shape receives the same semantics.
			if product, shapeErr := stagedGCTypeSubtypingProductShape(m); shapeErr == nil {
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !(product == stagedGCTypeSubtypingDeclarations && gcTypeSubtypingDeclarationsSourceVariant != 0 || product == stagedGCTypeSubtypingRecursiveFunctions && gcTypeSubtypingRecursiveFunctionsSourceVariant != 0 || product == stagedGCTypeSubtypingRefFuncGlobals && gcTypeSubtypingRefFuncGlobalsSourceVariant != 0 || product == stagedGCTypeSubtypingRuntimeCallCast && exactGCTypeSubtypingRuntimeCallCastSource || product == stagedGCTypeSubtypingRuntimeFinalityCallCast && exactGCTypeSubtypingRuntimeFinalityCallCastSource || product == stagedGCTypeSubtypingRuntimeTypedTableCall && exactGCTypeSubtypingRuntimeTypedTableCallSource || (product == stagedGCTypeSubtypingRefTestSingle || product == stagedGCTypeSubtypingRefTestMulti || product == stagedGCTypeSubtypingRefTestDirectionFalse) && gcTypeSubtypingRefTestSingleSourceVariant != 0 || (product == stagedGCTypeSubtypingLinkProvider || product == stagedGCTypeSubtypingLinkConsumer) && gcTypeSubtypingLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingFinalityLinkProvider || product == stagedGCTypeSubtypingFinalityLinkConsumer) && gcTypeSubtypingFinalityLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingStructLinkProvider || product == stagedGCTypeSubtypingStructLinkConsumer) && gcTypeSubtypingStructLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingStructProjectionLinkProvider || product == stagedGCTypeSubtypingStructProjectionLinkConsumer) && gcTypeSubtypingStructProjectionLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingStructMismatchLinkProvider || product == stagedGCTypeSubtypingStructMismatchLinkConsumer) && gcTypeSubtypingStructMismatchLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingIndependentStructLinkProvider || product == stagedGCTypeSubtypingIndependentStructLinkConsumer) && gcTypeSubtypingIndependentStructLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingExtendedProjectionLinkProvider || product == stagedGCTypeSubtypingExtendedProjectionLinkConsumer) && gcTypeSubtypingExtendedProjectionLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingDuplicateRecursiveLinkProvider || product == stagedGCTypeSubtypingDuplicateRecursiveLinkConsumer) && gcTypeSubtypingDuplicateRecursiveLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingExtendedRecursiveLinkProvider || product == stagedGCTypeSubtypingExtendedRecursiveLinkConsumer) && gcTypeSubtypingExtendedRecursiveLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingCrossGroupMismatchLinkProvider || product == stagedGCTypeSubtypingCrossGroupMismatchLinkConsumer) && gcTypeSubtypingCrossGroupMismatchLinkSourceVariant != 0 || (product == stagedGCTypeSubtypingTransitiveMismatchLinkProvider || product == stagedGCTypeSubtypingTransitiveMismatchLinkConsumer) && gcTypeSubtypingTransitiveMismatchLinkSourceVariant != 0 || product == stagedGCTypeSubtypingNonFlatExport && exactGCTypeSubtypingNonFlatExportSource) {
					return out, fmt.Errorf("compile: unsupported gc/type-subtyping product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
				gcTypeSubtypingProduct = product
			}
		}
		if buildfeatures.GC != 0 && features.GCStructProducts && !metadataOnlyTypes && gcProductAnalysisNeeded(requiredByModule) && gcTypeSubtypingProduct == 0 {
			product, ok := stagedGCStructExecutionProduct(wasmBytes)
			if ok && exactGCRootedScalarSource && (product == stagedGCStructDeclarations || product == stagedGCStructBindings) {
				// A declaration-only source is carried by the complete rooted graph;
				// it has no legacy helper image to select or authenticate.
				product, ok = 0, false
			}
			exactStructSource := exactGCRefEqSource || exactGCRefTestTableSource || exactGCRefTestConcreteSource || exactGCRefTestAbstractSource || exactGCExternSource || exactGCRefCastAbstractSource || exactGCRefCastConcreteSource || exactGCBrOnCastAbstractSource || exactGCBrOnCastFailAbstractSource || exactGCBrOnCastConcreteSource || exactGCBrOnCastFailConcreteSource || exactGCBrOnCastNullabilitySource || exactGCBrOnCastFailNullabilitySource || exactGCStructGetSource || exactGCStructMutationSource || exactGCStructNullSource || exactGCStructPackedSource || exactGCStructBasicSource || exactGCStructNumericGlobalsSource
			if ok && exactGCRootedScalarSource && !exactStructSource && moduleUsesGenericGCStructHelpers(m) {
				// General lowering and retained metadata must use the same helper ABI.
				// A legacy product without its source witness cannot select old state.
				product = stagedGCStructGeneric
			}
			if ok && exactGCRootedScalarSource && product == stagedGCStructNamedGets && moduleUsesGenericGCStructHelpers(m) {
				product = stagedGCStructGeneric
			}
			// Validation and initializer requirements already prove whether a GC
			// instruction can occur; avoid rescanning ordinary function bodies.
			if !ok && requiredByModule.IsEnabled(CoreFeatureGC) && moduleUsesGenericGCStructHelpers(m) {
				product, ok = stagedGCStructGeneric, true
			}
			if ok {
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !(product == stagedGCStructGeneric && exactGCRootedScalarSource) && !(product == stagedGCStructRefEq && exactGCRefEqSource) && !(product == stagedGCStructRefTestTable && exactGCRefTestTableSource) && !(product == stagedGCStructRefTestConcrete && exactGCRefTestConcreteSource) && !(product == stagedGCStructRefTestAbstract && exactGCRefTestAbstractSource) && !(product == stagedGCStructExtern && exactGCExternSource) && !(product == stagedGCStructRefCastAbstract && exactGCRefCastAbstractSource) && !(product == stagedGCStructRefCastConcrete && exactGCRefCastConcreteSource) && !(product == stagedGCStructBrOnCastAbstract && exactGCBrOnCastAbstractSource) && !(product == stagedGCStructBrOnCastFailAbstract && exactGCBrOnCastFailAbstractSource) && !(product == stagedGCStructBrOnCastConcrete && exactGCBrOnCastConcreteSource) && !(product == stagedGCStructBrOnCastFailConcrete && exactGCBrOnCastFailConcreteSource) && !(product == stagedGCStructBrOnCastNullability && exactGCBrOnCastNullabilitySource) && !(product == stagedGCStructBrOnCastFailNullability && exactGCBrOnCastFailNullabilitySource) && !(product == stagedGCStructNumericLocal && (exactGCStructGetSource || exactGCStructMutationSource)) && !(product == stagedGCStructNullDereference && exactGCStructNullSource) && !(product == stagedGCStructPacked && exactGCStructPackedSource) && !(product == stagedGCStructBasic && exactGCStructBasicSource) && !(product == stagedGCStructNumericGlobals && exactGCStructNumericGlobalsSource) {
					return out, fmt.Errorf("compile: unsupported collector-backed struct product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
				gcStructProduct = product
			}
		}
		// The exact RV64 basic checkpoint is a backend admission product even when
		// the caller enabled GC through the narrower i31 configuration surface.
		// Its wire and decoded witnesses are independently rechecked by railshot.
		if exactGCStructBasicSource {
			gcStructProduct = stagedGCStructBasic
		}
		if exactGCStructNumericGlobalsSource {
			gcStructProduct = stagedGCStructNumericGlobals
		}
		if buildfeatures.GC != 0 && features.GCArrayProducts && !metadataOnlyTypes && gcProductAnalysisNeeded(requiredByModule) && gcStructProduct != stagedGCStructRefTestAbstract && gcStructProduct != stagedGCStructExtern && gcStructProduct != stagedGCStructRefEq && gcStructProduct != stagedGCStructRefCastAbstract && gcStructProduct != stagedGCStructBrOnCastAbstract && gcStructProduct != stagedGCStructBrOnCastFailAbstract {
			product, ok := stagedGCArrayExecutionProduct(wasmBytes)
			if !ok {
				product, ok = stagedGCArrayOpcodeProduct(m)
			}
			// Opcode classification can select an older exact array profile even
			// for a different module. Fresh rooted admission proves the generic
			// helper ABI and frame maps for that module; retain exact profiles only
			// when their independent source proof is present.
			exactArraySource := exactGCArrayLocalSource || exactGCArrayUniformSource || exactGCArrayFixedLocalSource || exactGCArrayFixedOfficialSource || exactGCArrayDefaultOfficialSource || exactGCArrayPackedDataSource || exactGCArrayReferenceSource || exactGCArrayInitElemSource || exactGCArrayInitDataSource || exactGCArrayFillSource || exactGCArrayCopySource
			if ok && !exactArraySource && exactGCRootedScalarSource {
				// Array declarations alone need metadata, not an execution helper.
				// Include allocating initializers in the opcode proof.
				if _, usesArrayHelpers := stagedGCArrayOpcodeProduct(m); usesArrayHelpers {
					product = stagedGCArrayProductGeneric
				} else {
					product, ok = 0, false
				}
			}
			if ok {
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !(product == stagedGCArrayProductGeneric && exactGCRootedScalarSource) && !(product == stagedGCArrayProductNumericLocal && exactGCArrayLocalSource) && !(product == stagedGCArrayProductNumericUniform && exactGCArrayUniformSource) && !(product == stagedGCArrayProductNumericFixedLocal && exactGCArrayFixedLocalSource) && !(product == stagedGCArrayProductNumericFixed && exactGCArrayFixedOfficialSource) && !(product == stagedGCArrayProductNumericDefault && exactGCArrayDefaultOfficialSource) && !(product == stagedGCArrayProductPackedData && exactGCArrayPackedDataSource) && !(product == stagedGCArrayProductReferenceElements && exactGCArrayReferenceSource) && !(product == stagedGCArrayProductInitElem && exactGCArrayInitElemSource) && !(product == stagedGCArrayProductInitData && exactGCArrayInitDataSource) && !(product == stagedGCArrayProductBulkFill && exactGCArrayFillSource) && !(product == stagedGCArrayProductBulkCopy && exactGCArrayCopySource) {
					return out, fmt.Errorf("compile: unsupported collector-backed array product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
				gcArrayProduct = product
			}
		}
		if buildfeatures.GC != 0 && features.GCI31Products && gcProductAnalysisNeeded(requiredByModule) && gcStructProduct != stagedGCStructRefTestAbstract && gcStructProduct != stagedGCStructExtern && gcStructProduct != stagedGCStructRefEq && gcStructProduct != stagedGCStructRefCastAbstract && gcStructProduct != stagedGCStructRefCastConcrete && gcStructProduct != stagedGCStructBrOnCastAbstract && gcStructProduct != stagedGCStructBrOnCastFailAbstract {
			if product, ok := stagedGCI31ExecutionProduct(wasmBytes); ok {
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) && !exactI31CoreSource {
					return out, fmt.Errorf("compile: unsupported i31 product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
				gcI31Product = product
			}
		}
		if buildfeatures.GC != 0 && features.GCI31Products && requiredByModule.IsEnabled(CoreFeatureGC) && gcI31Product == 0 && gcTypeSubtypingProduct == 0 && (!moduleHasGCHeapType(m) || generalI31Source) && !metadataOnlyTypes && !railshotPrimitiveFunctionGraphSource(m) && moduleUsesI31Operations(m) {
			// Immediate i31 execution is complete and does not require a collector.
			// Prefer the table/global initializer product when its structural proof
			// succeeds; otherwise use the general non-allocating i31 lowering.
			if initErr := validateStagedI31TableInitializer(m); initErr == nil {
				gcI31Product = stagedGCI31ProductTableGlobalInitializer
			} else {
				gcI31Product = stagedGCI31ProductCore
			}
		}
		if buildfeatures.GC != 0 && features.GCI31Products && requiredByModule.IsEnabled(CoreFeatureGC) && exactI31CoreSource && gcI31Product == 0 {
			gcI31Product = stagedGCI31ProductCore
		}
		if buildfeatures.GC != 0 && features.GCStructProducts && gcProductAnalysisNeeded(requiredByModule) && !gcStructProduct.requiresExternConversion() && moduleUsesGCExternConversion(m) && !exactI31CoreSource && !exactGCRootedScalarSource {
			// Conversion identity is an orthogonal runtime obligation. The extern
			// product uses the same complete struct/array helpers while additionally
			// provisioning the bounded anyref/externref identity bridge.
			gcStructProduct = stagedGCStructExtern
		}
		if buildfeatures.GC != 0 && features.GCStructProducts && !metadataOnlyTypes && requiredByModule.IsEnabled(CoreFeatureGC) && moduleHasGCHeapType(m) && gcStructProduct == 0 && structuralProduct == 0 && gcTypeSubtypingProduct == 0 && (gcI31Product == 0 || moduleUsesGenericGCStructHelpers(m)) && !exactGCRefTestTableSource && !exactGCRefTestConcreteSource && !exactGCRefTestAbstractSource && !exactGCExternSource && !exactGCRefCastAbstractSource && !exactGCRefCastConcreteSource && !exactGCBrOnCastAbstractSource && !exactGCBrOnCastFailAbstractSource && !exactGCBrOnCastConcreteSource && !exactGCBrOnCastFailConcreteSource && !exactGCBrOnCastNullabilitySource && !exactGCBrOnCastFailNullabilitySource && !exactGCStructMutationSource && !exactGCStructNullSource && !exactGCStructPackedSource && !exactGCStructBasicSource && !exactGCStructNumericGlobalsSource && !exactGCArrayLocalSource && !exactGCArrayUniformSource && !exactGCArrayFixedLocalSource && !exactGCArrayFixedOfficialSource && !exactGCArrayDefaultOfficialSource && !exactGCArrayPackedDataSource && !exactGCArrayReferenceSource && !exactGCArrayInitElemSource && !exactGCArrayInitDataSource && !exactGCArrayFillSource && !exactGCArrayCopySource {
			// Generic GC lowering is the complete Core 3 fallback for modules that do
			// not match a narrower collector-free or specialized product. Product
			// recognizers select optimizations, not semantic admission boundaries.
			// The bounded RV64 source witness keeps struct and array helper families
			// independent. An array-only module must not gain the generic struct
			// product merely because the complete backends use it as an umbrella.
			if compiledArchitecture != 4 || !exactGCRootedScalarSource || moduleUsesGenericGCStructHelpers(m) {
				gcStructProduct = stagedGCStructGeneric
			}
		}
		if wasmGCBuilt && goruntime.GOARCH == "arm64" && !gcStructProduct.requiresHelpers() && requirements.arm64GCRefTestHelper {
			// ARM64 lowers collector-reference ref.test through the generic checked
			// helper. Provision the collector and helper dispatch even when a narrower
			// metadata-only product recognized the module.
			gcStructProduct = stagedGCStructGeneric
		}
		if referenceSignaturesBuilt && features.NullReferenceProducts && !railshotExceptionHandlingSource(m) {
			if _, shapeErr := stagedNullReferenceProductShape(m); shapeErr == nil {
				nullReferenceProduct = true
				if !supportsCompleteCore3Backend(goruntime.GOOS, goruntime.GOARCH) {
					return out, fmt.Errorf("compile: unsupported null-reference product staged execution on %s/%s", goruntime.GOOS, goruntime.GOARCH)
				}
			}
		}
	}

	out.v6FastGC = v6FastGC
	out.structuralProduct = structuralProduct
	out.gcTypeSubtypingProduct = gcTypeSubtypingProduct
	out.gcStructProduct = gcStructProduct
	out.gcArrayProduct = gcArrayProduct
	out.gcI31Product = gcI31Product
	out.nullReferenceProduct = nullReferenceProduct
	out.metadataOnlyTypes = metadataOnlyTypes
	out.generalI31Source = generalI31Source
	out.exactGCRootedScalarSource = exactGCRootedScalarSource
	out.boundedPersistentGCRoots = exactGCRefTestAbstractSource || exactGCExternSource || exactGCRefCastAbstractSource || exactGCBrOnCastAbstractSource || exactGCBrOnCastFailAbstractSource ||
		exactGCStructBasicSource || exactGCArrayFixedOfficialSource || exactGCArrayDefaultOfficialSource || exactGCArrayPackedDataSource

	out.exactI31CoreSource = exactI31CoreSource
	out.exactGCRefEqSource = exactGCRefEqSource
	out.exactGCRefTestTableSource = exactGCRefTestTableSource
	out.exactGCRefTestConcreteSource = exactGCRefTestConcreteSource
	out.exactGCRefTestAbstractSource = exactGCRefTestAbstractSource
	out.exactGCExternSource = exactGCExternSource
	out.exactGCRefCastAbstractSource = exactGCRefCastAbstractSource
	out.exactGCRefCastConcreteSource = exactGCRefCastConcreteSource
	out.exactGCBrOnCastAbstractSource = exactGCBrOnCastAbstractSource
	out.exactGCBrOnCastFailAbstractSource = exactGCBrOnCastFailAbstractSource
	out.exactGCBrOnCastConcreteSource = exactGCBrOnCastConcreteSource
	out.exactGCBrOnCastFailConcreteSource = exactGCBrOnCastFailConcreteSource
	out.exactGCBrOnCastNullabilitySource = exactGCBrOnCastNullabilitySource
	out.exactGCBrOnCastFailNullabilitySource = exactGCBrOnCastFailNullabilitySource
	out.gcTypeSubtypingDeclarationsSourceVariant = gcTypeSubtypingDeclarationsSourceVariant
	out.gcTypeSubtypingRecursiveFunctionsSourceVariant = gcTypeSubtypingRecursiveFunctionsSourceVariant
	out.gcTypeSubtypingRefFuncGlobalsSourceVariant = gcTypeSubtypingRefFuncGlobalsSourceVariant
	out.gcTypeSubtypingRefTestSingleSourceVariant = gcTypeSubtypingRefTestSingleSourceVariant
	out.gcTypeSubtypingLinkSourceVariant = gcTypeSubtypingLinkSourceVariant
	out.gcTypeSubtypingFinalityLinkSourceVariant = gcTypeSubtypingFinalityLinkSourceVariant
	out.gcTypeSubtypingStructLinkSourceVariant = gcTypeSubtypingStructLinkSourceVariant
	out.gcTypeSubtypingStructProjectionLinkSourceVariant = gcTypeSubtypingStructProjectionLinkSourceVariant
	out.gcTypeSubtypingStructMismatchLinkSourceVariant = gcTypeSubtypingStructMismatchLinkSourceVariant
	out.gcTypeSubtypingIndependentStructLinkSourceVariant = gcTypeSubtypingIndependentStructLinkSourceVariant
	out.gcTypeSubtypingExtendedProjectionLinkSourceVariant = gcTypeSubtypingExtendedProjectionLinkSourceVariant
	out.gcTypeSubtypingDuplicateRecursiveLinkSourceVariant = gcTypeSubtypingDuplicateRecursiveLinkSourceVariant
	out.gcTypeSubtypingExtendedRecursiveLinkSourceVariant = gcTypeSubtypingExtendedRecursiveLinkSourceVariant
	out.gcTypeSubtypingCrossGroupMismatchLinkSourceVariant = gcTypeSubtypingCrossGroupMismatchLinkSourceVariant
	out.gcTypeSubtypingTransitiveMismatchLinkSourceVariant = gcTypeSubtypingTransitiveMismatchLinkSourceVariant
	out.exactGCTypeSubtypingRuntimeCallCastSource = exactGCTypeSubtypingRuntimeCallCastSource
	out.exactGCTypeSubtypingRuntimeFinalityCallCastSource = exactGCTypeSubtypingRuntimeFinalityCallCastSource
	out.exactGCTypeSubtypingRuntimeTypedTableCallSource = exactGCTypeSubtypingRuntimeTypedTableCallSource
	out.exactGCTypeSubtypingNonFlatExportSource = exactGCTypeSubtypingNonFlatExportSource
	out.exactGCStructGetSource = exactGCStructGetSource
	out.exactGCStructMutationSource = exactGCStructMutationSource
	out.exactGCStructNullSource = exactGCStructNullSource
	out.exactGCStructPackedSource = exactGCStructPackedSource
	out.exactGCStructBasicSource = exactGCStructBasicSource
	out.exactGCStructNumericGlobalsSource = exactGCStructNumericGlobalsSource
	out.exactGCArrayLocalSource = exactGCArrayLocalSource
	out.exactGCArrayUniformSource = exactGCArrayUniformSource
	out.exactGCArrayFixedLocalSource = exactGCArrayFixedLocalSource
	out.exactGCArrayFixedOfficialSource = exactGCArrayFixedOfficialSource
	out.exactGCArrayDefaultOfficialSource = exactGCArrayDefaultOfficialSource
	out.exactGCArrayPackedDataSource = exactGCArrayPackedDataSource
	out.exactGCArrayReferenceSource = exactGCArrayReferenceSource
	out.exactGCArrayInitElemSource = exactGCArrayInitElemSource
	out.exactGCArrayInitDataSource = exactGCArrayInitDataSource
	out.exactGCArrayFillSource = exactGCArrayFillSource
	out.exactGCArrayCopySource = exactGCArrayCopySource
	return out, nil
}

//go:noinline
func (p *gcCompileProducts) applyCompileOptions(m *wasm.Module, compileOptions *railshotCompileOptions) {
	if wasmGCBuilt && compiledArchitecture == 4 {
		p.generalI31Source = railshotGeneralI31Module(m)
	}
	railshotConfigureI31Core(p.exactI31CoreSource, compileOptions)
	railshotConfigureGeneralI31(p.generalI31Source, compileOptions)
	railshotConfigureGCRefEq(p.exactGCRefEqSource, compileOptions)
	railshotConfigureGCRefTestTable(p.exactGCRefTestTableSource, compileOptions)
	railshotConfigureGCRefTestConcrete(p.exactGCRefTestConcreteSource, compileOptions)
	railshotConfigureGCRefTestAbstract(p.exactGCRefTestAbstractSource, compileOptions)
	railshotConfigureGCExtern(p.exactGCExternSource, compileOptions)
	railshotConfigureGCRefCastAbstract(p.exactGCRefCastAbstractSource, compileOptions)
	railshotConfigureGCRefCastConcrete(p.exactGCRefCastConcreteSource, compileOptions)
	railshotConfigureGCBrOnCastAbstract(p.exactGCBrOnCastAbstractSource, compileOptions)
	railshotConfigureGCBrOnCastFailAbstract(p.exactGCBrOnCastFailAbstractSource, compileOptions)
	railshotConfigureGCBrOnCastConcrete(p.exactGCBrOnCastConcreteSource, compileOptions)
	railshotConfigureGCBrOnCastFailConcrete(p.exactGCBrOnCastFailConcreteSource, compileOptions)
	railshotConfigureGCBrOnCastNullability(p.exactGCBrOnCastNullabilitySource, compileOptions)
	railshotConfigureGCBrOnCastFailNullability(p.exactGCBrOnCastFailNullabilitySource, compileOptions)
	railshotConfigureGCTypeSubtypingDeclarations(p.gcTypeSubtypingDeclarationsSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingRecursiveFunctions(p.gcTypeSubtypingRecursiveFunctionsSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingRuntimeCallCast(p.exactGCTypeSubtypingRuntimeCallCastSource, compileOptions)
	railshotConfigureGCStructGet(p.exactGCStructGetSource, compileOptions)
	railshotConfigureGCStructMutation(p.exactGCStructMutationSource, compileOptions)
	railshotConfigureGCStructNull(p.exactGCStructNullSource, compileOptions)
	railshotConfigureGCStructPacked(p.exactGCStructPackedSource, compileOptions)
	railshotConfigureGCStructBasic(p.exactGCStructBasicSource, compileOptions)
	railshotConfigureGCStructNumericGlobals(p.exactGCStructNumericGlobalsSource, compileOptions)
	railshotConfigureGCArrayLocal(p.exactGCArrayLocalSource, compileOptions)
	railshotConfigureGCArrayUniform(p.exactGCArrayUniformSource, compileOptions)
	railshotConfigureGCArrayFixedLocal(p.exactGCArrayFixedLocalSource, compileOptions)
	railshotConfigureGCArrayFixedOfficial(p.exactGCArrayFixedOfficialSource, compileOptions)
	railshotConfigureGCArrayDefaultOfficial(p.exactGCArrayDefaultOfficialSource, compileOptions)
	railshotConfigureGCArrayPackedData(p.exactGCArrayPackedDataSource, compileOptions)
	railshotConfigureGCArrayReference(p.exactGCArrayReferenceSource, compileOptions)
	railshotConfigureGCArrayInitElem(p.exactGCArrayInitElemSource, compileOptions)
	railshotConfigureGCArrayInitData(p.exactGCArrayInitDataSource, compileOptions)
	railshotConfigureGCArrayFill(p.exactGCArrayFillSource, compileOptions)
	railshotConfigureGCArrayCopy(p.exactGCArrayCopySource, compileOptions)
	railshotConfigureGCTypeSubtypingRuntimeFinalityCallCast(p.exactGCTypeSubtypingRuntimeFinalityCallCastSource, compileOptions)
	railshotConfigureGCTypeSubtypingRuntimeTypedTableCall(p.exactGCTypeSubtypingRuntimeTypedTableCallSource, compileOptions)
	railshotConfigureGCTypeSubtypingRefTestSingle(p.gcTypeSubtypingRefTestSingleSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingLink(p.gcTypeSubtypingLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingFinalityLink(p.gcTypeSubtypingFinalityLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingStructLink(p.gcTypeSubtypingStructLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingStructProjectionLink(p.gcTypeSubtypingStructProjectionLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingStructMismatchLink(p.gcTypeSubtypingStructMismatchLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingIndependentStructLink(p.gcTypeSubtypingIndependentStructLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingExtendedProjectionLink(p.gcTypeSubtypingExtendedProjectionLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingDuplicateRecursiveLink(p.gcTypeSubtypingDuplicateRecursiveLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingExtendedRecursiveLink(p.gcTypeSubtypingExtendedRecursiveLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingCrossGroupMismatchLink(p.gcTypeSubtypingCrossGroupMismatchLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingTransitiveMismatchLink(p.gcTypeSubtypingTransitiveMismatchLinkSourceVariant, compileOptions)
	railshotConfigureGCTypeSubtypingNonFlatExport(p.exactGCTypeSubtypingNonFlatExportSource, compileOptions)
	railshotConfigureGCTypeSubtypingRefFuncGlobals(p.gcTypeSubtypingRefFuncGlobalsSourceVariant, compileOptions)
}
