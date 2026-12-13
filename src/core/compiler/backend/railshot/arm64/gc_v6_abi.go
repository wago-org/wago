// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	v6gc "github.com/wago-org/wago/internal/gc"
	"github.com/wago-org/wago/internal/gc/cage"
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/abi"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// Section 4.1 pinned arm64 GC registers (Hard Invariant 1: X18/X27/X28 untouched).
const (
	gcCageBaseReg   = X19
	gcMutatorCtxReg = X20
)

// v6StructTotalSize returns the 8-byte aligned total allocation size of a v6
// struct type (header + fields). Used to verify an allocation fits in the
// copying nursery (<= 8192 B, never LOS).
func (f *fn) v6StructTotalSize(typeIndex uint32) (uint32, bool) {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok {
		return 0, false
	}
	var off uint32 = v6types.ObjectHeaderSize
	for i := range layout.FieldLayout {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok {
			return 0, false
		}
		align := v6types.StorageAlign(sk)
		size := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		off += size
	}
	return (off + 7) &^ 7, true
}

func (f *fn) v6IsLocalFreshNursery(localIdx int) bool {
	return localIdx >= 0 && localIdx < 64 && f.v6FreshNurseryLocalMask&(1<<uint(localIdx)) != 0
}

func (f *fn) v6MarkLocalFreshNursery(localIdx int) {
	if localIdx >= 0 && localIdx < 64 {
		f.v6FreshNurseryLocalMask |= 1 << uint(localIdx)
	}
}

func (f *fn) v6NodeIsFreshNursery(n *elem) bool {
	if n == nil || n.elemKind() != ekValue {
		return false
	}
	if f.v6FreshNurseryStackID != nilNodeID && f.s.id(n) == f.v6FreshNurseryStackID {
		return true
	}
	if n.st.kind == stLocalRef || n.st.kind == stLocalReg {
		return f.v6IsLocalFreshNursery(int(n.st.aux))
	}
	return false
}

func (f *fn) v6MarkTopFreshNurseryStruct(typeIndex uint32) {
	if !f.gcDisableLegacyHandleCast {
		return
	}
	if sz, ok := f.v6StructTotalSize(typeIndex); ok && sz <= 8192 {
		if top := f.s.back(); top != nil && top.elemKind() == ekValue {
			f.v6FreshNurseryStackID = f.s.id(top)
		}
	}
}

func (f *fn) v6MarkTopFreshNurseryArrayFixed(typeIndex, count uint32) {
	if !f.gcDisableLegacyHandleCast {
		return
	}
	if layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray); ok {
		if sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage); ok {
			total := uint64(v6types.ArrayPayloadOffset) + uint64(count)*uint64(v6types.StorageSize(sk))
			if (total+7)&^7 <= 8192 {
				if top := f.s.back(); top != nil && top.elemKind() == ekValue {
					f.v6FreshNurseryStackID = f.s.id(top)
				}
			}
		}
	}
}

// v6StructFieldOffset computes the exact v6 field byte offset for a struct
// field (starting at offset 4 after the 4-byte immutable header, matching
// internal/gc/types.Registry.buildDescLocked). Returns (offset, storageKind, ok).
func (f *fn) v6StructFieldOffset(typeIndex, fieldIndex uint32) (uint32, v6types.StorageKind, bool) {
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
	case gc.StorageI64, gc.StorageFuncRef, gc.StorageFuncRefNull, gc.StorageExternRef, gc.StorageExternRefNull:
		return v6types.StorageI64, true
	case gc.StorageV128:
		return v6types.StorageV128, true
	case gc.StorageRef, gc.StorageRefNull:
		return v6types.StorageGCWord, true
	default:
		return 0, false
	}
}

// v6FieldIsI31 reports whether a WasmGC field/element holds strictly an i31ref
// (never a heap pointer or extern handle, so it requires zero write barriers).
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

func (f *fn) v6StructFieldIsI31(typeIndex, fieldIndex uint32) bool {
	if f.m == nil {
		return false
	}
	st, ok := f.m.TypeSubType(typeIndex)
	if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIndex) >= len(st.Comp.Fields) {
		return false
	}
	return v6FieldIsI31(st.Comp.Fields[fieldIndex])
}

func (f *fn) v6ArrayElemIsI31(typeIndex uint32) bool {
	if f.m == nil {
		return false
	}
	st, ok := f.m.TypeSubType(typeIndex)
	if !ok || st.Comp.Kind != wasm.CompArray {
		return false
	}
	return v6FieldIsI31(st.Comp.Array)
}

// emitV6DecodeHeapRef loads MutatorCtx (X20) and CAGE_BASE (X19), validates
// that ref in X16 is a non-null even heap WasmRef in [HeapRefMin, ExternValBase),
// and computes addr = CAGE_BASE + (ref << 2) into X10.
// Any failure branches to the returned fallback patch sites.
func (f *fn) emitV6DecodeHeapRef(argSlot int, fallback *[]int) {
	fb := *fallback

	// Load MutatorCtx from [linMem - GCNativeViewPtrOffset] -> [view + MutatorCtxOffset].
	f.ld64(gcMutatorCtxReg, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	fb = append(fb, f.a.Cbz64(gcMutatorCtxReg))
	f.ld64(gcMutatorCtxReg, gcMutatorCtxReg, gc.NativeInstanceViewMutatorCtxOffset)
	fb = append(fb, f.a.Cbz64(gcMutatorCtxReg))
	// Primitive 5 (Safepoint Poll): if worker requested a handshake (Poll != 0),
	// park into helper so CheckSafepoint services it with exact frame roots!
	f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffPoll)
	fb = append(fb, f.a.Cbnz32(X17))
	f.ld64(gcCageBaseReg, gcMutatorCtxReg, v6gc.CtxOffCageBase)

	// Load 64-bit guest slot; verify upper 32 bits == 0, non-null, even, and in heap range.
	f.ld64(X16, SP, f.spillOff(argSlot))
	f.a.LsrImm(X17, X16, 32, false)
	fb = append(fb, f.a.Cbnz64(X17))
	fb = append(fb, f.a.Cbz32(X16))
	f.a.TstImm64(X16, 1)
	fb = append(fb, f.a.Bcond(condNE)) // i31
	// Range check: HeapRefMin <= ref < ExternValBase
	f.a.MovImm64(X17, uint64(v6types.HeapRefMin))
	f.cmpRR(X16, X17, false)
	fb = append(fb, f.a.Bcond(condB))
	f.a.MovImm64(X17, uint64(v6types.ExternValBase))
	f.cmpRR(X16, X17, false)
	fb = append(fb, f.a.Bcond(condAE))
	*fallback = fb

	// 1-instruction 64-bit cage decode: X10 = CAGE_BASE + (uint64(ref) << 2)
	f.a.AddShifted(X10, gcCageBaseReg, X16, 2, false)
}

// emitV6CardMark emits the branchless 5-instruction dual-bit slot card mark
// for slotAddr in X10 (requires X19 = CAGE_BASE):
//
//	cardAddr = CAGE_BASE - CardTableSize + ((slotAddr - CAGE_BASE) >> 9)
//	*cardAddr = 0x03 (CardBothDirty)
func (f *fn) emitV6CardMark(slotReg Reg) {
	f.a.Sub64(X16, slotReg, gcCageBaseReg)
	f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffCardTableBase)
	f.a.MovImm32(slotReg, int32(cage.CardBothDirty))
	f.a.LsrImm(X16, X16, cage.CardShift, false)
	f.a.StrIdxUXTW(slotReg, X17, X16, 1)
}

// v6ArrayLenShortcut emits the v6 inline array.len fast path (zero handle table):
// decodes ref via CAGE_BASE + (ref << 2) and reads the 4-byte length at offset 4.
func (f *fn) v6ArrayLenShortcut(argSlot int) int {
	var fallback []int
	f.emitV6DecodeHeapRef(argSlot, &fallback)
	// Load 4-byte length at [X10 + ArrayLengthOffset (4)]
	f.ld32(X16, X10, v6types.ArrayLengthOffset)
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-len-native")
	return done
}

// v6StructGetShortcut emits the v6 inline struct.get fast path for 4B/8B fields
// (scalar or traced WasmRef), bypassing the legacy handle table completely.
func (f *fn) v6StructGetShortcut(typeIndex, fieldIndex uint32, argSlot int) int {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return -1
	}
	size := v6types.StorageSize(sk)
	if size != 4 && size != 8 {
		return -1
	}
	var fallback []int
	f.emitV6DecodeHeapRef(argSlot, &fallback)
	if size == 4 {
		f.ld32(X16, X10, int32(off))
	} else {
		f.ld64(X16, X10, int32(off))
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-get-native")
	return done
}

// v6StructSetShortcut emits the v6 inline struct.set fast path:
//   - Numeric / untraced fields: zero barriers (direct store).
//   - Traced WasmRef fields: checks MarkActive ([X20 + CtxOffMarkActive]); if
//     active, falls back to SATB helper; otherwise stores and executes the
//     branchless dual-bit card mark (0x03).
func (f *fn) v6StructSetShortcut(typeIndex, fieldIndex uint32, argSlot int) int {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return -1
	}
	size := v6types.StorageSize(sk)
	if size != 4 && size != 8 {
		return -1
	}
	var fallback []int
	// Fast concrete struct ref decode: X20 (MUTATOR_CTX) and X19 (CAGE_BASE) are
	// already pinned; concrete struct ref is either 0 (null) or a valid heap ref.
	fallback = append(fallback, f.a.Cbz64(gcMutatorCtxReg))
	f.ld64(X16, SP, f.spillOff(argSlot))
	fallback = append(fallback, f.a.Cbz32(X16))
	if v6types.IsTracedRef(sk) {
		// If MarkActive != 0, fall back to Go helper to log oldVal to SATB.
		f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
		fallback = append(fallback, f.a.Cbnz32(X17))
		f.a.AddShifted(X10, gcCageBaseReg, X16, 2, false)
		// Load newVal from argSlot+1 and store 32-bit WasmRef.
		f.ld32(X17, SP, f.spillOff(argSlot+1))
		f.st32(X10, int32(off), X17)
		// Compute exact slotAddr = X10 + off and emit branchless dual-bit card mark.
		f.a.AddImm64(X10, X10, off)
		f.emitV6CardMark(X10)
	} else {
		f.a.AddShifted(X10, gcCageBaseReg, X16, 2, false)
		if size == 4 {
			f.ld32(X17, SP, f.spillOff(argSlot+1))
			f.st32(X10, int32(off), X17)
		} else {
			f.ld64(X17, SP, f.spillOff(argSlot+1))
			f.st64(X10, int32(off), X17)
		}
	}
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-set-native")
	return done
}

// v6StructSetPreFlushShortcut emits a zero-flush inline struct.set for traced
// WasmRef fields (and 4B/8B scalars) before f.flush(). On the fast path
// (MarkActive == 0, or MarkActive != 0 with room in the local SATB chunk), it
// skips f.flush(), spillLocalsForClobbers, and the Go helper completely while
// preserving both SATB oldVal logging and the dual-bit card mark (Invariant 6).
// emitV6PreFlushSATB emits the Yuasa SATB write barrier inside a pre-flush
// shortcut (v6StructSetPreFlushShortcut / v6ArraySetPreFlushShortcut).
// When MarkActive == 0 (the common case), only 2 instructions execute inline
// (LDR MarkActive + CBNZ); the 7-instruction SATB logging body lives out of
// line in f.v6ColdBuf and branches directly into the pre-flush fallback stub
// (emitted immediately after in f.v6ColdBuf by call.go) if the SATB chunk is full.
func (f *fn) emitV6PreFlushSATB(baseReg Reg, off int32, fallback *[]int) {
	if len(f.a.B)+len(f.v6ColdBuf) < 512*1024-64 && len(*fallback) <= len(f.v6LastPFFallbacks) {
		f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
		satbSite := f.a.Cbnz32(X17)
		resumePC := f.a.Len()
		mainBuf := f.a.B
		f.a.B = f.v6ColdBuf
		satbStubOff := f.a.Len()
		f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
		f.cmpRR(X16, X17, true)
		satbFull := f.a.Bcond(condAE)
		f.ld32(X17, baseReg, off)
		f.st32(X16, 0, X17)
		f.a.AddImm64(X16, X16, 4)
		f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)
		backBranch := f.a.Branch()
		// satbFull targets the exact start of the pre-flush fallback stub
		// that call.go appends to f.v6ColdBuf immediately after this shortcut returns.
		f.patchBranch19(satbFull, f.a.Len())
		f.v6ColdBuf = f.a.B
		f.a.B = mainBuf
		var fbs [6]int
		fbs[0] = satbSite
		f.v6ColdStubs = append(f.v6ColdStubs, v6ColdStub{
			fallbacks:  fbs,
			nFallbacks: 1,
			stubOff:    satbStubOff,
			backBranch: backBranch,
			resumePC:   resumePC,
			retOff:     -1,
		})
		return
	}
	f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
	skipSATB := f.a.Cbz32(X17)
	f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
	f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
	f.cmpRR(X16, X17, true)
	*fallback = append(*fallback, f.a.Bcond(condAE))
	f.ld32(X17, baseReg, off)
	f.st32(X16, 0, X17)
	f.a.AddImm64(X16, X16, 4)
	f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)
	f.patchBranch19(skipSATB, f.a.Len())
}

func (f *fn) v6StructSetPreFlushShortcut(typeIndex, fieldIndex uint32, refArg, valArg v6StructPreFlushArg) int {
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return -1
	}
	size := v6types.StorageSize(sk)
	if size != 4 && size != 8 {
		return -1
	}
	// Scratch regs used: X14, X16, X17 (leaving X12/X13 free for live operands!).
	isScratch := func(a v6StructPreFlushArg) bool {
		return a.kind == 1 && (a.reg == X14 || a.reg == X16 || a.reg == X17)
	}
	if isScratch(refArg) || isScratch(valArg) {
		return -1
	}

	var fbBuf [4]int
	fallback := fbBuf[:0]

	loadArg := func(dst Reg, a v6StructPreFlushArg, sz uint32) Reg {
		switch a.kind {
		case 0:
			if a.constVal == 0 {
				return ZR
			}
			if sz <= 4 {
				f.a.MovImm32(dst, int32(a.constVal))
			} else {
				f.a.MovImm64(dst, a.constVal)
			}
			return dst
		case 1:
			return a.reg
		case 2:
			if sz == 8 {
				f.ld64(dst, SP, f.spillOff(a.slot))
			} else {
				f.ld32(dst, SP, f.spillOff(a.slot))
			}
			return dst
		case 3:
			if sz == 8 {
				f.ld64(dst, SP, f.localOff(a.slot))
			} else {
				f.ld32(dst, SP, f.localOff(a.slot))
			}
			return dst
		case 4:
			f.ld64(dst, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(dst, dst, int32(a.slot*8))
			if sz == 8 {
				f.ld64(dst, dst, 0)
			} else {
				f.ld32(dst, dst, 0)
			}
			return dst
		}
		return dst
	}

	x15Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
	x14Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X14) && f.regUser[X14] == nilNodeID
	var baseReg Reg
	if x15Free && refArg.localIdx > 0 && f.v6StructBaseLocal == refArg.localIdx {
		baseReg = X15
	} else if x14Free && refArg.localIdx > 0 && f.v6StructBase2Local == refArg.localIdx {
		baseReg = X14
	} else {
		refReg := loadArg(X16, refArg, 4)
		if refReg == ZR {
			return -1
		}
		if !refArg.nonNull {
			fallback = append(fallback, f.a.Cbz32(refReg))
		}
		if x15Free && !v6types.IsTracedRef(sk) && refArg.localIdx > 0 && len(fallback) == 0 && refReg != X15 && !(valArg.kind == 1 && valArg.reg == X15) && (f.v6StructBaseLocal == 0 || !x14Free) {
			baseReg = X15
			f.a.AddShifted(X15, gcCageBaseReg, refReg, 2, false)
			f.v6StructBaseLocal = refArg.localIdx
			f.v6StructBaseStackID = nilNodeID
		} else {
			baseReg = X14
			f.a.AddShifted(X14, gcCageBaseReg, refReg, 2, false)
			if x14Free && refArg.localIdx > 0 && len(fallback) == 0 && refReg != X14 && !(valArg.kind == 1 && valArg.reg == X14) {
				f.v6StructBase2Local = refArg.localIdx
			} else {
				f.v6StructBase2Local = 0
			}
		}
	}
	if v6types.IsTracedRef(sk) {
		isFreshNursery := refArg.localIdx > 0 && f.v6IsLocalFreshNursery(refArg.localIdx-1)
		skipCard := isFreshNursery || (valArg.kind == 0 && (valArg.constVal == 0 || (valArg.constVal&1) == 1))
		if isFreshNursery {
			valReg := loadArg(X17, valArg, 4)
			f.st32(baseReg, int32(off), valReg)
		} else if !skipCard && len(f.a.B)+len(f.v6ColdBuf) < 512*1024-96 && len(fallback) <= len(f.v6LastPFFallbacks) {
			// Fast 3-instruction nursery-only path: when BarrierFlags == 0 (no tenured/LOS
			// objects exist and MarkActive == 0), skip SATB and card-table store completely.
			// When BarrierFlags != 0, execute SATB (if bit 1) + store + card mark out-of-line
			// in v6ColdBuf with zero spills and zero Go calls (unless SATB chunk is full).
			f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffBarrierFlags)
			barrierSite := f.a.Cbnz32(X17)
			valReg := loadArg(X17, valArg, 4)
			f.st32(baseReg, int32(off), valReg)
			resumePC := f.a.Len()

			mainBuf := f.a.B
			f.a.B = f.v6ColdBuf
			stubOff := f.a.Len()
			f.a.TbzTo(X17, 1, 9) // skip 8-insn SATB body if MarkActive (bit 1) == 0
			f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
			f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
			f.cmpRR(X16, X17, true)
			satbFull := f.a.Bcond(condAE)
			f.ld32(X17, baseReg, int32(off))
			f.st32(X16, 0, X17)
			f.a.AddImm64(X16, X16, 4)
			f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)
			coldValReg := loadArg(X17, valArg, 4)
			f.st32(baseReg, int32(off), coldValReg)
			if off%4 == 0 && refArg.kind == 1 && refArg.reg != X16 && refArg.reg != X17 {
				if off == 0 {
					f.a.LsrImm(X16, refArg.reg, 7, false)
				} else {
					f.a.AddImm64(X16, refArg.reg, off>>2)
					f.a.LsrImm(X16, X16, 7, false)
				}
				f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffCardTableBase))
				f.a.MovImm32(X14, int32(cage.CardBothDirty))
				f.a.StrIdxUXTW(X14, X17, X16, 1)
			} else {
				f.a.AddImm64(X14, baseReg, off)
				f.emitV6CardMark(X14)
			}
			// Cold path clobbered X14 for card mark; restore X14 if a pinned local is cached there.
			if f.v6StructBase2Local > 0 && f.v6StructBase2Local-1 < f.nLocals {
				if d := f.locals[f.v6StructBase2Local-1]; d.reg != regNone && (d.state == lsReg || d.state == lsStackReg) {
					f.a.AddShifted(X14, gcCageBaseReg, d.reg, 2, false)
				} else {
					f.v6StructBase2Local = 0
				}
			}
			backBranch := f.a.Branch()
			f.patchBranch19(satbFull, f.a.Len())
			f.v6ColdBuf = f.a.B
			f.a.B = mainBuf
			var fbs [6]int
			fbs[0] = barrierSite
			f.v6ColdStubs = append(f.v6ColdStubs, v6ColdStub{
				fallbacks:  fbs,
				nFallbacks: 1,
				stubOff:    stubOff,
				backBranch: backBranch,
				resumePC:   resumePC,
				retOff:     -1,
			})
		} else {
			f.emitV6PreFlushSATB(baseReg, int32(off), &fallback)

			valReg := loadArg(X17, valArg, 4)
			f.st32(baseReg, int32(off), valReg)
			// Null and unboxed i31ref constants can never reference nursery or EvacCandidate objects.
			if !skipCard {
				f.v6StructBase2Local = 0
				if off%4 == 0 && refArg.kind == 1 && refArg.reg != X16 && refArg.reg != X17 {
					// ((objRef << 2) + off) >> 9 == (objRef + (off >> 2)) >> 7:
					// breaks serial dependency on baseReg and saves 1 instruction.
					if off == 0 {
						f.a.LsrImm(X16, refArg.reg, 7, false)
					} else {
						f.a.AddImm64(X16, refArg.reg, off>>2)
						f.a.LsrImm(X16, X16, 7, false)
					}
					f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffCardTableBase))
					f.a.MovImm32(X14, int32(cage.CardBothDirty))
					f.a.StrIdxUXTW(X14, X17, X16, 1)
				} else {
					f.a.AddImm64(X14, baseReg, off)
					f.emitV6CardMark(X14)
				}
			}
		}
	} else {
		valReg := loadArg(X17, valArg, size)
		if size == 4 {
			f.st32(baseReg, int32(off), valReg)
		} else {
			f.st64(baseReg, int32(off), valReg)
		}
	}

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-struct-set-preflush-native")
	return done
}

// v6ArraySetPreFlushShortcut emits a zero-flush inline array.set for traced
// WasmRef elements before f.flush(). On the fast path (MarkActive == 0, or
// MarkActive != 0 with room in the local SATB chunk), it skips f.flush(),
// spillLocalsForClobbers, and the Go helper completely while preserving bounds
// checking, SATB oldVal logging, and the dual-bit card mark (Invariant 6).
func (f *fn) v6ArraySetPreFlushShortcut(typeIndex uint32, refArg, idxArg, valArg v6StructPreFlushArg) int {
	f.v6StructBase2Local = 0
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || !v6types.IsTracedRef(sk) {
		return -1
	}
	// Scratch regs used: X14, X16, X17 (leaving X12/X13 free for live operands!).
	isScratch := func(a v6StructPreFlushArg) bool {
		return a.kind == 1 && (a.reg == X14 || a.reg == X16 || a.reg == X17)
	}
	if isScratch(refArg) || isScratch(idxArg) || isScratch(valArg) {
		return -1
	}

	var fbBuf [4]int
	fallback := fbBuf[:0]

	loadArg := func(dst Reg, a v6StructPreFlushArg) Reg {
		switch a.kind {
		case 0:
			if a.constVal == 0 {
				return ZR
			}
			f.a.MovImm32(dst, int32(a.constVal))
			return dst
		case 1:
			return a.reg
		case 2:
			f.ld32(dst, SP, f.spillOff(a.slot))
			return dst
		case 3:
			f.ld32(dst, SP, f.localOff(a.slot))
			return dst
		case 4:
			f.ld64(dst, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(dst, dst, int32(a.slot*8))
			f.ld32(dst, dst, 0)
			return dst
		}
		return dst
	}

	hoistedBase, hoistedLen := regNone, regNone
	var hoistedBCE bool
	var hoistedCheckedMask *uint64
	if f.v6ArrLoopDepth != 0 && refArg.localIdx > 0 {
		lidx := refArg.localIdx - 1
		if lidx == f.v6ArrLocal && f.v6ArrBaseReg != regNone {
			hoistedBase, hoistedLen, hoistedBCE = f.v6ArrBaseReg, f.v6ArrLenReg, f.v6ArrBCE1
			hoistedCheckedMask = &f.v6ArrCheckedIdx1
		} else if lidx == f.v6ArrLocal2 && f.v6ArrBaseReg2 != regNone {
			hoistedBase, hoistedLen, hoistedBCE = f.v6ArrBaseReg2, f.v6ArrLenReg2, f.v6ArrBCE2
			hoistedCheckedMask = &f.v6ArrCheckedIdx2
		}
	}
	if hoistedBase != regNone {
		if idxArg.kind == 0 && idxArg.constVal <= 0xFFF {
			f.a.CmpImm32(hoistedLen, uint32(idxArg.constVal))
			fallback = append(fallback, f.a.Bcond(condBE)) // len <= K <=> K >= len
			if idxArg.constVal <= 1020 {
				f.a.AddImm64(X14, hoistedBase, uint32(idxArg.constVal)*4)
			} else {
				f.a.MovImm32(X16, int32(idxArg.constVal))
				f.a.AddExtUXTWShift(X14, hoistedBase, X16, 2)
			}
		} else {
			idxReg := loadArg(X16, idxArg)
			idxLocal := idxArg.localIdx - 1
			alreadyChecked := idxLocal >= 0 && idxLocal < 64 && (*hoistedCheckedMask&(1<<uint(idxLocal))) != 0
			if !(hoistedBCE && idxLocal >= 0 && idxLocal == f.v6ArrBCEIdxLocal) && !alreadyChecked {
				f.cmpRR(idxReg, hoistedLen, false)
				fallback = append(fallback, f.a.Bcond(condAE))
				if idxLocal >= 0 && idxLocal < 64 {
					*hoistedCheckedMask |= 1 << uint(idxLocal)
				}
			}
			f.a.AddExtUXTWShift(X14, hoistedBase, idxReg, 2)
		}
	} else {
		refReg := loadArg(X16, refArg)
		if refReg == ZR {
			return -1
		}
		if !refArg.nonNull {
			fallback = append(fallback, f.a.Cbz32(refReg))
		}
		f.a.AddShifted(X14, gcCageBaseReg, refReg, 2, false)

		idxReg := loadArg(X16, idxArg)
		f.ld32(X17, X14, v6types.ArrayLengthOffset)
		f.cmpRR(idxReg, X17, false)
		fallback = append(fallback, f.a.Bcond(condAE))

		// Compute slotAddr = X14 + ArrayPayloadOffset + (uint64(uint32(idx)) << 2).
		if idxArg.kind == 0 && idxArg.constVal <= 1020 {
			f.a.AddImm64(X14, X14, v6types.ArrayPayloadOffset+uint32(idxArg.constVal)*4)
		} else {
			f.a.AddImm64(X14, X14, v6types.ArrayPayloadOffset)
			f.a.AddExtUXTWShift(X14, X14, idxReg, 2)
		}
	}

	isFreshNursery := refArg.localIdx > 0 && f.v6IsLocalFreshNursery(refArg.localIdx-1)
	if isFreshNursery {
		valReg := loadArg(X17, valArg)
		f.st32(X14, 0, valReg)
		done := f.finishV6PreFlush(fallback)
		f.stats.peep("gc-v6-array-set-preflush-fresh")
		return done
	}
	skipCard := valArg.kind == 0 && (valArg.constVal == 0 || (valArg.constVal&1) == 1)
	mayBeI31 := false
	if !skipCard {
		if elemField, ok := f.stagedArrayType(typeIndex); ok && !elemField.Storage().Packed() {
			vt := elemField.Storage().Val()
			if vt.Kind() == wasm.ValRef {
				h := vt.Ref().Heap()
				if h.Kind() == wasm.HeapAbs {
					switch h.Abs() {
					case wasm.HeapI31, wasm.HeapNone, wasm.HeapNoExtern, wasm.HeapNoFunc, wasm.HeapNoExn:
						skipCard = true
					case wasm.HeapAny, wasm.HeapEq:
						mayBeI31 = true
					}
				}
			}
		}
	}
	if !skipCard && len(f.a.B)+len(f.v6ColdBuf) < 512*1024-96 && len(fallback) <= len(f.v6LastPFFallbacks) {
		// Fast 3-instruction nursery-only path: when BarrierFlags == 0, skip SATB + card mark.
		f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffBarrierFlags)
		barrierSite := f.a.Cbnz32(X17)
		valReg := loadArg(X17, valArg)
		f.st32(X14, 0, valReg)
		resumePC := f.a.Len()

		mainBuf := f.a.B
		f.a.B = f.v6ColdBuf
		stubOff := f.a.Len()
		f.a.TbzTo(X17, 1, 9) // skip 8-insn SATB body if MarkActive (bit 1) == 0
		f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
		f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
		f.cmpRR(X16, X17, true)
		satbFull := f.a.Bcond(condAE)
		f.ld32(X17, X14, 0)
		f.st32(X16, 0, X17)
		f.a.AddImm64(X16, X16, 4)
		f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X16)
		coldValReg := loadArg(X17, valArg)
		f.st32(X14, 0, coldValReg)
		if mayBeI31 && coldValReg != ZR {
			f.a.TbnzTo(coldValReg, 0, 6)
		}
		f.emitV6CardMark(X14)
		backBranch := f.a.Branch()
		f.patchBranch19(satbFull, f.a.Len())
		f.v6ColdBuf = f.a.B
		f.a.B = mainBuf
		var fbs [6]int
		fbs[0] = barrierSite
		f.v6ColdStubs = append(f.v6ColdStubs, v6ColdStub{
			fallbacks:  fbs,
			nFallbacks: 1,
			stubOff:    stubOff,
			backBranch: backBranch,
			resumePC:   resumePC,
			retOff:     -1,
		})
	} else {
		// Out-of-line Yuasa SATB barrier when MarkActive != 0.
		f.emitV6PreFlushSATB(X14, 0, &fallback)

		valReg := loadArg(X17, valArg)
		f.st32(X14, 0, valReg)
		if !skipCard {
			if mayBeI31 && valReg != ZR {
				// Unboxed i31ref (low bit 1) never points to nursery/EvacCandidate objects.
				f.a.TbnzTo(valReg, 0, 6)
			}
			f.emitV6CardMark(X14)
		}
	}

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-set-preflush-native")
	return done
}

// v6AnyConvertExternPreFlushShortcut handles any.convert_extern in 2 instructions
// for all 32-bit v6 WasmRefs (upper 32 bits == 0), falling back to the Go helper
// only for legacy 64-bit host/const-expr externref handles (upper 32 bits != 0).
func (f *fn) v6AnyConvertExternPreFlushShortcut(refArg v6StructPreFlushArg, dstReg Reg) int {
	if refArg.kind == 1 && (refArg.reg == X16 || refArg.reg == X17) {
		return -1
	}
	var srcReg Reg
	switch refArg.kind {
	case 0:
		if refArg.constVal>>32 != 0 {
			return -1
		}
		if refArg.constVal == 0 {
			f.a.MovImm32(dstReg, 0)
		} else {
			f.a.MovImm64(dstReg, refArg.constVal)
		}
		f.stats.peep("gc-v6-any-convert-extern-const")
		return f.finishV6PreFlush(nil)
	case 1:
		srcReg = refArg.reg
	case 2:
		f.ld64(X16, SP, f.spillOff(refArg.slot))
		srcReg = X16
	case 3:
		f.ld64(X16, SP, f.localOff(refArg.slot))
		srcReg = X16
	case 4:
		f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(X16, X16, int32(refArg.slot*8))
		f.ld64(X16, X16, 0)
		srcReg = X16
	default:
		return -1
	}
	f.a.LsrImm(X17, srcReg, 32, false)
	slow := f.a.Cbnz64(X17)
	if dstReg != srcReg {
		f.a.MovReg64(dstReg, srcReg)
	}
	done := f.finishV6PreFlush([]int{slow})
	f.stats.peep("gc-v6-any-convert-extern-fast")
	return done
}

// v6TypeSuperDepth returns the static supertype chain depth (0 = root) and
// finality of a concrete struct or array typeIndex.
func (f *fn) v6TypeSuperDepth(typeIndex uint32) (depth int, isFinal bool, ok bool) {
	if f.m == nil {
		return 0, false, false
	}
	st, ok := f.m.TypeSubType(typeIndex)
	if !ok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
		return 0, false, false
	}
	isFinal = st.Final
	cur := st
	for len(cur.Supers) > 0 && depth < gc.NativeInstanceViewV6SuperDisplayMaxDepth {
		depth++
		next, nok := f.m.TypeSubType(cur.Supers[0].Index)
		if !nok {
			return 0, false, false
		}
		cur = next
	}
	if len(cur.Supers) > 0 {
		return gc.NativeInstanceViewV6SuperDisplayMaxDepth, isFinal, true
	}
	return depth, isFinal, true
}

func (f *fn) v6CanInlineConcreteTypeCheck(typeIndex uint32, exactTarget bool) bool {
	depth, isFinal, ok := f.v6TypeSuperDepth(typeIndex)
	return ok && (isFinal || exactTarget || depth < gc.NativeInstanceViewV6SuperDisplayMaxDepth)
}

