// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

func fixedDirectArguments(args []uint64) (a0, a1, a2, a3 uint64) {
	if maxFixedDirectArgsForImage >= 1 && len(args) >= 1 {
		a0 = args[0]
	}
	if maxFixedDirectArgsForImage >= 2 && len(args) >= 2 {
		a1 = args[1]
	}
	if maxFixedDirectArgsForImage >= 3 && len(args) >= 3 {
		a2 = args[2]
	}
	if maxFixedDirectArgsForImage >= 4 && len(args) >= 4 {
		a3 = args[3]
	}
	return a0, a1, a2, a3
}

func narrowFixedIntArguments(a0, a1, a2, a3 uint64) (uint64, uint64, uint64, uint64) {
	if fixedIntI32ArgsForImage&1 != 0 {
		a0 = uint64(uint32(a0))
	}
	if fixedIntI32ArgsForImage&2 != 0 {
		a1 = uint64(uint32(a1))
	}
	if fixedIntI32ArgsForImage&4 != 0 {
		a2 = uint64(uint32(a2))
	}
	if fixedIntI32ArgsForImage&8 != 0 {
		a3 = uint64(uint32(a3))
	}
	return a0, a1, a2, a3
}

func storeFixedIntResult(out []uint64, result uint64, wide bool) {
	if fixedIntResultsForImage&(fixedIntI32Result|fixedIntI64Result) != 0 &&
		(fixedIntResultsForImage&fixedIntVoidResult == 0 || len(out) == 1) {
		if fixedIntResultsForImage&fixedIntI64Result == 0 ||
			fixedIntResultsForImage&fixedIntI32Result != 0 && !wide {
			result = uint64(uint32(result))
		}
		out[0] = result
	}
}

// A pair-only image can select its return ABI at link time.
func (fn *WasmFunc) usesDirectIntPairABI() bool {
	return directPairResultsForImage && (!directIntFixedForImage || fn.resultSlots == 2)
}

// Invoke calls the resolved export. Arguments and results use the same raw slot
// representation and lifetime rules as Instance.Invoke.
//
//go:inline
func (fn *WasmFunc) Invoke(args ...uint64) ([]uint64, error) {
	if fn != nil {
		if preparedIntOneArgForImage && fn.directIntOneArg && (preparedEarlyI32LightSupported || fn.directIntFast) && len(args) == 1 {
			return fn.invokeDirectIntFixed(args[0], 0, 0, 0)
		}
		if preparedZeroArgForImage && fn.isolatedZeroArgResult && len(args) == 0 {
			return fn.invokeIsolatedZeroArg()
		}
		if guardedGrowthForImage && fn.guardedMemoryGrow {
			return fn.invokeGuardedMemoryGrow(args)
		}
	}
	return fn.invoke(args)
}

func (fn *WasmFunc) invoke(args []uint64) ([]uint64, error) {
	if codeProfileEnabled && fn != nil && fn.in.boundaryProfile() != nil {
		return fn.invokeGeneral(args)
	}
	if fn != nil && fn.in != nil && len(args) == fn.paramSlots {
		if fn.hasPreparedI31Induction() {
			if out, err, handled := fn.tryInvokePreparedI31(args[0]); handled {
				return out, err
			}
		}
		if directIntegerForImage && fn.directIntFast {
			if directWideArityForImage && (len(args) > 4 || fn.resultSlots > 2) {
				return fn.invokeDirectIntWide(args)
			}
			if directFixedOrPairForImage && len(args) <= maxFixedDirectArgsForImage {
				return fn.invokeDirectIntFixed(fixedDirectArguments(args))
			}
		}
		// Revocable GC contexts exclude direct integer entries, so the common
		// numeric call can avoid this check without changing GC admission.
		if fn.hasRevocableGCContext() {
			if out, err, handled := fn.tryInvokeRevocableGCScalar(args[0]); handled {
				return out, err
			}
		}
		if directFloatForImage && fn.directFloatFast {
			return fn.invokeDirectFloat(args)
		}
		if directMixedForImage && fn.directMixedInfo != 0 {
			return fn.invokeDirectMixed(args)
		}
		if fn.scalarFast {
			if fn.hasPreparedGCScalar() && fn.gcMaintenance {
				return fn.invokeGCScalar(args)
			}
			if fn.boundedNumericHost {
				if out, err, ok := fn.tryInvokeBoundedNumeric(args); ok {
					return out, err
				}
			}
			if len(args) == 1 && fn.resultSlots == 1 && fn.scalarWideMask == 0 && !fn.scalarResultWide && fn.hostPrepared != nil && fn.hostFixed != nil {
				if out, err, ok := fn.tryInvokeScalarHost1(args); ok {
					return out, err
				}
			}
			return fn.invokeScalar(args)
		}
	}
	return fn.invokeGeneral(args)
}
