// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"math/bits"
)

// emitFE lowers the core threads proposal's 0xfe instruction family. Keep this
// dispatch exhaustive and fail closed while the family is landed incrementally.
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
		f.a.DmbIsh()
		return nil
	case d.Class == shared.AtomicLoad:
		return f.atomicLoad(d)
	case d.Class == shared.AtomicStore:
		return f.atomicStore(r, d)
	case d.Class == shared.AtomicRMW:
		return f.atomicRMW(d)
	case d.Class == shared.AtomicCmpxchg:
		return f.atomicCmpxchg(d)
	default:
		return fmt.Errorf("arm64: unsupported 0xFE opcode %d", d.Sub)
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

func (f *zT1Body) atomicCmpxchg(d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	replacement := f.materialize(f.popValue())
	f.pinned = f.pinned.add(replacement)
	expected := f.materialize(f.popValue())
	f.pinned = f.pinned.add(expected)

	compare := expected
	if d.Size < d.ResultSize {
		compare = f.allocReg(maskOf(expected, replacement))
		mask := uint64(0xff)
		if d.Size == 2 {
			mask = 0xffff
		} else if d.Size == 4 {
			mask = 0xffffffff
		}
		if d.ResultSize == 8 {
			f.a.AndImm64(compare, expected, mask)
		} else {
			f.a.AndImm32(compare, expected, uint32(mask))
		}
		f.pinned = f.pinned.add(compare)
	}
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))
	old := f.allocReg(maskOf(addr, replacement, expected, compare))
	if f.useAtomicLSE() {
		if d.Size == 8 {
			f.a.MovReg64(old, compare)
		} else {
			f.a.MovReg32(old, compare)
		}
		f.a.CasAL(old, replacement, addr, int(d.Size))
		f.requiresLSE = true
		f.usedARM64Features |= shared.ARM64LSE
	} else {
		status := f.allocReg(maskOf(addr, replacement, expected, compare, old))
		loop := f.a.Len()
		f.a.Ldaxr(old, addr, int(d.Size))
		f.cmpRR(old, compare, d.ResultSize == 8)
		notEqual := f.a.Bcond(condNE)
		f.a.Stlxr(status, replacement, addr, int(d.Size))
		f.patchBranch19(f.a.Cbnz64(status), loop)
		done := f.a.Branch()
		f.patchBranch19(notEqual, f.a.Len())
		f.a.Clrex()
		f.patchBranch26(done, f.a.Len())

		f.release(status)
	}
	f.release(addr)
	if compare != expected {
		f.pinned = f.pinned.remove(compare)
		f.release(compare)
	}
	f.pinned = f.pinned.remove(expected).remove(replacement)
	f.release(expected)
	f.release(replacement)
	if d.ResultSize == 8 {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

func (f *zT1Body) atomicAddr(memoryIndex uint32, off uint64, size int) Reg {
	if addr, ok := f.staticAtomicAddr(memoryIndex, off, size); ok {
		return addr
	}
	provenAlignment := memoryIndex == 0 && size > 1 && f.opt(optAtomicStaticBounds) && f.provesAtomicAlignment(off, size)
	var base, ea Reg
	var disp int32
	if !f.usesIndexedMemory(memoryIndex) {
		ea, _, _, disp = f.memAddr(off, size, false, 0, f.guardMode)
		base = linMemReg
	} else {
		// Keep the atomic address register sequence. Borrowing the shared
		// base here regresses the adjacent acquire/release loop on ARM64.
		base, ea, disp = f.indexedMemAddr(memoryIndex, off, size, false)
	}
	addr := f.allocReg(maskOf(base, ea))
	f.leaScaled(addr, base, ea, 0, disp, true)
	if base != linMemReg {
		f.release(base)
	}
	f.release(ea)
	if size > 1 && !provenAlignment {
		if !f.a.TstImm64(addr, uint64(size-1)) {
			panic("arm64: atomic alignment mask is not encodable")
		}
		f.trapIf(condNE, trapAtomicUnaligned)
	} else if provenAlignment {
		f.stats.peep("atomic-static-alignment")
	}
	return addr
}

func (f *zT1Body) atomicLoad(d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))
	f.emitAtomicLoad(addr, d)
	f.release(addr)
	return nil
}

