// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

func (f *fn) planLoopLocalLease(r *wasm.Reader) (loopLocalLease, bool) {
	var plan loopLocalLease
	if !loopLocalLeaseEnabled || !temporaryLoopLeaseEnabled || !callFreeLoopRegionEnabled ||
		f.intervalActive != 0 || f.depth() != 0 || int(f.loopLocalLeaseN) >= maxLoopLeaseDepth ||
		f.pureReduce != nil || f.dotLoop != nil || f.byteReduceLoop != nil ||
		f.loopInterruptible() || f.threadedMemory0 || f.moduleEH || f.preserveCallerPins ||
		len(f.customInstructions) != 0 ||
		f.inlineDepth != 0 || f.localBase != 0 ||
		f.loopLocalLeaseWork >= loopLocalLeaseWorkLimit {
		return plan, false
	}
	plan.temporary = true
	var cells [32]struct {
		local   uint16
		refs    uint16
		isFloat bool
		written bool
	}
	var lowSlots [64]uint8 // cell index plus one; zero is absent
	count := 0
	depth := 0
	structured := false
	hasBackedge := false
	peek := *r
	start := peek.Offset()
	var imm wasm.InstructionImmediate
	for n := 0; n < 1024 && peek.Offset()-start < 4096; n++ {
		if f.loopLocalLeaseWork >= loopLocalLeaseWorkLimit {
			return plan, false
		}
		f.loopLocalLeaseWork++
		op, err := peek.Byte()
		if err != nil {
			return plan, false
		}
		// Closing `end` of the loop body: finalize candidate selection if the
		// loop actually has a backedge and at least one hot unpinned local.
		if op == 0x0b && depth == 0 {
			if !hasBackedge {
				return plan, false
			}
			minimumRefs := uint16(2)
			if structured {
				minimumRefs = 3
			}
			if plan.hasCall || f.loopLocalLeaseN > 0 {
				minimumRefs = 5
				if structured {
					minimumRefs = 6
				}
			}
			gpCount := 0
			for gpCount < maxLoopLeaseGP {
				best := -1
				for i := 0; i < count; i++ {
					if cells[i].isFloat || f.locals[cells[i].local].reg != regNone {
						continue
					}
					if cells[i].refs >= minimumRefs && (best < 0 || cells[i].refs > cells[best].refs) {
						best = i
					}
				}
				if best < 0 {
					break
				}
				plan.local[plan.count] = cells[best].local
				plan.isFloat[plan.count] = false
				plan.written[plan.count] = cells[best].written
				plan.count++
				gpCount++
				cells[best].refs = 0
			}
			fpCount := 0
			for fpCount < maxLoopLeaseFP {
				best := -1
				for i := 0; i < count; i++ {
					if !cells[i].isFloat || f.locals[cells[i].local].reg != regNone {
						continue
					}
					if cells[i].refs >= minimumRefs && (best < 0 || cells[i].refs > cells[best].refs) {
						best = i
					}
				}
				if best < 0 {
					break
				}
				plan.local[plan.count] = cells[best].local
				plan.isFloat[plan.count] = true
				plan.written[plan.count] = cells[best].written
				plan.count++
				fpCount++
				cells[best].refs = 0
			}
			return plan, plan.count != 0
		}
		// Structured, call-free control does not invalidate a lease.
		// Track nesting so only the outer loop `end` closes this candidate; inner
		// branches continue to use the same local-to-register mapping and exits
		// publish homes via publishTemporaryLoopExit.
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			structured = true
			if b, ok := peek.Peek(); ok && (b == 0x63 || b == 0x64) {
				if _, err := peek.Byte(); err != nil {
					return plan, false
				}
			}
			if _, err := peek.I64(); err != nil {
				return plan, false
			}
			depth++
			continue
		case 0x05: // else
			if depth == 0 {
				return plan, false
			}
			continue
		case 0x0b: // nested end
			depth--
			continue
		case 0x0c, 0x0d: // br, br_if
			label, err := peek.U32()
			if err != nil {
				return plan, false
			}
			if int(label) == depth {
				hasBackedge = true
			} else if int(label) > depth {
				plan.hasEarlyExit = true
			}
			continue
		case 0x0e: // br_table
			structured = true
			cnt, err := peek.U32()
			if err != nil || cnt > 256 {
				return plan, false
			}
			for j := uint32(0); j <= cnt; j++ {
				label, err := peek.U32()
				if err != nil {
					return plan, false
				}
				if int(label) == depth {
					hasBackedge = true
				} else if int(label) > depth {
					plan.hasEarlyExit = true
				}
			}
			continue
		}
		// Admitted zero-immediate scalar integer & float operations.
		if op == 0x00 || op == 0x01 || op == 0x0f || op == 0x1a || op == 0x1b ||
			op >= 0x45 && op <= 0xbf ||
			op >= 0xc0 && op <= 0xc4 {
			continue
		}
		var x uint32
		switch {
		case op >= 0x20 && op <= 0x22:
			x, err = peek.U32()
		case op == 0x23 || op == 0x24: // global.get, global.set
			_, err = peek.U32()
		case op == 0x3f: // memory.size
			_, err = peek.U32()
		case op == 0x41:
			_, err = peek.I32()
		case op == 0x42:
			_, err = peek.I64()
		case op == 0x43:
			_, err = peek.Bytes(4)
		case op == 0x44:
			_, err = peek.Bytes(8)
		case op >= 0x28 && op <= 0x3e:
			if align, ok := peek.Peek(); ok && align < 64 {
				err = f.classifier.SkipScalarMemoryImmediate(&peek)
			} else {
				err = f.classifier.ClassifyInto(&peek, op, &imm)
				if err == nil && imm.MemIndex != 0 {
					return plan, false
				}
			}
		case op == 0xfc: // saturating float-to-int truncations
			var sub uint32
			sub, err = peek.U32()
			if err != nil || sub > 7 {
				return plan, false
			}
			continue
		case f.gcDisableLegacyHandleCast && op == 0xd0: // ref.null <heaptype>
			if b, ok := peek.Peek(); ok && b == 0x62 {
				if _, err = peek.Byte(); err != nil {
					return plan, false
				}
			}
			_, err = peek.I64()
		case f.gcDisableLegacyHandleCast && (op == 0xd1 || op == 0xd3 || op == 0xd4): // ref.is_null, ref.eq, ref.as_non_null
			continue
		case f.gcDisableLegacyHandleCast && (op == 0xd5 || op == 0xd6): // br_on_null, br_on_non_null
			var label uint32
			label, err = peek.U32()
			if err != nil {
				return plan, false
			}
			if int(label) == depth {
				hasBackedge = true
			} else if int(label) > depth {
				plan.hasEarlyExit = true
			}
			continue
		case f.gcDisableLegacyHandleCast && op == 0xfb:
			// Admit ONLY v6 GC ops proven to lower strictly inline without
			// callGCStructHelper / callHostSync (which would clobber leased
			// caller-saved registers without backedge reload!).
			var sub uint32
			sub, err = peek.U32()
			if err != nil {
				return plan, false
			}
			switch sub {
			case 2, 3, 4, 5: // struct.get, get_s, get_u, set
				tidx, err1 := peek.U32()
				if err1 != nil {
					return plan, false
				}
				fidx, err2 := peek.U32()
				if err2 != nil {
					return plan, false
				}
				off, sk, ok := f.v6StructFieldOffset(tidx, fidx)
				if !ok || sk == v6types.StorageV128 || off >= 16380 || (sub == 5 && v6types.IsTracedRef(sk)) {
					return plan, false
				}
			case 11, 12, 13, 14: // array.get, get_s, get_u, set
				tidx, err1 := peek.U32()
				if err1 != nil {
					return plan, false
				}
				layout, ok := f.gcTypeLayout(tidx, wasm.CompArray)
				if !ok {
					return plan, false
				}
				sk, ok := gcStorageToV6Storage(layout.ElemLayout.Storage)
				if !ok || sk == v6types.StorageV128 || (sub == 14 && v6types.IsTracedRef(sk)) {
					return plan, false
				}
			case 15, 26, 27, 28, 29, 30: // array.len, any/extern convert, i31 ops (always inline)
			case 20, 21, 22, 23: // ref.test[_null], ref.cast[_null]
				exact := false
				if b, ok := peek.Peek(); ok && b == 0x62 {
					exact = true
					if _, err = peek.Byte(); err != nil {
						return plan, false
					}
				}
				heap, err1 := peek.I64()
				if err1 != nil {
					return plan, false
				}
				if heap >= 0 {
					tidx := uint32(heap)
					st, ok := f.m.TypeSubType(tidx)
					if !ok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) || tidx > 4095 {
						return plan, false
					}
					if !st.Final && !exact {
						// Verify supertype depth fits in V6SuperDisplay.
						cur := st
						d := 0
						for len(cur.Supers) > 0 && d < gc.NativeInstanceViewV6SuperDisplayMaxDepth {
							next, nok := f.m.TypeSubType(cur.Supers[0].Index)
							if !nok {
								return plan, false
							}
							cur = next
							d++
						}
						if d >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
							return plan, false
						}
					}
				} else {
					switch heap {
					case -20, -19, -18, -17, -16, -15, -14, -13:
					default:
						return plan, false
					}
				}
			default:
				return plan, false
			}
			continue
		default:
			return plan, false
		}
		if err != nil {
			return plan, false
		}
		if op >= 0x20 && op <= 0x22 {
			if uint64(x) >= uint64(f.nLocals) || uint64(x) >= uint64(len(f.localType)) || x > 65535 {
				return plan, false
			}
			typ := f.localType[x]
			isFloat := typ == mtF32 || typ == mtF64
			if !isFloat && typ != mtI32 && typ != mtI64 {
				return plan, false
			}
			if !f.gcDisableLegacyHandleCast && f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(x) {
				// Never lease a GC-root local into a temporary loop register under legacy GC.
				if f.locals[x].reg != regNone && f.locals[x].pinSlot != unpinnedSlot {
					plan.usedPinsMask |= 1 << f.locals[x].pinSlot
				}
				continue
			}
			if f.locals[x].reg != regNone {
				if f.locals[x].pinSlot != unpinnedSlot {
					plan.usedPinsMask |= 1 << f.locals[x].pinSlot
				}
				continue
			}
			i := count
			if x < uint32(len(lowSlots)) {
				if slot := lowSlots[x]; slot != 0 {
					i = int(slot - 1)
				}
			} else {
				i = 0
				for i < count && cells[i].local != uint16(x) {
					i++
				}
			}
			if i == count {
				if count == len(cells) {
					continue
				}
				cells[i].local = uint16(x)
				cells[i].isFloat = isFloat
				if x < uint32(len(lowSlots)) {
					lowSlots[x] = uint8(i + 1)
				}
				count++
			}
			cells[i].refs++
			if op == 0x21 || op == 0x22 {
				cells[i].written = true
			}
		}
	}
	return plan, false
}

