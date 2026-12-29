// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && wago_regalloccheck

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/internal/regalloccheck"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

const regallocCheckEnabled = true

// Transfer regions trust incoming locations and observe only covered transfers.
// Immutable GP and low-128 FP reservations observe typed encoder writes.
// Neither state is whole-function dataflow; raw emission is outside this channel.
type regallocFnState struct {
	sourceLeaf          *shared.SourceLeaf
	sourceBranch        *shared.SourceBranch
	sourceRestore       func()
	allocationCheck     *allocationRegion
	immutableCheck      regalloccheck.State
	immutableValues     []allocationGoal
	immutableGPMask     uint32
	immutableFPMask     uint32
	callPreservedGPMask uint32
	deferredGPMask      uint32
	liveMemoryRefs      map[nodeID]struct{}
	readCheck           regallocReadMask
	globalCellCheck     bool
	terminalWrites      bool
	fpObserverActive    bool
	fpObserverPrevious  func(uint32)
	gpObserverActive    bool
	gpObserverPrevious  func(uint32)
}
type allocationGoal struct {
	loc   regalloccheck.Location
	value regalloccheck.Value
}
type allocationRegion struct {
	state     regalloccheck.State
	values    map[*elem]regalloccheck.Value
	protected map[*elem]bool
	goals     []allocationGoal
	previous  func(regalloccheck.Effect)
}

func checkSize(typ machineType) int {
	switch typ {
	case mtI32, mtF32:
		return 4
	case mtV128:
		return 16
	default:
		return 8
	}
}
func checkReg(reg Reg, fp bool) regalloccheck.Location {
	bank := regalloccheck.GP
	if fp {
		bank = regalloccheck.FP
	}
	return regalloccheck.Register(bank, uint8(reg))
}

// Only register and frame homes provide input facts. Constants, deferred
// results and non-frame loads rely on trusted semantic definitions instead.
func (f *zT1Fn) checkLocation(e *elem) (regalloccheck.Location, bool) {
	if e.isDeferred() {
		return regalloccheck.Location{}, false
	}
	switch e.st.kind {
	case stReg, stLocalReg, stGlobReg:
		return checkReg(e.st.reg, e.st.typ.isXMM()), true
	case stFPSpill:
		return checkReg(e.st.reg, true), true
	case stSlot:
		return regalloccheck.Slot(f.spillOff(e.st.slotIndex())), true
	case stLocalRef:
		return regalloccheck.Slot(f.localOff(e.st.index())), true
	}
	return regalloccheck.Location{}, false
}
func (f *zT1Fn) checkSeed(e *elem) {
	if e == nil {
		return
	}
	c := f.allocationCheck
	if _, ok := c.values[e]; ok {
		return
	}
	size := checkSize(e.st.typ)
	// Deferred comparisons carry the operand width until condensation, but
	// their result is an i32 even when both inputs are i64.
	if e.isDeferred() && (isCompare(e.deferredOp()) || e.deferredOp() == opEqz) {
		size = 4
	}
	if loc, ok := f.checkLocation(e); ok {
		c.values[e] = c.state.Seed(loc, size)
	} else {
		c.values[e] = c.state.Fresh(size)
	}
	if e.isDeferred() {
		f.checkSeed(f.s.arg0(e))
		f.checkSeed(f.s.arg1(e))
	}
}

// checkBeginFlush trusts the incoming value locations, then checks the whole
// canonicalization without reseeding after spills, reloads or slot overwrites.
// Arithmetic definitions are trusted; transfer effects come from the encoders.
func (f *zT1Fn) checkBeginFlush(roots []nodeID) bool {
	return f.checkBeginFlushMasked(roots, 0)
}

