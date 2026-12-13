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
	"math/bits"
	"runtime"
	"slices"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (m *ctrlFrameMerge) setLoopSet(start uint32, count uint16) {
	m.loopSetStart = start
	m.loopSetMeta = m.loopSetMeta&countedLoopCounterMask | uint32(count) | loopSetKnownBit
}

func (f *fn) ensureCtrlExtra(fr *ctrlFrame) *ctrlFrameMergeExtra {
	merge := f.ensureCtrlMerge(fr)
	sc := f.scratchState()
	if merge.extraIndex != 0 {
		return &sc.ctrlExtras[merge.extraIndex-1]
	}
	if sc.ctrlExtraFree != 0 {
		merge.extraIndex = sc.ctrlExtraFree
		extra := &sc.ctrlExtras[merge.extraIndex-1]
		sc.ctrlExtraFree = extra.nextFree
		*extra = ctrlFrameMergeExtra{}
	} else {
		sc.ctrlExtras = append(sc.ctrlExtras, ctrlFrameMergeExtra{})
		merge.extraIndex = uint32(len(sc.ctrlExtras))
	}
	return &sc.ctrlExtras[merge.extraIndex-1]
}

func (f *fn) setFrameEntryState(fr *ctrlFrame, state packedLocStates) {
	if !state.empty() {
		f.ensureCtrlMerge(fr).entryState = state
	}
}

func (fr *ctrlFrame) appendParameterTypes(dst []machineType) []machineType {
	start := 0
	if fr.has(ctrlColdBaseTypes) {
		start = fr.baseTypeCount()
	}
	return append(dst, fr.types[start:start+fr.paramN]...)
}

func (f *fn) appendFrameColdEdge(fr *ctrlFrame, edge coldEdge) {
	f.recordV6BlockEdge(fr, f.v6NullCheckedLocalMask, 0, 0, 0)
	cold := f.ensureCtrlExtra(fr)
	cold.coldEdges = append(cold.coldEdges, edge)
}

func (f *fn) convergeFrameEntryState(fr *ctrlFrame) {
	if f.frameLocalsDie(fr) {
		state := f.packLocalStates()
		f.ensureCtrlMerge(fr).entryState = state
		return
	}
	state := f.frameEntryState(fr)
	f.convergeEdgeToWithDead(&state, 0, 0, f.registerOnlyMergeFor(fr), nil)
	f.setFrameEntryState(fr, state)
}

func slotOfLogicalTypes(types []machineType, logical int) int {
	if logical < 0 || logical > len(types) {
		panic("arm64: logical stack index out of range")
	}
	return slotsOfTypes(types[:logical])
}

// flushSpillBefore finds existing deferred inputs that an earlier canonical
// store would overwrite. New spills are separately protected by spillFloor.
// Existing maxDeferDepth bounds this walk to maxDeferDepth+1 simultaneous calls
// including the leaf, the same trees already traversed by materialization.
func (f *fn) flushSpillBefore(root *elem, destination int) bool {
	if root == nil || destination == 0 {
		return false
	}
	if root.elemKind() == ekValue {
		return root.st.kind == stSlot && root.st.slotIndex() < destination
	}
	return root.isDeferred() &&
		(f.flushSpillBefore(f.s.arg0(root), destination) || f.flushSpillBefore(f.s.arg1(root), destination))
}

