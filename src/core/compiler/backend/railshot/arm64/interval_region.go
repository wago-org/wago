// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var wideReusePinsEnabled = os.Getenv("WAGO_ARM64_NO_WIDE_REUSE_PINS") != "1" && os.Getenv("WAGO_ARM64_EXPERIMENT_WIDE_REUSE_PINS") != "0"

var intervalCallRegionsEnabled = os.Getenv("WAGO_ARM64_NO_INTERVAL_CALL_REGIONS") != "1" && os.Getenv("WAGO_ARM64_EXPERIMENT_INTERVAL_CALL_REGIONS") != "0"

var intervalControlsEnabled = os.Getenv("WAGO_ARM64_INTERVAL_CONTROLS") != "0"

var intervalWritebackCostEnabled = os.Getenv("WAGO_ARM64_NO_INTERVAL_WRITEBACK_COST") != "1"

const (
	noIntervalEvent   = ^uint32(0)
	intervalEventKill = uint32(1 << 15)
)

// Region bodies are bounded at 16 KiB. Offsets fit below bit 15, and
// there is at most one event per opcode, so event links fit in uint16 too.
type intervalLocalEvent struct {
	pos  uint16
	next uint16
}

const (
	minIntervalRegionBody        = 128
	minIntervalRegionLocals      = 32
	maxIntervalRegionBody        = 16 << 10
	maxIntervalRegionLocals      = 256
	maxIntervalRegionRegs        = 19
	intervalRegionTransientFloor = 3
)

func intervalRegionRegLimit(reserved regMask) int {
	return intervalRegionRegLimitWithFloor(reserved, intervalRegionTransientFloor)
}

func intervalRegionRegLimitWithFloor(reserved regMask, floor int) int {
	available := 0
	for _, reg := range intervalRegionOrder {
		if !reserved.has(reg) {
			available++
		}
	}
	limit := available - floor
	if limit < 0 {
		return 0
	}
	if limit > maxIntervalRegionRegs {
		return maxIntervalRegionRegs
	}
	return limit
}

var intervalRegionOrder = [...]Reg{
	X19, X20, X21, X22, X23, X24, X25, X27,
	X9, X10, X11, X12, X13, X14, X15, X8,
	X7, X6, X5, X4, X3, X2,
}

func intervalRegionHintStorageEligible(enabled bool, bodyLen, nLocals int, moduleEH bool) bool {
	return enabled && !moduleEH &&
		bodyLen >= minIntervalRegionBody && bodyLen <= maxIntervalRegionBody &&
		nLocals >= minIntervalRegionLocals && nLocals <= maxIntervalRegionLocals
}

// prepareIntervalRegion discovers profitable integer-local lifetimes in bounded
// functions. Control edges and admitted call/helper barriers canonicalize state
// and bound
// next-use proofs. Final-read transfers require a whole straight-line body.
// Worker scratch is capped by body and local counts.
func (f *fn) prepareIntervalRegion(body []byte, hints *funcHintView) bool {
	if !intervalRegionHintStorageEligible(f.opt(optIntervalRegionPins), len(body), f.nLocals, f.moduleEH) ||
		len(hints.localScore) != f.nLocals || len(hints.localLastGet) != f.nLocals {
		return false
	}

	kept := 0
	for x := 0; x < f.nLocals; x++ {
		if (f.localType[x] == mtI32 || f.localType[x] == mtI64) && hints.localLastGet[x] != 0 && localHotness(hints.localScore[x]) >= 2 {
			kept++
		}
	}
	if kept == 0 {
		return false
	}
	f.intervalLast, f.intervalScore = hints.localLastGet, hints.localScore
	f.intervalCalls = f.opt(optIntervalCallRegions) && hints.flags.has(hintHasCall)
	f.intervalControl = hints.flags.has(hintHasControlFlow) || f.intervalCalls
	// Wide local tables primarily use regional residency, even with up to four
	// wide-reuse pins. Keep the cheaper score policy for narrow functions whose
	// permanent pins already retain the hottest locals.
	f.intervalNext = f.opt(optIntervalNextUse) && !hints.flags.has(hintModuleSIMD) && (!f.intervalControl || f.nLocals > 64 || f.intervalCalls)
	if f.intervalNext {
		f.prepareIntervalEvents(body, hints.localEventCount(), f.intervalCalls)
	}
	f.intervalRegLimit = f.currentIntervalRegLimit()
	for i := range f.intervalOwner {
		f.intervalOwner[i] = -1
	}
	f.stats.peep("interval-region")
	f.noteResidencyCandidates(kept)
	return true
}

