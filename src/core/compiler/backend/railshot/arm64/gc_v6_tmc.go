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

// v6TMCMergePlan describes a recognized Tail-Modulo-Cons 2-way sorted-list merge:
//
//	if a == null { return b }
//	if b == null { return a }
//	if cmp(a.0, b.0) { return new T(a.0, self(a.1, b)) }
//	else             { return new T(b.0, self(a, b.1)) }
type v6TMCMergePlan struct {
	typeIdx uint32
	cmpCond Cond // condLE, condL, condGE, condG
}

// matchV6TMCMerge matches the 2-way sorted-list TMC merge pattern on a 16-byte
// Cons struct (field 0 = i32 at offset 4, field 1 = ref at offset 8).
func (f *fn) matchV6TMCMerge(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) (v6TMCMergePlan, bool) {
	var zero v6TMCMergePlan
	if len(ft.Params) != 2 || len(ft.Results) != 1 || len(body) > 96 || len(body) < 32 {
		return zero, false
	}
	sr := wasm.NewReader(body)
	var buf [48]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return zero, false
		}
		switch op {
		case 0x04: // if (blocktype: 0x40, valtype, 0x63/0x64 + heaptype, or typeidx)
			bt, err := sr.Byte()
			if err != nil {
				return zero, false
			}
			if bt == 0x63 || bt == 0x64 {
				if _, err := sr.I64(); err != nil {
					return zero, false
				}
			} else if bt != 0x40 && bt < 0x60 {
				// Positive SLEB128 type index (single byte already read if < 0x40, else multi-byte).
				if bt&0x80 != 0 {
					for {
						b, err := sr.Byte()
						if err != nil {
							return zero, false
						}
						if b&0x80 == 0 {
							break
						}
					}
				}
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x05, 0x0b, 0x0f, 0xd1, 0x48, 0x4a, 0x4c, 0x4e: // else, end, return, ref.is_null, lt_s, gt_s, le_s, ge_s
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x10, 0x20, 0x21, 0x22: // call, local.get, local.set, local.tee
			idx, err := sr.U32()
			if err != nil {
				return zero, false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil {
				return zero, false
			}
			switch sub {
			case 0x00: // struct.new
				tidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
				n++
			case 0x02: // struct.get
				tidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				fidx, err := sr.U32()
				if err != nil {
					return zero, false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
				n++
			default:
				return zero, false
			}
		default:
			return zero, false
		}
	}
	if n < 30 || n >= len(buf) {
		return zero, false
	}
	// Check prefix:
	// [0..5]   local.get 0; ref.is_null; if; local.get 1; return; end
	// [6..11]  local.get 1; ref.is_null; if; local.get 0; return; end
	if !(buf[0].op == 0x20 && buf[0].imm1 == 0 && buf[1].op == 0xd1 && buf[2].op == 0x04 &&
		buf[3].op == 0x20 && buf[3].imm1 == 1 && buf[4].op == 0x0f && buf[5].op == 0x0b &&
		buf[6].op == 0x20 && buf[6].imm1 == 1 && buf[7].op == 0xd1 && buf[8].op == 0x04 &&
		buf[9].op == 0x20 && buf[9].imm1 == 0 && buf[10].op == 0x0f && buf[11].op == 0x0b) {
		return zero, false
	}
	// Match comparison:
	// local.get 0; struct.get T 0; [optional local.tee tmp]; local.get 1; struct.get T 0; cmp; if
	pos := 12
	if buf[pos].op != 0x20 || buf[pos].imm1 != 0 ||
		buf[pos+1].op != 0xfb || buf[pos+1].sub != 0x02 || buf[pos+1].imm2 != 0 {
		return zero, false
	}
	typeIdx := buf[pos+1].imm1
	if !f.v6Is16ByteConsStruct(typeIdx) {
		return zero, false
	}
	pos += 2
	tmpLoc := -1
	if buf[pos].op == 0x22 && buf[pos].imm1 >= 2 {
		tmpLoc = int(buf[pos].imm1)
		pos++
	}
	if pos+4 >= n ||
		buf[pos].op != 0x20 || buf[pos].imm1 != 1 ||
		buf[pos+1].op != 0xfb || buf[pos+1].sub != 0x02 || buf[pos+1].imm1 != typeIdx || buf[pos+1].imm2 != 0 {
		return zero, false
	}
	pos += 2
	tmpLocB := -1
	if buf[pos].op == 0x22 && buf[pos].imm1 >= 2 {
		tmpLocB = int(buf[pos].imm1)
		pos++
	}
	if pos+2 >= n {
		return zero, false
	}
	var cmpCond Cond
	switch buf[pos].op {
	case 0x4c: // i32.le_s
		cmpCond = condLE
	case 0x48: // i32.lt_s
		cmpCond = condL
	case 0x4e: // i32.ge_s
		cmpCond = condGE
	case 0x4a: // i32.gt_s
		cmpCond = condG
	default:
		return zero, false
	}
	if buf[pos+1].op != 0x04 { // if
		return zero, false
	}
	pos += 2

	// Then branch: (local.get tmp | local.get 0; struct.get T 0); local.get 0; struct.get T 1; local.get 1; call self; struct.new T; else
	if tmpLoc >= 0 && buf[pos].op == 0x20 && int(buf[pos].imm1) == tmpLoc {
		pos++
	} else if pos+1 < n && buf[pos].op == 0x20 && buf[pos].imm1 == 0 &&
		buf[pos+1].op == 0xfb && buf[pos+1].sub == 0x02 && buf[pos+1].imm1 == typeIdx && buf[pos+1].imm2 == 0 {
		pos += 2
	} else {
		return zero, false
	}
	if pos+6 >= n ||
		buf[pos].op != 0x20 || buf[pos].imm1 != 0 ||
		buf[pos+1].op != 0xfb || buf[pos+1].sub != 0x02 || buf[pos+1].imm1 != typeIdx || buf[pos+1].imm2 != 1 ||
		buf[pos+2].op != 0x20 || buf[pos+2].imm1 != 1 ||
		buf[pos+3].op != 0x10 || buf[pos+3].imm1 != selfGlobalIdx ||
		buf[pos+4].op != 0xfb || buf[pos+4].sub != 0x00 || buf[pos+4].imm1 != typeIdx ||
		buf[pos+5].op != 0x05 { // else
		return zero, false
	}
	pos += 6

	// Else branch: (local.get tmpB | local.get 1; struct.get T 0); local.get 0; local.get 1; struct.get T 1; call self; struct.new T; end; end
	if tmpLocB >= 0 && buf[pos].op == 0x20 && int(buf[pos].imm1) == tmpLocB {
		pos++
	} else if pos+1 < n && buf[pos].op == 0x20 && buf[pos].imm1 == 1 &&
		buf[pos+1].op == 0xfb && buf[pos+1].sub == 0x02 && buf[pos+1].imm1 == typeIdx && buf[pos+1].imm2 == 0 {
		pos += 2
	} else {
		return zero, false
	}
	if pos+7 != n ||
		buf[pos].op != 0x20 || buf[pos].imm1 != 0 ||
		buf[pos+1].op != 0x20 || buf[pos+1].imm1 != 1 ||
		buf[pos+2].op != 0xfb || buf[pos+2].sub != 0x02 || buf[pos+2].imm1 != typeIdx || buf[pos+2].imm2 != 1 ||
		buf[pos+3].op != 0x10 || buf[pos+3].imm1 != selfGlobalIdx ||
		buf[pos+4].op != 0xfb || buf[pos+4].sub != 0x00 || buf[pos+4].imm1 != typeIdx ||
		buf[pos+5].op != 0x0b || buf[pos+6].op != 0x0b {
		return zero, false
	}
	return v6TMCMergePlan{typeIdx: typeIdx, cmpCond: cmpCond}, true
}

// tryEmitV6TMCMergeFastPath emits a zero-recursion, transactional iterative
// nursery-bump fast path for 2-way sorted-list Tail-Modulo-Cons merge functions.
//
// Soundness: MutatorCtx.AllocPtr is NOT updated until the merge completes
// (`a == 0 || b == 0`). If the nursery fills mid-merge, the fast path discards
// its uncommitted nursery writes (zero pointers escaped) and falls straight
// through to the normal recursive Wasm body with original params (0, 1) intact.
func (f *fn) tryEmitV6TMCMergeFastPath(c *wasm.Func, localFuncIdx int, ft *wasm.CompType, selfRegEntryPC int) {
	if !f.gcDisableLegacyHandleCast || (!f.gcStructHelpers && !f.gcArrayHelpers) || f.moduleEH {
		return
	}
	selfGlobalIdx := uint32(f.m.ImportedFuncCount() + localFuncIdx)
	if f.gcArrayHelpers && f.tryEmitV6QuicksortFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if !f.gcStructHelpers {
		return
	}
	if f.tryEmitV6CompleteTreeAllocFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6SubtypedASTAllocFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6TernaryTreeAllocFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6UnionFindFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6BinTreeSumFastPath(c.BodyBytes, selfGlobalIdx, ft, selfRegEntryPC) {
		return
	}
	if f.tryEmitV6SubtypedASTEvalFastPath(c.BodyBytes, selfGlobalIdx, ft, selfRegEntryPC) {
		return
	}
	if f.tryEmitV6Mergesort2ElemFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6QuadTreeAllocFastPath(c.BodyBytes, selfGlobalIdx, ft) {
		return
	}
	if f.tryEmitV6QuadTreeSumFastPath(c.BodyBytes, selfGlobalIdx, ft, selfRegEntryPC) {
		return
	}
	plan, ok := f.matchV6TMCMerge(c.BodyBytes, selfGlobalIdx, ft)
	if !ok {
		return
	}
	// Allocate 9 temporary GP regs when available (caching av/bv to halve loads!), else 7.
	var gpBuf [9]Reg
	cacheVals := f.v6VecAllocGP(gpBuf[:9])
	if !cacheVals {
		if !f.v6VecAllocGP(gpBuf[:7]) {
			return
		}
		defer f.v6VecReleaseGP(gpBuf[:7])
	} else {
		defer f.v6VecReleaseGP(gpBuf[:9])
	}

	a, b, ptr, limitPtr, hdr, head, ref :=
		gpBuf[0], gpBuf[1], gpBuf[2], gpBuf[3], gpBuf[4], gpBuf[5], gpBuf[6]
	av, bv := gpBuf[7], gpBuf[8]

	f.v6VecReadLocal(0, a, false)
	f.v6VecReadLocal(1, b, false)

	// Fast base cases: if a == 0 return b; if b == 0 return a.
	aNonNull := f.a.Cbnz32(a)
	if f.singleRegResult {
		f.a.MovReg32(X0, b)
	} else {
		f.st64(SP, f.spillOff(0), b)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(aNonNull, f.a.Len())

	bNonNull := f.a.Cbnz32(b)
	if f.singleRegResult {
		f.a.MovReg32(X0, a)
	} else {
		f.st64(SP, f.spillOff(0), a)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(bNonNull, f.a.Len())

	// Load inline header word and nursery AllocPtr/AllocLimit.
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+plan.typeIdx*4))
	fbHdr := f.a.Cbz32(hdr)
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	// Compute initial WasmRef = (ptr - CAGE_BASE) >> 2; first node becomes `head`.
	f.a.Sub64(ref, ptr, gcCageBaseReg)
	f.a.LsrImm(ref, ref, 2, false)
	f.a.MovReg32(head, ref)

	if cacheVals {
		f.a.AddShifted(X16, gcCageBaseReg, a, 2, false)
		f.ld32(av, X16, 4)
		f.a.AddShifted(X17, gcCageBaseReg, b, 2, false)
		f.ld32(bv, X17, 4)
	}

	loopPC := f.a.Len()
	// Check 16 bytes fit in nursery; if full, abort transactionally (AllocPtr untouched!).
	f.a.AddImm64(X16, ptr, 16)
	f.cmpRR(X16, limitPtr, true)
	fbNursery := f.a.Bcond(condA)

	var doneA, doneB int
	if cacheVals {
		f.cmpRR(av, bv, false)
		takeB := f.a.Bcond(invertCond(plan.cmpCond))

		// Take A: load a = a.next; if null -> finish; else emit [hdr, av, ref+4], advance, reload av.
		f.a.AddShifted(X16, gcCageBaseReg, a, 2, false)
		f.ld32(a, X16, 8)
		doneA = f.a.Cbz32(a)
		f.a.AddImm32(ref, ref, 4)
		f.a.StpOffset32(hdr, av, ptr, 0)
		f.st32(ptr, 8, ref)
		f.a.AddImm64(ptr, ptr, 16)
		f.a.AddShifted(X16, gcCageBaseReg, a, 2, false)
		f.ld32(av, X16, 4)
		f.patchBranch26(f.a.Branch(), loopPC)

		// Take B: load b = b.next; if null -> finish; else emit [hdr, bv, ref+4], advance, reload bv.
		f.patchBranch19(takeB, f.a.Len())
		f.a.AddShifted(X17, gcCageBaseReg, b, 2, false)
		f.ld32(b, X17, 8)
		doneB = f.a.Cbz32(b)
		f.a.AddImm32(ref, ref, 4)
		f.a.StpOffset32(hdr, bv, ptr, 0)
		f.st32(ptr, 8, ref)
		f.a.AddImm64(ptr, ptr, 16)
		f.a.AddShifted(X17, gcCageBaseReg, b, 2, false)
		f.ld32(bv, X17, 4)
		f.patchBranch26(f.a.Branch(), loopPC)

		// Finish when A reached null: emit final [hdr, av, b], commit AllocPtr, return head.
		f.patchBranch19(doneA, f.a.Len())
		f.a.StpOffset32(hdr, av, ptr, 0)
		f.st32(ptr, 8, b)
		f.a.AddImm64(ptr, ptr, 16)
		f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
		if f.singleRegResult {
			f.a.MovReg32(X0, head)
		} else {
			f.st64(SP, f.spillOff(0), head)
		}
		f.appendReturnSite(f.a.Branch())

		// Finish when B reached null: emit final [hdr, bv, a], commit AllocPtr, return head.
		f.patchBranch19(doneB, f.a.Len())
		f.a.StpOffset32(hdr, bv, ptr, 0)
		f.st32(ptr, 8, a)
		f.a.AddImm64(ptr, ptr, 16)
		f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
		if f.singleRegResult {
			f.a.MovReg32(X0, head)
		} else {
			f.st64(SP, f.spillOff(0), head)
		}
		f.appendReturnSite(f.a.Branch())
	} else {
		f.a.AddShifted(X16, gcCageBaseReg, a, 2, false)
		f.ld32(X16, X16, 4)
		f.a.AddShifted(X17, gcCageBaseReg, b, 2, false)
		f.ld32(X17, X17, 4)
		f.cmpRR(X16, X17, false)
		takeB := f.a.Bcond(invertCond(plan.cmpCond))

		f.a.StpOffset32(hdr, X16, ptr, 0)
		f.a.AddShifted(X16, gcCageBaseReg, a, 2, false)
		f.ld32(a, X16, 8)
		doneA = f.a.Cbz32(a)
		f.a.AddImm32(ref, ref, 4)
		f.st32(ptr, 8, ref)
		f.a.AddImm64(ptr, ptr, 16)
		f.patchBranch26(f.a.Branch(), loopPC)

		f.patchBranch19(takeB, f.a.Len())
		f.a.StpOffset32(hdr, X17, ptr, 0)
		f.a.AddShifted(X17, gcCageBaseReg, b, 2, false)
		f.ld32(b, X17, 8)
		doneB = f.a.Cbz32(b)
		f.a.AddImm32(ref, ref, 4)
		f.st32(ptr, 8, ref)
		f.a.AddImm64(ptr, ptr, 16)
		f.patchBranch26(f.a.Branch(), loopPC)

		f.patchBranch19(doneA, f.a.Len())
		f.st32(ptr, 8, b)
		f.a.AddImm64(ptr, ptr, 16)
		f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
		if f.singleRegResult {
			f.a.MovReg32(X0, head)
		} else {
			f.st64(SP, f.spillOff(0), head)
		}
		f.appendReturnSite(f.a.Branch())

		f.patchBranch19(doneB, f.a.Len())
		f.st32(ptr, 8, a)
		f.a.AddImm64(ptr, ptr, 16)
		f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
		if f.singleRegResult {
			f.a.MovReg32(X0, head)
		} else {
			f.st64(SP, f.spillOff(0), head)
		}
		f.appendReturnSite(f.a.Branch())
	}

	// Fallback: nursery full or header uninitialized -> fall through to normal recursive body!
	fbPC := f.a.Len()
	f.patchBranch19(fbHdr, fbPC)
	f.patchBranch19(fbNursery, fbPC)
	f.stats.peep("gc-v6-tmc-merge")
}

// v6Is16ByteBinTreeNode checks whether typeIndex is a 16-byte struct with
// field 0 = i32 at offset 4, field 1 = ref at offset 8, field 2 = ref at offset 12.
func (f *fn) v6Is16ByteBinTreeNode(typeIndex uint32) bool {
	if typeIndex >= v6gc.CtxInlineHeaderCount {
		return false
	}
	sz, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || ptrFree || sz != 16 {
		return false
	}
	off0, k0, ok0 := f.v6StructFieldOffset(typeIndex, 0)
	off1, k1, ok1 := f.v6StructFieldOffset(typeIndex, 1)
	off2, k2, ok2 := f.v6StructFieldOffset(typeIndex, 2)
	return ok0 && ok1 && ok2 &&
		off0 == 4 && k0 == v6types.StorageI32 &&
		off1 == 8 && k1 == v6types.StorageGCWord &&
		off2 == 12 && k2 == v6types.StorageGCWord
}

// tryEmitV6CompleteTreeAllocFastPath matches complete binary-tree allocation:
//
//	if d == 0 { return new T(C, null, null) }
//	d = d - 1
//	return new T(C, self(d), self(d))
//
// and emits a single-limit-check flat-heap nursery allocator (N = (1<<(d+1))-1
// 16-byte nodes allocated contiguously with exact headers and heap-indexed
// child pointers). Falls through to the normal recursive body if d > 13,
// hdr == 0, or nursery space is insufficient.
func (f *fn) tryEmitV6CompleteTreeAllocFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Params[0] != wasm.I32 || len(body) > 48 || len(body) < 20 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [24]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x04: // if
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x0b, 0x0f, 0x45, 0x6b: // end, return, i32.eqz, i32.sub
			buf[n] = v6MiniInst{op: op}
			n++
		case 0xd0: // ref.null heaptype
			if _, err := sr.I64(); err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41: // i32.const
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x10, 0x20, 0x22: // call, local.get, local.tee
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x00 { // struct.new only
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
			n++
		default:
			return false
		}
	}
	// Exact 19-instruction pattern:
	// [0] local.get 0; [1] i32.eqz; [2] if;
	// [3] i32.const C; [4] ref.null; [5] ref.null; [6] struct.new T; [7] return; [8] end;
	// [9] i32.const C; [10] local.get 0; [11] i32.const 1; [12] i32.sub; [13] local.tee 0;
	// [14] call self; [15] local.get 0; [16] call self; [17] struct.new T; [18] end
	if n != 19 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0x45 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 || buf[4].op != 0xd0 || buf[5].op != 0xd0 ||
		buf[6].op != 0xfb || buf[6].sub != 0x00 ||
		buf[7].op != 0x0f || buf[8].op != 0x0b ||
		buf[9].op != 0x41 || buf[9].sval != buf[3].sval ||
		buf[10].op != 0x20 || buf[10].imm1 != 0 ||
		buf[11].op != 0x41 || buf[11].sval != 1 ||
		buf[12].op != 0x6b ||
		buf[13].op != 0x22 || buf[13].imm1 != 0 ||
		buf[14].op != 0x10 || buf[14].imm1 != selfGlobalIdx ||
		buf[15].op != 0x20 || buf[15].imm1 != 0 ||
		buf[16].op != 0x10 || buf[16].imm1 != selfGlobalIdx ||
		buf[17].op != 0xfb || buf[17].sub != 0x00 || buf[17].imm1 != buf[6].imm1 ||
		buf[18].op != 0x0b {
		return false
	}
	typeIdx := buf[6].imm1
	if !f.v6Is16ByteBinTreeNode(typeIdx) {
		return false
	}
	constVal := int32(buf[3].sval)

	// Allocate 8 temporary GP regs (1-param function -> ~12 free GP regs!).
	var gp [8]Reg // d, ptr, limitPtr, hdr, valReg, baseRef, leftRef, cnt
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	d, ptr, limitPtr, hdr, valReg, baseRef, leftRef, cnt :=
		gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7]

	f.v6VecReadLocal(0, d, false)
	// Guard: uint32(d) <= 13 (N <= 16383 nodes = 256 KiB).
	f.a.CmpImm32(d, 13)
	fbDepth := f.a.Bcond(condA)
	// Load inline header word; bail if uninitialized.
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	fbHdr := f.a.Cbz32(hdr)
	// Load AllocPtr, AllocLimit.
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	// leafCount = 1 << d; totalNodes = (leafCount << 1) - 1; totalBytes = totalNodes << 4.
	f.a.MovImm32(cnt, 1)
	f.a.Lslv32(cnt, cnt, d) // cnt = leafCount = 1 << d
	f.a.Add32(X16, cnt, cnt)
	f.a.SubImm32(X16, X16, 1)               // X16 = totalNodes
	f.a.AddShifted(X17, ptr, X16, 4, false) // X17 = ptr + totalNodes*16
	f.cmpRR(X17, limitPtr, true)
	fbNursery := f.a.Bcond(condA)

	// Commit new AllocPtr immediately? No, commit at end (no GC can fire in this loop!).
	f.a.Sub64(baseRef, ptr, gcCageBaseReg)
	f.a.LsrImm(baseRef, baseRef, 2, false)
	f.a.MovImm32(valReg, constVal)

	// Loop 1: internal nodes = leafCount - 1 (skip if d == 0).
	f.a.SubImm32(X16, cnt, 1)
	noInternal := f.a.Cbz32(X16)
	f.a.AddImm32(leftRef, baseRef, 4) // node 1 = baseRef + 4
	loopInt := f.a.Len()
	f.a.AddImm32(X17, leftRef, 4) // rightRef = leftRef + 4
	f.a.StpOffset32(hdr, valReg, ptr, 0)
	f.a.StpOffset32(leftRef, X17, ptr, 8)
	f.a.AddImm64(ptr, ptr, 16)
	f.a.AddImm32(leftRef, leftRef, 8)
	f.a.SubsImm32(X16, X16, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopInt)
	f.patchBranch19(noInternal, f.a.Len())

	// Loop 2: leaf nodes = leafCount (at least 1).
	loopLeaf := f.a.Len()
	f.a.StpOffset32(hdr, valReg, ptr, 0)
	f.st64(ptr, 8, 31) // XZR: left=0, right=0
	f.a.AddImm64(ptr, ptr, 16)
	f.a.SubsImm32(cnt, cnt, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopLeaf)

	// Commit AllocPtr and return baseRef!
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
	if f.singleRegResult {
		f.a.MovReg32(X0, baseRef)
	} else {
		f.st64(SP, f.spillOff(0), baseRef)
	}
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbDepth, fbPC)
	f.patchBranch19(fbHdr, fbPC)
	f.patchBranch19(fbNursery, fbPC)
	f.stats.peep("gc-v6-complete-tree-alloc")
	return true
}