// emitV6LoadExpectedHeader loads the 4-byte expected v6 HeaderWord for typeIndex
// into dst. For typeIndex < CtxInlineHeaderCount, the hot path is 2 straight-line
// instructions (LDR + not-taken CBZ) with the multi-instance NativeInstanceView
// fallback placed out-of-line in f.v6ColdBuf.
func (f *fn) emitV6LoadExpectedHeader(dst Reg, typeIndex uint32) {
	if typeIndex < v6gc.CtxInlineHeaderCount {
		f.ld32(dst, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders)+int32(typeIndex*4))
		if len(f.a.B)+len(f.v6ColdBuf) < 512*1024-64 {
			missSite := f.a.Cbz32(dst)
			resumePC := f.a.Len()
			mainBuf := f.a.B
			f.a.B = f.v6ColdBuf
			stubOff := f.a.Len()
			f.ld64(dst, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			backBranch := f.a.Branch()
			f.v6ColdBuf = f.a.B
			f.a.B = mainBuf
			var fbs [6]int
			fbs[0] = missSite
			f.v6ColdStubs = append(f.v6ColdStubs, v6ColdStub{
				fallbacks:  fbs,
				nFallbacks: 1,
				stubOff:    stubOff,
				backBranch: backBranch,
				resumePC:   resumePC,
				retOff:     -1,
			})
			return
		}
		haveHdr := f.a.Cbnz32(dst)
		f.ld64(dst, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		f.patchBranch19(haveHdr, f.a.Len())
		return
	}
	f.ld64(dst, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.ld32(dst, dst, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.ld64(dst, dst, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(dst, dst, int32(typeIndex*4))
	}
}

// v6TryEmitRefTestDirect lowers ref.test / ref.test_null directly in registers
// (zero flush, zero Go park) for abstract heap types (any, eq, struct, array),
// concrete final/exact types, and non-final concrete struct/array types up to
// supertype depth 15 via the flat V6SuperDisplay table.
func (f *fn) v6TryEmitRefTestDirect(heap int64, nullable, exactTarget bool) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	testedLocal := f.v6TopLocalIdx()
	isKnownHeapRef := testedLocal >= 0 && testedLocal < 64 && f.v6HeapRefLocalMask&(1<<uint(testedLocal)) != 0
	isKnownNonNull := isKnownHeapRef && f.v6IsLocalNonNull(testedLocal)
	recordProven := func(cachedX15 bool) {
		if testedLocal >= 0 && f.s.back() != nil {
			f.v6LastRefTestNode = f.s.id(f.s.back())
			f.v6LastRefTestLocal = int32(testedLocal + 1)
			f.v6LastRefTestHeap = heap
			f.v6LastRefTestNullable = nullable
			f.v6LastRefTestExact = exactTarget
			f.v6LastRefTestX15 = cachedX15
		}
	}
	if heap >= 0 {
		typeIndex := uint32(heap)
		if typeIndex > 4095 {
			return false
		}
		depth, isFinal, ok := f.v6TypeSuperDepth(typeIndex)
		if !ok {
			return false
		}
		needSubtype := !isFinal && !exactTarget
		if needSubtype && depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
			return false
		}
		src, owned := f.materializeRead(f.popValue())
		x15Free := !needSubtype && !nullable && testedLocal >= 0 && src != X15 &&
			!(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
		dst := src
		preZeroed := false
		if !needSubtype && !owned {
			avoid := maskOf(src)
			if x15Free {
				avoid = avoid.add(X15)
			}
			dst = f.allocReg(avoid)
			if !nullable && (!isKnownHeapRef || !isKnownNonNull) {
				f.a.MovImm32(dst, 0)
				preZeroed = true
			}
		}
		isNull := -1
		failI31 := -1
		failExt := -1
		isNotI31 := testedLocal >= 0 && testedLocal < 64 && f.v6NotI31LocalMask&(1<<uint(testedLocal)) != 0
		if isKnownHeapRef {
			if !isKnownNonNull {
				isNull = f.a.Cbz64(src)
			}
		} else {
			isNull = f.a.Cbz64(src)
			if !isNotI31 {
				f.a.TstImm32(src, 1)
				failI31 = f.a.Bcond(condNE)
			}
			if !f.moduleHasOnlyLocalFuncRefs() {
				f.a.LsrImm(X16, src, 28, false)
				f.cmpImm(X16, 15, true)
				failExt = f.a.Bcond(condAE)
			}
		}
		baseReg := X16
		if x15Free {
			baseReg = X15
			f.v6StructBaseLocal = 0
			f.v6StructBaseStackID = nilNodeID
		}
		// Load 4-byte live header from [CAGE_BASE + (src << 2)].
		if !needSubtype {
			f.a.AddShifted(baseReg, gcCageBaseReg, src, 2, false)
			f.ld32(X16, baseReg, 0)
			f.emitV6LoadExpectedHeader(X17, typeIndex)
			f.cmpRR(X16, X17, false)
			f.a.Cset32(dst, condE)
			if preZeroed {
				end := f.a.Len()
				if failI31 >= 0 {
					f.patchBranch19(failI31, end)
				}
				if failExt >= 0 {
					f.patchBranch19(failExt, end)
				}
				if isNull >= 0 {
					f.patchBranch19(isNull, end)
				}
			} else if failI31 >= 0 || failExt >= 0 || isNull >= 0 {
				done := f.a.Branch()
				if failI31 >= 0 || failExt >= 0 || (isNull >= 0 && !nullable) {
					failLabel := f.a.Len()
					if failI31 >= 0 {
						f.patchBranch19(failI31, failLabel)
					}
					if failExt >= 0 {
						f.patchBranch19(failExt, failLabel)
					}
					if isNull >= 0 && !nullable {
						f.patchBranch19(isNull, failLabel)
					}
					f.a.MovImm32(dst, 0)
				}
				var doneFail int = -1
				if isNull >= 0 && nullable {
					if failI31 >= 0 || failExt >= 0 {
						doneFail = f.a.Branch()
					}
					f.patchBranch19(isNull, f.a.Len())
					f.a.MovImm32(dst, 1)
				}
				end := f.a.Len()
				f.patchBranch26(done, end)
				if doneFail >= 0 {
					f.patchBranch26(doneFail, end)
				}
			}
			f.pushReg(dst, mtI32)
			recordProven(x15Free && dst != X15)
			f.stats.peep("gc-v6-ref-test-final-direct")
			return true
		}
		f.a.AddShifted(baseReg, gcCageBaseReg, src, 2, false)
		f.ld32(X16, baseReg, 0)
		ref := src
		if !owned {
			ref = f.allocReg(0)
		}
		f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		// Non-final concrete type: 2-cycle exact-header fast path + inline V6SuperDisplay check.
		if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld32(ref, X17, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(ref, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(ref, ref, int32(typeIndex*4))
		}
		f.cmpRR(X16, ref, false)
		passExact := f.a.Bcond(condE)
		// Subtype check: X16 = objTypeID, ref = targetTypeID, X17 = NativeInstanceView.
		tmp := f.allocReg(maskOf(ref))
		f.a.LsrImm(X16, X16, 8, true)
		f.a.LsrImm(ref, ref, 8, true)
		f.ld32(tmp, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
		f.cmpRR(X16, tmp, false)
		failOOB := f.a.Bcond(condAE)
		f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
		f.a.AddShifted(X17, X17, X16, 6, false) // row = base + objTypeID*64
		f.ld32(X16, X17, int32(depth*4))
		f.cmpRR(X16, ref, false)
		f.a.Cset32(ref, condE)
		f.release(tmp)
		doneSub := f.a.Branch()

		passExactLabel := f.a.Len()
		f.patchBranch19(passExact, passExactLabel)
		if nullable && isNull >= 0 {
			f.patchBranch19(isNull, passExactLabel)
		}
		f.a.MovImm32(ref, 1)
		doneExact := f.a.Branch()

		failLabel := f.a.Len()
		if failI31 >= 0 {
			f.patchBranch19(failI31, failLabel)
		}
		if failExt >= 0 {
			f.patchBranch19(failExt, failLabel)
		}
		if !nullable && isNull >= 0 {
			f.patchBranch19(isNull, failLabel)
		}
		f.patchBranch19(failOOB, failLabel)
		f.a.MovImm32(ref, 0)
		end := f.a.Len()
		f.patchBranch26(doneSub, end)
		f.patchBranch26(doneExact, end)
		f.pushReg(ref, mtI32)
		recordProven(false)
		f.stats.peep("gc-v6-ref-test-sub-direct")
		return true
	}
	switch heap {
	case -20: // i31: in v6 all WasmRefs are 32-bit; (ref >> 32) == 0 && ((ref & 1) == 1 || (nullable && ref == 0))
		src, owned := f.materializeRead(f.popValue())
		dst := src
		if !owned {
			dst = f.allocReg(0)
		}
		f.a.LsrImm(X17, src, 32, false)
		f.cmpImm(X17, 0, true)
		f.a.Cset32(X17, condE)
		if nullable {
			f.cmpImm(src, 0, true)
			f.a.Cset32(X16, condE)
			f.a.AndImm32(dst, src, 1)
			f.a.Orr32(dst, dst, X16)
		} else {
			f.a.AndImm32(dst, src, 1)
		}
		f.a.And32(dst, dst, X17)
		f.pushReg(dst, mtI32)
		recordProven(false)
		f.stats.peep("gc-v6-ref-test-i31-direct")
		return true
	case -15: // none: only null passes (when nullable)
		ref := f.materialize(f.popValue())
		if nullable {
			f.cmpImm(ref, 0, true)
			f.a.Cset32(ref, condE)
		} else {
			f.a.MovImm32(ref, 0)
		}
		f.pushReg(ref, mtI32)
		f.stats.peep("gc-v6-ref-test-none-direct")
		return true
	case -18: // any
		ref := f.materialize(f.popValue())
		if nullable {
			f.a.MovImm32(ref, 1)
		} else {
			f.cmpImm(ref, 0, true)
			f.a.Cset32(ref, condNE)
		}
		f.pushReg(ref, mtI32)
		f.stats.peep("gc-v6-ref-test-any-direct")
		return true
	case -19: // eq (i31 | struct | array; excludes extern handles >= ExternValBase and non-zero upper 32 bits)
		ref := f.materialize(f.popValue())
		isNull := f.a.Cbz64(ref)
		f.a.LsrImm(X16, ref, 32, false)
		failHigh := f.a.Cbnz64(X16)
		f.a.TstImm64(ref, 1)
		passI31 := f.a.Bcond(condNE)
		f.a.MovImm64(X16, uint64(v6types.HeapRefMin))
		f.a.Sub64(X16, ref, X16)
		f.a.MovImm64(X17, uint64(v6types.ExternValBase-v6types.HeapRefMin))
		f.cmpRR(X16, X17, true)
		f.a.Cset32(ref, condB)
		done := f.a.Branch()

		passLabel := f.a.Len()
		f.patchBranch19(passI31, passLabel)
		if nullable {
			f.patchBranch19(isNull, passLabel)
		}
		f.a.MovImm32(ref, 1)
		donePass := f.a.Branch()

		failLabel := f.a.Len()
		f.patchBranch19(failHigh, failLabel)
		if !nullable {
			f.patchBranch19(isNull, failLabel)
		}
		f.a.MovImm32(ref, 0)
		end := f.a.Len()
		f.patchBranch26(done, end)
		f.patchBranch26(donePass, end)
		f.pushReg(ref, mtI32)
		f.stats.peep("gc-v6-ref-test-eq-direct")
		return true
	case -21, -22: // struct (-21) or array (-22)
		ref := f.materialize(f.popValue())
		isNull := f.a.Cbz64(ref)
		f.a.TstImm64(ref, 1)
		failI31 := f.a.Bcond(condNE)
		f.a.MovImm64(X16, uint64(v6types.HeapRefMin))
		f.a.Sub64(X16, ref, X16)
		f.a.MovImm64(X17, uint64(v6types.ExternValBase-v6types.HeapRefMin))
		f.cmpRR(X16, X17, true)
		failExt := f.a.Bcond(condAE)
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X16, X16, 0)
		f.a.TstImm64(X16, uint64(v6types.HeaderFlagIsArray))
		if heap == -21 {
			f.a.Cset32(ref, condE)
		} else {
			f.a.Cset32(ref, condNE)
		}
		done := f.a.Branch()

		failLabel := f.a.Len()
		f.patchBranch19(failI31, failLabel)
		f.patchBranch19(failExt, failLabel)
		if !nullable {
			f.patchBranch19(isNull, failLabel)
		}
		f.a.MovImm32(ref, 0)
		var doneFail int
		if nullable {
			doneFail = f.a.Branch()
			f.patchBranch19(isNull, f.a.Len())
			f.a.MovImm32(ref, 1)
		}
		end := f.a.Len()
		f.patchBranch26(done, end)
		if nullable {
			f.patchBranch26(doneFail, end)
		}
		f.pushReg(ref, mtI32)
		f.stats.peep("gc-v6-ref-test-abs-direct")
		return true
	default:
		return false
	}
}

// v6TryEmitRefCastStructGetDirect fuses `ref.cast (ref $T); struct.get* $T $F`
// for final/exact concrete struct types into a single check + load without
// materializing or copying an intermediate ref register. When X15 already holds
// the decoded cage base of the local (e.g. after reading a MoonBit ADT tag via
// `struct.get $Base 0`), the entire cast+get compiles to 5 instructions with
// zero local reload and zero cage decode.
func (f *fn) v6TryEmitRefCastStructGetDirect(heap int64, nullable, exactTarget bool, r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || nullable || heap < 0 {
		return false
	}
	typeIndex := uint32(heap)
	if typeIndex > 4095 {
		return false
	}
	// If already proven, let v6TryEmitRefCastDirect elide the cast (0 insns).
	if f.v6ProvenTypeLocal != 0 && f.v6TopLocalIdx() == int(f.v6ProvenTypeLocal-1) &&
		heap == f.v6ProvenTypeHeap && !f.v6ProvenTypeNullable && (f.v6ProvenTypeExact || !exactTarget) {
		return false
	}
	_, isFinal, ok := f.v6TypeSuperDepth(typeIndex)
	if !ok || (!isFinal && !exactTarget) {
		return false
	}
	// Peek next instruction: must be `0xFB <2|3|4> <typeIndex> <fieldIndex>`.
	scan := *r
	op, err := scan.Byte()
	if err != nil || op != 0xFB {
		return false
	}
	gSub, err := scan.U32()
	if err != nil || (gSub != 2 && gSub != 3 && gSub != 4) {
		return false
	}
	gType, err := scan.U32()
	if err != nil || gType != typeIndex {
		return false
	}
	fieldIndex, err := scan.U32()
	if err != nil {
		return false
	}
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return false
	}
	size := v6types.StorageSize(sk)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	if size == 1 && off >= 4096 {
		return false
	}
	if size == 2 && off >= 8190 {
		return false
	}
	st, ok := f.m.TypeSubType(typeIndex)
	if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIndex) >= len(st.Comp.Fields) {
		return false
	}
	fld := st.Comp.Fields[fieldIndex]
	var resultType wasm.ValType
	if fld.Storage().Packed() {
		resultType = wasm.I32
	} else {
		resultType = fld.Storage().Val()
	}
	mt := mtOf(resultType)
	isFloat := mt == mtF32 || mt == mtF64
	if !isFloat && mt != mtI32 && mt != mtI64 {
		return false
	}

	srcLocal := f.v6TopLocalIdx()
	x15Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
	x15Hit := x15Free && srcLocal >= 0 && f.v6StructBaseLocal == srcLocal+1

	var baseReg Reg
	var reuseReg Reg = regNone
	if x15Hit {
		f.popValue()
		baseReg = X15
	} else {
		isKnownHeapRef := srcLocal >= 0 && srcLocal < 64 && f.v6HeapRefLocalMask&(1<<uint(srcLocal)) != 0
		isKnownNonNull := isKnownHeapRef && f.v6IsLocalNonNull(srcLocal)
		isNotI31 := srcLocal >= 0 && srcLocal < 64 && f.v6NotI31LocalMask&(1<<uint(srcLocal)) != 0
		src, owned := f.materializeRead(f.popValue())
		if isKnownHeapRef {
			if !isKnownNonNull {
				f.trapIfZero(src, true, true, trapCastFailure)
			}
		} else {
			f.trapIfZero(src, true, true, trapCastFailure)
			if !isNotI31 {
				f.a.TstImm32(src, 1)
				f.trapIf(condNE, trapCastFailure)
			}
			if !f.moduleHasOnlyLocalFuncRefs() {
				f.a.LsrImm(X16, src, 28, false)
				f.cmpImm(X16, 15, true)
				f.trapIf(condAE, trapCastFailure)
			}
		}
		baseReg = X16
		if x15Free && src != X15 {
			baseReg = X15
		}
		f.a.AddShifted(baseReg, gcCageBaseReg, src, 2, false)
		if owned {
			if !isFloat && src != X15 {
				reuseReg = src
			} else {
				f.release(src)
			}
		}
	}

	// Verify exact header at [baseReg, #0].
	f.ld32(X16, baseReg, 0)
	f.emitV6LoadExpectedHeader(X17, typeIndex)
	f.cmpRR(X16, X17, false)
	f.trapIf(condNE, trapCastFailure)

	// Load field directly from [baseReg, #off].
	if isFloat {
		fdst := f.allocFReg(0)
		f.a.FLoadDisp(fdst, baseReg, int32(off), mt == mtF64)
		f.pushFReg(fdst, mt)
	} else {
		dst := reuseReg
		if dst == regNone {
			avoid := regMask(0)
			if baseReg == X15 {
				avoid = maskOf(X15)
			}
			dst = f.allocReg(avoid)
		}
		switch size {
		case 1:
			f.a.Ldrb(dst, baseReg, off)
			if gSub == 3 {
				f.a.Sxtb(dst, dst, true)
			}
		case 2:
			f.a.Ldrh(dst, baseReg, off)
			if gSub == 3 {
				f.a.Sxth(dst, dst, true)
			}
		case 4:
			f.ld32(dst, baseReg, int32(off))
		case 8:
			f.ld64(dst, baseReg, int32(off))
		}
		e := f.pushReg(dst, mt)
		if mt == mtI32 {
			e.st.setValueFacts(factUpper32Zero)
		}
		if v6types.IsTracedRef(sk) {
			e.st.setGCRoot(true)
		}
		if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
			f.v6NonNullStackID = f.s.id(e)
		}
	}

	if srcLocal >= 0 {
		f.v6MarkLocalNullChecked(srcLocal)
		f.v6ProvenTypeLocal = int32(srcLocal + 1)
		f.v6ProvenTypeHeap = heap
		f.v6ProvenTypeNullable = false
		f.v6ProvenTypeExact = exactTarget
	}
	if baseReg == X15 {
		f.v6StructBaseStackID = nilNodeID
		if srcLocal >= 0 {
			f.v6StructBaseLocal = srcLocal + 1
		} else {
			f.v6StructBaseLocal = 0
		}
	}
	*r = scan
	f.stats.peep("gc-v6-ref-cast-struct-get-fused")
	return true
}

// v6TryEmitRefCastDirect lowers ref.cast / ref.cast_null directly in registers
// (zero flush, zero Go park) for abstract heap types (any, eq, struct, array),
// concrete final/exact types, and non-final concrete struct/array types up to
// supertype depth 15 via the flat V6SuperDisplay table.
func (f *fn) v6TryEmitRefCastDirect(heap int64, nullable, exactTarget bool) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	// If the top-of-stack local already passed an equivalent or stricter ref.test
	// guarding the current if-then arm, the cast is guaranteed to succeed (0 insns).
	if f.v6ProvenTypeLocal != 0 && f.v6TopLocalIdx() == int(f.v6ProvenTypeLocal-1) &&
		heap == f.v6ProvenTypeHeap && (!f.v6ProvenTypeNullable || nullable) && (f.v6ProvenTypeExact || !exactTarget) {
		if !nullable {
			if top := f.s.back(); top != nil {
				f.v6NonNullStackID = f.s.id(top)
			}
		}
		f.stats.peep("gc-v6-ref-cast-proven-elide")
		return true
	}
	if heap >= 0 {
		typeIndex := uint32(heap)
		if typeIndex > 4095 {
			return false
		}
		depth, isFinal, ok := f.v6TypeSuperDepth(typeIndex)
		if !ok {
			return false
		}
		needSubtype := !isFinal && !exactTarget
		if needSubtype && depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
			return false
		}
		srcLocal := f.v6TopLocalIdx()
		isKnownHeapRef := srcLocal >= 0 && srcLocal < 64 && f.v6HeapRefLocalMask&(1<<uint(srcLocal)) != 0
		isKnownNonNull := isKnownHeapRef && f.v6IsLocalNonNull(srcLocal)
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		doneNull := -1
		isNotI31 := srcLocal >= 0 && srcLocal < 64 && f.v6NotI31LocalMask&(1<<uint(srcLocal)) != 0
		if isKnownHeapRef {
			if !isKnownNonNull {
				if nullable {
					doneNull = f.a.Cbz64(ref)
				} else {
					f.trapIfZero(ref, true, true, trapCastFailure)
				}
			}
		} else {
			if nullable {
				doneNull = f.a.Cbz64(ref)
			} else {
				f.trapIfZero(ref, true, true, trapCastFailure)
			}
			if !isNotI31 {
				f.a.TstImm32(ref, 1)
				f.trapIf(condNE, trapCastFailure)
			}
			if !f.moduleHasOnlyLocalFuncRefs() {
				// Reject ExternValTable handles (>= 0xF000_0000) and any 64-bit host handles.
				f.a.LsrImm(X16, ref, 28, false)
				f.cmpImm(X16, 15, true)
				f.trapIf(condAE, trapCastFailure)
			}
		}
		x15Free := !nullable && !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID && ref != X15
		baseReg := X16
		x15AlreadyCached := false
		if x15Free {
			baseReg = X15
			if srcLocal >= 0 && f.v6StructBaseLocal == srcLocal+1 {
				x15AlreadyCached = true
			}
		}
		if !x15AlreadyCached {
			f.a.AddShifted(baseReg, gcCageBaseReg, ref, 2, false)
		}
		f.ld32(X16, baseReg, 0)
		if !needSubtype {
			f.emitV6LoadExpectedHeader(X17, typeIndex)
			f.cmpRR(X16, X17, false)
			f.trapIf(condNE, trapCastFailure)
			if doneNull >= 0 {
				f.patchBranch19(doneNull, f.a.Len())
			}
			pushed := f.pushReg(ref, mtI64)
			pushed.st.setGCRoot(gcRoot)
			if !nullable {
				f.v6NonNullStackID = f.s.id(pushed)
				if srcLocal >= 0 {
					f.v6MarkLocalNullChecked(srcLocal)
					f.v6ProvenTypeLocal = int32(srcLocal + 1)
					f.v6ProvenTypeHeap = heap
					f.v6ProvenTypeNullable = false
					f.v6ProvenTypeExact = exactTarget
				}
				if x15Free {
					f.v6StructBaseStackID = f.s.id(pushed)
					if srcLocal >= 0 {
						f.v6StructBaseLocal = srcLocal + 1
					} else {
						f.v6StructBaseLocal = 0
					}
				}
			}
			f.stats.peep("gc-v6-ref-cast-final-direct")
			return true
		}
		f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		// Non-final concrete type: 2-cycle exact-header fast path + inline V6SuperDisplay check.
		tmp := f.allocReg(maskOf(ref))
		if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld32(tmp, X17, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(tmp, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(tmp, tmp, int32(typeIndex*4))
		}
		f.cmpRR(X16, tmp, false)
		passExact := f.a.Bcond(condE)
		tmp2 := f.allocReg(maskOf(ref, tmp))
		f.a.LsrImm(X16, X16, 8, true)
		f.a.LsrImm(tmp, tmp, 8, true)
		f.ld32(tmp2, X17, gc.NativeInstanceViewV6SuperDisplayLenOffset)
		f.cmpRR(X16, tmp2, false)
		f.trapIf(condAE, trapCastFailure)
		f.ld64(X17, X17, gc.NativeInstanceViewV6SuperDisplayOffset)
		f.a.AddShifted(X17, X17, X16, 6, false) // row = base + objTypeID*64
		f.ld32(X16, X17, int32(depth*4))
		f.cmpRR(X16, tmp, false)
		f.trapIf(condNE, trapCastFailure)
		f.release(tmp2)
		f.release(tmp)
		end := f.a.Len()
		f.patchBranch19(passExact, end)
		if doneNull >= 0 {
			f.patchBranch19(doneNull, end)
		}
		pushed := f.pushReg(ref, mtI64)
		pushed.st.setGCRoot(gcRoot)
		if !nullable {
			f.v6NonNullStackID = f.s.id(pushed)
			if x15Free && tmp != X15 && tmp2 != X15 {
				f.v6StructBaseStackID = f.s.id(pushed)
				if srcLocal >= 0 {
					f.v6StructBaseLocal = srcLocal + 1
				} else {
					f.v6StructBaseLocal = 0
				}
			}
		}
		f.stats.peep("gc-v6-ref-cast-sub-direct")
		return true
	}
	switch heap {
	case -20: // i31
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		var doneNull int
		if nullable {
			doneNull = f.a.Cbz64(ref)
		}
		f.a.LsrImm(X16, ref, 32, false)
		f.cmpImm(X16, 0, true)
		f.trapIf(condNE, trapCastFailure)
		f.a.TstImm32(ref, 1)
		f.trapIf(condE, trapCastFailure)
		if nullable {
			f.patchBranch19(doneNull, f.a.Len())
		}
		f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
		f.stats.peep("gc-v6-ref-cast-i31-direct")
		return true
	case -15: // none
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		if nullable {
			f.cmpImm(ref, 0, true)
			f.trapIf(condNE, trapCastFailure)
		} else {
			f.trapAlways(trapCastFailure)
		}
		f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
		f.stats.peep("gc-v6-ref-cast-none-direct")
		return true
	case -18: // any
		if nullable {
			f.stats.peep("gc-v6-ref-cast-any-null-noop")
			return true
		}
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		f.trapIfZero(ref, true, true, trapCastFailure)
		f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
		f.stats.peep("gc-v6-ref-cast-any-direct")
		return true
	case -19: // eq
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		var doneNull int
		if nullable {
			doneNull = f.a.Cbz64(ref)
		} else {
			f.trapIfZero(ref, true, true, trapCastFailure)
		}
		f.a.LsrImm(X16, ref, 32, false)
		f.cmpImm(X16, 0, true)
		f.trapIf(condNE, trapCastFailure)
		f.a.TstImm64(ref, 1)
		passI31 := f.a.Bcond(condNE)
		f.a.MovImm64(X16, uint64(v6types.HeapRefMin))
		f.a.Sub64(X16, ref, X16)
		f.a.MovImm64(X17, uint64(v6types.ExternValBase-v6types.HeapRefMin))
		f.cmpRR(X16, X17, true)
		f.trapIf(condAE, trapCastFailure)
		end := f.a.Len()
		f.patchBranch19(passI31, end)
		if nullable {
			f.patchBranch19(doneNull, end)
		}
		f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
		f.stats.peep("gc-v6-ref-cast-eq-direct")
		return true
	case -21, -22: // struct (-21) or array (-22)
		val := f.popValue()
		gcRoot := val.st.hasGCRoot()
		ref := f.materialize(val)
		var doneNull int
		if nullable {
			doneNull = f.a.Cbz64(ref)
		} else {
			f.trapIfZero(ref, true, true, trapCastFailure)
		}
		f.a.TstImm32(ref, 1)
		f.trapIf(condNE, trapCastFailure)
		if !f.moduleHasOnlyLocalFuncRefs() {
			f.a.LsrImm(X16, ref, 28, false)
			f.cmpImm(X16, 15, true)
			f.trapIf(condAE, trapCastFailure)
		}
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X16, X16, 0)
		f.a.TstImm64(X16, uint64(v6types.HeaderFlagIsArray))
		if heap == -21 {
			f.trapIf(condNE, trapCastFailure)
		} else {
			f.trapIf(condE, trapCastFailure)
		}
		if nullable {
			f.patchBranch19(doneNull, f.a.Len())
		}
		f.pushReg(ref, mtI64).st.setGCRoot(gcRoot)
		f.stats.peep("gc-v6-ref-cast-abs-direct")
		return true
	default:
		return false
	}
}

// v6ArrayGetShortcut emits the v6 inline array.get fast path for 4B/8B elements
// (scalar or traced WasmRef): 1-instruction cage decode, bounds check against
// [addr + 4], and direct element load from [addr + 8 + idx*elemSize].
func (f *fn) v6ArrayGetShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok {
		return -1
	}
	size := v6types.StorageSize(sk)
	if size != 4 && size != 8 {
		return -1
	}
	var fallback []int
	f.emitV6DecodeHeapRef(argSlot, &fallback)
	// Load index from argSlot+1 (32-bit unsigned) and bounds check against [X10 + 4].
	f.ld32(X16, SP, f.spillOff(argSlot+1))
	f.ld32(X17, X10, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, false)
	fallback = append(fallback, f.a.Bcond(condAE))
	// addr = X10 + ArrayPayloadOffset + (idx << shift)
	shift := uint8(2)
	if size == 8 {
		shift = 3
	}
	f.a.AddImm64(X10, X10, v6types.ArrayPayloadOffset)
	f.a.AddShifted(X10, X10, X16, shift, false)
	if size == 4 {
		f.ld32(X16, X10, 0)
	} else {
		f.ld64(X16, X10, 0)
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X16)
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-get-native")
	return done
}

// v6ArraySetShortcut emits the v6 inline array.set fast path for 4B/8B elements:
// scalar stores emit zero barriers; traced WasmRef stores check MarkActive and
// execute the branchless dual-bit card mark (0x03).
func (f *fn) v6ArraySetShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok {
		return -1
	}
	size := v6types.StorageSize(sk)
	if size != 4 && size != 8 {
		return -1
	}
	var fallback []int
	f.emitV6DecodeHeapRef(argSlot, &fallback)
	if v6types.IsTracedRef(sk) {
		f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
		fallback = append(fallback, f.a.Cbnz32(X17))
	}
	f.ld32(X16, SP, f.spillOff(argSlot+1))
	f.ld32(X17, X10, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, false)
	fallback = append(fallback, f.a.Bcond(condAE))
	shift := uint8(2)
	if size == 8 {
		shift = 3
	}
	f.a.AddImm64(X10, X10, v6types.ArrayPayloadOffset)
	f.a.AddShifted(X10, X10, X16, shift, false)
	if v6types.IsTracedRef(sk) {
		f.ld32(X17, SP, f.spillOff(argSlot+2))
		f.st32(X10, 0, X17)
		f.emitV6CardMark(X10)
	} else if size == 4 {
		f.ld32(X17, SP, f.spillOff(argSlot+2))
		f.st32(X10, 0, X17)
	} else {
		f.ld64(X17, SP, f.spillOff(argSlot+2))
		f.st64(X10, 0, X17)
	}
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-set-native")
	return done
}

// v6StructLayout computes total 8-byte-aligned v6 struct size and pointer-free flag.
func (f *fn) v6StructLayout(typeIndex uint32) (size uint32, ptrFree bool, ok bool) {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok {
		return 0, false, false
	}
	var off uint32 = v6types.ObjectHeaderSize
	ptrFree = true
	for i := range layout.FieldLayout {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok {
			return 0, false, false
		}
		if v6types.IsTracedRef(sk) {
			ptrFree = false
		}
		align := v6types.StorageAlign(sk)
		fsize := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		off += fsize
	}
	return v6types.Align8(off), ptrFree, true
}

// emitLoadV6GCRegs loads MUTATOR_CTX (X20) and CAGE_BASE (X19) once at
// function entry. hostCallStub preserves X19/X20 across parked calls.
func (f *fn) emitLoadV6GCRegs() {
	f.ld64(gcMutatorCtxReg, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	j1 := f.a.Cbz64(gcMutatorCtxReg)
	f.ld64(gcMutatorCtxReg, gcMutatorCtxReg, gc.NativeInstanceViewMutatorCtxOffset)
	j2 := f.a.Cbz64(gcMutatorCtxReg)
	f.ld64(gcCageBaseReg, gcMutatorCtxReg, v6gc.CtxOffCageBase)
	done := f.a.Len()
	f.patchBranch19(j1, done)
	f.patchBranch19(j2, done)
}

// emitV6MarkDirtyGlobals sets MutatorCtx.DirtyGlobals = 1 (required for
// ResetEpoch fast-path soundness whenever a root table/global slot may receive
// a nursery reference). Uses only X16.
func (f *fn) emitV6MarkDirtyGlobals() {
	skip := f.a.Cbz64(gcMutatorCtxReg)
	f.a.MovImm32(X16, 1)
	f.st32(gcMutatorCtxReg, v6gc.CtxOffDirtyGlobals, X16)
	f.patchBranch19(skip, f.a.Len())
}

// emitV6SATBFlushAllRegs saves all caller-saved GP registers (X0..X15, FP, LR)
// and all 32 full 128-bit Q registers (V0..V31, preserving live v128 values
// including the upper 64 bits of V8..V15), invokes gcSATBFlush to drain and
// refill the local SATB buffer without triggering GC, restores all registers,
// and reloads X17 = SATBCur and X16 = SATBEnd.
func (f *fn) emitV6SATBFlushAllRegs() {
	f.checkPauseSaveRestore(func() {
		const frameBytes = 656 // 16*8 (X0..X15) + 16 (FP,LR) + 32*16 (Q0..Q31) = 656 (16B aligned)
		f.a.SubImm64(SP, SP, frameBytes)
		f.a.StpOffset(X0, X1, SP, 0)
		f.a.StpOffset(X2, X3, SP, 16)
		f.a.StpOffset(X4, X5, SP, 32)
		f.a.StpOffset(X6, X7, SP, 48)
		f.a.StpOffset(X8, X9, SP, 64)
		f.a.StpOffset(X10, X11, SP, 80)
		f.a.StpOffset(X12, X13, SP, 96)
		f.a.StpOffset(X14, X15, SP, 112)
		f.a.StpOffset(FP, LR, SP, 128)
		for vr := Reg(0); vr < 32; vr++ {
			f.a.StrQ(SP, int32(144+vr*16), vr)
		}
		f.ld64(X11, linMemReg, -int32(offCustomCtx))
		f.a.MovImm64(X16, uint64(gcStructDispatchBit|gcSATBFlush))
		f.st32(X11, hcImportIdx, X16)
		f.st32(X11, hcNArgs, ZR)
		f.ld64(X16, X11, hcTrampoline)
		f.a.Blr(X16)
		for vr := Reg(0); vr < 32; vr++ {
			f.a.LdrQ(vr, SP, int32(144+vr*16))
		}
		f.a.LdpOffset(X0, X1, SP, 0)
		f.a.LdpOffset(X2, X3, SP, 16)
		f.a.LdpOffset(X4, X5, SP, 32)
		f.a.LdpOffset(X6, X7, SP, 48)
		f.a.LdpOffset(X8, X9, SP, 64)
		f.a.LdpOffset(X10, X11, SP, 80)
		f.a.LdpOffset(X12, X13, SP, 96)
		f.a.LdpOffset(X14, X15, SP, 112)
		f.a.LdpOffset(FP, LR, SP, 128)
		f.a.AddImm64(SP, SP, frameBytes)
	})
	f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
	f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
}

// emitV6GlobalSetBarrier implements Hard Invariant 6 for global.set and
// table.set of any/extern/exn: sets MutatorCtx.DirtyGlobals = 1 and, if
// MarkActive != 0, appends oldVal from [cell] to the inline SATB buffer
// [SATBCur], flushing via gcSATBFlush if the buffer is full. Uses only X16/X17.
func (f *fn) emitV6GlobalSetBarrier(cell Reg) {
	skipAll := f.a.Cbz64(gcMutatorCtxReg)
	// DirtyGlobals = 1 (required for ResetEpoch fast-path soundness).
	f.a.MovImm32(X16, 1)
	f.st32(gcMutatorCtxReg, v6gc.CtxOffDirtyGlobals, X16)
	// If MarkActive != 0, log oldVal into local SATB buffer (flushing if full).
	f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
	skipSATB := f.a.Cbz32(X16)
	f.ld64(X16, cell, 0)
	skipNull := f.a.Cbz64(X16)
	// Skip 64-bit host externref tokens / funcref descriptors (upper 32 bits != 0).
	f.a.LsrImm(X17, X16, 32, false)
	skipHighBits := f.a.Cbnz64(X17)
	f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
	f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
	needFlushZero := f.a.Cbz64(X17)
	f.cmpRR(X17, X16, true)
	haveSpace := f.a.Bcond(condB)
	f.patchBranch19(needFlushZero, f.a.Len())
	f.emitV6SATBFlushAllRegs()
	skipStillNoBuf := f.a.Cbz64(X17)
	f.cmpRR(X17, X16, true)
	skipStillFull := f.a.Bcond(condAE)
	f.patchBranch19(haveSpace, f.a.Len())
	f.ld32(X16, cell, 0)
	f.st32(X17, 0, X16)
	f.a.AddImm64(X17, X17, 4)
	f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X17)
	done := f.a.Len()
	f.patchBranch19(skipAll, done)
	f.patchBranch19(skipSATB, done)
	f.patchBranch19(skipNull, done)
	f.patchBranch19(skipHighBits, done)
	f.patchBranch19(skipStillNoBuf, done)
	f.patchBranch19(skipStillFull, done)
}