func (f *fn) beginLoopLocalLease(r *wasm.Reader, fr *ctrlFrame) {
	if fr.paramN != 0 || fr.resultN > 1 {
		return
	}
	plan, ok := f.planLoopLocalLease(r)
	if !ok {
		return
	}
	// Reserve through the existing allocator masks; never displace a live
	// operand, immutable constant, memory base, global, or other reservation.
	gpRegs := [...]Reg{X19, X20, X21, X22, X23, X24, X25, X27, X8, X10, X11, X12, X13, X14, X15, X2, X3, X4, X5, X6, X7}
	fpRegs := [...]Reg{31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 14, 13, 12, 11, 10, 9, 8}

	gpFloor := 6
	fpFloor := 6
	if f.loopLocalLeaseN > 0 || plan.hasCall {
		gpFloor = 8
		fpFloor = 8
	}
	freeGP := 0
	for _, r := range gpAlloc {
		if !f.pinned.has(r) && !f.reserved.has(r) && !f.pinnedLocalMask.has(r) && f.regUser[r] == nilNodeID &&
			(!plan.hasCall || !plan.callClobGP.has(r)) &&
			!(f.calleeSavedABI && f.calleeSavedGPMask.has(r) && !f.calleeSaveGP.has(r)) {
			freeGP++
		}
	}
	gpBudget := 0
	if freeGP > gpFloor {
		gpBudget = freeGP - gpFloor
		if gpBudget > maxLoopLeaseGP {
			gpBudget = maxLoopLeaseGP
		}
	}

	fpBlocked := f.fpinned.union(f.fpinnedLocalMask).union(f.freserved).union(f.fconstMask())
	if f.calleeSavedABI {
		fpBlocked = fpBlocked.union(f.calleeSavedFPMask &^ f.calleeSaveFP)
	}
	if plan.hasCall {
		fpBlocked = fpBlocked.union(plan.callClobFP)
	}
	freeFP := 0
	for _, r := range fpAllocRegs {
		if !fpBlocked.has(r) && f.fregUser[r] == nilNodeID {
			freeFP++
		}
	}
	fpBudget := 0
	if freeFP > fpFloor {
		fpBudget = freeFP - fpFloor
		if fpBudget > maxLoopLeaseFP {
			fpBudget = maxLoopLeaseFP
		}
	}

	// Build list of lendable outer pins (Use-Gap Lending: LiveIn(C) \ UsedIn(C)).
	// When the loop has no early exits (!plan.hasEarlyExit), ANY unused whole-function
	// pin can be safely saved before the loop and reloaded at loop end (1 STR + 1 LDR
	// outside the loop), giving every inner loop its own full GP+FP register file!
	var lendGP [maxLoopLeaseGP]uint16
	var lendFP [maxLoopLeaseFP]uint16
	nLendGP, nLendFP := 0, 0
	isTempLeased := func(loc int) bool {
		for k := 0; k < int(f.loopLocalLeaseN); k++ {
			p := &f.loopLocalLeaseStack[k]
			for j := 0; j < int(p.count); j++ {
				if int(p.local[j]) == loc {
					return true
				}
			}
		}
		return false
	}
	if !plan.hasCall && !plan.hasEarlyExit && fr.resultN == 0 && !f.moduleEH && f.pinSlotMask != 0 {
		for m := f.pinSlotMask; m != 0; m &= m - 1 {
			slot := bits.TrailingZeros64(m)
			if plan.usedPinsMask&(1<<uint(slot)) != 0 {
				continue // outer pin IS used inside this loop
			}
			outer := int(f.pinnedLocals[slot])
			if isTempLeased(outer) {
				continue
			}
			d := f.locals[outer]
			if d.reg == regNone || d.state == lsConstZero || f.localType[outer] == mtV128 {
				continue
			}
			if f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(outer)) {
				continue
			}
			if d.isFloat {
				if (d.reg == mergeFReg && f.regMerge) || f.fpinned.has(d.reg) || f.fregUser[d.reg] != nilNodeID {
					continue
				}
			} else {
				if (d.reg == mergeReg && f.regMerge) || f.pinned.has(d.reg) || f.regUser[d.reg] != nilNodeID {
					continue
				}
			}
			if d.isFloat {
				if nLendFP < len(lendFP) {
					lendFP[nLendFP] = uint16(outer)
					nLendFP++
				}
			} else {
				if nLendGP < len(lendGP) {
					lendGP[nLendGP] = uint16(outer)
					nLendGP++
				}
			}
		}
	}

	slotBudget := packedLocStateCapacity - bits.OnesCount64(f.pinSlotMask|f.hiddenPinSlotMask)
	if slotBudget <= 0 {
		return
	}

	gpIdx := 0
	fpIdx := 0
	lendGPIdx := 0
	lendFPIdx := 0
	out := 0
	for i := 0; i < int(plan.count) && out < slotBudget; i++ {
		if plan.isFloat[i] {
			var reg Reg = regNone
			lentOuter := noLentOuter
			if fpBudget > 0 {
				for gpOrFp := fpIdx; gpOrFp < len(fpRegs); gpOrFp++ {
					cand := fpRegs[gpOrFp]
					if cand == mergeFReg && (f.regMerge || fr.resultN != 0) {
						continue
					}
					if fpBlocked.has(cand) || f.fregUser[cand] != nilNodeID {
						continue
					}
					reg = cand
					fpIdx = gpOrFp + 1
					break
				}
			}
			if reg != regNone {
				fpBlocked = fpBlocked.add(reg)
				fpBudget--
			} else if lendFPIdx < nLendFP {
				lentOuter = lendFP[lendFPIdx]
				lendFPIdx++
				reg = f.locals[lentOuter].reg
			} else {
				continue
			}
			plan.local[out] = plan.local[i]
			plan.reg[out] = reg
			plan.isFloat[out] = true
			plan.written[out] = plan.written[i]
			plan.lentOuter[out] = lentOuter
			out++
		} else {
			var reg Reg = regNone
			lentOuter := noLentOuter
			if gpBudget > 0 {
				for k := gpIdx; k < len(gpRegs); k++ {
					cand := gpRegs[k]
					if cand == mergeReg && (f.regMerge || fr.resultN != 0) {
						continue
					}
					if f.pinned.has(cand) || f.reserved.has(cand) || f.pinnedLocalMask.has(cand) || f.regUser[cand] != nilNodeID ||
						(f.gcDisableLegacyHandleCast && (cand == X14 || cand == X15)) ||
						(plan.hasCall && plan.callClobGP.has(cand)) ||
						(f.calleeSavedABI && f.calleeSavedGPMask.has(cand) && !f.calleeSaveGP.has(cand)) {
						continue
					}
					reg = cand
					gpIdx = k + 1
					break
				}
			}
			if reg != regNone {
				gpBudget--
			} else if lendGPIdx < nLendGP {
				lentOuter = lendGP[lendGPIdx]
				lendGPIdx++
				reg = f.locals[lentOuter].reg
			} else {
				continue
			}
			plan.local[out] = plan.local[i]
			plan.reg[out] = reg
			plan.isFloat[out] = false
			plan.written[out] = plan.written[i]
			plan.lentOuter[out] = lentOuter
			out++
		}
	}
	if out == 0 {
		return
	}
	plan.count = uint8(out)
	plan.depth = uint32(len(f.ctrl) + 1)
	for i := 0; i < out; i++ {
		x, reg, isFloat := int(plan.local[i]), plan.reg[i], plan.isFloat[i]
		outer := plan.lentOuter[i]
		if outer != noLentOuter {
			// Save outer pin once if dirty (0 stores if lsStackReg or lsMem).
			plan.lentOuterState[i] = f.locals[outer].state
			if f.locals[outer].state == lsReg || (!f.usesCalls && f.locals[outer].state != lsMem) {
				f.storeLocalReg(int(outer), reg, isFloat)
			}
			f.locals[outer].state = lsMem
			f.stats.peep("use-gap-lend-outer-pin")
		}
		zero := f.locals[x].state == lsConstZero
		if zero {
			plan.written[i] = true
		}
		f.setLocalPin(x, reg, isFloat)
		if outer != noLentOuter {
			// Hide outer's pinSlot AFTER setLocalPin allocates a distinct slot
			// for x, and mark it in hiddenPinSlotMask so subsequent setLocalPin
			// calls cannot reuse and overwrite f.pinnedLocals[outerSlot].
			if outerSlot := f.locals[outer].pinSlot; outerSlot != unpinnedSlot {
				f.pinSlotMask &^= 1 << outerSlot
				f.hiddenPinSlotMask |= 1 << outerSlot
			}
		}
		if zero {
			f.materializeZeroLocal(x, false)
			f.locals[x].state = lsReg
		} else {
			f.loadLocalReg(x, reg, isFloat)
			if plan.written[i] {
				f.locals[x].state = lsReg
			} else {
				f.locals[x].state = lsStackReg
			}
		}
	}
	f.loopLocalLeaseStack[f.loopLocalLeaseN] = plan
	f.loopLocalLeaseN++
	if !plan.hasCall {
		fr.set(ctrlLoopCallFree, true)
		f.stats.peep("temporary-loop-local-lease")
	} else {
		f.setFrameEntryState(fr, f.packLocalStates())
		f.stats.peep("calling-loop-local-lease")
	}
}

