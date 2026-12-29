// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/nativeabi"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// The first edge out of a proved call-free loop may keep integer pins in their
// registers. The existing merge machinery restores that same contract on every
// later edge and spills dirty pins before a subsequent call. This avoids a frame
// store solely to cross the immediately enclosing void block.
func (f *zT1Body) retainCallFreeLoopExitRegisters(fi int) bool {
	if !f.opt(optLoopRegState) || fi != len(f.ctrl)-2 || fi < 0 || f.moduleEH || f.gcFrameRoots != nil ||
		len(f.customInstructions) != 0 || f.pinRelinquished ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	loop, outer := &f.ctrl[len(f.ctrl)-1], &f.ctrl[fi]
	if loop.kind != cfLoop || loop.paramN != 0 || loop.resultN != 0 || outer.kind != cfBlock || outer.branchArity() != 0 ||
		f.frameBranchState(outer) != nil || len(f.pinnedLocals) == 0 {
		return false
	}
	for _, local := range f.locals {
		if local.state == lsConstZero {
			return false
		}
	}
	for _, x := range f.pinnedLocals {
		if (f.localType[x] != mtI32 && f.localType[x] != mtI64) || f.locals[x].state == lsMem || f.locals[x].state == lsConstZero || f.locals[x].reg == regNone {
			return false
		}
	}
	state := f.newLocStateBuf()
	for i := range state {
		state[i] = lsReg
	}
	f.setFrameBranchState(outer, state)
	f.stats.peep("callfree-loop-exit-register-state")
	return true
}

// Control flow: block / loop / if / else / end / br / br_if / br_table / return /
// unreachable. Ported from WARP's control-flow lowering, but using the canonical-
// slots reconciliation model (the same one backend/railshot/amd64 uses against this
// runtime): at every control boundary the operand stack is flushed to position-
// indexed frame slots, so all edges into a join agree on where each value lives.
// This trades WARP's RegisterCopyResolver register-shuffling for a simpler,
// proven scheme; register residency of locals is layered on separately.

var errBadLabel = fmt.Errorf("amd64: br label out of range")

func (f *zT1Body) shouldAlignSingleFunctionTaskLoop64() bool {
	// A small, single-function image starts at the mapping base. Place its
	// backedge targets on full fetch boundaries after the task entry poll.
	return f.pollBeforeBodyOnly && f.sc.taskDirectCalls && !profileEnabled && !f.compactNative() &&
		f.policy.FunctionAlignLog2 >= 4 && f.policy.EnabledOption(optCompactLoopAlign32) &&
		len(f.m.Code) == 1 && len(f.m.Code[0].BodyBytes) <= 1024
}

type ctrlKind uint8
type ctrlFlags uint16

const (
	cfFunc ctrlKind = iota
	cfBlock
	cfLoop
	cfIf
	cfTry
)

const (
	ctrlHasElse ctrlFlags = 1 << iota
	ctrlEntryUnreachable
	ctrlEndReachable
	ctrlRegMerge1
	ctrlBaseTypesSet
	ctrlColdBaseTypes
	ctrlHasBaseGCRoots
	ctrlHasParamGCRoots
	ctrlHasResultGCRoots
	ctrlLoopCallFree
	ctrlLoopPinExchange
	ctrlIfDeferredPrefix
)

// Bits 12 and 13 encode the floating-constant cache depth below.
const ctrlInlineFallthrough ctrlFlags = 1 << 14
const ctrlGCIfAllocationCast ctrlFlags = 1 << 15

// ctrlFrame is one open control construct (or the implicit function frame).
type ctrlFrame struct {
	kind       ctrlKind
	res0       machineType // first result's machine type (valid when resultN >= 1)
	flags      ctrlFlags
	mergeIndex uint32 // index+1 into scratch.ctrlMerges; zero has no cold merge state
	branchN    uint32 // values transferred on a branch to this label
	baseTypes  uint16 // fixed-arena start in low byte, count in high byte
	ehDepth    uint16 // installed handler count at this label

	height             int // operand depth at the frame's result base
	paramN, resultN    int
	controlSite        int           // cfLoop: backward target; cfIf: false-edge branch, -1 once patched
	callFreeLoopPrefix int           // count of call-free loops through this frame
	types              []machineType // parameters followed by results; split by paramN/resultN
}

func (fr *ctrlFrame) branchArity() int { return int(fr.branchN) }

func (fr *ctrlFrame) baseTypeStart() int { return int(uint8(fr.baseTypes)) }

func (fr *ctrlFrame) baseTypeCount() int {
	if fr.has(ctrlColdBaseTypes) {
		return fr.height
	}
	return int(uint8(fr.baseTypes >> 8))
}

func (fr *ctrlFrame) setBaseTypeRange(start, count int) {
	if uint(start) > 255 || uint(count) > 255 {
		panic("amd64: control base-type range exceeds packed storage")
	}
	fr.baseTypes = uint16(uint8(start)) | uint16(uint8(count))<<8
}

// The constant-cache base occupies two unused flag bits so EH depth and loop
// constant lifetime state both fit in the existing 80-byte control frame.
const ctrlFloatConstBaseShift = 12
const ctrlFloatConstBaseMask ctrlFlags = 3 << ctrlFloatConstBaseShift

func (fr *ctrlFrame) floatConstBase() int {
	return int(fr.flags & ctrlFloatConstBaseMask >> ctrlFloatConstBaseShift)
}

func (fr *ctrlFrame) setFloatConstBase(n int) {
	if n < 0 || n > 3 {
		panic("amd64: control float constant base exceeds packed storage")
	}
	fr.flags = fr.flags&^ctrlFloatConstBaseMask | ctrlFlags(n)<<ctrlFloatConstBaseShift
}

func (fr *ctrlFrame) has(flag ctrlFlags) bool { return fr.flags&flag != 0 }

func (fr *ctrlFrame) set(flag ctrlFlags, enabled bool) {
	if enabled {
		fr.flags |= flag
	} else {
		fr.flags &^= flag
	}
}

// ctrlFrameMerge contains feature-specific state needed only by frames that
// merge pinned locals, track GC roots, patch branches, or analyze loops. Keeping it in
// compact scratch removes pointer-rich fields from ordinary frames.
type ctrlFrameMerge struct {
	ends          []uint32 // overflow after two inline forward-end sites
	branchState   []locState
	entryState    []locState
	baseTypeTop   *elem // cold type prefix, or detached numeric recipe under ctrlIfDeferredPrefix
	firstEndSite  uint32
	secondEndSite uint32
	eh            *ctrlFrameEH
	loopPinPlan   uint64
}

func (m *ctrlFrameMerge) setCountedLoop(counter, bodySite int) bool {
	if counter < 0 || counter >= 1<<16-1 || bodySite < 0 || uint64(bodySite) >= uint64(^uint32(0)) ||
		m.firstEndSite != 0 || m.secondEndSite != 0 || len(m.ends) != 0 {
		return false
	}
	m.firstEndSite = uint32(counter + 1)
	m.secondEndSite = uint32(bodySite + 1)
	return true
}

func (m *ctrlFrameMerge) countedLoop() (counter, bodySite int, ok bool) {
	if m == nil || m.firstEndSite == 0 || m.secondEndSite == 0 || len(m.ends) != 0 {
		return 0, 0, false
	}
	return int(m.firstEndSite - 1), int(m.secondEndSite - 1), true
}

// inspectLinearSumLoop recognizes the exact scalar reduction
//
//	acc += i64.load(addr); addr += 8; counter--; br 0
//
// following a top-tested counter==0 exit. It is deliberately exact: admitting
// arbitrary loop bodies would require a general induction/range proof and could
// move a memory trap across an observable effect.
func (f *zT1Body) inspectLinearSumLoop(r *wasm.Reader, counter int) (addr, acc int, loadPC uint32, ok bool) {
	r2 := *r
	readLocal := func(op byte) (int, bool) {
		got, err := r2.Byte()
		if err != nil || got != op {
			return 0, false
		}
		x, err := r2.U32()
		return int(x) + f.localBase, err == nil
	}
	readOp := func(want byte) bool {
		got, err := r2.Byte()
		return err == nil && got == want
	}

	acc, yes := readLocal(0x20) // local.get acc
	if !yes {
		return 0, 0, 0, false
	}
	addr, yes = readLocal(0x20) // local.get addr
	if !yes {
		return 0, 0, 0, false
	}
	loadPC = f.tracePCBase + uint32(r2.Offset())
	if !readOp(0x29) { // i64.load
		return 0, 0, 0, false
	}
	memoryIndex, off, err := f.readMemArg(&r2)
	if err != nil || memoryIndex != 0 || off != 0 || !readOp(0x7c) { // i64.add
		return 0, 0, 0, false
	}
	setAcc, yes := readLocal(0x21)
	if !yes || setAcc != acc {
		return 0, 0, 0, false
	}
	getAddr, yes := readLocal(0x20)
	if !yes || getAddr != addr || !readOp(0x41) {
		return 0, 0, 0, false
	}
	stride, err := r2.I32()
	if err != nil || stride != 8 || !readOp(0x6a) { // i32.add
		return 0, 0, 0, false
	}
	setAddr, yes := readLocal(0x21)
	if !yes || setAddr != addr {
		return 0, 0, 0, false
	}
	getCounter, yes := readLocal(0x20)
	if !yes || getCounter != counter || !readOp(0x41) {
		return 0, 0, 0, false
	}
	one, err := r2.I32()
	if err != nil || one != 1 || !readOp(0x6b) { // i32.sub
		return 0, 0, 0, false
	}
	setCounter, yes := readLocal(0x21)
	if !yes || setCounter != counter || !readOp(0x0c) {
		return 0, 0, 0, false
	}
	label, err := r2.U32()
	if err != nil || label != 0 || !readOp(0x0b) || !readOp(0x0b) {
		return 0, 0, 0, false
	}
	if acc < 0 || acc >= len(f.localType) || f.localType[acc] != mtI64 ||
		addr < 0 || addr >= len(f.localType) || f.localType[addr] != mtI32 || addr == counter ||
		addr >= 1<<16-1 || acc >= 1<<16-1 {
		return 0, 0, 0, false
	}
	return addr, acc, loadPC, true
}

func (f *zT1Body) tryHoistLinearSumBounds(r *wasm.Reader, counter int, loop *ctrlFrame) {
	if !f.opt(optLinearSumLoop) || f.guardMode && !linearSumSignalsEnabled || f.threadedMemory0 || f.memoryAddr64(0) || !f.guardMode && f.memSizeReg == regNone {
		return
	}
	addr, acc, loadPC, ok := f.inspectLinearSumLoop(r, counter)
	if !ok {
		return
	}
	counterReg, counterFloat, counterPinned := f.pinReg(counter)
	addrReg, addrFloat, addrPinned := f.pinReg(addr)
	if !counterPinned || counterFloat || !addrPinned || addrFloat {
		return
	}
	// counter and addr are i32 values. Zero-extend both before native-width
	// arithmetic; counter*8 cannot overflow uint64. If the inclusive end is in
	// bounds, every visited address is in bounds and memory32 cannot wrap first.
	t := f.allocReg(0)
	f.a.MovRegReg32(t, counterReg)
	f.a.ShiftImm(4, t, 3, true)
	f.a.MovRegReg32(addrReg, addrReg)
	f.a.Add64(t, addrReg)
	f.compareLinearSumSize(t)
	savedPC := f.wasmPC
	f.wasmPC = loadPC
	mt, _ := f.m.MemoryType(0)
	if mt.MaxByteLimitBelow4GiB() {
		f.trapIf(condA, trapMemOOB)
	} else {
		// A widened end above the current memory normally proves that the scalar
		// loop traps. The sole exception is a full 4 GiB memory32: aligned 8-byte
		// accesses remain valid while the i32 induction address wraps. Preserve
		// that modular Wasm behavior without giving up the unrolled fast path.
		inBounds := f.a.JccPlaceholder(condBE)
		f.a.MovImm64(t, 1<<32)
		f.compareLinearSumSize(t) // equality is independent of comparison direction
		f.trapIf(condNE, trapMemOOB)
		f.a.TestImm(addrReg, 7, false)
		f.trapIf(condNE, trapMemOOB)
		f.a.PatchRel32(inBounds, f.a.Len())
	}
	f.wasmPC = savedPC
	f.release(t)
	f.linearSumLoop = uint32(addr+1) | uint32(acc+1)<<16
	f.linearSumLoopDepth = uint16(len(f.ctrl))
	f.stats.peep("counted-loop-bounds-hoist")
	if f.guardMode {
		f.stats.peep("linear-sum-signals")
	}
}

// tryUnrolledLinearSumLatch splits an exact i64 reduction across four native
// accumulators. Integer addition is associative modulo 2^64, so regrouping does
// not change Wasm results, while independent dependency chains let AMD64 retire
// the four loads at load-port throughput instead of add latency.
func (f *zT1Body) tryUnrolledLinearSumLatch(loop *ctrlFrame, counter int) bool {
	if f.linearSumLoop == 0 || f.linearSumLoopDepth != uint16(len(f.ctrl)) {
		return false
	}
	addr := int(uint16(f.linearSumLoop) - 1)
	acc := int(uint16(f.linearSumLoop>>16) - 1)
	counterReg, counterFloat, counterPinned := f.pinReg(counter)
	addrReg, addrFloat, addrPinned := f.pinReg(addr)
	accReg, accFloat, accPinned := f.pinReg(acc)
	if !counterPinned || counterFloat || !addrPinned || addrFloat || !accPinned || accFloat {
		return false
	}

	p1 := f.allocReg(0)
	f.pinned = f.pinned.add(p1)
	p2 := f.allocReg(0)
	f.pinned = f.pinned.add(p2)
	p3 := f.allocReg(0)
	f.pinned = f.pinned.add(p3)
	f.a.Xor32(p1, p1)
	f.a.Xor32(p2, p2)
	f.a.Xor32(p3, p3)
	// The scalar body already consumed the first element and advanced addr.
	f.a.AluRI(aluTable[opSub].digit, counterReg, 1, false)
	firstDone := f.a.JccPlaceholder(condE)
	f.a.AluRI(cmpDigit, counterReg, 4, false)
	toRemainder := f.a.JccPlaceholder(condB)

	toWrapping := -1
	mt, _ := f.m.MemoryType(0)
	if !mt.MaxByteLimitBelow4GiB() {
		// Native group offsets do not wrap at 2^32. Select the scalar tail
		// once for wrapping ranges, keeping ordinary groups unchanged.
		f.a.MovRegReg32(p1, counterReg)
		f.a.ShiftImm(4, p1, 3, true)
		f.a.Add64(p1, addrReg)
		f.a.ShiftImm(5, p1, 32, true)
		f.a.MovImm64(p1, 0) // Preserve the shift's zero flag.
		toWrapping = f.a.JccPlaceholder(condNE)
	}

	group := f.a.Len()
	if f.interruptible && !f.pollBeforeBodyOnly {
		poll := f.allocReg(0)
		f.emitInterruptCheck(poll)
		f.release(poll)
	}
	f.a.AluIdx(aluTable[opAdd].rm, accReg, RBX, addrReg, 0, true)
	f.a.AluIdx(aluTable[opAdd].rm, p1, RBX, addrReg, 8, true)
	f.a.AluIdx(aluTable[opAdd].rm, p2, RBX, addrReg, 16, true)
	f.a.AluIdx(aluTable[opAdd].rm, p3, RBX, addrReg, 24, true)
	f.a.AluRI(aluTable[opAdd].digit, addrReg, 32, false)
	f.a.AluRI(aluTable[opSub].digit, counterReg, 4, false)
	f.a.AluRI(cmpDigit, counterReg, 4, false)
	moreGroups := f.a.JccPlaceholder(condAE)
	f.a.PatchRel32(moreGroups, group)

	f.a.PatchRel32(toRemainder, f.a.Len())
	if toWrapping >= 0 {
		f.a.PatchRel32(toWrapping, f.a.Len())
	}
	f.a.TestSelf(counterReg, false)
	noRemainder := f.a.JccPlaceholder(condE)
	remainder := f.a.Len()
	if f.interruptible && !f.pollBeforeBodyOnly {
		poll := f.allocReg(0)
		f.emitInterruptCheck(poll)
		f.release(poll)
	}
	f.a.AluIdx(aluTable[opAdd].rm, accReg, RBX, addrReg, 0, true)
	f.a.AluRI(aluTable[opAdd].digit, addrReg, 8, false)
	f.a.AluRI(aluTable[opSub].digit, counterReg, 1, false)
	moreRemainder := f.a.JccPlaceholder(condNE)
	f.a.PatchRel32(moreRemainder, remainder)

	combine := f.a.Len()
	f.a.PatchRel32(firstDone, combine)
	f.a.PatchRel32(noRemainder, combine)
	f.a.Add64(accReg, p1)
	f.a.Add64(accReg, p2)
	f.a.Add64(accReg, p3)
	f.pinned = f.pinned.remove(p3).remove(p2).remove(p1)
	f.release(p3)
	f.release(p2)
	f.release(p1)
	f.markLocalDirty(counter)
	f.stats.peep("linear-sum-unroll4")
	return true
}

