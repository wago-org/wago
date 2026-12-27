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

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// tryTeeCompareBrIf recognizes `compare; local.tee $x; br_if L`. The normal
// lowering materializes the compare with CSET, then br_if compares that boolean
// against zero. AArch64 can retain NZCV across the CSET: emit CMP; CSET $x;
// B.cond directly. This is deliberately one-deep and only covers a pinned i32
// local, so the existing local and branch paths remain the fallback oracle.
func (f *fn) tryTeeCompareBrIf(r *wasm.Reader, x int) (bool, error) {
	// This peephole consumes br_if itself. A live regional cache needs the
	// ordinary branch path to canonicalize its locals at that edge.
	if f.intervalControl && f.intervalActive != 0 {
		return false, nil
	}
	if !f.opt(optSTFlags) || f.unreachable || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	if _, isFloat, ok := f.pinReg(x); !ok || isFloat {
		return false, nil
	}
	top := f.s.back()
	if !isFusableCompare(top) {
		return false, nil
	}
	op, ok := r.Peek()
	if !ok || op != 0x0d { // br_if
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return false, err
	}
	idx, err := r.U32()
	if err != nil {
		return false, err
	}
	f.invalidateLocalWriteFacts(x)
	if err := f.brIfFusedSet(top, idx, x); err != nil {
		return false, err
	}
	f.stats.addLocalSetDeferred()
	f.stats.peep("cmp-tee-branch-fuse")
	return true, nil
}

// emitFC dispatches the 0xFC-prefixed opcodes: saturating truncation and bulk
// memory ops.
func (f *fn) emitFC(r *wasm.Reader) error {
	sub, err := r.U32()
	if err != nil {
		return err
	}
	switch sub {
	case 0:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, false, true)
	case 1:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, false, false)
	case 2:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, false, true)
	case 3:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, false, false)
	case 4:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, true, true)
	case 5:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(false, true, false)
	case 6:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, true, true)
	case 7:
		if buildfeatures.NonTrappingFloatToIntConversion == 0 {
			return fmt.Errorf("saturating float-to-int conversion is disabled in this build")
		}
		f.truncSat(true, true, false)
	case 8: // memory.init
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryInit(r)
	case 9: // data.drop
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.dataDrop(r)
	case 10: // memory.copy
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryCopy(r)
	case 11: // memory.fill
		if buildfeatures.BulkMemoryOperations == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.memoryFill(r)
	case 12: // table.init
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableInit(r)
	case 13: // elem.drop
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.elemDrop(r)
	case 14: // table.copy
		if buildfeatures.BulkMemoryOperations == 0 || buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableCopy(r)
	case 15: // table.grow
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableGrow(r)
	case 16: // table.size
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableSize(r)
	case 17: // table.fill
		if buildfeatures.ReferenceTypes == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		return f.tableFill(r)
	case 19, 20, 21, 22:
		if buildfeatures.WideArithmetic == 0 {
			return fmt.Errorf("0xFC opcode %d is disabled in this build", sub)
		}
		f.wideArithmetic(sub)
	default:
		return fmt.Errorf("arm64: unsupported 0xFC opcode %d", sub)
	}
	return nil
}

