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

	railshared "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func (f *fn) emitFE(r *wasm.Reader) error {
	d, err := railshared.DecodeAtomicForModule(r, f.m)
	if err != nil {
		return err
	}
	switch {
	case d.Class == railshared.AtomicNotify || d.Class == railshared.AtomicWait:
		return f.atomicWaitHelper(d)
	case d.Class == railshared.AtomicFence:
		f.materializePendingLoads()
		f.invalidateStoreForward()
		f.a.Mfence()
		return nil
	case d.Class == railshared.AtomicLoad:
		return f.atomicLoad(d)
	case d.Class == railshared.AtomicStore:
		return f.atomicStore(d)
	case d.Class == railshared.AtomicRMW && (d.Operation == railshared.AtomicAdd || d.Operation == railshared.AtomicSub):
		if handled, err := f.atomicRMWDroppedNext(r, d); handled || err != nil {
			return err
		}
		return f.atomicRMWNative(d)
	case d.Class == railshared.AtomicRMW && d.Operation == railshared.AtomicXchg:
		return f.atomicRMWNative(d)
	case d.Class == railshared.AtomicRMW:
		if handled, err := f.atomicRMWDroppedNext(r, d); handled || err != nil {
			return err
		}
		return f.atomicRMWCAS(d)
	case d.Class == railshared.AtomicCmpxchg:
		return f.atomicCmpxchg(d)
	default:
		return fmt.Errorf("amd64: unsupported 0xFE opcode %d", d.Sub)
	}
}

func (f *fn) atomicWaitHelper(d railshared.Atomic) error {
	if d.Class == railshared.AtomicNotify && buildfeatures.Threads != 0 && f.opt(optAtomicNotifyEmpty) && d.MemoryIndex == 0 && f.threadedMemory0 && !f.memoryAddr64(0) {
		top := f.s.back()
		if top.elemKind() == ekValue && top.st.kind == stConst && top.st.cval == 0 {
			return f.atomicZeroNotify(d)
		}
	}
	if d.Class == railshared.AtomicWait && buildfeatures.Threads != 0 && f.opt(optAtomicZeroWait) {
		mt, ok := f.memoryType(d.MemoryIndex)
		top := f.s.back()
		if ok && mt.Shared && top.elemKind() == ekValue && top.st.kind == stConst && top.st.cval == 0 {
			f.consumeGCFrameCallsite()
			return f.atomicZeroWait(d)
		}
	}

	helper := railshared.AtomicHelperNotify
	params := []wasm.ValType{wasm.I32, wasm.I32, wasm.I64}
	if d.Class == railshared.AtomicWait {
		helper = railshared.AtomicHelperWait32
		params = []wasm.ValType{wasm.I32, wasm.I32, wasm.I64, wasm.I64}
		if d.Size == 8 {
			helper = railshared.AtomicHelperWait64
			params[1] = wasm.I64
		}
	}
	if f.memoryAddr64(d.MemoryIndex) {
		params[0] = wasm.I64
	}
	f.pushValue(storage{kind: stConst, typ: mtI64, cval: int64(d.Offset)})
	if d.MemoryIndex != 0 {
		params = append(params, wasm.I32)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(d.MemoryIndex)})
	}
	ft := &wasm.CompType{Kind: wasm.CompFunc, Params: params, Results: []wasm.ValType{wasm.I32}}
	return f.callHostSync(int(railshared.AtomicWaitDispatchBit|helper), ft)
}

// prepareAtomicOperands finishes deferred expressions while their results are
// still spillable. A variable shift can displace a pinned RCX; capturing an
// operand register before evaluating the address or expected value would then
// retain its stale location.
func (f *fn) prepareAtomicOperands(count int) {
	f.materializePendingLoads()
	var roots [3]*elem
	root := f.s.back()
	for i := count - 1; i >= 0; i-- {
		roots[i] = root
		if i > 0 {
			root = f.s.prev(f.s.baseOfValentBlock(root))
		}
	}
	for _, root := range roots[:count] {
		if root.isDeferred() {
			f.materialize(root)
		}
	}
}