func (f *zT1Fn) checkBeginFlushMasked(roots []nodeID, skipMask uint64) bool {
	if f.allocationCheck != nil {
		panic("regalloccheck: nested canonicalization")
	}
	c := &allocationRegion{values: make(map[*elem]regalloccheck.Value)}
	f.allocationCheck = c
	// The machine-code forwarding proof can retain a frame value in an
	// otherwise unowned register. Register that proven alias at region entry,
	// before any transfers are observed, so a forwarded reload has the same
	// incoming identity as an actual frame load. When multiple proven frame
	// slots share the same source register, alias all of them to one symbolic
	// value rather than overwriting the register with a fresh identity.
	var frameFwdRegVal [32]regalloccheck.Value
	seedFrameForward := func(off int32, reg Reg) {
		slotLoc := regalloccheck.Slot(off)
		regLoc := checkReg(reg, false)
		if int(reg) < len(frameFwdRegVal) && frameFwdRegVal[reg] != nil {
			c.state.Put(slotLoc, frameFwdRegVal[reg])
			return
		}
		value := c.state.Seed(slotLoc, 8)
		c.state.Put(regLoc, value)
		if int(reg) < len(frameFwdRegVal) {
			frameFwdRegVal[reg] = value
		}
	}
	if f.frameForwardEnd != 0 {
		if source, ok := f.frameForwardSource(f.frameForwardOff); ok {
			seedFrameForward(f.frameForwardOff, source)
		}
	}
	for i := range f.frameFwdExtra {
		s := f.frameFwdExtra[i]
		if s.end != 0 && f.verifyFrameForwardSlot(s.end, s.reg, s.off) {
			seedFrameForward(s.off, s.reg)
		}
	}
	for _, id := range roots {
		f.checkSeed(f.s.node(id))
	}
	// Values above a flushed prefix can be evicted while its roots materialize.
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		f.checkSeed(e)
	}
	slot := 0
	for i, id := range roots {
		e := f.s.node(id)
		if i >= 64 || skipMask&(uint64(1)<<uint(i)) == 0 {
			c.goals = append(c.goals, allocationGoal{regalloccheck.Slot(f.spillOff(slot)), c.values[e]})
		}
		slot += e.st.typ.stackSlots()
	}
	// A partial flush must also preserve the condition/argument suffix.
	c.protected = make(map[*elem]bool)
	first := f.s.next(f.s.head)
	if len(roots) != 0 {
		first = f.s.next(f.s.node(roots[len(roots)-1]))
	}
	for e := first; e != f.s.head; e = f.s.next(e) {
		c.protected[e] = true
	}
	c.previous = f.a.ObserveRegalloc(c.observe)
	return true
}

// Nested transfer windows compose with a function-wide emission observer.
func (c *allocationRegion) observe(effect regalloccheck.Effect) {
	c.state.Apply(effect)
	if c.previous != nil {
		c.previous(effect)
	}
}

// Restore the enclosing observer on every exit. Preserve an existing panic
// rather than checking incomplete emission; otherwise verify the final image
// and every protected suffix value still present on the physical stack.
func (f *zT1Fn) checkEndFlush() {
	c := f.allocationCheck
	f.a.ObserveRegalloc(c.previous)
	f.allocationCheck = nil
	if failure := recover(); failure != nil {
		panic(failure)
	}
	for _, goal := range c.goals {
		c.state.Expect("canonical stack at join/call", goal.loc, goal.value)
	}

	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if c.protected[e] {
			if loc, ok := f.checkLocation(e); ok {
				c.state.Expect("live suffix after partial flush", loc, c.values[e])
			}
		}
	}
}

// Check concrete leaves before condensation consumes or rewrites the deferred
// tree. The result identity must not hide a corrupted input.
func (f *zT1Fn) checkInputs(e *elem) {
	if f.allocationCheck == nil || e == nil {
		return
	}
	if e.isDeferred() {
		f.checkInputs(f.s.arg0(e))
		f.checkInputs(f.s.arg1(e))
	} else {
		f.checkUse(e)
	}
}
func (f *zT1Fn) checkUse(e *elem) {
	c := f.allocationCheck
	if c == nil {
		return
	}
	value, ok := c.values[e]
	if !ok {
		panic("regalloccheck: unmodeled value in transfer region")
	}
	if loc, concrete := f.checkLocation(e); concrete {
		c.state.Expect(fmt.Sprintf("function %d pc %d materialize input", f.traceFuncIdx, f.wasmPC), loc, value)
	}
}

