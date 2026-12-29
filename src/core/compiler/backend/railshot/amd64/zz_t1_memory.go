// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"errors"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"math/bits"
)

// Exact, non-overlapping tails avoid making a later narrow store overlap an
// earlier copy store. Every source chunk is loaded before any destination store.
func (f *zT1Body) emitBulkCopyChunks(n int, base, src, dst Reg, srcDisp, dstDisp int32) bool {
	if !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkCopyVector)) || n < 16 || n > 64 {
		return false
	}
	type chunk struct {
		off, size int
		reg       Reg
	}
	var chunks [7]chunk
	count := 0
	for off := 0; off+16 <= n; off += 16 {
		chunks[count] = chunk{off: off, size: 16}
		count++
	}
	off := n / 16 * 16
	gpN := 0
	for _, size := range [...]int{8, 4, 2, 1} {
		if n-off >= size {
			chunks[count] = chunk{off: off, size: size}
			count++
			gpN++
			off += size
		}
	}
	gpBlock := maskOf(base, src, dst).union(f.pinned).union(f.pinnedLocalMask).union(f.reserved)
	fpBlock := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	freeGP, freeFP := 0, 0
	for _, r := range gpAlloc {
		if !gpBlock.has(r) && f.regUser[r] == nil {
			freeGP++
		}
	}
	for r := Reg(0); r < 16; r++ {
		if !fpBlock.has(r) && f.fregUser[r] == nil {
			freeFP++
		}
	}
	if freeGP < gpN || freeFP < n/16 {
		return false
	}
	gpAvoid, fpAvoid := maskOf(base, src, dst), regMask(0)
	for i := 0; i < count; i++ {
		c := &chunks[i]
		if c.size == 16 {
			c.reg = f.allocFReg(fpAvoid)
			fpAvoid = fpAvoid.add(c.reg)
			f.mov128LoadIdx(c.reg, base, src, srcDisp+int32(c.off))
		} else {
			c.reg = f.allocReg(gpAvoid)
			gpAvoid = gpAvoid.add(c.reg)
			f.a.LoadIdx(c.reg, base, src, srcDisp+int32(c.off), c.size, false, c.size == 8)
		}
	}
	for _, c := range chunks[:count] {
		if c.size == 16 {
			f.mov128StoreIdx(base, dst, c.reg, dstDisp+int32(c.off))
			f.releaseF(c.reg)
		} else {
			f.a.StoreIdx(base, dst, c.reg, dstDisp+int32(c.off), c.size)
			f.release(c.reg)
		}
	}
	f.stats.peep("memcopy-exact-chunks")
	return true
}

// Fold pure memory32 address constants into displacements only when both spans
// fit the declared minimum. The normal checked lowering handles every other
// case, including large unsigned displacements and register pressure.
func (f *zT1Body) emitFixedBulkCopy(n int, dstMemory, srcMemory uint32) bool {
	if !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkCopyVector)) || !f.opt(optMemoryMinimumBounds) || n < 16 || n > 64 || dstMemory != 0 || srcMemory != 0 || f.memoryAddr64(0) {
		return false
	}
	count := f.s.back()
	if count == nil || !count.isValue() {
		return false
	}
	src := f.s.prev(count)
	dst := f.s.prev(src)
	if !src.isValue() || !dst.isValue() || src.st.kind != stConst || dst.st.kind != stConst {
		return false
	}
	source, destination := uint64(uint32(src.st.cval)), uint64(uint32(dst.st.cval))
	if source+uint64(n) > 0x7fffffff || destination+uint64(n) > 0x7fffffff {
		return false
	}
	mt, ok := f.memoryType(0)
	if !ok || !shared.ProvenMinimumAccess(mt, source, 0, n) || !shared.ProvenMinimumAccess(mt, destination, 0, n) {
		return false
	}
	base, owned := f.bulkMemory0Base(0)
	handled := f.emitBulkCopyChunks(n, base, RSP, RSP, int32(source), int32(destination))
	if owned {
		f.release(base)
	}
	if !handled {
		return false
	}
	f.erase(f.s.back())
	f.erase(f.s.back())
	f.erase(f.s.back())
	f.stats.peep("memory-min-bounds")
	f.stats.peep("memory-min-bounds")
	f.stats.peep("memcopy-fixed-address")
	return true
}

var bulkFillCopyForwardEnabled = true

type bulkValueKey struct {
	value uint32
	local bool
}

func bulkOperandKey(e *elem) (bulkValueKey, bool) {
	if e == nil || !e.isValue() || e.st.typ != mtI32 {
		return bulkValueKey{}, false
	}
	switch e.st.kind {
	case stConst:
		return bulkValueKey{value: uint32(e.st.cval)}, true
	case stLocalReg, stLocalRef:
		return bulkValueKey{value: e.st.aux, local: true}, true
	}
	return bulkValueKey{}, false
}

// Only the next three pure leaf operands and memory.copy are admitted. Thus no
// intervening call, write, local assignment or control edge can invalidate the
// filled-source proof. A shared source could be changed by another thread.
func (f *zT1Body) recordFilledCopy(r *wasm.Reader, memory uint32) {
	f.filledCopyEnd = 0
	if !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkFillCopyForward)) || len(f.customInstructions) != 0 ||
		f.memoryAddr64(memory) || f.memoryShared(memory) {
		return
	}
	count := f.s.back()
	value := f.s.prev(f.s.baseOfValentBlock(count))
	dst := f.s.prev(f.s.baseOfValentBlock(value))
	countKey, countOK := bulkOperandKey(count)
	dstKey, dstOK := bulkOperandKey(dst)
	if !countOK || !dstOK || value == nil || !value.isValue() || value.st.kind != stConst {
		return
	}
	scan := *r
	read := func() (bulkValueKey, bool) {
		op, err := scan.Byte()
		if err != nil {
			return bulkValueKey{}, false
		}
		switch op {
		case 0x20:
			x, err := scan.U32()
			return bulkValueKey{value: uint32(int(x) + f.localBase), local: true}, err == nil
		case 0x41:
			x, err := scan.I32()
			return bulkValueKey{value: uint32(x)}, err == nil
		}
		return bulkValueKey{}, false
	}
	if _, ok := read(); !ok {
		return
	}
	if source, ok := read(); !ok || source != dstKey {
		return
	}
	if length, ok := read(); !ok || length != countKey {
		return
	}
	op, err := scan.Byte()
	if err != nil || op != 0xfc {
		return
	}
	sub, err := scan.U32()
	if err != nil || sub != 10 {
		return
	}
	destination, err := scan.U32()
	if err != nil || f.memoryAddr64(destination) || f.memoryShared(destination) {
		return
	}
	source, err := scan.U32()
	if err != nil || source != memory {
		return
	}
	f.filledCopyEnd = f.tracePCBase + uint32(scan.Offset())
	f.filledCopyByte = byte(value.st.cval)
}

var bulkMemoryLoopsEnabled = true
var bulkCopyVectorEnabled = true

// RDI/RCX are the checked destination/count; RAX holds the replicated low byte.
// CPUs without AVX2 retain the byte string-store path.
func (f *zT1Body) emitBulkFill(vec Reg) {
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) && f.cpuHas(shared.AMD64AVX2) {
		f.emitVectorBulkFill(vec)
		return
	}
	f.a.RepStosb()
}

// The checked original range is at least 256 bytes. An aligned middle and a
// fixed-size store group ending exactly at the checked end cover every byte,
// including a non-vector-sized remainder, without starting a short REP tail.
func (f *zT1Body) emitVectorBulkFill(vec Reg) {
	wide := f.cpuHas(shared.AMD64AVX512)
	minimum := int32(256)
	if wide {
		minimum = 512
	}
	f.a.AluRI(cmpDigit, RCX, minimum, true)
	small := f.a.JccPlaceholder(condB)
	width, group := int32(32), int32(128)
	f.a.MovGprToXmm(vec, RAX, true)
	if wide {
		f.a.ZSIMDRR(2, 1, 0x59, true, vec, vec)
		width, group = 64, 512
	} else {
		f.a.Punpcklqdq(vec, vec)
		f.a.YInsertI128(vec, vec, vec, 1)
	}
	store := func(base Reg, off int32) {
		if wide {
			f.a.ZMovdqu64StoreIdx(base, RSP, vec, off)
		} else {
			f.a.YMovdquStoreDisp(base, off, vec)
		}
	}
	f.a.LeaScaled(R8, RDI, RCX, 0, -group)
	f.a.MovReg64(RDX, RDI)
	f.a.AluRI(4, RDX, width-1, true)
	aligned := f.a.JccPlaceholder(condE)
	store(RDI, 0)
	f.a.Neg(RDX, true)
	f.a.AluRI(0, RDX, width, true)
	f.a.Add64(RDI, RDX)
	f.a.PatchRel32(aligned, f.a.Len())
	f.a.Cmp64(RDI, R8)
	tail := f.a.JccPlaceholder(condAE)
	f.a.AlignLoop32()
	loop := f.a.Len()
	for off := int32(0); off < group; off += width {
		if wide {
			f.a.ZMovdqa64StoreIdx(RDI, RSP, vec, off)
		} else {
			store(RDI, off)
		}
	}
	f.a.AluRI(0, RDI, group, true)
	f.a.Cmp64(RDI, R8)
	f.a.PatchRel32(f.a.JccPlaceholder(condB), loop)
	f.a.PatchRel32(tail, f.a.Len())
	for off := int32(0); off < group; off += width {
		store(R8, off)
	}
	f.a.VZeroUpper()
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(small, f.a.Len())
	f.a.TestSelf(RCX, true)
	empty := f.a.JccPlaceholder(condE)
	f.a.RepStosb()
	f.a.PatchRel32(empty, f.a.Len())
	f.a.PatchRel32(done, f.a.Len())
	f.stats.peep("bulk-memory-vector-end-fill")
}

var bulkFillVectorEnabled = true

// memoryFillVector retains the full pre-write bounds check. The final vector
// overlaps earlier stores so every byte written lies inside the requested span.
// Native vector support is independent of the guest SIMD feature selection.
func (f *zT1Body) memoryFillVector(n int, memoryIndex uint32) {
	f.stats.peep("memfill-vector")
	f.materializePendingLoads()
	f.erase(f.s.back())
	v, owned := f.materializeRead(f.popValue())
	x := f.allocFReg(0)
	f.a.MovGprToXmm(x, v, false)
	opVPunpcklbw.emit(f.zT1Fn, x, x, x)
	opVPunpcklwd.emit(f.zT1Fn, x, x, x)
	f.a.Pshufd(x, x, 0)
	if owned {
		f.release(v)
	}
	addedPins := maskOf(x) &^ f.fpinned
	f.fpinned = f.fpinned.add(x)
	minimumAccess := f.minimumMemoryAccess(memoryIndex, 0, n)
	dst, dstOwned := f.materializeRead(f.popValue())
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovRegReg32(dst, dst)
	}
	if minimumAccess {
		f.stats.peep("memory-min-bounds")
	} else {
		f.bulkBoundsCheck(dst, n, memoryIndex)
	}
	base, baseOwned := f.bulkMemory0Base(maskOf(dst))
	for off := 0; off+16 < n; off += 16 {
		f.mov128StoreIdx(base, dst, x, int32(off))
	}
	off := n - 16
	f.mov128StoreIdx(base, dst, x, int32(off))
	if baseOwned {
		f.release(base)
	}
	f.fpinned &^= addedPins
	f.releaseF(x)
	if dstOwned {
		f.release(dst)
	}
}

// WAGO_AMD64_NO_STORE_VALUE_LOAD_FOLD=1 keeps the eager pre-store load path as
// an exact A/B and correctness oracle.
var storeValueLoadFoldEnabled = true

var fallthroughBoundsEnabled = true

// storeValueLastFoldableLoad returns the last deferred load in a pure integer
// value tree. Earlier loads are forced in source order before condensation, so
// only the final load may move among nontrapping operations.
func (f *zT1Body) storeValueLastFoldableLoad(top *elem) *elem {
	if top == nil || !top.isDeferred() {
		return nil
	}
	base := f.s.baseOfValentBlock(top)
	var last *elem
	for e := base; ; e = f.s.next(e) {
		if e.isValue() && e.st.kind == stMemRef {
			last = e
		}
		if e.isDeferred() {
			op := e.deferredOp()
			if !isBinALU(op) && !isShift(op) && !isUnary(op) &&
				!isConvert(op) && !isCompare(op) && op != opEqz {
				return nil
			}
		}
		if e == top {
			break
		}
	}
	return last
}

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
// memory ABI (the same one src/core/encoder/amd64 targets): the linear-memory base is
// pinned in RBX for the whole function, and a small "basedata" header sits at
// negative offsets from that base.

// Trap codes — must match jit.TrapCode / the values the engine reads (identical
// to src/core/encoder/amd64's table).
const (
	trapUnreachable        = 1
	trapBuiltin            = 2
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
	trapMax                = trapAtomicUnaligned
)

// Basedata fields at negative offsets from the linMem base (runtime/basedata.go).
const (
	bdCurPages  = 4                                // u32: current size in 64 KiB pages
	bdCurBytes  = abi.ActualLinMemByteSize64Offset // u64: bounds-check limit
	bdMaxPages  = 12                               // u32: declared/runtime grow ceiling
	wasmPageLog = 16                               // log2(65536)
)

// offTrapStackReentry is the linMem-relative slot (bytes below the linMem base)
// where the trampoline stashes the entry SP for handler-jump trap unwinding —
// see runtime/basedata.go offTrapStackReentry.
const offTrapStackReentry = 24

// smallBulkMax is the dynamic memory.copy/fill length below which the inline
// chunk loops beat `rep movs/stos` startup latency.
const (
	smallCopyMax = 256
	smallFillMax = 256
)

type rcxZeroSite struct {
	off     int
	compact bool
}

func (f *zT1Body) rcxZero32Placeholder() rcxZeroSite {
	if f.policy.CompactNative {
		f.stats.peep("direct-jecxz")
		return rcxZeroSite{off: f.a.JcxzPlaceholder(false), compact: true}
	}
	f.a.TestSelf(RCX, false)
	return rcxZeroSite{off: f.a.JccPlaceholder(condE)}
}

