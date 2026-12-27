// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

var directByteBoundsAlignEnabled = true

var directByteBoundsEnabled = true

var wideZeroStoreEnabled = true

// memAccessSize returns the byte width of a plain scalar memory instruction.
func memAccessSize(op byte) int {
	switch op {
	case 0x2c, 0x2d, 0x30, 0x31, 0x3a, 0x3c:
		return 1
	case 0x2e, 0x2f, 0x32, 0x33, 0x3b, 0x3d:
		return 2
	case 0x28, 0x2a, 0x34, 0x35, 0x36, 0x38, 0x3e:
		return 4
	case 0x29, 0x2b, 0x37, 0x39:
		return 8
	default:
		return 0
	}
}

// Linear-memory access: scalar loads/stores with a linear bounds check, plus
// memory.size/grow. Ported from WARP's memory lowering, adapted to wago's runtime
// memory ABI (the same one src/core/encoder/arm64 targets): the linear-memory base is
// pinned in linMemReg for the whole function, and a small "basedata" header sits at
// negative offsets from that base.

// Trap codes — must match jit.TrapCode / the values the engine reads (identical
// to the amd64 twin's table).
const (
	trapUnreachable        = 1
	trapMemOOB             = 3
	trapIndirectOOB        = 5
	trapIndirectSig        = 6
	trapDivZero            = 9
	trapDivOverflow        = 10
	trapTruncOverflow      = 11
	trapInterrupted        = 12
	trapStackFence         = 13
	trapTailUnsupported    = 15
	trapNullReference      = 16
	trapUnhandledException = 17
	trapCastFailure        = 18
	trapTableOOB           = 19
	trapAtomicUnaligned    = 20
)

// Basedata fields at negative offsets from the linMem base (runtime/basedata.go).
const (
	bdCurPages  = 4                                // u32: current size in 64 KiB pages
	bdCurBytes  = abi.ActualLinMemByteSize64Offset // u64: bounds-check limit
	bdMaxPages  = 12                               // u32: declared/runtime grow ceiling
	wasmPageLog = 16                               // log2(65536)
)

// offTrapHandlerPtr/offTrapStackReentry are the linMem-relative slots (bytes
// below the linMem base) where the trampoline stashes the continuation PC and
// entry SP for handler-jump trap unwinding. The continuation uses the otherwise
// unused runtimePtr slot; offset 16 would overlap bdMaxPages at [linMem-12].
const (
	offTrapHandlerPtr   = 32
	offTrapStackReentry = 24
)

// smallBulkMax is the dynamic memory.copy/fill length below which the inline
// 8-byte chunk loops beat the NEON loop startup latency. At the boundary the
// NEON path wins, so its dispatch uses n >= smallBulkMax.
const smallBulkMax = 32

// offTrapCellPtr is the basedata slot holding the address of the trap cell
// (runtime installTrapCell / abi.TrapCellPtrOffset). The trap pointer is NOT
// part of any call ABI: only the cold trap path reads it, so calls and returns
// carry no trap protocol (WARP's model — its passive mode has no trap cell).
const offTrapCellPtr = abi.TrapCellPtrOffset

// offPassiveDataPtr points at the per-instance passive data descriptor array.
// Descriptors are runtime.PassiveDataDescBytes bytes: {ptr u64, len u32, pad u32}.
const offPassiveDataPtr = abi.PassiveDataPtrOffset

// A loop poll contains the trap cell load, a CBNZ, and either a pointer
// load or padding. Scalar loop rewrites leave these instructions in place.
const loopInterruptCheckBytes = 12

func (f *fn) finishTrapStubs(savedGPWrites regallocWriteMask, before int) {
	if regallocCheckEnabled {
		f.checkRestoreWrites(savedGPWrites)
	}
	f.stats.addGCTrapStubBytes(f.a.Len() - before)
}

func (f *fn) emitSharedTrapStubs() {
	for code := uint32(1); code <= trapAtomicUnaligned; code++ {
		sites := f.scratchState().trapSites[code]
		if len(sites) == 0 {
			continue
		}
		f.stats.addTrapStub()
		for start := 0; start < len(sites); {
			end := start + 1
			for end < len(sites) && sites[end].function == sites[start].function {
				end++
			}
			group := sites[start:end]
			first := group[0]
			pos := f.a.Len()
			pc := uint64(^uint32(0))
			if len(group) == 1 {
				pc = uint64(first.pc)
			}
			f.a.MovImm64(X17, pc)
			// X9-X11 can hold value-pinned globals that the trap body publishes.
			// X12/X13 may hold leaf locals, but those die on this terminal path.
			f.a.MovImm64(X12, uint64(first.function+1))
			f.a.MovImm64(X13, uint64(code))
			for _, site := range group {
				if site.branch&1 != 0 {
					f.patchBranch26(int(site.branch&^1), pos)
				} else {
					f.patchBranch19(int(site.branch), pos)
				}
			}
			group[0].branch = compactTrapBranch(f.a.Branch())
			f.stats.addTrapGroup()
			start = end
		}
	}

	f.trapBodyOff = f.a.Len()
	f.emitTrapFromRegisters()
	f.trapBodyEnd = f.a.Len()
	for code := uint32(1); code <= trapAtomicUnaligned; code++ {
		sites := f.scratchState().trapSites[code]
		for start := 0; start < len(sites); {
			end := start + 1
			for end < len(sites) && sites[end].function == sites[start].function {
				end++
			}
			if !f.a.PatchBranch26(int(sites[start].branch), f.trapBodyOff) {
				panic("arm64: bounded trap body branch exceeded imm26")
			}
			start = end
		}
	}
}

