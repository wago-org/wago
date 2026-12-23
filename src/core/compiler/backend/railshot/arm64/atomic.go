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

	railshared "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// emitFE lowers the core threads proposal's 0xfe instruction family. Keep this
// dispatch exhaustive and fail closed while the family is landed incrementally.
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
		f.a.DmbIsh()
		return nil
	case d.Class == railshared.AtomicLoad:
		return f.atomicLoad(d)
	case d.Class == railshared.AtomicStore:
		return f.atomicStore(r, d)
	case d.Class == railshared.AtomicRMW:
		return f.atomicRMW(d)
	case d.Class == railshared.AtomicCmpxchg:
		return f.atomicCmpxchg(d)
	default:
		return fmt.Errorf("arm64: unsupported 0xFE opcode %d", d.Sub)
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

func (f *fn) atomicCmpxchg(d railshared.Atomic) error {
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
		f.usedARM64Features |= railshared.ARM64LSE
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

func (f *fn) atomicAddr(memoryIndex uint32, off uint64, size int) Reg {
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

func (f *fn) atomicLoad(d railshared.Atomic) error {
	f.materializePendingLoads()
	f.invalidateStoreForward()
	addr := f.atomicAddr(d.MemoryIndex, d.Offset, int(d.Size))
	f.emitAtomicLoad(addr, d)
	f.release(addr)
	return nil
}

func (f *fn) emitAtomicLoad(addr Reg, d railshared.Atomic) {
	out := f.allocReg(maskOf(addr))
	f.a.Ldar(out, addr, int(d.Size))
	if d.ResultSize == 8 {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
}

func (f *fn) atomicStore(r *wasm.Reader, d railshared.Atomic) error {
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

func (f *fn) inspectAtomicStoreLoadAddress(source *wasm.Reader, store railshared.Atomic) (load railshared.Atomic, pc, end int, ok bool) {
	if !f.opt(optAtomicStaticBounds) || len(f.customInstructions) != 0 {
		return railshared.Atomic{}, 0, 0, false
	}
	r := *source
	budget := 32
	if !f.matchRepeatedAddress(&r, f.s.back(), f.memoryAddr64(store.MemoryIndex), &budget) {
		return railshared.Atomic{}, 0, 0, false
	}
	pc = r.Offset()
	op, err := r.Byte()
	if err != nil || op != 0xfe {
		return railshared.Atomic{}, 0, 0, false
	}
	load, err = railshared.DecodeAtomicForModule(&r, f.m)
	ok = err == nil && load.Class == railshared.AtomicLoad && load.MemoryIndex == store.MemoryIndex &&
		load.Offset == store.Offset && load.Size == store.Size
	return load, pc, r.Offset(), ok
}

// The store checks this same access width and alignment. Linear memory cannot
// shrink, and the intervening expression is pure. Keep both atomic operations,
// including the acquire load that can observe a concurrent store.
func (f *fn) emitAtomicStoreLoadAddress(r *wasm.Reader, addr Reg, load railshared.Atomic, pc, end int) error {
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

func (f *fn) atomicRMW(d railshared.Atomic) error {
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
		case railshared.AtomicAdd:
			if wide {
				f.a.Add64(next, old, vreg)
			} else {
				f.a.Add32(next, old, vreg)
			}
		case railshared.AtomicSub:
			if wide {
				f.a.Sub64(next, old, vreg)
			} else {
				f.a.Sub32(next, old, vreg)
			}
		case railshared.AtomicAnd:
			if wide {
				f.a.And64(next, old, vreg)
			} else {
				f.a.And32(next, old, vreg)
			}
		case railshared.AtomicOr:
			if wide {
				f.a.Orr64(next, old, vreg)
			} else {
				f.a.Orr32(next, old, vreg)
			}
		case railshared.AtomicXor:
			if wide {
				f.a.Eor64(next, old, vreg)
			} else {
				f.a.Eor32(next, old, vreg)
			}
		case railshared.AtomicXchg:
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
