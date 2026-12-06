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
var optimizationBindings = newOptimizationBindings()

var (
	optMemoryMinimumBounds     = optimizationBindings.Option("memory-min-bounds")
	optAtomicNotifyEmpty       optimization.Option
	optAtomicStaticBounds      optimization.Option
	optAtomicZeroWait          optimization.Option
	optSharedMemoryBase        optimization.Option
	optAtomicLSE               optimization.Option
	optBoundsFacts             = optimizationBindings.Option("bounds-facts")
	optStraightLineBlock       = optimizationBindings.Option("straight-line-block")
	optLoopLocalParams         = optimizationBindings.Option("loop-local-params")
	optScalarLoopUnroll        = optimizationBindings.Option("scalar-loop-unroll")
	optTupleIfSelect           = optimizationBindings.Option("tuple-if-select")
	optPureIntegerIfSelect     = optimizationBindings.Option("pure-integer-if-select")
	optGuardedDivRem           = optimizationBindings.Option("guarded-div-rem")
	optColdTupleLoopExit       = optimizationBindings.Option("cold-tuple-loop-exit")
	optBulkFillVector          optimization.Option
	optSIMDStoreLoadAddress    optimization.Option
	optSIMDLoadExtract         optimization.Option
	optSIMDSuperopt            optimization.Option
	optIntervalRegionPins      = optimizationBindings.Option("interval-region-pins")
	optIntervalNextUse         = optimizationBindings.Option("interval-next-use")
	optRegionalMemoryRead      = optimizationBindings.Option("regional-memory-read")
	optIntervalCallRegions     = optimizationBindings.Option("interval-call-regions")
	optLinearSumLoop           = optimizationBindings.Option("linear-sum-loop")
	optMultiBoundsCert         = optimizationBindings.Option("multi-bounds-cert")
	optConditionalBounds       = optimizationBindings.Option("conditional-bounds-fallthrough")
	optRepeatedNativeAddress   = optimizationBindings.Option("repeated-native-address")
	optRepeatedStoreRegion     = optimizationBindings.Option("repeated-store-region")
	optLeafScratchMemSize      = optimizationBindings.Option("leaf-scratch-memsize")
	optLoopTrapCell            = optimizationBindings.Option("loop-trap-cell")
	optPreparedDirectEntry     = optimizationBindings.Option("prepared-direct-entry")
	optPreparedLightEntry      = optimizationBindings.Option("prepared-light-entry")
	optPreparedBoundedEntry    = optimizationBindings.Option("prepared-bounded-entry")
	optNativeLeafHost          = optimizationBindings.Option("native-leaf-host")
	optDirectGoHostImport      = optimizationBindings.Option("direct-go-host-import")
	optLoopIntConst            = optimizationBindings.Option("loop-int-const")
	optScopedLoopIntConst      = optimizationBindings.Option("scoped-loop-int-const")
	optScopedLoopFloatConst    = optimizationBindings.Option("scoped-loop-float-const")
	optLoopMemoryBase          = optimizationBindings.Option("loop-memory-base")
	optCommonExitCompare       = optimizationBindings.Option("common-exit-compare")
	optTakenZeroBranch         = optimizationBindings.Option("taken-zero-branch")
	optCsetLineage             = optimizationBindings.Option("cset-lineage")
	optGuardedBooleanXor       = optimizationBindings.Option("guarded-boolean-xor")
	optSelectLocalRead         = optimizationBindings.Option("integer-select-local-read")
	optBorrowedDivRem          = optimizationBindings.Option("borrowed-div-rem")
	optBoundedQuotient         = optimizationBindings.Option("bounded-signed-quotient")
	optBrTableBranchVector     = optimizationBindings.Option("br-table-branch-vector")
	optBoundedBranchIndex      = optimizationBindings.Option("bounded-branch-index")
	optDominatedIndexedBase    = optimizationBindings.Option("dominated-indexed-base")
	optDominatedIndexedKey     = optimizationBindings.Option("dominated-indexed-key")
	optOrdinaryShiftedImm      = optimizationBindings.Option("ordinary-shifted-immediate")
	optIndexedBaseReuse        = optimizationBindings.Option("indexed-base-reuse")
	optLinearIntegerTree       = optimizationBindings.Option("linear-integer-tree")
	optConvertRead             = optimizationBindings.Option("convert-read")
	optColdCallLocalPins       = optimizationBindings.Option("cold-call-local-pins")
	optMagicDiv                = optimizationBindings.Option("magic-div")
	optSignedQuotientDirect    = optimizationBindings.Option("signed-quotient-direct")
	optSharedTrapBody          = optimizationBindings.Option("shared-trap-body")
	optSharedAdapters          = optimizationBindings.Option("shared-adapters")
	optSTFlags                 = optimizationBindings.Option("st-flags")
	optRegMerge                = optimizationBindings.Option("reg-merge")
	optBorrowedRegisterArgs    = optimizationBindings.Option("register-call-borrowed-args")
	optTeeSink                 = optimizationBindings.Option("tee-sink")
	optUnarySink               = optimizationBindings.Option("unary-sink")
	optThreeOpSink             = optimizationBindings.Option("three-op-sink")
	optOldDestRHSSink          = optimizationBindings.Option("olddest-rhs-sink")
	optBranchFold              = optimizationBindings.Option("branch-fold")
	optStoreLoadFwd            = optimizationBindings.Option("store-load-fwd")
	optSelectSubtract          = optimizationBindings.Option("select-subtract")
	optAffineBoundsLoop        = optimizationBindings.Option("affine-bounds-loop")
	optNativeLoopConst         = optimizationBindings.Option("native-loop-const")
	optArithmeticTeeBranch     = optimizationBindings.Option("arithmetic-tee-branch")
	optFloatMemoryBorrow       = optimizationBindings.Option("float-memory-borrow")
	optByteStorePair           = optimizationBindings.Option("byte-store-pair")
	optMemcopyTail4            optimization.Option
	optMemcopyQPairs           optimization.Option
	optUXTWAdd                 = optimizationBindings.Option("uxtw-add")
	optSelectGroupGuard        = optimizationBindings.Option("select-group-guard")
	optDotLoopVector           = optimizationBindings.Option("dot-loop-vector")
	optRegionalConditionFusion = optimizationBindings.Option("regional-condition-fusion")
	optPureReduceVector        = optimizationBindings.Option("pure-reduce-vector")
	optWideReusePins           = optimizationBindings.Option("wide-reuse-pins")
	optGuardedTestCCMP         = optimizationBindings.Option("guarded-test-ccmp")
	optCrowdedProducts         = optimizationBindings.Option("crowded-products")
	optStreamReduce            = optimizationBindings.Option("streaming-i32-reduction")
	optSingleNegativeMove32    = optimizationBindings.Option("single-negative-move32")
	optSelectSourceRead        = optimizationBindings.Option("select-source-read")
	optSelectSinkPureGuard     = optimizationBindings.Option("select-sink-pure-guard")
	optInvertedLogical         = optimizationBindings.Option("inverted-logical")
	optShiftedRegisterALU      = optimizationBindings.Option("shifted-register-alu")
	optFPImmediateConst        = optimizationBindings.Option("fp-immediate-const")
	optFPLiteralPool           = optimizationBindings.Option("fp-literal-pool")
	optValueFacts              = optimizationBindings.Option("value-facts")
	optLoadPair                = optimizationBindings.Option("load-pair")
	optMergeNextUse            = optimizationBindings.Option("merge-next-use")
	optCountedLoopLatch        = optimizationBindings.Option("counted-loop-latch")
	optCountedLoopBodyAlign    = optimizationBindings.Option("counted-loop-body-align")
	optCallFreeLoopColdExit    = optimizationBindings.Option("callfree-loop-cold-exit")
	optWeightedScalarMerge     = optimizationBindings.Option("weighted-scalar-merge")
	optEntryParamPairs         = optimizationBindings.Option("entry-param-pairs")
	optEntryZeroPairs          = optimizationBindings.Option("entry-zero-pairs")
	optEntryArgPins            = optimizationBindings.Option("entry-arg-pins")
	optX8Pin                   = optimizationBindings.Option("x8-pin")
	optExtendedFPPins          = optimizationBindings.Option("ext-fp-pins")
	optLeafScratchPins         = optimizationBindings.Option("leaf-scratch-pins")
	optImmutableTable          = optimizationBindings.Option("immutable-table")
	optImmutableTableType      = optimizationBindings.Option("immutable-table-type")
	optInlineCallFree          = optimizationBindings.Option("inline-callfree")
	optStoreForward            = optimizationBindings.Option("store-forward")
	optFrameElideRegHomed      = optimizationBindings.Option("frame-elide-reghomed")
	optSmallFrame              = optimizationBindings.Option("small-frame")
	optZeroBranch              = optimizationBindings.Option("zero-branch")
	optMulAddFuse              = optimizationBindings.Option("mul-add-fuse")
	optEntryInitElision        = optimizationBindings.Option("entry-init-elision")
	optV128DirectResults       optimization.Option
	optV128ConstCache          optimization.Option
	optV128Pins                optimization.Option
	optTailSelfLoop            optimization.Option
	optTailLoopInline          optimization.Option
	optLayoutPaddingSkip       = optimizationBindings.Option("layout-padding-skip")
	optRegABI                  = optimizationBindings.Option("reg-abi")
	optInline                  = optimizationBindings.Option("inline")
	optInlineIntegerTuples     = optimizationBindings.Option("inline-integer-tuples")
	optStackFence              = optimizationBindings.Option("stack-fence")
	optStackReg                = optimizationBindings.Option("stack-reg")
	optBulkCopyVector          optimization.Option
	optBulkMemoryLoops         optimization.Option
	optBulkFillCopyForward     optimization.Option
	optByteReduceLoop          = optimizationBindings.Option("byte-reduce-loop")
)

type KnobInfo = optimization.Info
type OptimizationSnapshot = optimization.Snapshot
type CodegenPolicy = shared.CodegenPolicy

func OptKnobs() []KnobInfo { return optimizationBindings.Infos() }

func SetOptKnob(name string, on bool) bool { return optimizationBindings.Set(name, on) }

func currentCodegenPolicy() CodegenPolicy {
	selection, err := optimizationBindings.ResolveSnapshot(nil, OptimizationSnapshot{}, nil)
	if err != nil {
		panic(err)
	}
	return shared.DefaultCodegenPolicy(selection)
}