// emitV6TableBulkBarrier sets MutatorCtx.DirtyGlobals = 1 and, if MarkActive != 0,
// logs every non-zero 32-bit ref in the 8-byte-strided table slot range
// [dstReg, dstReg + countReg*8) (or byteCount if countIsBytes is true) to SATB.
// Preserves X9, X10, X11, X12; uses X13, X14, X16, X17 as scratch.
func (f *fn) emitV6TableBulkBarrier(dstReg, countReg Reg, countIsBytes bool) {
	skipAll := f.a.Cbz64(gcMutatorCtxReg)
	f.a.MovImm32(X16, 1)
	f.st32(gcMutatorCtxReg, v6gc.CtxOffDirtyGlobals, X16)
	f.ld32(X16, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
	skipSATB := f.a.Cbz32(X16)
	skipEmpty := f.a.Cbz64(countReg)
	f.a.MovReg64(X13, dstReg)
	if countIsBytes {
		f.a.Add64(X14, dstReg, countReg)
	} else {
		f.a.AddShifted(X14, dstReg, countReg, 3, false)
	}
	loopHead := f.a.Len()
	f.ld64(X16, X13, 0)
	skipZero := f.a.Cbz64(X16)
	// Skip 64-bit host externref tokens (upper 32 bits != 0).
	f.a.LsrImm(X17, X16, 32, false)
	skipHigh := f.a.Cbnz64(X17)
	f.ld64(X17, gcMutatorCtxReg, v6gc.CtxOffSATBCur)
	f.ld64(X16, gcMutatorCtxReg, v6gc.CtxOffSATBCur+8)
	needFlushZero := f.a.Cbz64(X17)
	f.cmpRR(X17, X16, true)
	haveSpace := f.a.Bcond(condB)
	f.patchBranch19(needFlushZero, f.a.Len())
	f.emitV6SATBFlushAllRegs()
	skipStillNoBuf := f.a.Cbz64(X17)
	f.cmpRR(X17, X16, true)
	skipStillFull := f.a.Bcond(condAE)
	f.patchBranch19(haveSpace, f.a.Len())
	f.ld32(X16, X13, 0)
	f.st32(X17, 0, X16)
	f.a.AddImm64(X17, X17, 4)
	f.st64(gcMutatorCtxReg, v6gc.CtxOffSATBCur, X17)
	nextSlot := f.a.Len()
	f.patchBranch19(skipZero, nextSlot)
	f.patchBranch19(skipHigh, nextSlot)
	f.patchBranch19(skipStillNoBuf, nextSlot)
	f.patchBranch19(skipStillFull, nextSlot)
	f.a.AddImm64(X13, X13, 8)
	f.cmpRR(X13, X14, true)
	f.patchBranch19(f.a.Bcond(condB), loopHead)
	done := f.a.Len()
	f.patchBranch19(skipAll, done)
	f.patchBranch19(skipSATB, done)
	f.patchBranch19(skipEmpty, done)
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

// v6StackHasLocalBelowTop reports whether any operand node below the top
// valent block references local lidx (so a fused local.set must not clobber it).
func (f *fn) v6StackHasLocalBelowTop(lidx uint32) bool {
	top := f.s.back()
	if top == nil {
		return false
	}
	for id := f.s.baseOfValentBlock(top).prev; id != sentinelNodeID; id = f.s.node(id).prev {
		n := f.s.node(id)
		if (n.st.kind == stLocalReg || n.st.kind == stLocalRef) && n.st.aux == lidx {
			return true
		}
	}
	return false
}

// v6StackHasLocalBelowTop2 reports whether any operand node below the top 2
// valent blocks references local lidx (for 2-operand array.get + local.set fusion).
func (f *fn) v6StackHasLocalBelowTop2(lidx uint32) bool {
	top := f.s.back()
	if top == nil {
		return false
	}
	prev := f.s.baseOfValentBlock(top).prev
	if prev == sentinelNodeID {
		return false
	}
	for id := f.s.baseOfValentBlock(f.s.node(prev)).prev; id != sentinelNodeID; id = f.s.node(id).prev {
		n := f.s.node(id)
		if (n.st.kind == stLocalReg || n.st.kind == stLocalRef) && n.st.aux == lidx {
			return true
		}
	}
	return false
}

// v6TryEmitStructGetDirect lowers struct.get / struct.get_s / struct.get_u
// directly in emitFB without flushing locals or entering callGCStructHelper
// (2-4 ARM64 instructions!). When fusedDstReg != regNone, the loaded GP value
// is written directly into fusedDstReg (for a fused local.set) without pushing.
func (f *fn) v6TryEmitStructGetDirect(typeIndex, fieldIndex, sub uint32, resultType wasm.ValType, fusedDstReg Reg) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return false
	}
	size := v6types.StorageSize(sk)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	if size == 1 && off >= 4096 {
		return false
	}
	if size == 2 && off >= 8190 {
		return false
	}
	// Handle integer, reference, and f32/f64 fields directly (v128 keeps helper).
	mt := mtOf(resultType)
	isFloat := mt == mtF32 || mt == mtF64
	if !isFloat && mt != mtI32 && mt != mtI64 {
		return false
	}
	if isFloat {
		if fusedDstReg != regNone {
			return false
		}
		x15Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
		top := f.s.back()
		localIdx := -1
		if top != nil && top.elemKind() == ekValue &&
			(top.st.kind == stLocalReg || top.st.kind == stLocalRef) &&
			(top.st.typ == mtI32 || top.st.typ == mtI64) {
			localIdx = int(top.st.aux)
		}
		x14Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X14) && f.regUser[X14] == nilNodeID
		stackCached := top != nil && f.v6StructBaseStackID != nilNodeID && f.s.id(top) == f.v6StructBaseStackID
		hitBase := regNone
		if x15Free && ((localIdx >= 0 && f.v6StructBaseLocal == localIdx+1) || stackCached) {
			hitBase = X15
		} else if x14Free && localIdx >= 0 && f.v6StructBase2Local == localIdx+1 {
			hitBase = X14
		}
		if hitBase != regNone {
			popped := f.popValue()
			if popped.elemKind() == ekValue && popped.st.kind == stReg {
				f.release(popped.st.reg)
			}
			fdst := f.allocFReg(0)
			f.a.FLoadDisp(fdst, hitBase, int32(off), mt == mtF64)
			f.pushFReg(fdst, mt)
			f.stats.peep("gc-v6-struct-get-fp-cached")
			return true
		}
		stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
		ref := f.materialize(f.popValue())
		if !stackNonNull {
			f.v6EmitNullCheck(ref, localIdx, off)
		}
		baseReg := X16
		if x14Free && f.v6StructBaseLocal != 0 && localIdx >= 0 && ref != X14 {
			baseReg = X14
			f.v6StructBase2Local = localIdx + 1
		} else if x15Free && localIdx >= 0 && ref != X15 {
			baseReg = X15
			f.v6StructBaseLocal = localIdx + 1
			f.v6StructBaseStackID = nilNodeID
		}
		f.a.AddShifted(baseReg, gcCageBaseReg, ref, 2, false)
		f.release(ref)
		fdst := f.allocFReg(0)
		f.a.FLoadDisp(fdst, baseReg, int32(off), mt == mtF64)
		f.pushFReg(fdst, mt)
		f.stats.peep("gc-v6-struct-get-fp-direct")
		return true
	}
	emitLoad := func(dst, base Reg) {
		switch size {
		case 1:
			f.a.Ldrb(dst, base, off)
			if sub == 3 { // struct.get_s
				f.a.Sxtb(dst, dst, true)
			}
		case 2:
			f.a.Ldrh(dst, base, off)
			if sub == 3 { // struct.get_s
				f.a.Sxth(dst, dst, true)
			}
		case 4:
			f.ld32(dst, base, int32(off))
		case 8:
			f.ld64(dst, base, int32(off))
		}
	}
	x15Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
	x14Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X14) && f.regUser[X14] == nilNodeID
	top := f.s.back()
	stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
	localIdx := -1
	if top != nil && top.elemKind() == ekValue &&
		(top.st.kind == stLocalReg || top.st.kind == stLocalRef) &&
		(top.st.typ == mtI32 || top.st.typ == mtI64) {
		localIdx = int(top.st.aux)
	}
	// Per-basic-block 2-entry decoded struct base cache in X15 + X14: if we already
	// null-checked and cage-decoded this exact local (or just ref.cast'd this stack
	// value) with no intervening write/branch/call, emit a single LDR directly!
	stackCached := top != nil && f.v6StructBaseStackID != nilNodeID && f.s.id(top) == f.v6StructBaseStackID
	hitBase := regNone
	if x15Free && ((localIdx >= 0 && f.v6StructBaseLocal == localIdx+1) || stackCached) {
		hitBase = X15
	} else if x14Free && localIdx >= 0 && f.v6StructBase2Local == localIdx+1 {
		hitBase = X14
	}
	if hitBase != regNone {
		popped := f.popValue()
		var reusedReg Reg = regNone
		if popped.elemKind() == ekValue && popped.st.kind == stReg {
			reusedReg = popped.st.reg
		}
		if fusedDstReg != regNone {
			if reusedReg != regNone {
				f.release(reusedReg)
			}
			emitLoad(fusedDstReg, hitBase)
			f.stats.peep("gc-v6-struct-get-cached-fused")
			return true
		}
		var dstReg Reg
		if reusedReg != regNone && reusedReg != hitBase {
			dstReg = reusedReg
		} else {
			if reusedReg != regNone {
				f.release(reusedReg)
			}
			dstReg = f.allocReg(maskOf(X15, X14))
		}
		emitLoad(dstReg, hitBase)
		e := f.pushReg(dstReg, mt)
		if mt == mtI32 {
			e.st.setValueFacts(factUpper32Zero)
		}
		if v6types.IsTracedRef(sk) {
			e.st.setGCRoot(true)
		}
		if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
			f.v6NonNullStackID = f.s.id(e)
		}
		if fieldIndex == 0 && localIdx >= 0 && f.sc != nil && f.sc.v6TagMap != nil && f.sc.v6TagMap.HasBase(typeIndex) {
			f.v6LastTagNode = f.s.id(e)
			f.v6LastTagLocal = int32(localIdx + 1)
			f.v6LastTagTmpLocal = 0
			f.v6LastTagBase = typeIndex
		}
		f.stats.peep("gc-v6-struct-get-cached")
		return true
	}
	var srcReg, dstReg Reg
	releaseSrc := false
	if top != nil && top.elemKind() == ekValue && top.st.kind == stLocalReg &&
		(top.st.typ == mtI32 || top.st.typ == mtI64) {
		srcReg = top.st.reg
		f.popValue()
		if fusedDstReg != regNone {
			dstReg = fusedDstReg
		} else {
			dstReg = f.allocReg(maskOf(srcReg, X15, X14))
		}
	} else {
		srcReg = f.materialize(f.popValue())
		if fusedDstReg != regNone {
			dstReg = fusedDstReg
			releaseSrc = true
		} else {
			dstReg = srcReg
		}
	}
	if !stackNonNull {
		f.v6EmitNullCheck(srcReg, localIdx, off)
	}
	baseReg := X16
	if x14Free && f.v6StructBaseLocal != 0 && localIdx >= 0 && srcReg != X14 && dstReg != X14 {
		baseReg = X14
		f.v6StructBase2Local = localIdx + 1
	} else if x15Free && localIdx >= 0 && srcReg != X15 && dstReg != X15 {
		baseReg = X15
		f.v6StructBaseLocal = localIdx + 1
		f.v6StructBaseStackID = nilNodeID
	}
	// 1-instruction 64-bit cage decode: baseReg = CAGE_BASE + (ref << 2)
	f.a.AddShifted(baseReg, gcCageBaseReg, srcReg, 2, false)
	if releaseSrc {
		f.release(srcReg)
	}
	emitLoad(dstReg, baseReg)
	if fusedDstReg != regNone {
		f.stats.peep("gc-v6-struct-get-direct-fused")
		return true
	}
	e := f.pushReg(dstReg, mt)
	if mt == mtI32 {
		e.st.setValueFacts(factUpper32Zero)
	}
	if v6types.IsTracedRef(sk) {
		e.st.setGCRoot(true)
	}
	if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
		f.v6NonNullStackID = f.s.id(e)
	}
	if fieldIndex == 0 && localIdx >= 0 && f.sc != nil && f.sc.v6TagMap != nil && f.sc.v6TagMap.HasBase(typeIndex) {
		f.v6LastTagNode = f.s.id(e)
		f.v6LastTagLocal = int32(localIdx + 1)
		f.v6LastTagTmpLocal = 0
		f.v6LastTagBase = typeIndex
	}
	f.stats.peep("gc-v6-struct-get-direct")
	return true
}

func (f *fn) v6NodeIsLastTag(e *elem) bool {
	if !f.gcDisableLegacyHandleCast || f.v6LastTagLocal == 0 || e == nil {
		return false
	}
	if f.v6LastTagNode != nilNodeID && f.s.id(e) == f.v6LastTagNode {
		return true
	}
	return f.v6LastTagTmpLocal != 0 && e.elemKind() == ekValue &&
		(e.st.kind == stLocalReg || e.st.kind == stLocalRef) &&
		int32(e.st.aux+1) == f.v6LastTagTmpLocal
}

// v6CondTagProven checks whether cond is a tag equality/inequality test against
// a closed-world ADT field-0 tag, returning the proven concrete subtype for the
// then-arm and/or else-arm.
func (f *fn) v6CondTagProven(cond *elem) (tagLocal int32, thenSub uint32, hasThen bool, elseSub uint32, hasElse bool) {
	if !f.gcDisableLegacyHandleCast || f.v6LastTagLocal == 0 || cond == nil || f.sc == nil || f.sc.v6TagMap == nil {
		return 0, 0, false, 0, false
	}
	tm := f.sc.v6TagMap
	base := f.v6LastTagBase
	tagLocal = f.v6LastTagLocal
	if cond.elemKind() == ekDeferred {
		switch cond.deferredOp() {
		case opEqz:
			if f.v6NodeIsLastTag(f.s.arg0(cond)) {
				thenSub, hasThen = tm.LookupEq(base, 0)
				elseSub, hasElse = tm.LookupNe(base, 0)
				return
			}
		case opEq, opNe:
			a0, a1 := f.s.arg0(cond), f.s.arg1(cond)
			var k int32
			matched := false
			if f.v6NodeIsLastTag(a0) && a1 != nil && a1.elemKind() == ekValue && a1.st.kind == stConst {
				k = int32(a1.st.cval)
				matched = true
			} else if f.v6NodeIsLastTag(a1) && a0 != nil && a0.elemKind() == ekValue && a0.st.kind == stConst {
				k = int32(a0.st.cval)
				matched = true
			}
			if matched {
				if cond.deferredOp() == opEq {
					thenSub, hasThen = tm.LookupEq(base, k)
					elseSub, hasElse = tm.LookupNe(base, k)
				} else {
					thenSub, hasThen = tm.LookupNe(base, k)
					elseSub, hasElse = tm.LookupEq(base, k)
				}
				return
			}
		}
		return 0, 0, false, 0, false
	}
	if f.v6NodeIsLastTag(cond) {
		// Direct `if` on tag: then-arm has tag != 0, else-arm has tag == 0.
		thenSub, hasThen = tm.LookupNe(base, 0)
		elseSub, hasElse = tm.LookupEq(base, 0)
		return
	}
	return 0, 0, false, 0, false
}

// v6TryEmitStructSetDirect lowers scalar/untraced struct.set directly in emitFB
// without flushing locals or entering callGCStructHelper (3-4 ARM64 instructions,
// zero write barriers!).
func (f *fn) v6TryEmitStructSetDirect(typeIndex, fieldIndex uint32) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	off, sk, ok := f.v6StructFieldOffset(typeIndex, fieldIndex)
	if !ok || off >= 16380 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6StructFieldIsI31(typeIndex, fieldIndex) {
		// Sound write-barrier elision: a <=8 KiB object allocated in ChunkNursery
		// since the last safepoint/flush cannot be in the Yuasa SATB snapshot
		// (Invariant 3: nursery is empty at snapshot) and is not in tenured space,
		// so overwriting its reference fields requires neither SATB nor card marks.
		valNode := f.s.back()
		if valNode == nil {
			return false
		}
		refNode := f.s.prev(f.s.baseOfValentBlock(valNode))
		if !f.v6NodeIsFreshNursery(refNode) {
			return false
		}
	}
	size := v6types.StorageSize(sk)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return false
	}
	if size == 1 && off >= 4096 {
		return false
	}
	if size == 2 && off >= 8190 {
		return false
	}
	if sk == v6types.StorageF32 || sk == v6types.StorageF64 {
		fval := f.materializeF(f.popValue())
		refTop := f.s.back()
		stackNonNull := refTop != nil && f.v6NonNullStackID != nilNodeID && f.s.id(refTop) == f.v6NonNullStackID
		refLocal := f.v6TopLocalIdx()
		ref := f.materialize(f.popValue())
		if !stackNonNull {
			f.v6EmitNullCheck(ref, refLocal, off)
		}
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.a.FStoreDisp(X16, int32(off), fval, sk == v6types.StorageF64)
		f.releaseF(fval)
		f.release(ref)
		f.stats.peep("gc-v6-struct-set-fp-direct")
		return true
	}
	val, valOwned := f.materializeRead(f.popValue())
	if valOwned {
		f.pinned = f.pinned.add(val)
	}
	refLocal := f.v6TopLocalIdx()
	x15Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X15) && f.regUser[X15] == nilNodeID
	x14Free := !(f.pinned.union(f.pinnedLocalMask).union(f.reserved)).has(X14) && f.regUser[X14] == nilNodeID
	var baseReg Reg
	var ref Reg
	var refOwned bool
	if x15Free && refLocal >= 0 && f.v6StructBaseLocal == refLocal+1 {
		f.popValue()
		baseReg = X15
		if valOwned {
			f.pinned = f.pinned.remove(val)
		}
	} else if x14Free && refLocal >= 0 && f.v6StructBase2Local == refLocal+1 {
		f.popValue()
		baseReg = X14
		if valOwned {
			f.pinned = f.pinned.remove(val)
		}
	} else {
		ref, refOwned = f.materializeRead(f.popValue())
		if valOwned {
			f.pinned = f.pinned.remove(val)
		}
		f.v6EmitNullCheck(ref, refLocal, off)
		baseReg = X16
		if x14Free && f.v6StructBaseLocal != 0 && refLocal >= 0 && ref != X14 && val != X14 {
			baseReg = X14
			f.v6StructBase2Local = refLocal + 1
		} else if x15Free && refLocal >= 0 && ref != X15 && val != X15 {
			baseReg = X15
			f.v6StructBaseLocal = refLocal + 1
			f.v6StructBaseStackID = nilNodeID
		}
		f.a.AddShifted(baseReg, gcCageBaseReg, ref, 2, false)
	}
	switch size {
	case 1:
		f.a.Strb(val, baseReg, off)
	case 2:
		f.a.Strh(val, baseReg, off)
	case 4:
		f.st32(baseReg, int32(off), val)
	case 8:
		f.st64(baseReg, int32(off), val)
	}
	if valOwned {
		f.release(val)
	}
	if refOwned {
		f.release(ref)
	}
	f.stats.peep("gc-v6-struct-set-direct")
	return true
}

// v6IsLocalNonNull reports whether localIdx is provably non-null on the
// current straight-line path (non-null param/local or already null-checked
// since its last write / control-flow join).
func (f *fn) v6IsLocalNonNull(localIdx int) bool {
	return localIdx >= 0 && localIdx < 64 && (f.v6NonNullLocalMask|f.v6NullCheckedLocalMask)&(1<<uint(localIdx)) != 0
}

func (f *fn) v6MarkLocalNullChecked(localIdx int) {
	if localIdx >= 0 && localIdx < 64 {
		f.v6NullCheckedLocalMask |= 1 << uint(localIdx)
	}
}

// v6EmitNullCheck emits an explicit null trap unless localIdx is already proven
// non-null or hardware guard-page null checks cover access offset off (< 64 KiB,
// Section 4.3 Primitive 3). Always marks localIdx non-null for subsequent uses.
func (f *fn) v6EmitNullCheck(ref Reg, refLocal int, off uint32) {
	if f.v6IsLocalNonNull(refLocal) {
		return
	}
	if !f.guardMode || off+16 > 65536 {
		f.trapIfZero(ref, true, true, trapNullReference)
	}
	f.v6MarkLocalNullChecked(refLocal)
}

// v6CondNonNullLocal returns the local index proven non-null when cond
// evaluates to wantTrue:
//   - wantTrue == true:  i32.eqz(ref.is_null(local.get X)) => X != null in then
//   - wantTrue == false: ref.is_null(local.get X) => X != null on br_if fallthrough
func (f *fn) v6CondNonNullLocal(cond *elem, wantTrue bool) int {
	if !f.gcDisableLegacyHandleCast || cond == nil || cond.elemKind() != ekDeferred || cond.deferredOp() != opEqz {
		return -1
	}
	src := f.s.arg0(cond)
	if wantTrue {
		if src == nil || src.elemKind() != ekDeferred || src.deferredOp() != opEqz {
			return -1
		}
		src = f.s.arg0(src)
	}
	if src != nil && src.elemKind() == ekValue && (src.st.kind == stLocalReg || src.st.kind == stLocalRef) && int(src.st.aux) < 64 {
		return int(src.st.aux)
	}
	return -1
}

func (f *fn) v6TopLocalIdx() int {
	top := f.s.back()
	if top != nil && top.elemKind() == ekValue &&
		(top.st.kind == stLocalReg || top.st.kind == stLocalRef) &&
		(top.st.typ == mtI32 || top.st.typ == mtI64) {
		return int(top.st.aux)
	}
	return -1
}

// v6TryEmitArrayLenDirect lowers array.len directly in emitFB (3 ARM64 instructions!).
func (f *fn) v6TryEmitArrayLenDirect() bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	top := f.s.back()
	stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
	refLocal := f.v6TopLocalIdx()
	ref := f.materialize(f.popValue())
	if !stackNonNull {
		f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
	}
	f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
	f.ld32(ref, X16, v6types.ArrayLengthOffset)
	f.pushReg(ref, mtI32).st.setValueFacts(factUpper32Zero)
	f.stats.peep("gc-v6-array-len-direct")
	return true
}

// v6TryEmitArrayGetDirect lowers array.get / array.get_s / array.get_u directly
// in emitFB without flushing locals or parking into Go (5-8 ARM64 instructions!).
// When fusedDstReg != regNone, the loaded GP value is written directly into
// fusedDstReg (for a fused local.set / local.tee) without pushing.
func (f *fn) v6TryEmitArrayGetDirect(typeIndex, sub uint32, resultType wasm.ValType, fusedDstReg Reg) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok {
		return false
	}
	mt := mtOf(resultType)
	isFloat := mt == mtF32 || mt == mtF64
	if !isFloat && mt != mtI32 && mt != mtI64 {
		return false
	}
	if isFloat && fusedDstReg != regNone {
		return false
	}
	size := v6types.StorageSize(sk)
	var shift uint8
	switch size {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return false
	}
	if isFloat {
		idxNode := f.s.back()
		idxLocal := -1
		if idxNode != nil && idxNode.elemKind() == ekValue &&
			(idxNode.st.kind == stLocalRef || idxNode.st.kind == stLocalReg) {
			idxLocal = int(idxNode.st.aux)
		}
		idx := f.materialize(f.popValue())
		if f.v6ArrLoopDepth != 0 {
			refNode := f.s.back()
			if refNode != nil && refNode.elemKind() == ekValue &&
				(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
				lidx := int(refNode.st.aux)
				baseReg, lenReg := regNone, regNone
				var bce bool
				if lidx == f.v6ArrLocal {
					baseReg, lenReg, bce = f.v6ArrBaseReg, f.v6ArrLenReg, f.v6ArrBCE1
				} else if lidx == f.v6ArrLocal2 {
					baseReg, lenReg, bce = f.v6ArrBaseReg2, f.v6ArrLenReg2, f.v6ArrBCE2
				}
				if baseReg != regNone {
					f.popValue()
					if !(bce && idxLocal >= 0 && idxLocal == f.v6ArrBCEIdxLocal) {
						f.cmpRR(idx, lenReg, false)
						f.trapIf(condAE, trapCastFailure)
					}
					f.a.AddExtUXTWShift(X16, baseReg, idx, shift)
					f.release(idx)
					fdst := f.allocFReg(0)
					f.a.FLoadDisp(fdst, X16, 0, mt == mtF64)
					f.pushFReg(fdst, mt)
					f.stats.peep("gc-v6-array-get-fp-hoisted")
					return true
				}
			}
		}
		refLocal := f.v6TopLocalIdx()
		ref := f.materialize(f.popValue())
		f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X17, X16, v6types.ArrayLengthOffset)
		f.cmpRR(idx, X17, false)
		f.trapIf(condAE, trapCastFailure)
		f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)
		f.a.AddExtUXTWShift(X16, X16, idx, shift)
		f.release(idx)
		f.release(ref)
		fdst := f.allocFReg(0)
		f.a.FLoadDisp(fdst, X16, 0, mt == mtF64)
		f.pushFReg(fdst, mt)
		f.stats.peep("gc-v6-array-get-fp-direct")
		return true
	}
	idxNode := f.s.back()
	idxLocal := -1
	idxConst := int64(-1)
	if idxNode != nil && idxNode.elemKind() == ekValue {
		if idxNode.st.kind == stLocalRef || idxNode.st.kind == stLocalReg {
			idxLocal = int(idxNode.st.aux)
		} else if idxNode.st.kind == stConst && (size == 4 || size == 8) {
			c := int64(uint32(idxNode.st.cval))
			if c >= 0 && c <= 0xFFF && v6types.ArrayPayloadOffset+uint32(c)*size <= 16380 {
				idxConst = c
			}
		}
	}
	if idxConst >= 0 {
		// Constant-index fast path: skip MOV Widx, #K and ADD X16, X16, #8.
		f.popValue()
		emitConstLoad := func(dst, base Reg, byteOff int32) {
			if size == 4 {
				f.ld32(dst, base, byteOff)
			} else {
				f.ld64(dst, base, byteOff)
			}
		}
		if f.v6ArrLoopDepth != 0 {
			refNode := f.s.back()
			if refNode != nil && refNode.elemKind() == ekValue &&
				(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
				lidx := int(refNode.st.aux)
				baseReg, lenReg := regNone, regNone
				if lidx == f.v6ArrLocal {
					baseReg, lenReg = f.v6ArrBaseReg, f.v6ArrLenReg
				} else if lidx == f.v6ArrLocal2 {
					baseReg, lenReg = f.v6ArrBaseReg2, f.v6ArrLenReg2
				}
				if baseReg != regNone {
					f.popValue()
					f.a.CmpImm32(lenReg, uint32(idxConst))
					f.trapIf(condBE, trapCastFailure) // len <= K <=> K >= len
					byteOff := int32(uint32(idxConst) * size)
					if fusedDstReg != regNone {
						emitConstLoad(fusedDstReg, baseReg, byteOff)
						f.stats.peep("gc-v6-array-get-hoisted-const-fused")
						return true
					}
					dst := f.allocReg(0)
					emitConstLoad(dst, baseReg, byteOff)
					e := f.pushReg(dst, mt)
					if mt == mtI32 {
						e.st.setValueFacts(factUpper32Zero)
					}
					if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
						e.st.setGCRoot(true)
					}
					if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
						f.v6NonNullStackID = f.s.id(e)
					}
					f.stats.peep("gc-v6-array-get-hoisted-const")
					return true
				}
			}
		}
		top := f.s.back()
		stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
		refLocal := f.v6TopLocalIdx()
		ref, refOwned := f.materializeRead(f.popValue())
		if !stackNonNull {
			f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
		}
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X17, X16, v6types.ArrayLengthOffset)
		f.a.CmpImm32(X17, uint32(idxConst))
		f.trapIf(condBE, trapCastFailure) // len <= K <=> K >= len
		byteOff := int32(v6types.ArrayPayloadOffset + uint32(idxConst)*size)
		if fusedDstReg != regNone {
			emitConstLoad(fusedDstReg, X16, byteOff)
			if refOwned {
				f.release(ref)
			}
			f.stats.peep("gc-v6-array-get-direct-const-fused")
			return true
		}
		dst := ref
		if !refOwned {
			dst = f.allocReg(0)
		}
		emitConstLoad(dst, X16, byteOff)
		e := f.pushReg(dst, mt)
		if mt == mtI32 {
			e.st.setValueFacts(factUpper32Zero)
		}
		if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
			e.st.setGCRoot(true)
		}
		if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
			f.v6NonNullStackID = f.s.id(e)
		}
		f.stats.peep("gc-v6-array-get-direct-const")
		return true
	}
	idx, idxOwned := f.materializeRead(f.popValue())
	if f.v6ArrLoopDepth != 0 {
		refNode := f.s.back()
		if refNode != nil && refNode.elemKind() == ekValue &&
			(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
			lidx := int(refNode.st.aux)
			baseReg, lenReg := regNone, regNone
			var bce bool
			if lidx == f.v6ArrLocal {
				baseReg, lenReg, bce = f.v6ArrBaseReg, f.v6ArrLenReg, f.v6ArrBCE1
			} else if lidx == f.v6ArrLocal2 {
				baseReg, lenReg, bce = f.v6ArrBaseReg2, f.v6ArrLenReg2, f.v6ArrBCE2
			}
			if baseReg != regNone {
				f.popValue()
				var checkedMask *uint64
				if lidx == f.v6ArrLocal {
					checkedMask = &f.v6ArrCheckedIdx1
				} else {
					checkedMask = &f.v6ArrCheckedIdx2
				}
				alreadyChecked := idxLocal >= 0 && idxLocal < 64 && (*checkedMask&(1<<uint(idxLocal))) != 0
				if !(bce && idxLocal >= 0 && idxLocal == f.v6ArrBCEIdxLocal) && !alreadyChecked {
					f.cmpRR(idx, lenReg, false)
					f.trapIf(condAE, trapCastFailure)
					if idxLocal >= 0 && idxLocal < 64 {
						*checkedMask |= 1 << uint(idxLocal)
					}
				}
				if fusedDstReg != regNone {
					f.a.LdrIdxUXTWScaled(fusedDstReg, baseReg, idx, int(size), sub == 12, false)
					if idxOwned {
						f.release(idx)
					}
					f.stats.peep("gc-v6-array-get-hoisted-fused")
					return true
				}
				dst := idx
				if !idxOwned {
					dst = f.allocReg(0)
				}
				f.a.LdrIdxUXTWScaled(dst, baseReg, idx, int(size), sub == 12, false)
				e := f.pushReg(dst, mt)
				if mt == mtI32 {
					e.st.setValueFacts(factUpper32Zero)
				}
				if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
					e.st.setGCRoot(true)
				}
				if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
					f.v6NonNullStackID = f.s.id(e)
				}
				f.stats.peep("gc-v6-array-get-hoisted")
				return true
			}
		}
	}
	if idxOwned {
		f.pinned = f.pinned.add(idx)
	}
	top := f.s.back()
	stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
	refLocal := f.v6TopLocalIdx()
	ref, refOwned := f.materializeRead(f.popValue())
	if idxOwned {
		f.pinned = f.pinned.remove(idx)
	}
	if !stackNonNull {
		f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
	}
	// 1-instruction 64-bit cage decode: X16 = CAGE_BASE + (ref << 2)
	f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
	// Bounds check: uint32(idx) < uint32(len)
	f.ld32(X17, X16, v6types.ArrayLengthOffset)
	f.cmpRR(idx, X17, false)
	f.trapIf(condAE, trapCastFailure)
	f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)
	if fusedDstReg != regNone {
		f.a.LdrIdxUXTWScaled(fusedDstReg, X16, idx, int(size), sub == 12, false)
		if idxOwned {
			f.release(idx)
		}
		if refOwned {
			f.release(ref)
		}
		f.stats.peep("gc-v6-array-get-direct-fused")
		return true
	}
	dst := ref
	if !refOwned {
		if idxOwned {
			dst = idx
			idxOwned = false
		} else {
			dst = f.allocReg(0)
		}
	}
	f.a.LdrIdxUXTWScaled(dst, X16, idx, int(size), sub == 12, false)
	if idxOwned {
		f.release(idx)
	}
	e := f.pushReg(dst, mt)
	if mt == mtI32 {
		e.st.setValueFacts(factUpper32Zero)
	}
	if v6types.IsTracedRef(sk) {
		e.st.setGCRoot(true)
	}
	f.stats.peep("gc-v6-array-get-direct")
	return true
}

// v6TryEmitArraySetDirect lowers scalar (non-traced, integer) array.set directly
// in emitFB without flushing locals or parking into Go (zero write barriers!).
func (f *fn) v6TryEmitArraySetDirect(typeIndex uint32) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
		// Sound write-barrier elision for freshly allocated nursery arrays (<= 8 KiB).
		valNode := f.s.back()
		if valNode == nil {
			return false
		}
		idxNode := f.s.prev(f.s.baseOfValentBlock(valNode))
		if idxNode == nil {
			return false
		}
		refNode := f.s.prev(f.s.baseOfValentBlock(idxNode))
		if !f.v6NodeIsFreshNursery(refNode) {
			return false
		}
	}
	size := v6types.StorageSize(sk)
	var shift uint8
	switch size {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return false
	}
	if sk == v6types.StorageF32 || sk == v6types.StorageF64 {
		fval := f.materializeF(f.popValue())
		idxNode := f.s.back()
		idxLocal := -1
		if idxNode != nil && idxNode.elemKind() == ekValue &&
			(idxNode.st.kind == stLocalRef || idxNode.st.kind == stLocalReg) {
			idxLocal = int(idxNode.st.aux)
		}
		idx := f.materialize(f.popValue())
		if f.v6ArrLoopDepth != 0 {
			refNode := f.s.back()
			if refNode != nil && refNode.elemKind() == ekValue &&
				(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
				lidx := int(refNode.st.aux)
				baseReg, lenReg := regNone, regNone
				var bce bool
				if lidx == f.v6ArrLocal {
					baseReg, lenReg, bce = f.v6ArrBaseReg, f.v6ArrLenReg, f.v6ArrBCE1
				} else if lidx == f.v6ArrLocal2 {
					baseReg, lenReg, bce = f.v6ArrBaseReg2, f.v6ArrLenReg2, f.v6ArrBCE2
				}
				if baseReg != regNone {
					f.popValue()
					if !(bce && idxLocal >= 0 && idxLocal == f.v6ArrBCEIdxLocal) {
						f.cmpRR(idx, lenReg, false)
						f.trapIf(condAE, trapCastFailure)
					}
					f.a.AddExtUXTWShift(X16, baseReg, idx, shift)
					f.a.FStoreDisp(X16, 0, fval, sk == v6types.StorageF64)
					f.releaseF(fval)
					f.release(idx)
					f.stats.peep("gc-v6-array-set-fp-hoisted")
					return true
				}
			}
		}
		refLocal := f.v6TopLocalIdx()
		ref := f.materialize(f.popValue())
		f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X17, X16, v6types.ArrayLengthOffset)
		f.cmpRR(idx, X17, false)
		f.trapIf(condAE, trapCastFailure)
		f.a.MovReg32(X17, idx)
		f.a.AddShifted(X16, X16, X17, shift, false)
		f.a.FStoreDisp(X16, v6types.ArrayPayloadOffset, fval, sk == v6types.StorageF64)
		f.releaseF(fval)
		f.release(idx)
		f.release(ref)
		f.stats.peep("gc-v6-array-set-fp-direct")
		return true
	}
	val, valOwned := f.materializeRead(f.popValue())
	if valOwned {
		f.pinned = f.pinned.add(val)
	}
	idxNode := f.s.back()
	idxLocal := -1
	if idxNode != nil && idxNode.elemKind() == ekValue &&
		(idxNode.st.kind == stLocalRef || idxNode.st.kind == stLocalReg) {
		idxLocal = int(idxNode.st.aux)
	}
	// Constant-index fast path for 32/64-bit elements: skips MOV Widx,#K and ADD X16,X16,X17.
	if idxNode != nil && idxNode.elemKind() == ekValue && idxNode.st.kind == stConst &&
		(size == 4 || size == 8) && uint32(idxNode.st.cval) <= 0xFFF &&
		v6types.ArrayPayloadOffset+uint32(idxNode.st.cval)*size <= 16380 {
		idxConst := uint32(idxNode.st.cval)
		f.popValue()
		emitConstStore := func(base Reg, byteOff int32) {
			if size == 8 {
				f.st64(base, byteOff, val)
			} else {
				f.st32(base, byteOff, val)
			}
		}
		if f.v6ArrLoopDepth != 0 {
			refNode := f.s.back()
			if refNode != nil && refNode.elemKind() == ekValue &&
				(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
				lidx := int(refNode.st.aux)
				baseReg, lenReg := regNone, regNone
				if lidx == f.v6ArrLocal {
					baseReg, lenReg = f.v6ArrBaseReg, f.v6ArrLenReg
				} else if lidx == f.v6ArrLocal2 {
					baseReg, lenReg = f.v6ArrBaseReg2, f.v6ArrLenReg2
				}
				if baseReg != regNone {
					f.popValue()
					f.a.CmpImm32(lenReg, idxConst)
					f.trapIf(condBE, trapCastFailure) // len <= K <=> K >= len
					emitConstStore(baseReg, int32(idxConst*size))
					if valOwned {
						f.pinned = f.pinned.remove(val)
						f.release(val)
					}
					f.stats.peep("gc-v6-array-set-hoisted-const")
					return true
				}
			}
		}
		top := f.s.back()
		stackNonNull := top != nil && f.v6NonNullStackID != nilNodeID && f.s.id(top) == f.v6NonNullStackID
		refLocal := f.v6TopLocalIdx()
		ref, refOwned := f.materializeRead(f.popValue())
		if valOwned {
			f.pinned = f.pinned.remove(val)
		}
		if !stackNonNull {
			f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
		}
		f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
		f.ld32(X17, X16, v6types.ArrayLengthOffset)
		f.a.CmpImm32(X17, idxConst)
		f.trapIf(condBE, trapCastFailure) // len <= K <=> K >= len
		emitConstStore(X16, int32(v6types.ArrayPayloadOffset+idxConst*size))
		if valOwned {
			f.release(val)
		}
		if refOwned {
			f.release(ref)
		}
		f.stats.peep("gc-v6-array-set-direct-const")
		return true
	}
	idx, idxOwned := f.materializeRead(f.popValue())
	if idxOwned {
		f.pinned = f.pinned.add(idx)
	}
	if f.v6ArrLoopDepth != 0 {
		refNode := f.s.back()
		if refNode != nil && refNode.elemKind() == ekValue &&
			(refNode.st.kind == stLocalRef || refNode.st.kind == stLocalReg) {
			lidx := int(refNode.st.aux)
			baseReg, lenReg := regNone, regNone
			var bce bool
			if lidx == f.v6ArrLocal {
				baseReg, lenReg, bce = f.v6ArrBaseReg, f.v6ArrLenReg, f.v6ArrBCE1
			} else if lidx == f.v6ArrLocal2 {
				baseReg, lenReg, bce = f.v6ArrBaseReg2, f.v6ArrLenReg2, f.v6ArrBCE2
			}
			if baseReg != regNone {
				f.popValue()
				var checkedMask *uint64
				if lidx == f.v6ArrLocal {
					checkedMask = &f.v6ArrCheckedIdx1
				} else {
					checkedMask = &f.v6ArrCheckedIdx2
				}
				alreadyChecked := idxLocal >= 0 && idxLocal < 64 && (*checkedMask&(1<<uint(idxLocal))) != 0
				if !(bce && idxLocal >= 0 && idxLocal == f.v6ArrBCEIdxLocal) && !alreadyChecked {
					f.cmpRR(idx, lenReg, false)
					f.trapIf(condAE, trapCastFailure)
					if idxLocal >= 0 && idxLocal < 64 {
						*checkedMask |= 1 << uint(idxLocal)
					}
				}
				f.a.StrIdxUXTWScaled(val, baseReg, idx, int(size))
				if valOwned {
					f.pinned = f.pinned.remove(val)
					f.release(val)
				}
				if idxOwned {
					f.pinned = f.pinned.remove(idx)
					f.release(idx)
				}
				f.stats.peep("gc-v6-array-set-hoisted")
				return true
			}
		}
	}
	refLocal := f.v6TopLocalIdx()
	ref, refOwned := f.materializeRead(f.popValue())
	if valOwned {
		f.pinned = f.pinned.remove(val)
	}
	if idxOwned {
		f.pinned = f.pinned.remove(idx)
	}
	f.v6EmitNullCheck(ref, refLocal, v6types.ArrayLengthOffset)
	f.a.AddShifted(X16, gcCageBaseReg, ref, 2, false)
	f.ld32(X17, X16, v6types.ArrayLengthOffset)
	f.cmpRR(idx, X17, false)
	f.trapIf(condAE, trapCastFailure)
	f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)
	f.a.StrIdxUXTWScaled(val, X16, idx, int(size))
	if valOwned {
		f.release(val)
	}
	if idxOwned {
		f.release(idx)
	}
	if refOwned {
		f.release(ref)
	}
	f.stats.peep("gc-v6-array-set-direct")
	return true
}

