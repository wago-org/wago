// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && (amd64 || arm64 || riscv64) && !tinygo && !wago_target_tinygo

package riscv64

import (
	"bytes"
	"fmt"
	"reflect"

	"github.com/wago-org/wago/src/core/compiler/frontend"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/gc/native"
)

// AdmitProductionSource checks wire provenance before the decoded public
// frontend discards present empty sections and explicit singleton rec groups.
// It is an execution policy for already decoded/validated source, not a decoder.
func AdmitProductionSource(data []byte) error {
	if len(data) < 8 || !bytes.Equal(data[:8], []byte{0, 'a', 's', 'm', 1, 0, 0, 0}) {
		return fmt.Errorf("rv64: invalid source header")
	}
	if len(data) > MaxPublicCodeBytes {
		return unsupported("bounded source size")
	}
	if AdmitExceptionHandlingSource(data) {
		return nil
	}
	if admitRV64GCRootedScalarWire(data) || admitCore3RefDeclarationsWire(data) || isCore3RefIsNullExecutionWire(data) || admitCore3BrOnNullDeclarationsWire(data) || admitCore3BrOnNonNullDeclarationsWire(data) || admitCore3RefAsNonNullDeclarationsWire(data) || admitCore3RefIsNullDeclarationsWire(data) || admitPublicReferenceCallBoundaryWire(data) || admitPublicHostReferenceBoundaryWire(data) || admitPublicDynamicHostReferenceBoundaryWire(data) || admitMutableFunctionGlobalLocalCallWire(data) || admitRV64I31CoreWire(data) || admitRV64GCRefEqWire(data) || admitRV64GCRefTestTableWire(data) || admitRV64GCRefTestConcreteWire(data) || admitRV64GCRefTestAbstractWire(data) || admitRV64GCExternWire(data) || admitRV64GCRefCastAbstractWire(data) || admitRV64GCRefCastConcreteWire(data) || admitRV64GCBrOnCastAbstractWire(data) || admitRV64GCBrOnCastFailAbstractWire(data) || admitRV64GCBrOnCastConcreteWire(data) || admitRV64GCBrOnCastFailConcreteWire(data) || admitRV64GCBrOnCastNullabilityWire(data) || admitRV64GCBrOnCastFailNullabilityWire(data) || admitRV64GCTypeSubtypingDeclarationsWire(data) || admitRV64GCTypeSubtypingRecursiveFunctionsWire(data) || admitRV64GCTypeSubtypingRefFuncGlobalsWire(data) || admitRV64GCTypeSubtypingRuntimeCallCastWire(data) || admitRV64GCTypeSubtypingRuntimeFinalityCallCastWire(data) || admitRV64GCTypeSubtypingRuntimeTypedTableCallWire(data) || admitRV64GCTypeSubtypingRefTestSingleWire(data) || admitRV64GCTypeSubtypingLinkWire(data) || admitRV64GCTypeSubtypingFinalityLinkWire(data) || admitRV64GCTypeSubtypingStructLinkWire(data) || admitRV64GCTypeSubtypingStructProjectionLinkWire(data) || admitRV64GCTypeSubtypingStructMismatchLinkWire(data) || admitRV64GCTypeSubtypingIndependentStructLinkWire(data) || admitRV64GCTypeSubtypingExtendedProjectionLinkWire(data) || admitRV64GCTypeSubtypingDuplicateRecursiveLinkWire(data) || admitRV64GCTypeSubtypingExtendedRecursiveLinkWire(data) || admitRV64GCTypeSubtypingCrossGroupMismatchLinkWire(data) || admitRV64GCTypeSubtypingTransitiveMismatchLinkWire(data) || admitRV64GCTypeSubtypingNonFlatExportWire(data) || admitRV64GCStructGetWire(data) || admitRV64GCStructMutationWire(data) || admitRV64GCStructNullWire(data) || admitRV64GCStructPackedWire(data) || admitRV64GCStructBasicWire(data) || admitRV64GCStructNumericGlobalsWire(data) || admitRV64GCArrayLocalWire(data) || admitRV64GCArrayUniformWire(data) || admitRV64GCArrayFixedLocalWire(data) || admitRV64GCArrayFixedOfficialWire(data) || admitRV64GCArrayDefaultOfficialWire(data) || admitRV64GCArrayPackedDataWire(data) || admitRV64GCArrayReferenceWire(data) || admitRV64GCArrayInitElemWire(data) || admitRV64GCArrayInitDataWire(data) || admitRV64GCArrayFillWire(data) || admitRV64GCArrayCopyWire(data) {
		return nil
	}
	if err := admitWireStartProfile(data, true, true, true); err != nil {
		return err
	}
	// Public state/import/table support makes their empty sections inert.
	// Private pilots preserve the original nonempty-section execution policy.
	return admitProductionWireProfile(data, true)
}