func (f *fn) emitTrapFromRegisters() {
	f.storeGlobalPins(X16, true)
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr))
	f.st32(X9, 16, X12)
	f.st32(X9, 20, X17)
	f.st32(X9, 0, X13)
	f.emitTrapUnwind()
}

// memAddr64 checks full-width memory64 address and offset arithmetic. The
// staged memory64 allocation remains bounded to 65,535 pages, but neither u64
// addition may wrap into that range.
func (f *fn) memAddr64(off uint64, size int) (ea Reg, eaOwned bool, borrow int, disp int32) {
	minimumAccess := f.minimumMemoryAccess(0, off, size)
	f.materializePendingTraps()
	addressScope := f.shiftedALUAddress
	f.shiftedALUAddress = true
	e := f.popValue()
	f.shiftedALUAddress = addressScope
	ea, eaOwned = f.materialize(e), true
	borrow, disp = -1, 0
	if off != 0 {
		t := f.allocReg(maskOf(ea))
		f.a.MovImm64(t, off)
		if minimumAccess {
			f.a.Add64(ea, ea, t)
		} else {
			f.a.Adds64(ea, ea, t)
			f.trapIf(condAE, trapMemOOB)
		} // carry set
		f.release(t)
	}
	if minimumAccess {
		f.stats.peep("memory-min-bounds")
		return ea, eaOwned, borrow, disp
	}
	f.pinned = f.pinned.add(ea)
	end := f.allocReg(maskOf(ea))
	f.a.MovImm64(end, uint64(size))
	f.a.Adds64(end, ea, end)
	f.trapIf(condAE, trapMemOOB)
	if f.memSizeReg != regNone {
		f.cmpRR(end, f.memSizeReg, true)
	} else {
		mb := f.allocReg(maskOf(end))
		f.ld64(mb, linMemReg, -bdCurBytes)
		f.cmpRR(end, mb, true)
		f.release(mb)
	}
	f.trapIf(condA, trapMemOOB)
	f.release(end)
	f.pinned = f.pinned.remove(ea)
	return ea, eaOwned, borrow, disp
}

func (f *fn) memAddrAt(memoryIndex uint32, off uint64, size int) (base, ea Reg, releaseBase, eaOwned bool, borrow int, disp int32) {
	if !f.usesIndexedMemory(memoryIndex) {
		ea, eaOwned, borrow, disp = f.memAddr(off, size, true, 0, f.guardMode)
		return linMemReg, ea, false, eaOwned, borrow, disp
	}
	base, ea, disp = f.indexedMemAddr(memoryIndex, off, size, true)
	return base, ea, base != f.cachedSharedMemoryBase(), true, -1, disp
}