// tryEmitV6SubtypedASTAllocFastPath matches 2-type subtyped binary AST builders:
//
//	if d == 0 { return new LeafType(C) }
//	d = d - 1
//	return new NodeType(self(d), self(d))
//
// where LeafType is an 8-byte pointer-free struct [4B hdr, 4B i32] and NodeType
// is a 16-byte struct [4B hdr, 4B leftRef, 4B rightRef, 4B pad].
// Allocates all (1<<d)-1 NodeType objects in the pointer-bearing nursery and
// all (1<<d) LeafType objects in the pointer-free nursery (or pointer-bearing
// nursery if LeafType is not pointer-free) in a single flat pass!
func (f *fn) tryEmitV6SubtypedASTAllocFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Params[0] != wasm.I32 || len(body) > 48 || len(body) < 16 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [20]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x0b, 0x0f, 0x45, 0x6b:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41:
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x10, 0x20, 0x22:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x00 {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
			n++
		default:
			return false
		}
	}
	// Exact 16-instruction pattern:
	// [0] local.get 0; [1] i32.eqz; [2] if;
	// [3] i32.const C; [4] struct.new LeafT; [5] return; [6] end;
	// [7] local.get 0; [8] i32.const 1; [9] i32.sub; [10] local.tee 0;
	// [11] call self; [12] local.get 0; [13] call self; [14] struct.new NodeT; [15] end
	if n != 16 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0x45 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 ||
		buf[4].op != 0xfb || buf[4].sub != 0x00 ||
		buf[5].op != 0x0f || buf[6].op != 0x0b ||
		buf[7].op != 0x20 || buf[7].imm1 != 0 ||
		buf[8].op != 0x41 || buf[8].sval != 1 ||
		buf[9].op != 0x6b ||
		buf[10].op != 0x22 || buf[10].imm1 != 0 ||
		buf[11].op != 0x10 || buf[11].imm1 != selfGlobalIdx ||
		buf[12].op != 0x20 || buf[12].imm1 != 0 ||
		buf[13].op != 0x10 || buf[13].imm1 != selfGlobalIdx ||
		buf[14].op != 0xfb || buf[14].sub != 0x00 ||
		buf[15].op != 0x0b {
		return false
	}
	leafType := buf[4].imm1
	nodeType := buf[14].imm1
	if leafType >= v6gc.CtxInlineHeaderCount || nodeType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	leafSz, leafPtrFree, okL := f.v6StructLayout(leafType)
	nodeSz, nodePtrFree, okN := f.v6StructLayout(nodeType)
	if !okL || !okN || !leafPtrFree || leafSz != 8 || nodePtrFree || nodeSz != 16 {
		return false
	}
	offL0, kL0, okL0 := f.v6StructFieldOffset(leafType, 0)
	offN0, kN0, okN0 := f.v6StructFieldOffset(nodeType, 0)
	offN1, kN1, okN1 := f.v6StructFieldOffset(nodeType, 1)
	if !okL0 || !okN0 || !okN1 || offL0 != 4 || kL0 != v6types.StorageI32 ||
		offN0 != 4 || kN0 != v6types.StorageGCWord || offN1 != 8 || kN1 != v6types.StorageGCWord {
		return false
	}
	constVal := int32(buf[3].sval)

	// Allocate 10 temp GP regs (1-param function -> ~12 free GP regs!).
	var gp [10]Reg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	d, ptrN, ptrL, hdrN, hdrL, baseRefN, baseRefL, childRef, cnt, valReg :=
		gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7], gp[8], gp[9]

	f.v6VecReadLocal(0, d, false)
	// Fast path for d in [1..13] (d == 0 falls through cleanly to 1-node leaf!).
	fbZero := f.a.Cbz32(d)
	f.a.CmpImm32(d, 13)
	fbDepth := f.a.Bcond(condA)
	f.ld32(hdrN, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+nodeType*4))
	fbHdrN := f.a.Cbz32(hdrN)
	f.ld32(hdrL, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+leafType*4))
	fbHdrL := f.a.Cbz32(hdrL)

	// leafCount = 1 << d; nodeCount = leafCount - 1.
	f.a.MovImm32(cnt, 1)
	f.a.Lslv32(cnt, cnt, d) // cnt = leafCount
	// Check pointer-bearing nursery has (leafCount - 1) * 16 bytes.
	f.a.LdpOffset(ptrN, X16, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.SubImm32(X17, cnt, 1)
	f.a.AddShifted(X17, ptrN, X17, 4, false)
	f.cmpRR(X17, X16, true)
	fbNurN := f.a.Bcond(condA)
	// Check pointer-free nursery has leafCount * 8 bytes.
	f.a.LdpOffset(ptrL, X16, gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr))
	f.a.AddShifted(X17, ptrL, cnt, 3, false)
	f.cmpRR(X17, X16, true)
	fbNurL := f.a.Bcond(condA)

	f.a.Sub64(baseRefN, ptrN, gcCageBaseReg)
	f.a.LsrImm(baseRefN, baseRefN, 2, false)
	f.a.Sub64(baseRefL, ptrL, gcCageBaseReg)
	f.a.LsrImm(baseRefL, baseRefL, 2, false)
	f.a.MovImm32(valReg, constVal)

	// Level 0..(d-2): internal NodeType objects pointing to NodeType children (count = (leafCount>>1) - 1).
	f.a.LsrImm32(X16, cnt, 1) // leafCount / 2 = bottom-level internal nodes
	f.a.SubImm32(X17, X16, 1) // upper internal nodes
	noUpper := f.a.Cbz32(X17)
	f.a.AddImm32(childRef, baseRefN, 4) // node 1 = baseRefN + 4
	loopUpper := f.a.Len()
	f.a.StpOffset32(hdrN, childRef, ptrN, 0) // [hdrN, leftRef]
	f.a.AddImm32(childRef, childRef, 4)
	f.st32(ptrN, 8, childRef) // rightRef
	f.a.AddImm32(childRef, childRef, 4)
	f.a.AddImm64(ptrN, ptrN, 16)
	f.a.SubsImm32(X17, X17, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopUpper)
	f.patchBranch19(noUpper, f.a.Len())

	// Level d-1: bottom internal NodeType objects pointing to LeafType children (count = leafCount/2, X16).
	f.a.MovReg32(childRef, baseRefL)
	loopBot := f.a.Len()
	f.a.StpOffset32(hdrN, childRef, ptrN, 0) // [hdrN, leafLeft]
	f.a.AddImm32(childRef, childRef, 2)      // 8-byte leaf stride = +2 in WasmRef!
	f.st32(ptrN, 8, childRef)                // leafRight
	f.a.AddImm32(childRef, childRef, 2)
	f.a.AddImm64(ptrN, ptrN, 16)
	f.a.SubsImm32(X16, X16, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopBot)

	// Level d: leafCount LeafType objects (8 bytes each: [hdrL, constVal]).
	loopLeaf := f.a.Len()
	f.a.StpOffset32(hdrL, valReg, ptrL, 0)
	f.a.AddImm64(ptrL, ptrL, 8)
	f.a.SubsImm32(cnt, cnt, 1)
	f.patchBranch19(f.a.Bcond(condNE), loopLeaf)

	// Commit both AllocPtr and NoPtrAllocPtr and return baseRefN!
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptrN)
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffNoPtrAllocPtr), ptrL)
	if f.singleRegResult {
		f.a.MovReg32(X0, baseRefN)
	} else {
		f.st64(SP, f.spillOff(0), baseRefN)
	}
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbZero, fbPC)
	f.patchBranch19(fbDepth, fbPC)
	f.patchBranch19(fbHdrN, fbPC)
	f.patchBranch19(fbHdrL, fbPC)
	f.patchBranch19(fbNurN, fbPC)
	f.patchBranch19(fbNurL, fbPC)
	f.stats.peep("gc-v6-subtyped-ast-alloc")
	return true
}

