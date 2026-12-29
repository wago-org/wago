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
	"github.com/wago-org/wago/src/core/runtime/abi"
)

func (f *zT1Body) emitFE(r *wasm.Reader) error {
	d, err := shared.DecodeAtomicForModule(r, f.m)
	if err != nil {
		return err
	}
	switch {
	case d.Class == shared.AtomicNotify || d.Class == shared.AtomicWait:
		return f.atomicWaitHelper(d)
	case d.Class == shared.AtomicFence:
		f.materializePendingLoads()
		f.invalidateStoreForward()
		f.a.Mfence()
		return nil
	case d.Class == shared.AtomicLoad:
		return f.atomicLoad(d)
	case d.Class == shared.AtomicStore:
		return f.atomicStore(d)
	case d.Class == shared.AtomicRMW && (d.Operation == shared.AtomicAdd || d.Operation == shared.AtomicSub):
		if handled, err := f.atomicRMWDroppedNext(r, d); handled || err != nil {
			return err
		}
		return f.atomicRMWNative(d)
	case d.Class == shared.AtomicRMW && d.Operation == shared.AtomicXchg:
		return f.atomicRMWNative(d)
	case d.Class == shared.AtomicRMW:
		if handled, err := f.atomicRMWDroppedNext(r, d); handled || err != nil {
			return err
		}
		return f.atomicRMWCAS(d)
	case d.Class == shared.AtomicCmpxchg:
		return f.atomicCmpxchg(d)
	default:
		return fmt.Errorf("amd64: unsupported 0xFE opcode %d", d.Sub)
	}
}