// Run after emission but before storage or register ownership is rewritten.
// Concrete inputs must already reach the emitted destination; only semantic
// definitions may install an identity.
func (f *zT1Fn) checkOccupy(e *elem, reg Reg, fp bool) {
	c := f.allocationCheck
	if c == nil {
		return
	}
	value, ok := c.values[e]
	if !ok {
		panic("regalloccheck: unmodeled definition in transfer region")
	}
	dst := checkReg(reg, fp)
	if _, concrete := f.checkLocation(e); concrete {
		c.state.Expect(fmt.Sprintf("function %d pc %d materialize transfer", f.traceFuncIdx, f.wasmPC), dst, value)
	} else {
		// Only semantic definitions introduce identities. Reloads and moves cannot.
		c.state.Put(dst, value)
	}
}

// checkBeginSlots verifies an edge's simultaneous slot assignment, including
// overlap. A nested staged-flush copy inherits the existing physical state.
func (f *zT1Fn) checkBeginSlots(from, to, n int) func() {
	c := f.allocationCheck
	owned := c == nil
	if owned {
		c = &allocationRegion{}
		c.previous = f.a.ObserveRegalloc(c.observe)
	}
	goals := make([]allocationGoal, n)
	for i := range goals {
		src := regalloccheck.Slot(f.spillOff(from + i))
		var value regalloccheck.Value
		if owned {
			value = c.state.Seed(src, 8)
		} else {
			value = c.state.Read(src, 8)
		}
		// A scalar i32/f32 only promises its low four bytes. Preserve every known
		// byte, rather than inventing identities for unspecified carrier high bits.
		goals[i] = allocationGoal{regalloccheck.Slot(f.spillOff(to + i)), value}
	}
	return func() {
		if owned {
			f.a.ObserveRegalloc(c.previous)
		}
		for _, goal := range goals {
			c.state.ExpectKnown("control-edge slot copy", goal.loc, goal.value)
		}
	}
}

// Immutable caches are defined at their actual preload, not seeded at a call.
// They have no spill/reload protocol and must survive until function exit.
func (f *zT1Fn) checkImmutable(reg Reg, fp bool, size int) {
	if fp && (size > 16 || uint8(reg) >= 32) {
		panic("regalloccheck: unsupported immutable FP reservation")
	}
	loc := checkReg(reg, fp)
	value := f.immutableCheck.Fresh(size)
	f.immutableCheck.Put(loc, value)
	f.immutableValues = append(f.immutableValues, allocationGoal{loc, value})
	if !fp {
		f.immutableGPMask |= uint32(1) << uint8(reg)
		f.checkObserveGPWrites()
	} else {
		f.immutableFPMask |= uint32(1) << uint8(reg)
		f.checkObserveFPWrites()
	}
}

// Read guards cover operand preparation, ending before the consumer writes.
type regallocReadMask struct{ gp, gp32, fp uint32 }

func checkProtectRead(f *zT1Fn, reg Reg, fp, wide bool) regallocReadMask {
	saved := f.readCheck
	bit := uint32(1) << uint8(reg)
	if fp {
		f.readCheck.fp |= bit
		f.checkObserveFPWrites()
	} else {
		if wide {
			f.readCheck.gp |= bit
		} else {
			f.readCheck.gp32 |= bit
		}
		f.checkObserveGPWrites()
	}
	return saved
}

func checkRestoreRead(f *zT1Fn, saved regallocReadMask) { f.readCheck = saved }

// Enable only after a real cache definition; zero-value test functions have reg 0.
func checkGlobalCell(f *zT1Fn) {
	f.globalCellCheck = f.globalCellReg != regNone
	if f.globalCellCheck {
		f.checkObserveGPWrites()
	}
}