func resizeIntervalIndexScratch(buf []uint32, n int) []uint32 {
	if cap(buf) < n {
		buf = make([]uint32, n)
	} else {
		buf = buf[:n]
	}
	for i := range buf {
		buf[i] = noIntervalEvent
	}
	return buf
}

func (f *fn) intervalEligible(x int) bool {
	return x >= 0 && x < len(f.intervalLast) && f.intervalLast[x] != 0 &&
		localHotness(f.intervalScore[x]) >= 2 &&
		(f.localType[x] == mtI32 || f.localType[x] == mtI64)
}

// prepareIntervalEvents builds one intrusive source-ordered access list per
// eligible local. Victim selection advances a monotonic cursor instead of
// repeatedly decoding the rest of the function.
func (f *fn) prepareIntervalEvents(body []byte, reserve int, callBoundaries bool) {
	f.wideReuseScore = nil
	if len(body) > maxIntervalRegionBody {
		f.intervalEvents, f.intervalHead = nil, nil
		return
	}
	events := f.scratchState().tmpIntervalEvents[:0]
	if cap(events) < reserve {
		events = make([]intervalLocalEvent, 0, reserve)
	}
	index := resizeIntervalIndexScratch(f.scratchState().tmpIntervalIndex, 2*(f.nLocals+1))
	head, tail := index[:f.nLocals+1], index[f.nLocals+1:]
	appendEvent := func(x int, pos uint32) {
		i := uint32(len(events))
		events = append(events, intervalLocalEvent{pos: uint16(pos), next: ^uint16(0)})
		if tail[x] == noIntervalEvent {
			head[x] = i
		} else {
			events[tail[x]].next = uint16(i)
		}
		tail[x] = i
	}
	// Charge a permanent pin for its definitions and credit loop-weighted
	// reads. Repeated-use inner values can repay the occupied register;
	// one-use temporaries receive no credit. Reuse the existing event decode
	// and worker scratch instead of another pass or a retained module sidecar.
	reusePins := f.nLocals > 64 && !f.intervalCalls && f.opt(optWideReusePins)
	var reads, writes, loopAtDepth []uint32
	if reusePins {
		const maxControlDepth = 256
		n := 2*f.nLocals + maxControlDepth
		if cap(f.scratchState().tmpWideTraffic) < n {
			f.scratchState().tmpWideTraffic = make([]uint32, n)
		} else {
			f.scratchState().tmpWideTraffic = f.scratchState().tmpWideTraffic[:n]
			clear(f.scratchState().tmpWideTraffic)
		}
		reads = f.scratchState().tmpWideTraffic[:f.nLocals]
		writes = f.scratchState().tmpWideTraffic[f.nLocals : 2*f.nLocals]
		loopAtDepth = f.scratchState().tmpWideTraffic[2*f.nLocals:]
	}
	controlDepth, loopDepth, traffic := 0, 0, uint32(1)
	r := wasm.ReaderFrom(body)
scan:
	for r.HasNext() {
		pos := uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			reusePins = false
			break
		}
		if reusePins {
			switch op {
			case 0x02, 0x03, 0x04, 0x1f:
				if controlDepth == len(loopAtDepth) {
					reusePins = false
				} else {
					loopAtDepth[controlDepth] = 0
					if op == 0x03 {
						loopAtDepth[controlDepth] = 1
					}
					controlDepth++
					if op == 0x03 {
						loopDepth++
						if loopDepth <= maxLoopWeightDepth {
							traffic *= loopWeightFactor
						}
						if loopDepth > 255 {
							reusePins = false
						}
					}
				}
			case 0x0b:
				if controlDepth > 0 {
					controlDepth--
					if loopAtDepth[controlDepth] != 0 {
						if loopDepth <= maxLoopWeightDepth {
							traffic /= loopWeightFactor
						}
						loopDepth--
					}
				}
			}
		}
		if f.intervalControl {
			if intervalRegionBoundary(op, callBoundaries) {
				appendEvent(f.nLocals, pos)
			}
		}
		kill := false
		switch op {
		case 0x20: // local.get
		case 0x21, 0x22: // local.set / local.tee
			kill = true
		default:
			if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
				continue
			}
			// The access list needs positions only. Avoid a second decoder call
			// and zeroed operand record for common scalar immediates.
			var err error
			switch op {
			case 0x41:
				_, err = r.I32()
			case 0x42:
				_, err = r.I64()
			case 0x43:
				_, err = r.Bytes(4)
			case 0x44:
				_, err = r.Bytes(8)
			case 0x08, 0x0c, 0x0d, 0x10, 0x12, 0x14, 0x15, 0x23, 0x24, 0x25, 0x26, 0xd2, 0xd5, 0xd6:
				_, err = r.U32()
			default:
				var imm wasm.InstructionImmediate
				err = f.classifier.ClassifyInto(&r, op, &imm)
			}
			if err != nil {
				events = events[:0]
				reusePins = false
				break scan
			}
			continue
		}
		idx, err := r.U32()
		if err != nil || uint64(idx) >= uint64(f.nLocals) {
			events = events[:0]
			reusePins = false
			break
		}
		x := int(idx)
		if reusePins {
			if kill {
				writes[x] = saturatingWideTraffic(writes[x], traffic)
			} else if loopDepth != 0 {
				reads[x] = saturatingWideTraffic(reads[x], traffic)
			}
		}
		if !f.intervalEligible(x) {
			continue
		}
		if kill {
			pos |= intervalEventKill
		}
		appendEvent(x, pos)
	}
	if reusePins {
		for x := 0; x < f.nLocals; x++ {
			if reads[x] > writes[x] {
				reads[x] -= writes[x]
			} else {
				reads[x] = 0
			}
		}
		f.wideReuseScore = reads
	}
	f.scratchState().tmpIntervalEvents, f.scratchState().tmpIntervalIndex = events, index
	if len(events) != 0 {
		f.intervalEvents, f.intervalHead = events, head
	}
}