// CompileModuleWith compiles decoded modules for the production wrapper ABI.
// The public integration also calls AdmitProductionSource. Current bounded
// admission is deliberately retained until the complete port is qualified.
func CompileModuleWith(m *wasm.Module, opts CompileOptions) (result *enc.CompiledModule, compileErr error) {
	if opts.referenceFunctions {
		return nil, unsupported("private reference function modules cannot be staged")
	}
	if opts.dynamicTailCalls {
		return nil, unsupported("private dynamic source plans have no public artifact/runtime contract")
	}
	if opts.InvocationContext && !opts.Interruptible {
		return nil, unsupported("invocation views require cooperative production")
	}
	if opts.NativeReferenceCalls && (!opts.InvocationContext || !opts.Interruptible || !opts.ForeignTableCalls) {
		return nil, unsupported("typed references require retained cooperative invocation ABI")
	}
	if opts.NativeTailCalls {
		if !opts.InvocationContext || !opts.Interruptible {
			return nil, unsupported("staged tails require authenticated cooperative invocation ABI")
		}
		opts.tailModule = m
		opts.localTailCalls = true
		opts.importTailCalls = true
		// Generations authenticate defined and certified native-import owners under
		// the exact entry lease. Runtime admission rejects host/relay bindings.
		opts.dynamicTailCalls = m != nil && opts.ForeignTableCalls
		var plans []tailImportPlan
		opts.tailPlans = &plans
	}
	if m == nil {
		return nil, fmt.Errorf("rv64: nil module")
	}
	if err := admitCustomInstructions(m, opts.CustomInstructions); err != nil {
		return nil, err
	}
	opts.pluginDirectory = pluginInstructions(opts.CustomInstructions)
	if opts.ExceptionHandlingSource {
		return compileExceptionHandlingModule(m, opts)
	}
	opts.gcRootedScalar = opts.GCFrameRootsSource && opts.GCFrameRoots != nil && admitRV64GCRootedScalarModule(m, opts.pluginDirectory)
	decodedGCTypeSubtypingDeclarations := admitRV64GCTypeSubtypingDeclarations(m)
	if opts.GCTypeSubtypingDeclarationsSource != decodedGCTypeSubtypingDeclarations {
		return nil, unsupported("gc type-subtyping declarations source provenance")
	}
	opts.gcTypeSubtypingDeclarations = decodedGCTypeSubtypingDeclarations != 0
	decodedGCTypeSubtypingRecursiveFunctions := admitRV64GCTypeSubtypingRecursiveFunctions(m)
	if opts.GCTypeSubtypingRecursiveFunctionsSource != decodedGCTypeSubtypingRecursiveFunctions {
		return nil, unsupported("gc type-subtyping recursive-functions source provenance")
	}
	opts.gcTypeSubtypingRecursiveFunctions = decodedGCTypeSubtypingRecursiveFunctions != 0
	decodedGCTypeSubtypingRefFuncGlobals := admitRV64GCTypeSubtypingRefFuncGlobals(m)
	if opts.GCTypeSubtypingRefFuncGlobalsSource != decodedGCTypeSubtypingRefFuncGlobals {
		return nil, unsupported("gc type-subtyping ref.func-globals source provenance")
	}
	opts.gcTypeSubtypingRefFuncGlobals = decodedGCTypeSubtypingRefFuncGlobals != 0
	decodedGCTypeSubtypingRuntimeCallCast := admitRV64GCTypeSubtypingRuntimeCallCast(m)
	if opts.GCTypeSubtypingRuntimeCallCastSource != decodedGCTypeSubtypingRuntimeCallCast {
		return nil, unsupported("gc type-subtyping runtime call/cast source provenance")
	}
	opts.gcTypeSubtypingRuntimeCallCast = decodedGCTypeSubtypingRuntimeCallCast
	decodedGCTypeSubtypingRuntimeFinalityCallCast := admitRV64GCTypeSubtypingRuntimeFinalityCallCast(m)
	if opts.GCTypeSubtypingRuntimeFinalityCallCastSource != decodedGCTypeSubtypingRuntimeFinalityCallCast {
		return nil, unsupported("gc type-subtyping runtime finality call/cast source provenance")
	}
	opts.gcTypeSubtypingFinalityCallCast = decodedGCTypeSubtypingRuntimeFinalityCallCast
	// The shared runtime-call mode supplies framed table/cast mechanics; the
	// dedicated flags preserve the exact finality and typed-table relations.
	opts.gcTypeSubtypingRuntimeCallCast = decodedGCTypeSubtypingRuntimeCallCast || decodedGCTypeSubtypingRuntimeFinalityCallCast
	decodedGCTypeSubtypingRuntimeTypedTableCall := admitRV64GCTypeSubtypingRuntimeTypedTableCall(m)
	if opts.GCTypeSubtypingRuntimeTypedTableCallSource != decodedGCTypeSubtypingRuntimeTypedTableCall {
		return nil, unsupported("gc type-subtyping runtime typed-table call source provenance")
	}
	opts.gcTypeSubtypingTypedTableCall = decodedGCTypeSubtypingRuntimeTypedTableCall
	opts.gcTypeSubtypingRuntimeCallCast = opts.gcTypeSubtypingRuntimeCallCast || decodedGCTypeSubtypingRuntimeTypedTableCall
	decodedGCTypeSubtypingRefTestSingle := admitRV64GCTypeSubtypingRefTestSingleVariant(m)
	if opts.GCTypeSubtypingRefTestSingleSource != decodedGCTypeSubtypingRefTestSingle {
		return nil, unsupported("gc type-subtyping ref.test source provenance")
	}
	opts.gcTypeSubtypingRefTestSingle = decodedGCTypeSubtypingRefTestSingle != 0
	opts.gcTypeSubtypingRefTestVariant = decodedGCTypeSubtypingRefTestSingle
	decodedGCTypeSubtypingLink := admitRV64GCTypeSubtypingLink(m)
	if opts.GCTypeSubtypingLinkSource != decodedGCTypeSubtypingLink {
		return nil, unsupported("gc type-subtyping link source provenance")
	}
	opts.gcTypeSubtypingLink = decodedGCTypeSubtypingLink
	// The provider returns indexed nullable function references. Reuse the
	// reviewed table-free reference-function carrier lowering; the dedicated
	// link flag retains its distinct staging and artifact contract.
	opts.gcTypeSubtypingRefFuncGlobals = opts.gcTypeSubtypingRefFuncGlobals || decodedGCTypeSubtypingLink != 0
	decodedGCTypeSubtypingFinalityLink := admitRV64GCTypeSubtypingFinalityLink(m)
	if opts.GCTypeSubtypingFinalityLinkSource != decodedGCTypeSubtypingFinalityLink {
		return nil, unsupported("gc type-subtyping finality-link source provenance")
	}
	opts.gcTypeSubtypingFinalityLink = decodedGCTypeSubtypingFinalityLink
	decodedGCTypeSubtypingStructLink := admitRV64GCTypeSubtypingStructLink(m)
	if opts.GCTypeSubtypingStructLinkSource != decodedGCTypeSubtypingStructLink {
		return nil, unsupported("gc type-subtyping struct-link source provenance")
	}
	opts.gcTypeSubtypingStructLink = decodedGCTypeSubtypingStructLink
	decodedGCTypeSubtypingStructProjectionLink := admitRV64GCTypeSubtypingStructProjectionLink(m)
	if opts.GCTypeSubtypingStructProjectionSource != decodedGCTypeSubtypingStructProjectionLink {
		return nil, unsupported("gc type-subtyping struct-projection-link source provenance")
	}
	opts.gcTypeSubtypingStructProjection = decodedGCTypeSubtypingStructProjectionLink
	decodedGCTypeSubtypingStructMismatchLink := admitRV64GCTypeSubtypingStructMismatchLink(m)
	if opts.GCTypeSubtypingStructMismatchSource != decodedGCTypeSubtypingStructMismatchLink {
		return nil, unsupported("gc type-subtyping struct-mismatch-link source provenance")
	}
	opts.gcTypeSubtypingStructMismatch = decodedGCTypeSubtypingStructMismatchLink
	decodedGCTypeSubtypingIndependentStructLink := admitRV64GCTypeSubtypingIndependentStructLink(m)
	if opts.GCTypeSubtypingIndependentStructSource != decodedGCTypeSubtypingIndependentStructLink {
		return nil, unsupported("gc type-subtyping independent-struct-link source provenance")
	}
	opts.gcTypeSubtypingIndependentStruct = decodedGCTypeSubtypingIndependentStructLink
	decodedGCTypeSubtypingExtendedProjectionLink := admitRV64GCTypeSubtypingExtendedProjectionLink(m)
	if opts.GCTypeSubtypingExtendedProjectionSource != decodedGCTypeSubtypingExtendedProjectionLink {
		return nil, unsupported("gc type-subtyping extended-projection-link source provenance")
	}
	opts.gcTypeSubtypingExtendedProjection = decodedGCTypeSubtypingExtendedProjectionLink
	decodedGCTypeSubtypingDuplicateRecursiveLink := admitRV64GCTypeSubtypingDuplicateRecursiveLink(m)
	if opts.GCTypeSubtypingDuplicateRecursiveSource != decodedGCTypeSubtypingDuplicateRecursiveLink {
		return nil, unsupported("gc type-subtyping duplicate-recursive-link source provenance")
	}
	opts.gcTypeSubtypingDuplicateRecursive = decodedGCTypeSubtypingDuplicateRecursiveLink
	decodedGCTypeSubtypingExtendedRecursiveLink := admitRV64GCTypeSubtypingExtendedRecursiveLink(m)
	if opts.GCTypeSubtypingExtendedRecursiveSource != decodedGCTypeSubtypingExtendedRecursiveLink {
		return nil, unsupported("gc type-subtyping extended-recursive-link source provenance")
	}
	opts.gcTypeSubtypingExtendedRecursive = decodedGCTypeSubtypingExtendedRecursiveLink
	decodedGCTypeSubtypingCrossGroupMismatchLink := admitRV64GCTypeSubtypingCrossGroupMismatchLink(m)
	if opts.GCTypeSubtypingCrossGroupMismatchSource != decodedGCTypeSubtypingCrossGroupMismatchLink {
		return nil, unsupported("gc type-subtyping cross-group-mismatch-link source provenance")
	}
	opts.gcTypeSubtypingCrossGroupMismatch = decodedGCTypeSubtypingCrossGroupMismatchLink
	decodedGCTypeSubtypingTransitiveMismatchLink := admitRV64GCTypeSubtypingTransitiveMismatchLink(m)
	if opts.GCTypeSubtypingTransitiveMismatchSource != decodedGCTypeSubtypingTransitiveMismatchLink {
		return nil, unsupported("gc type-subtyping transitive-mismatch-link source provenance")
	}
	opts.gcTypeSubtypingTransitiveMismatch = decodedGCTypeSubtypingTransitiveMismatchLink
	decodedGCTypeSubtypingNonFlatExport := admitRV64GCTypeSubtypingNonFlatExport(m)
	if opts.GCTypeSubtypingNonFlatExportSource != decodedGCTypeSubtypingNonFlatExport {
		return nil, unsupported("gc type-subtyping non-flat-export source provenance")
	}
	opts.gcTypeSubtypingNonFlatExport = decodedGCTypeSubtypingNonFlatExport
	decodedI31Core := admitRV64I31Core(m)
	if opts.I31CoreSource != decodedI31Core {
		return nil, unsupported("i31 core source provenance")
	}
	decodedGeneralI31 := AdmitGeneralI31Module(m)
	if opts.GeneralI31Source != decodedGeneralI31 {
		return nil, unsupported("general i31 source provenance")
	}
	opts.i31Core = decodedI31Core || decodedGeneralI31
	decodedGCRefEq := admitRV64GCRefEq(m)
	if opts.GCRefEqSource != decodedGCRefEq {
		return nil, unsupported("gc ref.eq source provenance")
	}
	opts.gcRefEq = decodedGCRefEq
	decodedGCRefTestTable := admitRV64GCRefTestTable(m)
	if opts.GCRefTestTableSource != decodedGCRefTestTable {
		return nil, unsupported("gc ref.test table source provenance")
	}
	opts.gcRefTestTable = decodedGCRefTestTable
	decodedGCRefTestConcrete := admitRV64GCRefTestConcrete(m)
	if opts.GCRefTestConcreteSource != decodedGCRefTestConcrete {
		return nil, unsupported("gc concrete ref.test source provenance")
	}
	opts.gcRefTestConcrete = decodedGCRefTestConcrete
	decodedGCRefTestAbstract := admitRV64GCRefTestAbstract(m)
	if opts.GCRefTestAbstractSource && !decodedGCRefTestAbstract {
		return nil, unsupported("gc abstract ref.test source provenance")
	}
	decodedGCExtern := admitRV64GCExtern(m)
	if opts.GCExternSource && !decodedGCExtern {
		return nil, unsupported("gc extern source provenance")
	}
	decodedGCRefCastAbstract := admitRV64GCRefCastAbstract(m)
	if opts.GCRefCastAbstractSource && !decodedGCRefCastAbstract {
		return nil, unsupported("gc abstract ref.cast source provenance")
	}
	// These exact products use the same reviewed wide-reference helper path.
	// Their wire provenance and retained artifact classifiers remain distinct.
	decodedGCBrOnCastAbstract := admitRV64GCBrOnCastAbstract(m)
	if opts.GCBrOnCastAbstractSource && !decodedGCBrOnCastAbstract {
		return nil, unsupported("gc abstract br_on_cast source provenance")
	}
	decodedGCBrOnCastFailAbstract := admitRV64GCBrOnCastFailAbstract(m)
	if opts.GCBrOnCastFailAbstractSource && !decodedGCBrOnCastFailAbstract {
		return nil, unsupported("gc abstract br_on_cast_fail source provenance")
	}
	opts.gcRefTestAbstract = opts.GCRefTestAbstractSource || opts.GCExternSource || opts.GCRefCastAbstractSource || opts.GCBrOnCastAbstractSource || opts.GCBrOnCastFailAbstractSource
	opts.gcExtern = opts.GCExternSource
	opts.gcRefCastAbstract = opts.GCRefCastAbstractSource
	decodedGCRefCastConcrete := admitRV64GCRefCastConcrete(m)
	if opts.GCRefCastConcreteSource != decodedGCRefCastConcrete {
		return nil, unsupported("gc concrete ref.cast source provenance")
	}
	// The concrete ref.cast product uses the reviewed concrete subtype helper
	// state while retaining a distinct source and artifact identity.
	decodedGCBrOnCastConcrete := admitRV64GCBrOnCastConcrete(m)
	if opts.GCBrOnCastConcreteSource != decodedGCBrOnCastConcrete {
		return nil, unsupported("gc concrete br_on_cast source provenance")
	}
	decodedGCBrOnCastFailConcrete := admitRV64GCBrOnCastFailConcrete(m)
	if opts.GCBrOnCastFailConcreteSource != decodedGCBrOnCastFailConcrete {
		return nil, unsupported("gc concrete br_on_cast_fail source provenance")
	}
	decodedGCBrOnCastNullability := admitRV64GCBrOnCastNullability(m)
	if opts.GCBrOnCastNullabilitySource != decodedGCBrOnCastNullability {
		return nil, unsupported("gc nullability br_on_cast source provenance")
	}
	decodedGCBrOnCastFailNullability := admitRV64GCBrOnCastFailNullability(m)
	if opts.GCBrOnCastFailNullabilitySource != decodedGCBrOnCastFailNullability {
		return nil, unsupported("gc nullability br_on_cast_fail source provenance")
	}
	opts.gcBrOnCastNullability = decodedGCBrOnCastNullability || decodedGCBrOnCastFailNullability
	opts.gcRefTestConcrete = opts.gcRefTestConcrete || decodedGCRefCastConcrete || decodedGCBrOnCastConcrete || decodedGCBrOnCastFailConcrete || opts.gcBrOnCastNullability
	decodedGCStructGet := admitRV64GCStructGet(m)
	if opts.GCStructGetSource != decodedGCStructGet {
		return nil, unsupported("gc struct.get source provenance")
	}
	opts.gcStructGet = decodedGCStructGet
	decodedGCStructMutation := admitRV64GCStructMutation(m)
	if opts.GCStructMutationSource != decodedGCStructMutation {
		return nil, unsupported("gc struct mutation source provenance")
	}
	opts.gcStructMutation = decodedGCStructMutation
	decodedGCStructNull := admitRV64GCStructNull(m)
	if opts.GCStructNullSource != decodedGCStructNull {
		return nil, unsupported("gc struct null source provenance")
	}
	opts.gcStructNull = decodedGCStructNull
	decodedGCStructPacked := admitRV64GCStructPacked(m)
	if opts.GCStructPackedSource != decodedGCStructPacked {
		return nil, unsupported("gc struct packed source provenance")
	}
	opts.gcStructPacked = decodedGCStructPacked
	decodedGCStructBasic := admitRV64GCStructBasic(m)
	if opts.GCStructBasicSource != decodedGCStructBasic {
		return nil, unsupported("gc struct basic source provenance")
	}
	opts.gcStructBasic = decodedGCStructBasic
	decodedGCStructNumericGlobals := admitRV64GCStructNumericGlobals(m)
	if opts.GCStructGlobalsSource != decodedGCStructNumericGlobals {
		return nil, unsupported("gc struct numeric globals source provenance")
	}
	opts.gcStructGlobals = decodedGCStructNumericGlobals
	// Rooted modules use the general array helpers and exact frame maps.
	// Legacy source markers select only the older private implementation.
	decodedGCArrayLocal := !opts.gcRootedScalar && admitRV64GCArrayLocal(m)
	if opts.GCArrayLocalSource != decodedGCArrayLocal {
		return nil, unsupported("gc array local source provenance")
	}
	opts.gcArrayLocal = decodedGCArrayLocal
	decodedGCArrayUniform := !opts.gcRootedScalar && admitRV64GCArrayUniform(m)
	if opts.GCArrayUniformSource != decodedGCArrayUniform {
		return nil, unsupported("gc array uniform source provenance")
	}
	opts.gcArrayUniform = decodedGCArrayUniform
	decodedGCArrayFixedLocal := !opts.gcRootedScalar && admitRV64GCArrayFixedLocal(m)
	if opts.GCArrayFixedLocalSource != decodedGCArrayFixedLocal {
		return nil, unsupported("gc array fixed local source provenance")
	}
	opts.gcArrayFixedLocal = decodedGCArrayFixedLocal
	decodedGCArrayFixedOfficial := !opts.gcRootedScalar && admitRV64GCArrayFixedOfficial(m)
	if opts.GCArrayFixedOfficialSource != decodedGCArrayFixedOfficial {
		return nil, unsupported("gc array fixed official source provenance")
	}
	decodedGCArrayDefaultOfficial := !opts.gcRootedScalar && admitRV64GCArrayDefaultOfficial(m)
	if opts.GCArrayDefaultOfficialSource != decodedGCArrayDefaultOfficial {
		return nil, unsupported("gc array default official source provenance")
	}
	opts.gcArrayFixedOfficial = decodedGCArrayFixedOfficial || decodedGCArrayDefaultOfficial
	decodedGCArrayPackedData := !opts.gcRootedScalar && admitRV64GCArrayPackedData(m)
	if opts.GCArrayPackedDataSource != decodedGCArrayPackedData {
		return nil, unsupported("gc array packed data source provenance")
	}
	opts.gcArrayPackedData = decodedGCArrayPackedData
	decodedGCArrayReference := !opts.gcRootedScalar && admitRV64GCArrayReference(m)
	if opts.GCArrayReferenceSource != decodedGCArrayReference {
		return nil, unsupported("gc array reference source provenance")
	}
	opts.gcArrayReference = decodedGCArrayReference
	decodedGCArrayInitElem := !opts.gcRootedScalar && admitRV64GCArrayInitElem(m)
	if opts.GCArrayInitElemSource != decodedGCArrayInitElem {
		return nil, unsupported("gc array init elem source provenance")
	}
	opts.gcArrayInitElem = decodedGCArrayInitElem
	decodedGCArrayInitData := !opts.gcRootedScalar && admitRV64GCArrayInitData(m)
	if opts.GCArrayInitDataSource != decodedGCArrayInitData {
		return nil, unsupported("gc array init data source provenance")
	}
	opts.gcArrayInitData = decodedGCArrayInitData
	decodedGCArrayFill := !opts.gcRootedScalar && admitRV64GCArrayFill(m)
	if opts.GCArrayFillSource != decodedGCArrayFill {
		return nil, unsupported("gc array fill source provenance")
	}
	opts.gcArrayFill = decodedGCArrayFill
	decodedGCArrayCopy := !opts.gcRootedScalar && admitRV64GCArrayCopy(m)
	if opts.GCArrayCopySource != decodedGCArrayCopy {
		return nil, unsupported("gc array copy source provenance")
	}
	opts.gcArrayCopy = decodedGCArrayCopy
	if err := AdmitPublicInitializers(m); err != nil {
		return nil, err
	}
	if _, err := admitTableProfile(m, true, opts.Interruptible && opts.ForeignTableCalls); err != nil {
		return nil, err
	}
	if err := admitPublicDecodedDirectoryBudget(m, opts); err != nil {
		return nil, err
	}
	if len(m.Imports) > MaxPublicImports || m.MemCount() > MaxProductionMemories || len(m.Globals) > MaxPublicGlobals {
		return nil, unsupported("decoded module count bound")
	}
	// Decoded callers do not necessarily carry the original byte-size limit.
	// Bound instruction and data bytes before validation or payload copies.
	remaining := publicModuleByteLimit(opts)
	consume := func(size int) bool {
		if size > remaining {
			return false
		}
		remaining -= size
		return true
	}
	for _, fn := range m.Code {
		if !consume(len(fn.BodyBytes)) {
			return nil, unsupported("decoded instruction/data size bound")
		}
	}
	bodyBytes := publicModuleByteLimit(opts) - remaining
	for _, data := range m.Data {
		if !consume(len(data.Init)) {
			return nil, unsupported("decoded instruction/data size bound")
		}
	}
	var usesSWAR bool
	var err error
	if !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRecursiveFunctions && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingFinalityCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingLink == 0 && opts.gcTypeSubtypingFinalityLink == 0 && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport {
		usesSWAR, err = moduleUsesSWARWithAnalysis(m, opts.Codegen.Validation)
		if err != nil {
			return nil, err
		}
	}
	usesSWAR = usesSWAR || opts.pluginDirectory.hasCustom()
	if !opts.NativeReferenceFunctions && opts.NativeReferenceCalls && !opts.ExceptionHandlingSource && !opts.OwnedExceptionReferences && admitPublicPrimitiveReferenceModule(pluginBudgetModule(m, opts.pluginDirectory), usesSWAR) {
		opts.NativeReferenceFunctions = true
	}
	if admitPublicTypeDeclarations(m) {
		usesSWAR = false
	}
	if opts.NativeReferenceFunctions && !opts.gcRootedScalar {
		opts.referenceFunctions, err = hasDefinedReferenceFunctions(m, opts.pluginDirectory)
		if err != nil {
			return nil, err
		}
		if opts.referenceFunctions {
			// Permission alone cannot change the qualified direct-tail path.
			// The complete source scan below selects actual reference tails.
			opts.dynamicTailCalls = false
			if err := admitProductionReferenceFunctionModule(m, usesSWAR); err != nil {
				return nil, err
			}
		}
	}
	var referenceTails, indirectTails, referenceCalls, referenceControl bool
	if !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRecursiveFunctions && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingFinalityLink == 0 && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport && !opts.i31Core && !opts.gcRefEq && !opts.gcRefTestTable && !opts.gcRefTestConcrete && !opts.gcRefTestAbstract && !opts.gcStructGet && !opts.gcStructMutation && !opts.gcStructNull && !opts.gcStructPacked && !opts.gcStructBasic && !opts.gcStructGlobals && !opts.gcArrayLocal && !opts.gcArrayUniform && !opts.gcArrayFixedLocal && !opts.gcArrayFixedOfficial && !opts.gcArrayPackedData && !opts.gcArrayReference && !opts.gcArrayInitElem && !opts.gcArrayInitData && !opts.gcArrayFill && !opts.gcArrayCopy {
		referenceTails, indirectTails, referenceCalls, referenceControl, err = admitProductionDynamicTails(pluginBudgetModule(m, opts.pluginDirectory), opts.Codegen.Validation, opts.NativeReferenceCalls || opts.gcRootedScalar, opts.dynamicTailCalls, usesSWAR, opts.referenceFunctions || opts.gcRootedScalar)
		if err != nil {
			return nil, err
		}
	}
	if referenceControl && len(m.Code) == 0 {
		// Imports retain their validated signatures and descriptor ownership.
		// Without a local body there is no native control frame to publish.
		referenceControl = false
	}
	opts.referenceTailInstructions = referenceTails
	opts.indirectTailInstructions = indirectTails
	opts.referenceCallInstructions = referenceCalls
	opts.referenceControlInstructions = referenceControl
	if opts.referenceFunctions {
		opts.dynamicTailCalls = referenceTails || indirectTails
		if err := admitClosedReferenceProductionOptions(opts); err != nil {
			return nil, err
		}
	}
	if opts.DeferCodeMapping && opts.MapDeferredCode {
		opts.codeStaging = newModuleCodeStaging(bodyBytes, publicCodeByteLimit(opts))
		if staging := opts.codeStaging; staging != nil {
			defer func() {
				if result == nil || result.CodeImage != staging {
					_ = staging.Close()
				}
			}()
		}
	}
	if usesSWAR {
		return compileSWARProductionModule(m, opts)
	}
	if !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRecursiveFunctions && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingFinalityCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport {
		if err := chargeDeclaredTypeBytes(m, &remaining); err != nil {
			return nil, err
		}
	}
	if err := admitPublicBranchHints(m, true, &remaining); err != nil {
		return nil, err
	}
	// Reuse the existing decoded metadata accounting with the instruction/data
	// budget. Opaque custom payloads must stay bounded for hand-built callers,
	// and the decoded/raw name views must not duplicate retained byte charges.
	if err := admitSWARDecodedMetadataBudget(m, &remaining); err != nil {
		return nil, err
	}
	if err := admitProductionOptions(m, &opts, false); err != nil {
		return nil, err
	}
	validationFeatures := wasm.ValidationFeatures{CompactImports: true, ExtendedConstGlobals: true, MultiMemory: true, GCConstExpr: opts.gcRootedScalar || opts.i31Core || opts.gcRefEq || opts.gcRefTestTable || opts.gcRefTestConcrete || opts.gcRefTestAbstract || opts.gcStructGet || opts.gcStructMutation || opts.gcStructNull || opts.gcStructPacked || opts.gcStructBasic || opts.gcStructGlobals || opts.gcArrayLocal || opts.gcArrayUniform || opts.gcArrayFixedLocal || opts.gcArrayFixedOfficial || opts.gcArrayPackedData || opts.gcArrayReference || opts.gcArrayInitElem || opts.gcArrayInitData || opts.gcArrayFill || opts.gcArrayCopy}
	validationLimits := wasm.ValidationLimits{MaxFunctionLocals: publicFunctionLocalLimit(opts)}
	if !opts.Codegen.Validation.ValidatedWithConfig(m, validationFeatures, validationLimits) {
		if err := wasm.ValidateModuleWithConfig(m, validationFeatures, 1, validationLimits); err != nil {
			return nil, err
		}
	}
	opts.production = true
	opts.publicStarts = true
	c, err := compileDecodedModule(m, scalarRegisters[:], opts)
	if err != nil {
		return nil, err
	}
	if opts.gcTypeSubtypingFinalityCallCast {
		return stageGCTypeSubtypingRuntimeFinalityCallCast(c, opts, m)
	}
	if opts.gcTypeSubtypingTypedTableCall {
		return stageGCTypeSubtypingRuntimeTypedTableCall(c, opts, m)
	}
	if opts.gcTypeSubtypingRefTestSingle {
		return stageGCTypeSubtypingRefTestSingle(c, opts, m)
	}
	if opts.gcTypeSubtypingLink != 0 {
		return stageGCTypeSubtypingLink(c, opts, m)
	}
	if opts.gcTypeSubtypingFinalityLink != 0 {
		return stageGCTypeSubtypingFinalityLink(c, opts, m)
	}
	if opts.gcTypeSubtypingStructLink != 0 {
		return stageGCTypeSubtypingStructLink(c, opts, m)
	}
	if opts.gcTypeSubtypingStructProjection != 0 {
		return stageGCTypeSubtypingStructProjectionLink(c, opts, m)
	}
	if opts.gcTypeSubtypingStructMismatch != 0 {
		return stageGCTypeSubtypingStructMismatchLink(c, opts, m)
	}
	if opts.gcTypeSubtypingIndependentStruct != 0 {
		return stageGCTypeSubtypingIndependentStructLink(c, opts, m)
	}
	if opts.gcTypeSubtypingExtendedProjection != 0 {
		return stageGCTypeSubtypingExtendedProjectionLink(c, opts, m)
	}
	if opts.gcTypeSubtypingDuplicateRecursive != 0 {
		return stageGCTypeSubtypingDuplicateRecursiveLink(c, opts, m)
	}
	if opts.gcTypeSubtypingExtendedRecursive != 0 {
		return stageGCTypeSubtypingExtendedRecursiveLink(c, opts, m)
	}
	if opts.gcTypeSubtypingCrossGroupMismatch != 0 {
		return stageGCTypeSubtypingCrossGroupMismatchLink(c, opts, m)
	}
	if opts.gcTypeSubtypingTransitiveMismatch != 0 {
		return stageGCTypeSubtypingTransitiveMismatchLink(c, opts, m)
	}
	if opts.gcTypeSubtypingNonFlatExport {
		return stageGCTypeSubtypingNonFlatExport(c, opts, m)
	}
	if opts.gcTypeSubtypingRuntimeCallCast {
		return stageGCTypeSubtypingRuntimeCallCast(c, opts, m)
	}
	if opts.gcTypeSubtypingRecursiveFunctions {
		return stageGCTypeSubtypingRecursiveFunctions(c, opts, m)
	}
	if opts.gcTypeSubtypingRefFuncGlobals {
		return stageGCTypeSubtypingRefFuncGlobals(c, opts, m)
	}
	if opts.referenceFunctions {
		return stageClosedReferenceProductionModule(c, opts, m, false)
	}
	return stageProductionModule(c, opts)
}