// tryCountedLoopLatch recognizes the exact tail of a top-tested i32 countdown
// and branches from the decrement flags directly to the loop body. An
// interruptible linear sum can use the unrolled latch with its own polls.
func (f *zT1Body) tryCountedLoopLatch(r *wasm.Reader, x int) (bool, error) {
	if f.coldLarge || !f.opt(optCountedLoopLatch) || f.usesCalls || len(f.ctrl) < 2 || f.depth() != 0 {
		return false, nil
	}
	if f.interruptible && !f.pollBeforeBodyOnly && (f.linearSumLoop == 0 || f.linearSumLoopDepth != uint16(len(f.ctrl))) {
		return false, nil
	}
	loop := &f.ctrl[len(f.ctrl)-1]
	outer := &f.ctrl[len(f.ctrl)-2]
	if loop.kind != cfLoop || loop.paramN != 0 || loop.resultN != 0 || outer.kind != cfBlock || outer.branchArity() != 0 {
		return false, nil
	}
	counter, bodySite, ok := f.ctrlMerge(loop).countedLoop()
	if !ok || counter != x || x < 0 || x >= len(f.localType) || f.localType[x] != mtI32 {
		return false, nil
	}
	reg, isFloat, pinned := f.pinReg(x)
	if !pinned || isFloat {
		return false, nil
	}
	r2 := *r
	op, err := r2.Byte()
	if err != nil || op != 0x41 {
		return false, nil
	}
	one, err := r2.I32()
	if err != nil || one != 1 {
		return false, nil
	}
	for _, want := range []byte{0x6b, 0x21} { // i32.sub; local.set
		op, err = r2.Byte()
		if err != nil || op != want {
			return false, nil
		}
	}
	set, err := r2.U32()
	if err != nil || int(set) != x {
		return false, nil
	}
	op, err = r2.Byte()
	if err != nil || op != 0x0c {
		return false, nil
	}
	label, err := r2.U32()
	if err != nil || label != 0 {
		return false, nil
	}
	latchEnd := r2.Offset()
	for range 2 {
		op, err = r2.Byte()
		if err != nil || op != 0x0b {
			return false, nil
		}
	}
	if err := r.JumpTo(latchEnd); err != nil {
		return false, err
	}
	f.convergeBranchLocals(loop)
	f.invalidateBoundsCertFor(1, uint32(x))
	if f.tryUnrolledLinearSumLatch(loop, x) {
		f.stats.peep("counted-loop-latch")
		return true, nil
	}
	f.unitAdjust(reg, false, false)
	f.markLocalDirty(x)
	if f.interruptible && !f.pollBeforeBodyOnly {
		f.a.JmpBack(loop.controlSite)
		return true, nil
	}
	site := f.a.JccPlaceholder(condNE)
	f.a.PatchRel32(site, bodySite)
	f.stats.peep("counted-loop-latch")
	return true, nil
}

// ctrlFrameRoots is allocated as a depth-parallel sidecar only when exact GC
// root tracking reaches structured control. Scalar merges and fact-only control
// do not retain its scanned slice headers.
type ctrlFrameRoots struct {
	flags []bool // base, parameters, then results
}

const initialCtrlMergeCapacity = 16

type ctrlFrameEH struct {
	// cfTry only: one of a bounded set of fixed six-slot native-stack records
	// plus an ordered compile-time catch dispatch table. Scalar exceptions carry
	// at most two payload words; reference catches copy those words into a fixed
	// rooted exception slot before exposing its stable frame-relative address.
	catches     []ehCatchClause
	targetSite  uint32
	recordIndex uint16
	refResults  uint16 // bit i: branch-result position i carries a rooted exception identity
}

func (f *zT1Body) frameEH(fr *ctrlFrame) *ctrlFrameEH {
	if cold := f.ctrlMerge(fr); cold != nil {
		return cold.eh
	}
	return nil
}

func (f *zT1Body) ensureFrameEH(fr *ctrlFrame) *ctrlFrameEH {
	cold := f.ensureCtrlMerge(fr)
	if cold.eh == nil {
		cold.eh = new(ctrlFrameEH)
	}
	return cold.eh
}

// ctrlMerge reads the sidecar. Use ensureCtrlMerge before changing a slot
// so the next function reset clears its references.
func (f *zT1Body) ctrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
	if fr.mergeIndex == 0 {
		return nil
	}
	return &f.scratchState().ctrlMerges[fr.mergeIndex-1]
}

func (f *zT1Body) ensureCtrlMerge(fr *ctrlFrame) *ctrlFrameMerge {
	sc := f.scratchState()
	if fr.mergeIndex != 0 {
		sc.ctrlMergeTouched = max(sc.ctrlMergeTouched, int(fr.mergeIndex))
		return &sc.ctrlMerges[fr.mergeIndex-1]
	}
	if sc.ctrlMerges == nil {
		sc.ctrlMerges = make([]ctrlFrameMerge, 0, initialCtrlMergeCapacity)
	}
	sc.ctrlMerges = append(sc.ctrlMerges, ctrlFrameMerge{})
	fr.mergeIndex = uint32(len(sc.ctrlMerges))
	sc.ctrlMergeTouched = max(sc.ctrlMergeTouched, int(fr.mergeIndex))
	return &sc.ctrlMerges[fr.mergeIndex-1]
}

func (f *zT1Body) ctrlRoots(fr *ctrlFrame) *ctrlFrameRoots {
	if fr.mergeIndex == 0 {
		return nil
	}
	sc := f.scratchState()
	if int(fr.mergeIndex) <= len(sc.ctrlRoots) {
		return &sc.ctrlRoots[fr.mergeIndex-1]
	}
	return nil
}

func (f *zT1Body) ensureCtrlRoots(fr *ctrlFrame) *ctrlFrameRoots {
	f.ensureCtrlMerge(fr)
	sc := f.scratchState()
	if sc.ctrlRoots == nil {
		sc.ctrlRoots = make([]ctrlFrameRoots, 0, initialCtrlMergeCapacity)
	}
	for len(sc.ctrlRoots) < int(fr.mergeIndex) {
		sc.ctrlRoots = append(sc.ctrlRoots, ctrlFrameRoots{})
	}
	return &sc.ctrlRoots[fr.mergeIndex-1]
}

func (f *zT1Body) releaseCtrlMerge(fr *ctrlFrame) {
	if fr.mergeIndex == 0 {
		return
	}
	sc := f.scratchState()
	merge := &sc.ctrlMerges[fr.mergeIndex-1]
	*merge = ctrlFrameMerge{}
	if int(fr.mergeIndex) <= len(sc.ctrlRoots) {
		sc.ctrlRoots[fr.mergeIndex-1] = ctrlFrameRoots{}
	}
}

func moveCtrlSidecarSlot[T any](sidecar *[]T, stale, fresh uint32) {
	s := *sidecar
	var zero T
	if int(fresh) <= len(s) {
		for len(s) < int(stale) {
			s = append(s, zero)
		}
		s[stale-1] = s[fresh-1]
		s[fresh-1] = zero
	} else if int(stale) <= len(s) {
		s[stale-1] = zero
	}
	*sidecar = s
}

// pushCtrl reuses a cold-merge slot previously assigned to this nesting depth.
// Control frames are stack-disciplined, so depth is a stable bounded owner and
// the sidecar arena grows with maximum depth rather than total blocks compiled.
func (f *zT1Body) pushCtrl(fr *ctrlFrame) {
	depth := len(f.ctrl)
	if depth < cap(f.ctrl) {
		stale := f.ctrl[:cap(f.ctrl)][depth].mergeIndex
		switch {
		case fr.mergeIndex == 0:
			fr.mergeIndex = stale
		case stale != 0 && stale != fr.mergeIndex:
			sc := f.scratchState()
			fresh := fr.mergeIndex
			sc.ctrlMergeTouched = max(sc.ctrlMergeTouched, int(stale), int(fresh))
			sc.ctrlMerges[stale-1] = sc.ctrlMerges[fresh-1]
			sc.ctrlMerges[fresh-1] = ctrlFrameMerge{}
			moveCtrlSidecarSlot(&sc.ctrlRoots, stale, fresh)
			if int(fresh) == len(sc.ctrlMerges) {
				sc.ctrlMerges = sc.ctrlMerges[:len(sc.ctrlMerges)-1]
			}
			fr.mergeIndex = stale
		}
	}
	if fr.has(ctrlLoopCallFree) {
		f.callFreeLoopDepth++
	}
	fr.callFreeLoopPrefix = f.callFreeLoopDepth
	fr.ehDepth = uint16(f.ehTryDepth)
	// Base heights and detached if recipes are fixed before push.
	if fr.height != 0 || fr.has(ctrlIfDeferredPrefix) {
		f.nonzeroCtrlHeights++
	}
	f.ctrl = append(f.ctrl, *fr)
}

func (f *zT1Body) frameBranchState(fr *ctrlFrame) []locState {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.branchState
	}
	return nil
}

func (f *zT1Body) frameEntryState(fr *ctrlFrame) []locState {
	if merge := f.ctrlMerge(fr); merge != nil {
		return merge.entryState
	}
	return nil
}

func (f *zT1Body) setFrameBranchState(fr *ctrlFrame, state []locState) {
	if state != nil {
		f.ensureCtrlMerge(fr).branchState = state
	}
}

func (f *zT1Body) setFrameEntryState(fr *ctrlFrame, state []locState) {
	if state != nil {
		f.ensureCtrlMerge(fr).entryState = state
	}
}

func (f *zT1Body) frameBaseGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasBaseGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height {
		return roots.flags[:fr.height]
	}
	return nil
}

func (fr *ctrlFrame) appendParameterTypes(dst []machineType) []machineType {
	return append(dst, fr.types[:fr.paramN]...)
}

func (fr *ctrlFrame) appendResultTypes(dst []machineType) []machineType {
	if fr.resultN == 1 && fr.types == nil {
		return append(dst, fr.res0)
	}
	return append(dst, fr.types[fr.paramN:fr.paramN+fr.resultN]...)
}

func (f *zT1Body) setFrameBaseTypePrefix(fr *ctrlFrame, height int) {
	if height < 0 || height > f.depth() {
		panic("amd64: invalid control base-type prefix height")
	}
	fr.height = height
	fr.set(ctrlBaseTypesSet, true)
	start := int(f.controlBaseTypeN)
	storage := f.scratchState().functionResultTypeArena[:]
	if start+height <= len(storage) {
		top := f.logicalStackRootAtDepth(height)
		for i := height - 1; i >= 0; i-- {
			if top == f.s.head {
				panic("amd64: control base-type prefix ended before its height")
			}
			storage[start+i] = rootMachineType(top)
			top = f.s.prev(f.s.baseOfValentBlock(top))
		}
		fr.setBaseTypeRange(start, height)
		f.controlBaseTypeN += uint8(height)
		return
	}
	// Large prefixes are immutable below their control frame. Retain the existing
	// operand-root handle instead of hashing and copying the whole type prefix for
	// each nested frame.
	f.ensureCtrlMerge(fr).baseTypeTop = f.logicalStackRootAtDepth(height)
	fr.set(ctrlColdBaseTypes, true)
}

// logicalStackRootAtDepth returns the top logical operand at the requested
// height. The common nested-control case skips only block parameters, so it does
// not rescan or copy the unchanged prefix.
func (f *zT1Body) logicalStackRootAtDepth(height int) *elem {
	if height < 0 || height > f.depth() {
		panic("amd64: logical stack depth out of range")
	}
	cur := f.s.back()
	for depth := f.depth(); depth > height; depth-- {
		if cur == nil || cur == f.s.head {
			panic("amd64: logical stack ended before requested depth")
		}
		cur = f.s.prev(f.s.baseOfValentBlock(cur))
	}
	return cur
}

func (f *zT1Body) frameBaseTypes(fr *ctrlFrame) []machineType {
	if fr.has(ctrlColdBaseTypes) {
		out := f.tmpTypes[:0]
		if cap(out) < fr.height {
			out = make([]machineType, fr.height)
		} else {
			out = out[:fr.height]
		}
		merge := f.ctrlMerge(fr)
		if merge == nil {
			panic("amd64: cold control base has no prefix handle")
		}
		top := merge.baseTypeTop
		for i := fr.height - 1; i >= 0; i-- {
			if top == nil || top == f.s.head {
				panic("amd64: cold control base prefix ended before its height")
			}
			out[i] = rootMachineType(top)
			top = f.s.prev(f.s.baseOfValentBlock(top))
		}
		f.tmpTypes = out
		return out
	}
	start := fr.baseTypeStart()
	return f.scratchState().functionResultTypeArena[start : start+fr.baseTypeCount()]
}

func (f *zT1Body) releaseFrameBaseTypes(fr *ctrlFrame) {
	if !fr.has(ctrlBaseTypesSet) {
		return
	}
	if fr.has(ctrlColdBaseTypes) {
		return
	}
	start := fr.baseTypeStart()
	end := start + fr.baseTypeCount()
	if end != int(f.controlBaseTypeN) {
		panic(fmt.Sprintf("amd64: control base-type arena released out of order: range [%d,%d), top %d", start, end, f.controlBaseTypeN))
	}
	f.controlBaseTypeN = uint8(start)
}

func (f *zT1Body) frameEndSites(fr *ctrlFrame) (uint32, uint32, []uint32) {
	if fr.kind != cfLoop {
		if cold := f.ctrlMerge(fr); cold != nil {
			return cold.firstEndSite, cold.secondEndSite, cold.ends
		}
	}
	return 0, 0, nil
}

func (f *zT1Body) patchFrameEndSites(first, second uint32, overflow []uint32) {
	if first != 0 {
		f.a.PatchRel32(int(first-1), f.a.Len())
	}
	if second != 0 {
		f.a.PatchRel32(int(second-1), f.a.Len())
	}
	for _, packed := range overflow {
		f.a.PatchRel32(int(packed-1), f.a.Len())
	}
}

func (f *zT1Body) frameParamGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasParamGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN {
		return roots.flags[fr.height : fr.height+fr.paramN]
	}
	return nil
}

func (f *zT1Body) frameResultGCRoots(fr *ctrlFrame) []bool {
	if !fr.has(ctrlHasResultGCRoots) {
		return nil
	}
	if roots := f.ctrlRoots(fr); roots != nil && len(roots.flags) >= fr.height+fr.paramN+fr.resultN {
		start := fr.height + fr.paramN
		return roots.flags[start : start+fr.resultN]
	}
	return nil
}

func (f *zT1Body) ensureFrameGCRootFlags(fr *ctrlFrame) []bool {
	roots := f.ensureCtrlRoots(fr)
	n := fr.height + fr.paramN + fr.resultN
	if len(roots.flags) < n {
		flags := make([]bool, n)
		copy(flags, roots.flags)
		roots.flags = flags
	}
	return roots.flags[:n]
}

func (f *zT1Body) setFrameResultGCRoot(fr *ctrlFrame, index int) {
	flags := f.ensureFrameGCRootFlags(fr)
	flags[fr.height+fr.paramN+index] = true
	fr.set(ctrlHasResultGCRoots, true)
}

func (f *zT1Body) convergeFrameBranchState(fr *ctrlFrame) {
	if !f.usesCalls {
		f.reconcileLocals()
		return
	}
	state := f.frameBranchState(fr)
	established := state != nil
	f.convergeEdgeTo(&state)
	if !established {
		f.setFrameBranchState(fr, state)
	}
}

func (f *zT1Body) convergeFrameEntryState(fr *ctrlFrame) {
	if !f.usesCalls {
		f.reconcileLocals()
		return
	}
	state := f.frameEntryState(fr)
	established := state != nil
	f.convergeEdgeTo(&state)
	if !established {
		f.setFrameEntryState(fr, state)
	}
}