// v6TryEmitArrayFillDirect lowers scalar (non-traced, integer) array.fill
// directly in emitFB without flushing locals or parking into Go.
func (f *fn) v6TryEmitArrayFillDirect(typeIndex uint32) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return false
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 {
		return false
	}
	if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIndex) {
		// Sound write-barrier elision for freshly allocated nursery arrays (<= 8 KiB).
		// Stack args: arr, d (offset), val, n (count).
		nNode := f.s.back()
		if nNode == nil {
			return false
		}
		valNode := f.s.prev(f.s.baseOfValentBlock(nNode))
		if valNode == nil {
			return false
		}
		dNode := f.s.prev(f.s.baseOfValentBlock(valNode))
		if dNode == nil {
			return false
		}
		arrNode := f.s.prev(f.s.baseOfValentBlock(dNode))
		if !f.v6NodeIsFreshNursery(arrNode) {
			return false
		}
	}
	size := v6types.StorageSize(sk)
	var shift uint8
	switch size {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return false
	}
	if sk == v6types.StorageF32 || sk == v6types.StorageF64 {
		return false
	}
	// Stack args: arr, d (offset), val, n (count).
	nReg := f.materialize(f.popValue())
	valReg := f.materialize(f.popValue())
	dReg := f.materialize(f.popValue())
	arrReg := f.materialize(f.popValue())

	f.trapIfZero(arrReg, true, true, trapNullReference)
	f.a.AddShifted(X16, gcCageBaseReg, arrReg, 2, false)
	// Overflow-safe 64-bit bounds check: uint64(uint32(d)) + uint64(uint32(n)) <= len.
	f.a.MovReg32(dReg, dReg)
	f.a.MovReg32(nReg, nReg)
	f.a.Add64(X17, dReg, nReg)
	f.ld32(arrReg, X16, v6types.ArrayLengthOffset)
	f.cmpRR(X17, arrReg, true)
	f.trapIf(condA, trapCastFailure)

	doneEmpty := f.a.Cbz64(nReg)
	f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)
	if shift > 0 {
		f.a.AddShifted(X16, X16, dReg, shift, false)
	} else {
		f.a.Add64(X16, X16, dReg)
	}
	// 64-byte + 16-byte STP unrolled fill loop (reuses dead dReg to broadcast valReg into X17).
	elemsPer16 := uint32(16 / size)
	elemsPer64 := elemsPer16 * 4
	f.cmpImm(nReg, elemsPer16, true)
	skipWide := f.a.Bcond(condB)
	switch size {
	case 1:
		f.a.AndImm32(X17, valReg, 0xff)
		f.a.LslImm64(dReg, X17, 8)
		f.a.Orr64(X17, X17, dReg)
		f.a.LslImm64(dReg, X17, 16)
		f.a.Orr64(X17, X17, dReg)
		f.a.LslImm64(dReg, X17, 32)
		f.a.Orr64(X17, X17, dReg)
	case 2:
		f.a.AndImm32(X17, valReg, 0xffff)
		f.a.LslImm64(dReg, X17, 16)
		f.a.Orr64(X17, X17, dReg)
		f.a.LslImm64(dReg, X17, 32)
		f.a.Orr64(X17, X17, dReg)
	case 4:
		f.a.MovReg32(X17, valReg)
		f.a.LslImm64(dReg, X17, 32)
		f.a.Orr64(X17, X17, dReg)
	case 8:
		f.a.MovReg64(X17, valReg)
	}
	f.cmpImm(nReg, elemsPer64, true)
	skipWide64 := f.a.Bcond(condB)
	wide64Loop := f.a.Len()
	f.a.StpOffset(X17, X17, X16, 0)
	f.a.StpOffset(X17, X17, X16, 16)
	f.a.StpOffset(X17, X17, X16, 32)
	f.a.StpOffset(X17, X17, X16, 48)
	f.a.AddImm64(X16, X16, 64)
	f.a.SubImm64(nReg, nReg, elemsPer64)
	f.cmpImm(nReg, elemsPer64, true)
	f.patchBranch19(f.a.Bcond(condAE), wide64Loop)
	f.patchBranch19(skipWide64, f.a.Len())
	f.cmpImm(nReg, elemsPer16, true)
	skipWide16 := f.a.Bcond(condB)
	wideLoop := f.a.Len()
	f.a.StpOffset(X17, X17, X16, 0)
	f.a.AddImm64(X16, X16, 16)
	f.a.SubImm64(nReg, nReg, elemsPer16)
	f.cmpImm(nReg, elemsPer16, true)
	f.patchBranch19(f.a.Bcond(condAE), wideLoop)
	f.patchBranch19(skipWide16, f.a.Len())
	f.patchBranch19(skipWide, f.a.Len())
	doneAfterWide := f.a.Cbz64(nReg)

	loopHead := f.a.Len()
	switch size {
	case 1:
		f.a.Strb(valReg, X16, 0)
	case 2:
		f.a.Strh(valReg, X16, 0)
	case 4:
		f.st32(X16, 0, valReg)
	case 8:
		f.st64(X16, 0, valReg)
	}
	f.a.AddImm64(X16, X16, size)
	f.a.SubImm64(nReg, nReg, 1)
	f.patchBranch19(f.a.Cbnz64(nReg), loopHead)
	endFill := f.a.Len()
	f.patchBranch19(doneEmpty, endFill)
	f.patchBranch19(doneAfterWide, endFill)

	f.release(nReg)
	f.release(valReg)
	f.release(dReg)
	f.release(arrReg)
	f.stats.peep("gc-v6-array-fill-direct")
	return true
}