// emitSelect lowers `select`: result = cond != 0 ? a : b, where the operand
// stack holds a, then b, then cond on top. Lowered to compare + CSEL (if cond == 0,
// move b into a). Materialized eagerly (select is a sink for its operands).
func (f *fn) emitSelect() {
	// Preserve WebAssembly left-to-right trap evaluation order (a, then b, then cond).
	if condRoot := f.s.back(); condRoot != f.s.head {
		if bRoot := f.s.prev(f.s.baseOfValentBlock(condRoot)); bRoot != f.s.head {
			if aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot)); aRoot != f.s.head {
				aTraps := f.treeMayTrap(aRoot)
				bTraps := f.treeMayTrap(bRoot)
				cTraps := f.treeMayTrap(condRoot)
				if aTraps && (bTraps || cTraps) {
					f.materializeByType(aRoot)
				}
				if bTraps && cTraps {
					f.materializeByType(bRoot)
				}
			}
		}
	}
	// Flags-select: when the condition is a deferred relational/eqz compare and both
	// branches are integers, emit the compare's CMP and a CSEL on its flags directly
	// — skipping the Cset + TEST that materializing the boolean costs. The compare is
	// condensed last (right before the CSEL), so its NZCV flags are live.
	if top := f.s.back(); isFusableCondition(top) && !top.st.typ.isFloat() && f.trySelectOnFlags(top) {
		return
	}
	zeroRegArm := false
	if f.opt(optSelectSourceRead) {
		condRoot := f.s.back()
		bRoot := f.s.prev(f.s.baseOfValentBlock(condRoot))
		if bRoot != f.s.head {
			aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot))
			zeroRegArm = aRoot != f.s.head && bRoot.elemKind() == ekValue && bRoot.st.kind == stConst && bRoot.st.cval == 0 &&
				aRoot.elemKind() == ekValue && (aRoot.st.kind == stLocalReg || aRoot.st.kind == stGlobReg)
		}
	}
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	cond := f.popValue()
	condReg := f.materialize(cond) // condition is i32
	f.pinned = f.pinned.add(condReg)
	b := f.popValue()
	a := f.popValue()
	gcRoot := (a.elemKind() == ekValue && a.st.hasGCRoot()) || (b.elemKind() == ekValue && b.st.hasGCRoot())

	// V registers have no CSEL fold worth branching around here, so for the
	// value-copy cases we branch: skip the copy when cond != 0 (keep a). Scalar
	// floats use scalar FMOV; v128 uses a full-vector copy. Integer operands use CSEL.
	aV128 := a.elemKind() == ekValue && a.st.typ.isV128()
	bV128 := b.elemKind() == ekValue && b.st.typ.isV128()
	if aV128 || bV128 {
		aX := f.materializeV128(a)
		f.fpinned = f.fpinned.add(aX)
		bX := f.materializeV128(b)
		f.spillFloor = oldFloor
		f.pinned = f.pinned.remove(condReg)
		skip := f.a.Cbnz32(condReg) // cond != 0 → keep a (CBNZ fuses test+branch)
		f.a.NeonMov16b(aX, bX)      // cond == 0 → a = b (all 128 bits)
		f.patchBranch19(skip, f.a.Len())
		f.fpinned = f.fpinned.remove(aX)
		f.releaseF(bX)
		f.release(condReg)
		f.pushVReg(aX)
		return
	}

	aFloat := a.elemKind() == ekValue && a.st.typ.isFloat()
	bFloat := b.elemKind() == ekValue && b.st.typ.isFloat()
	if aFloat || bFloat {
		typ := a.st.typ
		if !typ.isFloat() {
			typ = b.st.typ
		}
		f64 := typ == mtF64
		aX, aOwned := f.operandRegF(a)
		f.fpinned = f.fpinned.add(aX)
		bX, bOwned := f.operandRegF(b)
		f.spillFloor = oldFloor
		f.fpinned = f.fpinned.add(bX)
		f.pinned = f.pinned.remove(condReg)
		dest := aX
		if !aOwned {
			if bOwned {
				dest = bX
			} else {
				dest = f.allocFReg(0)
			}
		}
		f.stats.peep("select-fcsel")
		f.a.CmpImm32(condReg, 0)
		f.a.Fcsel(dest, bX, aX, condE, f64) // cond == 0 → dest = b (branchless)
		f.fpinned = f.fpinned.remove(aX)
		f.fpinned = f.fpinned.remove(bX)
		if aOwned && aX != dest {
			f.releaseF(aX)
		}
		if bOwned && bX != dest {
			f.releaseF(bX)
		}
		f.release(condReg)
		f.pushFReg(dest, typ)
		return
	}

	w := (a.elemKind() == ekValue && a.st.typ.is64()) || (b.elemKind() == ekValue && b.st.typ.is64())
	bReg, ownB := ZR, false
	if !zeroRegArm {
		bReg, ownB = f.materialize(b), true
	}
	f.pinned = f.pinned.add(bReg)
	aReg := f.materialize(a)
	f.spillFloor = oldFloor
	f.stats.peep("select-cmov")
	if zeroRegArm {
		f.stats.peep("select-source-read")
	}
	f.a.CmpImm32(condReg, 0)             // test cond (sets NZCV; plain ADD/SUB do not)
	f.a.Csel(aReg, bReg, aReg, condE, w) // cond == 0 → a = b (both sources explicit)
	f.pinned = f.pinned.remove(condReg)
	f.pinned = f.pinned.remove(bReg)
	f.release(condReg)
	if ownB {
		f.release(bReg)
	}
	f.pushReg(aReg, mtI32OrWide(w)).st.setGCRoot(gcRoot)
}

