// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"math/bits"
	"os"
	"runtime"
)

// valueFacts is bounded semantic provenance carried directly by a Valent node.
// It shares one metadata byte with GC/EH root state, so facts neither allocate
// nor enlarge the operand-stack arena. Facts describe the value, not its current
// register or slot, and therefore survive materialization and spills.
type valueFacts uint8

const (
	factUpper32Zero valueFacts = 1 << iota
	factBoolean
	storageGCRoot
	storageEHRoot
	storageLogicalRoot
	factBytesBelow16 // Every unsigned byte of a v128 value is in [0, 15].
	storageCapturedBounds
	factGCStoredRef
	valueFactMask = factUpper32Zero | factBoolean | factBytesBelow16 | factGCStoredRef
)

func (facts valueFacts) has(want valueFacts) bool { return facts&want == want }

func (st *storage) valueFacts() valueFacts { return valueFacts(st.meta) & valueFactMask }

func (st *storage) setValueFacts(facts valueFacts) {
	st.meta = st.meta&^uint8(valueFactMask) | uint8(facts&valueFactMask)
}

func (st *storage) hasGCRoot() bool { return valueFacts(st.meta).has(storageGCRoot) }

func (st *storage) setGCRoot(root bool) {
	if root {
		st.meta |= uint8(storageGCRoot)
	} else {
		st.meta &^= uint8(storageGCRoot)
	}
}

func (st *storage) hasEHRoot() bool { return valueFacts(st.meta).has(storageEHRoot) }

func (st *storage) setEHRoot(root bool) {
	if root {
		st.meta |= uint8(storageEHRoot)
	} else {
		st.meta &^= uint8(storageEHRoot)
	}
}

func (st *storage) hasLogicalRoot() bool { return valueFacts(st.meta).has(storageLogicalRoot) }

func (st *storage) setLogicalRoot(root bool) {
	if root {
		st.meta |= uint8(storageLogicalRoot)
	} else {
		st.meta &^= uint8(storageLogicalRoot)
	}
}

func deferredResultFacts(op wOp, typ machineType) valueFacts {
	if isCompare(op) || isFloatCompare(op) || op == opEqz {
		return factUpper32Zero | factBoolean
	}
	if op == opWrap || op == opZExt32 {
		return factUpper32Zero
	}
	if typ != mtI32 {
		return 0
	}
	switch op {
	case opAdd, opSub, opAnd, opOr, opXor,
		opShl, opShrU, opShrS, opRotl, opRotr,
		opMul, opDivU, opDivS, opRemU, opRemS,
		opClz, opCtz, opPopcnt:
		return factUpper32Zero
	case opSExt8, opSExt16:
		if buildfeatures.SignExtensionOps != 0 {
			return factUpper32Zero
		}
	}
	return 0
}

// Bitwise bounds are per byte. AND inherits either operand's high-zero bits;
// OR and XOR need both operands bounded. Other operations discard this fact.
func vectorBinaryFacts(op simdBinaryOp, a, b valueFacts) valueFacts {
	switch op {
	case opVPand:
		return (a | b) & factBytesBelow16
	case opVPor, opVPxor:
		return (a & b) & factBytesBelow16
	}
	return 0
}

// Compare→branch fusion: when a relational compare (or eqz) feeds directly into
// br_if or if, emit the compare's CMP/TEST and branch on its flags, skipping the
// SETcc + materialize + TEST that a standalone boolean would need. This is the
// single most impactful peephole for loops (the loop-condition test each
// iteration). Ported from WARP's flag-forwarding / backend/railshot/amd64's fused cmp.

// invertCond returns the condition that holds exactly when c does not. x86
// condition codes are paired by their low bit.
func invertCond(c Cond) Cond { return c ^ 1 }

// isFusableCompare reports whether e is a deferred relational/eqz node whose flag
// result can be branched on directly.
func isFusableCompare(e *elem) bool {
	return e != nil && e.isDeferred() && (isCompare(e.deferredOp()) || isFloatCompare(e.deferredOp()) || e.deferredOp() == opEqz)
}

var zeroCompareEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_NO_ZERO_COMPARE") != "1"

// XOR and modular subtraction are zero exactly when their inputs are equal.
// This applies only when the result is consumed as a truth value.
func isFusableBranchPredicate(e *elem) bool {
	return isFusableCompare(e) || zeroCompareEnabled && e != nil && e.isDeferred() && (e.deferredOp() == opXor || e.deferredOp() == opSub)
}

// Small i32 mask conditions can use a short byte TEST for select's zero flag.
func (s *stack) isMaskedI32Condition(node *elem) bool {
	if !swarMaskTestEnabled || node == nil || !node.isDeferred() || node.deferredOp() != opAnd ||
		node.valueType() != mtI32 || node.child1ID() == 0 || !s.child1(node).isValue() || s.child1(node).st.kind != stConst {
		return false
	}
	mask := uint32(s.child1(node).st.cval)
	return mask != 0 && mask <= 0xff
}

// tryMaskedPredicateToFlags lowers a nonzero i32 mask condition or an eqz
// around either integer width's mask. TEST avoids a temporary AND result.
// The helper consumes the operands but leaves the outer node for its consumer.
func (f *zT1Body) tryMaskedPredicateToFlags(node *elem) (Cond, bool) {
	if !swarMaskTestEnabled || node == nil {
		return 0, false
	}
	nonzero := f.s.isMaskedI32Condition(node)
	if !nonzero && node.deferredOp() != opEqz {
		return 0, false
	}
	inner := node
	if !nonzero {
		inner = f.s.child0(node)
	}
	if inner == nil || !inner.isDeferred() || inner.deferredOp() != opAnd ||
		inner.child1ID() == 0 || !f.s.child1(inner).isValue() || f.s.child1(inner).st.kind != stConst ||
		f.s.child1(inner).st.cval == 0 {
		return 0, false
	}

	left := f.s.child0(inner)
	var x Reg
	owned := false
	switch {
	case left.isValue() && (left.st.kind == stLocalReg || left.st.kind == stGlobReg):
		x = left.st.reg
	case left.isValue() && left.st.kind == stReg:
		x, owned = left.st.reg, true
	default:
		x, owned = f.materialize(left), true
	}
	f.pinned = f.pinned.add(x)
	w := inner.valueType().is64()
	c := f.s.child1(inner).st.cval
	mask := uint64(c)
	if !w {
		mask = uint64(uint32(c))
	}
	cc := condE
	if singleBitMaskTestEnabled && f.policy.CompactNative && mask&(mask-1) == 0 {
		f.a.BtImm(x, uint8(bits.TrailingZeros64(mask)), w)
		cc = condAE // BT copies the selected bit to CF; AE means CF=0.
		f.stats.peep("single-bit-mask-test")
	} else if nonzero {
		// Admission proves every significant mask bit is in this byte. The
		// consumer needs only ZF; byte TEST's sign flag is deliberately unused.
		f.a.TestImm8(x, byte(mask))
		f.stats.peep("select-mask-byte-test")
	} else if !w || fitsImm32(c) {
		f.a.TestImm(x, uint32(c), w)
	} else {
		t := f.allocReg(maskOf(x))
		f.loadConst(t, f.s.child1(inner).st)
		f.a.TestReg(x, t, true)
		f.release(t)
	}
	f.pinned = f.pinned.remove(x)
	if owned {
		f.release(x)
	}
	f.stats.peep("swar-mask-test")
	f.consumeBlockBelow(node)
	if nonzero {
		cc = invertCond(cc)
	}
	return cc, true
}

