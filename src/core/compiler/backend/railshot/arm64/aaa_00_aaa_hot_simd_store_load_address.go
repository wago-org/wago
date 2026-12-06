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

func (f *fn) matchRepeatedAddress(r *wasm.Reader, e *elem, wide bool, budget *int) bool {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	if e == nil || *budget <= 0 || e.st.typ != typ {
		return false
	}
	*budget--
	if e.elemKind() == ekValue {
		switch e.st.kind {
		case stLocalRef, stLocalReg:
			op, err := r.Byte()
			if err != nil || op != 0x20 {
				return false
			}
			local, err := r.U32()
			return err == nil && uint64(local)+uint64(f.localBase) == uint64(e.st.aux)
		case stConst:
			op, err := r.Byte()
			if err != nil {
				return false
			}
			if wide {
				if op != 0x42 {
					return false
				}
				v, err := r.I64()
				return err == nil && v == e.st.cval
			}
			if op != 0x41 {
				return false
			}
			v, err := r.I32()
			return err == nil && uint32(v) == uint32(e.st.cval)
		}
		return false
	}
	if e.elemKind() != ekDeferred {
		return false
	}
	if wide && (e.deferredOp() == opZExt32 || e.deferredOp() == opSExt32) {
		if !f.matchRepeatedAddress(r, f.s.arg0(e), false, budget) {
			return false
		}
		op, err := r.Byte()
		return err == nil && (op == 0xad && e.deferredOp() == opZExt32 ||
			op == 0xac && e.deferredOp() == opSExt32)
	}
	switch e.deferredOp() {
	case opAdd, opSub, opMul, opAnd, opOr, opXor, opShl, opShrU, opShrS:
	default:
		return false
	}
	if !f.matchRepeatedAddress(r, f.s.arg0(e), wide, budget) || !f.matchRepeatedAddress(r, f.s.arg1(e), wide, budget) {
		return false
	}
	op, err := r.Byte()
	if err != nil {
		return false
	}
	observed, width, ok := shared.ScalarOpcode(op)
	return ok && width == wide && observed == shared.IntOp(e.deferredOp())
}