func (f *fn) finishLoopLocalLease(depth int) {
	if f.loopLocalLeaseN == 0 {
		return
	}
	plan := f.loopLocalLeaseStack[f.loopLocalLeaseN-1]
	if plan.depth != uint32(depth) {
		return
	}
	// opEnd has flushed pending roots on normal fallthrough. Early taken
	// exits already published these homes through branch convergence.
	for i := 0; i < int(plan.count); i++ {
		x, reg, isFloat := int(plan.local[i]), plan.reg[i], plan.isFloat[i]
		if !f.unreachable && plan.written[i] {
			if plan.hasCall && f.locals[x].state == lsMem {
				// Already coherent in memory.
			} else {
				f.storeLocalReg(x, reg, isFloat)
			}
		}
		f.clearLocalPin(x)
		f.locals[x].state = lsMem
		if outer := plan.lentOuter[i]; outer != noLentOuter {
			// Restore outer pinSlot and physical ownership mask; reload outer
			// from its home if the enclosing scope expects it resident.
			if outerSlot := f.locals[outer].pinSlot; outerSlot != unpinnedSlot {
				f.hiddenPinSlotMask &^= 1 << outerSlot
				f.pinSlotMask |= 1 << outerSlot
			}
			if isFloat {
				f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
			} else {
				f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
			}
			prevState := plan.lentOuterState[i]
			if !f.unreachable && (!f.usesCalls || prevState == lsReg || prevState == lsStackReg) {
				f.loadLocalReg(int(outer), reg, isFloat)
				if f.usesCalls {
					f.locals[outer].state = lsStackReg
				} else {
					f.locals[outer].state = lsReg
				}
			} else {
				f.locals[outer].state = lsMem
			}
		}
	}
	f.loopLocalLeaseN--
	f.loopLocalLeaseStack[f.loopLocalLeaseN] = loopLocalLease{}
}