func (f *fn) noteResidencyEvents(hints *funcHintView) {
	if !diagnosticsEnabled || f.stats == nil {
		return
	}
	f.stats.Residency.Events = hints.localEventCount()
	f.stats.Residency.Shadow = hints.residencyShadow
	if hints.localEventOverflowed() {
		f.stats.Residency.EventOverflows = 1
	}
}

// activateIntervalLocal restores an assigned regional local when a register is
// free. A busy file is left to ordinary lowering; spilling merely to recreate
// the cache would defeat its purpose.
func (f *fn) activateIntervalLocal(x, pos int, load bool) {
	if x < 0 || x >= len(f.intervalLast) || f.intervalLast[x] == 0 || localHotness(f.intervalScore[x]) < 2 ||
		(f.localType[x] != mtI32 && f.localType[x] != mtI64) || uint32(pos) > f.intervalLast[x] || f.locals[x].reg != regNone {
		return
	}
	if f.intervalControl && f.nextUsePolicy() {
		next, dead := f.nextIntervalLocalAccess(x)
		boundary, _ := f.nextIntervalEvent(f.nLocals)
		if dead || next >= boundary {
			return
		}
	}
	reg := f.claimIntervalReg(x)
	if reg == regNone {
		f.noteResidencyPressureMiss()
		return
	}
	f.invalidateGlobalsCache()
	f.invalidateStoreForward()
	if load {
		f.ld64(reg, SP, f.localOff(x))
		f.locals[x].state = lsStackReg
	}
	f.locals[x].reg = reg
	f.intervalOwner[reg] = x
	f.intervalActive++
	f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
	f.stats.peep("interval-region-reactivate")
	f.noteResidencyActivation(load)
}

func (f *fn) claimIntervalReg(x int) Reg {
	if f.intervalActive < f.intervalRegLimit {
		for _, reg := range intervalRegionOrder {
			if !f.reserved.has(reg) && !f.pinned.has(reg) && !f.pinnedLocalMask.has(reg) &&
				f.regUser[reg] == nilNodeID && f.intervalOwner[reg] < 0 {
				return reg
			}
		}
		return regNone
	}
	scoreLimit := int(localHotness(f.intervalScore[x]))
	if f.nextUsePolicy() {
		scoreLimit = int(^uint(0) >> 1)
	}
	return f.evictIntervalLocalBelow(0, scoreLimit)
}