// Indexed memory zero can borrow its permanently reserved shared backing
// register. Other bases are allocator-owned. Releasing a reserved base is a
// no-op because it never has a stack owner.
func (f *fn) indexedMemAddr(memoryIndex uint32, off uint64, size int, borrowSharedBase bool) (base, ea Reg, disp int32) {
	minimumAccess := f.minimumMemoryAccess(memoryIndex, off, size)
	address64 := f.memoryAddr64(memoryIndex)
	f.materializePendingTraps()
	addressScope := f.shiftedALUAddress
	f.shiftedALUAddress = true
	e := f.popValue()
	f.shiftedALUAddress = addressScope
	loadDefinedLocal := f.loadDefinedAddressLocal(e)
	ea = f.materialize(e)
	if !address64 && (!e.st.valueFacts().has(factUpper32Zero) || loadDefinedLocal) {
		f.a.MovReg32(ea, ea)
		if loadDefinedLocal && e.st.valueFacts().has(factUpper32Zero) {
			f.stats.peep("memory-address-load-rename")
		}
	} else if !address64 {
		f.stats.peep("memory-address-zext-elim")
		f.phasePadWords++
	}
	disp = 0
	// A memory32 operand and offset cannot overflow a 64-bit effective
	// address. Preserve the carry checks for memory64 and wide offsets.
	checkCarry := address64 || off > uint64(^uint32(0))
	if off != 0 && !checkCarry && off <= 0xfff {
		f.a.AddImm64(ea, ea, uint32(off))
	} else if off != 0 {
		t := f.allocReg(maskOf(ea))
		f.a.MovImm64(t, off)
		if minimumAccess || !checkCarry {
			f.a.Add64(ea, ea, t)
		} else {
			f.a.Adds64(ea, ea, t)
			f.trapIf(condAE, trapMemOOB)
		}
		f.release(t)
	}
	base = regNone
	if memoryIndex == 0 {
		base = f.cachedSharedMemoryBase()
	}
	if base != regNone && !borrowSharedBase {
		cached := base
		base = f.allocReg(maskOf(ea))
		f.a.MovReg64(base, cached)
	}
	guardedShared := f.guardMode && memoryIndex == 0 && f.threadedMemory0 &&
		!address64 && !checkCarry && f.cachedSharedMemoryBase() == X27 &&
		f.memoryPageSizeLog2(0) == wasmPageLog
	if minimumAccess || guardedShared {
		if base == regNone {
			base = f.allocReg(maskOf(ea))
			f.ld64(base, linMemReg, -int32(offMemoryDirPtr))
			entry := f.memoryDirectoryEntry(base, memoryIndex)
			f.ld64(base, base, entry+abi.MemoryDirBaseOffset)
		}
		if minimumAccess {
			f.stats.peep("memory-min-bounds")
		}
		return base, ea, disp
	}
	f.pinned = f.pinned.add(ea)
	mb := regNone
	if base != regNone {
		mb = f.allocReg(maskOf(ea, base))
		f.loadSharedMemoryBytes(mb, base)
	} else {
		base = f.allocReg(maskOf(ea))
		f.ld64(base, linMemReg, -int32(offMemoryDirPtr))
		entry := f.memoryDirectoryEntry(base, memoryIndex)
		f.ld64(base, base, entry+abi.MemoryDirBaseOffset)
		mb = f.allocReg(maskOf(ea, base))
		if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
			f.loadSharedMemoryBytes(mb, base)
		} else {
			f.ld64(mb, base, -int32(bdCurBytes))
		}
	}
	// Use scratch X17 for the end-offset bounds check so indexedMemAddr holds
	// at most 3 allocatable GP registers (ea, base, mb) — fitting within
	// minTransientGP=4 even when memStore has already pinned the stored value.
	end := X17
	if checkCarry {
		f.a.MovImm64(end, uint64(size))
		f.a.Adds64(end, ea, end)
		f.trapIf(condAE, trapMemOOB)
	} else {
		f.a.AddImm64(end, ea, uint32(size))
	}
	f.cmpRR(end, mb, true)
	f.trapIf(condA, trapMemOOB)
	f.release(mb)
	f.pinned = f.pinned.remove(ea)
	return base, ea, disp
}

type boundsCert struct {
	kind   uint8
	idx    uint32
	extent int32
}

func boundsSource(s storage) (kind uint8, idx uint32) {
	switch s.kind {
	case stLocalReg, stLocalRef:
		return 1, s.aux
	case stGlobReg:
		return 2, s.aux
	default:
		return 0, 0
	}
}

const maxStraightLineRangeOps = 4096

// straightLineLoadExtent finds later scalar loads from the same stable source
// across only non-trapping local integer work. Any effect, control edge, store,
// or potential trap ends the scan, preserving observable trap order.
func (f *fn) straightLineLoadExtent(r *wasm.Reader, kind uint8, idx uint32, extent int32) int32 {
	scan := *r
	start := scan.Offset()
	extended := false
	crossedSelect := false
	prevBias := uint32(0)
	prevKind, prevIdx := uint8(0), uint32(0)
	for n := 0; n < maxStraightLineRangeOps && scan.HasNext(); n++ {
		if extended && (n >= 128 || scan.Offset()-start >= 512) {
			return extent
		}
		op, err := scan.Byte()
		if err != nil {
			break
		}
		nextKind, nextIdx := uint8(0), uint32(0)
		nextBias := uint32(0)
		switch {
		case op == 0x20:
			x, err := scan.U32()
			if err != nil {
				return extent
			}
			lx := x + uint32(f.localBase)
			nextKind, nextIdx = 1, lx
			if floatLoadSpanEnabled && !crossedSelect && kind == 1 && lx == idx {
				if d, ok := f.peekPositiveLoadOffset(&scan); ok {
					nextBias = d
					extended = true
					n += 2
				}
			}
		case op == 0x23:
			x, err := scan.U32()
			if err != nil {
				return extent
			}
			nextKind, nextIdx = 2, x
			if floatLoadSpanEnabled && !crossedSelect && kind == 2 && x == idx {
				if d, ok := f.peekPositiveLoadOffset(&scan); ok {
					nextBias = d
					extended = true
					n += 2
				}
			}
		case op == 0x21 || op == 0x22:
			x, err := scan.U32()
			if err != nil || kind == 1 && x+uint32(f.localBase) == idx {
				return extent
			}
		case op >= 0x28 && op <= 0x35:
			size := memAccessSize(op)
			align, err := scan.U32()
			if err != nil {
				return extent
			}
			memoryIndex := uint32(0)
			if align >= 64 && align < 128 {
				memoryIndex, err = scan.U32()
				if err != nil {
					return extent
				}
			}
			off, err := scan.U32()
			if err != nil || memoryIndex != 0 {
				return extent
			}
			if prevKind == kind && prevIdx == idx {
				candidate := int64(prevBias) + int64(off) + int64(size)
				if candidate > 0x7fffffff {
					return extent
				}
				if int32(candidate) > extent {
					extent = int32(candidate)
				}
			}
		case op == 0x1b:
			// Select lowering may branch and discard the source certificate. Keep
			// legacy immediate-only scans, but do not widen a new span across it.
			if extended {
				return extent
			}
			crossedSelect = true
		case floatLoadSpanEnabled && f.localBase == 0 && (op == 0x43 || op == 0x44 || op >= 0x8b && op <= 0xa6 || op >= 0xb2 && op <= 0xbf):
			if crossedSelect {
				return extent
			}
			extended = true
			if err := skipImmediates(&scan, op); err != nil {
				return extent
			}
		case op == 0x01 || op == 0x1a,
			op == 0x41 || op == 0x42,
			op >= 0x45 && op <= 0x6c,
			op >= 0x71 && op <= 0x7e,
			op >= 0x83 && op <= 0x8a,
			op == 0xa7 || op == 0xac || op == 0xad:
			if err := skipImmediates(&scan, op); err != nil {
				return extent
			}
		default:
			return extent
		}
		prevKind, prevIdx, prevBias = nextKind, nextIdx, nextBias
	}
	return extent
}