func (f *zT1Body) closeRCXZero32Loop(site rcxZeroSite, loop int) {
	if site.compact {
		if !f.a.JccRel8(condNE, loop) {
			panic("amd64: bounded byte-tail JNE exceeded rel8 range")
		}
		return
	}
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)
}

func (f *zT1Body) patchRCXZero32(site rcxZeroSite) {
	if site.compact {
		if !f.a.PatchRel8(site.off, f.a.Len()) {
			panic("amd64: bounded JECXZ target exceeded rel8 range")
		}
		return
	}
	f.a.PatchRel32(site.off, f.a.Len())
}

// offTrapCellPtr is the basedata slot holding the address of the trap cell
// (runtime installTrapCell / abi.TrapCellPtrOffset). The trap pointer is NOT
// part of any call ABI: only the cold trap path reads it, so calls and returns
// carry no trap protocol (WARP's model — its passive mode has no trap cell).
const offTrapCellPtr = abi.TrapCellPtrOffset

// offPassiveDataPtr points at the per-instance passive data descriptor array.
// Descriptors are runtime.PassiveDataDescBytes bytes: {ptr u64, len u32, pad u32}.
const offPassiveDataPtr = abi.PassiveDataPtrOffset

// offMemoryDirPtr points at abi.MemoryDirEntryBytes indexed-memory entries.
// Memory 0 uses only the optional quota field on its memory.grow cold path.
const offMemoryDirPtr = abi.MemoryDirPtrOffset

// emitTrap writes the logical Wasm PC from RAX and the function index argument,
// then writes the trap code to the trap buffer (via [linMem-offTrapCellPtr]) and
// unwinds the
// ENTIRE native call tree in one jump: it restores RSP to the entry SP the
// trampoline recorded at [linMem-offTrapStackReentry] and RETs straight back into
// enterNative (WARP's handler-jump model). This is what lets callers skip the
// per-call "load *trap; test; branch" check — a trap never returns through an
// intermediate frame. Terminal, so it may freely clobber RSI (and RSP last).
func (f *zT1Fn) emitTrap(code, function uint32) {
	f.a.Load64(RSI, RBX, -offTrapCellPtr)
	f.a.StoreImm32Mem(RSI, 16, int32(function+1))
	f.a.Store32(RSI, 20, RAX)
	f.a.StoreImm32Mem(RSI, 0, int32(code))
	f.a.Load64(RSP, RBX, -offTrapStackReentry) // rsp = entry SP (trampoline's post-CALL SP)
	f.a.Ret()                                  // pop enterNative's return address → back to Go
}

// emitInterruptCheck polls the invocation trap cell at bounded native safe
// points (function entries and loop headers). A context watcher writes
// TrapInterrupted there; the ordinary cold trap path then unwinds the complete
// native call tree, so a running wasm loop observes cancellation within one
// iteration instead of running to completion. Mirrors arm64's emitInterruptCheck.
//
// scratch must be a register that is free at the call site (the operand stack is
// flushed at loop headers, and entry sites have not yet homed their params). The
// hot (not-interrupted) path falls through; only the pointer load and a
// compare-against-zero touch scratch, so no live value is clobbered.
func (f *zT1Body) emitInterruptCheck(scratch Reg) {
	if f.interruptible {
		f.emitInterruptPoll(scratch)
		f.trapIf(condNE, trapInterrupted)
	}
}

// emitInterruptPoll sets flags and may clobber scratch. Callers that borrow a
// live register must restore it before branching to the shared trap stub.
func (f *zT1Body) emitInterruptPoll(scratch Reg) {
	f.a.Load64(scratch, RBX, -offTrapCellPtr)
	f.a.CmpImm32Mem(scratch, 0, 0)
}

// trapIf records a conditional jump to this function's shared trap stub for
// `code` (emitted once, after the body, by emitTrapStubs). Checks branch TO the
// cold stub on failure, so the hot path falls through — instead of jumping over
// a ~20-byte inline trap block at every site (better I-cache, not-taken hot
// branches, one stub per trap code instead of one block per check).
func (f *zT1Fn) trapIf(cc Cond, code uint32) {
	before := f.a.Len()
	if code == trapMemOOB {
		f.stats.addBoundsCheck() // inline linear-memory OOB check (P6 elides these)
	}
	f.sc.trapSites[code] = append(f.sc.trapSites[code], f.trapSite(f.a.JccPlaceholder(cc)))
	if profileEnabled && code == trapMemOOB {
		f.recordProfileCodeSite(before, "memory-bounds-branch")
	}
}

// trapAlways is trapIf's unconditional form (`unreachable`): a 5-byte jmp to the
// shared stub instead of the inline 20-byte trap block.
func (f *zT1Fn) trapAlways(code uint32) {
	f.sc.trapSites[code] = append(f.sc.trapSites[code], f.trapSite(f.a.JmpPlaceholder()))
}

// Deferred resolver tails represent many source instructions. Preserve the
// normal attribution hooks, but never claim the final body instruction's PC.
func (f *zT1Body) trapAlwaysUnknownPC(code uint32) {
	site := f.trapSite(f.a.JmpPlaceholder())
	site.pc = ^uint32(0)
	f.sc.trapSites[code] = append(f.sc.trapSites[code], site)
}

func (f *zT1Fn) trapSite(branch int) trapSite {
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.recordProfileTrap(branch)
	}
	function, pc := f.gcBodySourcePC()
	return trapSite{branch: compactTrapBranch(branch), function: function, pc: pc}
}

func compactTrapBranch(branch int) uint32 {
	if branch < 0 || uint64(branch) >= uint64(^uint32(0)) {
		panic("amd64: trap branch offset exceeds 32-bit function domain")
	}
	return uint32(branch)
}

// Entry checks precede pin initialization. On those cold edges, reload value
// pins before the common trap exit writes them back.
func (f *zT1Fn) prepareEntryTrapPins() {
	needed := false
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		state := f.globalReg[g]
		needed = needed || (!f.isModuleGlobal(g) && globalRegIsDirty(state))
	}
	if !needed {
		return
	}
	for _, code := range [...]uint32{trapStackFence, trapInterrupted} {
		sites := f.sc.trapSites[code]
		for i := range sites {
			if int(sites[i].branch) >= f.entryTrapEnd {
				break
			}
			f.a.PatchRel32(int(sites[i].branch), f.a.Len())
			f.derivePinnedGlobals()
			sites[i].branch = compactTrapBranch(f.a.JmpPlaceholder())
		}
	}
}

// emitTrapStubs emits one trap stub per trap code used by this function and
// patches every recorded site to it. Called once, after the epilogue.
func (f *zT1Fn) emitTrapStubs() {
	if regallocCheckEnabled || diagnosticsEnabled {
		var savedGPWrites regallocWriteMask
		if regallocCheckEnabled {
			savedGPWrites = f.checkTerminalWrites()
		}
		before := f.a.Len()
		defer func() {
			if regallocCheckEnabled {
				f.checkRestoreWrites(savedGPWrites)
			}
			f.stats.addGCTrapStubBytes(f.a.Len() - before)
		}()
	}
	f.prepareEntryTrapPins()
	groups := 0
	for code := uint32(1); code <= trapMax; code++ {
		sites := f.sc.trapSites[code]
		if len(sites) == 0 {
			continue
		}
		sortTrapSitesByFunction(sites)
		groups++
		for i := 1; i < len(sites); i++ {
			if sites[i].function != sites[i-1].function {
				groups++
			}
		}
	}
	if f.opt(optSharedTrapBody) && groups >= 3 &&
		f.policy.CompactNative {
		f.emitSharedTrapStubs(groups)
		f.stats.peep("shared-trap-body")
		return
	}
	for code := uint32(1); code <= trapMax; code++ { // deterministic order
		sites := f.sc.trapSites[code]
		if len(sites) == 0 {
			continue
		}
		f.stats.addTrapStub()
		// Inlining can interleave sites attributed to many source functions. Sort
		// once so grouping and patching are linear instead of repeatedly rescanning
		// the complete site list for every distinct function.
		for start := 0; start < len(sites); {
			end := start + 1
			for end < len(sites) && sites[end].function == sites[start].function {
				end++
			}
			group := sites[start:end]
			f.stats.addTrapGroup()
			first := group[0]
			commonJump := -1
			if len(group) == 1 {
				pos := f.a.Len()
				f.a.MovImm32(RAX, int32(first.pc))
				commonJump = f.a.JmpPlaceholder()
				f.a.PatchRel32(int(first.branch), pos)
			}
			common := f.a.Len()
			if len(group) != 1 {
				f.a.MovImm32(RAX, -1)
				for _, site := range group {
					f.a.PatchRel32(int(site.branch), common)
				}
			}
			f.restoreModuleGlobalRegionalLease()
			f.storeGlobalPins(RSI, true)
			f.emitTrap(code, first.function)
			if commonJump >= 0 {
				f.a.PatchRel32(commonJump, common)
			}
			start = end
		}
	}
}

func (f *zT1Fn) emitSharedTrapStubs(groupCount int) {
	emitted := 0
	for code := uint32(1); code <= trapMax; code++ {
		sites := f.sc.trapSites[code]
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
			pc := int32(-1)
			if len(group) == 1 {
				pc = int32(first.pc)
			}
			f.a.MovImm32(RAX, pc)
			f.a.MovImm32(RCX, int32(first.function+1))
			f.a.MovImm32(RDX, int32(code))
			for _, site := range group {
				f.a.PatchRel32(int(site.branch), pos)
			}
			f.stats.addTrapGroup()
			emitted++
			if emitted < groupCount {
				group[0].branch = compactTrapBranch(f.a.JmpPlaceholder())
			} else {
				group[0].branch = ^uint32(0)
			}
			start = end
		}
	}

	common := f.a.Len()
	f.trapBodyOff = common
	f.restoreModuleGlobalRegionalLease()
	f.storeGlobalPins(RSI, true)
	f.a.Load64(RSI, RBX, -offTrapCellPtr)
	f.a.Store32(RSI, 16, RCX)
	f.a.Store32(RSI, 20, RAX)
	f.a.Store32(RSI, 0, RDX)
	f.a.Load64(RSP, RBX, -offTrapStackReentry)
	f.a.Ret()
	f.trapBodyEnd = f.a.Len()

	for code := uint32(1); code <= trapMax; code++ {
		sites := f.sc.trapSites[code]
		for start := 0; start < len(sites); {
			end := start + 1
			for end < len(sites) && sites[end].function == sites[start].function {
				end++
			}
			if sites[start].branch != ^uint32(0) {
				f.a.PatchRel32(int(sites[start].branch), common)
			}
			start = end
		}
	}
}

// sortTrapSitesByFunction uses an allocation-free heap sort. The order within
// one function is irrelevant: a singleton keeps its exact PC, while a shared
// group deliberately records an ambiguous PC.
func sortTrapSitesByFunction(sites []trapSite) {
	sift := func(root, end int) {
		for {
			child := root*2 + 1
			if child >= end {
				return
			}
			if child+1 < end && sites[child].function < sites[child+1].function {
				child++
			}
			if sites[root].function >= sites[child].function {
				return
			}
			sites[root], sites[child] = sites[child], sites[root]
			root = child
		}
	}
	for root := len(sites)/2 - 1; root >= 0; root-- {
		sift(root, len(sites))
	}
	for end := len(sites) - 1; end > 0; end-- {
		sites[0], sites[end] = sites[end], sites[0]
		sift(0, end)
	}
}

// memAddr pops the address operand, folds the static memarg offset, emits the
// bounds check (unless guard-page mode elides it), and returns the register
// holding the effective offset plus the displacement to fold into the access.
// aliasPinned lets a pinned-local address be used in place (no copy) — only
// valid when the access is emitted immediately (stores), not deferred (loads);
// eaOwned reports whether the caller must release ea.
func (f *zT1Body) memAddr(off uint32, size int, aliasPinned bool, rangeExtent int32) (ea Reg, eaOwned bool, borrow int, disp int32) {
	return f.memAddrModular(off, size, aliasPinned, rangeExtent, modularLoadGroup{})
}