type ehCatchClause struct {
	tag       uint32
	frame     uint32
	matchSite uint32
	kind      wasm.CatchKind
	scalarN   uint8
	payloadN  uint8
	rootIndex uint16
	// firstType is the machine type of payload 0, the only one delivered in a
	// register (single-result merge); wider payloads always go through slots.
	firstType machineType
	// gcParams marks tag parameters that are collector references and so
	// live in the GC lanes of the shared payload layout.
	gcParams uint8
}

// lane returns the payload lane of the clause tag's parameter i.
func (c *ehCatchClause) lane(i int) int {
	if c.gcParams&(1<<i) != 0 {
		return shared.EHGCLaneBase + i
	}
	return i
}

// --- operand-stack canonicalization ---

func rootMachineType(root *elem) machineType {
	typ := root.st.typ
	if root.isDeferred() && root.valueType() != mtNone {
		typ = root.valueType()
	}
	return typ
}

func slotsOfTypes(types []machineType) int {
	n := 0
	for _, typ := range types {
		n += typ.stackSlots()
	}
	return n
}

func typesOfVals(vals []wasm.ValType) []machineType {
	types := make([]machineType, len(vals))
	for i, val := range vals {
		types[i] = mtOf(val)
	}
	return types
}

// depth returns the number of logical operands (valent-block roots) on the stack.
func (f *zT1Body) depth() int {
	return int(f.s.logicalDepth)
}

// rootsBottomToTop returns the logical operands in bottom-to-top order.
// The returned scratch slice is valid only until the next helper using f.tmpRoots.
func (f *zT1Body) rootsBottomToTop() []*elem {
	rs := f.tmpRoots[:0]
	for cur := f.s.prev(f.s.head); cur != f.s.head; cur = f.s.prev(f.s.baseOfValentBlock(cur)) {
		rs = append(rs, cur)
	}
	for i, j := 0, len(rs)-1; i < j; i, j = i+1, j-1 {
		rs[i], rs[j] = rs[j], rs[i]
	}
	f.tmpRoots = rs
	f.tmpRootsWritten = max(f.tmpRootsWritten, len(rs))
	return rs
}

func (f *zT1Body) logicalTypes(roots []*elem) []machineType {
	types := f.tmpTypes[:0]
	for _, root := range roots {
		types = append(types, rootMachineType(root))
	}
	f.tmpTypes = types
	return types
}

func slotOfLogicalTypes(types []machineType, logical int) int {
	if logical < 0 || logical > len(types) {
		panic("amd64: logical stack index out of range")
	}
	return slotsOfTypes(types[:logical])
}

func (f *zT1Body) currentLogicalTypes() []machineType { return f.logicalTypes(f.rootsBottomToTop()) }

func gcRootFlags(roots []*elem) []bool {
	var flags []bool
	for i, root := range roots {
		if !root.isValue() || !root.st.hasGCRoot() {
			continue
		}
		if flags == nil {
			flags = make([]bool, len(roots))
		}
		flags[i] = true
	}
	return flags
}

func (f *zT1Body) captureGCFrameShape(fr *ctrlFrame) {
	if !f.s.hasGCRoots {
		return
	}
	roots := f.rootsBottomToTop()
	if fr.height < 0 || fr.height+fr.paramN > len(roots) {
		return
	}
	var flags []bool
	for i, root := range roots[:fr.height+fr.paramN] {
		if !root.isValue() || !root.st.hasGCRoot() {
			continue
		}
		if flags == nil {
			flags = make([]bool, fr.height+fr.paramN+fr.resultN)
		}
		flags[i] = true
		if i < fr.height {
			fr.set(ctrlHasBaseGCRoots, true)
		} else {
			fr.set(ctrlHasParamGCRoots, true)
		}
	}
	if flags != nil {
		f.ensureCtrlRoots(fr).flags = flags
	}
}

func (f *zT1Body) recordGCBranchResults(fr *ctrlFrame, n int) {
	if n == 0 || !f.s.hasGCRoots {
		return
	}
	f.recordGCBranchResultRoots(fr, n, f.rootsBottomToTop())
}

func (f *zT1Body) recordGCBranchResultRoots(fr *ctrlFrame, n int, roots []*elem) {
	if n > len(roots) {
		return
	}
	resultRoots := roots[len(roots)-n:]
	for i, root := range resultRoots {
		if !root.isValue() || !root.st.hasGCRoot() {
			continue
		}
		f.setFrameResultGCRoot(fr, i)
	}
}

func frameGCRootFlags(base, suffix []bool, baseLen int) []bool {
	if len(base)+len(suffix) == 0 {
		return nil
	}
	prefixLen := len(base)
	if len(suffix) > 0 && baseLen > prefixLen {
		prefixLen = baseLen
	}
	flags := make([]bool, prefixLen+len(suffix))
	copy(flags, base)
	copy(flags[prefixLen:], suffix)
	return flags
}

func (f *zT1Body) moveBranchValues(fr *ctrlFrame, d, a int) {
	// An empty edge has no values or result roots to reconcile.
	if a == 0 && !regallocCheckEnabled {
		return
	}
	roots := f.rootsBottomToTop()
	if fr.kind != cfLoop && a != 0 && f.s.hasGCRoots {
		f.recordGCBranchResultRoots(fr, a, roots)
	}
	types := f.logicalTypes(roots)
	fromSlot := slotOfLogicalTypes(types, d-a)
	toSlot := slotsOfTypes(f.frameBaseTypes(fr))
	nSlots := slotOfLogicalTypes(types, d) - fromSlot
	f.moveSlots(fromSlot, toSlot, nSlots)
}

func (f *zT1Body) frameDepthTypes(base, suffix []machineType) []machineType {
	out := f.tmpTypes[:0]
	out = append(out, base...)
	out = append(out, suffix...)
	f.tmpTypes = out
	return out
}

func (f *zT1Body) frameDepthTypesForFrame(fr *ctrlFrame, parameters bool) []machineType {
	out := f.tmpTypes[:0]
	out = append(out, f.frameBaseTypes(fr)...)
	if parameters {
		out = fr.appendParameterTypes(out)
	} else {
		out = fr.appendResultTypes(out)
	}
	f.tmpTypes = out
	return out
}

// flush materializes every operand into canonical frame slots, condensing
// deferred nodes, then rebuilds the stack model as canonical slot entries with
// all registers freed. v128 values occupy two adjacent 8-byte slots.
func (f *zT1Body) flush() {
	f.flushWithPressure(false)
}

// flushWrapper reserves register headroom before canonicalizing the operand
// image consumed by an ordinary wrapper-ABI call.
func (f *zT1Body) flushWrapper() {
	f.flushWithPressure(true)
}

func (f *zT1Body) flushWithPressure(stageRegisterPressure bool) {
	f.stats.addFlush()
	f.invalidateGlobalsCache() // the cached cell ptr must not span a call/control boundary
	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	if f.gcResolved.valid && f.gcResolved.spill {
		f.invalidateGCResolvedObject()
	}
	if f.s.canonicalSlots {
		return
	}
	roots := f.rootsBottomToTop()
	if regallocCheckEnabled {
		f.checkBeginFlush(roots)
		defer f.checkEndFlush()
	}
	// A storage replacement can conservatively invalidate the layout bit even
	// when every logical operand still names its canonical slot. Recognize that
	// case once; subsequent adjacent control boundaries then take the constant-
	// time path above instead of rescanning and rebuilding the same prefix.
	if canonicalSlotLayout(roots) {
		f.s.canonicalSlots = true
		return
	}
	gcRoots := f.tmpGCRoots[:0]
	canonicalEnd := 0
	for _, root := range roots {
		canonicalEnd += rootMachineType(root).stackSlots()
		gcRoots = append(gcRoots, root.isValue() && root.st.hasGCRoot())
	}
	f.tmpGCRoots = gcRoots
	if f.flushWideStack(roots, gcRoots, stageRegisterPressure) {
		return
	}
	// A deferred root can spill a later value during this loop. Its new home
	// must stay above every canonical destination that is about to be written.
	oldFloor := f.spillFloor
	f.spillFloor = max(oldFloor, canonicalEnd)
	types := f.tmpTypes[:0]
	slot := 0
	for _, root := range roots {
		typ := rootMachineType(root)
		if typ == mtCustom {
			panic("custom value cannot cross a control-flow or ordinary call boundary")
		}
		types = append(types, typ)
		if root.isValue() && root.st.kind == stSlot && root.st.slotIndex() == slot && root.st.typ == typ {
			slot += typ.stackSlots()
			continue // already canonical
		}
		if typ == mtV128 {
			x := f.materializeV128(root)
			f.mov128StoreDisp(RSP, f.spillOff(slot), x)
			f.releaseF(x)
			slot += 2
			continue
		}
		if root.isValue() && (root.st.kind == stLocalReg || root.st.kind == stGlobReg) {
			if root.st.typ.isFloat() {
				f.a.FStoreDisp(RSP, f.spillOff(slot), root.st.reg, true)
			} else {
				f.a.Store64(RSP, f.spillOff(slot), root.st.reg) // copy pinned local/global's value; never release
			}
			slot++
			continue
		}
		if root.isValue() && root.st.typ.isFloat() {
			x := f.materializeF(root)
			f.a.FStoreDisp(RSP, f.spillOff(slot), x, true) // 8B store
			f.releaseF(x)
			slot++
			continue
		}
		r := f.materialize(root)
		f.a.Store64(RSP, f.spillOff(slot), r)
		f.release(r)
		slot++
	}
	f.spillFloor = oldFloor
	f.tmpTypes = types
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

func canonicalSlotLayout(roots []*elem) bool {
	slot := 0
	for _, root := range roots {
		typ := rootMachineType(root)
		if typ == mtCustom || !root.isValue() || root.st.kind != stSlot || root.st.slotIndex() != slot || root.st.typ != typ {
			return false
		}
		slot += typ.stackSlots()
	}
	return true
}

// flushWideStack stages hazardous or register-pressure-constrained operand
// stacks in a disjoint frame range before copying them to canonical slots. A
// value already spilled below its destination may be overwritten by an earlier
// canonical store before it is reloaded, including children of deferred roots;
// stack width alone is not a hazard.
func (f *zT1Body) flushWideStack(roots []*elem, gcRoots []bool, stageRegisterPressure bool) bool {
	types := f.tmpFlushTypes[:0]
	total, gpValues, fpValues := 0, 0, 0
	needsStage := false
	for _, root := range roots {
		typ := rootMachineType(root)
		types = append(types, typ)
		if root.isValue() && root.st.kind == stSlot && root.st.slotIndex() < total ||
			root.isDeferred() && f.flushSpillBefore(root, total) {
			needsStage = true
		}
		if typ.isFloat() || typ.isV128() {
			fpValues++
		} else {
			gpValues++
		}
		total += typ.stackSlots()
	}
	if stageRegisterPressure {
		// Keep the scratch-register reserve available while materializing deferred
		// wrapper arguments. Otherwise a flush that begins with no spilled roots
		// can create a later low-slot spill, then overwrite it before that operand
		// is visited.
		gpBlocked := f.pinnedLocalMask.union(f.reserved)
		gpBudget := 0
		for _, reg := range gpAlloc {
			if !gpBlocked.has(reg) {
				gpBudget++
			}
		}
		if gpValues > max(0, gpBudget-numScratchGP) {
			needsStage = true
		}
		fpBlocked := f.fpinnedLocalMask.union(f.fconstMask()).union(f.v128ConstMask())
		fpBudget := 0
		for reg := Reg(0); reg < 16; reg++ {
			if !fpBlocked.has(reg) {
				fpBudget++
			}
		}
		if fpValues > fpBudget {
			needsStage = true
		}
	}
	f.tmpFlushTypes = types
	if !needsStage {
		return false
	}

	stageBase := f.curSpillSlot()
	if stageBase < total {
		stageBase = total
	}
	stageEnd := stageBase + total
	if stageEnd > f.maxSpill {
		f.maxSpill = stageEnd
	}
	oldFloor := f.spillFloor
	f.spillFloor = stageEnd // allocator spills must not overwrite staged values

	slot := stageBase
	for i, root := range roots {
		typ := types[i]
		switch {
		case typ == mtV128:
			x := f.materializeV128(root)
			f.mov128StoreDisp(RSP, f.spillOff(slot), x)
			f.releaseF(x)
		case typ.isFloat():
			x := f.materializeF(root)
			f.a.FStoreDisp(RSP, f.spillOff(slot), x, true)
			f.releaseF(x)
		default:
			r := f.materialize(root)
			f.a.Store64(RSP, f.spillOff(slot), r)
			f.release(r)
		}
		slot += typ.stackSlots()
	}
	f.spillFloor = oldFloor

	f.moveSlots(stageBase, 0, total)
	f.setDepthTypesWithGCRoots(types, gcRoots)
	return true
}

// flushSpillBefore finds existing deferred inputs that an earlier canonical
// store would overwrite. New spills are separately protected by spillFloor.
// Existing maxDeferDepth bounds this walk to maxDeferDepth+1 simultaneous calls
// including the leaf, the same trees already traversed by materialization.
func (f *zT1Body) flushSpillBefore(root *elem, destination int) bool {
	if root == nil || destination == 0 {
		return false
	}
	if root.isValue() {
		return root.st.kind == stSlot && root.st.slotIndex() < destination
	}
	return root.isDeferred() &&
		(f.flushSpillBefore(f.s.child0(root), destination) || f.flushSpillBefore(f.s.child1(root), destination))
}

// setDepth consumes the top operands while preserving the exact machine types
// (and therefore slot widths) of the l values below them.
func (f *zT1Body) setDepth(l int) {
	roots := f.rootsBottomToTop()
	if l < 0 || l > len(roots) {
		panic("amd64: invalid operand depth")
	}
	types := f.tmpTypes[:0]
	gcRoots := f.tmpGCRoots[:0]
	for _, root := range roots[:l] {
		types = append(types, root.st.typ)
		gcRoots = append(gcRoots, root.isValue() && root.st.hasGCRoot())
	}
	f.tmpTypes = types
	f.tmpGCRoots = gcRoots
	f.setDepthTypesWithGCRoots(types, gcRoots)
}

func (f *zT1Body) setDepthTypes(types []machineType) {
	f.setDepthTypesWithGCRoots(types, nil)
}

func (f *zT1Body) setDepthTypesWithGCRoots(types []machineType, gcRoots []bool) {
	f.s.head.prev, f.s.head.next = sentinelNodeID, sentinelNodeID
	f.s.pendingPrefix = nil
	// The old list is detached; rebuild both live spill summaries from scratch.
	f.s.spillExtent, f.s.spillExtentValid, f.s.spilledPrefix = 0, true, nil
	f.s.logicalDepth = 0
	f.s.canonicalSlots = false
	f.s.hasGCRoots = false
	slot := 0
	canonical := true
	for i, typ := range types {
		if typ == mtCustom {
			canonical = false
		}
		value := f.pushValue(storage{kind: stSlot, typ: typ, aux: uint32(slot)})
		if i < len(gcRoots) {
			f.setStackGCRoot(value, gcRoots[i])
		}
		slot += typ.stackSlots()
	}
	if slot > f.maxSpill {
		f.maxSpill = slot
	}
	f.s.canonicalSlots = canonical
	clear(f.regUser[:])
	clear(f.fregUser[:])
	f.pinned = 0
	// A straight-line GC address survives stack canonicalization. Its register
	// remains owned by the cache until an effect or source assignment clears it.
	if f.gcResolved.valid && !f.gcResolved.spill {
		f.pinned = f.pinned.add(f.gcResolved.reg)
	}
	f.fpinned = 0
	f.s.rewindPending = canonical && f.s.cur != 0
}

// moveSlots copies n canonical slots from [fromBase, fromBase+n) to
// [toBase, toBase+n). Avoids clobbering any register currently pinned by a
// caller (e.g. descriptorRegisterCall pinning code in RAX across flush).
func (f *zT1Body) moveSlots(fromBase, toBase, n int) {
	if regallocCheckEnabled {
		done := f.checkBeginSlots(fromBase, toBase, n)
		defer done()
	}

	if fromBase == toBase {
		return
	}
	scratch := RAX
	ownedScratch := false
	if f.pinned.has(RAX) {
		scratch = f.allocReg(0)
		ownedScratch = true
	}
	for i := 0; i < n; i++ {
		f.a.Load64(scratch, RSP, f.spillOff(fromBase+i))
		f.a.Store64(RSP, f.spillOff(toBase+i), scratch)
	}
	if ownedScratch {
		f.release(scratch)
	}
}

// --- block types ---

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

// blockType decodes a block's parameter and result types and the first result's
// machine type.
func (f *zT1Body) blockType(r *wasm.Reader) (params, results, frameTypes []machineType, res0 machineType, err error) {
	b, ok := r.Peek()
	if !ok {
		return nil, nil, nil, mtNone, fmt.Errorf("eof in blocktype")
	}
	if b == 0x40 { // empty
		_, _ = r.Byte()
		return nil, nil, nil, mtNone, nil
	}
	if isValByte(b) {
		_, _ = r.Byte()
		mt := valByteMT(b)
		return nil, nil, nil, mt, nil
	}
	if b == 0x63 || b == 0x64 { // ref null <heaptype> / ref <heaptype>
		_, _ = r.Byte()
		if next, ok := r.Peek(); ok && next == 0x62 { // exact indexed heap prefix
			_, _ = r.Byte()
		}
		if _, e := r.S33(); e != nil {
			return nil, nil, nil, mtNone, e
		}
		return nil, nil, nil, mtI64, nil
	}
	if buildfeatures.MultiValue == 0 {
		return nil, nil, nil, mtNone, fmt.Errorf("multi-value is disabled in this build")
	}
	return f.indexedBlockType(r)
}

func (f *zT1Body) indexedBlockType(r *wasm.Reader) (params, results, frameTypes []machineType, res0 machineType, err error) {
	x, e := r.I64()
	if e != nil {
		return nil, nil, nil, mtNone, e
	}
	if x < 0 {
		return nil, nil, nil, mtNone, fmt.Errorf("bad blocktype index %d", x)
	}
	ft, ok := f.m.TypeFunc(uint32(x))
	if !ok {
		return nil, nil, nil, mtNone, fmt.Errorf("bad blocktype index %d", x)
	}
	r0 := mtNone
	if len(ft.Results) > 0 {
		r0 = mtOf(ft.Results[0])
	}
	frameTypes = make([]machineType, len(ft.Params)+len(ft.Results))
	for i, typ := range ft.Params {
		frameTypes[i] = mtOf(typ)
	}
	for i, typ := range ft.Results {
		frameTypes[len(ft.Params)+i] = mtOf(typ)
	}
	return frameTypes[:len(ft.Params)], frameTypes[len(ft.Params):], frameTypes, r0, nil
}

// placeSingleResult produces the single result value (top of the operand stack)
// directly in the return register — RAX (int) or XMM0 (float) — the WARP target
// hint for returns, skipping the flush-to-slot + epilogue-reload round trip. Only
// used when f.singleRegResult holds.
func (f *zT1Body) placeSingleResult() {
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
			f.a.FMov(0, x, f.resultF64) // -> XMM0
			if regallocCheckEnabled {
				f.checkRestoreWrites(writes)
			}
		}
		f.releaseF(x)
	} else {
		f.condenseInto(e, RAX)
	}
	f.erase(e)
	// Register returns bypass flush. Retire the body cache before another
	// control-flow arm or an out-of-line helper reuses its register.
	f.invalidateGlobalsCache()
}

