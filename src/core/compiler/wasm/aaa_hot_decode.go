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

func decodeRefType(r *reader) (RefType, error) {
	b, err := r.byte()
	if err != nil {
		return RefType{}, err
	}
	switch b {
	case 0x63:
		exact, ht, err := decodeRefHeapType(r)
		if err != nil {
			return RefType{}, err
		}
		// Preserve the explicit (ref null ...) encoding form. Bare is retained
		// only for binary round trips and must not affect semantic type identity.
		return Ref(true, ht, exact), nil
	case 0x64:
		exact, ht, err := decodeRefHeapType(r)
		if err != nil {
			return RefType{}, err
		}
		return Ref(false, ht, exact), nil
	default:
		if b == 0x64 || b >= 0x69 && b <= 0x74 {
			return AbsRef(AbsHeapType(b)), nil
		}
		return RefType{}, &DecodeError{Code: ErrInvalidType, Offset: r.off() - 1}
	}
}

func decodeLimits(r *reader) (Limits, error) {
	flag, err := r.byte()
	if err != nil {
		return Limits{}, err
	}
	l := Limits{}
	switch flag {
	case 0x00, 0x01:
		min, err := r.u32()
		if err != nil {
			return l, err
		}
		l.Min = uint64(min)
		if flag == 0x01 {
			max, err := r.u32()
			if err != nil {
				return l, err
			}
			l.Max, l.HasMax = uint64(max), true
		}
		return l, nil
	case 0x04, 0x05:
		if buildfeatures.Table64 == 0 {
			return l, disabledInstruction("table64", r.off()-1)
		}
		l.Addr64 = true
		min, err := r.u64()
		if err != nil {
			return l, err
		}
		l.Min = min
		if flag == 0x05 {
			max, err := r.u64()
			if err != nil {
				return l, err
			}
			l.Max, l.HasMax = max, true
		}
		return l, nil
	default:
		return l, &DecodeError{Code: ErrInvalidLimits, Offset: r.off() - 1}
	}
}

func decodeTableType(r *reader) (TableType, error) {
	rt, err := decodeTableRefType(r)
	if err != nil {
		return TableType{}, err
	}
	lim, err := decodeLimits(r)
	return TableType{Ref: rt, Limits: lim}, err
}

func decodeTableRefType(r *reader) (RefType, error) {
	if buildfeatures.ReferenceSignatures {
		return decodeRefType(r)
	}
	b, err := r.byte()
	if err != nil {
		return RefType{}, err
	}
	switch {
	case b == byte(HeapFunc):
		return AbsRef(HeapFunc), nil
	case b == 0x63 || b == 0x64 || b >= 0x69 && b <= 0x74:
		return RefType{}, disabledInstruction("reference-types", r.off()-1)
	default:
		return RefType{}, &DecodeError{Code: ErrInvalidType, Offset: r.off() - 1}
	}
}
