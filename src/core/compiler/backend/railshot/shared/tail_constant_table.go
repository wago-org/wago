// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "github.com/wago-org/wago/src/core/compiler/wasm"

// TailTableConstantOffset extracts a constant i32 active-element offset.
func TailTableConstantOffset(e wasm.Expr) (uint32, bool) {
	if len(e.BodyBytes) == 0 {
		if len(e.Instrs) == 1 && e.Instrs[0].Kind == wasm.InstrI32Const {
			return uint32(e.Instrs[0].I32), true
		}
		return 0, false
	}
	r := wasm.ReaderFrom(e.BodyBytes)
	op, err := r.Byte()
	if err != nil || op != 0x41 {
		return 0, false
	}
	value, err := r.I32()
	if err != nil {
		return 0, false
	}
	end, err := r.Byte()
	return uint32(value), err == nil && end == 0x0b && !r.HasNext()
}

// ConstantPrivateTailTarget checks whether slot in table 0 is statically
// populated by an active ref.func segment in a monomorphic private table.
func ConstantPrivateTailTarget(m *wasm.Module, target int, slot uint64) (int, bool) {
	if len(m.Elements) > 64 || slot >= m.Tables[0].Type.Limits.Min {
		return 0, false
	}
	for _, e := range m.Elements {
		if e.Mode.Kind != wasm.ElemActive || e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
			continue
		}
		offset, ok := TailTableConstantOffset(e.Mode.Offset)
		if ok && slot >= uint64(offset) && slot-uint64(offset) < uint64(len(e.Kind.Funcs)) {
			return target, true
		}
	}
	return 0, false
}