func (f *zT1Body) memAddrModular(off uint32, size int, aliasPinned bool, rangeExtent int32, group modularLoadGroup) (ea Reg, eaOwned bool, borrow int, disp int32) {
	if f.coldLarge && f.guardMode && int64(off)+int64(size) <= 0x7FFFFFFF {
		f.materializePendingTraps()
		e := f.popValue()
		cleanAddress := f.cleanMemory32Address(e)
		if aliasPinned && e.st.kind != stGlobReg {
			ea, eaOwned = f.materializeRead(e)
			if !eaOwned {
				borrow = e.st.index()
			} else {
				borrow = -1
			}
		} else {
			ea, eaOwned, borrow = f.materialize(e), true, -1
		}
		if !cleanAddress {
			if regallocCheckEnabled {
				f.checkZeroExtendMemAddr(ea)
			} else {
				f.a.MovRegReg32(ea, ea)
			}
		}
		return ea, eaOwned, borrow, int32(off)
	}
	minimumAccess := !f.guardMode && f.minimumMemoryAccess(0, uint64(off), size)
	f.materializePendingTraps()
	e := f.popValue()
	cleanAddress := f.cleanMemory32Address(e)
	// Bounds-certificate source: the address's stable value carrier (a local or
	// global index), captured before materialization. A temp/computed base has no
	// stable key. See boundsCertMeasure.
	bcKind, bcIdx := boundsSource(e.st)
	hoistedLoopBounds := f.hoistedLoopBoundsCover(bcKind, bcIdx)
	// The address may be an owned snapshot of a local whose value changed after
	// a successful check. Its proof belongs to that snapshot, not the new local.
	capturedBounds := capturedBoundsEnabled && f.boundsFacts && e.st.kind == stReg && e.st.typ == mtI32 &&
		e.st.meta&uint8(storageCapturedBounds) != 0 && int64(off)+int64(size) <= e.st.cval
	// The preheader proof zero-extends the induction local, and the admitted
	// update is a 32-bit add. Its physical register therefore remains canonical
	// throughout the loop; don't emit a self-move before every access.
	cleanAddress = cleanAddress || hoistedLoopBounds
	disp = 0
	borrow = -1
	leaDisp := int32(size)
	needAdd := int64(off)+int64(size) > 0x7FFFFFFF && off != 0
	// Deferred-load borrows track local indices, so a global needs an owned
	// address copy that remains valid if global.set overwrites its pinned value.
	if aliasPinned && !needAdd && e.st.kind != stGlobReg {
		ea, eaOwned = f.materializeRead(e) // a pinned local's reg is read in place
		if !eaOwned {
			borrow = e.st.index()
		}
	} else {
		ea, eaOwned = f.materialize(e), true
	}
	// Host results and canonical spill slots are 64-bit ABI words. Establish the
	// memory32 consuming-side invariant before any native-width arithmetic.
	if cleanAddress {
		f.stats.peep("addr-zext-elim")
	} else if regallocCheckEnabled {
		f.checkZeroExtendMemAddr(ea)
	} else {
		f.a.MovRegReg32(ea, ea)
	}
	if int64(off)+int64(size) <= 0x7FFFFFFF {
		disp = int32(off)
		leaDisp = int32(off) + int32(size)
	} else if off != 0 {
		// The adjusted address has no certificate for the original base.
		bcKind, rangeExtent = 0, 0
		hoistedLoopBounds = false
		t := f.allocReg(maskOf(ea))
		f.a.MovImm32(t, int32(off))
		f.a.Add64(ea, t)
		f.release(t)
	}

	if f.guardMode || minimumAccess {
		if minimumAccess {
			f.stats.peep("memory-min-bounds")
		}
		return ea, eaOwned, borrow, disp
	}
	if group.valid {
		if f.modularLoadGroupCovers(group.local, group.first) {
			f.stats.addBoundsElidable()
			return ea, eaOwned, borrow, disp
		}
		if !group.covered {
			f.checkModularLoadGroup(ea, group)
			f.addModularLoadGroup(group)
			return ea, eaOwned, borrow, disp
		}
	}
	if hoistedLoopBounds || capturedBounds {
		if capturedBounds {
			f.stats.peep("captured-bounds")
		}
		f.stats.addBoundsElidable()
		return ea, eaOwned, borrow, disp
	}
	// P6.1 straight-line bounds-check elision: skip the check when a prior
	// same-source check in this straight-line region already proved this access
	// in-bounds. Sound because linear memory only grows and the certificate is
	// dropped at every flush/flushBelow (all calls + control joins), memory.grow,
	// and a set of the certified source — so the proving check dominates this one
	// on every path. WAGO_NO_BOUNDS_FACTS=1 forces every check (A/B + kill switch).
	if f.boundsFacts && f.boundsCertCovers(bcKind, bcIdx, leaDisp) {
		f.stats.addBoundsElidable()
		return ea, eaOwned, borrow, disp
	}
	// A bounded lookahead can prove that this is the first potentially trapping
	// operation before later direct loads from the same stable base. Check their
	// largest extent now: moving the trap across local-only, non-trapping integer
	// work and other plain loads is unobservable, and the larger certificate
	// removes all intervening checks. Stores, calls, control, and non-memory traps
	// are hard barriers in straightLineLoadExtent, preserving Wasm trap ordering.
	if rangeExtent > leaDisp {
		leaDisp = rangeExtent
	}
	f.boundsCertUpdate(bcKind, bcIdx, leaDisp)
	if diagnosticsEnabled && f.stats != nil && bcKind != 0 && f.inLoop() {
		f.stats.addBoundsInLoop()
	}
	f.pinned = f.pinned.add(ea)
	t := f.allocReg(0)
	f.a.LeaDisp(t, ea, leaDisp) // t = ea + off + size
	if f.memSizeReg != regNone {
		f.a.Cmp64(t, f.memSizeReg) // memBytes lives in a register (WARP REGS::memSize)
	} else if f.memSizeRegionalLease {
		f.a.AluRM(cmpRMcode, t, RBX, -bdCurBytes, true)
	} else {
		mb := f.allocReg(maskOf(t))
		f.a.Load64(mb, RBX, -bdCurBytes) // memory size in bytes
		f.a.Cmp64(t, mb)
		f.release(mb)
	}
	f.trapIf(condA, trapMemOOB) // out of bounds when ea+off+size > memBytes
	f.release(t)
	f.pinned = f.pinned.remove(ea)
	return ea, eaOwned, borrow, disp
}

func (f *zT1Body) hoistedLoopBoundsCover(kind uint8, idx uint32) bool {
	// Only the recorded induction local can consume this proof. Most memory
	// accesses have no hoisted proof, so reject them before walking control
	// frames; nesting depth otherwise makes each ordinary access more costly.
	if kind != 1 || f.linearSumLoopDepth == 0 || uint32(uint16(f.linearSumLoop)) != idx+1 {
		return false
	}
	for i := len(f.ctrl) - 1; i >= 0; i-- {
		fr := &f.ctrl[i]
		if fr.kind != cfLoop {
			continue
		}
		return f.linearSumLoopDepth == uint16(i+1) && uint32(uint16(f.linearSumLoop)) == idx+1
	}
	return false
}

type boundsCert struct {
	kind   uint8
	idx    uint32
	extent int32
}

func boundsSource(s storage) (kind uint8, idx uint32) {
	switch s.kind {
	case stLocalReg, stLocalRef:
		return 1, uint32(s.aux)
	case stGlobReg:
		return 2, uint32(s.aux)
	default:
		return 0, 0
	}
}

// Limit both one scan and the sum of failed and successful scans per function.
const (
	maxStraightLineRangeOps = 4096
	maxFunctionRangeOps     = 32768
)

// straightLineLoadExtent finds later direct scalar loads from the same stable
// source that may safely share the current access's bounds check. The scan is
// deliberately narrow: only local state and non-trapping integer operations
// may separate the loads. Anything effectful, control-flowing, potentially
// trapping, or difficult to classify ends the range. That makes it safe to use
// the largest discovered extent at the current load without changing observable
// trap order.
func (f *zT1Body) straightLineLoadExtent(r *wasm.Reader, kind uint8, idx uint32, extent int32) int32 {
	scan := *r
	prevKind, prevIdx := uint8(0), uint32(0)
	for n := 0; n < maxStraightLineRangeOps && f.boundsScanWork < maxFunctionRangeOps && scan.HasNext(); n++ {
		f.boundsScanWork++
		op, err := scan.Byte()
		if err != nil {
			break
		}
		nextKind, nextIdx := uint8(0), uint32(0)
		switch {
		case op == 0x20: // local.get
			x, err := scan.U32()
			if err != nil {
				return extent
			}
			nextKind, nextIdx = 1, x+uint32(f.localBase)
		case op == 0x23: // global.get
			x, err := scan.U32()
			if err != nil {
				return extent
			}
			nextKind, nextIdx = 2, x
		case op == 0x21 || op == 0x22: // local.set / local.tee
			x, err := scan.U32()
			if err != nil || (kind == 1 && x+uint32(f.localBase) == idx) {
				return extent
			}
		case op >= 0x28 && op <= 0x35: // scalar loads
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
			off, err := scan.U32() // this helper is only used for memory32
			if err != nil || memoryIndex != 0 {
				return extent
			}
			if prevKind == kind && prevIdx == idx {
				if candidate := int64(off) + int64(size); candidate > 0x7fffffff {
					return extent
				} else if int32(candidate) > extent {
					extent = int32(candidate)
				}
			}
		case op == 0x01 || op == 0x1a || op == 0x1b, // nop, drop, select
			op == 0x41 || op == 0x42,               // integer constants
			op >= 0x45 && op <= 0x6c,               // integer tests/arithmetic before div/rem
			op >= 0x71 && op <= 0x7e,               // i32 bit ops + i64 clz/ctz/popcnt/add/sub/mul
			op >= 0x83 && op <= 0x8a,               // i64 bit ops
			op == 0xa7 || op == 0xac || op == 0xad: // non-trapping integer conversions
			if op == 0x41 || op == 0x42 {
				if err := skipImmediates(&scan, op); err != nil {
					return extent
				}
			}
		default:
			return extent
		}
		prevKind, prevIdx = nextKind, nextIdx
	}
	return extent
}

// memAddr64 is the bounded memory64 counterpart to memAddr. The staged memory64
// runtime still reserves at most 65,535 pages, but addresses and static offsets
// are full u64 values. Both additions are checked for carry before comparing against the
// zero-extended byte-size cache, so wraparound cannot turn an OOB access valid.
func (f *zT1Body) memAddr64(off uint64, size int) (ea Reg, eaOwned bool, borrow int, disp int32) {
	minimumAccess := f.minimumMemoryAccess(0, off, size)
	f.materializePendingTraps()
	e := f.popValue()
	ea, eaOwned = f.materialize(e), true
	borrow, disp = -1, 0
	if off != 0 {
		t := f.allocReg(maskOf(ea))
		f.a.MovImm64(t, off)
		f.a.Add64(ea, t)
		if !minimumAccess {
			f.trapIf(condB, trapMemOOB)
		}
		f.release(t)
	}
	if minimumAccess {
		f.stats.peep("memory-min-bounds")
		return ea, eaOwned, borrow, disp
	}
	f.pinned = f.pinned.add(ea)
	t := f.allocReg(maskOf(ea))
	f.a.MovReg64(t, ea)
	f.a.AluRI(0, t, int32(size), true)
	f.trapIf(condB, trapMemOOB)
	if f.memSizeReg != regNone {
		f.a.Cmp64(t, f.memSizeReg)
	} else if f.memSizeRegionalLease {
		f.a.AluRM(cmpRMcode, t, RBX, -bdCurBytes, true)
	} else {
		mb := f.allocReg(maskOf(t))
		f.a.Load64(mb, RBX, -bdCurBytes)
		f.a.Cmp64(t, mb)
		f.release(mb)
	}
	f.trapIf(condA, trapMemOOB)
	f.release(t)
	f.pinned = f.pinned.remove(ea)
	return ea, eaOwned, borrow, disp
}

// boundsCertExtent returns an existing proof for a stable source. The source
// filter avoids walking the bounded certificate set on the ordinary path.
func (f *zT1Body) boundsCertExtent(kind uint8, idx uint32) int32 {
	if kind == 0 || f.boundsCertSources&boundsCertSourceBit(kind, idx) == 0 {
		return 0
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == kind && c.idx == idx {
			return c.extent
		}
	}
	return 0
}

// boundsCertCovers reports whether the active straight-line certificate already
// proves this access in-bounds (P6.1): the same keyable source, with this
// access's extent (off+size) within the proven extent. A check proves
// source+extent <= memBytes; memBytes only ever grows, so a later access on the
// same source value with a smaller-or-equal extent is in bounds. The certificate
// set is dropped at flush/flushBelow (every call + control join) and memory.grow;
// setting one certified source drops only that source's entry.
func (f *zT1Body) boundsCertCovers(kind uint8, idx uint32, extent int32) bool {
	if kind == 0 || f.boundsCertSources&boundsCertSourceBit(kind, idx) == 0 {
		return false
	}
	if !f.opt(optMultiBoundsCert) {
		c := &f.boundsCerts[0]
		return c.kind == kind && c.idx == idx && extent <= c.extent
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == kind && c.idx == idx {
			return extent <= c.extent
		}
	}
	return false
}

// boundsCertUpdate records the check about to be emitted. The tiny round-robin
// set covers the common two/three-array loop while keeping compiler state fixed.
func (f *zT1Body) boundsCertUpdate(kind uint8, idx uint32, extent int32) {
	if kind != 0 {
		f.boundsCertSources |= boundsCertSourceBit(kind, idx)
	}
	if !f.opt(optMultiBoundsCert) {
		c := &f.boundsCerts[0]
		if kind == 0 {
			*c = boundsCert{}
		} else if c.kind == kind && c.idx == idx {
			if extent > c.extent {
				c.extent = extent
			}
		} else {
			*c = boundsCert{kind: kind, idx: idx, extent: extent}
		}
		return
	}
	if kind == 0 {
		return
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == kind && c.idx == idx {
			if extent > c.extent {
				c.extent = extent
			}
			return
		}
	}
	for i := range f.boundsCerts {
		if f.boundsCerts[i].kind == 0 {
			f.boundsCerts[i] = boundsCert{kind: kind, idx: idx, extent: extent}
			return
		}
	}
	i := int(f.nextBoundsCert) % len(f.boundsCerts)
	f.boundsCerts[i] = boundsCert{kind: kind, idx: idx, extent: extent}
	f.nextBoundsCert++
}

// invalidateBoundsCert drops every straight-line bounds certificate.
func (f *zT1Body) invalidateBoundsCert() {
	f.minBoundLocal = 0
	f.localConstMask = 0
	if f.boundsCertSources == 0 {
		return
	}
	for i := range f.boundsCerts {
		f.boundsCerts[i] = boundsCert{}
	}
	f.nextBoundsCert = 0
	f.boundsCertSources = 0
}

// invalidateBoundsCertFor drops the proof for one source whose value changed.
func (f *zT1Body) invalidateBoundsCertFor(kind uint8, idx uint32) {
	if kind == 1 {
		if f.minBoundLocal == idx+1 {
			f.minBoundLocal = 0
		}
		if idx < 64 {
			f.localConstMask &^= uint64(1) << idx
		}
	}
	sources := boundsCertSourceBit(kind, idx)
	if kind == 1 {
		sources |= boundsCertSourceBit(3, idx)
	}
	if f.boundsCertSources&sources == 0 {
		return
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.idx == idx && (c.kind == kind || kind == 1 && c.kind == 3) {
			*c = boundsCert{}
		}
	}
}

// Collisions only request the full eight-entry lookup. The filter never
// authorizes a proof, and deletion keeps conservative bits until a full reset.
func boundsCertSourceBit(kind uint8, idx uint32) uint64 {
	return uint64(1) << ((idx*2 + uint32(kind)) & 63)
}

// inLoop reports whether any enclosing control frame is a loop.
func (f *zT1Body) inLoop() bool {
	for i := range f.ctrl {
		if f.ctrl[i].kind == cfLoop {
			return true
		}
	}
	return false
}

func (f *zT1Body) memoryAddr64(memoryIndex uint32) bool {
	if buildfeatures.Memory64 == 0 {
		return false
	}
	mt, ok := f.memoryType(memoryIndex)
	return ok && mt.Limits.Addr64
}

// A secondary memory or a shared primary memory uses a directory base.
func (f *zT1Body) usesIndexedMemory(index uint32) bool {
	return buildfeatures.MultiMemory != 0 && index != 0 ||
		buildfeatures.Threads != 0 && f.threadedMemory0
}

