// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	v6gc "github.com/wago-org/wago/internal/gc"
	"github.com/wago-org/wago/internal/gc/cage"
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
	"math/bits"
)

func (f *zT1Body) gcNullGuardElide() bool {
	return coreruntime.GCGuardPageSupported
}

// Section 4.1 pinned amd64 GC registers (Hard Invariant 1: R14/g untouched).
const (
	gcCageBaseReg   = R12
	gcMutatorCtxReg = R13
)

// emitV6LoadPinnedRegs loads R13 = MUTATOR_CTX and R12 = CAGE_BASE from
// [RBX - abi.GCNativeViewPtrOffset]. Safe even if the view or MutatorCtx is nil.
func (f *zT1Fn) emitV6LoadPinnedRegs(tmp Reg) {
	f.a.Load64(tmp, RBX, -int32(abi.GCNativeViewPtrOffset))
	f.a.TestSelf(tmp, true)
	isNil1 := f.a.JccPlaceholder(condE)
	f.a.Load64(gcMutatorCtxReg, tmp, gc.NativeInstanceViewMutatorCtxOffset)
	f.a.TestSelf(gcMutatorCtxReg, true)
	isNil2 := f.a.JccPlaceholder(condE)
	f.a.Load64(gcCageBaseReg, gcMutatorCtxReg, int32(v6gc.CtxOffCageBase))
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(isNil1, f.a.Len())
	f.a.Xor32(gcMutatorCtxReg, gcMutatorCtxReg)
	f.a.PatchRel32(isNil2, f.a.Len())
	f.a.Xor32(gcCageBaseReg, gcCageBaseReg)
	f.a.PatchRel32(done, f.a.Len())
}

func v6ValMachineType(vt wasm.ValType) machineType {
	switch vt {
	case wasm.I32:
		return mtI32
	case wasm.I64:
		return mtI64
	case wasm.F32:
		return mtF32
	case wasm.F64:
		return mtF64
	default:
		return mtI64
	}
}

func gcStorageToV6Storage(k gc.StorageKind) (v6types.StorageKind, bool) {
	switch k {
	case gc.StorageI8:
		return v6types.StorageI8, true
	case gc.StorageI16:
		return v6types.StorageI16, true
	case gc.StorageI32:
		return v6types.StorageI32, true
	case gc.StorageF32:
		return v6types.StorageF32, true
	case gc.StorageF64:
		return v6types.StorageF64, true
	case gc.StorageI64, gc.StorageFuncRef, gc.StorageFuncRefNull:
		return v6types.StorageI64, true
	case gc.StorageV128:
		return v6types.StorageV128, true
	case gc.StorageRef, gc.StorageRefNull, gc.StorageExternRef, gc.StorageExternRefNull:
		return v6types.StorageGCWord, true
	default:
		return 0, false
	}
}

func v6FieldIsI31(ft wasm.FieldType) bool {
	if ft.Storage().Packed() {
		return false
	}
	vt := ft.Storage().Val()
	if vt.Kind() != wasm.ValRef {
		return false
	}
	h := vt.Ref().Heap()
	return h.Kind() == wasm.HeapAbs && h.Abs() == wasm.HeapI31
}

func (f *zT1Body) v6StructFieldIsI31(typeIndex, fieldIndex uint32) bool {
	if f.m == nil {
		return false
	}
	st, ok := f.stagedStructType(typeIndex)
	if !ok || int(fieldIndex) >= len(st.Comp.Fields) {
		return false
	}
	return v6FieldIsI31(st.Comp.Fields[fieldIndex])
}

func (f *zT1Body) v6ArrayElemIsI31(typeIndex uint32) bool {
	if f.m == nil {
		return false
	}
	field, ok := f.stagedArrayType(typeIndex)
	if !ok {
		return false
	}
	return v6FieldIsI31(field)
}

func (f *zT1Body) v6StructFieldOffset(typeIndex, fieldIndex uint32) (uint32, v6types.StorageKind, bool) {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || int(fieldIndex) >= len(layout.FieldLayout) {
		return 0, 0, false
	}
	var off uint32 = v6types.ObjectHeaderSize
	for i := uint32(0); i <= fieldIndex; i++ {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok {
			return 0, 0, false
		}
		align := v6types.StorageAlign(sk)
		size := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		if i == fieldIndex {
			return off, sk, true
		}
		off += size
	}
	return 0, 0, false
}

func (f *zT1Body) v6StructLayout(typeIndex uint32) (size uint32, ptrFree bool, ok bool) {
	layout, found := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !found {
		return 0, false, false
	}
	var off uint32 = v6types.ObjectHeaderSize
	ptrFree = true
	for i, fl := range layout.FieldLayout {
		sk, valid := gcStorageToV6Storage(fl.Storage)
		if !valid {
			return 0, false, false
		}
		if v6types.IsTracedRef(sk) && !f.v6StructFieldIsI31(typeIndex, uint32(i)) {
			ptrFree = false
		}
		align := v6types.StorageAlign(sk)
		sz := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		off += sz
	}
	size = (off + 7) &^ 7
	if size < 8 {
		size = 8
	}
	return size, ptrFree, true
}

// emitV6DirectStructGet lowers struct.get / struct.get_s / struct.get_u
// directly in registers with zero operand-stack flush:
//
//	TESTL ref, ref; JZ trapNull
//	LEA   addr, [R12 + ref*4 + off]   // 1-instruction cage decode + field offset!
//	MOV   dst, [addr]
func (f *zT1Body) emitV6DirectStructGet(typeIndex, fieldIndex, sub uint32) bool {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || sk == v6types.StorageV128 || uint64(off)+uint64(v6types.StorageSize(sk)) > 65536 {
		return false
	}
	size := int(v6types.StorageSize(sk))
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	field, ok := f.stagedStructField(typeIndex, fieldIndex)
	if !ok {
		return false
	}
	vt := field.Storage().Val()
	if field.Storage().Packed() {
		vt = wasm.I32
	}
	mt := v6ValMachineType(vt)
	isTraced := v6types.IsTracedRef(sk)

	f.materializePendingTraps()
	objElem := f.popValue()
	ref := f.materialize(objElem)
	// Zero-extend 32-bit WasmRef and check null (elided in guardMode when off < 64 KiB).
	f.a.MovRegReg32(ref, ref)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(ref, false)
		f.trapIf(condE, trapNullReference)
	}

	addr := f.allocReg(maskOf(ref))
	f.a.LeaScaled(addr, gcCageBaseReg, ref, 2, int32(off))
	f.release(ref)

	if mt.isFloat() {
		x := f.allocFReg(0)
		f.a.FLoadDisp(x, addr, 0, mt == mtF64)
		f.release(addr)
		f.pushFReg(x, mt)
	} else {
		dst := f.allocReg(maskOf(addr))
		signed := sub == 3 // struct.get_s
		wide := mt == mtI64 && size == 8
		f.a.LoadIdx(dst, addr, RSP, 0, size, signed, wide)
		f.release(addr)
		f.pushReg(dst, mt)
		if isTraced {
			f.markTopGCReference()
		}
	}
	f.stats.peep("gc-v6-struct-get-direct")
	return true
}

// emitV6DirectStructSet lowers pointer-free struct.set (scalars & i31ref)
// directly in registers with zero flush and zero write barriers.
// Traced ref fields fall through to v6StructSetShortcut (with SATB + dual-bit card mark).
func (f *zT1Body) emitV6DirectStructSet(typeIndex, fieldIndex uint32) bool {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || sk == v6types.StorageV128 || uint64(off)+uint64(v6types.StorageSize(sk)) > 65536 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6StructFieldIsI31(typeIndex, fieldIndex) {
		return false
	}
	size := int(v6types.StorageSize(sk))
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	field, ok := f.stagedStructField(typeIndex, fieldIndex)
	if !ok {
		return false
	}
	vt := field.Storage().Val()
	if field.Storage().Packed() {
		vt = wasm.I32
	}
	mt := v6ValMachineType(vt)

	f.materializePendingTraps()
	valNode := f.s.back()
	objNode := f.s.prev(f.s.baseOfValentBlock(valNode))
	if objNode.isDeferred() {
		f.materialize(objNode)
	}
	if valNode.isDeferred() {
		if mt.isFloat() {
			f.materializeF(valNode)
		} else {
			f.materialize(valNode)
		}
	}
	if mt.isFloat() {
		fval := f.materializeF(f.popValue())
		f.fpinned = f.fpinned.add(fval)
		ref := f.materialize(f.popValue())
		f.a.MovRegReg32(ref, ref)
		if !f.gcNullGuardElide() {
			f.a.TestSelf(ref, false)
			f.trapIf(condE, trapNullReference)
		}
		addr := f.allocReg(maskOf(ref))
		f.a.LeaScaled(addr, gcCageBaseReg, ref, 2, int32(off))
		f.release(ref)
		f.a.FStoreDisp(addr, 0, fval, mt == mtF64)
		f.release(addr)
		f.fpinned = f.fpinned.remove(fval)
		f.releaseF(fval)
	} else {
		val := f.materialize(f.popValue())
		f.pinned |= maskOf(val)
		ref := f.materialize(f.popValue())
		f.a.MovRegReg32(ref, ref)
		if !f.gcNullGuardElide() {
			f.a.TestSelf(ref, false)
			f.trapIf(condE, trapNullReference)
		}
		addr := f.allocReg(maskOf(ref) | maskOf(val))
		f.a.LeaScaled(addr, gcCageBaseReg, ref, 2, int32(off))
		f.release(ref)
		f.a.StoreIdx(addr, RSP, val, 0, size)
		f.release(addr)
		f.pinned &^= maskOf(val)
		f.release(val)
	}
	f.stats.peep("gc-v6-struct-set-direct")
	return true
}

