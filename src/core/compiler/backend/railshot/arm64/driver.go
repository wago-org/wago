// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"errors"
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) setRepresentationLimit(limit functionRepresentationLimit) {
	if f.representationLimit == functionRepresentationOK {
		f.representationLimit = limit
	}
}

var errNativeBranchRange = errors.New("arm64: native branch displacement exceeds instruction range")

func (f *fn) representationError() error {
	var field string
	switch f.representationLimit {
	case functionRepresentationReturnSite:
		field = "return-site branch chain"
	case functionRepresentationFrameEnd:
		field = "forward control-end offset"
	case functionRepresentationCallReloc:
		field = "call relocation"
	case functionRepresentationBranchRange:
		return errNativeBranchRange
	case functionRepresentationADRRange:
		return fmt.Errorf("arm64: native PC-relative address exceeds instruction range")
	default:
		field = "unknown field"
	}
	return fmt.Errorf("arm64: function %s exceeds compact representation limit", field)
}

// emitPlain lowers a single non-control opcode (leaves, arithmetic, memory,
// conversions). Called only when reachable; dead code is skipped by the body loop.
func (f *fn) emitPlain(r *wasm.Reader, op byte) error {
	return f.emitPlainStep(r, op, false)
}

const (
	scalarMemSize   = 15
	scalarMemSigned = 1 << 4
	scalarMemWide   = 1 << 5
	scalarMemFloat  = 1 << 6
)

// Scalar loads and stores form one dense Wasm opcode range. Keep the
// per-opcode operand encoding in a byte and share the native dispatch.
var scalarMemoryOps = [...]byte{
	4,                                   // i32.load
	8 | scalarMemWide,                   // i64.load
	4 | scalarMemFloat,                  // f32.load
	8 | scalarMemFloat | scalarMemWide,  // f64.load
	1 | scalarMemSigned,                 // i32.load8_s
	1,                                   // i32.load8_u
	2 | scalarMemSigned,                 // i32.load16_s
	2,                                   // i32.load16_u
	1 | scalarMemSigned | scalarMemWide, // i64.load8_s
	1 | scalarMemWide,                   // i64.load8_u
	2 | scalarMemSigned | scalarMemWide, // i64.load16_s
	2 | scalarMemWide,                   // i64.load16_u
	4 | scalarMemSigned | scalarMemWide, // i64.load32_s
	4 | scalarMemWide,                   // i64.load32_u
	4,                                   // i32.store
	8,                                   // i64.store
	4 | scalarMemFloat,                  // f32.store
	8 | scalarMemFloat | scalarMemWide,  // f64.store
	1,                                   // i32.store8
	2,                                   // i32.store16
	1,                                   // i64.store8
	2,                                   // i64.store16
	4,                                   // i64.store32
}

var floatCompareOps = [...]wOp{opEq, opNe, opLtS, opGtS, opLeS, opGeS}

// f32 and f64 encode the same ordered arithmetic families. Dispatch once
// with the operand width so both use the same fusion and plain lowering.
func (f *fn) emitFloatArithmetic(r *wasm.Reader, op byte) error {
	f64 := op >= 0x99
	if f64 {
		op -= 0x99 - 0x8b
	}
	switch op {
	case 0x8b, 0x8c: // abs, neg
		neg := op == 0x8c
		if done, err := f.tryFsignLocalSet(r, f64, neg); done || err != nil {
			return err
		}
		f.fsign(f64, neg)
	case 0x8d:
		if f64 || !f.tryRoundedF32ToU32(r, roundCeil) {
			f.fround(f64, roundCeil)
		}
	case 0x8e:
		if f64 || !f.tryRoundedF32ToU32(r, roundFloor) {
			f.fround(f64, roundFloor)
		}
	case 0x8f:
		if f64 || !f.tryRoundedF32ToU32(r, roundTrunc) {
			f.fround(f64, roundTrunc)
		}
	case 0x90:
		if f64 || !f.tryRoundedF32ToU32(r, roundNearest) {
			f.fround(f64, roundNearest)
		}
	case 0x91:
		f.fsqrt(f64)
	case 0x92, 0x93, 0x94, 0x95:
		var emit func(Reg, Reg, Reg, bool)
		switch op {
		case 0x92:
			emit = f.a.Fadd
		case 0x93:
			emit = f.a.Fsub
		case 0x94:
			emit = f.a.Fmul
		case 0x95:
			emit = f.a.Fdiv
		}
		if done, err := f.tryFbinLocalSet(r, emit, f64); done || err != nil {
			return err
		}
		f.fbin(emit, 0, f64, op != 0x95)
	case 0x96, 0x97: // min, max
		max := op == 0x97
		if done, err := f.tryFminmaxLocalSet(r, f64, max); done || err != nil {
			return err
		}
		f.fminmax(f64, max)
	case 0x98:
		f.fcopysign(f64)
	}
	return nil
}