// setDepth consumes the top operands while preserving the exact machine types
// (and therefore slot widths) of the l values below them.
func (f *fn) setDepth(l int) {
	roots := f.rootsBottomToTop()
	if l < 0 || l > len(roots) {
		panic("arm64: invalid operand depth")
	}
	types := f.scratchState().tmpTypes[:0]
	var gcRoots []bool
	if f.tracksGCFrameRoots() {
		gcRoots = f.scratchState().tmpGCRoots[:0]
	}
	for _, id := range roots[:l] {
		root := f.s.node(id)
		types = append(types, root.st.typ)
		if gcRoots != nil {
			gcRoots = append(gcRoots, root.elemKind() == ekValue && root.st.hasGCRoot())
		}
	}
	f.scratchState().tmpTypes = types
	if gcRoots != nil {
		f.scratchState().tmpGCRoots = gcRoots
	}
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

// rewindOperandsAtBoundary runs only at top-level bytecode boundaries. The
// previous instruction has returned, so detached operands cannot survive in
// callers. Reuse arena slots only when the remaining live schedule and its
// child links and register owners fit in the initial chunk.
func (f *fn) rewindOperandsAtBoundary() {
	s := f.s
	s.rewindPending = false
	if f.guardedNonzeroDivisor != nilNodeID || f.pinned != 0 || f.fpinned != 0 ||
		f.inlineDepth != 0 || len(f.customInstructions) != 0 {
		return
	}
	// Copy only the live physical schedule. Deferred children must belong to
	// that schedule, and the first chunk must hold the entire compacted set.
	var live [32]elem
	var oldIDs [32]nodeID
	n := 0
	for id := s.head.next; id != sentinelNodeID; {
		if n == len(live) || n+1 >= cap(s.first) {
			return
		}
		node := s.node(id)
		if node.elemKind() != ekValue && node.elemKind() != ekDeferred || node.st.typ == mtCustom {
			return
		}
		if (profileEnabled || regallocCheckEnabled) && (node.elemKind() != ekValue || node.st.kind != stSlot) {
			return
		}
		live[n], oldIDs[n] = *node, id
		n++
		id = node.next
	}
	remap := func(id nodeID) (nodeID, bool) {
		if id == nilNodeID {
			return nilNodeID, true
		}
		for i := 0; i < n; i++ {
			if oldIDs[i] == id {
				return nodeID(i + 2), true
			}
		}
		return nilNodeID, false
	}
	// Register owners are arena IDs too. Validate all mappings before moving
	// anything so a detached or otherwise unknown owner leaves the old arena
	// and allocator state untouched.
	var regs, fregs [32]nodeID
	for i := range f.regUser {
		var ok bool
		if regs[i], ok = remap(f.regUser[i]); !ok {
			return
		}
		if fregs[i], ok = remap(f.fregUser[i]); !ok {
			return
		}
	}
	for i := 0; i < n; i++ {
		if live[i].isDeferred() {
			left, ok := remap(live[i].child0ID())
			if !ok {
				return
			}
			right, ok := remap(live[i].child1ID())
			if !ok {
				return
			}
			live[i].setChildren(left, right)
		}
		live[i].prev = nodeID(i + 1)
		live[i].next = nodeID(i + 3)
	}
	if n != 0 {
		live[n-1].next = sentinelNodeID
	}
	pending, peak := s.pendingDeferred, s.maxPending
	previousEnd := 0
	if runtime.GOOS == "linux" {
		previousEnd = s.activeOperandMappingEnd()
	}
	s.initSentinel()
	s.pendingDeferred, s.maxPending = pending, peak
	if n != 0 {
		s.first = append(s.first, live[:n]...)
		s.head = &s.first[0]
		s.head.next, s.head.prev = 2, nodeID(n+1)
	}
	f.regUser, f.fregUser = regs, fregs
	if previousEnd != 0 {
		s.releaseOperandPages(previousEnd)
	}
}

// moveSlots copies n canonical slots from [fromBase, fromBase+n) to
// [toBase, toBase+n). Runs only right after flush, so X0 is free as scratch.
func (f *fn) moveSlots(fromBase, toBase, n int) {
	if regallocCheckEnabled {
		done := f.checkBeginSlots(fromBase, toBase, n)
		defer done()
	}

	if fromBase == toBase {
		return
	}
	for i := 0; i < n; i++ {
		f.ld64(X0, SP, f.spillOff(fromBase+i))
		f.st64(SP, f.spillOff(toBase+i), X0)
	}
}

func isValByte(b byte) bool {
	switch b {
	case 0x7F, 0x7E, 0x7D, 0x7C, 0x7B:
		return true
	}
	return b >= 0x69 && b <= 0x74
}

// valByteMT maps a value-type byte to its machine type.
func valByteMT(b byte) machineType {
	switch b {
	case 0x7F:
		return mtI32
	case 0x7E:
		return mtI64
	case 0x7D:
		return mtF32
	case 0x7C:
		return mtF64
	case 0x7B:
		return mtV128
	case 0x69, 0x6A, 0x6B, 0x6C, 0x6D, 0x6E, 0x6F, 0x70, 0x71, 0x72, 0x73, 0x74:
		return mtI64
	}
	return mtNone
}

// placeSingleResult produces the single result value (top of the operand stack)
// directly in the return register — X0 (int) or V0 (float) — the WARP target
// hint for returns, skipping the flush-to-slot + epilogue-reload round trip. Only
// used when f.singleRegResult holds.
func (f *fn) placeSingleResult() {
	f.invalidateGlobalsCache()
	e := f.s.back()
	if f.resultFloat {
		x := f.materializeF(e)
		if x != 0 {
			// The source is materialized; only the terminal result move may
			// reuse body-cache registers. Other emitted arms keep their masks.
			var writes regallocWriteMask
			if regallocCheckEnabled {
				writes = f.checkTerminalWrites()
			}
			f.a.FmovReg(0, x, f.resultF64) // -> V0
			if regallocCheckEnabled {
				f.checkRestoreWrites(writes)
			}
		}
		f.releaseF(x)
	} else {
		f.condenseInto(e, X0)
	}
	f.erase(e)
}

func (f *fn) frameMergeGPReg(fr *ctrlFrame) Reg {
	if f.frameLocalsDie(fr) && !f.pinnedLocalMask.has(X0) && !f.reserved.has(X0) {
		return X0
	}
	return mergeReg
}

// reconcileMerge1 is the fall-through edge into a regMerge1 block: flush the
// operands below the result to their canonical slots and produce the single
// result directly in mergeReg (no slot store for the value itself).
func (f *fn) reconcileMerge1(fr *ctrlFrame) {
	top := f.s.back()
	f.flushBelow(top)
	if fr.res0.isFloat() {
		x := f.materializeF(top)
		if x != mergeFReg {
			f.a.FmovReg(mergeFReg, x, fr.res0 == mtF64)
		}
		f.releaseF(x)
	} else {
		f.condenseInto(top, f.frameMergeGPReg(fr))
	}
	f.erase(top)
}

// branchEdgeToMerge1 is a branch edge (br / br_if / br_table / fused) into a
// regMerge1 block: the result has already been flushed to its canonical slot at
// depth d-1; load it into mergeReg so the merge finds the value there. The slot
// copy is left intact so a br_if fall-through still sees the value.
func (f *fn) branchEdgeToMerge1(fr *ctrlFrame, d int) {
	f.recordGCBranchResults(fr, 1)
	slot := slotOfLogicalTypes(f.currentLogicalTypes(), d-1)
	if fr.res0.isFloat() {
		f.fld(mergeFReg, SP, f.spillOff(slot), fr.res0 == mtF64)
	} else {
		f.ld64(f.frameMergeGPReg(fr), SP, f.spillOff(slot))
	}
}

// zeroBranchJump is condBranchJump for a materialized i32 condition whose
// branch is taken when nonzero. It is used only after proving the edge emitted
// no reconciliation code, so the condition register still holds the tested
// value and no flags window is required.
func (f *fn) zeroBranchJump(fr *ctrlFrame, condition Reg) bool {
	switch fr.kind {
	case cfLoop:
		if f.unrollRemainderLatch(fr, condition) {
			return true
		}
		site := f.a.Cbnz32(condition)
		if !f.a.PatchBranch19(site, fr.controlSite) {
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rewindProfileEmission(site)
			}
			f.truncateNativeCode(site)
			return false
		}
		return true
	case cfBlock, cfIf:
		f.appendFrameEnd(fr, f.a.Cbnz32(condition), true)
		fr.set(ctrlEndReachable, true)
		return true
	}
	return false
}

// scanLoopSetLocals scans a loop body ahead from the reader's current position
// (the body start, just past the blocktype) to the matching `end`, recording the
// locals it sets. The module-aware classifier keeps mixed memory-width
// immediates synchronized. Any unexpected decode failure returns no proof.
// loopRecipeFacts carry conservative Wasm effects and recipe prerequisites.
// Facts include nested instructions; presence still requires the existing
// recognizer to prove the full pattern.
type loopRecipeFacts struct {
	loads, stores  uint8
	signedShift    bool
	hasFloatMem    bool
	hasXor         bool
	hasByteMem     bool
	hasAndOrPopcnt bool
	anyLoads       bool
	anyStores      bool
	complete       bool
	effects        shared.SourceEffects
}