// reconcileMerge1 is the fall-through edge into a regMerge1 block: flush the
// operands below the result to their canonical slots and produce the single
// result directly in mergeReg (no slot store for the value itself).
func (f *zT1Body) reconcileMerge1(fr *ctrlFrame) {
	top := f.s.back()
	f.flushBelow(top)
	if fr.res0.isFloat() {
		x := f.materializeF(top)
		if x != mergeFReg {
			f.a.FMov(mergeFReg, x, fr.res0 == mtF64)
		}
		f.releaseF(x)
	} else {
		f.condenseInto(top, mergeReg)
	}
	f.erase(top)
}

// branchEdgeToMerge1 is a branch edge (br / br_if / br_table / fused) into a
// regMerge1 block: the result has already been flushed to its canonical slot at
// depth d-1; load it into mergeReg so the merge finds the value there. The slot
// copy is left intact so a br_if fall-through still sees the value.
func (f *zT1Body) branchEdgeToMerge1(fr *ctrlFrame, d int) {
	roots := f.rootsBottomToTop()
	if f.s.hasGCRoots {
		f.recordGCBranchResultRoots(fr, 1, roots)
	}
	slot := slotOfLogicalTypes(f.logicalTypes(roots), d-1)
	if fr.res0.isFloat() {
		f.a.FLoadDisp(mergeFReg, RSP, f.spillOff(slot), fr.res0 == mtF64)
	} else {
		f.a.Load64(mergeReg, RSP, f.spillOff(slot))
	}
}

// convergeBranchLocals converges pinned-local state for a br/br_if/br_table
// edge into fr's branch target. Function-frame targets (returns) need nothing —
// the locals die — so nothing is emitted, keeping conditional returns free.
func (f *zT1Body) convergeBranchLocals(fr *ctrlFrame) {
	if fr.kind == cfFunc {
		return
	}
	f.convergeFrameBranchState(fr)
}

type localStateSnapshot [64]locState

func (f *zT1Body) snapshotLocalStates() (localStateSnapshot, bool) {
	var snapshot localStateSnapshot
	if len(f.locals) > len(snapshot) {
		return snapshot, false
	}
	for x := range f.locals {
		snapshot[x] = f.locals[x].state
	}
	return snapshot, true
}

func (f *zT1Body) restoreLocalStates(snapshot localStateSnapshot) {
	for x := range f.locals {
		f.locals[x].state = snapshot[x]
	}
}

func (f *zT1Body) callFreeLoopExit(fi int) bool {
	if !f.opt(optCallFreeLoopColdExit) {
		return false
	}
	return fi >= 0 && fi < len(f.ctrl) && f.callFreeLoopDepth > f.ctrl[fi].callFreeLoopPrefix
}

// branchJump emits the jump for a branch that targets frame fr.
func (f *zT1Body) branchJump(fr *ctrlFrame) {
	switch fr.kind {
	case cfLoop:
		f.a.JmpBack(fr.controlSite)
	case cfFunc:
		// Result slots are canonical; this taken edge leaves the function.
		var writes regallocWriteMask
		if regallocCheckEnabled {
			writes = f.checkTerminalWrites()
		}
		// The caller already converged the result to slot 0 (fr.height == 0); with
		// the register-return hint the epilogue no longer reloads it, so load it
		// into the return register here so every exit agrees on RAX/XMM0 = result.
		if f.singleRegResult {
			if f.resultFloat {
				f.a.FLoadDisp(0, RSP, f.spillOff(0), f.resultF64)
			} else {
				f.a.Load64(RAX, RSP, f.spillOff(0))
			}
		}
		f.appendReturnSite(f.a.JmpPlaceholder())
		if regallocCheckEnabled {
			f.checkRestoreWrites(writes)
		}
	default:
		f.frameAddEnd(fr, f.a.JmpPlaceholder())
		fr.set(ctrlEndReachable, true)
	}
}

// --- control opcodes ---

// scanLoopCallFree scans from a loop body's first opcode to its matching end.
// The module-aware classifier keeps every proposal immediate synchronized; any
// uncertainty conservatively rejects the proof.
const maxCallFreeLoopLookaheadBytes = 64 << 10

func scanLoopCallFree(r *wasm.Reader, classifier wasm.ModuleInstructionClassifier, gcStructHelpers bool, pinnedLocals []int) (bool, uint64) {
	budget := 0
	ok, writes, _, _ := scanLoopCallFreeDetails(r, classifier, gcStructHelpers, pinnedLocals, false, &budget)
	return ok, writes
}

// scanLoopCallFreeDetails also picks one float constant while the
// existing loop proof is walking the body. No second bytecode pass is needed.
func scanLoopCallFreeDetails(r *wasm.Reader, classifier wasm.ModuleInstructionClassifier, gcStructHelpers bool, pinnedLocals []int, wantFloat bool, budget *int) (bool, uint64, storage, bool) {
	if budget == nil || *budget >= maxCallFreeLoopLookaheadBytes {
		return false, 0, storage{}, false
	}
	r2 := *r
	depth := 0
	var writes uint64
	brTable := false
	nestedLoop := false
	hasInnerControl := false
	type candidate struct {
		st    storage
		score uint32
	}
	var candidates [16]candidate
	n, steps := 0, 0
	floatSafe := true
	var imm wasm.InstructionImmediate
scan:
	for {
		before := r2.Offset()
		op, err := r2.Byte()
		if err != nil {
			return false, 0, storage{}, false
		}
		// Immediate-free instructions cannot write a local, introduce control,
		// select a float literal, or call a GC/atomic helper. Keep their proof
		// step scalar instead of clearing and filling an unused immediate record.
		if op >= 0x45 && op <= 0xc4 {
			if *budget == maxCallFreeLoopLookaheadBytes {
				return false, 0, storage{}, false
			}
			*budget++
			steps++
			continue
		}
		if _, simple := wasm.ImmediateFreeInstructionKind(op); simple {
			if *budget == maxCallFreeLoopLookaheadBytes {
				return false, 0, storage{}, false
			}
			*budget++
			steps++
			continue
		}
		// The proof observes only calls, local writes, bulk effects and float
		// literals. Decode ordinary scalar forms without an unused full record.
		kind, index, bulk := wasm.InstrInvalid, uint32(0), false
		var floatBits int64
		if op >= 0x28 && op <= 0x3e {
			err = classifier.SkipScalarMemoryImmediate(&r2)
		} else {
			switch op {
			case 0x05, 0x0b: // else/end have no immediate or proof effect.
			case 0x20, 0x23, 0x24, 0x0c, 0x0d, 0xd2, 0xd5, 0xd6:
				_, err = r2.U32()
			case 0x21, 0x22:
				index, err = r2.U32()
				kind = wasm.InstrLocalSet
			case 0x10, 0x12, 0x14, 0x15:
				_, err = r2.U32()
				kind = wasm.InstrCall
			case 0x41:
				_, err = r2.I32()
			case 0x42:
				_, err = r2.I64()
			case 0x43:
				var bits uint32
				bits, err = r2.LEU32()
				floatBits = int64(bits)
			case 0x44:
				var bits uint64
				bits, err = r2.LEU64()
				floatBits = int64(bits)
			default:
				err = classifier.ClassifyInto(&r2, op, &imm)
				kind, index, bulk = imm.Kind, imm.Index, imm.UsesBulkMemory
			}
		}
		if err != nil {
			used := min(maxCallFreeLoopLookaheadBytes-*budget, r2.Offset()-before)
			*budget += used
			return false, 0, storage{}, false
		}
		consumed := r2.Offset() - before
		remaining := maxCallFreeLoopLookaheadBytes - *budget
		if consumed > remaining {
			*budget = maxCallFreeLoopLookaheadBytes
			return false, 0, storage{}, false
		}
		*budget += consumed
		if wantFloat && steps < 256 && (op == 0x43 || op == 0x44) {
			st := storage{kind: stConst, typ: mtF32, cval: floatBits}
			if op == 0x44 {
				st.typ = mtF64
			}
			weight := uint32(1) << min(depth*2, 8)
			found := false
			for i := 0; i < n; i++ {
				if candidates[i].st.typ == st.typ && candidates[i].st.cval == st.cval {
					candidates[i].score += weight
					found = true
					break
				}
			}
			if !found && n < len(candidates) {
				candidates[n] = candidate{st: st, score: weight}
				n++
			}
		}
		steps++
		if op == 0x02 || op == 0x04 || op == 0x1f {
			hasInnerControl = true
		}
		switch kind {
		case wasm.InstrCall, wasm.InstrCallIndirect, wasm.InstrReturnCall,
			wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef,
			wasm.InstrMemoryGrow:
			return false, 0, storage{}, false
		case wasm.InstrTableSet, wasm.InstrTableInit, wasm.InstrTableCopy,
			wasm.InstrTableGrow, wasm.InstrTableFill:
			floatSafe = false // GC table helpers may call even in a numeric loop.
		case wasm.InstrLocalSet, wasm.InstrLocalTee:
			for i, x := range pinnedLocals {
				if uint32(x) == index {
					writes |= uint64(1) << i
					break
				}
			}
		case wasm.InstrBrTable:
			// br_table first reconciles every pin to its frame slot. Its
			// per-target stubs then undo register-only loop state, often on
			// the hot path. Keep the existing stack convergence there.
			brTable = true
		}
		if gcOrAtomicInstructionMayCall(kind, gcStructHelpers) {
			return false, 0, storage{}, false
		}
		if bulk {
			floatSafe = false
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1f:
			if op == 0x03 {
				nestedLoop = true
			}
			depth++
		case 0x0b:
			if depth == 0 {
				// Nested loop entries already reconcile their own pin state. An
				// outer register-only header can add stores at that inner entry
				// without removing stores on its hot backedge. Inner blocks and
				// ifs likewise create merge edges where the weaker register-only
				// state adds reconciliation outside the loop latch.
				if brTable || nestedLoop || hasInnerControl {
					writes = 0
				}
				break scan
			}
			depth--
		}
	}
	if !wantFloat || !floatSafe || n == 0 {
		return true, writes, storage{}, false
	}
	best := 0
	for i := 1; i < n; i++ {
		if candidates[i].score > candidates[best].score {
			best = i
		}
	}
	return true, writes, candidates[best].st, true
}

// popBranchCondition protects the condition through the remaining stack flush.
// Variable shifts/division claim RCX/RAX/RDX, and wide slot copies use RAX.
// A borrowed local must also stay pinned after its stack reference is removed.
func (f *zT1Body) popBranchCondition() (Reg, bool) {
	reg, owned := f.materializeRead(f.popValue())
	if f.depth() != 0 && (reg == RAX || reg == RDX || reg == RCX) {
		safe := f.allocReg(maskOf(RAX, RDX, RCX))
		f.a.MovRegReg32(safe, reg)
		if owned {
			f.release(reg)
		}
		reg, owned = safe, true
	}
	f.pinned = f.pinned.add(reg)
	return reg, owned
}

// keepBlockOperands admits only a small, flat operand prefix. Keeping deferred
// trees here can multiply the work in later local-reference scans.
func (f *zT1Body) keepBlockOperands() bool {
	const limit = 32
	if f.depth() > limit {
		return false
	}
	n := 0
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if n == limit || e.isDeferred() || e.st.typ == mtCustom {
			return false
		}
		n++
	}
	return true
}

func (f *zT1Body) opBlock(r *wasm.Reader, op byte) error {
	if op == 0x03 {
		f.localConstMask = 0
	}
	return f.opBlockPlain(r, op)
}

