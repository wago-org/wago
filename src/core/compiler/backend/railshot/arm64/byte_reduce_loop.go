// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var byteReduceLoopEnabled = true

type byteReducePlan struct {
	counter, limit, acc int
	offset              uint32
	mask, stride        uint32
	bias                int32
	weighted            bool
	words               bool
}

// Admit only a read-only, unsigned ascending integer reduction. The complete body
// is checked, including its exit, accumulator update and unit-stride backedge.
// A failed runtime range guard executes the original scalar loop unchanged.
func (f *fn) inspectByteReduceLoop(reader *wasm.Reader) (p byteReducePlan, ok bool) {
	r := *reader
	op := func(want byte) bool { got, err := r.Byte(); return err == nil && got == want }
	local := func(want byte) (int, bool) {
		if !op(want) {
			return 0, false
		}
		x, err := r.U32()
		return int(x), err == nil && x < uint32(f.nLocals) && f.localType[x] == mtI32
	}
	label := func(want uint32) bool { x, err := r.U32(); return err == nil && x == want }
	constant := func() (int32, bool) {
		if !op(0x41) {
			return 0, false
		}
		x, err := r.I32()
		return x, err == nil
	}
	var yes bool
	if p.counter, yes = local(0x20); !yes {
		return p, false
	}
	if p.limit, yes = local(0x20); !yes || p.limit == p.counter || !op(0x4f) || !op(0x0d) || !label(1) {
		return p, false
	}
	if p.acc, yes = local(0x20); !yes || p.acc == p.counter || p.acc == p.limit {
		return p, false
	}
	var base uint32
	var hasBase bool
	if next, _ := r.Peek(); next == 0x41 {
		x, yes := constant()
		if !yes {
			return p, false
		}
		base, hasBase = uint32(x), true
	}
	index, yes := local(0x20)
	if !yes || index != p.counter {
		return p, false
	}
	if next, _ := r.Peek(); next == 0x41 {
		stride, yes := constant()
		if !yes {
			return p, false
		}
		addressOp, err := r.Byte()
		if err != nil {
			return p, false
		}
		switch {
		case addressOp == 0x74 && stride == 2:
			p.words = true
		case addressOp == 0x6c && !hasBase && stride > 0 && stride <= 4095/4:
			mask, yes := constant()
			if !yes || mask <= 0 || uint32(mask)&uint32(mask+1) != 0 || !op(0x71) {
				return p, false
			}
			p.stride, p.mask = uint32(stride), uint32(mask)
		default:
			return p, false
		}
	}
	if hasBase && (!p.words || !op(0x6a)) {
		return p, false
	}
	load := byte(0x2d) // i32.load8_u
	if p.words {
		load = 0x28 // i32.load
	}
	if !op(load) {
		return p, false
	}
	mem, offset, err := f.readMemArg(&r)
	if err != nil || mem != 0 || offset > 0xffffffff-uint64(base) {
		return p, false
	}
	p.offset = uint32(offset) + base
	// Optional wrapping i32 weight: counter + any constant bias.
	next := r
	if weight, yes := local(0x20); yes {
		if weight != p.counter || p.mask != 0 || p.words {
			return p, false
		}
		if p.bias, yes = constant(); !yes || !op(0x6a) || !op(0x6c) {
			return p, false
		}
		p.weighted = true
	} else {
		r = next
	}
	if !op(0x6a) {
		return p, false
	}
	if x, yes := local(0x21); !yes || x != p.acc {
		return p, false
	}
	if x, yes := local(0x20); !yes || x != p.counter {
		return p, false
	}
	if step, yes := constant(); !yes || step != 1 || !op(0x6a) {
		return p, false
	}
	if x, yes := local(0x21); !yes || x != p.counter || !op(0x0c) || !label(0) || !op(0x0b) || !op(0x0b) {
		return p, false
	}
	return p, true
}

type byteReduceState struct {
	counter, acc, depth, endSite int
}