func (f *zT1Body) atomicWaitHelper(d shared.Atomic) error {
	if d.Class == shared.AtomicNotify && buildfeatures.Threads != 0 && f.opt(optAtomicNotifyEmpty) && d.MemoryIndex == 0 && f.threadedMemory0 && !f.memoryAddr64(0) {
		top := f.s.back()
		if top.elemKind() == ekValue && top.st.kind == stConst && top.st.cval == 0 {
			return f.atomicZeroNotify(d)
		}
	}
	if d.Class == shared.AtomicWait && buildfeatures.Threads != 0 && f.opt(optAtomicZeroWait) {
		mt, ok := f.memoryType(d.MemoryIndex)
		top := f.s.back()
		if ok && mt.Shared && top.elemKind() == ekValue && top.st.kind == stConst && top.st.cval == 0 {
			f.consumeGCFrameCallsite()
			return f.atomicZeroWait(d)
		}
	}

	helper := shared.AtomicHelperNotify
	params := []wasm.ValType{wasm.I32, wasm.I32, wasm.I64}
	if d.Class == shared.AtomicWait {
		helper = shared.AtomicHelperWait32
		params = []wasm.ValType{wasm.I32, wasm.I32, wasm.I64, wasm.I64}
		if d.Size == 8 {
			helper = shared.AtomicHelperWait64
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
	return f.callHostSync(int(shared.AtomicWaitDispatchBit|helper), ft)
}

// prepareAtomicOperands finishes deferred expressions while their results are
// still spillable. A variable shift can displace a pinned RCX; capturing an
// operand register before evaluating the address or expected value would then
// retain its stale location.
func (f *zT1Body) prepareAtomicOperands(count int) {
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

func (f *zT1Body) atomicCmpxchg(d shared.Atomic) error {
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

func (f *zT1Body) atomicRMWCAS(d shared.Atomic) error {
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
	case shared.AtomicSub:
		opcode = 0x29
	case shared.AtomicAnd:
		opcode = 0x21
	case shared.AtomicOr:
		opcode = 0x09
	case shared.AtomicXor:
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

func (f *zT1Body) atomicMem(memoryIndex uint32, off uint64, size int) (base, ea Reg, disp int32) {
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

func (f *zT1Body) atomicLoad(d shared.Atomic) error {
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

func (f *zT1Body) atomicStore(d shared.Atomic) error {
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

func (f *zT1Body) atomicRMWNative(d shared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	f.pinned = f.pinned.add(value)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	if d.Operation == shared.AtomicAdd || d.Operation == shared.AtomicSub {
		if d.Operation == shared.AtomicSub {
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
func (f *zT1Body) atomicRMWDroppedNext(r *wasm.Reader, d shared.Atomic) (bool, error) {
	switch d.Operation {
	case shared.AtomicAdd, shared.AtomicSub, shared.AtomicAnd, shared.AtomicOr, shared.AtomicXor:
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

func (f *zT1Body) atomicRMWNoResult(d shared.Atomic) error {
	f.prepareAtomicOperands(2)
	f.invalidateStoreForward()
	value := f.materialize(f.popValue())
	f.pinned = f.pinned.add(value)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	opcode := byte(0)
	switch d.Operation {
	case shared.AtomicAdd:
		opcode = 0x01
		if d.Size == 1 {
			opcode = 0x00
		}
	case shared.AtomicSub:
		opcode = 0x29
		if d.Size == 1 {
			opcode = 0x28
		}
	case shared.AtomicAnd:
		opcode = 0x21
		if d.Size == 1 {
			opcode = 0x20
		}
	case shared.AtomicOr:
		opcode = 0x09
		if d.Size == 1 {
			opcode = 0x08
		}
	case shared.AtomicXor:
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

// emitAtomicWaitFastPath reads canonical operand slots before marshaling any
// host-call arguments. Caller-saved registers are available after local spills.
// The returned branch skips the Go transition and joins its result reload.
// Invalid arguments use Go's existing traps instead of duplicate native stubs.
func (f *zT1Body) emitAtomicWaitFastPath(helper uint32, slot int, memoryIndex uint32, offset uint64) int {
	memory64 := f.memoryAddr64(memoryIndex)
	checkOverflow := memory64 || offset > 0xffffffff
	overflow := [2]int{-1, -1}
	if memory64 {
		f.a.Load64(RAX, RSP, f.spillOff(slot))
	} else {
		f.a.Load32(RAX, RSP, f.spillOff(slot))
	}
	size := int32(4)
	if helper != shared.AtomicHelperNotify {
		if helper == shared.AtomicHelperWait64 {
			size = 8
		}
	}
	if offset != 0 {
		if offset <= 0xffffffff {
			f.a.MovImm32(RDI, int32(offset))
		} else {
			f.a.MovImm64(RDI, offset)
		}
		f.a.Add64(RAX, RDI)
		if checkOverflow {
			overflow[0] = f.a.JccPlaceholder(condB)
		}
	}
	f.a.TestImm(RAX, uint32(size-1), false)
	badAlignment := f.a.JccPlaceholder(condNE)
	f.a.Load64(RSI, RBX, -offMemoryDirPtr)
	f.a.Load64(RSI, RSI, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
	f.a.Load64(RDI, RSI, -abi.ActualLinMemByteSize64Offset)
	f.a.AluRI(0, RAX, size, true)
	if checkOverflow {
		overflow[1] = f.a.JccPlaceholder(condB)
	}
	f.a.Cmp64(RAX, RDI)
	outOfBounds := f.a.JccPlaceholder(condA)
	if helper == shared.AtomicHelperNotify {
		f.atomicHelperUses |= shared.AtomicHelperUsesNotifyPending
		// Pair with wait's announcement before its value load. Prior guest stores
		// must be visible before concluding that nobody can need this wake.
		// A locked no-op on this activation's stack avoids writing the shared
		// queue-state cache line while providing the required store/load fence.
		f.a.MovImm32(RAX, 0)
		f.a.LockAluIdx(0x09, RSP, RAX, RAX, 0, 4)
		f.a.Load32(RDI, RSI, -abi.SharedNotifyPendingOffset)
		f.a.TestSelf(RDI, false)
		slow := f.a.JccPlaceholder(condNE)
		f.a.MovImm32(RAX, 0)
		f.a.Load64(R8, RBX, -offCustomCtx)
		f.a.Store64(R8, hcResults, RAX)
		done := f.a.JmpPlaceholder()
		f.a.PatchRel32(slow, f.a.Len())
		f.a.PatchRel32(badAlignment, f.a.Len())
		f.a.PatchRel32(outOfBounds, f.a.Len())
		for _, site := range overflow {
			if site >= 0 {
				f.a.PatchRel32(site, f.a.Len())
			}
		}
		return done
	}
	f.a.Load64(RDI, RSP, f.spillOff(slot+1))
	f.a.LoadIdx(RAX, RSI, RAX, -size, int(size), false, size == 8)
	if size == 8 {
		f.a.Cmp64(RAX, RDI)
	} else {
		f.a.Cmp32(RAX, RDI)
	}
	// A matching wait must synchronize its comparison with the queue operation,
	// even for timeout zero. Let the helper repeat it under the queue mutex.
	slow := f.a.JccPlaceholder(condE)
	f.a.MovImm32(RAX, 1)
	f.a.Load64(R8, RBX, -offCustomCtx)
	f.a.Store64(R8, hcResults, RAX)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(slow, f.a.Len())
	f.a.PatchRel32(badAlignment, f.a.Len())
	f.a.PatchRel32(outOfBounds, f.a.Len())
	for _, site := range overflow {
		if site >= 0 {
			f.a.PatchRel32(site, f.a.Len())
		}
	}
	return done
}

var atomicNotifyEmptyEnabled = true

func (f *zT1Body) notifyEmptyShortcut(memoryIndex uint32) int {
	var fallback [5]int
	n := 0
	cold := func(site int) { fallback[n] = site; n++ }
	f.a.Load64(RAX, R8, hcArgs)
	f.a.Load64(RCX, R8, hcArgs+16)
	f.a.Add64(RAX, RCX)
	cold(f.a.JccPlaceholder(condB))
	f.a.TestImm(RAX, 3, false)
	cold(f.a.JccPlaceholder(condNE))
	if memoryIndex == 0 && !f.threadedMemory0 {
		f.a.MovReg64(RDX, RBX)
	} else {
		f.a.Load64(RDX, RBX, -offMemoryDirPtr)
		f.a.Load64(RDX, RDX, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
	}
	f.a.AluRI(0, RAX, 4, true)
	cold(f.a.JccPlaceholder(condB))
	f.a.Load64(RCX, RDX, -bdCurBytes)
	f.a.Cmp64(RAX, RCX)
	cold(f.a.JccPlaceholder(condA))
	if f.memoryShared(memoryIndex) {
		f.atomicHelperUses |= shared.AtomicHelperUsesNotifyPending
		// Pair with wait's SC pending publication before its value check.
		// Earlier plain Wasm stores must become visible before testing waiters.
		f.a.Mfence()
		f.a.Load32(RCX, RDX, -abi.SharedNotifyPendingOffset)
		f.a.TestSelf(RCX, false)
		cold(f.a.JccPlaceholder(condNE))
	}
	f.a.MovImm64(RAX, 0)
	f.a.Store64(R8, hcResults, RAX)
	done := f.a.JmpPlaceholder()
	for _, site := range fallback[:n] {
		f.a.PatchRel32(site, f.a.Len())
	}
	f.stats.peep("atomic-notify-empty")
	return done
}

var atomicStaticBoundsEnabled = true

func (f *zT1Body) staticAtomicMem(memoryIndex uint32, offset uint64, size int) (base, ea Reg, ok bool) {
	if memoryIndex != 0 || !(buildfeatures.Threads != 0 && f.opt(optAtomicStaticBounds)) {
		return regNone, regNone, false
	}
	e := f.s.back()
	mt, valid := f.memoryType(0)
	if !valid || e == nil || !e.isValue() || e.st.kind != stConst {
		return regNone, regNone, false
	}
	address, valid := shared.ProvenAtomicAddress(mt, uint32(e.st.cval), offset, size)
	if !valid {
		return regNone, regNone, false
	}
	f.materializePendingTraps()
	f.dropValue()
	base = f.allocReg(0)
	if !f.threadedMemory0 {
		f.a.MovReg64(base, RBX)
	} else if cached := f.cachedSharedMemoryBase(); cached != regNone {
		f.a.MovReg64(base, cached)
	} else {
		f.a.Load64(base, RBX, -offMemoryDirPtr)
		f.a.Load64(base, base, 0)
	}
	ea = f.allocReg(maskOf(base))
	f.a.MovImm64(ea, address)
	f.stats.peep("atomic-static-bounds")
	return base, ea, true
}

var atomicZeroWaitEnabled = true

func (f *zT1Body) atomicZeroWait(d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	f.dropValue() // proven literal zero timeout
	f.prepareAtomicOperands(2)
	expected, owned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(expected)
	// Preserve alignment-before-bounds traps, including offsets that cross u32.
	address, _ := f.materializeRead(f.s.back())
	align := f.allocReg(maskOf(address).add(expected))
	f.a.MovRegReg32(align, address)
	f.a.AluRI(0, align, int32(uint32(d.Offset)), false)
	f.a.TestImm(align, uint32(d.Size-1), false)
	f.trapIf(condNE, trapAtomicUnaligned)
	f.release(align)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, int(d.Size))
	out := f.allocReg(maskOf(base).add(ea).add(expected))
	f.a.LoadIdx(out, base, ea, disp, int(d.Size), false, d.Size == 8)
	f.a.AluRR(0x39, out, expected, d.Size == 8)
	f.a.SetccReg(condE, out)
	f.a.AluRI(0, out, 1, false)
	f.release(base)
	f.release(ea)
	f.pinned = f.pinned.remove(expected)
	if owned {
		f.release(expected)
	}
	f.pushReg(out, mtI32)
	f.stats.peep("atomic-wait-zero-timeout")
	return nil
}

// A zero notification count still validates the address and orders memory.
func (f *zT1Body) atomicZeroNotify(d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	f.dropValue()
	address, _ := f.materializeRead(f.s.back())
	align := f.allocReg(maskOf(address))
	f.a.MovRegReg32(align, address)
	f.a.AluRI(0, align, int32(uint32(d.Offset)), false)
	f.a.TestImm(align, 3, false)
	f.trapIf(condNE, trapAtomicUnaligned)
	f.release(align)
	base, ea, disp := f.atomicMem(d.MemoryIndex, d.Offset, 4)
	if f.guardMode && d.MemoryIndex == 0 && f.threadedMemory0 &&
		f.cachedSharedMemoryBase() == R15 &&
		f.memoryPageSizeLog2(0) == wasmPageLog {
		// Guarded shared memory elides the explicit bounds check in indexedMemAddr
		// and relies on the memory access itself to fault on guard pages.
		probe := f.allocReg(maskOf(base).add(ea))
		f.a.LoadIdx(probe, base, ea, disp, 4, false, false)
		f.release(probe)
	}
	f.release(base)
	f.release(ea)
	// Preserve queue-event ordering even though no waiter can wake.
	f.a.Mfence()
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 0})
	f.stats.peep("atomic-notify-empty")
	return nil
}