// emitV6DirectArrayLen lowers array.len directly in registers:
//
//	TESTL ref, ref; JZ trapNull
//	LEA   addr, [R12 + ref*4]
//	MOV   dst, dword [addr + 4]
func (f *zT1Body) emitV6DirectArrayLen() bool {
	f.materializePendingTraps()
	objElem := f.popValue()
	ref := f.materialize(objElem)
	f.a.MovRegReg32(ref, ref)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(ref, false)
		f.trapIf(condE, trapNullReference)
	}
	addr := f.allocReg(maskOf(ref))
	f.a.LeaScaled(addr, gcCageBaseReg, ref, 2, 0)
	f.release(ref)
	dst := f.allocReg(maskOf(addr))
	f.a.Load32(dst, addr, v6types.ArrayLengthOffset)
	f.release(addr)
	f.pushReg(dst, mtI32)
	f.stats.peep("gc-v6-array-len-direct")
	return true
}

// emitV6DirectArrayGet lowers array.get / array.get_s / array.get_u directly
// in registers with zero operand-stack flush.
func (f *zT1Body) emitV6DirectArrayGet(typeIndex, sub uint32) bool {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return false
	}
	size := int(v6types.StorageSize(sk))
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	field, ok := f.stagedArrayType(typeIndex)
	if !ok {
		return false
	}
	vt := field.Storage().Val()
	if field.Storage().Packed() {
		vt = wasm.I32
	}
	mt := v6ValMachineType(vt)
	isTraced := v6types.IsTracedRef(sk)

	f.materializePendingTraps()
	idxNode := f.s.back()
	objNode := f.s.prev(f.s.baseOfValentBlock(idxNode))
	if objNode.isDeferred() {
		f.materialize(objNode)
	}
	if idxNode.isDeferred() {
		f.materialize(idxNode)
	}
	idx := f.materialize(f.popValue())
	f.pinned |= maskOf(idx)
	ref := f.materialize(f.popValue())
	f.a.MovRegReg32(ref, ref)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(ref, false)
		f.trapIf(condE, trapNullReference)
	}

	base := f.allocReg(maskOf(ref) | maskOf(idx))
	f.a.LeaScaled(base, gcCageBaseReg, ref, 2, 0)
	f.release(ref)

	// Zero-extend idx and bounds-check against [base + 4].
	f.a.MovRegReg32(idx, idx)
	lenReg := f.allocReg(maskOf(base) | maskOf(idx))
	f.a.Load32(lenReg, base, v6types.ArrayLengthOffset)
	f.a.Cmp32(idx, lenReg)
	f.trapIf(condAE, trapBuiltin)
	f.release(lenReg)

	// Compute element address in base = base + 8 + idx*size.
	var scale uint8
	switch size {
	case 1:
		scale = 0
	case 2:
		scale = 1
	case 4:
		scale = 2
	case 8:
		scale = 3
	}
	f.a.LeaScaled(base, base, idx, scale, v6types.ArrayPayloadOffset)
	f.pinned &^= maskOf(idx)
	f.release(idx)

	if mt.isFloat() {
		x := f.allocFReg(0)
		f.a.FLoadDisp(x, base, 0, mt == mtF64)
		f.release(base)
		f.pushFReg(x, mt)
	} else {
		dst := f.allocReg(maskOf(base))
		signed := sub == 12 // array.get_s
		wide := mt == mtI64 && size == 8
		f.a.LoadIdx(dst, base, RSP, 0, size, signed, wide)
		f.release(base)
		f.pushReg(dst, mt)
		if isTraced {
			f.markTopGCReference()
		}
	}
	f.stats.peep("gc-v6-array-get-direct")
	return true
}

// emitV6DirectArraySet lowers pointer-free array.set (scalars & i31ref)
// directly in registers with zero flush and zero write barriers.
func (f *zT1Body) emitV6DirectArraySet(typeIndex uint32) bool {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
		return false
	}
	size := int(v6types.StorageSize(sk))
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	field, ok := f.stagedArrayType(typeIndex)
	if !ok {
		return false
	}
	vt := field.Storage().Val()
	if field.Storage().Packed() {
		vt = wasm.I32
	}
	mt := v6ValMachineType(vt)

	var scale uint8
	switch size {
	case 1:
		scale = 0
	case 2:
		scale = 1
	case 4:
		scale = 2
	case 8:
		scale = 3
	}

	f.materializePendingTraps()
	valNode := f.s.back()
	idxNode := f.s.prev(f.s.baseOfValentBlock(valNode))
	objNode := f.s.prev(f.s.baseOfValentBlock(idxNode))
	if objNode.isDeferred() {
		f.materialize(objNode)
	}
	if idxNode.isDeferred() {
		f.materialize(idxNode)
	}
	if valNode.isDeferred() {
		if mt.isFloat() {
			f.materializeF(valNode)
		} else {
			f.materialize(valNode)
		}
	}

	if mt.isFloat() {
		fval := f.materializeF(f.popValue())
		f.fpinned = f.fpinned.add(fval)
		idx := f.materialize(f.popValue())
		f.pinned |= maskOf(idx)
		ref := f.materialize(f.popValue())
		f.a.MovRegReg32(ref, ref)
		if !f.gcNullGuardElide() {
			f.a.TestSelf(ref, false)
			f.trapIf(condE, trapNullReference)
		}
		base := f.allocReg(maskOf(ref) | maskOf(idx))
		f.a.LeaScaled(base, gcCageBaseReg, ref, 2, 0)
		f.release(ref)
		f.a.MovRegReg32(idx, idx)
		lenReg := f.allocReg(maskOf(base) | maskOf(idx))
		f.a.Load32(lenReg, base, v6types.ArrayLengthOffset)
		f.a.Cmp32(idx, lenReg)
		f.trapIf(condAE, trapBuiltin)
		f.release(lenReg)
		f.a.LeaScaled(base, base, idx, scale, v6types.ArrayPayloadOffset)
		f.pinned &^= maskOf(idx)
		f.release(idx)
		f.a.FStoreDisp(base, 0, fval, mt == mtF64)
		f.release(base)
		f.fpinned = f.fpinned.remove(fval)
		f.releaseF(fval)
	} else {
		val := f.materialize(f.popValue())
		f.pinned |= maskOf(val)
		idx := f.materialize(f.popValue())
		f.pinned |= maskOf(idx)
		ref := f.materialize(f.popValue())
		f.a.MovRegReg32(ref, ref)
		if !f.gcNullGuardElide() {
			f.a.TestSelf(ref, false)
			f.trapIf(condE, trapNullReference)
		}
		base := f.allocReg(maskOf(ref) | maskOf(idx) | maskOf(val))
		f.a.LeaScaled(base, gcCageBaseReg, ref, 2, 0)
		f.release(ref)
		f.a.MovRegReg32(idx, idx)
		lenReg := f.allocReg(maskOf(base) | maskOf(idx) | maskOf(val))
		f.a.Load32(lenReg, base, v6types.ArrayLengthOffset)
		f.a.Cmp32(idx, lenReg)
		f.trapIf(condAE, trapBuiltin)
		f.release(lenReg)
		f.a.LeaScaled(base, base, idx, scale, v6types.ArrayPayloadOffset)
		f.pinned &^= maskOf(idx)
		f.release(idx)
		f.a.StoreIdx(base, RSP, val, 0, size)
		f.release(base)
		f.pinned &^= maskOf(val)
		f.release(val)
	}
	f.stats.peep("gc-v6-array-set-direct")
	return true
}

// --- Post-flush callHostImport shortcuts (all caller-saved regs RAX,RCX,RDX,RSI,RDI,R8..R11 free!) ---
// At entry to these shortcuts:
//   - R8 holds the HostCtrlFrame pointer (`[RBX - offCustomCtx]`).
//   - All call args have been written to `[R8 + hcArgs + i*8]`.
//   - R12 = CAGE_BASE, R13 = MUTATOR_CTX.
//   - On success: write result (if any) to `[R8 + hcResults]` and JMP to `done` (returned).
//   - On cold fallback (nursery full, Poll!=0, null/OOB trap, SATB full): fall through to Go trampoline.