func (f *zT1Fn) checkObserveFPWrites() {
	if f.fpObserverActive || f.a == nil {
		return
	}
	f.fpObserverActive = true
	f.fpObserverPrevious = f.a.ObserveFPWrites(func(mask uint32) {
		if mask&f.immutableFPMask != 0 {
			panic(fmt.Sprintf("regalloccheck: function %d pc %d: immutable FP reservation may be overwritten (mask %#x)", f.traceFuncIdx, f.wasmPC, mask&f.immutableFPMask))
		}
		if hit := mask & f.readCheck.fp; hit != 0 {
			panic(fmt.Sprintf("regalloccheck: function %d pc %d: read-only FP input overwritten (mask %#x)", f.traceFuncIdx, f.wasmPC, hit))
		}
		if f.fpObserverPrevious != nil {
			f.fpObserverPrevious(mask)
		}
	})
}

func (f *zT1Fn) checkPauseSaveRestore(body func()) {
	if f.a == nil {
		body()
		return
	}
	prevGP := f.a.ObserveGPWrites(nil)
	prevFP := f.a.ObserveFPWrites(nil)
	body()
	f.a.ObserveGPWrites(prevGP)
	f.a.ObserveFPWrites(prevFP)
}

func (f *zT1Fn) checkObserveGPWrites() {
	if f.gpObserverActive || f.a == nil {
		return
	}
	f.gpObserverActive = true
	f.gpObserverPrevious = f.a.ObserveGPWrites(func(mask uint32) {
		immutableWrites := mask & f.immutableGPMask &^ f.callPreservedGPMask
		f.callPreservedGPMask = 0
		if immutableWrites != 0 {
			panic(fmt.Sprintf("regalloccheck: function %d pc %d: immutable GP reservation overwritten (mask %#x)", f.traceFuncIdx, f.wasmPC, immutableWrites))
		}
		if hit := mask & (f.readCheck.gp | f.readCheck.gp32); hit != 0 {
			panic(fmt.Sprintf("regalloccheck: function %d pc %d: read-only GP input overwritten (mask %#x)", f.traceFuncIdx, f.wasmPC, hit))
		}
		if !f.terminalWrites {
			if f.globalCellCheck && mask&(uint32(1)<<uint8(f.globalCellReg)) != 0 {
				panic(fmt.Sprintf("regalloccheck: function %d pc %d: global-cell pointer overwritten (register %d, global %d)", f.traceFuncIdx, f.wasmPC, f.globalCellReg, f.globalCellIdx))
			}
			if c := f.storeFwd; c.valid && mask&(uint32(1)<<uint8(c.reg)) != 0 {
				panic(fmt.Sprintf("regalloccheck: function %d pc %d: store-forward value overwritten (register %d, local %d, offset %d, size %d)", f.traceFuncIdx, f.wasmPC, c.reg, c.local, c.offset, c.size))
			}
		}
		if mask&f.deferredGPMask != 0 {
			f.checkDeferredGPWrites(mask)
		}
		if f.gpObserverPrevious != nil {
			f.gpObserverPrevious(mask)
		}
	})
}

// Keep diagnostic liveness outside operand metadata, which carries source
// proofs in every build. Detached nodes remain live until consumed.
func (f *zT1Fn) checkTrackMemRef(e *elem) {
	if e.elemKind() == ekValue && e.st.kind == stMemRef {
		if f.liveMemoryRefs == nil {
			f.liveMemoryRefs = make(map[nodeID]struct{})
		}
		f.liveMemoryRefs[f.s.id(e)] = struct{}{}
		f.deferredGPMask |= uint32(1) << uint8(e.st.reg)
		f.checkObserveGPWrites()
	}
}

// Retire only this load, before the instruction that reads its address. Other
// loads can still borrow the same register and must retain their protection.
func (f *zT1Fn) checkConsumeMemRef(e *elem) {
	if f.liveMemoryRefs != nil {
		delete(f.liveMemoryRefs, f.s.id(e))
	}
}

