// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/optimization"
)

// The binding inventory is checked against the arm64 Optimization Definitions
// on first use so startup does not fault in the optimization catalog.
var (
	optimizationBindingsOnce sync.Once
	optimizationBindings     *optimization.Bindings
	optBindingsInitialized   atomic.Bool
	hasWagoEnv               = detectWagoEnv()
	// Retired L1 loop-superoptimizer catalog knobs retained as no-ops for API compatibility.
	byteReduceLoopEnabled = true
	dotLoopEnabled        = true
	pureReduceEnabled     = true
)

func detectWagoEnv() bool {
	for _, kv := range syscall.Environ() {
		if len(kv) >= 5 && kv[0] == 'W' && kv[1] == 'A' && kv[2] == 'G' && kv[3] == 'O' && kv[4] == '_' {
			return true
		}
	}
	return false
}

func ensureOptimizationBindings() *optimization.Bindings {
	optimizationBindingsOnce.Do(initOptimizationBindings)
	return optimizationBindings
}

func resolveSelection(opts CompileOptions) (optimization.Selection, error) {
	if opts.Selection == optimization.AllEnabledSelection() || (!opts.Selection.Valid() && len(opts.Optimizations) == 0 &&
		opts.OptimizationSnapshot == (OptimizationSnapshot{}) &&
		len(opts.OptimizationDeltas) == 0 &&
		!optBindingsInitialized.Load() && !hasWagoEnv) {
		return optimization.AllEnabledSelection(), nil
	}
	bindings := ensureOptimizationBindings()
	if bindings.Owns(opts.Selection) {
		return opts.Selection, nil
	}
	return bindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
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

func initOptimizationBindings() {
	optBindingsInitialized.Store(true)
	b := newOptimizationBindings()
	optimizationBindings = b
	optMemoryMinimumBounds = b.Option("memory-min-bounds")
	optBoundsFacts = b.Option("bounds-facts")
	optStraightLineBlock = b.Option("straight-line-block")
	optLoopLocalParams = b.Option("loop-local-params")
	optScalarLoopUnroll = b.Option("scalar-loop-unroll")
	optTupleIfSelect = b.Option("tuple-if-select")
	optPureIntegerIfSelect = b.Option("pure-integer-if-select")
	optGuardedDivRem = b.Option("guarded-div-rem")
	optColdTupleLoopExit = b.Option("cold-tuple-loop-exit")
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
	optAffineBoundsLoop = b.Option("affine-bounds-loop")
	optNativeLoopConst = b.Option("native-loop-const")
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
	optByteReduceLoop = b.Option("byte-reduce-loop")
}

type KnobInfo = optimization.Info
type OptimizationSnapshot = optimization.Snapshot
type CodegenPolicy = shared.CodegenPolicy

func OptKnobs() []KnobInfo { return ensureOptimizationBindings().Infos() }

func SetOptKnob(name string, on bool) bool { return ensureOptimizationBindings().Set(name, on) }

func currentCodegenPolicy() CodegenPolicy {
	selection, err := ensureOptimizationBindings().ResolveSnapshot(nil, OptimizationSnapshot{}, nil)
	if err != nil {
		panic(err)
	}
	return shared.DefaultCodegenPolicy(selection)
}
