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
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// arrayScalarShortcut accesses pointer-free arrays and reads collector
// references. Reference stores still use the helper's write barrier. Failed
// checks use the existing helper, including its precise traps.
// Operands are read from canonical slots before control-frame marshalling.
func (f *fn) arrayScalarShortcut(helper, typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final ||
		!(layout.PointerFree && layout.ElemLayout.DirectAccess ||
			helper == gcArrayGet && layout.ElemLayout.CollectorRef && layout.ElemLayout.Size == 4) {
		return -1
	}
	size := layout.ElemLayout.Size
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return -1
	}
	if (size == 1 || size == 2) && helper != gcArrayGetS && helper != gcArrayGetU && helper != gcArraySet {
		return -1
	}
	if (size == 4 || size == 8) && helper != gcArrayGet && helper != gcArraySet && helper != gcArrayFill {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	f.exactGCObject(typeIndex, argSlot, false, cold)
	f.ld32(X16, SP, f.spillOff(argSlot+1)) // element index
	f.ld32(X17, X10, 8)                    // array length
	f.cmpRR(X16, X17, false)
	if helper != gcArrayFill {
		cold(f.a.Bcond(condAE))
	} else {
		cold(f.a.Bcond(condA))
		f.a.Sub32(X17, X17, X16)
		f.ld32(X9, SP, f.spillOff(argSlot+3)) // fill length
		f.cmpRR(X9, X17, false)
		cold(f.a.Bcond(condA))
	}
	shift := uint8(0)
	switch size {
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	}
	f.a.AddShifted(X10, X10, X16, shift, false)
	if helper == gcArrayGet || helper == gcArrayGetS || helper == gcArrayGetU {
		switch size {
		case 1:
			if helper == gcArrayGetS {
				f.a.LdrsbImm(X16, X10, gc.PayloadOffset, false)
			} else {
				f.a.Ldrb(X16, X10, gc.PayloadOffset)
			}
		case 2:
			if helper == gcArrayGetS {
				f.a.LdrshImm(X16, X10, gc.PayloadOffset, false)
			} else {
				f.a.Ldrh(X16, X10, gc.PayloadOffset)
			}
		case 4:
			f.ld32(X16, X10, int32(gc.PayloadOffset))
		case 8:
			f.ld64(X16, X10, int32(gc.PayloadOffset))
		}
		f.ld64(X11, linMemReg, -int32(offCustomCtx))
		f.st64(X11, hcResults, X16)
	} else if helper == gcArraySet {
		switch size {
		case 1:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.a.Strb(X16, X10, gc.PayloadOffset)
		case 2:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.a.Strh(X16, X10, gc.PayloadOffset)
		case 4:
			f.ld32(X16, SP, f.spillOff(argSlot+2))
			f.st32(X10, int32(gc.PayloadOffset), X16)
		case 8:
			f.ld64(X16, SP, f.spillOff(argSlot+2))
			f.st64(X10, int32(gc.PayloadOffset), X16)
		}
	} else {
		if size == 4 {
			f.ld32(X16, SP, f.spillOff(argSlot+2))
		} else {
			f.ld64(X16, SP, f.spillOff(argSlot+2))
		}
		f.a.AddImm64(X10, X10, gc.PayloadOffset)
		f.emitGCScalarFill(X10, X9, X16, size)
	}
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-scalar-native")
	return done
}

// exactGCObject leaves the object address in X10 after checking the
// compact handle, storage space and the instance's canonical type identity.
func (f *fn) exactGCObject(typeIndex uint32, argSlot int, nurseryOnly bool, cold func(int)) {
	f.ld64(X16, SP, f.spillOff(argSlot))
	f.resolveExactGCObject(typeIndex, nurseryOnly, cold)
}