func (f *zT1Body) emitAtomicLoad(addr Reg, d shared.Atomic) {
	out := f.allocReg(maskOf(addr))
	f.a.Ldar(out, addr, int(d.Size))
	if d.ResultSize == 8 {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
}

func (f *zT1Body) atomicStore(r *wasm.Reader, d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	value, owned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(value)
	load, loadPC, end, reuseAddress := f.inspectAtomicStoreLoadAddress(r, d)
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))
	f.a.Stlr(value, addr, int(d.Size))
	f.pinned = f.pinned.remove(value)
	if owned {
		f.release(value)
	}
	var err error
	if reuseAddress {
		err = f.emitAtomicStoreLoadAddress(r, addr, load, loadPC, end)
	}
	f.release(addr)
	return err
}

func (f *zT1Body) inspectAtomicStoreLoadAddress(source *wasm.Reader, store shared.Atomic) (load shared.Atomic, pc, end int, ok bool) {
	if !f.opt(optAtomicStaticBounds) || len(f.customInstructions) != 0 {
		return shared.Atomic{}, 0, 0, false
	}
	r := *source
	budget := 32
	if !f.matchRepeatedAddress(&r, f.s.back(), f.memoryAddr64(store.MemoryIndex), &budget) {
		return shared.Atomic{}, 0, 0, false
	}
	pc = r.Offset()
	op, err := r.Byte()
	if err != nil || op != 0xfe {
		return shared.Atomic{}, 0, 0, false
	}
	load, err = shared.DecodeAtomicForModule(&r, f.m)
	ok = err == nil && load.Class == shared.AtomicLoad && load.MemoryIndex == store.MemoryIndex &&
		load.Offset == store.Offset && load.Size == store.Size
	return load, pc, r.Offset(), ok
}

// The store checks this same access width and alignment. Linear memory cannot
// shrink, and the intervening expression is pure. Keep both atomic operations,
// including the acquire load that can observe a concurrent store.
func (f *zT1Body) emitAtomicStoreLoadAddress(r *wasm.Reader, addr Reg, load shared.Atomic, pc, end int) error {
	if err := r.JumpTo(end); err != nil {
		return err
	}
	oldPC := f.wasmPC
	f.wasmPC = f.tracePCBase + uint32(pc)
	defer func() { f.wasmPC = oldPC }()
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileInstruction()
		defer f.switchProfileOrigin(previous)
	}
	f.emitAtomicLoad(addr, load)
	f.stats.peep("atomic-store-load-address")
	return nil
}

func (f *zT1Body) atomicRMW(d shared.Atomic) error {
	// Atomics are observable memory barriers: realize deferred reads and discard
	// the scalar store-forwarding window before entering the exclusive loop.
	f.materializePendingLoads()
	f.invalidateStoreForward()

	value := f.popValue()
	vreg, vOwned := f.materializeRead(value)
	f.pinned = f.pinned.add(vreg)
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))

	old := f.allocReg(maskOf(vreg, addr))
	wide := d.ResultSize == 8
	if f.useAtomicLSE() {
		f.atomicRMWLSE(d, vreg, old, addr)
	} else {
		next := f.allocReg(maskOf(vreg, addr, old))
		status := f.allocReg(maskOf(vreg, addr, old, next))
		loop := f.a.Len()
		f.a.Ldaxr(old, addr, int(d.Size))
		switch d.Operation {
		case shared.AtomicAdd:
			if wide {
				f.a.Add64(next, old, vreg)
			} else {
				f.a.Add32(next, old, vreg)
			}
		case shared.AtomicSub:
			if wide {
				f.a.Sub64(next, old, vreg)
			} else {
				f.a.Sub32(next, old, vreg)
			}
		case shared.AtomicAnd:
			if wide {
				f.a.And64(next, old, vreg)
			} else {
				f.a.And32(next, old, vreg)
			}
		case shared.AtomicOr:
			if wide {
				f.a.Orr64(next, old, vreg)
			} else {
				f.a.Orr32(next, old, vreg)
			}
		case shared.AtomicXor:
			if wide {
				f.a.Eor64(next, old, vreg)
			} else {
				f.a.Eor32(next, old, vreg)
			}
		case shared.AtomicXchg:
			if wide {
				f.a.MovReg64(next, vreg)
			} else {
				f.a.MovReg32(next, vreg)
			}
		default:
			return fmt.Errorf("arm64: unsupported atomic RMW operation %d", d.Operation)
		}
		f.a.Stlxr(status, next, addr, int(d.Size))
		f.patchBranch19(f.a.Cbnz64(status), loop)

		f.release(status)
		f.release(next)
	}
	f.release(addr)
	f.pinned = f.pinned.remove(vreg)
	if vOwned {
		f.release(vreg)
	}
	if wide {
		f.pushReg(old, mtI64)
	} else {
		f.pushReg(old, mtI32)
	}
	return nil
}

