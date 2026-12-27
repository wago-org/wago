// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

const (
	offFuncRefDescPtr    = abi.FuncRefDescPtrOffset
	offPassiveElemPtr    = abi.PassiveElemPtrOffset
	offTableDirPtr       = abi.TableDirPtrOffset
	offImportDispatchPtr = abi.ImportDispatchPtrOffset
	offGlobalsPtr        = abi.GlobalsPtrOffset
)

// The table bulk operations use a fixed set of scratch registers, mirroring the
// amd64 backend's use of the x86 string/scratch registers (RDI/RSI/RCX/RAX/RDX/R8).
// AArch64 has no `rep movsb`, so the copy/fill loops are emitted explicitly (§4f)
// over these registers; they are the caller-saved / call-scratch registers the
// `usesBulkMem` hint already reserves out of the pinned-local pool, exactly as
// memory.copy/fill do:
//
//	amd64 RDI (dst)   -> X9
//	amd64 RSI (src)   -> X10
//	amd64 RCX (count) -> X11
//	amd64 RAX (temp)  -> X12
//	amd64 RDX (temp)  -> X13
//	amd64 R8  (base)  -> X14

func readSingleTableIndex(r *wasm.Reader) (uint32, error) {
	return r.U32()
}

func readTablePairIndexes(r *wasm.Reader) (uint32, uint32, error) {
	idx0, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	idx1, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	return idx0, idx1, nil
}

// tableEntryAddr computes dst = tbl.entries + dst*TableEntryBytes. x86 folded the
// scale/base/disp into an LEA; on arm64 there is no memory operand or LEA, so it
// lowers to a shift + add + displacement add (§4e).
func (f *fn) tableEntryAddr(dst, tbl Reg) {
	f.shiftImm(shLSL, dst, 5, true) // dst *= 32 (TableEntryBytes); was ShiftImm(4,…)
	f.a.Add64(dst, dst, tbl)        // dst += tbl (3-operand in-place)
	f.leaDisp(dst, dst, 8, true)    // dst += 8 (skip the header to the entries array)
}

// tableIsExternref retains its historical name but reports every exact staged
// 8-byte compact-reference table. Funcref descriptors remain 32 bytes.
func (f *fn) tableIsExternref(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	if tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		sub, ok := f.m.TypeSubType(tt.Ref.Heap().Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() {
		return wasm.EqualValType(wasm.RefVal(tt.Ref), wasm.ExternRef)
	}
	if tt.Ref.Heap().Kind() != wasm.HeapAbs {
		return false
	}
	switch tt.Ref.Heap().Abs() {
	case wasm.HeapExtern, wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
		return true
	case wasm.HeapNoExtern, wasm.HeapExn, wasm.HeapNoExn:
		// The runtime allocates and initializes these tables with 8-byte
		// entries (elemEntryBytes); a 32-byte descriptor stride would write
		// past the table storage.
		return true
	default:
		return false
	}
}

func (f *fn) tableIsGCFrameRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	return ok && arm64GCFrameRefType(f.m, wasm.RefVal(tt.Ref))
}