// v6TryEmitArrayCopyDirect lowers scalar (non-traced, 1/2/4/8-byte) array.copy
// directly in emitFB with full null checks, 64-bit overflow-safe bounds checks,
// and overlap-safe forward/backward copy semantics.
func (f *fn) v6TryEmitArrayCopyDirect(dstType, srcType uint32) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	dstLayout, ok1 := f.gcTypeLayout(dstType, wasm.CompArray)
	srcLayout, ok2 := f.gcTypeLayout(srcType, wasm.CompArray)
	if !ok1 || !ok2 {
		return false
	}
	dstSK, ok1 := gcStorageToV6Storage(dstLayout.ElemLayout.Storage)
	srcSK, ok2 := gcStorageToV6Storage(srcLayout.ElemLayout.Storage)
	if !ok1 || !ok2 || v6types.IsTracedRef(dstSK) || v6types.IsTracedRef(srcSK) || dstSK == v6types.StorageV128 || srcSK == v6types.StorageV128 {
		return false
	}
	size := v6types.StorageSize(dstSK)
	if size != v6types.StorageSize(srcSK) {
		return false
	}
	var shift uint8
	switch size {
	case 1:
		shift = 0
	case 2:
		shift = 1
	case 4:
		shift = 2
	case 8:
		shift = 3
	default:
		return false
	}
	// Stack args: dst, d (dstOff), src, s (srcOff), n (count).
	nReg := f.materialize(f.popValue())
	sReg := f.materialize(f.popValue())
	srcReg := f.materialize(f.popValue())
	dReg := f.materialize(f.popValue())
	dstReg := f.materialize(f.popValue())

	f.trapIfZero(dstReg, true, true, trapNullReference)
	f.trapIfZero(srcReg, true, true, trapNullReference)

	// Decode dst -> dstReg (reuse after null check), src -> srcReg.
	f.a.AddShifted(dstReg, gcCageBaseReg, dstReg, 2, false)
	f.a.AddShifted(srcReg, gcCageBaseReg, srcReg, 2, false)

	// Zero-extend d, s, n to 64-bit and check d+n <= dstLen and s+n <= srcLen.
	f.a.MovReg32(dReg, dReg)
	f.a.MovReg32(sReg, sReg)
	f.a.MovReg32(nReg, nReg)

	f.a.Add64(X16, dReg, nReg)
	f.ld32(X17, dstReg, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	f.trapIf(condA, trapCastFailure)

	f.a.Add64(X16, sReg, nReg)
	f.ld32(X17, srcReg, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	f.trapIf(condA, trapCastFailure)

	doneEmpty := f.a.Cbz64(nReg)

	// Compute dstPtr in dstReg and srcPtr in srcReg.
	f.a.AddImm64(dstReg, dstReg, v6types.ArrayPayloadOffset)
	f.a.AddImm64(srcReg, srcReg, v6types.ArrayPayloadOffset)
	if shift > 0 {
		f.a.AddShifted(dstReg, dstReg, dReg, shift, false)
		f.a.AddShifted(srcReg, srcReg, sReg, shift, false)
	} else {
		f.a.Add64(dstReg, dstReg, dReg)
		f.a.Add64(srcReg, srcReg, sReg)
	}

	// If dstPtr == srcPtr, self-copy at same offset is a no-op.
	// If dstPtr > srcPtr, copy backward to handle overlapping ranges safely.
	f.cmpRR(dstReg, srcReg, true)
	doneSame := f.a.Bcond(condE)
	goBackward := f.a.Bcond(condA)

	// Forward 64-byte + 16-byte LDP/STP loop when non-overlapping (srcPtr - dstPtr >= 16).
	elemsPer16 := uint32(16 / size)
	elemsPer64 := elemsPer16 * 4
	f.a.Sub64(X16, srcReg, dstReg)
	f.cmpImm(X16, 16, true)
	skipWideFwd := f.a.Bcond(condB)
	f.cmpImm(nReg, elemsPer64, true)
	skipWideFwd64 := f.a.Bcond(condB)
	wideFwd64Loop := f.a.Len()
	f.a.LdpOffset(X16, X17, srcReg, 0)
	f.a.StpOffset(X16, X17, dstReg, 0)
	f.a.LdpOffset(X16, X17, srcReg, 16)
	f.a.StpOffset(X16, X17, dstReg, 16)
	f.a.LdpOffset(X16, X17, srcReg, 32)
	f.a.StpOffset(X16, X17, dstReg, 32)
	f.a.LdpOffset(X16, X17, srcReg, 48)
	f.a.StpOffset(X16, X17, dstReg, 48)
	f.a.AddImm64(srcReg, srcReg, 64)
	f.a.AddImm64(dstReg, dstReg, 64)
	f.a.SubImm64(nReg, nReg, elemsPer64)
	f.cmpImm(nReg, elemsPer64, true)
	f.patchBranch19(f.a.Bcond(condAE), wideFwd64Loop)
	f.patchBranch19(skipWideFwd64, f.a.Len())
	f.cmpImm(nReg, elemsPer16, true)
	skipWideFwdN := f.a.Bcond(condB)
	wideFwdLoop := f.a.Len()
	f.a.LdpOffset(X16, X17, srcReg, 0)
	f.a.StpOffset(X16, X17, dstReg, 0)
	f.a.AddImm64(srcReg, srcReg, 16)
	f.a.AddImm64(dstReg, dstReg, 16)
	f.a.SubImm64(nReg, nReg, elemsPer16)
	f.cmpImm(nReg, elemsPer16, true)
	f.patchBranch19(f.a.Bcond(condAE), wideFwdLoop)
	f.patchBranch19(skipWideFwdN, f.a.Len())
	doneWideFwd := f.a.Cbz64(nReg)
	f.patchBranch19(skipWideFwd, f.a.Len())

	// Forward tail loop: [0 .. n-1]
	fwdLoop := f.a.Len()
	switch size {
	case 1:
		f.a.Ldrb(X16, srcReg, 0)
		f.a.Strb(X16, dstReg, 0)
	case 2:
		f.a.Ldrh(X16, srcReg, 0)
		f.a.Strh(X16, dstReg, 0)
	case 4:
		f.ld32(X16, srcReg, 0)
		f.st32(dstReg, 0, X16)
	case 8:
		f.ld64(X16, srcReg, 0)
		f.st64(dstReg, 0, X16)
	}
	f.a.AddImm64(srcReg, srcReg, size)
	f.a.AddImm64(dstReg, dstReg, size)
	f.a.SubImm64(nReg, nReg, 1)
	f.patchBranch19(f.a.Cbnz64(nReg), fwdLoop)
	doneFwd := f.a.Branch()

	// Backward loop: advance pointers to end, then decrement before load/store.
	f.patchBranch19(goBackward, f.a.Len())
	f.a.Sub64(X16, dstReg, srcReg)
	if shift > 0 {
		f.a.AddShifted(dstReg, dstReg, nReg, shift, false)
		f.a.AddShifted(srcReg, srcReg, nReg, shift, false)
	} else {
		f.a.Add64(dstReg, dstReg, nReg)
		f.a.Add64(srcReg, srcReg, nReg)
	}
	f.cmpImm(X16, 16, true)
	skipWideBwd := f.a.Bcond(condB)
	f.cmpImm(nReg, elemsPer64, true)
	skipWideBwd64 := f.a.Bcond(condB)
	wideBwd64Loop := f.a.Len()
	f.a.SubImm64(srcReg, srcReg, 64)
	f.a.SubImm64(dstReg, dstReg, 64)
	f.a.LdpOffset(X16, X17, srcReg, 48)
	f.a.StpOffset(X16, X17, dstReg, 48)
	f.a.LdpOffset(X16, X17, srcReg, 32)
	f.a.StpOffset(X16, X17, dstReg, 32)
	f.a.LdpOffset(X16, X17, srcReg, 16)
	f.a.StpOffset(X16, X17, dstReg, 16)
	f.a.LdpOffset(X16, X17, srcReg, 0)
	f.a.StpOffset(X16, X17, dstReg, 0)
	f.a.SubImm64(nReg, nReg, elemsPer64)
	f.cmpImm(nReg, elemsPer64, true)
	f.patchBranch19(f.a.Bcond(condAE), wideBwd64Loop)
	f.patchBranch19(skipWideBwd64, f.a.Len())
	f.cmpImm(nReg, elemsPer16, true)
	skipWideBwd16 := f.a.Bcond(condB)
	wideBwd16Loop := f.a.Len()
	f.a.SubImm64(srcReg, srcReg, 16)
	f.a.SubImm64(dstReg, dstReg, 16)
	f.a.LdpOffset(X16, X17, srcReg, 0)
	f.a.StpOffset(X16, X17, dstReg, 0)
	f.a.SubImm64(nReg, nReg, elemsPer16)
	f.cmpImm(nReg, elemsPer16, true)
	f.patchBranch19(f.a.Bcond(condAE), wideBwd16Loop)
	f.patchBranch19(skipWideBwd16, f.a.Len())
	doneWideBwd := f.a.Cbz64(nReg)
	f.patchBranch19(skipWideBwd, f.a.Len())

	bwdLoop := f.a.Len()
	f.a.SubImm64(srcReg, srcReg, size)
	f.a.SubImm64(dstReg, dstReg, size)
	switch size {
	case 1:
		f.a.Ldrb(X16, srcReg, 0)
		f.a.Strb(X16, dstReg, 0)
	case 2:
		f.a.Ldrh(X16, srcReg, 0)
		f.a.Strh(X16, dstReg, 0)
	case 4:
		f.ld32(X16, srcReg, 0)
		f.st32(dstReg, 0, X16)
	case 8:
		f.ld64(X16, srcReg, 0)
		f.st64(dstReg, 0, X16)
	}
	f.a.SubImm64(nReg, nReg, 1)
	f.patchBranch19(f.a.Cbnz64(nReg), bwdLoop)

	end := f.a.Len()
	f.patchBranch19(doneEmpty, end)
	f.patchBranch19(doneSame, end)
	f.patchBranch19(doneWideFwd, end)
	f.patchBranch19(doneWideBwd, end)
	f.patchBranch26(doneFwd, end)

	f.release(nReg)
	f.release(sReg)
	f.release(srcReg)
	f.release(dReg)
	f.release(dstReg)
	f.stats.peep("gc-v6-array-copy-direct")
	return true
}

// v6IsRefArrayCopy reports whether dstType and srcType are both 4-byte traced
// WasmRef (StorageGCWord) arrays eligible for v6ArrayCopyRefShortcut.
func (f *fn) v6IsRefArrayCopy(dstType, srcType uint32) bool {
	if !f.gcDisableLegacyHandleCast {
		return false
	}
	dstLayout, ok1 := f.gcTypeLayout(dstType, wasm.CompArray)
	srcLayout, ok2 := f.gcTypeLayout(srcType, wasm.CompArray)
	if !ok1 || !ok2 {
		return false
	}
	dstSK, ok1 := gcStorageToV6Storage(dstLayout.ElemLayout.Storage)
	srcSK, ok2 := gcStorageToV6Storage(srcLayout.ElemLayout.Storage)
	return ok1 && ok2 && dstSK == v6types.StorageGCWord && srcSK == v6types.StorageGCWord
}

// v6ArrayCopyRefShortcut emits a post-flush inline fast path for traced WasmRef
// array.copy when MarkActive == 0 (no SATB logging needed). Copies 4-byte
// WasmRefs with 16-byte forward unrolling + overlap-safe backward loop, then
// marks all covered 512 B destination cards 0x03 (CardBothDirty, Invariant 6).
// Falls back to the Go gcArrayCopy helper on null, OOB, or MarkActive != 0.
func (f *fn) v6ArrayCopyRefShortcut(argSlot int) int {
	var fbBuf [8]int
	fallback := fbBuf[:0]

	fallback = append(fallback, f.a.Cbz64(gcMutatorCtxReg))
	// When SATB marking is active, defer to Go helper to log overwritten refs.
	f.ld32(X17, gcMutatorCtxReg, v6gc.CtxOffMarkActive)
	fallback = append(fallback, f.a.Cbnz32(X17))

	// Load dst (X10) and src (X11); null traps go through Go helper.
	f.ld32(X10, SP, f.spillOff(argSlot))
	fallback = append(fallback, f.a.Cbz32(X10))
	f.ld32(X11, SP, f.spillOff(argSlot+2))
	fallback = append(fallback, f.a.Cbz32(X11))

	f.a.AddShifted(X10, gcCageBaseReg, X10, 2, false)
	f.a.AddShifted(X11, gcCageBaseReg, X11, 2, false)

	// Load d (X12), s (X13), n (X14) zero-extended to 64-bit.
	f.ld32(X12, SP, f.spillOff(argSlot+1))
	f.ld32(X13, SP, f.spillOff(argSlot+3))
	f.ld32(X14, SP, f.spillOff(argSlot+4))

	// Overflow-safe bounds checks: d+n <= dstLen, s+n <= srcLen.
	f.a.Add64(X16, X12, X14)
	f.ld32(X17, X10, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	f.a.Add64(X16, X13, X14)
	f.ld32(X17, X11, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	doneEmpty := f.a.Cbz64(X14)

	// Compute dstPtr (X10) and srcPtr (X11).
	f.a.AddImm64(X10, X10, v6types.ArrayPayloadOffset)
	f.a.AddShifted(X10, X10, X12, 2, false)
	f.a.AddImm64(X11, X11, v6types.ArrayPayloadOffset)
	f.a.AddShifted(X11, X11, X13, 2, false)

	f.cmpRR(X10, X11, true)
	doneSame := f.a.Bcond(condE)

	// Preserve dstStart (X12) and dstEnd (X13) for card marking.
	f.a.MovReg64(X12, X10)
	f.a.AddShifted(X13, X10, X14, 2, false)

	goBackward := f.a.Bcond(condA)

	// Forward 16-byte loop (4 refs/iter) when non-overlapping (srcPtr - dstPtr >= 16).
	f.a.Sub64(X16, X11, X10)
	f.cmpImm(X16, 16, true)
	skipWide := f.a.Bcond(condB)
	f.cmpImm(X14, 4, true)
	skipWideN := f.a.Bcond(condB)
	wideLoop := f.a.Len()
	f.ld64(X16, X11, 0)
	f.ld64(X17, X11, 8)
	f.st64(X10, 0, X16)
	f.st64(X10, 8, X17)
	f.a.AddImm64(X11, X11, 16)
	f.a.AddImm64(X10, X10, 16)
	f.a.SubImm64(X14, X14, 4)
	f.cmpImm(X14, 4, true)
	f.patchBranch19(f.a.Bcond(condAE), wideLoop)
	toCardFromWide := f.a.Cbz64(X14)
	f.patchBranch19(skipWide, f.a.Len())
	f.patchBranch19(skipWideN, f.a.Len())

	fwdLoop := f.a.Len()
	f.ld32(X16, X11, 0)
	f.st32(X10, 0, X16)
	f.a.AddImm64(X11, X11, 4)
	f.a.AddImm64(X10, X10, 4)
	f.a.SubImm64(X14, X14, 1)
	f.patchBranch19(f.a.Cbnz64(X14), fwdLoop)
	toCardFromFwd := f.a.Branch()

	// Backward 4-byte loop.
	f.patchBranch19(goBackward, f.a.Len())
	f.a.AddShifted(X10, X10, X14, 2, false)
	f.a.AddShifted(X11, X11, X14, 2, false)
	bwdLoop := f.a.Len()
	f.a.SubImm64(X11, X11, 4)
	f.a.SubImm64(X10, X10, 4)
	f.ld32(X16, X11, 0)
	f.st32(X10, 0, X16)
	f.a.SubImm64(X14, X14, 1)
	f.patchBranch19(f.a.Cbnz64(X14), bwdLoop)

	// Mark every 512 B card covering [dstStart (X12), dstEnd-1 (X13-1)] with 0x03.
	cardStart := f.a.Len()
	f.patchBranch19(toCardFromWide, cardStart)
	f.patchBranch26(toCardFromFwd, cardStart)
	f.a.Sub64(X12, X12, gcCageBaseReg)
	f.a.LsrImm(X12, X12, cage.CardShift, false)
	f.a.SubImm64(X13, X13, 1)
	f.a.Sub64(X13, X13, gcCageBaseReg)
	f.a.LsrImm(X13, X13, cage.CardShift, false)
	f.ld64(X15, gcMutatorCtxReg, v6gc.CtxOffCardTableBase)
	f.a.Add64(X12, X15, X12)
	f.a.Add64(X13, X15, X13)
	f.a.MovImm32(X17, int32(cage.CardBothDirty))
	cardLoop := f.a.Len()
	f.a.Strb(X17, X12, 0)
	f.a.AddImm64(X12, X12, 1)
	f.cmpRR(X12, X13, true)
	f.patchBranch19(f.a.Bcond(condBE), cardLoop)

	endDone := f.a.Len()
	f.patchBranch19(doneEmpty, endDone)
	f.patchBranch19(doneSame, endDone)
	done := f.a.Branch()

	fbTarget := f.a.Len()
	for _, site := range fallback {
		f.patchBranch19(site, fbTarget)
	}
	f.stats.peep("gc-v6-array-copy-ref-native")
	return done
}

// v6ArrayFillScalarShortcut emits a post-flush inline fast path for pointer-free
// scalar array.fill (1/2/4/8B elements). Uses 64B-unrolled STP + 16B + 8B + tail
// loops; falls back to the Go gcArrayFill helper on null or OOB.
func (f *fn) v6ArrayFillScalarShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || v6types.IsTracedRef(sk) {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift uint8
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

	var fbBuf [4]int
	fallback := fbBuf[:0]

	// argSlot+0: dstRef, +1: d, +2: val, +3: n
	f.ld32(X10, SP, f.spillOff(argSlot))
	fallback = append(fallback, f.a.Cbz32(X10))
	f.a.AddShifted(X10, gcCageBaseReg, X10, 2, false)

	f.ld32(X12, SP, f.spillOff(argSlot+1)) // d
	f.ld32(X14, SP, f.spillOff(argSlot+3)) // n
	f.a.Add64(X16, X12, X14)
	f.ld32(X17, X10, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	doneEmpty := f.a.Cbz64(X14)

	// Load and splat val into X16 (64-bit).
	if elemSize == 8 {
		f.ld64(X16, SP, f.spillOff(argSlot+2))
	} else {
		f.ld32(X16, SP, f.spillOff(argSlot+2))
		switch elemSize {
		case 1:
			f.a.LslImm(X16, X16, 56, false)
			f.a.LsrImm(X16, X16, 56, false)
			f.a.AddShifted(X16, X16, X16, 8, false)
			f.a.AddShifted(X16, X16, X16, 16, false)
			f.a.AddShifted(X16, X16, X16, 32, false)
		case 2:
			f.a.LslImm(X16, X16, 48, false)
			f.a.LsrImm(X16, X16, 48, false)
			f.a.AddShifted(X16, X16, X16, 16, false)
			f.a.AddShifted(X16, X16, X16, 32, false)
		case 4:
			f.a.AddShifted(X16, X16, X16, 32, false)
		}
	}

	// X10 = dstPtr = obj + 8 + (d << shift), X14 = nBytes = n << shift.
	f.a.AddImm64(X10, X10, v6types.ArrayPayloadOffset)
	if shift > 0 {
		f.a.AddShifted(X10, X10, X12, shift, false)
		f.a.LslImm(X14, X14, shift, false)
	} else {
		f.a.Add64(X10, X10, X12)
	}

	// 64B unrolled STP loop.
	f.cmpImm(X14, 64, true)
	skip64 := f.a.Bcond(condB)
	loop64 := f.a.Len()
	f.a.StpOffset(X16, X16, X10, 0)
	f.a.StpOffset(X16, X16, X10, 16)
	f.a.StpOffset(X16, X16, X10, 32)
	f.a.StpOffset(X16, X16, X10, 48)
	f.a.AddImm64(X10, X10, 64)
	f.a.SubImm64(X14, X14, 64)
	f.cmpImm(X14, 64, true)
	f.patchBranch19(f.a.Bcond(condAE), loop64)
	f.patchBranch19(skip64, f.a.Len())

	// 16B STP loop.
	f.cmpImm(X14, 16, true)
	skip16 := f.a.Bcond(condB)
	loop16 := f.a.Len()
	f.a.StpOffset(X16, X16, X10, 0)
	f.a.AddImm64(X10, X10, 16)
	f.a.SubImm64(X14, X14, 16)
	f.cmpImm(X14, 16, true)
	f.patchBranch19(f.a.Bcond(condAE), loop16)
	f.patchBranch19(skip16, f.a.Len())

	// 8B tail.
	f.cmpImm(X14, 8, true)
	skip8 := f.a.Bcond(condB)
	f.st64(X10, 0, X16)
	f.a.AddImm64(X10, X10, 8)
	f.a.SubImm64(X14, X14, 8)
	f.patchBranch19(skip8, f.a.Len())

	// 4B / 2B / 1B tail.
	if elemSize <= 4 {
		f.cmpImm(X14, 4, true)
		skip4 := f.a.Bcond(condB)
		f.st32(X10, 0, X16)
		f.a.AddImm64(X10, X10, 4)
		f.a.SubImm64(X14, X14, 4)
		f.patchBranch19(skip4, f.a.Len())
	}
	if elemSize <= 2 {
		f.cmpImm(X14, 2, true)
		skip2 := f.a.Bcond(condB)
		f.a.Strh(X16, X10, 0)
		f.a.AddImm64(X10, X10, 2)
		f.a.SubImm64(X14, X14, 2)
		f.patchBranch19(skip2, f.a.Len())
	}
	if elemSize == 1 {
		skip1 := f.a.Cbz64(X14)
		f.a.Strb(X16, X10, 0)
		f.patchBranch19(skip1, f.a.Len())
	}

	f.patchBranch19(doneEmpty, f.a.Len())
	done := f.a.Branch()
	fbTarget := f.a.Len()
	for _, site := range fallback {
		f.patchBranch19(site, fbTarget)
	}
	f.stats.peep("gc-v6-array-fill-scalar-native")
	return done
}

// v6ArrayCopyScalarShortcut emits a post-flush inline fast path for pointer-free
// scalar array.copy (1/2/4/8B elements). Uses 64B-unrolled LDP/STP forward copy
// with an overlap-safe backward loop; falls back to Go on null or OOB.
func (f *fn) v6ArrayCopyScalarShortcut(typeIndex uint32, argSlot int) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || v6types.IsTracedRef(sk) {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift uint8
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

	var fbBuf [6]int
	fallback := fbBuf[:0]

	// argSlot+0: dstRef, +1: d, +2: srcRef, +3: s, +4: n
	f.ld32(X10, SP, f.spillOff(argSlot))
	fallback = append(fallback, f.a.Cbz32(X10))
	f.ld32(X11, SP, f.spillOff(argSlot+2))
	fallback = append(fallback, f.a.Cbz32(X11))

	f.a.AddShifted(X10, gcCageBaseReg, X10, 2, false)
	f.a.AddShifted(X11, gcCageBaseReg, X11, 2, false)

	f.ld32(X12, SP, f.spillOff(argSlot+1)) // d
	f.ld32(X13, SP, f.spillOff(argSlot+3)) // s
	f.ld32(X14, SP, f.spillOff(argSlot+4)) // n

	f.a.Add64(X16, X12, X14)
	f.ld32(X17, X10, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	f.a.Add64(X16, X13, X14)
	f.ld32(X17, X11, v6types.ArrayLengthOffset)
	f.cmpRR(X16, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	doneEmpty := f.a.Cbz64(X14)

	f.a.AddImm64(X10, X10, v6types.ArrayPayloadOffset)
	f.a.AddImm64(X11, X11, v6types.ArrayPayloadOffset)
	if shift > 0 {
		f.a.AddShifted(X10, X10, X12, shift, false)
		f.a.AddShifted(X11, X11, X13, shift, false)
		f.a.LslImm(X14, X14, shift, false)
	} else {
		f.a.Add64(X10, X10, X12)
		f.a.Add64(X11, X11, X13)
	}

	f.cmpRR(X10, X11, true)
	doneSame := f.a.Bcond(condE)
	goBackward := f.a.Bcond(condA)

	// Forward copy: 64B LDP/STP + 16B + 8B + tail.
	f.cmpImm(X14, 64, true)
	skipF64 := f.a.Bcond(condB)
	loopF64 := f.a.Len()
	f.a.LdpOffset(X16, X17, X11, 0)
	f.a.StpOffset(X16, X17, X10, 0)
	f.a.LdpOffset(X16, X17, X11, 16)
	f.a.StpOffset(X16, X17, X10, 16)
	f.a.LdpOffset(X16, X17, X11, 32)
	f.a.StpOffset(X16, X17, X10, 32)
	f.a.LdpOffset(X16, X17, X11, 48)
	f.a.StpOffset(X16, X17, X10, 48)
	f.a.AddImm64(X11, X11, 64)
	f.a.AddImm64(X10, X10, 64)
	f.a.SubImm64(X14, X14, 64)
	f.cmpImm(X14, 64, true)
	f.patchBranch19(f.a.Bcond(condAE), loopF64)
	f.patchBranch19(skipF64, f.a.Len())

	f.cmpImm(X14, 16, true)
	skipF16 := f.a.Bcond(condB)
	loopF16 := f.a.Len()
	f.a.LdpOffset(X16, X17, X11, 0)
	f.a.StpOffset(X16, X17, X10, 0)
	f.a.AddImm64(X11, X11, 16)
	f.a.AddImm64(X10, X10, 16)
	f.a.SubImm64(X14, X14, 16)
	f.cmpImm(X14, 16, true)
	f.patchBranch19(f.a.Bcond(condAE), loopF16)
	f.patchBranch19(skipF16, f.a.Len())

	f.cmpImm(X14, 8, true)
	skipF8 := f.a.Bcond(condB)
	f.ld64(X16, X11, 0)
	f.st64(X10, 0, X16)
	f.a.AddImm64(X11, X11, 8)
	f.a.AddImm64(X10, X10, 8)
	f.a.SubImm64(X14, X14, 8)
	f.patchBranch19(skipF8, f.a.Len())

	if elemSize <= 4 {
		f.cmpImm(X14, 4, true)
		skipF4 := f.a.Bcond(condB)
		f.ld32(X16, X11, 0)
		f.st32(X10, 0, X16)
		f.a.AddImm64(X11, X11, 4)
		f.a.AddImm64(X10, X10, 4)
		f.a.SubImm64(X14, X14, 4)
		f.patchBranch19(skipF4, f.a.Len())
	}
	if elemSize <= 2 {
		f.cmpImm(X14, 2, true)
		skipF2 := f.a.Bcond(condB)
		f.a.Ldrh(X16, X11, 0)
		f.a.Strh(X16, X10, 0)
		f.a.AddImm64(X11, X11, 2)
		f.a.AddImm64(X10, X10, 2)
		f.a.SubImm64(X14, X14, 2)
		f.patchBranch19(skipF2, f.a.Len())
	}
	if elemSize == 1 {
		skipF1 := f.a.Cbz64(X14)
		f.a.Ldrb(X16, X11, 0)
		f.a.Strb(X16, X10, 0)
		f.patchBranch19(skipF1, f.a.Len())
	}
	fwdDone := f.a.Branch()

	// Backward copy (dst > src): 16B + 8B + 1B tail.
	f.patchBranch19(goBackward, f.a.Len())
	f.a.Add64(X10, X10, X14)
	f.a.Add64(X11, X11, X14)
	f.cmpImm(X14, 16, true)
	skipB16 := f.a.Bcond(condB)
	loopB16 := f.a.Len()
	f.a.SubImm64(X11, X11, 16)
	f.a.SubImm64(X10, X10, 16)
	f.a.LdpOffset(X16, X17, X11, 0)
	f.a.StpOffset(X16, X17, X10, 0)
	f.a.SubImm64(X14, X14, 16)
	f.cmpImm(X14, 16, true)
	f.patchBranch19(f.a.Bcond(condAE), loopB16)
	f.patchBranch19(skipB16, f.a.Len())

	skipB1 := f.a.Cbz64(X14)
	loopB1 := f.a.Len()
	f.a.SubImm64(X11, X11, 1)
	f.a.SubImm64(X10, X10, 1)
	f.a.Ldrb(X16, X11, 0)
	f.a.Strb(X16, X10, 0)
	f.a.SubImm64(X14, X14, 1)
	f.patchBranch19(f.a.Cbnz64(X14), loopB1)
	f.patchBranch19(skipB1, f.a.Len())

	endDone := f.a.Len()
	f.patchBranch26(fwdDone, endDone)
	f.patchBranch19(doneEmpty, endDone)
	f.patchBranch19(doneSame, endDone)
	done := f.a.Branch()

	fbTarget := f.a.Len()
	for _, site := range fallback {
		f.patchBranch19(site, fbTarget)
	}
	f.stats.peep("gc-v6-array-copy-scalar-native")
	return done
}

// tryEmitV6EarlyExitGuard shrink-wraps trivial base-case early returns at the
// start of regABI call-making functions (e.g. `if (node == null) return 0;` or
// `if (row == n) return 1;`) BEFORE the frame prologue, callee-saved spills,
// stack-limit check, and local zero-initialization.
//
// If the base case triggers, the function returns in 3-4 instructions with zero
// stack traffic; otherwise it falls through into the ordinary prologue with all
// argument registers (X0..X7) untouched.
func (f *fn) tryEmitV6EarlyExitGuard(ft *wasm.CompType, body []byte, regABI bool) {
	if !regABI || !f.makesCalls || !f.singleRegResult || f.moduleEH || f.interruptible ||
		len(ft.Results) != 1 || len(ft.Params) == 0 || len(ft.Params) > 8 || len(body) < 6 {
		return
	}
	resMT := mtOf(ft.Results[0])
	if resMT != mtI32 && resMT != mtI64 {
		return
	}
	// Require all parameters to be GP (i32/i64/ref) so param k sits directly in X0+k.
	for _, pt := range ft.Params {
		pmt := mtOf(pt)
		if pmt != mtI32 && pmt != mtI64 {
			return
		}
	}

	r := wasm.NewReader(body)
	if resMT == mtI32 && f.gcDisableLegacyHandleCast {
		if f.tryEmitV6ADTTag0EarlyExit(ft, body) {
			return
		}
	}
	op0, err := r.Byte()
	if err != nil || op0 != 0x20 { // local.get P0
		return
	}
	p0, err := r.U32()
	if err != nil || int(p0) >= len(ft.Params) {
		return
	}
	p0Reg := Reg(p0) // X0 + p0
	p0Wide := mtOf(ft.Params[p0]) == mtI64

	// Parse condition:
	//   kind 1: ref.is_null (0xd1) / i32.eqz (0x45) -> branch if p0 != 0 to prologue
	//   kind 2: local.get P1 + i32.{eq,ne,lt_s,gt_s,le_s,ge_s} -> cmp wP0, wP1
	//   kind 3: i32.const K (0..4095) + i32.{eq,ne,lt_s,gt_s,le_s,ge_s} -> cmp wP0, #K
	condKind := 0
	var p1Reg Reg
	var immK uint32
	var fallCond Cond // condition under which we FALL THROUGH to prologue (i.e. NOT base case)

	op1, err := r.Byte()
	if err != nil {
		return
	}
	if op1 == 0xfb && p0Wide && resMT == mtI32 && f.gcDisableLegacyHandleCast {
		f.tryEmitV6EmptyLoopLeafGuard(ft, p0, p0Reg, r)
		return
	}
	switch op1 {
	case 0xd1, 0x45: // ref.is_null, i32.eqz
		condKind = 1
	case 0x20: // local.get P1
		p1, err := r.U32()
		if err != nil || int(p1) >= len(ft.Params) || p0Wide || mtOf(ft.Params[p1]) != mtI32 {
			return
		}
		cmpOp, err := r.Byte()
		if err != nil {
			return
		}
		switch cmpOp {
		case 0x46: // i32.eq
			fallCond = condNE
		case 0x47: // i32.ne
			fallCond = condE
		case 0x48: // i32.lt_s
			fallCond = condGE
		case 0x4a: // i32.gt_s
			fallCond = condLE
		case 0x4c: // i32.le_s
			fallCond = condG
		case 0x4e: // i32.ge_s
			fallCond = condL
		default:
			return
		}
		condKind = 2
		p1Reg = Reg(p1)
	case 0x41: // i32.const K
		if p0Wide {
			return
		}
		kv, err := r.I32()
		if err != nil || kv < 0 || kv > 4095 {
			return
		}
		cmpOp, err := r.Byte()
		if err != nil {
			return
		}
		switch cmpOp {
		case 0x46:
			fallCond = condNE
		case 0x47:
			fallCond = condE
		case 0x48:
			fallCond = condGE
		case 0x4a:
			fallCond = condLE
		case 0x4c:
			fallCond = condG
		case 0x4e:
			fallCond = condL
		default:
			return
		}
		condKind = 3
		immK = uint32(kv)
	default:
		return
	}

	// Next opcode must be `if` (0x04).
	ifOp, err := r.Byte()
	if err != nil || ifOp != 0x04 {
		return
	}
	bt, err := r.Byte()
	if err != nil {
		return
	}
	isVoidIf := bt == 0x40
	isResultIf := (bt == 0x7f && resMT == mtI32) || (bt == 0x7e && resMT == mtI64)
	if !isVoidIf && !isResultIf && resMT == mtI64 {
		switch bt {
		case 0x63, 0x64: // (ref null ht) / (ref ht)
			if _, err := r.S33(); err != nil {
				return
			}
			isResultIf = true
		case 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73: // abstract ref types
			isResultIf = true
		}
	}
	if !isVoidIf && !isResultIf {
		return
	}

	// Parse trivial return expression: i32.const / i64.const / ref.null / local.get PK.
	valKind := 0 // 1=const, 2=paramReg
	var retConst uint64
	var retParam Reg
	vOp, err := r.Byte()
	if err != nil {
		return
	}
	switch vOp {
	case 0x41: // i32.const
		v, err := r.I32()
		if err != nil {
			return
		}
		valKind = 1
		retConst = uint64(uint32(v))
	case 0x42: // i64.const
		v, err := r.I64()
		if err != nil {
			return
		}
		valKind = 1
		retConst = uint64(v)
	case 0xd0: // ref.null heaptype
		if _, err := r.I64(); err != nil {
			return
		}
		valKind = 1
		retConst = 0
	case 0x20: // local.get PK
		pk, err := r.U32()
		if err != nil || int(pk) >= len(ft.Params) {
			return
		}
		valKind = 2
		retParam = Reg(pk)
	default:
		return
	}

	if isVoidIf {
		// Must be followed immediately by `return` (0x0f), then `end` (0x0b) or `else` (0x05).
		retOp, err := r.Byte()
		if err != nil || retOp != 0x0f {
			return
		}
		nextOp, err := r.Byte()
		if err != nil || (nextOp != 0x0b && nextOp != 0x05) {
			return
		}
	} else {
		// Result-typed `if`: must be followed by `else` (0x05) and end right before final `0x0b`.
		elseOp, err := r.Byte()
		if err != nil || elseOp != 0x05 {
			return
		}
		// Verify no instructions after the matching `end` of this `if` (except function's final `0x0b`).
		// Scan remaining bytes with a minimal depth counter; bail on any unknown/EH op.
		depth := 1
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return
			}
			switch op {
			case 0x02, 0x03, 0x04:
				nb, ok := r.Peek()
				if !ok {
					return
				}
				if nb == 0x63 || nb == 0x64 {
					_, _ = r.Byte()
					if _, err := r.S33(); err != nil {
						return
					}
				} else if _, err := r.S33(); err != nil {
					return
				}
				depth++
			case 0xfb: // GC immediates
				sub, err := r.U32()
				if err != nil {
					return
				}
				switch sub {
				case 0, 1, 6, 7, 11, 12, 13, 14:
					if _, err := r.U32(); err != nil {
						return
					}
				case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
					if _, err := r.U32(); err != nil {
						return
					}
					if _, err := r.U32(); err != nil {
						return
					}
				case 15, 16, 26, 27, 28, 29, 30:
					// 0 immediates (16 = array.fill has 1 imm, handle below)
					if sub == 16 {
						if _, err := r.U32(); err != nil {
							return
						}
					}
				case 20, 21, 22, 23:
					if _, err := r.S33(); err != nil {
						return
					}
				case 24, 25:
					if _, err := r.Byte(); err != nil {
						return
					}
					if _, err := r.U32(); err != nil {
						return
					}
					if _, err := r.S33(); err != nil {
						return
					}
					if _, err := r.S33(); err != nil {
						return
					}
				default:
					return
				}
			case 0xd0: // ref.null ht
				if _, err := r.S33(); err != nil {
					return
				}
			case 0xd5, 0xd6: // br_on_null / br_on_non_null
				if _, err := r.U32(); err != nil {
					return
				}
			case 0xd1, 0xd3, 0xd4: // ref.is_null, ref.eq, ref.as_non_null
			case 0x0b:
				depth--
				if depth == 0 {
					// Must be followed ONLY by the function's terminating `0x0b`.
					if r.BytesLeft() != 1 {
						return
					}
					last, err := r.Byte()
					if err != nil || last != 0x0b {
						return
					}
					goto matched
				}
			case 0x06, 0x1f: // EH
				return
			default:
				if err := skipImmediatesWithMemory64(r, op, false); err != nil {
					return
				}
			}
		}
		return
	}

matched:
	// Emit 3-4 instruction fast early-return guard before prologue!
	var skipSite int
	switch condKind {
	case 1:
		if p0Wide {
			skipSite = f.a.Cbnz64(p0Reg)
		} else {
			skipSite = f.a.Cbnz32(p0Reg)
		}
	case 2:
		f.a.CmpReg32(p0Reg, p1Reg)
		skipSite = f.a.Bcond(fallCond)
	case 3:
		f.a.CmpImm32(p0Reg, immK)
		skipSite = f.a.Bcond(fallCond)
	}
	if valKind == 1 {
		if resMT == mtI32 {
			f.a.MovImm32(X0, int32(retConst))
		} else {
			f.a.MovImm64(X0, retConst)
		}
	} else if retParam != X0 {
		f.a.MovReg64(X0, retParam)
	}
	f.a.Ret()
	f.patchBranch19(skipSite, f.a.Len())
	f.stats.peep("gc-v6-early-exit-guard")
}

// tryEmitV6EmptyLoopLeafGuard shrink-wraps recursive tree/graph traversal
// functions that immediately load a scalar base value and a child-collection
// struct from parameter P0 and loop while `arr.len > 0` before returning the
// scalar value (e.g. rose-tree DFS). For leaf nodes (`arr.len <= 0`), it
// returns in 9 instructions with zero stack frame or callee-saved spills.
func (f *fn) tryEmitV6EmptyLoopLeafGuard(ft *wasm.CompType, p0 uint32, p0Reg Reg, r *wasm.Reader) {
	// We already consumed: `local.get p0; 0xfb`.
	sub1, err := r.U32()
	if err != nil || sub1 != 2 { // struct.get
		return
	}
	nodeType, err := r.U32()
	if err != nil {
		return
	}
	valField, err := r.U32()
	if err != nil {
		return
	}
	valOff, valSK, ok := f.v6StructFieldOffset(nodeType, valField)
	if !ok || valSK != v6types.StorageI32 || valOff >= 4096 {
		return
	}
	op, err := r.Byte()
	if err != nil || op != 0x21 { // local.set $sum
		return
	}
	sumLoc, err := r.U32()
	if err != nil {
		return
	}
	// Next: `local.get p0; struct.get nodeType arrField; local.set $arr`
	if op, err = r.Byte(); err != nil || op != 0x20 {
		return
	}
	if p0b, err := r.U32(); err != nil || p0b != p0 {
		return
	}
	if op, err = r.Byte(); err != nil || op != 0xfb {
		return
	}
	if sub2, err := r.U32(); err != nil || sub2 != 2 {
		return
	}
	if nodeType2, err := r.U32(); err != nil || nodeType2 != nodeType {
		return
	}
	arrField, err := r.U32()
	if err != nil {
		return
	}
	arrOff, arrSK, ok := f.v6StructFieldOffset(nodeType, arrField)
	if !ok || !v6types.IsTracedRef(arrSK) || arrOff >= 4096 {
		return
	}
	if op, err = r.Byte(); err != nil || op != 0x21 {
		return
	}
	arrLoc, err := r.U32()
	if err != nil {
		return
	}
	// Next: `loop(void); [block(void)]*; local.get $arr; [ref.as_non_null]; [local.tee $a2];
	// struct.get $Arr $lenField; local.get $i; i32.gt_s; if(void)`
	if op, err = r.Byte(); err != nil || op != 0x03 { // loop
		return
	}
	if bt, err := r.Byte(); err != nil || bt != 0x40 {
		return
	}
	nBlocks := 0
	for {
		b, ok := r.Peek()
		if !ok {
			return
		}
		if b == 0x02 { // block
			_, _ = r.Byte()
			if bt, err := r.Byte(); err != nil || bt != 0x40 {
				return
			}
			nBlocks++
			if nBlocks > 4 {
				return
			}
			continue
		}
		break
	}
	if op, err = r.Byte(); err != nil || op != 0x20 {
		return
	}
	if l, err := r.U32(); err != nil || l != arrLoc {
		return
	}
	if b, ok := r.Peek(); ok && b == 0xd4 { // optional ref.as_non_null
		_, _ = r.Byte()
	}
	if b, ok := r.Peek(); ok && b == 0x22 { // optional local.tee
		_, _ = r.Byte()
		if _, err := r.U32(); err != nil {
			return
		}
	}
	if op, err = r.Byte(); err != nil || op != 0xfb {
		return
	}
	if sub3, err := r.U32(); err != nil || sub3 != 2 {
		return
	}
	arrType, err := r.U32()
	if err != nil {
		return
	}
	lenField, err := r.U32()
	if err != nil {
		return
	}
	lenOff, lenSK, ok := f.v6StructFieldOffset(arrType, lenField)
	if !ok || lenSK != v6types.StorageI32 || lenOff >= 4096 {
		return
	}
	if op, err = r.Byte(); err != nil || op != 0x20 {
		return
	}
	idxLoc, err := r.U32()
	if err != nil || int(idxLoc) < len(ft.Params) || idxLoc == sumLoc || idxLoc == arrLoc {
		return // idxLoc must be a non-param local (initialized to 0 on entry!)
	}
	if op, err = r.Byte(); err != nil || op != 0x4a { // i32.gt_s (arr.len > 0)
		return
	}
	if op, err = r.Byte(); err != nil || op != 0x04 { // if
		return
	}
	if bt, err := r.Byte(); err != nil || bt != 0x40 {
		return
	}

	// Skip the `if(void)` body to find its matching `end` (0x0b), then verify
	// the fall-through exits the loop cleanly and returns `local.get $sum; end`.
	depth := 1
	for depth > 0 {
		b, err := r.Byte()
		if err != nil {
			return
		}
		switch b {
		case 0x00, 0x01, 0x0f, 0x1a, 0x1b, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
			0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
			0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a,
			0xd1, 0xd3, 0xd4:
		case 0x05: // else: disallow else branch so false path definitely falls through
			if depth == 1 {
				return
			}
		case 0x02, 0x03, 0x04:
			nb, ok := r.Peek()
			if !ok {
				return
			}
			if nb == 0x63 || nb == 0x64 {
				_, _ = r.Byte()
				if _, err := r.S33(); err != nil {
					return
				}
			} else if _, err := r.S33(); err != nil {
				return
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d, 0x10, 0x12, 0x20, 0x21, 0x22, 0x23, 0x24, 0xd2, 0xd5, 0xd6:
			if _, err := r.U32(); err != nil {
				return
			}
		case 0x41:
			if _, err := r.I32(); err != nil {
				return
			}
		case 0x42:
			if _, err := r.I64(); err != nil {
				return
			}
		case 0xd0:
			if _, err := r.S33(); err != nil {
				return
			}
		case 0xfb:
			sub, err := r.U32()
			if err != nil {
				return
			}
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16:
				if _, err := r.U32(); err != nil {
					return
				}
			case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
				if _, err := r.U32(); err != nil {
					return
				}
				if _, err := r.U32(); err != nil {
					return
				}
			case 15, 26, 27, 28, 29, 30:
			case 20, 21, 22, 23:
				if _, err := r.S33(); err != nil {
					return
				}
			case 24, 25:
				if _, err := r.Byte(); err != nil {
					return
				}
				if _, err := r.U32(); err != nil {
					return
				}
				if _, err := r.S33(); err != nil {
					return
				}
				if _, err := r.S33(); err != nil {
					return
				}
			default:
				return
			}
		default:
			return
		}
	}

	// After the `if` ends, allow `br <k>` (breaking out of blocks, NOT looping back to loop!)
	// and `end`s closing the `nBlocks` blocks + 1 `loop`, followed by `local.get $sum; end`.
	openBlocks := nBlocks
	loopOpen := true
	for openBlocks > 0 || loopOpen {
		b, err := r.Byte()
		if err != nil {
			return
		}
		switch b {
		case 0x0c: // br target
			tgt, err := r.U32()
			if err != nil || int(tgt) >= openBlocks {
				return // target == openBlocks would branch back to loop header!
			}
		case 0x0b: // end
			if openBlocks > 0 {
				openBlocks--
			} else {
				loopOpen = false
			}
		default:
			return
		}
	}
	if op, err = r.Byte(); err != nil || op != 0x20 {
		return
	}
	if retLoc, err := r.U32(); err != nil || retLoc != sumLoc {
		return
	}
	if r.BytesLeft() != 1 {
		return
	}
	if last, err := r.Byte(); err != nil || last != 0x0b {
		return
	}

	// Emit leaf fast path BEFORE prologue (touches only X15, X16, X17; X0..X7 untouched on slow fallthrough):
	//   cbz wP0, slow
	//   add x15, x19, xP0, lsl #2
	//   ldr w16, [x15, #arrOff]
	//   cbz w16, slow
	//   add x16, x19, x16, lsl #2
	//   ldr w17, [x16, #lenOff]
	//   cmp w17, #0
	//   b.gt slow
	//   ldr w0, [x15, #valOff]
	//   ret
	s0 := f.a.Cbz32(p0Reg)
	f.a.AddShifted(X15, gcCageBaseReg, p0Reg, 2, false)
	f.ld32(X16, X15, int32(arrOff))
	s1 := f.a.Cbz32(X16)
	f.a.AddShifted(X16, gcCageBaseReg, X16, 2, false)
	f.ld32(X17, X16, int32(lenOff))
	f.a.CmpImm32(X17, 0)
	s2 := f.a.Bcond(condG)
	f.ld32(X0, X15, int32(valOff))
	f.a.Ret()
	slow := f.a.Len()
	f.patchBranch19(s0, slow)
	f.patchBranch19(s1, slow)
	f.patchBranch19(s2, slow)
	f.stats.peep("gc-v6-empty-loop-leaf-guard")
}

// tryEmitV6ADTTag0EarlyExit shrink-wraps MoonBit-style recursive ADT dispatch
// functions whose tag-0 arm immediately returns an i32 constant or a struct
// field of parameter P0 (either via `if (p0.tag == 0) { ... } else { ... }` or
// via `br_table` on `p0.tag`). For leaf ADT nodes (typically 50%+ of calls),
// this bypasses the entire prologue/epilogue and returns in 8-10 instructions
// with zero stack traffic.
func (f *fn) tryEmitV6ADTTag0EarlyExit(ft *wasm.CompType, body []byte) bool {
	if len(ft.Params) == 0 || len(body) < 12 {
		return false
	}
	// Helper to skip a blocktype (0x40, valtype, ref+ht, or s33 type index).
	skipBT := func(r *wasm.Reader) bool {
		nb, ok := r.Peek()
		if !ok {
			return false
		}
		if nb == 0x63 || nb == 0x64 {
			_, _ = r.Byte()
			_, err := r.S33()
			return err == nil
		}
		_, err := r.S33()
		return err == nil
	}
	// Helper to skip a single instruction in a body-tail scan.
	skipOne := func(r *wasm.Reader, depth *int) bool {
		b, err := r.Byte()
		if err != nil {
			return false
		}
		switch b {
		case 0x00, 0x01, 0x05, 0x0f, 0x1a, 0x1b,
			0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
			0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66,
			0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
			0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a,
			0xd1, 0xd3, 0xd4:
			return true
		case 0x02, 0x03, 0x04:
			if !skipBT(r) {
				return false
			}
			*depth++
			return true
		case 0x0b:
			*depth--
			return true
		case 0x0c, 0x0d, 0x10, 0x12, 0x14, 0x15, 0x20, 0x21, 0x22, 0x23, 0x24, 0xd2, 0xd5, 0xd6:
			_, err := r.U32()
			return err == nil
		case 0x0e: // br_table
			n, err := r.U32()
			if err != nil || n > 256 {
				return false
			}
			for k := uint32(0); k <= n; k++ {
				if _, err := r.U32(); err != nil {
					return false
				}
			}
			return true
		case 0x41:
			_, err := r.I32()
			return err == nil
		case 0x42:
			_, err := r.I64()
			return err == nil
		case 0x43:
			_, err := r.Bytes(4)
			return err == nil
		case 0x44:
			_, err := r.Bytes(8)
			return err == nil
		case 0xd0:
			_, err := r.S33()
			return err == nil
		case 0xfb:
			sub, err := r.U32()
			if err != nil {
				return false
			}
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16:
				_, err := r.U32()
				return err == nil
			case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
				if _, err := r.U32(); err != nil {
					return false
				}
				_, err := r.U32()
				return err == nil
			case 15, 26, 27, 28, 29, 30:
				return true
			case 20, 21, 22, 23:
				_, err := r.S33()
				return err == nil
			case 24, 25:
				if _, err := r.Byte(); err != nil {
					return false
				}
				if _, err := r.U32(); err != nil {
					return false
				}
				if _, err := r.S33(); err != nil {
					return false
				}
				_, err := r.S33()
				return err == nil
			default:
				return false
			}
		default:
			return false
		}
	}

	// Track simple local aliases to parameters at function entry.
	var aliasParam [64]int8
	for i := range aliasParam {
		aliasParam[i] = -1
	}
	for i := 0; i < len(ft.Params) && i < 64; i++ {
		if mtOf(ft.Params[i]) == mtI64 {
			aliasParam[i] = int8(i)
		}
	}

	// Emit helper for the tag-0 fast path.
	emitTag0 := func(p0Reg Reg, tagOff uint32, hasCast bool, castType uint32, isConst bool, retConst int32, valOff uint32) bool {
		if hasCast && castType >= 16 {
			return false
		}
		var slows [4]int
		nSlow := 0
		slows[nSlow] = f.a.Cbz32(p0Reg)
		nSlow++
		f.a.AddShifted(X15, gcCageBaseReg, p0Reg, 2, false)
		f.ld32(X16, X15, int32(tagOff))
		slows[nSlow] = f.a.Cbnz32(X16)
		nSlow++
		if hasCast {
			f.ld32(X16, X15, 0)
			f.ld32(X17, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+castType*4))
			f.cmpRR(X16, X17, false) // if expected==0 (uncached), header is non-zero so B.NE also falls through!
			slows[nSlow] = f.a.Bcond(condNE)
			nSlow++
		}
		if isConst {
			f.a.MovImm32(X0, retConst)
		} else {
			f.ld32(X0, X15, int32(valOff))
		}
		f.a.Ret()
		slow := f.a.Len()
		for i := 0; i < nSlow; i++ {
			f.patchBranch19(slows[i], slow)
		}
		f.stats.peep("gc-v6-adt-tag0-early-exit")
		return true
	}

	// --- Shape A: `local.get P0; [ref.as_non_null;] struct.get $Base $tagF; [local.tee $t;]
	// (i32.eqz | i32.const 0; i32.eq); if (result i32) { <const or field> } else { ... } end; end`
	{
		r := wasm.NewReader(body)
		op, err := r.Byte()
		if err == nil && op == 0x20 {
			if p0, err := r.U32(); err == nil && p0 < 64 && aliasParam[p0] >= 0 {
				if b, ok := r.Peek(); ok && b == 0xd4 {
					_, _ = r.Byte()
				}
				if op, err := r.Byte(); err == nil && op == 0xfb {
					if sub, err := r.U32(); err == nil && sub == 2 {
						baseType, err1 := r.U32()
						tagField, err2 := r.U32()
						if err1 == nil && err2 == nil {
							tagOff, tagSK, okOff := f.v6StructFieldOffset(baseType, tagField)
							if okOff && tagSK == v6types.StorageI32 && tagOff < 4096 {
								if b, ok := r.Peek(); ok && b == 0x22 { // optional local.tee
									_, _ = r.Byte()
									_, _ = r.U32()
								}
								condOK := false
								if op, err := r.Byte(); err == nil {
									if op == 0x45 { // i32.eqz
										condOK = true
									} else if op == 0x41 {
										if cv, err := r.I32(); err == nil && cv == 0 {
											if eqOp, err := r.Byte(); err == nil && eqOp == 0x46 { // i32.eq
												condOK = true
											}
										}
									}
								}
								if condOK {
									if ifOp, err := r.Byte(); err == nil && ifOp == 0x04 {
										if bt, err := r.Byte(); err == nil && bt == 0x7f { // if (result i32)
											// Parse then-branch: i32.const C; else
											if tOp, err := r.Byte(); err == nil && tOp == 0x41 {
												if cv, err := r.I32(); err == nil {
													if eOp, err := r.Byte(); err == nil && eOp == 0x05 { // else
														// Verify matching `end` of `if` is followed ONLY by function `end`.
														depth := 1
														okTail := true
														for depth > 0 {
															if !skipOne(r, &depth) {
																okTail = false
																break
															}
														}
														if okTail && r.BytesLeft() == 1 {
															if last, err := r.Byte(); err == nil && last == 0x0b {
																return emitTag0(Reg(aliasParam[p0]), tagOff, false, 0, true, cv, 0)
															}
														}
													}
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// --- Shape B: MoonBit ADT `br_table` on `p0.tag` where arm 0 returns a constant or `p0.(Sub).field`.
	// Allow a short entry preamble of param copies / `struct.get p0 tag; local.set $tag` /
	// enclosing `block`/`loop` wrappers, followed by `br_table [0, ...]; end; <arm0>; br $tgt`.
	{
		r := wasm.NewReader(body)
		tagLoaded := false
		tagLocal := uint32(0xFFFFFFFF)
		tagParam := int8(-1)
		tagOff := uint32(0)
		// Stack of open control frames at the point of br_table (0 = outermost func).
		// We track depth; if arm 0 does `br $tgt`, then `exitDepth = openFrames - 1 - tgt`
		// is the frame depth we land at (0 = function exit, or a block whose end is followed only by `end`s!).
		openFrames := 0
		var frameIsLoop [16]bool
		var pendingGet [4]int8 // tiny value stack for `local.get P0; local.get P1; local.set L1; local.set L0`
		pgN := 0

		foundTable := false
		for step := 0; step < 32; step++ {
			b, ok := r.Peek()
			if !ok {
				return false
			}
			switch b {
			case 0x02, 0x03: // block, loop
				if pgN != 0 || openFrames >= len(frameIsLoop) {
					return false
				}
				_, _ = r.Byte()
				if !skipBT(r) {
					return false
				}
				frameIsLoop[openFrames] = (b == 0x03)
				openFrames++
			case 0x20: // local.get L
				_, _ = r.Byte()
				loc, err := r.U32()
				if err != nil {
					return false
				}
				if tagLoaded && loc == tagLocal {
					// Next must be br_table (0x0e).
					nb, ok := r.Peek()
					if !ok || nb != 0x0e {
						return false
					}
					foundTable = true
				} else if loc < 64 && aliasParam[loc] >= 0 && pgN < len(pendingGet) {
					pendingGet[pgN] = aliasParam[loc]
					pgN++
				} else {
					return false
				}
			case 0x21: // local.set L (param copy)
				if pgN == 0 {
					return false
				}
				_, _ = r.Byte()
				loc, err := r.U32()
				if err != nil {
					return false
				}
				pgN--
				if loc < 64 {
					aliasParam[loc] = pendingGet[pgN]
				}
			case 0x22: // local.tee L (alias copy, keeps value on stack)
				if pgN == 0 {
					return false
				}
				_, _ = r.Byte()
				loc, err := r.U32()
				if err != nil {
					return false
				}
				if loc < 64 {
					aliasParam[loc] = pendingGet[pgN-1]
				}
			case 0xd4: // ref.as_non_null
				if pgN == 0 {
					return false
				}
				_, _ = r.Byte()
			case 0xfb: // struct.get $Base $tagF
				if pgN != 1 || tagLoaded {
					return false
				}
				_, _ = r.Byte()
				sub, err := r.U32()
				if err != nil || sub != 2 {
					return false
				}
				baseType, err1 := r.U32()
				tagField, err2 := r.U32()
				if err1 != nil || err2 != nil {
					return false
				}
				off, sk, okOff := f.v6StructFieldOffset(baseType, tagField)
				if !okOff || sk != v6types.StorageI32 || off >= 4096 {
					return false
				}
				tagLoaded = true
				tagParam = pendingGet[0]
				tagOff = off
				pgN = 0
				nb, ok := r.Peek()
				if !ok {
					return false
				}
				if nb == 0x21 { // local.set $tag
					_, _ = r.Byte()
					loc, err := r.U32()
					if err != nil {
						return false
					}
					tagLocal = loc
				} else if nb == 0x0e {
					foundTable = true
				} else {
					return false
				}
			default:
				return false
			}
			if foundTable {
				break
			}
		}
		if !foundTable || !tagLoaded || tagParam < 0 || openFrames < 2 {
			return false
		}
		// Consume `br_table`: verify labels[0] == 0 (arm 0 immediately follows `end`).
		op, err := r.Byte()
		if err != nil || op != 0x0e {
			return false
		}
		nLbl, err := r.U32()
		if err != nil || nLbl == 0 || nLbl > 64 {
			return false
		}
		lbl0, err := r.U32()
		if err != nil || lbl0 != 0 {
			return false
		}
		for k := uint32(1); k <= nLbl; k++ {
			if _, err := r.U32(); err != nil {
				return false
			}
		}
		// Next byte must be `end` (0x0b) closing the innermost block -> start of arm 0!
		if op, err := r.Byte(); err != nil || op != 0x0b {
			return false
		}
		openFrames--

		// Parse arm 0 body:
		//   Option 1: `i32.const C; br $tgt`
		//   Option 2: `local.get $p0alias; [ref.cast $Sub;] [local.tee $tmp;] struct.get $Sub $valF; br $tgt`
		isConst := false
		var retConst int32
		hasCast := false
		var castType uint32
		var valOff uint32

		aOp, err := r.Byte()
		if err != nil {
			return false
		}
		if aOp == 0x41 { // i32.const C
			cv, err := r.I32()
			if err != nil {
				return false
			}
			isConst = true
			retConst = cv
		} else if aOp == 0x20 { // local.get $p0alias
			loc, err := r.U32()
			if err != nil || loc >= 64 || aliasParam[loc] != tagParam {
				return false
			}
			// Optional `ref.cast` (`0xfb 22` or `0xfb 23`) then `struct.get` (`0xfb 2`).
			for {
				op2, err := r.Byte()
				if err != nil {
					return false
				}
				if op2 == 0xd4 { // ref.as_non_null
					continue
				}
				if op2 == 0x22 { // local.tee
					if _, err := r.U32(); err != nil {
						return false
					}
					continue
				}
				if op2 != 0xfb {
					return false
				}
				sub, err := r.U32()
				if err != nil {
					return false
				}
				if (sub == 22 || sub == 23) && !hasCast { // ref.cast / ref.cast_null
					ht, err := r.S33()
					if err != nil || ht < 0 {
						return false
					}
					hasCast = true
					castType = uint32(ht)
					continue
				}
				if sub == 2 { // struct.get $Sub $valF
					tidx, err1 := r.U32()
					fidx, err2 := r.U32()
					if err1 != nil || err2 != nil {
						return false
					}
					off, sk, okOff := f.v6StructFieldOffset(tidx, fidx)
					if !okOff || sk != v6types.StorageI32 || off >= 4096 {
						return false
					}
					valOff = off
					break
				}
				return false
			}
		} else {
			return false
		}

		// Must be followed by `br $tgt` (0x0c) exiting a non-loop block whose end
		// is followed ONLY by `end`s until the function end!
		brOp, err := r.Byte()
		if err != nil || brOp != 0x0c {
			return false
		}
		tgt, err := r.U32()
		if err != nil || int(tgt) >= openFrames {
			return false
		}
		targetFrame := openFrames - 1 - int(tgt)
		if frameIsLoop[targetFrame] {
			return false // branching to a loop header does not return!
		}
		// Scan from current position until `depth` drops to `targetFrame`, then
		// follow any trailing `br <non-loop>` / `end` chain until the function end!
		depth := openFrames
		for {
			for depth > targetFrame {
				if !skipOne(r, &depth) {
					return false
				}
			}
			if targetFrame == 0 {
				if r.BytesLeft() != 1 {
					return false
				}
				last, err := r.Byte()
				if err != nil || last != 0x0b {
					return false
				}
				break
			}
			nb, ok := r.Peek()
			if !ok {
				return false
			}
			if nb == 0x0b { // end closing an outer frame
				_, _ = r.Byte()
				depth--
				targetFrame--
				continue
			}
			if nb == 0x0c { // br <k> exiting to an outer non-loop frame
				_, _ = r.Byte()
				k, err := r.U32()
				if err != nil || int(k) >= depth {
					return false
				}
				nextTarget := depth - 1 - int(k)
				if frameIsLoop[nextTarget] {
					return false
				}
				targetFrame = nextTarget
				continue
			}
			return false
		}
		return emitTag0(Reg(tagParam), tagOff, hasCast, castType, isConst, retConst, valOff)
	}
}

// v6PreserveFreshNurseryAcrossLoop scans a loop body starting at r and returns
// the subset of mask (locals proven to hold a fresh nursery object on entry)
// that remain unmodified and cannot be promoted (no calls, no allocations, no
// safepoints inside the loop).
func (f *fn) v6PreserveFreshNurseryAcrossLoop(r *wasm.Reader, mask uint64) uint64 {
	if mask == 0 {
		return 0
	}
	scan := *r
	depth := 1
	for depth > 0 && mask != 0 {
		b, err := scan.Byte()
		if err != nil {
			return 0
		}
		switch b {
		case 0x00, 0x01, 0x05, 0x0f, 0x1a, 0x1b,
			0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
			0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66,
			0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
			0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a,
			0xd1, 0xd3, 0xd4:
		case 0x02, 0x03, 0x04:
			nb, ok := scan.Peek()
			if !ok {
				return 0
			}
			if nb == 0x63 || nb == 0x64 {
				_, _ = scan.Byte()
				if _, err := scan.S33(); err != nil {
					return 0
				}
			} else if _, err := scan.S33(); err != nil {
				return 0
			}
			depth++
		case 0x0b:
			depth--
		case 0x0c, 0x0d, 0x20, 0x23, 0x24, 0xd2, 0xd5, 0xd6:
			if _, err := scan.U32(); err != nil {
				return 0
			}
		case 0x21, 0x22: // local.set / local.tee
			loc, err := scan.U32()
			if err != nil {
				return 0
			}
			if loc < 64 {
				mask &^= 1 << loc
			}
		case 0x41:
			if _, err := scan.I32(); err != nil {
				return 0
			}
		case 0x42:
			if _, err := scan.I64(); err != nil {
				return 0
			}
		case 0xd0:
			if _, err := scan.S33(); err != nil {
				return 0
			}
		case 0xfb:
			sub, err := scan.U32()
			if err != nil {
				return 0
			}
			switch sub {
			case 2, 3, 4, 5: // struct.get* / struct.set
				if _, err := scan.U32(); err != nil {
					return 0
				}
				if _, err := scan.U32(); err != nil {
					return 0
				}
			case 11, 12, 13, 14, 16: // array.get* / array.set / array.fill
				if _, err := scan.U32(); err != nil {
					return 0
				}
			case 15, 26, 27, 28, 29, 30: // array.len / i31 / extern<->any
			case 20, 21, 22, 23: // ref.test / ref.cast
				if _, err := scan.S33(); err != nil {
					return 0
				}
			default:
				// Any allocation (0,1,6,7,8,9,10,17,18,19) or br_on_cast -> conservative bailout.
				return 0
			}
		default:
			// Calls (0x10..0x15), br_table, memory/table ops, etc. -> conservative bailout.
			return 0
		}
	}
	return mask
}

// tryHoistV6LoopArray scans a call-free, allocation-free loop body for an
// unconditionally accessed, loop-invariant array local. If found and X14/X15
// are free, it hoists the null check, cage decode (+8 payload base in X14),
// and array length load (in X15) above the loop header.
func (f *fn) tryHoistV6LoopArray(r *wasm.Reader) {
	if !f.gcArrayHelpers {
		return
	}
	busy := f.pinned | f.reserved | f.pinnedLocalMask
	if f.localBase != 0 || f.moduleEH || len(f.customInstructions) != 0 {
		return
	}
	// Static counted-loop BCE tracking for rotated `if (idx < bound) { loop { ... idx += 1; br_if 0 (idx < bound) } }`.
	bceCandIdx := -1
	bceCandBound := -1
	if f.v6IfGuardDepth == len(f.ctrl) && f.v6IfGuardIdx >= 0 && f.v6IfGuardIdx < 64 &&
		f.v6IfGuardBound >= 0 && f.v6IfGuardBound < 64 &&
		f.v6NonNegMask&(1<<uint(f.v6IfGuardIdx)) != 0 {
		bceCandIdx = f.v6IfGuardIdx
		bceCandBound = f.v6IfGuardBound
	}
	bceOK := bceCandIdx >= 0
	bceTopExit := false
	bceIncCount := 0
	bceSawBackedge := false
	var bw1, bw2, bw3 uint32
	pushBW := func(op byte, imm uint32) {
		bw1, bw2 = bw2, bw3
		bw3 = (uint32(op) << 24) | (imm & 0x00FFFFFF)
	}

	scan := *r
	depth := 0
	var written [64]bool
	var arrCount [64]uint16
	var arrUncond [64]bool
	var arrInInner [64]bool
	seenBranch := false
	hasNestedLoop := false
	innerOtherArray := false
	hasTracedSet := false
	prevLocalGet := -1
	for scan.HasNext() {
		op, err := scan.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			if _, err := scan.I64(); err != nil {
				return
			}
			if op == 0x03 {
				hasNestedLoop = true
			}
			seenBranch = true
			bceOK = false
			depth++
			pushBW(op, 0)
		case 0x1f: // try_table
			return
		case 0x05: // else
			seenBranch = true
			bceOK = false
			pushBW(op, 0)
		case 0x0b: // end
			if depth == 0 {
				goto doneScan
			}
			depth--
			pushBW(op, 0)
		case 0x0c, 0x0d, 0x0f: // br, br_if, return
			var lbl uint32
			if op != 0x0f {
				var err error
				lbl, err = scan.U32()
				if err != nil {
					return
				}
			}
			if !seenBranch && depth == 0 && op == 0x0d && lbl == 1 && !bceOK &&
				len(f.ctrl) > 0 && f.ctrl[len(f.ctrl)-1].kind == cfBlock {
				// Top-exiting counted loop: block { loop { br_if 1 (idx >= bound); ...; idx += 1; br 0 } }
				cmpOp := byte(bw3 >> 24)
				var cIdx, cBound int = -1, -1
				if (bw1>>24) == 0x20 && (bw2>>24) == 0x20 && (cmpOp == 0x4e || cmpOp == 0x4f) {
					cIdx = int(bw1 & 0x00FFFFFF)
					cBound = int(bw2 & 0x00FFFFFF)
				} else if (bw1>>24) == 0x20 && (bw2>>24) == 0x20 && (cmpOp == 0x4c || cmpOp == 0x4d) {
					cBound = int(bw1 & 0x00FFFFFF)
					cIdx = int(bw2 & 0x00FFFFFF)
				}
				if cIdx >= 0 && cIdx < 64 && cBound >= 0 && cBound < 64 && f.v6NonNegMask&(1<<uint(cIdx)) != 0 {
					bceCandIdx = cIdx
					bceCandBound = cBound
					bceOK = true
					bceTopExit = true
				}
			} else if bceOK {
				if depth == 0 && op == 0x0c && lbl == 0 && bceTopExit && !bceSawBackedge && bceIncCount == 1 {
					bceSawBackedge = true
				} else if depth == 0 && op == 0x0d && lbl == 0 && !bceTopExit && !bceSawBackedge && bceIncCount == 1 &&
					((bw1 == (0x20<<24|uint32(bceCandBound)) && (bw2 == (0x20<<24|uint32(bceCandIdx)) || bw2 == (0x22<<24|uint32(bceCandIdx))) && (bw3>>24) == 0x4a) ||
						((bw1 == (0x20<<24|uint32(bceCandIdx)) || bw1 == (0x22<<24|uint32(bceCandIdx))) && bw2 == (0x20<<24|uint32(bceCandBound)) && (bw3>>24) == 0x48)) {
					bceSawBackedge = true
				} else {
					bceOK = false
				}
			}
			seenBranch = true
			pushBW(op, lbl)
		case 0x10: // direct call: allow cold terminating trap call (`call $panic; unreachable`), or guarded cold call (`depth > 1`, e.g. `if (len == cap) call $Array::push`) since opCall reloads hoisted arrays after BL.
			if _, err := scan.U32(); err != nil {
				return
			}
			if nextOp, ok := scan.Peek(); ok && nextOp == 0x00 {
				// Terminating trap call can never return to the loop, so the hoisted
				// raw pointer cannot be observed across a GC.
				seenBranch = true
				prevLocalGet = -1
				pushBW(op, 0)
			} else if depth > 1 && f.m != nil && f.m.ImportedFuncCount() == 0 {
				seenBranch = true
				prevLocalGet = -1
				pushBW(op, 0)
			} else {
				return
			}
		case 0x11, 0x12, 0x13, 0x14, 0x15: // any other call -> GC could move array
			return
		case 0x20: // local.get
			idx, err := scan.U32()
			if err != nil {
				return
			}
			if idx < 64 && f.v6ArrayRefLocalMask&(1<<idx) != 0 {
				prevLocalGet = int(idx)
			}
			pushBW(op, idx)
		case 0x21, 0x22: // local.set, local.tee
			idx, err := scan.U32()
			if err != nil {
				return
			}
			if int(idx) < len(written) {
				written[idx] = true
			}
			if bceOK && int(idx) == bceCandIdx {
				if depth == 0 && op == 0x21 && bceIncCount == 0 &&
					bw1 == (0x20<<24|idx) && bw2 == (0x41<<24|1) && (bw3>>24) == 0x6a {
					bceIncCount = 1
				} else {
					bceOK = false
				}
			}
			if idx < 64 && f.v6ArrayRefLocalMask&(1<<idx) != 0 {
				prevLocalGet = -1
			}
			pushBW(op, idx)
		case 0x23, 0x24: // global.get, global.set
			if _, err := scan.U32(); err != nil {
				return
			}
			prevLocalGet = -1
			pushBW(op, 0)
		case 0x41:
			v, err := scan.I32()
			if err != nil {
				return
			}
			pushBW(op, uint32(v))
		case 0x42:
			if _, err := scan.I64(); err != nil {
				return
			}
			pushBW(op, 0)
		case 0x43:
			if _, err := scan.Bytes(4); err != nil {
				return
			}
			pushBW(op, 0)
		case 0x44:
			if _, err := scan.Bytes(8); err != nil {
				return
			}
			pushBW(op, 0)
		case 0x0e: // br_table (pure control transfer, no GC)
			cnt, err := scan.U32()
			if err != nil {
				return
			}
			for j := uint32(0); j <= cnt; j++ {
				if _, err := scan.U32(); err != nil {
					return
				}
			}
			seenBranch = true
			bceOK = false
			prevLocalGet = -1
			pushBW(op, 0)
		case 0xd0: // ref.null <heaptype>
			if _, err := scan.S33(); err != nil {
				return
			}
			prevLocalGet = -1
			pushBW(op, 0)
		case 0xd5, 0xd6: // br_on_null / br_on_non_null
			if _, err := scan.U32(); err != nil {
				return
			}
			seenBranch = true
			bceOK = false
			prevLocalGet = -1
			pushBW(op, 0)
		case 0xd4: // ref.as_non_null preserves the reference identity of prevLocalGet
			pushBW(op, 0)
		case 0x00, 0x01, 0x1a, 0x1b, 0xd1, 0xd3: // unreachable, nop, drop, select, ref.is_null, ref.eq
			prevLocalGet = -1
			pushBW(op, 0)
		case 0xfb:
			sub, err := scan.U32()
			if err != nil {
				return
			}
			switch sub {
			case 11, 12, 13, 14: // array.get / get_s / get_u / set
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				if bceIncCount > 0 {
					bceOK = false // array access after idx += 1 could read idx == bound!
				}
				if sub == 14 {
					layout, ok := f.gcTypeLayout(typeIdx, wasm.CompArray)
					if !ok {
						return
					}
					sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
					if !ok || sk == v6types.StorageV128 {
						return
					}
					if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIdx) {
						hasTracedSet = true
					}
				}
				if prevLocalGet >= 0 && prevLocalGet < len(written) {
					arrCount[prevLocalGet]++
					if !seenBranch && depth == 0 {
						arrUncond[prevLocalGet] = true
					}
					if depth > 0 {
						arrInInner[prevLocalGet] = true
						if written[prevLocalGet] {
							innerOtherArray = true
						}
					}
				} else if depth > 0 && sub != 14 {
					innerOtherArray = true
				}
				prevLocalGet = -1
			case 15: // array.len
				prevLocalGet = -1
			case 2, 3, 4: // struct.get / get_s / get_u (direct)
				if _, err := scan.U32(); err != nil {
					return
				}
				if _, err := scan.U32(); err != nil {
					return
				}
				prevLocalGet = -1
			case 5: // struct.set (traced sets use X14 as scratch and reload hoisted arrays on cold SATB stub)
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				fieldIdx, err := scan.U32()
				if err != nil {
					return
				}
				_, sk, ok := f.v6StructFieldOffset(typeIdx, fieldIdx)
				if !ok || sk == v6types.StorageV128 {
					return
				}
				if v6types.IsTracedRef(sk) && !f.v6StructFieldIsI31(typeIdx, fieldIdx) {
					hasTracedSet = true
				}
			case 20, 21, 22, 23: // ref.test / ref.test_null / ref.cast / ref.cast_null (direct inline, no GC)
				ht, err := scan.S33()
				if err != nil {
					return
				}
				if ht >= 0 {
					tidx := uint32(ht)
					depth, isFinal, ok := f.v6TypeSuperDepth(tidx)
					if !ok || tidx > 4095 || (!isFinal && depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth) {
						return
					}
				}
				prevLocalGet = -1
			case 26, 27: // any.convert_extern, extern.convert_any (0-insn no-op)
				prevLocalGet = -1
			case 28, 29, 30: // ref.i31, i31.get_s, i31.get_u (pure register ops, no GC)
			default:
				// Any allocation or bulk GC op may trigger GC -> cannot hoist raw ptr!
				return
			}
			pushBW(op, sub)
		default:
			if op >= 0x45 && op <= 0xc4 {
				// numeric op, no immediates
				pushBW(op, 0)
			} else if op == 0x00 || op == 0x01 || op == 0x1a || op == 0x1b {
				// nop/unreachable/drop/select
				pushBW(op, 0)
			} else {
				return
			}
		}
	}
doneScan:
	// Rank eligible invariant array locals by access count descending (breaking ties
	// by BCE eligibility), picking up to 2 hottest arrays for hoisting.
	nnMask := f.v6NonNullLocalMask | f.v6NullCheckedLocalMask
	candLocal, candLocal2 := -1, -1
	var bestCnt1, bestCnt2 uint16
	var bestBCE1, bestBCE2 bool
	eligibleCount := 0
	for l := 0; l < 64; l++ {
		cnt := arrCount[l]
		if cnt == 0 || written[l] {
			continue
		}
		nonNull := nnMask&(1<<uint(l)) != 0 || f.v6ArrLenLocal[l] != 0
		if !arrUncond[l] && !nonNull {
			continue
		}
		eligibleCount++
		isBCE := bceOK && bceSawBackedge && bceIncCount == 1 && !written[bceCandBound] && f.v6ArrLenLocal[l] == int16(bceCandBound)+1
		if candLocal < 0 || cnt > bestCnt1 || (cnt == bestCnt1 && isBCE && !bestBCE1) {
			candLocal2, bestCnt2, bestBCE2 = candLocal, bestCnt1, bestBCE1
			candLocal, bestCnt1, bestBCE1 = l, cnt, isBCE
		} else if candLocal2 < 0 || cnt > bestCnt2 || (cnt == bestCnt2 && isBCE && !bestBCE2) {
			candLocal2, bestCnt2, bestBCE2 = l, cnt, isBCE
		}
	}
	if candLocal < 0 {
		return
	}
	if hasNestedLoop {
		if innerOtherArray {
			return
		}
		for l := 0; l < 64; l++ {
			if arrInInner[l] && l != candLocal && l != candLocal2 {
				return
			}
		}
	}
	ok2 := candLocal2 >= 0
	// Pick (base1, len1): prefer X14/X13 when there are no traced sets (keeps X15 free
	// for regMerge and struct-base cache). When traced sets are present (or X14/X13 are
	// occupied, e.g. by an enclosing alloc-hoisted loop), pick two free regs outside
	// pfScratchMask (X14/X16/X17), preferring non-X12/X13 so alloc hoisting still fires.
	base1, len1 := regNone, regNone
	if !hasTracedSet && !busy.has(X14) && !busy.has(X13) {
		base1, len1 = X14, X13
	} else {
		for _, r := range [...]Reg{X11, X10, X9, X8, X7, X6, X5, X4, X12, X13} {
			if !busy.has(r) {
				if base1 == regNone {
					base1 = r
				} else {
					len1 = r
					break
				}
			}
		}
	}
	if base1 == regNone || len1 == regNone {
		return
	}
	f.recoverLocal(candLocal)
	if pr, _, ok := f.pinReg(candLocal); ok {
		f.a.MovReg64(base1, pr)
	} else {
		f.ld64(base1, SP, f.localOff(candLocal))
	}
	if candLocal >= 64 || f.v6NonNullLocalMask&(1<<uint(candLocal)) == 0 {
		f.trapIfZero(base1, true, true, trapNullReference)
	}
	f.a.AddShifted(base1, gcCageBaseReg, base1, 2, false)
	f.ld32(len1, base1, v6types.ArrayLengthOffset)
	f.a.AddImm64(base1, base1, v6types.ArrayPayloadOffset)

	f.reserved = f.reserved.add(base1).add(len1)
	busy = busy.add(base1).add(len1)
	f.v6ArrLocal = candLocal
	f.v6ArrBaseReg = base1
	f.v6ArrLenReg = len1
	f.v6ArrLocal2 = -1
	f.v6ArrBaseReg2 = regNone
	f.v6ArrLenReg2 = regNone
	if ok2 {
		base2, len2 := regNone, regNone
		for _, r := range [...]Reg{X12, X11, X10, X9, X8, X7, X6, X5, X4} {
			if !busy.has(r) {
				if base2 == regNone {
					base2 = r
				} else {
					len2 = r
					break
				}
			}
		}
		if base2 != regNone && len2 != regNone {
			f.recoverLocal(candLocal2)
			if pr, _, ok := f.pinReg(candLocal2); ok {
				f.a.MovReg64(base2, pr)
			} else {
				f.ld64(base2, SP, f.localOff(candLocal2))
			}
			if candLocal2 >= 64 || f.v6NonNullLocalMask&(1<<uint(candLocal2)) == 0 {
				f.trapIfZero(base2, true, true, trapNullReference)
			}
			f.a.AddShifted(base2, gcCageBaseReg, base2, 2, false)
			f.ld32(len2, base2, v6types.ArrayLengthOffset)
			f.a.AddImm64(base2, base2, v6types.ArrayPayloadOffset)
			f.reserved = f.reserved.add(base2).add(len2)
			f.v6ArrLocal2 = candLocal2
			f.v6ArrBaseReg2 = base2
			f.v6ArrLenReg2 = len2
		}
	}
	f.v6ArrBCEIdxLocal = -1
	f.v6ArrBCE1 = false
	f.v6ArrBCE2 = false
	if bceOK && bceSawBackedge && bceIncCount == 1 && !written[bceCandBound] {
		bce1 := candLocal < 64 && f.v6ArrLenLocal[candLocal] == int16(bceCandBound)+1
		bce2 := f.v6ArrLocal2 >= 0 && f.v6ArrLocal2 < 64 && f.v6ArrLenLocal[f.v6ArrLocal2] == int16(bceCandBound)+1
		if bce1 || bce2 {
			f.v6ArrBCEIdxLocal = bceCandIdx
			f.v6ArrBCE1 = bce1
			f.v6ArrBCE2 = bce2
			f.stats.peep("gc-v6-loop-array-bce")
		}
	}
	f.v6ArrSavedRegMerge = f.regMerge
	f.v6ArrLoopDepth = len(f.ctrl) + 1
	f.stats.peep("gc-v6-loop-array-hoist")
}

// tryHoistV6LeafArray hoists a heavily accessed (>= 3 uses) unmodified array
// parameter's payload base and length at entry to a loop-free, call-free v6
// function (e.g. ChaCha20 quarter_round), eliminating repeated cage decodes,
// length loads, and duplicate bounds checks via v6ArrCheckedIdx1.
func (f *fn) tryHoistV6LeafArray(body []byte) {
	if len(body) == 0 || f.nParams == 0 {
		return
	}
	busy := f.pinned | f.reserved | f.pinnedLocalMask
	scan := wasm.NewReader(body)
	var written [64]bool
	var arrCount [64]uint16
	var arrUncond [64]bool
	seenBranch := false
	hasTracedSet := false
	prevLocalGet := -1
	depth := 0
	for scan.HasNext() {
		op, err := scan.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x02, 0x04: // block, if
			if _, err := scan.I64(); err != nil {
				return
			}
			seenBranch = true
			depth++
		case 0x03, 0x1f: // loop, try_table
			return
		case 0x05: // else
			seenBranch = true
		case 0x0b: // end
			if depth == 0 {
				goto doneLeafScan
			}
			depth--
		case 0x0c, 0x0d, 0x0f: // br, br_if, return
			if op != 0x0f {
				if _, err := scan.U32(); err != nil {
					return
				}
			}
			seenBranch = true
		case 0x10: // allow cold terminating `call $panic; unreachable` or guarded cold call (`depth > 1`) since opCall flushes/reloads hoisted alloc ptr around BL.
			if _, err := scan.U32(); err != nil {
				return
			}
			if nextOp, ok := scan.Peek(); ok && nextOp == 0x00 {
				seenBranch = true
				prevLocalGet = -1
			} else if depth > 1 && f.m != nil && f.m.ImportedFuncCount() == 0 {
				seenBranch = true
				prevLocalGet = -1
			} else {
				return
			}
		case 0x11, 0x12, 0x13, 0x14, 0x15:
			return
		case 0x20: // local.get
			idx, err := scan.U32()
			if err != nil {
				return
			}
			if int(idx) < f.nParams && idx < 64 && f.v6ArrayRefLocalMask&(1<<idx) != 0 {
				prevLocalGet = int(idx)
			}
		case 0x21, 0x22: // local.set, local.tee
			idx, err := scan.U32()
			if err != nil {
				return
			}
			if int(idx) < len(written) {
				written[idx] = true
			}
			if idx < 64 && f.v6ArrayRefLocalMask&(1<<idx) != 0 {
				prevLocalGet = -1
			}
		case 0x23, 0x24:
			if _, err := scan.U32(); err != nil {
				return
			}
			prevLocalGet = -1
		case 0x41:
			if _, err := scan.I32(); err != nil {
				return
			}
		case 0x42:
			if _, err := scan.I64(); err != nil {
				return
			}
		case 0x43:
			if _, err := scan.Bytes(4); err != nil {
				return
			}
		case 0x44:
			if _, err := scan.Bytes(8); err != nil {
				return
			}
		case 0xd4: // ref.as_non_null
		case 0x00, 0x01, 0x1a, 0x1b, 0xd1, 0xd3:
			prevLocalGet = -1
		case 0xfb:
			sub, err := scan.U32()
			if err != nil {
				return
			}
			switch sub {
			case 11, 12, 13, 14: // array.get* / array.set
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				if sub == 14 {
					layout, ok := f.gcTypeLayout(typeIdx, wasm.CompArray)
					if !ok {
						return
					}
					sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
					if !ok || sk == v6types.StorageV128 {
						return
					}
					if v6types.IsTracedRef(sk) && !f.v6ArrayElemIsI31(typeIdx) {
						hasTracedSet = true
					}
				}
				if prevLocalGet >= 0 && prevLocalGet < len(written) {
					arrCount[prevLocalGet]++
					if !seenBranch && depth == 0 {
						arrUncond[prevLocalGet] = true
					}
				}
				prevLocalGet = -1
			case 15, 26, 27, 28, 29, 30:
				prevLocalGet = -1
			case 2, 3, 4:
				if _, err := scan.U32(); err != nil {
					return
				}
				if _, err := scan.U32(); err != nil {
					return
				}
				prevLocalGet = -1
			case 5:
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				fieldIdx, err := scan.U32()
				if err != nil {
					return
				}
				_, sk, ok := f.v6StructFieldOffset(typeIdx, fieldIdx)
				if !ok || sk == v6types.StorageV128 {
					return
				}
				if v6types.IsTracedRef(sk) && !f.v6StructFieldIsI31(typeIdx, fieldIdx) {
					hasTracedSet = true
				}
			default:
				return
			}
		default:
			if op < 0x45 || op > 0xc4 {
				return
			}
		}
	}
doneLeafScan:
	best := -1
	var bestCnt uint16 = 2 // require >= 3 accesses to amortize hoist
	for l := 0; l < f.nParams && l < 64; l++ {
		if arrCount[l] > bestCnt && !written[l] && (arrUncond[l] || f.v6NonNullLocalMask&(1<<uint(l)) != 0) {
			best = l
			bestCnt = arrCount[l]
		}
	}
	if best < 0 {
		return
	}
	base1, len1 := regNone, regNone
	if !hasTracedSet && !busy.has(X14) && !busy.has(X13) {
		base1, len1 = X14, X13
	} else {
		for _, r := range [...]Reg{X11, X10, X9, X8, X7, X6, X5, X4, X12, X13} {
			if !busy.has(r) {
				if base1 == regNone {
					base1 = r
				} else {
					len1 = r
					break
				}
			}
		}
	}
	if base1 == regNone || len1 == regNone {
		return
	}
	if pr, _, ok := f.pinReg(best); ok {
		f.a.MovReg64(base1, pr)
	} else {
		f.ld64(base1, SP, f.localOff(best))
	}
	if best >= 64 || f.v6NonNullLocalMask&(1<<uint(best)) == 0 {
		f.trapIfZero(base1, true, true, trapNullReference)
	}
	f.a.AddShifted(base1, gcCageBaseReg, base1, 2, false)
	f.ld32(len1, base1, v6types.ArrayLengthOffset)
	f.a.AddImm64(base1, base1, v6types.ArrayPayloadOffset)

	f.reserved = f.reserved.add(base1).add(len1)
	f.v6ArrLocal = best
	f.v6ArrBaseReg = base1
	f.v6ArrLenReg = len1
	f.v6ArrLocal2 = -1
	f.v6ArrBaseReg2 = regNone
	f.v6ArrLenReg2 = regNone
	f.v6ArrBCEIdxLocal = -1
	f.v6ArrBCE1 = false
	f.v6ArrBCE2 = false
	f.v6ArrCheckedIdx1 = 0
	f.v6ArrCheckedIdx2 = 0
	f.v6ArrSavedRegMerge = f.regMerge
	f.v6ArrLoopDepth = 1
	f.stats.peep("gc-v6-leaf-array-hoist")
}

// v6LoopPreservesNonNull returns the subset of entryMask locals that remain
// guaranteed non-null on every loop backedge (either never written in the loop,
// or every backedge to the loop header is guarded by `local.get/tee X; ref.is_null; i32.eqz; br_if`
// or `local.get/tee X; br_on_non_null`).
func (f *fn) v6LoopPreservesNonNull(r *wasm.Reader, entryMask uint64) uint64 {
	scan := *r
	depth := 0
	var written uint64
	backedgeGuard := entryMask
	curNonNull := entryMask
	var savedNonNull [16]uint64
	var elseNonNull [16]uint64
	var w1, w2, w3 uint32
	pushW := func(op byte, imm uint32) {
		w1, w2 = w2, w3
		w3 = (uint32(op) << 24) | (imm & 0x00FFFFFF)
	}
	for steps := 0; steps < 1024 && scan.HasNext(); steps++ {
		op, err := scan.Byte()
		if err != nil {
			return 0
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1F:
			if f.classifier.SkipImmediate(&scan, op) != nil {
				return 0
			}
			if depth < len(savedNonNull) {
				savedNonNull[depth] = curNonNull
				elseNonNull[depth] = curNonNull
				if op == 0x04 {
					// if (ref.is_null X) -> else branch knows X is non-null.
					if (w3>>24) == 0xD1 && ((w2>>24) == 0x20 || (w2>>24) == 0x22) {
						lx := w2 & 0x00FFFFFF
						if lx < 64 {
							elseNonNull[depth] |= 1 << lx
						}
					} else if (w2>>24) == 0xD1 && (w3>>24) == 0x45 && ((w1>>24) == 0x20 || (w1>>24) == 0x22) {
						// if (i32.eqz (ref.is_null X)) -> then branch knows X is non-null.
						lx := w1 & 0x00FFFFFF
						if lx < 64 {
							curNonNull |= 1 << lx
						}
					}
				} else if op == 0x03 {
					// Inner loop may overwrite locals; conservatively clear curNonNull inside inner loop.
					curNonNull = 0
				}
			} else {
				curNonNull = 0
			}
			depth++
			pushW(op, 0)
			continue
		case 0x05: // else
			if depth > 0 && depth-1 < len(elseNonNull) {
				curNonNull = elseNonNull[depth-1]
			} else {
				curNonNull = 0
			}
			pushW(op, 0)
			continue
		case 0x0B:
			if depth == 0 {
				return (entryMask &^ written) | (entryMask & written & backedgeGuard)
			}
			depth--
			if depth < len(savedNonNull) {
				curNonNull &= savedNonNull[depth]
			} else {
				curNonNull = 0
			}
			pushW(op, 0)
			continue
		case 0x20: // local.get
			idx, err := scan.U32()
			if err != nil {
				return 0
			}
			pushW(op, idx)
			continue
		case 0x21, 0x22: // local.set / local.tee
			idx, err := scan.U32()
			if err != nil {
				return 0
			}
			if idx < 64 {
				written |= 1 << idx
				if ((w3>>24) == 0x20 || (w3>>24) == 0x22) && (w3&0x00FFFFFF) < 64 && curNonNull&(1<<(w3&0x00FFFFFF)) != 0 {
					curNonNull |= 1 << idx
				} else {
					curNonNull &^= 1 << idx
				}
			}
			pushW(op, idx)
			continue
		case 0x0C: // br
			lbl, err := scan.U32()
			if err != nil {
				return 0
			}
			if int(lbl) == depth {
				backedgeGuard &= curNonNull
			}
			pushW(op, lbl)
			continue
		case 0x0D: // br_if
			lbl, err := scan.U32()
			if err != nil {
				return 0
			}
			if int(lbl) == depth {
				// Pattern: local.get/tee X; ref.is_null (0xD1); i32.eqz (0x45); br_if depth
				var guarded uint64
				if (w2>>24) == 0xD1 && (w3>>24) == 0x45 && ((w1>>24) == 0x20 || (w1>>24) == 0x22) {
					lx := w1 & 0x00FFFFFF
					if lx < 64 {
						guarded = 1 << lx
					}
				}
				backedgeGuard &= guarded
			}
			pushW(op, lbl)
			continue
		case 0xD6: // br_on_non_null
			lbl, err := scan.U32()
			if err != nil {
				return 0
			}
			if int(lbl) == depth {
				var guarded uint64
				if (w3>>24) == 0x20 || (w3>>24) == 0x22 {
					lx := w3 & 0x00FFFFFF
					if lx < 64 {
						guarded = 1 << lx
					}
				}
				backedgeGuard &= guarded
			}
			pushW(op, lbl)
			continue
		case 0x0E: // br_table -> conservative
			return 0
		case 0xD5: // br_on_null
			lbl, err := scan.U32()
			if err != nil {
				return 0
			}
			if int(lbl) == depth {
				backedgeGuard = 0
			}
			pushW(op, lbl)
			continue
		case 0xFB:
			sub, err := scan.U32()
			if err != nil {
				return 0
			}
			if sub == 24 || sub == 25 { // br_on_cast / br_on_cast_fail
				if _, err := scan.Byte(); err != nil {
					return 0
				}
				lbl, err := scan.U32()
				if err != nil {
					return 0
				}
				if skipRefHeapTypeImmediate(&scan) != nil || skipRefHeapTypeImmediate(&scan) != nil {
					return 0
				}
				if int(lbl) == depth {
					backedgeGuard = 0
				}
				pushW(op, sub)
				continue
			}
			// Rewind sub and let classifier skip standard 0xFB immediate.
			// Simpler: re-parse from op via saved reader not needed; return 0 only on unknown sub.
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16, 18:
				if _, err := scan.U32(); err != nil {
					return 0
				}
			case 2, 3, 4, 5, 8, 9, 10, 17, 19:
				if _, err := scan.U32(); err != nil {
					return 0
				}
				if _, err := scan.U32(); err != nil {
					return 0
				}
			case 15, 26, 27, 28, 29, 30:
			case 20, 21, 22, 23:
				if skipRefHeapTypeImmediate(&scan) != nil {
					return 0
				}
			default:
				return 0
			}
			pushW(op, sub)
			continue
		}
		if f.classifier.SkipImmediate(&scan, op) != nil {
			return 0
		}
		pushW(op, 0)
	}
	return 0
}

// v6LoopHasWasmCall returns true if the loop body starting at r contains any
// Wasm call instruction (call/call_indirect/call_ref/return_call*) or try_table.
// Pure GC ops (0xFB) do not count as Wasm calls because their v6 fast paths
// keep pinned locals in registers.
func (f *fn) v6LoopHasWasmCall(r *wasm.Reader) bool {
	scan := *r
	depth := 0
	for steps := 0; steps < 2048 && scan.HasNext(); steps++ {
		op, err := scan.Byte()
		if err != nil {
			return true
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := scan.I64(); err != nil {
				return true
			}
			depth++
			continue
		case 0x0B:
			if depth == 0 {
				return false
			}
			depth--
			continue
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1F:
			return true
		}
		if f.classifier.SkipImmediate(&scan, op) != nil {
			return true
		}
	}
	return true
}

// tryHoistV6LoopAlloc scans a call-free v6 GC loop body that allocates structs
// from a single nursery kind (pointer-bearing or pointer-free) and exits only
// via fallthrough at loop end. When eligible, it caches MutatorCtx.AllocPtr
// in X12 and MutatorCtx.AllocLimit in X13 across the loop, eliminating the
// 5-cycle memory-carried store-to-load forwarding loop on [X20, #8] per struct.new.
func (f *fn) tryHoistV6LoopAlloc(r *wasm.Reader) {
	if (f.pinnedLocalMask | f.reserved | f.pinned).has(X12) || (f.pinnedLocalMask | f.reserved | f.pinned).has(X13) {
		return
	}
	scan := *r
	depth := 0
	foundAlloc := false
	var allocPtrFree bool
	singleType := true
	var allocTypeIdx uint32
	hasOuterBlock := false
	if len(f.ctrl) > 0 && f.ctrl[len(f.ctrl)-1].kind == cfBlock {
		outer := &f.ctrl[len(f.ctrl)-1]
		fe, se, ee := f.frameEndSites(outer)
		hasOuterBlock = fe == 0 && se == 0 && len(ee) == 0 && len(f.frameColdEdges(outer)) == 0
	}
	exitsToOuterBlock := false
	for steps := 0; steps < 512; steps++ {
		op, err := scan.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x03: // nested loop may trigger allocating loop prefixes that bypass hoisted X12/X13
			return
		case 0x02, 0x04: // block, if
			if _, err := scan.I64(); err != nil {
				return
			}
			depth++
		case 0x05: // else
		case 0x0B: // end
			if depth == 0 {
				goto done
			}
			depth--
		case 0x0C, 0x0D: // br, br_if
			lbl, err := scan.U32()
			if err != nil {
				return
			}
			if int(lbl) == depth+1 && hasOuterBlock {
				exitsToOuterBlock = true
			} else if int(lbl) > depth {
				return // exits outside the loop/enclosing block; decline
			}
		case 0x0E: // br_table
			cnt, err := scan.U32()
			if err != nil {
				return
			}
			for j := uint32(0); j <= cnt; j++ {
				lbl, err := scan.U32()
				if err != nil {
					return
				}
				if int(lbl) == depth+1 && hasOuterBlock {
					exitsToOuterBlock = true
				} else if int(lbl) > depth {
					return
				}
			}
		case 0x0F: // return
			return
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x1F, 0x40, 0xFC, 0xFD, 0xFE:
			return
		case 0xD5, 0xD6: // br_on_null / br_on_non_null
			lbl, err := scan.U32()
			if err != nil {
				return
			}
			if int(lbl) == depth+1 && hasOuterBlock {
				exitsToOuterBlock = true
			} else if int(lbl) > depth {
				return
			}
		case 0xFB:
			sub, err := scan.U32()
			if err != nil {
				return
			}
			switch sub {
			case 0: // struct.new (struct.new_default bypasses hoisted X12/X13 so decline on sub==1)
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				_, pf, ok := f.v6StructLayout(typeIdx)
				if !ok {
					return
				}
				if !foundAlloc {
					foundAlloc = true
					allocPtrFree = pf
					allocTypeIdx = typeIdx
				} else if allocPtrFree == pf && allocTypeIdx != typeIdx {
					singleType = false
				}
			case 1: // struct.new_default
				return
			case 7: // array.new_default
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				if typeIdx > 4095 {
					return
				}
				layout, ok := f.gcTypeLayout(typeIdx, wasm.CompArray)
				if !ok {
					return
				}
				sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
				if !ok || sk == v6types.StorageV128 {
					return
				}
				elemSize := v6types.StorageSize(sk)
				if elemSize != 1 && elemSize != 2 && elemSize != 4 && elemSize != 8 {
					return
				}
				pf := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIdx)
				if !foundAlloc {
					foundAlloc = true
					allocPtrFree = pf
					allocTypeIdx = typeIdx
				} else if allocPtrFree == pf && allocTypeIdx != typeIdx {
					singleType = false
				}
			case 8: // array.new_fixed
				typeIdx, err := scan.U32()
				if err != nil {
					return
				}
				n, err := scan.U32()
				if err != nil {
					return
				}
				if typeIdx > 4095 || n > 16 {
					return
				}
				layout, ok := f.gcTypeLayout(typeIdx, wasm.CompArray)
				if !ok {
					return
				}
				sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
				if !ok || sk == v6types.StorageV128 {
					return
				}
				elemSize := v6types.StorageSize(sk)
				if elemSize != 1 && elemSize != 2 && elemSize != 4 && elemSize != 8 {
					return
				}
				totalSize := (v6types.ArrayPayloadOffset + n*elemSize + 7) &^ 7
				if totalSize > 512 {
					return
				}
				pf := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIdx)
				if !foundAlloc {
					foundAlloc = true
					allocPtrFree = pf
					allocTypeIdx = typeIdx
				} else if allocPtrFree == pf && allocTypeIdx != typeIdx {
					singleType = false
				}
			case 2, 3, 4, 5: // struct.get* / struct.set
				if _, err := scan.U32(); err != nil {
					return
				}
				if _, err := scan.U32(); err != nil {
					return
				}
			case 11, 12, 13, 14, 20, 21, 22, 23: // array.get/set, ref.test/cast
				if _, err := scan.U32(); err != nil {
					return
				}
			case 24, 25: // br_on_cast / br_on_cast_fail
				if _, err := scan.Byte(); err != nil {
					return
				}
				lbl, err := scan.U32()
				if err != nil {
					return
				}
				if _, err := scan.I64(); err != nil {
					return
				}
				if _, err := scan.I64(); err != nil {
					return
				}
				if int(lbl) == depth+1 && hasOuterBlock {
					exitsToOuterBlock = true
				} else if int(lbl) > depth {
					return
				}
			case 15, 26, 27, 28, 29, 30:
			default:
				return
			}
		case 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x3F, 0xD0, 0xD2:
			if _, err := scan.U32(); err != nil {
				return
			}
		case 0x41:
			if _, err := scan.I32(); err != nil {
				return
			}
		case 0x42:
			if _, err := scan.I64(); err != nil {
				return
			}
		case 0x43:
			if _, err := scan.Bytes(4); err != nil {
				return
			}
		case 0x44:
			if _, err := scan.Bytes(8); err != nil {
				return
			}
		case 0x1C: // select t*
			cnt, err := scan.U32()
			if err != nil {
				return
			}
			for j := uint32(0); j < cnt; j++ {
				b, err := scan.Byte()
				if err != nil {
					return
				}
				if b == 0x63 || b == 0x64 {
					if _, err := scan.I64(); err != nil {
						return
					}
				}
			}
		default:
			if op >= 0x28 && op <= 0x3E {
				flags, err := scan.U32()
				if err != nil {
					return
				}
				if flags&0x40 != 0 {
					if _, err := scan.U32(); err != nil {
						return
					}
				}
				if _, err := scan.U32(); err != nil {
					return
				}
			}
		}
	}
	return
done:
	if !foundAlloc {
		return
	}
	releaseDepth := len(f.ctrl) + 1
	if exitsToOuterBlock {
		// Only hoist across an enclosing block when the block ends immediately
		// after the loop (the standard `block { loop { br_if 1 ...; br 0 } }` idiom),
		// so every exit from the loop lands at the enclosing block's opEnd where
		// X12 is flushed back to MutatorCtx.AllocPtr.
		nextOp, ok := scan.Peek()
		if !ok || nextOp != 0x0B {
			return
		}
		releaseDepth = len(f.ctrl)
	}
	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if allocPtrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.ld64(X12, gcMutatorCtxReg, ptrOff)
	f.ld64(X13, gcMutatorCtxReg, ptrOff+8)
	f.reserved = f.reserved.add(X12).add(X13)
	f.v6AllocLoopDepth = releaseDepth
	f.v6AllocLoopPtrFree = allocPtrFree
	f.v6AllocLoopHasHdr = false
	if singleType && allocTypeIdx <= 4095 && !(f.pinnedLocalMask | f.reserved | f.pinned).has(X8) && f.regUser[X8] == nilNodeID {
		f.v6AllocLoopHasHdr = true
		f.v6AllocLoopTypeIdx = allocTypeIdx
		f.emitLoadV6HoistedHeader()
		f.reserved = f.reserved.add(X8)
	}
	f.stats.peep("gc-v6-loop-alloc-hoist")
}

type v6ColdStub struct {
	fallbacks      [6]int
	nFallbacks     int
	stubOff        int
	backBranch     int
	resumePC       int
	recordRoots    bool
	retOff         int
	rootOffsets    []uint32
	floatSiteStart int
	floatSiteEnd   int
}

func (f *fn) finishV6PreFlush(fallback []int) int {
	if len(f.a.B)+len(f.v6ColdBuf) < 512*1024 && len(fallback) <= len(f.v6LastPFFallbacks) {
		copy(f.v6LastPFFallbacks[:], fallback)
		f.v6LastPFFallbackN = len(fallback)
		f.v6LastPFCold = true
		return f.a.Len()
	}
	f.v6LastPFCold = false
	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	return done
}

func (f *fn) recordV6ColdStub(stubOff, backBranch, resumePC int, recordRoots bool, retOff int, rootOffsets []uint32, floatSiteStart, floatSiteEnd int) {
	var copied []uint32
	if recordRoots && len(rootOffsets) > 0 {
		copied = append([]uint32(nil), rootOffsets...)
	}
	f.v6ColdStubs = append(f.v6ColdStubs, v6ColdStub{
		fallbacks:      f.v6LastPFFallbacks,
		nFallbacks:     f.v6LastPFFallbackN,
		stubOff:        stubOff,
		backBranch:     backBranch,
		resumePC:       resumePC,
		recordRoots:    recordRoots,
		retOff:         retOff,
		rootOffsets:    copied,
		floatSiteStart: floatSiteStart,
		floatSiteEnd:   floatSiteEnd,
	})
}

func (f *fn) emitV6ColdStubs() {
	if len(f.v6ColdStubs) == 0 {
		return
	}
	coldBase := f.a.Len()
	f.a.B = append(f.a.B, f.v6ColdBuf...)
	fpSites := f.scratchState().floatPoolSites
	for i := range f.v6ColdStubs {
		st := &f.v6ColdStubs[i]
		target := coldBase + st.stubOff
		for j := 0; j < st.nFallbacks; j++ {
			f.patchBranch19(st.fallbacks[j], target)
		}
		f.patchBranch26(coldBase+st.backBranch, st.resumePC)
		for k := st.floatSiteStart; k < st.floatSiteEnd && k < len(fpSites); k++ {
			fpSites[k].off += uint32(coldBase)
		}
		if st.recordRoots && st.retOff >= 0 && f.gcFrameRoots != nil {
			f.gcFrameRoots.RecordCallsite(uint32(coldBase+st.retOff), 0, st.rootOffsets)
		}
	}
	f.v6ColdBuf = f.v6ColdBuf[:0]
	f.v6ColdStubs = f.v6ColdStubs[:0]
}

func (f *fn) emitLoadV6HoistedHeader() {
	typeIndex := f.v6AllocLoopTypeIdx
	if typeIndex < v6gc.CtxInlineHeaderCount {
		f.ld32(X8, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
		okHdr := f.a.Cbnz32(X8)
		f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld32(X8, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		f.patchBranch19(okHdr, f.a.Len())
	} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld32(X8, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld64(X16, X16, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X8, X16, int32(typeIndex*4))
	}
}

func (f *fn) flushV6HoistedAllocPtr() {
	if f.v6AllocLoopDepth == 0 {
		return
	}
	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if f.v6AllocLoopPtrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.st64(gcMutatorCtxReg, ptrOff, X12)
}

func (f *fn) reloadV6HoistedAllocPtr() {
	if f.v6AllocLoopDepth == 0 {
		return
	}
	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if f.v6AllocLoopPtrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.ld64(X12, gcMutatorCtxReg, ptrOff)
	f.ld64(X13, gcMutatorCtxReg, ptrOff+8)
	if f.v6AllocLoopHasHdr {
		f.emitLoadV6HoistedHeader()
	}
}

func (f *fn) reloadV6HoistedArrays() {
	if f.v6ArrLoopDepth == 0 {
		return
	}
	reloadOne := func(lidx int, baseReg, lenReg Reg) {
		if lidx < 0 || baseReg == regNone || lenReg == regNone {
			return
		}
		if pr, _, ok := f.pinReg(lidx); ok && (f.locals[lidx].state == lsReg || f.locals[lidx].state == lsStackReg) {
			f.a.AddShifted(baseReg, gcCageBaseReg, pr, 2, false)
		} else {
			f.ld32(baseReg, SP, f.localOff(lidx))
			f.a.AddShifted(baseReg, gcCageBaseReg, baseReg, 2, false)
		}
		f.ld32(lenReg, baseReg, v6types.ArrayLengthOffset)
		f.a.AddImm64(baseReg, baseReg, v6types.ArrayPayloadOffset)
	}
	reloadOne(f.v6ArrLocal, f.v6ArrBaseReg, f.v6ArrLenReg)
	reloadOne(f.v6ArrLocal2, f.v6ArrBaseReg2, f.v6ArrLenReg2)
}

// v6ArrayAllocShortcut emits the v6 inline bump-pointer nursery allocator for
// array.new_default and array.new (uniform fill) up to 4 KiB total object size.
func (f *fn) v6ArrayAllocShortcut(helper, typeIndex uint32, argSlot int) int {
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
	var shift uint8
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

	var fbBuf [4]int
	fallback := fbBuf[:0]

	fallback = append(fallback, f.a.Cbz64(gcMutatorCtxReg))

	// Load 32-bit length into X12 (zero-extended to 64-bit).
	lenSlot := argSlot
	if helper == gcArrayAllocUniform {
		lenSlot = argSlot + 1
	}
	f.ld32(X12, SP, f.spillOff(lenSlot))
	f.a.MovImm64(X17, maxLen)
	f.cmpRR(X12, X17, true)
	fallback = append(fallback, f.a.Bcond(condA))

	// Compute totalBytes = Align8(8 + length * elemSize) into X13.
	if shift > 0 {
		f.a.LslImm(X13, X12, shift, false)
	} else {
		f.a.MovReg64(X13, X12)
	}
	f.a.AddImm64(X13, X13, v6types.ArrayPayloadOffset+7)
	f.a.LsrImm(X13, X13, 3, false)
	f.a.LslImm(X13, X13, 3, false)

	// Bump-pointer check against AllocPtr / NoPtrAllocPtr.
	// Note: Limit == 0 when nursery is empty OR Poll != 0 (runHandshake zeroes limits),
	// so X10+X13 > X16 catches empty nursery, overflow, AND safepoint polls in 1 branch!
	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.ld64(X10, gcMutatorCtxReg, ptrOff)
	f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
	f.a.Add64(X17, X10, X13)
	f.cmpRR(X17, X16, true)
	fallback = append(fallback, f.a.Bcond(condA))

	// Load 4-byte HeaderWord (1 load from inline cache for typeIndex < 16).
	f.ld64(X11, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.ld32(X14, X11, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.ld64(X11, X11, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X14, X11, int32(typeIndex*4))
	}

	// Commit bump cursor.
	f.st64(gcMutatorCtxReg, ptrOff, X17)

	// Write 4-byte HeaderWord at offset 0 and 4-byte length at offset 4.
	f.st32(X10, 0, X14)
	f.st32(X10, v6types.ArrayLengthOffset, X12)

	// Fill payload starting at X11 = X10 + 8.
	f.a.AddImm64(X11, X10, v6types.ArrayPayloadOffset)
	if helper == gcArrayAllocDefault {
		// Unrolled 32-byte STP zero loop + 8-byte tail while X11 < X17.
		f.a.AddImm64(X13, X11, 32)
		f.cmpRR(X13, X17, true)
		skip32 := f.a.Bcond(condA)
		loop32 := f.a.Len()
		f.a.StpOffset(ZR, ZR, X11, 0)
		f.a.StpOffset(ZR, ZR, X11, 16)
		f.a.AddImm64(X11, X11, 32)
		f.a.AddImm64(X13, X11, 32)
		f.cmpRR(X13, X17, true)
		f.patchBranch19(f.a.Bcond(condBE), loop32)
		f.patchBranch19(skip32, f.a.Len())

		f.cmpRR(X11, X17, true)
		skipZero := f.a.Bcond(condAE)
		loopHead := f.a.Len()
		f.st64(X11, 0, ZR)
		f.a.AddImm64(X11, X11, 8)
		f.cmpRR(X11, X17, true)
		f.patchBranch19(f.a.Bcond(condB), loopHead)
		f.patchBranch19(skipZero, f.a.Len())
	} else {
		// Uniform fill: store initVal (in X14) length (X12) times.
		skipFill := f.a.Cbz64(X12)
		if elemSize == 8 {
			f.ld64(X14, SP, f.spillOff(argSlot))
		} else {
			f.ld32(X14, SP, f.spillOff(argSlot))
		}
		loopHead := f.a.Len()
		switch elemSize {
		case 1:
			f.a.Strb(X14, X11, 0)
		case 2:
			f.a.Strh(X14, X11, 0)
		case 4:
			f.st32(X11, 0, X14)
		case 8:
			f.st64(X11, 0, X14)
		}
		f.a.AddImm64(X11, X11, elemSize)
		f.a.SubImm64(X12, X12, 1)
		f.patchBranch19(f.a.Cbnz64(X12), loopHead)
		f.patchBranch19(skipFill, f.a.Len())
	}

	// Encode WasmRef = (X10 - CAGE_BASE) >> 2 directly into X0.
	f.a.Sub64(X0, X10, gcCageBaseReg)
	f.a.LsrImm(X0, X0, 2, false)

	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-array-alloc-native")
	return done
}

// v6ArrayAllocDefaultPreFlushShortcut emits a zero-flush inline nursery
// bump-pointer allocator for array.new_default using only pfScratchMask
// registers (X14, X16, X17) and dstReg.
func (f *fn) v6ArrayAllocDefaultPreFlushShortcut(typeIndex uint32, lenArg v6StructPreFlushArg, dstReg Reg) int {
	f.v6StructBase2Local = 0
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
	var shift uint8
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
	if lenArg.kind == 1 && (lenArg.reg == X14 || lenArg.reg == X16 || lenArg.reg == X17) {
		return -1
	}
	ptrFree := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIndex)
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / elemSize)

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}

	hoisted := f.v6AllocLoopDepth != 0 && f.v6AllocLoopPtrFree == ptrFree
	constSmall := lenArg.kind == 0 && uint64(uint32(lenArg.constVal)) <= maxLen
	if constSmall {
		cLen := uint32(lenArg.constVal)
		totalBytes := (v6types.ArrayPayloadOffset + cLen*elemSize + 7) &^ 7
		objReg := X14
		hdrReg := X16
		if hoisted {
			objReg = X12
			if totalBytes <= 4095 {
				f.a.AddImm64(X17, X12, totalBytes)
			} else {
				f.a.MovImm64(X17, uint64(totalBytes))
				f.a.Add64(X17, X12, X17)
			}
			f.cmpRR(X17, X13, true)
			cold(f.a.Bcond(condA))
			if f.v6AllocLoopHasHdr && f.v6AllocLoopTypeIdx == typeIndex {
				hdrReg = X8
			} else if typeIndex < v6gc.CtxInlineHeaderCount {
				f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
				cold(f.a.Cbz32(X16))
			} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
				f.ld32(X16, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
				f.ld64(X16, X16, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.ld32(X16, X16, int32(typeIndex*4))
			}
		} else {
			f.ld64(X14, gcMutatorCtxReg, ptrOff)
			f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
			if totalBytes <= 4095 {
				f.a.AddImm64(X17, X14, totalBytes)
			} else {
				f.a.MovImm64(X17, uint64(totalBytes))
				f.a.Add64(X17, X14, X17)
			}
			f.cmpRR(X17, X16, true)
			cold(f.a.Bcond(condA))

			// Load 4-byte HeaderWord into X16.
			if typeIndex < v6gc.CtxInlineHeaderCount {
				f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
				cold(f.a.Cbz32(X16))
			} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
				f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
				f.ld32(X16, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
			} else {
				f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
				f.ld64(X16, X16, gc.NativeInstanceViewV6TypeHeadersOffset)
				f.ld32(X16, X16, int32(typeIndex*4))
			}
			// Commit bump cursor.
			f.st64(gcMutatorCtxReg, ptrOff, X17)
		}

		// Write HeaderWord + Length in one STP.
		if cLen == 0 {
			f.a.StpOffset32(hdrReg, ZR, objReg, 0)
		} else {
			f.a.MovImm32(dstReg, int32(cLen))
			f.a.StpOffset32(hdrReg, dstReg, objReg, 0)
		}

		// Encode WasmRef = (objReg - CAGE_BASE) >> 2 into dstReg.
		f.a.Sub64(dstReg, objReg, gcCageBaseReg)
		f.a.LsrImm(dstReg, dstReg, 2, false)

		payloadBytes := totalBytes - v6types.ArrayPayloadOffset
		if payloadBytes <= 64 {
			off := int32(v6types.ArrayPayloadOffset)
			for rem := payloadBytes; rem >= 16; rem -= 16 {
				f.a.StpOffset(ZR, ZR, objReg, off)
				off += 16
			}
			if payloadBytes&8 != 0 {
				f.st64(objReg, off, ZR)
			}
			if hoisted {
				f.a.MovReg64(X12, X17)
			}
		} else {
			f.a.AddImm64(X14, objReg, v6types.ArrayPayloadOffset)
			if hoisted {
				f.a.MovReg64(X12, X17)
			}
			f.a.SubImm64(X16, X17, 64)
			f.cmpRR(X14, X16, true)
			skip64 := f.a.Bcond(condA)
			loop64 := f.a.Len()
			f.a.StpOffset(ZR, ZR, X14, 0)
			f.a.StpOffset(ZR, ZR, X14, 16)
			f.a.StpOffset(ZR, ZR, X14, 32)
			f.a.StpOffset(ZR, ZR, X14, 48)
			f.a.AddImm64(X14, X14, 64)
			f.cmpRR(X14, X16, true)
			f.patchBranch19(f.a.Bcond(condBE), loop64)
			f.patchBranch19(skip64, f.a.Len())

			f.a.SubImm64(X16, X17, 16)
			f.cmpRR(X14, X16, true)
			skip16 := f.a.Bcond(condA)
			loop16 := f.a.Len()
			f.a.StpOffset(ZR, ZR, X14, 0)
			f.a.AddImm64(X14, X14, 16)
			f.cmpRR(X14, X16, true)
			f.patchBranch19(f.a.Bcond(condBE), loop16)
			f.patchBranch19(skip16, f.a.Len())

			f.cmpRR(X14, X17, true)
			skip8 := f.a.Bcond(condAE)
			f.st64(X14, 0, ZR)
			f.patchBranch19(skip8, f.a.Len())
		}
		done := f.finishV6PreFlush(fallback)
		f.stats.peep("gc-v6-array-alloc-default-const-preflush")
		return done
	}

	// Load 32-bit length (zero-extended) into dstReg (free until WasmRef encode).
	switch lenArg.kind {
	case 0:
		f.a.MovImm32(dstReg, int32(lenArg.constVal))
	case 1:
		f.a.MovReg32(dstReg, lenArg.reg)
	case 2:
		f.ld32(dstReg, SP, f.spillOff(lenArg.slot))
	case 3:
		f.ld32(dstReg, SP, f.localOff(lenArg.slot))
	case 4:
		f.ld64(dstReg, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(dstReg, dstReg, int32(lenArg.slot*8))
		f.ld32(dstReg, dstReg, 0)
	default:
		return -1
	}
	f.a.MovImm64(X17, maxLen)
	f.cmpRR(dstReg, X17, true)
	cold(f.a.Bcond(condA))

	// totalBytes = Align8(8 + len * elemSize) in X17.
	if shift > 0 {
		f.a.LslImm(X17, dstReg, shift, false)
	} else {
		f.a.MovReg64(X17, dstReg)
	}
	f.a.AddImm64(X17, X17, v6types.ArrayPayloadOffset+7)
	f.a.LsrImm(X17, X17, 3, false)
	f.a.LslImm(X17, X17, 3, false)

	objReg := X14
	hdrReg := X16
	if hoisted {
		objReg = X12
		f.a.Add64(X17, X12, X17)
		f.cmpRR(X17, X13, true)
		cold(f.a.Bcond(condA))
		if f.v6AllocLoopHasHdr && f.v6AllocLoopTypeIdx == typeIndex {
			hdrReg = X8
		} else if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			cold(f.a.Cbz32(X16))
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X16, X16, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X16, int32(typeIndex*4))
		}
	} else {
		// Bump-pointer check: X14 = AllocPtr, X16 = AllocLimit, X17 = newPtr.
		f.ld64(X14, gcMutatorCtxReg, ptrOff)
		f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
		f.a.Add64(X17, X14, X17)
		f.cmpRR(X17, X16, true)
		cold(f.a.Bcond(condA))

		// Load 4-byte HeaderWord into X16.
		if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			cold(f.a.Cbz32(X16))
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X16, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(X16, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X16, X16, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X16, int32(typeIndex*4))
		}

		// Commit bump cursor.
		f.st64(gcMutatorCtxReg, ptrOff, X17)
	}
	f.a.StpOffset32(hdrReg, dstReg, objReg, 0)

	// Encode WasmRef = (objReg - CAGE_BASE) >> 2 into dstReg before zeroing payload.
	f.a.Sub64(dstReg, objReg, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false)

	// Zero payload starting at objReg + 8 up to X17 (64B unrolled STP + 16B loop + 8B tail).
	f.a.AddImm64(X14, objReg, v6types.ArrayPayloadOffset)
	if hoisted {
		f.a.MovReg64(X12, X17)
	}
	f.a.SubImm64(X16, X17, 64)
	f.cmpRR(X14, X16, true)
	skip64 := f.a.Bcond(condA)
	loop64 := f.a.Len()
	f.a.StpOffset(ZR, ZR, X14, 0)
	f.a.StpOffset(ZR, ZR, X14, 16)
	f.a.StpOffset(ZR, ZR, X14, 32)
	f.a.StpOffset(ZR, ZR, X14, 48)
	f.a.AddImm64(X14, X14, 64)
	f.cmpRR(X14, X16, true)
	f.patchBranch19(f.a.Bcond(condBE), loop64)
	f.patchBranch19(skip64, f.a.Len())

	f.a.SubImm64(X16, X17, 16)
	f.cmpRR(X14, X16, true)
	skip16 := f.a.Bcond(condA)
	loop16 := f.a.Len()
	f.a.StpOffset(ZR, ZR, X14, 0)
	f.a.AddImm64(X14, X14, 16)
	f.cmpRR(X14, X16, true)
	f.patchBranch19(f.a.Bcond(condBE), loop16)
	f.patchBranch19(skip16, f.a.Len())

	f.cmpRR(X14, X17, true)
	skip8 := f.a.Bcond(condAE)
	f.st64(X14, 0, ZR)
	f.patchBranch19(skip8, f.a.Len())

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-alloc-default-preflush")
	return done
}

// v6ArrayAllocUniformPreFlushShortcut emits a zero-flush inline nursery
// bump-pointer allocator for array.new using only pfScratchMask registers
// (X12, X13, X14, X16, X17) and dstReg (integer/ref 1/2/4/8B elements).
func (f *fn) v6ArrayAllocUniformPreFlushShortcut(typeIndex uint32, initArg, lenArg v6StructPreFlushArg, dstReg Reg) int {
	if typeIndex > 4095 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || sk == v6types.StorageF32 || sk == v6types.StorageF64 {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift uint8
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
	isPFScratch := func(r Reg) bool {
		return r == X12 || r == X13 || r == X14 || r == X16 || r == X17
	}
	if (lenArg.kind == 1 && isPFScratch(lenArg.reg)) || (initArg.kind == 1 && isPFScratch(initArg.reg)) {
		return -1
	}
	ptrFree := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIndex)
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / elemSize)

	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}

	constSmall := lenArg.kind == 0 && uint64(uint32(lenArg.constVal)) <= maxLen
	var constPayloadBytes uint32
	if constSmall {
		cLen := uint32(lenArg.constVal)
		totalBytes := (v6types.ArrayPayloadOffset + cLen*elemSize + 7) &^ 7
		constPayloadBytes = totalBytes - v6types.ArrayPayloadOffset
		f.ld64(X14, gcMutatorCtxReg, ptrOff)
		f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
		if totalBytes <= 4095 {
			f.a.AddImm64(X17, X14, totalBytes)
		} else {
			f.a.MovImm64(X17, uint64(totalBytes))
			f.a.Add64(X17, X14, X17)
		}
		f.cmpRR(X17, X16, true)
		cold(f.a.Bcond(condA))

		// Load 4-byte HeaderWord into X16.
		if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			cold(f.a.Cbz32(X16))
		} else {
			f.ld64(X13, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X13, X13, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X13, int32(typeIndex*4))
		}

		// Commit bump cursor & write HeaderWord + Length.
		f.st64(gcMutatorCtxReg, ptrOff, X17)
		if cLen == 0 {
			f.a.StpOffset32(X16, ZR, X14, 0)
		} else {
			f.a.MovImm32(X12, int32(cLen))
			f.a.StpOffset32(X16, X12, X14, 0)
		}
	} else {
		// Load 32-bit length into X12.
		switch lenArg.kind {
		case 0:
			f.a.MovImm32(X12, int32(lenArg.constVal))
		case 1:
			f.a.MovReg32(X12, lenArg.reg)
		case 2:
			f.ld32(X12, SP, f.spillOff(lenArg.slot))
		case 3:
			f.ld32(X12, SP, f.localOff(lenArg.slot))
		case 4:
			f.ld64(X12, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(X12, X12, int32(lenArg.slot*8))
			f.ld32(X12, X12, 0)
		default:
			return -1
		}
		f.a.MovImm64(X17, maxLen)
		f.cmpRR(X12, X17, true)
		cold(f.a.Bcond(condA))

		// totalBytes = Align8(8 + len * elemSize) in X13.
		if shift > 0 {
			f.a.LslImm(X13, X12, shift, false)
		} else {
			f.a.MovReg64(X13, X12)
		}
		f.a.AddImm64(X13, X13, v6types.ArrayPayloadOffset+7)
		f.a.LsrImm(X13, X13, 3, false)
		f.a.LslImm(X13, X13, 3, false)

		f.ld64(X14, gcMutatorCtxReg, ptrOff)
		f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
		f.a.Add64(X17, X14, X13)
		f.cmpRR(X17, X16, true)
		cold(f.a.Bcond(condA))

		// Load 4-byte HeaderWord into X16.
		if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			cold(f.a.Cbz32(X16))
		} else {
			f.ld64(X13, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X13, X13, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X13, int32(typeIndex*4))
		}

		// Commit bump cursor & write HeaderWord + Length.
		f.st64(gcMutatorCtxReg, ptrOff, X17)
		f.a.StpOffset32(X16, X12, X14, 0)
	}

	// Load initVal into X16 BEFORE overwriting dstReg (in case initArg.reg == dstReg),
	// splatted to all 64 bits so payload fill runs 64 bytes/iter via 4x STP.
	if initArg.kind == 0 {
		v := initArg.constVal
		switch elemSize {
		case 1:
			v = (v & 0xFF) * 0x0101010101010101
		case 2:
			v = (v & 0xFFFF) * 0x0001000100010001
		case 4:
			v = (v & 0xFFFFFFFF) | ((v & 0xFFFFFFFF) << 32)
		}
		f.a.MovImm64(X16, v)
	} else {
		switch initArg.kind {
		case 1:
			if elemSize == 8 {
				f.a.MovReg64(X16, initArg.reg)
			} else {
				f.a.MovReg32(X16, initArg.reg)
			}
		case 2:
			if elemSize == 8 {
				f.ld64(X16, SP, f.spillOff(initArg.slot))
			} else {
				f.ld32(X16, SP, f.spillOff(initArg.slot))
			}
		case 3:
			if elemSize == 8 {
				f.ld64(X16, SP, f.localOff(initArg.slot))
			} else {
				f.ld32(X16, SP, f.localOff(initArg.slot))
			}
		case 4:
			f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(X16, X16, int32(initArg.slot*8))
			if elemSize == 8 {
				f.ld64(X16, X16, 0)
			} else {
				f.ld32(X16, X16, 0)
			}
		default:
			return -1
		}
		switch elemSize {
		case 1:
			f.a.LslImm(X16, X16, 56, false)
			f.a.LsrImm(X16, X16, 56, false)
			f.a.AddShifted(X16, X16, X16, 8, false)
			f.a.AddShifted(X16, X16, X16, 16, false)
			f.a.AddShifted(X16, X16, X16, 32, false)
		case 2:
			f.a.LslImm(X16, X16, 48, false)
			f.a.LsrImm(X16, X16, 48, false)
			f.a.AddShifted(X16, X16, X16, 16, false)
			f.a.AddShifted(X16, X16, X16, 32, false)
		case 4:
			f.a.AddShifted(X16, X16, X16, 32, false)
		}
	}

	// Encode WasmRef = (X14 - CAGE_BASE) >> 2 into dstReg.
	f.a.Sub64(dstReg, X14, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false)

	// Fill payload [X14 + 8, X17) with splatted X16.
	if constSmall && constPayloadBytes <= 64 {
		off := int32(v6types.ArrayPayloadOffset)
		for rem := constPayloadBytes; rem >= 16; rem -= 16 {
			f.a.StpOffset(X16, X16, X14, off)
			off += 16
		}
		if constPayloadBytes&8 != 0 {
			f.st64(X14, off, X16)
		}
		done := f.finishV6PreFlush(fallback)
		f.stats.peep("gc-v6-array-alloc-uniform-const-preflush")
		return done
	}
	f.a.AddImm64(X14, X14, v6types.ArrayPayloadOffset)
	f.a.SubImm64(X13, X17, 64)
	f.cmpRR(X14, X13, true)
	skip64 := f.a.Bcond(condA)
	loop64 := f.a.Len()
	f.a.StpOffset(X16, X16, X14, 0)
	f.a.StpOffset(X16, X16, X14, 16)
	f.a.StpOffset(X16, X16, X14, 32)
	f.a.StpOffset(X16, X16, X14, 48)
	f.a.AddImm64(X14, X14, 64)
	f.cmpRR(X14, X13, true)
	f.patchBranch19(f.a.Bcond(condBE), loop64)
	f.patchBranch19(skip64, f.a.Len())

	f.a.SubImm64(X13, X17, 16)
	f.cmpRR(X14, X13, true)
	skip16 := f.a.Bcond(condA)
	loop16 := f.a.Len()
	f.a.StpOffset(X16, X16, X14, 0)
	f.a.AddImm64(X14, X14, 16)
	f.cmpRR(X14, X13, true)
	f.patchBranch19(f.a.Bcond(condBE), loop16)
	f.patchBranch19(skip16, f.a.Len())

	f.cmpRR(X14, X17, true)
	skip8 := f.a.Bcond(condAE)
	f.st64(X14, 0, X16)
	f.patchBranch19(skip8, f.a.Len())

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-alloc-uniform-preflush")
	return done
}

// v6ArrayAllocFixedPreFlushShortcut emits a zero-flush inline nursery
// bump-pointer allocator for array.new_fixed (0..16 scalar/ref/fp elements)
// using only {X14, X16, X17} and dstReg.
func (f *fn) v6ArrayAllocFixedPreFlushShortcut(typeIndex uint32, args []v6StructPreFlushArg, dstReg Reg) int {
	if typeIndex > 4095 || len(args) > 16 {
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
	if elemSize != 1 && elemSize != 2 && elemSize != 4 && elemSize != 8 {
		return -1
	}
	for i := range args {
		if args[i].kind == 1 && (args[i].reg == X14 || args[i].reg == X16 || args[i].reg == X17) {
			return -1
		}
	}
	n := uint32(len(args))
	totalSize := (v6types.ArrayPayloadOffset + n*elemSize + 7) &^ 7
	if totalSize > 512 {
		return -1
	}
	ptrFree := !v6types.IsTracedRef(sk) || f.v6ArrayElemIsI31(typeIndex)
	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}

	var fbBuf [4]int
	fallback := fbBuf[:0]
	hoisted := f.v6AllocLoopDepth != 0 && f.v6AllocLoopPtrFree == ptrFree
	objReg := X14
	hdrReg := X16
	if hoisted {
		objReg = X12
		f.a.AddImm64(X17, X12, totalSize)
		f.cmpRR(X17, X13, true)
		fallback = append(fallback, f.a.Bcond(condA))
		if f.v6AllocLoopHasHdr && f.v6AllocLoopTypeIdx == typeIndex {
			hdrReg = X8
		} else if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			fallback = append(fallback, f.a.Cbz32(X16))
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld64(X14, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X14, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(X14, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X14, X14, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X14, int32(typeIndex*4))
		}
	} else {
		fallback = append(fallback, f.a.Cbz64(gcMutatorCtxReg))
		f.ld64(X14, gcMutatorCtxReg, ptrOff)
		f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
		f.a.AddImm64(X17, X14, totalSize)
		f.cmpRR(X17, X16, true)
		fallback = append(fallback, f.a.Bcond(condA))

		if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			fallback = append(fallback, f.a.Cbz32(X16))
			f.st64(gcMutatorCtxReg, ptrOff, X17)
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.st64(gcMutatorCtxReg, ptrOff, X17)
			f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X17, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.st64(gcMutatorCtxReg, ptrOff, X17)
			f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X17, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X17, int32(typeIndex*4))
		}
	}
	// Write HeaderWord (offset 0) and Length (offset 4).
	if n == 0 {
		f.a.StpOffset32(hdrReg, ZR, objReg, 0)
	} else {
		f.a.MovImm32(X17, int32(n))
		f.a.StpOffset32(hdrReg, X17, objReg, 0)
	}
	// Zero trailing alignment pad if payload isn't 8B-aligned (keeps unused tail clean).
	rawEnd := v6types.ArrayPayloadOffset + n*elemSize
	if rawEnd < totalSize {
		f.st64(objReg, int32(totalSize-8), ZR)
	}
	for i, a := range args {
		eOff := int32(v6types.ArrayPayloadOffset + uint32(i)*elemSize)
		if a.kind == 5 { // float register
			f.a.FStoreDisp(objReg, eOff, a.reg, elemSize == 8)
			continue
		}
		srcReg := X16
		switch a.kind {
		case 0:
			if a.constVal == 0 {
				srcReg = ZR
			} else if elemSize <= 4 {
				f.a.MovImm32(X16, int32(a.constVal))
			} else {
				f.a.MovImm64(X16, a.constVal)
			}
		case 1:
			srcReg = a.reg
		case 2:
			if elemSize == 8 {
				f.ld64(X16, SP, f.spillOff(a.slot))
			} else {
				f.ld32(X16, SP, f.spillOff(a.slot))
			}
		case 3:
			if elemSize == 8 {
				f.ld64(X16, SP, f.localOff(a.slot))
			} else {
				f.ld32(X16, SP, f.localOff(a.slot))
			}
		case 4:
			f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(X16, X16, int32(a.slot*8))
			if elemSize == 8 {
				f.ld64(X16, X16, 0)
			} else {
				f.ld32(X16, X16, 0)
			}
		}
		switch elemSize {
		case 1:
			f.a.Strb(srcReg, objReg, uint32(eOff))
		case 2:
			f.a.Strh(srcReg, objReg, uint32(eOff))
		case 4:
			f.st32(objReg, eOff, srcReg)
		case 8:
			f.st64(objReg, eOff, srcReg)
		}
	}
	f.a.Sub64(dstReg, objReg, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false)
	if hoisted {
		f.a.AddImm64(X12, X12, totalSize)
	}
	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-alloc-fixed-preflush")
	return done
}

func (f *fn) loadV6PFArg32(dst Reg, a v6StructPreFlushArg) bool {
	switch a.kind {
	case 0:
		f.a.MovImm32(dst, int32(a.constVal))
	case 1:
		f.a.MovReg32(dst, a.reg)
	case 2:
		f.ld32(dst, SP, f.spillOff(a.slot))
	case 3:
		f.ld32(dst, SP, f.localOff(a.slot))
	case 4:
		f.ld64(dst, linMemReg, -int32(abi.GlobalsPtrOffset))
		f.ld64(dst, dst, int32(a.slot*8))
		f.ld32(dst, dst, 0)
	default:
		return false
	}
	return true
}

func (f *fn) v6EmitByteCopyLoop(dstPtr, srcPtr, byteLen, tmp1, tmp2 Reg) {
	// 32-byte LDP/STP loop while byteLen >= 32.
	f.cmpImm(byteLen, 32, true)
	skip32 := f.a.Bcond(condB)
	loop32 := f.a.Len()
	f.a.LdpOffset(tmp1, tmp2, srcPtr, 0)
	f.a.StpOffset(tmp1, tmp2, dstPtr, 0)
	f.a.LdpOffset(tmp1, tmp2, srcPtr, 16)
	f.a.StpOffset(tmp1, tmp2, dstPtr, 16)
	f.a.AddImm64(srcPtr, srcPtr, 32)
	f.a.AddImm64(dstPtr, dstPtr, 32)
	f.a.SubImm64(byteLen, byteLen, 32)
	f.cmpImm(byteLen, 32, true)
	f.patchBranch19(f.a.Bcond(condAE), loop32)
	f.patchBranch19(skip32, f.a.Len())
	// 8-byte loop while byteLen >= 8.
	f.cmpImm(byteLen, 8, true)
	skip8 := f.a.Bcond(condB)
	loop8 := f.a.Len()
	f.ld64(tmp1, srcPtr, 0)
	f.st64(dstPtr, 0, tmp1)
	f.a.AddImm64(srcPtr, srcPtr, 8)
	f.a.AddImm64(dstPtr, dstPtr, 8)
	f.a.SubImm64(byteLen, byteLen, 8)
	f.cmpImm(byteLen, 8, true)
	f.patchBranch19(f.a.Bcond(condAE), loop8)
	f.patchBranch19(skip8, f.a.Len())
	// 1-byte tail while byteLen != 0.
	done := f.a.Cbz64(byteLen)
	loop1 := f.a.Len()
	f.a.Ldrb(tmp1, srcPtr, 0)
	f.a.Strb(tmp1, dstPtr, 0)
	f.a.AddImm64(srcPtr, srcPtr, 1)
	f.a.AddImm64(dstPtr, dstPtr, 1)
	f.a.SubImm64(byteLen, byteLen, 1)
	f.patchBranch19(f.a.Cbnz64(byteLen), loop1)
	f.patchBranch19(done, f.a.Len())
}

// v6ArrayAllocDataPreFlushShortcut emits a zero-flush inline nursery allocator
// + passive-data copy for array.new_data (1/2/4/8B numeric elements).
func (f *fn) v6ArrayAllocDataPreFlushShortcut(typeIndex, segIndex uint32, srcArg, lenArg v6StructPreFlushArg, dstReg Reg) int {
	if typeIndex > 4095 || segIndex >= 256 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || v6types.IsTracedRef(sk) {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift uint8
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
	isPFScratch := func(r Reg) bool {
		return r == X12 || r == X13 || r == X14 || r == X16 || r == X17
	}
	if (srcArg.kind == 1 && isPFScratch(srcArg.reg)) || (lenArg.kind == 1 && isPFScratch(lenArg.reg)) {
		return -1
	}
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / elemSize)
	var fbBuf [6]int
	fallback := fbBuf[:0]
	cold := func(site int) { fallback = append(fallback, site) }

	cold(f.a.Cbz64(gcMutatorCtxReg))
	if !f.loadV6PFArg32(X12, lenArg) || !f.loadV6PFArg32(X13, srcArg) {
		return -1
	}
	f.a.MovImm64(X17, maxLen)
	f.cmpRR(X12, X17, true)
	cold(f.a.Bcond(condA))

	// byteLen = len << shift in X14.
	if shift > 0 {
		f.a.LslImm(X14, X12, shift, false)
	} else {
		f.a.MovReg64(X14, X12)
	}
	// Load passive data segment descriptor {ptr u64, len u32}.
	f.ld64(X16, linMemReg, -int32(offPassiveDataPtr))
	cold(f.a.Cbz64(X16))
	disp := int32(segIndex) * 16
	f.ld32(X17, X16, disp+8) // segLen
	f.ld64(X16, X16, disp)   // segPtr
	f.a.Add64(dstReg, X13, X14)
	f.cmpRR(dstReg, X17, true)
	cold(f.a.Bcond(condA))
	f.a.Add64(X13, X16, X13) // absSrc = segPtr + src

	// Bump-allocate Align8(8 + byteLen) in NoPtrAllocPtr.
	f.a.AddImm64(dstReg, X14, v6types.ArrayPayloadOffset+7)
	f.a.LsrImm(dstReg, dstReg, 3, false)
	f.a.LslImm(dstReg, dstReg, 3, false)
	f.ld64(X16, gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr))
	f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr)+8)
	f.a.Add64(dstReg, X16, dstReg)
	f.cmpRR(dstReg, X17, true)
	cold(f.a.Bcond(condA))

	if typeIndex < v6gc.CtxInlineHeaderCount {
		f.ld32(X17, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
		cold(f.a.Cbz32(X17))
	} else {
		f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld64(X17, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X17, X17, int32(typeIndex*4))
	}
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr), dstReg)
	f.a.StpOffset32(X17, X12, X16, 0) // HeaderWord + Length
	f.a.Sub64(dstReg, X16, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false) // WasmRef
	f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)
	f.v6EmitByteCopyLoop(X16, X13, X14, X17, X12)

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-alloc-data-preflush")
	return done
}