// Read canonical operands after caller homes are saved, before marshaling any
// host-call arguments. Invalid addresses use the helper's existing traps.
// The returned branch joins the ordinary result/local reconstruction.
func (f *zT1Body) emitAtomicWaitFastPath(helper uint32, slot int, memoryIndex uint32, offset uint64) int {
	size := 4
	if helper == shared.AtomicHelperWait64 {
		size = 8
	}
	memory64 := f.memoryAddr64(memoryIndex)
	checkOverflow := memory64 || offset > 0xffffffff
	overflow := [2]int{-1, -1}
	if memory64 {
		f.ld64(X9, SP, f.spillOff(slot))
	} else {
		f.ld32(X9, SP, f.spillOff(slot))
	}
	if offset != 0 {
		f.a.MovImm64(X16, offset)
		f.a.Add64(X9, X9, X16)
		if checkOverflow {
			f.cmpRR(X9, X16, true)
			overflow[0] = f.a.Bcond(condB)
		}
	}
	f.a.TstImm64(X9, uint64(size-1))
	badAlignment := f.a.Bcond(condNE)
	f.ld64(X10, linMemReg, -int32(offMemoryDirPtr))
	entry := f.memoryDirectoryEntry(X10, memoryIndex)
	f.ld64(X10, X10, entry+abi.MemoryDirBaseOffset)
	f.loadSharedMemoryBytes(X16, X10)
	f.a.AddImm64(X11, X9, uint32(size))
	if checkOverflow {
		f.cmpRR(X11, X9, true)
		overflow[1] = f.a.Bcond(condB)
	}
	f.cmpRR(X11, X16, true)
	outOfBounds := f.a.Bcond(condA)
	var slow int
	if helper == shared.AtomicHelperNotify {
		f.atomicHelperUses |= shared.AtomicHelperUsesNotifyPending
		f.a.SubImm64(X16, X10, abi.SharedNotifyPendingOffset)
		// Order prior guest stores before observing wait's SC announcement.
		// Acquire alone cannot provide the required store/load ordering.
		f.a.DmbIsh()
		f.a.Ldar(X9, X16, 4)
		slow = f.a.Cbnz32(X9)
		f.a.MovImm64(X9, 0)
	} else {
		f.a.Add64(X10, X10, X9)
		f.a.Ldar(X9, X10, size)
		f.ld64(X10, SP, f.spillOff(slot+1))
		f.cmpRR(X9, X10, size == 8)
		// Repeat matching comparisons under the helper's queue mutex, including
		// timeout zero, so the comparison and queue operation stay synchronized.
		slow = f.a.Bcond(condE)
		f.a.MovImm64(X9, 1)
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X9)
	done := f.a.Branch()
	f.patchBranch19(slow, f.a.Len())
	f.patchBranch19(badAlignment, f.a.Len())
	f.patchBranch19(outOfBounds, f.a.Len())
	for _, site := range overflow {
		if site >= 0 {
			f.patchBranch19(site, f.a.Len())
		}
	}
	return done
}

var atomicLSEEnabled = true

func (f *zT1Body) cpuHas(features shared.ARM64Features) bool {
	if f == nil || f.sc == nil {
		return shared.ARM64HostFeatures().Has(features)
	}
	return f.sc.arm64Features.Has(features)
}

