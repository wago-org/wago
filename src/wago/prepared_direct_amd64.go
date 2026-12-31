// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && (!tinygo || linux)

package wago

import (
	"fmt"
	"os"
	goruntime "runtime"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

const preparedDirectIntSupported = true
const preparedDirectIntPrivateSupported = false
const preparedIntCallBlockDefault = false

var preparedIntPreboundContextEnabled = os.Getenv("WAGO_PREPARED_INT_PREBOUND_CONTEXT") != "0"

func (fn *WasmFunc) initDirectIntCall() {
	if preparedIntPreboundContextEnabled && !preparedIntCallBlockEnabled && fn.directIntBounded {
		fn.in.eng.PrepareBoundedIntContext(fn.directLinMem)
	}
	if fn.directIntBounded && (preparedIntCallBlockEnabled || preparedIntPreboundContextEnabled) {
		fn.in.eng.PrepareIntCall(&fn.directIntCall, fn.directEntry, fn.directLinMem)
	}
	if preparedIntCallBlockEnabled && fn.directIntBounded {
		fn.directIntMode = preparedIntCallBlock
	} else if preparedIntPreboundContextEnabled && fn.directIntBounded {
		fn.directIntMode = preparedIntCallPrebound
	}
}

func (in *Instance) invokeCachedDirectInt1(ic *invokeCache, entry uintptr, arg uint64) ([]uint64, error) {
	if fixedIntArgumentIsNarrow(1, ic.scalarWideMask) {
		arg = uint64(uint32(arg))
	}
	wruntime.PreparePreparedIntTrap(in.trap)
	var result uint64
	var err error
	if useBoundedDirectInt(ic.directIntBounded) {
		result, err = in.eng.EnterPreparedIntBounded(entry, in.jm.LinMemBase(), arg, 0, 0, 0)
	} else if directIntUnboundedForImage {
		result, err = in.eng.EnterPreparedInt(entry, in.jm.LinMemBase(), arg, 0, 0, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("wago: map prepared integer entry: %w", err)
	}
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return nil, in.decorateTrap(wruntime.ConsumePreparedIntTrap(in.trap))
	}
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:ic.resultSlots]
	storeFixedIntResult(out, result, ic.scalarResultWide)
	return out, nil
}

func (in *Instance) invokeCachedDirectI32ToI32(ic *invokeCache, arg uint64) ([]uint64, error) {
	wruntime.PreparePreparedIntTrap(in.trap)
	result, err := in.eng.EnterPreparedIntBounded(ic.directEntry, in.jm.LinMemBase(), uint64(uint32(arg)), 0, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("wago: map prepared integer entry: %w", err)
	}
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return nil, in.decorateTrap(wruntime.ConsumePreparedIntTrap(in.trap))
	}
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:1]
	out[0] = uint64(uint32(result))
	return out, nil
}

func (fn *WasmFunc) invokeDirectInt(args []uint64) ([]uint64, error) {
	var a0, a1, a2, a3 uint64
	switch len(args) {
	case 4:
		a3 = args[3]
		fallthrough
	case 3:
		a2 = args[2]
		fallthrough
	case 2:
		a1 = args[1]
		fallthrough
	case 1:
		a0 = args[0]
	}
	return fn.invokeDirectIntFixed(a0, a1, a2, a3)
}

//go:inline
func (fn *WasmFunc) invokeDirectIntFixed(a0, a1, a2, a3 uint64) ([]uint64, error) {
	in := fn.in
	if fn.directIsolated && fn.tryBeginFastInvocation() {
		out, err := fn.invokeDirectIntSession(a0, a1, a2, a3)
		in.endFastInvocation(nil)
		return out, err
	}
	return fn.invokeDirectIntFixedSlow(a0, a1, a2, a3)
}

