// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import "github.com/wago-org/wago/src/core/compiler/wasm"

type swarClass uint16

const (
	swarI32 swarClass = iota
	swarI64
	swarF32
	swarF64
	swarV128
	swarInvalid
	swarUnknown    // Stack-polymorphic operand only; never a declared carrier.
	swarFuncRef    // Private owned-table local/control value; never a numeric carrier.
	swarCustomBase // Add built-in classes before this registered custom type range.
)

func swarClassOf(typ wasm.ValType) swarClass {
	switch {
	case wasm.EqualValType(typ, wasm.I32):
		return swarI32
	case wasm.EqualValType(typ, wasm.I64):
		return swarI64
	case wasm.EqualValType(typ, wasm.F32):
		return swarF32
	case wasm.EqualValType(typ, wasm.F64):
		return swarF64
	case wasm.EqualValType(typ, wasm.V128):
		return swarV128
	default:
		return swarInvalid
	}
}

func swarByteClass(typ byte) swarClass {
	switch typ {
	case 0x7f:
		return swarI32
	case 0x7e:
		return swarI64
	case 0x7d:
		return swarF32
	case 0x7c:
		return swarF64
	case 0x7b:
		return swarV128
	default:
		return swarInvalid
	}
}

func (class swarClass) narrow() bool { return class == swarI32 || class == swarF32 }

// Reference classification is confined to immutable globals under the retained
// table profile. Numeric signatures and private global owners stay unchanged.
func swarGlobalClass(typ wasm.ValType) swarClass {
	if wasm.EqualValType(typ, wasm.FuncRef) {
		return swarFuncRef
	}
	return swarClassOf(typ)
}