func (f *fn) atomicCmpxchg(d railshared.Atomic) error {
	f.prepareAtomicOperands(3)
	f.invalidateStoreForward()
	replacement := f.materialize(f.popValue())
	f.pinned = f.pinned.add(replacement)
	expected := f.materialize(f.popValue())
	f.pinned = f.pinned.add(expected)
	relocateRAX := func(reg Reg) Reg {
		if reg != RAX {
			return reg
		}
		safe := f.allocReg(maskOf(RAX))
		f.a.MovReg64(safe, RAX)
		f.pinned = f.pinned.remove(RAX).add(safe)
		f.release(RAX)
		return safe
	}
	replacement = relocateRAX(replacement)
	expected = relocateRAX(expected)
	f.spillIfUsed(RAX)
	f.pinned = f.pinned.add(RAX)
	if d.ResultSize == 8 {
		f.a.MovReg64(RAX, expected)
	} else {
		f.a.MovRegReg32(RAX, expected)
	}
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	f.a.LockCmpxchgIdx(base, ea, replacement, disp, int(d.Size))
	if d.Size == 1 {
		f.a.Movzx8(RAX, RAX, d.ResultSize == 8)
	} else if d.Size == 2 {
		f.a.Movzx16(RAX, RAX, d.ResultSize == 8)
	} else if d.Size == 4 && d.ResultSize == 8 {
		f.a.MovRegReg32(RAX, RAX)
	}
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(expected).remove(replacement).remove(RAX)
	f.release(expected)
	f.release(replacement)
	if d.ResultSize == 8 {
		f.pushReg(RAX, mtI64)
	} else {
		f.pushReg(RAX, mtI32)
	}
	return nil
}

func (f *fn) atomicRMWCAS(d railshared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	if value == RAX {
		safe := f.allocReg(maskOf(RAX))
		f.a.MovReg64(safe, RAX)
		f.release(RAX)
		value = safe
	}
	f.pinned = f.pinned.add(value)
	f.spillIfUsed(RAX)
	f.pinned = f.pinned.add(RAX)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	f.a.LoadIdx(RAX, base, ea, disp, int(d.Size), false, d.ResultSize == 8)
	next := f.allocReg(maskOf(base).add(ea).add(value).add(RAX))
	loop := f.a.Len()
	if d.ResultSize == 8 {
		f.a.MovReg64(next, RAX)
	} else {
		f.a.MovRegReg32(next, RAX)
	}
	var opcode byte
	switch d.Operation {
	case railshared.AtomicSub:
		opcode = 0x29
	case railshared.AtomicAnd:
		opcode = 0x21
	case railshared.AtomicOr:
		opcode = 0x09
	case railshared.AtomicXor:
		opcode = 0x31
	default:
		return fmt.Errorf("amd64: unsupported atomic CAS-loop operation %d", d.Operation)
	}
	f.a.AluRR(opcode, next, value, d.ResultSize == 8)
	f.a.LockCmpxchgIdx(base, ea, next, disp, int(d.Size))
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)
	f.release(next)
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(value).remove(RAX)
	f.release(value)
	if d.ResultSize == 8 {
		f.pushReg(RAX, mtI64)
	} else {
		f.pushReg(RAX, mtI32)
	}
	return nil
}

func (f *fn) atomicMem(memoryIndex uint32, off uint64, size int) (base, ea Reg, disp int32) {
	if base, ea, ok := f.staticAtomicMem(memoryIndex, off, size); ok {
		return base, ea, 0
	}
	if !f.usesIndexedMemory(memoryIndex) {
		if f.memoryAddr64(0) {
			ea, _, _, disp = f.memAddr64(off, size)
		} else {
			ea, _, _, disp = f.memAddr(uint32(off), size, false, 0)
		}
		base = f.allocReg(maskOf(ea))
		f.a.MovReg64(base, RBX)
	} else {
		base, ea, disp = f.indexedMemAddr(memoryIndex, off, size)
	}
	if size > 1 {
		addr := f.allocReg(maskOf(base).add(ea))
		f.a.LeaScaled(addr, base, ea, 0, disp)
		f.a.TestImm(addr, uint32(size-1), false)
		f.trapIf(condNE, trapAtomicUnaligned)
		f.release(addr)
	}
	return
}

