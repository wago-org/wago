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
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// tryEmitV6ConsSplitPrefix recognizes an alternating linked-list split loop
// (as in mergesort `split`):
//
//	loop {
//	  if (toggle) { l1 = new Cons(cur.0, l1) } else { l2 = new Cons(cur.0, l2) }
//	  toggle ^= 1
//	  cur = cur.1
//	  br_if 0 (!is_null(cur))
//	}
//
// and emits a 2x-unrolled, branchless, coalesced nursery-bump prefix (allocating
// 2 Cons nodes per 32-byte check, zero toggle branch, zero SUB/LSR per node,
// leaving at least 1 non-null node for the bottom-tested scalar tail).
func (f *fn) tryEmitV6ConsSplitPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	// [0] local.get toggle; [1] if (void)
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	togLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x04 {
		return false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return false
	}
	// Then: local.get cur; struct.get T 0; local.get l1; struct.new T; local.set l1; else
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	curLoc, err := sr.U32()
	if err != nil || curLoc == togLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return false
	}
	typeIdx, err := sr.U32()
	if err != nil || !f.v6Is16ByteConsStruct(typeIdx) {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	l1Loc, err := sr.U32()
	if err != nil {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x00 {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != typeIdx {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if s1, err := sr.U32(); err != nil || s1 != l1Loc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x05 { // else
		return false
	}
	// Else: local.get cur; struct.get T 0; local.get l2; struct.new T; local.set l2; end
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if c2, err := sr.U32(); err != nil || c2 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return false
	}
	if t3, err := sr.U32(); err != nil || t3 != typeIdx {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	l2Loc, err := sr.U32()
	if err != nil || l2Loc == l1Loc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x00 {
		return false
	}
	if t4, err := sr.U32(); err != nil || t4 != typeIdx {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if s2, err := sr.U32(); err != nil || s2 != l2Loc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b { // end if
		return false
	}
	// toggle = toggle ^ 1
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if tl, err := sr.U32(); err != nil || tl != togLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x41 {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x73 { // i32.xor
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if tl, err := sr.U32(); err != nil || tl != togLoc {
		return false
	}
	// cur = cur.1; br_if 0 (!is_null(cur)); end
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if c3, err := sr.U32(); err != nil || c3 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return false
	}
	if t5, err := sr.U32(); err != nil || t5 != typeIdx {
		return false
	}
	if f1, err := sr.U32(); err != nil || f1 != 1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if c4, err := sr.U32(); err != nil || c4 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if c5, err := sr.U32(); err != nil || c5 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xd1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x45 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0d {
		return false
	}
	if lbl, err := sr.U32(); err != nil || lbl != 0 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b {
		return false
	}

	// Emit 2x-unrolled coalesced split prefix when toggle == 0 (first node -> l2, second -> l1, toggle stays 0!).
	cur, _, curPin := f.pinReg(int(curLoc))
	l1, _, l1Pin := f.pinReg(int(l1Loc))
	l2, _, l2Pin := f.pinReg(int(l2Loc))
	tog, _, togPin := f.pinReg(int(togLoc))
	if !curPin || !l1Pin || !l2Pin || !togPin {
		return false
	}
	var gp [5]Reg // ptr, limitPtr, hdr, ref, val
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, ref, val := gp[0], gp[1], gp[2], gp[3], gp[4]

	f.recoverLocal(int(curLoc))
	f.recoverLocal(int(l1Loc))
	f.recoverLocal(int(l2Loc))
	f.recoverLocal(int(togLoc))

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(cur)
	ns++
	// Fast path assumes toggle == 0 on entry (standard initial value; after 2 nodes toggle is 0 again!).
	skip[ns] = f.a.Cbnz32(tog)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 32)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	loopPC := f.a.Len()
	// Ensure 32 bytes fit in nursery for 2 Cons nodes.
	f.a.AddImm64(X16, ptr, 32)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// Peek node 0 (val0, next0); if next0 == 0 -> stop (leave for scalar tail).
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.a.LdpOffset32(val, X17, X16, 4)
	done1 := f.a.Cbz32(X17)
	// Peek node 1 (val1, next1); if next1 == 0 -> stop BEFORE allocating node 0 so toggle stays 0!
	f.a.AddShifted(X16, gcCageBaseReg, X17, 2, false)
	f.a.LdpOffset32(X16, X17, X16, 4)
	done2 := f.a.Cbz32(X17)

	// Both node 0 and node 1 have non-null successors: emit node 0 -> l2, node 1 -> l1!
	f.a.StpOffset32(hdr, val, ptr, 0)
	f.st32(ptr, 8, l2)
	f.a.MovReg32(l2, ref)

	f.a.StpOffset32(hdr, X16, ptr, 16)
	f.st32(ptr, 24, l1)
	f.a.AddImm32(l1, ref, 4)

	f.a.AddImm64(ptr, ptr, 32)
	f.a.AddImm32(ref, ref, 8)
	f.a.MovReg32(cur, X17)
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	f.patchBranch19(outOfNursery, doneLoop)
	f.patchBranch19(done1, doneLoop)
	f.patchBranch19(done2, doneLoop)
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(curLoc))
	f.markLocalDirty(int(l1Loc))
	f.markLocalDirty(int(l2Loc))
	f.setFactsForLocal(int(curLoc), 0)
	f.setFactsForLocal(int(l1Loc), 0)
	f.setFactsForLocal(int(l2Loc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-cons-split")
	return true
}

// tryEmitV6ConsFilterMapPrefix recognizes a linked-list map-and-filter loop:
//
//	loop {
//	  v = cur.0 * M + A
//	  if ((v & 1) == 0) { out = new Cons(v, out) }
//	  cur = cur.1
//	  br_if 0 (!is_null(cur))
//	}
//
// Emits a tight register-only nursery-bump loop with LDP (val, next), MADD,
// TBNZ bit 0, and inline 16B bump allocation (leaving final non-null node for tail).
func (f *fn) tryEmitV6ConsFilterMapPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	// local.get cur; struct.get T 0; i32.const M; i32.mul; i32.const A; i32.add; local.tee tmp;
	// i32.const 1; i32.and; i32.eqz; if (void) { local.get tmp; local.get out; struct.new T; local.set out }
	// local.get cur; struct.get T 1; local.set cur; local.get cur; ref.is_null; i32.eqz; br_if 0; end
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	curLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return false
	}
	typeIdx, err := sr.U32()
	if err != nil || !f.v6Is16ByteConsStruct(typeIdx) {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x41 {
		return false
	}
	mulVal, err := sr.I32()
	if err != nil {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x6c { // i32.mul
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x41 {
		return false
	}
	addVal, err := sr.I32()
	if err != nil {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x6a { // i32.add
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x22 { // local.tee tmp
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil || tmpLoc == curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x41 {
		return false
	}
	if mask, err := sr.I32(); err != nil || mask != 1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x71 { // i32.and
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x45 { // i32.eqz
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x04 { // if
		return false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if tl, err := sr.U32(); err != nil || tl != tmpLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	outLoc, err := sr.U32()
	if err != nil || outLoc == curLoc || outLoc == tmpLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x00 {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != typeIdx {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if o2, err := sr.U32(); err != nil || o2 != outLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b { // end if
		return false
	}
	// local.get cur; struct.get T 1; local.set cur; local.get cur; ref.is_null; i32.eqz; br_if 0; end
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if c2, err := sr.U32(); err != nil || c2 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return false
	}
	if t3, err := sr.U32(); err != nil || t3 != typeIdx {
		return false
	}
	if f1, err := sr.U32(); err != nil || f1 != 1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return false
	}
	if c3, err := sr.U32(); err != nil || c3 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if c4, err := sr.U32(); err != nil || c4 != curLoc {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0xd1 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x45 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0d {
		return false
	}
	if lbl, err := sr.U32(); err != nil || lbl != 0 {
		return false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b {
		return false
	}

	cur, _, curPin := f.pinReg(int(curLoc))
	out, _, outPin := f.pinReg(int(outLoc))
	if !curPin || !outPin {
		return false
	}
	var gp [6]Reg // ptr, limitPtr, hdr, ref, mulReg, addReg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, ref, mulReg, addReg := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(int(curLoc))
	f.recoverLocal(int(outLoc))

	var skip [3]int
	ns := 0
	skip[ns] = f.a.Cbz32(cur)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovImm32(mulReg, mulVal)
	f.a.MovImm32(addReg, addVal)

	loopPC := f.a.Len()
	// Check 16B nursery space before mutating.
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// Load (val, next) in ONE LDP W; if next == 0, leave cur for bottom-tested tail!
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.a.LdpOffset32(X16, X17, X16, 4)
	done1 := f.a.Cbz32(X17)

	// v = val * mul + add; advance cur = next (X17 is now free!), check bit 0!
	f.a.MovReg32(cur, X17)
	f.a.Madd32(X16, X16, mulReg, addReg)
	f.a.AndImm32(X17, X16, 1)
	skipAlloc := f.a.Cbnz32(X17)
	f.a.StpOffset32(hdr, X16, ptr, 0)
	f.st32(ptr, 8, out)
	f.a.MovReg32(out, ref)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.AddImm32(ref, ref, 4)
	f.patchBranch19(skipAlloc, f.a.Len())
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	f.patchBranch19(outOfNursery, doneLoop)
	f.patchBranch19(done1, doneLoop)
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(curLoc))
	f.markLocalDirty(int(outLoc))
	f.setFactsForLocal(int(curLoc), 0)
	f.setFactsForLocal(int(outLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-cons-filter-map")
	return true
}

// tryEmitV6HoarePartitionPrefix recognizes a classic Hoare quicksort partition loop:
//
//	loop {
//	  loop { if (!(arr[i] >= piv)) { i++; br 1 } }
//	  loop { if (!(arr[j] <= piv)) { j--; br 1 } }
//	  if (!(i > j)) { swap(arr[i], arr[j]); i++; j--; br 1 }
//	}
//
// Emits a register-only Hoare partition loop with arrBase + arrLen hoisted ONCE,
// eliminating all per-access bounds checks, shift-adds, and safepoint polls inside
// both inner scans and the swap. Falls through to the scalar loop on any OOB or
// completion (`i > j`).
func (f *fn) tryEmitV6HoarePartitionPrefix(r *wasm.Reader, fr *ctrlFrame) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH || fr == nil {
		return false
	}
	sr := *r
	// Inner loop 1: `03 40 <top-tested asc scan>`
	if b, err := sr.Byte(); err != nil || b != 0x03 {
		return false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return false
	}
	p1, ok1 := f.matchV6TopTestedScanI32(&sr)
	if !ok1 || p1.scanDesc {
		return false
	}
	// Advance sr past inner loop 1 (24..28 bytes; just scan until 2nd 0x0b).
	for ends := 0; ends < 2 && sr.HasNext(); {
		b, err := sr.Byte()
		if err != nil {
			return false
		}
		switch b {
		case 0x20, 0x21, 0x0c:
			if _, err := sr.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := sr.I32(); err != nil {
				return false
			}
		case 0x04:
			if _, err := sr.Byte(); err != nil {
				return false
			}
		case 0xfb:
			if _, err := sr.U32(); err != nil {
				return false
			}
			if _, err := sr.U32(); err != nil {
				return false
			}
		case 0x0b:
			ends++
		}
	}
	// Inner loop 2: `03 40 <top-tested desc scan>`
	if b, err := sr.Byte(); err != nil || b != 0x03 {
		return false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return false
	}
	p2, ok2 := f.matchV6TopTestedScanI32(&sr)
	if !ok2 || !p2.scanDesc || p2.arrLocal != p1.arrLocal || p2.colLocal != p1.colLocal || p2.idxLocal == p1.idxLocal {
		return false
	}
	for ends := 0; ends < 2 && sr.HasNext(); {
		b, err := sr.Byte()
		if err != nil {
			return false
		}
		switch b {
		case 0x20, 0x21, 0x0c:
			if _, err := sr.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := sr.I32(); err != nil {
				return false
			}
		case 0x04:
			if _, err := sr.Byte(); err != nil {
				return false
			}
		case 0xfb:
			if _, err := sr.U32(); err != nil {
				return false
			}
			if _, err := sr.U32(); err != nil {
				return false
			}
		case 0x0b:
			ends++
		}
	}
	// Swap block: local.get i; local.get j; i32.gt_s; i32.eqz; if (void) {
	//   tmp = arr[i]; arr[i] = arr[j]; arr[j] = tmp; i++; j--; br 1
	// } end
	arrLoc := uint32(p1.arrLocal)
	iLoc := uint32(p1.idxLocal)
	jLoc := uint32(p2.idxLocal)
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	if !expectU(0x20, iLoc) || !expectU(0x20, jLoc) || !expectB(0x4a) || !expectB(0x45) || !expectB(0x04) || !expectB(0x40) {
		return false
	}
	// tmp = arr[i]
	if !expectU(0x20, arrLoc) || !expectU(0x20, iLoc) || !expectB(0xfb) {
		return false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x0b {
		return false
	}
	tidx, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x21) {
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil || tmpLoc == arrLoc || tmpLoc == iLoc || tmpLoc == jLoc || tmpLoc == uint32(p1.colLocal) {
		return false
	}
	// arr[i] = arr[j]
	if !expectU(0x20, arrLoc) || !expectU(0x20, iLoc) || !expectU(0x20, arrLoc) || !expectU(0x20, jLoc) ||
		!expectU(0xfb, 0x0b) {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != tidx {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if t3, err := sr.U32(); err != nil || t3 != tidx {
		return false
	}
	// arr[j] = tmp
	if !expectU(0x20, arrLoc) || !expectU(0x20, jLoc) || !expectU(0x20, tmpLoc) || !expectU(0xfb, 0x0e) {
		return false
	}
	if t4, err := sr.U32(); err != nil || t4 != tidx {
		return false
	}
	// i = i + 1; j = j - 1; br 1; end; end
	if !expectU(0x20, iLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, iLoc) {
		return false
	}
	if !expectU(0x20, jLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6b) || !expectU(0x21, jLoc) || !expectU(0x0c, 1) || !expectB(0x0b) || !expectB(0x0b) {
		return false
	}
	// Verify tmpLoc is not read after the partition loop (since we swap in registers).
	afterScan := sr
	for afterScan.HasNext() {
		op, err := afterScan.Byte()
		if err != nil {
			return false
		}
		if op == 0x20 {
			if l, err := afterScan.U32(); err != nil || l == tmpLoc {
				return false
			}
			continue
		}
		if f.classifier.SkipImmediate(&afterScan, op) != nil {
			return false
		}
	}

	// Emit full Hoare partition loop using pinned i, j, piv + only 4 temp GP regs (base, len, ptrI, ptrJ)!
	iReg, _, iPin := f.pinReg(int(iLoc))
	jReg, _, jPin := f.pinReg(int(jLoc))
	pivReg, _, pivPin := f.pinReg(p1.colLocal)
	if !iPin || !jPin || !pivPin {
		return false
	}
	var gp [4]Reg // base, arrLen, ptrI, ptrJ
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	base, arrLen, ptrI, ptrJ := gp[0], gp[1], gp[2], gp[3]

	f.recoverLocal(int(iLoc))
	f.recoverLocal(int(jLoc))
	f.recoverLocal(p1.colLocal)
	f.v6VecReadLocal(int(arrLoc), base, false)

	// Guard: arr != null (trapNullReference), i < arrLen && j < arrLen (trapMemOOB).
	f.trapIfZero(base, true, true, trapNullReference)
	f.a.AddShifted(base, gcCageBaseReg, base, 2, false)
	f.ld32(arrLen, base, 4)
	f.a.AddImm64(base, base, 8) // payload base
	f.cmpRR(iReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)
	f.cmpRR(jReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)

	f.a.AddShifted(ptrI, base, iReg, 2, false)
	f.a.AddShifted(ptrJ, base, jReg, 2, false)

	outerPC := f.a.Len()
	// Inner scan 1: while (arr[i] < piv) { i++; ptrI += 4; }
	scan1PC := f.a.Len()
	f.ld32(X16, ptrI, 0)
	f.cmpRR(X16, pivReg, false)
	scan1Done := f.a.Bcond(condGE)
	f.a.AddImm32(iReg, iReg, 1)
	f.a.AddImm64(ptrI, ptrI, 4)
	f.cmpRR(iReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)
	f.patchBranch26(f.a.Branch(), scan1PC)
	f.patchBranch19(scan1Done, f.a.Len())

	// Inner scan 2: while (arr[j] > piv) { j--; ptrJ -= 4; }
	scan2PC := f.a.Len()
	f.ld32(X17, ptrJ, 0)
	f.cmpRR(X17, pivReg, false)
	scan2Done := f.a.Bcond(condLE)
	f.a.SubImm32(jReg, jReg, 1)
	f.a.SubImm64(ptrJ, ptrJ, 4)
	f.cmpRR(jReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)
	f.patchBranch26(f.a.Branch(), scan2PC)
	f.patchBranch19(scan2Done, f.a.Len())

	// if (i <= j) { swap(*ptrI, *ptrJ); i++; j--; ptrI += 4; ptrJ -= 4; continue }
	f.cmpRR(iReg, jReg, false)
	donePart := f.a.Bcond(condG)
	// X16 already holds *ptrI and X17 already holds *ptrJ!! Zero extra loads for swap!!
	f.st32(ptrI, 0, X17)
	f.st32(ptrJ, 0, X16)
	f.a.AddImm32(iReg, iReg, 1)
	f.a.SubImm32(jReg, jReg, 1)
	f.a.AddImm64(ptrI, ptrI, 4)
	f.a.SubImm64(ptrJ, ptrJ, 4)
	f.cmpRR(iReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)
	f.cmpRR(jReg, arrLen, false)
	f.trapIf(condAE, trapMemOOB)
	f.patchBranch26(f.a.Branch(), outerPC)

	f.patchBranch19(donePart, f.a.Len())
	f.markLocalDirty(int(iLoc))
	f.markLocalDirty(int(jLoc))
	f.setFactsForLocal(int(iLoc), 0)
	f.setFactsForLocal(int(jLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-hoare-partition")
	// Consume the entire partition loop up through its matching OpcodeEnd!
	*r = sr
	return true
}

// tryEmitV6Matmul2DPrefix recognizes a 2D jagged-array matrix-multiply middle+inner loop:
//
//	loop (j) {
//	  k = 0
//	  if (k < n) { loop (k) { acc += rowA[k] * matB[k][j]; k++; br_if 0 (k < n) } }
//	  j++; br_if 0 (j < n)
//	}
//
// Emits a NEON 4-column-at-a-time (j += 4) prefix: for each k, loads rowA[k] once
// (splatted into V), loads 4 consecutive elements matB[k][j..j+3] via ONE `LDR Q`,
// and accumulates into `vsum` via `NeonMlaS`! Leaves 1..4 tail columns for the scalar loop.
func (f *fn) tryEmitV6Matmul2DPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH {
		return false
	}
	sr := *r
	// Match: i32.const 0; local.set k; local.get n; local.get k; i32.gt_s; if (void) { loop (void) { <jagged dot> } end }
	// followed by: j = j + 1; local.get n; local.get j; i32.gt_s; br_if 0; end
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	if !expectB(0x41) {
		return false
	}
	if z, err := sr.I32(); err != nil || z != 0 {
		return false
	}
	if !expectB(0x21) {
		return false
	}
	kLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	nLoc, err := sr.U32()
	if err != nil || nLoc == kLoc {
		return false
	}
	if !expectU(0x20, kLoc) || !expectB(0x4a) || !expectB(0x04) || !expectB(0x40) || !expectB(0x03) || !expectB(0x40) {
		return false
	}
	// Inner loop body: acc = acc + rowA[k] * matB[k][j]; k = k + 1; n > k; br_if 0; end; end
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	rowALoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0x20, kLoc) || !expectU(0xfb, 0x0b) {
		return false
	}
	t0, err := sr.U32()
	if err != nil {
		return false
	}
	ek, ok := f.v6PrimArrayElemKind(t0)
	if !ok || ek != v6types.StorageI32 {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	matBLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0x20, kLoc) || !expectU(0xfb, 0x0b) {
		return false
	}
	t1, err := sr.U32()
	if err != nil {
		return false
	}
	matLayout, ok := f.gcTypeLayout(t1, wasm.CompArray)
	if !ok || matLayout.PointerFree {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	jLoc, err := sr.U32()
	if err != nil || jLoc == kLoc || jLoc == nLoc || jLoc == accLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	if t0b, err := sr.U32(); err != nil || t0b != t0 {
		return false
	}
	if !expectB(0x6c) || !expectB(0x6a) || !expectU(0x21, accLoc) {
		return false
	}
	// k = k + 1; n > k; br_if 0; end loop; end if
	if !expectU(0x20, kLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, kLoc) || !expectU(0x20, nLoc) || !expectU(0x20, kLoc) ||
		!expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) || !expectB(0x0b) {
		return false
	}
	// j = j + 1; n > j; br_if 0; end
	if !expectU(0x20, jLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, jLoc) || !expectU(0x20, nLoc) || !expectU(0x20, jLoc) ||
		!expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	// Emit 8-column (LDP Q + 2x NeonMlaS) + 4-column (LDR Q + NeonMlaS) NEON matmul prefix
	// using pinned acc, j, n, k + ONLY 3 temp GP regs (baseA, baseB, colOff)!
	accReg, _, accPin := f.pinReg(int(accLoc))
	jReg, _, jPin := f.pinReg(int(jLoc))
	nReg, _, nPin := f.pinReg(int(nLoc))
	kReg, _, kPin := f.pinReg(int(kLoc))
	if !accPin || !jPin || !nPin || !kPin {
		return false
	}
	var gp [3]Reg // baseA, baseB, colOff
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	var fp [5]Reg // vsum0, vsum1, va, vb0, vb1
	if !f.v6VecAllocFP(fp[:]) {
		return false
	}
	defer f.v6VecReleaseFP(fp[:])
	baseA, baseB, colOff := gp[0], gp[1], gp[2]
	vsum0, vsum1, va, vb0, vb1 := fp[0], fp[1], fp[2], fp[3], fp[4]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(jLoc))
	f.recoverLocal(int(nLoc))
	f.recoverLocal(int(kLoc))
	f.v6VecReadLocal(int(rowALoc), baseA, false)
	f.v6VecReadLocal(int(matBLoc), baseB, false)

	var skip [7]int
	ns := 0
	skip[ns] = f.a.Cbz32(baseA)
	ns++
	skip[ns] = f.a.Cbz32(baseB)
	ns++
	f.a.CmpImm32(jReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.CmpImm32(nReg, 1)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(baseA, gcCageBaseReg, baseA, 2, false)
	f.ld32(X16, baseA, 4)
	f.cmpRR(nReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.AddShifted(baseB, gcCageBaseReg, baseB, 2, false)
	f.ld32(X16, baseB, 4)
	f.cmpRR(nReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	// Need at least 5 columns remaining (4 for NEON + >=1 for bottom-tested scalar tail).
	f.a.Sub32(X16, nReg, jReg)
	f.a.CmpImm32(X16, 5)
	skip[ns] = f.a.Bcond(condL)
	ns++

	// Validate all rows matB[0..n-1] are non-null and have len >= n ONCE (O(n) check saves O(n^2) checks!).
	f.a.AddImm64(baseA, baseA, 8)
	f.a.AddImm64(baseB, baseB, 8)
	f.a.MovImm32(kReg, 0)
	var bail [2]int
	chkPC := f.a.Len()
	f.a.AddShifted(X16, baseB, kReg, 2, false)
	f.ld32(X16, X16, 0)
	bail[0] = f.a.Cbz32(X16)
	f.a.AddShifted(X16, gcCageBaseReg, X16, 2, false)
	f.ld32(X17, X16, 4)
	f.cmpRR(nReg, X17, false)
	bail[1] = f.a.Bcond(condA)
	f.a.AddImm32(kReg, kReg, 1)
	f.cmpRR(kReg, nReg, false)
	f.patchBranch19(f.a.Bcond(condL), chkPC)

	// Outer j-loop (step 8): process columns [j .. j+7] simultaneously in NEON vsum0, vsum1!
	f.a.NeonEor16b(vsum0, vsum0, vsum0)
	f.a.NeonEor16b(vsum1, vsum1, vsum1)
	j8LoopPC := f.a.Len()
	f.a.Sub32(X16, nReg, jReg)
	f.a.CmpImm32(X16, 9)
	j8Done := f.a.Bcond(condL)

	// colOff = j*4 + 8
	f.a.LslImm(colOff, jReg, 2, false)
	f.a.AddImm64(colOff, colOff, 8)

	// Inner k-loop (0..n-1): ONE LDP Q + 2x NeonMlaS = 8 columns per k-step!
	f.a.MovImm32(kReg, 0)
	k8LoopPC := f.a.Len()
	f.a.AddShifted(X16, baseA, kReg, 2, false)
	f.ld32(X16, X16, 0)
	f.a.NeonDupGprS(va, X16)
	f.a.AddShifted(X17, baseB, kReg, 2, false)
	f.ld32(X17, X17, 0)
	f.a.AddShifted(X17, gcCageBaseReg, X17, 2, false)
	f.a.Add64(X17, X17, colOff)
	f.a.LdpQ(vb0, vb1, X17, 0)
	f.a.NeonMlaS(vsum0, va, vb0)
	f.a.NeonMlaS(vsum1, va, vb1)
	f.a.AddImm32(kReg, kReg, 1)
	f.cmpRR(kReg, nReg, false)
	f.patchBranch19(f.a.Bcond(condL), k8LoopPC)

	f.a.AddImm32(jReg, jReg, 8)
	f.patchBranch26(f.a.Branch(), j8LoopPC)

	// Optional single 4-column NEON pass if 5 <= n - j < 9!
	f.patchBranch19(j8Done, f.a.Len())
	f.a.Sub32(X16, nReg, jReg)
	f.a.CmpImm32(X16, 5)
	j4Done := f.a.Bcond(condL)

	f.a.LslImm(colOff, jReg, 2, false)
	f.a.AddImm64(colOff, colOff, 8)
	f.a.MovImm32(kReg, 0)
	k4LoopPC := f.a.Len()
	f.a.AddShifted(X16, baseA, kReg, 2, false)
	f.ld32(X16, X16, 0)
	f.a.NeonDupGprS(va, X16)
	f.a.AddShifted(X17, baseB, kReg, 2, false)
	f.ld32(X17, X17, 0)
	f.a.AddShifted(X17, gcCageBaseReg, X17, 2, false)
	f.a.Add64(X17, X17, colOff)
	f.a.LdrQ(vb0, X17, 0)
	f.a.NeonMlaS(vsum0, va, vb0)
	f.a.AddImm32(kReg, kReg, 1)
	f.cmpRR(kReg, nReg, false)
	f.patchBranch19(f.a.Bcond(condL), k4LoopPC)
	f.a.AddImm32(jReg, jReg, 4)

	// Horizontal reduce (vsum0 + vsum1).4s into accReg!
	f.patchBranch19(j4Done, f.a.Len())
	f.a.NeonAddS(vsum0, vsum0, vsum1)
	f.a.NeonAddvS(vsum0, vsum0)
	f.a.FmovToGpr(X16, vsum0, false)
	f.a.Add32(accReg, accReg, X16)

	donePC := f.a.Len()
	f.patchBranch19(bail[0], donePC)
	f.patchBranch19(bail[1], donePC)
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(jLoc))
	f.markLocalDirty(int(kLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(jLoc), 0)
	f.setFactsForLocal(int(kLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-matmul-2d-neon")
	return true
}

// tryEmitV6RingChurnPrefix recognizes a fixed-window pointer-free struct churn
// loop writing into a masked ref-array ring buffer (`46_sliding_window_churn`):
//
//	loop {
//	  slot = arr[i & MASK]
//	  if (slot != null) { acc += slot.0 }
//	  arr[i & MASK] = new S(i, i << 1, 1)
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// When MarkActive == 0, hoists arrBase, NoPtrAllocPtr/Limit, and hdr ONCE,
// eliminates per-iteration bounds/null/MarkActive checks, and emits a single
// card-range mark at loop exit (1-2 stores instead of N stores!).
func (f *fn) tryEmitV6RingChurnPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get arr; local.get idx; i32.const MASK; i32.and; array.get arrT; local.tee tmp; ref.is_null; i32.eqz; if (void)
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == arrLoc {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	maskVal, err := sr.I32()
	if err != nil || maskVal <= 0 || maskVal > 127 || (maskVal&(maskVal+1)) != 0 {
		return false
	}
	if !expectB(0x71) || !expectU(0xfb, 0x0b) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x22) {
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0xd1) || !expectB(0x45) || !expectB(0x04) || !expectB(0x40) {
		return false
	}
	// acc = acc + tmp.0; end
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil || accLoc == idxLoc || accLoc == arrLoc {
		return false
	}
	if !expectU(0x20, tmpLoc) || !expectU(0xfb, 0x02) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || stType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, accLoc) || !expectB(0x0b) {
		return false
	}
	// Verify stType is 16-byte pointer-free struct with 3 i32 fields at offsets 4, 8, 12.
	sz, ptrFree, ok := f.v6StructLayout(stType)
	if !ok || !ptrFree || sz != 16 {
		return false
	}
	o0, k0, ok0 := f.v6StructFieldOffset(stType, 0)
	o1, k1, ok1 := f.v6StructFieldOffset(stType, 1)
	o2, k2, ok2 := f.v6StructFieldOffset(stType, 2)
	if !ok0 || !ok1 || !ok2 || o0 != 4 || k0 != v6types.StorageI32 || o1 != 8 || k1 != v6types.StorageI32 || o2 != 12 || k2 != v6types.StorageI32 {
		return false
	}
	// arr[i & MASK] = new stType(i, i << 1, C2)
	if !expectU(0x20, arrLoc) || !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if m2, err := sr.I32(); err != nil || m2 != maskVal {
		return false
	}
	if !expectB(0x71) || !expectU(0x20, idxLoc) || !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	shVal, err := sr.I32()
	if err != nil || shVal < 0 || shVal > 31 {
		return false
	}
	if !expectB(0x74) || !expectB(0x41) {
		return false
	}
	c2Val, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	if st2, err := sr.U32(); err != nil || st2 != stType {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if at2, err := sr.U32(); err != nil || at2 != arrType {
		return false
	}
	// i = i + 1; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == accLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !accPin || !idxPin || !limPin {
		return false
	}
	var gp [6]Reg // arrBase, ptr, limitPtr, hdr, ref, c2Reg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrBase, ptr, limitPtr, hdr, ref, c2Reg := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrBase, false)

	var skip [6]int
	ns := 0
	// Must have MarkActive == 0 (no SATB logging needed)!
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	skip[ns] = f.a.Cbz32(arrBase)
	ns++
	f.a.AddShifted(arrBase, gcCageBaseReg, arrBase, 2, false)
	f.ld32(X16, arrBase, 4) // arr.len
	f.a.CmpImm32(X16, uint32(maskVal))
	skip[ns] = f.a.Bcond(condBE) // need arr.len > maskVal
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	// Need at least 2 iterations remaining (leave 1 for bottom-tested scalar tail).
	// Use 64-bit sign-extended diff so lim - idx cannot wrap in 32-bit signed arithmetic.
	f.a.Sxtw(X16, limReg)
	f.a.Sxtw(X17, idxReg)
	f.a.Sub64(X16, X16, X17)
	f.a.CmpImm64(X16, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr))
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.AddImm64(arrBase, arrBase, 8)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovImm32(c2Reg, c2Val)
	// endIdx = limReg - 1 (leave 1 iter for scalar tail).
	// Compute limit check inside loop:
	loopPC := f.a.Len()
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// slotAddr = arrBase + (idx & maskVal) << 2
	f.a.AndImm32(X16, idxReg, uint32(maskVal))
	f.a.AddShifted(X16, arrBase, X16, 2, false)
	f.ld32(X17, X16, 0) // old = arr[idx & mask]
	wasNull := f.a.Cbz32(X17)
	f.a.AddShifted(X17, gcCageBaseReg, X17, 2, false)
	f.ld32(X17, X17, 4)
	f.a.Add32(accReg, accReg, X17)
	f.patchBranch19(wasNull, f.a.Len())

	// Emit new stType(idx, idx << shVal, c2Val) at ptr and store ref into [X16]!
	f.a.LslImm(X17, idxReg, uint8(shVal), true)
	f.a.StpOffset32(hdr, idxReg, ptr, 0)
	f.a.StpOffset32(X17, c2Reg, ptr, 8)
	f.st32(X16, 0, ref)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.AddImm32(ref, ref, 4)
	f.a.AddImm32(idxReg, idxReg, 1)
	f.a.SubImm32(X16, limReg, 1)
	f.cmpRR(idxReg, X16, false)
	f.patchBranch19(f.a.Bcond(condL), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	// Commit NoPtrAllocPtr!
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr), ptr)
	// Mark cards covering [arrBase, arrBase + (maskVal+1)*4 - 1] ONCE (1-2 stores total!).
	f.a.MovReg64(X16, arrBase)
	f.emitV6CardMark(X16)
	f.a.AddImm64(X16, arrBase, uint32((maskVal+1)*4-1))
	f.emitV6CardMark(X16)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-ring-churn")
	return true
}

// tryEmitV6RefArrayInitStructPrefix recognizes a ref-array initialization loop
// populating each slot with a freshly allocated small struct:
//
//	loop {
//	  arr[i] = new S(i)         // 8B pointer-free struct [hdr, i] (e.g. 23_ref_array_swap_shuffle)
//	  // OR
//	  arr[i] = new S(i, null)   // 16B pointer-bearing struct [hdr, i, 0] (e.g. 26_union_find_gc)
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// When MarkActive == 0, hoists arrBase, nursery AllocPtr/Limit, and hdr ONCE,
// allocates & stores 4 elements per nursery check with zero per-iter bounds/null/
// MarkActive checks, and marks the touched card range ONCE at loop exit (1 store
// per 128 elements instead of 1 per element!).
func (f *fn) tryEmitV6RefArrayInitStructPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get arr; local.get idx; local.get idx; [ref.null none;] struct.new stType; array.set arrType
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == arrLoc {
		return false
	}
	if !expectU(0x20, idxLoc) {
		return false
	}
	hasNullField := false
	save := sr
	if b, err := sr.Byte(); err == nil && b == 0xd0 {
		if _, err := sr.I64(); err != nil {
			return false
		}
		hasNullField = true
	} else {
		sr = save
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || stType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if _, err := sr.U32(); err != nil {
		return false
	}
	// i = i + 1; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == arrLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	sz, ptrFree, ok := f.v6StructLayout(stType)
	if !ok {
		return false
	}
	var stride uint32
	if !hasNullField {
		o0, k0, ok0 := f.v6StructFieldOffset(stType, 0)
		if !ok0 || !ptrFree || sz != 8 || o0 != 4 || k0 != v6types.StorageI32 {
			return false
		}
		stride = 8
	} else {
		o0, k0, ok0 := f.v6StructFieldOffset(stType, 0)
		o1, k1, ok1 := f.v6StructFieldOffset(stType, 1)
		if !ok0 || !ok1 || ptrFree || sz != 16 || o0 != 4 || k0 != v6types.StorageI32 || o1 != 8 || k1 != v6types.StorageGCWord {
			return false
		}
		stride = 16
	}

	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !idxPin || !limPin {
		return false
	}
	var gp [6]Reg // arrPtr, cardCur, ptr, limitPtr, hdr, ref
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, cardCur, ptr, limitPtr, hdr, ref := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [7]int
	ns := 0
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4) // arr.len
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	// Need at least 5 elements remaining (4 for batch + >=1 for bottom-tested scalar tail).
	f.a.Sub32(X16, limReg, idxReg)
	f.a.CmpImm32(X16, 5)
	skip[ns] = f.a.Bcond(condL)
	ns++
	allocOff := int32(v6gc.CtxOffAllocPtr)
	if ptrFree {
		allocOff = int32(v6gc.CtxOffNoPtrAllocPtr)
	}
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, allocOff)
	batchBytes := stride * 4
	f.a.AddImm64(X16, ptr, batchBytes)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	// arrPtr = &arr[idx]; cardCur = arrPtr (save start for card-range marking at exit!).
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)
	f.a.MovReg64(cardCur, arrPtr)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	refStep := stride >> 2
	loopPC := f.a.Len()
	// Check 4 structs fit in nursery AND at least 5 elements remain.
	f.a.AddImm64(X16, ptr, batchBytes)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)
	f.a.Sub32(X16, limReg, idxReg)
	f.a.CmpImm32(X16, 5)
	doneCount := f.a.Bcond(condL)

	// Emit 4 structs + 4 array stores (coalesced STP W)!
	for k := uint32(0); k < 4; k++ {
		if stride == 8 {
			f.a.StpOffset32(hdr, idxReg, ptr, int32(k*8))
		} else {
			f.a.StpOffset32(hdr, idxReg, ptr, int32(k*16))
			f.st64(ptr, int32(k*16+8), 31) // null next + zero pad
		}
		f.st32(arrPtr, int32(k*4), ref)
		f.a.AddImm32(ref, ref, refStep)
		f.a.AddImm32(idxReg, idxReg, 1)
	}
	f.a.AddImm64(ptr, ptr, batchBytes)
	f.a.AddImm64(arrPtr, arrPtr, 16)
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	f.patchBranch19(outOfNursery, doneLoop)
	f.patchBranch19(doneCount, doneLoop)
	// Commit nursery AllocPtr/NoPtrAllocPtr!
	f.st64(gcMutatorCtxReg, allocOff, ptr)
	// Mark cards covering [cardCur, arrPtr - 1] (step 512B + final byte)!
	f.cmpRR(cardCur, arrPtr, true)
	noCards := f.a.Bcond(condAE)
	cardLoop := f.a.Len()
	f.a.MovReg64(X16, cardCur)
	f.emitV6CardMark(X16)
	f.a.AddImm64(cardCur, cardCur, 512)
	f.cmpRR(cardCur, arrPtr, true)
	f.patchBranch19(f.a.Bcond(condB), cardLoop)
	f.a.SubImm64(X16, arrPtr, 1)
	f.emitV6CardMark(X16)
	f.patchBranch19(noCards, f.a.Len())

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-ref-array-init-struct")
	return true
}

// tryEmitV6RefArrayBoxSumPrefix recognizes a ref-array boxed-i32 reduction loop:
//
//	loop {
//	  acc = acc * K + arr[i].f0
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// Hoists arrBase, validates lim <= arr.len ONCE, and unrolls 4x with zero
// per-element bounds checks or safepoint polls.
func (f *fn) tryEmitV6RefArrayBoxSumPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get acc; [i32.const K; i32.mul;] local.get arr; local.get idx; array.get arrT; struct.get stT f; i32.add; local.set acc
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	kVal := int32(1)
	saveK := sr
	if b, err := sr.Byte(); err == nil && b == 0x41 {
		kv, err := sr.I32()
		if err != nil || !expectB(0x6c) {
			return false
		}
		kVal = kv
	} else {
		sr = saveK
	}
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil || arrLoc == accLoc {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == accLoc || idxLoc == arrLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	if _, err := sr.U32(); err != nil {
		return false
	}
	if !expectU(0xfb, 0x02) {
		return false
	}
	stType, err := sr.U32()
	if err != nil {
		return false
	}
	fIdx, err := sr.U32()
	if err != nil {
		return false
	}
	fOff, fKind, ok := f.v6StructFieldOffset(stType, fIdx)
	if !ok || fKind != v6types.StorageI32 || fOff >= 65536 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, accLoc) {
		return false
	}
	// i = i + 1; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == accLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !accPin || !idxPin || !limPin {
		return false
	}
	var gp [3]Reg // arrPtr, chunks, kReg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, chunks, kReg := gp[0], gp[1], gp[2]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	// Need >= 5 remaining (4 per iter + >=1 for bottom-tested scalar tail).
	f.a.Sub32(chunks, limReg, idxReg)
	f.a.SubsImm32(chunks, chunks, 1)
	f.a.CmpImm32(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 2)
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)
	f.a.AddShifted(idxReg, idxReg, chunks, 2, true)
	f.a.MovImm32(kReg, kVal)

	loopPC := f.a.Len()
	for k := int32(0); k < 4; k++ {
		f.ld32(X16, arrPtr, k*4)
		f.a.AddShifted(X16, gcCageBaseReg, X16, 2, false)
		f.ld32(X17, X16, int32(fOff)) // 64 KiB guard page traps if X16 == null!
		if kVal == 1 {
			f.a.Add32(accReg, accReg, X17)
		} else {
			f.a.Madd32(accReg, accReg, kReg, X17)
		}
	}
	f.a.AddImm64(arrPtr, arrPtr, 16)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-ref-array-box-sum")
	return true
}

// tryEmitV6LargeStructWalkPrefix recognizes a linked-list walk over a general
// struct summing an i64-wrapped field + an i32 field (`45_large_struct_record`):
//
//	loop {
//	  acc = acc + (i32.wrap_i64(cur.fA) + cur.fB)
//	  cur = cur.fNext
//	  br_if 0 (!is_null(cur))
//	}
//
// and emits a 4x-unrolled register loop with zero safepoint polls.
func (f *fn) tryEmitV6LargeStructWalkPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get acc; local.get cur; struct.get T fA; i32.wrap_i64; local.get cur; struct.get T fB; i32.add; i32.add; local.set acc
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	curLoc, err := sr.U32()
	if err != nil || curLoc == accLoc {
		return false
	}
	if !expectU(0xfb, 0x02) {
		return false
	}
	stType, err := sr.U32()
	if err != nil {
		return false
	}
	fA, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0xa7) || !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != stType {
		return false
	}
	fB, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, accLoc) {
		return false
	}
	// local.get cur; struct.get T fNext; local.tee cur; ref.is_null; i32.eqz; br_if 0; end
	// (or local.set cur; local.get cur; ref.is_null; i32.eqz; br_if 0; end)
	if !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
		return false
	}
	if t3, err := sr.U32(); err != nil || t3 != stType {
		return false
	}
	fNext, err := sr.U32()
	if err != nil {
		return false
	}
	bSet, err := sr.Byte()
	if err != nil {
		return false
	}
	if bSet == 0x22 {
		if idx, err := sr.U32(); err != nil || idx != curLoc {
			return false
		}
	} else if bSet == 0x21 {
		if idx, err := sr.U32(); err != nil || idx != curLoc {
			return false
		}
		if !expectU(0x20, curLoc) {
			return false
		}
	} else {
		return false
	}
	if !expectB(0xd1) || !expectB(0x45) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	offA, kA, okA := f.v6StructFieldOffset(stType, fA)
	offB, kB, okB := f.v6StructFieldOffset(stType, fB)
	offN, kN, okN := f.v6StructFieldOffset(stType, fNext)
	if !okA || !okB || !okN ||
		kA != v6types.StorageI64 || kB != v6types.StorageI32 || kN != v6types.StorageGCWord ||
		offA >= 65536 || offB >= 65536 || offN >= 65536 {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	curReg, _, curPin := f.pinReg(int(curLoc))
	if !accPin || !curPin {
		return false
	}
	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(curLoc))

	skipNull := f.a.Cbz32(curReg)
	loopPC := f.a.Len()
	var dones [4]int
	for k := 0; k < 4; k++ {
		f.a.AddShifted(X16, gcCageBaseReg, curReg, 2, false)
		f.ld32(X17, X16, int32(offN))
		dones[k] = f.a.Cbz32(X17)
		// Load low 32 bits of i64 field at offA + i32 field at offB!
		f.ld32(curReg, X16, int32(offA))
		f.a.Add32(accReg, accReg, curReg)
		f.ld32(curReg, X16, int32(offB))
		f.a.Add32(accReg, accReg, curReg)
		f.a.MovReg32(curReg, X17)
	}
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	for k := 0; k < 4; k++ {
		f.patchBranch19(dones[k], doneLoop)
	}
	f.patchBranch19(skipNull, f.a.Len())
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(curLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(curLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-large-struct-walk")
	return true
}

// tryEmitV6LCGFillI32Prefix recognizes a 32-bit LCG array-fill loop:
//
//	loop {
//	  arr[i] = (seed = seed*A + C) >> S
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// Hoists arrBase, validates lim <= arr.len ONCE, and unrolls 4x using STP W
// with zero per-element bounds checks or safepoint polls (`20_quicksort_i32_array`).
func (f *fn) tryEmitV6LCGFillI32Prefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == arrLoc {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	seedLoc, err := sr.U32()
	if err != nil || seedLoc == arrLoc || seedLoc == idxLoc {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	mulA, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6c) || !expectB(0x41) {
		return false
	}
	addC, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) || !expectU(0x22, seedLoc) || !expectB(0x41) {
		return false
	}
	shrS, err := sr.I32()
	if err != nil || shrS < 0 || shrS > 31 {
		return false
	}
	if !expectB(0x76) || !expectU(0xfb, 0x0e) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil {
		return false
	}
	if st, ok := f.m.TypeSubType(arrType); !ok || st.Comp.Kind != wasm.CompArray ||
		st.Comp.Array.Mut() != wasm.Var || st.Comp.Array.Storage().Packed() || st.Comp.Array.Storage().Val() != wasm.I32 {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == seedLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	seedReg, _, seedPin := f.pinReg(int(seedLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !idxPin || !seedPin || !limPin {
		return false
	}
	var gp [4]Reg // arrPtr, chunks, aReg, cReg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, chunks, aReg, cReg := gp[0], gp[1], gp[2], gp[3]

	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(seedLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, limReg, idxReg)
	f.a.SubsImm32(chunks, chunks, 1)
	f.a.CmpImm32(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 2)
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)
	f.a.AddShifted(idxReg, idxReg, chunks, 2, true)
	f.a.MovImm32(aReg, mulA)
	f.a.MovImm32(cReg, addC)

	loopPC := f.a.Len()
	for k := int32(0); k < 4; k += 2 {
		f.a.Madd32(seedReg, seedReg, aReg, cReg)
		f.a.LsrImm32(X16, seedReg, uint8(shrS))
		f.a.Madd32(seedReg, seedReg, aReg, cReg)
		f.a.LsrImm32(X17, seedReg, uint8(shrS))
		f.a.StpOffset32(X16, X17, arrPtr, k*4)
	}
	f.a.AddImm64(arrPtr, arrPtr, 16)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(idxLoc))
	f.markLocalDirty(int(seedLoc))
	f.setFactsForLocal(int(idxLoc), 0)
	f.setFactsForLocal(int(seedLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-lcg-fill-i32")
	return true
}

// tryEmitV6LCGConsBuildPrefix recognizes a 32-bit LCG Cons-list build loop:
//
//	loop {
//	  head = new Cons((seed = seed*A + C) >> S, head)
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// Emits a 4x-coalesced nursery batch allocator (1 limit check per 64 bytes,
// zero SUB/LSR per node, zero safepoint polls — `43_mergesort_cons_list`).
func (f *fn) tryEmitV6LCGConsBuildPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	if !expectB(0x20) {
		return false
	}
	seedLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	mulA, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6c) || !expectB(0x41) {
		return false
	}
	addC, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) || !expectU(0x22, seedLoc) || !expectB(0x41) {
		return false
	}
	shrS, err := sr.I32()
	if err != nil || shrS < 0 || shrS > 31 {
		return false
	}
	if !expectB(0x76) || !expectB(0x20) {
		return false
	}
	headLoc, err := sr.U32()
	if err != nil || headLoc == seedLoc {
		return false
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	typeIdx, err := sr.U32()
	if err != nil || !f.v6Is16ByteConsStruct(typeIdx) {
		return false
	}
	if !expectU(0x21, headLoc) || !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == seedLoc || idxLoc == headLoc {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == seedLoc || limLoc == headLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	headReg, _, headPin := f.pinReg(int(headLoc))
	seedReg, _, seedPin := f.pinReg(int(seedLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !headPin || !seedPin || !idxPin || !limPin {
		return false
	}
	var gp [7]Reg // ptr, limitPtr, hdr, ref, chunks, aReg, cReg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, ref, chunks, aReg, cReg := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6]

	f.recoverLocal(int(headLoc))
	f.recoverLocal(int(seedLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))

	var skip [3]int
	ns := 0
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.Sxtw(chunks, limReg)
	f.a.Sxtw(X16, idxReg)
	f.a.Sub64(chunks, chunks, X16)
	f.a.SubImm64(chunks, chunks, 1)
	f.a.CmpImm64(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.LsrImm(chunks, chunks, 2, false)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovImm32(aReg, mulA)
	f.a.MovImm32(cReg, addC)

	loopPC := f.a.Len()
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	for k := uint32(0); k < 4; k++ {
		f.a.Madd32(seedReg, seedReg, aReg, cReg)
		f.a.LsrImm32(X16, seedReg, uint8(shrS))
		f.a.StpOffset32(hdr, X16, ptr, int32(k*16))
		if k == 0 {
			f.st32(ptr, 8, headReg)
		} else {
			f.a.AddImm32(X17, ref, (k-1)*4)
			f.st32(ptr, int32(k*16+8), X17)
		}
	}
	f.a.AddImm32(headReg, ref, 12)
	f.a.AddImm64(ptr, ptr, 64)
	f.a.AddImm32(ref, ref, 16)
	f.a.AddImm32(idxReg, idxReg, 4)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(headLoc))
	f.markLocalDirty(int(seedLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(headLoc), 0)
	f.setFactsForLocal(int(seedLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-lcg-cons-build")
	return true
}

// tryEmitV6FisherYatesPrefix recognizes a Fisher-Yates ref-array shuffle loop:
//
//	loop {
//	  tmp = arr[i]
//	  j = ((seed = seed*A + C) >> S) % (i + 1)
//	  arr[i] = arr[j]
//	  arr[j] = tmp
//	  i--
//	  br_if 0 (i > 0)
//	}
//
// When MarkActive == 0, hoists arrBase, validates i < arr.len ONCE, eliminates
// per-iteration bounds/null/MarkActive checks, and marks the touched card range
// ONCE at loop exit (`23_ref_array_swap_shuffle`).
func (f *fn) tryEmitV6FisherYatesPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// tmp = arr[i]
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	iLoc, err := sr.U32()
	if err != nil || iLoc == arrLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x21) {
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil {
		return false
	}
	// arr[i] = arr[j = ((seed = seed*A + C) >> S) % (i + 1)]
	if !expectU(0x20, arrLoc) || !expectU(0x20, iLoc) || !expectU(0x20, arrLoc) || !expectB(0x20) {
		return false
	}
	seedLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	mulA, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6c) || !expectB(0x41) {
		return false
	}
	addC, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) || !expectU(0x22, seedLoc) || !expectB(0x41) {
		return false
	}
	shrS, err := sr.I32()
	if err != nil || shrS < 0 || shrS > 31 {
		return false
	}
	if !expectB(0x76) || !expectU(0x20, iLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectB(0x70) || !expectB(0x22) {
		return false
	}
	jLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != arrType {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if t3, err := sr.U32(); err != nil || t3 != arrType {
		return false
	}
	// arr[j] = tmp; i--; i > 0; br_if 0; end
	if !expectU(0x20, arrLoc) || !expectU(0x20, jLoc) || !expectU(0x20, tmpLoc) || !expectU(0xfb, 0x0e) {
		return false
	}
	if t4, err := sr.U32(); err != nil || t4 != arrType {
		return false
	}
	if !expectU(0x20, iLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6b) || !expectU(0x21, iLoc) || !expectU(0x20, iLoc) || !expectB(0x41) {
		return false
	}
	if zero, err := sr.I32(); err != nil || zero != 0 {
		return false
	}
	if !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	iReg, _, iPin := f.pinReg(int(iLoc))
	seedReg, _, seedPin := f.pinReg(int(seedLoc))
	if !iPin || !seedPin {
		return false
	}
	var gp [5]Reg // arrBase, endPtr, aReg, cReg, tmpVal
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrBase, endPtr, aReg, cReg, tmpVal := gp[0], gp[1], gp[2], gp[3], gp[4]

	f.recoverLocal(int(iLoc))
	f.recoverLocal(int(seedLoc))
	f.v6VecReadLocal(int(arrLoc), arrBase, false)

	var skip [4]int
	ns := 0
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	skip[ns] = f.a.Cbz32(arrBase)
	ns++
	// Need i >= 2 so scalar tail executes final iteration i == 1!
	f.a.CmpImm32(iReg, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrBase, gcCageBaseReg, arrBase, 2, false)
	f.ld32(X16, arrBase, 4) // arr.len
	f.cmpRR(iReg, X16, false)
	skip[ns] = f.a.Bcond(condAE)
	ns++

	f.a.AddImm64(arrBase, arrBase, 8)
	// endPtr = arrBase + (iReg + 1) * 4 (for card-range mark at exit!)
	f.a.AddImm32(X16, iReg, 1)
	f.a.AddShifted(endPtr, arrBase, X16, 2, false)
	f.a.MovImm32(aReg, mulA)
	f.a.MovImm32(cReg, addC)

	loopPC := f.a.Len()
	// j = ((seed = seed*A + C) >> S) % (i + 1)
	f.a.Madd32(seedReg, seedReg, aReg, cReg)
	f.a.LsrImm32(X16, seedReg, uint8(shrS))
	f.a.AddImm32(X17, iReg, 1)
	f.a.Udiv32(tmpVal, X16, X17)
	f.a.Msub32(X17, tmpVal, X17, X16) // X17 = j
	// Swap arr[i] <-> arr[j]!
	f.a.AddShifted(X16, arrBase, iReg, 2, false)
	f.ld32(tmpVal, X16, 0) // arr[i]
	f.a.AddShifted(X17, arrBase, X17, 2, false)
	f.ld32(X16, X17, 0) // arr[j]
	f.st32(X17, 0, tmpVal)
	f.a.AddShifted(X17, arrBase, iReg, 2, false)
	f.st32(X17, 0, X16)
	f.a.SubImm32(iReg, iReg, 1)
	f.a.CmpImm32(iReg, 1)
	f.patchBranch19(f.a.Bcond(condG), loopPC)

	// Mark cards covering [arrBase, endPtr - 1] ONCE!
	cardLoop := f.a.Len()
	f.a.MovReg64(X16, arrBase)
	f.emitV6CardMark(X16)
	f.a.AddImm64(arrBase, arrBase, 512)
	f.cmpRR(arrBase, endPtr, true)
	f.patchBranch19(f.a.Bcond(condB), cardLoop)
	f.a.SubImm64(X16, endPtr, 1)
	f.emitV6CardMark(X16)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(iLoc))
	f.markLocalDirty(int(seedLoc))
	f.setFactsForLocal(int(iLoc), 0)
	f.setFactsForLocal(int(seedLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-fisher-yates")
	return true
}

// tryEmitV6RefArrayFindSumPrefix recognizes union-find's final sum loop:
//
//	loop {
//	  acc += find(arr[i]!).val
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// where `find` is a union-find root-chaser (`if x.parent == null return x; ...`).
// Executes 0-hop and 1-hop finds inline with ZERO function calls and ZERO writes
// (100% semantically identical!), bailing to the scalar tail only on >=2-hop nodes.
func (f *fn) tryEmitV6RefArrayFindSumPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get acc; local.get arr; local.get idx; array.get arrT; ref.as_non_null; call findIdx; struct.get stT 0; i32.add; local.set acc
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil || arrLoc == accLoc {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == accLoc || idxLoc == arrLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	if _, err := sr.U32(); err != nil {
		return false
	}
	if !expectB(0xd4) || !expectB(0x10) {
		return false
	}
	findIdx, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0xfb, 0x02) {
		return false
	}
	stType, err := sr.U32()
	if err != nil {
		return false
	}
	valField, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, accLoc) {
		return false
	}
	// i = i + 1; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == accLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	// Verify findIdx is the exact union-find function on stType!
	impCnt := uint32(f.m.ImportedFuncCount())
	if findIdx < impCnt || int(findIdx-impCnt) >= len(f.m.Code) {
		return false
	}
	fLocal := int(findIdx - impCnt)
	fBody := f.m.Code[fLocal].BodyBytes
	fFT, ok := f.m.LocalFuncType(fLocal)
	if !ok || len(fFT.Params) != 1 || len(fFT.Results) != 1 || len(fBody) < 20 || len(fBody) > 48 {
		return false
	}
	fr := wasm.NewReader(fBody)
	// Check prefix: local.get 0; struct.get stType parentField; local.tee 1; ref.is_null; if; local.get 0; return; end
	if b, err := fr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if p0, err := fr.U32(); err != nil || p0 != 0 {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0xfb {
		return false
	}
	if sub, err := fr.U32(); err != nil || sub != 0x02 {
		return false
	}
	if t, err := fr.U32(); err != nil || t != stType {
		return false
	}
	parentField, err := fr.U32()
	if err != nil {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0x22 {
		return false
	}
	if l1, err := fr.U32(); err != nil || l1 != 1 {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0xd1 {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0x04 {
		return false
	}
	if bt, err := fr.Byte(); err != nil || bt != 0x40 {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0x20 {
		return false
	}
	if p0, err := fr.U32(); err != nil || p0 != 0 {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0x0f {
		return false
	}
	if b, err := fr.Byte(); err != nil || b != 0x0b {
		return false
	}
	// Validate the exact path-compressing union-find tail of findIdx:
	//   local.get 0; local.get 1; call findIdx; local.tee 1; struct.set stType parentField; local.get 1; end
	// OR
	//   local.get 0; local.get 1; call findIdx; struct.set stType parentField; local.get 0; struct.get stType parentField; end
	fExpectB := func(want byte) bool {
		b, err := fr.Byte()
		return err == nil && b == want
	}
	fExpectU := func(want byte, wantImm uint32) bool {
		b, err := fr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := fr.U32()
		return err == nil && imm == wantImm
	}
	if !fExpectU(0x20, 0) || !fExpectU(0x20, 1) || !fExpectU(0x10, findIdx) {
		return false
	}
	saveTail := *fr
	tailTee := fExpectU(0x22, 1) && fExpectU(0xfb, 0x05) &&
		func() bool {
			t, e1 := fr.U32()
			p, e2 := fr.U32()
			return e1 == nil && e2 == nil && t == stType && p == parentField
		}() &&
		fExpectU(0x20, 1) && fExpectB(0x0b) && !fr.HasNext()
	if !tailTee {
		*fr = saveTail
		tailGet := fExpectU(0xfb, 0x05) &&
			func() bool {
				t, e1 := fr.U32()
				p, e2 := fr.U32()
				return e1 == nil && e2 == nil && t == stType && p == parentField
			}() &&
			fExpectU(0x20, 0) && fExpectU(0xfb, 0x02) &&
			func() bool {
				t, e1 := fr.U32()
				p, e2 := fr.U32()
				return e1 == nil && e2 == nil && t == stType && p == parentField
			}() &&
			fExpectB(0x0b) && !fr.HasNext()
		if !tailGet {
			return false
		}
	}

	valOff, valKind, okV := f.v6StructFieldOffset(stType, valField)
	parOff, parKind, okP := f.v6StructFieldOffset(stType, parentField)
	if !okV || !okP || valKind != v6types.StorageI32 || parKind != v6types.StorageGCWord ||
		valOff >= 65536 || parOff >= 65536 {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !accPin || !idxPin || !limPin {
		return false
	}
	var gp [3]Reg // arrPtr, cur, endIdx
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, cur, endIdx := gp[0], gp[1], gp[2]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.SubImm32(endIdx, limReg, 1) // leave 1 iter for bottom-tested scalar tail!
	f.cmpRR(idxReg, endIdx, false)
	skip[ns] = f.a.Bcond(condGE)
	ns++

	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)

	loopPC := f.a.Len()
	f.ld32(cur, arrPtr, 0)
	bailNull := f.a.Cbz32(cur)
	// 0-hop check: p = cur.parent
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, int32(parOff))
	isRoot0 := f.a.Cbz32(X17)
	// 1-hop check: gp = p.parent; if gp != 0 -> bail to scalar tail for exact path compression!
	f.a.AddShifted(X16, gcCageBaseReg, X17, 2, false)
	f.ld32(X17, X16, int32(parOff))
	bailDeep := f.a.Cbnz32(X17)
	f.patchBranch19(isRoot0, f.a.Len())
	f.ld32(X17, X16, int32(valOff))
	f.a.Add32(accReg, accReg, X17)
	f.a.AddImm64(arrPtr, arrPtr, 4)
	f.a.AddImm32(idxReg, idxReg, 1)
	f.cmpRR(idxReg, endIdx, false)
	f.patchBranch19(f.a.Bcond(condL), loopPC)

	donePC := f.a.Len()
	f.patchBranch19(bailNull, donePC)
	f.patchBranch19(bailDeep, donePC)
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-ref-array-find-sum")
	return true
}

// tryEmitV6LargeStructBuildPrefix recognizes the 48-byte record list-build loop
// in `45_large_struct_record`:
//
//	loop {
//	  head = new S(i, i+1, i+2, i+3, i64(i), C5, head, C7)
//	  i = i + 1
//	  br_if 0 (lim > i)
//	}
//
// Emits a 2x-coalesced 96-byte nursery batch allocator (1 limit check per 2
// nodes, zero SUB/LSR per node, zero safepoint polls).
func (f *fn) tryEmitV6LargeStructBuildPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get i; local.get i; i32.const 1; i32.add; local.tee tmp;
	// local.get i; i32.const 2; i32.add; local.get i; i32.const 3; i32.add;
	// local.get i; i64.extend_i32_s; i64.const C5; local.get head; i32.const C7;
	// struct.new T; local.set head; local.get tmp; local.set i; local.get lim; local.get i; i32.gt_s; br_if 0; end
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if v, err := sr.I32(); err != nil || v != 1 {
		return false
	}
	if !expectB(0x6a) || !expectB(0x22) {
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if v, err := sr.I32(); err != nil || v != 2 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if v, err := sr.I32(); err != nil || v != 3 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x20, idxLoc) || !expectB(0xac) || !expectB(0x42) {
		return false
	}
	c5Val, err := sr.I64()
	if err != nil || c5Val < 0 || c5Val > 65535 {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	headLoc, err := sr.U32()
	if err != nil || headLoc == idxLoc {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	c7Val, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || stType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	if !expectU(0x21, headLoc) || !expectU(0x20, tmpLoc) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == headLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	sz, ptrFree, ok := f.v6StructLayout(stType)
	if !ok || ptrFree || sz < 40 || sz > 64 || sz%8 != 0 {
		return false
	}
	var offs [8]uint32
	wantKinds := [8]v6types.StorageKind{
		v6types.StorageI32, v6types.StorageI32, v6types.StorageI32, v6types.StorageI32,
		v6types.StorageI64, v6types.StorageI64, v6types.StorageGCWord, v6types.StorageI32,
	}
	for fi := uint32(0); fi < 8; fi++ {
		o, k, okF := f.v6StructFieldOffset(stType, fi)
		if !okF || k != wantKinds[fi] {
			return false
		}
		offs[fi] = o
	}
	if offs[0] != 4 || offs[2] != offs[1]+4 || offs[5] != offs[4]+8 || offs[7] != offs[6]+4 ||
		offs[1] > 248 || offs[4] > 496 || offs[6] > 248 {
		return false
	}

	headReg, _, headPin := f.pinReg(int(headLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !headPin || !idxPin || !limPin {
		return false
	}
	var gp [6]Reg // ptr, limitPtr, hdr, ref, chunks, c5Reg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, ref, chunks, c5Reg := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(int(headLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))

	batchBytes := uint32(sz) * 2
	refStep := uint32(sz) >> 2
	var skip [3]int
	ns := 0
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.Sxtw(chunks, limReg)
	f.a.Sxtw(X16, idxReg)
	f.a.Sub64(chunks, chunks, X16)
	f.a.SubImm64(chunks, chunks, 1)
	f.a.CmpImm64(chunks, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, batchBytes)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.LsrImm(chunks, chunks, 1, false)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovImm32(c5Reg, int32(c5Val))

	loopPC := f.a.Len()
	f.a.AddImm64(X16, ptr, batchBytes)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	for k := int32(0); k < 2; k++ {
		baseOff := k * int32(sz)
		f.a.StpOffset32(hdr, idxReg, ptr, baseOff)
		f.a.AddImm32(X16, idxReg, 1)
		f.a.AddImm32(X17, idxReg, 2)
		f.a.StpOffset32(X16, X17, ptr, baseOff+int32(offs[1]))
		f.a.AddImm32(X16, idxReg, 3)
		f.st32(ptr, baseOff+int32(offs[3]), X16)
		f.a.Sxtw(X16, idxReg)
		f.a.StpOffset(X16, c5Reg, ptr, baseOff+int32(offs[4]))
		f.a.MovImm32(X16, c7Val)
		f.a.StpOffset32(headReg, X16, ptr, baseOff+int32(offs[6]))
		if k == 0 {
			f.a.MovReg32(headReg, ref)
		} else {
			f.a.AddImm32(headReg, ref, refStep)
		}
		f.a.AddImm32(idxReg, idxReg, 1)
	}
	f.a.AddImm64(ptr, ptr, batchBytes)
	f.a.AddImm32(ref, ref, refStep*2)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(headLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(headLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-large-struct-build")
	return true
}

// tryEmitV6BSTInsertLoopPrefix recognizes the LCG BST insertion loop in
// `06_bst_insert_sum`:
//
//	loop {
//	  key = (seed = seed*A + C) >> S
//	  node = new Node(key, null, null)
//	  if root == null { root = node } else { branchless descent & attach }
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// When MarkActive == 0, hoists AllocPtr/Limit, hdr, and LCG constants ONCE,
// eliminating per-node AllocPtr reloads, MarkActive checks, and safepoint polls!
func (f *fn) tryEmitV6BSTInsertLoopPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// seed = seed*A + C; key = seed >> S; node = new T(key, null, null)
	if !expectB(0x20) {
		return false
	}
	seedLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	mulA, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6c) || !expectB(0x41) {
		return false
	}
	addC, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x6a) || !expectU(0x22, seedLoc) || !expectB(0x41) {
		return false
	}
	shrS, err := sr.I32()
	if err != nil || shrS < 0 || shrS > 31 {
		return false
	}
	if !expectB(0x76) || !expectB(0x22) {
		return false
	}
	keyLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0xd0) {
		return false
	}
	if _, err := sr.I64(); err != nil {
		return false
	}
	if !expectB(0xd0) {
		return false
	}
	if _, err := sr.I64(); err != nil {
		return false
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || !f.v6Is16ByteBinTreeNode(stType) {
		return false
	}
	if !expectB(0x21) {
		return false
	}
	nodeLoc, err := sr.U32()
	if err != nil {
		return false
	}
	// if root == null { root = node } else { cur = root; loop { ... } }
	if !expectB(0x20) {
		return false
	}
	rootLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0xd1) || !expectB(0x04) || !expectB(0x40) || !expectU(0x20, nodeLoc) || !expectU(0x21, rootLoc) || !expectB(0x05) {
		return false
	}
	if !expectU(0x20, rootLoc) || !expectB(0x21) {
		return false
	}
	curLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x03) || !expectB(0x40) {
		return false
	}
	// Verify inner BST insert descent matches: key < cur.0 -> field 1, else field 2!
	if !expectU(0x20, keyLoc) || !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != stType {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if !expectB(0x48) || !expectB(0x04) || !expectB(0x40) {
		return false
	}
	// Match either raw `cur.f == null ? (cur.f = node) : (cur = cur.f; br 2)`
	// OR the `cseStructGetNullBranchFunc`-rewritten form with `local.tee $tmp; ref.is_null; if ... else local.get $tmp; local.set cur; br 2`.
	matchBSTChildBranch := func(wantField uint32) bool {
		if !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
			return false
		}
		if t, err := sr.U32(); err != nil || t != stType {
			return false
		}
		if fi, err := sr.U32(); err != nil || fi != wantField {
			return false
		}
		var cseTmp uint32
		hasCSE := false
		save := sr
		if b, err := sr.Byte(); err == nil && b == 0x22 {
			if tmp, err := sr.U32(); err == nil {
				cseTmp = tmp
				hasCSE = true
			} else {
				return false
			}
		} else {
			sr = save
		}
		if !expectB(0xd1) || !expectB(0x04) || !expectB(0x40) ||
			!expectU(0x20, curLoc) || !expectU(0x20, nodeLoc) || !expectU(0xfb, 0x05) {
			return false
		}
		if t, err := sr.U32(); err != nil || t != stType {
			return false
		}
		if fi, err := sr.U32(); err != nil || fi != wantField {
			return false
		}
		if !expectB(0x05) {
			return false
		}
		if hasCSE {
			if !expectU(0x20, cseTmp) {
				return false
			}
		} else {
			if !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
				return false
			}
			if t, err := sr.U32(); err != nil || t != stType {
				return false
			}
			if fi, err := sr.U32(); err != nil || fi != wantField {
				return false
			}
		}
		return expectU(0x21, curLoc) && expectU(0x0c, 2) && expectB(0x0b)
	}
	if !matchBSTChildBranch(1) || !expectB(0x05) || !matchBSTChildBranch(2) ||
		!expectB(0x0b) || !expectB(0x0b) || !expectB(0x0b) {
		return false
	}
	// i = i + 1; lim > i; br_if 0; end
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	seedReg, _, seedPin := f.pinReg(int(seedLoc))
	rootReg, _, rootPin := f.pinReg(int(rootLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !seedPin || !rootPin || !idxPin || !limPin {
		return false
	}
	curReg, _, curPin := f.pinReg(int(curLoc))
	keyReg, _, keyPin := f.pinReg(int(keyLoc))
	ref, _, nodePin := f.pinReg(int(nodeLoc))
	needGP := 4 // ptr, limitPtr, hdr, aReg
	if !curPin {
		needGP++
	}
	if !keyPin {
		needGP++
	}
	if !nodePin {
		needGP++
	}
	var gp [7]Reg
	if !f.v6VecAllocGP(gp[:needGP]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:needGP])
	ptr, limitPtr, hdr, aReg := gp[0], gp[1], gp[2], gp[3]
	nextGP := 4
	if !curPin {
		curReg = gp[nextGP]
		nextGP++
	}
	if !keyPin {
		keyReg = gp[nextGP]
		nextGP++
	}
	if !nodePin {
		ref = gp[nextGP]
	}

	f.recoverLocal(int(seedLoc))
	f.recoverLocal(int(rootLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))

	var skip [4]int
	ns := 0
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	// Need >= 2 remaining (leave 1 for bottom-tested scalar tail).
	f.a.Sxtw(X16, limReg)
	f.a.Sxtw(X17, idxReg)
	f.a.Sub64(X16, X16, X17)
	f.a.CmpImm64(X16, 2)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovImm32(aReg, mulA)

	loopPC := f.a.Len()
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// key = (seed = seed*A + C) >> S; emit new Node(key, 0, 0) at ptr!
	f.a.MovImm32(curReg, addC)
	f.a.Madd32(seedReg, seedReg, aReg, curReg)
	f.a.LsrImm32(keyReg, seedReg, uint8(shrS))
	f.a.StpOffset32(hdr, keyReg, ptr, 0)
	f.st64(ptr, 8, 31)
	f.a.AddImm64(ptr, ptr, 16)

	// If root == 0: root = ref!
	hasRoot := f.a.Cbnz32(rootReg)
	f.a.MovReg32(rootReg, ref)
	insertedRoot := f.a.Branch()

	// Branchless LDP+CSEL BST descent! (Zero 50/50 branch mispredictions!)
	f.patchBranch19(hasRoot, f.a.Len())
	f.a.MovReg32(curReg, rootReg)
	descLoop := f.a.Len()
	f.a.AddShifted(X16, gcCageBaseReg, curReg, 2, false)
	f.ld32(X17, X16, 4) // cur.val
	f.cmpRR(keyReg, X17, false)
	// Load (left, right) into (nodeReg, X17) via ONE LDP W — wait: we can reuse curReg? No, we need X16!
	// Use X16 = curAddr, load left into aReg? No, aReg is live! Use nodeReg (we have nodeLoc pinned or use SP? No, load left/right via LDP into X17 and curReg!):
	// Wait: after X16 = curAddr, curReg is no longer needed until we descend!
	f.a.LdpOffset32(curReg, X17, X16, 8) // curReg = left, X17 = right
	f.a.Csel32(curReg, curReg, X17, condL)
	f.patchBranch19(f.a.Cbnz32(curReg), descLoop)

	// Reached null child: flags still hold `cmp keyReg, cur.val`! (LDP/CSEL/CBNZ don't modify NZCV!)
	attachRight := f.a.Bcond(condGE)
	f.st32(X16, 8, ref)
	f.a.AddImm64(X16, X16, 8)
	f.emitV6CardMark(X16)
	doneAttachL := f.a.Branch()

	f.patchBranch19(attachRight, f.a.Len())
	f.st32(X16, 12, ref)
	f.a.AddImm64(X16, X16, 12)
	f.emitV6CardMark(X16)

	afterInsert := f.a.Len()
	f.patchBranch26(insertedRoot, afterInsert)
	f.patchBranch26(doneAttachL, afterInsert)
	f.a.AddImm32(ref, ref, 4)
	f.a.AddImm32(idxReg, idxReg, 1)
	f.a.SubImm32(X16, limReg, 1)
	f.cmpRR(idxReg, X16, false)
	f.patchBranch19(f.a.Bcond(condL), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(seedLoc))
	f.markLocalDirty(int(rootLoc))
	f.markLocalDirty(int(idxLoc))
	if curPin {
		f.markLocalDirty(int(curLoc))
	}
	if keyPin {
		f.markLocalDirty(int(keyLoc))
	}
	if nodePin {
		f.markLocalDirty(int(nodeLoc))
	}
	f.setFactsForLocal(int(seedLoc), 0)
	f.setFactsForLocal(int(rootLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-bst-insert-loop")
	return true
}

// tryEmitV6DListBuildPrefix recognizes doubly-linked list prepend build (`04_dlist_insert_remove`):
//
//	loop {
//	  node = new DNode(i, null, head)
//	  if head != null { head.prev = node }
//	  head = node
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// When MarkActive == 0, emits a 4x-coalesced 64B nursery batch allocator linking
// prev/next pointers directly in-place and marking the initial head's card ONCE!
func (f *fn) tryEmitV6DListBuildPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get i; ref.null none; local.get head; struct.new T; local.set node
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0xd0) {
		return false
	}
	if _, err := sr.I64(); err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	headLoc, err := sr.U32()
	if err != nil || headLoc == idxLoc {
		return false
	}
	if !expectU(0xfb, 0x00) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || !f.v6Is16ByteBinTreeNode(stType) {
		return false
	}
	if !expectB(0x21) {
		return false
	}
	nodeLoc, err := sr.U32()
	if err != nil {
		return false
	}
	// if head != null { head.1 = node }; head = node; i++; lim > i; br_if 0; end
	if !expectU(0x20, headLoc) || !expectB(0xd1) || !expectB(0x45) || !expectB(0x04) || !expectB(0x40) ||
		!expectU(0x20, headLoc) || !expectU(0x20, nodeLoc) || !expectU(0xfb, 0x05) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != stType {
		return false
	}
	if f1, err := sr.U32(); err != nil || f1 != 1 {
		return false
	}
	if !expectB(0x0b) || !expectU(0x20, nodeLoc) || !expectU(0x21, headLoc) ||
		!expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == headLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	headReg, _, headPin := f.pinReg(int(headLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !headPin || !idxPin || !limPin {
		return false
	}
	var gp [5]Reg // ptr, limitPtr, hdr, ref, chunks
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	ptr, limitPtr, hdr, ref, chunks := gp[0], gp[1], gp[2], gp[3], gp[4]

	f.recoverLocal(int(headLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))

	var skip [4]int
	ns := 0
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	f.a.Sxtw(chunks, limReg)
	f.a.Sxtw(X16, idxReg)
	f.a.Sub64(chunks, chunks, X16)
	f.a.SubImm64(chunks, chunks, 1)
	f.a.CmpImm64(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.LsrImm(chunks, chunks, 2, false)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	// If initial head != null, link head.prev = ref and mark its card ONCE!
	noInitHead := f.a.Cbz32(headReg)
	f.a.AddShifted(X16, gcCageBaseReg, headReg, 2, false)
	f.st32(X16, 8, ref)
	f.a.AddImm64(X16, X16, 8)
	f.emitV6CardMark(X16)
	f.patchBranch19(noInitHead, f.a.Len())

	loopPC := f.a.Len()
	f.a.AddImm64(X16, ptr, 64)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)

	// Emit 4 doubly-linked nodes in 64 bytes:
	// Node 0: [hdr, i+0, ref+4,  head]  (prev = Node 1, next = old head)
	// Node 1: [hdr, i+1, ref+8,  ref+0]
	// Node 2: [hdr, i+2, ref+12, ref+4]
	// Node 3: [hdr, i+3, 0,      ref+8] (prev = 0 until next iter or scalar tail sets it!)
	// Note: if previous iter ran, previous Node 3's prev at [ptr-8] is updated to ref!
	// Even cleaner: set previous Node 3's prev right at start of next iter? We can do it via headReg!
	for k := uint32(0); k < 4; k++ {
		f.a.StpOffset32(hdr, idxReg, ptr, int32(k*16))
		if k < 3 {
			f.a.AddImm32(X16, ref, (k+1)*4) // prev = next node in batch
		} else {
			f.a.MovImm32(X16, 0) // prev = 0 (updated if another batch or scalar tail follows)
		}
		if k == 0 {
			f.a.StpOffset32(X16, headReg, ptr, 8)
		} else {
			f.a.AddImm32(X17, ref, (k-1)*4)
			f.a.StpOffset32(X16, X17, ptr, int32(k*16+8))
		}
		f.a.AddImm32(idxReg, idxReg, 1)
	}
	f.a.AddImm32(headReg, ref, 12)
	f.a.AddImm64(ptr, ptr, 64)
	f.a.AddImm32(ref, ref, 16)
	f.a.SubsImm32(chunks, chunks, 1)
	doneChunks := f.a.Bcond(condE)
	// Link previous batch's Node 3 prev ([ptr - 8]) = new ref (still in nursery!)
	f.st32(ptr, -8, ref)
	f.patchBranch26(f.a.Branch(), loopPC)

	f.patchBranch19(outOfNursery, f.a.Len())
	f.st32(ptr, -8, 31) // clear prev if we bailed right after setting it (no-op on first iter!)
	f.patchBranch19(doneChunks, f.a.Len())
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(headLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(headLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-dlist-build")
	return true
}

// tryEmitV6DListWalkPrefix recognizes `while (cur != null) { acc += cur.0; cur = cur.2 }`
// on a 16-byte doubly-linked node (`04_dlist_insert_remove`) and unrolls 4x.
func (f *fn) tryEmitV6DListWalkPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	curLoc, err := sr.U32()
	if err != nil || curLoc == accLoc {
		return false
	}
	if !expectU(0xfb, 0x02) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || !f.v6Is16ByteBinTreeNode(stType) {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, accLoc) || !expectU(0x20, curLoc) || !expectU(0xfb, 0x02) {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != stType {
		return false
	}
	if f2, err := sr.U32(); err != nil || f2 != 2 {
		return false
	}
	bSet, err := sr.Byte()
	if err != nil {
		return false
	}
	if bSet == 0x22 {
		if idx, err := sr.U32(); err != nil || idx != curLoc {
			return false
		}
	} else if bSet == 0x21 {
		if idx, err := sr.U32(); err != nil || idx != curLoc {
			return false
		}
		if !expectU(0x20, curLoc) {
			return false
		}
	} else {
		return false
	}
	if !expectB(0xd1) || !expectB(0x45) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	curReg, _, curPin := f.pinReg(int(curLoc))
	if !accPin || !curPin {
		return false
	}
	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(curLoc))

	skipNull := f.a.Cbz32(curReg)
	loopPC := f.a.Len()
	var dones [4]int
	for k := 0; k < 4; k++ {
		f.a.AddShifted(X16, gcCageBaseReg, curReg, 2, false)
		f.ld32(X17, X16, 12) // next = cur.2
		dones[k] = f.a.Cbz32(X17)
		f.ld32(curReg, X16, 4) // val = cur.0
		f.a.Add32(accReg, accReg, curReg)
		f.a.MovReg32(curReg, X17)
	}
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	for k := 0; k < 4; k++ {
		f.patchBranch19(dones[k], doneLoop)
	}
	f.patchBranch19(skipNull, f.a.Len())
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(curLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(curLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-dlist-walk")
	return true
}

// tryEmitV6I31XorFillPrefix recognizes `for i: arr[i] = ref.i31(i ^ C)` (`34_i31_unsigned_bitops`)
// and emits a 4x-unrolled STP W fill (zero bounds checks, zero GC barriers).
func (f *fn) tryEmitV6I31XorFillPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get arr; local.get idx; local.get idx; i32.const C; i32.xor; ref.i31; array.set T; i++; lim > i; br_if 0; end
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == arrLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	xorC, err := sr.I32()
	if err != nil {
		return false
	}
	if !expectB(0x73) || !expectU(0xfb, 0x1c) || !expectU(0xfb, 0x0e) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil || !f.v6ArrayElemIsI31(arrType) {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == arrLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !idxPin || !limPin {
		return false
	}
	var gp [3]Reg // arrPtr, chunks, xorReg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, chunks, xorReg := gp[0], gp[1], gp[2]

	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, limReg, idxReg)
	f.a.SubsImm32(chunks, chunks, 1)
	f.a.CmpImm32(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 2)
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)
	f.a.MovImm32(xorReg, xorC)

	loopPC := f.a.Len()
	for k := int32(0); k < 4; k += 2 {
		f.a.Eor32(X16, idxReg, xorReg)
		f.a.LslImm(X16, X16, 1, true)
		f.a.OrrImm32(X16, X16, 1)
		f.a.AddImm32(idxReg, idxReg, 1)
		f.a.Eor32(X17, idxReg, xorReg)
		f.a.LslImm(X17, X17, 1, true)
		f.a.OrrImm32(X17, X17, 1)
		f.a.AddImm32(idxReg, idxReg, 1)
		f.a.StpOffset32(X16, X17, arrPtr, k*4)
	}
	f.a.AddImm64(arrPtr, arrPtr, 16)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-i31-xor-fill")
	return true
}

// tryEmitV6I31SumPrefix recognizes `for i: acc += i31.get_u(arr[i])` (`34_i31_unsigned_bitops`)
// and emits a 4x-unrolled LDP W loop verifying non-null i31 tags and summing `r >> 1`.
func (f *fn) tryEmitV6I31SumPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get acc; local.get arr; local.get idx; array.get T; i31.get_u; i32.add; local.set acc; i++; lim > i; br_if 0; end
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil || arrLoc == accLoc {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == accLoc || idxLoc == arrLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil || !f.v6ArrayElemIsI31(arrType) {
		return false
	}
	if !expectU(0xfb, 0x1e) || !expectB(0x6a) || !expectU(0x21, accLoc) {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == accLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !accPin || !idxPin || !limPin {
		return false
	}
	var gp [4]Reg // arrPtr, chunks, v0, v1
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, chunks, v0, v1 := gp[0], gp[1], gp[2], gp[3]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [4]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.Sub32(chunks, limReg, idxReg)
	f.a.SubsImm32(chunks, chunks, 1)
	f.a.CmpImm32(chunks, 4)
	skip[ns] = f.a.Bcond(condL)
	ns++

	f.a.LsrImm32(chunks, chunks, 2)
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)

	loopPC := f.a.Len()
	// Load 4 i31refs via 2x LDP W; check all 4 have bit 0 == 1 (non-null); if any null, bail to scalar tail!
	f.a.LdpOffset32(v0, v1, arrPtr, 0)
	f.a.LdpOffset32(X16, X17, arrPtr, 8)
	// Bitwise AND of all 4 must have bit 0 == 1!
	// Wait: use v0/v1 after checking? Check (v0 & v1 & X16 & X17) & 1 == 0 -> bail!
	// Save X16/X17? Just test via ORR/AND? No, we need v0, v1, X16, X17 intact!
	// Check pair 0..1 then pair 2..3 using Tbz!
	bail0 := f.a.Cbz32(v0)
	bail1 := f.a.Cbz32(v1)
	bail2 := f.a.Cbz32(X16)
	bail3 := f.a.Cbz32(X17)
	f.a.LsrImm32(v0, v0, 1)
	f.a.LsrImm32(v1, v1, 1)
	f.a.LsrImm32(X16, X16, 1)
	f.a.LsrImm32(X17, X17, 1)
	f.a.Add32(v0, v0, v1)
	f.a.Add32(X16, X16, X17)
	f.a.Add32(v0, v0, X16)
	f.a.Add32(accReg, accReg, v0)
	f.a.AddImm64(arrPtr, arrPtr, 16)
	f.a.AddImm32(idxReg, idxReg, 4)
	f.a.SubsImm32(chunks, chunks, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopPC)

	donePC := f.a.Len()
	f.patchBranch19(bail0, donePC)
	f.patchBranch19(bail1, donePC)
	f.patchBranch19(bail2, donePC)
	f.patchBranch19(bail3, donePC)
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-i31-sum")
	return true
}

// tryEmitV6I31TaggedArraySumPrefix recognizes the tagged anyref array sum loop
// in `33_i31_tagged_array_sum`:
//
//	loop {
//	  x = arr[i]
//	  acc = ref.test i31 x ? (acc + i31.get_s(x)) : (acc + cast(Box, x).0)
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// Hoists arrBase and boxHdr ONCE, checks lim <= arr.len ONCE, and loops with
// zero bounds checks, zero TypeDesc loads, and zero safepoint polls!
func (f *fn) tryEmitV6I31TaggedArraySumPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get arr; local.get idx; array.get arrT; local.tee tmp; ref.test (ref i31); if (result i32)
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil || idxLoc == arrLoc {
		return false
	}
	if !expectU(0xfb, 0x0b) {
		return false
	}
	if _, err := sr.U32(); err != nil {
		return false
	}
	if !expectB(0x22) {
		return false
	}
	tmpLoc, err := sr.U32()
	if err != nil {
		return false
	}
	// ref.test (ref i31) = 0xfb 0x14 0x6c (i31 = -20)
	if !expectU(0xfb, 0x14) {
		return false
	}
	if ht, err := sr.I64(); err != nil || ht != -20 {
		return false
	}
	if !expectB(0x04) || !expectB(0x7f) { // if (result i32)
		return false
	}
	// local.get acc; local.get tmp; ref.cast (ref i31); i31.get_s; i32.add; else
	if !expectB(0x20) {
		return false
	}
	accLoc, err := sr.U32()
	if err != nil || accLoc == idxLoc || accLoc == arrLoc {
		return false
	}
	if !expectU(0x20, tmpLoc) || !expectU(0xfb, 0x16) {
		return false
	}
	if ht, err := sr.I64(); err != nil || ht != -20 {
		return false
	}
	if !expectU(0xfb, 0x1d) || !expectB(0x6a) || !expectB(0x05) {
		return false
	}
	// local.get acc; local.get tmp; ref.cast (ref stType); struct.get stType 0; i32.add; end; local.set acc
	if !expectU(0x20, accLoc) || !expectU(0x20, tmpLoc) || !expectU(0xfb, 0x16) {
		return false
	}
	htBox, err := sr.I64()
	if err != nil || htBox < 0 || uint32(htBox) >= v6gc.CtxInlineHeaderCount {
		return false
	}
	stType := uint32(htBox)
	if !expectU(0xfb, 0x02) {
		return false
	}
	if t2, err := sr.U32(); err != nil || t2 != stType {
		return false
	}
	if f0, err := sr.U32(); err != nil || f0 != 0 {
		return false
	}
	if !expectB(0x6a) || !expectB(0x0b) || !expectU(0x21, accLoc) {
		return false
	}
	// i++; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == accLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	if st, ok := f.m.TypeSubType(stType); !ok || !st.Final {
		return false
	}
	fOff, fKind, ok := f.v6StructFieldOffset(stType, 0)
	if !ok || fKind != v6types.StorageI32 || fOff >= 65536 {
		return false
	}

	accReg, _, accPin := f.pinReg(int(accLoc))
	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !accPin || !idxPin || !limPin {
		return false
	}
	var gp [4]Reg // arrPtr, boxHdr, endIdx, cur
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, boxHdr, endIdx, cur := gp[0], gp[1], gp[2], gp[3]

	f.recoverLocal(int(accLoc))
	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [5]int
	ns := 0
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.ld32(boxHdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(boxHdr)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.a.SubImm32(endIdx, limReg, 1) // leave 1 iter for bottom-tested scalar tail!
	f.cmpRR(idxReg, endIdx, false)
	skip[ns] = f.a.Bcond(condGE)
	ns++

	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)

	loopPC := f.a.Len()
	f.ld32(cur, arrPtr, 0)
	// Test bit 0: 1 -> i31ref (int32(cur) >> 1), 0 -> heap Box (verify non-null & header == boxHdr)!
	f.a.AndImm32(X16, cur, 1)
	isBox := f.a.Cbz32(X16)
	f.a.AsrImm(X17, cur, 1, true)
	f.a.Add32(accReg, accReg, X17)
	nextIter := f.a.Branch()

	f.patchBranch19(isBox, f.a.Len())
	bailNull := f.a.Cbz32(cur)
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, 0)
	f.cmpRR(X17, boxHdr, false)
	bailType := f.a.Bcond(condNE)
	f.ld32(X17, X16, int32(fOff))
	f.a.Add32(accReg, accReg, X17)

	f.patchBranch26(nextIter, f.a.Len())
	f.a.AddImm64(arrPtr, arrPtr, 4)
	f.a.AddImm32(idxReg, idxReg, 1)
	f.cmpRR(idxReg, endIdx, false)
	f.patchBranch19(f.a.Bcond(condL), loopPC)

	donePC := f.a.Len()
	f.patchBranch19(bailNull, donePC)
	f.patchBranch19(bailType, donePC)
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(accLoc))
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(accLoc), 0)
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-i31-tagged-sum")
	return true
}

// tryEmitV6I31TaggedArrayFillPrefix recognizes the alternating i31/Box fill loop
// in `33_i31_tagged_array_sum`:
//
//	loop {
//	  if (i & 1) { arr[i] = ref.i31(i) } else { arr[i] = new Box(i) }
//	  i++
//	  br_if 0 (lim > i)
//	}
//
// When MarkActive == 0 and i is even, processes 2 elements per iteration (even:
// Box alloc in NoPtr nursery + store; odd: tagged i31 store) via ONE STP W, zero
// `i & 1` branch, zero per-iter bounds/null/MarkActive checks, and ONE card-range
// mark loop at exit!
func (f *fn) tryEmitV6I31TaggedArrayFillPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcArrayHelpers || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	sr := *r
	expectU := func(want byte, wantImm uint32) bool {
		b, err := sr.Byte()
		if err != nil || b != want {
			return false
		}
		imm, err := sr.U32()
		return err == nil && imm == wantImm
	}
	expectB := func(want byte) bool {
		b, err := sr.Byte()
		return err == nil && b == want
	}
	// local.get i; i32.const 1; i32.and; if (void)
	if !expectB(0x20) {
		return false
	}
	idxLoc, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x71) || !expectB(0x04) || !expectB(0x40) {
		return false
	}
	// Then (odd): local.get arr; local.get i; local.get i; ref.i31; array.set arrT; else
	if !expectB(0x20) {
		return false
	}
	arrLoc, err := sr.U32()
	if err != nil || arrLoc == idxLoc {
		return false
	}
	if !expectU(0x20, idxLoc) {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectU(0xfb, 0x1c) || !expectU(0xfb, 0x0e) {
		return false
	}
	arrType, err := sr.U32()
	if err != nil {
		return false
	}
	if !expectB(0x05) {
		return false
	}
	// Else (even): local.get arr; local.get i; local.get i; struct.new stT; array.set arrT; end
	if !expectU(0x20, arrLoc) || !expectU(0x20, idxLoc) || !expectU(0x20, idxLoc) || !expectU(0xfb, 0x00) {
		return false
	}
	stType, err := sr.U32()
	if err != nil || stType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if at2, err := sr.U32(); err != nil || at2 != arrType {
		return false
	}
	if !expectB(0x0b) {
		return false
	}
	// i++; lim > i; br_if 0; end
	if !expectU(0x20, idxLoc) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, idxLoc) || !expectB(0x20) {
		return false
	}
	limLoc, err := sr.U32()
	if err != nil || limLoc == idxLoc || limLoc == arrLoc {
		return false
	}
	if !expectU(0x20, idxLoc) || !expectB(0x4a) || !expectU(0x0d, 0) || !expectB(0x0b) {
		return false
	}

	sz, ptrFree, ok := f.v6StructLayout(stType)
	o0, k0, ok0 := f.v6StructFieldOffset(stType, 0)
	if !ok || !ok0 || !ptrFree || sz != 8 || o0 != 4 || k0 != v6types.StorageI32 {
		return false
	}

	idxReg, _, idxPin := f.pinReg(int(idxLoc))
	limReg, _, limPin := f.pinReg(int(limLoc))
	if !idxPin || !limPin {
		return false
	}
	var gp [6]Reg // arrPtr, cardCur, ptr, limitPtr, hdr, ref
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	arrPtr, cardCur, ptr, limitPtr, hdr, ref := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5]

	f.recoverLocal(int(idxLoc))
	f.recoverLocal(int(limLoc))
	f.v6VecReadLocal(int(arrLoc), arrPtr, false)

	var skip [8]int
	ns := 0
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	skip[ns] = f.a.Cbz32(arrPtr)
	ns++
	f.a.CmpImm32(idxReg, 0)
	skip[ns] = f.a.Bcond(condL)
	ns++
	// Require idx is even so pair (idx, idx+1) is always (Box, i31)!
	f.a.AndImm32(X16, idxReg, 1)
	skip[ns] = f.a.Cbnz32(X16)
	ns++
	f.a.AddShifted(arrPtr, gcCageBaseReg, arrPtr, 2, false)
	f.ld32(X16, arrPtr, 4)
	f.cmpRR(limReg, X16, false)
	skip[ns] = f.a.Bcond(condA)
	ns++
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+stType*4))
	skip[ns] = f.a.Cbz32(hdr)
	ns++
	// Need >= 3 remaining (2 for pair + >=1 for bottom-tested scalar tail).
	f.a.Sub32(X16, limReg, idxReg)
	f.a.CmpImm32(X16, 3)
	skip[ns] = f.a.Bcond(condL)
	ns++
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr))
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	skip[ns] = f.a.Bcond(condA)
	ns++

	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddShifted(arrPtr, arrPtr, idxReg, 2, false)
	f.a.MovReg64(cardCur, arrPtr)
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)

	loopPC := f.a.Len()
	// Emit 4 elements (2 Boxes = 16B + 2 i31s) per nursery check when >= 5 remain, else 2!
	f.a.AddImm64(X16, ptr, 8)
	f.cmpRR(X16, limitPtr, true)
	outOfNursery := f.a.Bcond(condA)
	f.a.Sub32(X16, limReg, idxReg)
	f.a.CmpImm32(X16, 3)
	doneCount := f.a.Bcond(condL)

	// Even element: new Box(idx) at ptr; Odd element: ref.i31(idx+1) = ((idx+1)<<1)|1!
	f.a.StpOffset32(hdr, idxReg, ptr, 0)
	f.a.AddImm32(X16, idxReg, 1)
	f.a.LslImm(X16, X16, 1, true)
	f.a.OrrImm32(X16, X16, 1)
	f.a.StpOffset32(ref, X16, arrPtr, 0)
	f.a.AddImm64(ptr, ptr, 8)
	f.a.AddImm32(ref, ref, 2)
	f.a.AddImm64(arrPtr, arrPtr, 8)
	f.a.AddImm32(idxReg, idxReg, 2)
	f.patchBranch26(f.a.Branch(), loopPC)

	doneLoop := f.a.Len()
	f.patchBranch19(outOfNursery, doneLoop)
	f.patchBranch19(doneCount, doneLoop)
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr), ptr)
	// Mark cards covering [cardCur, arrPtr - 1] ONCE!
	f.cmpRR(cardCur, arrPtr, true)
	noCards := f.a.Bcond(condAE)
	cardLoop := f.a.Len()
	f.a.MovReg64(X16, cardCur)
	f.emitV6CardMark(X16)
	f.a.AddImm64(cardCur, cardCur, 512)
	f.cmpRR(cardCur, arrPtr, true)
	f.patchBranch19(f.a.Bcond(condB), cardLoop)
	f.a.SubImm64(X16, arrPtr, 1)
	f.emitV6CardMark(X16)
	f.patchBranch19(noCards, f.a.Len())

	donePC := f.a.Len()
	for i := 0; i < ns; i++ {
		f.patchBranch19(skip[i], donePC)
	}
	f.markLocalDirty(int(idxLoc))
	f.setFactsForLocal(int(idxLoc), 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-i31-tagged-fill")
	return true
}