func mtI32OrWide(wide bool) machineType {
	if wide {
		return mtI64
	}
	return mtI32
}

// trySelectOnFlags lowers `select` on the flags of a fusable compare condition
// (cond, the top operand). It materializes the nonzero integer branches into
// owned registers, emits the compare's CMP (which sets NZCV last), and CSELs — no
// Cset/TEST. Returns false (leaving the operand stack untouched) when the branches
// are not both integer (floats/v128 have no CSEL here) or the block shape is
// unexpected, so the caller falls back to the materialized-boolean path.
func (f *fn) trySelectOnFlags(cond *elem) bool {
	bRoot := f.s.prev(f.s.baseOfValentBlock(cond))
	if bRoot == f.s.head {
		return false
	}
	aRoot := f.s.prev(f.s.baseOfValentBlock(bRoot))
	if aRoot == f.s.head {
		return false
	}
	at, bt := rootMachineType(aRoot), rootMachineType(bRoot)
	if at.isV128() || bt.isV128() {
		return false
	}
	if at.isFloat() || bt.isFloat() {
		return f.emitFloatSelectOnFlags(aRoot, bRoot, cond, at, bt)
	}
	w := at.is64() || bt.is64()
	gcRoot := (aRoot.elemKind() == ekValue && aRoot.st.hasGCRoot()) || (bRoot.elemKind() == ekValue && bRoot.st.hasGCRoot())
	if !gcRoot && (f.trySelectConstBitOnFlags(aRoot, bRoot, cond, w) || f.trySelectUnaryLocalOnFlags(aRoot, bRoot, cond, w)) {
		return true
	}

	// Borrow pinned local/global/ZR sources directly when optSelectSourceRead is
	// enabled, avoiding redundant MOV copies before CSEL. Pin both sources across
	// condensing the compare condition.
	savedPinned := f.pinned
	aReg, ownA := f.selectSinkRead(aRoot)
	if aReg != ZR {
		f.pinned = f.pinned.add(aReg)
	}
	bReg, ownB := f.selectSinkRead(bRoot)
	if bReg != ZR {
		f.pinned = f.pinned.add(bReg)
	}
	cc := f.condenseToFlags(cond) // emits the CMP (last flag-affecting insn), consumes cond
	dest := regNone
	if ownA && aReg != ZR {
		dest = aReg
	} else if ownB && bReg != ZR {
		dest = bReg
	} else {
		dest = f.allocReg(0)
	}
	f.stats.peep("select-flags")
	f.a.Csel(dest, bReg, aReg, invertCond(cc), w) // cond false → dest = b (both sources explicit)
	if !ownA || !ownB {
		f.stats.peep("select-source-read")
	}
	f.pinned = savedPinned
	if ownA && aReg != ZR && aReg != dest {
		f.release(aReg)
	}
	if ownB && bReg != ZR && bReg != dest && (!ownA || bReg != aReg) {
		f.release(bReg)
	}
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushReg(dest, mtI32OrWide(w)).st.setGCRoot(gcRoot)
	return true
}

type floatSelectOperandKey struct {
	valid bool
	kind  storageKind
	typ   machineType
	aux   uint32
	cval  int64
}