func (f *zT1Body) readMemArg(r *wasm.Reader) (memoryIndex uint32, off uint64, err error) {
	align, err := r.U32()
	if err != nil {
		return 0, 0, err
	}
	if align >= 64 && align < 128 {
		if buildfeatures.MultiMemory == 0 {
			return 0, 0, errors.New("multi-memory is disabled in this build")
		}
		memoryIndex, err = r.U32()
		if err != nil {
			return 0, 0, err
		}
	}
	if f.memoryAddr64(memoryIndex) {
		off, err = r.U64()
	} else {
		var off32 uint32
		off32, err = r.U32()
		off = uint64(off32)
	}
	return memoryIndex, off, err
}

func (f *zT1Body) indexedMemAddr(memoryIndex uint32, off uint64, size int) (base, ea Reg, disp int32) {
	minimumAccess := f.minimumMemoryAccess(memoryIndex, off, size)
	f.materializePendingTraps()
	e := f.popValue()
	cleanAddress := f.cleanMemory32Address(e)
	ea = f.materialize(e)
	addr64 := f.memoryAddr64(memoryIndex)
	if !addr64 {
		if cleanAddress {
			f.stats.peep("addr-zext-elim")
		} else {
			f.a.MovRegReg32(ea, ea)
		}
		off32 := uint32(off)
		disp = int32(off32)
		if int64(off32)+int64(size) > 0x7fffffff {
			t := f.allocReg(maskOf(ea))
			f.a.MovImm32(t, int32(off32))
			f.a.Add64(ea, t)
			f.release(t)
			disp = 0
		}
	} else if off != 0 {
		// Indexed memory64 accesses need the same full-width carry proof as
		// memory 0. Truncating the memarg or using a wrapping LEA would let
		// addresses such as UINT64_MAX wrap into the finite reservation.
		t := f.allocReg(maskOf(ea))
		f.a.MovImm64(t, off)
		f.a.Add64(ea, t)
		if !minimumAccess {
			f.trapIf(condB, trapMemOOB)
		}
		f.release(t)
	}
	guardedShared := f.guardMode && memoryIndex == 0 && f.threadedMemory0 &&
		!addr64 && f.cachedSharedMemoryBase() == R15 &&
		f.memoryPageSizeLog2(0) == wasmPageLog
	if minimumAccess || guardedShared {
		base = f.allocReg(maskOf(ea))
		if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
			f.a.MovReg64(base, f.cachedSharedMemoryBase())
		} else {
			f.a.Load64(base, RBX, -offMemoryDirPtr)
			f.a.Load64(base, base, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		}
		if minimumAccess {
			f.stats.peep("memory-min-bounds")
		}
		return base, ea, disp
	}
	f.pinned = f.pinned.add(ea)
	base = f.allocReg(maskOf(ea))
	mb := regNone
	if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		f.a.MovReg64(base, f.cachedSharedMemoryBase())
		mb = f.allocReg(maskOf(ea).add(base))
		f.a.Load64(mb, base, -bdCurBytes)
	} else {
		f.a.Load64(base, RBX, -offMemoryDirPtr)
		entry := int32(memoryIndex) * abi.MemoryDirEntryBytes
		mb = f.allocReg(maskOf(ea).add(base))
		f.a.Load64(base, base, entry+abi.MemoryDirBaseOffset)
		f.a.Load64(mb, base, -bdCurBytes)
	}
	t := f.allocReg(maskOf(ea).add(base).add(mb))
	if addr64 {
		f.a.MovReg64(t, ea)
		f.a.AluRI(0, t, int32(size), true)
		f.trapIf(condB, trapMemOOB)
	} else {
		f.a.LeaDisp(t, ea, disp+int32(size))
	}
	f.a.Cmp64(t, mb)
	f.trapIf(condA, trapMemOOB)
	f.release(t)
	f.release(mb)
	f.pinned = f.pinned.remove(ea)
	return base, ea, disp
}

// cleanMemory32Address reports i32 values whose storage shape or retained
// provenance proves the upper half is already zero. Deferred arithmetic facts
// are set only for operations that materialize a 32-bit result. Regional i32
// pins are loaded from canonical frame homes; whole-function pins are
// canonicalized at ingress and on call-result assignment, then only receive
// 32-bit writes; i32 spills reload at their value width. Globals remain
// excluded when they have no explicit upper-zero fact.
func (f *zT1Body) cleanMemory32Address(e *elem) bool {
	if !f.opt(optAddrZExtElim) || e == nil {
		return false
	}
	if e.st.typ != mtI32 {
		return false
	}
	if f.opt(optValueFacts) && e.st.valueFacts().has(factUpper32Zero) {
		return true
	}
	if !e.isValue() {
		return false
	}
	switch e.st.kind {
	case stConst, stLocalRef:
		return true
	case stLocalReg:
		if f.usesCalls {
			// Wrapper parameters, internal register arguments, local writes,
			// fused call results, and post-call frame reloads all enter an i32
			// pin through a 32-bit destination when canonical carriers are on.
			return f.opt(optCanonicalI32)
		}
		return f.profitableCanonicalI32Carrier()
	case stSlot:
		return f.profitableCanonicalI32Carrier()
	}
	return false
}

// profitableCanonicalI32Carrier waits for the third eligible use before
// changing code shape. Canonicalizing isolated carriers is semantically safe
// but can perturb hot-loop placement for no amortized instruction saving.
func (f *zT1Body) profitableCanonicalI32Carrier() bool {
	if !f.opt(optCanonicalI32) {
		return false
	}
	if f.canonicalI32Uses != ^uint8(0) {
		f.canonicalI32Uses++
	}
	return f.canonicalI32Uses >= 3
}

// memLoad lowers a scalar load of `size` bytes. signed selects sign-extension;
// wide selects an i64 result (so signed sub-width loads extend to all 64 bits).
func (f *zT1Body) memLoad(r *wasm.Reader, size int, signed, wide bool) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	if f.usesIndexedMemory(memoryIndex) {
		f.invalidateStoreForward()
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size)
		out := f.allocReg(maskOf(base).add(ea))
		f.a.LoadIdx(out, base, ea, disp, size, signed, wide)
		f.release(base)
		f.release(ea)
		var e *elem
		if wide {
			e = f.pushReg(out, mtI64)
		} else {
			e = f.pushReg(out, mtI32)
		}
		if f.opt(optValueFacts) && !wide {
			e.st.setValueFacts(factUpper32Zero)
		}
		return nil
	}
	if f.memoryAddr64(0) {
		f.invalidateStoreForward()
		ea, eaOwned, borrow, disp := f.memAddr64(off, size)
		st := memRefStorage(ea, disp, size, signed, wide, borrow)
		if f.opt(optValueFacts) && !wide {
			st.setValueFacts(factUpper32Zero)
		}
		e := f.pushValue(st)
		if eaOwned {
			f.regUser[ea] = e
		}
		return nil
	}
	off32 := uint32(off)
	if f.coldLarge && f.guardMode && int64(off32)+int64(size) <= 0x7fffffff {
		ea, eaOwned, _, disp := f.memAddrModular(off32, size, true, 0, modularLoadGroup{})
		out := ea
		if !eaOwned {
			out = f.allocReg(maskOf(ea))
		}
		f.a.LoadIdx(out, RBX, ea, disp, size, signed, wide)
		if wide {
			f.pushReg(out, mtI64)
		} else {
			f.pushReg(out, mtI32)
		}
		return nil
	}
	if f.forwardStoredLoad(off32, size, signed, wide) {
		return nil
	}
	f.invalidateStoreForward()
	rangeExtent := int32(0)
	// Do not move a later extent proof earlier for shared memory: another agent
	// may grow it between the two loads, so an early check could spuriously trap.
	if f.boundsFacts && !f.guardMode && !f.threadedMemory0 && int64(off32)+int64(size) <= 0x7fffffff {
		if top := f.s.back(); top != nil && top.isValue() {
			kind, idx := boundsSource(top.st)
			currentExtent := int32(off32) + int32(size)
			if kind != 0 && !f.boundsCertCovers(kind, idx, currentExtent) {
				rangeExtent = f.straightLineLoadExtent(r, kind, idx, currentExtent)
			}
		}
	}
	// The address may read a pinned local's register in place (WARP
	// liftToRegInPlace): the deferred load records the borrow so a local.set of
	// that local realizes the load first, and consumers neither write nor
	// release the register.
	var group modularLoadGroup
	if modularLoadGroupEnabled && f.boundsFacts && !f.guardMode && f.memSizeReg != regNone && size == 4 && off32 == 0 {
		if local, displacement, ok := f.s.modularLoadAddress(f.s.back()); ok {
			if f.modularLoadGroupCovers(local, displacement) {
				group = modularLoadGroup{local: local, first: displacement, valid: true, covered: true}
			} else if displacement != 0 && f.inLoop() {
				group = f.scanModularLoadGroup(r, local, displacement)
			}
		}
	}
	ea, eaOwned, borrow, disp := f.memAddrModular(off32, size, true, rangeExtent, group)
	// Defer the load: push a bounds-checked memory reference (the mov is emitted
	// when the value is materialized, or folded as an r/m operand into a consumer).
	st := memRefStorage(ea, disp, size, signed, wide, borrow)
	if f.opt(optValueFacts) && !wide {
		// Every i32 load writes a 32-bit destination, including sign-extending
		// byte/word forms, so the physical register upper half is known zero.
		st.setValueFacts(factUpper32Zero)
	}
	e := f.pushValue(st)
	if eaOwned {
		f.regUser[ea] = e // an owned address register belongs to the deferred load
	}
	return nil
}

// memStore lowers a scalar store of `size` bytes.
// avoidRCXForDeferredBelow relocates a popped operand out of RCX when the
// remaining address/destination operand on the stack is deferred and could
// lower a variable shift (which claims RCX via spillIfUsed).
func (f *zT1Body) avoidRCXForDeferredBelow(reg Reg, owned bool) (Reg, bool) {
	if reg != RCX || f.s.back() == nil || !f.s.back().isDeferred() {
		return reg, owned
	}
	safe := f.allocReg(maskOf(RCX))
	f.a.MovReg64(safe, reg)
	if owned {
		f.release(reg)
	}
	return safe, true
}

func (f *zT1Body) memStore(r *wasm.Reader, size int) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
		f.invalidateStoreForward()
		value, _ := f.avoidRCXForDeferredBelow(f.materialize(f.popValue()), true)
		f.pinned = f.pinned.add(value)
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size)
		f.a.StoreIdx(base, ea, value, disp, size)
		f.release(base)
		f.release(ea)
		f.pinned = f.pinned.remove(value)
		f.release(value)
		return nil
	}
	if f.memoryAddr64(0) {
		f.materializePendingLoads()
		f.invalidateStoreForward()
		value, _ := f.avoidRCXForDeferredBelow(f.materialize(f.popValue()), true)
		f.pinned = f.pinned.add(value)
		ea, eaOwned, _, disp := f.memAddr64(off, size)
		f.a.StoreIdx(RBX, ea, value, disp, size)
		if eaOwned {
			f.release(ea)
		}
		f.pinned = f.pinned.remove(value)
		f.release(value)
		return nil
	}
	off32 := uint32(off)
	// Force all pending loads before the final load in a pure value tree. That
	// preserves earlier trap order while the final load can fold into its consumer
	// before this store writes memory.
	top := f.s.back()
	lastLoad := (*elem)(nil)
	if !f.coldLarge && storeValueLoadFoldEnabled &&
		!(size == 1 && f.opt(optStore8Flags) && isFusableCompare(top) && !top.valueType().isFloat()) {
		lastLoad = f.storeValueLastFoldableLoad(top)
	}
	if lastLoad != nil {
		f.materializePendingLoadsBelow(lastLoad)
	} else {
		f.materializePendingLoads()
	}
	// A constant value stores as an immediate directly (selectInstr's `mov r/m,
	// imm` form) — no register, no load-then-store dependency chain. An i64
	// sign-extension of imm32 uses one qword store; other patterns need two
	// dword stores. The qword form is wrong for an arbitrary
	// 64-bit pattern; narrower stores truncate to the low `size` bytes exactly
	// like a materialized constant would (i64.store8/16/32 route here too).
	// In guard mode a split store can commit its low half before its high half
	// faults. Materialize non-sign-extendable i64 constants only after computing
	// the address, so the value does not compete with address temporaries.
	if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
		f.stats.peep("store-imm")
		st := top.st
		v := st.cval
		f.erase(top)
		ea, eaOwned, _, disp := f.memAddr(off32, size, true, 0)
		if size == 8 && int64(int32(v)) == v {
			f.stats.peep("store-imm64-signext")
			f.a.StoreImmIdx(RBX, ea, disp, int32(v), 8)
		} else if size == 8 && f.guardMode {
			vreg, vOwned := f.intConstReadReg(st, maskOf(ea))
			f.a.StoreIdx(RBX, ea, vreg, disp, 8)
			if vOwned {
				f.release(vreg)
			}
		} else if size == 8 {
			f.a.StoreImmIdx(RBX, ea, disp, int32(v), 4)
			f.a.StoreImmIdx(RBX, ea, disp+4, int32(v>>32), 4)
		} else {
			f.a.StoreImmIdx(RBX, ea, disp, int32(v), size)
		}
		if eaOwned {
			f.release(ea)
		}
		return nil
	}
	// An integer comparison immediately consumed by an 8-bit store needs only its
	// low byte. Keep SETcc's upper-register garbage dead and omit MOVZX; the byte
	// store cannot observe it. Pending loads were materialized above, preserving
	// pre-store reads and trap order before this dedicated sink condenses the tree.
	if top := f.s.back(); size == 1 && f.opt(optStore8Flags) && isFusableCompare(top) && !top.valueType().isFloat() {
		// condenseToFlags may recursively lower div/rem or a variable shift. Those
		// paths temporarily claim and then unpin x86's fixed-role registers; because
		// the pin mask is not reference-counted, nesting would drop this outer
		// reservation. Keep the byte result in a neutral scratch instead.
		vreg := f.allocReg(maskOf(RAX, RDX, RCX))
		f.pinned = f.pinned.add(vreg)
		cc := f.condenseToFlags(top)
		f.stats.reclassifyPeep("cmp-branch-fuse", "store8-flags")
		f.a.SetccReg8(cc, vreg)
		ea, eaOwned, _, disp := f.memAddr(off32, size, true, 0)
		f.a.StoreIdx(RBX, ea, vreg, disp, size)
		f.pinned = f.pinned.remove(vreg)
		if eaOwned {
			f.release(ea)
		}
		f.release(vreg)
		return nil
	}
	// Both the value and the address are immediate read-only uses here, so a
	// pinned local feeds the store in place — no copy (nothing between the reads
	// and the StoreIdx can write a local).
	value := f.popValue()
	vtyp := value.st.typ
	vreg, vOwned := f.materializeRead(value)
	vreg, vOwned = f.avoidRCXForDeferredBelow(vreg, vOwned)
	f.pinned = f.pinned.add(vreg)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f.zT1Fn, vreg, false, vtyp.is64())
	}
	// A proven pure constant needs no register carrier. Keep this immediate
	// store path separate from deferred memory-reference ownership.
	if addr := f.s.back(); !f.guardMode && addr != nil && addr.isValue() && addr.st.kind == stConst && addr.st.typ == mtI32 &&
		uint64(uint32(addr.st.cval))+uint64(off32)+uint64(size) <= 0x7fffffff && f.minimumMemoryAccess(0, uint64(off32), size) {
		f.materializePendingTraps()
		disp := int32(uint32(addr.st.cval) + off32)
		f.erase(addr)
		if regallocCheckEnabled {
			checkRestoreRead(f.zT1Fn, read)
		}
		f.a.StoreIdx(RBX, RSP, vreg, disp, size)
		f.pinned = f.pinned.remove(vreg)
		if vOwned {
			f.release(vreg)
		}
		f.stats.peep("memory-min-bounds")
		f.stats.peep("store-fixed-address")
		return nil
	}
	addrLocal, addrOK := localAddressKey(f.s.back())
	ea, eaOwned, _, disp := f.memAddr(off32, size, true, 0)
	if regallocCheckEnabled {
		checkRestoreRead(f.zT1Fn, read)
	}
	f.a.StoreIdx(RBX, ea, vreg, disp, size)
	f.pinned = f.pinned.remove(vreg)
	if eaOwned {
		f.release(ea)
	}
	// Open a forwarding window when this store's owned full-width value is about to
	// be re-read from the same local address: keep the value register pinned so the
	// upcoming load forwards it instead of reloading.
	if !f.coldLarge && f.storeForwardOK && vOwned && addrOK &&
		((size == 8 && vtyp == mtI64) || (size == 4 && vtyp == mtI32)) &&
		f.nextLoadMatchesStore(r, addrLocal, off32, size, vtyp) {
		f.storeFwd = storeForward{valid: true, reg: vreg, typ: vtyp, local: addrLocal, offset: off32, size: size}
		if regallocCheckEnabled {
			f.checkObserveGPWrites()
		}
		f.pinned = f.pinned.add(vreg)
	} else if vOwned {
		f.release(vreg)
	}
	return nil
}