// boundsHoistable reports whether a check on address source (kind,idx) is
// hoistable out of its innermost enclosing loop: a LOCAL base that is
// loop-invariant (not set anywhere in that loop, per the loop-header scan).
// Globals are excluded — a callee can change a global but never a caller local.
func (f *fn) boundsHoistable(kind uint8, idx uint32) bool {
	if kind != 1 { // locals only
		return false
	}
	for i := len(f.ctrl) - 1; i >= 0; i-- {
		if f.ctrl[i].kind == cfLoop {
			cold := f.ctrlMerge(&f.ctrl[i])
			return cold != nil && cold.hasLoopSet() && !loopSetsLocal(f.frameLoopSetLocals(&f.ctrl[i]), idx)
		}
	}
	return false // not inside a loop
}

// trapUnlessLE emits `cmp t, mb; b.hi trap-stub` — trap when t > mb.
func (f *fn) trapUnlessLE(t, mb Reg) {
	f.cmpRR(t, mb, true)
	f.trapIf(condA, trapMemOOB)
}

// memoryInit lowers memory.init. The three i32 operands (dst, src, n) are read
// from canonical slots into the scratch registers X9/X10/X11. The source is
// immutable passive data, so a forward byte-copy loop is sufficient.
func (f *fn) memoryInit(r *wasm.Reader) error {
	dataIdx, err := r.U32()
	if err != nil {
		return err
	}
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if memoryIndex == 0 && f.threadedMemory0 {
		if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
			if n := uint32(top.st.cval); n <= 64 {
				f.memoryInitConst(dataIdx, int(n))
				return nil
			}
		}
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))    // dst offset
	f.ld64(X10, SP, f.spillOff(valueArg.st.slotIndex())) // src offset in passive segment
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex())) // n
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovReg32(X9, X9)
	}
	f.a.MovReg32(X10, X10)
	f.a.MovReg32(X11, X11)
	f.absoluteBulkAddr(memoryIndex, X9, X11)

	disp := int32(dataIdx) * 16
	f.ld64(X13, linMemReg, -int32(offPassiveDataPtr)) // descriptor array
	f.ld32(X14, X13, disp+8)                          // current segment length (zero after data.drop)
	f.leaScaled(X12, X10, X11, 0, 0, true)            // src + n
	f.trapUnlessLE(X12, X14)
	f.ld64(X13, X13, disp) // segment base pointer

	f.a.Add64(X10, X10, X13) // absolute src
	f.copyFwdLoop(X9, X10, X11)

	f.setDepth(d - 3)
	return nil
}

