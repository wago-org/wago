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
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// WARP's STACK_REG lazy local-spill model (Common.cpp saveLocalsAndParamsFor
// FuncCall / recoverLocalToReg / recoverAllLocalsToRegBranch), for CALL-MAKING
// functions. Each pinned local has a dedicated register AND a frame slot; the
// live value is tracked in one of four states:
//
//	lsConstZero — declared local's initial zero; neither register nor slot is live
//	lsReg       — value only in the register (register is dirty vs the slot)
//	lsStackReg  — value in BOTH register and slot (register is clean/mirrors memory)
//	lsMem       — value only in the slot (register was clobbered by a call)
//
// The point is to avoid spilling/reloading every pinned local around every call:
//   - at a call we store only DIRTY locals (a clean one is already in its slot),
//     then mark all as clobbered (lsMem) — and DON'T eagerly reload;
//   - a subsequent local.get reloads lazily (recoverLocal);
//   - branches reconcile to the recorded register/slot guarantees at each join.
//
// Call-free functions never enter this path: their pinned locals live in
// registers for the whole function (no calls to clobber them), so locals[].state is
// unused and no reconcile stores are emitted (keeps tight compute loops fast).

type locState uint8

const (
	lsReg       locState = iota // dirty: value only in the register; keep zero-value for old eager path
	lsStackReg                  // clean: value in both register and slot
	lsMem                       // spilled: value only in the slot
	lsConstZero                 // declared local's initial zero, not materialized yet
)

// packedLocStateCapacity bounds the number of simultaneously pinned locals
// (GP + FP/V) tracked in packedLocStates via compact pinSlot indices.
const packedLocStateCapacity = 64

const unpinnedSlot = uint8(0xff)

// packedLocStates stores up to packedLocStateCapacity pinned-local states in
// two bits each, indexed by localDef.pinSlot (not raw Wasm local index).
// Presence is separate because a valid snapshot can contain only lsReg,
// encoded as zero. Raw entry and exception snapshots retain all four states.
type packedLocStates struct {
	states  [packedLocStateCapacity / 32]uint64
	present bool
}

var registerOnlyMergeEnabled = true

var implicitEntryRegisterMergeEnabled = true

var registerMergeLoopLimitEnabled = true

type localDef struct {
	facts   valueFacts
	reg     Reg
	isFloat bool
	state   locState
	pinSlot uint8
}

func zeroStorage(typ machineType) storage {
	return storage{kind: stConst, typ: typ, cval: 0}
}

func (f *fn) markDeclaredLocalZero(x int) {
	f.locals[x].state = lsConstZero
}

func (f *fn) materializeZeroLocal(x int, needSlot bool) {
	reg, isFloat, ok := f.pinReg(x)
	if ok {
		if isFloat {
			// arm64: +0.0 by moving the zero register into the FP register
			// (FMOV Sd/Dd, WZR/XZR) — the twin of x86 xorpd reg,reg.
			f.a.FmovFromGpr(reg, a64.ZR, f.localType[x] == mtF64)
		} else {
			f.a.MovImm64(reg, 0) // zero the register (no flag side effect on arm64)
		}
		if needSlot {
			f.storeLocalReg(x, reg, isFloat)
			f.locals[x].state = lsStackReg
		} else {
			f.locals[x].state = lsReg
		}
		return
	}
	if needSlot {
		off := f.localOff(x)
		f.st64(a64.SP, off, a64.ZR)
		if f.localType[x] == mtV128 {
			f.st64(a64.SP, off+8, a64.ZR)
		}
		f.locals[x].state = lsMem
	}
}

func (f *fn) materializeGCFrameLocalsAt(site int, call bool) {
	if f.gcFrameRoots == nil || !f.lazyZero {
		return
	}
	if !f.gcFrameRoots.VisitLiveLocals(site, call, func(root int) {
		index := f.gcFrameRoots.Locals[root].Index
		x := int(index)
		if x < 0 || x >= f.nLocals {
			f.gcFrameRoots.Exact = false
			return
		}
		if f.locals[x].state == lsConstZero {
			f.materializeZeroLocal(x, true)
		}
	}) {
		f.gcFrameRoots.Exact = false
	}
}

// spillLocalsForClobbers applies the call-spill state transition only to locals
// assigned to registers in the matching GP or FP clobber mask. Fixed-register
// sequences that do not make a native call use this to preserve their actual
// scratch bank without evicting unrelated local pins.
func (f *fn) spillLocalsForClobbers(gpClobbers, fpClobbers regMask) {
	f.spillLocalsForClobbersAt(gpClobbers, fpClobbers, false, 0)
}

// convergeEdgeTo converges pinned-local state for a control edge into the
// per-frame target *target, recording the first edge's guarantees. Targets are
// per-local, with register-only targets admitted outside exception modules:
//   - lsReg: register valid; the frame slot need not be current;
//   - lsStackReg: register AND slot valid at the merge;
//   - lsMem: only the slot is guaranteed — a call-clobbered local stays
//     unloaded across the merge until a read actually needs it (the lazy-merge
//     win: post-call branch-dense code stops reloading every pinned local at
//     every boundary).
//
// An edge may arrive STRONGER than the target (lsStackReg where lsMem is
// recorded) — always safe: the merge assumes only the target. The merge point
// itself must then install the recorded target as the tracked state
// (setLocalsState).

const frameEndConditional uint32 = 1 << 31

func (f *fn) convergeEdgeTo(target *packedLocStates) {
	f.convergeEdgeToWithDead(target, 0, 0, registerOnlyMergeEnabled && !f.moduleEH, nil)
}

const maxMergeNextUseOps = shared.MergeNextUseFuel
