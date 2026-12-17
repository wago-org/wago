// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

const (
	secCustom    = 0
	secType      = 1
	secImport    = 2
	secFunction  = 3
	secTable     = 4
	secMemory    = 5
	secGlobal    = 6
	secExport    = 7
	secStart     = 8
	secElement   = 9
	secCode      = 10
	secData      = 11
	secDataCount = 12
	secTag       = 13
)

// Section order includes proposal sections by decode position, not numeric id:
// tag is decoded after memory and before globals, while data_count is decoded
// before code. IDs above 13 are reserved by the WebAssembly 2.0 core format.
var sectionOrder = [...]uint8{
	secType: 1, secImport: 2, secFunction: 3, secTable: 4, secMemory: 5,
	secTag: 6, secGlobal: 7, secExport: 8, secStart: 9,
	secElement: 10, secDataCount: 11, secCode: 12, secData: 13,
}

// DecodeModule decodes a WebAssembly binary into the compact module
// representation used by validation and lowering. Function bodies and const
// expressions retain their raw bytecode; DecodeModule does not materialize a
// structured function-body instruction tree. This syntax-only entry accepts
// Core 3 memory grammar; validation applies the selected feature policy.
func DecodeModule(data []byte) (*Module, error) {
	dm, err := DecodeModuleByteBacked(data)
	if err != nil {
		return nil, err
	}
	return dm.Module, nil
}

// DecodeModuleWithFeatures decodes using explicit feature-dependent wire grammar.
func DecodeModuleWithFeatures(data []byte, features ValidationFeatures) (*Module, error) {
	dm, err := DecodeModuleByteBackedWithFeatures(data, features)
	if err != nil {
		return nil, err
	}
	return dm.Module, nil
}

func decodeAbsHeapType(r *reader) (AbsHeapType, error) {
	b, err := r.byte()
	if err != nil {
		return 0, err
	}
	if b >= 0x69 && b <= 0x74 || b == 0x64 {
		return AbsHeapType(b), nil
	}
	return 0, &DecodeError{Code: ErrInvalidType, Offset: r.off() - 1}
}

func decodeS33TypeIdx(r *reader) (TypeIdx, error) {
	x, err := r.s33()
	if err != nil {
		return TypeIdx{}, err
	}
	if x < 0 {
		return TypeIdx{}, &DecodeError{Code: ErrInvalidType, Offset: r.off()}
	}
	return TypeIdx{Index: uint32(x)}, nil
}
func decodeHeapType(r *reader) (HeapType, error) {
	if b, ok := r.peek(); ok && (b == 0x64 || b >= 0x69 && b <= 0x74) {
		a, err := decodeAbsHeapType(r)
		return AbsHeap(a), err
	}
	idx, err := decodeS33TypeIdx(r)
	if err != nil {
		return HeapType{}, err
	}
	return IndexedHeap(idx), nil
}

func decodeRefHeapType(r *reader) (bool, HeapType, error) {
	if b, ok := r.peek(); ok && b == 0x62 {
		_, _ = r.byte()
		idx, err := decodeS33TypeIdx(r)
		if err != nil {
			return false, HeapType{}, err
		}
		return true, IndexedHeap(idx), nil
	}
	ht, err := decodeHeapType(r)
	return false, ht, err
}

func decodeStorageType(r *reader) (StorageType, error) {
	if b, ok := r.peek(); ok && (b == 0x77 || b == 0x78) {
		_, _ = r.byte()
		return StoragePacked(PackType(b)), nil
	}
	vt, err := decodeValType(r)
	return StorageVal(vt), err
}
func decodeFieldType(r *reader) (FieldType, error) {
	st, err := decodeStorageType(r)
	if err != nil {
		return FieldType{}, err
	}
	m, err := decodeMut(r)
	if err != nil {
		return FieldType{}, err
	}
	return NewFieldType(st, m), nil
}

func decodeRecType(r *reader) (RecType, error) {
	if b, ok := r.peek(); ok && b == 0x4e {
		_, _ = r.byte()
		sts, err := readMetadataVec(r, decodeSubType)
		return RecType{SubTypes: sts}, err
	}
	st, err := decodeSubType(r)
	if err != nil {
		return RecType{}, err
	}
	return RecType{SubTypes: []SubType{st}}, nil
}

func decodeTagType(r *reader) (TagType, error) {
	if buildfeatures.ExceptionHandling == 0 {
		return TagType{}, disabledInstruction("exception-handling", r.off())
	}
	b, err := r.byte()
	if err != nil {
		return TagType{}, err
	}
	if b != 0 {
		return TagType{}, &DecodeError{Code: ErrInvalidType, Offset: r.off() - 1}
	}
	idx, err := decodeTypeIdx(r)
	return TagType{Type: idx}, err
}

func decodeLocals(r *reader) (Locals, error) {
	var total uint64
	runs, err := readVec(r, func(r *reader) (LocalRun, error) {
		return decodeLocalRun(r, &total)
	})
	return Locals{Runs: runs}, err
}
