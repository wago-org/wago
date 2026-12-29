// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/optimization"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
)

var (
	guardedDivRemEnabled           = true
	intervalCallRegionsEnabled     = true
	magicDivEnabled                = true
	signedQuotientDirectEnabled    = true
	regionalConditionFusionEnabled = true
	wideReusePinsEnabled           = true
	streamReduceEnabled            = true
	inlineEnabled                  = true
	inlineIntegerTuplesEnabled     = true
	tailLoopInlineEnabled          = true
)

func newOptimizationBindings() *optimization.Bindings {
	// Literals let the compiler store the unconditional bindings as data.
	specs := []optimization.BindingSpec{
		{Name: "layout-padding-skip", Value: &layoutPaddingSkipEnabled},
		{Name: "memory-min-bounds", Value: &memoryMinimumBoundsEnabled},
		{Name: "bounds-facts", Value: &boundsFactsEnabled},
		{Name: "straight-line-block", Value: &straightLineBlockEnabled},
		{Name: "loop-local-params", Value: &loopLocalParamsEnabled},
		{Name: "guarded-div-rem", Value: &guardedDivRemEnabled},
		{Name: "interval-region-pins", Value: &intervalRegionPinsEnabled},
		{Name: "interval-next-use", Value: &intervalNextUseEnabled},
		{Name: "regional-memory-read", Value: &regionalMemoryReadEnabled},
		{Name: "interval-call-regions", Value: &intervalCallRegionsEnabled},
		{Name: "linear-sum-loop", Value: &linearSumLoopEnabled},
		{Name: "multi-bounds-cert", Value: &multiBoundsCertEnabled},
		{Name: "conditional-bounds-fallthrough", Value: &conditionalBoundsEnabled},
		{Name: "repeated-native-address", Value: &repeatedNativeAddressEnabled},
		{Name: "repeated-store-region", Value: &repeatedStoreRegionEnabled},
		{Name: "leaf-scratch-memsize", Value: &leafScratchMemSizeEnabled},
		{Name: "loop-trap-cell", Value: &loopTrapCellEnabled},
		{Name: "prepared-direct-entry", Value: &preparedDirectEntryEnabled},
		{Name: "prepared-light-entry", Value: &preparedLightEntryEnabled},
		{Name: "prepared-bounded-entry", Value: &preparedBoundedEntryEnabled},
		{Name: "native-leaf-host", Value: &nativeLeafHostEnabled},
		{Name: "direct-go-host-import", Value: &directGoImportEnabled},
		{Name: "loop-int-const", Value: &loopIntConstEnabled},
		{Name: "scoped-loop-int-const", Value: &scopedLoopConstsEnabled},
		{Name: "scoped-loop-float-const", Value: &scopedLoopFloatConstsEnabled},
		{Name: "loop-memory-base", Value: &loopMemoryBaseEnabled},
		{Name: "indexed-base-reuse", Value: &indexedBaseReuseEnabled},
		{Name: "linear-integer-tree", Value: &linearIntegerTreeEnabled},
		{Name: "dominated-indexed-base", Value: &dominatedIndexedBaseEnabled},
		{Name: "dominated-indexed-key", Value: &dominatedIndexedKeyEnabled},
		{Name: "ordinary-shifted-immediate", Value: &ordinaryShiftedImmediateEnabled},
		{Name: "common-exit-compare", Value: &commonExitCompareEnabled},
		{Name: "taken-zero-branch", Value: &takenZeroBranchEnabled},
		{Name: "cset-lineage", Value: &csetLineageEnabled},
		{Name: "guarded-boolean-xor", Value: &guardedBooleanXorEnabled},
		{Name: "integer-select-local-read", Value: &integerSelectLocalReadEnabled},
		{Name: "borrowed-div-rem", Value: &borrowedDivRemEnabled},
		{Name: "bounded-signed-quotient", Value: &boundedSignedQuotientEnabled},
		{Name: "br-table-branch-vector", Value: &brTableBranchVectorEnabled},
		{Name: "bounded-branch-index", Value: &boundedBranchIndexEnabled},
		{Name: "convert-read", Value: &convertReadEnabled},
		{Name: "cold-call-local-pins", Value: &coldCallLocalPinsEnabled},
		{Name: "magic-div", Value: &magicDivEnabled},
		{Name: "signed-quotient-direct", Value: &signedQuotientDirectEnabled},
		{Name: "shared-trap-body", Value: &sharedTrapBodyEnabled},
		{Name: "shared-adapters", Value: &sharedAdaptersEnabled},
		{Name: "st-flags", Value: &stFlagsEnabled},
		{Name: "reg-merge", Value: &regMergeEnabled},
		{Name: "register-call-borrowed-args", Value: &borrowedRegisterArgsEnabled},
		{Name: "tee-sink", Value: &teeLocalSinkEnabled},
		{Name: "unary-sink", Value: &unaryLocalSinkEnabled},
		{Name: "three-op-sink", Value: &threeOperandSinkEnabled},
		{Name: "olddest-rhs-sink", Value: &oldDestRHSSinkEnabled},
		{Name: "branch-fold", Value: &branchFoldEnabled},
		{Name: "store-load-fwd", Value: &storeLoadFwdEnabled},
		{Name: "byte-store-pair", Value: &byteStorePairEnabled},
		{Name: "float-memory-borrow", Value: &floatMemoryBorrowEnabled},
		{Name: "select-subtract", Value: &selectSubtractEnabled},
		{Name: "arithmetic-tee-branch", Value: &arithmeticTeeBranchEnabled},
		{Name: "uxtw-add", Value: &uxtwAddEnabled},
		{Name: "shifted-register-alu", Value: &shiftedRegisterALUEnabled},
		{Name: "inverted-logical", Value: &invertedLogicalEnabled},
		{Name: "select-group-guard", Value: &selectGroupEnabled},
		{Name: "dot-loop-vector", Value: &dotLoopEnabled},
		{Name: "regional-condition-fusion", Value: &regionalConditionFusionEnabled},
		{Name: "pure-reduce-vector", Value: &pureReduceEnabled},
		{Name: "wide-reuse-pins", Value: &wideReusePinsEnabled},
		{Name: "guarded-test-ccmp", Value: &guardedTestCCMPEnabled},
		{Name: "crowded-products", Value: &crowdedProductsEnabled},
		{Name: "streaming-i32-reduction", Value: &streamReduceEnabled},
		{Name: "single-negative-move32", Value: &singleNegativeMove32Enabled},
		{Name: "select-source-read", Value: &selectSourceReadEnabled},
		{Name: "select-sink-pure-guard", Value: &selectSinkPureGuardEnabled},
		{Name: "fp-immediate-const", Value: &fpImmediateConstEnabled},
		{Name: "fp-literal-pool", Value: &floatLiteralPoolEnabled},
		{Name: "value-facts", Value: &valueFactsEnabled},
		{Name: "load-pair", Value: &loadPairEnabled},
		{Name: "merge-next-use", Value: &mergeNextUseEnabled},
		{Name: "counted-loop-latch", Value: &countedLoopLatchEnabled},
		{Name: "counted-loop-body-align", Value: &countedLoopBodyAlignEnabled},
		{Name: "callfree-loop-cold-exit", Value: &callFreeLoopColdExitEnabled},
		{Name: "weighted-scalar-merge", Value: &weightedScalarMergeEnabled},
		{Name: "entry-param-pairs", Value: &entryParamPairsEnabled},
		{Name: "entry-zero-pairs", Value: &entryZeroPairsEnabled},
		{Name: "entry-arg-pins", Value: &entryArgPinsEnabled},
		{Name: "x8-pin", Value: &callFreeX8PinEnabled},
		{Name: "ext-fp-pins", Value: &extendedFPPinsEnabled},
		{Name: "leaf-scratch-pins", Value: &leafScratchPinsEnabled},
		{Name: "immutable-table", Value: &immutableLocalTableEnabled},
		{Name: "immutable-table-type", Value: &immutableTableTypeEnabled},
		{Name: "inline-callfree", Value: &inlineCallFreeHintsEnabled},
		{Name: "store-forward", Value: &linearStoreForwardEnabled},
		{Name: "frame-elide-reghomed", Value: &frameElideRegHomed},
		{Name: "small-frame", Value: &smallFrameAdjustEnabled},
		{Name: "zero-branch", Value: &zeroBranchEnabled},
		{Name: "mul-add-fuse", Value: &mulAddFuseEnabled},
		{Name: "entry-init-elision", Value: &entryInitElisionEnabled},
		{Name: "reg-abi", Value: &regABIEnabled},
		{Name: "inline", Value: &inlineEnabled},
		{Name: "inline-integer-tuples", Value: &inlineIntegerTuplesEnabled},
		{Name: "stack-fence", Value: &noStackFence, Inverted: true},
		{Name: "stack-reg", Value: &noStackReg, Inverted: true},
	}
	if buildfeatures.SIMD != 0 {
		v128ConstCacheEnabled = os.Getenv("WAGO_ARM64_NO_V128_CONST_CACHE") != "1"
		simdSuperoptEnabled = os.Getenv("WAGO_NO_SIMD_SUPEROPT") != "1"
		v128DirectResultEnabled = os.Getenv("WAGO_ARM64_NO_V128_DIRECT_RESULTS") != "1"
		v128LocalPinsEnabled = os.Getenv("WAGO_ARM64_NO_V128_PINS") != "1"
		specs = append(specs,
			optimization.BindOption("v128-const-cache", &v128ConstCacheEnabled, &optV128ConstCache),
			optimization.BindOption("simd-superopt", &simdSuperoptEnabled, &optSIMDSuperopt),
			optimization.BindOption("simd-load-extract", &simdLoadExtractEnabled, &optSIMDLoadExtract),
			optimization.BindOption("simd-store-load-address", &simdStoreLoadAddressEnabled, &optSIMDStoreLoadAddress),
			optimization.BindOption("v128-direct-results", &v128DirectResultEnabled, &optV128DirectResults),
			optimization.BindOption("v128-pins", &v128LocalPinsEnabled, &optV128Pins),
		)
	}
	if buildfeatures.Threads != 0 {
		specs = append(specs,
			optimization.BindOption("atomic-wait-zero-timeout", &atomicZeroWaitEnabled, &optAtomicZeroWait),
			optimization.BindOption("atomic-notify-empty", &atomicNotifyEmptyEnabled, &optAtomicNotifyEmpty),
			optimization.BindOption("atomic-static-bounds", &atomicStaticBoundsEnabled, &optAtomicStaticBounds),
			optimization.BindOption("shared-memory-base", &sharedMemoryBaseEnabled, &optSharedMemoryBase),
			optimization.BindOption("atomic-lse", &atomicLSEEnabled, &optAtomicLSE),
		)
	}
	if buildfeatures.BulkMemoryOperations != 0 {
		memcopyTail4Enabled = os.Getenv("WAGO_ARM64_NO_MEMCOPY_TAIL4") != "1"
		memcopyQPairsEnabled = os.Getenv("WAGO_ARM64_NO_MEMCOPY_QPAIRS") != "1"
		specs = append(specs,
			optimization.BindOption("bulk-fill-vector", &bulkFillVectorEnabled, &optBulkFillVector),
			optimization.BindOption("bulk-copy-vector", &bulkCopyVectorEnabled, &optBulkCopyVector),
			optimization.BindOption("bulk-memory-loops", &bulkMemoryLoopsEnabled, &optBulkMemoryLoops),
			optimization.BindOption("bulk-fill-copy-forward", &bulkFillCopyForwardEnabled, &optBulkFillCopyForward),
			optimization.BindOption("memcopy-tail4", &memcopyTail4Enabled, &optMemcopyTail4),
			optimization.BindOption("memcopy-qpairs", &memcopyQPairsEnabled, &optMemcopyQPairs),
		)
	}
	if buildfeatures.TailCall != 0 {
		specs = append(specs,
			optimization.BindOption("tail-self-loop", &tailSelfLoopEnabled, &optTailSelfLoop),
			optimization.BindOption("tail-loop-inline", &tailLoopInlineEnabled, &optTailLoopInline),
		)
	}
	return optimization.NewBindings("arm64", specs...)
}