// memoryInitConst retains live values in their allocated registers instead of
// flushing the entire operand stack. Both checks precede all destination writes.
func (f *fn) memoryInitConst(dataIdx uint32, n int) {
	f.stats.peep("meminit-unroll")
	f.materializePendingLoads()
	f.erase(f.s.back())
	callerPins := f.pinned
	src := f.materialize(f.popValue())
	f.pinned = f.pinned.add(src)
	dst := f.materialize(f.popValue())
	f.pinned = f.pinned.add(dst)
	f.a.MovReg32(src, src)
	if !f.memoryAddr64(0) {
		f.a.MovReg32(dst, dst)
	}
	f.bulkBoundsCheck(dst, n, 0)
	desc := f.allocReg(maskOf(src, dst))
	f.pinned = f.pinned.add(desc)
	f.ld64(desc, linMemReg, -int32(offPassiveDataPtr))
	length := f.allocReg(maskOf(src, dst, desc))
	f.pinned = f.pinned.add(length)
	f.ld32(length, desc, int32(dataIdx)*16+8)
	end := f.allocReg(maskOf(src, dst, desc, length))
	f.leaDisp(end, src, int32(n), true)
	f.trapUnlessLE(end, length)
	f.release(end)
	f.pinned = f.pinned.remove(length)
	f.release(length)
	if n != 0 {
		base, owned := f.indexedMemoryBase(0, maskOf(src, dst, desc))
		f.a.Add64(dst, dst, base)
		if owned {
			f.release(base)
		}
		f.ld64(desc, desc, int32(dataIdx)*16)
		f.a.Add64(src, src, desc)
	}
	f.pinned = f.pinned.remove(desc)
	f.release(desc)
	off := 0
	if n >= 16 {
		vec := f.allocFReg(0)
		for ; off+16 <= n; off += 16 {
			f.a.LdrQ(vec, src, int32(off))
			f.a.StrQ(dst, int32(off), vec)
		}
		f.releaseF(vec)
	}
	if off < n {
		scratch := f.allocReg(maskOf(src, dst))
		for off < n {
			size := 8
			for size > n-off {
				size >>= 1
			}
			switch size {
			case 8:
				f.a.Load64(scratch, src, uint32(off))
				f.a.Store64(scratch, dst, uint32(off))
			case 4:
				f.a.Load32(scratch, src, uint32(off))
				f.a.Store32(scratch, dst, uint32(off))
			case 2:
				f.a.Ldrh(scratch, src, uint32(off))
				f.a.Strh(scratch, dst, uint32(off))
			case 1:
				f.a.Ldrb(scratch, src, uint32(off))
				f.a.Strb(scratch, dst, uint32(off))
			}
			off += size
		}
		f.release(scratch)
	}
	f.pinned = callerPins
	f.release(src)
	f.release(dst)
}

// dataDrop lowers data.drop by setting the passive segment descriptor length to
// zero. The immutable bytes remain live in the compiled module, but future
// memory.init checks see a zero-length source.
func (f *fn) dataDrop(r *wasm.Reader) error {
	dataIdx, err := r.U32()
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	disp := int32(dataIdx)*16 + 8
	f.ld64(X13, linMemReg, -int32(offPassiveDataPtr))
	f.st32(X13, disp, ZR)
	return nil
}

const privateZeroFillThreshold = 256 << 10

type privateZeroFillSite struct {
	entry, stores, done int
}

// A private anonymous mapping will fault back as zero after MADV_DONTNEED.
// Check the whole Wasm span first; only page-aligned interior bytes are passed
// to the kernel. A rejected syscall falls through to the original fill.
func (f *fn) emitPrivateZeroFill() int {
	const pageMask uint64 = 4095
	const sysMadvise, madvDontNeed = 233, 4 // Linux AArch64 ABI
	f.a.CmpImm64LSL12(X11, privateZeroFillThreshold)
	short := f.a.Bcond(condB)
	f.ld64(X12, linMemReg, -int32(abi.PrivateZeroPageTokenOffset))
	f.a.MovImm64(X13, abi.PrivateZeroPageToken)
	f.a.CmpReg64(X12, X13)
	foreign := f.a.Bcond(condNE)

	// Preserve syscall arguments/register number. These four volatile
	// temporaries are already scratch at the preceding bulk bounds check.
	f.a.MovReg64(X12, X0)
	f.a.MovReg64(X13, X1)
	f.a.MovReg64(X16, X2)
	f.a.MovReg64(X17, X8)
	f.a.AddImm64(X0, X9, uint32(pageMask))
	f.a.AndImm64(X0, X0, ^pageMask)
	f.a.Add64(X1, X9, X11)
	f.a.AndImm64(X1, X1, ^pageMask)
	f.a.Sub64(X1, X1, X0)
	f.a.MovImm64(X2, madvDontNeed)
	f.a.MovImm64(X8, sysMadvise)
	f.a.SupervisorCall()
	f.a.CmpImm64(X0, 0)
	f.a.MovReg64(X0, X12)
	f.a.MovReg64(X1, X13)
	f.a.MovReg64(X2, X16)
	f.a.MovReg64(X8, X17)
	rejected := f.a.Bcond(condNE)

	f.a.Add64(X13, X9, X11)
	f.a.Sub64(X12, ZR, X9)
	f.a.AndImm64(X12, X12, pageMask)
	f.emitPrivateZeroEdge(X9, X12)
	f.a.AndImm64(X9, X13, ^pageMask)
	f.a.AndImm64(X12, X13, pageMask)
	f.emitPrivateZeroEdge(X9, X12)
	done := f.a.Branch()
	f.patchBranch19(short, f.a.Len())
	f.patchBranch19(foreign, f.a.Len())
	f.patchBranch19(rejected, f.a.Len())
	return done
}