func (f *zT1Body) useAtomicLSE() bool {
	return buildfeatures.Threads != 0 && f.opt(optAtomicLSE) && f.cpuHas(shared.ARM64LSE)
}

func (f *zT1Body) atomicRMWLSE(d shared.Atomic, value, old, addr Reg) {
	op := a64.LSEAdd
	src := value
	if d.Operation == shared.AtomicSub || d.Operation == shared.AtomicAnd {
		// Borrowed source registers must survive subtraction/complement. The
		// hardware operation truncates the transformed value to the memory width.
		src = f.allocReg(maskOf(value, old, addr))
		if d.Operation == shared.AtomicSub {
			if d.Size == 8 {
				f.a.Sub64(src, ZR, value)
			} else {
				f.a.Sub32(src, ZR, value)
			}
		} else {
			op = a64.LSEClear
			f.a.MovImm64(src, ^uint64(0))
			if d.Size == 8 {
				f.a.Eor64(src, src, value)
			} else {
				f.a.Eor32(src, src, value)
			}
		}
	} else {
		switch d.Operation {
		case shared.AtomicAdd:
		case shared.AtomicOr:
			op = a64.LSESet
		case shared.AtomicXor:
			op = a64.LSEXor
		case shared.AtomicXchg:
			op = a64.LSESwap
		default:
			panic("arm64: invalid LSE atomic RMW operation")
		}
	}
	f.a.AtomicRMWAL(op, src, old, addr, int(d.Size))
	if src != value {
		f.release(src)
	}
	f.requiresLSE = true
	f.usedARM64Features |= shared.ARM64LSE
}

var atomicNotifyEmptyEnabled = true

// Arguments and caller homes are already published to the control frame. Both
// paths join before the ordinary result/local reconstruction, so the shortcut
// obeys the same register and GC frame contract as the helper.
func (f *zT1Body) notifyEmptyShortcut(memoryIndex uint32) int {
	var fallback [5]int
	n := 0
	cold := func(site int) { fallback[n] = site; n++ }
	f.ld64(X9, X11, hcArgs)
	f.ld64(X10, X11, hcArgs+16)
	f.a.Adds64(X9, X9, X10)
	cold(f.a.Bcond(condAE))
	f.a.TstImm64(X9, 3)
	cold(f.a.Bcond(condNE))
	if memoryIndex == 0 && !f.threadedMemory0 {
		f.a.MovReg64(X10, linMemReg)
	} else {
		f.ld64(X10, linMemReg, -int32(offMemoryDirPtr))
		entry := f.memoryDirectoryEntry(X10, memoryIndex)
		f.ld64(X10, X10, entry+abi.MemoryDirBaseOffset)
	}
	f.a.MovImm64(X16, 4)
	f.a.Adds64(X9, X9, X16)
	cold(f.a.Bcond(condAE))
	if f.memoryShared(memoryIndex) {
		f.loadSharedMemoryBytes(X16, X10)
	} else {
		f.ld64(X16, X10, -int32(bdCurBytes))
	}
	f.cmpRR(X9, X16, true)
	cold(f.a.Bcond(condA))
	if f.memoryShared(memoryIndex) {
		f.atomicHelperUses |= shared.AtomicHelperUsesNotifyPending
		f.a.SubImm64(X16, X10, abi.SharedNotifyPendingOffset)
		// Acquire alone does not order an earlier plain Wasm store before
		// this load. Pair a full barrier with wait's SC pending publication.
		f.a.DmbIsh()
		f.a.Ldar(X9, X16, 4)
		cold(f.a.Cbnz32(X9))
	}
	f.st64(X11, hcResults, ZR)
	done := f.a.Branch()
	for _, site := range fallback[:n] {
		f.patchBranch19(site, f.a.Len())
	}
	f.stats.peep("atomic-notify-empty")
	return done
}

var atomicStaticBoundsEnabled = true