func (f *zT1Body) opBlockPlain(r *wasm.Reader, op byte) error {
	signature := *r
	paramTypes, resultTypes, frameTypes, res0, err := f.blockType(r)
	if err != nil {
		return err
	}
	pN, rN := len(paramTypes), len(resultTypes)
	if frameTypes == nil && res0 != mtNone {
		rN = 1
	}
	kind := cfBlock
	if op == 0x03 {
		kind = cfLoop
	} else if op == 0x04 {
		kind = cfIf
	}
	fr := ctrlFrame{kind: kind, paramN: pN, resultN: rN, controlSite: -1, res0: res0, types: frameTypes}
	fr.set(ctrlGCIfAllocationCast, buildfeatures.GC != 0 && kind == cfIf && !f.unreachable && pN == 0 && rN == 1 && res0 == mtI64 &&
		f.gcIfReferenceResult(signature) && f.provedGCIfAllocationCast(r))
	fr.setFloatConstBase(len(f.fconsts) - f.funcFConstBase)
	fr.set(ctrlEntryUnreachable, f.unreachable)
	if !f.coldLarge && f.straightLineBlock(r, kind, pN, rN, res0, signature) {
		fr.controlSite = straightLineBlockSite
	}
	if kind == cfLoop {
		fr.branchN = uint32(pN)
	} else {
		fr.branchN = uint32(rN)
	}
	// Phase 2/3: a block or if producing exactly one result (int → mergeReg, float
	// → mergeFReg) carries that value in a register across all its edges (fall-
	// through, else, br/br_if/br_table, and an if's cond-false passthrough) instead
	// of a frame slot. Excludes loops (params, back-edge) and multi-value.
	// The extended FP pin pool can own XMM11, the canonical FP merge register.
	// Keep those results in stack slots while its local home is reserved.
	fr.set(ctrlRegMerge1, f.regMerge && (kind == cfBlock || kind == cfIf) && rN == 1 && res0 != mtNone && res0 != mtV128 &&
		(!res0.isFloat() || !f.fpinnedLocalMask.has(mergeFReg)))
	var loopPinnedWrites uint64
	loopRegState := false
	var loopFloatConst storage
	loopFloatConstOK := false
	if !f.coldLarge && kind == cfLoop && !f.unreachable && f.usesCalls && !f.callFreeRegMerges() && !f.moduleEH && len(f.customInstructions) == 0 {
		loopRegState = f.opt(optLoopRegState) && len(f.pinnedLocals) <= 64
		var pins []int
		if loopRegState {
			pins = f.pinnedLocals
		}
		if callFree, writes, st, hasFloat := scanLoopCallFreeDetails(r, f.classifier, f.gcStructHelpers, pins, len(f.fconsts) < 2, &f.callFreeLoopLookaheadBytes); callFree {
			fr.set(ctrlLoopCallFree, true)
			loopPinnedWrites = writes
			loopFloatConst, loopFloatConstOK = st, hasFloat
			f.stats.peep("callfree-loop")
		}
	}
	if f.unreachable {
		f.pushCtrl(&fr)
		f.releaseCtrlMerge(&fr)
		return nil
	}
	if fr.isStraightLineBlock() {
		fr.set(ctrlRegMerge1, false)
		// Keep ordinary block-entry trap attribution without spilling the
		// nontrapping operands retained by this fallthrough frame.
		f.materializePendingTraps()
		fr.height = f.depth() - pN
		f.pushCtrl(&fr)
		f.stats.peep("straight-line-block")
		return nil
	}
	if kind == cfIf {
		if !f.coldLarge {
			f.deferIfPrefix(r, &fr)
		}
		cond := f.s.back()
		if isFusableBranchPredicate(cond) {
			f.flushBelow(cond)
			f.convergeFrameEntryState(&fr)
			cc := f.condenseToFlags(cond)
			if f.pinRelinquished {
				// Lazy zeros are already materialized; these reloads preserve flags.
				f.convergeFrameEntryState(&fr)
			}
			fr.height = f.depth() - pN
			f.setFrameBaseTypePrefix(&fr, fr.height)
			f.captureGCFrameShape(&fr)
			fr.controlSite = f.a.JccPlaceholder(invertCond(cc)) // to else/end when false
			f.pushCtrl(&fr)
			return nil
		}
		f.materializeTrapsBefore(cond)
		if cond.isDeferred() {
			f.condense(cond, regNone)
		}
		// Preserve older spill homes; an isolated owned predicate can remain
		// tracked without a canonical stack round trip.
		f.flushBranchPredicate(cond, false)
		f.convergeFrameEntryState(&fr)
		creg, cOwned := f.popBranchCondition()
		fr.height = f.depth() - pN
		f.setFrameBaseTypePrefix(&fr, fr.height)
		f.captureGCFrameShape(&fr)
		f.pinned = f.pinned.remove(creg)
		f.a.TestSelf(creg, false)
		if cOwned {
			f.release(creg)
		}
		f.restoreCallFreePins()
		fr.controlSite = f.a.JccPlaceholder(condE) // jz else/end
	} else {
		fr.height = f.depth() - pN
		f.setFrameBaseTypePrefix(&fr, fr.height)
		f.captureGCFrameShape(&fr)
		if kind == cfLoop {
			if !f.coldLarge {
				if homes, afterBindings, ok := f.planLoopLocalParams(r, &fr, signature); ok {
					f.materializePendingTraps()
					f.bindLoopLocalParams(homes, pN)
					f.flush()
					f.reconcileLocals()
					if err := r.JumpTo(afterBindings); err != nil {
						return err
					}
					homes.entryPadStart = uint32(f.a.Len())
					f.a.AlignLoop()
					fr.controlSite = f.a.Len()
					fr.set(ctrlLoopCallFree, true)
					f.pushCtrl(&fr)
					homes.depth = uint32(len(f.ctrl))
					f.loopLocalParams = homes
					f.stats.peep("loop-local-params")
					return nil
				}
			}
			// Finish deferred work before establishing loop-header homes. Eager
			// restoration hoists missing-pin reloads out of the loop body.
			f.flush()
			f.reconcileLocals()
			f.convergeFrameBranchState(&fr) // records the loop-header local homes
			if fr.has(ctrlLoopCallFree) && loopRegState && loopPinnedWrites != 0 {
				state := f.frameBranchState(&fr)
				for i := range state {
					if loopPinnedWrites&(uint64(1)<<i) != 0 && state[i] != lsReg {
						state[i] = lsReg
					}
				}
				// The initial edge has a clean slot, but a backedge may not.
				// Compile the body against the weaker, register-only guarantee.
				f.setLocalsState(state)
				f.stats.peep("callfree-loop-reg-state")
			}
		} else if pN != 0 && f.keepBlockOperands() {
			f.materializePendingLoads()
		} else {
			f.flush()
		}
		if kind == cfLoop {
			if loopFloatConstOK {
				if _, ok := f.preloadFloatConst(loopFloatConst); ok {
					f.stats.peep("callfree-loop-fconst")
				}
			}
			if f.compactLoopAlign32 {
				f.a.AlignLoop32()
				f.stats.peep("compact-loop-align32")
			} else if f.shouldAlignSingleFunctionTaskLoop64() {
				f.a.AlignLoop64()
			} else {
				f.a.AlignLoop()
			}
			fr.controlSite = f.a.Len()
			if f.interruptible && !f.pollBeforeBodyOnly {
				f.emitInterruptCheck(RSI) // RSI freed by the flush() above.
				f.lastLoopPollStart = fr.controlSite
				f.lastLoopPollEnd = f.a.Len()
			}
		}
	}
	f.pushCtrl(&fr)
	return nil
}

const (
	// A record is [prev, saved RSP, handler target, context anchor, tag, lanes...]
	// and a root slot mirrors its [tag, lanes...] block, so both copy as one
	// range. Lanes follow the module-independent shared payload layout.
	// EH bodies keep the ordinary header; its spare word holds CustomCtx.
	frEHCustomCtxOff   = 0
	ehContextAnchorOff = 24 // descriptor zero, replacing the saved linear-memory word
	ehMaxPayloadWords  = shared.MaxEHTagPayloadWords
	ehRecordSlots      = 5 + shared.EHPayloadLanes
	ehRootSlots        = 1 + shared.EHPayloadLanes
	// Historical fixed reservation, kept for modules built without body bytes.
	legacyEHTryRecords  = 4
	legacyEHRootRecords = 4
	// Catch clauses are a growable list dispatched with ordinary branches;
	// the bound only keeps one try_table's dispatch within branch range.
	maxEHCatches   = 1024
	ehPrevOff      = 0
	ehSavedRSPOff  = 8
	ehTargetOff    = 16
	ehTagOff       = 32
	offEHTagDirPtr = abi.EHTagDirPtrOffset
)

// The ordinary prefix of the stable native context has the same order as
// instanceContextOffsets. Make additions fail the build until this cold restore
// path is updated deliberately.
var _ [int(coreruntime.InstanceContextGCDomainOffset/8) - len(instanceContextOffsets)]struct{}
var _ [len(instanceContextOffsets) - int(coreruntime.InstanceContextGCDomainOffset/8)]struct{}

func (f *zT1Body) captureEHInstanceContext(recordOff int32) {
	// CustomCtx can change during synchronous host reentry; preserve this
	// activation's exact value in the otherwise unused ordinary frame header.
	f.a.Load64(RAX, RBX, -offCustomCtx)
	f.a.Store64(RSP, frEHCustomCtxOff, RAX)
	// Descriptor zero owns both the stable home and native-context pointers.
	// Reuse the record's former saved-RBX word, so spills and roots never move.
	f.a.Load64(RAX, RBX, -offFuncRefDescPtr)
	f.a.Store64(RSP, recordOff+ehContextAnchorOff, RAX)
}

func (f *zT1Body) restoreEHInstanceContext(recordOff int32) {
	f.a.Load64(RDX, RSP, recordOff+ehContextAnchorOff)
	f.a.Load64(RBX, RDX, coreruntime.TableEntryHomeLinMemOffset)
	f.a.Load64(RDX, RDX, coreruntime.FuncRefContextOffset)
	for i, basedataOff := range instanceContextOffsets[1:] {
		f.a.Load64(RAX, RDX, int32((i+1)*8))
		f.a.Store64(RBX, -basedataOff, RAX)
	}
	f.a.Load64(RAX, RDX, coreruntime.InstanceContextGCNativeViewOffset)
	f.a.Store64(RBX, -int32(abi.GCNativeViewPtrOffset), RAX)
	f.a.Load64(RAX, RDX, coreruntime.InstanceContextEHTagDirOffset)
	f.a.Store64(RBX, -int32(abi.EHTagDirPtrOffset), RAX)
	// The activation-specific value wins over the mutable native image.
	f.a.Load64(RAX, RSP, frEHCustomCtxOff)
	f.a.Store64(RBX, -offCustomCtx, RAX)
	if f.gcV6ABI {
		f.emitV6LoadPinnedRegs(RAX)
	}
}

func exceptionPayloadMachineType(typ wasm.ValType) (machineType, bool) {
	if wasm.EqualValType(typ, wasm.I32) || wasm.EqualValType(typ, wasm.I64) || wasm.EqualValType(typ, wasm.F32) || wasm.EqualValType(typ, wasm.F64) {
		return mtOf(typ), true
	}
	if typ.Kind() == wasm.ValRef {
		// One word; exception root maps decide which reference words the
		// collector scans.
		return mtI64, true
	}
	return mtNone, false
}

func moduleTagType(m *wasm.Module, index uint32) (wasm.TagType, bool) {
	for i := range m.Imports {
		im := &m.Imports[i]
		if im.Type.Kind != wasm.ExternTag {
			continue
		}
		if index == 0 {
			return im.Type.TagType(), true
		}
		index--
	}
	if int(index) >= len(m.Tags) {
		return wasm.TagType{}, false
	}
	return m.Tags[index], true
}

func (f *zT1Body) opTryTable(r *wasm.Reader) error {
	f.localConstMask = 0
	paramTypes, resultTypes, frameTypes, res0, err := f.blockType(r)
	if err != nil {
		return err
	}
	n, err := r.U32()
	if err != nil {
		return err
	}
	if n > maxEHCatches {
		return fmt.Errorf("bounded exception handling supports at most %d catches per try_table", maxEHCatches)
	}
	pN, rN := len(paramTypes), len(resultTypes)
	if frameTypes == nil && res0 != mtNone {
		rN = 1
	}
	fr := ctrlFrame{kind: cfTry, paramN: pN, resultN: rN, branchN: uint32(rN), controlSite: -1, res0: res0, types: frameTypes}
	fr.set(ctrlEntryUnreachable, f.unreachable)
	eh := f.ensureFrameEH(&fr)
	for i := uint32(0); i < n; i++ {
		kindByte, err := r.Byte()
		if err != nil {
			return err
		}
		kind := wasm.CatchKind(kindByte)
		clause := ehCatchClause{kind: kind}
		switch kind {
		case wasm.CatchTag, wasm.CatchRef:
			clause.tag, err = r.U32()
			if err != nil {
				return err
			}
			tagType, ok := moduleTagType(f.m, clause.tag)
			if !ok {
				return fmt.Errorf("bounded exception handling catch tag %d is unavailable", clause.tag)
			}
			var ft wasm.CompType
			if !f.m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > ehMaxPayloadWords {
				return fmt.Errorf("bounded exception handling catch tag %d signature unavailable", clause.tag)
			}
			clause.scalarN = uint8(len(ft.Params))
			clause.payloadN = clause.scalarN
			for j, typ := range ft.Params {
				mt, ok := exceptionPayloadMachineType(typ)
				if !ok {
					return fmt.Errorf("bounded exception handling requires scalar or reference tag payloads")
				}
				if j == 0 {
					clause.firstType = mt
				}
				if shared.EHPayloadLane(f.m, typ, j) != j {
					clause.gcParams |= 1 << j
				}
			}
			if kind == wasm.CatchRef {
				if f.ehRootCount >= f.ehRootCap {
					return fmt.Errorf("exception root %d exceeds the %d reserved for this function", f.ehRootCount, f.ehRootCap)
				}
				clause.rootIndex = uint16(f.ehRootCount)
				f.ehRootCount++
				if clause.payloadN == 0 {
					clause.firstType = mtI64
				}
				clause.payloadN++
			}
		case wasm.CatchAll:
		case wasm.CatchAllRef:
			if f.ehRootCount >= f.ehRootCap {
				return fmt.Errorf("exception root %d exceeds the %d reserved for this function", f.ehRootCount, f.ehRootCap)
			}
			clause.rootIndex = uint16(f.ehRootCount)
			f.ehRootCount++
			clause.firstType = mtI64
			clause.payloadN = 1
		default:
			return fmt.Errorf("bounded exception handling rejects unknown catch kind %d", kind)
		}
		label, err := r.U32()
		if err != nil {
			return err
		}
		frame := len(f.ctrl) - 1 - int(label)
		if frame < 0 {
			return errBadLabel
		}
		clause.frame = uint32(frame)
		if f.ctrl[frame].branchArity() != int(clause.payloadN) {
			return fmt.Errorf("bounded exception handler payload arity mismatch")
		}
		if kind == wasm.CatchRef || kind == wasm.CatchAllRef {
			f.ensureFrameEH(&f.ctrl[frame]).refResults |= 1 << (clause.payloadN - 1)
		}
		// The exception edge can arrive with only the conservative local-fact state
		// established before try_table. Intersect it at registration time just like
		// an ordinary branch; the out-of-line route restores physical locals only.
		// Catch dispatch writes canonical slots before jumping. Keep the target on
		// that representation instead of the ordinary single-result register merge.
		f.ctrl[frame].set(ctrlRegMerge1, false)
		eh.catches = append(eh.catches, clause)
	}
	// An unreachable stack is polymorphic, so its depth may be below paramN.
	// Like block/loop/if, open the frame without a base-type prefix.
	if f.unreachable {
		f.pushCtrl(&fr)
		return nil
	}
	fr.height = f.depth() - fr.paramN
	f.setFrameBaseTypePrefix(&fr, fr.height)
	f.captureGCFrameShape(&fr)
	if f.ehTryDepth >= f.ehTryCap {
		return fmt.Errorf("try_table record %d exceeds the %d reserved for this function", f.ehTryDepth, f.ehTryCap)
	}
	eh.recordIndex = uint16(f.ehTryDepth)
	f.ehTryDepth++
	f.reconcileLocals()
	f.publishCalleeSavedLocalsForEH()
	f.storePinnedGlobals(false)
	f.flush()
	for i := range eh.catches {
		clause := &eh.catches[i]
		if clause.kind != wasm.CatchRef && clause.kind != wasm.CatchAllRef {
			continue
		}
		f.a.XorSelf32(RAX)
		rootOff := f.ehRootOff(int(clause.rootIndex))
		for word := int32(0); word < ehRootSlots*8; word += 8 {
			f.a.Store64(RSP, rootOff+word, RAX)
		}
		f.stats.peep("eh-root-init")
	}
	recordOff := f.ehRecordOff(int(eh.recordIndex))
	f.a.LeaRsp(R11, recordOff)
	f.a.Store64(R11, ehPrevOff, RBP)
	f.a.Store64(R11, ehSavedRSPOff, RSP)
	eh.targetSite = uint32(f.a.LeaRipPlaceholder(RAX))
	f.a.Store64(R11, ehTargetOff, RAX)
	// An exceptional cross-instance return jumps directly to this frame and skips
	// the normal call continuation. Preserve the activation-dynamic values plus a
	// stable context anchor once per frame so any bounded handler can restore
	// shared-memory basedata without expanding every nested handler record.
	f.captureEHInstanceContext(recordOff)
	f.a.MovReg64(RBP, R11)
	f.pushCtrl(&fr)
	return nil
}