// localAddressKey returns the local index backing e's value (a local.get result),
// or ok=false if e is not a local reference. Store forwarding keys the address on
// a local identity, not a physical register.
func localAddressKey(e *elem) (int, bool) {
	if e == nil || !e.isValue() {
		return 0, false
	}
	switch e.st.kind {
	case stLocalReg, stLocalRef:
		return e.st.index(), true
	default:
		return 0, false
	}
}

// nextLoadMatchesStore bounds the protected-register lifetime before opening a
// forwarding window. It accepts at most three local.get leaves followed by the
// exact full-width load of the same local address+offset; the reader is restored,
// so normal one-pass lowering still consumes every instruction exactly once. This
// captures accumulator + address shapes without retaining state across arbitrary
// expressions.
func (f *zT1Body) nextLoadMatchesStore(r *wasm.Reader, addrLocal int, off uint32, size int, typ machineType) bool {
	save := r.Offset()
	defer func() { _ = r.JumpTo(save) }()
	wantOp := byte(0x28) // i32.load
	if size == 8 && typ == mtI64 {
		wantOp = 0x29 // i64.load
	} else if size != 4 || typ != mtI32 {
		return false
	}
	lastLocal := -1
	for gets := 0; gets <= 3; gets++ {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x20 { // local.get
			x, err := r.U32()
			if err != nil {
				return false
			}
			lastLocal = int(x) + f.localBase
			continue
		}
		if op != wantOp || lastLocal != addrLocal {
			return false
		}
		if _, err := r.U32(); err != nil { // alignment
			return false
		}
		loadOff, err := r.U32()
		return err == nil && loadOff == off
	}
	return false
}

// prepareStoreForward keeps the one-entry forwarding value only across local.get
// instructions and a scalar load that may consume it. Every other opcode can
// change memory/address state or makes retaining a register unjustified.
func (f *zT1Body) prepareStoreForward(op byte) {
	if !f.storeFwd.valid {
		return
	}
	if op == 0x20 || (op >= 0x28 && op <= 0x35) { // local.get or scalar load
		return
	}
	f.invalidateStoreForward()
}

func (f *zT1Body) invalidateStoreForward() {
	if !f.storeFwd.valid {
		return
	}
	r := f.storeFwd.reg
	f.storeFwd = storeForward{}
	f.pinned = f.pinned.remove(r)
	f.release(r)
}

// forwardStoredLoad short-circuits a load that exactly re-reads the value a prior
// store just wrote: it pops the (local) address, drops the window, and pushes the
// retained value register directly — no memory access. Returns false (leaving the
// window intact) when the pending load does not match.
func (f *zT1Body) forwardStoredLoad(off uint32, size int, signed, wide bool) bool {
	c := f.storeFwd
	if !c.valid || signed || c.offset != off || c.size != size ||
		(size == 8 && (!wide || c.typ != mtI64)) ||
		(size == 4 && (wide || c.typ != mtI32)) {
		return false
	}
	local, ok := localAddressKey(f.s.back())
	if !ok || local != c.local {
		return false
	}
	addr := f.popValue()
	// local.get is a borrowed reference; no owned register is released here.
	if addr.st.kind != stLocalReg && addr.st.kind != stLocalRef {
		panic("amd64: store-forward address lost local identity")
	}
	f.storeFwd = storeForward{}
	f.pinned = f.pinned.remove(c.reg)
	f.pushReg(c.reg, c.typ)
	f.stats.peep("linear-store-load-fwd")
	return true
}

// trapUnlessLE emits `cmp t, mb; ja trap-stub` — trap when t > mb.
func (f *zT1Body) trapUnlessLE(t, mb Reg) {
	f.a.Cmp64(t, mb)
	f.trapIf(condA, trapMemOOB)
}

func (f *zT1Body) trapTableUnlessLE(t, limit Reg) {
	f.a.Cmp64(t, limit)
	f.trapIf(condA, trapTableOOB)
}

// absoluteBulkAddr checks offset+n against one exact memory and turns offset
// into an absolute native pointer. Callers flush first and reserve RDI/RSI/RCX
// for operands; this helper uses only the fixed RDX/R8 scratch pair. Memory64
// checks the full u64 addition for carry before comparing with the bounded u32
// byte-size cache; memory32 retains its existing instruction sequence.
func (f *zT1Body) absoluteBulkAddr(memoryIndex uint32, offset, n Reg) {
	if f.memoryAddr64(memoryIndex) {
		f.a.MovReg64(RDX, offset)
		f.a.Add64(RDX, n)
		f.trapIf(condB, trapMemOOB)
	} else {
		f.a.LeaScaled(RDX, offset, n, 0, 0)
	}
	if !f.usesIndexedMemory(memoryIndex) {
		if f.memSizeReg != regNone {
			f.trapUnlessLE(RDX, f.memSizeReg)
		} else {
			f.a.Load64(R8, RBX, -bdCurBytes)
			f.trapUnlessLE(RDX, R8)
		}
		f.a.Add64(offset, RBX)
		return
	}
	if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		f.a.Load64(R8, f.cachedSharedMemoryBase(), -bdCurBytes)
		f.trapUnlessLE(RDX, R8)
		f.a.Add64(offset, f.cachedSharedMemoryBase())
		return
	}
	entry := int32(memoryIndex) * abi.MemoryDirEntryBytes
	f.a.Load64(R8, RBX, -offMemoryDirPtr)
	f.a.Load64(R8, R8, entry+abi.MemoryDirBaseOffset)
	f.a.Load64(R8, R8, -bdCurBytes)
	f.trapUnlessLE(RDX, R8)
	f.a.Load64(R8, RBX, -offMemoryDirPtr)
	f.a.Load64(R8, R8, entry+abi.MemoryDirBaseOffset)
	f.a.Add64(offset, R8)
}

// memoryInit lowers memory.init. Memory32 uses three i32 operands; memory64
// widens only the destination to i64 while the passive source offset and length
// remain i32. The source is immutable passive data, so forward rep movsb is
// sufficient after both ranges have been validated.
func (f *zT1Body) memoryInit(r *wasm.Reader) error {
	dataIdx, err := r.U32()
	if err != nil {
		return err
	}
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if memoryIndex == 0 && f.threadedMemory0 {
		if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
			if n := uint32(top.st.cval); n <= 64 {
				f.memoryInitConst(dataIdx, int(n))
				return nil
			}
		}
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2)) // dst offset (i64 for memory64)
	if f.memoryAddr64(memoryIndex) {
		// Core 3 keeps passive-segment source and length operands i32. Loading
		// them explicitly as u32 prevents stale high spill bits from widening
		// the source range while leaving the memory32 instruction stream intact.
		f.a.Load32(RSI, RSP, f.spillOff(topSlot-1))
		f.a.Load32(RCX, RSP, f.spillOff(topSlot))
	} else {
		f.a.Load64(RSI, RSP, f.spillOff(topSlot-1))
		f.a.Load64(RCX, RSP, f.spillOff(topSlot))
		f.a.MovRegReg32(RDI, RDI)
		f.a.MovRegReg32(RSI, RSI)
		f.a.MovRegReg32(RCX, RCX)
	}

	f.absoluteBulkAddr(memoryIndex, RDI, RCX)

	disp := int32(dataIdx) * 16
	f.a.Load64(R8, RBX, -offPassiveDataPtr) // descriptor array
	f.a.Load32(RAX, R8, disp+8)             // current segment length (zero after data.drop)
	f.a.LeaScaled(RDX, RSI, RCX, 0, 0)      // src + n
	f.trapUnlessLE(RDX, RAX)
	f.a.Load64(R8, R8, disp) // segment base pointer

	f.a.Add64(RSI, R8) // absolute src
	f.a.RepMovsb()

	f.setDepth(d - 3)
	return nil
}

// memoryInitConst retains live values in their allocated registers instead of
// flushing the entire operand stack. Both checks precede all destination writes.
func (f *zT1Body) memoryInitConst(dataIdx uint32, n int) {
	f.stats.peep("meminit-unroll")
	f.materializePendingLoads()
	f.erase(f.s.back())
	callerPins := f.pinned
	src, _ := f.avoidRCXForDeferredBelow(f.materialize(f.popValue()), true)
	f.pinned = f.pinned.add(src)
	dst := f.materialize(f.popValue())
	f.pinned = f.pinned.add(dst)
	f.a.MovRegReg32(src, src)
	if !f.memoryAddr64(0) {
		f.a.MovRegReg32(dst, dst)
	}
	f.bulkBoundsCheck(dst, n, 0)
	desc := f.allocReg(maskOf(src, dst))
	f.pinned = f.pinned.add(desc)
	f.a.Load64(desc, RBX, -offPassiveDataPtr)
	length := f.allocReg(maskOf(src, dst, desc))
	f.pinned = f.pinned.add(length)
	f.a.Load32(length, desc, int32(dataIdx)*16+8)
	end := f.allocReg(maskOf(src, dst, desc, length))
	f.a.LeaDisp(end, src, int32(n))
	f.trapUnlessLE(end, length)
	f.release(end)
	f.pinned = f.pinned.remove(length)
	f.release(length)
	if n != 0 {
		base, owned := f.bulkMemory0Base(maskOf(src, dst, desc))
		f.a.Add64(dst, base)
		if owned {
			f.release(base)
		}
		f.a.Load64(desc, desc, int32(dataIdx)*16)
		f.a.Add64(src, desc)
	}
	f.pinned = f.pinned.remove(desc)
	f.release(desc)
	off := 0
	if n >= 16 {
		vec := f.allocFReg(0)
		for ; off+16 <= n; off += 16 {
			f.a.MovdquLoadDisp(vec, src, int32(off))
			f.a.MovdquStoreDisp(dst, int32(off), vec)
		}
		f.releaseF(vec)
	}
	if off < n {
		zero := f.allocReg(maskOf(src, dst))
		scratch := f.allocReg(maskOf(src, dst, zero))
		f.a.MovImm64(zero, 0)
		for off < n {
			size := 8
			for size > n-off {
				size >>= 1
			}
			f.a.LoadIdx(scratch, src, zero, int32(off), size, false, size == 8)
			f.a.StoreIdx(dst, zero, scratch, int32(off), size)
			off += size
		}
		f.release(scratch)
		f.release(zero)
	}
	f.pinned = callerPins
	f.release(src)
	f.release(dst)
}

// dataDrop lowers data.drop by setting the passive segment descriptor length to
// zero. The immutable bytes remain live in the compiled module, but future
// memory.init checks see a zero-length source.
func (f *zT1Body) dataDrop(r *wasm.Reader) error {
	dataIdx, err := r.U32()
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	f.flush()
	disp := int32(dataIdx)*16 + 8
	f.a.Load64(R8, RBX, -offPassiveDataPtr)
	f.a.StoreImm32Mem(R8, disp, 0)
	return nil
}

