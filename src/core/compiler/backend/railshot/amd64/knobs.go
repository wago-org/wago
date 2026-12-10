// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/optimization"
)

// The binding inventory is checked against the amd64 Optimization Definitions
// on first use so startup does not fault in the optimization catalog.
var (
	optimizationBindingsOnce sync.Once
	optimizationBindings     *optimization.Bindings
	optBindingsInitialized   atomic.Bool
	hasWagoEnv               = detectWagoEnv()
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
	if len(opts.Optimizations) == 0 &&
		opts.OptimizationSnapshot == (OptimizationSnapshot{}) &&
		len(opts.OptimizationDeltas) == 0 &&
		!optBindingsInitialized.Load() && !hasWagoEnv {
		return optimization.AllEnabledSelection(), nil
	}
	bindings := ensureOptimizationBindings()
	return bindings.ResolveSnapshot(opts.Optimizations, opts.OptimizationSnapshot, opts.OptimizationDeltas)
}

func newOptimizationBindings() *optimization.Bindings {
	// Literals let the compiler store the unconditional bindings as data.
	specs := []optimization.BindingSpec{
		{Name: "memory-min-bounds", Value: &memoryMinimumBoundsEnabled},
		{Name: "bounds-facts", Value: &boundsFactsEnabled},
		{Name: "byte-reduce-loop", Value: &byteReduceLoopEnabled},
		{Name: "straight-line-block", Value: &straightLineBlockEnabled},
		{Name: "prepared-direct-entry", Value: &preparedDirectEntryEnabled},
		{Name: "prepared-bounded-entry", Value: &preparedBoundedEntryEnabled},
		{Name: "direct-go-host-import", Value: &directGoImportEnabled},
		{Name: "native-leaf-host", Value: &nativeLeafHostEnabled},
		{Name: "wide-loop-int-const", Value: &wideLoopIntConstEnabled},
		{Name: "compact-loop-align32", Value: &compactLoopAlign32Enabled},
		{Name: "counted-loop-latch", Value: &countedLoopLatchEnabled},
		{Name: "scalar-loop-unroll", Value: &scalarLoopUnrollEnabled},
		{Name: "loop-local-params", Value: &loopLocalParamsEnabled},
		{Name: "tuple-if-select", Value: &tupleIfSelectEnabled},
		{Name: "pure-integer-if-select", Value: &pureIntegerIfSelectEnabled},
		{Name: "linear-integer-tree", Value: &linearIntegerTreeEnabled},
		{Name: "linear-sum-loop", Value: &linearSumLoopEnabled},
		{Name: "callfree-loop-cold-exit", Value: &callFreeLoopColdExitEnabled},
		{Name: "callfree-loop-reg-state", Value: &callFreeLoopRegStateEnabled},
		{Name: "interval-region-pins", Value: &intervalRegionPinsEnabled},
		{Name: "interval-control", Value: &intervalControlEnabled},
		{Name: "interval-next-use", Value: &intervalNextUseEnabled},
		{Name: "interval-scratch-lease", Value: &intervalScratchLeaseEnabled},
		{Name: "interval-r8-lease", Value: &intervalR8LeaseEnabled},
		{Name: "interval-i64-weight", Value: &intervalI64WeightEnabled},
		{Name: "memsize-regional-lease", Value: &memSizeRegionalLeaseEnabled},
		{Name: "module-global-regional-lease", Value: &moduleGlobalRegionalLeaseEnabled},
		{Name: "magic-div", Value: &magicDivEnabled},
		{Name: "borrowed-div-rem", Value: &borrowedDivRemEnabled},
		{Name: "shared-trap-body", Value: &sharedTrapBodyEnabled},
		{Name: "shared-adapters", Value: &sharedAdaptersEnabled},
		{Name: "st-flags", Value: &stFlagsEnabled},
		{Name: "store8-flags", Value: &store8FlagsEnabled},
		{Name: "reg-merge", Value: &regMergeEnabled},
		{Name: "tee-sink", Value: &teeLocalSinkEnabled},
		{Name: "unary-sink", Value: &unaryLocalSinkEnabled},
		{Name: "branch-fold", Value: &branchFoldEnabled},
		{Name: "entry-arg-pins", Value: &entryArgPinsEnabled},
		{Name: "ext-fp-pins", Value: &extendedFPPinsEnabled},
		{Name: "tree-order", Value: &treeOrderEnabled},
		{Name: "assoc-tree", Value: &associativeTreeEnabled},
		{Name: "bmi2-rorx", Value: &bmi2RorxEnabled},
		{Name: "vex-float-mem", Value: &vexFloatMemEnabled},
		{Name: "float-frame-mem", Value: &floatFrameMemEnabled},
		{Name: "float-store-borrow", Value: &floatStoreBorrowEnabled},
		{Name: "memory-compare-immediate", Value: &memoryCompareEnabled},
		{Name: "wide-local-pins", Value: &wideLocalPinsEnabled},
		{Name: "direct-int-branch-merge", Value: &directIntBranchMergeEnabled},
		{Name: "multi-bounds-cert", Value: &multiBoundsCertEnabled},
		{Name: "addr-zext-elim", Value: &memory32AddrZExtElimEnabled},
		{Name: "canonical-i32", Value: &canonicalI32CarriersEnabled},
		{Name: "value-facts", Value: &valueFactsEnabled},
		{Name: "immutable-table", Value: &immutableLocalTableEnabled},
		{Name: "immutable-table-type", Value: &immutableTableTypeEnabled},
		{Name: "inline-callfree", Value: &inlineCallFreeHintsEnabled},
		{Name: "store-forward", Value: &linearStoreForwardEnabled},
		{Name: "frame-elide", Value: &smallFrameElideEnabled},
		{Name: "compact-i32-frame", Value: &compactI32FrameEnabled},
		{Name: "local-slot-order", Value: &localSlotOrderEnabled},
		{Name: "commute-self-update", Value: &commuteSelfUpdateEnabled},
		{Name: "commute-fixed-self-update", Value: &commuteFixedSelfUpdateEnabled},
		{Name: "i64-mask32", Value: &i64Mask32Enabled},
		{Name: "accumulator-immediate", Value: &accumulatorImmediateEnabled},
		{Name: "v128-const-cache", Value: &v128ConstCacheEnabled},
		{Name: "reg-abi", Value: &regABIEnabled},
		{Name: "inline", Value: &inlineEnabled},
		{Name: "stack-fence", Value: &noStackFence, Inverted: true},
		{Name: "stack-reg", Value: &noStackReg, Inverted: true},
	}
	if buildfeatures.SIMD != 0 {
		simdSuperoptEnabled = os.Getenv("WAGO_NO_SIMD_SUPEROPT") != "1"
		avx512TernaryEnabled = os.Getenv("WAGO_AMD64_NO_AVX512_TERNARY") != "1"
		avx512VRotateEnabled = os.Getenv("WAGO_AMD64_NO_AVX512_VROTATE") != "1"
		v128LocalPinsEnabled = os.Getenv("WAGO_AMD64_NO_V128_PINS") != "1"
		specs = append(specs,
			optimization.BindOption("simd-superopt", &simdSuperoptEnabled, &optSIMDSuperopt),
			optimization.BindOption("simd-load-extract", &simdLoadExtractEnabled, &optSIMDLoadExtract),
			optimization.BindOption("simd-store-load-address", &simdStoreLoadAddressEnabled, &optSIMDStoreLoadAddress),
			optimization.BindOption("simd-reduction-borrow", &simdReductionBorrowEnabled, &optSIMDReductionBorrow),
			optimization.BindOption("avx512-ternary", &avx512TernaryEnabled, &optAVX512Ternary),
			optimization.BindOption("avx512-vrotate", &avx512VRotateEnabled, &optAVX512VRotate),
			optimization.BindOption("v128-pins", &v128LocalPinsEnabled, &optV128Pins),
		)
	}
	if buildfeatures.Threads != 0 {
		specs = append(specs,
			optimization.BindOption("atomic-wait-zero-timeout", &atomicZeroWaitEnabled, &optAtomicZeroWait),
			optimization.BindOption("shared-memory-base", &sharedMemoryBaseEnabled, &optSharedMemoryBase),
			optimization.BindOption("atomic-notify-empty", &atomicNotifyEmptyEnabled, &optAtomicNotifyEmpty),
			optimization.BindOption("atomic-static-bounds", &atomicStaticBoundsEnabled, &optAtomicStaticBounds),
		)
	}
	if buildfeatures.BulkMemoryOperations != 0 {
		specs = append(specs,
			optimization.BindOption("bulk-fill-vector", &bulkFillVectorEnabled, &optBulkFillVector),
			optimization.BindOption("bulk-copy-vector", &bulkCopyVectorEnabled, &optBulkCopyVector),
			optimization.BindOption("bulk-memory-loops", &bulkMemoryLoopsEnabled, &optBulkMemoryLoops),
			optimization.BindOption("bulk-fill-copy-forward", &bulkFillCopyForwardEnabled, &optBulkFillCopyForward),
		)
	}
	if buildfeatures.TailCall != 0 {
		specs = append(specs,
			optimization.BindOption("tail-self-loop", &tailSelfLoopEnabled, &optTailSelfLoop),
			optimization.BindOption("tail-loop-inline", &tailLoopInlineEnabled, &optTailLoopInline),
		)
	}
	if buildfeatures.GC != 0 {
		deadGCNewEnabled = os.Getenv("WAGO_AMD64_NO_DEAD_GC_NEW") != "1"
		nativeGCStructAllocEnabled = os.Getenv("WAGO_AMD64_NO_GC_NATIVE_ALLOC") != "1"
		nativeGCArrayScratchEnabled = os.Getenv("WAGO_AMD64_NO_GC_ARRAY_SCRATCH") != "1"
		nativeGCStructInlineEnabled = os.Getenv("WAGO_AMD64_NO_GC_STRUCT_INLINE") != "1"
		nativeGCStructDirectSlotsEnabled = os.Getenv("WAGO_AMD64_NO_GC_STRUCT_DIRECT_SLOTS") != "1"
		gcSharedStubsEnabled = os.Getenv("WAGO_AMD64_NO_GC_SHARED_STUBS") != "1"
		gcResolveReuseEnabled = os.Getenv("WAGO_AMD64_NO_GC_RESOLVE_REUSE") != "1"
		gcInlineCastsEnabled = os.Getenv("WAGO_AMD64_NO_GC_CAST_INLINE") != "1"
		gcPrivateSinkDropEnabled = os.Getenv("WAGO_AMD64_NO_GC_SINK_STORE_ELISION") != "1"
		specs = append(specs,
			optimization.BindOption("dead-gc-new", &deadGCNewEnabled, &optDeadGCNew),
			optimization.BindOption("gc-native-alloc", &nativeGCStructAllocEnabled, &optGCNativeAlloc),
		)
	}
	if buildfeatures.ReferenceTypes != 0 {
		specs = append(specs,
			optimization.BindOption("direct-reference-abi", &directReferenceABIEnabled, &optDirectReferenceABI),
		)
	}
	return optimization.NewBindings("amd64", specs...)
}