func (f *fn) tableIsGCObjectRef(tableIdx uint32) bool {
	tt, ok := f.m.TableType(tableIdx)
	if !ok {
		return false
	}
	if tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		sub, ok := f.m.TypeSubType(tt.Ref.Heap().Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() || tt.Ref.Heap().Kind() != wasm.HeapAbs {
		return false
	}
	switch tt.Ref.Heap().Abs() {
	case wasm.HeapAny, wasm.HeapEq, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
		return true
	default:
		return false
	}
}

func (f *fn) typedTableEntryAddr(dst, tbl Reg, tableIdx uint32) {
	shift := byte(5)
	if f.tableIsExternref(tableIdx) {
		shift = 3
	}
	f.shiftImm(shLSL, dst, shift, true)
	f.a.Add64(dst, dst, tbl)
	f.leaDisp(dst, dst, 8, true)
}

func entryStrideShift(externref bool) byte {
	if externref {
		return 3
	}
	return 5
}

func (f *fn) entryArrayAddr(dst, base Reg, externref bool) {
	f.shiftImm(shLSL, dst, entryStrideShift(externref), true)
	f.a.Add64(dst, dst, base)
}

func (f *fn) trapTableUnlessLE(value, limit Reg) {
	f.cmpRR(value, limit, true)
	f.trapIf(condA, trapTableOOB)
}

func (f *fn) tableRangeEnd(dst, start, count Reg, addr64 bool) {
	if addr64 {
		f.a.Adds64(dst, start, count)
		f.trapIf(condAE, trapTableOOB) // unsigned addition carry
		return
	}
	f.leaScaled(dst, start, count, 0, 0, true)
}

func (f *fn) tableSize(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.ld32(tbl, tbl, 0)
	if f.tableAddr64(tableIdx) {
		f.pushReg(tbl, mtI64)
	} else {
		f.pushReg(tbl, mtI32)
	}
	return nil
}

func (f *fn) tableInit(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))    // dst table offset
	f.ld64(X10, SP, f.spillOff(valueArg.st.slotIndex())) // src element offset
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex())) // n entries
	f.canonicalizeTableOperand(X9, tableIdx)
	// Element segment source indexes and lengths are always i32.
	f.a.MovReg32(X10, X10)
	f.a.MovReg32(X11, X11)

	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X13, X12)
	externref := f.tableIsExternref(tableIdx)
	f.typedTableEntryAddr(X9, X14, tableIdx)

	disp := int32(elemIdx) * runtime.PassiveElemDescBytes
	f.ld64(X14, linMemReg, -int32(offPassiveElemPtr))
	f.ld32(X12, X14, disp+8)
	f.tableRangeEnd(X13, X10, X11, false)
	f.trapTableUnlessLE(X13, X12)
	f.ld64(X14, X14, disp)
	f.entryArrayAddr(X10, X14, externref)
	f.shiftImm(shLSL, X11, entryStrideShift(externref), true)
	if f.gcDisableLegacyHandleCast && externref {
		f.emitV6TableBulkBarrier(X9, X11, true)
	}
	f.copyFwdLoop(X9, X10, X11) // was RepMovsb — forward byte copy (§4f)
	f.setDepth(d - 3)
	return nil
}

func (f *fn) elemDrop(r *wasm.Reader) error {
	elemIdx, err := r.U32()
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	disp := int32(elemIdx)*runtime.PassiveElemDescBytes + 8
	f.ld64(X14, linMemReg, -int32(offPassiveElemPtr))
	f.st32(X14, disp, ZR) // store WZR — arm64 has no store-immediate (was StoreImm32Mem …,0)
	return nil
}

func (f *fn) tableCopy(r *wasm.Reader) error {
	dstTableIdx, srcTableIdx, err := readTablePairIndexes(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X10, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, dstTableIdx)
	f.canonicalizeTableOperand(X10, srcTableIdx)
	if !f.tableAddr64(dstTableIdx) || !f.tableAddr64(srcTableIdx) {
		f.a.MovReg32(X11, X11)
	}
	f.loadTableDescriptor(X14, dstTableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X9, X11, f.tableAddr64(dstTableIdx))
	f.trapTableUnlessLE(X13, X12)
	f.typedTableEntryAddr(X9, X14, dstTableIdx)
	f.loadTableDescriptor(X14, srcTableIdx)
	f.ld32(X12, X14, 0)
	f.tableRangeEnd(X13, X10, X11, f.tableAddr64(srcTableIdx))
	f.trapTableUnlessLE(X13, X12)
	f.typedTableEntryAddr(X10, X14, srcTableIdx)
	externref := f.tableIsExternref(dstTableIdx)
	f.shiftImm(shLSL, X11, entryStrideShift(externref), true)
	if f.gcDisableLegacyHandleCast && externref {
		f.emitV6TableBulkBarrier(X9, X11, true)
	}
	f.cmpRR(X9, X10, true)
	fwd := f.a.Bcond(condBE) // dst <= src → a forward copy cannot overwrite unread source
	f.leaScaled(X13, X10, X11, 0, 0, true)
	f.cmpRR(X9, X13, true)
	fwdDisjoint := f.a.Bcond(condAE) // dst >= src+n → disjoint, forward-safe
	// dst ahead of src and overlapping → copy backward. copyBackLoop takes the
	// start pointers and walks from the last byte down, so unlike amd64 (which
	// pre-adjusted RDI/RSI to the last byte for `std; rep movsb`) no LEA-to-last-byte
	// fixup is emitted here.
	f.copyBackLoop(X9, X10, X11)
	done := f.a.Branch() // unconditional (imm26)
	f.patchBranch19(fwd, f.a.Len())
	f.patchBranch19(fwdDisjoint, f.a.Len())
	f.copyFwdLoop(X9, X10, X11) // forward byte copy (was RepMovsb)
	f.patchBranch26(done, f.a.Len())
	f.setDepth(d - 3)
	return nil
}

