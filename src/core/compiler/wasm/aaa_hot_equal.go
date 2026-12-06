// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// EqualValType reports whether two value types are structurally identical.
func EqualValType(a, b ValType) bool { return equalValType(a, b) }

func equalValType(a, b ValType) bool {
	if a.Kind() != b.Kind() || a.Num() != b.Num() {
		return false
	}
	if a.Kind() == ValRef {
		return equalRefType(a.Ref(), b.Ref())
	}
	return true
}

func equalRefType(a, b RefType) bool {
	// Bare records whether the binary used a one-byte shorthand such as
	// funcref. It is encoding metadata, not part of WebAssembly type identity.
	return a.Nullable() == b.Nullable() && a.Exact() == b.Exact() && equalHeapType(a.Heap(), b.Heap())
}

func equalHeapType(a, b HeapType) bool {
	if a.Kind() != b.Kind() || a.Abs() != b.Abs() || a.Type() != b.Type() {
		return false
	}
	if a.Kind() == HeapDefType {
		ag, ai, _, av := a.Def()
		bg, bi, _, bv := b.Def()
		return av == bv && (!av || ag == bg && ai == bi)
	}
	return true
}