// v6ArrayInitDataPreFlushShortcut emits a zero-flush inline passive-data copy
// into an existing numeric array for array.init_data.
func (f *fn) v6ArrayInitDataPreFlushShortcut(typeIndex, segIndex uint32, dstArg, dArg, sArg, nArg v6StructPreFlushArg) int {
	if typeIndex > 4095 || segIndex >= 256 {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk == v6types.StorageV128 || v6types.IsTracedRef(sk) {
		return -1
	}
	elemSize := v6types.StorageSize(sk)
	var shift uint8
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
	isPFScratch := func(r Reg) bool {
		return r == X12 || r == X13 || r == X14 || r == X16 || r == X17
	}
	for _, a := range [4]v6StructPreFlushArg{dstArg, dArg, sArg, nArg} {
		if a.kind == 1 && isPFScratch(a.reg) {
			return -1
		}
	}
	var fbBuf [6]int
	fallback := fbBuf[:0]
	cold := func(site int) { fallback = append(fallback, site) }

	if !f.loadV6PFArg32(X12, dstArg) || !f.loadV6PFArg32(X13, dArg) || !f.loadV6PFArg32(X14, nArg) {
		return -1
	}
	cold(f.a.Cbz64(X12))
	f.a.AddShifted(X12, gcCageBaseReg, X12, 2, false) // dstAddr
	f.ld32(X16, X12, v6types.ArrayLengthOffset)
	f.a.Add64(X17, X13, X14)
	f.cmpRR(X17, X16, true)
	cold(f.a.Bcond(condA))
	// dstPtr = dstAddr + 8 + (d << shift) in X12.
	f.a.AddImm64(X12, X12, v6types.ArrayPayloadOffset)
	if shift > 0 {
		f.a.AddShifted(X12, X12, X13, shift, false)
		f.a.LslImm(X14, X14, shift, false) // byteLen in X14
	} else {
		f.a.Add64(X12, X12, X13)
	}
	if !f.loadV6PFArg32(X13, sArg) {
		return -1
	}
	f.ld64(X16, linMemReg, -int32(offPassiveDataPtr))
	cold(f.a.Cbz64(X16))
	disp := int32(segIndex) * 16
	f.ld32(X17, X16, disp+8) // segLen
	f.ld64(X16, X16, disp)   // segPtr
	f.a.Add64(X13, X13, X14) // s + byteLen
	f.cmpRR(X13, X17, true)
	cold(f.a.Bcond(condA))
	f.a.Sub64(X13, X13, X14) // recover s
	f.a.Add64(X13, X16, X13) // absSrc = segPtr + s
	f.v6EmitByteCopyLoop(X12, X13, X14, X16, X17)

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-init-data-preflush")
	return done
}

// v6ArrayAllocElemPreFlushShortcut emits a zero-flush inline nursery allocator
// + passive-elem copy for array.new_elem on traced GC reference arrays (8B elem entries).
func (f *fn) v6ArrayAllocElemPreFlushShortcut(typeIndex, segIndex uint32, srcArg, lenArg v6StructPreFlushArg, dstReg Reg) int {
	if typeIndex > 4095 || segIndex >= 256 || f.m == nil || int(segIndex) >= len(f.m.Elements) {
		return -1
	}
	if f.m.Elements[segIndex].Kind.Kind != wasm.ElemTypedExprs {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk != v6types.StorageGCWord {
		return -1
	}
	isPFScratch := func(r Reg) bool {
		return r == X12 || r == X13 || r == X14 || r == X16 || r == X17
	}
	if (srcArg.kind == 1 && isPFScratch(srcArg.reg)) || (lenArg.kind == 1 && isPFScratch(lenArg.reg)) {
		return -1
	}
	maxLen := uint64((8192 - v6types.ArrayPayloadOffset) / 4)
	var fbBuf [6]int
	fallback := fbBuf[:0]
	cold := func(site int) { fallback = append(fallback, site) }

	cold(f.a.Cbz64(gcMutatorCtxReg))
	if !f.loadV6PFArg32(X12, lenArg) || !f.loadV6PFArg32(X13, srcArg) {
		return -1
	}
	f.a.MovImm64(X17, maxLen)
	f.cmpRR(X12, X17, true)
	cold(f.a.Bcond(condA))

	// Load passive elem segment descriptor {entries u64, len u32}.
	f.ld64(X16, linMemReg, -int32(offPassiveElemPtr))
	cold(f.a.Cbz64(X16))
	disp := int32(segIndex) * 16
	f.ld32(X17, X16, disp+8) // segLen
	f.ld64(X16, X16, disp)   // entries ptr
	f.a.Add64(dstReg, X13, X12)
	f.cmpRR(dstReg, X17, true)
	cold(f.a.Bcond(condA))
	f.a.AddShifted(X13, X16, X13, 3, false) // absSrc = entries + src*8

	// Bump-allocate Align8(8 + len*4) in AllocPtr (traced ref nursery).
	f.a.LslImm(X14, X12, 2, false)
	f.a.AddImm64(dstReg, X14, v6types.ArrayPayloadOffset+7)
	f.a.LsrImm(dstReg, dstReg, 3, false)
	f.a.LslImm(dstReg, dstReg, 3, false)
	f.ld64(X16, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.ld64(X17, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr)+8)
	f.a.Add64(dstReg, X16, dstReg)
	f.cmpRR(dstReg, X17, true)
	cold(f.a.Bcond(condA))

	if typeIndex < v6gc.CtxInlineHeaderCount {
		f.ld32(X17, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
		cold(f.a.Cbz32(X17))
	} else {
		f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld64(X17, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X17, X17, int32(typeIndex*4))
	}
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), dstReg)
	f.a.StpOffset32(X17, X12, X16, 0) // HeaderWord + Length
	// Zero trailing 4B alignment pad if len > 0 (when len == 0, dstReg == X16+8
	// so [dstReg - 8] would clobber HeaderWord + Length!).
	skipZeroPad := f.a.Cbz64(X12)
	f.st64(dstReg, -8, ZR)
	f.patchBranch19(skipZeroPad, f.a.Len())
	f.a.Sub64(dstReg, X16, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false) // WasmRef
	f.a.AddImm64(X16, X16, v6types.ArrayPayloadOffset)

	doneLoop := f.a.Cbz64(X12)
	loop := f.a.Len()
	f.ld32(X17, X13, 0)
	f.st32(X16, 0, X17)
	f.a.AddImm64(X13, X13, 8)
	f.a.AddImm64(X16, X16, 4)
	f.a.SubImm64(X12, X12, 1)
	f.patchBranch19(f.a.Cbnz64(X12), loop)
	f.patchBranch19(doneLoop, f.a.Len())

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-alloc-elem-preflush")
	return done
}

// v6ArrayInitElemPreFlushShortcut emits a zero-flush inline passive-elem copy
// + dual-bit card range mark for array.init_elem on traced GC reference arrays
// when MarkActive == 0 (falls back to Go helper for SATB when MarkActive != 0).
func (f *fn) v6ArrayInitElemPreFlushShortcut(typeIndex, segIndex uint32, dstArg, dArg, sArg, nArg v6StructPreFlushArg) int {
	if typeIndex > 4095 || segIndex >= 256 || f.m == nil || int(segIndex) >= len(f.m.Elements) {
		return -1
	}
	if f.m.Elements[segIndex].Kind.Kind != wasm.ElemTypedExprs {
		return -1
	}
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompArray)
	if !ok {
		return -1
	}
	sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
	if !ok || sk != v6types.StorageGCWord {
		return -1
	}
	isPFScratch := func(r Reg) bool {
		return r == X12 || r == X13 || r == X14 || r == X16 || r == X17
	}
	for _, a := range [4]v6StructPreFlushArg{dstArg, dArg, sArg, nArg} {
		if a.kind == 1 && isPFScratch(a.reg) {
			return -1
		}
	}
	var fbBuf [6]int
	fallback := fbBuf[:0]
	cold := func(site int) { fallback = append(fallback, site) }

	cold(f.a.Cbz64(gcMutatorCtxReg))
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	cold(f.a.Cbnz32(X16))

	if !f.loadV6PFArg32(X12, dstArg) || !f.loadV6PFArg32(X13, dArg) || !f.loadV6PFArg32(X14, nArg) {
		return -1
	}
	cold(f.a.Cbz64(X12))
	f.a.AddShifted(X12, gcCageBaseReg, X12, 2, false) // dstAddr
	f.ld32(X16, X12, v6types.ArrayLengthOffset)
	f.a.Add64(X17, X13, X14)
	f.cmpRR(X17, X16, true)
	cold(f.a.Bcond(condA))
	// dstPtr = dstAddr + 8 + d*4 in X12.
	f.a.AddImm64(X12, X12, v6types.ArrayPayloadOffset)
	f.a.AddShifted(X12, X12, X13, 2, false)

	if !f.loadV6PFArg32(X13, sArg) {
		return -1
	}
	f.ld64(X16, linMemReg, -int32(offPassiveElemPtr))
	cold(f.a.Cbz64(X16))
	disp := int32(segIndex) * 16
	f.ld32(X17, X16, disp+8) // segLen
	f.ld64(X16, X16, disp)   // entries ptr
	f.a.Add64(X13, X13, X14) // s + n
	f.cmpRR(X13, X17, true)
	cold(f.a.Bcond(condA))
	f.a.Sub64(X13, X13, X14)                // recover s
	f.a.AddShifted(X13, X16, X13, 3, false) // absSrc = entries + s*8

	skipEmpty := f.a.Cbz64(X14)
	// Copy n 32-bit WasmRefs from [X13] (+8) to [X12] (+4), keeping X14 = n intact.
	f.a.AddShifted(X16, X12, X14, 2, false) // dstEnd in X16
	copyLoop := f.a.Len()
	f.ld32(X17, X13, 0)
	f.st32(X12, 0, X17)
	f.a.AddImm64(X13, X13, 8)
	f.a.AddImm64(X12, X12, 4)
	f.cmpRR(X12, X16, true)
	f.patchBranch19(f.a.Bcond(condB), copyLoop)

	// Now X12 == dstEnd, X14 == n, and X13 is FREE! Mark dual-bit cards 0x03.
	f.a.LslImm(X14, X14, 2, false)     // n * 4
	f.a.Sub64(X16, X12, X14)           // dstStart
	f.a.Sub64(X16, X16, gcCageBaseReg) // firstOff
	f.a.SubImm64(X17, X12, 1)          // dstEnd - 1
	f.a.Sub64(X17, X17, gcCageBaseReg) // lastOff
	f.a.LsrImm(X16, X16, cage.CardShift, false)
	f.a.LsrImm(X17, X17, cage.CardShift, false)
	f.ld64(X14, gcMutatorCtxReg, int32(v6gc.CtxOffCardTableBase))
	f.a.Add64(X16, X14, X16)
	f.a.Add64(X17, X14, X17)
	f.a.MovImm32(X13, int32(cage.CardBothDirty))
	cardLoop := f.a.Len()
	f.a.Strb(X13, X16, 0)
	f.a.AddImm64(X16, X16, 1)
	f.cmpRR(X16, X17, true)
	f.patchBranch19(f.a.Bcond(condBE), cardLoop)
	f.patchBranch19(skipEmpty, f.a.Len())

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-array-init-elem-preflush")
	return done
}