// v6EmitCardMark marks the dual-bit card (0x03) for slotAddr in `slotReg`,
// clobbering `tmp`.
//
//	cardAddr = CAGE_BASE - CardTableSize + ((slotAddr - CAGE_BASE) >> 9)
func (f *zT1Fn) v6EmitCardMark(slotReg, tmp Reg) {
	f.a.MovReg64(tmp, slotReg)
	f.a.AluRR(0x29, tmp, gcCageBaseReg, true)  // tmp = slotAddr - CAGE_BASE
	f.a.ShiftImm(5, tmp, cage.CardShift, true) // tmp >>= 9
	// Store byte 0x03 at [R12 + tmp - CardTableSize].
	f.a.StoreImmIdx(gcCageBaseReg, tmp, -int32(cage.CardTableSize), int32(cage.CardBothDirty), 1)
}

// v6StructAllocShortcut emits the inline nursery bump allocator for struct.new
// (size <= 256B, up to 16 fields).
func (f *zT1Body) v6StructAllocShortcut(typeIndex uint32) int {
	if typeIndex > 4095 {
		return -1
	}
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 256 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || len(layout.FieldLayout) > 16 {
		return -1
	}
	var fieldOffs [16]uint32
	var fieldSizes [16]int
	var off uint32 = v6types.ObjectHeaderSize
	for i, fl := range layout.FieldLayout {
		sk, valid := gcStorageToV6Storage(fl.Storage)
		if !valid || sk == v6types.StorageV128 {
			return -1
		}
		align := v6types.StorageAlign(sk)
		sz := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		fieldOffs[i] = off
		fieldSizes[i] = int(sz)
		off += sz
	}

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	// Guard R13 != nil.
	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))

	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	// RAX = AllocPtr, RDX = AllocPtr + size, RCX = AllocLimit.
	f.a.Load64(RAX, gcMutatorCtxReg, ptrOff)
	f.a.LeaDisp(RDX, RAX, int32(size))
	f.a.Load64(RCX, gcMutatorCtxReg, limOff)
	f.a.Cmp64(RDX, RCX)
	cold(f.a.JccPlaceholder(condA))

	// Load 4-byte HeaderWord into RSI.
	f.a.Load64(RDI, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.a.Load32(RSI, RDI, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.a.Load64(RDI, RDI, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.a.Load32(RSI, RDI, int32(typeIndex*4))
	}

	// Commit bump cursor & write 4-byte HeaderWord.
	f.a.Store64(gcMutatorCtxReg, ptrOff, RDX)
	f.a.Store32(RAX, 0, RSI)

	// Store fields from [R8 + hcArgs + i*8].
	for i := range layout.FieldLayout {
		foff := int32(fieldOffs[i])
		switch fieldSizes[i] {
		case 1:
			f.a.Load32(RCX, R8, hcArgs+int32(i)*8)
			f.a.StoreIdx(RAX, RSP, RCX, foff, 1)
		case 2:
			f.a.Load32(RCX, R8, hcArgs+int32(i)*8)
			f.a.StoreIdx(RAX, RSP, RCX, foff, 2)
		case 4:
			f.a.Load32(RCX, R8, hcArgs+int32(i)*8)
			f.a.Store32(RAX, foff, RCX)
		case 8:
			f.a.Load64(RCX, R8, hcArgs+int32(i)*8)
			f.a.Store64(RAX, foff, RCX)
		}
	}

	// Encode WasmRef = (RAX - R12) >> 2 into [R8 + hcResults].
	f.a.AluRR(0x29, RAX, gcCageBaseReg, true)
	f.a.ShiftImm(5, RAX, 2, true)
	f.a.Store64(R8, hcResults, RAX)
	done := f.a.JmpPlaceholder()

	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-alloc")
	return done
}

// v6StructAllocDefaultShortcut emits the inline nursery bump allocator for
// struct.new_default (size <= 256B).
func (f *zT1Body) v6StructAllocDefaultShortcut(typeIndex uint32) int {
	if typeIndex > 4095 {
		return -1
	}
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 256 {
		return -1
	}

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))

	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	f.a.Load64(RAX, gcMutatorCtxReg, ptrOff)
	f.a.LeaDisp(RDX, RAX, int32(size))
	f.a.Load64(RCX, gcMutatorCtxReg, limOff)
	f.a.Cmp64(RDX, RCX)
	cold(f.a.JccPlaceholder(condA))

	f.a.Load64(RDI, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.a.Load32(RSI, RDI, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.a.Load64(RDI, RDI, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.a.Load32(RSI, RDI, int32(typeIndex*4))
	}

	f.a.Store64(gcMutatorCtxReg, ptrOff, RDX)
	// Zero 8-byte words then write 4-byte HeaderWord.
	f.a.Xor32(RCX, RCX)
	for off := uint32(0); off < size; off += 8 {
		f.a.Store64(RAX, int32(off), RCX)
	}
	f.a.Store32(RAX, 0, RSI)

	f.a.AluRR(0x29, RAX, gcCageBaseReg, true)
	f.a.ShiftImm(5, RAX, 2, true)
	f.a.Store64(R8, hcResults, RAX)
	done := f.a.JmpPlaceholder()

	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-alloc-default")
	return done
}

// v6ArrayAllocDefaultShortcut emits the inline nursery bump allocator for
// array.new_default (len in [R8 + hcArgs], size <= 8192B).
func (f *zT1Body) v6ArrayAllocDefaultShortcut(typeIndex uint32) int {
	if typeIndex > 4095 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift byte
	switch elemSize {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return -1
	}
	ptrFree := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIndex)
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / elemSize)

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))

	// RCX = uint32(len) from [R8 + hcArgs].
	f.a.Load32(RCX, R8, hcArgs)
	f.a.MovImm32(RDX, int32(maxLen))
	f.a.Cmp64(RCX, RDX)
	cold(f.a.JccPlaceholder(condA))

	// RDX = Align8(8 + len * elemSize).
	f.a.MovReg64(RDX, RCX)
	if shift > 0 {
		f.a.ShiftImm(4, RDX, shift, true) // SHL
	}
	f.a.AluRI(0, RDX, v6types.ArrayPayloadOffset+7, true) // ADD
	f.a.AluRI(4, RDX, ^int32(7), true)                    // AND ~7

	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	f.a.Load64(RAX, gcMutatorCtxReg, ptrOff)
	f.a.Add64(RDX, RAX) // RDX = newPtr
	f.a.Load64(RSI, gcMutatorCtxReg, limOff)
	f.a.Cmp64(RDX, RSI)
	cold(f.a.JccPlaceholder(condA))

	// Load 4-byte HeaderWord into RSI.
	f.a.Load64(RDI, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.a.Load32(RSI, RDI, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.a.Load64(RDI, RDI, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.a.Load32(RSI, RDI, int32(typeIndex*4))
	}

	// Commit bump cursor & write HeaderWord + Length (RCX = len).
	f.a.Store64(gcMutatorCtxReg, ptrOff, RDX)
	f.a.Store32(RAX, 0, RSI)
	f.a.Store32(RAX, v6types.ArrayLengthOffset, RCX)

	// Encode WasmRef into [R8 + hcResults] before zero loop clobbers RAX.
	f.a.MovReg64(RSI, RAX)
	f.a.AluRR(0x29, RSI, gcCageBaseReg, true)
	f.a.ShiftImm(5, RSI, 2, true)
	f.a.Store64(R8, hcResults, RSI)

	// Zero payload [RAX+8 .. RDX) 8 bytes at a time.
	f.a.LeaDisp(RAX, RAX, v6types.ArrayPayloadOffset)
	f.a.Xor32(RCX, RCX)
	f.a.Cmp64(RAX, RDX)
	skipZero := f.a.JccPlaceholder(condAE)
	zeroLoop := f.a.Len()
	f.a.Store64(RAX, 0, RCX)
	f.a.AluRI(0, RAX, 8, true)
	f.a.Cmp64(RAX, RDX)
	f.a.PatchRel32(f.a.JccPlaceholder(condB), zeroLoop)
	f.a.PatchRel32(skipZero, f.a.Len())

	done := f.a.JmpPlaceholder()
	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-alloc-default")
	return done
}

// v6ArrayAllocUniformShortcut emits the inline nursery bump allocator for
// array.new (initVal in [R8 + hcArgs], len in [R8 + hcArgs + 8], size <= 8192B).
func (f *zT1Body) v6ArrayAllocUniformShortcut(typeIndex uint32) int {
	if typeIndex > 4095 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift byte
	switch elemSize {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return -1
	}
	ptrFree := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIndex)
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / elemSize)

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))

	// RCX = uint32(len) from [R8 + hcArgs + 8].
	f.a.Load32(RCX, R8, hcArgs+8)
	f.a.MovImm32(RDX, int32(maxLen))
	f.a.Cmp64(RCX, RDX)
	cold(f.a.JccPlaceholder(condA))

	// RDX = Align8(8 + len * elemSize).
	f.a.MovReg64(RDX, RCX)
	if shift > 0 {
		f.a.ShiftImm(4, RDX, shift, true)
	}
	f.a.AluRI(0, RDX, v6types.ArrayPayloadOffset+7, true)
	f.a.AluRI(4, RDX, ^int32(7), true)

	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	f.a.Load64(RAX, gcMutatorCtxReg, ptrOff)
	f.a.Add64(RDX, RAX)
	f.a.Load64(RSI, gcMutatorCtxReg, limOff)
	f.a.Cmp64(RDX, RSI)
	cold(f.a.JccPlaceholder(condA))

	// Load 4-byte HeaderWord into RSI.
	f.a.Load64(RDI, RBX, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.a.Load32(RSI, RDI, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.a.Load64(RDI, RDI, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.a.Load32(RSI, RDI, int32(typeIndex*4))
	}

	// Commit bump cursor & write HeaderWord + Length (RCX = len).
	f.a.Store64(gcMutatorCtxReg, ptrOff, RDX)
	f.a.Store32(RAX, 0, RSI)
	f.a.Store32(RAX, v6types.ArrayLengthOffset, RCX)

	// Encode WasmRef into [R8 + hcResults].
	f.a.MovReg64(RSI, RAX)
	f.a.AluRR(0x29, RSI, gcCageBaseReg, true)
	f.a.ShiftImm(5, RSI, 2, true)
	f.a.Store64(R8, hcResults, RSI)

	// Fill RCX elements at [RAX + 8] with initVal in RDI.
	f.a.TestSelf(RCX, false)
	skipFill := f.a.JccPlaceholder(condE)
	f.a.LeaDisp(RAX, RAX, v6types.ArrayPayloadOffset)
	if elemSize == 8 {
		f.a.Load64(RDI, R8, hcArgs)
	} else {
		f.a.Load32(RDI, R8, hcArgs)
	}
	fillLoop := f.a.Len()
	switch elemSize {
	case 1:
		f.a.StoreIdx(RAX, RSP, RDI, 0, 1)
	case 2:
		f.a.StoreIdx(RAX, RSP, RDI, 0, 2)
	case 4:
		f.a.Store32(RAX, 0, RDI)
	case 8:
		f.a.Store64(RAX, 0, RDI)
	}
	f.a.AluRI(0, RAX, int32(elemSize), true)
	f.a.Dec(RCX, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), fillLoop)
	f.a.PatchRel32(skipFill, f.a.Len())

	done := f.a.JmpPlaceholder()
	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-alloc-uniform")
	return done
}