func stageGCTypeSubtypingRuntimeCallCast(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	if c == nil || !admitRV64GCTypeSubtypingRuntimeCallCast(m) || !c.state.gcTypeSubtypingRuntimeCallCast ||
		!c.state.referenceFunctions || !c.state.referenceCalls || !c.state.ownedTable || len(c.functions) != 10 || len(c.code) == 0 ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls ||
		!opts.NativeReferenceCalls || !opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping runtime call/cast staged ABI")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || !function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping runtime call/cast function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingRuntimeFinalityCallCast(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	if c == nil || !admitRV64GCTypeSubtypingRuntimeFinalityCallCast(m) || !c.state.gcTypeSubtypingFinalityCallCast ||
		!c.state.referenceFunctions || !c.state.referenceCalls || !c.state.ownedTable || len(c.functions) != 6 || len(c.code) == 0 ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls ||
		!opts.NativeReferenceCalls || !opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping runtime finality call/cast staged ABI")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || !function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping runtime finality call/cast function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingRuntimeTypedTableCall(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	if c == nil || !admitRV64GCTypeSubtypingRuntimeTypedTableCall(m) || !c.state.gcTypeSubtypingTypedTableCall ||
		!c.state.referenceFunctions || !c.state.referenceCalls || !c.state.ownedTable || len(c.functions) != 5 || len(c.code) == 0 ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls ||
		!opts.NativeReferenceCalls || !opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping runtime typed-table call staged ABI")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || !function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping runtime typed-table call function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingRefTestSingle(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	wantFunctions := 2
	if opts.gcTypeSubtypingRefTestVariant == 6 || opts.gcTypeSubtypingRefTestVariant == 7 {
		wantFunctions = 3
	}
	if c == nil || admitRV64GCTypeSubtypingRefTestSingleVariant(m) != opts.gcTypeSubtypingRefTestVariant || !c.state.gcTypeSubtypingRefTestSingle || c.state.gcTypeSubtypingRefTestVariant != opts.gcTypeSubtypingRefTestVariant ||
		!c.state.referenceFunctions || c.state.referenceCalls || c.state.ownedTable || len(c.functions) != wantFunctions || len(c.code) == 0 ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping ref.test staged ABI")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping ref.test function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingRecursiveFunctions(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	if c == nil || admitRV64GCTypeSubtypingRecursiveFunctions(m) == 0 || !c.state.referenceFunctions || !c.state.referenceCalls ||
		len(c.functions) != 3 || len(c.code) == 0 || opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls ||
		!opts.NativeReferenceCalls || !opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping recursive-functions staged ABI")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || !function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping recursive-functions function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingNonFlatExport(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	if c == nil || !admitRV64GCTypeSubtypingNonFlatExport(m) || c.state.referenceFunctions || c.state.referenceCalls ||
		len(c.functions) != 6 || len(c.code) == 0 || opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls ||
		opts.NativeReferenceCalls || !opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping non-flat-export staged ABI")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping non-flat-export function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingRefFuncGlobals(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingRefFuncGlobals(m)
	if c == nil {
		return nil, unsupported("gc type-subtyping ref.func-globals missing compiled module")
	}
	if variant == 0 || !c.state.referenceFunctions || c.state.referenceCalls || len(c.functions) < 1 || len(c.functions) > 2 ||
		len(c.code) == 0 || opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported(fmt.Sprintf("gc type-subtyping ref.func-globals staged ABI variant=%d state-fn=%t state-call=%t funcs=%d code=%d tail=%t/%t/%t/%t refcall=%t cooperative=%t/%t/%t", variant, c.state.referenceFunctions, c.state.referenceCalls, len(c.functions), len(c.code), opts.NativeTailCalls, opts.localTailCalls, opts.importTailCalls, opts.dynamicTailCalls, opts.NativeReferenceCalls, opts.Interruptible, opts.ForeignTableCalls, opts.InvocationContext))
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping ref.func-globals function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingLink || !c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 3 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping link provider image")
		}
	case rv64GCTypeSubtypingLinkConsumerVariant, rv64GCTypeSubtypingLinkUnlinkableFirst, rv64GCTypeSubtypingLinkUnlinkableFirst + 1, rv64GCTypeSubtypingLinkUnlinkableLast:
		wantImports := 6
		if variant >= rv64GCTypeSubtypingLinkUnlinkableFirst {
			wantImports = 1
		}
		if c.state.importedFunctions != wantImports || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping link variant")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingFinalityLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingFinalityLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingFinalityLink || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping finality-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingFinalityLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 2 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping finality-link provider image")
		}
	case rv64GCTypeSubtypingFinalityLinkConsumerFirst, rv64GCTypeSubtypingFinalityLinkConsumerLast:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping finality-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping finality-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping finality-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingStructLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingStructLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingStructLink || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping struct-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingStructLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping struct-link provider image")
		}
	case rv64GCTypeSubtypingStructLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping struct-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping struct-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping struct-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingStructProjectionLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingStructProjectionLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingStructProjection || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping struct-projection-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingStructProjectionLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping struct-projection-link provider image")
		}
	case rv64GCTypeSubtypingStructProjectionLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping struct-projection-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping struct-projection-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping struct-projection-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingStructMismatchLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingStructMismatchLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingStructMismatch || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping struct-mismatch-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingStructMismatchLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping struct-mismatch-link provider image")
		}
	case rv64GCTypeSubtypingStructMismatchLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping struct-mismatch-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping struct-mismatch-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping struct-mismatch-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingIndependentStructLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingIndependentStructLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingIndependentStruct || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping independent-struct-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingIndependentStructLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping independent-struct-link provider image")
		}
	case rv64GCTypeSubtypingIndependentStructLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping independent-struct-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping independent-struct-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping independent-struct-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingExtendedProjectionLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingExtendedProjectionLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingExtendedProjection || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping extended-projection-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingExtendedProjectionLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping extended-projection-link provider image")
		}
	case rv64GCTypeSubtypingExtendedProjectionLinkConsumerVariant:
		if c.state.importedFunctions != 2 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping extended-projection-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping extended-projection-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping extended-projection-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingDuplicateRecursiveLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingDuplicateRecursiveLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingDuplicateRecursive || !c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping duplicate-recursive-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingDuplicateRecursiveLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 2 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping duplicate-recursive-link provider image")
		}
	case rv64GCTypeSubtypingDuplicateRecursiveLinkConsumerVariant:
		if c.state.importedFunctions != 4 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping duplicate-recursive-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping duplicate-recursive-link variant")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping duplicate-recursive-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingExtendedRecursiveLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingExtendedRecursiveLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingExtendedRecursive || !c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping extended-recursive-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingExtendedRecursiveLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 2 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping extended-recursive-link provider image")
		}
	case rv64GCTypeSubtypingExtendedRecursiveLinkConsumerVariant:
		if c.state.importedFunctions != 8 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping extended-recursive-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping extended-recursive-link variant")
	}
	for _, function := range c.functions {
		if !function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping extended-recursive-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingCrossGroupMismatchLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingCrossGroupMismatchLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingCrossGroupMismatch || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping cross-group-mismatch-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingCrossGroupMismatchLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping cross-group-mismatch-link provider image")
		}
	case rv64GCTypeSubtypingCrossGroupMismatchLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping cross-group-mismatch-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping cross-group-mismatch-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping cross-group-mismatch-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