func (f *fn) emitByteReduceLoop(r *wasm.Reader) {
	if !f.opt(optByteReduceLoop) || f.byteReduceLoop != nil || f.dotLoop != nil ||
		f.usesCalls || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 ||
		f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		len(f.ctrl) == 0 || f.ctrl[len(f.ctrl)-1].kind != cfBlock || f.ctrl[len(f.ctrl)-1].branchArity() != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	p, ok := f.inspectByteReduceLoop(r)
	if !ok {
		return
	}
	if p.words {
		f.emitWordReduceLoop(p)
		return
	}
	if p.mask != 0 {
		memory, ok := f.memoryType(0)
		if ok && shared.ProvenMinimumAccess(memory, uint64(p.mask), uint64(p.offset), 1) {
			f.emitMaskedByteReduceLoop(p)
		}
		return
	}
	f.emitProvedByteReduceLoop(r, p)
}

func (f *fn) emitMaskedByteReduceLoop(p byteReducePlan) {
	oldPinned := f.pinned
	var regs [7]Reg
	regCount := len(regs)
	if p.offset == 0 {
		regCount--
	}
	used := 0
	defer func() {
		f.pinned = oldPinned
		for _, r := range regs[:used] {
			f.release(r)
		}
	}()
	for i := range regs[:regCount] {
		reg := f.allocRegOrNone(0)
		if reg == regNone {
			return
		}
		regs[i] = reg
		used++
		f.pinned = f.pinned.add(reg)
	}
	counter, count, acc, partial := regs[0], regs[1], regs[2], regs[3]
	index, address := regs[4], regs[5]
	f.readByteReduceLocal(p.counter, counter)
	f.readByteReduceLocal(p.limit, count)
	f.cmpRR(counter, count, false)
	empty := f.a.Bcond(condAE)
	f.a.Sub32(count, count, counter)
	f.readByteReduceLocal(p.acc, acc)
	f.a.MovImm64(partial, 0)
	f.a.MovImm64(index, uint64(p.stride))
	f.a.Mul32(index, counter, index)
	// The admitted loop always exits with counter == limit.
	f.a.Add32(counter, counter, count)
	base := linMemReg
	if p.offset != 0 {
		base = regs[6]
		f.a.MovImm64(base, uint64(p.offset))
		f.a.Add64(base, linMemReg, base)
	}
	poll := f.loopInterruptible()
	if poll {
		f.emitInterruptCheck(false)
	}
	f.cmpImm(count, 4, false)
	toTail := f.a.Bcond(condB)
	group := f.a.Len()
	if poll {
		f.emitInterruptCheck(false)
	}
	for i := uint32(0); i < 4; i++ {
		// The low bits of (counter+n)*stride equal the maintained index
		// plus n*stride. The required low-bit mask is encodable as AND.
		source, sum := index, acc
		if i != 0 {
			f.a.AddImm32(address, index, i*p.stride)
			source = address
		}
		if i&1 != 0 {
			sum = partial
		}
		f.a.AndImm32(address, source, p.mask)
		f.a.LoadIdx(X16, base, address, 0, 1, false, false)
		f.a.Add32(sum, sum, X16)
	}
	f.a.AddImm32(index, index, 4*p.stride)
	f.a.SubImm32(count, count, 4)
	f.cmpImm(count, 4, false)
	f.patchBranch19(f.a.Bcond(condAE), group)
	f.patchBranch19(toTail, f.a.Len())
	noTail := f.a.Cbz32(count)
	tail := f.a.Len()
	f.a.AndImm32(address, index, p.mask)
	f.a.LoadIdx(X16, base, address, 0, 1, false, false)
	f.a.Add32(acc, acc, X16)
	f.a.AddImm32(index, index, p.stride)
	f.a.SubImm32(count, count, 1)
	f.patchBranch19(f.a.Cbnz32(count), tail)
	f.patchBranch19(noTail, f.a.Len())
	f.a.Add32(acc, acc, partial)
	f.writeByteReduceLocal(p.counter, counter)
	f.writeByteReduceLocal(p.acc, acc)
	f.byteReduceLoop = &byteReduceState{counter: p.counter, acc: p.acc, depth: len(f.ctrl) + 1, endSite: f.a.Branch()}
	f.patchBranch19(empty, f.a.Len())
	f.stats.peep("masked-byte-reduce-loop")
}