type v6LiveEntry struct {
	off  uint32
	live uint64
}

// computeV6LocalLastGet records the exact backward-liveness bitmask after every
// call and end in a loop-free calling v6 GC function, enabling dead local spill
// and merge-reload elision without enabling full interval pinning.
func (f *fn) computeV6LocalLastGet(body []byte, _ *funcHintView) {
	f.v6LiveAtPC = f.v6LiveAtPC[:0]
	if f.nLocals <= 0 || f.nLocals > 64 || len(body) == 0 {
		return
	}
	var conservativeMask uint64
	if f.gcFrameRoots != nil && f.gcFrameRoots.Conservative {
		for _, loc := range f.gcFrameRoots.Locals {
			if int(loc.Index) < f.nLocals {
				conservativeMask |= 1 << loc.Index
			}
		}
	}
	// Decode body once using f.classifier (handles all WasmGC/ref blocktypes & ops).
	type liveOp struct {
		off      uint32
		op       byte
		imm      uint32 // local index or branch label
		tabStart uint32 // for br_table
		tabCount uint32
	}
	var opsBuf [128]liveOp
	ops := opsBuf[:0]
	var brBuf [32]uint32
	brTargets := brBuf[:0]
	scan := wasm.NewReader(body)
	var clsImm wasm.InstructionImmediate
	for scan.HasNext() {
		off := uint32(scan.Offset())
		op, err := scan.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x03, 0x06, 0x1F: // loop, try, try_table -> decline
			return
		case 0x02, 0x04, 0x05, 0x0B, 0x00, 0x0F, 0x10, 0x12, 0x13, 0x15:
			if err := f.classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return
			}
			ops = append(ops, liveOp{off: off, op: op})
		case 0x0C, 0x0D, 0xD5, 0xD6: // br, br_if, br_on_null, br_on_non_null
			lbl, err := scan.U32()
			if err != nil {
				return
			}
			ops = append(ops, liveOp{off: off, op: op, imm: lbl})
		case 0x0E: // br_table
			cnt, err := scan.U32()
			if err != nil {
				return
			}
			tStart := uint32(len(brTargets))
			for j := uint32(0); j <= cnt; j++ {
				lbl, err := scan.U32()
				if err != nil {
					return
				}
				brTargets = append(brTargets, lbl)
			}
			ops = append(ops, liveOp{off: off, op: op, tabStart: tStart, tabCount: cnt + 1})
		case 0x20, 0x21, 0x22: // local.get, local.set, local.tee
			idx, err := scan.U32()
			if err != nil {
				return
			}
			ops = append(ops, liveOp{off: off, op: op, imm: idx})
		case 0xFB:
			sub, err := scan.U32()
			if err != nil {
				return
			}
			if sub == 24 || sub == 25 { // br_on_cast / br_on_cast_fail
				if _, err := scan.Byte(); err != nil {
					return
				}
				lbl, err := scan.U32()
				if err != nil {
					return
				}
				if _, err := scan.I64(); err != nil {
					return
				}
				if _, err := scan.I64(); err != nil {
					return
				}
				ops = append(ops, liveOp{off: off, op: 0x0D, imm: lbl}) // conditional branch to lbl
			} else {
				// Re-skip other 0xFB subop immediates safely.
				switch sub {
				case 0, 1, 6, 7, 11, 12, 13, 14:
					if _, err := scan.U32(); err != nil {
						return
					}
				case 2, 3, 4, 5, 8, 9, 10, 16, 17, 18, 19:
					if _, err := scan.U32(); err != nil {
						return
					}
					if _, err := scan.U32(); err != nil {
						return
					}
				case 20, 21, 22, 23:
					if b, ok := scan.Peek(); ok && b == 0x62 {
						_, _ = scan.Byte()
					}
					if _, err := scan.I64(); err != nil {
						return
					}
				case 15, 26, 27, 28, 29, 30:
				default:
					return
				}
			}
		default:
			if err := f.classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return
			}
		}
	}
	if len(ops) == 0 {
		return
	}

	// Single O(N) backward pass over the loop-free structured Wasm body.
	type liveFrame struct {
		afterLive uint64
		elseLive  uint64
		hasElse   bool
	}
	var ctrlBuf [16]liveFrame
	ctrl := ctrlBuf[:0]
	var live uint64
	for i := len(ops) - 1; i >= 0; i-- {
		o := ops[i]
		switch o.op {
		case 0x0B: // end
			f.v6LiveAtPC = append(f.v6LiveAtPC, v6LiveEntry{off: o.off, live: live | conservativeMask})
			ctrl = append(ctrl, liveFrame{afterLive: live})
		case 0x05: // else
			if len(ctrl) == 0 {
				f.v6LiveAtPC = f.v6LiveAtPC[:0]
				return
			}
			top := &ctrl[len(ctrl)-1]
			top.elseLive = live
			top.hasElse = true
			live = top.afterLive
		case 0x04: // if
			if len(ctrl) == 0 {
				f.v6LiveAtPC = f.v6LiveAtPC[:0]
				return
			}
			top := ctrl[len(ctrl)-1]
			ctrl = ctrl[:len(ctrl)-1]
			if top.hasElse {
				live |= top.elseLive
			} else {
				live |= top.afterLive
			}
		case 0x02: // block
			if len(ctrl) == 0 {
				f.v6LiveAtPC = f.v6LiveAtPC[:0]
				return
			}
			ctrl = ctrl[:len(ctrl)-1]
		case 0x00, 0x0F, 0x12, 0x13, 0x15: // unreachable, return, return_call*
			live = 0
		case 0x0C: // br L
			idx := len(ctrl) - 1 - int(o.imm)
			if idx < 0 {
				f.v6LiveAtPC = f.v6LiveAtPC[:0]
				return
			}
			live = ctrl[idx].afterLive
		case 0x0D, 0xD5, 0xD6: // br_if, br_on_null, br_on_non_null, br_on_cast*
			idx := len(ctrl) - 1 - int(o.imm)
			if idx < 0 {
				f.v6LiveAtPC = f.v6LiveAtPC[:0]
				return
			}
			live |= ctrl[idx].afterLive
		case 0x0E: // br_table
			var u uint64
			for j := uint32(0); j < o.tabCount; j++ {
				idx := len(ctrl) - 1 - int(brTargets[o.tabStart+j])
				if idx < 0 {
					f.v6LiveAtPC = f.v6LiveAtPC[:0]
					return
				}
				u |= ctrl[idx].afterLive
			}
			live = u
		case 0x10: // call
			f.v6LiveAtPC = append(f.v6LiveAtPC, v6LiveEntry{off: o.off, live: live | conservativeMask})
		case 0x20: // local.get
			if o.imm < 64 {
				live |= 1 << o.imm
			}
		case 0x21, 0x22: // local.set, local.tee
			if o.imm < 64 {
				live &^= 1 << o.imm
			}
		}
	}
	f.v6HasLocalLastGet = true
}

