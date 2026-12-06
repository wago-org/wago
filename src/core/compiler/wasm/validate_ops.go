// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"github.com/wago-org/wago/internal/buildfeatures"
)

func isConstInstruction(k InstrKind) bool {
	switch k {
	case InstrI32Const, InstrI64Const, InstrF32Const, InstrF64Const, InstrV128Const, InstrRefNull, InstrRefFunc, InstrGlobalGet,
		InstrStructNewDefault, InstrArrayNewFixed, InstrStringConst:
		return true
	case InstrI32Add, InstrI32Sub, InstrI32Mul, InstrI64Add, InstrI64Sub, InstrI64Mul:
		return buildfeatures.ExtendedConstArithmetic
	}
	return false
}

func sameValTypes(a, b []ValType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equalValType(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (v *funcValidator) checkMem(align uint32) error {
	_, err := v.checkMemArg(MemArg{Align: align}, align)
	return err
}

func (v *funcValidator) checkDataIndex(idx uint32, op string) error {
	// Bulk-memory data instructions are guarded by the data count section. The
	// segment may have any mode; active segments are already dropped at runtime.
	if v.m.DataCount == nil || idx >= *v.m.DataCount || uint(idx) >= uint(v.m.NumDataSegments()) {
		return v.verr(ErrInvalidDataCount, op+" data index")
	}
	return nil
}

func (v *funcValidator) tableAddrType(idx uint32) (ValType, TableType, error) {
	tt, ok := v.tableType(idx)
	if !ok {
		return ValType{}, TableType{}, v.verr(ErrUnknownTable, "")
	}
	return tableAddrType(tt), tt, nil
}

func (v *funcValidator) checkAtomicMemArg(ma MemArg, natural uint32) (ValType, error) {
	addr, err := v.checkMemArg(ma, natural)
	if err != nil {
		return ValType{}, err
	}
	if ma.Align != natural {
		return ValType{}, v.verr(ErrInvalidAlignment, "atomic memory instruction requires natural alignment")
	}
	return addr, nil
}

// opEffect is a precomputed stack effect for the simple numeric/mem instructions,
// collapsing the per-instruction cascade of map lookups (unary → binaryOps →
// compare → test → conversions → loads → stores) into one array index — the
// hottest map cost in validation. Built once at init from those maps, which stay
// the single source of truth.
type opEffectCat uint8

const (
	effNone    opEffectCat = iota
	effUnary               // pop a; push a
	effBinary              // pop a; pop a; push a
	effCompare             // pop a; pop a; push i32
	effTest                // pop a; push i32
	effConv                // pop a; push b
	effLoad                // checkMem(align); pop i32; push a
	effStore               // checkMem(align); pop a; pop i32
)

// effectValue is the compact scalar/vector subset used by precomputed validator
// effects. Storing a full ValType here made each table entry carry the complete
// reference-type descriptor even though numeric and SIMD instructions only use
// five primitive values.
type effectValue uint8

const (
	effectNone effectValue = iota
	effectI32
	effectI64
	effectF32
	effectF64
	effectV128
)

var effectValTypes = [...]ValType{
	effectNone: {},
	effectI32:  {lo: i32ValueBits},
	effectI64:  {lo: i64ValueBits},
	effectF32:  {lo: f32ValueBits},
	effectF64:  {lo: f64ValueBits},
	effectV128: {lo: v128ValueBits},
}

type opEffect struct {
	cat   opEffectCat
	a, b  effectValue
	align uint8
}