// takeFinalIntervalGet transfers a dying local's register directly to the
// operand stack. Older borrowed references are realized before ownership moves.
func (f *fn) takeFinalIntervalGet(x, pos int) (Reg, bool) {
	if f.intervalControl || x < 0 || x >= len(f.intervalLast) || f.intervalLast[x] != uint32(pos) || f.locals[x].reg == regNone {
		return regNone, false
	}
	f.realizeLocalRefs(x, nil)
	reg := f.locals[x].reg
	f.locals[x].reg = regNone
	f.locals[x].state = lsMem
	f.intervalOwner[reg] = -1
	f.intervalActive--
	f.pinnedLocalMask = f.pinnedLocalMask.remove(reg)
	if diagnosticsEnabled && f.stats != nil {
		f.stats.Residency.FinalTransfers++
	}
	return reg, true
}

func (f *fn) evictIntervalLocal(avoid regMask) Reg {
	return f.evictIntervalLocalBelow(avoid, int(^uint(0)>>1))
}

func (f *fn) evictIntervalLocalBelow(avoid regMask, scoreLimit int) Reg {
	if len(f.intervalLast) == 0 {
		return regNone
	}
	best, bestScore := -1, int(^uint(0)>>1)
	bestNext, bestDead := uint32(0), false
	borrowed := f.intervalBorrowedRegs()
	for reg, x := range f.intervalOwner {
		if x < 0 || avoid.has(Reg(reg)) || f.pinned.has(Reg(reg)) || borrowed.has(Reg(reg)) {
			continue
		}
		score := int(localHotness(f.intervalScore[x]))
		if score >= scoreLimit {
			continue
		}
		if f.nextUsePolicy() {
			next, dead := f.nextIntervalLocalAccess(x)
			// A clean victim costs one reload; a dirty victim also needs a
			// writeback. In a whole straight-line region, compare reuse distance
			// per memory operation instead of treating those costs equally.
			if intervalWritebackCostEnabled && !f.intervalControl && !dead && f.wasmPC >= f.tracePCBase {
				current := uint32(f.wasmPC - f.tracePCBase)
				if next > current && next <= maxIntervalRegionBody {
					next = (next - current) * 2
					if f.locals[x].state == lsReg {
						next /= 2
					}
				}
			}
			if best < 0 || dead && !bestDead || dead == bestDead && next > bestNext ||
				dead == bestDead && next == bestNext && score < bestScore {
				best, bestScore, bestNext, bestDead = x, score, next, dead
			}
		} else if score < bestScore {
			best, bestScore = x, score
		}
	}
	if best < 0 {
		return regNone
	}
	reg := f.locals[best].reg
	if f.locals[best].state == lsReg && !bestDead {
		f.st64(SP, f.localOff(best), reg)
		if diagnosticsEnabled && f.stats != nil {
			f.stats.Residency.DirtyWritebacks++
		}
	}
	if bestDead {
		f.stats.peep("interval-dead-store-elide")
	}
	if !f.nextUsePolicy() {
		f.demoteIntervalLocalRefs(best)
	}
	f.locals[best].reg = regNone
	f.locals[best].state = lsMem
	f.intervalOwner[reg] = -1
	f.intervalActive--
	f.pinnedLocalMask = f.pinnedLocalMask.remove(reg)
	f.stats.peep("interval-region-evict")
	if diagnosticsEnabled && f.stats != nil {
		f.stats.Residency.Evictions++
	}
	return reg
}

func (f *fn) nextUsePolicy() bool {
	return f.intervalNext && len(f.intervalEvents) != 0
}

// A control edge ends the proof region. Reads and overwrites beyond it cannot
// establish liveness or dead stores on the current path.
func (f *fn) nextIntervalLocalAccess(x int) (next uint32, dead bool) {
	next, dead = f.nextIntervalEvent(x)
	if f.intervalControl {
		boundary, _ := f.nextIntervalEvent(f.nLocals)
		if next >= boundary {
			return boundary, false
		}
	}
	return next, dead
}

func (f *fn) nextIntervalEvent(x int) (next uint32, dead bool) {
	if f.wasmPC < f.tracePCBase || x < 0 || x >= len(f.intervalHead) {
		return 0, false
	}
	current := uint32(f.wasmPC - f.tracePCBase)
	head, events := f.intervalHead, f.intervalEvents
	// uint32 links extend losslessly to the native 64-bit int. Comparing the
	// actual slice length lets Go prove the following accesses are in bounds.
	// Both terminal values (all-one uint32/uint16) exceed the bounded list.
	i := int(head[x])
	for i < len(events) {
		e := events[i]
		if uint32(e.pos)&^intervalEventKill > current {
			break
		}
		i = int(e.next)
	}
	head[x] = uint32(i)
	if i >= len(events) {
		return noIntervalEvent, true
	}
	e := events[i]
	return uint32(e.pos) &^ intervalEventKill, uint32(e.pos)&intervalEventKill != 0
}