// Temporary loop pins have source homes at every exit to an enclosing frame.
// Local mappings are restored when the lexical loop ends. Emission through the
// ordinary branch convergence lets conditional exits move these stores into
// their existing cold edges, without changing the fallthrough register values.
func (f *fn) publishTemporaryLoopExit(fr *ctrlFrame) {
	for k := int(f.loopLocalLeaseN) - 1; k >= 0; k-- {
		p := f.loopLocalLeaseStack[k]
		if !p.temporary || p.depth == 0 || int(p.depth) > len(f.ctrl) {
			continue
		}
		// The lease remains valid for the loop itself and every nested target.
		// Publish only when the branch actually leaves the leased region.
		inside := false
		for i := int(p.depth) - 1; i < len(f.ctrl); i++ {
			if fr == &f.ctrl[i] {
				inside = true
				break
			}
		}
		if inside {
			return
		}
		for i := 0; i < int(p.count); i++ {
			x := int(p.local[i])
			if p.written[i] && !(p.hasCall && f.locals[x].state == lsMem) {
				f.storeLocalReg(x, p.reg[i], p.isFloat[i])
				// Both locations now hold the source value. Ordinary convergence can
				// reuse this publication; a cold edge restores the hot state snapshot.
				f.locals[x].state = lsStackReg
			}
			if outer := p.lentOuter[i]; outer != noLentOuter && fr.kind != cfFunc && !f.frameLocalsDie(fr) {
				prevState := p.lentOuterState[i]
				if !f.usesCalls || prevState == lsReg || prevState == lsStackReg {
					f.loadLocalReg(int(outer), p.reg[i], p.isFloat[i])
				}
			}
		}
	}
}