func (f *fn) readByteReduceLocal(local int, dst Reg) {
	if reg, _, pinned := f.pinReg(local); pinned {
		f.recoverLocal(local)
		f.a.MovReg32(dst, reg)
	} else if f.locals[local].state == lsConstZero {
		f.a.MovImm64(dst, 0)
	} else {
		f.ld32(dst, SP, f.localOff(local))
	}
}

func (f *fn) writeByteReduceLocal(local int, src Reg) {
	if reg, _, pinned := f.pinReg(local); pinned {
		f.a.MovReg32(reg, src)
	} else {
		f.st64(SP, f.localOff(local), src)
	}
}

func (f *fn) emitWordReduceLoop(p byteReducePlan) {
	oldPinned, oldFPinned := f.pinned, f.fpinned
	var regs [4]Reg
	var vectors [2]Reg
	used, usedVectors := 0, 0
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, reg := range regs[:used] {
			f.release(reg)
		}
		for _, reg := range vectors[:usedVectors] {
			f.releaseF(reg)
		}
	}()
	blocked := f.blockedFRegs(0)
	freeVectors := 0
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			freeVectors++
		}
	}
	if freeVectors < len(vectors) {
		return
	}
	for i := range regs {
		reg := f.allocRegOrNone(0)
		if reg == regNone {
			return
		}
		regs[i] = reg
		used++
		f.pinned = f.pinned.add(reg)
	}
	for i := range vectors {
		vectors[i] = f.allocFReg(0)
		usedVectors++
		f.fpinned = f.fpinned.add(vectors[i])
	}
	counter, limit, acc, ptr := regs[0], regs[1], regs[2], regs[3]
	f.readByteReduceLocal(p.counter, counter)
	f.readByteReduceLocal(p.limit, limit)
	f.readByteReduceLocal(p.acc, acc)
	f.cmpRR(counter, limit, false)
	empty := f.a.Bcond(condAE)
	// If offset+4*limit fits in the current memory32, every scalar address
	// before the limit is nonwrapping and the vector loads stay in bounds.
	f.a.MovImm64(ptr, uint64(p.offset))
	f.a.AddShifted(X16, ptr, limit, 2, false)
	memBytes := f.memSizeReg
	if memBytes == regNone {
		memBytes = X17
		f.ld64(memBytes, linMemReg, -int32(bdCurBytes))
	}
	f.cmpRR(X16, memBytes, true)
	unsafeRange := f.a.Bcond(condA)
	f.a.AddShifted(ptr, ptr, counter, 2, false)
	f.a.Add64(ptr, linMemReg, ptr)
	f.a.Sub32(X17, limit, counter)

	sum, batch := vectors[0], vectors[1]
	f.cmpImm(X17, 4, false)
	toScalar := f.a.Bcond(condB)
	f.a.LdrQPost(sum, ptr, 16)
	toVectorCheck := f.a.Branch()
	vectorLoop := f.a.Len()
	f.a.LdrQPost(batch, ptr, 16)
	f.a.NeonAddS(sum, sum, batch)
	f.patchBranch26(toVectorCheck, f.a.Len())
	f.a.SubImm32(X17, X17, 4)
	f.cmpImm(X17, 4, false)
	f.patchBranch19(f.a.Bcond(condAE), vectorLoop)
	f.a.NeonAddvS(sum, sum)
	f.a.NeonUmovS(X16, sum, 0)
	f.a.Add32(acc, acc, X16)

	f.patchBranch19(toScalar, f.a.Len())
	noTail := f.a.Cbz32(X17)
	tail := f.a.Len()
	f.ld32(X16, ptr, 0)
	f.a.Add32(acc, acc, X16)
	f.a.AddImm64(ptr, ptr, 4)
	f.a.SubImm32(X17, X17, 1)
	f.patchBranch19(f.a.Cbnz32(X17), tail)
	f.patchBranch19(noTail, f.a.Len())
	f.writeByteReduceLocal(p.counter, limit)
	f.writeByteReduceLocal(p.acc, acc)
	f.byteReduceLoop = &byteReduceState{counter: p.counter, acc: p.acc, depth: len(f.ctrl) + 1, endSite: f.a.Branch()}
	f.patchBranch19(empty, f.a.Len())
	f.patchBranch19(unsafeRange, f.a.Len())
	f.stats.peep("word-reduce-loop")
}