func (f *fn) atomicLoad(d railshared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	out := f.allocReg(maskOf(base).add(ea))
	f.a.LoadIdx(out, base, ea, disp, int(d.Size), false, d.ResultSize == 8)
	f.release(base)
	f.release(ea)
	if d.ResultSize == 8 {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
	return nil
}

func (f *fn) atomicStore(d railshared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	f.pinned = f.pinned.add(value)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	f.a.XchgIdx(base, ea, value, disp, int(d.Size))
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(value)
	f.release(value)
	return nil
}

func (f *fn) atomicRMWNative(d railshared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	f.pinned = f.pinned.add(value)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	if d.Operation == railshared.AtomicAdd || d.Operation == railshared.AtomicSub {
		if d.Operation == railshared.AtomicSub {
			// The low d.Size bits of a full-width two's-complement negation are
			// exactly the modular negative required by the memory operation.
			f.a.Neg(value, d.ResultSize == 8)
			f.stats.peep("atomic-sub-xadd")
		}
		f.a.LockXaddIdx(base, ea, value, disp, int(d.Size))
	} else {
		f.a.XchgIdx(base, ea, value, disp, int(d.Size))
	}
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(value)
	if d.Size == 1 {
		f.a.Movzx8(value, value, d.ResultSize == 8)
	} else if d.Size == 2 {
		f.a.Movzx16(value, value, d.ResultSize == 8)
	}
	if d.ResultSize == 8 {
		f.pushReg(value, mtI64)
	} else {
		f.pushReg(value, mtI32)
	}
	return nil
}

// atomicRMWDroppedNext uses a native locked ALU form when the next Wasm
// instruction discards the old RMW value. The body loop consumes that drop in
// emitFE, so this path leaves no result on the operand stack.
func (f *fn) atomicRMWDroppedNext(r *wasm.Reader, d railshared.Atomic) (bool, error) {
	switch d.Operation {
	case railshared.AtomicAdd, railshared.AtomicSub, railshared.AtomicAnd, railshared.AtomicOr, railshared.AtomicXor:
	default:
		return false, nil
	}
	if next, ok := r.Peek(); !ok || next != 0x1a { // drop: the old value is unobserved
		return false, nil
	}
	if _, err := r.Byte(); err != nil {
		return true, err
	}
	return true, f.atomicRMWNoResult(d)
}

func (f *fn) atomicRMWNoResult(d railshared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	f.pinned = f.pinned.add(value)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	opcode := byte(0)
	switch d.Operation {
	case railshared.AtomicAdd:
		opcode = 0x01
		if d.Size == 1 {
			opcode = 0x00
		}
	case railshared.AtomicSub:
		opcode = 0x29
		if d.Size == 1 {
			opcode = 0x28
		}
	case railshared.AtomicAnd:
		opcode = 0x21
		if d.Size == 1 {
			opcode = 0x20
		}
	case railshared.AtomicOr:
		opcode = 0x09
		if d.Size == 1 {
			opcode = 0x08
		}
	case railshared.AtomicXor:
		opcode = 0x31
		if d.Size == 1 {
			opcode = 0x30
		}
	default:
		return fmt.Errorf("amd64: unsupported no-result atomic RMW operation %d", d.Operation)
	}
	f.a.LockAluIdx(opcode, base, ea, value, disp, int(d.Size))
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(value)
	f.release(value)
	f.stats.peep("atomic-rmw-dead-result")
	return nil
}
