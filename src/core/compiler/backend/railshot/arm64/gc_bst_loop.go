// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type v6BSTDescentPlan struct {
	curLocal int
	keyLocal int
	keyOff   uint32
	leftOff  uint32
	rightOff uint32
	stopOnEq bool
}

// tryEmitV6BSTDescentPrefix recognizes a BST descent loop (either insert-only or
// search+update+insert) and emits a zero-write, zero-allocation, register-only
// descent prefix that walks `cur` down `left`/`right` until either `cur.key == key`
// (when stopOnEq) or the chosen child is null, then hands off to the scalar loop
// for the exact leaf insert / node update with full GC write barriers.
func (f *fn) tryEmitV6BSTDescentPrefix(r *wasm.Reader) bool {
	if !f.gcDisableLegacyHandleCast || !f.gcStructHelpers || f.moduleEH {
		return false
	}
	plan, ok := f.matchV6BSTDescentLoop(r)
	if !ok {
		return false
	}
	f.emitV6BSTDescentPrefix(plan)
	return true
}

func (f *fn) matchV6BSTDescentLoop(r *wasm.Reader) (v6BSTDescentPlan, bool) {
	var zero v6BSTDescentPlan
	sr := *r
	// Peek first byte: optional `0x02 0x40` (block void) for search+update+insert.
	hasBlock := false
	op, err := sr.Byte()
	if err != nil {
		return zero, false
	}
	if op == 0x02 {
		bt, err := sr.Byte()
		if err != nil || bt != 0x40 {
			return zero, false
		}
		hasBlock = true
		op, err = sr.Byte()
		if err != nil {
			return zero, false
		}
	}
	// Expect `local.get key`
	if op != 0x20 {
		return zero, false
	}
	keyLoc, err := sr.U32()
	if err != nil {
		return zero, false
	}
	// Expect `local.get cur; struct.get T keyField`
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return zero, false
	}
	curLoc, err := sr.U32()
	if err != nil || curLoc == keyLoc {
		return zero, false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return zero, false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return zero, false
	}
	typeIdx, err := sr.U32()
	if err != nil {
		return zero, false
	}
	keyField, err := sr.U32()
	if err != nil {
		return zero, false
	}
	keyOff, keyKind, ok := f.v6StructFieldOffset(typeIdx, keyField)
	if !ok || keyKind != v6types.StorageI32 || keyOff >= 65536 {
		return zero, false
	}

	// Optional `local.tee keyTmp`
	nextOp, err := sr.Byte()
	if err != nil {
		return zero, false
	}
	keyTmp := int(-1)
	if nextOp == 0x22 {
		kt, err := sr.U32()
		if err != nil || kt == keyLoc || kt == curLoc {
			return zero, false
		}
		keyTmp = int(kt)
		nextOp, err = sr.Byte()
		if err != nil {
			return zero, false
		}
	}

	stopOnEq := false
	loopBrDepth := uint32(2) // inside `loop { if (<) { if (null) ... else { br 2 } } }`
	if hasBlock {
		loopBrDepth = 3 // inside `loop { block { if (<) { if (null) ... else { br 3 } } } }`
		// Expect `i32.eq (0x46); if (void) { ... } end`
		if nextOp != 0x46 {
			return zero, false
		}
		stopOnEq = true
		if b, err := sr.Byte(); err != nil || b != 0x04 {
			return zero, false
		}
		if bt, err := sr.Byte(); err != nil || bt != 0x40 {
			return zero, false
		}
		// Skip the `if (key == cur.key)` body cleanly up to its matching `end` (no nested control).
		if !skipSimpleFlatBlock(&sr) {
			return zero, false
		}
		// Now expect `local.get key; (local.get keyTmp | local.get cur; struct.get T keyField); i32.lt_s`
		if b, err := sr.Byte(); err != nil || b != 0x20 {
			return zero, false
		}
		k2, err := sr.U32()
		if err != nil || k2 != keyLoc {
			return zero, false
		}
		if b, err := sr.Byte(); err != nil || b != 0x20 {
			return zero, false
		}
		rhs, err := sr.U32()
		if err != nil {
			return zero, false
		}
		if keyTmp >= 0 && int(rhs) == keyTmp {
			// ok
		} else if rhs == curLoc {
			if b, err := sr.Byte(); err != nil || b != 0xfb {
				return zero, false
			}
			if sub, err := sr.U32(); err != nil || sub != 0x02 {
				return zero, false
			}
			if t2, err := sr.U32(); err != nil || t2 != typeIdx {
				return zero, false
			}
			if f2, err := sr.U32(); err != nil || f2 != keyField {
				return zero, false
			}
		} else {
			return zero, false
		}
		nextOp, err = sr.Byte()
		if err != nil {
			return zero, false
		}
	}

	// Expect `i32.lt_s (0x48); if (void)`
	if nextOp != 0x48 {
		return zero, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x04 {
		return zero, false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return zero, false
	}

	// Parse `then` branch: child descent for leftField, ending at `else (0x05)`.
	leftField, ok := matchBSTChildBranch(&sr, curLoc, typeIdx, loopBrDepth)
	if !ok {
		return zero, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x05 { // else
		return zero, false
	}
	// Parse `else` branch: child descent for rightField, ending at `end` (of outer if) + `end` (of block if hasBlock) + `end` (of loop).
	rightField, ok := matchBSTChildBranch(&sr, curLoc, typeIdx, loopBrDepth)
	if !ok {
		return zero, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b { // end outer if
		return zero, false
	}
	if hasBlock {
		if b, err := sr.Byte(); err != nil || b != 0x0b { // end block
			return zero, false
		}
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b { // end loop
		return zero, false
	}

	leftOff, leftKind, okL := f.v6StructFieldOffset(typeIdx, leftField)
	rightOff, rightKind, okR := f.v6StructFieldOffset(typeIdx, rightField)
	if !okL || !okR || leftKind != v6types.StorageGCWord || rightKind != v6types.StorageGCWord || leftOff >= 65536 || rightOff >= 65536 {
		return zero, false
	}
	if int(curLoc) >= f.nLocals || int(keyLoc) >= f.nLocals || f.localType[keyLoc] != mtI32 {
		return zero, false
	}
	return v6BSTDescentPlan{
		curLocal: int(curLoc),
		keyLocal: int(keyLoc),
		keyOff:   keyOff,
		leftOff:  leftOff,
		rightOff: rightOff,
		stopOnEq: stopOnEq,
	}, true
}

// matchBSTChildBranch matches:
//
//	local.get cur; struct.get T childField; [local.tee tmp]; ref.is_null; if (void) { <flat leaf body> } else { (local.get tmp | local.get cur; struct.get T childField); local.set cur; br loopDepth } end
func matchBSTChildBranch(sr *wasm.Reader, curLoc, typeIdx, loopBrDepth uint32) (uint32, bool) {
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return 0, false
	}
	if l, err := sr.U32(); err != nil || l != curLoc {
		return 0, false
	}
	if b, err := sr.Byte(); err != nil || b != 0xfb {
		return 0, false
	}
	if sub, err := sr.U32(); err != nil || sub != 0x02 {
		return 0, false
	}
	if t, err := sr.U32(); err != nil || t != typeIdx {
		return 0, false
	}
	childField, err := sr.U32()
	if err != nil {
		return 0, false
	}
	op, err := sr.Byte()
	if err != nil {
		return 0, false
	}
	tmpLoc := int(-1)
	if op == 0x22 { // local.tee tmp
		tl, err := sr.U32()
		if err != nil {
			return 0, false
		}
		tmpLoc = int(tl)
		op, err = sr.Byte()
		if err != nil {
			return 0, false
		}
	}
	if op != 0xd1 { // ref.is_null
		return 0, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x04 {
		return 0, false
	}
	if bt, err := sr.Byte(); err != nil || bt != 0x40 {
		return 0, false
	}
	// Skip flat `then` body up to `else (0x05)`.
	if !skipSimpleFlatUntilElse(sr) {
		return 0, false
	}
	// Match `else`: (local.get tmp | local.get cur; struct.get T childField); local.set cur; br loopBrDepth; end
	if b, err := sr.Byte(); err != nil || b != 0x20 {
		return 0, false
	}
	g, err := sr.U32()
	if err != nil {
		return 0, false
	}
	if tmpLoc >= 0 && int(g) == tmpLoc {
		// ok
	} else if g == curLoc {
		if b, err := sr.Byte(); err != nil || b != 0xfb {
			return 0, false
		}
		if sub, err := sr.U32(); err != nil || sub != 0x02 {
			return 0, false
		}
		if t, err := sr.U32(); err != nil || t != typeIdx {
			return 0, false
		}
		if cf, err := sr.U32(); err != nil || cf != childField {
			return 0, false
		}
	} else {
		return 0, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x21 {
		return 0, false
	}
	if s, err := sr.U32(); err != nil || s != curLoc {
		return 0, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0c {
		return 0, false
	}
	if lbl, err := sr.U32(); err != nil || lbl != loopBrDepth {
		return 0, false
	}
	if b, err := sr.Byte(); err != nil || b != 0x0b {
		return 0, false
	}
	return childField, true
}

func skipSimpleFlatBlock(sr *wasm.Reader) bool {
	return skipSimpleFlatUntil(sr, 0x0b)
}

func skipSimpleFlatUntilElse(sr *wasm.Reader) bool {
	return skipSimpleFlatUntil(sr, 0x05)
}

func skipSimpleFlatUntil(sr *wasm.Reader, stopOp byte) bool {
	for steps := 0; steps < 64 && sr.HasNext(); steps++ {
		op, err := sr.Byte()
		if err != nil {
			return false
		}
		if op == stopOp {
			return true
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x05, 0x0b, 0x0e, 0x10, 0x11, 0x14, 0x1f:
			return false
		case 0x0c, 0x0d, 0x20, 0x21, 0x22:
			if _, err := sr.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := sr.I32(); err != nil {
				return false
			}
		case 0x42, 0xd0:
			if _, err := sr.I64(); err != nil {
				return false
			}
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0xd1, 0x45, 0x46:
			// 0-immediate
		case 0xfb:
			sub, err := sr.U32()
			if err != nil {
				return false
			}
			switch sub {
			case 0x00, 0x01: // struct.new, struct.new_default
				if _, err := sr.U32(); err != nil {
					return false
				}
			case 0x02, 0x03, 0x04, 0x05: // struct.get*, struct.set
				if _, err := sr.U32(); err != nil {
					return false
				}
				if _, err := sr.U32(); err != nil {
					return false
				}
			default:
				return false
			}
		default:
			return false
		}
	}
	return false
}

// emitV6BSTDescentPrefix emits a branchless (LDP + CSEL) BST descent loop,
// eliminating 50/50 random branch mispredictions on every level of the tree!
func (f *fn) emitV6BSTDescentPrefix(p v6BSTDescentPlan) {
	cur, _, curPinned := f.pinReg(p.curLocal)
	key, _, keyPinned := f.pinReg(p.keyLocal)
	if !curPinned || !keyPinned {
		return
	}
	f.recoverLocal(p.curLocal)
	f.recoverLocal(p.keyLocal)

	// Try to allocate 1 temp GP reg for branchless LDP + CSEL when left & right are adjacent
	// and leftOff fits in ARM64 32-bit LDP signed 7-bit scaled offset (<= 252).
	var gp [1]Reg
	branchless := p.rightOff == p.leftOff+4 && p.leftOff <= 252 && f.v6VecAllocGP(gp[:])
	if branchless {
		defer f.v6VecReleaseGP(gp[:])
	}

	skipNull := f.a.Cbz32(cur)
	loopPC := f.a.Len()
	// base = CAGE_BASE + (cur << 2)
	f.a.AddShifted(X16, gcCageBaseReg, cur, 2, false)
	f.ld32(X17, X16, int32(p.keyOff))
	f.cmpRR(key, X17, false)
	doneEq := -1
	if p.stopOnEq {
		doneEq = f.a.Bcond(condE)
	}
	if branchless {
		// Load BOTH left and right children in ONE instruction, then CSEL with zero branches!
		f.a.LdpOffset32(gp[0], X17, X16, int32(p.leftOff))
		f.a.Csel32(X17, gp[0], X17, condL)
	} else {
		goLeft := f.a.Bcond(condL)
		f.ld32(X17, X16, int32(p.rightOff))
		checkNext := f.a.Branch()
		f.patchBranch19(goLeft, f.a.Len())
		f.ld32(X17, X16, int32(p.leftOff))
		f.patchBranch26(checkNext, f.a.Len())
	}

	doneLeaf := f.a.Cbz32(X17)
	f.a.MovReg32(cur, X17)
	f.patchBranch26(f.a.Branch(), loopPC)

	donePC := f.a.Len()
	f.patchBranch19(skipNull, donePC)
	if doneEq >= 0 {
		f.patchBranch19(doneEq, donePC)
	}
	f.patchBranch19(doneLeaf, donePC)

	f.markLocalDirty(p.curLocal)
	f.setFactsForLocal(p.curLocal, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("gc-v6-bst-descent")
}
