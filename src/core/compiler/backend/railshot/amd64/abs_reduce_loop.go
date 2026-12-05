// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var absReduceLoopEnabled = os.Getenv("WAGO_AMD64_NO_ABS_REDUCE") != "1"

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

// emitAbsReduceLoop executes a checked vector prefix and leaves one iteration
// to the original loop. The scalar tail commits all temporary-local values in
// source order, and failed range checks leave the original inputs intact.
func (f *fn) emitAbsReduceLoop(source *wasm.Reader) {
	if !absReduceLoopEnabled || !f.cpuHas(shared.AMD64SSSE3) || f.makesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || f.gcFrameRoots != nil || f.memoryAddr64(0) || f.threadedMemory0 ||
		f.memSizeReg == regNone || profileEnabled {
		return
	}
	p, ok := f.inspectAbsReduceLoop(source)
	if !ok {
		return
	}
	f.emitProvedAbsReduceLoop(p)
}

func (f *fn) emitProvedAbsReduceLoop(p shared.AbsReducePlan) {
	var localPins regallocReadMask
	if regallocCheckEnabled {
		localPins = f.checkProtectLocalPins()
		defer checkRestoreRead(f, localPins)
	}
	blocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved).add(RAX).add(RDX)
	if f.pinned.has(RAX) || f.pinned.has(RDX) || f.pinnedLocalMask.has(RAX) || f.pinnedLocalMask.has(RDX) ||
		f.reserved.has(RAX) || f.reserved.has(RDX) || f.regUser[RAX] != nil || f.regUser[RDX] != nil {
		return
	}
	var regs [6]Reg
	var temporary [6]bool
	for i := range regs {
		regs[i] = regNone
	}
	for i, local := range [...]int{p.Counter, p.Index, p.Acc} {
		if reg, _, pinned := f.pinReg(local); pinned {
			if f.regUser[reg] != nil || f.locals[local].state == lsMem {
				return
			}
			regs[i] = reg
		}
	}
	for i := range regs {
		if regs[i] != regNone {
			continue
		}
		for _, reg := range gpAlloc {
			if !blocked.has(reg) && f.regUser[reg] == nil {
				regs[i], temporary[i] = reg, true
				blocked = blocked.add(reg)
				break
			}
		}
		if regs[i] == regNone {
			return
		}
	}
	blockedFP := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	freeFP := 0
	for reg := Reg(0); reg < 16; reg++ {
		if !blockedFP.has(reg) && f.fregUser[reg] == nil {
			freeFP++
		}
	}
	if freeFP < 4 {
		return
	}
	oldPinned, oldFPinned := f.pinned, f.fpinned
	f.pinned = f.pinned.add(RAX).add(RDX)
	for _, reg := range regs {
		f.pinned = f.pinned.add(reg)
	}
	var vectors [4]Reg
	for i := range vectors {
		vectors[i] = f.allocFReg(0)
		f.fpinned = f.fpinned.add(vectors[i])
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for i, reg := range regs {
			if temporary[i] {
				f.release(reg)
			}
		}
		for _, reg := range vectors {
			f.releaseF(reg)
		}
	}()
	counter, index, acc, a, b, stride := regs[0], regs[1], regs[2], regs[3], regs[4], regs[5]
	if regallocCheckEnabled {
		for _, local := range [...]int{p.Counter, p.Index, p.Acc} {
			f.checkAllowLocalPinWrite(localPins, local)
		}
	}
	read := func(local int, dst Reg) {
		if reg, _, pinned := f.pinReg(local); pinned {
			f.recoverLocal(local)
			f.a.MovRegReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.XorSelf32(dst)
		} else {
			f.loadFrameInt(dst, f.localAddr(local), mtI32)
		}
	}
	read(p.Counter, counter)
	read(p.Index, index)
	read(p.Acc, acc)
	read(p.BaseA, a)
	read(p.BaseB, b)
	if p.StrideIsLocal {
		read(p.StrideLocal, stride)
	} else {
		f.a.MovImm32(stride, int32(p.StrideValue))
	}
	var fallback [4]int
	f.a.AluRI(cmpDigit, counter, 1, false)
	fallback[0] = f.a.JccPlaceholder(condBE)
	f.a.MovRegReg32(RAX, counter)
	f.a.AluRI(5, RAX, 2, false)
	f.a.IMul(RAX, stride, true)
	f.a.Cmp64(RAX, f.memSizeReg)
	fallback[1] = f.a.JccPlaceholder(condA)
	f.a.Add64(a, index)
	f.a.Add64(b, index)
	if p.BiasA != 0 {
		f.a.AluRI(0, a, int32(p.BiasA), true)
	}
	if p.BiasB != 0 {
		f.a.AluRI(0, b, int32(p.BiasB), true)
	}
	f.a.MovReg64(RDX, a)
	f.a.Add64(RDX, RAX)
	f.a.AluRI(0, RDX, int32(4*p.Lanes), true)
	f.a.Cmp64(RDX, f.memSizeReg)
	fallback[2] = f.a.JccPlaceholder(condA)
	f.a.MovReg64(RDX, b)
	f.a.Add64(RDX, RAX)
	f.a.AluRI(0, RDX, int32(4*p.Lanes), true)
	f.a.Cmp64(RDX, f.memSizeReg)
	fallback[3] = f.a.JccPlaceholder(condA)
	f.a.Add64(a, RBX)
	f.a.Add64(b, RBX)
	f.a.AluRI(5, counter, 1, false)
	f.a.MovRegReg32(RDX, counter)
	f.a.IMul(RDX, stride, false)
	f.a.Add32(index, RDX)
	va, vb, sum, tmp := vectors[0], vectors[1], vectors[2], vectors[3]
	f.a.SseRR(0x66, 0xef, sum, sum, false)
	f.a.AlignLoop()
	loop := f.a.Len()
	for off := int32(0); off < int32(4*p.Lanes); off += 16 {
		f.mov128LoadDisp(va, a, off)
		f.mov128LoadDisp(vb, b, off)
		f.a.SseRR(0x66, 0xfa, va, vb, false)
		f.a.SseMapRR(0x66, 0x38, 0x1e, va, va)
		f.a.SseRR(0x66, 0xfe, sum, va, false)
	}
	f.a.Add64(a, stride)
	f.a.Add64(b, stride)
	f.a.AluRI(5, counter, 1, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)
	f.a.Pshufd(tmp, sum, 0x4e)
	f.a.SseRR(0x66, 0xfe, sum, tmp, false)
	f.a.Pshufd(tmp, sum, 0xb1)
	f.a.SseRR(0x66, 0xfe, sum, tmp, false)
	f.a.MovXmmToGpr(RAX, sum, false)
	f.a.Add32(acc, RAX)
	f.a.MovImm32(counter, 1)
	for _, site := range fallback {
		f.a.PatchRel32(site, f.a.Len())
	}
	for _, value := range []struct {
		local int
		reg   Reg
	}{{p.Counter, counter}, {p.Index, index}, {p.Acc, acc}} {
		f.storeFrameInt(f.localAddr(value.local), value.reg, mtI32)
		if reg, _, pinned := f.pinReg(value.local); pinned {
			if regallocCheckEnabled {
				f.checkAllowLocalPinWrite(localPins, value.local)
			}
			f.a.MovRegReg32(reg, value.reg)
			f.locals[value.local].state = lsStackReg
		} else {
			f.locals[value.local].state = lsMem
		}
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("abs-reduce-loop-vector")
}