//go:noinline
func (fn *WasmFunc) invokeDirectIntFixedSlow(a0, a1, a2, a3 uint64) ([]uint64, error) {
	in := fn.in
	if !in.tryBeginDirectInvocation() {
		if err := in.beginInvocation(); err != nil {
			return nil, fmt.Errorf("wago: invoke Wasm function: %w", err)
		}
	}
	if fn.directIsolated {
		held, valid := fn.tryDirectGateState()
		if valid {
			out, err := fn.invokeDirectIntSession(a0, a1, a2, a3)
			fn.directGate.Unlock()
			in.endDirectInvocation()
			return out, err
		}
		if held {
			fn.directGate.Unlock()
		}
	}
	args := [4]uint64{a0, a1, a2, a3}
	return fn.invokeGeneralAfterDirectAdmission(args[:fn.paramSlots])
}

func (in *Instance) invokeDirectIntEntry(directEntry uintptr, paramSlots, resultSlots int, scalarWideMask uint8, scalarResultWide, _, _, bounded bool, a0, a1, a2, a3 uint64) ([]uint64, error) {
	if in.isLogicallyClosed() {
		return nil, fmt.Errorf("wago: invoke Wasm function: instance is closed")
	}
	switch paramSlots {
	case 4:
		if fixedIntArgumentIsNarrow(8, scalarWideMask) {
			a3 = uint64(uint32(a3))
		}
		fallthrough
	case 3:
		if fixedIntArgumentIsNarrow(4, scalarWideMask) {
			a2 = uint64(uint32(a2))
		}
		fallthrough
	case 2:
		if fixedIntArgumentIsNarrow(2, scalarWideMask) {
			a1 = uint64(uint32(a1))
		}
		fallthrough
	case 1:
		if fixedIntArgumentIsNarrow(1, scalarWideMask) {
			a0 = uint64(uint32(a0))
		}
	}
	var result uint64
	var err error
	wruntime.PreparePreparedIntTrap(in.trap)
	if useBoundedDirectInt(bounded) {
		result, err = in.eng.EnterPreparedIntBounded(directEntry, in.jm.LinMemBase(), a0, a1, a2, a3)
	} else if directIntUnboundedForImage {
		result, err = in.eng.EnterPreparedInt(directEntry, in.jm.LinMemBase(), a0, a1, a2, a3)
	}
	if err != nil {
		return nil, fmt.Errorf("wago: map prepared integer entry: %w", err)
	}
	if wruntime.PreparedIntTrapCode(in.trap) != wruntime.TrapNone {
		return nil, in.decorateTrap(wruntime.ConsumePreparedIntTrap(in.trap))
	}
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)
	out := in.resultVals[:resultSlots]
	storeFixedIntResult(out, result, scalarResultWide)
	return out, nil
}
func (fn *WasmFunc) invokeDirectIntSession(a0, a1, a2, a3 uint64) ([]uint64, error) {
	if fn.usesDirectIntPairABI() {
		return fn.invokeDirectIntPairSession(a0, a1, a2, a3)
	}
	in := fn.in
	if fixedIntI32ArgsForImage != 0 && (fixedIntI64ArgsForImage == 0 || fn.scalarWideMask == 0) {
		// Normalize the whole argument bank in the common all-i32 case.
		// The entry only reads the signature's argument prefix.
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
	if directIntBoundedForImage && fn.directIntMode == preparedIntCallPrebound {
		result = in.eng.EnterPreparedIntPreboundContextBounded(&fn.directIntCall, a0, a1, a2, a3)
	} else if directIntBoundedForImage && fn.directIntMode == preparedIntCallBlock {
		result = in.eng.EnterPreparedIntCallBounded(&fn.directIntCall, a0, a1, a2, a3)
	} else if useBoundedDirectInt(fn.directIntBounded) {
		result, err = in.eng.EnterPreparedIntBounded(fn.directEntry, fn.directLinMem, a0, a1, a2, a3)
	} else if directIntUnboundedForImage {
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
	return directIntBoundedForImage && fn.directIntMode == preparedIntCallPrebound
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
