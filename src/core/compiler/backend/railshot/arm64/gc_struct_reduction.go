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
)

// gcStructReduction proves a complete, effect-free unsigned induction sum whose
// per-iteration scalar comes from an immediately consumed fresh struct. Only
// allocation remains observable. The narrow whole-function proof excludes
// escaping identities, changed roots, interrupts, traps and intermediate stores.
func (f *fn) gcStructReduction(code []byte) (uint32, bool) {
	if !f.gcStructHelpers || len(f.customInstructions) != 0 || f.interruptible || f.localBase != 0 || f.nParams != 1 || len(f.ft.Results) != 1 || f.ft.Results[0] != wasm.I32 || f.ft.Params[0] != wasm.I32 {
		return 0, false
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return 0, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return 0, false
		}
	}
	return shared.MatchGCStructReduction(code, len(f.localType), f.stagedStructType, f.constructorSubtypeProof)
}

func (f *fn) emitGCStructReduction(typeIndex uint32) error {
	// Also cap the wrapper's local initialization work, independent of the
	// reduction's constant-size native body. Allocation work runs in Go.
	f.gcReducedBounded = f.opt(optPreparedBoundedEntry) && len(f.localType) <= 128
	// The bound admits only the checked Go-helper loop. It must never combine
	// with a register-entry capability in low-level compilation without GC layouts.
	f.sc.directPrepared = false
	f.sc.directPreparedLight = false
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct); f.gcReducedBounded && f.opt(optRegABI) && f.opt(optPreparedDirectEntry) && ok && layout.NativeAlloc && layout.PointerFree && layout.ObjectSize <= 4095 {
		f.gcDeadBatchLayout = uint64(layout.ObjectSize) | uint64(max(layout.Align, 8))<<32
	}

	if reg, _, ok := f.pinReg(0); ok {
		f.recoverLocal(0)
		f.pushValue(storage{kind: stLocalReg, typ: mtI32, reg: reg, aux: 0})
	} else {
		f.pushValue(storage{kind: stLocalRef, typ: mtI32, aux: 0})
	}
	count := f.materialize(f.popValue())
	f.cmpImm(count, 0, false)
	f.a.Csinc32(count, count, ZR, condNE) // this do-while executes once for n=0
	f.pushReg(count, mtI32)
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(typeIndex)})
	f.nativeDeadStructBatchType = typeIndex + 1
	if err := f.callGCStructHelper(gcStructReserveDeadBatch, []wasm.ValType{wasm.I32, wasm.I32}, nil); err != nil {
		return err
	}
	// Sum 0..n-1 modulo 2^32. Unsigned 64-bit multiplication is exact for the
	// full i32 input domain; n=0 also produces zero after the wrapping subtract.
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
	f.stats.peep("gc-struct-induction-reduction")
	end := wasm.ReaderFrom([]byte{0x0b})
	return f.bodyLoop(&end, 0)
}
