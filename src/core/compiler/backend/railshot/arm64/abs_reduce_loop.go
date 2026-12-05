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

func (f *fn) inspectAbsReduceLoop(source *wasm.Reader) (shared.AbsReducePlan, bool) {
	if f.nLocals > 32 {
		return shared.AbsReducePlan{}, false
	}
	for _, typ := range f.localType {
		if typ != mtI32 {
			return shared.AbsReducePlan{}, false
		}
	}
	return shared.InspectAbsReduceLoop(source, f.nLocals, f.classifier)
}

func (f *fn) emitAbsReduceLoop(source *wasm.Reader) {
	if !f.opt(optDotLoopVector) || f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.memoryAddr64(0) || f.threadedMemory0 {
		return
	}
	p, ok := f.inspectAbsReduceLoop(source)
	if !ok {
		return
	}
	f.emitProvedAbsReduceLoop(source, p)
}

func (f *fn) emitProvedAbsReduceLoop(source *wasm.Reader, p shared.AbsReducePlan) {
	oldPinned, oldFPinned := f.pinned, f.fpinned
	var regs [6]Reg
	nr := 0
	alloc := func() Reg {
		x := f.allocRegOrNone(0)
		if x != regNone {
			f.pinned = f.pinned.add(x)
			regs[nr] = x
			nr++
		}
		return x
	}
	carrier := func(local int) Reg {
		if reg, _, pin := f.pinReg(local); pin {
			return reg
		}
		return alloc()
	}
	counter, index, acc := carrier(p.Counter), carrier(p.Index), carrier(p.Acc)
	a, b := alloc(), alloc()
	size := f.memSizeReg
	if size == regNone {
		size = alloc()
	}
	defer func() {
		f.pinned = oldPinned
		f.fpinned = oldFPinned
		for i := 0; i < nr; i++ {
			f.release(regs[i])
		}
	}()
	if counter == regNone || index == regNone || acc == regNone || a == regNone || b == regNone || size == regNone {
		return
	}
	available := 0
	blocked := f.blockedFRegs(0)
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			available++
		}
	}
	neededVectors := 3 // one packet, the second input, and the running sum
	if p.Lanes > 4 {
		neededVectors++
	}
	if available < neededVectors {
		return
	}
	read := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dst, 0)
		} else {
			f.ld32(dst, SP, f.localOff(local))
		}
	}
	read(p.Counter, counter)
	read(p.Index, index)
	read(p.Acc, acc)
	// Recover all invariant carriers before any edge can bypass their reload.
	read(p.BaseA, a)
	read(p.BaseB, b)
	if p.StrideIsLocal {
		read(p.StrideLocal, X16)
	}
	if f.memSizeReg == regNone {
		f.ld64(size, linMemReg, -int32(bdCurBytes))
	}
	va := f.allocFReg(0)
	f.fpinned = f.fpinned.add(va)
	vb := f.allocFReg(0)
	f.fpinned = f.fpinned.add(vb)
	vc := regNone
	if p.Lanes > 4 {
		vc = f.allocFReg(0)
		f.fpinned = f.fpinned.add(vc)
	}
	sum := f.allocFReg(0)
	f.fpinned = f.fpinned.add(sum)
	// The eight-word packet can load each stream with one LDP if both
	// halves fit without borrowing an occupied vector register.
	vbHi := regNone
	if p.Lanes == 8 && available > neededVectors {
		vbHi = f.allocFReg(0)
		f.fpinned = f.fpinned.add(vbHi)
	}
	// Prove the complete stream before carrying native pointers. Failure leaves
	// every source local unchanged and resumes the original checked loop.
	var fallback [4]int
	nFallback := 0
	f.cmpImm(counter, 1, false)
	fallback[nFallback] = f.a.Bcond(condBE)
	nFallback++
	if p.StrideIsLocal {
		read(p.StrideLocal, X16)
	} else {
		f.a.MovImm64(X16, uint64(p.StrideValue))
	}
	f.a.SubImm32(X17, counter, 2)
	f.a.Mul64(X17, X17, X16)
	f.cmpRR(X17, size, true)
	fallback[nFallback] = f.a.Bcond(condA)
	nFallback++
	read(p.BaseA, a)
	read(p.BaseB, b)
	f.a.Add64(a, a, index)
	f.a.MovImm64(X16, uint64(p.BiasA))
	f.a.Add64(a, a, X16)
	f.a.Add64(b, b, index)
	f.a.MovImm64(X16, uint64(p.BiasB))
	f.a.Add64(b, b, X16)
	f.a.Add64(X16, a, X17)
	f.a.AddImm64(X16, X16, uint32(4*p.Lanes))
	f.cmpRR(X16, size, true)
	fallback[nFallback] = f.a.Bcond(condA)
	nFallback++
	f.a.Add64(X16, b, X17)
	f.a.AddImm64(X16, X16, uint32(4*p.Lanes))
	f.cmpRR(X16, size, true)
	fallback[nFallback] = f.a.Bcond(condA)
	nFallback++
	f.a.Add64(a, a, linMemReg)
	f.a.Add64(b, b, linMemReg)
	// The stream stride is invariant. The vector packet uses only direct
	// Q loads and NEON arithmetic, so it leaves the backend scratch live.
	if p.StrideIsLocal {
		read(p.StrideLocal, X16)
	} else {
		f.a.MovImm64(X16, uint64(p.StrideValue))
	}
	// Reserve the original scalar tail. The source index is live only at
	// that tail, so compute its wrapping advance for the entire prefix.
	f.a.SubImm32(counter, counter, 1)
	f.a.Madd32(index, counter, X16, index)
	// Addition modulo 2^32 allows each lane to accumulate independently.
	// Reduce once before resuming the checked scalar tail.
	f.a.NeonEor16b(sum, sum, sum)
	loop := f.a.Len()
	if vbHi != regNone {
		f.a.LdpQ(va, vc, a, 0)
		f.a.LdpQ(vb, vbHi, b, 0)
	}
	for off := int32(0); off < int32(4*p.Lanes); off += 16 {
		part, input := va, vb
		if off != 0 {
			part = vc
			if vbHi != regNone {
				input = vbHi
			}
		}
		if vbHi == regNone {
			f.a.LdrQ(part, a, off)
			f.a.LdrQ(input, b, off)
		}
		f.a.NeonSubS(part, part, input)
		f.a.NeonAbsS(part, part)
		if off != 0 {
			f.a.NeonAddS(va, va, part)
		}
	}
	f.a.NeonAddS(sum, sum, va)
	f.a.Add64(a, a, X16)
	f.a.Add64(b, b, X16)
	f.a.SubsImm32(counter, counter, 1)
	f.patchBranch19(f.a.Bcond(condNE), loop)
	f.a.NeonAddvS(sum, sum)
	f.a.FmovToGpr(X16, sum, false)
	f.a.Add32(acc, acc, X16)
	f.a.MovImm32(counter, 1)
	for _, site := range fallback[:nFallback] {
		f.patchBranch19(site, f.a.Len())
	}
	for _, state := range []struct {
		local int
		reg   Reg
	}{{p.Counter, counter}, {p.Index, index}, {p.Acc, acc}} {
		if reg, _, pin := f.pinReg(state.local); pin {
			f.a.MovReg32(reg, state.reg)
			f.markLocalDirty(state.local)
		} else {
			f.st64(SP, f.localOff(state.local), state.reg)
			f.locals[state.local].state = lsMem
		}
		f.setFactsForLocal(state.local, 0)
	}
	if vbHi != regNone {
		f.releaseF(vbHi)
	}
	f.releaseF(sum)
	f.releaseF(va)
	f.releaseF(vb)
	if vc != regNone {
		f.releaseF(vc)
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("abs-reduce-loop-vector")
}