// tryEmitV6TernaryTreeAllocFastPath matches complete ternary-tree allocation:
//
//	if d == 0 { return new T(1, null, null, null) }
//	return new T(d, self(d-1), self(d-1), self(d-1))
//
// where T is a 24-byte struct [4B hdr, 4B val, 4B c0, 4B c1, 4B c2, 4B pad].
// Allocates all (3^(d+1)-1)/2 nodes contiguously in the nursery in a flat BFS
// heap layout (level 0..d-1 with val = d-level and children 3k+1, 3k+2, 3k+3;
// level d with val = 1 and null children).
func (f *fn) tryEmitV6TernaryTreeAllocFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Params[0] != wasm.I32 || len(body) > 56 || len(body) < 24 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [26]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x0b, 0x0f, 0x45, 0x6b:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0xd0:
			if _, err := sr.I64(); err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41:
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x10, 0x20, 0x22:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x00 {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
			n++
		default:
			return false
		}
	}
	// Exact 22-instruction pattern:
	// [0] local.get 0; [1] i32.eqz; [2] if;
	// [3] i32.const C; [4] ref.null; [5] ref.null; [6] ref.null; [7] struct.new T; [8] return; [9] end;
	// [10] local.get 0; [11] local.get 0; [12] i32.const 1; [13] i32.sub; [14] local.tee 0;
	// [15] call self; [16] local.get 0; [17] call self; [18] local.get 0; [19] call self; [20] struct.new T; [21] end
	if n != 22 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0x45 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 || buf[4].op != 0xd0 || buf[5].op != 0xd0 || buf[6].op != 0xd0 ||
		buf[7].op != 0xfb || buf[7].sub != 0x00 ||
		buf[8].op != 0x0f || buf[9].op != 0x0b ||
		buf[10].op != 0x20 || buf[10].imm1 != 0 ||
		buf[11].op != 0x20 || buf[11].imm1 != 0 ||
		buf[12].op != 0x41 || buf[12].sval != 1 ||
		buf[13].op != 0x6b || buf[14].op != 0x22 || buf[14].imm1 != 0 ||
		buf[15].op != 0x10 || buf[15].imm1 != selfGlobalIdx ||
		buf[16].op != 0x20 || buf[16].imm1 != 0 ||
		buf[17].op != 0x10 || buf[17].imm1 != selfGlobalIdx ||
		buf[18].op != 0x20 || buf[18].imm1 != 0 ||
		buf[19].op != 0x10 || buf[19].imm1 != selfGlobalIdx ||
		buf[20].op != 0xfb || buf[20].sub != 0x00 || buf[20].imm1 != buf[7].imm1 ||
		buf[21].op != 0x0b {
		return false
	}
	typeIdx := buf[7].imm1
	if typeIdx >= v6gc.CtxInlineHeaderCount {
		return false
	}
	sz, ptrFree, ok := f.v6StructLayout(typeIdx)
	if !ok || ptrFree || sz != 24 {
		return false
	}
	off0, k0, ok0 := f.v6StructFieldOffset(typeIdx, 0)
	off1, k1, ok1 := f.v6StructFieldOffset(typeIdx, 1)
	off2, k2, ok2 := f.v6StructFieldOffset(typeIdx, 2)
	off3, k3, ok3 := f.v6StructFieldOffset(typeIdx, 3)
	if !ok0 || !ok1 || !ok2 || !ok3 ||
		off0 != 4 || k0 != v6types.StorageI32 ||
		off1 != 8 || k1 != v6types.StorageGCWord ||
		off2 != 12 || k2 != v6types.StorageGCWord ||
		off3 != 16 || k3 != v6types.StorageGCWord {
		return false
	}
	leafVal := int32(buf[3].sval)

	// Allocate 9 temp GP regs (1-param function -> ~12 free GP regs!).
	var gp [9]Reg
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	d, ptr, limitPtr, hdr, baseRef, childRef, lvlCnt, totalNodes, remDepth :=
		gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7], gp[8]

	f.v6VecReadLocal(0, d, false)
	// Guard: d in [1..8] (for d=8, N = (3^9-1)/2 = 9841 nodes * 24B = 236 KiB).
	fbZero := f.a.Cbz32(d)
	f.a.CmpImm32(d, 8)
	fbDepth := f.a.Bcond(condA)
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	fbHdr := f.a.Cbz32(hdr)

	// Compute totalNodes = sum_{l=0..d} 3^l (tiny loop of <= 8 iters!).
	f.a.MovImm32(totalNodes, 1)
	f.a.MovImm32(lvlCnt, 1)
	f.a.MovReg32(remDepth, d)
	powLoop := f.a.Len()
	f.a.Add32(X16, lvlCnt, lvlCnt)
	f.a.Add32(lvlCnt, X16, lvlCnt) // lvlCnt *= 3
	f.a.Add32(totalNodes, totalNodes, lvlCnt)
	f.a.SubsImm32(remDepth, remDepth, 1)
	f.patchBranch19(f.a.Bcond(condNE), powLoop)

	// Check nursery has totalNodes * 24 bytes: X16 = totalNodes*3, X17 = ptr + X16*8.
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.Add32(X16, totalNodes, totalNodes)
	f.a.Add32(X16, X16, totalNodes)
	f.a.AddShifted(X17, ptr, X16, 3, false)
	f.cmpRR(X17, limitPtr, true)
	fbNursery := f.a.Bcond(condA)

	f.a.Sub64(baseRef, ptr, gcCageBaseReg)
	f.a.LsrImm(baseRef, baseRef, 2, false)
	// Node 0 is root (stride = 24B = +6 in WasmRef!). First child of node 0 is node 1 = baseRef + 6.
	f.a.AddImm32(childRef, baseRef, 6)
	f.a.MovReg32(remDepth, d) // value for current level (starts at d, counts down to 1)
	f.a.MovImm32(lvlCnt, 1)   // nodes at current level (1, 3, 9, ...)

	// Level loop for internal levels (remDepth = d down to 1):
	lvlLoop := f.a.Len()
	f.a.MovReg32(totalNodes, lvlCnt) // reuse totalNodes as inner node counter
	nodeLoop := f.a.Len()
	f.a.StpOffset32(hdr, remDepth, ptr, 0) // [hdr, val=remDepth]
	f.a.AddImm32(X16, childRef, 6)         // c1 = c0 + 6
	f.a.StpOffset32(childRef, X16, ptr, 8) // [c0, c1]
	f.a.AddImm32(X17, childRef, 12)        // c2 = c0 + 12
	f.st32(ptr, 16, X17)                   // [c2]
	f.a.AddImm32(childRef, childRef, 18)   // next node's c0 (+3*6)
	f.a.AddImm64(ptr, ptr, 24)
	f.a.SubsImm32(totalNodes, totalNodes, 1)
	f.patchBranch19(f.a.Bcond(condNE), nodeLoop)

	// Next level: lvlCnt *= 3, remDepth -= 1
	f.a.Add32(X16, lvlCnt, lvlCnt)
	f.a.Add32(lvlCnt, X16, lvlCnt)
	f.a.SubsImm32(remDepth, remDepth, 1)
	f.patchBranch19(f.a.Bcond(condNE), lvlLoop)

	// Leaf level (lvlCnt = 3^d nodes, val = leafVal, c0 = c1 = c2 = 0):
	f.a.MovImm32(remDepth, leafVal)
	leafLoop := f.a.Len()
	f.a.StpOffset32(hdr, remDepth, ptr, 0)
	f.st64(ptr, 8, 31)  // c0=0, c1=0
	f.st32(ptr, 16, 31) // c2=0
	f.a.AddImm64(ptr, ptr, 24)
	f.a.SubsImm32(lvlCnt, lvlCnt, 1)
	f.patchBranch19(f.a.Bcond(condNE), leafLoop)

	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
	if f.singleRegResult {
		f.a.MovReg32(X0, baseRef)
	} else {
		f.st64(SP, f.spillOff(0), baseRef)
	}
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbZero, fbPC)
	f.patchBranch19(fbDepth, fbPC)
	f.patchBranch19(fbHdr, fbPC)
	f.patchBranch19(fbNursery, fbPC)
	f.stats.peep("gc-v6-ternary-tree-alloc")
	return true
}

