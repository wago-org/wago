// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/optimization"
)

// The binding inventory is checked against the arm64 Optimization Definitions
// during package initialization. Public sense is always "on = enabled".
var optimizationBindings = optimization.NewBindingsWithOptions("arm64", optimizationSpecs[:]...)

var optimizationSpecs = [...]optimization.OptionBindingSpec{
	{Name: "layout-padding-skip", Value: &layoutPaddingSkipEnabled, Resolved: &optLayoutPaddingSkip},
	{Name: "atomic-wait-zero-timeout", Value: &atomicZeroWaitEnabled, Resolved: &optAtomicZeroWait},
	{Name: "atomic-notify-empty", Value: &atomicNotifyEmptyEnabled, Resolved: &optAtomicNotifyEmpty},
	{Name: "memory-min-bounds", Value: &memoryMinimumBoundsEnabled, Resolved: &optMemoryMinimumBounds},
	{Name: "atomic-static-bounds", Value: &atomicStaticBoundsEnabled, Resolved: &optAtomicStaticBounds},
	{Name: "shared-memory-base", Value: &sharedMemoryBaseEnabled, Resolved: &optSharedMemoryBase},
	{Name: "atomic-lse", Value: &atomicLSEEnabled, Resolved: &optAtomicLSE},
	{Name: "bounds-facts", Value: &boundsFactsEnabled, Resolved: &optBoundsFacts},
	{Name: "simd-superopt", Value: &simdSuperoptEnabled, Resolved: &optSIMDSuperopt},
	{Name: "simd-load-extract", Value: &simdLoadExtractEnabled, Resolved: &optSIMDLoadExtract},
	{Name: "simd-store-load-address", Value: &simdStoreLoadAddressEnabled, Resolved: &optSIMDStoreLoadAddress},
	{Name: "bulk-fill-vector", Value: &bulkFillVectorEnabled, Resolved: &optBulkFillVector},
	{Name: "bulk-copy-vector", Value: &bulkCopyVectorEnabled, Resolved: &optBulkCopyVector},
	{Name: "bulk-memory-loops", Value: &bulkMemoryLoopsEnabled, Resolved: &optBulkMemoryLoops},
	{Name: "bulk-fill-copy-forward", Value: &bulkFillCopyForwardEnabled, Resolved: &optBulkFillCopyForward},
	{Name: "byte-reduce-loop", Value: &byteReduceLoopEnabled, Resolved: &optByteReduceLoop},
	{Name: "straight-line-block", Value: &straightLineBlockEnabled, Resolved: &optStraightLineBlock},
	{Name: "loop-local-params", Value: &loopLocalParamsEnabled, Resolved: &optLoopLocalParams},
	{Name: "scalar-loop-unroll", Value: &scalarLoopUnrollEnabled, Resolved: &optScalarLoopUnroll},
	{Name: "tuple-if-select", Value: &tupleIfSelectEnabled, Resolved: &optTupleIfSelect},
	{Name: "pure-integer-if-select", Value: &pureIntegerIfSelectEnabled, Resolved: &optPureIntegerIfSelect},
	{Name: "guarded-div-rem", Value: &guardedDivRemEnabled, Resolved: &optGuardedDivRem},
	{Name: "cold-tuple-loop-exit", Value: &coldTupleLoopExitEnabled, Resolved: &optColdTupleLoopExit},
	{Name: "interval-region-pins", Value: &intervalRegionPinsEnabled, Resolved: &optIntervalRegionPins},
	{Name: "interval-next-use", Value: &intervalNextUseEnabled, Resolved: &optIntervalNextUse},
	{Name: "regional-memory-read", Value: &regionalMemoryReadEnabled, Resolved: &optRegionalMemoryRead},
	{Name: "interval-call-regions", Value: &intervalCallRegionsEnabled, Resolved: &optIntervalCallRegions},
	{Name: "linear-sum-loop", Value: &linearSumLoopEnabled, Resolved: &optLinearSumLoop},
	{Name: "multi-bounds-cert", Value: &multiBoundsCertEnabled, Resolved: &optMultiBoundsCert},
	{Name: "conditional-bounds-fallthrough", Value: &conditionalBoundsEnabled, Resolved: &optConditionalBounds},
	{Name: "repeated-native-address", Value: &repeatedNativeAddressEnabled, Resolved: &optRepeatedNativeAddress},
	{Name: "repeated-store-region", Value: &repeatedStoreRegionEnabled, Resolved: &optRepeatedStoreRegion},
	{Name: "leaf-scratch-memsize", Value: &leafScratchMemSizeEnabled, Resolved: &optLeafScratchMemSize},
	{Name: "loop-trap-cell", Value: &loopTrapCellEnabled, Resolved: &optLoopTrapCell},
	{Name: "prepared-direct-entry", Value: &preparedDirectEntryEnabled, Resolved: &optPreparedDirectEntry},
	{Name: "prepared-light-entry", Value: &preparedLightEntryEnabled, Resolved: &optPreparedLightEntry},
	{Name: "prepared-bounded-entry", Value: &preparedBoundedEntryEnabled, Resolved: &optPreparedBoundedEntry},
	{Name: "native-leaf-host", Value: &nativeLeafHostEnabled, Resolved: &optNativeLeafHost},
	{Name: "direct-go-host-import", Value: &directGoImportEnabled, Resolved: &optDirectGoHostImport},
	{Name: "loop-int-const", Value: &loopIntConstEnabled, Resolved: &optLoopIntConst},
	{Name: "scoped-loop-int-const", Value: &scopedLoopConstsEnabled, Resolved: &optScopedLoopIntConst},
	{Name: "scoped-loop-float-const", Value: &scopedLoopFloatConstsEnabled, Resolved: &optScopedLoopFloatConst},
	{Name: "loop-memory-base", Value: &loopMemoryBaseEnabled, Resolved: &optLoopMemoryBase},
	{Name: "indexed-base-reuse", Value: &indexedBaseReuseEnabled, Resolved: &optIndexedBaseReuse},
	{Name: "linear-integer-tree", Value: &linearIntegerTreeEnabled, Resolved: &optLinearIntegerTree},
	{Name: "dominated-indexed-base", Value: &dominatedIndexedBaseEnabled, Resolved: &optDominatedIndexedBase},
	{Name: "dominated-indexed-key", Value: &dominatedIndexedKeyEnabled, Resolved: &optDominatedIndexedKey},
	{Name: "ordinary-shifted-immediate", Value: &ordinaryShiftedImmediateEnabled, Resolved: &optOrdinaryShiftedImm},
	{Name: "common-exit-compare", Value: &commonExitCompareEnabled, Resolved: &optCommonExitCompare},
	{Name: "taken-zero-branch", Value: &takenZeroBranchEnabled, Resolved: &optTakenZeroBranch},
	{Name: "cset-lineage", Value: &csetLineageEnabled, Resolved: &optCsetLineage},
	{Name: "guarded-boolean-xor", Value: &guardedBooleanXorEnabled, Resolved: &optGuardedBooleanXor},
	{Name: "integer-select-local-read", Value: &integerSelectLocalReadEnabled, Resolved: &optSelectLocalRead},
	{Name: "borrowed-div-rem", Value: &borrowedDivRemEnabled, Resolved: &optBorrowedDivRem},
	{Name: "bounded-signed-quotient", Value: &boundedSignedQuotientEnabled, Resolved: &optBoundedQuotient},
	{Name: "br-table-branch-vector", Value: &brTableBranchVectorEnabled, Resolved: &optBrTableBranchVector},
	{Name: "bounded-branch-index", Value: &boundedBranchIndexEnabled, Resolved: &optBoundedBranchIndex},
	{Name: "convert-read", Value: &convertReadEnabled, Resolved: &optConvertRead},
	{Name: "cold-call-local-pins", Value: &coldCallLocalPinsEnabled, Resolved: &optColdCallLocalPins},
	{Name: "magic-div", Value: &magicDivEnabled, Resolved: &optMagicDiv},
	{Name: "signed-quotient-direct", Value: &signedQuotientDirectEnabled, Resolved: &optSignedQuotientDirect},
	{Name: "shared-trap-body", Value: &sharedTrapBodyEnabled, Resolved: &optSharedTrapBody},
	{Name: "shared-adapters", Value: &sharedAdaptersEnabled, Resolved: &optSharedAdapters},
	{Name: "st-flags", Value: &stFlagsEnabled, Resolved: &optSTFlags},
	{Name: "reg-merge", Value: &regMergeEnabled, Resolved: &optRegMerge},
	{Name: "register-call-borrowed-args", Value: &borrowedRegisterArgsEnabled, Resolved: &optBorrowedRegisterArgs},
	{Name: "tee-sink", Value: &teeLocalSinkEnabled, Resolved: &optTeeSink},
	{Name: "unary-sink", Value: &unaryLocalSinkEnabled, Resolved: &optUnarySink},
	{Name: "three-op-sink", Value: &threeOperandSinkEnabled, Resolved: &optThreeOpSink},
	{Name: "olddest-rhs-sink", Value: &oldDestRHSSinkEnabled, Resolved: &optOldDestRHSSink},
	{Name: "branch-fold", Value: &branchFoldEnabled, Resolved: &optBranchFold},
	{Name: "store-load-fwd", Value: &storeLoadFwdEnabled, Resolved: &optStoreLoadFwd},
	{Name: "byte-store-pair", Value: &byteStorePairEnabled, Resolved: &optByteStorePair},
	{Name: "float-memory-borrow", Value: &floatMemoryBorrowEnabled, Resolved: &optFloatMemoryBorrow},
	{Name: "select-subtract", Value: &selectSubtractEnabled, Resolved: &optSelectSubtract},
	{Name: "affine-bounds-loop", Value: &affineBoundsLoopEnabled, Resolved: &optAffineBoundsLoop},
	{Name: "native-loop-const", Value: &nativeLoopConstEnabled, Resolved: &optNativeLoopConst},
	{Name: "arithmetic-tee-branch", Value: &arithmeticTeeBranchEnabled, Resolved: &optArithmeticTeeBranch},
	{Name: "memcopy-tail4", Value: &memcopyTail4Enabled, Resolved: &optMemcopyTail4},
	{Name: "memcopy-qpairs", Value: &memcopyQPairsEnabled, Resolved: &optMemcopyQPairs},
	{Name: "uxtw-add", Value: &uxtwAddEnabled, Resolved: &optUXTWAdd},
	{Name: "shifted-register-alu", Value: &shiftedRegisterALUEnabled, Resolved: &optShiftedRegisterALU},
	{Name: "inverted-logical", Value: &invertedLogicalEnabled, Resolved: &optInvertedLogical},
	{Name: "select-group-guard", Value: &selectGroupEnabled, Resolved: &optSelectGroupGuard},
	{Name: "dot-loop-vector", Value: &dotLoopEnabled, Resolved: &optDotLoopVector},
	{Name: "regional-condition-fusion", Value: &regionalConditionFusionEnabled, Resolved: &optRegionalConditionFusion},
	{Name: "pure-reduce-vector", Value: &pureReduceEnabled, Resolved: &optPureReduceVector},
	{Name: "wide-reuse-pins", Value: &wideReusePinsEnabled, Resolved: &optWideReusePins},
	{Name: "guarded-test-ccmp", Value: &guardedTestCCMPEnabled, Resolved: &optGuardedTestCCMP},
	{Name: "crowded-products", Value: &crowdedProductsEnabled, Resolved: &optCrowdedProducts},
	{Name: "streaming-i32-reduction", Value: &streamReduceEnabled, Resolved: &optStreamReduce},
	{Name: "single-negative-move32", Value: &singleNegativeMove32Enabled, Resolved: &optSingleNegativeMove32},
	{Name: "select-source-read", Value: &selectSourceReadEnabled, Resolved: &optSelectSourceRead},
	{Name: "select-sink-pure-guard", Value: &selectSinkPureGuardEnabled, Resolved: &optSelectSinkPureGuard},
	{Name: "fp-immediate-const", Value: &fpImmediateConstEnabled, Resolved: &optFPImmediateConst},
	{Name: "fp-literal-pool", Value: &floatLiteralPoolEnabled, Resolved: &optFPLiteralPool},
	{Name: "value-facts", Value: &valueFactsEnabled, Resolved: &optValueFacts},
	{Name: "load-pair", Value: &loadPairEnabled, Resolved: &optLoadPair},
	{Name: "merge-next-use", Value: &mergeNextUseEnabled, Resolved: &optMergeNextUse},
	{Name: "counted-loop-latch", Value: &countedLoopLatchEnabled, Resolved: &optCountedLoopLatch},
	{Name: "counted-loop-body-align", Value: &countedLoopBodyAlignEnabled, Resolved: &optCountedLoopBodyAlign},
	{Name: "callfree-loop-cold-exit", Value: &callFreeLoopColdExitEnabled, Resolved: &optCallFreeLoopColdExit},
	{Name: "weighted-scalar-merge", Value: &weightedScalarMergeEnabled, Resolved: &optWeightedScalarMerge},
	{Name: "entry-param-pairs", Value: &entryParamPairsEnabled, Resolved: &optEntryParamPairs},
	{Name: "entry-zero-pairs", Value: &entryZeroPairsEnabled, Resolved: &optEntryZeroPairs},
	{Name: "entry-arg-pins", Value: &entryArgPinsEnabled, Resolved: &optEntryArgPins},
	{Name: "x8-pin", Value: &callFreeX8PinEnabled, Resolved: &optX8Pin},
	{Name: "ext-fp-pins", Value: &extendedFPPinsEnabled, Resolved: &optExtendedFPPins},
	{Name: "leaf-scratch-pins", Value: &leafScratchPinsEnabled, Resolved: &optLeafScratchPins},
	{Name: "immutable-table", Value: &immutableLocalTableEnabled, Resolved: &optImmutableTable},
	{Name: "immutable-table-type", Value: &immutableTableTypeEnabled, Resolved: &optImmutableTableType},
	{Name: "inline-callfree", Value: &inlineCallFreeHintsEnabled, Resolved: &optInlineCallFree},
	{Name: "store-forward", Value: &linearStoreForwardEnabled, Resolved: &optStoreForward},
	{Name: "frame-elide-reghomed", Value: &frameElideRegHomed, Resolved: &optFrameElideRegHomed},
	{Name: "small-frame", Value: &smallFrameAdjustEnabled, Resolved: &optSmallFrame},
	{Name: "zero-branch", Value: &zeroBranchEnabled, Resolved: &optZeroBranch},
	{Name: "mul-add-fuse", Value: &mulAddFuseEnabled, Resolved: &optMulAddFuse},
	{Name: "entry-init-elision", Value: &entryInitElisionEnabled, Resolved: &optEntryInitElision},
	{Name: "v128-direct-results", Value: &v128DirectResultEnabled, Resolved: &optV128DirectResults},
	{Name: "v128-const-cache", Value: &v128ConstCacheEnabled, Resolved: &optV128ConstCache},
	{Name: "v128-pins", Value: &v128LocalPinsEnabled, Resolved: &optV128Pins},
	{Name: "tail-self-loop", Value: &tailSelfLoopEnabled, Resolved: &optTailSelfLoop},
	{Name: "tail-loop-inline", Value: &tailLoopInlineEnabled, Resolved: &optTailLoopInline},
	{Name: "reg-abi", Value: &regABIEnabled, Resolved: &optRegABI},
	{Name: "inline", Value: &inlineEnabled, Resolved: &optInline},
	{Name: "inline-integer-tuples", Value: &inlineIntegerTuplesEnabled, Resolved: &optInlineIntegerTuples},
	{Name: "stack-fence", Value: &noStackFence, Inverted: true, Resolved: &optStackFence},
	{Name: "stack-reg", Value: &noStackReg, Inverted: true, Resolved: &optStackReg},
}