// An earlier memory32 load already zero-extended this address. Repeating that
// normalization preserves every pending address on the same register.
func (f *zT1Fn) checkZeroExtendMemAddr(reg Reg) {
	saved := f.deferredGPMask
	saved32 := f.readCheck.gp32
	f.readCheck.gp32 &^= uint32(1) << uint8(reg)
	f.deferredGPMask &^= uint32(1) << uint8(reg)
	defer func() { f.deferredGPMask = saved; f.readCheck.gp32 = saved32 }()
	f.a.MovReg32(reg, reg)
}

func (f *zT1Fn) checkDeferredGPWrites(mask uint32) {
	var live uint32
	for index := 0; index <= int(f.s.cur); index++ {
		chunk := *f.s.chunk(index)
		for i := range chunk {
			e := &chunk[i]
			if e.elemKind() != ekValue || e.st.kind != stMemRef {
				continue
			}
			if _, ok := f.liveMemoryRefs[shared.NewOperandID(index, i)]; !ok {
				continue
			}
			bit := uint32(1) << uint8(e.st.reg)
			live |= bit
			if mask&bit != 0 {
				panic(fmt.Sprintf("regalloccheck: function %d pc %d: deferred load address register %d overwritten at code offset %d (load size %d, displacement %d, borrowed local %d)", f.traceFuncIdx, f.wasmPC, e.st.reg, f.a.Len(), e.st.memSize(), e.st.memDisp(), e.st.memBorrow()))
			}
		}
	}
	// Retired loads can leave stale mask bits; prune them on a candidate write.
	f.deferredGPMask = live
}

// Invoke at every physical call in a cache-bearing function, including helper
// and alternate paths. Call-presence hints cannot prove preservation: this
// rejects bad cache admission, not arbitrary non-call register clobbers.
func (f *zT1Fn) checkCallClobber() {
	f.immutableCheck.Apply(regalloccheck.Effect{Kind: regalloccheck.Call})
	for _, goal := range f.immutableValues {
		f.immutableCheck.Expect(fmt.Sprintf("function %d pc %d: immutable cache across physical call", f.traceFuncIdx, f.wasmPC), goal.loc, goal.value)
	}
}

func (f *zT1Fn) checkCallClobberPreservingPins() {
	f.immutableCheck.Apply(regalloccheck.Effect{Kind: regalloccheck.Call})
	for _, goal := range f.immutableValues {
		if goal.loc.Bank == regalloccheck.GP && callerPinPreservedReg(Reg(goal.loc.Index)) {
			f.immutableCheck.Put(goal.loc, goal.value)
			f.callPreservedGPMask |= uint32(1) << uint8(goal.loc.Index)
		}
	}
	for _, goal := range f.immutableValues {
		f.immutableCheck.Expect(fmt.Sprintf("function %d pc %d: immutable cache across pin-preserving physical call", f.traceFuncIdx, f.wasmPC), goal.loc, goal.value)
	}
}

// checkBeginRegMoves snapshots the original parallel assignment, then observes
// the actual encoder transfers. Requested resolver operations never update state.
// Close immediately after the shuffle, before argument materialization or calls;
// also defer the idempotent closer to restore the observer on failure.
func (f *zT1Fn) checkBeginRegMoves(moves []regMove, fp bool) func() {
	var state regalloccheck.State
	for _, m := range moves {
		state.Seed(checkReg(m.src, fp), 8)
	}
	goals := make([]allocationGoal, len(moves))
	for i, m := range moves {
		goals[i] = allocationGoal{checkReg(m.dst, fp), state.Read(checkReg(m.src, fp), 8)}
	}
	var previous func(regalloccheck.Effect)
	previous = f.a.ObserveRegalloc(func(effect regalloccheck.Effect) {
		state.Apply(effect)
		if previous != nil {
			previous(effect)
		}
	})
	closed := false
	return func() {
		if closed {
			return
		}
		closed = true
		f.a.ObserveRegalloc(previous)
		if failure := recover(); failure != nil {
			panic(failure)
		}
		for _, goal := range goals {
			state.Expect("parallel ABI move", goal.loc, goal.value)
		}
	}
}