// v6StructSetShortcut emits the v6 inline traced-ref struct.set fast path
// (args: [hcArgs+0]=ref, [hcArgs+8]=val) with inline SATB check + branchless
// dual-bit card mark (0x03). Falls back to Go helper if null or SATB buffer full.
func (f *zT1Body) v6StructSetShortcut(typeIndex, fieldIndex uint32) int {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || sk != v6types.StorageGCWord || uint64(off)+uint64(v6types.StorageSize(sk)) > 65536 {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	// Guard R13 != nil and ref != 0.
	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))
	f.a.Load32(RAX, R8, hcArgs)
	f.a.TestSelf(RAX, false)
	cold(f.a.JccPlaceholder(condE))

	// RDX = slotAddr = R12 + (ref << 2) + off.
	f.a.LeaScaled(RDX, gcCageBaseReg, RAX, 2, int32(off))

	// If MarkActive != 0, inline Yuasa SATB append of oldVal (fallback if buffer full).
	f.a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive), 0)
	skipSATB := f.a.JccPlaceholder(condE)
	f.a.Load32(RCX, RDX, 0) // oldVal
	f.a.TestSelf(RCX, false)
	skipNullOld := f.a.JccPlaceholder(condE)
	f.a.Load64(RSI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
	f.a.Load64(RDI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
	f.a.Cmp64(RSI, RDI)
	cold(f.a.JccPlaceholder(condAE))
	f.a.Store32(RSI, 0, RCX)
	f.a.AluRI(0, RSI, 4, true)
	f.a.Store64(gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur), RSI)
	f.a.PatchRel32(skipNullOld, f.a.Len())
	f.a.PatchRel32(skipSATB, f.a.Len())

	// Perform store and branchless dual-bit card mark (0x03).
	f.a.Load32(RCX, R8, hcArgs+8)
	f.a.Store32(RDX, 0, RCX)
	f.v6EmitCardMark(RDX, RSI)
	done := f.a.JmpPlaceholder()

	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-set-ref")
	return done
}

// v6ArraySetShortcut emits the v6 inline traced-ref array.set fast path
// (args: [hcArgs+0]=ref, [hcArgs+8]=idx, [hcArgs+16]=val) with inline SATB
// check + branchless dual-bit card mark (0x03).
func (f *zT1Body) v6ArraySetShortcut(typeIndex uint32) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk != v6types.StorageGCWord {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	f.a.TestSelf(gcMutatorCtxReg, true)
	cold(f.a.JccPlaceholder(condE))
	f.a.Load32(RAX, R8, hcArgs)
	f.a.TestSelf(RAX, false)
	cold(f.a.JccPlaceholder(condE))

	// RDX = objBase = R12 + (ref << 2).
	f.a.LeaScaled(RDX, gcCageBaseReg, RAX, 2, 0)
	// Bounds check idx against [RDX + 4].
	f.a.Load32(RSI, R8, hcArgs+8)
	f.a.Load32(RCX, RDX, v6types.ArrayLengthOffset)
	f.a.Cmp32(RSI, RCX)
	cold(f.a.JccPlaceholder(condAE))
	// RDX = slotAddr = RDX + 8 + idx*4.
	f.a.LeaScaled(RDX, RDX, RSI, 2, v6types.ArrayPayloadOffset)

	f.a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive), 0)
	skipSATB := f.a.JccPlaceholder(condE)
	f.a.Load32(RCX, RDX, 0)
	f.a.TestSelf(RCX, false)
	skipNullOld := f.a.JccPlaceholder(condE)
	f.a.Load64(RSI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
	f.a.Load64(RDI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
	f.a.Cmp64(RSI, RDI)
	cold(f.a.JccPlaceholder(condAE))
	f.a.Store32(RSI, 0, RCX)
	f.a.AluRI(0, RSI, 4, true)
	f.a.Store64(gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur), RSI)
	f.a.PatchRel32(skipNullOld, f.a.Len())
	f.a.PatchRel32(skipSATB, f.a.Len())

	f.a.Load32(RCX, R8, hcArgs+16)
	f.a.Store32(RDX, 0, RCX)
	f.v6EmitCardMark(RDX, RSI)
	done := f.a.JmpPlaceholder()

	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-set-ref")
	return done
}

func resolveV6SuperTypeIdx(m *wasm.Module, ownerFlatIdx uint32, idx wasm.TypeIdx) uint32 {
	if !idx.Rec {
		return idx.Index
	}
	base := uint32(0)
	for i := range m.Types {
		n := uint32(len(m.Types[i].SubTypes))
		if ownerFlatIdx < base+n {
			return base + idx.Index
		}
		base += n
	}
	return idx.Index
}

func (f *zT1Body) v6TypeSuperDepth(typeIndex uint32) (depth int, isFinal bool, ok bool) {
	if f.m == nil {
		return 0, false, false
	}
	st, ok := f.m.TypeSubType(typeIndex)
	if !ok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
		return 0, false, false
	}
	isFinal = st.Final
	curIdx := typeIndex
	cur := st
	for len(cur.Supers) > 0 && depth < gc.NativeInstanceViewV6SuperDisplayMaxDepth {
		depth++
		nextIdx := resolveV6SuperTypeIdx(f.m, curIdx, cur.Supers[0])
		next, nok := f.m.TypeSubType(nextIdx)
		if !nok {
			return 0, false, false
		}
		curIdx = nextIdx
		cur = next
	}
	if len(cur.Supers) > 0 {
		return gc.NativeInstanceViewV6SuperDisplayMaxDepth, isFinal, true
	}
	return depth, isFinal, true
}