func (f *fn) tableFill(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableFill(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	vec0 := f.allocFReg(0)
	vec1 := f.allocFReg(maskOf(vec0))
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X12, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.canonicalizeTableOperand(X11, tableIdx)
	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X13, X14, 0)
	f.tableRangeEnd(X9, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X9, X13)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.tableEntryAddr(X9, X14)
	// snapshotFuncrefDescriptor uses the register allocator internally. Keep the
	// fixed destination/count registers live across it so descriptor snapshotting
	// cannot clobber the table.fill loop operands.
	f.pinned = f.pinned.add(X9).add(X11)
	f.snapshotFuncrefDescriptor(X12, valSlot)
	f.fillTableEntries(X9, X11, valSlot, vec0, vec1)
	f.pinned = f.pinned.remove(X11).remove(X9)
	f.setDepth(d - 3)
	return nil
}

func (f *fn) externrefTableFill(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.ld64(X12, SP, f.spillOff(valueArg.st.slotIndex()))
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.canonicalizeTableOperand(X11, tableIdx)
	f.loadTableDescriptor(X14, tableIdx)
	f.ld32(X13, X14, 0)
	f.tableRangeEnd(X9, X9, X11, f.tableAddr64(tableIdx))
	f.trapTableUnlessLE(X9, X13)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))
	f.canonicalizeTableOperand(X9, tableIdx)
	f.typedTableEntryAddr(X9, X14, tableIdx)
	if f.gcDisableLegacyHandleCast {
		f.emitV6TableBulkBarrier(X9, X11, false)
	}
	f.fillExternrefEntries(X9, X11, X12)
	f.setDepth(d - 3)
	return nil
}