func (f *fn) emitPrivateZeroEdge(dst, count Reg) {
	words := f.a.Len()
	f.a.CmpImm64(count, 8)
	tail := f.a.Bcond(condB)
	f.a.Store64(ZR, dst, 0)
	f.a.AddImm64(dst, dst, 8)
	f.a.SubImm64(count, count, 8)
	f.patchBranch26(f.a.Branch(), words)
	f.patchBranch19(tail, f.a.Len())
	done := f.a.Cbz64(count)
	bytes := f.a.Len()
	f.a.Strb(ZR, dst, 0)
	f.a.AddImm64(dst, dst, 1)
	f.a.SubImm64(count, count, 1)
	f.patchBranch19(f.a.Cbnz64(count), bytes)
	f.patchBranch19(done, f.a.Len())
}

var sharedMemoryBaseEnabled = true

// The register is reserved module-wide and established at every wrapper entry.
// Growth cannot relocate the reservation; helper/cross-context continuations
// reestablish it from the restored instance's private directory.
func (f *fn) cachedSharedMemoryBase() Reg {
	if f.threadedMemory0 && f.memSizeReg == X27 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) {
		return f.memSizeReg
	}
	return regNone
}

func (f *fn) loadMemoryCache() {
	if f.cachedSharedMemoryBase() != regNone {
		f.ld64(f.memSizeReg, linMemReg, -int32(offMemoryDirPtr))
		f.ld64(f.memSizeReg, f.memSizeReg, abi.MemoryDirBaseOffset)
	} else {
		f.ld64(f.memSizeReg, linMemReg, -int32(bdCurBytes))
	}
}

// loadSharedMemoryBytes acquires the backing's authoritative size, rather
// than an instance directory snapshot that another grower can make stale.
func (f *fn) loadSharedMemoryBytes(dst, base Reg) {
	f.a.SubImm64(dst, base, uint32(bdCurBytes))
	f.a.Ldar(dst, dst, 8)
}

func (f *fn) memoryPageSizeLog2(memoryIndex uint32) uint8 {
	if mt, ok := f.memoryType(memoryIndex); ok {
		return mt.EffectivePageSizeLog2()
	}
	return wasmPageLog
}

func (f *fn) sharedMemorySize(memoryIndex uint32) {
	out := f.allocReg(0)
	if base := f.cachedSharedMemoryBase(); memoryIndex == 0 && base != regNone {
		f.loadSharedMemoryBytes(out, base)
	} else {
		f.ld64(out, linMemReg, -int32(offMemoryDirPtr))
		entry := f.memoryDirectoryEntry(out, memoryIndex)
		f.ld64(out, out, entry+abi.MemoryDirBaseOffset)
		f.loadSharedMemoryBytes(out, out)
	}
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.a.LsrImm(out, out, pageLog, false)
	}
	if f.memoryAddr64(memoryIndex) {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
}

func (f *fn) sharedMemoryGrow(memoryIndex uint32) error {
	f.materializePendingLoads()
	f.materializePendingTraps()
	f.invalidateBoundsCert()
	if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
		mt, ok := f.memoryType(memoryIndex)
		delta := uint64(top.st.cval)
		if !mt.Limits.Addr64 {
			delta = uint64(uint32(delta))
		}
		if delta == 0 {
			f.dropValue()
			f.sharedMemorySize(memoryIndex)
			return nil
		}
		// Current pages are at least Min and the effective maximum is at most
		// Max. Subtract validated limits before comparing to avoid overflow.
		// This new proof reads the selected entry with one scaled LDR64.
		if ok && mt.Limits.HasMax && mt.Limits.Min <= mt.Limits.Max && delta > mt.Limits.Max-mt.Limits.Min &&
			uint64(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset <= 0xfff*8 {
			typ := mtI32
			if mt.Limits.Addr64 {
				typ = mtI64
			}
			f.dropValue()
			// Failed shared growth still performs an atomic length read.
			f.sharedMemorySize(memoryIndex)
			f.dropValue()
			f.pushValue(storage{kind: stConst, typ: typ, cval: -1})
			return nil
		}
	}
	typ := wasm.I32
	if f.memoryAddr64(memoryIndex) {
		typ = wasm.I64
	}
	params := []wasm.ValType{typ}
	if memoryIndex != 0 {
		params = append(params, wasm.I32)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(memoryIndex)})
	}
	ft := &wasm.CompType{Kind: wasm.CompFunc, Params: params, Results: []wasm.ValType{typ}}
	return f.callHostSync(int(shared.AtomicWaitDispatchBit|shared.AtomicHelperMemoryGrow), ft)
}