// flushBelow materializes every operand strictly below node's valent block into
// its canonical frame slots (v128 values use two adjacent slots), leaving node's
// block on top untouched. Returns the number of flushed operands. Used before emitting a
// fused compare so the subsequent branch's moveSlots reads canonical slots and no
// flag-clobbering flush happens between the CMP and the Jcc.
func (f *zT1Body) flushBelow(node *elem) int {
	f.stats.addFlushBelow()
	f.invalidateGlobalsCache() // a following call would clobber the cached cell-ptr register
	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	base := f.s.baseOfValentBlock(node)
	below := f.tmpBelow[:0]
	belowSlots := 0
	for cur := f.s.prev(base); cur != f.s.head; cur = f.s.prev(f.s.baseOfValentBlock(cur)) {
		below = append(below, cur)
		belowSlots += rootMachineType(cur).stackSlots()
	}
	f.tmpBelow = below
	f.tmpBelowWritten = max(f.tmpBelowWritten, len(below))
	for i, j := 0, len(below)-1; i < j; i, j = i+1, j-1 {
		below[i], below[j] = below[j], below[i]
	}
	if regallocCheckEnabled {
		f.checkBeginFlush(below)
		defer f.checkEndFlush()
	}
	// Canonical stores must not overwrite any live prefix, condition or argument
	// source. New allocator spills during materialization need the same floor.
	oldFloor := f.spillFloor
	f.spillFloor = max(oldFloor, belowSlots)
	f.stageFlushSpills(belowSlots, below)

	slot := 0
	for _, root := range below {
		typ := rootMachineType(root)
		if root.isValue() && root.st.kind == stSlot && root.st.slotIndex() == slot && root.st.typ == typ {
			slot += typ.stackSlots()
			continue
		}
		if typ == mtV128 {
			x := f.materializeV128(root)
			f.mov128StoreDisp(RSP, f.spillOff(slot), x)
			f.releaseF(x)
			root.setElemKind(ekValue)
			f.replaceStorage(root, storage{kind: stSlot, typ: mtV128, aux: uint32(slot)})
			slot += 2
			continue
		}
		if root.isValue() && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
			if root.st.typ.isFloat() {
				f.a.FStoreDisp(RSP, f.spillOff(slot), root.st.reg, true)
			} else {
				f.a.Store64(RSP, f.spillOff(slot), root.st.reg)
			}
			f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
			slot++
			continue
		}
		if root.isValue() && typ.isFloat() {
			x := f.materializeF(root)
			f.a.FStoreDisp(RSP, f.spillOff(slot), x, true)
			f.releaseF(x)
			root.setElemKind(ekValue)
			f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
			slot++
			continue
		}
		r := f.materialize(root)
		f.a.Store64(RSP, f.spillOff(slot), r)
		f.release(r)
		root.setElemKind(ekValue)
		f.replaceStorage(root, storage{kind: stSlot, typ: typ, aux: uint32(slot)})
		slot++
	}
	if slot > f.maxSpill {
		f.maxSpill = slot
	}
	f.spillFloor = oldFloor
	return len(below)
}

