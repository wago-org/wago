// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && (linux || darwin || (windows && !tinygo))

package wago

import (
	"fmt"
	goruntime "runtime"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

func (fn *WasmFunc) invokeDirectIntFixed(a0, a1, a2, a3 uint64) ([]uint64, error) {
	in := fn.in
	if fn.directIsolated && fn.tryBeginFastInvocation() {
		if preparedUnboundedLightI32OneArgForImage && fn.directI32LightOneArg {
			out, err := fn.invokeUnboundedI32Light(a0)
			in.endFastInvocation(nil)
			return out, err
		}
		out, err := fn.invokeDirectIntSession(a0, a1, a2, a3)
		in.endFastInvocation(nil)
		return out, err
	}
	return fn.invokeDirectIntFixedSlow(a0, a1, a2, a3)
}

func (fn *WasmFunc) invokeDirectIntSession(a0, a1, a2, a3 uint64) ([]uint64, error) {
	if fn.usesDirectIntPairABI() {
		return fn.invokeDirectIntPairSession(a0, a1, a2, a3)
	}
	in := fn.in
	if fixedIntI32ArgsForImage != 0 && (fixedIntI64ArgsForImage == 0 || fn.scalarWideMask == 0) {
		// The entry reads only the argument lanes present in its signature.
		a0, a1, a2, a3 = narrowFixedIntArguments(a0, a1, a2, a3)
	} else {
		switch fn.paramSlots {
		case 4:
			if fixedIntArgumentIsNarrow(8, fn.scalarWideMask) {
				a3 = uint64(uint32(a3))
			}
			fallthrough
		case 3:
			if fixedIntArgumentIsNarrow(4, fn.scalarWideMask) {
				a2 = uint64(uint32(a2))
			}
			fallthrough
		case 2:
			if fixedIntArgumentIsNarrow(2, fn.scalarWideMask) {
				a1 = uint64(uint32(a1))
			}
			fallthrough
		case 1:
			if fixedIntArgumentIsNarrow(1, fn.scalarWideMask) {
				a0 = uint64(uint32(a0))
			}
		}
	}
	wruntime.PreparePreparedIntTrap(in.trap)
	var result uint64
	var err error
	if directIntBoundedLightForImage && fn.directIntMode == preparedIntCallBlock {
		result = in.eng.EnterPreparedIntPreboundContextBounded(&fn.directIntCall, a0, a1, a2, a3)
	} else if useBoundedDirectInt(fn.directIntBounded) {
		if useBoundedLightDirectInt(fn.directIntLight) {
			result, err = in.eng.EnterPreparedIntLightBounded(fn.directEntry, fn.directLinMem, a0, a1, a2, a3)
		} else if directIntBoundedFullForImage {
			result, err = in.eng.EnterPreparedIntBounded(fn.directEntry, fn.directLinMem, a0, a1, a2, a3)
		}
	} else if useUnboundedLightDirectInt(fn.directIntLight) {
		result, err = in.eng.EnterPreparedIntLight(fn.directEntry, fn.directLinMem, a0, a1, a2, a3)
	} else if directIntUnboundedFullForImage {
		result, err = in.eng.EnterPreparedInt(fn.directEntry, fn.directLinMem, a0, a1, a2, a3)
	}
	if err != nil {
		return nil, fmt.Errorf("wago: map prepared integer entry: %w", err)
	}
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return nil, in.decorateTrap(wruntime.ConsumePreparedIntTrap(in.trap))
	}
	goruntime.KeepAlive(fn)
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:fn.resultSlots]
	storeFixedIntResult(out, result, fn.scalarResultWide)
	return out, nil
}

func (fn *WasmFunc) directIntPreboundReady() bool {
	return directIntBoundedLightForImage && fn.directIntMode == preparedIntCallBlock
}

func (fn *WasmFunc) invokeDirectInt1Leaf(a0 uint64) ([]uint64, error) {
	in := fn.in
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return fn.invokeDirectInt1Prebound(a0)
	}
	if fixedIntArgumentIsNarrow(1, fn.scalarWideMask) {
		a0 = uint64(uint32(a0))
	}
	result := in.eng.EnterPreparedIntLeaf1(fn.directEntry, a0)
	goruntime.KeepAlive(fn)
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:1]
	if !fn.scalarResultWide {
		result = uint64(uint32(result))
	}
	out[0] = result
	return out, nil
}

func (fn *WasmFunc) invokeDirectInt1Prebound(a0 uint64) ([]uint64, error) {
	in := fn.in
	if fixedIntArgumentIsNarrow(1, fn.scalarWideMask) {
		a0 = uint64(uint32(a0))
	}
	wruntime.PreparePreparedIntTrap(in.trap)
	result := in.eng.EnterPreparedIntPreboundContextBounded1(&fn.directIntCall, a0)
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return fn.finishDirectIntTrap()
	}
	goruntime.KeepAlive(fn)
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:1]
	if !fn.scalarResultWide {
		result = uint64(uint32(result))
	}
	out[0] = result
	return out, nil
}

//go:noinline
func (fn *WasmFunc) finishDirectIntTrap() ([]uint64, error) {
	in := fn.in
	return nil, in.decorateTrap(wruntime.ConsumePreparedIntTrap(in.trap))
}