func stageGCTypeSubtypingTransitiveMismatchLink(c *Compiled, opts CompileOptions, m *wasm.Module) (*enc.CompiledModule, error) {
	variant := admitRV64GCTypeSubtypingTransitiveMismatchLink(m)
	if c == nil || variant == 0 || variant != opts.gcTypeSubtypingTransitiveMismatch || c.state.referenceFunctions || c.state.referenceCalls ||
		opts.NativeTailCalls || opts.localTailCalls || opts.importTailCalls || opts.dynamicTailCalls || opts.NativeReferenceCalls ||
		!opts.Interruptible || !opts.ForeignTableCalls || !opts.InvocationContext {
		return nil, unsupported("gc type-subtyping transitive-mismatch-link staged ABI")
	}
	switch variant {
	case rv64GCTypeSubtypingTransitiveMismatchLinkProviderVariant:
		if c.state.importedFunctions != 0 || len(c.functions) != 1 || len(c.code) == 0 {
			return nil, unsupported("gc type-subtyping transitive-mismatch-link provider image")
		}
	case rv64GCTypeSubtypingTransitiveMismatchLinkConsumerVariant:
		if c.state.importedFunctions != 1 || len(c.functions) != 0 || len(c.code) != 0 {
			return nil, unsupported("gc type-subtyping transitive-mismatch-link consumer image")
		}
	default:
		return nil, unsupported("gc type-subtyping transitive-mismatch-link variant")
	}
	for _, function := range c.functions {
		if function.mode.referenceFunctions || function.mode.referenceCalls || !function.mode.production || !function.mode.interruptible ||
			!function.mode.foreignTableCalls || !function.mode.invocationContext || function.mode.localTailCalls || function.mode.importTailCalls || function.mode.dynamicTailCalls {
			return nil, unsupported("gc type-subtyping transitive-mismatch-link function ABI")
		}
	}
	return stageAdmittedProductionModule(c, opts)
}