// condenseToFlags emits a comparison or masked predicate's CMP/TEST, consumes the
// node and its operands, and returns the condition code that is true when the
// comparison holds. The CMP must be the last flag-affecting instruction before
// the branch, so callers flush everything below first.
func (f *zT1Body) condenseToFlags(node *elem) Cond {
	f.stats.peep("cmp-branch-fuse")
	// eqz over a fusable compare fuses by INVERTING the branch condition rather than
	// materializing the inner boolean (the SETcc+MOVZX+TEST an `eqz(a<b)` otherwise
	// costs): `eqz(a<b)` branches on !(a<b) directly. Nested eqz peels too
	// (`eqz(eqz(x))` → x, double inversion). Each peel just unlinks the wrapper elem
	// (its operand sits directly below it); the inner node's CMP/TEST is still emitted
	// LAST by the logic below, so flag safety is unchanged. This is the dominant
	// missed-fusion on branch-dense code (esbuild ~20k `relop;eqz;br` sites). Gated by
	// the stFlags kill switch (WAGO_NO_STFLAGS) as the A/B oracle.
	invert := false
	if f.opt(optSTFlags) {
		for node.deferredOp() == opEqz && isFusableBranchPredicate(f.s.child0(node)) {
			inner := f.s.child0(node)
			f.erase(node) // drop the eqz wrapper; `inner` becomes the top of the block
			f.s.exposeLogicalRoot(inner)
			f.stats.peep("eqz-fold")
			node = inner
			invert = !invert
		}
	}
	if !invert {
		if cc, ok := f.tryMaskedPredicateToFlags(node); ok {
			f.erase(node)
			return cc
		}
	}
	applyInvert := func(cc Cond) Cond {
		if invert {
			return invertCond(cc)
		}
		return cc
	}
	if isFloatCompare(node.deferredOp()) {
		cc := f.emitFloatCompareFlags(node)
		f.erase(node)
		f.stats.peep("float-branch-fuse")
		return applyInvert(cc)
	}
	if cc, ok := f.tryMemoryCompareToFlags(node); ok {
		f.erase(node)
		return applyInvert(cc)
	}
	w := node.valueType().is64()
	if node.deferredOp() == opEqz {
		// TEST does not write its operand, so a register-resident value (a pinned
		// local — e.g. a loop counter — or an owned temp) is tested in place with no
		// copy, mirroring the relational path below.
		a := f.s.child0(node)
		var L Reg
		ownedL := false
		switch {
		case a.isValue() && (a.st.kind == stLocalReg || a.st.kind == stGlobReg):
			L = a.st.reg
		case a.isValue() && a.st.kind == stReg:
			L, ownedL = a.st.reg, true
		default:
			L, ownedL = f.materialize(a), true
		}
		f.a.TestSelf(L, w)
		if ownedL {
			f.release(L)
		}
		f.consumeBlockBelow(node)
		f.erase(node)
		return applyInvert(condE)
	}
	cc := condNE
	if node.deferredOp() != opXor && node.deferredOp() != opSub {
		cc = condOf(node.deferredOp())
	} else {
		f.stats.peep("zero-compare")
	}
	cc = applyInvert(cc)
	left, right := f.s.child0(node), f.s.child1(node)
	// CMP does not write its left operand, so a register-resident left (an owned
	// temp or a pinned local) can be compared in place — no copy needed.
	var L Reg
	ownedL := false
	switch {
	case left.isValue() && (left.st.kind == stLocalReg || left.st.kind == stGlobReg):
		L = left.st.reg
	case left.isValue() && left.st.kind == stReg:
		L, ownedL = left.st.reg, true
	default:
		L, ownedL = f.materialize(left), true
	}
	if right.isDeferred() {
		// condense rewrites the existing operand node in place; keep that owner
		// instead of allocating a duplicate register-value node.
		f.condense(right, regNone)
		// Fixed-register operations may have spilled left. Recover its current
		// location before pinning it, retaining borrowed-register ownership.
		L, ownedL = f.materializeRead(left)
	}
	f.pinned = f.pinned.add(L)
	switch right.st.kind {
	case stConst:
		if fitsImm32(right.st.cval) {
			f.a.AluRI(cmpDigit, L, int32(right.st.cval), w)
		} else {
			t := f.allocReg(maskOf(L))
			f.loadConst(t, right.st)
			f.cmpRR(L, t, w)
			f.release(t)
		}
	case stReg:
		f.cmpRR(L, right.st.reg, w)
		f.release(right.st.reg)
	case stLocalReg:
		if f.locals[right.st.index()].state == lsMem {
			f.a.AluRM(cmpRMcode, L, RSP, f.localAddr(right.st.index()), w)
		} else {
			f.cmpRR(L, right.st.reg, w)
		}
	case stGlobReg:
		f.cmpRR(L, right.st.reg, w)
	case stSlot:
		f.a.AluRM(cmpRMcode, L, RSP, f.spillOff(right.st.slotIndex()), w)
	case stLocalRef:
		f.a.AluRM(cmpRMcode, L, RSP, f.localAddr(right.st.index()), w)
	case stMemRef:
		if memRefFoldable(right.st, w) && !f.memRefBorrowInMem(right.st) {
			if regallocCheckEnabled {
				f.checkConsumeMemRef(right)
			}
			f.a.AluIdx(cmpRMcode, L, RBX, right.st.reg, right.st.memDisp(), w)
		} else {
			r := f.memRefValue(right, maskOf(L))
			f.cmpRR(L, r, w)
			f.release(r)
		}
		f.releaseMemRef(right.st)
	}
	f.pinned = f.pinned.remove(L)
	if ownedL {
		f.release(L)
	}
	f.consumeBlockBelow(node)
	f.erase(node)
	return cc
}

