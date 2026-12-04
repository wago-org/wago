// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package wago

import (
	"os"

	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

func (in *Instance) prepareNativeLiveStructAllocation(t DefinedTypeDescriptor, d gc.TypeDesc, size uint32) {
	if !t.Final || !d.PointerFree() || len(d.Fields) > 8 || d.Align > 8 {
		return
	}
	for _, field := range d.Fields {
		switch field.Kind {
		case gc.StorageI32, gc.StorageI64, gc.StorageF32, gc.StorageF64:
		default:
			return
		}
	}
	in.gc.PrepareNativeArrayAllocation(size)
}

var nativeStructAllocEnabled bool

func init() {
	if wasmGCBuilt {
		nativeStructAllocEnabled = os.Getenv("WAGO_ARM64_NO_GC_NATIVE_ALLOC") != "1"
	}
}

func (in *Instance) prepareNativeDefaultArrayAllocation(typeID, length uint32) {
	in.prepareNativeArrayAllocation(typeID, length)
}

func (in *Instance) prepareNativeArrayAllocation(typeID, length uint32) {
	if length > 64 {
		return
	}
	if !wasmGCBuilt || !nativeStructAllocEnabled || in == nil || in.gc == nil || in.c == nil || int(typeID) >= len(in.c.Types) || int(typeID) >= len(in.c.GCTypeDescs) {
		return
	}
	t := in.c.Types[typeID]
	d := in.c.GCTypeDescs[typeID]
	if !t.Final || t.Kind != CompositeTypeArray || d.Kind != gc.KindArray {
		return
	}
	if t.Array.Storage.Packed || (t.Array.Storage.Value.Kind != ValueTypeI32 && t.Array.Storage.Value.Kind != ValueTypeI64 && t.Array.Storage.Value.Kind != ValueTypeF32 && t.Array.Storage.Value.Kind != ValueTypeF64) {
		return
	}
	size, err := gc.ArraySize(d, length)
	if err != nil || size > gc.NativeArrayAllocMaxBytes {
		// ARM64 consumes only the shared small-array state.
		return
	}
	if in.c.genericGCBoundaryCollectionSafe() {
		in.gc.PrepareNativeArrayAllocation(size)
		return
	}
	in.gc.PrepareNativeArrayAllocationImmediate(size)
}