// admitProductionOptions keeps semantic option admission identical across the
// scalar compiler and the private SWAR production staging prerequisite.
func admitProductionOptions(m *wasm.Module, opts *CompileOptions, allowSWAR bool) error {
	if err := admitCustomInstructions(m, opts.CustomInstructions); err != nil {
		return err
	}
	retainedTypeMetadata := len(opts.Codegen.Module.GCTypeDescs) != 0 || len(opts.Codegen.Module.GCTypeLayouts) != 0 || opts.Codegen.Module.Features.GC
	metadataOnlyGC := retainedTypeMetadata && (admitPublicTypeDeclarations(m) || admitPublicPrimitiveReferenceModule(m, allowSWAR))
	opts.gcRootedScalar = opts.GCFrameRootsSource && opts.GCFrameRoots != nil && (admitRV64GCRootedScalarModule(m, pluginInstructions(opts.CustomInstructions)) || opts.ExceptionHandlingSource && opts.OwnedExceptionReferences)
	opts.gcFunctionEnvironments = opts.gcRootedScalar && wasm.ModuleFunctionReferenceCarriers(m)
	if err := prepareCollectorOperandPlans(m, opts); err != nil {
		return err
	}
	var rootedStructHelpers, rootedArrayHelpers, rootedHelperProfile bool
	if opts.gcRootedScalar {
		rootedStructHelpers, rootedArrayHelpers, rootedHelperProfile = rootedScalarHelperProfile(m)
	}
	// Keep the exact struct.get compatibility flag limited to generic modules
	// that actually contain struct operations. Array-only modules provision only
	// the independently authenticated array helper family.
	opts.gcStructGet = opts.gcStructGet || opts.gcRootedScalar && rootedStructHelpers
	if opts.localTailCalls && !opts.Interruptible {
		return unsupported("local tails require cooperative production")
	}
	if opts.ForeignTableCalls && !opts.Interruptible {
		return unsupported("foreign table calls require the cooperative framed runtime ABI")
	}
	if err := admitProductionStart(m); err != nil {
		return err
	}
	flatTypes := uint64(0)
	for _, group := range m.Types {
		flatTypes += uint64(len(group.SubTypes))
		if flatTypes > MaxPublicCodeBytes/8 {
			return unsupported("production type directory storage bound")
		}
	}
	if uint64(len(opts.Codegen.Module.GCTypeDescs)) > flatTypes {
		return unsupported("production descriptors exceed the source type directory")
	}
	if opts.SyncHostSlots < 0 || opts.SyncHostSlots > 65535 {
		return fmt.Errorf("rv64: invalid synchronous host slot capacity %d", opts.SyncHostSlots)
	}
	if err := admitHostBindings(m, opts); err != nil {
		return err
	}
	if opts.ElideBoundsChecks {
		if mt, ok := m.MemoryType(0); ok && (mt.Shared || mt.Limits.Addr64) {
			return unsupported("guard bounds require unshared memory32 at index zero")
		}
	}
	if opts.GCTypeSubtypingRefTest && !metadataOnlyGC && !opts.gcRootedScalar && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingRefTestSingle && !opts.gcTypeSubtypingNonFlatExport || (!metadataOnlyGC && !opts.gcRootedScalar && !opts.i31Core && !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport && !opts.gcRefEq && !opts.gcRefTestTable && !opts.gcRefTestConcrete && !opts.gcRefTestAbstract && !opts.gcStructGet && !opts.gcStructMutation && !opts.gcStructNull && !opts.gcStructPacked && !opts.gcStructBasic && !opts.gcStructGlobals && !opts.gcArrayLocal && !opts.gcArrayUniform && !opts.gcArrayFixedLocal && !opts.gcArrayFixedOfficial && !opts.gcArrayPackedData && !opts.gcArrayReference && !opts.gcArrayInitElem && !opts.gcArrayInitData && !opts.gcArrayFill && !opts.gcArrayCopy && (opts.GCStructHelpers || opts.GCArrayHelpers || opts.GCFrameRoots != nil || len(opts.Codegen.Module.GCTypeLayouts) != 0)) || opts.Codegen.Runtime != nil || opts.Codegen.Heap != nil || opts.Codegen.Module.Features.GC && !metadataOnlyGC && !opts.gcRootedScalar && !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport && !opts.i31Core && !opts.gcRefEq && !opts.gcRefTestTable && !opts.gcRefTestConcrete && !opts.gcRefTestAbstract && !opts.gcStructGet && !opts.gcStructMutation && !opts.gcStructNull && !opts.gcStructPacked && !opts.gcStructBasic && !opts.gcStructGlobals && !opts.gcArrayLocal && !opts.gcArrayUniform && !opts.gcArrayFixedLocal && !opts.gcArrayFixedOfficial && !opts.gcArrayPackedData && !opts.gcArrayReference && !opts.gcArrayInitElem && !opts.gcArrayInitData && !opts.gcArrayFill && !opts.gcArrayCopy || !allowSWAR && opts.Codegen.Module.Features.V128 {
		return unsupported("production host/guard/GC/custom lowering is pending")
	}
	if opts.gcRefEq && (!opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 2) {
		return unsupported("gc ref.eq helper contract")
	}
	// A rooted module may only transport collector references across native
	// calls. Such a module still needs exact frame maps, but legitimately has no
	// allocation/mutation helper family to provision.
	if opts.gcRootedScalar && (!rootedHelperProfile || opts.GCStructHelpers != rootedStructHelpers || opts.GCArrayHelpers != rootedArrayHelpers || opts.SyncHostSlots < rootedScalarHelperSlots(m)) {
		return unsupported(fmt.Sprintf("generic rooted scalar GC helper contract struct=%t/%t array=%t/%t slots=%d/%d profile=%t", opts.GCStructHelpers, rootedStructHelpers, opts.GCArrayHelpers, rootedArrayHelpers, opts.SyncHostSlots, rootedScalarHelperSlots(m), rootedHelperProfile))
	}
	if opts.gcRefTestTable && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported("gc ref.test table helper contract")
	}
	if opts.gcRefTestConcrete && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported("gc concrete ref.test helper contract")
	}
	if opts.gcRefTestAbstract && !opts.gcExtern && (!opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported("gc abstract ref.test helper contract")
	}
	if opts.gcExtern && (!opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 3) {
		return unsupported("gc extern helper contract")
	}
	if opts.gcStructGet && !opts.gcRootedScalar && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 3) {
		return unsupported("gc struct.get helper contract")
	}
	if opts.gcStructMutation && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported("gc struct mutation helper contract")
	}
	if opts.gcStructNull && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc struct null helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcStructPacked && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc struct packed helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcStructBasic && (!opts.GCStructHelpers || opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc struct basic helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayLocal && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc array local helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayUniform && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc array uniform helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayFixedLocal && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 5) {
		return unsupported(fmt.Sprintf("gc array fixed local helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayFixedOfficial && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 5) {
		return unsupported(fmt.Sprintf("gc array fixed official helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayPackedData && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc array packed data helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayReference && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 4) {
		return unsupported(fmt.Sprintf("gc array reference helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayInitElem && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 6) {
		return unsupported(fmt.Sprintf("gc array init elem helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayInitData && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 6) {
		return unsupported(fmt.Sprintf("gc array init data helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayFill && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 5) {
		return unsupported(fmt.Sprintf("gc array fill helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if opts.gcArrayCopy && (opts.GCStructHelpers || !opts.GCArrayHelpers || opts.SyncHostSlots < 7) {
		return unsupported(fmt.Sprintf("gc array copy helper contract struct=%t array=%t slots=%d", opts.GCStructHelpers, opts.GCArrayHelpers, opts.SyncHostSlots))
	}
	if metadataOnlyGC || opts.gcRootedScalar || opts.i31Core || opts.gcTypeSubtypingDeclarations || opts.gcTypeSubtypingRecursiveFunctions || opts.gcTypeSubtypingRefFuncGlobals || opts.gcTypeSubtypingRuntimeCallCast || opts.gcTypeSubtypingRefTestSingle || opts.gcTypeSubtypingFinalityLink != 0 || opts.gcTypeSubtypingStructLink != 0 || opts.gcTypeSubtypingStructProjection != 0 || opts.gcTypeSubtypingStructMismatch != 0 || opts.gcTypeSubtypingIndependentStruct != 0 || opts.gcTypeSubtypingExtendedProjection != 0 || opts.gcTypeSubtypingDuplicateRecursive != 0 || opts.gcTypeSubtypingExtendedRecursive != 0 || opts.gcTypeSubtypingCrossGroupMismatch != 0 || opts.gcTypeSubtypingTransitiveMismatch != 0 || opts.gcTypeSubtypingNonFlatExport || opts.gcRefEq || opts.gcRefTestTable || opts.gcRefTestConcrete || opts.gcRefTestAbstract || opts.gcStructGet || opts.gcStructMutation || opts.gcStructNull || opts.gcStructPacked || opts.gcStructBasic || opts.gcStructGlobals || opts.gcArrayLocal || opts.gcArrayUniform || opts.gcArrayFixedLocal || opts.gcArrayFixedOfficial || opts.gcArrayPackedData || opts.gcArrayReference || opts.gcArrayInitElem || opts.gcArrayInitData || opts.gcArrayFill || opts.gcArrayCopy {
		expected, err := frontend.BuildGCTypeMetadataWithOptions(m, frontend.GCTypeMetadataOptions{OwnedExceptionReferences: opts.OwnedExceptionReferences})
		if err != nil {
			return err
		}
		if opts.GCFrameRoots != nil && !opts.GCFrameRootsSource || opts.GCFrameRoots == nil && opts.GCFrameRootsSource || !reflect.DeepEqual(opts.Codegen.Module.GCTypeDescs, expected.Descs) || !reflect.DeepEqual(opts.Codegen.Module.GCTypeLayouts, expected.Layouts) {
			return unsupported("gc ref.eq collector metadata contract")
		}
	}
	// The public frontend emits inert function sentinels for numeric types.
	// They do not require heap lowering, but nonfunction descriptors do.
	for _, desc := range opts.Codegen.Module.GCTypeDescs {
		if !metadataOnlyGC && !opts.gcRootedScalar && !opts.i31Core && !opts.gcTypeSubtypingDeclarations && !opts.gcTypeSubtypingRecursiveFunctions && !opts.gcTypeSubtypingRefFuncGlobals && !opts.gcTypeSubtypingRuntimeCallCast && !opts.gcTypeSubtypingRefTestSingle && opts.gcTypeSubtypingFinalityLink == 0 && opts.gcTypeSubtypingStructLink == 0 && opts.gcTypeSubtypingStructProjection == 0 && opts.gcTypeSubtypingStructMismatch == 0 && opts.gcTypeSubtypingIndependentStruct == 0 && opts.gcTypeSubtypingExtendedProjection == 0 && opts.gcTypeSubtypingDuplicateRecursive == 0 && opts.gcTypeSubtypingExtendedRecursive == 0 && opts.gcTypeSubtypingCrossGroupMismatch == 0 && opts.gcTypeSubtypingTransitiveMismatch == 0 && !opts.gcTypeSubtypingNonFlatExport && !opts.gcRefEq && !opts.gcRefTestTable && !opts.gcRefTestConcrete && !opts.gcRefTestAbstract && !opts.gcStructGet && !opts.gcStructMutation && !opts.gcStructNull && !opts.gcStructPacked && !opts.gcStructBasic && !opts.gcStructGlobals && !opts.gcArrayLocal && !opts.gcArrayUniform && !opts.gcArrayFixedLocal && !opts.gcArrayFixedOfficial && !opts.gcArrayPackedData && !opts.gcArrayReference && !opts.gcArrayInitElem && !opts.gcArrayInitData && !opts.gcArrayFill && !opts.gcArrayCopy && (desc.Kind != gc.KindFunc || !desc.Final || desc.HasSuper) {
			return unsupported("production GC descriptor lowering is pending")
		}
	}
	if err := gc.ValidateTypeDescs(opts.Codegen.Module.GCTypeDescs); err != nil {
		return err
	}
	if opts.Stats != nil && !diagnosticsEnabled {
		return unsupported("compiler diagnostics require -tags=wago_codegenstats or wago_profile")
	}
	if opts.CollectInlineReport {
		return unsupported("inline reports are pending")
	}
	if opts.Profile && !profileEnabled {
		return unsupported("profiling requires -tags=wago_profile")
	}
	if (opts.SourceMaps || opts.UnwindMaps) && !opts.Profile {
		return unsupported("source maps require profiling")
	}
	if opts.Profile && opts.Stats == nil {
		opts.Stats = &ModuleStats{}
	}
	if _, err := optimizationBindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas); err != nil {
		return err
	}
	return nil
}

func stageProductionModule(c *Compiled, opts CompileOptions) (*enc.CompiledModule, error) {
	if err := admitProductionFunctionABI(c); err != nil {
		return nil, err
	}
	return stageAdmittedProductionModule(c, opts)
}

// Both callers authenticate the selected function ABI before this shared
// profile/ownership staging implementation can allocate a code image.
func stageAdmittedProductionModule(c *Compiled, opts CompileOptions) (*enc.CompiledModule, error) {
	var tail *enc.NativeTailModule
	if opts.NativeTailCalls {
		if _, _, err := NativeTailInstanceBudget(len(*opts.tailPlans), len(c.code)); err != nil {
			return nil, err
		}
		tail = &enc.NativeTailModule{}
		values := 0
		for _, p := range *opts.tailPlans {
			if opts.tailModule == nil {
				return nil, unsupported("staged tail module metadata")
			}
			var sig *wasm.CompType
			var ok bool
			switch p.kind {
			case enc.NativeTailDirectImport:
				sig, ok = opts.tailModule.FuncSignature(p.importIndex)
			case enc.NativeTailIndirect, enc.NativeTailReference:
				if !opts.dynamicTailCalls {
					return nil, unsupported("indirect tail requires native owner generations")
				}
				sig, ok = opts.tailModule.TypeFunc(p.typeIndex)
			default:
				return nil, unsupported("unknown native tail runtime attachment")
			}
			if !ok {
				return nil, unsupported("staged tail signature metadata")
			}
			values += len(sig.Params) + len(sig.Results)
			if err := NativeTailMetadataBudget(len(*opts.tailPlans), values); err != nil {
				return nil, err
			}
			local := int(p.functionIndex) - c.state.importedFunctions
			if local < 0 || local >= len(c.functions) || c.functions[local].FrameHeaderBytes != callFrameHeader {
				return nil, unsupported("staged tail finalized frame metadata")
			}
			tail.Plans = append(tail.Plans, enc.NativeTailPlan{Kind: p.kind, TypeIndex: p.typeIndex, ReferenceBase: p.referenceBase, FunctionIndex: p.functionIndex, ImportIndex: p.importIndex, SourcePC: p.sourcePC, FrameBytes: c.functions[local].FrameBytes, SourceBase: p.sourceBase, SourceStride: p.sourceStride})
		}
	}
	// The validated source can contain only unreachable dynamic tails. Those
	// instructions emit no code and need no plan. Each emitted plan above still
	// requires the retained source, native owner protocol and finalized frame.
	if (opts.referenceTailInstructions || opts.referenceFunctions && opts.indirectTailInstructions) &&
		(tail == nil || !opts.dynamicTailCalls || opts.tailModule == nil) {
		return nil, unsupported("dynamic tails require qualified native source metadata")
	}
	if err := c.prepareProfileCode(c.code, c.functions, opts.UnwindMaps); err != nil {
		return nil, err
	}
	if opts.MemoryPressure != nil && (opts.MemoryPressureAt == 0 || len(c.code) >= opts.MemoryPressureAt) {
		opts.MemoryPressure()
	}
	staging := opts.codeStaging
	if staging != nil {
		staging.ReclaimStagingImage()
	}
	image, err := stageProductionImage(c, opts.DeferCodeMapping, staging)
	if err != nil {
		return image, err
	}
	// The shared compiler contract represents deferred heap ownership as Code
	// with no CodeImage. A nonnil CodeImage promises Take can transfer an RW
	// mapping to the public cache; heap staging cannot fulfill that promise.
	if opts.DeferCodeMapping && image.CodeImage != nil && staging == nil {
		image.Code, err = image.CodeImage.(*coreruntime.CodeBuffer).TakeHeap()
		if err != nil {
			return nil, err
		}
		image.CodeImage = nil
	}
	image.NativeTail = tail
	image.NativeReferenceCalls = opts.referenceCallInstructions
	image.NativeReferenceControl = opts.referenceControlInstructions
	image.NativeReferenceFunctions = c.state.referenceFunctions
	if diagnosticsEnabled && opts.Stats != nil {
		collectFinalizedStats(c, opts.Stats)
	}
	return image, nil
}

// Source instruction requirements are persisted independently of reachability.
// Ordinary references require their distinct retained normal-return protocol.
// Reference control retains carriers without requiring declared-call transport.
// Instruction bytes were bounded before this pass.
func admitProductionDynamicTails(m *wasm.Module, analysis *wasm.ValidatedModuleAnalysis, referenceCalls, dynamicTails, vector, referenceFunctions bool) (bool, bool, bool, bool, error) {
	referenceTails, indirectTails, hasReferenceCall, hasReferenceControl := false, false, false, false
	if admitPublicTypeDeclarations(m) {
		return false, false, false, false, nil
	}
	publicReferenceBoundary := referenceFunctions && (!vector && admitPublicReferenceCarrierBoundary(m) || admitMutableFunctionGlobalLocalCall(m) && publicReferenceVectorCarrierTarget(&m.Types[0].SubTypes[0].Comp))
	rootedScalar := admitRV64GCRootedScalarModule(m)
	var rootedDirectory internalReferenceTypeDirectory
	if rootedScalar {
		var ok bool
		rootedDirectory, ok = newInternalReferenceTypeDirectory(m.Types)
		if !ok {
			return false, false, false, false, unsupported("control declaration rooted type directory")
		}
	}
	sourceDirectory, directoryErr := newSourceFunctionTypeDirectory(m)
	if directoryErr != nil {
		return false, false, false, false, directoryErr
	}
	primitiveDeclarations := admitPublicPrimitiveReferenceModule(m, vector)
	types := internalReferenceTypes{
		sourceDirectory:          sourceDirectory,
		publicReferences:         primitiveDeclarations,
		decoded:                  m.Types,
		rootedDirectory:          rootedDirectory,
		decodedSWAR:              vector,
		declarationExtern:        !vector && referenceFunctions && (admitCore3RefDeclarations(m) || admitCore3BrOnNullDeclarations(m) || admitCore3BrOnNonNullDeclarations(m)),
		executionExtern:          !vector && referenceFunctions && isCore3RefIsNullExecution(m),
		declarationNonNullExtern: !vector && referenceFunctions && (admitCore3RefDeclarations(m) || admitCore3RefAsNonNullDeclarations(m) || admitCore3RefIsNullDeclarations(m)),
		publicReferenceCarriers:  publicReferenceBoundary && publicReferenceVectorCarrierTarget(&m.Types[0].SubTypes[0].Comp),
		i31:                      rootedScalar,
		gcRootedScalar:           rootedScalar,
	}
	flatTypeIndex := uint32(0)
	for _, group := range m.Types {
		for subtypeIndex := range group.SubTypes {
			sub := &group.SubTypes[subtypeIndex]
			typeIndex := flatTypeIndex
			flatTypeIndex++
			if (types.gcRootedScalar || primitiveDeclarations) && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray) {
				// The whole-module rooted-scalar witness has already bounded and
				// authenticated flat aggregate subtype declarations. They are data
				// carriers, not callable control signatures.
				continue
			}
			if sub.Metadata.Describes.Present() || sub.Metadata.Descriptor.Present() {
				return false, false, false, false, unsupported("control declaration metadata")
			}
			if types.rootedStruct(typeIndex) || types.rootedArray(typeIndex) {
				continue
			}
			signature, callable := sourceDirectory.function(typeIndex)
			if !callable {
				return false, false, false, false, unsupported("control declaration function type")
			}
			_, witness, err := admitDeclaredControlSignature(signature, types, true, referenceCalls, vector)
			if err != nil {
				return false, false, false, false, err
			}
			hasReferenceControl = hasReferenceControl || witness
		}
	}
	// Control-only declarations do not relax actual function signatures. The
	// closed function ABI is selected separately after whole-module proof.
	for i := 0; i < m.FuncCount(); i++ {
		index, ok := m.FuncTypeIndex(uint32(i))
		sig, callable := sourceDirectory.function(index.Index)
		if !ok || !callable {
			return false, false, false, false, unsupported("function signature binding")
		}
		var err error
		if referenceFunctions || types.gcRootedScalar {
			_, _, err = admitDeclaredControlSignature(sig, types, true, referenceCalls, vector)
		} else if vector {
			err = swarCallSignature(sig)
		} else {
			err = integerNumericSignature(sig, true)
		}
		if err != nil {
			return false, false, false, false, err
		}
	}
	hasAnalysis := analysis.ValidFor(m)
	var classifier wasm.ModuleInstructionClassifier
	classifierReady := false
	for i, fn := range m.Code {
		for _, run := range fn.Locals.Runs {
			if run.Type.Kind() == wasm.ValRef {
				if !internalFunctionReferenceWithTypes(run.Type, referenceCalls, types) {
					return false, false, false, false, unsupported("reference local requires an admitted retained function-reference type")
				}
				hasReferenceControl = hasReferenceControl || !run.Type.Ref().Nullable() || run.Type.Ref().Heap().Kind() == wasm.HeapTypeIndex
			}
		}
		// Declaration checks still run above. Ordinary validated bodies have
		// no tail or reference instruction requiring these contextual checks.
		const needsBodyScan = wasm.ValidatedFuncNeedsDetailedAdmission | wasm.ValidatedFuncUsesReferenceTypes |
			wasm.ValidatedFuncHasCallRef | wasm.ValidatedFuncHasTailCall
		if hasAnalysis && analysis.Func(i).Flags&needsBodyScan == 0 {
			continue
		}
		if !classifierReady {
			classifier = wasm.NewModuleInstructionClassifier(m, true)
			classifierReady = true
		}
		r := wasm.ReaderFrom(fn.BodyBytes)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return false, false, false, false, err
			}
			if op == 0x02 || op == 0x03 || op == 0x04 {
				if lead, ok := r.Peek(); ok && (lead == 0x63 || lead == 0x64) {
					probe := r
					witness, err := internalExplicitBlockReferenceType(&probe, referenceCalls, types)
					if err != nil {
						return false, false, false, false, err
					}
					hasReferenceControl = hasReferenceControl || witness
				}
			}
			if op == 0x1c {
				probe := r
				count, err := probe.U32()
				if err != nil {
					return false, false, false, false, err
				}
				if count != 1 {
					return false, false, false, false, unsupported("typed select requires one value type")
				}
				if lead, ok := probe.Peek(); ok && (lead == 0x63 || lead == 0x64) {
					witness, err := internalExplicitReferenceType(&probe, referenceCalls, types)
					if err != nil {
						return false, false, false, false, err
					}
					hasReferenceControl = hasReferenceControl || witness
				}
			}
			if op == 0x14 {
				if !referenceCalls {
					return false, false, false, false, unsupported("call_ref requires retained native reference protocol")
				}
				hasReferenceCall = true
			}
			if op == 0xd0 {
				probe := r
				heap, err := probe.S33()
				if err != nil {
					return false, false, false, false, err
				}
				if heap >= 0 {
					indexed := uint32(heap)
					if !(referenceCalls || dynamicTails && !referenceFunctions) || !types.function(indexed) && !types.rootedStruct(indexed) && !types.rootedArray(indexed) {
						return false, false, false, false, unsupported("indexed ref.null requires retained typed-reference protocol and an admitted indexed type")
					}
					// A typed null still requires the persisted feature witness even
					// without a reference call, or when its body is unreachable.
					hasReferenceControl = true
				}
			}
			if op == 0xd4 || op == 0xd5 || op == 0xd6 {
				if !referenceCalls {
					return false, false, false, false, unsupported("reference control requires retained typed-reference protocol")
				}
				hasReferenceControl = true
			}
			if op == 0x15 {
				referenceTails = true
				// Public tail arguments need the same invocation-scoped owner
				// graph as ordinary call_ref. Private reference tails keep their
				// existing internal-only marker.
				hasReferenceCall = hasReferenceCall || publicReferenceBoundary || rootedScalar
			}
			indirectTails = indirectTails || op == 0x13
			hasReferenceCall = hasReferenceCall || rootedScalar && op == 0x13
			if err := classifier.SkipImmediate(&r, op); err != nil {
				return false, false, false, false, err
			}
		}
	}
	return referenceTails, indirectTails, hasReferenceCall, hasReferenceControl && len(m.Code) != 0, nil
}