// brIfFused lowers `<compare> br_if L` as CMP + conditional jump.
func (f *zT1Body) brIfFused(r *wasm.Reader, top *elem, labelIdx uint32) error {
	fi := len(f.ctrl) - 1 - int(labelIdx)
	if fi < 0 {
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	// A successful check before a forward branch also dominates its
	// fallthrough. Keep only local-based facts, which are invalidated when
	// their source local changes; other certificate kinds have different rules.
	var savedBounds [2]boundsCert
	if fallthroughBoundsEnabled && fr.kind == cfBlock && fi < len(f.ctrl)-1 && f.boundsCertSources != 0 {
		n := 0
		for _, c := range f.boundsCerts {
			if c.kind == 1 {
				savedBounds[n] = c
				n++
				if n == len(savedBounds) {
					break
				}
			}
		}
	}
	loopHeader := false
	headerSite := -1
	counter := -1
	if !f.coldLarge && f.opt(optCountedLoopLatch) && !f.usesCalls && top.deferredOp() == opEqz &&
		labelIdx == 1 && len(f.ctrl) >= 2 && fi == len(f.ctrl)-2 {
		loop := &f.ctrl[len(f.ctrl)-1]
		counter, loopHeader = localAddressKey(f.s.child0(top))
		loopHeader = loopHeader && loop.kind == cfLoop && loop.paramN == 0 && loop.resultN == 0 &&
			fr.kind == cfBlock && fr.branchArity() == 0
		headerSite = loop.controlSite
		if loopHeader && f.interruptible && !f.pollBeforeBodyOnly {
			headerSite = f.lastLoopPollEnd
			loopHeader = f.opt(optLinearSumLoop) && !f.guardMode && !f.threadedMemory0 &&
				!f.memoryAddr64(0) && f.memSizeReg != regNone && f.lastLoopPollStart == loop.controlSite &&
				headerSite > loop.controlSite && f.a.Len() == headerSite
			if loopHeader {
				// Only the exact linear sum has polls on its specialized latch.
				_, _, _, loopHeader = f.inspectLinearSumLoop(r, counter)
			}
		}
		loopHeader = loopHeader && f.a.Len() == headerSite
	}
	k := f.flushBelow(top)
	coldExit := f.callFreeLoopExit(fi)
	var saved localStateSnapshot
	if coldExit && len(f.locals) > len(saved) {
		coldExit = false
	}
	if !coldExit {
		f.convergeBranchLocals(fr) // before the compare: loads/stores stay clear of the flags window
	}
	if loopHeader && f.a.Len() != headerSite {
		loopHeader = false
	}
	cc := f.condenseToFlags(top)
	directExit := false
	if coldExit {
		// Predicate evaluation can reclaim pins too. Snapshot the state actually
		// present on the fallthrough path, after all deferred work has run.
		saved, _ = f.snapshotLocalStates()
		directExit = f.retainCallFreeLoopExitRegisters(fi)
	} else if f.pinRelinquished {
		// The compare can home a pin after the initial convergence. All lazy
		// zeros were materialized above, so this repair emits only flag-preserving
		// loads and stores before the conditional jump.
		f.convergeBranchLocals(fr)
	}
	a := fr.branchArity()
	if directExit && k == 0 && a == 0 && !loopHeader {
		// Every pin already satisfies the register-only target. No reconciliation,
		// payload move or handler restore can execute on this guarded void edge.
		f.frameAddEnd(fr, f.a.JccPlaceholder(cc))
		fr.set(ctrlEndReachable, true)
		f.restoreLocalStates(saved)
		f.stats.peep("callfree-loop-exit-cold")
		f.stats.peep("callfree-loop-direct-exit")
		for _, c := range savedBounds {
			if c.kind != 0 {
				f.boundsCertUpdate(c.kind, c.idx, c.extent)
			}
		}
		return nil
	}
	over := f.a.JccPlaceholder(invertCond(cc)) // fall through when the compare is false
	if coldExit {
		// MOV loads/stores used by local reconciliation preserve x86 flags, so
		// the taken exit alone pays this work after the fused compare.
		f.convergeBranchLocals(fr)
	}
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, k)
	} else {
		f.moveBranchValues(fr, k, a)
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.a.PatchRel32(over, f.a.Len())
	if coldExit {
		f.restoreLocalStates(saved)
		f.stats.peep("callfree-loop-exit-cold")
	}
	f.recordBrFold(over)
	if loopHeader {
		loop := &f.ctrl[len(f.ctrl)-1]
		_, isFloat, pinned := f.pinReg(counter)
		if pinned && !isFloat {
			f.tryHoistLinearSumBounds(r, counter, loop)
			f.ensureCtrlMerge(loop).setCountedLoop(counter, f.a.Len())
		}
	}
	for _, c := range savedBounds {
		if c.kind != 0 {
			f.boundsCertUpdate(c.kind, c.idx, c.extent)
		}
	}
	return nil
}

