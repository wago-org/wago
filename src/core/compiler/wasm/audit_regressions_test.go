// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "testing"

func TestReaderBytesRejectsNegativeCount(t *testing.T) {
	r := NewReader([]byte{1, 2, 3})
	if _, err := r.Byte(); err != nil {
		t.Fatalf("Byte: %v", err)
	}
	if _, err := r.Bytes(-1); err == nil {
		t.Fatalf("Bytes(-1) succeeded, want error")
	}
}

func TestRecursiveGroupFunctionReferenceStorageAndMutation(t *testing.T) {
	// (rec
	//   (type $fn (func (param (ref null $box))))
	//   (type $box (struct (field (mut (ref null $fn)))))
	// )
	boxRef := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 1, Rec: true}), false))
	fnRef := RefVal(Ref(true, IndexedHeap(TypeIdx{Index: 0, Rec: true}), false))
	m := &Module{
		Types: []RecType{
			{
				SubTypes: []SubType{
					{
						Final: true,
						Comp: CompType{
							Kind:   CompFunc,
							Params: []ValType{boxRef},
						},
					},
					{
						Final: true,
						Comp: CompType{
							Kind: CompStruct,
							Fields: []FieldType{
								NewFieldType(StorageVal(fnRef), Var),
							},
						},
					},
				},
			},
		},
	}
	if !ModuleFunctionReferenceStorage(m) {
		t.Fatalf("ModuleFunctionReferenceStorage = false for rec-group funcref field, want true")
	}
	if !FunctionStorageMutation(m, InstrStructSet, 1, 0) {
		t.Fatalf("FunctionStorageMutation = false for rec-group funcref struct.set, want true")
	}
	if !OpaqueStorageMutation(m, InstrStructSet, 1, 0) {
		t.Fatalf("OpaqueStorageMutation = false for rec-group funcref struct.set, want true")
	}
}