func (f *fn) v6IsLocalDeadAtCurPC(x int) bool {
	if !f.v6HasLocalLastGet || f.hasLoop || f.moduleEH || f.inlineDepth != 0 || f.wasmPC < f.tracePCBase || x < 0 || x >= 64 {
		return false
	}
	off := uint32(f.wasmPC - f.tracePCBase)
	entries := f.v6LiveAtPC
	if len(entries) > 0 {
		// entries is sorted descending by off (produced by backward pass).
		lo, hi := 0, len(entries)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if entries[mid].off > off {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(entries) && entries[lo].off == off {
			return entries[lo].live&(1<<uint(x)) == 0
		}
		return false
	}
	return f.v6LocalLastGet[x] == 0 || f.v6LocalLastGet[x] <= off
}

// v6StructAllocDefaultShortcut emits the v6 inline bump-pointer nursery
// allocator for struct.new_default (Section 4.3 Primitive 1):
// bumps AllocPtr / NoPtrAllocPtr, writes 4-byte HeaderWord, zeroes payload,
// and encodes WasmRef = (addr - CAGE_BASE) >> 2 (zero nursery AllocBits RMW!).
func (f *fn) v6StructAllocDefaultShortcut(typeIndex uint32) int {
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 128 || typeIndex > 4095 {
		return -1
	}
	var fallback []int
	cold := func(site int) { fallback = append(fallback, site) }

	// X20 = MutatorCtx and X19 = CAGE_BASE are already loaded in function adapter.
	// Note: Limit == 0 when nursery is empty OR Poll != 0 (runHandshake zeroes limits),
	// so X10+size > X16 catches empty nursery, overflow, AND safepoint polls in 1 branch!
	cold(f.a.Cbz64(gcMutatorCtxReg))

	// Bump-pointer check against AllocPtr/AllocLimit (or NoPtrAllocPtr/NoPtrLimit).
	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	f.ld64(X10, gcMutatorCtxReg, ptrOff)
	f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
	f.a.AddImm64(X17, X10, size)
	f.cmpRR(X17, X16, true)
	cold(f.a.Bcond(condA))

	// Load 4-byte HeaderWord (1 load from inline cache for typeIndex < 16).
	f.ld64(X11, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.ld32(X12, X11, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.ld64(X11, X11, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X12, X11, int32(typeIndex*4))
	}

	// Commit bump cursor.
	f.st64(gcMutatorCtxReg, ptrOff, X17)

	// Zero object words (16 bytes at a time via STP where possible) then write 4-byte HeaderWord.
	off := uint32(0)
	for ; off+16 <= size; off += 16 {
		f.a.StpOffset(ZR, ZR, X10, int32(off))
	}
	for ; off < size; off += 8 {
		f.st64(X10, int32(off), ZR)
	}
	f.st32(X10, 0, X12)

	// Encode WasmRef = (X10 - CAGE_BASE) >> 2 directly into X0 (no hcResults round-trip!).
	f.a.Sub64(X0, X10, gcCageBaseReg)
	f.a.LsrImm(X0, X0, 2, false)
	_ = limOff

	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-alloc-default-native")
	return done
}

// v6StructPreFlushArg describes one struct.new field argument before f.flush().
type v6StructPreFlushArg struct {
	kind     uint8 // 0=const, 1=reg, 2=spillSlot, 3=localRef, 4=globalRef, 5=freg
	nonNull  bool
	constVal uint64
	reg      Reg
	slot     int
	localIdx int // 1-based local index when arg came from stLocalReg/stLocalRef (0 = none)
}

// v6StructAllocDefaultPreFlushShortcut emits a zero-flush inline nursery
// bump-pointer allocator for struct.new_default using only {X14, X16, X17},
// writing the encoded WasmRef into dstReg.
func (f *fn) v6StructAllocDefaultPreFlushShortcut(typeIndex uint32, dstReg Reg) int {
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 256 || typeIndex > 4095 {
		return -1
	}
	var fbBuf [4]int
	fallback := fbBuf[:0]

	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.ld64(X14, gcMutatorCtxReg, ptrOff)
	f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
	f.a.AddImm64(X17, X14, size)
	f.cmpRR(X17, X16, true)
	fallback = append(fallback, f.a.Bcond(condA))

	if typeIndex < v6gc.CtxInlineHeaderCount {
		f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
		fallback = append(fallback, f.a.Cbz32(X16))
		f.st64(gcMutatorCtxReg, ptrOff, X17)
	} else {
		f.st64(gcMutatorCtxReg, ptrOff, X17)
		f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
		f.ld64(X17, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X16, X17, int32(typeIndex*4))
	}

	off := uint32(0)
	for ; off+16 <= size; off += 16 {
		f.a.StpOffset(ZR, ZR, X14, int32(off))
	}
	for ; off < size; off += 8 {
		f.st64(X14, int32(off), ZR)
	}
	f.st32(X14, 0, X16)

	f.a.Sub64(dstReg, X14, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false)

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-struct-alloc-default-preflush")
	return done
}

// v6StructAllocPreFlushShortcut emits a zero-flush inline nursery bump-pointer
// allocator for struct.new when there are no values below the arguments on the
// operand stack (d == p). On the fast path (99.95%), it skips f.flush(),
// spillLocalsForClobbers, typeIndex spilling, and SP store-to-load stalls!
// On overflow/poll, it falls through into the normal f.flush()+callHostSync path.
func (f *fn) v6StructAllocPreFlushShortcut(typeIndex uint32, args []v6StructPreFlushArg, dstReg Reg) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || len(layout.FieldLayout) != len(args) || len(args) > 16 || typeIndex > 4095 {
		return -1
	}
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 512 {
		return -1
	}
	var fieldOffs [16]uint32
	var fieldSizes [16]uint32
	var off uint32 = v6types.ObjectHeaderSize
	for i := range layout.FieldLayout {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok || sk == v6types.StorageV128 {
			return -1
		}
		// Scratch regs used by this shortcut are only {X14, X16, X17}
		// (leaving X12/X13 free for live operands and struct.new arguments!).
		if args[i].kind == 1 && (args[i].reg == X14 || args[i].reg == X16 || args[i].reg == X17) {
			return -1
		}
		align := v6types.StorageAlign(sk)
		fsize := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		fieldOffs[i] = off
		fieldSizes[i] = fsize
		off += fsize
	}

	var fbBuf [4]int
	fallback := fbBuf[:0]

	ptrOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		ptrOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	hoisted := f.v6AllocLoopDepth != 0 && f.v6AllocLoopPtrFree == ptrFree
	hdrReg := X16
	objReg := X14
	if hoisted {
		objReg = X12
		f.a.AddImm64(X17, X12, size)
		f.cmpRR(X17, X13, true)
		fallback = append(fallback, f.a.Bcond(condA))
		if f.v6AllocLoopHasHdr && f.v6AllocLoopTypeIdx == typeIndex {
			hdrReg = X8
		} else if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			fallback = append(fallback, f.a.Cbz32(X16))
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.ld64(X14, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X14, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.ld64(X14, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X14, X14, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X14, int32(typeIndex*4))
		}
	} else {
		f.ld64(X14, gcMutatorCtxReg, ptrOff)
		f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
		f.a.AddImm64(X17, X14, size)
		f.cmpRR(X17, X16, true)
		fallback = append(fallback, f.a.Bcond(condA))

		if typeIndex < v6gc.CtxInlineHeaderCount {
			f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIndex*4))
			fallback = append(fallback, f.a.Cbz32(X16))
			f.st64(gcMutatorCtxReg, ptrOff, X17)
		} else if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
			f.st64(gcMutatorCtxReg, ptrOff, X17)
			f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld32(X16, X17, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
		} else {
			f.st64(gcMutatorCtxReg, ptrOff, X17)
			f.ld64(X17, linMemReg, -int32(abi.GCNativeViewPtrOffset))
			f.ld64(X17, X17, gc.NativeInstanceViewV6TypeHeadersOffset)
			f.ld32(X16, X17, int32(typeIndex*4))
		}
	}

	nFields := len(args)
	startField := 0
	// Fuse HeaderWord (offset 0) + first 4-byte field (offset 4) into one STP W!
	if nFields >= 1 && fieldOffs[0] == 4 && fieldSizes[0] == 4 {
		a0 := args[0]
		switch a0.kind {
		case 1:
			f.a.StpOffset32(hdrReg, a0.reg, objReg, 0)
			startField = 1
		case 0:
			if a0.constVal == 0 {
				f.a.StpOffset32(hdrReg, ZR, objReg, 0)
			} else {
				f.a.MovImm32(X17, int32(a0.constVal))
				f.a.StpOffset32(hdrReg, X17, objReg, 0)
			}
			startField = 1
		case 2:
			f.ld32(X17, SP, f.spillOff(a0.slot))
			f.a.StpOffset32(hdrReg, X17, objReg, 0)
			startField = 1
		case 3:
			f.ld32(X17, SP, f.localOff(a0.slot))
			f.a.StpOffset32(hdrReg, X17, objReg, 0)
			startField = 1
		default:
			f.st32(objReg, 0, hdrReg)
		}
	} else {
		f.st32(objReg, 0, hdrReg)
	}

	for i := startField; i < nFields; i++ {
		fOff := int32(fieldOffs[i])
		a := args[i]
		// Fuse adjacent 4-byte register/zero fields into one STP W!
		if fieldSizes[i] == 4 && fOff <= 248 && i+1 < nFields && fieldSizes[i+1] == 4 && int32(fieldOffs[i+1]) == fOff+4 {
			a1 := args[i+1]
			var r0, r1 Reg
			ok0, ok1 := false, false
			if a.kind == 1 {
				r0, ok0 = a.reg, true
			} else if a.kind == 0 && a.constVal == 0 {
				r0, ok0 = ZR, true
			}
			if a1.kind == 1 {
				r1, ok1 = a1.reg, true
			} else if a1.kind == 0 && a1.constVal == 0 {
				r1, ok1 = ZR, true
			}
			if ok0 && ok1 {
				if r0 == ZR && r1 == ZR && fOff&7 == 0 {
					f.st64(objReg, fOff, ZR)
				} else {
					f.a.StpOffset32(r0, r1, objReg, fOff)
				}
				i++
				continue
			}
		}
		if a.kind == 5 { // float register (f32/f64)
			f.a.FStoreDisp(objReg, fOff, a.reg, fieldSizes[i] == 8)
			continue
		}
		srcReg := X16
		switch a.kind {
		case 0: // const
			if a.constVal == 0 {
				srcReg = ZR
			} else if fieldSizes[i] <= 4 {
				f.a.MovImm32(X16, int32(a.constVal))
			} else {
				f.a.MovImm64(X16, a.constVal)
			}
		case 1: // reg
			srcReg = a.reg
		case 2: // spill slot
			if fieldSizes[i] == 8 {
				f.ld64(X16, SP, f.spillOff(a.slot))
			} else {
				f.ld32(X16, SP, f.spillOff(a.slot))
			}
		case 3: // frame-resident local
			if fieldSizes[i] == 8 {
				f.ld64(X16, SP, f.localOff(a.slot))
			} else {
				f.ld32(X16, SP, f.localOff(a.slot))
			}
		case 4: // wasm global ref (direct load via linMem -> GlobalsPtr -> cell[0])
			f.ld64(X16, linMemReg, -int32(abi.GlobalsPtrOffset))
			f.ld64(X16, X16, int32(a.slot*8))
			if fieldSizes[i] == 8 {
				f.ld64(X16, X16, 0)
			} else {
				f.ld32(X16, X16, 0)
			}
		}
		switch fieldSizes[i] {
		case 1:
			f.a.Strb(srcReg, objReg, uint32(fOff))
		case 2:
			f.a.Strh(srcReg, objReg, uint32(fOff))
		case 4:
			f.st32(objReg, fOff, srcReg)
		case 8:
			f.st64(objReg, fOff, srcReg)
		}
	}

	// Encode WasmRef = (objReg - CAGE_BASE) >> 2 directly into dstReg.
	f.a.Sub64(dstReg, objReg, gcCageBaseReg)
	f.a.LsrImm(dstReg, dstReg, 2, false)
	if hoisted {
		f.a.AddImm64(X12, X12, size)
	}

	done := f.finishV6PreFlush(fallback)
	f.stats.peep("gc-v6-struct-alloc-preflush-native")
	return done
}

// v6StructArgHint captures pre-flush argument facts (constant or preserved
// pinned register) so v6StructAllocOneShortcut avoids SP store-to-load stalls.
type v6StructArgHint struct {
	isConst  bool
	constVal uint64
	pinReg   Reg // non-zero (not regNone) if held in a hostCallPreservedGP register
}

// v6StructAllocOneShortcut emits the v6 inline bump-pointer nursery allocator
// for struct.new (with 1..8 scalar or traced-ref fields): bumps AllocPtr,
// writes 4-byte HeaderWord, initializes all fields directly from hints/argSlots,
// and encodes WasmRef = (addr - CAGE_BASE) >> 2 (zero Go park!).
func (f *fn) v6StructAllocOneShortcut(typeIndex uint32, argSlot int, argHints []v6StructArgHint) int {
	layout, ok := f.gcTypeLayout(typeIndex, wasm.CompStruct)
	if !ok || len(layout.FieldLayout) > 8 || typeIndex > 4095 {
		return -1
	}
	size, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || size > 128 {
		return -1
	}
	// Check that every field is 1/2/4/8B (non-v128).
	var fieldOffs [8]uint32
	var fieldSizes [8]uint32
	var off uint32 = v6types.ObjectHeaderSize
	for i := range layout.FieldLayout {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok || sk == v6types.StorageV128 {
			return -1
		}
		align := v6types.StorageAlign(sk)
		fsize := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		fieldOffs[i] = off
		fieldSizes[i] = fsize
		off += fsize
	}

	var fbBuf [4]int
	fallback := fbBuf[:0]

	fallback = append(fallback, f.a.Cbz64(gcMutatorCtxReg))

	// Issue TypeHeaders load early so it overlaps with AllocPtr/AllocLimit LDP!
	f.ld64(X11, linMemReg, -int32(abi.GCNativeViewPtrOffset))
	ptrOff, limOff := int32(v6gc.CtxOffAllocPtr), int32(v6gc.CtxOffAllocLimit)
	if ptrFree {
		ptrOff, limOff = int32(v6gc.CtxOffNoPtrAllocPtr), int32(v6gc.CtxOffNoPtrLimit)
	}
	f.ld64(X10, gcMutatorCtxReg, ptrOff)
	f.ld64(X16, gcMutatorCtxReg, ptrOff+8)
	f.a.AddImm64(X17, X10, size)
	f.cmpRR(X17, X16, true)
	fallback = append(fallback, f.a.Bcond(condA))

	if typeIndex < gc.NativeInstanceViewV6InlineHeadersCount {
		f.ld32(X12, X11, int32(gc.NativeInstanceViewV6InlineHeadersOffset+typeIndex*4))
	} else {
		f.ld64(X11, X11, gc.NativeInstanceViewV6TypeHeadersOffset)
		f.ld32(X12, X11, int32(typeIndex*4))
	}

	// Commit bump cursor.
	f.st64(gcMutatorCtxReg, ptrOff, X17)

	// Write 4-byte HeaderWord at offset 0.
	f.st32(X10, 0, X12)
	// Initialize every field directly from pre-flush hints (avoiding SP stalls) or argSlot.
	nFields := len(layout.FieldLayout)
	for i := 0; i < nFields; i++ {
		fOff := int32(fieldOffs[i])
		var h v6StructArgHint
		if i < len(argHints) {
			h = argHints[i]
		}
		// Coalesce two adjacent 4-byte zero constants at an 8-byte-aligned offset into one 64-bit STR ZR.
		if h.isConst && h.constVal == 0 && fieldSizes[i] == 4 && fOff&7 == 0 &&
			i+1 < nFields && i+1 < len(argHints) &&
			argHints[i+1].isConst && argHints[i+1].constVal == 0 &&
			fieldSizes[i+1] == 4 && int32(fieldOffs[i+1]) == fOff+4 {
			f.st64(X10, fOff, ZR)
			i++
			continue
		}
		srcReg := X16
		if h.isConst {
			if h.constVal == 0 {
				srcReg = ZR
			} else if fieldSizes[i] <= 4 {
				f.a.MovImm32(X16, int32(h.constVal))
			} else {
				f.a.MovImm64(X16, h.constVal)
			}
		} else if h.pinReg != regNone {
			srcReg = h.pinReg
		} else {
			if fieldSizes[i] == 8 {
				f.ld64(X16, SP, f.spillOff(argSlot+i))
			} else {
				f.ld32(X16, SP, f.spillOff(argSlot+i))
			}
		}
		switch fieldSizes[i] {
		case 1:
			f.a.Strb(srcReg, X10, uint32(fOff))
		case 2:
			f.a.Strh(srcReg, X10, uint32(fOff))
		case 4:
			f.st32(X10, fOff, srcReg)
		case 8:
			f.st64(X10, fOff, srcReg)
		}
	}

	// Encode WasmRef = (X10 - CAGE_BASE) >> 2 directly into X0 (no hcResults round-trip!).
	f.a.Sub64(X0, X10, gcCageBaseReg)
	f.a.LsrImm(X0, X0, 2, false)
	_ = limOff

	done := f.a.Branch()
	for _, site := range fallback {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-v6-struct-alloc-one-native")
	return done
}

// computeV6FuncNoGC returns a per-local-function bitmask indicating which
// functions (and their transitive callees) can NEVER allocate, enter a Go GC
// helper, or trigger a GC safepoint under the v6 ARM64 ABI.
// Such functions can safely hold GC-reference locals in callee-saved GP
// registers across calls, skip GC frame-root spills/reloads, and unlock
// br_table branch vectors and loop local leasing.
func computeV6FuncNoGC(m *wasm.Module, layouts []codegen.GCTypeLayout) ([]bool, []bool) {
	n := len(m.Code)
	if n == 0 {
		return nil, nil
	}
	importedFuncs := uint32(m.ImportedFuncCount())
	canGC := make([]bool, n)
	mutates := make([]bool, n)
	edges := make([][]int, n)

	isInlineStructField := func(typeIdx, fieldIdx uint32, isSet bool) bool {
		if int(typeIdx) >= len(layouts) {
			return false
		}
		lay := layouts[typeIdx]
		if lay.Type == nil || lay.Type.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(lay.FieldLayout) {
			return false
		}
		var off uint32 = v6types.ObjectHeaderSize
		for i := uint32(0); i <= fieldIdx; i++ {
			sk, ok := gcStorageToV6Storage(lay.FieldLayout[i].Storage)
			if !ok || sk == v6types.StorageV128 {
				return false
			}
			align := v6types.StorageAlign(sk)
			sz := v6types.StorageSize(sk)
			off = (off + align - 1) &^ (align - 1)
			if i == fieldIdx {
				if off >= 16380 || (sz == 1 && off >= 4096) || (sz == 2 && off >= 8190) {
					return false
				}
				return true
			}
			off += sz
		}
		return false
	}
	isInlineArrayElem := func(typeIdx uint32, isSet bool) bool {
		if int(typeIdx) >= len(layouts) {
			return false
		}
		lay := layouts[typeIdx]
		if lay.Type == nil || lay.Type.Comp.Kind != wasm.CompArray {
			return false
		}
		sk, ok := gcStorageToV6Storage(lay.ElemLayout.Storage)
		if !ok || sk == v6types.StorageV128 {
			return false
		}
		return true
	}
	isInlineCastTarget := func(heap int64) bool {
		if heap < 0 {
			switch heap {
			case -20, -15, -18, -19, -21, -22:
				return true
			default:
				return false
			}
		}
		tidx := uint32(heap)
		if tidx > 4095 {
			return false
		}
		st, ok := m.TypeSubType(tidx)
		if !ok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
			return false
		}
		depth := 0
		cur := st
		for len(cur.Supers) > 0 {
			depth++
			if depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
				return false
			}
			next, ok := m.TypeSubType(cur.Supers[0].Index)
			if !ok {
				return false
			}
			cur = next
		}
		return true
	}

	for i := 0; i < n; i++ {
		r := wasm.NewReader(m.Code[i].BodyBytes)
		var localEdges []int
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				canGC[i] = true
				break
			}
			switch op {
			case 0x00, 0x01, 0x05, 0x0B, 0x0F, 0x1A, 0x1B, 0xD1, 0xD3, 0xD4:
			case 0x02, 0x03, 0x04: // block, loop, if
				if _, err := r.I64(); err != nil {
					canGC[i] = true
				}
			case 0x0C, 0x0D, 0xD5, 0xD6: // br, br_if, br_on_null, br_on_non_null
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x0E: // br_table
				cnt, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				for j := uint32(0); j <= cnt; j++ {
					if _, err := r.U32(); err != nil {
						canGC[i] = true
						break
					}
				}
			case 0x10, 0x12: // call, return_call
				callee, err := r.U32()
				if err != nil || callee < importedFuncs || int(callee-importedFuncs) >= n {
					canGC[i] = true
					break
				}
				cLocal := int(callee - importedFuncs)
				if cLocal != i {
					localEdges = append(localEdges, cLocal)
				}
			case 0x1C: // select t* (conservative)
				canGC[i] = true
			case 0x20, 0x21, 0x22, 0x23, 0x25, 0x3F, 0xD0, 0xD2:
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x24: // global.set
				mutates[i] = true
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x28, 0x29, 0x2A, 0x2B, 0x2C, 0x2D, 0x2E, 0x2F,
				0x30, 0x31, 0x32, 0x33, 0x34, 0x35,
				0x36, 0x37, 0x38, 0x39, 0x3A, 0x3B, 0x3C, 0x3D, 0x3E:
				if op >= 0x36 {
					mutates[i] = true
				}
				align, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				if align&0x40 != 0 {
					if _, err := r.U32(); err != nil {
						canGC[i] = true
						break
					}
				}
				if _, err := r.U64(); err != nil {
					canGC[i] = true
				}
			case 0x41:
				if _, err := r.I32(); err != nil {
					canGC[i] = true
				}
			case 0x42:
				if _, err := r.I64(); err != nil {
					canGC[i] = true
				}
			case 0x43:
				if _, err := r.LEU32(); err != nil {
					canGC[i] = true
				}
			case 0x44:
				if _, err := r.LEU64(); err != nil {
					canGC[i] = true
				}
			case 0xFB:
				sub, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				switch sub {
				case 2, 3, 4: // struct.get*
					tidx, err1 := r.U32()
					fidx, err2 := r.U32()
					if err1 != nil || err2 != nil || !isInlineStructField(tidx, fidx, false) {
						canGC[i] = true
					}
				case 5: // struct.set (pointer-free only)
					mutates[i] = true
					tidx, err1 := r.U32()
					fidx, err2 := r.U32()
					if err1 != nil || err2 != nil || !isInlineStructField(tidx, fidx, true) {
						canGC[i] = true
					}
				case 11, 12, 13: // array.get*
					tidx, err1 := r.U32()
					if err1 != nil || !isInlineArrayElem(tidx, false) {
						canGC[i] = true
					}
				case 14: // array.set (pointer-free only)
					mutates[i] = true
					tidx, err1 := r.U32()
					if err1 != nil || !isInlineArrayElem(tidx, true) {
						canGC[i] = true
					}
				case 15, 27, 28, 29, 30: // array.len, extern.convert_any, i31.*
				case 20, 21, 22, 23: // ref.test / ref.cast
					_, h, err1 := r.RefHeapType()
					if err1 != nil || !isInlineCastTarget(h) {
						canGC[i] = true
					}
				case 24, 25: // br_on_cast / br_on_cast_fail
					_, err1 := r.Byte()
					_, err2 := r.U32()
					_, _, err3 := r.RefHeapType()
					_, h2, err4 := r.RefHeapType()
					if err1 != nil || err2 != nil || err3 != nil || err4 != nil || !isInlineCastTarget(h2) {
						canGC[i] = true
					}
				default:
					canGC[i] = true
				}
			default:
				if op < 0x45 || op > 0xC4 {
					canGC[i] = true
				}
			}
			if canGC[i] {
				break
			}
		}
		if !canGC[i] && len(localEdges) > 0 {
			edges[i] = localEdges
		}
	}

	// Fixed-point propagation: if i calls j and canGC[j] (or mutates[j]), propagate to i.
	for i := 0; i < n; i++ {
		if canGC[i] {
			mutates[i] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i := 0; i < n; i++ {
			if canGC[i] && mutates[i] {
				continue
			}
			for _, callee := range edges[i] {
				if canGC[callee] && !canGC[i] {
					canGC[i] = true
					mutates[i] = true
					changed = true
					break
				}
				if mutates[callee] && !mutates[i] {
					mutates[i] = true
					changed = true
				}
			}
		}
	}

	noGC := make([]bool, n)
	readOnly := make([]bool, n)
	for i := 0; i < n; i++ {
		noGC[i] = !canGC[i]
		readOnly[i] = !canGC[i] && !mutates[i]
	}
	return noGC, readOnly
}