var lonePredicateEnabled = true
var borrowedPredicateEnabled = true

// Older operands require full staging: canonical destinations may overwrite
// their existing spill homes. A lone owned root outside the local pin pool can
// remain tracked through convergence. A borrowed pinned local can also remain
// in its register when its current local state guarantees that value is live:
// convergence may store it, but only reloads a pin whose current state is mem.
// Distinct pinned locals have distinct registers and cannot overwrite it.
// Borrowed values are retained on loop backedges, where the saved transfers
// recur; forward branches retain the existing code layout and staging policy.
func (f *zT1Body) flushBranchPredicate(predicate *elem, loopBackedge bool) {
	if lonePredicateEnabled && f.depth() == 1 && predicate.isValue() && predicate.st.typ == mtI32 && !predicate.st.hasGCRoot() && f.lonePredicateRegisterSafe(predicate, loopBackedge) {
		f.flushBelow(predicate)
		f.stats.peep("lone-predicate")
		if predicate.st.kind == stLocalReg {
			f.stats.peep("lone-predicate-borrowed")
		}
		return
	}
	f.flush()
}

func (f *zT1Body) lonePredicateRegisterSafe(predicate *elem, loopBackedge bool) bool {
	s := predicate.st
	if s.kind == stReg {
		return !f.pinnedLocalMask.has(s.reg)
	}
	if !borrowedPredicateEnabled || !loopBackedge || s.kind != stLocalReg || int(s.aux) >= len(f.locals) || f.pinRelinquished {
		return false
	}
	local := f.locals[s.aux]
	return local.reg == s.reg && !local.isFloat && (local.state == lsReg || local.state == lsStackReg)
}

// Default only on the platform qualified with native corpus measurements.
var memoryCompareEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_MEMORY_COMPARE") != "0"