func (f *fn) tableGrow(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	if f.tableIsExternref(tableIdx) {
		return f.externrefTableGrow(tableIdx)
	}
	f.materializePendingLoads()
	f.flush()
	vec0 := f.allocFReg(0)
	vec1 := f.allocFReg(maskOf(vec0))
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	tbl := f.allocReg(maskOf(delta).add(ref))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(ref).add(tbl))
	f.ld32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old))
	// Allocate dst before any conditional branch so eviction spills execute
	// unconditionally on every path. Reuse dst for the max bound check,
	// descriptor snapshotting, and the destination entry cursor.
	dst := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Adds64(nw, nw, delta)
	} else {
		f.a.MovReg32(nw, old)
		f.a.Adds32(nw, nw, delta)
	}
	// ADDS carry set is unsigned overflow at either operand width.
	failOverflow := f.a.Bcond(a64.CondCS)
	f.ld32(dst, tbl, 4)
	f.cmpRR(nw, dst, addr64)
	failMax := f.a.Bcond(condA)
	// table.grow keeps the descriptor pointer, old length, and new length live
	// across descriptor snapshotting and the fill loop.
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	f.snapshotFuncrefDescriptorWithTmp(ref, valSlot, dst)
	f.a.MovReg32(dst, old)
	f.tableEntryAddr(dst, tbl)
	f.fillTableEntries(dst, delta, valSlot, vec0, vec1)
	f.st32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.Branch()
	f.patchBranch19(failOverflow, f.a.Len())
	f.patchBranch19(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm64(old, 0xFFFFFFFF)
	}
	f.patchBranch26(done, f.a.Len())
	f.pinned = f.pinned.remove(delta)
	f.pinned = f.pinned.remove(ref)
	f.release(delta)
	f.release(ref)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	f.releaseF(vec0)
	f.releaseF(vec1)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *fn) externrefTableGrow(tableIdx uint32) error {
	f.materializePendingLoads()
	f.flush()
	delta := f.materialize(f.popValue())
	f.canonicalizeTableOperand(delta, tableIdx)
	f.pinned = f.pinned.add(delta)
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	tbl := f.allocReg(maskOf(delta).add(ref))
	f.loadTableDescriptor(tbl, tableIdx)
	old := f.allocReg(maskOf(delta).add(ref).add(tbl))
	f.ld32(old, tbl, 0)
	nw := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old))
	dst := f.allocReg(maskOf(delta).add(ref).add(tbl).add(old).add(nw))
	addr64 := f.tableAddr64(tableIdx)
	if addr64 {
		f.a.MovReg64(nw, old)
		f.a.Adds64(nw, nw, delta)
	} else {
		f.a.MovReg32(nw, old)
		f.a.Adds32(nw, nw, delta)
	}
	failOverflow := f.a.Bcond(a64.CondCS)
	f.ld32(dst, tbl, 4)
	f.cmpRR(nw, dst, addr64)
	failMax := f.a.Bcond(condA)
	f.pinned = f.pinned.add(tbl).add(old).add(nw)
	f.a.MovReg32(dst, old)
	f.typedTableEntryAddr(dst, tbl, tableIdx)
	if f.gcDisableLegacyHandleCast {
		f.emitV6MarkDirtyGlobals()
	}
	f.fillExternrefEntries(dst, delta, ref)
	f.st32(tbl, 0, nw)
	f.pinned = f.pinned.remove(nw).remove(old).remove(tbl)
	done := f.a.Branch()
	f.patchBranch19(failOverflow, f.a.Len())
	f.patchBranch19(failMax, f.a.Len())
	if addr64 {
		f.a.MovImm64(old, ^uint64(0))
	} else {
		f.a.MovImm64(old, 0xFFFFFFFF)
	}
	f.patchBranch26(done, f.a.Len())
	f.pinned = f.pinned.remove(delta).remove(ref)
	f.release(delta)
	f.release(ref)
	f.release(tbl)
	f.release(nw)
	f.release(dst)
	if addr64 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *fn) tableGet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	if f.tableIsExternref(tableIdx) {
		index, owned := f.materializeRead(f.popValue())
		wide := f.tableAddr64(tableIdx)
		table := f.checkedTableIndex(index, tableIdx, wide)
		if wide {
			f.a.AddShifted(table, table, index, 3, false)
		} else {
			f.a.AddExtUXTWShift(table, table, index, 3)
		}
		// The entries start after the eight-byte descriptor header.
		f.ld64(table, table, 8)
		if owned {
			f.release(index)
		}
		f.pushReg(table, mtI64).st.setGCRoot(f.tracksGCFrameRoots() && f.tableIsGCFrameRef(tableIdx))
		return nil
	}
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	slot := f.allocReg(0)
	f.ld64(slot, entry, runtime.TableEntryRefSlotOffset)
	f.pinned = f.pinned.remove(entry)
	f.release(entry)
	f.release(tbl)
	f.pushReg(slot, mtI64).st.setGCRoot(f.tracksGCFrameRoots() && f.tableIsGCFrameRef(tableIdx))
	return nil
}

func (f *fn) tableSet(r *wasm.Reader) error {
	tableIdx, err := readSingleTableIndex(r)
	if err != nil {
		return err
	}
	f.materializePendingTraps()
	if (f.gcStructHelpers && f.tableIsGCObjectRef(tableIdx)) || (f.gcDisableLegacyHandleCast && f.tableIsExternref(tableIdx)) {
		if f.gcDisableLegacyHandleCast && f.tableIsExternref(tableIdx) {
			ref := f.materialize(f.popValue())
			f.pinned = f.pinned.add(ref)
			entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
			f.pinned = f.pinned.add(entry)
			f.emitV6GlobalSetBarrier(entry)
			f.st64(entry, 0, ref)
			f.pinned = f.pinned.remove(entry)
			f.pinned = f.pinned.remove(ref)
			f.release(entry)
			f.release(tbl)
			f.release(ref)
			f.stats.peep("gc-v6-inline-table-set")
			return nil
		}
		tt, ok := f.m.TableType(tableIdx)
		if !ok {
			return fmt.Errorf("arm64: GC table.set table %d type is unavailable", tableIdx)
		}
		indexType := wasm.I32
		if tt.Limits.Addr64 {
			indexType = wasm.I64
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(tableIdx)})
		return f.callGCStructHelper(gcStructTableSet, []wasm.ValType{indexType, wasm.RefVal(tt.Ref), wasm.I32}, nil)
	}
	ref := f.materialize(f.popValue())
	f.pinned = f.pinned.add(ref)
	entry, tbl := f.checkedTableEntryAddr(f.materialize(f.popValue()), tableIdx)
	f.pinned = f.pinned.add(entry)
	if f.tableIsExternref(tableIdx) {
		f.st64(entry, 0, ref)
	} else {
		f.copyFuncrefToEntry(ref, entry)
	}
	f.pinned = f.pinned.remove(entry)
	f.pinned = f.pinned.remove(ref)
	f.release(entry)
	f.release(tbl)
	f.release(ref)
	return nil
}