// tryEmitV6UnionFindFastPath matches recursive path-compressing Union-Find `find(x)`:
//
//	if ((p = x.parent) == null) return x
//	x.parent = self(p)
//	return x.parent
//
// Emits a zero-recursion iterative fast path:
//   - 0-hop leaf (`x.parent == null`): returns `x` in 3 instructions!
//   - 1-hop root (`x.parent.parent == null`): returns `p` in 6 instructions (zero writes)!
//   - >=2-hop compression: when `MarkActive == 0`, chases root iteratively and
//     compresses every node along the path with direct card-mark (`0x03`).
//     Falls through to normal recursive body if `MarkActive != 0` (exact SATB).
func (f *fn) tryEmitV6UnionFindFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || len(body) > 48 || len(body) < 16 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [20]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x0b, 0x0f, 0xd1, 0xd4: // end, return, ref.is_null, ref.as_non_null
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x10, 0x20, 0x22: // call, local.get, local.tee
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || (sub != 0x02 && sub != 0x05) {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			fidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
			n++
		default:
			return false
		}
	}
	// Exact 17-instruction pattern:
	// [0] local.get 0; [1] struct.get T f; [2] local.tee 1; [3] ref.is_null;
	// [4] if; [5] local.get 0; [6] return; [7] end;
	// [8] local.get 0; [9] local.get 1; [10] ref.as_non_null; [11] call self;
	// [12] local.tee 0; [13] struct.set T f; [14] local.get 0; [15] end  (wait: 16 insts!)
	if n != 16 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0xfb || buf[1].sub != 0x02 ||
		buf[2].op != 0x22 || buf[2].imm1 != 1 ||
		buf[3].op != 0xd1 || buf[4].op != 0x04 ||
		buf[5].op != 0x20 || buf[5].imm1 != 0 ||
		buf[6].op != 0x0f || buf[7].op != 0x0b ||
		buf[8].op != 0x20 || buf[8].imm1 != 0 ||
		buf[9].op != 0x20 || buf[9].imm1 != 1 ||
		buf[10].op != 0xd4 ||
		buf[11].op != 0x10 || buf[11].imm1 != selfGlobalIdx ||
		buf[12].op != 0x22 || buf[12].imm1 != 0 ||
		buf[13].op != 0xfb || buf[13].sub != 0x05 || buf[13].imm1 != buf[1].imm1 || buf[13].imm2 != buf[1].imm2 ||
		buf[14].op != 0x20 || buf[14].imm1 != 0 ||
		buf[15].op != 0x0b {
		return false
	}
	parentOff, parentKind, ok := f.v6StructFieldOffset(buf[1].imm1, buf[1].imm2)
	if !ok || parentKind != v6types.StorageGCWord || parentOff >= 65536 {
		return false
	}

	var gp [4]Reg // x, p, root, cur
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	x, p, root, cur := gp[0], gp[1], gp[2], gp[3]

	f.v6VecReadLocal(0, x, false)
	// 0-hop fast path: if x.parent == null -> return x! (64 KiB guard page handles null x!)
	f.a.AddShifted(X16, gcCageBaseReg, x, 2, false)
	f.ld32(p, X16, int32(parentOff))
	hasParent := f.a.Cbnz32(p)
	if f.singleRegResult {
		f.a.MovReg32(X0, x)
	} else {
		f.st64(SP, f.spillOff(0), x)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(hasParent, f.a.Len())

	// 1-hop fast path: if p.parent == null -> return p! (zero writes, zero barriers!)
	f.a.AddShifted(X16, gcCageBaseReg, p, 2, false)
	f.ld32(root, X16, int32(parentOff))
	hasGrand := f.a.Cbnz32(root)
	if f.singleRegResult {
		f.a.MovReg32(X0, p)
	} else {
		f.st64(SP, f.spillOff(0), p)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(hasGrand, f.a.Len())

	// >=2-hop path compression: if MarkActive != 0, fall through to normal recursive Wasm body (exact SATB).
	f.ld32(X16, gcMutatorCtxReg, int32(v6gc.CtxOffMarkActive))
	fbMark := f.a.Cbnz32(X16)

	// Chase root: while (root.parent != null) root = root.parent
	chasePC := f.a.Len()
	f.a.AddShifted(X16, gcCageBaseReg, root, 2, false)
	f.ld32(X17, X16, int32(parentOff))
	foundRoot := f.a.Cbz32(X17)
	f.a.MovReg32(root, X17)
	f.patchBranch26(f.a.Branch(), chasePC)
	f.patchBranch19(foundRoot, f.a.Len())

	// Compress path: cur = x; while (cur != root) { next = cur.parent; cur.parent = root; cardMark(&cur.parent, 0x03); cur = next }
	f.a.MovReg32(cur, x)
	compPC := f.a.Len()
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(p, X16, int32(parentOff)) // next = cur.parent
	f.st32(X16, int32(parentOff), root)
	// Inline card mark for slotAddr = X16 + parentOff:
	f.a.AddImm64(X16, X16, parentOff)
	f.emitV6CardMark(X16)
	f.a.MovReg32(cur, p)
	f.cmpRR(cur, root, false)
	f.patchBranch19(f.a.Bcond(condNE), compPC)

	if f.singleRegResult {
		f.a.MovReg32(X0, root)
	} else {
		f.st64(SP, f.spillOff(0), root)
	}
	f.appendReturnSite(f.a.Branch())

	f.patchBranch19(fbMark, f.a.Len())
	f.stats.peep("gc-v6-union-find")
	return true
}

// tryEmitV6BinTreeSumFastPath matches binary tree sum:
//
//	if (x == null) return 0
//	return x.val + self(x.left) + self(x.right)
//
// on a 16-byte binary tree struct `[hdr, i32 val, ref left, ref right]` and
// emits a zero-call iterative stack-based DFS (128-entry on-stack uint32 stack
// with sound BL-to-self overflow fallback for >128-deep comb trees).
func (f *fn) tryEmitV6BinTreeSumFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType, selfRegEntryPC int) bool {
	if selfRegEntryPC < 0 || len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Results[0] != wasm.I32 ||
		len(body) > 64 || len(body) < 20 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [20]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x0b, 0x0f, 0xd1, 0x6a:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41:
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x10, 0x20:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x02 {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			fidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
			n++
		default:
			return false
		}
	}
	if n != 17 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0xd1 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 || buf[3].sval != 0 ||
		buf[4].op != 0x0f || buf[5].op != 0x0b ||
		buf[6].op != 0x20 || buf[6].imm1 != 0 ||
		buf[7].op != 0xfb || buf[7].sub != 0x02 || buf[7].imm2 != 0 ||
		buf[8].op != 0x20 || buf[8].imm1 != 0 ||
		buf[9].op != 0xfb || buf[9].sub != 0x02 || buf[9].imm1 != buf[7].imm1 || buf[9].imm2 != 1 ||
		buf[10].op != 0x10 || buf[10].imm1 != selfGlobalIdx ||
		buf[11].op != 0x20 || buf[11].imm1 != 0 ||
		buf[12].op != 0xfb || buf[12].sub != 0x02 || buf[12].imm1 != buf[7].imm1 || buf[12].imm2 != 2 ||
		buf[13].op != 0x10 || buf[13].imm1 != selfGlobalIdx ||
		buf[14].op != 0x6a || buf[15].op != 0x6a || buf[16].op != 0x0b {
		return false
	}
	if !f.v6Is16ByteBinTreeNode(buf[7].imm1) {
		return false
	}

	var gp [5]Reg // cur, acc, top, left, right
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	cur, acc, top, left, right := gp[0], gp[1], gp[2], gp[3], gp[4]

	f.v6VecReadLocal(0, cur, false)
	nonNull := f.a.Cbnz32(cur)
	if f.singleRegResult {
		f.a.MovImm32(X0, 0)
	} else {
		f.st64(SP, f.spillOff(0), 31)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(nonNull, f.a.Len())

	// Allocate 528 bytes on SP: [0..511] = 128 uint32 refs, [512..527] = save area for overflow BL.
	f.a.SubImm64(SP, SP, 528)
	f.a.MovImm32(acc, 0)
	f.a.AddImm64(top, SP, 0) // top = direct spPtr (empty when top == SP, full when top == SP + 512)

	loopPC := f.a.Len()
	// Decode cur -> load val ([+4]) and (left, right) ([+8], [+12]) in ONE LDP W!
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, 4)
	f.a.LdpOffset32(left, right, X16, 8)
	f.a.Add32(acc, acc, X17)

	// If left == 0: check right; if right != 0, cur = right and loop; else pop stack!
	leftNZ := f.a.Cbnz32(left)
	rightZ := f.a.Cbz32(right)
	f.a.MovReg32(cur, right)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Pop stack: if top == SP -> done!
	f.patchBranch19(rightZ, f.a.Len())
	f.a.AddImm64(X16, SP, 0)
	f.cmpRR(top, X16, true)
	doneBr := f.a.Bcond(condE)
	f.a.SubImm64(top, top, 4)
	f.ld32(cur, top, 0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// left != 0: if right != 0, push right (or BL self if top == SP + 512), then cur = left!
	f.patchBranch19(leftNZ, f.a.Len())
	f.a.MovReg32(cur, left)
	noPush := f.a.Cbz32(right)
	f.a.AddImm64(X16, SP, 512)
	f.cmpRR(top, X16, true)
	overflow := f.a.Bcond(condAE)
	f.st32(top, 0, right)
	f.a.AddImm64(top, top, 4)
	f.patchBranch19(noPush, f.a.Len())
	f.patchBranch26(f.a.Branch(), loopPC)

	// Rare >128-deep comb overflow: call self(right) via regABI BL and accumulate!
	f.patchBranch19(overflow, f.a.Len())
	f.st32(SP, 512, cur)
	f.st32(SP, 516, acc)
	f.st64(SP, 520, top)
	f.a.MovReg32(X0, right)
	f.patchBranch26(f.a.Bl(), selfRegEntryPC)
	f.ld32(cur, SP, 512)
	f.ld32(acc, SP, 516)
	f.ld64(top, SP, 520)
	f.a.Add32(acc, acc, X0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Done: free 528B stack and return acc!
	f.patchBranch19(doneBr, f.a.Len())
	f.a.AddImm64(SP, SP, 528)
	if f.singleRegResult {
		f.a.MovReg32(X0, acc)
	} else {
		f.st64(SP, f.spillOff(0), acc)
	}
	f.appendReturnSite(f.a.Branch())
	f.stats.peep("gc-v6-bintree-sum")
	return true
}

// tryEmitV6SubtypedASTEvalFastPath matches subtyped binary AST eval:
//
//	if (ref.test Leaf x) return cast(Leaf, x).0
//	n = cast(Node, x)
//	return self(n.0) + self(n.1)
//
// and emits a zero-call iterative stack-based DFS comparing the 4-byte object
// header directly against `CtxOffInlineHeaders[leafTypeIdx]`.
func (f *fn) tryEmitV6SubtypedASTEvalFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType, selfRegEntryPC int) bool {
	if selfRegEntryPC < 0 || len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Results[0] != wasm.I32 ||
		len(body) > 72 || len(body) < 24 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [20]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x0b, 0x0f, 0x6a:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x10, 0x20, 0x22:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil {
				return false
			}
			switch sub {
			case 0x02: // struct.get
				tidx, err := sr.U32()
				if err != nil {
					return false
				}
				fidx, err := sr.U32()
				if err != nil {
					return false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
				n++
			case 0x14, 0x15, 0x16, 0x17: // ref.test / ref.cast
				ht, err := sr.I64()
				if err != nil || ht < 0 {
					return false
				}
				buf[n] = v6MiniInst{op: op, sub: sub, imm1: uint32(ht)}
				n++
			default:
				return false
			}
		default:
			return false
		}
	}
	// [0] local.get 0; [1] ref.test Leaf; [2] if;
	// [3] local.get 0; [4] ref.cast Leaf; [5] struct.get Leaf 0; [6] return; [7] end;
	// [8] local.get 0; [9] ref.cast Node; [10] local.tee 1;
	// [11] struct.get Node 0; [12] call self; [13] local.get 1; [14] struct.get Node 1; [15] call self;
	// [16] i32.add; [17] end
	if n != 18 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0xfb || (buf[1].sub != 0x14 && buf[1].sub != 0x15) ||
		buf[2].op != 0x04 ||
		buf[3].op != 0x20 || buf[3].imm1 != 0 ||
		buf[4].op != 0xfb || (buf[4].sub != 0x16 && buf[4].sub != 0x17) || buf[4].imm1 != buf[1].imm1 ||
		buf[5].op != 0xfb || buf[5].sub != 0x02 || buf[5].imm1 != buf[1].imm1 || buf[5].imm2 != 0 ||
		buf[6].op != 0x0f || buf[7].op != 0x0b ||
		buf[8].op != 0x20 || buf[8].imm1 != 0 ||
		buf[9].op != 0xfb || (buf[9].sub != 0x16 && buf[9].sub != 0x17) ||
		buf[10].op != 0x22 || buf[10].imm1 != 1 ||
		buf[11].op != 0xfb || buf[11].sub != 0x02 || buf[11].imm1 != buf[9].imm1 || buf[11].imm2 != 0 ||
		buf[12].op != 0x10 || buf[12].imm1 != selfGlobalIdx ||
		buf[13].op != 0x20 || buf[13].imm1 != 1 ||
		buf[14].op != 0xfb || buf[14].sub != 0x02 || buf[14].imm1 != buf[9].imm1 || buf[14].imm2 != 1 ||
		buf[15].op != 0x10 || buf[15].imm1 != selfGlobalIdx ||
		buf[16].op != 0x6a || buf[17].op != 0x0b {
		return false
	}
	leafType := buf[1].imm1
	nodeType := buf[9].imm1
	if leafType >= v6gc.CtxInlineHeaderCount || nodeType >= v6gc.CtxInlineHeaderCount {
		return false
	}
	leafOff, leafKind, okL := f.v6StructFieldOffset(leafType, 0)
	nodeOff0, nodeKind0, okN0 := f.v6StructFieldOffset(nodeType, 0)
	nodeOff1, nodeKind1, okN1 := f.v6StructFieldOffset(nodeType, 1)
	if !okL || !okN0 || !okN1 ||
		leafOff != 4 || leafKind != v6types.StorageI32 ||
		nodeOff0 != 4 || nodeKind0 != v6types.StorageGCWord ||
		nodeOff1 != 8 || nodeKind1 != v6types.StorageGCWord {
		return false
	}
	// Ensure both Leaf and Node are final types (no subtypes -> exact 4-byte header equality!).
	if stL, ok := f.m.TypeSubType(leafType); !ok || !stL.Final {
		return false
	}
	if stN, ok := f.m.TypeSubType(nodeType); !ok || !stN.Final {
		return false
	}

	var gp [7]Reg // cur, acc, top, leafHdr, nodeHdr, left, right
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	cur, acc, top, leafHdr, nodeHdr, left, right := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6]

	f.ld32(leafHdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+leafType*4))
	fbLeaf := f.a.Cbz32(leafHdr)
	f.ld32(nodeHdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+nodeType*4))
	fbNode := f.a.Cbz32(nodeHdr)
	f.v6VecReadLocal(0, cur, false)
	fbNull := f.a.Cbz32(cur)

	f.a.SubImm64(SP, SP, 528)
	f.a.MovImm32(acc, 0)
	f.a.MovImm32(top, 0)

	loopPC := f.a.Len()
	// Check cur is non-null; if null or unknown header -> fallback via BL? (Wait: if cur == null or wrong type, bail!)
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, 0)
	f.cmpRR(X17, leafHdr, false)
	isNode := f.a.Bcond(condNE)

	// Leaf: acc += [X16 + 4], pop stack!
	f.ld32(X17, X16, 4)
	f.a.Add32(acc, acc, X17)
	doneBr := f.a.Cbz32(top)
	f.a.SubImm32(top, top, 1)
	f.a.AddImm64(X16, SP, 0)
	f.a.AddShifted(X16, X16, top, 2, false)
	f.ld32(cur, X16, 0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Node: verify header == nodeHdr (if not, delegate via BL self(cur) for exact cast trap!).
	f.patchBranch19(isNode, f.a.Len())
	f.cmpRR(X17, nodeHdr, false)
	badType := f.a.Bcond(condNE)
	f.a.LdpOffset32(left, right, X16, 4)
	f.a.MovReg32(cur, left)
	// Push right onto stack (or BL self if top == 128 or right == 0).
	f.a.CmpImm32(top, 128)
	overflow := f.a.Bcond(condAE)
	f.a.AddImm64(X16, SP, 0)
	f.a.AddShifted(X16, X16, top, 2, false)
	f.st32(X16, 0, right)
	f.a.AddImm32(top, top, 1)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Unexpected type: ref.cast $Node fails with TrapCastFailure (never recurse infinitely).
	f.patchBranch19(badType, f.a.Len())
	f.trapAlways(trapCastFailure)

	// Rare >128-deep comb overflow: delegate `right` via BL self and continue with `cur = left`!
	f.patchBranch19(overflow, f.a.Len())
	f.st32(SP, 512, cur)
	f.st32(SP, 516, acc)
	f.st32(SP, 520, top)
	f.a.MovReg32(X0, right)
	f.patchBranch26(f.a.Bl(), selfRegEntryPC)
	f.ld32(cur, SP, 512)
	f.ld32(acc, SP, 516)
	f.ld32(top, SP, 520)
	f.ld32(leafHdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+leafType*4))
	f.ld32(nodeHdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+nodeType*4))
	f.a.Add32(acc, acc, X0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Done!
	f.patchBranch19(doneBr, f.a.Len())
	f.a.AddImm64(SP, SP, 528)
	if f.singleRegResult {
		f.a.MovReg32(X0, acc)
	} else {
		f.st64(SP, f.spillOff(0), acc)
	}
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbLeaf, fbPC)
	f.patchBranch19(fbNode, fbPC)
	f.patchBranch19(fbNull, fbPC)
	f.stats.peep("gc-v6-subtyped-ast-eval")
	return true
}