// mayHaveEffect is conservative until the matching loop end was decoded.
// These are Wasm effects; native register clobbers and safepoints are separate.
func (facts loopRecipeFacts) mayHaveEffect(effect shared.SourceEffects) bool {
	return !facts.complete || facts.effects&effect != 0
}

func scanLoopSetLocals(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses) ([]uint16, bool) {
	return scanLoopSetLocalsFacts(source, classifier, dst, uses, nil)
}

func scanLoopSetLocalsFacts(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier, dst []uint16, uses *scopedLoopConstUses, facts *loopRecipeFacts) (setLocals []uint16, hasCall bool) {
	if facts != nil {
		*facts = loopRecipeFacts{}
	}
	reader := *source
	r := &reader
	start := r.Offset()
	base := len(dst)
	setLocals = dst
	if setLocals == nil {
		setLocals = []uint16{}
	}
	depth := 0
	var lowLocals uint64
	var imm wasm.InstructionImmediate
	for {
		// Wide constant probes have a fixed per-function work budget and
		// inspect at most one short source window.
		if uses != nil && uses.work != nil {
			if r.Offset()-start >= 512 || *uses.work >= scopedLoopConstWorkLimit {
				return nil, true
			}
			(*uses.work)++
		}
		op, err := r.Byte()
		if err != nil {
			return nil, true
		}
		// Prefix subopcodes are classified below after their immediates have
		// been decoded. Unknown instructions retain every possible effect.
		if facts != nil && (op < 0xfb || op > 0xfe) {
			facts.effects |= shared.OpcodeEffects(op)
		}
		if uses != nil && uses.work != nil && (op == 0xfb || op == 0xfe) {
			uses.blocked = true
			uses.mask = 0
			return nil, true
		}
		// Numeric scalar instructions have neither immediates nor effects on
		// locals/call admission. Local operations need only their index, so do
		// not construct a complete classification for these common cases.
		if op >= 0x45 && op <= 0xc4 {
			if facts != nil {
				if op == 0x75 {
					facts.signedShift = true
				} else if op == 0x73 {
					facts.hasXor = true
				} else if op == 0x69 || op == 0x71 || op == 0x7b || op == 0x83 {
					facts.hasAndOrPopcnt = true
				}
			}
			continue
		}
		// Scalar memory accesses cannot write locals or call a helper. Skip
		// their memarg directly, retaining module-specific memory widths.
		if op >= 0x28 && op <= 0x3e {
			if facts != nil {
				if op <= 0x35 {
					facts.anyLoads = true
					if op == 0x28 && facts.loads < 6 {
						facts.loads++
					} else if op == 0x2a || op == 0x2b {
						facts.hasFloatMem = true
					} else if op == 0x2c || op == 0x2d {
						facts.hasByteMem = true
					}
				} else {
					facts.anyStores = true
					if op == 0x36 && facts.stores < 2 {
						facts.stores++
					} else if op == 0x38 || op == 0x39 {
						facts.hasFloatMem = true
					} else if op == 0x3a {
						facts.hasByteMem = true
					}
				}
			}
			if err := classifier.SkipScalarMemoryImmediate(r); err != nil {
				return nil, true
			}
			continue
		}
		if op >= 0x20 && op <= 0x22 {
			index, err := r.U32()
			if err != nil || op != 0x20 && index > uint32(^uint16(0)) {
				return nil, true
			}
			if op != 0x20 {
				if index < 64 {
					lowLocals |= uint64(1) << index
				} else {
					setLocals = append(setLocals, uint16(index))
				}
			}
			continue
		}
		if op >= 0x41 && op <= 0x44 && (uses == nil || op >= 0x43) {
			var err error
			switch op {
			case 0x41:
				_, err = r.I32()
			case 0x42:
				_, err = r.I64()
			case 0x43:
				err = r.Step(4)
			case 0x44:
				err = r.Step(8)
			}
			if err != nil {
				return nil, true
			}
			continue
		}
		// These instructions cannot change a local, invoke a helper, or
		// invalidate a scoped constant. Their decoded operands are unused.
		switch op {
		case 0x00, 0x01, 0x05, 0x0c, 0x0d, 0x0e, 0x0f, 0x1a, 0x1b, 0x1c, 0x23, 0x24:
			if err := classifier.SkipImmediate(r, op); err != nil {
				return nil, true
			}
			continue
		case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40:
			if uses != nil && uses.callProof != nil {
				preserves, err := uses.callProof.consumeScopedLoopCall(op, r)
				if err != nil {
					return nil, true
				}
				uses.callsPreservePins = uses.callsPreservePins && preserves
			} else if err := classifier.SkipImmediate(r, op); err != nil {
				return nil, true
			}
			hasCall = true
			continue
		}
		if uses != nil && (op == 0x41 || op == 0x42) {
			imm = wasm.InstructionImmediate{}
			imm.Kind, err = uses.consume(op, r)
			if err != nil {
				return nil, true
			}
		} else if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return nil, true
		}
		if facts != nil && op >= 0xfb && op <= 0xfe {
			if imm.Prefix == op {
				facts.effects |= shared.PrefixedOpcodeEffects(op, imm.Subopcode)
			} else {
				facts.effects |= shared.SourceUnknown
			}
		}
		if uses != nil && (usesBulkScratch(imm.Kind) || wideScopedLoopConstsEnabled && scopedConstTableBarrier(imm.Kind)) {
			uses.blocked = true
			uses.mask = 0
		}
		if loopInstructionMayCall(imm.Kind) {
			hasCall = true
			if uses != nil {
				uses.callsPreservePins = false
			}
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1f:
			depth++
		case 0x0b:
			if depth == 0 {
				wide := len(setLocals) != base
				for lowLocals != 0 {
					index := bits.TrailingZeros64(lowLocals)
					setLocals = append(setLocals, uint16(index))
					lowLocals &= lowLocals - 1
				}
				if wide {
					modified := setLocals[base:]
					slices.Sort(modified)
					modified = slices.Compact(modified)
					setLocals = setLocals[:base+len(modified)]
				}
				if facts != nil {
					facts.complete = true
				}
				return
			}
			depth--
		}
	}
}