func (f *zT1Body) opThrow(r *wasm.Reader) error {
	tag, err := r.U32()
	if err != nil {
		return err
	}
	tagType, ok := moduleTagType(f.m, tag)
	if !ok {
		return fmt.Errorf("bounded exception handling throw tag %d is unavailable", tag)
	}
	var ft wasm.CompType
	if !f.m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > ehMaxPayloadWords {
		return fmt.Errorf("bounded exception handling tag signature unavailable")
	}
	types := f.currentLogicalTypes()
	if len(types) < len(ft.Params) {
		return fmt.Errorf("bounded exception handling payload stack underflow")
	}
	f.reconcileLocals()
	f.publishCalleeSavedLocalsForEH()
	f.storePinnedGlobals(false)
	f.flush()
	f.a.MovReg64(R11, RBP)
	f.a.TestSelf(R11, true)
	noHandler := f.a.JccPlaceholder(condE)
	f.a.Load64(RAX, RBX, -int32(offEHTagDirPtr))
	f.a.Load64(RAX, RAX, int32(tag*8))
	f.a.Store64(R11, ehTagOff, RAX)
	base := len(types) - len(ft.Params)
	var gcLanes uint32
	for i, typ := range ft.Params {
		slot := slotOfLogicalTypes(types, base+i)
		lane := shared.EHPayloadLane(f.m, typ, i)
		gcLanes |= 1 << lane
		f.a.Load64(RAX, RSP, f.spillOff(slot))
		f.a.Store64(R11, ehPayloadOff(lane), RAX)
	}
	// GC lanes this tag leaves unused may hold an earlier exception's
	// references; clear them so a catch_all_ref root never scans a stale one.
	f.a.XorSelf32(RAX)
	for lane := shared.EHGCLaneBase; lane < shared.EHPayloadLanes; lane++ {
		if gcLanes&(1<<lane) == 0 {
			f.a.Store64(R11, ehPayloadOff(lane), RAX)
		}
	}
	f.a.Load64(RSP, R11, ehSavedRSPOff)
	f.a.Load64(RAX, R11, ehTargetOff)
	f.a.JmpReg(RAX)
	trapPos := f.a.Len()
	f.a.PatchRel32(noHandler, trapPos)
	f.trapAlways(trapUnhandledException)
	f.unreachable = true
	return nil
}

func (f *zT1Body) opThrowRef() error {
	types := f.currentLogicalTypes()
	if len(types) == 0 || types[len(types)-1] != mtI64 {
		return fmt.Errorf("bounded exception handling throw_ref requires an exception reference")
	}
	refSlot := slotOfLogicalTypes(types, len(types)-1)
	f.reconcileLocals()
	f.publishCalleeSavedLocalsForEH()
	f.storePinnedGlobals(false)
	f.flush()
	f.a.Load64(R10, RSP, f.spillOff(refSlot))
	f.a.TestSelf(R10, true)
	f.trapIf(condE, trapNullReference)
	f.a.MovReg64(R11, RBP)
	f.a.TestSelf(R11, true)
	noHandler := f.a.JccPlaceholder(condE)
	for off := int32(0); off < ehRootSlots*8; off += 8 {
		f.a.Load64(RAX, R10, off)
		f.a.Store64(R11, ehTagOff+off, RAX)
	}
	f.a.Load64(RSP, R11, ehSavedRSPOff)
	f.a.Load64(RAX, R11, ehTargetOff)
	f.a.JmpReg(RAX)
	f.a.PatchRel32(noHandler, f.a.Len())
	f.trapAlways(trapUnhandledException)
	f.unreachable = true
	return nil
}

func (f *zT1Body) emitEHCatchRoute(fr *ctrlFrame, clause *ehCatchClause, recordOff int32) {
	target := &f.ctrl[int(clause.frame)]
	f.a.Load64(RBP, RSP, recordOff+ehPrevOff)

	rootOff := int32(0)
	if clause.kind == wasm.CatchRef || clause.kind == wasm.CatchAllRef {
		rootOff = f.ehRootOff(int(clause.rootIndex))
		for off := int32(0); off < ehRootSlots*8; off += 8 {
			f.a.Load64(RAX, RSP, recordOff+ehTagOff+off)
			f.a.Store64(RSP, rootOff+off, RAX)
		}
	}

	loadPayload := func(reg Reg, i int) {
		if i == int(clause.scalarN) {
			f.a.LeaRsp(reg, rootOff)
			return
		}
		f.a.Load64(reg, RSP, recordOff+ehPayloadOff(clause.lane(i)))
	}
	if target.has(ctrlRegMerge1) && clause.payloadN == 1 {
		if clause.scalarN == 0 {
			f.a.LeaRsp(mergeReg, rootOff)
		} else if clause.firstType.isFloat() {
			f.a.FLoadDisp(mergeFReg, RSP, recordOff+ehPayloadOff(0), clause.firstType == mtF64)
		} else {
			loadPayload(mergeReg, 0)
		}
	} else {
		toSlot := slotsOfTypes(f.frameBaseTypes(target))
		for i := 0; i < int(clause.payloadN); i++ {
			loadPayload(RAX, i)
			f.a.Store64(RSP, f.spillOff(toSlot+i), RAX)
		}
	}

	// A throw may arrive from a nested callee after call-clobbered pinned locals
	// were left memory-only. Emit whatever reloads the target's previously fixed
	// merge state requires, then restore the normal codegen state for the code
	// emitted after this out-of-line handler.
	var inlineLocals [16]locState
	saved := inlineLocals[:]
	if f.usesCalls && len(f.pinnedLocals) > len(inlineLocals) {
		pooledLocals := f.newLocStateBuf()
		saved = pooledLocals
		defer f.freeLocStateBuf(pooledLocals)
	}
	if f.usesCalls {
		for i, x := range f.pinnedLocals {
			saved[i] = f.locals[x].state
			f.locals[x].state = lsMem
		}
	}
	f.convergeBranchLocals(target)
	f.restoreBranchHandlers(int(clause.frame))
	f.branchJump(target)
	if f.usesCalls {
		for i, x := range f.pinnedLocals {
			f.locals[x].state = saved[i]
		}
	}
}

func (f *zT1Body) emitEHHandler(fr *ctrlFrame) {
	eh := f.ensureFrameEH(fr)
	recordOff := f.ehRecordOff(int(eh.recordIndex))
	handlerPos := f.a.Len()
	f.a.PatchRel32(int(eh.targetSite), handlerPos)
	// A handler jump bypasses the normal cross-instance call continuation. Restore
	// every per-instance basedata pointer before dispatch so tag matching and the
	// catch continuation observe the owner, even when caller and callee share Memory.
	f.restoreEHInstanceContext(recordOff)
	f.refreshCachedMemoryBoundAfterExternalCall()
	f.deriveModuleGlobals()
	f.derivePinnedGlobals()

	dispatchN := len(eh.catches)
	for i := range eh.catches {
		clause := &eh.catches[i]
		if clause.kind == wasm.CatchAll || clause.kind == wasm.CatchAllRef {
			clause.matchSite = uint32(f.a.JmpPlaceholder())
			dispatchN = i + 1
			break
		}
		f.a.Load64(RAX, RSP, recordOff+ehTagOff)
		f.a.Load64(RDX, RBX, -int32(offEHTagDirPtr))
		f.a.Load64(RDX, RDX, int32(clause.tag*8))
		f.a.Cmp64(RAX, RDX)
		clause.matchSite = uint32(f.a.JccPlaceholder(condE))
	}

	// No clause matched: transfer the exception words into the previous fixed
	// record and continue unwinding. Its target handler restores its owning frame's
	// context after the saved stack pointer has selected that frame.
	f.a.LeaRsp(R10, recordOff)
	f.a.Load64(R11, R10, ehPrevOff)
	f.a.TestSelf(R11, true)
	noPrevious := f.a.JccPlaceholder(condE)
	for off := int32(ehTagOff); off < ehTagOff+ehRootSlots*8; off += 8 {
		f.a.Load64(RAX, R10, off)
		f.a.Store64(R11, off, RAX)
	}
	f.a.MovReg64(RBP, R11)
	f.a.Load64(RAX, R11, ehTargetOff)
	f.a.Load64(RSP, R11, ehSavedRSPOff)
	f.a.JmpReg(RAX)
	f.a.PatchRel32(noPrevious, f.a.Len())
	f.trapAlways(trapUnhandledException)

	for i := 0; i < dispatchN; i++ {
		clause := &eh.catches[i]
		f.a.PatchRel32(int(clause.matchSite), f.a.Len())
		f.emitEHCatchRoute(fr, clause, recordOff)
	}
}

func (f *zT1Body) markEHReferenceResults(fr *ctrlFrame) {
	eh := f.frameEH(fr)
	if eh == nil {
		return
	}
	e := f.s.back()
	for i := fr.resultN - 1; i >= 0; i-- {
		if i < ehMaxPayloadWords+1 && eh.refResults&(1<<i) != 0 {
			e.st.setEHRoot(true)
		}
		e = f.s.prev(e)
	}
}

func (f *zT1Body) opElse() error {
	f.minBoundLocal = 0
	f.localConstMask = 0
	fr := &f.ctrl[len(f.ctrl)-1]
	if fr.has(ctrlEntryUnreachable) {
		return nil
	}
	if f.unreachable {
		f.unreachable = false // else edge is reachable (cond-false analogue)
	} else {
		// The then-branch jumps to the if's end — a merge edge like any br
		// (#68's root cause was skipping this). Converge to the end's recorded
		// state; as the chronologically first end edge it usually fixes it.
		f.recordGCBranchResults(fr, fr.resultN)
		if fr.has(ctrlRegMerge1) {
			f.reconcileMerge1(fr) // then-branch result → mergeReg
		} else {
			f.flush()
		}
		f.convergeFrameBranchState(fr)
		f.frameAddEnd(fr, f.a.JmpPlaceholder())
		fr.set(ctrlEndReachable, true)
	}
	f.a.PatchRel32(fr.controlSite, f.a.Len())
	fr.controlSite = -1
	fr.set(ctrlHasElse, true)
	f.setDepthTypesWithGCRoots(
		f.frameDepthTypesForFrame(fr, true),
		frameGCRootFlags(f.frameBaseGCRoots(fr), f.frameParamGCRoots(fr), fr.height),
	)
	// The else body is entered via the if's false edge: locals are exactly in the
	// header-snapshot state (no code).
	f.setLocalsState(f.frameEntryState(fr))
	return nil
}

func (f *zT1Body) opEnd() error {
	f.minBoundLocal = 0
	if last := len(f.ctrl) - 1; last < 0 || !f.ctrl[last].isStraightLineBlock() {
		f.localConstMask = 0
	}
	last := len(f.ctrl) - 1
	if f.ctrl[last].has(ctrlInlineFallthrough) && !f.unreachable {
		// Result expressions must retain the callee's trap origin even when
		// their ordinary values can flow directly into the caller.
		f.materializePendingTraps()
	}
	if f.loopLocalParams.depth == uint32(last+1) {
		f.loopLocalParams = loopLocalParamHomes{}
	}
	fr := f.ctrl[last]
	if fr.kind == cfLoop {
		base := f.funcFConstBase + fr.floatConstBase()
		if regallocCheckEnabled {
			for _, c := range f.fconsts[base:] {
				f.checkReleaseImmutable(c.reg, true)
			}
		}
		f.fconsts = f.fconsts[:base]
	}
	if fr.kind == cfLoop && f.linearSumLoopDepth == uint16(last+1) {
		f.linearSumLoop = 0
		f.linearSumLoopDepth = 0
	}
	branchState := f.frameBranchState(&fr)
	entryState := f.frameEntryState(&fr)
	baseGCRoots := f.frameBaseGCRoots(&fr)
	paramGCRoots := f.frameParamGCRoots(&fr)
	resultGCRoots := f.frameResultGCRoots(&fr)
	firstEnd, secondEnd, ends := f.frameEndSites(&fr)
	if fr.has(ctrlLoopCallFree) {
		f.callFreeLoopDepth--
	}
	if fr.height != 0 || fr.has(ctrlIfDeferredPrefix) {
		f.nonzeroCtrlHeights--
	}
	f.ctrl[last] = ctrlFrame{mergeIndex: fr.mergeIndex}
	f.ctrl = f.ctrl[:len(f.ctrl)-1]
	if fr.has(ctrlInlineFallthrough) && !f.unreachable && firstEnd == 0 && secondEnd == 0 && len(ends) == 0 {
		if f.depth() != fr.height+fr.resultN {
			return fmt.Errorf("inline fallthrough stack height mismatch")
		}
		f.freeLocStateBuf(branchState)
		f.freeLocStateBuf(entryState)
		f.releaseCtrlMerge(&fr)
		f.releaseFrameBaseTypes(&fr)
		f.stats.peep("inline-tuple-loop-fallthrough")
		return nil
	}

	if fr.isStraightLineBlock() {
		f.releaseCtrlMerge(&fr)
		// A fully spliced private loop can make the remainder unreachable.
		// Such a path has no outgoing values and retains its polymorphic stack.
		if !f.unreachable && f.depth() != fr.height+fr.resultN {
			return fmt.Errorf("straight-line block stack height mismatch")
		}
		return nil
	}

	if fr.kind == cfFunc {
		if !f.unreachable {
			if f.singleRegResult {
				f.placeSingleResult() // fall-through return: result straight to RAX/XMM0
			} else {
				f.flush() // results land in slots [0, resultN)
			}
		}
		return nil
	}

	fallthroughReachable := !f.unreachable
	if fallthroughReachable {
		f.recordGCBranchResults(&fr, fr.resultN)
		resultGCRoots = f.frameResultGCRoots(&fr)

		if fr.has(ctrlRegMerge1) {
			f.reconcileMerge1(&fr) // result → mergeReg, operands below → slots
		} else {
			f.flush() // results at [height, height+resultN)
		}
		if fr.kind != cfLoop {
			// Merge edge: converge to the end's recorded state (or fix it).
			// A loop end is NOT a merge — br edges target the loop TOP — so the
			// fall-through's state simply flows out.
			f.convergeFrameBranchState(&fr)
			branchState = f.frameBranchState(&fr)
		}
	}
	// An if without else: the cond-false path reaches end with params == results.
	if fr.kind == cfIf && !fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable) {
		for i := 0; i < len(paramGCRoots) && i < fr.resultN; i++ {
			if paramGCRoots[i] {
				f.setFrameResultGCRoot(&fr, i)
			}
		}
		resultGCRoots = f.frameResultGCRoots(&fr)
		// The cond-false edge arrives in the header-snapshot state; if then-side
		// edges fixed a stronger end state (or a regMerge1 passthrough needs its
		// value in mergeReg), a stub on this edge converges it. The then
		// fall-through jumps over the stub.
		needLoads := false
		if f.usesCalls && branchState != nil && entryState != nil {
			for i := range f.pinnedLocals {
				if branchState[i] != entryState[i] {
					needLoads = true
					break
				}
			}
		}
		skip := -1
		if (fr.has(ctrlRegMerge1) || needLoads) && fallthroughReachable {
			skip = f.a.JmpPlaceholder()
		}
		f.a.PatchRel32(fr.controlSite, f.a.Len())
		if fr.has(ctrlRegMerge1) {
			slot := slotsOfTypes(f.frameBaseTypes(&fr))
			if fr.res0.isFloat() {
				f.a.FLoadDisp(mergeFReg, RSP, f.spillOff(slot), fr.res0 == mtF64) // passthrough → mergeFReg
			} else {
				f.a.Load64(mergeReg, RSP, f.spillOff(slot)) // passthrough value → mergeReg
			}
		}
		// Converge the cond-false edge from the header snapshot into the end state
		// (records it when this is the only end edge).
		f.setLocalsState(entryState)
		f.convergeFrameBranchState(&fr)
		branchState = f.frameBranchState(&fr)
		if skip != -1 {
			f.a.PatchRel32(skip, f.a.Len())
		}
		fr.set(ctrlEndReachable, true)
	}
	f.patchFrameEndSites(firstEnd, secondEnd, ends)
	endReachable := fallthroughReachable || fr.has(ctrlEndReachable)
	f.unreachable = !endReachable
	if endReachable {
		if fr.kind != cfLoop {
			f.setLocalsState(branchState) // merge: what every edge guaranteed
		}
		if fr.has(ctrlRegMerge1) {
			// Every reaching edge left the result in the merge register (int→mergeReg,
			// float→mergeFReg) and the operands below in canonical slots [0, height).
			f.setDepthTypesWithGCRoots(f.frameBaseTypes(&fr), baseGCRoots)
			var result *elem
			if fr.res0.isFloat() {
				result = f.pushFReg(mergeFReg, fr.res0)
			} else {
				result = f.pushReg(mergeReg, fr.res0)
			}
			if len(resultGCRoots) != 0 {
				f.setStackGCRoot(result, resultGCRoots[0])
			}
		} else {
			// A straight fallthrough with no other incoming end edge already has
			// exactly this canonical base-plus-result image from flush() above.
			// Reuse its stack nodes rather than rebuilding the entire prefix at
			// every nested block boundary.
			reuseFallthrough := fallthroughReachable && fr.kind != cfTry && !fr.has(ctrlEndReachable) &&
				!(fr.kind == cfIf && !fr.has(ctrlHasElse) && !fr.has(ctrlEntryUnreachable)) &&
				f.s.canonicalSlots && f.depth() == fr.height+fr.resultN
			if !reuseFallthrough {
				f.setDepthTypesWithGCRoots(f.frameDepthTypesForFrame(&fr, false), frameGCRootFlags(baseGCRoots, resultGCRoots, fr.height))
			}
		}
		if buildfeatures.ExceptionHandling != 0 {
			f.markEHReferenceResults(&fr)
		}
		f.restoreIfPrefix(&fr)
	}
	if buildfeatures.ExceptionHandling != 0 && fr.kind == cfTry && !fr.has(ctrlEntryUnreachable) {
		recordOff := f.ehRecordOff(int(f.ensureFrameEH(&fr).recordIndex))
		// Branch edges to this frame were patched to land here too, so they must
		// also pop the handler record and skip the handler body, even when the
		// body itself ends unreachable (for example after `br 0`).
		if endReachable {
			f.a.Load64(RBP, RSP, recordOff+ehPrevOff)
		}
		skip := -1
		if endReachable {
			skip = f.a.JmpPlaceholder()
		}
		f.emitEHHandler(&fr)
		if skip != -1 {
			f.a.PatchRel32(skip, f.a.Len())
		}
		f.ehTryDepth--
	}
	// The frame is popped and its buffers are dead — recycle them for the next
	// frame pushed at this or a shallower depth.
	f.freeLocStateBuf(branchState)
	f.freeLocStateBuf(entryState)
	f.releaseCtrlMerge(&fr)
	f.freeEndsBuf(ends)
	f.releaseFrameBaseTypes(&fr)
	return nil
}