func makeFloatSelectOperandKey(e *elem) floatSelectOperandKey {
	if e == nil || e.elemKind() != ekValue {
		return floatSelectOperandKey{}
	}
	switch e.st.kind {
	case stLocalRef, stLocalReg:
		return floatSelectOperandKey{valid: true, kind: stLocalRef, typ: e.st.typ, aux: e.st.aux}
	case stConst:
		return floatSelectOperandKey{valid: true, kind: stConst, typ: e.st.typ, cval: e.st.cval}
	default:
		return floatSelectOperandKey{}
	}
}

func (f *fn) emitFloatSelectOnFlags(aRoot, bRoot, cond *elem, at, bt machineType) bool {
	typ := at
	if !typ.isFloat() {
		typ = bt
	}
	f64 := typ == mtF64
	aKey := makeFloatSelectOperandKey(aRoot)
	bKey := makeFloatSelectOperandKey(bRoot)
	aX, aOwned := f.operandRegF(aRoot)
	f.fpinned = f.fpinned.add(aX)
	bX, bOwned := f.operandRegF(bRoot)
	f.fpinned = f.fpinned.add(bX)

	// Deduplicate float compare operands that match aRoot or bRoot (e.g.
	// select(a, b, f32.gt(a, b)) or select(const, a, f32.gt(a, const))),
	// avoiding duplicate stack or literal-pool loads.
	var cc Cond
	invert := false
	cmpNode := cond
	if f.opt(optSTFlags) {
		for cmpNode.deferredOp() == opEqz && isFusableCompare(f.s.arg0(cmpNode)) {
			inner := f.s.arg0(cmpNode)
			f.erase(cmpNode)
			f.stats.peep("eqz-fold")
			cmpNode = inner
			invert = !invert
		}
	}
	if isFloatCompare(cmpNode.deferredOp()) {
		cc = f.emitFloatCompareFlagsWithKnown(cmpNode, aKey, aX, bKey, bX)
		f.erase(cmpNode)
		f.stats.peep("float-branch-fuse")
		if invert {
			cc = invertCond(cc)
		}
	} else {
		cc = f.condenseToFlags(cmpNode)
		if invert {
			cc = invertCond(cc)
		}
	}

	dest := aX
	if !aOwned {
		if bOwned {
			dest = bX
		} else {
			dest = f.allocFReg(0)
		}
	}
	f.stats.peep("select-flags-fcsel")
	f.a.Fcsel(dest, aX, bX, cc, f64) // cond true -> a, cond false -> b (branchless)
	f.fpinned = f.fpinned.remove(aX)
	f.fpinned = f.fpinned.remove(bX)
	if aOwned && aX != dest {
		f.releaseF(aX)
	}
	if bOwned && bX != dest {
		f.releaseF(bX)
	}
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushFReg(dest, typ)
	return true
}

func (f *fn) trySelectConstBitOnFlags(aRoot, bRoot, cond *elem, w bool) bool {
	if aRoot.elemKind() != ekValue || bRoot.elemKind() != ekValue ||
		aRoot.st.kind != stConst || bRoot.st.kind != stConst {
		return false
	}
	av, bv := aRoot.st.cval, bRoot.st.cval
	if !w {
		av, bv = int64(int32(av)), int64(int32(bv))
	}
	if !((av == 1 && bv == 0) || (av == 0 && bv == 1) || (av == -1 && bv == 0) || (av == 0 && bv == -1)) {
		return false
	}
	cc := f.condenseToFlags(cond)
	dest := f.allocReg(0)
	switch {
	case av == 1 && bv == 0:
		f.a.Csinc(dest, ZR, ZR, invertCond(cc), w)
	case av == 0 && bv == 1:
		f.a.Csinc(dest, ZR, ZR, cc, w)
	case av == -1 && bv == 0:
		f.a.Csinv(dest, ZR, ZR, invertCond(cc), w)
	case av == 0 && bv == -1:
		f.a.Csinv(dest, ZR, ZR, cc, w)
	}
	f.stats.peep("select-flags-csinc-csinv")
	f.erase(bRoot)
	f.erase(aRoot)
	f.pushReg(dest, mtI32OrWide(w))
	return true
}