// memoryCopy lowers memory.copy with memmove semantics (rep movsb, overlap-safe).
// The three i32 operands (dst, src, n) are read from canonical slots into the
// fixed rep registers RDI/RSI/RCX; RDX/R8 are the free scratch after the flush.
func (f *zT1Body) memoryCopy(r *wasm.Reader) error {
	dstMemory, err := r.U32()
	if err != nil {
		return err
	}
	srcMemory, err := r.U32()
	if err != nil {
		return err
	}
	filled := f.filledCopyEnd != 0 && f.filledCopyEnd == f.tracePCBase+uint32(r.Offset())
	fillByte := f.filledCopyByte
	f.filledCopyEnd = 0
	if dstMemory == 0 && srcMemory == 0 && !f.memoryAddr64(0) {
		if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
			if n := uint64(uint32(top.st.cval)); n <= 64 {
				f.stats.peep("memcopy-unroll")
				f.memoryCopyConst(int(n), dstMemory, srcMemory)
				return nil
			}
		}
	}
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2)) // dst offset
	f.a.Load64(RSI, RSP, f.spillOff(topSlot-1)) // src offset
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))   // n
	if !f.memoryAddr64(dstMemory) {
		f.a.MovRegReg32(RDI, RDI)
	}
	if !f.memoryAddr64(srcMemory) {
		f.a.MovRegReg32(RSI, RSI)
	}
	if !f.memoryAddr64(dstMemory) || !f.memoryAddr64(srcMemory) {
		f.a.MovRegReg32(RCX, RCX)
	}

	// Scratch in RDX/R8 only (never pinnable); R9 may hold a pinned local.
	f.absoluteBulkAddr(dstMemory, RDI, RCX)
	f.absoluteBulkAddr(srcMemory, RSI, RCX)
	if filled {
		// Preserve both range checks and the visibility of the preceding fill.
		f.a.MovImm64(RAX, uint64(fillByte)*0x0101010101010101)
		vec := f.allocFReg(0)
		f.emitBulkFill(vec)
		f.releaseF(vec)
		f.setDepth(d - 3)
		f.stats.peep("bulk-fill-copy-forward")
		return nil
	}
	var copyVecs [4]Reg
	var copyAvoid regMask
	for i := range copyVecs {
		copyVecs[i] = f.allocFReg(copyAvoid)
		copyAvoid = copyAvoid.add(copyVecs[i])
	}
	copyVec := copyVecs[0]

	// Hybrid dispatch: small dynamic copies take inline XMM/8-byte memmove loops.
	// `rep movsb` startup and its medium-size cliffs dominate the string-append
	// copies AssemblyScript's __renew makes constantly; large copies keep ERMSB.
	// Four exits are emitted below. Keep their patch sites on the Go stack;
	// append still grows if a later lowering adds more exits.
	var joinScratch [4]int
	joins := joinScratch[:0]
	f.a.AluRI(cmpDigit, RCX, smallCopyMax, true)
	big := f.a.JccPlaceholder(condAE)

	f.a.Cmp64(RSI, RDI)
	fwdSmall := f.a.JccPlaceholder(condA) // src > dst → forward copy is overlap-safe
	// dst >= src: copy backward, indexing [ptr+rcx-k] while counting rcx down.
	f.a.AluRI(cmpDigit, RCX, 16, false)
	backScalar := f.a.JccPlaceholder(condB)
	back16 := f.a.Len()
	f.mov128LoadIdx(copyVec, RSI, RCX, -16)
	f.mov128StoreIdx(RDI, RCX, copyVec, -16)
	f.a.AluRI(5, RCX, 16, false)
	f.a.AluRI(cmpDigit, RCX, 16, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condAE), back16)
	back8 := f.a.Len()
	f.a.PatchRel32(backScalar, back8)
	f.a.AluRI(cmpDigit, RCX, 8, false)
	b8done := f.a.JccPlaceholder(condB)
	f.a.LoadIdx(RDX, RSI, RCX, -8, 8, false, true)
	f.a.StoreIdx(RDI, RCX, RDX, -8, 8)
	f.a.AluRI(5, RCX, 8, false) // rcx -= 8
	f.a.PatchRel32(b8done, f.a.Len())
	f.a.AluRI(cmpDigit, RCX, 4, false)
	b4done := f.a.JccPlaceholder(condB)
	f.a.LoadIdx(RDX, RSI, RCX, -4, 4, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, -4, 4)
	f.a.AluRI(5, RCX, 4, false)
	f.a.PatchRel32(b4done, f.a.Len())
	f.a.AluRI(cmpDigit, RCX, 2, false)
	b2done := f.a.JccPlaceholder(condB)
	f.a.LoadIdx(RDX, RSI, RCX, -2, 2, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, -2, 2)
	f.a.AluRI(5, RCX, 2, false)
	f.a.PatchRel32(b2done, f.a.Len())
	f.a.TestSelf(RCX, false)
	joins = append(joins, f.a.JccPlaceholder(condE))
	f.a.LoadIdx(RDX, RSI, RCX, -1, 1, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, -1, 1)
	joins = append(joins, f.a.JmpPlaceholder())

	// src > dst: copy forward via a negative index climbing to zero (WARP's shape).
	f.a.PatchRel32(fwdSmall, f.a.Len())
	f.a.Add64(RSI, RCX)
	f.a.Add64(RDI, RCX)
	f.a.Neg(RCX, true)
	f.a.AluRI(cmpDigit, RCX, -16, true)
	fwdScalar := f.a.JccPlaceholder(condG)
	fwd16 := f.a.Len()
	f.mov128LoadIdx(copyVec, RSI, RCX, 0)
	f.mov128StoreIdx(RDI, RCX, copyVec, 0)
	f.a.AluRI(0, RCX, 16, true)
	f.a.AluRI(cmpDigit, RCX, -16, true)
	f.a.PatchRel32(f.a.JccPlaceholder(condLE), fwd16)
	fwd8 := f.a.Len()
	f.a.PatchRel32(fwdScalar, fwd8)
	f.a.AluRI(cmpDigit, RCX, -8, true)
	f8done := f.a.JccPlaceholder(condG)
	f.a.LoadIdx(RDX, RSI, RCX, 0, 8, false, true)
	f.a.StoreIdx(RDI, RCX, RDX, 0, 8)
	f.a.AluRI(0, RCX, 8, true) // rcx += 8
	f.a.PatchRel32(f8done, f.a.Len())
	f.a.AluRI(cmpDigit, RCX, -4, true)
	f4done := f.a.JccPlaceholder(condG)
	f.a.LoadIdx(RDX, RSI, RCX, 0, 4, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, 0, 4)
	f.a.AluRI(0, RCX, 4, true)
	f.a.PatchRel32(f4done, f.a.Len())
	f.a.AluRI(cmpDigit, RCX, -2, true)
	f2done := f.a.JccPlaceholder(condG)
	f.a.LoadIdx(RDX, RSI, RCX, 0, 2, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, 0, 2)
	f.a.AluRI(0, RCX, 2, true)
	f.a.PatchRel32(f2done, f.a.Len())
	f.a.TestSelf(RCX, true)
	joins = append(joins, f.a.JccPlaceholder(condE))
	f.a.LoadIdx(RDX, RSI, RCX, 0, 1, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, 0, 1)
	joins = append(joins, f.a.JmpPlaceholder())

	// Large: forward-safe copies retain ERMS/FSRM-accelerated rep movsb. True
	// backward overlap uses vector loops: x86 string engines do not
	// accelerate DF=1 and commonly fall to roughly one byte per cycle. Load the
	// complete chunk before storing it so even a one-byte overlap retains memmove
	// semantics. Medium copies stay on the lower-startup XMM path; copies of at
	// least 1 KiB use 128-byte YMM chunks before the XMM/scalar tail.
	f.a.PatchRel32(big, f.a.Len())
	f.a.Cmp64(RDI, RSI)
	fwd := f.a.JccPlaceholder(condBE)  // dst <= src → forward
	f.a.LeaScaled(RDX, RSI, RCX, 0, 0) // rdx = src + n
	f.a.Cmp64(RDI, RDX)
	fwdDisjoint := f.a.JccPlaceholder(condAE) // dst >= src+n → disjoint → forward
	if f.cpuHas(shared.AMD64AVX) {
		f.a.AluRI(cmpDigit, RCX, 1024, false)
		mediumBack := f.a.JccPlaceholder(condB)
		back128 := f.a.Len()
		f.a.AluRI(cmpDigit, RCX, 128, false)
		ymmDone := f.a.JccPlaceholder(condB)
		for i, disp := range [...]int32{-128, -96, -64, -32} {
			f.a.YMovdquLoadIdx(copyVecs[i], RSI, RCX, disp)
		}
		for i, disp := range [...]int32{-128, -96, -64, -32} {
			f.a.YMovdquStoreIdx(RDI, RCX, copyVecs[i], disp)
		}
		f.a.AluRI(5, RCX, 128, false)
		f.a.JmpBack(back128)
		f.a.PatchRel32(ymmDone, f.a.Len())
		f.a.VZeroUpper()
		f.a.PatchRel32(mediumBack, f.a.Len())
	}

	back64 := f.a.Len()
	f.a.AluRI(cmpDigit, RCX, 64, false)
	backTail := f.a.JccPlaceholder(condB)
	for i, disp := range [...]int32{-64, -48, -32, -16} {
		f.mov128LoadIdx(copyVecs[i], RSI, RCX, disp)
	}
	for i, disp := range [...]int32{-64, -48, -32, -16} {
		f.mov128StoreIdx(RDI, RCX, copyVecs[i], disp)
	}
	f.a.AluRI(5, RCX, 64, false)
	f.a.JmpBack(back64)
	f.a.PatchRel32(backTail, f.a.Len())
	backTail8 := f.a.Len()
	f.a.AluRI(cmpDigit, RCX, 8, false)
	backTail1 := f.a.JccPlaceholder(condB)
	f.a.LoadIdx(RDX, RSI, RCX, -8, 8, false, true)
	f.a.StoreIdx(RDI, RCX, RDX, -8, 8)
	f.a.AluRI(5, RCX, 8, false)
	f.a.JmpBack(backTail8)
	f.a.PatchRel32(backTail1, f.a.Len())
	backDone := f.rcxZero32Placeholder()
	backByte := f.a.Len()
	f.a.LoadIdx(RDX, RSI, RCX, -1, 1, false, false)
	f.a.StoreIdx(RDI, RCX, RDX, -1, 1)
	f.unitAdjust(RCX, false, false)
	f.closeRCXZero32Loop(backDone, backByte)
	f.patchRCXZero32(backDone)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(fwd, f.a.Len())
	f.a.PatchRel32(fwdDisjoint, f.a.Len())
	f.a.RepMovsb() // forward (DF=0 by ABI)
	f.a.PatchRel32(done, f.a.Len())
	for _, j := range joins {
		f.a.PatchRel32(j, f.a.Len())
	}
	for _, r := range copyVecs {
		f.releaseF(r)
	}

	f.setDepth(d - 3)
	return nil
}

// memoryFill lowers memory.fill (memset of the low byte of val) via rep stosb.
func (f *zT1Body) memoryFill(r *wasm.Reader) error {
	f.filledCopyEnd = 0
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if memoryIndex == 0 && !f.memoryAddr64(0) {
		if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
			if n := uint64(uint32(top.st.cval)); n <= 64 {
				f.memoryFillConst(int(n), memoryIndex)
				return nil
			}
		}
	}
	f.recordFilledCopy(r, memoryIndex)
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	topSlot := f.s.back().st.slotIndex()
	f.a.Load64(RDI, RSP, f.spillOff(topSlot-2)) // dst offset
	f.a.Load64(RAX, RSP, f.spillOff(topSlot-1)) // AL = fill byte
	f.a.Load64(RCX, RSP, f.spillOff(topSlot))   // n
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovRegReg32(RDI, RDI)
		f.a.MovRegReg32(RCX, RCX)
	}

	// Scratch in RDX/R8 only (never pinnable); R9 may hold a pinned local.
	f.absoluteBulkAddr(memoryIndex, RDI, RCX)
	fillVec := f.allocFReg(0)

	// Byte-replicate the fill value once (rep stosb only reads AL, so the
	// pattern's low byte keeps the big path compatible).
	f.a.AluRI(4, RAX, 0xFF, false) // and eax, 0xff
	f.a.MovImm64(RDX, 0x0101010101010101)
	f.a.IMul(RAX, RDX, true)

	// Small dynamic fills: inline XMM/8-byte pattern stores (rep stosb startup
	// and its medium-size cliffs dominate); large keep rep stosb.
	f.a.AluRI(cmpDigit, RCX, smallFillMax, true)
	bigF := f.a.JccPlaceholder(condAE)
	// Keep the fast-string window immediately below 128 bytes on rep stosb while
	// the inline vector path avoids its sharp 128-byte slowdown.
	f.a.LeaDisp(RDX, RCX, -96)
	f.a.AluRI(cmpDigit, RDX, 32, false)
	mediumRep := f.a.JccPlaceholder(condB)
	f.a.AluRI(cmpDigit, RCX, 16, false)
	fillScalar := f.a.JccPlaceholder(condB)
	if f.cpuHas(shared.AMD64SSE41) {
		f.a.Pinsrq(fillVec, RAX, 0)
		f.a.Pinsrq(fillVec, RAX, 1)
	} else {
		f.a.MovGprToXmm(fillVec, RAX, true)
		f.a.Punpcklqdq(fillVec, fillVec)
	}
	fill16 := f.a.Len()
	f.mov128StoreIdx(RDI, RCX, fillVec, -16)
	f.a.AluRI(5, RCX, 16, false)
	f.a.AluRI(cmpDigit, RCX, 16, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condAE), fill16)
	fill8 := f.a.Len()
	f.a.PatchRel32(fillScalar, fill8)
	f.a.AluRI(cmpDigit, RCX, 8, false)
	fillByte := f.a.JccPlaceholder(condB)
	f.a.StoreIdx(RDI, RCX, RAX, -8, 8)
	f.a.AluRI(5, RCX, 8, false)
	f.a.TestSelf(RCX, false)
	fill8Exact := f.a.JccPlaceholder(condE)
	// Re-storing an overlapping prefix is safe for fill and avoids a counted
	// byte tail for every dynamic length of at least eight bytes.
	f.a.Store64(RDI, 0, RAX)
	f.a.PatchRel32(fill8Exact, f.a.Len())
	f.a.XorSelf32(RCX)
	f.a.PatchRel32(fillByte, f.a.Len())
	fillDone := f.rcxZero32Placeholder()
	fill1 := f.a.Len()
	f.a.StoreIdx(RDI, RCX, RAX, -1, 1)
	f.unitAdjust(RCX, false, false)
	f.closeRCXZero32Loop(fillDone, fill1)
	// Keep the bounded zero-count branch close even when the large path
	// expands into a wide loop. Both the byte loop and its zero exit join here.
	f.patchRCXZero32(fillDone)
	skipRep := f.a.JmpPlaceholder()
	rep := f.a.Len()
	f.a.PatchRel32(bigF, rep)
	f.a.PatchRel32(mediumRep, rep)
	f.emitBulkFill(fillVec)
	f.a.PatchRel32(skipRep, f.a.Len())
	f.releaseF(fillVec)

	f.setDepth(d - 3)
	return nil
}