// tryFbinLocalSet peeps `local.set/tee $x (fbin (local.get $x) …)` where $x is a
// register-pinned float local, sinking the NEON scalar arithmetic straight into
// the local's V register. Unlike amd64 there is no SSE memory-operand byte
// (§4a — arm64 has no memory operands), so the memOp parameter is dropped: vop is
// the NEON scalar op (`f.a.Fadd`/`Fsub`/`Fmul`/`Fdiv`).
func (f *fn) tryFbinLocalSet(r *wasm.Reader, vop func(dst, s1, s2 Reg, f64 bool), f64 bool) (bool, error) {
	if op, ok := r.Peek(); ok && op == 0x24 {
		return f.tryFbinGlobalSet(r, vop, f64)
	}
	save := r.Offset()
	op, ok := r.Peek()
	if !ok || (op != 0x21 && op != 0x22) {
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	x32, err := r.U32()
	if err != nil {
		return false, err
	}
	x := int(x32) + f.localBase
	pr, isFloat, pinned := f.pinReg(x)
	if !pinned || !isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtOf2(f64) {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	f.invalidateLocalWriteFacts(x)
	right := f.s.back()
	if right == nil {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	left := f.s.prev(f.s.baseOfValentBlock(right))
	f.realizeLocalRefs(x, left)
	f.fbinInto(pr, vop, 0, f64)
	f.markLocalDirty(x)
	f.stats.peep("float-local-sink")
	if op == 0x22 {
		f.pushValue(storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
	}
	return true, nil
}

// Scalar operations can write a pinned local directly. Realize older
// references before the write, while leaving the current inputs available to
// read in place, including when an input aliases the destination.
func (f *fn) tryFminmaxLocalSet(r *wasm.Reader, f64, isMax bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 2, func(dst Reg) {
		f.fminmaxInto(dst, f64, isMax)
		f.stats.peep("float-minmax-local-sink")
	})
}

func (f *fn) tryFsignLocalSet(r *wasm.Reader, f64, neg bool) (bool, error) {
	return f.tryFscalarLocalSet(r, f64, 1, func(dst Reg) {
		f.fsignInto(dst, f64, neg)
		f.stats.peep("float-sign-local-sink")
	})
}

func (f *fn) tryFscalarLocalSet(r *wasm.Reader, f64 bool, arity int, emit func(Reg)) (bool, error) {
	save := r.Offset()
	op, ok := r.Peek()
	if !ok || (op != 0x21 && op != 0x22) {
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	x32, err := r.U32()
	if err != nil {
		return false, err
	}
	x := int(x32) + f.localBase
	pr, isFloat, pinned := f.pinReg(x)
	if !pinned || !isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtOf2(f64) {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	first := f.s.back()
	if first == nil {
		if err := r.JumpTo(save); err != nil {
			return false, err
		}
		return false, nil
	}
	if arity == 2 {
		first = f.s.prev(f.s.baseOfValentBlock(first))
	}
	f.invalidateLocalWriteFacts(x)
	f.realizeLocalRefs(x, first)
	emit(pr)
	f.markLocalDirty(x)
	result := f.s.back()
	if op == 0x22 {
		f.replaceStorage(result, storage{kind: stLocalReg, typ: f.localType[x], reg: pr, aux: uint32(x)})
	} else {
		f.erase(result)
	}
	return true, nil
}