// Zero growth only acquires the authoritative size. The caller has homed all
// live values; nonzero deltas keep the existing synchronized helper path.
func (f *fn) emitSharedMemoryGrowZeroFastPath(slot int, memoryIndex uint32) int {
	memory64 := f.memoryAddr64(memoryIndex)
	if memory64 {
		f.ld64(X9, SP, f.spillOff(slot))
	} else {
		f.ld32(X9, SP, f.spillOff(slot))
	}
	slow := f.zeroBranch(X9, memory64, false)
	if base := f.cachedSharedMemoryBase(); memoryIndex == 0 && base != regNone {
		f.loadSharedMemoryBytes(X9, base)
	} else {
		f.ld64(X10, linMemReg, -int32(offMemoryDirPtr))
		f.ld64(X10, X10, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		f.loadSharedMemoryBytes(X9, X10)
	}
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.a.LsrImm(X9, X9, pageLog, false)
	}
	f.ld64(X11, linMemReg, -int32(offCustomCtx))
	f.st64(X11, hcResults, X9)
	done := f.a.Branch()
	f.patchBranch19(slow, f.a.Len())
	return done
}

// bulkChunks returns the (offset, size) store/load plan for a small constant
// bulk-memory op: 8-byte blocks with an overlapping tail (memmove's small-size
// technique), so n bytes are covered by at most 8 chunks for n <= 64.
func bulkChunks(n int, buf *[8][2]int) [][2]int {
	chunks := buf[:0]
	switch {
	case n == 0:
		return chunks
	case n == 1 || n == 2 || n == 4 || n == 8:
		return append(chunks, [2]int{0, n})
	case n < 4:
		return append(chunks, [2]int{0, 2}, [2]int{n - 2, 2}) // n == 3
	case n < 8:
		return append(chunks, [2]int{0, 4}, [2]int{n - 4, 4})
	case n <= 16:
		return append(chunks, [2]int{0, 8}, [2]int{n - 8, 8})
	case n <= 24:
		return append(chunks, [2]int{0, 8}, [2]int{8, 8}, [2]int{n - 8, 8})
	case n <= 32:
		return append(chunks, [2]int{0, 8}, [2]int{8, 8}, [2]int{16, 8}, [2]int{n - 8, 8})
	default:
		for off := 0; off+8 < n; off += 8 {
			chunks = append(chunks, [2]int{off, 8})
		}
		return append(chunks, [2]int{n - 8, 8})
	}
}

func (f *fn) bulkDynamicBoundsCheck(base, n Reg, memoryIndex uint32) {
	f.a.Adds64(X12, base, n)
	f.trapIf(condAE, trapMemOOB)
	if f.memSizeReg != regNone && memoryIndex == 0 {
		f.cmpRR(X12, f.memSizeReg, true)
	} else {
		f.ld64(X13, linMemReg, -int32(bdCurBytes))
		f.cmpRR(X12, X13, true)
	}
	f.trapIf(condA, trapMemOOB)
}

func (f *fn) bulkBoundsCheck(base Reg, n int, memoryIndex uint32) {
	alreadyPinned := f.pinned.has(base)
	f.pinned = f.pinned.add(base)
	t := f.allocReg(0)
	if f.memoryAddr64(memoryIndex) {
		f.a.MovReg64(t, base)
		f.a.MovImm64(X16, uint64(n))
		f.a.Adds64(t, t, X16)
		f.trapIf(a64.CondCS, trapMemOOB)
	} else {
		f.leaDisp(t, base, int32(n), true)
	}
	if !f.usesIndexedMemory(memoryIndex) && f.memSizeReg != regNone {
		f.cmpRR(t, f.memSizeReg, true)
	} else if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		mb := f.allocReg(maskOf(t))
		f.loadSharedMemoryBytes(mb, f.cachedSharedMemoryBase())
		f.cmpRR(t, mb, true)
		f.release(mb)
	} else {
		mb := f.allocReg(maskOf(t))
		if !f.usesIndexedMemory(memoryIndex) {
			f.ld64(mb, linMemReg, -int32(bdCurBytes))
		} else {
			f.ld64(mb, linMemReg, -int32(offMemoryDirPtr))
			if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
				entry := f.memoryDirectoryEntry(mb, memoryIndex)
				f.ld64(mb, mb, entry+abi.MemoryDirBaseOffset)
				f.loadSharedMemoryBytes(mb, mb)
			} else {
				entry := f.memoryDirectoryEntry(mb, memoryIndex)
				f.ld64(mb, mb, entry+abi.MemoryDirBaseOffset)
				f.ld64(mb, mb, -int32(bdCurBytes))
			}
		}
		f.cmpRR(t, mb, true)
		f.release(mb)
	}
	f.trapIf(condA, trapMemOOB)
	f.release(t)
	if !alreadyPinned {
		f.pinned = f.pinned.remove(base)
	}
}

func (f *fn) indexedMemoryBase(memoryIndex uint32, avoid regMask) (Reg, bool) {
	if !f.usesIndexedMemory(memoryIndex) {
		return linMemReg, false
	}
	if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		return f.cachedSharedMemoryBase(), false
	}
	dir := f.allocReg(avoid)
	f.ld64(dir, linMemReg, -int32(offMemoryDirPtr))
	base := f.allocReg(avoid.add(dir))
	entry := f.memoryDirectoryEntry(dir, memoryIndex)
	f.ld64(base, dir, entry+abi.MemoryDirBaseOffset)
	f.release(dir)
	return base, true
}

