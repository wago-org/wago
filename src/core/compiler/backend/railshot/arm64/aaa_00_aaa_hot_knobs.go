// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/optimization"
)

func newOptimizationBindings() *optimization.Bindings {
	// Literals let the compiler store the unconditional bindings as data.
	specs := []optimization.BindingSpec{
		{Name: "layout-padding-skip", Value: &layoutPaddingSkipEnabled},
		{Name: "memory-min-bounds", Value: &memoryMinimumBoundsEnabled},
		{Name: "bounds-facts", Value: &boundsFactsEnabled},
		{Name: "byte-reduce-loop", Value: &byteReduceLoopEnabled},
		{Name: "straight-line-block", Value: &straightLineBlockEnabled},
		{Name: "loop-local-params", Value: &loopLocalParamsEnabled},
		{Name: "scalar-loop-unroll", Value: &scalarLoopUnrollEnabled},
		{Name: "tuple-if-select", Value: &tupleIfSelectEnabled},
		{Name: "pure-integer-if-select", Value: &pureIntegerIfSelectEnabled},
		{Name: "guarded-div-rem", Value: &guardedDivRemEnabled},
		{Name: "cold-tuple-loop-exit", Value: &coldTupleLoopExitEnabled},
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
		{Name: "affine-bounds-loop", Value: &affineBoundsLoopEnabled},
		{Name: "native-loop-const", Value: &nativeLoopConstEnabled},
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
	return ensureOptimizationBindings().Snapshot()
}

func CurrentOptKnobSnapshot() OptimizationSnapshot {
	return ensureOptimizationBindings().CurrentSnapshot()
}
