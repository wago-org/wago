// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// structScalarShortcut reads numeric and collector-reference fields of final
// structs. Reads need no write barrier. The existing Go helper handles nulls
// and unsupported layouts.
func (f *fn) structScalarShortcut(typeIndex, fieldIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.Type.Final || uint64(fieldIndex) >= uint64(len(layout.FieldLayout)) {
		return -1
	}
	field := layout.FieldLayout[fieldIndex]
	if (!field.DirectAccess && !field.CollectorRef) || (field.Size != 4 && field.Size != 8) {
		return -1
	}
	fieldOff := uint64(gc.PayloadOffset) + uint64(field.Offset)
	if fieldOff%uint64(field.Size) != 0 || fieldOff/uint64(field.Size) > 0xfff {
		return -1
	}
	var fallback [8]int
	n := 0
	f.exactGCObject(typeIndex, argSlot, false, func(site int) {
		fallback[n] = site
		n++
	})
	offset := int32(fieldOff)
	if field.Size == 4 {
		f.ld32(X16, X10, offset)
	} else {
		f.ld64(X16, X10, offset)
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-struct-scalar-native")
	return done
}

// structAllocationShortcut publishes a small numeric struct using the same
// bounded reservation as scalar arrays. Reference fields keep the rooted
// allocator and its write barriers.
func (f *fn) structAllocationShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || !layout.Type.Final || !layout.NativeAlloc || !layout.PointerFree ||
		len(layout.FieldLayout) > 8 || layout.Align > 8 {
		return -1
	}
	for _, field := range layout.FieldLayout {
		if !field.DirectAccess || (field.Size != 4 && field.Size != 8) {
			return -1
		}
	}
	f.a.MovImm32(X3, int32(layout.ObjectSize))
	done := f.emitNurseryAllocation(typeIndex, nil, func() {
		f.st32(X16, 8, ZR)
		flags := uint32(gc.FlagPointerFree | gc.FlagTypeFastValid | gc.FlagTypeStruct | gc.FlagTypeFinal)
		f.a.MovImm32(X17, int32(flags))
		f.st32(X16, 12, X17)
		for _, field := range layout.FieldLayout {
			offset := int32(gc.PayloadOffset + field.Offset)
			slot := f.spillOff(argSlot + int(field.Slot))
			if field.Size == 4 {
				f.ld32(X17, SP, slot)
				f.st32(X16, offset, X17)
			} else {
				f.ld64(X17, SP, slot)
				f.st64(X16, offset, X17)
			}
		}
	})
	f.stats.peep("gc-struct-allocation-native")
	return done
}