var (
	optMemoryMinimumBounds     optimization.Option
	optAtomicNotifyEmpty       optimization.Option
	optAtomicStaticBounds      optimization.Option
	optAtomicZeroWait          optimization.Option
	optSharedMemoryBase        optimization.Option
	optAtomicLSE               optimization.Option
	optBoundsFacts             optimization.Option
	optStraightLineBlock       optimization.Option
	optLoopLocalParams         optimization.Option
	optScalarLoopUnroll        optimization.Option
	optTupleIfSelect           optimization.Option
	optPureIntegerIfSelect     optimization.Option
	optGuardedDivRem           optimization.Option
	optColdTupleLoopExit       optimization.Option
	optBulkFillVector          optimization.Option
	optSIMDStoreLoadAddress    optimization.Option
	optSIMDLoadExtract         optimization.Option
	optSIMDSuperopt            optimization.Option
	optIntervalRegionPins      optimization.Option
	optIntervalNextUse         optimization.Option
	optRegionalMemoryRead      optimization.Option
	optIntervalCallRegions     optimization.Option
	optLinearSumLoop           optimization.Option
	optMultiBoundsCert         optimization.Option
	optConditionalBounds       optimization.Option
	optRepeatedNativeAddress   optimization.Option
	optRepeatedStoreRegion     optimization.Option
	optLeafScratchMemSize      optimization.Option
	optLoopTrapCell            optimization.Option
	optPreparedDirectEntry     optimization.Option
	optPreparedLightEntry      optimization.Option
	optPreparedBoundedEntry    optimization.Option
	optNativeLeafHost          optimization.Option
	optDirectGoHostImport      optimization.Option
	optLoopIntConst            optimization.Option
	optScopedLoopIntConst      optimization.Option
	optScopedLoopFloatConst    optimization.Option
	optLoopMemoryBase          optimization.Option
	optCommonExitCompare       optimization.Option
	optTakenZeroBranch         optimization.Option
	optCsetLineage             optimization.Option
	optGuardedBooleanXor       optimization.Option
	optSelectLocalRead         optimization.Option
	optBorrowedDivRem          optimization.Option
	optBoundedQuotient         optimization.Option
	optBrTableBranchVector     optimization.Option
	optBoundedBranchIndex      optimization.Option
	optDominatedIndexedBase    optimization.Option
	optDominatedIndexedKey     optimization.Option
	optOrdinaryShiftedImm      optimization.Option
	optIndexedBaseReuse        optimization.Option
	optLinearIntegerTree       optimization.Option
	optConvertRead             optimization.Option
	optColdCallLocalPins       optimization.Option
	optMagicDiv                optimization.Option
	optSignedQuotientDirect    optimization.Option
	optSharedTrapBody          optimization.Option
	optSharedAdapters          optimization.Option
	optSTFlags                 optimization.Option
	optRegMerge                optimization.Option
	optBorrowedRegisterArgs    optimization.Option
	optTeeSink                 optimization.Option
	optUnarySink               optimization.Option
	optThreeOpSink             optimization.Option
	optOldDestRHSSink          optimization.Option
	optBranchFold              optimization.Option
	optStoreLoadFwd            optimization.Option
	optSelectSubtract          optimization.Option
	optAffineBoundsLoop        optimization.Option
	optNativeLoopConst         optimization.Option
	optArithmeticTeeBranch     optimization.Option
	optFloatMemoryBorrow       optimization.Option
	optByteStorePair           optimization.Option
	optMemcopyTail4            optimization.Option
	optMemcopyQPairs           optimization.Option
	optUXTWAdd                 optimization.Option
	optSelectGroupGuard        optimization.Option
	optDotLoopVector           optimization.Option
	optRegionalConditionFusion optimization.Option
	optPureReduceVector        optimization.Option
	optWideReusePins           optimization.Option
	optGuardedTestCCMP         optimization.Option
	optCrowdedProducts         optimization.Option
	optStreamReduce            optimization.Option
	optSingleNegativeMove32    optimization.Option
	optSelectSourceRead        optimization.Option
	optSelectSinkPureGuard     optimization.Option
	optInvertedLogical         optimization.Option
	optShiftedRegisterALU      optimization.Option
	optFPImmediateConst        optimization.Option
	optFPLiteralPool           optimization.Option
	optValueFacts              optimization.Option
	optLoadPair                optimization.Option
	optMergeNextUse            optimization.Option
	optCountedLoopLatch        optimization.Option
	optCountedLoopBodyAlign    optimization.Option
	optCallFreeLoopColdExit    optimization.Option
	optWeightedScalarMerge     optimization.Option
	optEntryParamPairs         optimization.Option
	optEntryZeroPairs          optimization.Option
	optEntryArgPins            optimization.Option
	optX8Pin                   optimization.Option
	optExtendedFPPins          optimization.Option
	optLeafScratchPins         optimization.Option
	optImmutableTable          optimization.Option
	optImmutableTableType      optimization.Option
	optInlineCallFree          optimization.Option
	optStoreForward            optimization.Option
	optFrameElideRegHomed      optimization.Option
	optSmallFrame              optimization.Option
	optZeroBranch              optimization.Option
	optMulAddFuse              optimization.Option
	optEntryInitElision        optimization.Option
	optV128DirectResults       optimization.Option
	optV128ConstCache          optimization.Option
	optV128Pins                optimization.Option
	optTailSelfLoop            optimization.Option
	optTailLoopInline          optimization.Option
	optLayoutPaddingSkip       optimization.Option
	optRegABI                  optimization.Option
	optInline                  optimization.Option
	optInlineIntegerTuples     optimization.Option
	optStackFence              optimization.Option
	optStackReg                optimization.Option
	optBulkCopyVector          optimization.Option
	optBulkMemoryLoops         optimization.Option
	optBulkFillCopyForward     optimization.Option
	optByteReduceLoop          optimization.Option
)

type KnobInfo = optimization.Info
type OptimizationSnapshot = optimization.Snapshot
type CodegenPolicy = shared.CodegenPolicy

func OptKnobs() []KnobInfo { return optimizationBindings.Infos() }

func OptKnobSnapshot() ([]KnobInfo, OptimizationSnapshot) { return optimizationBindings.Snapshot() }

func CurrentOptKnobSnapshot() OptimizationSnapshot { return optimizationBindings.CurrentSnapshot() }

func SetOptKnob(name string, on bool) bool { return optimizationBindings.Set(name, on) }

func currentCodegenPolicy() CodegenPolicy {
	selection, err := optimizationBindings.ResolveSnapshot(nil, OptimizationSnapshot{}, nil)
	if err != nil {
		panic(err)
	}
	return shared.DefaultCodegenPolicy(selection)
}