var (
	optSharedMemoryBase        optimization.Option
	optMemoryMinimumBounds     optimization.Option
	optAtomicNotifyEmpty       optimization.Option
	optAtomicStaticBounds      optimization.Option
	optAtomicZeroWait          optimization.Option
	optBoundsFacts             optimization.Option
	optStraightLineBlock       optimization.Option
	optByteReduceLoop          optimization.Option
	optBulkCopyVector          optimization.Option
	optBulkFillVector          optimization.Option
	optBulkMemoryLoops         optimization.Option
	optBulkFillCopyForward     optimization.Option
	optSIMDStoreLoadAddress    optimization.Option
	optSIMDLoadExtract         optimization.Option
	optSIMDSuperopt            optimization.Option
	optSIMDReductionBorrow     optimization.Option
	optPreparedDirectEntry     optimization.Option
	optPreparedBoundedEntry    optimization.Option
	optDirectGoHostImport      optimization.Option
	optNativeLeafHost          optimization.Option
	optWideLoopIntConst        optimization.Option
	optCompactLoopAlign32      optimization.Option
	optCountedLoopLatch        optimization.Option
	optScalarLoopUnroll        optimization.Option
	optLoopLocalParams         optimization.Option
	optLinearSumLoop           optimization.Option
	optCallFreeLoopColdExit    optimization.Option
	optLoopRegState            optimization.Option
	optIntervalRegionPins      optimization.Option
	optIntervalControl         optimization.Option
	optIntervalNextUse         optimization.Option
	optIntervalScratchLease    optimization.Option
	optIntervalR8Lease         optimization.Option
	optIntervalI64Weight       optimization.Option
	optMemSizeRegionalLease    optimization.Option
	optModuleGlobalRegionLease optimization.Option
	optMagicDiv                optimization.Option
	optBorrowedDivRem          optimization.Option
	optSharedTrapBody          optimization.Option
	optSharedAdapters          optimization.Option
	optSTFlags                 optimization.Option
	optStore8Flags             optimization.Option
	optRegMerge                optimization.Option
	optTeeSink                 optimization.Option
	optUnarySink               optimization.Option
	optBranchFold              optimization.Option
	optEntryArgPins            optimization.Option
	optExtendedFPPins          optimization.Option
	optTreeOrder               optimization.Option
	optAssocTree               optimization.Option
	optBMI2Rorx                optimization.Option
	optAVX512Ternary           optimization.Option
	optAVX512VRotate           optimization.Option
	optWideLocalPins           optimization.Option
	optDirectIntBranchMerge    optimization.Option
	optFloatFrameMem           optimization.Option
	optFloatStoreBorrow        optimization.Option
	optMemoryCompareImmediate  optimization.Option
	optVEXFloatMem             optimization.Option
	optMultiBoundsCert         optimization.Option
	optAddrZExtElim            optimization.Option
	optCanonicalI32            optimization.Option
	optValueFacts              optimization.Option
	optImmutableTable          optimization.Option
	optImmutableTableType      optimization.Option
	optInlineCallFree          optimization.Option
	optStoreForward            optimization.Option
	optFrameElide              optimization.Option
	optCompactI32Frame         optimization.Option
	optLocalSlotOrder          optimization.Option
	optCommuteSelfUpdate       optimization.Option
	optCommuteFixedSelfUpdate  optimization.Option
	optI64Mask32               optimization.Option
	optAccumulatorImmediate    optimization.Option
	optDeadGCNew               optimization.Option
	optGCNativeAlloc           optimization.Option
	optV128ConstCache          optimization.Option
	optV128Pins                optimization.Option
	optRegABI                  optimization.Option
	optTailSelfLoop            optimization.Option
	optTailLoopInline          optimization.Option
	optDirectReferenceABI      optimization.Option
	optInline                  optimization.Option
	optTupleIfSelect           optimization.Option
	optPureIntegerIfSelect     optimization.Option
	optLinearIntegerTree       optimization.Option
	optStackFence              optimization.Option
	optStackReg                optimization.Option
)