// emitV6DirectRefTest lowers v6 ref.test / ref.test null in registers for
// abstract types (i31, none, struct, array, eq, any) and concrete struct/array
// types (final or non-final up to supertype depth 15 via V6SuperDisplay).
func (f *zT1Body) emitV6DirectRefTest(heap int64, nullable bool) bool {
	isConcrete := false
	needSubtype := false
	targetDepth := 0
	if heap >= 0 {
		if uint32(heap) > 4095 {
			return false
		}
		depth, isFinal, ok := f.v6TypeSuperDepth(uint32(heap))
		if !ok {
			return false
		}
		if !isFinal && depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
			return false
		}
		isConcrete = true
		needSubtype = !isFinal
		targetDepth = depth
	} else if heap != -20 && heap != -15 && heap != -21 && heap != -22 && heap != -18 {
		return false
	}

	f.materializePendingTraps()
	ref := f.materialize(f.popValue())
	res := f.allocReg(maskOf(ref))

	switch {
	case heap == -15: // none
		if nullable {
			f.a.TestSelf(ref, true)
			f.a.SetccReg(condE, res)
		} else {
			f.a.Xor32(res, res)
		}
		f.release(ref)
		f.pushReg(res, mtI32)
		f.stats.peep("gc-v6-ref-test-direct")
		return true

	case heap == -18: // any
		if nullable {
			f.a.MovImm32(res, 1)
		} else {
			f.a.TestSelf(ref, true)
			f.a.SetccReg(condNE, res)
		}
		f.release(ref)
		f.pushReg(res, mtI32)
		f.stats.peep("gc-v6-ref-test-direct")
		return true

	case heap == -20: // i31: upper 32 bits == 0 && (ref & 1) != 0 (or ref == 0 if nullable)
		tmp := f.allocReg(maskOf(ref) | maskOf(res))
		f.a.MovRegReg32(res, ref)
		f.a.AluRI(4, res, 1, false)
		f.a.MovReg64(tmp, ref)
		f.a.ShiftImm(5, tmp, 32, true)
		f.a.TestSelf(tmp, false)
		f.a.SetccReg(condE, tmp)
		f.a.And32(res, tmp)
		if nullable {
			f.a.TestSelf(ref, true)
			f.a.SetccReg(condE, tmp)
			f.a.Or32(res, tmp)
		}
		f.release(tmp)
		f.release(ref)
		f.pushReg(res, mtI32)
		f.stats.peep("gc-v6-ref-test-direct")
		return true
	}

	// Concrete final/non-final struct/array OR abstract struct (-21) / array (-22).
	// Allocate ALL scratch registers BEFORE emitting any conditional jump so
	// regalloc evictions/spills always dominate every post-join path.
	tmp := f.allocReg(maskOf(ref) | maskOf(res))
	var viewReg, hdrReg Reg
	if isConcrete {
		viewReg = f.allocReg(maskOf(ref) | maskOf(res) | maskOf(tmp))
		if needSubtype {
			hdrReg = f.allocReg(maskOf(ref) | maskOf(res) | maskOf(tmp) | maskOf(viewReg))
		}
	}
	f.a.Xor32(res, res)
	var doneSites []int

	// Null check (full 64-bit).
	f.a.TestSelf(ref, true)
	isNull := f.a.JccPlaceholder(condE)

	// Reject 64-bit host externref handles (non-zero upper 32 bits).
	f.a.MovReg64(tmp, ref)
	f.a.ShiftImm(5, tmp, 32, true)
	f.a.TestSelf(tmp, false)
	doneSites = append(doneSites, f.a.JccPlaceholder(condNE))

	// Reject i31 ((ref & 1) != 0).
	f.a.TestImm8(ref, 1)
	doneSites = append(doneSites, f.a.JccPlaceholder(condNE))

	// Reject extern handles: uint32(ref - HeapRefMin) >= ExternValBase - HeapRefMin.
	f.a.MovRegReg32(tmp, ref)
	f.a.AluRI(5, tmp, int32(v6types.HeapRefMin), false) // SUB
	heapRange := uint32(v6types.ExternValBase - v6types.HeapRefMin)
	f.a.AluRI(7, tmp, int32(heapRange), false) // CMP
	doneSites = append(doneSites, f.a.JccPlaceholder(condAE))

	// Load 4-byte object header from [R12 + ref*4].
	f.a.LeaScaled(tmp, gcCageBaseReg, ref, 2, 0)
	f.a.Load32(tmp, tmp, 0)

	if isConcrete {
		// Compare 24-bit TypeID: (header >> 8) == (wantHeader >> 8).
		f.a.ShiftImm(5, tmp, 8, false)
		f.a.Load64(viewReg, RBX, -int32(abi.GCNativeViewPtrOffset))
		typeIndex := uint32(heap)
		if !needSubtype {
			if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.a.Load32(viewReg, viewReg, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.a.Load64(viewReg, viewReg, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.a.Load32(viewReg, viewReg, int32(typeIndex*4))
			}
			f.a.ShiftImm(5, viewReg, 8, false)
			f.a.Cmp32(tmp, viewReg)
			f.a.SetccReg(condE, res)
		} else {
			if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.a.Load32(hdrReg, viewReg, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.a.Load64(hdrReg, viewReg, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.a.Load32(hdrReg, hdrReg, int32(typeIndex*4))
			}
			f.a.ShiftImm(5, hdrReg, 8, false)
			f.a.Cmp32(tmp, hdrReg)
			exactHit := f.a.JccPlaceholder(condE)
			// Subtype display check: tmp = objTypeID, hdrReg = targetTypeID, viewReg = view.
			// Reuse res temporarily for len load, then MOV res, 0 (flag-preserving!) before JAE.
			f.a.Load32(res, viewReg, gc.NativeInstanceViewV6SuperDisplayLenOffset)
			f.a.Cmp32(tmp, res)
			f.a.MovImm32(res, 0)
			doneSites = append(doneSites, f.a.JccPlaceholder(condAE))
			f.a.Load64(viewReg, viewReg, gc.NativeInstanceViewV6SuperDisplayOffset)
			f.a.ShiftImm(4, tmp, 6, true) // objTypeID * 64
			f.a.Add64(viewReg, tmp)
			f.a.Load32(tmp, viewReg, int32(targetDepth*4))
			f.a.Cmp32(tmp, hdrReg)
			f.a.SetccReg(condE, res)
			subDone := f.a.JmpPlaceholder()
			f.a.PatchRel32(exactHit, f.a.Len())
			f.a.MovImm32(res, 1)
			f.a.PatchRel32(subDone, f.a.Len())
		}
	} else {
		// Abstract struct (-21) vs array (-22): check HeaderFlagIsArray bit.
		f.a.TestImm8(tmp, byte(v6types.HeaderFlagIsArray))
		if heap == -21 {
			f.a.SetccReg(condE, res)
		} else {
			f.a.SetccReg(condNE, res)
		}
	}
	doneNonNull := f.a.JmpPlaceholder()

	f.a.PatchRel32(isNull, f.a.Len())
	if nullable {
		f.a.MovImm32(res, 1)
	}
	end := f.a.Len()
	f.a.PatchRel32(doneNonNull, end)
	for _, s := range doneSites {
		f.a.PatchRel32(s, end)
	}
	if isConcrete {
		if needSubtype {
			f.release(hdrReg)
		}
		f.release(viewReg)
	}
	f.release(tmp)
	f.release(ref)
	f.pushReg(res, mtI32)
	f.stats.peep("gc-v6-ref-test-direct")
	return true
}

// emitV6DirectRefCast lowers v6 ref.cast / ref.cast null in registers for
// abstract types (i31, none, struct, array, any) and concrete struct/array types
// (final or non-final up to supertype depth 15 via V6SuperDisplay).
func (f *zT1Body) emitV6DirectRefCast(heap int64, nullable bool) bool {
	isConcrete := false
	needSubtype := false
	targetDepth := 0
	if heap >= 0 {
		if uint32(heap) > 4095 {
			return false
		}
		depth, isFinal, ok := f.v6TypeSuperDepth(uint32(heap))
		if !ok {
			return false
		}
		if !isFinal && depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
			return false
		}
		isConcrete = true
		needSubtype = !isFinal
		targetDepth = depth
	} else if heap != -20 && heap != -15 && heap != -21 && heap != -22 && heap != -18 {
		return false
	}

	f.materializePendingTraps()
	ref := f.materialize(f.popValue())

	switch {
	case heap == -18: // any
		if !nullable {
			f.a.TestSelf(ref, true)
			f.trapIf(condE, trapCastFailure)
		}
		f.pushReg(ref, mtI64)
		f.markTopGCReference()
		f.stats.peep("gc-v6-ref-cast-direct")
		return true

	case heap == -15: // none
		if nullable {
			f.a.TestSelf(ref, true)
			f.trapIf(condNE, trapCastFailure)
		} else {
			f.trapAlways(trapCastFailure)
		}
		f.pushReg(ref, mtI64)
		f.markTopGCReference()
		f.stats.peep("gc-v6-ref-cast-direct")
		return true

	case heap == -20: // i31
		tmp := f.allocReg(maskOf(ref))
		doneNull := -1
		f.a.TestSelf(ref, true)
		if nullable {
			doneNull = f.a.JccPlaceholder(condE)
		} else {
			f.trapIf(condE, trapCastFailure)
		}
		f.a.MovReg64(tmp, ref)
		f.a.ShiftImm(5, tmp, 32, true)
		f.a.TestSelf(tmp, false)
		f.trapIf(condNE, trapCastFailure)
		f.a.TestImm8(ref, 1)
		f.trapIf(condE, trapCastFailure)
		if doneNull >= 0 {
			f.a.PatchRel32(doneNull, f.a.Len())
		}
		f.release(tmp)
		f.pushReg(ref, mtI64)
		f.markTopGCReference()
		f.stats.peep("gc-v6-ref-cast-direct")
		return true
	}

	// Concrete final/non-final struct/array OR abstract struct (-21) / array (-22).
	// Allocate ALL scratch registers BEFORE emitting any conditional jump.
	tmp := f.allocReg(maskOf(ref))
	var viewReg, hdrReg, lenReg Reg
	if isConcrete {
		viewReg = f.allocReg(maskOf(ref) | maskOf(tmp))
		if needSubtype {
			hdrReg = f.allocReg(maskOf(ref) | maskOf(tmp) | maskOf(viewReg))
			lenReg = f.allocReg(maskOf(ref) | maskOf(tmp) | maskOf(viewReg) | maskOf(hdrReg))
		}
	}
	doneNull := -1
	f.a.TestSelf(ref, true)
	if nullable {
		doneNull = f.a.JccPlaceholder(condE)
	} else {
		f.trapIf(condE, trapCastFailure)
	}
	// Reject 64-bit host externref handles (non-zero upper 32 bits).
	f.a.MovReg64(tmp, ref)
	f.a.ShiftImm(5, tmp, 32, true)
	f.a.TestSelf(tmp, false)
	f.trapIf(condNE, trapCastFailure)

	f.a.TestImm8(ref, 1)
	f.trapIf(condNE, trapCastFailure)

	f.a.MovRegReg32(tmp, ref)
	f.a.AluRI(5, tmp, int32(v6types.HeapRefMin), false)
	heapRange := uint32(v6types.ExternValBase - v6types.HeapRefMin)
	f.a.AluRI(7, tmp, int32(heapRange), false)
	f.trapIf(condAE, trapCastFailure)

	f.a.LeaScaled(tmp, gcCageBaseReg, ref, 2, 0)
	f.a.Load32(tmp, tmp, 0)

	if isConcrete {
		f.a.ShiftImm(5, tmp, 8, false)
		f.a.Load64(viewReg, RBX, -int32(abi.GCNativeViewPtrOffset))
		typeIndex := uint32(heap)
		if !needSubtype {
			if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.a.Load32(viewReg, viewReg, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.a.Load64(viewReg, viewReg, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.a.Load32(viewReg, viewReg, int32(typeIndex*4))
			}
			f.a.ShiftImm(5, viewReg, 8, false)
			f.a.Cmp32(tmp, viewReg)
			f.trapIf(condNE, trapCastFailure)
		} else {
			if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.a.Load32(hdrReg, viewReg, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.a.Load64(hdrReg, viewReg, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.a.Load32(hdrReg, hdrReg, int32(typeIndex*4))
			}
			f.a.ShiftImm(5, hdrReg, 8, false)
			f.a.Cmp32(tmp, hdrReg)
			exactHit := f.a.JccPlaceholder(condE)
			f.a.Load32(lenReg, viewReg, gc.NativeInstanceViewV6SuperDisplayLenOffset)
			f.a.Cmp32(tmp, lenReg)
			f.trapIf(condAE, trapCastFailure)
			f.a.Load64(viewReg, viewReg, gc.NativeInstanceViewV6SuperDisplayOffset)
			f.a.ShiftImm(4, tmp, 6, true) // objTypeID * 64
			f.a.Add64(viewReg, tmp)
			f.a.Load32(tmp, viewReg, int32(targetDepth*4))
			f.a.Cmp32(tmp, hdrReg)
			f.trapIf(condNE, trapCastFailure)
			f.a.PatchRel32(exactHit, f.a.Len())
		}
	} else {
		f.a.TestImm8(tmp, byte(v6types.HeaderFlagIsArray))
		if heap == -21 {
			f.trapIf(condNE, trapCastFailure)
		} else {
			f.trapIf(condE, trapCastFailure)
		}
	}
	if doneNull >= 0 {
		f.a.PatchRel32(doneNull, f.a.Len())
	}
	if isConcrete {
		if needSubtype {
			f.release(lenReg)
			f.release(hdrReg)
		}
		f.release(viewReg)
	}
	f.release(tmp)
	f.pushReg(ref, mtI64)
	f.markTopGCReference()
	f.stats.peep("gc-v6-ref-cast-direct")
	return true
}

// emitV6DirectArrayFill lowers scalar (non-traced, integer) array.fill directly
// in registers on AMD64 with zero flush and zero Go park.
func (f *zT1Body) emitV6DirectArrayFill(typeIndex uint32) bool {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || sk == v6types.StorageF32 || sk == v6types.StorageF64 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
		return false
	}
	size := int(v6types.StorageSize(sk))
	var scale uint8
	switch size {
	case 1:
		scale = 0
	case 2:
		scale = 1
	case 4:
		scale = 2
	case 8:
		scale = 3
	default:
		return false
	}

	// Ensure at least 5 unpinned allocatable GPRs are available (4 operands + 1
	// scratch) without triggering regExhausted under high local pin pressure.
	var availMask regMask
	for _, r := range gpAlloc {
		availMask |= maskOf(r)
	}
	availMask &^= f.reserved | f.pinned | f.pinnedLocalMask
	if bits.OnesCount32(uint32(availMask)) < 5 {
		return false
	}

	// Stack args: arr, d (offset), val, n (count).
	// Materialize pending traps and any deferred/load operands in left-to-right
	// Wasm order before popping one operand at a time so remaining operands stay
	// on f.s (preserving spill slots and stLocalReg/stMemRef borrows).
	f.materializePendingTraps()
	nNode := f.s.back()
	valNode := f.s.prev(f.s.baseOfValentBlock(nNode))
	dNode := f.s.prev(f.s.baseOfValentBlock(valNode))
	arrNode := f.s.prev(f.s.baseOfValentBlock(dNode))
	for _, node := range []*elem{arrNode, dNode, valNode, nNode} {
		if node.isDeferred() || node.st.kind == stMemRef {
			f.materialize(node)
		}
	}

	nReg := f.materialize(f.popValue())
	f.pinned |= maskOf(nReg)
	valReg := f.materialize(f.popValue())
	f.pinned |= maskOf(valReg)
	dReg := f.materialize(f.popValue())
	f.pinned |= maskOf(dReg)
	base := f.materialize(f.popValue())
	f.pinned |= maskOf(base)

	f.a.MovRegReg32(base, base)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(base, false)
		f.trapIf(condE, trapNullReference)
	}
	f.a.MovRegReg32(dReg, dReg)
	f.a.MovRegReg32(nReg, nReg)

	f.a.LeaScaled(base, gcCageBaseReg, base, 2, 0)

	// Overflow-safe 64-bit bounds check using 1 scratch reg: n <= len && d <= len - n.
	tmp := f.allocReg(maskOf(base) | maskOf(dReg) | maskOf(valReg) | maskOf(nReg))
	f.a.Load32(tmp, base, v6types.ArrayLengthOffset)
	f.a.Cmp64(nReg, tmp)
	f.trapIf(condA, trapBuiltin)
	f.a.Sub32(tmp, nReg)
	f.a.Cmp64(dReg, tmp)
	f.trapIf(condA, trapBuiltin)
	f.release(tmp)

	f.a.TestSelf(nReg, true)
	doneEmpty := f.a.JccPlaceholder(condE)

	f.a.LeaScaled(base, base, dReg, scale, v6types.ArrayPayloadOffset)
	f.pinned &^= maskOf(dReg)
	f.release(dReg)

	loopHead := f.a.Len()
	f.a.StoreIdx(base, RSP, valReg, 0, size)
	f.a.AluRI(0, base, int32(size), true) // ADD base, size
	f.a.AluRI(5, nReg, 1, true)           // SUB nReg, 1
	back := f.a.JccPlaceholder(condNE)
	f.a.PatchRel32(back, loopHead)

	f.a.PatchRel32(doneEmpty, f.a.Len())
	f.pinned &^= maskOf(base) | maskOf(valReg) | maskOf(nReg)
	f.release(base)
	f.release(valReg)
	f.release(nReg)
	f.stats.peep("gc-v6-array-fill-direct")
	return true
}