// memoryCompareImmediate admits constants in the image of the load's extension.
// This preserves equality and ordering when the comparison uses the access width.
func memoryCompareImmediate(st storage, constant int64, wide bool, cc Cond) (int32, Cond, bool) {
	size := st.memSize()
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return 0, 0, false
	}
	targetSize := 4
	value := uint64(constant)
	if wide {
		targetSize = 8
	} else {
		value = uint64(uint32(value))
	}
	if size > targetSize {
		return 0, 0, false
	}
	if size == 8 {
		if !fitsImm32(int64(value)) {
			return 0, 0, false
		}
	} else {
		mask := uint64(1)<<(size*8) - 1
		extended := value & mask
		if st.memSigned() && extended&(uint64(1)<<(size*8-1)) != 0 {
			extended |= ^mask
		}
		if !wide {
			extended = uint64(uint32(extended))
		}
		if extended != value {
			return 0, 0, false
		}
	}
	if !st.memSigned() && size < targetSize {
		// Both extended values are nonnegative at the Wasm width. At the access
		// width, their high bit is data rather than a sign bit.
		switch cc {
		case condL:
			cc = condB
		case condLE:
			cc = condBE
		case condG:
			cc = condA
		case condGE:
			cc = condAE
		}
	}
	return int32(value), cc, true
}

func (f *zT1Body) tryMemoryCompareToFlags(node *elem) (Cond, bool) {
	if !f.opt(optMemoryCompareImmediate) || node == nil || !node.isDeferred() {
		return 0, false
	}
	left := f.s.child0(node)
	if left == nil || !left.isValue() || left.st.kind != stMemRef {
		return 0, false
	}
	constant, cc := int64(0), condE
	if node.deferredOp() != opEqz {
		if !isCompare(node.deferredOp()) || node.child1ID() == 0 || !f.s.child1(node).isValue() || f.s.child1(node).st.kind != stConst {
			return 0, false
		}
		constant, cc = f.s.child1(node).st.cval, condOf(node.deferredOp())
	}
	imm, cc, ok := memoryCompareImmediate(left.st, constant, node.valueType().is64(), cc)
	if !ok {
		return 0, false
	}
	// Address preparation already enforced the original access's bounds. Keep
	// that exact address and width, and consume the address owner only once.
	if regallocCheckEnabled {
		f.checkConsumeMemRef(left)
	}
	f.a.CmpImmIdx(RBX, left.st.reg, left.st.memDisp(), imm, left.st.memSize())
	f.releaseMemRef(left.st)
	f.consumeBlockBelow(node)
	f.stats.peep("memory-compare-immediate")
	return cc, true
}

var predicateShiftEnabled = true

// An integer comparison produces exactly 0 or 1. Select between the original
// value and its one-bit shift using the comparison flags, without SETcc or CL.
// Keep both candidates outside fixed registers until the predicate is consumed:
// its subtrees can contain division or another variable shift.
func (f *zT1Body) tryPredicateShift(node *elem, dest Reg) (Reg, bool) {
	right := f.s.child1(node)
	if !predicateShiftEnabled || node.valueType() != mtI32 || !isFusableCompare(right) || right.valueType().isFloat() {
		return regNone, false
	}
	value := f.materializeSelectBranch(f.s.child0(node), mtI32)
	f.pinned = f.pinned.add(value)
	shifted := f.allocReg(maskOf(RAX, RDX, RCX, value))
	f.pinned = f.pinned.add(shifted)
	f.a.MovRegReg32(shifted, value)
	f.a.ShiftImm(shiftDigit(node.deferredOp()), shifted, 1, false)
	cc := f.condenseToFlags(right)
	f.a.Cmovcc(cc, value, shifted, false)
	f.pinned = f.pinned.remove(shifted).remove(value)
	f.release(shifted)
	result := value
	if dest != regNone && dest != value {
		f.moveInt(dest, value, mtI32)
		f.release(value)
		result = dest
	}
	f.consumeBlockBelow(node)
	f.occupy(node, result)
	node.setDeferredOp(opNone)
	f.stats.peep("predicate-shift")
	return result, true
}