var sharedMemoryBaseEnabled = true

// The module-wide register holds a stable backing address, never its extent.
func (f *zT1Fn) cachedSharedMemoryBase() Reg {
	if f.threadedMemory0 && f.memSizeReg == R15 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) {
		return f.memSizeReg
	}
	return regNone
}

func (f *zT1Fn) loadMemoryCache() {
	if f.cachedSharedMemoryBase() != regNone {
		f.a.Load64(f.memSizeReg, RBX, -offMemoryDirPtr)
		f.a.Load64(f.memSizeReg, f.memSizeReg, abi.MemoryDirBaseOffset)
	} else {
		f.a.Load64(f.memSizeReg, RBX, -bdCurBytes)
	}
}

func (f *zT1Fn) memoryPageSizeLog2(memoryIndex uint32) uint8 {
	if mt, ok := f.m.MemoryType(memoryIndex); ok {
		return mt.EffectivePageSizeLog2()
	}
	return wasmPageLog
}

// memorySize pushes the current linear-memory size in pages.
func (f *zT1Body) sharedMemorySize(memoryIndex uint32) {
	out := f.allocReg(0)
	if base := f.cachedSharedMemoryBase(); memoryIndex == 0 && base != regNone {
		f.a.Load64(out, base, -bdCurBytes)
	} else {
		f.a.Load64(out, RBX, -offMemoryDirPtr)
		f.a.Load64(out, out, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		f.a.Load64(out, out, -bdCurBytes)
	}
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.a.ShiftImm(5, out, pageLog, true)
	}
	if f.memoryAddr64(memoryIndex) {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
}

func (f *zT1Body) sharedMemoryGrow(memoryIndex uint32) error {
	f.materializePendingLoads()
	f.materializePendingTraps()
	f.invalidateBoundsCert()
	if top := f.s.back(); top != nil && top.isValue() && top.st.kind == stConst {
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
		if ok && mt.Limits.HasMax && mt.Limits.Min <= mt.Limits.Max && delta > mt.Limits.Max-mt.Limits.Min {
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
func (f *zT1Body) emitSharedMemoryGrowZeroFastPath(slot int, memoryIndex uint32) int {
	memory64 := f.memoryAddr64(memoryIndex)
	if memory64 {
		f.a.Load64(RAX, RSP, f.spillOff(slot))
	} else {
		f.a.Load32(RAX, RSP, f.spillOff(slot))
	}
	f.a.TestSelf(RAX, memory64)
	slow := f.a.JccPlaceholder(condNE)
	// An aligned u64 MOV is an atomic acquire on AMD64, as in memory.size.
	if base := f.cachedSharedMemoryBase(); memoryIndex == 0 && base != regNone {
		f.a.Load64(RAX, base, -bdCurBytes)
	} else {
		f.a.Load64(RAX, RBX, -offMemoryDirPtr)
		f.a.Load64(RAX, RAX, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		f.a.Load64(RAX, RAX, -bdCurBytes)
	}
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.a.ShiftImm(5, RAX, pageLog, true)
	}
	f.a.Load64(R8, RBX, -offCustomCtx)
	f.a.Store64(R8, hcResults, RAX)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(slow, f.a.Len())
	return done
}

func (f *zT1Body) memorySize(r *wasm.Reader) error {
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
		f.sharedMemorySize(memoryIndex)
		return nil
	}
	out := f.allocReg(0)
	if !f.usesIndexedMemory(memoryIndex) {
		f.a.Load32(out, RBX, -bdCurPages)
	} else {
		dir := f.allocReg(maskOf(out))
		f.a.Load64(dir, RBX, -offMemoryDirPtr)
		f.a.Load64(dir, dir, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		f.a.Load32(out, dir, -bdCurPages)
		f.release(dir)
	}
	if f.memoryAddr64(memoryIndex) {
		f.pushReg(out, mtI64)
	} else {
		f.pushReg(out, mtI32)
	}
	return nil
}

// memoryGrow grows linear memory by the popped page delta, pushing the previous
// size in pages or -1 on failure. The reservation is mapped up front, so this is
// a pure size-cache update (matching src/core/encoder/amd64); the base never moves.
func (f *zT1Body) memoryGrow(r *wasm.Reader) error {
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
		return f.sharedMemoryGrow(memoryIndex)
	}
	f.materializePendingTraps()
	f.invalidateBoundsCert() // memBytes changes; end the certificate conservatively
	delta := f.materialize(f.popValue())
	f.pinned = f.pinned.add(delta)
	memory64 := f.memoryAddr64(memoryIndex)
	// Allocate all scratch registers before any conditional branch so spills
	// or pinned-local relinquishments execute unconditionally on all paths.
	res := f.allocReg(maskOf(delta))
	base := RBX
	dir := f.allocReg(maskOf(delta).add(res))
	entry := int32(0)
	avoid := maskOf(delta).add(res).add(dir)
	if memoryIndex != 0 {
		base = f.allocReg(avoid)
		avoid = avoid.add(base)
	}
	nw := f.allocReg(avoid)
	mx := f.allocReg(avoid.add(nw))
	failDelta := -1
	if memory64 {
		f.a.MovReg64(nw, delta)
		f.a.ShiftImm(5, nw, 32, true)
		f.a.TestSelf(nw, true)
		failDelta = f.a.JccPlaceholder(condNE)
	}
	if memoryIndex != 0 {
		f.a.Load64(dir, RBX, -offMemoryDirPtr)
		entry = int32(memoryIndex) * abi.MemoryDirEntryBytes
		f.a.Load64(base, dir, entry)
	}
	f.a.Load32(res, base, -bdCurPages) // old pages — the success result
	// memory.grow 0 cannot change memory state and always returns the current
	// size. Bypass maximum checks and cache publication; this operation is used
	// as a cheap size query by generated runtimes.
	f.a.TestSelf(delta, false)
	zeroDelta := f.a.JccPlaceholder(condE)
	f.a.MovRegReg32(nw, res)
	f.a.Add32(nw, delta) // new = old + delta; CF on u32 overflow
	failOverflow := f.a.JccPlaceholder(condB)
	f.a.Load32(mx, base, -bdMaxPages)
	f.a.Cmp32(nw, mx)
	failMax := f.a.JccPlaceholder(condA) // new > declared/runtime max
	noPolicyDir := -1
	if memoryIndex == 0 {
		f.a.Load64(dir, RBX, -offMemoryDirPtr)
		f.a.TestSelf(dir, true)
		noPolicyDir = f.a.JccPlaceholder(condE)
	}
	f.a.Load32(mx, dir, entry+abi.MemoryDirPolicyMaxPagesOffset)
	f.a.TestSelf(mx, false)
	noPolicy := f.a.JccPlaceholder(condE)
	f.a.Cmp32(nw, mx)
	failPolicy := f.a.JccPlaceholder(condA)
	policyDone := f.a.Len()
	if noPolicyDir >= 0 {
		f.a.PatchRel32(noPolicyDir, policyDone)
	}
	f.a.PatchRel32(noPolicy, policyDone)
	f.a.Store32(base, -bdCurPages, nw)
	f.a.MovRegReg32(mx, nw)
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.a.ShiftImm(4, mx, pageLog, true) // bytes = uint64(pages) << pageLog
	}
	f.a.Store64(base, -bdCurBytes, mx)
	f.a.Store32(base, -8, mx) // legacy u32 cache; wraps only at exactly 4 GiB
	if memoryIndex != 0 {
		// The directory caches form one semantic size pair. Publish them only after
		// every overflow/maximum check succeeds; failure leaves both fields intact.
		f.a.Store64(dir, entry+abi.MemoryDirCurrentBytesOffset, mx)
		f.a.Store32(dir, entry+abi.MemoryDirCurrentPagesOffset, nw)
	}
	if memoryIndex == 0 && f.memSizeReg != regNone {
		// The successful path already has the new byte size in mx. Forward it to
		// the regional bounds cache instead of reloading the value just stored.
		f.a.MovReg64(f.memSizeReg, mx)
	} else if f.memSizeReg != regNone {
		// A nonzero import can alias memory zero. Reload its authoritative bound;
		// forwarding mx would use the wrong size when the memories are distinct.
		// Shared primary memory caches its backing address instead of a size.
		f.loadMemoryCache()
	}
	done := f.a.JmpPlaceholder()
	if failDelta >= 0 {
		f.a.PatchRel32(failDelta, f.a.Len())
	}
	f.a.PatchRel32(failOverflow, f.a.Len())
	f.a.PatchRel32(failMax, f.a.Len())
	f.a.PatchRel32(failPolicy, f.a.Len())
	if memory64 {
		f.a.MovImm64(res, ^uint64(0))
	} else {
		f.a.MovImm32(res, -1)
	}
	if memoryIndex == 0 && f.memSizeReg != regNone {
		// Failure preserves the old memory size, so reload the cache only on this
		// path. Success forwarded mx before jumping here.
		f.a.Load64(f.memSizeReg, RBX, -bdCurBytes)
	}
	f.a.PatchRel32(done, f.a.Len())
	f.a.PatchRel32(zeroDelta, f.a.Len())
	f.pinned = f.pinned.remove(delta)
	f.release(delta)
	f.release(nw)
	f.release(mx)
	if memoryIndex != 0 {
		f.release(base)
	}
	if dir != regNone {
		f.release(dir)
	}
	if memory64 {
		f.pushReg(res, mtI64)
	} else {
		f.pushReg(res, mtI32)
	}
	return nil
}

// bulkChunks returns the (offset, size) store/load plan for a small constant
// bulk-memory op: 8-byte blocks with an overlapping tail (memmove's small-size
// technique). For n >= 9 it is a straight run of 8-byte chunks plus a final
// overlapping {n-8,8} tail, which reproduces the earlier fixed cases for n <= 32
// and extends cleanly to 64 (used by fill, whose single pattern register makes
// the chunk count irrelevant to register pressure; copy uses bulkChunks16 past 32).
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
	}
	for off := 0; off+8 < n; off += 8 {
		chunks = append(chunks, [2]int{off, 8})
	}
	return append(chunks, [2]int{n - 8, 8})
}

// bulkChunks16 is bulkChunks with 16-byte (XMM) blocks, for 33..64-byte constant
// copies: at most four SSE loads/stores instead of five-to-eight GP ones, which
// keeps the load-all-then-store-all register footprint within the XMM pool. The
// final {n-16,16} tail overlaps the previous block, so no access exceeds n bytes.
func bulkChunks16(n int, buf *[4][2]int) [][2]int {
	chunks := buf[:0]
	for off := 0; off+16 < n; off += 16 {
		chunks = append(chunks, [2]int{off, 16})
	}
	return append(chunks, [2]int{n - 16, 16})
}

// bulkBoundsCheck emits `trap unless base+n <= memBytes` for an unrolled bulk
// op. Constant paths always check, including signals-based mode: a zero-length
// operation has no later load/store to fault and must still reject base > size.
func (f *zT1Body) bulkBoundsCheck(base Reg, n int, memoryIndex uint32) {
	alreadyPinned := f.pinned.has(base)
	f.pinned = f.pinned.add(base)
	t := f.allocReg(0)
	if f.memoryAddr64(memoryIndex) {
		f.a.MovReg64(t, base)
		f.a.AluRI(0, t, int32(n), true)
		f.trapIf(condB, trapMemOOB)
	} else {
		f.a.LeaDisp(t, base, int32(n))
	}
	if !f.usesIndexedMemory(memoryIndex) {
		if f.memSizeReg != regNone {
			f.a.Cmp64(t, f.memSizeReg)
		} else {
			mb := f.allocReg(maskOf(t))
			f.a.Load64(mb, RBX, -bdCurBytes)
			f.a.Cmp64(t, mb)
			f.release(mb)
		}
	} else if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		mb := f.allocReg(maskOf(t))
		f.a.Load64(mb, f.cachedSharedMemoryBase(), -bdCurBytes)
		f.a.Cmp64(t, mb)
		f.release(mb)
	} else {
		mb := f.allocReg(maskOf(t))
		f.a.Load64(mb, RBX, -offMemoryDirPtr)
		f.a.Load64(mb, mb, int32(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirBaseOffset)
		f.a.Load64(mb, mb, -bdCurBytes)
		f.a.Cmp64(t, mb)
		f.release(mb)
	}
	f.trapIf(condA, trapMemOOB)
	f.release(t)
	if !alreadyPinned {
		f.pinned = f.pinned.remove(base)
	}
}

// bulkMemory0Base returns memory zero's backing for the constant bulk paths.
// Shared backing is separate from the instance control mapping in RBX.
func (f *zT1Body) bulkMemory0Base(avoid regMask) (Reg, bool) {
	if !f.threadedMemory0 {
		return RBX, false
	}
	if base := f.cachedSharedMemoryBase(); base != regNone {
		return base, false
	}
	base := f.allocReg(avoid)
	f.a.Load64(base, RBX, -offMemoryDirPtr)
	f.a.Load64(base, base, abi.MemoryDirBaseOffset)
	return base, true
}