func OptKnobSnapshot() ([]KnobInfo, OptimizationSnapshot) {
	b := ensureOptimizationBindings()
	if b == nil {
		return nil, OptimizationSnapshot{}
	}
	return b.Snapshot()
}

func CurrentOptKnobSnapshot() OptimizationSnapshot {
	b := ensureOptimizationBindings()
	if b == nil {
		return OptimizationSnapshot{}
	}
	return b.CurrentSnapshot()
}

// The binding inventory is checked against the arm64 Optimization Definitions
// on first use so startup does not fault in the optimization catalog.
var (
	optimizationBindingsOnce sync.Once
	optimizationBindings     *optimization.Bindings
	optBindingsInitialized   atomic.Bool
	hasWagoEnv               = detectWagoEnv()
	// Retired L1 loop-superoptimizer catalog knobs retained as no-ops for API compatibility.
	dotLoopEnabled    = true
	pureReduceEnabled = true
)

func detectWagoEnv() bool {
	for _, kv := range syscall.Environ() {
		if len(kv) >= 5 && kv[0] == 'W' && kv[1] == 'A' && kv[2] == 'G' && kv[3] == 'O' && kv[4] == '_' {
			return true
		}
	}
	return false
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
	optGuardedDivRem           optimization.Option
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

func initOptimizationBindings() {
	optBindingsInitialized.Store(true)
	b := newOptimizationBindings()
	optimizationBindings = b
	optMemoryMinimumBounds = b.Option("memory-min-bounds")
	optBoundsFacts = b.Option("bounds-facts")
	optStraightLineBlock = b.Option("straight-line-block")
	optLoopLocalParams = b.Option("loop-local-params")
	optGuardedDivRem = b.Option("guarded-div-rem")
	optIntervalRegionPins = b.Option("interval-region-pins")
	optIntervalNextUse = b.Option("interval-next-use")
	optRegionalMemoryRead = b.Option("regional-memory-read")
	optIntervalCallRegions = b.Option("interval-call-regions")
	optLinearSumLoop = b.Option("linear-sum-loop")
	optMultiBoundsCert = b.Option("multi-bounds-cert")
	optConditionalBounds = b.Option("conditional-bounds-fallthrough")
	optRepeatedNativeAddress = b.Option("repeated-native-address")
	optRepeatedStoreRegion = b.Option("repeated-store-region")
	optLeafScratchMemSize = b.Option("leaf-scratch-memsize")
	optLoopTrapCell = b.Option("loop-trap-cell")
	optPreparedDirectEntry = b.Option("prepared-direct-entry")
	optPreparedLightEntry = b.Option("prepared-light-entry")
	optPreparedBoundedEntry = b.Option("prepared-bounded-entry")
	optNativeLeafHost = b.Option("native-leaf-host")
	optDirectGoHostImport = b.Option("direct-go-host-import")
	optLoopIntConst = b.Option("loop-int-const")
	optScopedLoopIntConst = b.Option("scoped-loop-int-const")
	optScopedLoopFloatConst = b.Option("scoped-loop-float-const")
	optLoopMemoryBase = b.Option("loop-memory-base")
	optCommonExitCompare = b.Option("common-exit-compare")
	optTakenZeroBranch = b.Option("taken-zero-branch")
	optCsetLineage = b.Option("cset-lineage")
	optGuardedBooleanXor = b.Option("guarded-boolean-xor")
	optSelectLocalRead = b.Option("integer-select-local-read")
	optBorrowedDivRem = b.Option("borrowed-div-rem")
	optBoundedQuotient = b.Option("bounded-signed-quotient")
	optBrTableBranchVector = b.Option("br-table-branch-vector")
	optBoundedBranchIndex = b.Option("bounded-branch-index")
	optDominatedIndexedBase = b.Option("dominated-indexed-base")
	optDominatedIndexedKey = b.Option("dominated-indexed-key")
	optOrdinaryShiftedImm = b.Option("ordinary-shifted-immediate")
	optIndexedBaseReuse = b.Option("indexed-base-reuse")
	optLinearIntegerTree = b.Option("linear-integer-tree")
	optConvertRead = b.Option("convert-read")
	optColdCallLocalPins = b.Option("cold-call-local-pins")
	optMagicDiv = b.Option("magic-div")
	optSignedQuotientDirect = b.Option("signed-quotient-direct")
	optSharedTrapBody = b.Option("shared-trap-body")
	optSharedAdapters = b.Option("shared-adapters")
	optSTFlags = b.Option("st-flags")
	optRegMerge = b.Option("reg-merge")
	optBorrowedRegisterArgs = b.Option("register-call-borrowed-args")
	optTeeSink = b.Option("tee-sink")
	optUnarySink = b.Option("unary-sink")
	optThreeOpSink = b.Option("three-op-sink")
	optOldDestRHSSink = b.Option("olddest-rhs-sink")
	optBranchFold = b.Option("branch-fold")
	optStoreLoadFwd = b.Option("store-load-fwd")
	optSelectSubtract = b.Option("select-subtract")
	optArithmeticTeeBranch = b.Option("arithmetic-tee-branch")
	optFloatMemoryBorrow = b.Option("float-memory-borrow")
	optByteStorePair = b.Option("byte-store-pair")
	optUXTWAdd = b.Option("uxtw-add")
	optSelectGroupGuard = b.Option("select-group-guard")
	optDotLoopVector = b.Option("dot-loop-vector")
	optRegionalConditionFusion = b.Option("regional-condition-fusion")
	optPureReduceVector = b.Option("pure-reduce-vector")
	optWideReusePins = b.Option("wide-reuse-pins")
	optGuardedTestCCMP = b.Option("guarded-test-ccmp")
	optCrowdedProducts = b.Option("crowded-products")
	optStreamReduce = b.Option("streaming-i32-reduction")
	optSingleNegativeMove32 = b.Option("single-negative-move32")
	optSelectSourceRead = b.Option("select-source-read")
	optSelectSinkPureGuard = b.Option("select-sink-pure-guard")
	optInvertedLogical = b.Option("inverted-logical")
	optShiftedRegisterALU = b.Option("shifted-register-alu")
	optFPImmediateConst = b.Option("fp-immediate-const")
	optFPLiteralPool = b.Option("fp-literal-pool")
	optValueFacts = b.Option("value-facts")
	optLoadPair = b.Option("load-pair")
	optMergeNextUse = b.Option("merge-next-use")
	optCountedLoopLatch = b.Option("counted-loop-latch")
	optCountedLoopBodyAlign = b.Option("counted-loop-body-align")
	optCallFreeLoopColdExit = b.Option("callfree-loop-cold-exit")
	optWeightedScalarMerge = b.Option("weighted-scalar-merge")
	optEntryParamPairs = b.Option("entry-param-pairs")
	optEntryZeroPairs = b.Option("entry-zero-pairs")
	optEntryArgPins = b.Option("entry-arg-pins")
	optX8Pin = b.Option("x8-pin")
	optExtendedFPPins = b.Option("ext-fp-pins")
	optLeafScratchPins = b.Option("leaf-scratch-pins")
	optImmutableTable = b.Option("immutable-table")
	optImmutableTableType = b.Option("immutable-table-type")
	optInlineCallFree = b.Option("inline-callfree")
	optStoreForward = b.Option("store-forward")
	optFrameElideRegHomed = b.Option("frame-elide-reghomed")
	optSmallFrame = b.Option("small-frame")
	optZeroBranch = b.Option("zero-branch")
	optMulAddFuse = b.Option("mul-add-fuse")
	optEntryInitElision = b.Option("entry-init-elision")
	optLayoutPaddingSkip = b.Option("layout-padding-skip")
	optRegABI = b.Option("reg-abi")
	optInline = b.Option("inline")
	optInlineIntegerTuples = b.Option("inline-integer-tuples")
	optStackFence = b.Option("stack-fence")
	optStackReg = b.Option("stack-reg")
}

type KnobInfo = optimization.Info
type OptimizationSnapshot = optimization.Snapshot
type CodegenPolicy = shared.CodegenPolicy

func OptKnobs() []KnobInfo {
	b := ensureOptimizationBindings()
	if b == nil {
		return nil
	}
	return b.Infos()
}

func SetOptKnob(name string, on bool) bool {
	b := ensureOptimizationBindings()
	if b == nil {
		return false
	}
	return b.Set(name, on)
}

func currentCodegenPolicy() CodegenPolicy {
	b := ensureOptimizationBindings()
	if b == nil {
		return shared.DefaultCodegenPolicy(optimization.AllEnabledSelection())
	}
	selection, err := b.ResolveSnapshot(nil, OptimizationSnapshot{}, nil)
	if err != nil {
		panic(err)
	}
	return shared.DefaultCodegenPolicy(selection)
}