func (f *fn) refNull(r *wasm.Reader) error {
	if err := skipRefHeapTypeImmediate(r); err != nil {
		return err
	}
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: 0})
	return nil
}

// Funcref values are descriptor pointers (0 = null, non-zero = immutable
// descriptor for a function). Using a globally meaningful handle lets funcrefs
// round-trip through imported/shared tables: table.get returns the producing
// instance's descriptor pointer and table.set/fill/grow copy that descriptor
// back without reinterpreting it in the current instance's function index space.
func (f *fn) refFunc(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	if f.gcTypeSubtypingRefTest {
		f.pushValue(storage{kind: stFuncRef, typ: mtI64, aux: idx})
		return nil
	}
	ref := f.allocReg(0)
	f.ld64(ref, linMemReg, -int32(offFuncRefDescPtr))
	f.trapIfZero(ref, true, true, trapIndirectOOB)
	f.leaDisp(ref, ref, int32((idx+1)*runtime.FuncRefDescBytes), true)
	f.pushReg(ref, mtI64)
	return nil
}

func (f *fn) refAsNonNull(r *wasm.Reader) {
	f.materializePendingTraps()
	// Under v6 GC with hardware 64 KiB null guard page, if ref.as_non_null is
	// immediately followed by struct.get* (offset+16 <= 65536) or array.len,
	// the very next instruction dereferences the cage object directly and faults
	// to TrapNullReference on null with zero intervening side effects.
	if f.gcDisableLegacyHandleCast && f.guardMode && r != nil {
		peek := *r
		if op, err := peek.Byte(); err == nil && op == 0xfb {
			if sub, err := peek.U32(); err == nil {
				elide := false
				if sub == 15 { // array.len (reads offset 4 < 65536)
					elide = true
				} else if sub == 2 || sub == 3 || sub == 4 { // struct.get / get_s / get_u
					if tidx, err := peek.U32(); err == nil {
						if fidx, err := peek.U32(); err == nil {
							if off, _, ok := f.v6StructFieldOffset(tidx, fidx); ok && off+16 <= 65536 {
								elide = true
							}
						}
					}
				}
				if elide {
					f.stats.peep("gc-v6-ref-as-non-null-guard-elide")
					return
				}
			}
		}
	}
	value := f.popValue()
	if f.gcDisableLegacyHandleCast && value.elemKind() == ekValue &&
		(value.st.kind == stLocalReg || value.st.kind == stLocalRef) &&
		f.v6IsLocalNonNull(int(value.st.aux)) {
		f.pushValue(value.st)
		f.stats.peep("gc-v6-ref-as-non-null-elide")
		return
	}
	root := value.st.hasGCRoot()
	ref := f.materialize(value)
	f.trapIfZero(ref, true, true, trapNullReference)
	e := f.pushReg(ref, mtI64)
	e.st.setGCRoot(root)
	if f.gcDisableLegacyHandleCast {
		f.v6NonNullStackID = f.s.id(e)
	}
}

func (f *fn) refEq() {
	right := f.materialize(f.popValue())
	f.pinned = f.pinned.add(right)
	left := f.materialize(f.popValue())
	f.cmpRR(left, right, true)
	f.pinned = f.pinned.remove(right)
	f.release(right)
	f.a.Cset32(left, condE) // left = (left == right) ? 1 : 0 (was SetccReg)
	f.pushReg(left, mtI32)
}

func (f *fn) snapshotFuncrefDescriptor(ref Reg, slot int) {
	tmp := f.allocReg(maskOf(ref))
	f.snapshotFuncrefDescriptorWithTmp(ref, slot, tmp)
	f.release(tmp)
}