// memoryFillConst lowers memory.fill with a small constant length as unrolled
// stores of a byte-replicated pattern — no flush, no rep-stos microcode startup.
func (f *zT1Body) memoryFillConst(n int, memoryIndex uint32) {
	if n >= 16 && buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkFillVector) {
		f.memoryFillVector(n, memoryIndex)
		return
	}
	f.stats.peep("memfill-unroll")
	f.materializePendingLoads() // pending loads must read pre-fill memory
	f.erase(f.s.back())         // n (const)
	pat := regNone
	if n == 0 {
		f.dropValue()
	} else {
		valElem := f.popValue()
		if valElem.st.kind == stConst {
			b := uint64(valElem.st.cval) & 0xFF
			avoid := regMask(0)
			if f.s.back() != nil && f.s.back().isDeferred() {
				avoid = maskOf(RCX)
			}
			pat = f.allocReg(avoid)
			f.a.MovImm64(pat, b*0x0101010101010101)
		} else {
			v := f.materialize(valElem)  // owned: the low-byte mask below mutates it
			f.a.AluRI(4, v, 0xFF, false) // v &= 0xFF (only AL matters, like rep stosb)
			avoid := maskOf(v)
			if f.s.back() != nil && f.s.back().isDeferred() {
				avoid = avoid.add(RCX)
			}
			pat = f.allocReg(avoid)
			f.a.MovImm64(pat, 0x0101010101010101)
			f.a.IMul(pat, v, true) // replicate the byte across all 8 lanes
			f.release(v)
		}
		f.pinned = f.pinned.add(pat)
	}
	minimumAccess := f.minimumMemoryAccess(memoryIndex, 0, n)
	dst, dstOwned := f.materializeRead(f.popValue())
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovRegReg32(dst, dst)
	}
	if minimumAccess {
		f.stats.peep("memory-min-bounds")
	} else {
		f.bulkBoundsCheck(dst, n, memoryIndex)
	}
	base, baseOwned := f.bulkMemory0Base(maskOf(dst, pat))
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
func (f *zT1Body) memoryCopyConst(n int, dstMemory, srcMemory uint32) {
	f.materializePendingLoads()
	if f.emitFixedBulkCopy(n, dstMemory, srcMemory) {
		return
	}
	f.erase(f.s.back()) // n (const)
	srcMinimum := f.minimumMemoryAccess(srcMemory, 0, n)
	src, srcOwned := f.materializeRead(f.popValue())
	src, srcOwned = f.avoidRCXForDeferredBelow(src, srcOwned)
	f.pinned = f.pinned.add(src)
	dstMinimum := f.minimumMemoryAccess(dstMemory, 0, n)
	dst, dstOwned := f.materializeRead(f.popValue())
	f.pinned = f.pinned.add(dst)
	if !f.memoryAddr64(dstMemory) {
		f.a.MovRegReg32(dst, dst)
	}
	if !f.memoryAddr64(srcMemory) {
		f.a.MovRegReg32(src, src)
	}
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
	base, baseOwned := f.bulkMemory0Base(maskOf(src, dst))
	if n > 32 || n >= 16 && buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkCopyVector) {
		// 16..64 bytes: SSE 16-byte load-all-then-store-all. At most four XMM
		// registers, so the load-all footprint stays in the float pool (the GP
		// 8-byte form would need five-to-eight registers). Overlap-safe (memmove
		// semantics) because every load precedes every store.
		if !f.emitBulkCopyChunks(n, base, src, dst, 0, 0) {
			var chunkBuf [4][2]int
			chunks := bulkChunks16(n, &chunkBuf)
			var xregBuf [4]Reg
			xregs := xregBuf[:len(chunks)]
			var favoid regMask
			for i, c := range chunks {
				x := f.allocFReg(favoid)
				f.mov128LoadIdx(x, base, src, int32(c[0]))
				xregs[i] = x
				favoid = favoid.add(x)
			}
			for i, c := range chunks {
				f.mov128StoreIdx(base, dst, xregs[i], int32(c[0]))
				f.releaseF(xregs[i])
			}
		}
		if baseOwned {
			f.release(base)
		}
		f.pinned = f.pinned.remove(src)
		f.pinned = f.pinned.remove(dst)
		if srcOwned {
			f.release(src)
		}
		if dstOwned {
			f.release(dst)
		}
		return
	}
	var chunkBuf [8][2]int
	chunks := bulkChunks(n, &chunkBuf)
	var regBuf [8]Reg
	regs := regBuf[:len(chunks)]
	avoid := maskOf(src, dst, base)
	for i, c := range chunks {
		r := f.allocReg(avoid)
		f.a.LoadIdx(r, base, src, int32(c[0]), c[1], false, c[1] == 8)
		regs[i] = r
		avoid = avoid.add(r)
	}
	for i, c := range chunks {
		f.a.StoreIdx(base, dst, regs[i], int32(c[0]), c[1])
		f.release(regs[i])
	}
	if baseOwned {
		f.release(base)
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

// memoryShared selects the live shared extent instead of an instance directory snapshot.
func (f *zT1Fn) memoryShared(memoryIndex uint32) bool {
	if memoryIndex == 0 {
		return f.threadedMemory0
	}
	mt, ok := f.memoryType(memoryIndex)
	return ok && mt.Shared
}

var memoryMinimumBoundsEnabled = true
var teeMinimumRangeEnabled = true

func (f *zT1Body) minimumMemoryAccess(memoryIndex uint32, offset uint64, size int) bool {
	if !f.opt(optMemoryMinimumBounds) {
		return false
	}
	mt, ok := f.memoryType(memoryIndex)
	if !ok || !shared.ProvenMinimumAccess(mt, 0, offset, size) {
		return false
	}
	e := f.s.back()
	maximum, _ := f.s.unsignedAddressMaximum(e, mt.Limits.Addr64, 32)
	if !mt.Limits.Addr64 && f.minBoundLocal != 0 && e != nil {
		if e.isValue() && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.aux+1 == f.minBoundLocal {
			maximum = uint64(f.minBoundMaximum)
		}
	}
	return shared.ProvenMinimumAccess(mt, maximum, offset, size)
}

// The transient expression tree needs no new facts or per-local storage. A
// fixed node budget bounds recursive work; unknown expressions use the full
// unsigned domain. Address lowering still evaluates every source operation.
func (s *stack) unsignedAddressMaximum(e *elem, wide bool, budget int) (uint64, int) {
	limit := uint64(^uint32(0))
	typ := mtI32
	if wide {
		limit = ^uint64(0)
		typ = mtI64
	}
	if e == nil || budget <= 0 || e.st.typ != typ {
		return limit, budget
	}
	budget--
	if e.elemKind() == ekValue {
		if e.st.kind == stConst {
			value := uint64(e.st.cval)
			if !wide {
				value = uint64(uint32(value))
			}
			return value, budget
		}
		return limit, budget
	}
	if e.elemKind() != ekDeferred {
		return limit, budget
	}
	op := e.deferredOp()
	switch op {
	case opAdd, opAnd, opOr, opXor, opMul, opShl, opShrU:
	default:
		return limit, budget
	}
	left, right := s.child0(e), s.child1(e)
	a, budget := s.unsignedAddressMaximum(left, wide, budget)
	b, budget := s.unsignedAddressMaximum(right, wide, budget)
	constant := uint64(0)
	known := right != nil && right.elemKind() == ekValue && right.st.kind == stConst && right.st.typ == typ
	if known {
		constant = uint64(right.st.cval)
	}
	return shared.UnsignedOperationMaximum(shared.IntOp(op), a, b, constant, known, wide), budget
}

var modularLoadGroupEnabled = true

// modularLoadAddress recognizes wrapping i32 source arithmetic, not the
// widened memory immediate. The bounded group currently covers word loads.
func (s *stack) modularLoadAddress(e *elem) (local uint32, displacement uint8, ok bool) {
	if e != nil && e.isValue() && (e.st.kind == stLocalReg || e.st.kind == stLocalRef) && e.st.typ == mtI32 {
		return e.st.aux, 0, true
	}
	if e == nil || !e.isDeferred() || e.deferredOp() != opAdd || e.valueType() != mtI32 {
		return
	}
	a, b := s.child0(e), s.child1(e)
	if a.isValue() && a.st.kind == stConst {
		a, b = b, a
	}
	if !a.isValue() || (a.st.kind != stLocalReg && a.st.kind != stLocalRef) ||
		!b.isValue() || b.st.kind != stConst || b.st.typ != mtI32 {
		return
	}
	v := uint32(b.st.cval)
	if v >= 256 || v&3 != 0 {
		return
	}
	return a.st.aux, uint8(v), true
}

type modularLoadGroup struct {
	local            uint32
	first, low, high uint8
	valid, covered   bool
}

// scanModularLoadGroup looks only through effects that cannot mutate memory or
// trap except for plain loads. It proves a dense set of adjacent word accesses
// using the same unchanged local, with a strict per-function scan budget.
func (f *zT1Body) scanModularLoadGroup(r *wasm.Reader, local uint32, first uint8) modularLoadGroup {
	const limit = 192
	scan := *r
	mask := uint64(1) << (first / 4)
	stage := uint8(0)
	var candidate uint32
	for n := 0; n < limit && f.boundsScanWork < maxFunctionRangeOps && scan.HasNext(); n++ {
		// Sparse probes rarely amortize their setup; stop before scanning a long
		// unrelated expression unless another matching load appears nearby.
		if n == 24 && bits.OnesCount64(mask) < 2 {
			return modularLoadGroup{}
		}
		f.boundsScanWork++
		op, err := scan.Byte()
		if err != nil {
			break
		}
		switch {
		case op == 0x20:
			x, err := scan.U32()
			if err != nil {
				return modularLoadGroup{}
			}
			if uint64(x)+uint64(f.localBase) == uint64(local) {
				if stage == 4 {
					stage = 2 // constant, local, add
				} else {
					stage = 1
				}
			} else {
				stage = 0
			}
		case op == 0x21 || op == 0x22:
			x, err := scan.U32()
			if err != nil || uint64(x)+uint64(f.localBase) == uint64(local) {
				return finishModularLoadGroup(local, first, mask)
			}
			stage = 0
		case op == 0x41:
			v, err := scan.I32()
			if err != nil {
				return modularLoadGroup{}
			}
			if uint32(v) < 256 && uint32(v)&3 == 0 {
				candidate = uint32(v)
				if stage == 1 {
					stage = 2 // local, constant, add
				} else {
					stage = 4
				}
			} else {
				stage = 0
			}
		case op == 0x6a:
			if stage == 2 {
				stage = 3
			} else {
				stage = 0
			}
		case op >= 0x28 && op <= 0x35:
			align, err := scan.U32()
			if err != nil {
				return modularLoadGroup{}
			}
			mem := uint32(0)
			if align >= 64 && align < 128 {
				mem, err = scan.U32()
				if err != nil {
					return modularLoadGroup{}
				}
			}
			off, err := scan.U32()
			if err != nil || mem != 0 {
				return finishModularLoadGroup(local, first, mask)
			}
			if op == 0x28 && off == 0 && (stage == 1 || stage == 3) {
				if stage == 1 {
					candidate = 0
				}
				mask |= uint64(1) << (candidate / 4)
			}
			stage = 0
		case op == 0x01 || op == 0x1a || op == 0x1b,
			op >= 0x45 && op <= 0x6c, op >= 0x71 && op <= 0x7e,
			op >= 0x83 && op <= 0x8a, op == 0xa7 || op == 0xac || op == 0xad:
			stage = 0
		case op == 0x42:
			if skipImmediates(&scan, op) != nil {
				return modularLoadGroup{}
			}
			stage = 0
		default:
			return finishModularLoadGroup(local, first, mask)
		}
	}
	return finishModularLoadGroup(local, first, mask)
}

func finishModularLoadGroup(local uint32, first uint8, mask uint64) modularLoadGroup {
	// Setup needs several checks to amortize; short groups keep the scalar checks.
	if bits.OnesCount64(mask) < 5 {
		return modularLoadGroup{}
	}
	lo, hi := bits.TrailingZeros64(mask), bits.Len64(mask)-1
	// Dense means that if the sequence crosses 2^32, one access ends in the
	// final four bytes of memory; this makes the wrap case exactly testable.
	count := hi - lo + 1
	if count == 64 && mask != ^uint64(0) || count < 64 && mask>>lo != (uint64(1)<<count)-1 {
		return modularLoadGroup{}
	}
	return modularLoadGroup{local: local, first: first, low: uint8(lo * 4), high: uint8(hi * 4), valid: true}
}

func (f *zT1Body) modularLoadGroupCovers(local uint32, displacement uint8) bool {
	if f.boundsCertSources&boundsCertSourceBit(3, local) == 0 {
		return false
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == 3 && c.idx == local {
			lo, hi := uint8(c.extent), uint8(uint32(c.extent)>>8)
			return displacement >= lo && displacement <= hi && (displacement-lo)&3 == 0
		}
	}
	return false
}

func (f *zT1Body) addModularLoadGroup(g modularLoadGroup) {
	f.boundsCertSources |= boundsCertSourceBit(3, g.local)
	slot := -1
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == 3 && c.idx == g.local {
			slot = i
			break
		}
		if slot < 0 && c.kind == 0 {
			slot = i
		}
	}
	if slot < 0 {
		slot = int(f.nextBoundsCert) % len(f.boundsCerts)
		f.nextBoundsCert++
	}
	f.boundsCerts[slot] = boundsCert{kind: 3, idx: g.local, extent: int32(g.low) | int32(g.high)<<8}
}

// checkModularLoadGroup tests the exact set of adjacent word accesses. With no
// dynamic wrap, the highest word suffices. If the sequence wraps, a valid set
// requires full 4-GiB memory and word-aligned addresses; otherwise a member of
// the dense set traps. No source state or memory is changed by this check.
func (f *zT1Body) checkModularLoadGroup(ea Reg, g modularLoadGroup) {
	f.pinned = f.pinned.add(ea)
	low := f.allocReg(0)
	f.a.MovRegReg32(low, ea)
	if delta := int32(g.low) - int32(g.first); delta != 0 {
		f.a.AluRI(0, low, delta, false)
	}
	high := f.allocReg(maskOf(low))
	limit := f.allocReg(maskOf(low, high))
	f.a.LeaDisp(high, low, int32(g.high-g.low)+4)
	// The common case needs no explicit 4-GiB test: if the widened end is
	// within memory, none of the grouped dynamic addresses wrapped.
	f.a.Cmp64(high, f.memSizeReg)
	done := f.a.JccPlaceholder(condBE)
	f.a.MovImm64(limit, 1<<32)
	f.a.Cmp64(f.memSizeReg, limit)
	f.trapIf(condNE, trapMemOOB)
	f.a.AluRI(5, high, 4, true)
	f.a.Cmp64(high, limit)
	f.trapIf(condB, trapMemOOB)
	f.a.TestImm(low, 3, false)
	f.trapIf(condNE, trapMemOOB)
	f.a.PatchRel32(done, f.a.Len())
	f.release(limit)
	f.release(high)
	f.release(low)
	f.pinned = f.pinned.remove(ea)
	f.stats.peep("modular-load-group")
}