func (f *fn) noteResidencyCandidates(n int) {
	if diagnosticsEnabled && f.stats != nil {
		f.stats.Residency.Candidates += n
	}
}

func (f *fn) noteResidencyPressureMiss() {
	if diagnosticsEnabled && f.stats != nil {
		f.stats.Residency.PressureMisses++
	}
}

func (f *fn) noteResidencyActivation(load bool) {
	if !diagnosticsEnabled || f.stats == nil {
		return
	}
	r := &f.stats.Residency
	r.Activations++
	if load {
		r.ActivationLoads++
	}
	if f.intervalActive > r.MaxActive {
		r.MaxActive = f.intervalActive
	}
}

func (f *fn) intervalBorrowedRegs() regMask {
	var borrowed regMask
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() != ekValue {
			continue
		}
		x := -1
		switch e.st.kind {
		case stLocalReg:
			x = e.st.index()
		case stMemRef:
			x = e.st.memBorrow()
		}
		if x >= 0 && x < len(f.locals) {
			if reg := f.locals[x].reg; reg != regNone {
				borrowed = borrowed.add(reg)
			}
		}
	}
	return borrowed
}

func (f *fn) intervalLocalHasMemBorrow(x int) bool {
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stMemRef && e.st.memBorrow() == x {
			return true
		}
	}
	return false
}

func (f *fn) demoteIntervalLocalRefs(x int) {
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && e.st.kind == stLocalReg && e.st.aux == uint32(x) {
			e.st.kind = stLocalRef
			e.st.reg = regNone
		}
	}
}

// Dynamic residency is local to one native straight-line region. Canonicalize
// every local and operand before a control edge, so all predecessors agree.
func (f *fn) clearIntervalControlRegion() {
	f.canonicalizeIntervalControlRegion(nil)
}

func (f *fn) canonicalizeIntervalControlRegion(condition *elem) {
	if !f.intervalControl || f.intervalActive == 0 {
		return
	}
	// wasmPC already points at this edge. Looking ahead during flush could
	// mistake an overwrite on the fallthrough path for a dead value on both
	// paths. Save operands and dirty locals before resuming next-use proofs.
	next := f.intervalNext
	f.intervalNext = false
	if condition == nil {
		f.flush()
	} else {
		f.flushBelow(condition)
	}
	for reg, x := range f.intervalOwner {
		if x < 0 {
			continue
		}
		if f.locals[x].state == lsReg {
			f.st64(SP, f.localOff(x), Reg(reg))
		}
		f.demoteIntervalLocalRefs(x)
		f.locals[x].reg = regNone
		f.locals[x].state = lsMem
		f.intervalOwner[reg] = -1
		f.pinnedLocalMask = f.pinnedLocalMask.remove(Reg(reg))
	}
	f.intervalActive = 0
	f.intervalNext = next
}

// Call-making regions must leave all homes current before native callees or
// fixed-scratch bulk helpers. Prefix boundaries intentionally include harmless
// suboperations so admission does not depend on a helper's current lowering.
func intervalRegionBoundary(op byte, calls bool) bool {
	switch op {
	case 0x02, 0x03, 0x04, 0x05, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0xd5, 0xd6:
		return true
	case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x40, 0xfb, 0xfc:
		return calls
	}
	return false
}

// Call-making regions detach borrowed operands for ABI-safe evaluation. Keep
// the same seven-register transient allowance used by constant leases so this
// cache does not turn those detached values into temporary stack traffic.
func (f *fn) currentIntervalRegLimit() int {
	floor := intervalRegionTransientFloor
	if f.intervalCalls {
		floor = 7
	}
	return intervalRegionRegLimitWithFloor(f.reserved.union(f.pinnedLocalMask), floor)
}

func saturatingWideTraffic(current, addition uint32) uint32 {
	if current > ^uint32(0)-addition {
		return ^uint32(0)
	}
	return current + addition
}