func loopInstructionMayCall(kind wasm.InstrKind) bool {
	switch kind {
	case wasm.InstrCall, wasm.InstrCallIndirect, wasm.InstrReturnCall,
		wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef,
		wasm.InstrMemoryGrow:
		return true
	default:
		return gcOrAtomicInstructionMayCall(kind)
	}
}

// tryAffineIfSelect if-converts a side-effect-free integer diamond of the form
//
//	if (result i32) cond { 0 } else { (local + imm) * powerOfTwo }
//
// into ADD/LSL/CSEL. Besides removing both branches, this deliberately leaves
// operands below the condition in their existing registers. The ordinary
// structured-control path must canonicalize those operands at the split, which
// can otherwise spill a borrowed address in tight construction loops.
func (f *fn) tryAffineIfSelect(r *wasm.Reader) (bool, error) {
	r2 := *r
	op, err := r2.Byte()
	if err != nil || op != 0x41 {
		return false, nil
	}
	zero, err := r2.I32()
	if err != nil || zero != 0 {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x05 { // else
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x20 { // local.get
		return false, nil
	}
	local, err := r2.U32()
	if err != nil {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x41 {
		return false, nil
	}
	add, err := r2.I32()
	if err != nil || add < 0 || add > 0xfff {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x6a { // i32.add
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x41 {
		return false, nil
	}
	mul, err := r2.I32()
	if err != nil || mul <= 0 || mul&(mul-1) != 0 {
		return false, nil
	}
	shift := uint8(0)
	for v := uint32(mul); v > 1; v >>= 1 {
		shift++
	}
	if shift >= 32 {
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x6c { // i32.mul
		return false, nil
	}
	if op, err = r2.Byte(); err != nil || op != 0x0b { // end if
		return false, nil
	}
	x := int(local) + f.localBase
	if x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	src, isFloat, ok := f.pinReg(x)
	if !ok || isFloat {
		return false, nil
	}
	cond := f.s.back()
	if cond == nil {
		return false, fmt.Errorf("arm64: if without condition")
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return false, err
	}
	f.recoverLocal(x)
	// When the condition is `(local + (add-1)) == other`, reuse that exact
	// intermediate with CSINC: equality selects zero, while inequality selects
	// intermediate+1. This computes the affine arm and the selection in four
	// instructions (ADD/CMP/CSINC/LSL) without materializing both arms.
	if cond.isDeferred() && cond.deferredOp() == opEq && add > 0 {
		left, right := f.s.arg0(cond), f.s.arg1(cond)
		var sum, other *elem
		if left != nil && left.isDeferred() && left.deferredOp() == opAdd {
			sum, other = left, right
		} else if right != nil && right.isDeferred() && right.deferredOp() == opAdd {
			sum, other = right, left
		}
		if sum != nil && other != nil && other.elemKind() == ekValue && other.st.kind == stLocalReg {
			a, b := f.s.arg0(sum), f.s.arg1(sum)
			matches := func(localElem, constElem *elem) bool {
				return localElem != nil && localElem.elemKind() == ekValue &&
					(localElem.st.kind == stLocalReg || localElem.st.kind == stLocalRef) && localElem.st.aux == uint32(x) &&
					constElem != nil && constElem.elemKind() == ekValue && constElem.st.kind == stConst && constElem.st.cval == int64(add-1)
			}
			if matches(a, b) || matches(b, a) {
				dest := f.allocReg(maskOf(src, other.st.reg))
				f.a.AddImm32(dest, src, uint32(add-1))
				f.cmpRR(dest, other.st.reg, false)
				f.a.Csinc32(dest, ZR, dest, condE)
				if shift != 0 {
					f.a.LslImm(dest, dest, shift, true)
				}
				f.consumeBlockBelow(cond)
				f.erase(cond)
				result := f.pushReg(dest, mtI32)
				result.st.setValueFacts(factUpper32Zero)
				f.stats.peep("if-affine-select")
				f.stats.peep("if-affine-csinc")
				return true, nil
			}
		}
	}
	dest := f.allocReg(maskOf(src))
	f.a.AddImm32(dest, src, uint32(add))
	if shift != 0 {
		f.a.LslImm(dest, dest, shift, true)
	}
	f.pinned = f.pinned.add(dest)
	var cc Cond
	if isFusableCondition(cond) {
		cc = f.condenseToFlags(cond)
	} else {
		creg, owned := f.materializeRead(f.popValue())
		f.a.CmpImm32(creg, 0)
		cc = condNE
		if owned {
			f.release(creg)
		}
	}
	f.a.Csel(dest, ZR, dest, cc, false)
	f.pinned = f.pinned.remove(dest)
	result := f.pushReg(dest, mtI32)
	result.st.setValueFacts(factUpper32Zero)
	f.stats.peep("if-affine-select")
	return true, nil
}

// trySimpleIfLocalSet fuses a bounded, side-effect-free integer if immediately
// consumed by local.set of the same pinned local:
//
//	if (result i32) cond { x op= immA } else { x op= immB }; local.set x
//
// Both arms are single local.get/constant add-or-sub trees. The chosen arm writes
// x directly, avoiding the merge-register copy which an eager structured merge
// otherwise needs. The branch remains (three dynamic instructions on the common
// path), which is cheaper than evaluating both arms plus CSEL on this shape.
func (f *fn) trySimpleIfLocalSet(r *wasm.Reader) (bool, error) {
	type arm struct {
		local uint32
		op    wOp
		imm   int64
	}
	readArm := func(rr *wasm.Reader) (arm, bool) {
		var a arm
		op, err := rr.Byte()
		if err != nil || op != 0x20 {
			return a, false
		}
		a.local, err = rr.U32()
		if err != nil {
			return a, false
		}
		op, err = rr.Byte()
		if err != nil || op != 0x41 {
			return a, false
		}
		v, err := rr.I32()
		if err != nil {
			return a, false
		}
		a.imm = int64(v)
		op, err = rr.Byte()
		if err != nil {
			return a, false
		}
		switch op {
		case 0x6a:
			a.op = opAdd
		case 0x6b:
			a.op = opSub
		default:
			return a, false
		}
		v = int32(a.imm)
		if v < -0xfff || v > 0xfff {
			return a, false
		}
		return a, true
	}

	r2 := *r
	thenArm, ok := readArm(&r2)
	if !ok {
		return false, nil
	}
	op, err := r2.Byte()
	if err != nil || op != 0x05 { // else
		return false, nil
	}
	elseArm, ok := readArm(&r2)
	if !ok || elseArm.local != thenArm.local {
		return false, nil
	}
	op, err = r2.Byte()
	if err != nil || op != 0x0b { // end if
		return false, nil
	}
	op, err = r2.Byte()
	if err != nil || op != 0x21 { // local.set
		return false, nil
	}
	x32, err := r2.U32()
	if err != nil || x32 != thenArm.local {
		return false, nil
	}
	x := int(x32) + f.localBase
	dest, isFloat, pinned := f.pinReg(x)
	if !pinned || isFloat || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	if err := r.JumpTo(r2.Offset()); err != nil {
		return false, err
	}
	f.invalidateLocalWriteFacts(x)
	f.setFactsForLocal(x, 0)
	cond := f.s.back()
	if cond == nil {
		return false, fmt.Errorf("arm64: if without condition")
	}
	f.realizeLocalRefs(x, f.s.baseOfValentBlock(cond))
	creg, cOwned := f.materializeRead(f.popValue())
	var toElse int
	if f.opt(optZeroBranch) {
		toElse = f.a.Cbz32(creg)
		f.stats.peep("zero-branch")
	} else {
		f.a.CmpImm32(creg, 0)
		toElse = f.a.Bcond(condE)
	}
	if cOwned {
		f.release(creg)
	}
	if !f.aluImm3(thenArm.op, dest, dest, thenArm.imm, false) {
		panic("arm64: prechecked if arm immediate became unencodable")
	}
	toEnd := f.a.Branch()
	f.patchBranch19(toElse, f.a.Len())
	if !f.aluImm3(elseArm.op, dest, dest, elseArm.imm, false) {
		panic("arm64: prechecked if arm immediate became unencodable")
	}
	f.patchBranch26(toEnd, f.a.Len())
	f.markLocalDirty(x)
	f.stats.peep("if-local-sink")
	return true, nil
}

func (f *fn) opElse() error {
	thenNullChecked := f.v6NullCheckedLocalMask
	f.clearLocalValueFacts()
	fr := &f.ctrl[len(f.ctrl)-1]
	if fr.has(ctrlEntryUnreachable) {
		return nil
	}
	thenUnreachable := f.unreachable
	if f.unreachable {
		f.unreachable = false // else edge is reachable (cond-false analogue)
	} else {
		// The then-branch jumps to the if's end — a merge edge like any br
		// (#68's root cause was skipping this). Converge to the end's recorded
		// state; as the chronologically first end edge it usually fixes it.
		f.recordGCBranchResults(fr, fr.resultN)
		if !fr.has(ctrlCallFreeRegion) && !f.frameLocalsDie(fr) {
			f.convergeFrameBranchState(fr)
		}
		if fr.has(ctrlRegMerge1) {
			f.reconcileMerge1(fr) // then-branch result → mergeReg
		} else {
			f.flush()
		}
		f.appendFrameEnd(fr, f.a.Branch(), false)
		fr.set(ctrlEndReachable, true)
	}
	f.patchBranch19(fr.controlSite, f.a.Len()) // the false edge is a B.cond (imm19)
	fr.controlSite = -1
	fr.set(ctrlHasElse, true)
	f.setDepthTypesWithGCRoots(f.frameDepthTypesForFrame(fr, true), frameGCRootFlags(f.frameBaseGCRoots(fr), f.frameParamGCRoots(fr)))
	// The else body is entered via the if's false edge: locals are exactly in the
	// header-snapshot state (no code).
	if f.frameLocalsDie(fr) {
		f.restoreTerminalIfEntry(fr)
	} else if fr.has(ctrlCallFreeRegion) {
		f.markPinnedLocalsDirty()
	} else {
		f.setLocalsState(f.frameEntryState(fr))
	}
	if f.gcDisableLegacyHandleCast && len(f.ctrl)-1 < len(f.v6IfEntryNullChecked) {
		depth := len(f.ctrl) - 1
		f.v6IfThenEndNullChecked[depth] = thenNullChecked
		f.v6IfThenUnreachable[depth] = thenUnreachable
		f.v6NullCheckedLocalMask = f.v6IfEntryNullChecked[depth]
		f.v6NotI31LocalMask = f.v6IfEntryNotI31[depth]
		f.v6StructBaseLocal = f.v6IfEntryStructBase[depth]
		f.v6StructBase2Local = 0
		if f.v6IfElseProvenLocal[depth] != 0 {
			f.v6ProvenTypeLocal = f.v6IfElseProvenLocal[depth]
			f.v6ProvenTypeHeap = f.v6IfElseProvenHeap[depth]
			f.v6ProvenTypeNullable = false
			f.v6ProvenTypeExact = true
		} else {
			f.v6ProvenTypeLocal = 0
		}
		f.v6LastRefTestLocal = 0
		if f.v6IfFalseNonNull[depth] > 0 {
			f.v6MarkLocalNullChecked(int(f.v6IfFalseNonNull[depth] - 1))
		}
		if f.v6IfFalseNotI31[depth] > 0 {
			f.v6NotI31LocalMask |= 1 << uint(f.v6IfFalseNotI31[depth]-1)
		}
	}
	return nil
}

func (f *fn) opBrTable(r *wasm.Reader) error {
	if f.unreachable {
		n, err := r.U32()
		if err != nil {
			return err
		}
		for i := uint32(0); i <= n; i++ {
			if _, err := r.U32(); err != nil {
				return err
			}
		}
		return nil
	}
	var indexBound uint32
	var indexBounded bool
	if f.opt(optBoundedBranchIndex) {
		indexBound, indexBounded = f.branchIndexUpperBound(f.s.back())
	}
	regResidentBrTable := registerOnlyMergeEnabled && f.usesCalls && !f.moduleEH && f.pinSlotMask != 0
	if regResidentBrTable {
		if f.lazyZero {
			for x := 0; x < f.nLocals; x++ {
				if f.locals[x].state == lsConstZero {
					f.materializeZeroLocal(x, true)
				}
			}
		}
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			x := int(f.pinnedLocals[slot])
			d := f.locals[x]
			if d.state == lsMem {
				f.loadLocalReg(x, d.reg, d.isFloat)
				f.locals[x].state = lsStackReg
			}
		}
	} else {
		f.reconcileLocals() // eager: one state (all lsStackReg) satisfies every target
	}
	brTagLocal := int32(0)
	brTagBase := uint32(0)
	if f.gcDisableLegacyHandleCast && f.sc != nil && f.sc.v6TagMap != nil && f.v6NodeIsLastTag(f.s.back()) {
		brTagLocal = f.v6LastTagLocal
		brTagBase = f.v6LastTagBase
	}
	ireg, iOwned := f.materializeRead(f.popValue())
	n, err := r.U32()
	if err != nil {
		return err
	}
	if uint64(n)+1 > uint64(r.BytesLeft()) {
		return fmt.Errorf("br_table label count %d exceeds remaining bytecode", n)
	}
	labelN := int(n)
	labels := f.scratchState().tmpLabels[:0]
	if cap(labels) < labelN {
		labels = make([]uint32, 0, labelN)
	}
	labels = labels[:labelN]
	sc := f.scratchState()
	sc.tmpLabels = labels
	if uint64(cap(labels))*4 > sc.retainedNodeLimit()/4 {
		// Branch-table labels are temporary. A giant table must not pin its
		// backing for every later function compiled by this worker.
		defer func() { sc.tmpLabels = nil }()
	}
	for i := range labels {
		if labels[i], err = r.U32(); err != nil {
			return err
		}
	}
	def, err := r.U32()
	if err != nil {
		return err
	}
	d := f.depth()
	brStructBase := 0
	if f.gcDisableLegacyHandleCast && d == 0 && f.v6StructBaseLocal != 0 && ireg != X15 && !f.pinnedLocalMask.has(X15) {
		brStructBase = f.v6StructBaseLocal
	}
	if iOwned {
		f.pinned = f.pinned.add(ireg) // survive the flush
	}
	f.flush()
	var savedLocals packedLocStates
	if regResidentBrTable {
		savedLocals = f.packLocalStates()
	}
	// Precompute per-target proven concrete subtype for closed-world ADT br_table dispatch.
	var brTableProvenSub [32]int64 // 0 = none, subTypeIdx+1 = proven concrete subtype
	if brTagLocal != 0 {
		tm := f.sc.v6TagMap
		var seenMask uint32
		recordTarget := func(lbl uint32, sub uint32, ok bool) {
			fi := f.sourceLabelFrame(lbl)
			if fi < 0 || fi >= 32 || f.ctrl[fi].kind != cfBlock {
				return
			}
			bit := uint32(1) << uint(fi)
			want := int64(0)
			if ok {
				want = int64(sub) + 1
			}
			if seenMask&bit == 0 {
				seenMask |= bit
				brTableProvenSub[fi] = want
			} else if brTableProvenSub[fi] != want {
				brTableProvenSub[fi] = 0
			}
		}
		for k, lbl := range labels {
			sub, ok := tm.LookupEq(brTagBase, int32(k))
			recordTarget(lbl, sub, ok)
		}
		defSub, defOK := tm.LookupBrTableDefault(brTagBase, len(labels))
		recordTarget(def, defSub, defOK)
	}
	// After the flush + reconcile, per-case edge code (converge / slot moves /
	// merge-reg load) uses only fixed scratch and pinned registers and mutates no
	// compile-time state — so case bodies can be emitted in any order and shared.
	emitCase := func(labelIdx uint32) {
		if regResidentBrTable {
			f.restoreLocalStates(savedLocals)
		}
		fi := f.sourceLabelFrame(labelIdx)
		fr := &f.ctrl[fi]
		if regResidentBrTable {
			f.convergeBrTableCaseLocals(fr)
		} else {
			f.convergeBranchLocals(fr) // post-reconcile state records/no-op converges (no code, no flags)
		}
		if fr.has(ctrlRegMerge1) {
			f.branchEdgeToMerge1(fr, d)
		} else {
			f.moveBranchValues(fr, d, fr.branchArity())
		}
		f.restoreBranchHandlers(fi)
		savedProvLocal := f.v6ProvenTypeLocal
		savedProvHeap := f.v6ProvenTypeHeap
		savedProvNull := f.v6ProvenTypeNullable
		savedProvExact := f.v6ProvenTypeExact
		if brTagLocal != 0 && fi >= 0 && fi < 32 && brTableProvenSub[fi] > 0 {
			f.v6ProvenTypeLocal = brTagLocal
			f.v6ProvenTypeHeap = brTableProvenSub[fi] - 1
			f.v6ProvenTypeNullable = false
			f.v6ProvenTypeExact = true
		}
		if brStructBase != 0 && fr.branchArity() == 0 && !fr.has(ctrlRegMerge1) && f.branchHandlerRecord(fi) < 0 {
			f.v6StructBaseLocal = brStructBase
			f.branchJump(fr)
			f.v6StructBaseLocal = 0
		} else {
			f.branchJump(fr)
		}
		f.v6ProvenTypeLocal = savedProvLocal
		f.v6ProvenTypeHeap = savedProvHeap
		f.v6ProvenTypeNullable = savedProvNull
		f.v6ProvenTypeExact = savedProvExact
	}
	if f.tryBranchTableRuns(labels, def, ireg, emitCase) {
		return nil
	}
	if f.canBranchVector(labels, def) {
		f.emitBranchVector(labels, def, ireg, indexBounded && indexBound < n, emitCase)
		return nil
	}
	if brTableUseJump(labels, def, f.policy) {
		compactIDs, uniqueN, compactStubAt := f.brTableCompactPlan(labels, def)
		// Jump table (P7): bounds-check the index, then one indirect jump through
		// a table of stub offsets — O(1) dispatch instead of a cmp/jne chain.
		// The table base and target live in the backend scratch registers X16/X17
		// (IP0/IP1) — excluded from the allocatable file entirely — so no value or
		// pinned register is clobbered by the dispatch. The amd64 br_table RAX
		// hazard (materialize placing the index in the same reg used as the table
		// base, then the LEA overwriting it) therefore cannot arise here: ireg is an
		// owned value register and can never be X16/X17, so no relocation is needed.
		f.stats.peep("br-table-jump")
		if uint32(len(labels)) <= 0xFFF {
			f.a.CmpImm32(ireg, uint32(len(labels)))
		} else { // out of the 12-bit compare-immediate range: materialize + reg compare
			f.a.MovImm64(X16, uint64(uint32(len(labels)))) // X16 is reused as the table base below, after this compare
			f.a.CmpReg32(ireg, X16)
		}
		defSite := f.a.Bcond(condAE) // idx >= n → default (B.cond, imm19)
		adrSite := f.a.Adr(X16)      // X16 = &table (PC-relative ADR, patched)
		f.recordPCRelative(adrSite)
		if compactIDs {
			f.stats.peep("br-table-compact")
			f.a.LoadIdx(X17, X16, ireg, 0, 1, false, true) // X17 = target ID
			f.a.AddImm64(X16, X16, uint32(align4(len(labels))))
			f.a.AddShifted(X17, X16, X17, 2, false) // X17 = &branchVector[ID]
		} else {
			f.a.LdrswIdxUXTWShift2(X17, X16, ireg) // X17 = (i32)table[uint32(idx)]
			f.a.Add64(X17, X16, X17)               // target = table base + entry
		}
		f.a.Br(X17)
		tablePos := f.a.Len()
		f.a.PatchAdr(adrSite, tablePos)
		if compactIDs {
			for _, lbl := range labels {
				f.a.B = append(f.a.B, byte(compactStubAt[lbl]-1))
			}
			for len(f.a.B)&3 != 0 {
				f.a.B = append(f.a.B, 0)
			}
			vectorPos := f.a.Len()
			f.recordOpaqueData(tablePos, vectorPos)
			for range uniqueN {
				f.a.Branch()
			}
			for _, lbl := range labels {
				encodedID := compactStubAt[lbl]
				if encodedID <= 0 {
					continue
				}
				i := encodedID - 1
				p := f.a.Len()
				compactStubAt[lbl] = -p - 1
				f.patchBranch26(vectorPos+4*i, p)
				emitCase(lbl)
			}
			if encoded := compactStubAt[def]; encoded < 0 {
				f.patchBranch19(defSite, -encoded-1)
			} else {
				f.patchBranch19(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		// Reserve the zeroed offset table in one growth operation. Every entry
		// is patched after its target stub has been emitted.
		f.a.B = append(f.a.B, make([]byte, 4*len(labels))...)
		f.recordJumpTableData(tablePos, f.a.Len())
		if brTableSmallLabelsUnique(labels) {
			defIdx := -1
			for i, lbl := range labels {
				if lbl == def {
					defIdx = i
					break
				}
			}
			for i, lbl := range labels {
				p := f.a.Len()
				f.a.NoteBranchTarget(p)
				f.a.PatchU32(tablePos+4*i, uint32(p-tablePos))
				if i == defIdx {
					f.patchBranch19(defSite, p)
				}
				emitCase(lbl)
			}
			if defIdx < 0 {
				f.patchBranch19(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		// Branch labels are control-stack depths, so use one reusable dense scratch
		// table instead of allocating a hash map for every duplicate-heavy br_table.
		// Initialize only the labels used by this table; stale entries for other
		// depths are unreachable until a later table initializes them.
		sc := f.scratchState()
		stubAt := sc.brTableStubAt
		if cap(stubAt) < len(f.ctrl) {
			stubAt = make([]int, len(f.ctrl))
		} else {
			stubAt = stubAt[:len(f.ctrl)]
		}
		sc.brTableStubAt = stubAt
		for _, lbl := range labels {
			stubAt[lbl] = -1
		}
		stubAt[def] = -1
		stub := func(lbl uint32) int {
			if p := stubAt[lbl]; p >= 0 {
				return p
			}
			p := f.a.Len()
			stubAt[lbl] = p
			emitCase(lbl)
			return p
		}
		for i, lbl := range labels {
			p := stub(lbl)
			f.a.NoteBranchTarget(p)
			f.a.PatchU32(tablePos+4*i, uint32(p-tablePos))
		}
		if p := stubAt[def]; p >= 0 {
			f.patchBranch19(defSite, p)
		} else {
			f.patchBranch19(defSite, f.a.Len())
			emitCase(def)
		}
		f.unreachable = true
		return nil
	}
	for i, lbl := range labels {
		fi := len(f.ctrl) - 1 - int(lbl)
		fr := &f.ctrl[fi]
		emptyEdgeOK := !regResidentBrTable || fr.has(ctrlCallFreeRegion) || f.frameBranchState(fr).empty()
		if emptyEdgeOK && f.opt(optBranchFold) && !f.moduleEH && (!f.gcStructHelpers || f.gcDisableLegacyHandleCast) && len(f.customInstructions) == 0 &&
			(fr.kind == cfBlock || fr.kind == cfIf) && fr.branchArity() == 0 && !fr.has(ctrlRegMerge1) {
			// Reconciliation above made every local and operand canonical (or the
			// register-resident case accepts the current state with 0 stores). An
			// empty block edge has no taken-path work, so branch directly instead
			// of guarding an unconditional jump (and retaining its padding).
			if regResidentBrTable {
				f.restoreLocalStates(savedLocals)
				f.convergeBrTableCaseLocals(fr)
			} else {
				f.convergeBranchLocals(fr)
			}
			f.moveBranchValues(fr, d, 0)
			savedProvLocal := f.v6ProvenTypeLocal
			savedProvHeap := f.v6ProvenTypeHeap
			savedProvNull := f.v6ProvenTypeNullable
			savedProvExact := f.v6ProvenTypeExact
			savedStructBase := f.v6StructBaseLocal
			if brTagLocal != 0 && fi >= 0 && fi < 32 && brTableProvenSub[fi] > 0 {
				f.v6ProvenTypeLocal = brTagLocal
				f.v6ProvenTypeHeap = brTableProvenSub[fi] - 1
				f.v6ProvenTypeNullable = false
				f.v6ProvenTypeExact = true
			}
			if brStructBase != 0 && f.branchHandlerRecord(fi) < 0 {
				f.v6StructBaseLocal = brStructBase
			} else {
				f.v6StructBaseLocal = 0
			}
			if i == 0 {
				f.appendFrameEnd(fr, f.zeroBranch(ireg, false, true), true)
				fr.set(ctrlEndReachable, true)
			} else {
				f.a.CmpImm32(ireg, uint32(i))
				f.condBranchJump(fr, condE)
			}
			f.v6ProvenTypeLocal = savedProvLocal
			f.v6ProvenTypeHeap = savedProvHeap
			f.v6ProvenTypeNullable = savedProvNull
			f.v6ProvenTypeExact = savedProvExact
			f.v6StructBaseLocal = savedStructBase
			f.stats.peep("br-table-empty-edge")
			continue
		}
		f.a.CmpImm32(ireg, uint32(i)) // cmp ireg, i (i < brTableJumpMin, always fits imm12)
		skip := f.a.Bcond(condNE)
		emitCase(lbl)
		f.patchBranch19(skip, f.a.Len()) // `skip` is a B.cond (imm19)
	}
	emitCase(def)
	f.unreachable = true
	return nil
}

// opReturn is a branch to the function label: like br, its taken edge
// reinstalls the handler that was active at entry when it exits live tries.
func (f *fn) opReturn() error {
	if f.unreachable {
		return nil
	}
	if f.inlineRetFrame > 0 {
		// Inside an inlined control-flow callee: `return` exits the callee, not the
		// enclosing function — branch to its synthetic boundary frame (its `end`
		// merge), exactly like a br to that label.
		f.branchToFrame(f.inlineRetFrame)
		f.unreachable = true
		return nil
	}
	if f.singleRegResult {
		f.materializePendingTraps()
		f.placeSingleResult() // result straight to X0/V0; epilogue does not reload
		f.restoreBranchHandlers(0)
		f.appendReturnSite(f.a.Branch())
		f.unreachable = true
		return nil
	}
	fr := &f.ctrl[0]
	a, d := fr.resultN, f.depth()
	f.flush()
	f.moveBranchValues(fr, d, a)
	f.restoreBranchHandlers(0)
	f.appendReturnSite(f.a.Branch())
	f.unreachable = true
	return nil
}

// brTableCompactPlan returns a byte target-ID table plus a vector of unique
// direct-branch vector only when its exact bytes beat the dense i32 table. It is
// intentionally compaction-only: the compact form adds one predictable
// direct branch after the indirect dispatch.
func (f *fn) brTableCompactPlan(labels []uint32, def uint32) (bool, int, []int) {
	// The aligned target-ID table precedes the branch vector and is added with
	// an unshifted 12-bit immediate, so its offset must not exceed 4095.
	if !f.policy.CompactNative || align4(len(labels)) > 4095 {
		return false, 0, nil
	}
	var seen [4]uint64
	uniqueN := 0
	for _, lbl := range labels {
		if lbl >= 256 {
			return false, 0, nil
		}
		word, bit := lbl>>6, uint64(1)<<(lbl&63)
		if seen[word]&bit == 0 {
			seen[word] |= bit
			uniqueN++
		}
	}
	compactBytes := align4(len(labels)) + 4*uniqueN
	if compactBytes >= 4*len(labels) {
		return false, 0, nil
	}
	sc := f.scratchState()
	stubAt := sc.brTableStubAt
	if cap(stubAt) < len(f.ctrl) {
		stubAt = make([]int, len(f.ctrl))
	} else {
		stubAt = stubAt[:len(f.ctrl)]
	}
	sc.brTableStubAt = stubAt
	for _, lbl := range labels {
		stubAt[lbl] = 0
	}
	stubAt[def] = 0
	nextID := 0
	for _, lbl := range labels {
		if stubAt[lbl] != 0 {
			continue
		}
		nextID++
		stubAt[lbl] = nextID // ID + 1, reserving zero for unseen.
	}
	return true, uniqueN, stubAt
}

// brTableUseJump keeps the O(1) dispatch threshold for ordinary code, but the
// compaction path accounts for the exact fixed dispatch bytes and the
// minimum four-byte branch tail eliminated for every duplicate target. Case
// setup can only make sharing more profitable, so this bounded calculation
// never chooses a jump table that is larger than the linear form.
func brTableUseJump(labels []uint32, def uint32, policy CodegenPolicy) bool {
	if len(labels) < brTableJumpMin {
		return false
	}
	if !policy.CompactNative {
		return true
	}
	// At seven labels the fixed dispatch and table bytes break even with the
	// linear compares before any shared target tails are counted. Avoid scanning
	// the labels of larger tables: their decision is unconditional.
	if len(labels) >= 7 {
		return true
	}
	const jumpFixedBytes = 7 * 4 // cmp, b.cond, adr, lsl, ldr, add, br
	linearBytes := len(labels) * 2 * 4
	jumpBytes := jumpFixedBytes + len(labels)*4

	unique := 0
	for i, lbl := range labels {
		seen := false
		for _, prev := range labels[:i] {
			if prev == lbl {
				seen = true
				break
			}
		}
		if !seen {
			unique++
		}
	}
	defSeen := false
	for _, lbl := range labels {
		if lbl == def {
			defSeen = true
			break
		}
	}
	if !defSeen {
		unique++
	}
	duplicateTargets := len(labels) + 1 - unique
	jumpBytes -= duplicateTargets * 4 // every shared case has at least its branch tail
	return jumpBytes <= linearBytes
}

func brTableSmallLabelsUnique(labels []uint32) bool {
	// Keep the duplicate check bounded: larger tables use the map-backed path,
	// avoiding an O(n²) scan while still saving the map allocation for the small
	// unique jump tables that dominate compiler benchmarks and generated code.
	if len(labels) > 32 {
		return false
	}
	for i, lbl := range labels {
		for _, prev := range labels[:i] {
			if prev == lbl {
				return false
			}
		}
	}
	return true
}
