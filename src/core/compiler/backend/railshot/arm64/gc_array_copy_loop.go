// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type gcArrayCopyLoop struct {
	dst, src, index  int
	typeIndex, limit uint32
}

func (f *fn) inspectGCArrayCopyLoop(source *wasm.Reader) (gcArrayCopyLoop, bool) {
	var plan gcArrayCopyLoop
	r := *source
	op := func(want byte) bool { got, err := r.Byte(); return err == nil && got == want }
	u32 := func(want uint32) bool { got, err := r.U32(); return err == nil && got == want }
	local := func(in *int) bool {
		if !op(0x20) {
			return false
		}
		x, err := r.U32()
		if err != nil || uint64(x) >= uint64(len(f.locals)) {
			return false
		}
		*in = int(x)
		return true
	}
	if !local(&plan.dst) || !local(&plan.index) || !local(&plan.src) ||
		plan.dst == plan.index || plan.src == plan.index || f.localType[plan.index] != mtI32 {
		return plan, false
	}
	index := uint32(plan.index)
	getIndex := func() bool { return op(0x20) && u32(index) }
	if !getIndex() || !op(0xfb) || !u32(11) { // array.get
		return plan, false
	}
	typ, err := r.U32()
	if err != nil || !op(0xfb) || !u32(14) || !u32(typ) || // array.set
		!getIndex() || !op(0x41) {
		return plan, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !op(0x6a) || !op(0x21) || !u32(index) || !getIndex() || !op(0x41) {
		return plan, false
	}
	limit, err := r.I32()
	if err != nil || limit < 8 || limit > 256 || !op(0x49) || !op(0x0d) || !u32(0) || !op(0x0b) {
		return plan, false
	}
	layout, ok := f.gcTypeLayout(typ, wasm.CompArray)
	if !ok || !layout.Type.Final || !layout.PointerFree || !layout.ElemLayout.DirectAccess || layout.Type.Comp.Array.Mut() != wasm.Var ||
		layout.Type.Comp.Array.Storage().Val() != wasm.I32 {
		return plan, false
	}
	plan.typeIndex, plan.limit = typ, uint32(limit)
	return plan, true
}

// Copy a bounded, checked prefix of a same-index scalar array copy loop. The
// last iteration always runs through the original loop, preserving its exit
// and local state. Unproven bounds take the original path, including stores
// performed before an out-of-bounds element traps.
func (f *fn) emitGCArrayCopyPrefix(source *wasm.Reader) {
	scratch := maskOf(X9, X10, X16, X17)
	if !f.opt(optLinearIntegerTree) || f.depth() != 0 || f.localBase != 0 || f.moduleEH || f.preserveCallerPins ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.pinnedLocalMask&scratch != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	plan, ok := f.inspectGCArrayCopyLoop(source)
	if !ok || f.localConstZero(plan.dst) || f.localConstZero(plan.src) || f.localConstZero(plan.index) {
		return
	}
	var regs [3]Reg
	for i := range regs {
		regs[i] = f.allocRegOrNone(scratch)
		if regs[i] == regNone {
			return
		}
		scratch = scratch.add(regs[i])
	}
	dst, src, index := regs[0], regs[1], regs[2]
	data := f.allocFReg(0)
	defer f.releaseF(data)

	if f.loopInterruptible() {
		f.emitInterruptCheck(true)
	}
	// Do not mutate pinned-local states after convergeFrameBranchState has
	// recorded the loop entry state: caller-saved pins demoted to lsMem must
	// remain in memory across both the prefix and the loop header.
	readLocal := func(local int, reg Reg) {
		if home, _, pinned := f.pinReg(local); pinned && (f.locals[local].state == lsReg || f.locals[local].state == lsStackReg) {
			f.a.MovReg64(reg, home)
		} else {
			f.ld64(reg, SP, f.localOff(local))
		}
	}
	var fallback [24]int
	n := 0
	cold := func(at int) { fallback[n] = at; n++ }
	readLocal(plan.index, index)
	f.a.MovReg32(index, index)
	last := plan.limit - 1
	f.cmpImm(index, last, false)
	cold(f.a.Bcond(condAE))
	address := func(local int, out Reg) {
		readLocal(local, X16)
		f.resolveExactGCObject(plan.typeIndex, false, cold)
		f.ld32(X17, X10, 8)
		f.cmpImm(X17, plan.limit, false)
		cold(f.a.Bcond(condB))
		f.a.AddImm64(X10, X10, gc.PayloadOffset)
		f.a.AddShifted(out, X10, index, 2, false)
	}
	address(plan.src, src)
	address(plan.dst, dst)
	f.a.MovImm32(X17, int32(last))
	f.a.Sub32(index, X17, index)
	f.cmpImm(index, 4, false)
	tail := f.a.Bcond(condB)
	vectorLoop := f.a.Len()
	f.a.LdrQPost(data, src, 16)
	f.a.StrQPost(dst, 16, data)
	f.a.SubImm32(index, index, 4)
	f.cmpImm(index, 4, false)
	f.patchBranch19(f.a.Bcond(condAE), vectorLoop)
	f.patchBranch19(tail, f.a.Len())
	finish := f.a.Cbz32(index)
	scalarLoop := f.a.Len()
	f.ld32(X16, src, 0)
	f.st32(dst, 0, X16)
	f.a.AddImm64(src, src, 4)
	f.a.AddImm64(dst, dst, 4)
	f.a.SubImm32(index, index, 1)
	f.patchBranch19(f.a.Cbnz32(index), scalarLoop)
	f.patchBranch19(finish, f.a.Len())
	if home, _, pinned := f.pinReg(plan.index); pinned && (f.locals[plan.index].state == lsReg || f.locals[plan.index].state == lsStackReg) {
		f.a.MovReg32(home, X17)
		if f.locals[plan.index].state == lsStackReg {
			f.storeLocalReg(plan.index, home, false)
		}
	} else {
		f.st64(SP, f.localOff(plan.index), X17)
	}
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("gc-array-copy-loop-prefix")
}