// checkHostSyncHomes verifies that operands and every pin the selected bridge
// clobbers have canonical homes. It does not certify implicit context/global
// registers or the bridge's preservation contract itself.
func (f *zT1Fn) checkHostSyncHomes(gpClobbers, fpClobbers regMask) {
	slot := 0
	for _, id := range f.rootsBottomToTop() {
		root := f.s.node(id)
		if root.elemKind() != ekValue || root.st.kind != stSlot || root.st.slotIndex() != slot {
			panic(fmt.Sprintf("regalloccheck: host sync operand lacks canonical home at slot %d", slot))
		}
		slot += root.st.typ.stackSlots()
	}
	if f.usesCalls {
		for i, local := range f.locals {
			if local.reg == regNone || local.state != lsReg {
				continue
			}
			clobbered := local.isFloat && fpClobbers.has(local.reg) ||
				!local.isFloat && gpClobbers.has(local.reg)
			if clobbered {
				panic(fmt.Sprintf("regalloccheck: host sync dirty pinned local %d", i))
			}
		}
	}
	if len(f.fconsts) != 0 || len(f.vconsts) != 0 {
		panic("regalloccheck: host sync persistent constant cache")
	}
}

// A reservation forbids every physical write until its lifetime ends. This
// path-independent rule cannot be repaired by copying a value from another arm.
func (f *zT1Fn) checkEndLifetimes() {
	// Close nested observers before restoring the enclosing write observers.
	checkSourceClose(f)
	if f.gpObserverActive {
		f.a.ObserveGPWrites(f.gpObserverPrevious)
		f.gpObserverPrevious = nil
		f.gpObserverActive = false
	}
	if f.fpObserverActive {
		f.a.ObserveFPWrites(f.fpObserverPrevious)
		f.fpObserverPrevious = nil
		f.fpObserverActive = false
	}
	f.immutableGPMask = 0
	f.immutableFPMask = 0
	f.deferredGPMask = 0
	clear(f.liveMemoryRefs)
	f.readCheck = regallocReadMask{}
	f.globalCellCheck, f.terminalWrites = false, false
}

// Returns and trap stubs are terminal edges and cannot reach a body-cache use.
// Restore body reservations before emitting other control-flow arms.
type regallocWriteMask struct {
	gp, fp, deferred uint32
	reads            regallocReadMask
	terminal         bool
}

func (f *zT1Fn) checkTerminalWrites() regallocWriteMask {
	saved := regallocWriteMask{f.immutableGPMask, f.immutableFPMask, f.deferredGPMask, f.readCheck, f.terminalWrites}
	f.immutableGPMask = 0
	f.immutableFPMask = 0
	f.deferredGPMask = 0
	f.readCheck = regallocReadMask{}
	f.terminalWrites = true
	return saved
}
func (f *zT1Fn) checkRestoreWrites(saved regallocWriteMask) {
	f.immutableGPMask, f.immutableFPMask = saved.gp, saved.fp
	f.deferredGPMask = saved.deferred
	f.readCheck, f.terminalWrites = saved.reads, saved.terminal
}

func (f *zT1Fn) checkReleaseImmutableGP(reg Reg) {
	loc := checkReg(reg, false)
	kept := f.immutableValues[:0]
	for _, goal := range f.immutableValues {
		if goal.loc != loc {
			kept = append(kept, goal)
		}
	}
	f.immutableValues = kept
	f.immutableGPMask &^= uint32(1) << uint8(reg)
}

func (f *zT1Fn) checkReleaseImmutableFP(reg Reg) {
	loc := checkReg(reg, true)
	kept := f.immutableValues[:0]
	for _, goal := range f.immutableValues {
		if goal.loc != loc {
			kept = append(kept, goal)
		}
	}
	f.immutableValues = kept
	f.immutableFPMask &^= uint32(1) << uint8(reg)
}