func (f *fn) resolveExactGCObject(typeIndex uint32, nurseryOnly bool, cold func(int)) {
	cold(f.a.Cbz64(X16))
	f.a.LsrImm(X17, X16, 32, false)
	cold(f.a.Cbnz64(X17))
	f.a.TstImm64(X16, 1)
	cold(f.a.Bcond(condNE))
	f.a.LsrImm(X16, X16, 1, true)
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	cold(f.a.Cbz64(X9))
	f.ld64(X9, X9, gc.NativeInstanceViewCollectorOffset)
	cold(f.a.Cbz64(X9))
	f.ld32(X17, X9, gc.NativeViewHandleCountOffset)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condAE))
	f.ld64(X10, X9, gc.NativeViewHandlesOffset)
	f.a.AddShifted(X10, X10, X16, 4, false)
	f.ld32(X17, X10, gc.NativeHandleMetadataOffset)
	f.a.LsrImm(X17, X17, 16, true)
	f.a.AndImm32(X17, X17, 255)
	spaceBase := int32(gc.NativeViewSpacesOffset + gc.NativeSpaceNursery*gc.NativeViewSpaceStride + gc.NativeSpaceBaseOffset)
	if nurseryOnly {
		f.cmpImm(X17, uint32(gc.NativeSpaceNursery), false)
		cold(f.a.Bcond(condNE))
	} else {
		f.a.SubImm32(X17, X17, uint32(gc.NativeSpaceNursery))
		f.cmpImm(X17, uint32(gc.NativeSpaceCount-gc.NativeSpaceNursery), false)
		cold(f.a.Bcond(condAE))
		f.a.AddShifted(X9, X9, X17, 4, false) // NativeViewSpaceStride is 16
	}
	f.ld32(X16, X10, gc.NativeHandleOffsetOffset)
	f.ld64(X10, X9, spaceBase)
	f.a.Add64(X10, X10, X16)
	// Resolve the module-local type into this collector's canonical domain.
	f.ld64(X9, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	f.ld64(X9, X9, gc.NativeInstanceViewLocalTypesOffset)
	if typeIndex <= 4095 {
		f.ld32(X17, X9, int32(typeIndex*4))
	} else {
		f.a.MovImm64(X17, uint64(typeIndex)*4)
		f.a.Add64(X17, X9, X17)
		f.ld32(X17, X17, 0)
	}
	f.ld32(X16, X10, 0)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condNE))
}

// arrayReferenceStoreShortcut publishes a reference only into a nursery array.
// Throughput GC needs no remembered edge for nursery destinations. Promoted
// arrays, Tiny's incrementally traced space and unsupported values continue
// through the ordinary checked helper and its write barrier.
func (f *fn) arrayReferenceStoreShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.ElemLayout.CollectorRef || layout.ElemLayout.Size != 4 {
		return -1
	}
	heap := layout.Type.Comp.Array.Storage().Val().Ref().Heap()
	if heap.Kind() != wasm.HeapTypeIndex {
		return -1
	}
	child := resolveV6RecTypeIdx(f.m, typeIndex, heap.Type())
	childLayout, ok := f.gcTypeLayout(child, wasm.CompStruct)
	if !ok {
		childLayout, ok = f.gcTypeLayout(child, wasm.CompArray)
	}
	if !ok || !childLayout.Type.Final {
		return -1
	}
	var fallback [17]int
	n := 0
	cold := func(site int) {
		fallback[n] = site
		n++
	}
	f.exactGCObject(typeIndex, argSlot, true, cold)
	f.ld32(X16, SP, f.spillOff(argSlot+1))
	f.ld32(X17, X10, 8)
	f.cmpRR(X16, X17, false)
	cold(f.a.Bcond(condAE))
	f.a.AddShifted(X2, X10, X16, 2, false)

	null := -1
	if layout.ElemLayout.Nullable {
		f.ld64(X16, SP, f.spillOff(argSlot+2))
		null = f.a.Cbz64(X16)
	}
	f.exactGCObject(child, argSlot+2, true, cold)
	if null >= 0 {
		f.patchBranch19(null, f.a.Len())
	}
	f.ld32(X16, SP, f.spillOff(argSlot+2))
	f.st32(X2, int32(gc.PayloadOffset), X16)
	done := f.a.Branch()
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-nursery-ref-store")
	return done
}