// memoryFillConst lowers memory.fill with a small constant length as unrolled
// stores of a byte-replicated pattern — no flush, no fill-loop startup.
func (f *fn) memoryFillConst(n int, memoryIndex uint32) {
	if n >= 16 && buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkFillVector) {
		f.memoryFillVector(n, memoryIndex)
		return
	}
	f.stats.peep("memfill-unroll")
	f.materializePendingLoads() // pending loads must read pre-fill memory
	f.erase(f.s.back())         // n (const)
	valElem := f.popValue()
	pat := regNone
	if n > 0 {
		if valElem.st.kind == stConst {
			b := uint64(valElem.st.cval) & 0xFF
			pat = f.allocReg(0)
			f.a.MovImm64(pat, b*0x0101010101010101)
		} else {
			v := f.materialize(valElem) // owned: the low-byte mask below mutates it
			f.a.AndImm32(v, v, 0xFF)    // v &= 0xFF (only the low byte matters)
			pat = f.allocReg(maskOf(v))
			f.a.MovImm64(pat, 0x0101010101010101)
			f.a.Mul64(pat, pat, v) // replicate the byte across all 8 lanes
			f.release(v)
		}
		f.pinned = f.pinned.add(pat)
	}
	minimumAccess := f.minimumMemoryAccess(memoryIndex, 0, n)
	dst, dstOwned := f.materializeRead(f.popValue())
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovReg32(dst, dst)
	}
	if minimumAccess {
		f.stats.peep("memory-min-bounds")
	} else {
		f.bulkBoundsCheck(dst, n, memoryIndex)
	}
	avoid := maskOf(dst)
	if pat != regNone {
		avoid = avoid.add(pat)
	}
	base, baseOwned := f.indexedMemoryBase(memoryIndex, avoid)
	var chunkBuf [8][2]int
	for _, c := range bulkChunks(n, &chunkBuf) {
		f.a.StoreIdx(base, dst, pat, int32(c[0]), c[1])
	}
	if baseOwned {
		f.release(base)
	}
	if pat != regNone {
		f.pinned = f.pinned.remove(pat)
		f.release(pat)
	}
	if dstOwned {
		f.release(dst)
	}
}

// memoryCopyConst lowers memory.copy with a small constant length as
// load-all-then-store-all chunks — inherently overlap-safe (memmove semantics).
func (f *fn) memoryCopyConst(n int, dstMemory, srcMemory uint32) {
	f.materializePendingLoads()
	f.erase(f.s.back()) // n (const)
	srcMinimum := f.minimumMemoryAccess(srcMemory, 0, n)
	src, srcOwned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(src)
	dstMinimum := f.minimumMemoryAccess(dstMemory, 0, n)
	dst, dstOwned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(dst)
	if !f.memoryAddr64(dstMemory) {
		f.a.MovReg32(dst, dst)
	}
	if !f.memoryAddr64(srcMemory) {
		f.a.MovReg32(src, src)
	}
	// The immutable declarations can prove either complete range independently.
	// Zero-length and unbounded addresses retain their required checks.
	if dstMinimum {
		f.stats.peep("memory-min-bounds")
	} else {
		f.bulkBoundsCheck(dst, n, dstMemory)
	}
	if srcMinimum {
		f.stats.peep("memory-min-bounds")
	} else {
		f.bulkBoundsCheck(src, n, srcMemory)
	}
	avoid := maskOf(src, dst)
	srcBase, srcBaseOwned := f.indexedMemoryBase(srcMemory, avoid)
	avoid = avoid.add(srcBase)
	dstBase, dstBaseOwned := srcBase, false
	if dstMemory != srcMemory {
		dstBase, dstBaseOwned = f.indexedMemoryBase(dstMemory, avoid)
	}
	avoid = avoid.add(dstBase)
	if !f.emitBulkCopyVector(n, srcBase, src, dstBase, dst) {
		var chunkBuf [8][2]int
		chunks := bulkChunks(n, &chunkBuf)
		var regBuf [8]Reg
		regs := regBuf[:len(chunks)]
		for i, c := range chunks {
			r := f.allocReg(avoid)
			f.a.LoadIdx(r, srcBase, src, int32(c[0]), c[1], false, c[1] == 8)
			regs[i] = r
			avoid = avoid.add(r)
		}
		for i, c := range chunks {
			f.a.StoreIdx(dstBase, dst, regs[i], int32(c[0]), c[1])
			f.release(regs[i])
		}
	}
	if dstBaseOwned {
		f.release(dstBase)
	}
	if srcBaseOwned {
		f.release(srcBase)
	}
	f.pinned = f.pinned.remove(src)
	f.pinned = f.pinned.remove(dst)
	if srcOwned {
		f.release(src)
	}
	if dstOwned {
		f.release(dst)
	}
}