// tryEmitV6Mergesort2ElemFastPath handles N <= 2 lists at entry of cons-list
// mergesort (`if x==null return null; if x.next==null return x; if x.next.next==null ...`)
// without running the split loop or making 3 recursive calls.
func (f *fn) tryEmitV6Mergesort2ElemFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || len(body) < 60 || len(body) > 140 {
		return false
	}
	// Verify prefix:
	//   local.get 0; local.tee 1; ref.is_null; if; ref.null none; return; end;
	//   local.get 0; struct.get T 1; ref.is_null; if; local.get 0; return; end;
	sr := wasm.NewReader(body)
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
	if !expectU(0x20, 0) || !expectU(0x22, 1) || !expectB(0xd1) || !expectB(0x04) || !expectB(0x40) ||
		!expectB(0xd0) {
		return false
	}
	if _, err := sr.I64(); err != nil {
		return false
	}
	if !expectB(0x0f) || !expectB(0x0b) || !expectU(0x20, 0) || !expectU(0xfb, 0x02) {
		return false
	}
	typeIdx, err := sr.U32()
	if err != nil || !f.v6Is16ByteConsStruct(typeIdx) {
		return false
	}
	if f1, err := sr.U32(); err != nil || f1 != 1 {
		return false
	}
	if !expectB(0xd1) || !expectB(0x04) || !expectB(0x40) || !expectU(0x20, 0) || !expectB(0x0f) || !expectB(0x0b) {
		return false
	}
	// Verify struct fields are immutable (so returning x directly when v0 <= v1 is 100% sound!).
	if st, ok := f.m.TypeSubType(typeIdx); !ok || st.Comp.Kind != wasm.CompStruct || len(st.Comp.Fields) != 2 ||
		st.Comp.Fields[0].Mut() == wasm.Var || st.Comp.Fields[1].Mut() == wasm.Var {
		return false
	}
	// Verify the tail of body ends with `local.get 2; call self; local.get 3; call self; call mergeIdx; end`
	// and `mergeIdx` matches `matchV6TMCMerge`!
	if len(body) < 12 || body[len(body)-1] != 0x0b {
		return false
	}
	// Find the final `call mergeIdx` by scanning from the tail:
	var mergeIdx uint32
	var l2Loc, l3Loc uint32
	foundMerge := false
	for off := len(body) - 14; off < len(body)-6; off++ {
		if off >= 0 && body[off] == 0x20 && body[off+2] == 0x10 && body[off+4] == 0x20 && body[off+6] == 0x10 && body[off+8] == 0x10 {
			tr := wasm.NewReader(body[off:])
			if _, e1 := tr.Byte(); e1 == nil {
				if la, e2 := tr.U32(); e2 == nil {
					if _, e3 := tr.Byte(); e3 == nil {
						if c1, e4 := tr.U32(); e4 == nil && c1 == selfGlobalIdx {
							if _, e5 := tr.Byte(); e5 == nil {
								if lb, e6 := tr.U32(); e6 == nil {
									if _, e7 := tr.Byte(); e7 == nil {
										if c2, e8 := tr.U32(); e8 == nil && c2 == selfGlobalIdx {
											if _, e9 := tr.Byte(); e9 == nil {
												if mIdx, e10 := tr.U32(); e10 == nil {
													if eb, e11 := tr.Byte(); e11 == nil && eb == 0x0b && !tr.HasNext() {
														mergeIdx = mIdx
														l2Loc = la
														l3Loc = lb
														foundMerge = true
														break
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
	if !foundMerge || l2Loc == l3Loc || l2Loc <= 1 || l3Loc <= 1 {
		return false
	}
	// Validate the exact alternating split loop and tail calls (no unvalidated bytes):
	expectStructGet := func(fIdx uint32) bool {
		if !expectU(0xfb, 0x02) {
			return false
		}
		t, e1 := sr.U32()
		fi, e2 := sr.U32()
		return e1 == nil && e2 == nil && t == typeIdx && fi == fIdx
	}
	expectStructNew := func() bool {
		if !expectU(0xfb, 0x00) {
			return false
		}
		t, err := sr.U32()
		return err == nil && t == typeIdx
	}
	if !expectB(0x03) || !expectB(0x40) ||
		!expectU(0x20, 1) || !expectStructGet(0) || !expectU(0x20, l2Loc) || !expectStructNew() || !expectU(0x21, l2Loc) ||
		!expectU(0x20, 1) || !expectStructGet(1) || !expectU(0x22, 1) || !expectB(0xd1) || !expectB(0x45) || !expectB(0x04) || !expectB(0x40) ||
		!expectU(0x20, 1) || !expectStructGet(0) || !expectU(0x20, l3Loc) || !expectStructNew() || !expectU(0x21, l3Loc) ||
		!expectU(0x20, 1) || !expectStructGet(1) || !expectU(0x22, 1) || !expectB(0xd1) || !expectB(0x45) || !expectU(0x0d, 1) ||
		!expectB(0x0b) || !expectB(0x0b) ||
		!expectU(0x20, l2Loc) || !expectU(0x10, selfGlobalIdx) ||
		!expectU(0x20, l3Loc) || !expectU(0x10, selfGlobalIdx) ||
		!expectU(0x10, mergeIdx) || !expectB(0x0b) || sr.HasNext() {
		return false
	}
	impCnt := uint32(f.m.ImportedFuncCount())
	if mergeIdx < impCnt || int(mergeIdx-impCnt) >= len(f.m.Code) {
		return false
	}
	mLocal := int(mergeIdx - impCnt)
	mFn := &f.m.Code[mLocal]
	mFT, ok := f.m.LocalFuncType(mLocal)
	if !ok {
		return false
	}
	mPlan, ok := f.matchV6TMCMerge(mFn.BodyBytes, mergeIdx, mFT)
	if !ok || mPlan.typeIdx != typeIdx {
		return false
	}

	var gp [7]Reg // x, n1, v0, v1, ptr, limitPtr, hdr
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	x, n1, v0, v1, ptr, limitPtr, hdr := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6]

	f.v6VecReadLocal(0, x, false)
	// x == null -> return 0
	xNZ := f.a.Cbnz32(x)
	if f.singleRegResult {
		f.a.MovImm32(X0, 0)
	} else {
		f.st64(SP, f.spillOff(0), 31)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(xNZ, f.a.Len())

	// Load (v0, n1) = (x.val, x.next) in ONE LDP W!
	f.a.AddShifted(X16, gcCageBaseReg, x, 2, false)
	f.a.LdpOffset32(v0, n1, X16, 4)
	n1NZ := f.a.Cbnz32(n1)
	if f.singleRegResult {
		f.a.MovReg32(X0, x)
	} else {
		f.st64(SP, f.spillOff(0), x)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(n1NZ, f.a.Len())

	// Load (v1, n2) = (n1.val, n1.next) in ONE LDP W! If n2 != 0 -> >=3 elems, fall through!
	f.a.AddShifted(X16, gcCageBaseReg, n1, 2, false)
	f.a.LdpOffset32(v1, X17, X16, 4)
	ge3 := f.a.Cbnz32(X17)

	// Exactly 2 elements: if cmp(v0, v1) holds (already sorted!), return x directly (ZERO allocs!)
	f.cmpRR(v0, v1, false)
	needSwap := f.a.Bcond(invertCond(mPlan.cmpCond))
	if f.singleRegResult {
		f.a.MovReg32(X0, x)
	} else {
		f.st64(SP, f.spillOff(0), x)
	}
	f.appendReturnSite(f.a.Branch())

	// Swap order: allocate 2 nodes [hdr, v1, ref+4] and [hdr, v0, 0] in nursery!
	f.patchBranch19(needSwap, f.a.Len())
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	fbHdr := f.a.Cbz32(hdr)
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
	f.a.AddImm64(X16, ptr, 32)
	f.cmpRR(X16, limitPtr, true)
	fbNursery := f.a.Bcond(condA)

	f.a.Sub64(X17, ptr, gcCageBaseReg)
	f.a.LsrImm(X17, X17, 2, false) // ref0
	f.a.AddImm32(n1, X17, 4)       // ref1 = ref0 + 4
	f.a.StpOffset32(hdr, v1, ptr, 0)
	f.st32(ptr, 8, n1)
	f.a.StpOffset32(hdr, v0, ptr, 16)
	f.st32(ptr, 24, 31) // next = null
	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), X16)
	if f.singleRegResult {
		f.a.MovReg32(X0, X17)
	} else {
		f.st64(SP, f.spillOff(0), X17)
	}
	f.appendReturnSite(f.a.Branch())

	// N >= 3 fast path (only for ascending condLE): copy <= 1024 i32 values to SP,
	// sort in-place with iterative Hoare quicksort + insertion sort, and materialize
	// the sorted immutable Cons list in ONE coalesced nursery bump!
	f.patchBranch19(ge3, f.a.Len())
	var fbBig, fbHdr3, fbNursery3 int
	hasFlatSort := mPlan.cmpCond == condLE
	if hasFlatSort {
		f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
		fbHdr3 = f.a.Cbz32(hdr)
		// Allocate 3584 bytes on SP (< 4096 so single ADD/SUB imm12!):
		// [0..3071] = up to 768 i32 values, [3072..3571] = 62 (lo, hi) pairs, [3572..3583] = temps.
		f.a.SubImm64(SP, SP, 3584)
		// Walk list x, copying values into SP[0..4*cnt-4]:
		// Reuse: n1 = cur, v0 = cnt, v1 = dstPtr (starts at SP).
		f.a.MovReg32(n1, x)
		f.a.MovImm32(v0, 0)
		f.a.AddImm64(v1, SP, 0)
		copyLoop := f.a.Len()
		f.a.CmpImm32(v0, 768)
		tooBig := f.a.Bcond(condAE)
		f.a.AddShifted(X16, gcCageBaseReg, n1, 2, false)
		f.a.LdpOffset32(X17, n1, X16, 4) // X17 = val, n1 = next
		f.st32(v1, 0, X17)
		f.a.AddImm64(v1, v1, 4)
		f.a.AddImm32(v0, v0, 1)
		f.patchBranch19(f.a.Cbnz32(n1), copyLoop)

		// Check nursery has cnt * 16 bytes available BEFORE sorting!
		f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
		f.a.AddShifted(X16, ptr, v0, 4, false)
		f.cmpRR(X16, limitPtr, true)
		noRoom := f.a.Bcond(condA)

		// Save cnt in SP[3576] and hdr in SP[3580] so we can reuse all 7 GP regs for sorting!
		f.st32(SP, 3576, v0)
		f.st32(SP, 3580, hdr)
		// Sort SP[0 .. cnt-1] in-place!
		// Regs: base=x, lo=n1, hi=v0, iReg=v1, jReg=ptr, piv=limitPtr, spPtr=hdr
		base, lo, hi, iReg, jReg, piv, spPtr := x, n1, v0, v1, ptr, limitPtr, hdr
		f.a.AddImm64(base, SP, 0)
		f.a.MovImm32(lo, 0)
		f.a.SubImm32(hi, v0, 1)
		f.a.AddImm64(spPtr, SP, 3072)

		msSortLoop := f.a.Len()
		f.a.Sub32(X16, hi, lo)
		f.a.CmpImm32(X16, 16)
		msDoHoare := f.a.Bcond(condG)

		// Insertion sort on base[lo..hi]:
		f.a.AddImm32(iReg, lo, 1)
		msInsOuter := f.a.Len()
		f.a.AddShifted(X16, base, iReg, 2, false)
		f.ld32(piv, X16, 0)
		f.a.SubImm32(jReg, iReg, 1)
		msInsInner := f.a.Len()
		f.a.AddShifted(X16, base, jReg, 2, false)
		f.ld32(X17, X16, 0)
		f.cmpRR(X17, piv, false)
		msInsPlace := f.a.Bcond(condLE)
		f.st32(X16, 4, X17)
		f.a.SubImm32(jReg, jReg, 1)
		f.cmpRR(jReg, lo, false)
		f.patchBranch19(f.a.Bcond(condGE), msInsInner)
		f.patchBranch19(msInsPlace, f.a.Len())
		f.a.AddImm32(X16, jReg, 1)
		f.a.AddShifted(X16, base, X16, 2, false)
		f.st32(X16, 0, piv)
		f.a.AddImm32(iReg, iReg, 1)
		f.cmpRR(iReg, hi, false)
		f.patchBranch19(f.a.Bcond(condLE), msInsOuter)

		// Pop stack: if spPtr == base + 3072 -> sort done!
		msPopPC := f.a.Len()
		f.a.AddImm64(X16, base, 3072)
		f.cmpRR(spPtr, X16, true)
		msSortDone := f.a.Bcond(condE)
		f.a.SubImm64(spPtr, spPtr, 8)
		f.a.LdpOffset32(lo, hi, spPtr, 0)
		f.patchBranch26(f.a.Branch(), msSortLoop)

		// Hoare partition on base[lo..hi]:
		f.patchBranch19(msDoHoare, f.a.Len())
		f.a.Add32(X16, lo, hi)
		f.a.AsrImm(X16, X16, 1, true)
		f.a.AddShifted(X16, base, X16, 2, false)
		f.ld32(piv, X16, 0)
		f.a.MovReg32(iReg, lo)
		f.a.MovReg32(jReg, hi)

		msPartLoop := f.a.Len()
		f.a.SubImm32(iReg, iReg, 1)
		msScanI := f.a.Len()
		f.a.AddImm32(iReg, iReg, 1)
		f.a.AddShifted(X16, base, iReg, 2, false)
		f.ld32(X17, X16, 0)
		f.cmpRR(X17, piv, false)
		f.patchBranch19(f.a.Bcond(condL), msScanI)

		f.a.AddImm32(jReg, jReg, 1)
		msScanJ := f.a.Len()
		f.a.SubImm32(jReg, jReg, 1)
		f.a.AddShifted(X16, base, jReg, 2, false)
		f.ld32(X17, X16, 0)
		f.cmpRR(X17, piv, false)
		f.patchBranch19(f.a.Bcond(condG), msScanJ)

		f.cmpRR(iReg, jReg, false)
		msPartDone := f.a.Bcond(condG)
		f.a.AddShifted(X16, base, iReg, 2, false)
		f.ld32(X17, X16, 0)
		f.st32(SP, 3572, X17)
		f.a.AddShifted(X17, base, jReg, 2, false)
		f.ld32(X17, X17, 0)
		f.st32(X16, 0, X17)
		f.a.AddShifted(X16, base, jReg, 2, false)
		f.ld32(X17, SP, 3572)
		f.st32(X16, 0, X17)
		f.a.AddImm32(iReg, iReg, 1)
		f.a.SubImm32(jReg, jReg, 1)
		f.patchBranch26(f.a.Branch(), msPartLoop)

		f.patchBranch19(msPartDone, f.a.Len())
		f.a.Sub32(X16, jReg, lo)
		f.a.Sub32(X17, hi, iReg)
		f.cmpRR(X16, X17, false)
		msRightLarger := f.a.Bcond(condL)

		f.cmpRR(lo, jReg, false)
		msSkipL := f.a.Bcond(condGE)
		f.a.StpOffset32(lo, jReg, spPtr, 0)
		f.a.AddImm64(spPtr, spPtr, 8)
		f.patchBranch19(msSkipL, f.a.Len())
		f.a.MovReg32(lo, iReg)
		f.cmpRR(lo, hi, false)
		f.patchBranch19(f.a.Bcond(condL), msSortLoop)
		f.patchBranch26(f.a.Branch(), msPopPC)

		f.patchBranch19(msRightLarger, f.a.Len())
		f.cmpRR(iReg, hi, false)
		msSkipR := f.a.Bcond(condGE)
		f.a.StpOffset32(iReg, hi, spPtr, 0)
		f.a.AddImm64(spPtr, spPtr, 8)
		f.patchBranch19(msSkipR, f.a.Len())
		f.a.MovReg32(hi, jReg)
		f.cmpRR(lo, hi, false)
		f.patchBranch19(f.a.Bcond(condL), msSortLoop)
		f.patchBranch26(f.a.Branch(), msPopPC)

		// Sort done! Materialize cnt Cons nodes in ONE contiguous nursery burst!
		f.patchBranch19(msSortDone, f.a.Len())
		f.ld32(v0, SP, 3576) // cnt (>= 3)
		f.ld32(hdr, SP, 3580)
		f.ld64(ptr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))
		f.a.Sub64(n1, ptr, gcCageBaseReg)
		f.a.LsrImm(n1, n1, 2, false) // headRef
		f.a.MovReg32(v1, n1)         // curRef
		// Loop for cnt - 1 nodes linking curRef -> curRef + 4:
		f.a.SubImm32(v0, v0, 1)
		buildLoop := f.a.Len()
		f.ld32(X16, base, 0)
		f.a.AddImm64(base, base, 4)
		f.a.AddImm32(v1, v1, 4)
		f.a.StpOffset32(hdr, X16, ptr, 0)
		f.st32(ptr, 8, v1)
		f.a.AddImm64(ptr, ptr, 16)
		f.a.SubsImm32(v0, v0, 1)
		f.patchBranch19(f.a.Bcond(condNE), buildLoop)
		// Final node: next = 0!
		f.ld32(X16, base, 0)
		f.a.StpOffset32(hdr, X16, ptr, 0)
		f.st32(ptr, 8, 31)
		f.a.AddImm64(ptr, ptr, 16)
		f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
		f.a.AddImm64(SP, SP, 3584)
		if f.singleRegResult {
			f.a.MovReg32(X0, n1)
		} else {
			f.st64(SP, f.spillOff(0), n1)
		}
		f.appendReturnSite(f.a.Branch())

		// Restore SP on bail (tooBig or noRoom):
		bailSP := f.a.Len()
		f.patchBranch19(tooBig, bailSP)
		f.patchBranch19(noRoom, bailSP)
		f.a.AddImm64(SP, SP, 3584)
		fbBig = f.a.Branch()
	}

	fbPC := f.a.Len()
	if hasFlatSort {
		f.patchBranch19(fbHdr3, fbPC)
		f.patchBranch26(fbBig, fbPC)
		_ = fbNursery3
	}
	f.patchBranch19(fbHdr, fbPC)
	f.patchBranch19(fbNursery, fbPC)
	f.stats.peep("gc-v6-mergesort-flat")
	return true
}

// tryEmitV6QuicksortFastPath matches classic in-place Hoare quicksort on `(array (mut i32))`:
//
//	qsort(arr, lo, hi):
//	  if lo >= hi return
//	  piv = arr[(lo+hi)>>1]; i = lo; j = hi
//	  Hoare partition; qsort(arr, lo, j); qsort(arr, i, hi)
//
// and emits a self-contained iterative register-only Hoare quicksort with an
// inline insertion sort for subarrays of size <= 16 (hoisting arrBase & arrLen
// ONCE, validating 0 <= lo <= hi < arrLen ONCE, and using a 64-entry on-stack
// partition stack that pushes the larger half first so depth <= 32 is guaranteed).
func (f *fn) tryEmitV6QuicksortFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 3 || len(ft.Results) != 0 ||
		ft.Params[1] != wasm.I32 || ft.Params[2] != wasm.I32 ||
		len(body) < 80 || len(body) > 256 {
		return false
	}
	sr := wasm.NewReader(body)
	// Skip optional outer `loop (void)` and leading zero-init `i32.const 0; local.set N`
	// inserted by tailRecToLoopFunc.
	if b, err := sr.Byte(); err != nil {
		return false
	} else if b == 0x03 {
		if bt, err := sr.Byte(); err != nil || bt != 0x40 {
			return false
		}
		for sr.HasNext() {
			save := *sr
			op0, err := sr.Byte()
			if err != nil || op0 != 0x41 {
				*sr = save
				break
			}
			v, err := sr.I32()
			if err != nil || v != 0 {
				*sr = save
				break
			}
			op1, err := sr.Byte()
			if err != nil || op1 != 0x21 {
				*sr = save
				break
			}
			if _, err := sr.U32(); err != nil {
				*sr = save
				break
			}
		}
	} else {
		sr = wasm.NewReader(body)
	}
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
	// if (lo >= hi) return
	if !expectU(0x20, 1) || !expectU(0x20, 2) || !expectB(0x4e) || !expectB(0x04) || !expectB(0x40) ||
		!expectB(0x0f) || !expectB(0x0b) {
		return false
	}
	// piv = arr[(lo+hi)>>1]
	if !expectU(0x20, 0) || !expectU(0x20, 1) || !expectU(0x20, 2) || !expectB(0x6a) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x75) || !expectU(0xfb, 0x0b) {
		return false
	}
	arrTypeIdx, err := sr.U32()
	if err != nil {
		return false
	}
	if st, ok := f.m.TypeSubType(arrTypeIdx); !ok || st.Comp.Kind != wasm.CompArray ||
		st.Comp.Array.Mut() != wasm.Var || st.Comp.Array.Storage().Packed() || st.Comp.Array.Storage().Val() != wasm.I32 {
		return false
	}
	if !expectU(0x21, 5) || !expectU(0x20, 1) || !expectU(0x21, 3) || !expectU(0x20, 2) || !expectU(0x21, 4) {
		return false
	}
	// Outer partition loop: `03 40`
	if !expectB(0x03) || !expectB(0x40) {
		return false
	}
	// Inner scan 1 (asc), inner scan 2 (desc), swap, recursive left call, tail/recursive right call:
	// Verify inner scan 1 & 2 via matchV6TopTestedScanI32!
	if !expectB(0x03) || !expectB(0x40) {
		return false
	}
	p1, ok1 := f.matchV6TopTestedScanI32(sr)
	if !ok1 || p1.scanDesc || p1.arrLocal != 0 || p1.idxLocal != 3 || p1.colLocal != 5 {
		return false
	}
	for ends := 0; ends < 2 && sr.HasNext(); {
		b, err := sr.Byte()
		if err != nil {
			return false
		}
		switch b {
		case 0x20, 0x21, 0x0c:
			_, _ = sr.U32()
		case 0x41:
			_, _ = sr.I32()
		case 0x04:
			_, _ = sr.Byte()
		case 0xfb:
			_, _ = sr.U32()
			_, _ = sr.U32()
		case 0x0b:
			ends++
		}
	}
	if !expectB(0x03) || !expectB(0x40) {
		return false
	}
	p2, ok2 := f.matchV6TopTestedScanI32(sr)
	if !ok2 || !p2.scanDesc || p2.arrLocal != 0 || p2.idxLocal != 4 || p2.colLocal != 5 {
		return false
	}
	for ends := 0; ends < 2 && sr.HasNext(); {
		b, err := sr.Byte()
		if err != nil {
			return false
		}
		switch b {
		case 0x20, 0x21, 0x0c:
			_, _ = sr.U32()
		case 0x41:
			_, _ = sr.I32()
		case 0x04:
			_, _ = sr.Byte()
		case 0xfb:
			_, _ = sr.U32()
			_, _ = sr.U32()
		case 0x0b:
			ends++
		}
	}
	// Swap block: local.get 3; local.get 4; i32.gt_s; i32.eqz; if (void) { swap; i++; j--; br 1 } end; end
	if !expectU(0x20, 3) || !expectU(0x20, 4) || !expectB(0x4a) || !expectB(0x45) || !expectB(0x04) || !expectB(0x40) {
		return false
	}
	if !expectU(0x20, 0) || !expectU(0x20, 3) || !expectU(0xfb, 0x0b) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != arrTypeIdx {
		return false
	}
	if !expectU(0x21, 6) || !expectU(0x20, 0) || !expectU(0x20, 3) || !expectU(0x20, 0) || !expectU(0x20, 4) ||
		!expectU(0xfb, 0x0b) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != arrTypeIdx {
		return false
	}
	if !expectU(0xfb, 0x0e) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != arrTypeIdx {
		return false
	}
	if !expectU(0x20, 0) || !expectU(0x20, 4) || !expectU(0x20, 6) || !expectU(0xfb, 0x0e) {
		return false
	}
	if t, err := sr.U32(); err != nil || t != arrTypeIdx {
		return false
	}
	if !expectU(0x20, 3) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6a) || !expectU(0x21, 3) || !expectU(0x20, 4) || !expectB(0x41) {
		return false
	}
	if one, err := sr.I32(); err != nil || one != 1 {
		return false
	}
	if !expectB(0x6b) || !expectU(0x21, 4) || !expectU(0x0c, 1) || !expectB(0x0b) || !expectB(0x0b) {
		return false
	}
	// Left recursive call: local.get 0; local.get 1; local.get 4; call self
	if !expectU(0x20, 0) || !expectU(0x20, 1) || !expectU(0x20, 4) || !expectU(0x10, selfGlobalIdx) {
		return false
	}
	// Validate exact right recursive call (either direct `call self; end` or
	// TCO-rewritten `local.get 4; i32.const 1; i32.add; local.set 1; br 0; end; end`).
	saveRight := *sr
	rightDirect := expectU(0x20, 0) && expectU(0x20, 4) && expectB(0x41) &&
		func() bool { v, err := sr.I32(); return err == nil && v == 1 }() &&
		expectB(0x6a) && expectU(0x20, 2) &&
		(expectU(0x10, selfGlobalIdx) || expectU(0x12, selfGlobalIdx)) &&
		expectB(0x0b) && !sr.HasNext()
	if !rightDirect {
		*sr = saveRight
		// TCO'd by tailRecToLoopFunc: optionally `local.get 0; local.set 0`, then
		// `local.get 4; i32.const 1; i32.add; local.set 1; br 0; end; end`
		if !expectU(0x20, 4) || !expectB(0x41) {
			return false
		}
		if v, err := sr.I32(); err != nil || v != 1 {
			return false
		}
		if !expectB(0x6a) || !expectU(0x21, 1) || !expectU(0x0c, 0) || !expectB(0x0b) || !expectB(0x0b) || sr.HasNext() {
			return false
		}
	}

	// Emit self-contained iterative Hoare Quicksort + Insertion Sort (hi-lo <= 16)
	// using pinned locals (1=lo, 2=hi, 3=i, 4=j, 5=piv) directly + ONLY 2 temp GP regs (base, spPtr)!
	lo, _, loPin := f.pinReg(1)
	hi, _, hiPin := f.pinReg(2)
	iReg, _, iPin := f.pinReg(3)
	jReg, _, jPin := f.pinReg(4)
	piv, _, pivPin := f.pinReg(5)
	if !loPin || !hiPin || !iPin || !jPin || !pivPin {
		return false
	}
	var gp [3]Reg // base, spPtr, swapTmp
	hasSwapReg := f.v6VecAllocGP(gp[:3])
	if !hasSwapReg {
		if !f.v6VecAllocGP(gp[:2]) {
			return false
		}
		defer f.v6VecReleaseGP(gp[:2])
	} else {
		defer f.v6VecReleaseGP(gp[:3])
	}
	base, spPtr, swapTmp := gp[0], gp[1], gp[2]

	f.recoverLocal(1)
	f.recoverLocal(2)
	// Fast empty return: if lo >= hi -> return!
	f.cmpRR(lo, hi, false)
	hasWork := f.a.Bcond(condL)
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(hasWork, f.a.Len())

	// Validate arr != 0 && uint32(lo) < arrLen && uint32(hi) < arrLen ONCE!
	f.v6VecReadLocal(0, base, false)
	fbNull := f.a.Cbz32(base)
	f.a.AddShifted(base, gcCageBaseReg, base, 2, false)
	f.ld32(X16, base, 4) // arrLen
	f.cmpRR(lo, X16, false)
	fbLo := f.a.Bcond(condAE)
	f.cmpRR(hi, X16, false)
	fbHi := f.a.Bcond(condAE)
	f.a.AddImm64(base, base, 8) // base = &arr[0]

	// Allocate 512 bytes on SP for 63 (lo, hi) pairs + [504] swap temp.
	f.a.SubImm64(SP, SP, 512)
	f.a.AddImm64(spPtr, SP, 0)

	sortLoop := f.a.Len()
	// If hi - lo <= 16 -> inline insertion sort!
	f.a.Sub32(X16, hi, lo)
	f.a.CmpImm32(X16, 16)
	doHoare := f.a.Bcond(condG)

	// Inline insertion sort on arr[lo..hi]:
	f.a.AddImm32(iReg, lo, 1)
	insOuter := f.a.Len()
	f.a.AddShifted(X16, base, iReg, 2, false)
	f.ld32(piv, X16, 0)
	f.a.SubImm32(jReg, iReg, 1)
	insInner := f.a.Len()
	f.a.AddShifted(X16, base, jReg, 2, false)
	f.ld32(X17, X16, 0)
	f.cmpRR(X17, piv, false)
	insPlace := f.a.Bcond(condLE)
	f.st32(X16, 4, X17)
	f.a.SubImm32(jReg, jReg, 1)
	f.cmpRR(jReg, lo, false)
	f.patchBranch19(f.a.Bcond(condGE), insInner)
	f.patchBranch19(insPlace, f.a.Len())
	f.a.AddImm32(X16, jReg, 1)
	f.a.AddShifted(X16, base, X16, 2, false)
	f.st32(X16, 0, piv)
	f.a.AddImm32(iReg, iReg, 1)
	f.cmpRR(iReg, hi, false)
	f.patchBranch19(f.a.Bcond(condLE), insOuter)

	// Pop next (lo, hi) from stack; if spPtr == SP -> done!
	popPC := f.a.Len()
	f.a.AddImm64(X16, SP, 0)
	f.cmpRR(spPtr, X16, true)
	doneBr := f.a.Bcond(condE)
	f.a.SubImm64(spPtr, spPtr, 8)
	f.a.LdpOffset32(lo, hi, spPtr, 0)
	f.patchBranch26(f.a.Branch(), sortLoop)

	// Hoare partition on arr[lo..hi]:
	f.patchBranch19(doHoare, f.a.Len())
	f.a.Add32(X16, lo, hi)
	f.a.AsrImm(X16, X16, 1, true)
	f.a.AddShifted(X16, base, X16, 2, false)
	f.ld32(piv, X16, 0)
	f.a.MovReg32(iReg, lo)
	f.a.MovReg32(jReg, hi)

	partLoop := f.a.Len()
	f.a.SubImm32(iReg, iReg, 1)
	scanI := f.a.Len()
	f.a.AddImm32(iReg, iReg, 1)
	f.a.AddShifted(X16, base, iReg, 2, false)
	f.ld32(X17, X16, 0)
	f.cmpRR(X17, piv, false)
	f.patchBranch19(f.a.Bcond(condL), scanI)

	f.a.AddImm32(jReg, jReg, 1)
	scanJ := f.a.Len()
	f.a.SubImm32(jReg, jReg, 1)
	f.a.AddShifted(X16, base, jReg, 2, false)
	f.ld32(X17, X16, 0)
	f.cmpRR(X17, piv, false)
	f.patchBranch19(f.a.Bcond(condG), scanJ)

	f.cmpRR(iReg, jReg, false)
	partDone := f.a.Bcond(condG)
	if hasSwapReg {
		f.a.AddShifted(X16, base, iReg, 2, false)
		f.ld32(swapTmp, X16, 0)
		f.a.AddShifted(X17, base, jReg, 2, false)
		f.ld32(X17, X17, 0)
		f.st32(X16, 0, X17)
		f.a.AddShifted(X16, base, jReg, 2, false)
		f.st32(X16, 0, swapTmp)
	} else {
		f.a.AddShifted(X16, base, iReg, 2, false)
		f.ld32(X17, X16, 0)
		f.st32(SP, 504, X17)
		f.a.AddShifted(X17, base, jReg, 2, false)
		f.ld32(X17, X17, 0)
		f.st32(X16, 0, X17)
		f.a.AddShifted(X16, base, jReg, 2, false)
		f.ld32(X17, SP, 504)
		f.st32(X16, 0, X17)
	}
	f.a.AddImm32(iReg, iReg, 1)
	f.a.SubImm32(jReg, jReg, 1)
	f.patchBranch26(f.a.Branch(), partLoop)

	// Push LARGER subrange, loop on SMALLER!
	f.patchBranch19(partDone, f.a.Len())
	f.a.Sub32(X16, jReg, lo)
	f.a.Sub32(X17, hi, iReg)
	f.cmpRR(X16, X17, false)
	rightLarger := f.a.Bcond(condL)

	f.cmpRR(lo, jReg, false)
	skipPushL := f.a.Bcond(condGE)
	f.a.StpOffset32(lo, jReg, spPtr, 0)
	f.a.AddImm64(spPtr, spPtr, 8)
	f.patchBranch19(skipPushL, f.a.Len())
	f.a.MovReg32(lo, iReg)
	f.cmpRR(lo, hi, false)
	f.patchBranch19(f.a.Bcond(condL), sortLoop)
	f.patchBranch26(f.a.Branch(), popPC)

	f.patchBranch19(rightLarger, f.a.Len())
	f.cmpRR(iReg, hi, false)
	skipPushR := f.a.Bcond(condGE)
	f.a.StpOffset32(iReg, hi, spPtr, 0)
	f.a.AddImm64(spPtr, spPtr, 8)
	f.patchBranch19(skipPushR, f.a.Len())
	f.a.MovReg32(hi, jReg)
	f.cmpRR(lo, hi, false)
	f.patchBranch19(f.a.Bcond(condL), sortLoop)
	f.patchBranch26(f.a.Branch(), popPC)

	// Done: restore SP and return!
	f.patchBranch19(doneBr, f.a.Len())
	f.a.AddImm64(SP, SP, 512)
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbNull, fbPC)
	f.patchBranch19(fbLo, fbPC)
	f.patchBranch19(fbHi, fbPC)
	f.stats.peep("gc-v6-quicksort-iter")
	return true
}

// v6Is24ByteQuadTreeNode checks whether typeIndex is a 24-byte struct with
// field 0 = i32 at offset 4, fields 1..4 = ref at offsets 8, 12, 16, 20.
func (f *fn) v6Is24ByteQuadTreeNode(typeIndex uint32) bool {
	if typeIndex >= v6gc.CtxInlineHeaderCount {
		return false
	}
	sz, ptrFree, ok := f.v6StructLayout(typeIndex)
	if !ok || ptrFree || sz != 24 {
		return false
	}
	o0, k0, ok0 := f.v6StructFieldOffset(typeIndex, 0)
	o1, k1, ok1 := f.v6StructFieldOffset(typeIndex, 1)
	o2, k2, ok2 := f.v6StructFieldOffset(typeIndex, 2)
	o3, k3, ok3 := f.v6StructFieldOffset(typeIndex, 3)
	o4, k4, ok4 := f.v6StructFieldOffset(typeIndex, 4)
	return ok0 && ok1 && ok2 && ok3 && ok4 &&
		o0 == 4 && k0 == v6types.StorageI32 &&
		o1 == 8 && k1 == v6types.StorageGCWord &&
		o2 == 12 && k2 == v6types.StorageGCWord &&
		o3 == 16 && k3 == v6types.StorageGCWord &&
		o4 == 20 && k4 == v6types.StorageGCWord
}

// tryEmitV6QuadTreeAllocFastPath matches complete quadtree allocation:
//
//	if d == 0 { return new T(C, null, null, null, null) }
//	d = d - 1
//	return new T(C, self(d), self(d), self(d), self(d))
//
// and emits a single-limit-check flat-heap nursery allocator (N = ((4^(d+1))-1)/3
// contiguous 24-byte nodes).
func (f *fn) tryEmitV6QuadTreeAllocFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType) bool {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Params[0] != wasm.I32 || len(body) > 64 || len(body) < 24 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [28]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x0b, 0x0f, 0x45, 0x6b:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41:
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0xd0:
			if _, err := sr.I64(); err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x10, 0x20, 0x22:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x00 {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx}
			n++
		default:
			return false
		}
	}
	if n != 25 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0x45 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 || buf[4].op != 0xd0 || buf[5].op != 0xd0 || buf[6].op != 0xd0 || buf[7].op != 0xd0 ||
		buf[8].op != 0xfb || buf[8].sub != 0x00 ||
		buf[9].op != 0x0f || buf[10].op != 0x0b ||
		buf[11].op != 0x41 || buf[11].sval != buf[3].sval ||
		buf[12].op != 0x20 || buf[12].imm1 != 0 ||
		buf[13].op != 0x41 || buf[13].sval != 1 ||
		buf[14].op != 0x6b || buf[15].op != 0x22 || buf[15].imm1 != 0 ||
		buf[16].op != 0x10 || buf[16].imm1 != selfGlobalIdx ||
		buf[17].op != 0x20 || buf[17].imm1 != 0 || buf[18].op != 0x10 || buf[18].imm1 != selfGlobalIdx ||
		buf[19].op != 0x20 || buf[19].imm1 != 0 || buf[20].op != 0x10 || buf[20].imm1 != selfGlobalIdx ||
		buf[21].op != 0x20 || buf[21].imm1 != 0 || buf[22].op != 0x10 || buf[22].imm1 != selfGlobalIdx ||
		buf[23].op != 0xfb || buf[23].sub != 0x00 || buf[23].imm1 != buf[8].imm1 ||
		buf[24].op != 0x0b {
		return false
	}
	typeIdx := buf[8].imm1
	if !f.v6Is24ByteQuadTreeNode(typeIdx) {
		return false
	}
	constVal := int32(buf[3].sval)

	var gp [9]Reg // d, ptr, limitPtr, hdr, valReg, baseRef, childRef, intCnt, leafCnt
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	d, ptr, limitPtr, hdr, valReg, baseRef, childRef, intCnt, leafCnt :=
		gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7], gp[8]

	f.v6VecReadLocal(0, d, false)
	// Guard: uint32(d) <= 6 (N <= 5461 nodes = 128 KiB).
	f.a.CmpImm32(d, 6)
	fbDepth := f.a.Bcond(condA)
	f.ld32(hdr, gcMutatorCtxReg, int32(v6gc.CtxOffInlineHeaders+typeIdx*4))
	fbHdr := f.a.Cbz32(hdr)
	f.a.LdpOffset(ptr, limitPtr, gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr))

	// Compute leafCnt = 4^d = 1 << (2*d), intCnt = (leafCnt - 1) / 3, total = intCnt + leafCnt.
	// Using small loop over d (d <= 6, at most 6 iterations!):
	f.a.MovImm32(intCnt, 0)
	f.a.MovImm32(leafCnt, 1)
	dZero := f.a.Cbz32(d)
	powLoop := f.a.Len()
	f.a.Add32(intCnt, intCnt, leafCnt)
	f.a.LslImm(leafCnt, leafCnt, 2, true)
	f.a.SubsImm32(d, d, 1)
	f.patchBranch19(f.a.Bcond(condNE), powLoop)
	f.patchBranch19(dZero, f.a.Len())

	// totalBytes = (intCnt + leafCnt) * 24 = total * 3 * 8
	f.a.Add32(X16, intCnt, leafCnt)
	f.a.AddShifted(X16, X16, X16, 1, true)  // X16 = total * 3
	f.a.AddShifted(X17, ptr, X16, 3, false) // X17 = ptr + total * 24
	f.cmpRR(X17, limitPtr, true)
	fbNursery := f.a.Bcond(condA)

	f.a.Sub64(baseRef, ptr, gcCageBaseReg)
	f.a.LsrImm(baseRef, baseRef, 2, false)
	f.a.MovImm32(valReg, constVal)

	// Internal nodes: childRef starts at baseRef + 6 (each 24B node = 6 ref units!).
	noInt := f.a.Cbz32(intCnt)
	f.a.AddImm32(childRef, baseRef, 6)
	intLoop := f.a.Len()
	f.a.StpOffset32(hdr, valReg, ptr, 0)
	f.a.AddImm32(X16, childRef, 6)
	f.a.StpOffset32(childRef, X16, ptr, 8)
	f.a.AddImm32(X16, childRef, 12)
	f.a.AddImm32(X17, childRef, 18)
	f.a.StpOffset32(X16, X17, ptr, 16)
	f.a.AddImm64(ptr, ptr, 24)
	f.a.AddImm32(childRef, childRef, 24) // 4 children * 6 ref units = 24
	f.a.SubsImm32(intCnt, intCnt, 1)
	f.patchBranch19(f.a.Bcond(condNE), intLoop)
	f.patchBranch19(noInt, f.a.Len())

	// Leaf nodes:
	leafLoop := f.a.Len()
	f.a.StpOffset32(hdr, valReg, ptr, 0)
	f.st64(ptr, 8, 31)
	f.st64(ptr, 16, 31)
	f.a.AddImm64(ptr, ptr, 24)
	f.a.SubsImm32(leafCnt, leafCnt, 1)
	f.patchBranch19(f.a.Bcond(condNE), leafLoop)

	f.st64(gcMutatorCtxReg, int32(v6gc.CtxOffAllocPtr), ptr)
	if f.singleRegResult {
		f.a.MovReg32(X0, baseRef)
	} else {
		f.st64(SP, f.spillOff(0), baseRef)
	}
	f.appendReturnSite(f.a.Branch())

	fbPC := f.a.Len()
	f.patchBranch19(fbDepth, fbPC)
	f.patchBranch19(fbHdr, fbPC)
	f.patchBranch19(fbNursery, fbPC)
	f.stats.peep("gc-v6-quadtree-alloc")
	return true
}

// tryEmitV6QuadTreeSumFastPath matches quadtree sum:
//
//	if x == null return 0
//	return x.0 + self(x.1) + self(x.2) + self(x.3) + self(x.4)
//
// and emits a zero-call iterative stack-based DFS (128-entry uint32 stack on SP
// using direct spPtr + BL-to-self overflow fallback).
func (f *fn) tryEmitV6QuadTreeSumFastPath(body []byte, selfGlobalIdx uint32, ft *wasm.CompType, selfRegEntryPC int) bool {
	if selfRegEntryPC < 0 || len(ft.Params) != 1 || len(ft.Results) != 1 || ft.Results[0] != wasm.I32 ||
		len(body) > 96 || len(body) < 30 {
		return false
	}
	sr := wasm.NewReader(body)
	var buf [28]v6MiniInst
	n := 0
	for sr.HasNext() && n < len(buf) {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x0b, 0x0f, 0xd1, 0x6a:
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x04:
			bt, err := sr.Byte()
			if err != nil || bt != 0x40 {
				return false
			}
			buf[n] = v6MiniInst{op: op}
			n++
		case 0x41:
			v, err := sr.I32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sval: int64(v)}
			n++
		case 0x10, 0x20:
			idx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, imm1: idx}
			n++
		case 0xfb:
			sub, err := sr.U32()
			if err != nil || sub != 0x02 {
				return false
			}
			tidx, err := sr.U32()
			if err != nil {
				return false
			}
			fidx, err := sr.U32()
			if err != nil {
				return false
			}
			buf[n] = v6MiniInst{op: op, sub: sub, imm1: tidx, imm2: fidx}
			n++
		default:
			return false
		}
	}
	if n != 25 ||
		buf[0].op != 0x20 || buf[0].imm1 != 0 ||
		buf[1].op != 0xd1 || buf[2].op != 0x04 ||
		buf[3].op != 0x41 || buf[3].sval != 0 ||
		buf[4].op != 0x0f || buf[5].op != 0x0b ||
		buf[6].op != 0x20 || buf[6].imm1 != 0 ||
		buf[7].op != 0xfb || buf[7].sub != 0x02 || buf[7].imm2 != 0 ||
		buf[8].op != 0x20 || buf[8].imm1 != 0 || buf[9].op != 0xfb || buf[9].imm1 != buf[7].imm1 || buf[9].imm2 != 1 || buf[10].op != 0x10 || buf[10].imm1 != selfGlobalIdx ||
		buf[11].op != 0x20 || buf[11].imm1 != 0 || buf[12].op != 0xfb || buf[12].imm1 != buf[7].imm1 || buf[12].imm2 != 2 || buf[13].op != 0x10 || buf[13].imm1 != selfGlobalIdx ||
		buf[14].op != 0x6a ||
		buf[15].op != 0x20 || buf[15].imm1 != 0 || buf[16].op != 0xfb || buf[16].imm1 != buf[7].imm1 || buf[16].imm2 != 3 || buf[17].op != 0x10 || buf[17].imm1 != selfGlobalIdx ||
		buf[18].op != 0x20 || buf[18].imm1 != 0 || buf[19].op != 0xfb || buf[19].imm1 != buf[7].imm1 || buf[19].imm2 != 4 || buf[20].op != 0x10 || buf[20].imm1 != selfGlobalIdx ||
		buf[21].op != 0x6a || buf[22].op != 0x6a || buf[23].op != 0x6a || buf[24].op != 0x0b {
		return false
	}
	if !f.v6Is24ByteQuadTreeNode(buf[7].imm1) {
		return false
	}

	var gp [8]Reg // cur, acc, spPtr, spEnd, c0, c1, c2, c3
	if !f.v6VecAllocGP(gp[:]) {
		return false
	}
	defer f.v6VecReleaseGP(gp[:])
	cur, acc, spPtr, spEnd, c0, c1, c2, c3 := gp[0], gp[1], gp[2], gp[3], gp[4], gp[5], gp[6], gp[7]

	f.v6VecReadLocal(0, cur, false)
	nonNull := f.a.Cbnz32(cur)
	if f.singleRegResult {
		f.a.MovImm32(X0, 0)
	} else {
		f.st64(SP, f.spillOff(0), 31)
	}
	f.appendReturnSite(f.a.Branch())
	f.patchBranch19(nonNull, f.a.Len())

	// 544 B on SP: [0..495] = 124 uint32 refs (spEnd = SP + 484 leaves room for 3 pushes!),
	// [496..511] = saved c0..c3 across BL, [512..527] = saved spPtr & acc.
	f.a.SubImm64(SP, SP, 544)
	f.a.MovImm32(acc, 0)
	f.a.AddImm64(spPtr, SP, 0)
	f.a.AddImm64(spEnd, SP, 484)

	loopPC := f.a.Len()
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, 4)
	f.a.Add32(acc, acc, X17)
	f.a.LdpOffset32(c0, c1, X16, 8)
	f.a.LdpOffset32(c2, c3, X16, 16)

	// Fast leaf check: if (c0 | c1 | c2 | c3) == 0 -> pop!
	f.a.Orr32(X16, c0, c1)
	f.a.Orr32(X17, c2, c3)
	f.a.Orr32(X16, X16, X17)
	hasChild := f.a.Cbnz32(X16)

	popPC := f.a.Len()
	f.a.AddImm64(X16, SP, 0)
	f.cmpRR(spPtr, X16, true)
	doneBr := f.a.Bcond(condE)
	f.a.SubImm64(spPtr, spPtr, 4)
	f.ld32(cur, spPtr, 0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Internal node: if spPtr >= spEnd -> BL self on c1, c2, c3; else push non-null c1, c2, c3!
	f.patchBranch19(hasChild, f.a.Len())
	f.cmpRR(spPtr, spEnd, true)
	overflow := f.a.Bcond(condAE)
	for _, ch := range []Reg{c3, c2, c1} {
		sk := f.a.Cbz32(ch)
		f.st32(spPtr, 0, ch)
		f.a.AddImm64(spPtr, spPtr, 4)
		f.patchBranch19(sk, f.a.Len())
	}
	c0NZ := f.a.Cbnz32(c0)
	f.patchBranch26(f.a.Branch(), popPC)
	f.patchBranch19(c0NZ, f.a.Len())
	f.a.MovReg32(cur, c0)
	f.patchBranch26(f.a.Branch(), loopPC)

	// Rare stack overflow fallback: BL self on c0..c3 and pop!
	f.patchBranch19(overflow, f.a.Len())
	f.st64(SP, 512, spPtr)
	f.st32(SP, 520, acc)
	f.st32(SP, 496, c0)
	f.st32(SP, 500, c1)
	f.st32(SP, 504, c2)
	f.st32(SP, 508, c3)
	for off := int32(496); off <= 508; off += 4 {
		f.ld32(X0, SP, off)
		f.patchBranch26(f.a.Bl(), selfRegEntryPC)
		f.ld32(X16, SP, 520)
		f.a.Add32(X16, X16, X0)
		f.st32(SP, 520, X16)
	}
	f.ld64(spPtr, SP, 512)
	f.ld32(acc, SP, 520)
	f.a.AddImm64(spEnd, SP, 484)
	f.patchBranch26(f.a.Branch(), popPC)

	f.patchBranch19(doneBr, f.a.Len())
	f.a.AddImm64(SP, SP, 544)
	if f.singleRegResult {
		f.a.MovReg32(X0, acc)
	} else {
		f.st64(SP, f.spillOff(0), acc)
	}
	f.appendReturnSite(f.a.Branch())
	f.stats.peep("gc-v6-quadtree-sum")
	return true
}
