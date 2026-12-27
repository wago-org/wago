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
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// gcArrayReduction proves the complete unsigned induction sum of immediately
// consumed uniform arrays. The masked index is in bounds, identities cannot
// escape, and allocation is the only remaining effect.
func (f *fn) gcArrayReduction(code []byte) (uint32, uint32, bool) {
	if !f.gcArrayHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, 0, false
		}
	}
	return shared.MatchGCArrayReduction(code, len(f.localType), f.stagedArraySubtype)
}

func (f *fn) emitGCArrayReduction(typeIndex, length uint32) error {
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	f.sc.directPrepared, f.sc.directPreparedLight = false, false
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	count := f.materialize(f.popValue())
	f.cmpImm(count, 0, false)
	f.a.Csinc32(count, count, ZR, condNE)
	f.pushReg(count, mtI32)
	// Two raw slots: count and an exact pair of u32 type index / array length.
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: int64(uint64(typeIndex)<<32 | uint64(length))})
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok && gc.NativeDeadBatchSupported && layout.Type.Final && layout.PointerFree && layout.ElemLayout.DirectAccess && layout.ElemLayout.Size == 4 {
		f.nativeDeadArrayBatchBytes = gc.Align8(gc.PayloadOffset + length*4)
		if f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) {
			f.gcDeadBatchLayout = uint64(f.nativeDeadArrayBatchBytes) | uint64(8)<<32
		}
	}
	if err := f.callGCStructHelper(gcArrayReserveDeadBatch, []wasm.ValType{wasm.I32, wasm.I64}, nil); err != nil {
		return err
	}
	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	result := f.materialize(f.popValue())
	f.a.MovReg32(result, result)
	previous := f.allocReg(maskOf(result))
	f.a.SubImm64(previous, result, 1)
	f.a.Mul64(result, result, previous)
	f.release(previous)
	f.a.LsrImm(result, result, 1, false)
	f.a.MovReg32(result, result)
	f.pushReg(result, mtI32)
	f.stats.peep("gc-array-induction-reduction")
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}