// The bounds check still evaluates the address and traps before the access.
// Removing a redundant alignment test never changes the atomic instruction.
func (f *zT1Body) provesAtomicAlignment(offset uint64, size int) bool {
	address := f.s.back()
	mask := uint64(size - 1)
	if value, ok := atomicAddressConst(address); ok {
		return (value+offset)&mask == 0
	}
	if offset&mask != 0 || address == nil || !address.isDeferred() {
		return false
	}
	if op := address.deferredOp(); op == opZExt32 || op == opSExt32 {
		address = f.s.arg0(address)
	}
	if address == nil || !address.isDeferred() {
		return false
	}
	switch address.deferredOp() {
	case opShl:
		value, known := atomicAddressConst(f.s.arg1(address))
		widthMask := uint64(31)
		if address.st.typ == mtI64 {
			widthMask = 63
		}
		return known && value&widthMask >= uint64(bits.TrailingZeros64(uint64(size)))
	case opAnd, opMul:
		value, known := atomicAddressConst(f.s.arg1(address))
		if !known {
			value, known = atomicAddressConst(f.s.arg0(address))
		}
		return known && value&mask == 0
	default:
		return false
	}
}

func atomicAddressConst(e *elem) (uint64, bool) {
	if e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return 0, false
	}
	return uint64(e.st.cval), true
}

func (f *zT1Body) staticAtomicAddr(memoryIndex uint32, offset uint64, size int) (Reg, bool) {
	if memoryIndex != 0 || !(buildfeatures.Threads != 0 && f.opt(optAtomicStaticBounds)) {
		return regNone, false
	}
	e := f.s.back()
	mt, ok := f.memoryType(0)
	if !ok || e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return regNone, false
	}
	ea, ok := shared.ProvenAtomicAddress(mt, uint32(e.st.cval), offset, size)
	if !ok {
		return regNone, false
	}
	f.materializePendingTraps()
	f.dropValue()
	addr := f.allocReg(0)
	if !f.threadedMemory0 {
		f.a.MovReg64(addr, linMemReg)
	} else if base := f.cachedSharedMemoryBase(); base != regNone {
		f.a.MovReg64(addr, base)
	} else {
		f.ld64(addr, linMemReg, -int32(offMemoryDirPtr))
		f.ld64(addr, addr, 0)
	} // memory zero backing base
	if ea != 0 {
		if ea <= 0x7fffffff {
			f.addDisp(addr, addr, int32(ea), true)
		} else {
			t := f.allocReg(maskOf(addr))
			f.a.MovImm64(t, ea)
			f.a.Add64(addr, addr, t)
			f.release(t)
		}
	}
	f.stats.peep("atomic-static-bounds")
	return addr, true
}

var atomicZeroWaitEnabled = true

func (f *zT1Body) atomicZeroWait(d shared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	f.dropValue() // proven literal zero timeout
	expected, owned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(expected)
	// Match the helper's alignment-before-bounds trap order. Only low address
	// bits matter here; the ordinary address lowerer still checks full addition.
	address, _ := f.materializeRead(f.s.back())
	align := f.allocReg(maskOf(address, expected))
	f.a.MovReg32(align, address)
	f.addDisp(align, align, int32(uint32(d.Offset)), false)
	if !f.a.TstImm64(align, uint64(d.Size-1)) {
		panic("atomic wait alignment mask")
	}
	f.trapIf(condNE, trapAtomicUnaligned)
	f.release(align)
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))
	out := f.allocReg(maskOf(addr, expected))
	f.a.Ldar(out, addr, int(d.Size))
	f.cmpRR(out, expected, d.Size == 8)
	f.a.Cset32(out, condE)
	f.a.AddImm32(out, out, 1) // mismatch 1; equal with zero timeout 2
	f.release(addr)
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
	f.a.MovReg32(align, address)
	f.addDisp(align, align, int32(uint32(d.Offset)), false)
	f.a.TstImm64(align, 3)
	f.trapIf(condNE, trapAtomicUnaligned)
	f.release(align)
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, 4)
	f.release(addr)
	// Preserve queue-event ordering even though no waiter can wake.
	f.a.DmbIsh()
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: 0})
	f.stats.peep("atomic-notify-empty")
	return nil
}