// emitV6DirectArrayCopy lowers scalar (non-traced, 1/2/4/8-byte) array.copy
// directly in registers on AMD64 with overlap-safe forward/backward copy.
func (f *zT1Body) emitV6DirectArrayCopy(dstType, srcType uint32) bool {
	dstLayout, ok1 := f.gcTypeLayout(dstType, wasm.CompArray)
	srcLayout, ok2 := f.gcTypeLayout(srcType, wasm.CompArray)
	if !ok1 || !ok2 {
		return false
	}
	dstSK, ok1 := gcStorageToV6Storage(dstLayout.ElemLayout.Storage)
	srcSK, ok2 := gcStorageToV6Storage(srcLayout.ElemLayout.Storage)
	if !ok1 || !ok2 || v6types.IsTracedRef(dstSK) || v6types.IsTracedRef(srcSK) ||
		dstSK == v6types.StorageV128 || srcSK == v6types.StorageV128 {
		return false
	}
	size := int(v6types.StorageSize(dstSK))
	if size != int(v6types.StorageSize(srcSK)) {
		return false
	}
	var scale uint8
	switch size {
	case 1:
		scale = 0
	case 2:
		scale = 1
	case 4:
		scale = 2
	case 8:
		scale = 3
	default:
		return false
	}

	// Decline if any of the top 5 operands is a deferred expression (e.g.
	// div/rem/shift needing fixed RAX/RDX/RCX via condense) or deferred mem load,
	// so popValue() below never invokes condense while earlier operands are pinned.
	cur := f.s.back()
	for k := 0; k < 5; k++ {
		if cur == nil || cur == f.s.head || cur.elemKind() != ekValue || cur.st.kind == stMemRef {
			return false
		}
		cur = f.s.prev(cur)
	}

	// Ensure at least 6 unpinned allocatable GPRs are available (5 operands + 1
	// scratch) without evicting pinned locals, lsConstZero pins, value-pinned
	// globals, or borrowed regional interval locals.
	var availMask regMask
	for _, r := range gpAlloc {
		availMask |= maskOf(r)
	}
	availMask &^= f.reserved | f.pinned | f.pinnedLocalMask
	if bits.OnesCount32(uint32(availMask)) < 6 {
		return false
	}

	// Stack args: dst, d (dstOff), src, s (srcOff), n (count).
	// Pop and materialize one operand at a time so remaining operands stay on
	// f.s (preserving any stLocalReg/stMemRef borrow tracking) until consumed.
	f.materializePendingTraps()
	nReg := f.materialize(f.popValue())
	f.pinned |= maskOf(nReg)
	sReg := f.materialize(f.popValue())
	f.pinned |= maskOf(sReg)
	srcReg := f.materialize(f.popValue())
	f.pinned |= maskOf(srcReg)
	dReg := f.materialize(f.popValue())
	f.pinned |= maskOf(dReg)
	dstReg := f.materialize(f.popValue())
	f.pinned |= maskOf(dstReg)

	f.a.MovRegReg32(dstReg, dstReg)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(dstReg, false)
		f.trapIf(condE, trapNullReference)
	}
	f.a.MovRegReg32(srcReg, srcReg)
	if !f.gcNullGuardElide() {
		f.a.TestSelf(srcReg, false)
		f.trapIf(condE, trapNullReference)
	}
	f.a.MovRegReg32(dReg, dReg)
	f.a.MovRegReg32(sReg, sReg)
	f.a.MovRegReg32(nReg, nReg)

	f.a.LeaScaled(dstReg, gcCageBaseReg, dstReg, 2, 0)
	f.a.LeaScaled(srcReg, gcCageBaseReg, srcReg, 2, 0)

	tmp := f.allocReg(maskOf(dstReg) | maskOf(srcReg) | maskOf(dReg) | maskOf(sReg) | maskOf(nReg))
	// Dereference both dst and src lengths BEFORE any OOB bounds check so that in
	// guardMode a null src traps with trapNullReference even when d+n > dstLen.
	// Use a single scratch reg (tmp) with overflow-free subtraction checks.
	f.a.Load32(tmp, dstReg, v6types.ArrayLengthOffset)
	f.a.Load32(tmp, srcReg, v6types.ArrayLengthOffset)
	// Check n <= srcLen && s <= srcLen - n.
	f.a.Cmp64(nReg, tmp)
	f.trapIf(condA, trapBuiltin)
	f.a.Sub32(tmp, nReg)
	f.a.Cmp64(sReg, tmp)
	f.trapIf(condA, trapBuiltin)

	// Check n <= dstLen && d <= dstLen - n.
	f.a.Load32(tmp, dstReg, v6types.ArrayLengthOffset)
	f.a.Cmp64(nReg, tmp)
	f.trapIf(condA, trapBuiltin)
	f.a.Sub32(tmp, nReg)
	f.a.Cmp64(dReg, tmp)
	f.trapIf(condA, trapBuiltin)

	f.a.TestSelf(nReg, true)
	doneEmpty := f.a.JccPlaceholder(condE)

	f.a.LeaScaled(dstReg, dstReg, dReg, scale, v6types.ArrayPayloadOffset)
	f.a.LeaScaled(srcReg, srcReg, sReg, scale, v6types.ArrayPayloadOffset)
	f.pinned &^= maskOf(dReg) | maskOf(sReg)
	f.release(dReg)
	f.release(sReg)

	f.a.Cmp64(dstReg, srcReg)
	doneSame := f.a.JccPlaceholder(condE)
	goBackward := f.a.JccPlaceholder(condA)

	// Forward loop.
	fwdLoop := f.a.Len()
	f.a.LoadIdx(tmp, srcReg, RSP, 0, size, false, size == 8)
	f.a.StoreIdx(dstReg, RSP, tmp, 0, size)
	f.a.AluRI(0, srcReg, int32(size), true)
	f.a.AluRI(0, dstReg, int32(size), true)
	f.a.AluRI(5, nReg, 1, true)
	fwdBack := f.a.JccPlaceholder(condNE)
	f.a.PatchRel32(fwdBack, fwdLoop)
	doneFwd := f.a.JmpPlaceholder()

	// Backward loop.
	f.a.PatchRel32(goBackward, f.a.Len())
	f.a.LeaScaled(dstReg, dstReg, nReg, scale, 0)
	f.a.LeaScaled(srcReg, srcReg, nReg, scale, 0)
	bwdLoop := f.a.Len()
	f.a.AluRI(5, srcReg, int32(size), true)
	f.a.AluRI(5, dstReg, int32(size), true)
	f.a.LoadIdx(tmp, srcReg, RSP, 0, size, false, size == 8)
	f.a.StoreIdx(dstReg, RSP, tmp, 0, size)
	f.a.AluRI(5, nReg, 1, true)
	bwdBack := f.a.JccPlaceholder(condNE)
	f.a.PatchRel32(bwdBack, bwdLoop)

	end := f.a.Len()
	f.a.PatchRel32(doneEmpty, end)
	f.a.PatchRel32(doneSame, end)
	f.a.PatchRel32(doneFwd, end)

	f.release(tmp)
	f.pinned &^= maskOf(dstReg) | maskOf(srcReg) | maskOf(nReg)
	f.release(dstReg)
	f.release(srcReg)
	f.release(nReg)
	f.stats.peep("gc-v6-array-copy-direct")
	return true
}