// branchHandlerRecord identifies the outermost installed try exited by an edge.
// Handler records form a dense depth-indexed prefix. A target retains the prefix
// it had at entry (including itself for a try target, whose end pops it). The
// packed depth avoids rescanning arbitrarily deep non-try control nests. The top
// frame also excludes the already-popped record while emitting a catch route.
func (f *zT1Body) branchHandlerRecord(fi int) int {
	if f.ehTryDepth != 0 && f.ctrl[fi].ehDepth < f.ctrl[len(f.ctrl)-1].ehDepth {
		return int(f.ctrl[fi].ehDepth)
	}
	return -1
}

// Emit only on the taken edge, alongside its value/local reconciliation.
func (f *zT1Body) restoreBranchHandlers(fi int) {
	if buildfeatures.ExceptionHandling == 0 {
		return
	}
	if record := f.branchHandlerRecord(fi); record >= 0 {
		f.a.Load64(RBP, RSP, f.ehRecordOff(record)+ehPrevOff)
	}
}

// branchToFrame emits an unconditional branch edge to control frame fi: evaluate
// operands, reconcile pinned locals, move the branched values into the frame's
// canonical slots (or merge register), and jump. Shared by opBr's unconditional
// path and opReturn's inlined-callee routing. The caller sets f.unreachable.
func (f *zT1Body) branchToFrame(fi int) {
	fr := &f.ctrl[fi]
	if f.loopLocalParams.depth == uint32(fi+1) {
		f.materializePendingTraps()
		f.bindLoopLocalParams(f.loopLocalParams, fr.paramN)
		f.flush()
		f.reconcileLocals()
		f.branchJump(fr)
		f.stats.peep("loop-local-params-edge")
		return
	}
	if f.opt(optDirectIntBranchMerge) && fr.has(ctrlRegMerge1) && !fr.res0.isFloat() {
		// No fallthrough needs a stack copy. Preserve the base operands and
		// deliver the result using the established merge-register contract.
		f.recordGCBranchResults(fr, 1)
		f.reconcileMerge1(fr)
		f.convergeBranchLocals(fr)
		f.stats.peep("direct-int-branch-merge")
		f.restoreBranchHandlers(fi)
		f.branchJump(fr)
		return
	}
	a, d := fr.branchArity(), f.depth()
	f.flush()
	f.convergeBranchLocals(fr)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, a)
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
}

func (f *zT1Body) opBr(r *wasm.Reader, conditional bool) error {
	if f.unreachable {
		if conditional {
			// still need to consume nothing extra; label follows
		}
		_, err := r.U32() // label
		return err
	}
	// Fuse `<compare> br_if L` into CMP + conditional jump. (Local convergence is
	// per-target and happens after the label frame is resolved.)
	if conditional && isFusableBranchPredicate(f.s.back()) {
		top := f.s.back()
		idx, err := r.U32()
		if err != nil {
			return err
		}
		return f.brIfFused(r, top, idx)
	}
	idx, err := r.U32()
	if err != nil {
		return err
	}
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		return errBadLabel
	}
	if conditional {
		predicate := f.s.back()
		f.materializeTrapsBefore(predicate)
		if predicate.isDeferred() {
			f.condense(predicate, regNone)
		}
		// Keep the predicate tracked through local convergence, staging
		// existing spill homes whenever there is an older operand.
		f.flushBranchPredicate(predicate, f.ctrl[fi].kind == cfLoop)
	}
	if !conditional {
		f.branchToFrame(fi)
		f.unreachable = true
		return nil
	}
	fr := &f.ctrl[fi]
	coldExit := f.callFreeLoopExit(fi)
	var saved localStateSnapshot
	if coldExit {
		saved, coldExit = f.snapshotLocalStates()
	}
	if !coldExit {
		f.convergeBranchLocals(fr)
	}
	creg, cOwned := f.popBranchCondition()
	a, d := fr.branchArity(), f.depth()
	f.pinned = f.pinned.remove(creg)
	f.a.TestSelf(creg, false)
	if cOwned {
		f.release(creg)
	}
	f.restoreCallFreePins()
	over := f.a.JccPlaceholder(condE)
	if coldExit {
		f.convergeBranchLocals(fr)
	}
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, a)
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.a.PatchRel32(over, f.a.Len())
	if coldExit {
		f.restoreLocalStates(saved)
		f.stats.peep("callfree-loop-exit-cold")
	}
	f.recordBrFold(over)
	return nil
}

func (f *zT1Body) brOnNull(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	if !f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	// Prefix evaluation can use fixed registers. Keep the reference tracked
	// until that work is complete, then read its current home.
	f.flushBelow(f.s.back())
	value := f.popValue()
	gcRoot := value.st.hasGCRoot()
	ref := f.materialize(value)
	if f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	d := f.depth()
	refSlot := f.allocSpillSlot()
	f.a.Store64(RSP, f.spillOff(refSlot), ref)
	f.a.TestSelf(ref, true)
	f.release(ref)
	f.restoreCallFreePins()
	over := f.a.JccPlaceholder(condNE)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.a.PatchRel32(over, f.a.Len())
	fallthroughRef := f.allocReg(0)
	f.a.Load64(fallthroughRef, RSP, f.spillOff(refSlot))
	result := f.pushReg(fallthroughRef, mtI64)
	f.setStackGCRoot(result, gcRoot)
	return nil
}

func (f *zT1Body) brOnNonNull(r *wasm.Reader) error {
	idx, err := r.U32()
	if err != nil {
		return err
	}
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	if !f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	value := f.popValue()
	gcRoot := value.st.hasGCRoot()
	ref := f.materialize(value)
	result := f.pushReg(ref, mtI64)
	f.setStackGCRoot(result, gcRoot)
	if f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	allTypes := append([]machineType(nil), f.currentLogicalTypes()...)
	d := len(allTypes)
	refSlot := slotsOfTypes(allTypes) - 1
	f.flush()
	condition := f.allocReg(0)
	f.a.Load64(condition, RSP, f.spillOff(refSlot))
	f.a.TestSelf(condition, true)
	f.release(condition)
	f.restoreCallFreePins()
	over := f.a.JccPlaceholder(condE)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.a.PatchRel32(over, f.a.Len())
	// The reference is appended only to the taken branch payload. A null
	// fallthrough consumes it and retains any preceding label arguments.
	f.dropValue()
	return nil
}

// brOnCastResult consumes the helper's i32 match result while leaving the
// original reference at the top of the logical stack. Both the selected branch
// edge and fallthrough therefore retain the exact same 64-bit identity; only the
// validator-visible refinement differs.
func (f *zT1Body) brOnCastResult(idx uint32, branchOnMatch bool) error {
	fi := len(f.ctrl) - 1 - int(idx)
	if fi < 0 {
		return errBadLabel
	}
	fr := &f.ctrl[fi]
	if !f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	f.flushBelow(f.s.back())
	matched, owned := f.materializeRead(f.popValue())
	if f.usesCalls {
		f.convergeBranchLocals(fr)
	}
	d := f.depth()
	f.a.TestSelf(matched, false)
	if owned {
		f.release(matched)
	}
	f.restoreCallFreePins()
	skipCond := condE
	if !branchOnMatch {
		skipCond = condNE
	}
	over := f.a.JccPlaceholder(skipCond)
	if fr.has(ctrlRegMerge1) {
		f.branchEdgeToMerge1(fr, d)
	} else {
		f.moveBranchValues(fr, d, fr.branchArity())
	}
	f.restoreBranchHandlers(fi)
	f.branchJump(fr)
	f.a.PatchRel32(over, f.a.Len())
	f.recordBrFold(over)
	return nil
}

func (f *zT1Body) opBrTable(r *wasm.Reader) error {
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
	index := f.s.back()
	if index.isDeferred() {
		f.condense(index, regNone)
	}
	n, err := r.U32()
	if err != nil {
		return err
	}
	if uint64(n)+1 > uint64(r.BytesLeft()) {
		return fmt.Errorf("br_table label count %d exceeds remaining bytecode", n)
	}
	labelN := int(n)
	labels := f.tmpLabels[:0]
	if cap(labels) < labelN {
		labels = make([]uint32, 0, labelN)
	}
	labels = labels[:labelN]
	f.tmpLabels = labels
	for i := range labels {
		if labels[i], err = r.U32(); err != nil {
			return err
		}
	}
	def, err := r.U32()
	if err != nil {
		return err
	}
	f.flushBelow(index)
	f.reconcileLocals() // establish every case's local homes before dispatch
	ireg := f.materialize(index)
	f.erase(index)
	d := f.depth()
	f.pinned = f.pinned.add(ireg)
	if !f.usesCalls && f.pinRelinquished {
		if f.pinnedLocalMask.has(ireg) {
			// Keep the dispatch index outside a relinquished local's home.
			f.a.MovRegReg32(RDX, ireg)
			f.release(ireg)
			f.pinned = f.pinned.remove(ireg).add(RDX)
			ireg = RDX
		}
		f.restoreCallFreePins()
	}
	// Every case starts with live pinned registers and canonical operands.
	// Per-target convergence and transfers therefore need no pin reloads and
	// case bodies can be emitted in any order and shared.
	emitCase := func(labelIdx uint32) {
		fi := len(f.ctrl) - 1 - int(labelIdx)
		fr := &f.ctrl[fi]
		f.convergeBranchLocals(fr) // post-reconcile state records/no-op converges (no code, no flags)
		if fr.has(ctrlRegMerge1) {
			f.branchEdgeToMerge1(fr, d)
		} else {
			f.moveBranchValues(fr, d, fr.branchArity())
		}
		f.restoreBranchHandlers(fi)
		f.branchJump(fr)
	}
	if len(labels) >= brTableJumpMin {
		f.hasJumpTableData = true
		compactIDs, uniqueN, compactStubAt := false, 0, ([]int)(nil)
		if !f.coldLarge {
			compactIDs, uniqueN, compactStubAt = f.brTableCompactPlan(labels, def)
		}
		// Jump table (P7): bounds-check the index, then one indirect jump through
		// a table of stub offsets — O(1) dispatch instead of a cmp/jne chain.
		// RAX/RDX are free after the flush (pinned locals never occupy scratch); the
		// dispatch below uses RAX as the table base and RDX as the target. The index
		// must therefore not live in RAX: LeaRipPlaceholder(RAX) would overwrite it
		// before the table load reads it, dispatching through a garbage address.
		// materialize() can place the index in RAX under high register pressure (few
		// neutral registers left), so relocate it off RAX here. (RDX is safe: the
		// table load consumes the index in the same instruction that overwrites it.)
		if ireg == RAX {
			safe := f.allocReg(maskOf(RAX))
			f.a.MovReg64(safe, ireg)
			f.pinned = f.pinned.remove(ireg)
			ireg = safe
			f.pinned = f.pinned.add(ireg)
		}
		f.stats.peep("br-table-jump")
		f.a.AluRI(cmpDigit, ireg, int32(len(labels)), false)
		defSite := f.a.JccPlaceholder(condAE) // idx >= n → default
		leaSite := f.a.LeaRipPlaceholder(RAX) // RAX = &table
		if compactIDs {
			f.stats.peep("br-table-compact")
			f.a.MovRegReg32(ireg, ireg)
			f.a.LoadIdx(RDX, RAX, ireg, 0, 1, false, true) // RDX = target ID
			f.a.LeaScaled(RDX, RDX, RDX, 2, 0)             // RDX = ID * 5
			f.a.LeaScaled(RDX, RAX, RDX, 0, int32(len(labels)))
		} else {
			f.a.ShiftImm(4, ireg, 2, false) // idx *= 4 (u32 entries)
			f.a.LoadIdx(RDX, RAX, ireg, 0, 4, true, true)
			f.a.AluRR(0x01, RDX, RAX, true) // target = table base + entry
		}
		f.a.JmpReg(RDX)
		tablePos := f.a.Len()
		f.a.PatchRel32(leaSite, tablePos)
		if compactIDs {
			for _, lbl := range labels {
				f.a.B = append(f.a.B, byte(compactStubAt[lbl]-1))
			}
			vectorPos := f.a.Len()
			f.recordJumpTableFragment(tablePos, vectorPos, jumpTableFragmentIDs)
			for range uniqueN {
				f.a.JmpPlaceholder()
			}
			for _, lbl := range labels {
				encodedID := compactStubAt[lbl]
				if encodedID <= 0 {
					continue
				}
				i := encodedID - 1
				p := f.a.Len()
				compactStubAt[lbl] = -p - 1
				vectorSite := vectorPos + 5*i + 1
				f.a.PatchRel32(vectorSite, p)
				f.a.KeepRel32Long(vectorSite)
				emitCase(lbl)
			}
			if encoded := compactStubAt[def]; encoded < 0 {
				f.a.PatchRel32(defSite, -encoded-1)
			} else {
				f.a.PatchRel32(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		tableBytes := len(labels) * 4
		if cap(f.a.B)-tablePos < tableBytes {
			grown := make([]byte, tablePos+tableBytes, max(cap(f.a.B)*2, tablePos+tableBytes+64))
			copy(grown, f.a.B)
			f.a.B = grown
		} else {
			f.a.B = f.a.B[:tablePos+tableBytes]
			clear(f.a.B[tablePos:])
		}
		if !f.coldLarge {
			f.recordJumpTableFragment(tablePos, f.a.Len(), jumpTableFragmentDeltas)
		}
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
				f.a.PatchU32(tablePos+4*i, uint32(p-tablePos))
				if i == defIdx {
					f.a.PatchRel32(defSite, p)
				}
				emitCase(lbl)
			}
			if defIdx < 0 {
				f.a.PatchRel32(defSite, f.a.Len())
				emitCase(def)
			}
			f.unreachable = true
			return nil
		}
		// Branch labels are control-stack depths, so use one reusable dense scratch
		// table instead of allocating a hash map for every duplicate-heavy br_table.
		// Initialize only the labels used by this table; stale entries for other
		// depths are unreachable until a later table initializes them.
		stubAt := f.sc.brTableStubAt
		if cap(stubAt) < len(f.ctrl) {
			stubAt = make([]int, len(f.ctrl))
		} else {
			stubAt = stubAt[:len(f.ctrl)]
		}
		f.sc.brTableStubAt = stubAt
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
			f.a.PatchU32(tablePos+4*i, uint32(stub(lbl)-tablePos))
		}
		if p := stubAt[def]; p >= 0 {
			f.a.PatchRel32(defSite, p)
		} else {
			f.a.PatchRel32(defSite, f.a.Len())
			emitCase(def)
		}
		f.unreachable = true
		return nil
	}
	for i, lbl := range labels {
		fr := &f.ctrl[len(f.ctrl)-1-int(lbl)]
		if f.opt(optBranchFold) && !profileEnabled && !f.makesCalls && !f.usesCalls && !f.pinRelinquished && !f.moduleEH &&
			f.gcFrameRoots == nil && len(f.gcTypeLayouts) == 0 && len(f.customInstructions) == 0 &&
			(f.stats == nil || !f.stats.RecordSources) &&
			(fr.kind == cfBlock || fr.kind == cfIf) && fr.branchArity() == 0 && !fr.has(ctrlRegMerge1) {
			// Every local and prefix operand is already canonical. A call-free
			// empty edge needs no taken-path transfers or handler restoration.
			// Record its merge state, then branch straight to the target end.
			f.convergeBranchLocals(fr)
			f.moveBranchValues(fr, d, 0)
			f.a.AluRI(cmpDigit, ireg, int32(i), false)
			f.frameAddEnd(fr, f.a.JccPlaceholder(condE))
			fr.set(ctrlEndReachable, true)
			f.stats.peep("br-table-empty-edge")
			continue
		}
		f.a.AluRI(cmpDigit, ireg, int32(i), false) // cmp ireg, i
		skip := f.a.JccPlaceholder(condNE)
		emitCase(lbl)
		f.a.PatchRel32(skip, f.a.Len())
	}
	emitCase(def)
	f.unreachable = true
	return nil
}

