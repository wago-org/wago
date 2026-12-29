// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func equalStorageType(a, b StorageType) bool {
	if a.Packed() != b.Packed() || a.Pack() != b.Pack() {
		return false
	}
	if !a.Packed() && !equalValType(a.Val(), b.Val()) {
		return false
	}
	return true
}

func equalFieldType(a, b FieldType) bool {
	return a.Mut() == b.Mut() && equalStorageType(a.Storage(), b.Storage())
}

func equalCompType(a, b CompType) bool {
	if a.Kind != b.Kind || len(a.Params) != len(b.Params) || len(a.Results) != len(b.Results) || len(a.Fields) != len(b.Fields) {
		return false
	}
	for i := range a.Params {
		if !equalValType(a.Params[i], b.Params[i]) {
			return false
		}
	}
	for i := range a.Results {
		if !equalValType(a.Results[i], b.Results[i]) {
			return false
		}
	}
	for i := range a.Fields {
		if !equalFieldType(a.Fields[i], b.Fields[i]) {
			return false
		}
	}
	if a.Kind == CompArray && !equalFieldType(a.Array, b.Array) {
		return false
	}
	if a.Kind == CompCont && (a.ContFunc != b.ContFunc || a.ContFuncRec != b.ContFuncRec) {
		return false
	}
	return true
}