func (f *fn) snapshotFuncrefDescriptorWithTmp(ref Reg, slot int, tmp Reg) {
	null := f.zeroBranch(ref, true, true)
	f.ld64(tmp, ref, runtime.TableEntryCodePtrOffset)
	f.trapIfZero(tmp, true, true, trapIndirectOOB)
	f.st64(SP, f.spillOff(slot), tmp)
	for i, off := 1, int32(8); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.ld64(tmp, ref, off)
		f.st64(SP, f.spillOff(slot+i), tmp)
	}
	ready := f.a.Branch() // imm26
	f.patchBranch19(null, f.a.Len())
	f.a.MovImm64(ref, 0) // zero the descriptor register (was XorSelf32)
	for i := 0; i < runtime.TableEntryBytes/8; i++ {
		f.st64(SP, f.spillOff(slot+i), ref)
	}
	f.patchBranch26(ready, f.a.Len())
}

func (f *fn) fillTableEntries(dst, count Reg, slot int, vec0, vec1 Reg) {
	done := f.zeroBranch(count, true, true)
	// Snapshot the 32-byte descriptor once. Reloading four words from the spill
	// slot for every table element adds unnecessary stack traffic to large fills.
	f.a.LdrQ(vec0, SP, f.spillOff(slot))
	f.a.LdrQ(vec1, SP, f.spillOff(slot)+16)
	loop := f.a.Len()
	f.a.StpQ(vec0, vec1, dst, 0)
	f.leaDisp(dst, dst, runtime.TableEntryBytes, true)
	f.a.SubsImm64(count, count, 1) // count-- and set flags (was AluRI(5,count,1,true))
	f.patchBranch19(f.a.Bcond(condNE), loop)
	f.patchBranch19(done, f.a.Len())
}

func (f *fn) fillExternrefEntries(dst, count, ref Reg) {
	done := f.zeroBranch(count, true, true)
	loop := f.a.Len()
	f.st64(dst, 0, ref)
	f.leaDisp(dst, dst, 8, true)
	f.a.SubsImm64(count, count, 1)
	f.patchBranch19(f.a.Bcond(condNE), loop)
	f.patchBranch19(done, f.a.Len())
}

func (f *fn) copyFuncrefToEntry(ref, entry Reg) {
	valSlot := f.allocSpillSlots(runtime.TableEntryBytes / 8)
	f.snapshotFuncrefDescriptor(ref, valSlot)
	tmp := f.allocReg(maskOf(ref).add(entry))
	for i, off := 0, int32(0); off < runtime.TableEntryBytes; i, off = i+1, off+8 {
		f.ld64(tmp, SP, f.spillOff(valSlot+i))
		f.st64(entry, off, tmp)
	}
	f.release(tmp)
}

func (f *fn) checkedTableEntryAddr(idxReg Reg, tableIdx uint32) (entry Reg, table Reg) {
	f.canonicalizeTableOperand(idxReg, tableIdx)
	tbl := f.checkedTableIndex(idxReg, tableIdx, f.tableAddr64(tableIdx))
	f.typedTableEntryAddr(idxReg, tbl, tableIdx)
	return idxReg, tbl
}

func (f *fn) checkedTableIndex(idxReg Reg, tableIdx uint32, wide bool) Reg {
	savedPinned := f.pinned
	f.pinned = f.pinned.add(idxReg)
	tbl := f.allocReg(0)
	f.loadTableDescriptor(tbl, tableIdx)
	f.pinned = f.pinned.add(tbl)
	ln := f.allocReg(0)
	f.ld32(ln, tbl, 0)
	f.cmpRR(idxReg, ln, wide)
	f.release(ln)
	f.trapIf(condAE, trapTableOOB)
	f.pinned = savedPinned
	return tbl
}

func readRefHeapTypeImmediate(r *wasm.Reader) (heap int64, exact bool, err error) {
	if b, ok := r.Peek(); ok && b == 0x62 { // exact indexed heap prefix
		_, _ = r.Byte()
		exact = true
	}
	heap, err = r.S33()
	if err != nil {
		return 0, false, err
	}
	if exact && heap < 0 {
		return 0, false, fmt.Errorf("arm64: exact reference heap type %d is not indexed", heap)
	}
	return heap, exact, nil
}

func skipRefHeapTypeImmediate(r *wasm.Reader) error {
	_, _, err := readRefHeapTypeImmediate(r)
	return err
}