// emitV6MarkDirtyGlobals sets MutatorCtx.DirtyGlobals = 1 (required for
// ResetEpoch fast-path soundness whenever a root table/global slot may receive
// a nursery reference). Clobbers no GPRs (only flags).
func (f *zT1Body) emitV6MarkDirtyGlobals() {
	f.a.TestSelf(gcMutatorCtxReg, true)
	skip := f.a.JccPlaceholder(condE)
	f.a.StoreImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffDirtyGlobals), 1)
	f.a.PatchRel32(skip, f.a.Len())
}

// emitV6SATBFlushAllRegs saves all caller-saved GPRs (RAX, RCX, RDX, RSI, RDI,
// R8..R11) and all 16 128-bit XMM registers (XMM0..XMM15), invokes gcSATBFlush
// via hcTrampoline (which preserves RBX/RBP/R12..R15 and triggers no GC), and
// restores all saved registers.
func (f *zT1Fn) emitV6SATBFlushAllRegs() {
	f.checkPauseSaveRestore(func() {
		const frameBytes = 336 // 9*8 (GPRs) + 8 pad + 16*16 (XMM0..15) = 336 (16B aligned)
		f.a.AluRI(5, RSP, frameBytes, true)
		f.a.Store64(RSP, 0, RAX)
		f.a.Store64(RSP, 8, RCX)
		f.a.Store64(RSP, 16, RDX)
		f.a.Store64(RSP, 24, RSI)
		f.a.Store64(RSP, 32, RDI)
		f.a.Store64(RSP, 40, R8)
		f.a.Store64(RSP, 48, R9)
		f.a.Store64(RSP, 56, R10)
		f.a.Store64(RSP, 64, R11)
		for x := Reg(0); x < 16; x++ {
			f.a.MovdquStoreDisp(RSP, 80+int32(x)*16, x)
		}
		f.a.Load64(R8, RBX, -int32(offCustomCtx))
		f.a.StoreImm32Mem(R8, hcImportIdx, int32(gcStructDispatchBit|gcSATBFlush))
		f.a.StoreImm32Mem(R8, hcNArgs, 0)
		f.a.CallMem(R8, hcTrampoline)
		for x := Reg(0); x < 16; x++ {
			f.a.MovdquLoadDisp(x, RSP, 80+int32(x)*16)
		}
		f.a.Load64(R11, RSP, 64)
		f.a.Load64(R10, RSP, 56)
		f.a.Load64(R9, RSP, 48)
		f.a.Load64(R8, RSP, 40)
		f.a.Load64(RDI, RSP, 32)
		f.a.Load64(RSI, RSP, 24)
		f.a.Load64(RDX, RSP, 16)
		f.a.Load64(RCX, RSP, 8)
		f.a.Load64(RAX, RSP, 0)
		f.a.AluRI(0, RSP, frameBytes, true)
	})
}