// opReturn is a branch to the function label: like br, its taken edge
// reinstalls the handler that was active at entry when it exits live tries.
func (f *zT1Body) opReturn() error {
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
		f.placeSingleResult() // result straight to RAX/XMM0; epilogue does not reload
		f.restoreBranchHandlers(0)
		f.appendReturnSite(f.a.JmpPlaceholder())
		f.unreachable = true
		return nil
	}
	fr := &f.ctrl[0]
	a, d := fr.resultN, f.depth()
	f.flush()
	f.moveBranchValues(fr, d, a)
	f.restoreBranchHandlers(0)
	f.appendReturnSite(f.a.JmpPlaceholder())
	f.unreachable = true
	return nil
}

// skipImmediates advances over a dead-code opcode's operands without emitting.
func skipImmediates(r *wasm.Reader, op byte) error {
	switch {
	case op == 0x08: // throw
		_, err := r.U32()
		return err
	case op == 0x0a: // throw_ref
		return nil
	case op == 0x10 || op == 0x12: // call / return_call
		_, err := r.U32()
		return err
	case op == 0x11 || op == 0x13: // call_indirect / return_call_indirect
		if _, err := r.U32(); err != nil {
			return err
		}
		_, err := r.U32()
		return err
	case op == 0x14 || op == 0x15: // call_ref / return_call_ref
		_, err := r.U32()
		return err
	case op == 0x0C || op == 0x0D: // br / br_if
		_, err := r.U32()
		return err
	case op >= 0x20 && op <= 0x26: // local.*/global.*/table.get/set
		_, err := r.U32()
		return err
	case op >= 0x28 && op <= 0x3E: // memarg
		if _, err := r.U32(); err != nil {
			return err
		}
		_, err := r.U32()
		return err
	case op == 0x3F || op == 0x40: // memory.size/grow
		_, err := r.U32()
		return err
	case op == 0x41: // i32.const
		_, err := r.I32()
		return err
	case op == 0x42: // i64.const
		_, err := r.I64()
		return err
	case op == 0x43: // f32.const
		return r.Step(4)
	case op == 0x44: // f64.const
		return r.Step(8)
	case op == 0xd0 || op == 0xd2: // ref.null / ref.func
		_, err := r.U32()
		return err
	case op == 0xfc: // misc prefix: sub-opcode + its own immediates
		sub, err := r.U32()
		if err != nil {
			return err
		}
		switch sub {
		case 8, 12: // memory.init/table.init: segment index + memory/table index
			if _, err := r.U32(); err != nil {
				return err
			}
			_, err = r.U32()
			return err
		case 9, 13: // data.drop / elem.drop: one index
			_, err := r.U32()
			return err
		case 10, 14: // memory.copy/table.copy: two indexes
			if _, err := r.U32(); err != nil {
				return err
			}
			_, err = r.U32()
			return err
		case 11, 15, 16, 17: // memory.fill/table.grow/table.size/table.fill
			_, err := r.U32()
			return err
		}
		return nil
	case op == 0xfb || op == 0xfd: // GC/SIMD prefixes have subopcode-specific immediates.
		return wasm.SkipInstructionImmediate(r, op)
	}
	return nil
}

// brTableJumpMin is the label count at which br_table switches from a linear
// cmp/jne chain to an indirect jump table.
const brTableJumpMin = 5

// brTableCompactPlan chooses byte target IDs plus five-byte direct-jump vector
// entries only when their exact data bytes beat the dense i32-offset table.
// The compact dispatch retains the same instruction count as the
// dense form but adds one predictable direct branch after the indirect jump.
func (f *zT1Body) brTableCompactPlan(labels []uint32, def uint32) (bool, int, []int) {
	if !f.policy.CompactNative {
		return false, 0, nil
	}
	sc := f.sc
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
	uniqueN := 0
	for _, lbl := range labels {
		if stubAt[lbl] != 0 {
			continue
		}
		if uniqueN == 256 {
			return false, 0, nil
		}
		uniqueN++
		stubAt[lbl] = uniqueN
	}
	if len(labels)+5*uniqueN >= 4*len(labels) {
		return false, 0, nil
	}
	return true, uniqueN, stubAt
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

// ehPayloadOff is the record offset of exception payload word i.
func ehPayloadOff(i int) int32 { return ehTagOff + 8 + int32(i)*8 }

// BuildExceptionRootMaps describes reference payloads copied into each
// function's exception root slots.
func BuildExceptionRootMaps(m *wasm.Module) ([]nativeabi.FunctionRootMap, error) {
	return shared.BuildExceptionRootMaps(m, shared.EHRootMapConfig{
		FrameHdrBytes:    frameHdrBytes,
		EHRecordSlots:    ehRecordSlots,
		EHRootSlots:      ehRootSlots,
		EHMaxPayload:     ehMaxPayloadWords,
		LegacyTryRecords: legacyEHTryRecords,
		LegacyRootRecs:   legacyEHRootRecords,
		LocalSlots: func(ft *wasm.CompType, locals wasm.Locals) (int, error) {
			if _, err := countLocals(ft.Params, locals); err != nil {
				return 0, err
			}
			nLocalSlots := 0
			for _, p := range ft.Params {
				nLocalSlots += mtOf(p).stackSlots()
			}
			for _, run := range locals.Runs {
				nLocalSlots += int(run.Count) * mtOf(run.Type).stackSlots()
			}
			return nLocalSlots, nil
		},
	})
}

// Bounded immutable prefixes avoid control-edge frame traffic. Zero disables
// the policy for comparisons.
var ifPrefixRematEnabled = true

// ifPrefixLocal admits one non-trapping local read, optionally plus an i32
// constant. Every leaf is reconstructible; no owned register, frame operand,
// guest load, or observable operation may be detached from the operand stack.
func (s *stack) ifPrefixLocal(root *elem) *elem {
	if root == nil || rootMachineType(root) != mtI32 || root.st.hasGCRoot() {
		return nil
	}
	value := root
	if root.isDeferred() {
		if root.deferredOp() != opAdd || root.child0ID() == 0 || root.child1ID() == 0 {
			return nil
		}
		value, constant := s.child0(root), s.child1(root)
		if value.isValue() && value.st.kind == stConst {
			value, constant = constant, value
		}
		if !constant.isValue() || constant.st.kind != stConst || constant.valueType() != mtI32 {
			return nil
		}
		if value.isValue() && value.valueType() == mtI32 && !value.st.hasGCRoot() &&
			(value.st.kind == stLocalRef || value.st.kind == stLocalReg) {
			return value
		}
		return nil
	}
	if value.isValue() && (value.st.kind == stLocalRef || value.st.kind == stLocalReg) {
		return value
	}
	return nil
}

// The read-only proof is bounded independently of function size. Nested control,
// branches, calls, GC, atomics and unknown instructions all retain normal stack
// convergence. Trapping numeric/memory instructions stay in their original arms.
func (f *zT1Body) ifPrefixUnchanged(reader *wasm.Reader, local int) bool {
	r := *reader
	start := r.Offset()
	seenElse := false
	var imm wasm.InstructionImmediate
	for ops := 0; ops < 48 && r.Offset()-start <= 256; ops++ {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x0b {
			return seenElse
		}
		if op == 0x05 {
			if seenElse {
				return false
			}
			seenElse = true
			continue
		}
		allowed := op == 0x01 || op == 0x1a || op == 0x1b ||
			op >= 0x20 && op <= 0x22 || op >= 0x28 && op <= 0x3e ||
			op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x8a
		if !allowed || f.classifier.ClassifyInto(&r, op, &imm) != nil {
			return false
		}
		if (op == 0x21 || op == 0x22) && int(imm.Index)+f.localBase == local {
			return false
		}
	}
	return false
}

func (f *zT1Body) deferIfPrefix(reader *wasm.Reader, fr *ctrlFrame) {
	if !ifPrefixRematEnabled || fr.paramN != 0 || fr.resultN != 1 || fr.res0 != mtI32 ||
		f.depth() != 2 || f.moduleEH || f.gcFrameRoots != nil || f.interruptible || len(f.customInstructions) != 0 {
		return
	}
	root := f.s.prev(f.s.baseOfValentBlock(f.s.back()))
	if root == f.s.head {
		return
	}
	local := f.s.ifPrefixLocal(root)
	if local == nil || !f.ifPrefixUnchanged(reader, local.st.index()) {
		return
	}
	// Removing the sole prefix leaves a zero-height frame: its cold type-prefix
	// pointer is unused and can retain this existing arena-owned recipe. Its
	// original profiling identity and child links remain intact. AMD64 stack
	// nodes are not recycled during the function.
	if root.isDeferred() {
		f.consumeBlockBelow(root)
	}
	f.erase(root)
	f.ensureCtrlMerge(fr).baseTypeTop = root
	fr.set(ctrlIfDeferredPrefix, true)
	f.stats.peep("if-prefix-remat")
}

func (f *zT1Body) restoreIfPrefix(fr *ctrlFrame) {
	if !fr.has(ctrlIfDeferredPrefix) {
		return
	}
	if fr.height != 0 || fr.has(ctrlColdBaseTypes) || f.depth() != 1 {
		panic("amd64: invalid deferred if prefix contract")
	}
	root := f.ctrlMerge(fr).baseTypeTop
	local := f.s.ifPrefixLocal(root)
	if local == nil {
		panic("amd64: lost deferred if prefix recipe")
	}
	x := local.st.index()
	// Local residency may have changed while emitting the arms. Rebind the
	// unchanged Wasm local through its current home, never its old borrowed reg.
	st := storage{kind: stLocalRef, typ: mtI32, aux: uint32(x)}
	if f.localConstZero(x) {
		st = zeroStorage(mtI32)
	} else if pr, _, ok := f.pinReg(x); ok {
		f.recoverLocal(x)
		st = storage{kind: stLocalReg, typ: mtI32, reg: pr, aux: uint32(x)}
	}
	f.replaceStorage(local, st)
	// The local was detached during replacement; restore its summary as well.
	f.s.recordStorageEffects(st)
	result := f.s.back()
	first := root
	if root.isDeferred() {
		first = f.s.child0(root)
		f.s.push(f.s.child0(root))
		f.s.push(f.s.child1(root))
	}
	f.s.push(root)
	f.s.exposeLogicalRoot(root)
	// The new prefix precedes any previously cached slot-only prefix.
	f.s.spilledPrefix = nil
	// Rotate the reconstructed prefix below the existing result without moving
	// the result's storage or changing its allocator ownership.
	s := f.s
	head := s.head
	head.next, first.prev = s.id(first), sentinelNodeID
	root.next, result.prev = s.id(result), s.id(root)
	result.next, head.prev = sentinelNodeID, s.id(result)
	f.s.pendingPrefix = nil
}

var loopLocalParamsEnabled = true

// The proof excludes nested loops, so only one optimized loop can be active.
// Keep this cold data off the ordinary control-frame and merge arenas.
type loopLocalParamHomes struct {
	depth         uint32 // control-frame index plus one
	local         [4]uint16
	entryPadStart uint32 // authoritative start of the loop's alignment NOPs
}

func (f *zT1Body) planLoopLocalParams(r *wasm.Reader, fr *ctrlFrame, signature wasm.Reader) (loopLocalParamHomes, int, bool) {
	var homes loopLocalParamHomes
	if !f.opt(optLoopLocalParams) || profileEnabled || f.interruptible || f.makesCalls || f.usesCalls ||
		f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 ||
		f.loopLocalParams.depth != 0 ||
		f.policy.CompactNative || fr.kind != cfLoop || fr.paramN < 1 || fr.paramN > len(homes.local) || f.depth() < fr.paramN ||
		f.stats != nil && f.stats.RecordSources {
		return homes, 0, false
	}
	index, err := signature.I64()
	if err != nil || index < 0 || uint64(index) > uint64(^uint32(0)) {
		return homes, 0, false
	}
	ft, ok := f.m.TypeFunc(uint32(index))
	if !ok || !sigIsIntOnly(ft) {
		return homes, 0, false
	}
	peek := *r
	for i := 0; i < fr.paramN; i++ {
		op, err := peek.Byte()
		if err != nil || op != 0x21 {
			return homes, 0, false
		}
		x, err := peek.U32()
		absolute := uint64(x) + uint64(f.localBase)
		if err != nil || absolute > 65535 || absolute >= uint64(len(f.localType)) || f.localType[absolute] != mtOf(ft.Params[fr.paramN-1-i]) {
			return homes, 0, false
		}
		_, isFloat, pinned := f.pinReg(int(absolute))
		if !pinned || isFloat {
			return homes, 0, false
		}
		for _, previous := range homes.local[:i] {
			if previous == uint16(absolute) {
				return homes, 0, false
			}
		}
		homes.local[i] = uint16(absolute)
	}
	afterBindings := peek.Offset()
	depth := 0
	sawBackedge := false
	var imm wasm.InstructionImmediate
	for n := 0; n < 128 && peek.Offset()-afterBindings < 512; n++ {
		op, err := peek.Byte()
		if err != nil {
			return homes, 0, false
		}
		if op == 0x0b {
			if depth == 0 {
				return homes, afterBindings, sawBackedge
			}
			depth--
			continue
		}
		// Calls, nested loops, memory, globals, EH, references and tables keep
		// canonical transfers. Conditional backedges need a taken-edge plan.
		if !(op == 0x01 || op == 0x02 || op == 0x04 || op == 0x05 || op == 0x0c || op == 0x0d ||
			op >= 0x1a && op <= 0x1c || op >= 0x20 && op <= 0x22 || op >= 0x41 && op <= 0xc4) ||
			f.classifier.ClassifyInto(&peek, op, &imm) != nil {
			return homes, 0, false
		}
		if (op == 0x0c || op == 0x0d) && imm.Index == uint32(depth) {
			if op == 0x0d {
				return homes, 0, false
			}
			sawBackedge = true
		}
		if op == 0x02 || op == 0x04 {
			if depth == 8 {
				return homes, 0, false
			}
			depth++
		}
	}
	return homes, 0, false
}

// Consume parameters from top to bottom, as the leading local.set sequence
// would. setLocal preserves outstanding reads before each write, including
// overlapping deferred argument trees and rotations of destination locals.
func (f *zT1Body) bindLoopLocalParams(homes loopLocalParamHomes, count int) {
	for _, local := range homes.local[:count] {
		if local < 64 {
			f.localWritten |= uint64(1) << local
		}
		f.setLocal(nil, int(local), false)
	}
}

var straightLineBlockEnabled = true

func (f *zT1Body) straightLineBlock(r *wasm.Reader, kind ctrlKind, params, results int, result machineType, signature wasm.Reader) bool {
	if !f.opt(optStraightLineBlock) || kind != cfBlock || f.unreachable || params > 8 || results > 1 ||
		(results != 0 && result != mtI32 && result != mtI64 && result != mtF32 && result != mtF64 && result != mtV128) ||
		f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 {
		return false
	}
	// Parameterized blocks use type indexes. Validate their Wasm types so an
	// integer machine carrier cannot admit a reference or floating parameter.
	if params != 0 {
		index, err := signature.I64()
		if err != nil || index < 0 || uint64(index) > uint64(^uint32(0)) {
			return false
		}
		ft, ok := f.m.TypeFunc(uint32(index))
		if !ok {
			return false
		}
		for _, typ := range ft.Params {
			if typ != wasm.I32 && typ != wasm.I64 {
				return false
			}
		}
		for _, typ := range ft.Results {
			if typ != wasm.I32 && typ != wasm.I64 {
				return false
			}
		}
	}
	return shared.IsStraightLineBlock(r, &f.classifier)
}

// Ordinary blocks have no header branch site (-1). This distinct sentinel
// records the proven fallthrough-only frame without consuming packed flag bits.
const straightLineBlockSite = -2

func (fr *ctrlFrame) isStraightLineBlock() bool {
	return fr.kind == cfBlock && fr.controlSite == straightLineBlockSite
}