// arrayScalarCopyShortcut moves a small, checked range between two
// arrays of the same pointer-free type. Copy direction preserves overlapping
// ranges in the same array. Other layouts and larger ranges use the helper.
func (f *fn) arrayScalarCopyShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess {
		return -1
	}
	size := layout.ElemLayout.Size
	if size != 4 && size != 8 {
		return -1
	}
	shift := uint8(2)
	if size == 8 {
		shift = 3
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }
	f.ld32(X11, SP, f.spillOff(argSlot+4))
	f.cmpImm(X11, 256, false)
	cold(f.a.Bcond(condA))
	address := func(slot int, out Reg) {
		f.exactGCObject(typeIndex, slot, false, cold)
		f.ld32(X16, SP, f.spillOff(slot+1))
		f.ld32(X17, X10, 8)
		f.cmpRR(X16, X17, false)
		cold(f.a.Bcond(condA))
		f.a.Sub32(X17, X17, X16)
		f.cmpRR(X11, X17, false)
		cold(f.a.Bcond(condA))
		f.a.AddShifted(out, X10, X16, shift, false)
		f.a.AddImm64(out, out, gc.PayloadOffset)
	}
	address(argSlot, X2)
	address(argSlot+2, X3)
	empty := f.a.Cbz32(X11)
	f.cmpRR(X2, X3, true)
	backward := f.a.Bcond(condA)
	left := f.allocFReg(0)
	right := f.allocFReg(regMask(0).add(left))
	const packetBytes = 32
	packetElements := packetBytes / size
	copyPackets := func(reverse bool) {
		f.cmpImm(X11, packetElements, false)
		scalar := f.a.Bcond(condB)
		loop := f.a.Len()
		if reverse {
			f.a.SubImm64(X2, X2, packetBytes)
			f.a.SubImm64(X3, X3, packetBytes)
		}
		f.a.LdpQ(left, right, X3, 0)
		f.a.StpQ(left, right, X2, 0)
		if !reverse {
			f.a.AddImm64(X2, X2, packetBytes)
			f.a.AddImm64(X3, X3, packetBytes)
		}
		f.a.SubImm32(X11, X11, packetElements)
		f.cmpImm(X11, packetElements, false)
		f.patchBranch19(f.a.Bcond(condAE), loop)
		f.patchBranch19(scalar, f.a.Len())
	}
	move := func() {
		if size == 4 {
			f.ld32(X16, X3, 0)
			f.st32(X2, 0, X16)
		} else {
			f.ld64(X16, X3, 0)
			f.st64(X2, 0, X16)
		}
	}
	copyPackets(false)
	forwardEmpty := f.a.Cbz32(X11)
	loop := f.a.Len()
	move()
	f.a.AddImm64(X2, X2, size)
	f.a.AddImm64(X3, X3, size)
	f.a.SubImm32(X11, X11, 1)
	f.patchBranch19(f.a.Cbnz32(X11), loop)
	forwardDone := f.a.Branch()

	f.patchBranch19(backward, f.a.Len())
	f.a.AddShifted(X2, X2, X11, shift, false)
	f.a.AddShifted(X3, X3, X11, shift, false)
	copyPackets(true)
	backwardEmpty := f.a.Cbz32(X11)
	loop = f.a.Len()
	f.a.SubImm64(X2, X2, size)
	f.a.SubImm64(X3, X3, size)
	move()
	f.a.SubImm32(X11, X11, 1)
	f.patchBranch19(f.a.Cbnz32(X11), loop)

	f.patchBranch19(empty, f.a.Len())
	f.patchBranch19(forwardEmpty, f.a.Len())
	f.patchBranch19(backwardEmpty, f.a.Len())
	f.patchBranch26(forwardDone, f.a.Len())
	f.releaseF(right)
	f.releaseF(left)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-scalar-copy-native")
	return done
}