// emitV6GlobalSetBarrier implements Hard Invariant 6 for global.set and
// table.set of any/extern/exn on AMD64: sets MutatorCtx.DirtyGlobals = 1 and,
// if MarkActive != 0, appends oldVal from [cell] to the SATB buffer (flushing
// via gcSATBFlush if full). Preserves all GPRs and XMMs.
func (f *zT1Fn) emitV6GlobalSetBarrier(cell Reg) {
	f.a.TestSelf(gcMutatorCtxReg, true)
	skipAll := f.a.JccPlaceholder(condE)
	f.a.StoreImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffDirtyGlobals), 1)
	f.a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive), 0)
	skipSATB := f.a.JccPlaceholder(condE)

	f.checkPauseSaveRestore(func() {
		f.a.AluRI(5, RSP, 32, true)
		f.a.Store64(RSP, 0, RAX)
		f.a.Store64(RSP, 8, RCX)
		f.a.Store64(RSP, 16, RDX)

		f.a.Load64(RAX, cell, 0)
		f.a.TestSelf(RAX, true)
		skipNull := f.a.JccPlaceholder(condE)
		// Skip 64-bit host externref tokens / funcref descriptors (upper 32 bits != 0).
		f.a.MovReg64(RCX, RAX)
		f.a.ShiftImm(5, RCX, 32, true)
		f.a.TestSelf(RCX, true)
		skipHighBits := f.a.JccPlaceholder(condNE)
		f.a.Load64(RCX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		f.a.Load64(RDX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
		f.a.TestSelf(RCX, true)
		needFlushZero := f.a.JccPlaceholder(condE)
		f.a.Cmp64(RCX, RDX)
		haveSpace := f.a.JccPlaceholder(condB)

		f.a.PatchRel32(needFlushZero, f.a.Len())
		f.emitV6SATBFlushAllRegs()
		f.a.Load64(RCX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		f.a.Load64(RDX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
		f.a.TestSelf(RCX, true)
		skipStillNoBuf := f.a.JccPlaceholder(condE)
		f.a.Cmp64(RCX, RDX)
		skipStillFull := f.a.JccPlaceholder(condAE)

		f.a.PatchRel32(haveSpace, f.a.Len())
		f.a.Store32(RCX, 0, RAX)
		f.a.AluRI(0, RCX, 4, true)
		f.a.Store64(gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur), RCX)

		doneSATB := f.a.Len()
		f.a.PatchRel32(skipNull, doneSATB)
		f.a.PatchRel32(skipHighBits, doneSATB)
		f.a.PatchRel32(skipStillNoBuf, doneSATB)
		f.a.PatchRel32(skipStillFull, doneSATB)
		f.a.Load64(RDX, RSP, 16)
		f.a.Load64(RCX, RSP, 8)
		f.a.Load64(RAX, RSP, 0)
		f.a.AluRI(0, RSP, 32, true)
	})

	done := f.a.Len()
	f.a.PatchRel32(skipAll, done)
	f.a.PatchRel32(skipSATB, done)
}

// emitV6TableBulkBarrier sets MutatorCtx.DirtyGlobals = 1 and, if MarkActive != 0,
// logs every non-zero 32-bit ref in the 8-byte-strided table slot range
// [dstReg, dstReg + countReg*(1 or 8)) to SATB. Preserves all GPRs and XMMs.
func (f *zT1Body) emitV6TableBulkBarrier(dstReg, countReg Reg, countIsBytes bool) {
	f.a.TestSelf(gcMutatorCtxReg, true)
	skipAll := f.a.JccPlaceholder(condE)
	f.a.StoreImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffDirtyGlobals), 1)
	f.a.CmpImm32Mem(gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive), 0)
	skipSATB := f.a.JccPlaceholder(condE)
	f.a.TestSelf(countReg, true)
	skipEmpty := f.a.JccPlaceholder(condE)

	f.checkPauseSaveRestore(func() {
		f.a.AluRI(5, RSP, 48, true)
		f.a.Store64(RSP, 0, RAX)
		f.a.Store64(RSP, 8, RCX)
		f.a.Store64(RSP, 16, RDX)
		f.a.Store64(RSP, 24, RSI)
		f.a.Store64(RSP, 32, R8)
		// Compute R8 = curPtr (dstReg), RDX = endPtr.
		if countIsBytes {
			f.a.LeaScaled(RDX, dstReg, countReg, 0, 0)
		} else {
			f.a.LeaScaled(RDX, dstReg, countReg, 3, 0)
		}
		f.a.MovReg64(R8, dstReg)

		loopHead := f.a.Len()
		f.a.Load64(RAX, R8, 0)
		f.a.TestSelf(RAX, true)
		skipZero := f.a.JccPlaceholder(condE)
		// Skip 64-bit host externref tokens (upper 32 bits != 0).
		f.a.MovReg64(RCX, RAX)
		f.a.ShiftImm(5, RCX, 32, true)
		f.a.TestSelf(RCX, true)
		skipHigh := f.a.JccPlaceholder(condNE)
		f.a.Load64(RCX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		f.a.Load64(RSI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
		f.a.TestSelf(RCX, true)
		needFlushZero := f.a.JccPlaceholder(condE)
		f.a.Cmp64(RCX, RSI)
		haveSpace := f.a.JccPlaceholder(condB)

		f.a.PatchRel32(needFlushZero, f.a.Len())
		f.emitV6SATBFlushAllRegs()
		f.a.Load64(RCX, gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur))
		f.a.Load64(RSI, gcMutatorCtxReg, int32(v6gc.CtxOffSATBEnd))
		f.a.TestSelf(RCX, true)
		skipStillNoBuf := f.a.JccPlaceholder(condE)
		f.a.Cmp64(RCX, RSI)
		skipStillFull := f.a.JccPlaceholder(condAE)

		f.a.PatchRel32(haveSpace, f.a.Len())
		f.a.Store32(RCX, 0, RAX)
		f.a.AluRI(0, RCX, 4, true)
		f.a.Store64(gcMutatorCtxReg, int32(v6gc.CtxOffSATBCur), RCX)

		nextSlot := f.a.Len()
		f.a.PatchRel32(skipZero, nextSlot)
		f.a.PatchRel32(skipHigh, nextSlot)
		f.a.PatchRel32(skipStillNoBuf, nextSlot)
		f.a.PatchRel32(skipStillFull, nextSlot)
		f.a.AluRI(0, R8, 8, true)
		f.a.Cmp64(R8, RDX)
		f.a.PatchRel32(f.a.JccPlaceholder(condB), loopHead)

		f.a.Load64(R8, RSP, 32)
		f.a.Load64(RSI, RSP, 24)
		f.a.Load64(RDX, RSP, 16)
		f.a.Load64(RCX, RSP, 8)
		f.a.Load64(RAX, RSP, 0)
		f.a.AluRI(0, RSP, 48, true)
	})

	done := f.a.Len()
	f.a.PatchRel32(skipAll, done)
	f.a.PatchRel32(skipSATB, done)
	f.a.PatchRel32(skipEmpty, done)
}

func v6ValTypeNeedsGlobalBarrier(m *wasm.Module, vt wasm.ValType) bool {
	if vt.Kind() != wasm.ValRef {
		return false
	}
	ht := vt.Ref().Heap()
	switch ht.Kind() {
	case wasm.HeapAbs:
		a := ht.Abs()
		return a != wasm.HeapFunc && a != wasm.HeapNoFunc
	case wasm.HeapTypeIndex:
		if m != nil {
			if st, ok := m.TypeSubType(ht.Type().Index); ok && st.Comp.Kind == wasm.CompFunc {
				return false
			}
		}
		return true
	case wasm.HeapDefType:
		if k, ok := ht.DefCompKind(); ok && k == wasm.CompFunc {
			return false
		}
		return true
	default:
		return true
	}
}
