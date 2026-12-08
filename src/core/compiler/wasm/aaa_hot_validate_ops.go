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

// beginBranchTable advances the generation used to stamp distinct target
// frames. A decoded code section cannot contain enough instructions to exhaust
// uint32. The overflow branch defensively resets the active frame set.
func (v *funcValidator) beginBranchTable() {
	v.branchTableEpoch++
	if v.branchTableEpoch == 0 {
		for i := range v.ctrls {
			v.ctrls[i].branchTableEpoch = 0
		}
		v.branchTableEpoch = 1
	}
}

// markBranchTableLabel is called only after label has been bounds-checked.
func (v *funcValidator) markBranchTableLabel(label uint32) bool {
	f := &v.ctrls[len(v.ctrls)-1-int(label)]
	fresh := f.branchTableEpoch != v.branchTableEpoch
	f.branchTableEpoch = v.branchTableEpoch
	return fresh
}

// matchValTypes reports whether actual values may flow to expected result
// positions. Tail calls use this covariant relation: a non-null/indexed reference
// result may satisfy a nullable/abstract caller result without requiring equality.
func (v *funcValidator) matchValTypes(actual, expected []ValType) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i := range actual {
		if !v.subtype(actual[i], expected[i]) {
			return false
		}
	}
	return true
}

func (v *funcValidator) stackEffect(in *Instruction) error {
	k := in.Kind
	if e := opEffectFor(k); e.cat != effNone {
		a := e.a.valType()
		switch e.cat {
		case effUnary:
			if err := v.popExpect(a); err != nil {
				return err
			}
			v.push(a)
		case effBinary:
			if err := v.popExpect(a); err != nil {
				return err
			}
			if err := v.popExpect(a); err != nil {
				return err
			}
			v.push(a)
		case effCompare:
			if err := v.popExpect(a); err != nil {
				return err
			}
			if err := v.popExpect(a); err != nil {
				return err
			}
			v.push(I32)
		case effTest:
			if err := v.popExpect(a); err != nil {
				return err
			}
			v.push(I32)
		case effConv:
			if err := v.popExpect(a); err != nil {
				return err
			}
			v.push(e.b.valType())
		case effLoad:
			if err := v.checkMem(uint32(e.align)); err != nil {
				return err
			}
			if err := v.popExpect(I32); err != nil {
				return err
			}
			v.push(a)
		case effStore:
			if err := v.checkMem(uint32(e.align)); err != nil {
				return err
			}
			if err := v.popExpect(a); err != nil {
				return err
			}
			return v.popExpect(I32)
		}
		return nil
	}
	switch k {
	case InstrMemorySize:
		addr, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index))}, 0)
		if err != nil {
			return err
		}
		v.push(addr)
		return nil
	case InstrMemoryGrow:
		addr, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index))}, 0)
		if err != nil {
			return err
		}
		if err := v.popExpect(addr); err != nil {
			return err
		}
		v.push(addr)
		return nil
	case InstrI32TruncSatF32S, InstrI32TruncSatF32U:
		if err := v.popExpect(F32); err != nil {
			return err
		}
		v.push(I32)
		return nil
	case InstrI32TruncSatF64S, InstrI32TruncSatF64U:
		if err := v.popExpect(F64); err != nil {
			return err
		}
		v.push(I32)
		return nil
	case InstrI64TruncSatF32S, InstrI64TruncSatF32U:
		if err := v.popExpect(F32); err != nil {
			return err
		}
		v.push(I64)
		return nil
	case InstrI64TruncSatF64S, InstrI64TruncSatF64U:
		if err := v.popExpect(F64); err != nil {
			return err
		}
		v.push(I64)
		return nil
	}
	return v.verr(ErrUnsupportedValidationOpcode, k.String())
}

func tableAddrType(tt TableType) ValType {
	if buildfeatures.Table64 != 0 && tt.Limits.Addr64 {
		return I64
	}
	return I32
}

func (v *funcValidator) stepLocalIndex(kind InstrKind, index uint32) error {
	typ, ok := v.localType(index)
	if !ok {
		return v.verr(ErrUnknownLocal, "")
	}
	if kind == InstrLocalGet {
		if !v.localIsInitialized(index, typ) {
			return v.verr(ErrUninitializedLocal, "")
		}
		v.push(typ)
		return nil
	}
	if err := v.popExpect(typ); err != nil {
		return err
	}
	v.initializeLocal(index, typ)
	if kind == InstrLocalTee {
		v.push(typ)
	}
	return nil
}

// stepBranch preserves the operand/error order shared by decoded and raw-body
// validation without materializing an Instruction for each scalar branch.
func (v *funcValidator) stepBranch(kind InstrKind, index uint32) error {
	if kind == InstrBrIf {
		if err := v.popExpect(I32); err != nil {
			return err
		}
	}
	types, err := v.label(index)
	if err != nil {
		return err
	}
	if err := v.popAll(types); err != nil {
		return err
	}
	if kind == InstrBr {
		v.unreachable()
	} else {
		v.pushAll(types)
	}
	return nil
}