func (f *fn) emitProvedByteReduceLoop(r *wasm.Reader, p byteReducePlan) {
	oldPinned := f.pinned
	oldFPinned := f.fpinned
	var vectors [5]Reg
	for i := range vectors {
		vectors[i] = regNone
	}
	var regs [6]Reg
	for i := range regs {
		regs[i] = regNone
	}
	defer func() {
		f.pinned = oldPinned
		f.fpinned = oldFPinned
		for _, reg := range regs {
			if reg != regNone {
				f.release(reg)
			}
		}
		for _, reg := range vectors {
			if reg != regNone {
				f.releaseF(reg)
			}
		}
	}()
	for i := range regs {
		regs[i] = f.allocRegOrNone(0)
		if regs[i] == regNone {
			return
		}
		f.pinned = f.pinned.add(regs[i])
	}
	freeVectors := 0
	blocked := f.blockedFRegs(0)
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			freeVectors++
		}
	}
	if freeVectors < len(vectors) {
		return
	}
	for i := range vectors {
		vectors[i] = f.allocFReg(0)
		f.fpinned = f.fpinned.add(vectors[i])
	}
	counter, limit, acc, partial, ptr, weight := regs[0], regs[1], regs[2], regs[3], regs[4], regs[5]
	f.readByteReduceLocal(p.counter, counter)
	f.readByteReduceLocal(p.limit, limit)
	f.readByteReduceLocal(p.acc, acc)
	f.cmpRR(counter, limit, false)
	empty := f.a.Bcond(condAE)
	// Widen before adding the static offset. This proves every byte and rejects
	// wrapping ranges even for a full 4 GiB memory32. No source local is changed.
	f.a.MovImm64(X16, uint64(p.offset))
	f.a.Add64(X16, X16, limit)
	mb := f.memSizeReg
	if mb == regNone {
		mb = X17
		f.ld64(mb, linMemReg, -int32(bdCurBytes))
	}
	f.cmpRR(X16, mb, true)
	outOfBounds := f.a.Bcond(condA)
	f.a.Add64(ptr, linMemReg, counter)
	if p.offset != 0 {
		f.a.MovImm64(X16, uint64(p.offset))
		f.a.Add64(ptr, ptr, X16)
	}
	f.a.MovImm64(partial, 0)
	if p.weighted {
		f.a.MovImm64(weight, uint64(uint32(p.bias)))
		f.a.Add32(weight, weight, counter)
	}
	poll := f.loopInterruptible()
	if poll {
		f.emitInterruptCheck(false)
	}
	// For sixteen bytes, sum(byte*(weight+i)) equals weight*sum(byte)
	// plus sum(byte*i), modulo 2^32. Both horizontal halfword sums are exact:
	// sum(byte) <= 4080 and sum(byte*i) <= 30600. No wider multiply is needed,
	// even when the original wrapping weight crosses zero or the signed boundary.
	f.a.Sub32(X17, limit, counter)
	f.cmpImm(X17, 64, false)
	toScalar := f.a.Bcond(condB)
	bytes, lo, hi, biasLo, biasHi := vectors[0], vectors[1], vectors[2], vectors[3], vectors[4]
	if p.weighted {
		f.buildV128Const(biasLo, 0x0003000200010000, 0x0007000600050004)
		f.buildV128Const(biasHi, 0x000b000a00090008, 0x000f000e000d000c)
	}
	vectorLoop := f.a.Len()
	if poll {
		f.emitInterruptCheck(false)
	}
	f.a.LdrQ(bytes, ptr, 0)
	if p.weighted {
		f.a.NeonUxtlHfromB(lo, bytes)
		f.a.NeonUxtl2HfromB(hi, bytes)
		f.a.NeonMulH(lo, lo, biasLo)
		f.a.NeonMulH(hi, hi, biasHi)
		f.a.NeonAddH(lo, lo, hi)
		f.a.NeonAddvH(lo, lo)
		f.a.NeonUmovH(X17, lo, 0)
	}
	f.a.NeonUaddlpHfromB(bytes, bytes)
	f.a.NeonAddvH(bytes, bytes)
	f.a.NeonUmovH(X16, bytes, 0)
	if p.weighted {
		f.a.Madd32(acc, X16, weight, acc)
		f.a.Add32(acc, acc, X17)
		f.a.AddImm32(weight, weight, 16)
	} else {
		f.a.Add32(acc, acc, X16)
	}
	f.a.AddImm64(ptr, ptr, 16)
	f.a.AddImm32(counter, counter, 16)
	f.a.Sub32(X17, limit, counter)
	f.cmpImm(X17, 16, false)
	f.patchBranch19(f.a.Bcond(condAE), vectorLoop)
	f.patchBranch19(toScalar, f.a.Len())
	f.a.Sub32(X17, limit, counter)
	f.cmpImm(X17, 4, false)
	toTail := f.a.Bcond(condB)
	group := f.a.Len()
	if poll {
		f.emitInterruptCheck(false)
	}
	for i := uint32(0); i < 4; i++ {
		f.a.Ldrb(X16, ptr, i)
		sum := acc
		if i&1 != 0 {
			sum = partial
		}
		if p.weighted {
			f.a.Madd32(sum, X16, weight, sum)
			f.a.AddImm32(weight, weight, 1)
		} else {
			f.a.Add32(sum, sum, X16)
		}
	}
	f.a.AddImm64(ptr, ptr, 4)
	f.a.AddImm32(counter, counter, 4)
	f.a.Sub32(X17, limit, counter)
	f.cmpImm(X17, 4, false)
	f.patchBranch19(f.a.Bcond(condAE), group)
	f.patchBranch19(toTail, f.a.Len())
	f.cmpRR(counter, limit, false)
	noTail := f.a.Bcond(condE)
	tail := f.a.Len()
	f.a.Ldrb(X16, ptr, 0)
	if p.weighted {
		f.a.Madd32(acc, X16, weight, acc)
		f.a.AddImm32(weight, weight, 1)
	} else {
		f.a.Add32(acc, acc, X16)
	}
	f.a.AddImm64(ptr, ptr, 1)
	f.a.AddImm32(counter, counter, 1)
	f.cmpRR(counter, limit, false)
	f.patchBranch19(f.a.Bcond(condB), tail)
	f.patchBranch19(noTail, f.a.Len())
	f.a.Add32(acc, acc, partial)
	f.writeByteReduceLocal(p.counter, counter)
	f.writeByteReduceLocal(p.acc, acc)
	f.byteReduceLoop = &byteReduceState{counter: p.counter, acc: p.acc, depth: len(f.ctrl) + 1, endSite: f.a.Branch()}
	f.patchBranch19(empty, f.a.Len())
	f.patchBranch19(outOfBounds, f.a.Len())
	f.stats.peep("byte-reduce-loop")
}

func (f *fn) finishByteReduceLoop(depth int) {
	state := f.byteReduceLoop
	if state == nil || state.depth != depth {
		return
	}
	f.patchBranch26(state.endSite, f.a.Len())
	f.setFactsForLocal(state.counter, 0)
	f.setFactsForLocal(state.acc, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.byteReduceLoop = nil
}
