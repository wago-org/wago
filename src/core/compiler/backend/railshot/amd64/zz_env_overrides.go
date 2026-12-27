// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import "os"

func init() {
	if hasWagoEnv {
		applyAMD64EnvOverrides()
	}
}

//go:noinline
func applyAMD64EnvOverrides() {
	boundedUnsignedDivEnabled = os.Getenv("WAGO_AMD64_BOUNDED_UNSIGNED_DIV") != "0"
	byteSwapCoverEnabled = os.Getenv("WAGO_AMD64_NO_BSWAP_COVER") != "1"
	regABIEnabled = os.Getenv("WAGO_Amd64_NOREGABI") != "1"
	noStackFence = os.Getenv("WAGO_Amd64_NOFENCE") == "1"
	noStackReg = os.Getenv("WAGO_Amd64_NOSTACKREG") == "1"
	regMergeEnabled = os.Getenv("WAGO_REG_MERGE") != "0"
	nativeLeafHostEnabled = os.Getenv("WAGO_AMD64_NO_NATIVE_LEAF_HOST") != "1"
	directGoImportEnabled = os.Getenv("WAGO_AMD64_NO_DIRECT_GO_IMPORT") != "1"
	guardCallPinEnabled = os.Getenv("WAGO_AMD64_GUARD_CALL_PIN") != "0"
	guardSecondCallPinEnabled = os.Getenv("WAGO_AMD64_SECOND_CALL_PIN") != "0"
	guardThirdCallPinEnabled = os.Getenv("WAGO_AMD64_THIRD_CALL_PIN") != "0"
	sharedAdaptersEnabled = os.Getenv("WAGO_AMD64_NO_SHARED_ADAPTERS") != "1"
	stackDeltaAdapterThunkEnabled = os.Getenv("WAGO_AMD64_NO_STACK_DELTA_ADAPTER_THUNK") != "1"
	immutableLocalTableEnabled = os.Getenv("WAGO_AMD64_NO_IMMUTABLE_TABLE") != "1"
	immutableTableTypeEnabled = os.Getenv("WAGO_AMD64_NO_IMMUTABLE_TABLE_TYPE") != "1"
	linearStoreForwardEnabled = os.Getenv("WAGO_AMD64_NOMEMFWD") != "1"
	unaryLocalSinkEnabled = os.Getenv("WAGO_AMD64_NOUNARYSINK") != "1"
	teeLocalSinkEnabled = os.Getenv("WAGO_AMD64_NOTEESINK") != "1"
	entryArgPinsEnabled = os.Getenv("WAGO_AMD64_NO_ENTRY_ARG_PINS") != "1"
	inlineCallFreeHintsEnabled = os.Getenv("WAGO_AMD64_NO_INLINE_CALLFREE") != "1"
	extendedFPPinsEnabled = os.Getenv("WAGO_AMD64_NO_EXTFPPINS") != "1"
	vexFloatMemEnabled = os.Getenv("WAGO_AMD64_NO_VEX_FLOAT_MEM") != "1"
	multiBoundsCertEnabled = os.Getenv("WAGO_AMD64_SINGLE_BOUNDS_CERT") != "1"
	v128ConstCacheEnabled = os.Getenv("WAGO_AMD64_NO_V128_CONST_CACHE") != "1"
	treeOrderEnabled = os.Getenv("WAGO_AMD64_NO_TREE_ORDER") != "1"
	associativeTreeEnabled = os.Getenv("WAGO_AMD64_NO_ASSOC_TREE") != "1"
	associativeAddTreeEnabled = os.Getenv("WAGO_AMD64_ASSOC_ADD") != "0"
	intervalRegionPinsEnabled = os.Getenv("WAGO_AMD64_INTERVAL_REGIONS") != "0"
	intervalControlEnabled = os.Getenv("WAGO_AMD64_INTERVAL_CONTROL") != "0"
	callFreeRegMergesEnabled = os.Getenv("WAGO_AMD64_CALLFREE_REG_MERGES") != "0"
	intervalNextUseEnabled = os.Getenv("WAGO_AMD64_NO_INTERVAL_NEXT_USE") != "1"
	intervalScratchLeaseEnabled = os.Getenv("WAGO_AMD64_NO_INTERVAL_SCRATCH_LEASE") != "1"
	intervalR8LeaseEnabled = os.Getenv("WAGO_AMD64_NO_INTERVAL_R8_LEASE") != "1"
	shiftOwnedDestinationEnabled = os.Getenv("WAGO_AMD64_SHIFT_OWNED_DESTINATION") != "0"
	countedLoopLatchEnabled = os.Getenv("WAGO_AMD64_NO_COUNTED_LOOP_LATCH") != "1"
	linearSumLoopEnabled = os.Getenv("WAGO_AMD64_NO_LINEAR_SUM_LOOP") != "1"
	callFreeLoopColdExitEnabled = os.Getenv("WAGO_AMD64_NO_CALLFREE_LOOP_COLD_EXIT") != "1"
	intervalI64WeightEnabled = os.Getenv("WAGO_AMD64_NO_INTERVAL_I64_WEIGHT") != "1"
	memory32AddrZExtElimEnabled = os.Getenv("WAGO_AMD64_NO_ADDR_ZEXT_ELIM") != "1"
	canonicalI32CarriersEnabled = os.Getenv("WAGO_AMD64_NO_CANONICAL_I32") != "1"
	valueFactsEnabled = os.Getenv("WAGO_AMD64_NOPROVENANCE") != "1"
	capturedBoundsEnabled = os.Getenv("WAGO_AMD64_CAPTURED_BOUNDS") != "0"
	smallFrameElideEnabled = os.Getenv("WAGO_AMD64_NO_FRAME_ELIDE") != "1"
	constantFloatDivisionEnabled = os.Getenv("WAGO_AMD64_NO_CONST_FLOAT_DIV") != "1"
	divRemConstPairEnabled = os.Getenv("WAGO_AMD64_DIVREM_CONST_PAIR") != "0"
	teeSlotPredicateEnabled = os.Getenv("WAGO_AMD64_TEE_SLOT_PREDICATE") != "0"
	selectLocalSinkEnabled = os.Getenv("WAGO_AMD64_NO_SELECT_LOCAL_SINK") != "1"
	selectConditionBorrowEnabled = os.Getenv("WAGO_AMD64_NO_SELECT_CONDITION_BORROW") != "1"
	nativeFinalizerEnabled = os.Getenv("WAGO_FINALIZE") != "0"
	nativeCompactionEnabled = os.Getenv("WAGO_COMPACT") == "1"
	nativeCompactionDisabled = os.Getenv("WAGO_COMPACT") == "0"
	loopCompactionEnabled = os.Getenv("WAGO_AMD64_NO_LOOP_COMPACTION") != "1"
	jumpTableCompactionEnabled = os.Getenv("WAGO_AMD64_NO_JUMP_TABLE_COMPACTION") != "1"
	partialHoleCompactionEnabled = os.Getenv("WAGO_AMD64_NO_PARTIAL_HOLE_COMPACTION") != "1"
	floatConstRankingEnabled = os.Getenv("WAGO_AMD64_FLOAT_CONST_RANKING") != "0"
	ifPrefixRematEnabled = os.Getenv("WAGO_AMD64_IF_PREFIX_REMAT") != "0"
	inlineDeadBodyEnabled = os.Getenv("WAGO_INLINE_DEAD_BODY") != "0"
	inlineEnabled = envDefaultOn(os.Getenv("WAGO_INLINE"))
	recursiveInlineEnabled = envDefaultOn(os.Getenv("WAGO_RECURSIVE_INLINE"))
	intervalRSILeaseEnabled = os.Getenv("WAGO_AMD64_INTERVAL_RSI_LEASE") != "0"
	linearSumSignalsEnabled = os.Getenv("WAGO_AMD64_LINEAR_SUM_SIGNALS") != "0"
	lonePredicateEnabled = os.Getenv("WAGO_AMD64_LONE_PREDICATE") != "0"
	borrowedPredicateEnabled = os.Getenv("WAGO_AMD64_BORROWED_PREDICATE") != "0"
	loopFreePinEnabled = os.Getenv("WAGO_AMD64_NO_LOOP_FREE_PIN") != "1"
	storeValueLoadFoldEnabled = os.Getenv("WAGO_AMD64_NO_STORE_VALUE_LOAD_FOLD") != "1"
	fallthroughBoundsEnabled = os.Getenv("WAGO_AMD64_NO_FALLTHROUGH_BOUNDS") != "1"
	teeMinimumRangeEnabled = os.Getenv("WAGO_AMD64_NO_TEE_MIN_RANGE") != "1"
	modularLoadGroupEnabled = os.Getenv("WAGO_AMD64_MODULAR_LOAD_GROUP") != "0"
	newtonSqrtFoldEnabled = os.Getenv("WAGO_AMD64_NO_NEWTON_SQRT") != "1"
	branchFoldEnabled = os.Getenv("WAGO_AMD64_NOBRFOLD") != "1"
	predicateShiftEnabled = os.Getenv("WAGO_AMD64_PREDICATE_SHIFT") != "0"
	pureSelectEnabled = os.Getenv("WAGO_AMD64_PURE_SELECT") != "0"
	moduleLiteralIslandEnabled = os.Getenv("WAGO_AMD64_NOMODULELITERALS") != "1"
	repeatedLocalEarly = os.Getenv("WAGO_AMD64_NO_REPEATED_LOCAL_EARLY") != "1"
	debugModGlobals = diagnosticsEnabled && os.Getenv("WAGO_DEBUG_MODGLOBALS") == "1"
	pinGlobalK = parsePinGlobalK(os.Getenv("WAGO_PIN_GLOBAL_K"))
	boundsFactsEnabled = os.Getenv("WAGO_NO_BOUNDS_FACTS") != "1"
	preparedDirectEntryEnabled = os.Getenv("WAGO_AMD64_NO_PREPARED_DIRECT_ENTRY") != "1"
	preparedBoundedEntryEnabled = os.Getenv("WAGO_AMD64_NO_PREPARED_BOUNDED_ENTRY") != "1"
	memSizeRegionalLeaseEnabled = os.Getenv("WAGO_AMD64_NO_MEMSIZE_REGIONAL_LEASE") != "1"
	moduleGlobalRegionalLeaseEnabled = os.Getenv("WAGO_AMD64_NO_MODULE_GLOBAL_REGIONAL_LEASE") != "1"
	compactLoopAlign32Enabled = os.Getenv("WAGO_AMD64_NO_COMPACT_LOOP_ALIGN32") != "1"
	compactI32FrameEnabled = os.Getenv("WAGO_NO_COMPACT_I32_FRAME") != "1"
	accumulatorImmediateEnabled = os.Getenv("WAGO_AMD64_NO_ACCUMULATOR_IMMEDIATE") != "1"
	sharedTrapBodyEnabled = os.Getenv("WAGO_AMD64_NO_SHARED_TRAP_BODY") != "1"
	compactLowPinEnabled = os.Getenv("WAGO_AMD64_NO_COMPACT_LOW_PIN") != "1"
	localSlotOrderEnabled = os.Getenv("WAGO_LOCAL_SLOT_ORDER") != "0"
	commuteSelfUpdateEnabled = os.Getenv("WAGO_AMD64_NO_COMMUTE_SELF_UPDATE") != "1"
	commuteFixedSelfUpdateEnabled = os.Getenv("WAGO_AMD64_NO_COMMUTE_FIXED_SELF_UPDATE") != "1"
	i64Mask32Enabled = os.Getenv("WAGO_AMD64_NO_I64_MASK32") != "1"
	stFlagsEnabled = os.Getenv("WAGO_NO_STFLAGS") != "1"
	store8FlagsEnabled = os.Getenv("WAGO_NO_STORE8_FLAGS") != "1"
	setGetTeeFoldEnabled = os.Getenv("WAGO_AMD64_NO_SET_GET_TEE_FOLD") != "1"
	swarMaskTestEnabled = os.Getenv("WAGO_NO_SWAR_MASK_TEST") != "1"
	singleBitMaskTestEnabled = os.Getenv("WAGO_AMD64_NO_SINGLE_BIT_MASK_TEST") != "1"
	callFreeLoopRegStateEnabled = os.Getenv("WAGO_AMD64_NO_CALLFREE_LOOP_REG_STATE") != "1"
	mul3opEnabled = os.Getenv("WAGO_NO_MUL3") != "1"
	commuteMemLeftEnabled = os.Getenv("WAGO_NO_COMMUTE_MEM") != "1"
	lateFrameCommuteEnabled = os.Getenv("WAGO_AMD64_LATE_FRAME_COMMUTE") != "0"
	commuteFMemEnabled = os.Getenv("WAGO_NO_COMMUTE_FMEM") != "1"
	vectorRegionsEnabled = os.Getenv("WAGO_AMD64_VECTOR_REGIONS") != "0"
	vectorRegionsBroaderEnabled = os.Getenv("WAGO_AMD64_NO_BROADER_VECTOR_REGIONS") != "1"
}