func initOptimizationBindings() {
	optBindingsInitialized.Store(true)
	b := newOptimizationBindings()
	optimizationBindings = b
	optMemoryMinimumBounds = b.Option("memory-min-bounds")
	optBoundsFacts = b.Option("bounds-facts")
	optStraightLineBlock = b.Option("straight-line-block")
	optByteReduceLoop = b.Option("byte-reduce-loop")
	optPreparedDirectEntry = b.Option("prepared-direct-entry")
	optPreparedBoundedEntry = b.Option("prepared-bounded-entry")
	optDirectGoHostImport = b.Option("direct-go-host-import")
	optNativeLeafHost = b.Option("native-leaf-host")
	optWideLoopIntConst = b.Option("wide-loop-int-const")
	optCompactLoopAlign32 = b.Option("compact-loop-align32")
	optCountedLoopLatch = b.Option("counted-loop-latch")
	optScalarLoopUnroll = b.Option("scalar-loop-unroll")
	optLoopLocalParams = b.Option("loop-local-params")
	optLinearSumLoop = b.Option("linear-sum-loop")
	optCallFreeLoopColdExit = b.Option("callfree-loop-cold-exit")
	optLoopRegState = b.Option("callfree-loop-reg-state")
	optIntervalRegionPins = b.Option("interval-region-pins")
	optIntervalControl = b.Option("interval-control")
	optIntervalNextUse = b.Option("interval-next-use")
	optIntervalScratchLease = b.Option("interval-scratch-lease")
	optIntervalR8Lease = b.Option("interval-r8-lease")
	optIntervalI64Weight = b.Option("interval-i64-weight")
	optMemSizeRegionalLease = b.Option("memsize-regional-lease")
	optModuleGlobalRegionLease = b.Option("module-global-regional-lease")
	optMagicDiv = b.Option("magic-div")
	optBorrowedDivRem = b.Option("borrowed-div-rem")
	optSharedTrapBody = b.Option("shared-trap-body")
	optSharedAdapters = b.Option("shared-adapters")
	optSTFlags = b.Option("st-flags")
	optStore8Flags = b.Option("store8-flags")
	optRegMerge = b.Option("reg-merge")
	optTeeSink = b.Option("tee-sink")
	optUnarySink = b.Option("unary-sink")
	optBranchFold = b.Option("branch-fold")
	optEntryArgPins = b.Option("entry-arg-pins")
	optExtendedFPPins = b.Option("ext-fp-pins")
	optTreeOrder = b.Option("tree-order")
	optAssocTree = b.Option("assoc-tree")
	optBMI2Rorx = b.Option("bmi2-rorx")
	optWideLocalPins = b.Option("wide-local-pins")
	optDirectIntBranchMerge = b.Option("direct-int-branch-merge")
	optFloatFrameMem = b.Option("float-frame-mem")
	optFloatStoreBorrow = b.Option("float-store-borrow")
	optMemoryCompareImmediate = b.Option("memory-compare-immediate")
	optVEXFloatMem = b.Option("vex-float-mem")
	optMultiBoundsCert = b.Option("multi-bounds-cert")
	optAddrZExtElim = b.Option("addr-zext-elim")
	optCanonicalI32 = b.Option("canonical-i32")
	optValueFacts = b.Option("value-facts")
	optImmutableTable = b.Option("immutable-table")
	optImmutableTableType = b.Option("immutable-table-type")
	optInlineCallFree = b.Option("inline-callfree")
	optStoreForward = b.Option("store-forward")
	optFrameElide = b.Option("frame-elide")
	optCompactI32Frame = b.Option("compact-i32-frame")
	optLocalSlotOrder = b.Option("local-slot-order")
	optCommuteSelfUpdate = b.Option("commute-self-update")
	optCommuteFixedSelfUpdate = b.Option("commute-fixed-self-update")
	optI64Mask32 = b.Option("i64-mask32")
	optAccumulatorImmediate = b.Option("accumulator-immediate")
	optV128ConstCache = b.Option("v128-const-cache")
	optRegABI = b.Option("reg-abi")
	optInline = b.Option("inline")
	optTupleIfSelect = b.Option("tuple-if-select")
	optPureIntegerIfSelect = b.Option("pure-integer-if-select")
	optLinearIntegerTree = b.Option("linear-integer-tree")
	optStackFence = b.Option("stack-fence")
	optStackReg = b.Option("stack-reg")
}

type KnobInfo = optimization.Info
type OptimizationSnapshot = optimization.Snapshot
type CodegenPolicy = shared.CodegenPolicy

func OptKnobs() []KnobInfo { return ensureOptimizationBindings().Infos() }

func OptKnobSnapshot() ([]KnobInfo, OptimizationSnapshot) {
	return ensureOptimizationBindings().Snapshot()
}

func CurrentOptKnobSnapshot() OptimizationSnapshot {
	return ensureOptimizationBindings().CurrentSnapshot()
}

func SetOptKnob(name string, on bool) bool { return ensureOptimizationBindings().Set(name, on) }

func currentCodegenPolicy() CodegenPolicy {
	selection, err := ensureOptimizationBindings().ResolveSnapshot(nil, OptimizationSnapshot{}, nil)
	if err != nil {
		panic(err)
	}
	return shared.DefaultCodegenPolicy(selection)
}