func (f *fn) trySelectUnaryLocalOnFlags(aRoot, bRoot, cond *elem, w bool) bool {
	locElem, negMode, incMode, ok := f.matchSelectUnaryLocal(aRoot, bRoot, w)
	if !ok {
		return false
	}
	srcReg := f.materialize(locElem)
	f.pinned = f.pinned.add(srcReg)
	cc := f.condenseToFlags(cond)
	f.pinned = f.pinned.remove(srcReg)
	switch {
	case negMode == 1: // cond ? x : -x
		f.a.Csneg(srcReg, srcReg, srcReg, cc, w)
	case negMode == -1: // cond ? -x : x
		f.a.Csneg(srcReg, srcReg, srcReg, invertCond(cc), w)
	case incMode == 1: // cond ? x : x+1
		f.a.Csinc(srcReg, srcReg, srcReg, cc, w)
	case incMode == -1: // cond ? x+1 : x
		f.a.Csinc(srcReg, srcReg, srcReg, invertCond(cc), w)
	}
	f.stats.peep("select-flags-csneg-csinc")
	if bRoot.isDeferred() {
		f.consumeBlockBelow(bRoot)
	}
	f.erase(bRoot)
	if aRoot.isDeferred() {
		f.consumeBlockBelow(aRoot)
	}
	f.erase(aRoot)
	f.pushReg(srcReg, mtI32OrWide(w))
	return true
}

func sameLocalValue(a, b *elem) bool {
	if a == nil || b == nil || a.elemKind() != ekValue || b.elemKind() != ekValue {
		return false
	}
	ak, bk := a.st.kind, b.st.kind
	if (ak != stLocalReg && ak != stLocalRef) || (bk != stLocalReg && bk != stLocalRef) {
		return false
	}
	return a.st.aux == b.st.aux && a.st.typ == b.st.typ
}

// matchSelectUnaryLocal recognizes select(x, 0-x, cond), select(0-x, x, cond),
// select(x, x+1, cond), and select(x+1, x, cond) for a local x so trySelectOnFlags
// can emit a single CSNEG or CSINC without materializing the derived arm.
func (f *fn) matchSelectUnaryLocal(aRoot, bRoot *elem, w bool) (loc *elem, negMode, incMode int, ok bool) {
	wantType := mtI32OrWide(w)
	checkNeg := func(plain, derived *elem) bool {
		if !derived.isDeferred() || derived.deferredOp() != opSub || derived.st.typ != wantType {
			return false
		}
		lhs, rhs := f.s.arg0(derived), f.s.arg1(derived)
		return lhs != nil && lhs.elemKind() == ekValue && lhs.st.kind == stConst && lhs.st.cval == 0 && sameLocalValue(plain, rhs)
	}
	checkInc := func(plain, derived *elem) bool {
		if !derived.isDeferred() || derived.deferredOp() != opAdd || derived.st.typ != wantType {
			return false
		}
		lhs, rhs := f.s.arg0(derived), f.s.arg1(derived)
		if lhs != nil && lhs.elemKind() == ekValue && lhs.st.kind == stConst && lhs.st.cval == 1 && sameLocalValue(plain, rhs) {
			return true
		}
		return rhs != nil && rhs.elemKind() == ekValue && rhs.st.kind == stConst && rhs.st.cval == 1 && sameLocalValue(plain, lhs)
	}
	switch {
	case checkNeg(aRoot, bRoot):
		return aRoot, 1, 0, true
	case checkNeg(bRoot, aRoot):
		return bRoot, -1, 0, true
	case checkInc(aRoot, bRoot):
		return aRoot, 0, 1, true
	case checkInc(bRoot, aRoot):
		return bRoot, 0, -1, true
	default:
		return nil, 0, 0, false
	}
}
