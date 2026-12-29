// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"errors"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
	"runtime"
)

func frameForwardOpcode(op byte) bool {
	return frameForwardOpcodes[op>>6]>>(op&63)&1 != 0
}

func (f *zT1Fn) linearMemoryPage(disp int32) (Reg, int32) {
	if f.opt(optLoopMemoryBase) && disp >= 0x1000 {
		page := int64(disp &^ 0xfff)
		for i := 0; i < int(f.iconstN); i++ {
			c := f.iconsts[i]
			if c.address && c.bits == page {
				f.stats.peep("loop-memory-base-hit")
				return c.reg, disp & 0xfff
			}
		}
	}
	return linMemReg, disp
}

func (f *zT1Fn) loadLinearIdx(dst, index Reg, disp int32, size int, signed, wide bool) {
	base, disp := f.linearMemoryPage(disp)
	f.a.LoadIdx(dst, base, index, disp, size, signed, wide)
}

func (f *zT1Body) storeLinearIdx(index, value Reg, disp int32, size int) {
	base, disp := f.linearMemoryPage(disp)
	f.a.StoreIdx(base, index, value, disp, size)
}

// Settle only byte-check padding before optional generated loop prefixes.
// The ordinary phase padding may contain unrelated removals, whose established
// placement remains unchanged. This runs before either fast or scalar backedge.
func (f *zT1Body) settleByteBoundsPhase() {
	if !directByteBoundsAlignEnabled {
		return
	}
	for range f.byteBoundsPhaseWords {
		f.a.Nop()
	}
	f.phasePadWords -= int(f.byteBoundsPhaseWords)
	f.byteBoundsPhaseWords = 0
}

// emitTrap writes the logical Wasm PC from X17 and the function index argument,
// then writes the trap code to the trap buffer (via [linMem-offTrapCellPtr]) and
// unwinds the
// ENTIRE native call tree in one jump: it restores SP to the entry SP the
// trampoline recorded at [linMem-offTrapStackReentry] and RETs straight back into
// enterNative (WARP's handler-jump model). This is what lets callers skip the
// per-call "load *trap; test; branch" check — a trap never returns through an
// intermediate frame. Terminal, so it may freely clobber the call scratch (and SP
// last).
func (f *zT1Fn) emitTrapRecord(code, function uint32) {
	f.ld64(X9, linMemReg, -int32(offTrapCellPtr)) // X9 = &trapCell
	f.a.MovImm64(X16, uint64(function+1))
	f.st32(X9, 16, X16)
	f.st32(X9, 20, X17)
	if code == 0 {
		f.st32(X9, 0, ZR)
	} else {
		f.a.MovImm64(X16, uint64(uint32(code)))
		f.st32(X9, 0, X16) // *trapCell = code
	}
}

func (f *zT1Fn) emitTrapUnwind() {
	// AArch64 has no return address on the stack: BL wrote it into LR, which a
	// trap deep in the wasm call tree may have clobbered. The trampoline records
	// both the foreign-stack save-area SP and the continuation PC in basedata, so
	// the cold trap path can jump straight to the shared enterNative/resumeNative
	// epilogue like amd64's handler-jump model.
	f.ld64(X16, linMemReg, -int32(offTrapStackReentry)) // X16 = foreign-stack save area
	f.ld64(LR, linMemReg, -int32(offTrapHandlerPtr))    // LR = trampoline continuation PC
	f.a.AddImm64(SP, X16, 0)                            // MOV SP, X16 (restore entry SP)
	f.a.Ret()
}

// emitInterruptCheck polls the invocation trap cell at bounded native safe
// points. A context watcher writes TrapInterrupted there; the ordinary cold trap
// path then unwinds the complete wasm call tree.
func (f *zT1Fn) emitInterruptCheck(preserveLayout bool) {
	if !f.interruptible {
		return
	}
	start := f.a.Len()
	cell := X16
	if f.trapCellReg != regNone {
		cell = f.trapCellReg
	} else {
		f.ld64(cell, linMemReg, -int32(offTrapCellPtr))
	}
	f.ld32(X17, cell, 0)
	f.trapIfZero(X17, false, false, trapInterrupted)
	if preserveLayout && f.trapCellReg != regNone {
		// Keep the following loop body at the same address as the uncached form.
		// Replacing the dependent pointer load with a NOP isolates the latency win
		// from fetch-block phase changes in unrelated functions.
		f.a.Nop()
	}
	if preserveLayout && !f.a.ReserveBranch19 && f.a.Len()-start != loopInterruptCheckBytes {
		panic("arm64: unexpected loop interrupt check size")
	}
}

// trapIf records a conditional branch to this function's shared trap stub for
// `code` (emitted once, after the body, by emitTrapStubs). Checks branch TO the
// cold stub on failure, so the hot path falls through — instead of jumping over
// an inline trap block at every site (better I-cache, not-taken hot branches, one
// stub per trap code instead of one block per check).
func (f *zT1Fn) trapIf(cc Cond, code uint32) {
	before := f.a.Len()
	if code == trapMemOOB {
		f.stats.addBoundsCheck() // inline linear-memory OOB check (P6 elides these)
	}
	// A B.cond site (imm19, ±1 MiB); bit0 of the site offset is 0 (4-aligned), so
	// emitTrapStubs uses it to tag Bcond vs Branch patch ranges (§6.2).
	sc := f.scratchState()
	sc.appendTrapSite(code, f.trapSite(f.a.Bcond(cc)))
	if profileEnabled && code == trapMemOOB {
		f.recordProfileCodeSite(before, "memory-bounds-branch")
	}
}

func (sc *scratch) appendTrapSite(code uint32, site trapSite) {
	sites := sc.trapSites[code]
	if len(sites) == cap(sites) && len(sites) >= 256 && len(sites) < nativeTrapSiteCapacity && code == trapMemOOB && sc.mappedOperands && sc.trapArena == nil {
		// Large bodies can retain multiple generations of these pointer-free
		// records in TinyGo's heap. Reserve their native capacity lazily.
		if arena := newOperandArena(); arena != nil {
			native := arena.trapSiteStorage()
			copy(native, sites)
			sites = native[:len(sites)]
			sc.trapArena = arena
		}
	}
	sc.trapSites[code] = append(sites, site)
}

func (f *zT1Fn) trapSite(branch int) trapSite {
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.recordProfileTrap(branch)
	}
	return trapSite{branch: compactTrapBranch(branch), function: f.traceFuncIdx, pc: f.wasmPC}
}

func compactTrapBranch(branch int) uint32 {
	if branch < 0 || uint64(branch) > uint64(^uint32(0)) {
		panic("arm64: trap branch offset exceeds 32-bit function domain")
	}
	return uint32(branch)
}

// Entry checks precede pin initialization. Reload value pins only on those cold
// edges, before the common trap exit persists them.
func (f *zT1Fn) prepareEntryTrapPins() {
	needed := false
	for _, global := range f.globalPinIndices[:f.nGlobalPins] {
		g := int(global)
		needed = needed || (!f.isModuleGlobal(g) && globalRegIsDirty(f.globalReg[g]))
	}
	if !needed {
		return
	}
	for _, code := range [...]uint32{trapStackFence, trapInterrupted} {
		sites := f.scratchState().trapSites[code]
		for i := range sites {
			if int(sites[i].branch&^1) >= f.entryTrapEnd {
				break
			}
			if sites[i].branch&1 != 0 {
				f.patchBranch26(int(sites[i].branch&^1), f.a.Len())
			} else {
				f.patchBranch19(int(sites[i].branch), f.a.Len())
			}
			f.derivePinnedGlobals()
			sites[i].branch = compactTrapBranch(f.a.Branch()) | 1
		}
	}
}

// emitTrapStubs emits one trap stub per trap code used by this function and
// patches every recorded site to it. Called once, after the epilogue.
func (f *zT1Fn) emitTrapStubs() {
	if regallocCheckEnabled || diagnosticsEnabled && f.stats != nil {
		var savedGPWrites regallocWriteMask
		if regallocCheckEnabled {
			savedGPWrites = f.checkTerminalWrites()
		}
		defer f.finishTrapStubs(savedGPWrites, f.a.Len())
	}
	f.prepareEntryTrapPins()
	compact := f.policy.CompactNative
	groups := 0
	if compact {
		for code := uint32(1); code <= trapAtomicUnaligned; code++ {
			sites := f.scratchState().trapSites[code]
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
	}
	// A group emits at most three four-word MOV immediates plus one B. Keep every
	// group-to-tail transfer inside B's signed imm26 range; otherwise retain the
	// established local-record/shared-unwind path.
	sharedBodyInRange := int64(f.a.Len())+int64(groups)*52+64 < 128<<20
	if f.opt(optSharedTrapBody) && compact && groups >= 2 && sharedBodyInRange {
		f.emitSharedTrapStubs()
		f.stats.peep("shared-trap-body")
		return
	}
	// Two 16-byte unwind tails cost 32 bytes. Two B sites plus one tail cost 24,
	// and the extra branch is confined to a terminal cold path.
	shareUnwind := compact && groups >= 2
	sharedUnwind := -1
	sharedTails := 0
	if shareUnwind {
		// The epilogue precedes this cold region, so normal execution cannot fall
		// through into the island. Emit it first and patch each later B backward;
		// this needs no per-function branch-site allocation.
		sharedUnwind = f.a.Len()
		f.emitTrapUnwind()
	}
	for code := uint32(1); code <= trapAtomicUnaligned; code++ { // deterministic order
		sites := f.scratchState().trapSites[code]
		if len(sites) == 0 {
			continue
		}
		f.stats.addTrapStub()
		// Inlining can interleave sites attributed to many source functions. Sort
		// once so grouping and patching are linear instead of repeatedly rescanning
		// the complete site list for every distinct function.
		sortTrapSitesByFunction(sites)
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
				f.a.MovImm64(X17, uint64(first.pc))
				commonJump = f.a.Branch()
				if first.branch&1 != 0 {
					f.patchBranch26(int(first.branch&^1), pos)
				} else {
					f.patchBranch19(int(first.branch), pos)
				}
			}
			common := f.a.Len()
			if len(group) != 1 {
				f.a.MovImm64(X17, uint64(^uint32(0)))
				for _, site := range group {
					if site.branch&1 != 0 {
						f.patchBranch26(int(site.branch&^1), common)
					} else {
						f.patchBranch19(int(site.branch), common)
					}
				}
			}
			f.storeGlobalPins(X16, true)
			f.emitTrapRecord(code, first.function)
			if shareUnwind {
				site := f.a.Branch()
				if !f.a.PatchBranch26(site, sharedUnwind) {
					// A pathological >128 MiB function remains correct: discard the
					// just-emitted B and retain this group's local unwind.
					if profileEnabled && f.stats != nil && f.stats.RecordSources {
						f.rewindProfileEmission(site)
					}
					f.truncateNativeCode(site)
					f.emitTrapUnwind()
				} else {
					sharedTails++
				}
			} else {
				f.emitTrapUnwind()
			}
			if commonJump >= 0 {
				f.patchBranch26(commonJump, common)
			}
			start = end
		}
	}
	if sharedTails != 0 {
		f.stats.peepN("cold-trap-unwind-share", sharedTails-1)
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
// bounds check (unless guard permits elision), and returns the register
// holding the effective offset plus the displacement to fold into the access.
// aliasPinned lets a pinned-local address be used in place (no copy) — only
// valid for immediate stores and loads that publish a tracked borrowed memRef;
// eaOwned reports whether the caller must release ea. Passing guard=false
// requires a full-access bounds proof even in a guard-page function.
func (f *zT1Body) memAddr(off uint64, size int, aliasPinned bool, rangeExtent int32, guard bool) (ea Reg, eaOwned bool, borrow int, disp int32) {
	ea, eaOwned, borrow, disp, _ = f.memAddrMode(off, size, aliasPinned, rangeExtent, guard, false)
	return
}

// memAddrMode optionally leaves an otherwise noncanonical memory32 index in
// its W-register form when the eventual load can encode UXTW itself.
// Explicit bounds arithmetic still receives the canonical 64-bit value.
func (f *zT1Body) memAddrMode(off uint64, size int, aliasPinned bool, rangeExtent int32, guard, allowUXTW bool) (ea Reg, eaOwned bool, borrow int, disp int32, uxtw bool) {
	if !guard && f.boundsFacts && f.staticallyInBounds(off, size) {
		guard = true
		f.stats.peep("static-bounds-elide")
	}
	minimumAccess := !guard && !f.memoryAddr64(0) && f.minimumMemoryAccess(0, off, size)
	f.materializePendingTraps()
	if f.memoryAddr64(0) {
		ea, eaOwned, borrow, disp = f.memAddr64(off, size)
		return ea, eaOwned, borrow, disp, false
	}
	off32 := uint32(off)
	addressPins := f.pinned
	affineKind, affineIdx, affineBias := f.affineMemoryBoundsSource(f.s.back())
	addressScope := f.shiftedALUAddress
	f.shiftedALUAddress = true
	var e *elem
	addressLoan := false
	if f.opt(optRegionalMemoryRead) && len(f.intervalLast) != 0 && aliasPinned && int64(off32)+int64(size) <= 0x7fffffff {
		e, addressLoan = f.popRegionalMemoryAddress()
	} else {
		e = f.popValue()
	}
	f.shiftedALUAddress = addressScope
	// Do not infer this from the Wasm i32 type alone: serialized parameters and
	// other external carriers may have non-canonical upper bits. Constants are
	// materialized with a W-register move; the fact is set only by producers
	// whose AArch64 lowering also writes a W register and survives exact-value
	// moves and spills.
	upper32Zero := e.st.kind == stConst ||
		f.opt(optValueFacts) && e.st.valueFacts().has(factUpper32Zero)
	// Bounds-certificate source: the address's stable value carrier (a local or
	// global index), captured before materialization. A temp/computed base has no
	// stable key. See boundsCertMeasure.
	bcKind, bcIdx, bcBias := affineKind, affineIdx, affineBias
	switch e.st.kind {
	case stLocalReg, stLocalRef:
		bcKind, bcIdx = 1, uint32(e.st.aux)
	case stGlobReg:
		bcKind, bcIdx = 2, uint32(e.st.aux)
	case stReg:
		if local, ok := f.teeAddressLocal(e); ok {
			bcKind, bcIdx = 1, local
		}
	}
	disp = 0
	borrow = -1
	leaDisp := int32(size)
	needAdd := int64(off32)+int64(size) > 0x7FFFFFFF && off32 != 0
	canFoldUXTW := allowUXTW && f.opt(optUXTWAdd) && (guard || minimumAccess) && !needAdd
	// Borrowed pinned locals are tracked by local index; borrowed pinned globals
	// (when upper32Zero or UXTW-folded) are consumed immediately by the caller
	// rather than deferred across a later global.set.
	canAliasGlobal := e.st.kind == stGlobReg && (upper32Zero || canFoldUXTW)
	if aliasPinned && !needAdd && (e.st.kind != stGlobReg || canAliasGlobal) {
		ea, eaOwned = f.materializeRead(e) // pinned local or global read in place
		if !eaOwned && e.st.kind == stLocalReg {
			borrow = e.st.index()
		}
	} else {
		ea, eaOwned = f.materialize(e), true
	}
	// ABI slots are 64-bit words; memory32 consumes only the low i32 bits. Skip
	// the canonicalization when the producer already guarantees a zero upper
	// half (notably every ARM64-backed Wasm i32 local).
	if !upper32Zero {
		if canFoldUXTW {
			uxtw = true
			f.stats.peep("memory-load-index-uxtw")
			// Keep following function entry addresses stable for direct A/B code
			// comparisons while moving the removed hot word to the cold tail.
			f.phasePadWords++
		} else if regallocCheckEnabled {
			f.checkZeroExtendMemAddr(ea)
		} else {
			f.a.MovReg32(ea, ea)
		}
	} else {
		if f.loadDefinedAddressLocal(e) {
			f.stats.peep("memory-address-canonical-load")
		}
		f.stats.peep("memory-address-zext-elim")
		// Keep later function entry addresses stable: move the removed hot word
		// to this function's cold tail rather than shifting the module layout.
		f.phasePadWords++
	}
	if int64(off32)+int64(size) <= 0x7FFFFFFF {
		disp = int32(off32)
		leaDisp = int32(off32) + int32(size)
	} else if off32 != 0 {
		// The adjusted address has no certificate for the original base.
		bcKind, rangeExtent, bcBias = 0, 0, 0
		t := f.allocReg(maskOf(ea))
		f.a.MovImm64(t, uint64(off32))
		f.a.Add64(ea, ea, t)
		f.release(t)
	}

	if guard || minimumAccess {
		if minimumAccess {
			f.stats.peep("memory-min-bounds")
		}
		if addressLoan {
			f.pinned = addressPins
		}
		return ea, eaOwned, borrow, disp, uxtw
	}
	// P6.1 straight-line bounds-check elision: skip the check when a prior
	// same-source check in this straight-line region already proved this access
	// in-bounds. Sound because linear memory only grows and the certificate is
	// dropped at every flush/flushBelow (all calls + control joins), memory.grow,
	// and a set of the certified source — so the proving check dominates this one
	// on every path. WAGO_NO_BOUNDS_FACTS=1 forces every check (A/B + kill switch).
	lookupExtent := int64(leaDisp) + int64(bcBias)
	if lookupExtent > 0x7fffffff {
		bcKind, bcBias = 0, 0
		lookupExtent = int64(leaDisp)
	}
	if f.boundsFacts && f.boundsCertCovers(bcKind, bcIdx, int32(lookupExtent)) {
		if bcBias != 0 {
			f.affineBoundsLayout = true
		}
		f.stats.addBoundsElidable()
		if addressLoan {
			f.pinned = addressPins
		}
		return ea, eaOwned, borrow, disp, uxtw
	}
	if rangeExtent > leaDisp {
		leaDisp = rangeExtent
	}
	baseExtent := int64(leaDisp) + int64(bcBias)
	if baseExtent > 0x7fffffff {
		bcKind, bcBias = 0, 0
		baseExtent = int64(leaDisp)
	}
	certificateExtent := f.alignedAddressExtent(bcKind, bcIdx, int32(baseExtent))
	if certificateExtent > int32(baseExtent) {
		f.stats.peep("aligned-bounds-certificate")
	}
	f.boundsCertUpdate(bcKind, bcIdx, certificateExtent)
	if diagnosticsEnabled && f.stats != nil {
		if bcKind != 0 && f.inLoop() {
			f.stats.addBoundsInLoop()
		}
		if f.boundsHoistable(bcKind, bcIdx) {
			f.stats.addBoundsHoistable()
		}
	}
	f.pinned = f.pinned.add(ea)
	if f.memLimitReg != regNone && leaDisp == f.memLimitExtent {
		f.cmpRR(ea, f.memLimitReg, true)
		f.stats.peep("common-bounds-limit-hit")
		f.trapIf(condA, trapMemOOB)
		// Preserve later function entry addresses: relocate the removed hot ADD to
		// this function's cold tail instead of shifting the rest of the module.
		f.phasePadWords++
		f.pinned = f.pinned.remove(ea)
		if addressLoan {
			f.pinned = addressPins
		}
		return ea, eaOwned, borrow, disp, uxtw
	}
	// A one-byte extent is in bounds exactly when its canonical effective
	// address is below the byte length, including zero-length memory. Memory32
	// address/offset addition above is widened and cannot overflow uint64.
	directByte := directByteBoundsEnabled && leaDisp == 1
	t := ea
	if !directByte {
		t = f.allocReg(0)
		f.leaDisp(t, ea, leaDisp, true) // t = ea + off + size
	}
	if f.memSizeReg != regNone {
		f.cmpRR(t, f.memSizeReg, true) // memBytes lives in a register (WARP REGS::memSize)
	} else {
		mb := f.allocReg(maskOf(t))
		f.ld64(mb, linMemReg, -int32(bdCurBytes)) // memory size in bytes
		f.cmpRR(t, mb, true)
		f.release(mb)
	}
	if directByte {
		f.trapIf(condAE, trapMemOOB) // out of bounds when ea >= memBytes
		f.stats.peep("direct-byte-bounds")
		// Account for the removed ADD, including generated native prefixes
		// emitted before the next original source-loop header.
		f.phasePadWords++
		f.byteBoundsPhaseWords++
	} else {
		f.trapIf(condA, trapMemOOB) // ea+off+size > memBytes
		f.release(t)
	}
	f.pinned = f.pinned.remove(ea)
	if addressLoan {
		f.pinned = addressPins
	}
	return ea, eaOwned, borrow, disp, uxtw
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

func (f *zT1Body) loadDefinedAddressLocal(e *elem) bool {
	return e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stLocalRef) &&
		e.st.aux < 64 && f.loadDefinedLocals&(uint64(1)<<e.st.aux) != 0
}

// invalidateBoundsCert drops every straight-line bounds certificate.
func (f *zT1Body) invalidateBoundsCert() {
	if !f.boundsCertsActive {
		return
	}
	for i := range f.boundsCerts {
		f.boundsCerts[i] = boundsCert{}
	}
	f.nextBoundsCert = 0
	f.boundsCertsActive = false
}

// invalidateBoundsCertFor drops only the proof whose address source changed.
func (f *zT1Body) invalidateBoundsCertFor(kind uint8, idx uint32) {
	if !f.boundsCertsActive {
		return
	}
	for i := range f.boundsCerts {
		c := &f.boundsCerts[i]
		if c.kind == kind && c.idx == idx {
			*c = boundsCert{}
		}
	}
}

// loadRangeExtent shares the read-only span proof between integer and floating loads.
func (f *zT1Body) loadRangeExtent(r *wasm.Reader, off uint64, size int) int32 {
	rangeExtent := int32(0)
	if f.boundsFacts && !f.guardMode && !f.threadedMemory0 && !f.memoryAddr64(0) && int64(off)+int64(size) <= 0x7fffffff {
		if top := f.s.back(); top != nil && top.elemKind() == ekValue {
			kind, idx := boundsSource(top.st)
			currentExtent := int32(off) + int32(size)
			if kind != 0 && !f.boundsCertCovers(kind, idx, currentExtent) {
				rangeExtent = f.straightLineLoadExtent(r, kind, idx, currentExtent)
			}
		}
	}
	return rangeExtent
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
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size, true)
		out := f.allocReg(maskOf(base, ea))
		f.a.LoadIdx(out, base, ea, disp, size, signed, wide)
		f.release(base)
		f.release(ea)
		if wide {
			f.pushReg(out, mtI64)
		} else {
			f.pushReg(out, mtI32)
		}
		return nil
	}
	if !f.memoryAddr64(0) && f.forwardStoredLoad(off, size, signed, wide) {
		return nil
	}
	f.invalidateStoreForward()
	rangeExtent := f.loadRangeExtent(r, off, size)
	// The address may read a pinned local's register in place (WARP
	// liftToRegInPlace): the deferred load records the borrow so a local.set of
	// that local realizes the load first, and consumers neither write nor
	// release the register.
	addrLocal, addrOK := localAddressKey(f.s.back())
	seedIndexedBase := false
	if addrOK && size == 4 && !signed && !wide && f.opt(optIndexedBaseReuse) {
		scan := *r
		if op, scanErr := scan.Byte(); scanErr == nil && op == 0x6a { // i32.add
			if op, scanErr = scan.Byte(); scanErr == nil && op == 0x21 { // local.set accumulator
				setLocal, setErr := scan.U32()
				if setErr == nil && int(setLocal)+f.localBase != addrLocal {
					if op, scanErr = scan.Byte(); scanErr == nil && op == 0x20 { // local.get same address
						getLocal, getErr := scan.U32()
						if getErr == nil && int(getLocal)+f.localBase == addrLocal {
							if op, scanErr = scan.Byte(); scanErr == nil && op == 0x28 { // i32.load
								memory2, off2, argErr := f.readMemArg(&scan)
								seedIndexedBase = argErr == nil && memory2 == 0 && off2 == off+4
							}
						}
					}
				}
			}
		}
	}
	aliasLocal := -1
	if addrOK {
		aliasLocal = addrLocal
	}
	ea, eaOwned, borrow, disp, uxtw := f.memAddrMode(off, size, true, rangeExtent, f.guardMode, true)
	if seedIndexedBase && borrow == addrLocal && disp >= 0 && disp%4 == 0 && disp/4 <= 4095 {
		if uxtw {
			f.a.AddExtUXTW(X16, linMemReg, ea)
		} else {
			f.a.AddShifted(X16, linMemReg, ea, 0, false)
		}
		out := f.allocReg(maskOf(ea))
		if f.a.Load32(out, X16, uint32(disp)) {
			if eaOwned {
				f.release(ea)
			}
			value := f.pushReg(out, mtI32)
			value.st.setValueFacts(factUpper32Zero)
			f.stats.peep("indexed-base-seed")
			return nil
		}
		f.release(out)
	}
	// Keep explicitly checked deferred loads independent. Their address
	// checks and operands can span intervening register allocations.
	if f.guardMode && f.opt(optLoadPair) && !uxtw && !f.memoryAddr64(0) && !f.threadedMemory0 && !signed &&
		(size == 4 && !wide || size == 8 && wide) && addrOK {
		if first := f.s.back(); first != nil && first.elemKind() == ekValue && first.st.kind == stMemRef &&
			!first.st.memUXTW() &&
			first.st.memAliasLocal() == addrLocal && first.st.memSize() == size &&
			!first.st.memSigned() && first.st.typ.is64() == wide &&
			disp == first.st.memDisp()+int32(size) {
			avoid := maskOf(first.st.reg, ea)
			dst := first.st.reg
			if first.st.memBorrow() >= 0 {
				dst = f.allocReg(avoid)
				avoid = avoid.add(dst)
			}
			dst2 := ea
			if !eaOwned || dst2 == dst {
				dst2 = f.allocReg(avoid)
			}
			if regallocCheckEnabled {
				f.checkConsumeMemRef(first)
			}
			if f.a.LoadPairIdx(dst, dst2, linMemReg, ea, first.st.memDisp(), size) {
				if first.st.memBorrow() < 0 && first.st.reg != dst {
					f.release(first.st.reg)
				}
				if eaOwned && ea != dst2 && ea != dst {
					f.release(ea)
				}
				f.occupy(first, dst)
				second := f.pushReg(dst2, first.st.typ)
				if f.opt(optValueFacts) && !wide {
					second.st.setValueFacts(factUpper32Zero)
				}
				f.stats.peep("load-pair")
				return nil
			}
			if regallocCheckEnabled {
				// A rejected pair emitted nothing; the first load is still pending.
				f.checkTrackMemRef(first)
			}
			if first.st.memBorrow() >= 0 {
				f.release(dst)
			}
			if !eaOwned || ea == dst {
				f.release(dst2)
			}
		}
	}
	if !eaOwned && borrow < 0 {
		// Borrowed pinned global: emit the load immediately so a subsequent
		// global.set cannot invalidate the address, with zero reg-to-reg copy.
		out := f.allocReg(maskOf(ea))
		if uxtw {
			f.a.LoadIdxUXTW(out, linMemReg, ea, disp, size, signed, wide)
		} else {
			f.a.LoadIdx(out, linMemReg, ea, disp, size, signed, wide)
		}
		value := f.pushReg(out, mtI32OrWide(wide))
		if f.opt(optValueFacts) && !wide {
			value.st.setValueFacts(factUpper32Zero)
		}
		f.stats.peep("global-base-direct-load")
		return nil
	}
	// Defer the load: push a bounds-checked memory reference (the LDR is emitted
	// when the value is materialized — arm64 has no memory operand to fold into,
	// so unlike x86 there is no r/m consumer, but deferring still lets the consumer
	// pick the destination register and elide dead loads).
	st := memRefStorage(ea, disp, size, signed, wide, borrow, aliasLocal)
	if !f.guardMode {
		st.markMemBoundsProven()
	}
	if uxtw {
		st = st.withMemUXTW()
	}
	if f.opt(optValueFacts) && !wide {
		// Every i32 load writes a W register, including sign-extending byte/word
		// forms, so its physical X-register upper half is known zero.
		st.setValueFacts(factUpper32Zero)
	}
	f.pushValue(st)
	if eaOwned {
		f.regUser[ea] = f.s.head.prev // an owned address register belongs to the deferred load
	}
	return nil
}

// memStore lowers a scalar store of `size` bytes.
func (f *zT1Body) memStore(r *wasm.Reader, size int) error {
	f.clearMemLoadCache()
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
		f.invalidateStoreForward()
		stored := f.popValue()
		typ := stored.st.typ
		value, owned := f.materializeRead(stored)
		f.pinned = f.pinned.add(value)
		loadEnd, forward := f.inspectIndexedStoredLoad(r, memoryIndex, off, size, typ)
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size, true)
		f.a.StoreIdx(base, ea, value, disp, size)
		f.release(base)
		f.release(ea)
		f.pinned = f.pinned.remove(value)
		if forward {
			if err := r.JumpTo(loadEnd); err != nil {
				return err
			}
			if owned {
				if !stored.st.valueFacts().has(factUpper32Zero) {
					f.a.MovReg32(value, value)
				}
				result := f.pushReg(value, typ)
				result.st.setValueFacts(factUpper32Zero)
			} else {
				// The stack borrow snapshots the value if the local or global
				// changes before its next use.
				f.pushValue(stored.st)
				f.stats.peep("indexed-store-load-borrow")
			}
			if memoryIndex == 0 {
				f.stats.peep("fixed-shared-store-load-fwd")
			} else {
				f.stats.peep("indexed-store-load-fwd")
			}
		} else if owned {
			f.release(value)
		}
		return nil
	}
	// Do this before evaluating store operands; the alias-aware load pass below
	// may run after the address and value have already claimed registers.
	f.materializePendingTraps()
	if size == 1 {
		if end, ok := f.inspectByteStorePair(r, off); ok {
			if err := r.JumpTo(end); err != nil {
				return err
			}
			size = 2
			f.stats.peep("byte-store-pair")
		}
	}
	// A constant value stores as an immediate directly (StoreImmIdx materializes
	// the constant into scratch and stores it) — no long-lived register, no
	// load-then-store dependency chain. Nonzero i64 needs two 4-byte immediate stores
	// (low32 at disp, high32 at disp+4); narrower stores truncate to the low `size`
	// bytes exactly like a materialized constant would (i64.store8/16/32 route here
	// too). In guard mode, nonzero i64 constants use the single native store in
	// the materialized-value path below: two stores could commit the low half
	// before a fault on the high half. Zero can use one XZR store after the same
	// explicit full-access proof.
	if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst &&
		!(f.guardMode && size == 8 && (top.st.cval != 0 || !wideZeroStoreEnabled)) {
		f.stats.peep("store-imm")
		v := top.st.cval
		f.erase(top)
		addrLocal, addrOK := localAddressKey(f.s.back())
		// A guard-page fault can partially commit an unaligned eight-byte store.
		// Keep the explicit full-access proof used by the materialized constant
		// path, then write zero directly from XZR after it succeeds.
		guard := f.guardMode && !(size == 8 && v == 0)
		ea, eaOwned, _, disp := f.memAddr(off, size, true, 0, guard)
		f.pinned = f.pinned.add(ea)
		f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, size)
		storeStart := 0
		trackRepeatedStore := f.hasLoop && f.a.Len() < 16<<10 && f.opt(optRepeatedStoreRegion) && f.inLoop()
		if trackRepeatedStore {
			storeStart = f.a.Len()
		}
		if size == 8 && v == 0 && wideZeroStoreEnabled {
			// memAddr has proved all eight bytes valid before this store.
			f.storeLinearImmIdx(ea, disp, 0, 8)
			f.stats.peep("wide-zero-store")
		} else if size == 8 {
			f.storeLinearImmIdx(ea, disp, int32(v), 4)
			f.storeLinearImmIdx(ea, disp+4, int32(v>>32), 4)
		} else {
			f.storeLinearImmIdx(ea, disp, int32(v), size)
		}
		if trackRepeatedStore {
			f.recordRepeatedWasmStores(storeStart, f.a.Len())
		}
		f.pinned = f.pinned.remove(ea)
		if eaOwned {
			f.release(ea)
		}
		return nil
	}
	// Both the value and the address are immediate read-only uses here, so a
	// pinned local feeds the store in place — no copy (nothing between the reads
	// and the StoreIdx can write a local).
	top := f.s.back()
	vtyp := top.st.typ
	address64 := f.memoryAddr64(0)
	var loadEnd int
	var forwardedLoad byte
	// An immediately repeated pure address cannot observe or change memory. The
	// successful store proves the identical load span in bounds, including in
	// guard mode, so forward the stored i32 value instead of evaluating the
	// address twice and reading it back. Unlike the longer-lived local-address
	// window below, this does not retain state across an instruction.
	if size <= 4 &&
		vtyp == mtI32 &&
		f.opt(optStoreForward) &&
		len(f.customInstructions) == 0 &&
		!(profileEnabled && f.stats != nil && f.stats.RecordSources) {
		address := f.s.prev(f.s.baseOfValentBlock(top))
		_, local := localAddressKey(address)
		if size < 4 || address64 || !local {
			loadEnd, forwardedLoad = f.inspectRepeatedStoredLoad(r, address, 0, off, size)
		}
	}
	removeExtension := forwardedLoad != 0 && size < 4 && f.narrowStoredValueFits(top, size, forwardedLoad == 0x2c || forwardedLoad == 0x2e)
	var value *elem
	vreg, original := regNone, regNone
	if removeExtension {
		vreg, original, loadEnd = f.forwardUnbiasedStore(r, top, loadEnd)
	}
	vOwned := true
	// A single unaligned ARM64 store can still partially write before faulting
	// across a page boundary. Prove the entire guarded constant access valid.
	guard := f.guardMode
	if vreg == regNone {
		value = f.popValue()
		guard = guard && !(size == 8 && value.st.kind == stConst)
		vreg, vOwned = f.materializeRead(value)
	}
	f.pinned = f.pinned.add(vreg)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f.zT1Fn, vreg, false, vtyp.is64())
	}
	addrLocal, addrOK := localAddressKey(f.s.back())
	ea, eaOwned, _, disp, uxtw := f.memAddrMode(off, size, true, 0, guard, true)
	f.pinned = f.pinned.add(ea)
	f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, size)
	if regallocCheckEnabled {
		checkRestoreRead(f.zT1Fn, read)
	}
	if uxtw {
		f.a.StoreIdxUXTW(linMemReg, ea, vreg, disp, size)
	} else {
		f.storeLinearIdx(ea, vreg, disp, size)
	}
	f.pinned = f.pinned.remove(ea)
	f.pinned = f.pinned.remove(vreg)
	if eaOwned {
		f.release(ea)
	}
	if forwardedLoad != 0 {
		if err := r.JumpTo(loadEnd); err != nil {
			return err
		}
		if removeExtension {
			f.stats.peep("narrow-store-load-extend-elide")
		}
		if original != regNone {
			f.pinned = f.pinned.remove(original)
			f.release(vreg)
			f.pushReg(original, mtI32)
			f.stats.peep("narrow-store-load-fwd")
			f.stats.peep("narrow-store-load-bias-elide")
			return nil
		}
		if forwardedLoad == 0x28 && !vOwned && (value.st.kind == stLocalReg || value.st.kind == stGlobReg) {
			// A full-width load observes exactly the stored i32. Keep a borrowed
			// stack reference instead of copying its pinned source register now;
			// local/global writes already snapshot pending references before
			// changing the register, preserving the value at store time.
			f.pushValue(value.st)
			f.stats.peep("repeated-store-load-borrow")
			if address64 {
				f.stats.peep("memory64-store-load-fwd")
			} else {
				f.stats.peep("repeated-store-load-fwd")
			}
			return nil
		}
		dst := vreg
		if !vOwned {
			dst = f.allocReg(maskOf(vreg))
		}
		if removeExtension {
			if dst != vreg {
				f.a.MovReg32(dst, vreg)
			}
		} else {
			switch forwardedLoad {
			case 0x2c: // i32.load8_s
				f.a.Sxtb(dst, vreg, true)
			case 0x2d: // i32.load8_u
				f.a.AndImm32(dst, vreg, 0xff)
			case 0x2e: // i32.load16_s
				f.a.Sxth(dst, vreg, true)
			case 0x2f: // i32.load16_u
				f.a.AndImm32(dst, vreg, 0xffff)
			default:
				f.a.MovReg32(dst, vreg)
			}
		}
		f.pushReg(dst, mtI32)
		if size == 4 && address64 {
			f.stats.peep("memory64-store-load-fwd")
		} else if size == 4 {
			f.stats.peep("repeated-store-load-fwd")
		} else {
			f.stats.peep("narrow-store-load-fwd")
		}
		return nil
	}
	if !f.coldLarge && !address64 && f.storeForwardOK && vOwned && addrOK &&
		((size == 8 && vtyp == mtI64) || (size == 4 && vtyp == mtI32)) &&
		f.nextLoadMatchesStore(r, addrLocal, off, size, vtyp) {
		f.storeFwd = storeForward{valid: true, reg: vreg, typ: vtyp, local: addrLocal, offset: off, size: size}
		if regallocCheckEnabled {
			f.checkObserveGPWrites()
		}
		f.pinned = f.pinned.add(vreg)
	} else if vOwned {
		f.release(vreg)
	}
	return nil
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

func (f *zT1Fn) invalidateStoreForward() {
	if !f.storeFwd.valid {
		return
	}
	r := f.storeFwd.reg
	f.storeFwd = storeForward{}
	f.pinned = f.pinned.remove(r)
	f.release(r)
}

func localAddressKey(e *elem) (int, bool) {
	if e == nil || e.elemKind() != ekValue {
		return 0, false
	}
	switch e.st.kind {
	case stLocalReg, stLocalRef:
		return e.st.index(), true
	default:
		return 0, false
	}
}

func (f *zT1Body) forwardStoredLoad(off uint64, size int, signed, wide bool) bool {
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
		panic("arm64: store-forward address lost local identity")
	}
	f.storeFwd = storeForward{}
	f.pinned = f.pinned.remove(c.reg)
	f.pushReg(c.reg, c.typ)
	f.stats.peep("linear-store-load-fwd")
	return true
}

// Keep page reclamation out of the normal fill's instruction stream.
// A rejected reclaim returns to the byte stores with the inputs intact.
func (f *zT1Body) emitPrivateZeroFillStubs() {
	for _, site := range f.privateZeroFillSites {
		f.patchBranch26(site.entry, f.a.Len())
		done := f.emitPrivateZeroFill()
		f.patchBranch26(f.a.Branch(), site.stores)
		f.patchBranch26(done, site.done)
	}
}

func (f *zT1Body) conditionalBoundsEligible() bool {
	// A task-scheduler module that stays in native code still polls on
	// entry, but its branch fallthroughs run without loop polls.
	return f.opt(optConditionalBounds) && f.conditionalBoundsSized && f.boundsFacts && !f.moduleEH && !f.threadedMemory0 && !f.loopInterruptible() && len(f.customInstructions) == 0
}

// The two addresses have the same width, pure expression, memory, and offset.
// The store's successful bounds check also covers the immediately following load.
func (f *zT1Body) inspectRepeatedStoredLoad(source *wasm.Reader, address *elem, memoryIndex uint32, off uint64, size int) (int, byte) {
	r := *source
	start, budget := r.Offset(), 32
	if !f.matchRepeatedAddress(&r, address, f.memoryAddr64(memoryIndex), &budget) || r.Offset()-start > 256 {
		return 0, 0
	}
	op, err := r.Byte()
	if err != nil || !(size == 4 && op == 0x28 ||
		size == 1 && (op == 0x2c || op == 0x2d) ||
		size == 2 && (op == 0x2e || op == 0x2f)) {
		return 0, 0
	}
	index, offset, err := f.readMemArg(&r)
	if err != nil || index != memoryIndex || offset != off {
		return 0, 0
	}
	return r.Offset(), op
}

func bulkOperandKey(e *elem) (bulkValueKey, bool) {
	if e == nil || e.elemKind() != ekValue || e.st.typ != mtI32 {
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
	if !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkFillCopyForward)) || f.localBase != 0 || len(f.customInstructions) != 0 ||
		f.memoryAddr64(memory) || f.memoryShared(memory) {
		return
	}
	count := f.s.back()
	value := f.s.prev(count)
	dst := f.s.prev(value)
	countKey, countOK := bulkOperandKey(count)
	dstKey, dstOK := bulkOperandKey(dst)
	if !countOK || !dstOK || value == nil || value.elemKind() != ekValue || value.st.kind != stConst {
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
			return bulkValueKey{value: x, local: true}, err == nil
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
	// Same-memory forwarding can remove overlap dependencies. Distinct-memory
	// copies keep the ordinary read/store schedule for large streaming spans.
	if err != nil || destination != memory || f.memoryAddr64(destination) || f.memoryShared(destination) {
		return
	}
	source, err := scan.U32()
	if err != nil || source != memory {
		return
	}
	f.filledCopyEnd = f.tracePCBase + uint32(scan.Offset())
	f.filledCopyByte = byte(value.st.cval)
}

// Match two scalar bytes of the same local at consecutive wrapping i32
// addresses. The complete two-byte access must be statically valid: otherwise
// the first byte must remain visible if the second store traps. Shared memory
// and all intervening effects decline. The original first address still runs.
func (f *zT1Body) inspectByteStorePair(r *wasm.Reader, offset uint64) (int, bool) {
	if !f.opt(optByteStorePair) || !f.opt(optMemoryMinimumBounds) || f.moduleEH || len(f.customInstructions) != 0 {
		return 0, false
	}
	mt, ok := f.memoryType(0)
	if !ok || mt.Shared || mt.Limits.Addr64 {
		return 0, false
	}
	value := f.s.back()
	if value == nil || value.elemKind() != ekValue || (value.st.typ != mtI32 && value.st.typ != mtI64) {
		return 0, false
	}
	address := f.s.prev(f.s.baseOfValentBlock(value))
	if address == nil || !address.isDeferred() || address.st.typ != mtI32 || address.deferredOp() != opAdd {
		return 0, false
	}
	base, bias := f.s.arg0(address), f.s.arg1(address)
	if base == nil || base.elemKind() != ekValue || base.st.typ != mtI32 || (base.st.kind != stLocalRef && base.st.kind != stLocalReg) || bias == nil || bias.elemKind() != ekValue || bias.st.kind != stConst || bias.st.typ != mtI32 {
		return 0, false
	}
	scan := *r
	next := func(want byte) bool { op, e := scan.Byte(); return e == nil && op == want }
	if !next(0x20) {
		return 0, false
	}
	index, e := scan.U32()
	if e != nil || int(index)+f.localBase != int(base.st.aux) || !next(0x41) {
		return 0, false
	}
	second, e := scan.I32()
	if e != nil || uint32(second) != uint32(bias.st.cval)+1 || !next(0x6a) || !next(0x20) {
		return 0, false
	}
	local, e := scan.U32()
	x := int(local) + f.localBase
	if e != nil || x < 0 || x >= f.nLocals || f.localType[x] != value.st.typ {
		return 0, false
	}
	same := false
	switch value.st.kind {
	case stLocalRef, stLocalReg:
		same = int(value.st.aux) == x
	case stReg:
		// Only an unpinned local with a current canonical home can be
		// identified through its recent frame-store fact.
		if f.locals[x].reg != regNone || f.locals[x].state != lsMem {
			return 0, false
		}
		reg, valid := f.frameForwardSource(f.localOff(x))
		same = valid && reg == value.st.reg
	}
	if !same {
		return 0, false
	}
	constant, shift, store := byte(0x41), byte(0x76), byte(0x3a)
	if value.st.typ == mtI64 {
		constant, shift, store = 0x42, 0x88, 0x3c
	}
	if !next(constant) {
		return 0, false
	}
	if constant == 0x41 {
		n, e := scan.I32()
		if e != nil || n != 8 {
			return 0, false
		}
	} else {
		n, e := scan.I64()
		if e != nil || n != 8 {
			return 0, false
		}
	}
	if !next(shift) || !next(store) {
		return 0, false
	}
	memory, off, e := f.readMemArg(&scan)
	if e != nil || memory != 0 || off != offset {
		return 0, false
	}
	maximum, _ := f.unsignedAddressMaximum(address, false, 32)
	if !shared.ProvenMinimumAccess(mt, maximum, offset, 2) {
		return 0, false
	}
	return scan.Offset(), true
}

type frameFwdSlot struct {
	end uint32
	off int32
	reg Reg
}

func (f *zT1Body) clearFrameForward() {
	f.frameForwardEnd = 0
	f.frameForwardLocalLive = false
	f.frameFwdExtra = [3]frameFwdSlot{}
}

func (f *zT1Fn) invalidateFrameForwardOff(off int32) {
	if f.frameForwardEnd != 0 && f.frameForwardOff == off {
		f.frameForwardEnd = 0
		f.frameForwardLocalLive = false
	}
	for i := range f.frameFwdExtra {
		if f.frameFwdExtra[i].end != 0 && f.frameFwdExtra[i].off == off {
			f.frameFwdExtra[i].end = 0
		}
	}
}

func (f *zT1Fn) invalidateFrameForwardReg(reg Reg) {
	if f.frameForwardEnd != 0 && f.frameForwardReg == reg {
		f.frameForwardEnd = 0
		f.frameForwardLocalLive = false
	}
	for i := range f.frameFwdExtra {
		if f.frameFwdExtra[i].end != 0 && f.frameFwdExtra[i].reg == reg {
			f.frameFwdExtra[i].end = 0
		}
	}
}

func (f *zT1Body) rememberFrameStore(local int, reg Reg) {
	if f.frameForwardEnd != 0 {
		// Demote previous primary entry into the 3-slot secondary cache so up to
		// 4 recent frame homes remain forwardable across the basic block.
		if f.frameForwardOff != f.localOff(local) {
			f.frameFwdExtra[f.frameFwdNext%3] = frameFwdSlot{
				end: f.frameForwardEnd,
				off: f.frameForwardOff,
				reg: f.frameForwardReg,
			}
			f.frameFwdNext++
		}
	}
	f.frameForwardEnd = 0
	f.frameForwardLocalLive = false
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || (f.localType[local] != mtI32 && f.localType[local] != mtI64) || reg == SP || reg == X16 || reg == X17 || reg == ZR || f.a.Len() < 4 {
		return
	}
	source, offset, wide, ok := spStoreImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && wide && source == reg && int32(offset) == f.localOff(local) {
		f.invalidateFrameForwardOff(int32(offset))
		f.frameForwardEnd, f.frameForwardOff, f.frameForwardReg = uint32(f.a.Len()), int32(offset), reg
		f.frameForwardLocal, f.frameForwardLocalLive = local, true
	}
}

func (f *zT1Fn) rememberFrameLoad(offset int32, reg Reg) {
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || reg == SP || reg == X16 || reg == X17 || reg == ZR {
		return
	}
	f.invalidateFrameForwardOff(offset)
	f.frameFwdExtra[f.frameFwdNext%3] = frameFwdSlot{
		end: uint32(f.a.Len()),
		off: offset,
		reg: reg,
	}
	f.frameFwdNext++
}

func (f *zT1Fn) verifyFrameForwardSlot(startPC uint32, source Reg, targetOff int32) bool {
	start, end := int(startPC), f.a.Len()
	if end < start || end-start > 128 {
		return false
	}
	for pc := start; pc < end; pc += 4 {
		writes, ok := frameForwardWordForOff(rdWord(f.a.B, pc), targetOff)
		if !ok || writes&(uint32(1)<<source|uint32(1)<<linMemReg) != 0 {
			return false
		}
	}
	return true
}

// liveCacheRegMask preserves the structural base. Speculative frame and
// linear-memory load caches verify their source registers at each use, so
// avoiding those registers during allocation is unnecessary and can disturb
// live argument placement.
func (f *zT1Fn) liveCacheRegMask() regMask {
	var m regMask
	if f.v6StructBaseLocal != 0 {
		m = m.add(X15)
	}
	return m
}

func (f *zT1Fn) frameForwardSource(offset int32) (Reg, bool) {
	if !f.opt(optStoreLoadFwd) {
		return regNone, false
	}
	if f.frameForwardEnd != 0 && f.frameForwardOff == offset {
		if f.verifyFrameForwardSlot(f.frameForwardEnd, f.frameForwardReg, offset) {
			return f.frameForwardReg, true
		}
		f.frameForwardEnd = 0
	}
	for i := range f.frameFwdExtra {
		s := &f.frameFwdExtra[i]
		if s.end != 0 && s.off == offset {
			if f.verifyFrameForwardSlot(s.end, s.reg, offset) {
				return s.reg, true
			}
			s.end = 0
		}
	}
	return regNone, false
}

func (f *zT1Fn) forwardFrameLoad(dst Reg, offset int32) bool {
	source, ok := f.frameForwardSource(offset)
	if !ok {
		return false
	}
	if dst != source {
		f.a.MovReg64(dst, source)
	}
	f.stats.peep("frame-load-forward")
	return true
}

func frameForwardWord(w uint32) (uint32, bool) {
	return frameForwardWordForOff(w, -1)
}

func frameForwardWordForOff(w uint32, targetOff int32) (uint32, bool) {
	// Plain scalar unsigned-offset loads/stores.
	if w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 && w>>22&3 <= 1 {
		if w&(1<<22) != 0 {
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		rn := (w >> 5) & 31
		if rn == uint32(linMemReg) {
			return 0, true
		}
		if rn == 31 && targetOff >= 0 {
			// Store to a different 8-byte SP slot cannot alias targetOff.
			if _, off, wide, ok := spStoreImm(w); ok && wide && int32(off) != targetOff {
				return 0, true
			}
		}
		return 0, false
	}
	// FP/SIMD unsigned-offset loads/stores to SP/X16/X26 don't write GP registers.
	if w&0x3b000000 == 0x39000000 && w&(1<<26) != 0 {
		if w&(1<<22) != 0 {
			return 0, true
		}
		rn := (w >> 5) & 31
		if rn == uint32(linMemReg) {
			return 0, true
		}
		if rn == 31 && targetOff >= 0 {
			if _, off, _, ok := spFPStoreImm(w); ok && (int32(off)+8 <= targetOff || int32(off) >= targetOff+8) {
				return 0, true
			}
		}
		return 0, false
	}
	// Unscaled LDUR/STUR to linear memory (X26/X16) cannot alias SP.
	if w&0x3b200c00 == 0x38000000 {
		rn := (w >> 5) & 31
		if rn == uint32(linMemReg) {
			if w&(1<<22) != 0 && w&(1<<26) == 0 {
				return (uint32(1) << (w & 31)) & 0x7fffffff, true
			}
			return 0, true
		}
		return 0, false
	}
	// Register-offset loads/stores (LDR/STR/LDRB/LDRH/LDRSB/LDRSH/LDRSW/FP).
	// Loads only write Rt (or FP reg); stores are safe only when base is linear memory.
	if w&0x3b200c00 == 0x38200800 {
		rn := (w >> 5) & 31
		isFP := w&(1<<26) != 0
		opc := (w >> 22) & 3
		if opc != 0 && (!isFP || opc != 2) {
			if isFP {
				return 0, true
			}
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		if rn == uint32(linMemReg) {
			return 0, true
		}
		return 0, false
	}
	x, ok := guardedIntegerWord(w)
	return x.writes, ok
}

func spFPStoreImm(w uint32) (rt Reg, offset uint32, f64 bool, ok bool) {
	if (w>>5)&31 != 31 {
		return 0, 0, false, false
	}
	switch w & 0xffc00000 {
	case 0xbd000000: // STR St, [SP, #imm12*4]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 2, false, true
	case 0xfd000000: // STR Dt, [SP, #imm12*8]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 3, true, true
	}
	return 0, 0, false, false
}

func spFPLoadImm(w uint32) (rt Reg, offset uint32, f64 bool, ok bool) {
	if (w>>5)&31 != 31 {
		return 0, 0, false, false
	}
	switch w & 0xffc00000 {
	case 0xbd400000: // LDR St, [SP, #imm12*4]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 2, false, true
	case 0xfd400000: // LDR Dt, [SP, #imm12*8]
		return Reg(w & 31), ((w >> 10) & 0xfff) << 3, true, true
	}
	return 0, 0, false, false
}

func (f *zT1Body) rememberFPFrameStore(local int, reg Reg, f64 bool) {
	f.fpFrameForwardEnd = 0
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || f.a.Len() < 4 {
		return
	}
	source, offset, is64, ok := spFPStoreImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && is64 == f64 && source == reg && int32(offset) == f.localOff(local) {
		f.fpFrameForwardEnd = uint32(f.a.Len())
		f.fpFrameForwardOff = int32(offset)
		f.fpFrameForwardReg = reg
		f.fpFrameForwardF64 = f64
	}
}

func (f *zT1Fn) rememberFPFrameLoad(reg Reg, disp int32, f64 bool) {
	f.fpFrameForwardEnd = 0
	if !f.opt(optStoreLoadFwd) || f.moduleEH || len(f.customInstructions) != 0 || f.a.Len() < 4 {
		return
	}
	rt, offset, is64, ok := spFPLoadImm(rdWord(f.a.B, f.a.Len()-4))
	if ok && is64 == f64 && rt == reg && int32(offset) == disp {
		f.fpFrameForwardEnd = uint32(f.a.Len())
		f.fpFrameForwardOff = int32(offset)
		f.fpFrameForwardReg = reg
		f.fpFrameForwardF64 = f64
	}
}

func (f *zT1Fn) fpFrameForwardSource(offset int32, f64 bool) (Reg, bool) {
	if f.fpFrameForwardEnd == 0 || f.fpFrameForwardOff != offset || f.fpFrameForwardF64 != f64 || !f.opt(optStoreLoadFwd) {
		return regNone, false
	}
	start, end := int(f.fpFrameForwardEnd), f.a.Len()
	if end < start || end-start > 48 {
		f.fpFrameForwardEnd = 0
		return regNone, false
	}
	source := f.fpFrameForwardReg
	for pc := start; pc < end; pc += 4 {
		fpWrites, ok := fpFrameForwardWord(rdWord(f.a.B, pc))
		if !ok || fpWrites&(uint32(1)<<source) != 0 {
			f.fpFrameForwardEnd = 0
			return regNone, false
		}
	}
	return source, true
}

func (f *zT1Fn) forwardFPFrameLoad(dst Reg, offset int32, f64 bool) bool {
	source, ok := f.fpFrameForwardSource(offset, f64)
	if !ok {
		return false
	}
	if dst != source {
		f.a.FmovReg(dst, source, f64)
	}
	f.stats.peep("fp-frame-load-forward")
	return true
}

func fpFrameForwardWord(w uint32) (uint32, bool) {
	// Plain scalar GP unsigned-offset loads/stores and pure GP ALU ops write no FP regs.
	// Reject any store whose base is not linMemReg (could alias SP).
	if w&0x3b000000 == 0x39000000 && w>>22&3 <= 1 {
		isLoad := w&(1<<22) != 0
		isFP := w&(1<<26) != 0
		if isLoad {
			if isFP {
				return uint32(1) << (w & 31), true
			}
			return 0, true
		}
		// Store: only linear-memory base is safe against aliasing SP.
		return 0, w>>5&31 == uint32(linMemReg)
	}
	// Register-offset store to linMemReg writes no FP regs and cannot alias SP.
	if w&0x3fe00c00 == 0x38200800 && w>>5&31 == uint32(linMemReg) {
		return 0, true
	}
	// Scalar FP data-processing instructions: bits [28:24] == 0b11110 (0x1e).
	// Exclude bit 31 == 1 and bit 29 == 1; all standard scalar FP ops have bits [31:24] == 0x1e.
	if w&0xff000000 == 0x1e000000 {
		// FCMP / FCMPE (bits [21:10] pattern: bit 21==1, bits [13:10]==0b1000) writes NZCV only.
		if w&0x00203c00 == 0x00202000 && w&0x00000007 == 0 {
			return 0, true
		}
		// Other scalar FP ops (FMOV, FADD, FSUB, FMUL, FDIV, FABS, FNEG, FSQRT, FCSEL, FCVT)
		// write Rd (bits [4:0]) — unless it is an FP-to-GP move/convert (bits [20:16] / op).
		// Marking Rd as written in FP is conservatively safe even for FP-to-GP ops.
		return uint32(1) << (w & 31), true
	}
	if _, ok := guardedIntegerWord(w); ok {
		return 0, true
	}
	return 0, false
}

// A successful check of base+extent proves the rounded extent as well when the
// base is 8-aligned: memory32 byte lengths are multiples of the 64 KiB Wasm page.
// This strengthens only the certificate; the original access/check is unchanged.
func (f *zT1Body) alignedAddressExtent(kind uint8, index uint32, extent int32) int32 {
	if kind != 1 || index >= 64 || extent <= 0 || extent > 0x7ffffff8 ||
		f.localAddressAligned8&(uint64(1)<<index) == 0 {
		return extent
	}
	return (extent + 7) &^ 7
}

func (f *zT1Body) localAddressMaximum(e *elem) (uint64, bool) {
	if e == nil || e.elemKind() != ekValue || e.st.typ != mtI32 || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) {
		return 0, false
	}
	if value, ok := f.privateLocalConstant(e.st.aux); ok && value.typ == mtI32 {
		f.stats.peep("private-local-address-bound")
		return uint64(uint32(value.cval)), true
	}
	if _, maximum, ok := f.rootLoopAddressRange(e); ok {
		return maximum, true
	}
	if uint(e.st.aux) >= uint(len(f.localAddressBounds)) {
		return 0, false
	}
	return uint64(f.localAddressBounds[e.st.aux]), true
}

func (f *zT1Body) rootLoopAddressRange(e *elem) (minimum, maximum uint64, ok bool) {
	if e == nil || e.elemKind() != ekValue || e.st.typ != mtI32 || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) ||
		f.rootLoopRangeLocal == 0 || len(f.ctrl) <= 1 || f.ctrl[1].kind != cfLoop || uint(e.st.aux)+1 != uint(f.rootLoopRangeLocal) {
		return 0, 0, false
	}
	return uint64(f.rootLoopRangeMinimum), uint64(f.rootLoopRangeMaximum), true
}

// Track four memory pages separately, sharing the existing four-register budget.
// First sighting scores zero; only repeated loop memory pages qualify.
func (s *byteBodyScanner) noteLoopMemoryBase(page int64, depth int, weight int64) {
	if page > 0xfff000 {
		return
	}
	for i := 0; i < int(s.loopMemoryBaseN); i++ {
		c := &s.loopMemoryBases[i]
		if c.typ() == 3 && c.bits == page {
			c.addScore(uint64(2 * weight * loopWeight(depth)))
			return
		}
	}
	if int(s.loopMemoryBaseN) == len(s.loopMemoryBases) {
		return
	}
	s.loopMemoryBases[s.loopMemoryBaseN] = newLoopIntConstCandidate(page, 0, 3)
	s.loopMemoryBaseN++
}

func (f *zT1Fn) loadLinearIdxUXTW(dst, index Reg, disp int32, size int, signed, wide bool) {
	base, disp := f.linearMemoryPage(disp)
	f.a.LoadIdxUXTW(dst, base, index, disp, size, signed, wide)
}

func (f *zT1Body) storeLinearImmIdx(index Reg, disp, value int32, size int) {
	base, disp := f.linearMemoryPage(disp)
	f.a.StoreImmIdx(base, index, disp, value, size)
}

// zeroBranch emits a branch on a register's zero/nonzero value. Every caller is
// an explicit compiler-authored test whose next consumer is this branch, so no
// later instruction observes the CMP flags removed by the compact form.
func (f *zT1Body) zeroBranch(reg Reg, wide, onZero bool) int {
	f.stats.peep("direct-zero-branch")
	return f.emitZeroBranch(reg, wide, onZero)
}

func (f *zT1Fn) emitZeroBranch(reg Reg, wide, onZero bool) int {
	if wide {
		if onZero {
			return f.a.Cbz64(reg)
		}
		return f.a.Cbnz64(reg)
	}
	if onZero {
		return f.a.Cbz32(reg)
	}
	return f.a.Cbnz32(reg)
}

func (f *zT1Fn) trapIfZero(reg Reg, wide, onZero bool, code uint32) {
	before := f.a.Len()
	if code == trapMemOOB {
		f.stats.addBoundsCheck()
	}
	f.stats.peep("direct-zero-branch")
	sc := f.scratchState()
	sc.appendTrapSite(code, f.trapSite(f.emitZeroBranch(reg, wide, onZero)))
	if profileEnabled && code == trapMemOOB {
		f.recordProfileCodeSite(before, "memory-bounds-branch")
	}
}

// trapAlways is trapIf's unconditional form (`unreachable`): a single B to the
// shared stub instead of an inline trap block. The site is tagged with bit0 set so
// emitTrapStubs patches it with PatchBranch26 (imm26, ±128 MiB) rather than the
// PatchBranch19 range a B.cond site uses.
func (f *zT1Fn) trapAlways(code uint32) {
	sc := f.scratchState()
	sc.appendTrapSite(code, f.trapSite(f.a.Branch()|1))
}

// boundsCertCovers reports whether an active certificate already
// proves this access in-bounds (P6.1): the same keyable source, with this
// access's extent (off+size) within the proven extent. A check proves
// source+extent <= memBytes; memBytes only ever grows, so a later access on the
// same source value with a smaller-or-equal extent is in bounds. The certificate
// in the ordinary cache is dropped by invalidateBoundsCert at flush/flushBelow (every call + control
// join), memory.grow, and a set of the certified source — exactly the set that
// makes the proving check dominate this one on every path, so eliding is sound.
func (f *zT1Body) boundsCertCovers(kind uint8, idx uint32, extent int32) bool {
	if kind == 0 || !f.boundsCertsActive {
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

// boundsCertUpdate records the check about to be emitted. The bounded
// round-robin set covers interleaved arrays with fixed compiler state.
func (f *zT1Body) boundsCertUpdate(kind uint8, idx uint32, extent int32) {
	if kind != 0 {
		f.boundsCertsActive = true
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

// inLoop reports whether any enclosing control frame is a loop.
func (f *zT1Body) inLoop() bool {
	for i := range f.ctrl {
		if f.ctrl[i].kind == cfLoop {
			return true
		}
	}
	return false
}

// nextLoadMatchesStore bounds the protected-register lifetime before opening a
// forwarding window. It accepts at most three local.get leaves followed by the
// exact full-width load; the reader is restored, so normal one-pass lowering
// still consumes every instruction exactly once. This captures accumulator +
// address shapes without retaining hidden state across arbitrary expressions.
func (f *zT1Body) nextLoadMatchesStore(r *wasm.Reader, addrLocal int, off uint64, size int, typ machineType) bool {
	scan := *r
	wantOp := byte(0x28) // i32.load
	if size == 8 && typ == mtI64 {
		wantOp = 0x29 // i64.load
	} else if size != 4 || typ != mtI32 {
		return false
	}
	lastLocal := -1
	for gets := 0; gets <= 3; gets++ {
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		if op == 0x20 {
			x, err := scan.U32()
			if err != nil {
				return false
			}
			lastLocal = int(x) + f.localBase
			continue
		}
		if op != wantOp || lastLocal != addrLocal {
			return false
		}
		memoryIndex, loadOff, err := f.readMemArg(&scan)
		return err == nil && memoryIndex == 0 && loadOff == off
	}
	return false
}

// Bulk callers flush operands before these loops. Preserve local pins and
// constant caches; very wide vector functions can leave only two scratch regs.
func (f *zT1Body) bulkCopyRegs() [4]Reg {
	var regs [4]Reg
	avoid := f.blockedFRegs(0)
	free := 0
	for _, r := range fpAllocRegs {
		if !avoid.has(r) {
			free++
		}
	}
	n := 4
	if free < n {
		n = 2
	}
	for i := 0; i < n; i++ {
		regs[i] = f.allocFReg(avoid)
		avoid = avoid.add(regs[i])
	}
	if n == 2 {
		regs[2], regs[3] = regNone, regNone
	}
	return regs
}

// copyFwdLoop emits a forward block-copy loop (AArch64 has no `rep movsb`, §4f):
// copy 64-byte NEON groups while possible, then 32-, 16-, and 8-byte chunks and
// a byte tail. dst/src are absolute byte pointers and n the count; all three are
// clobbered. Vector scratch is allocator-owned; scalar tails use X16.
func (f *zT1Body) copyFwdLoop(dst, src, n Reg) {
	vecs := f.bulkCopyRegs()
	skip := f.a.Cbz64(n) // nothing to copy
	f.cmpImm(n, 64, true)
	wideTail := f.a.Bcond(condB)
	wideLoop := f.a.Len()
	if vecs[2] == regNone {
		if f.memcopyQPairs {
			f.a.LdpQ(vecs[0], vecs[1], src, 0)
			f.a.StpQ(vecs[0], vecs[1], dst, 0)
		} else {
			f.a.LdrQ(vecs[0], src, 0)
			f.a.LdrQ(vecs[1], src, 16)
			f.a.StrQ(dst, 0, vecs[0])
			f.a.StrQ(dst, 16, vecs[1])
		}
		if f.memcopyQPairs {
			f.a.LdpQ(vecs[0], vecs[1], src, 32)
			f.a.StpQ(vecs[0], vecs[1], dst, 32)
		} else {
			f.a.LdrQ(vecs[0], src, 32)
			f.a.LdrQ(vecs[1], src, 48)
			f.a.StrQ(dst, 32, vecs[0])
			f.a.StrQ(dst, 48, vecs[1])
		}
	} else if f.memcopyQPairs {
		f.a.LdpQ(vecs[0], vecs[1], src, 0)
		f.a.LdpQ(vecs[2], vecs[3], src, 32)
		f.a.StpQ(vecs[0], vecs[1], dst, 0)
		f.a.StpQ(vecs[2], vecs[3], dst, 32)
	} else {
		f.a.LdrQ(vecs[0], src, 0)
		f.a.LdrQ(vecs[1], src, 16)
		f.a.LdrQ(vecs[2], src, 32)
		f.a.LdrQ(vecs[3], src, 48)
		f.a.StrQ(dst, 0, vecs[0])
		f.a.StrQ(dst, 16, vecs[1])
		f.a.StrQ(dst, 32, vecs[2])
		f.a.StrQ(dst, 48, vecs[3])
	}
	f.a.AddImm64(src, src, 64)
	f.a.AddImm64(dst, dst, 64)
	f.a.SubImm64(n, n, 64)
	f.cmpImm(n, 64, true)
	f.patchBranch19(f.a.Bcond(condAE), wideLoop)
	f.patchBranch19(wideTail, f.a.Len())
	f.cmpImm(n, 32, true)
	vecTail := f.a.Bcond(condB)
	if f.memcopyQPairs {
		f.a.LdpQ(vecs[0], vecs[1], src, 0)
		f.a.StpQ(vecs[0], vecs[1], dst, 0)
	} else {
		f.a.LdrQ(vecs[0], src, 0)
		f.a.LdrQ(vecs[1], src, 16)
		f.a.StrQ(dst, 0, vecs[0])
		f.a.StrQ(dst, 16, vecs[1])
	}
	f.a.AddImm64(src, src, 32)
	f.a.AddImm64(dst, dst, 32)
	f.a.SubImm64(n, n, 32)
	f.patchBranch19(vecTail, f.a.Len())
	f.cmpImm(n, 16, true)
	wordTail := f.a.Bcond(condB)
	f.a.LdrQ(vecs[0], src, 0)
	f.a.StrQ(dst, 0, vecs[0])
	f.a.AddImm64(src, src, 16)
	f.a.AddImm64(dst, dst, 16)
	f.a.SubImm64(n, n, 16)
	f.patchBranch19(wordTail, f.a.Len())
	f.cmpImm(n, 8, true)
	byteTail := f.a.Bcond(condB)
	f.a.Load64(X16, src, 0)
	f.a.Store64(X16, dst, 0)
	f.a.AddImm64(src, src, 8)
	f.a.AddImm64(dst, dst, 8)
	f.a.SubImm64(n, n, 8)
	f.patchBranch19(byteTail, f.a.Len())
	done := f.a.Cbz64(n)
	loop := f.a.Len()
	f.a.Ldrb(X16, src, 0)
	f.a.Strb(X16, dst, 0)
	f.a.AddImm64(src, src, 1)
	f.a.AddImm64(dst, dst, 1)
	f.a.SubImm64(n, n, 1)
	f.patchBranch19(f.a.Cbnz64(n), loop)
	f.patchBranch19(done, f.a.Len())
	f.patchBranch19(skip, f.a.Len())
}

// copyBackLoop emits a backward byte-copy loop for overlap-safe memmove when dst
// is ahead of src (the arm64 analog of amd64's `std; rep movsb; cld`): it walks
// from the end down, copying 64-byte NEON groups, then 32-, 16-, and 8-byte
// chunks and the byte tail. dst/src are absolute base pointers, n the count;
// all clobbered. Vector scratch is allocator-owned; scalar tails use X16.
func (f *zT1Body) copyBackLoop(dst, src, n Reg) {
	vecs := f.bulkCopyRegs()
	skip := f.a.Cbz64(n)
	f.a.Add64(dst, dst, n)
	f.a.Add64(src, src, n)
	// Align backward vector stores without rereading an already-written source
	// byte when the ranges overlap by less than one vector. Small copies retain
	// their existing path; the byte prologue is paid once for larger spans.
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) {
		f.cmpImm(n, 128, true)
		small := f.a.Bcond(condB)
		alignment := f.allocReg(maskOf(dst, src, n))
		f.a.AndImm64(alignment, dst, 15)
		aligned := f.a.Cbz64(alignment)
		loop := f.a.Len()
		f.a.SubImm64(src, src, 1)
		f.a.SubImm64(dst, dst, 1)
		f.a.Ldrb(X16, src, 0)
		f.a.Strb(X16, dst, 0)
		f.a.SubImm64(n, n, 1)
		f.a.SubsImm64(alignment, alignment, 1)
		f.patchBranch19(f.a.Bcond(condNE), loop)
		f.patchBranch19(aligned, f.a.Len())
		f.patchBranch19(small, f.a.Len())
		f.release(alignment)
	}
	emit64 := func(offset int32) {
		load := func(a, b Reg, off int32) {
			if f.memcopyQPairs {
				f.a.LdpQ(a, b, src, off)
			} else {
				f.a.LdrQ(a, src, off)
				f.a.LdrQ(b, src, off+16)
			}
		}
		store := func(a, b Reg, off int32) {
			if f.memcopyQPairs {
				f.a.StpQ(a, b, dst, off)
			} else {
				f.a.StrQ(dst, off, a)
				f.a.StrQ(dst, off+16, b)
			}
		}
		if vecs[2] == regNone {
			load(vecs[0], vecs[1], offset+32)
			store(vecs[0], vecs[1], offset+32)
			load(vecs[0], vecs[1], offset)
			store(vecs[0], vecs[1], offset)
		} else {
			load(vecs[0], vecs[1], offset)
			load(vecs[2], vecs[3], offset+32)
			store(vecs[0], vecs[1], offset)
			store(vecs[2], vecs[3], offset+32)
		}
	}
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) {
		f.cmpImm(n, 256, true)
		skip256 := f.a.Bcond(condB)
		loop256 := f.a.Len()
		f.a.SubImm64(src, src, 256)
		f.a.SubImm64(dst, dst, 256)
		// Complete the higher half first, including under two-vector pressure.
		for offset := int32(192); offset >= 0; offset -= 64 {
			emit64(offset)
		}
		f.a.SubImm64(n, n, 256)
		f.cmpImm(n, 256, true)
		f.patchBranch19(f.a.Bcond(condAE), loop256)
		f.patchBranch19(skip256, f.a.Len())
	}
	f.cmpImm(n, 64, true)
	wideTail := f.a.Bcond(condB)
	wideLoop := f.a.Len()
	f.a.SubImm64(src, src, 64)
	f.a.SubImm64(dst, dst, 64)
	emit64(0)
	f.a.SubImm64(n, n, 64)
	f.cmpImm(n, 64, true)
	f.patchBranch19(f.a.Bcond(condAE), wideLoop)
	f.patchBranch19(wideTail, f.a.Len())
	f.cmpImm(n, 32, true)
	vecTail := f.a.Bcond(condB)
	f.a.SubImm64(src, src, 32)
	f.a.SubImm64(dst, dst, 32)
	if f.memcopyQPairs {
		f.a.LdpQ(vecs[0], vecs[1], src, 0)
		f.a.StpQ(vecs[0], vecs[1], dst, 0)
	} else {
		f.a.LdrQ(vecs[0], src, 0)
		f.a.LdrQ(vecs[1], src, 16)
		f.a.StrQ(dst, 0, vecs[0])
		f.a.StrQ(dst, 16, vecs[1])
	}
	f.a.SubImm64(n, n, 32)
	f.patchBranch19(vecTail, f.a.Len())
	f.cmpImm(n, 16, true)
	wordTail := f.a.Bcond(condB)
	f.a.SubImm64(src, src, 16)
	f.a.SubImm64(dst, dst, 16)
	f.a.LdrQ(vecs[0], src, 0)
	f.a.StrQ(dst, 0, vecs[0])
	f.a.SubImm64(n, n, 16)
	f.patchBranch19(wordTail, f.a.Len())
	f.cmpImm(n, 8, true)
	byteTail := f.a.Bcond(condB)
	f.a.SubImm64(src, src, 8)
	f.a.SubImm64(dst, dst, 8)
	f.a.Load64(X16, src, 0)
	f.a.Store64(X16, dst, 0)
	f.a.SubImm64(n, n, 8)
	f.patchBranch19(byteTail, f.a.Len())
	done := f.a.Cbz64(n)
	loop := f.a.Len()
	f.a.SubImm64(src, src, 1)
	f.a.SubImm64(dst, dst, 1)
	f.a.Ldrb(X16, src, 0)
	f.a.Strb(X16, dst, 0)
	f.a.SubImm64(n, n, 1)
	f.patchBranch19(f.a.Cbnz64(n), loop)
	f.patchBranch19(done, f.a.Len())
	f.patchBranch19(skip, f.a.Len())
}

// fillLoop emits a forward byte-fill loop (the arm64 analog of `rep stosb`):
// write aligned 1024-byte NEON groups while possible, then 64-, 32-, 16-, and 8-byte chunks
// and a byte tail.
func (f *zT1Body) fillLoop(dst, pat, n Reg) {
	vec := f.allocFReg(0)
	skip := f.a.Cbz64(n)
	f.a.FmovFromGpr(vec, pat, true)
	f.a.NeonInsD(vec, pat, 1)
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) {
		// DC ZVA is optional at EL0. Admit only allowed 64/128-byte blocks,
		// and zero a complete in-range prefix before aligning the cursor.
		nonzero := f.a.Cbnz64(pat)
		f.cmpImm(n, 1024, true)
		short := f.a.Bcond(condB)
		f.a.ReadDCZID(X16)
		f.a.AndImm32(X16, X16, 31) // DZP plus log2(block bytes / 4).
		f.a.SubImm32(X16, X16, 4)
		f.cmpImm(X16, 1, false)
		unsupported := f.a.Bcond(condA)
		f.a.MovImm64(X12, 64)
		f.a.Lslv64(X12, X12, X16)
		for offset := int32(0); offset < 128; offset += 32 {
			f.a.StpQ(vec, vec, dst, offset)
		}
		f.a.SubImm64(X17, X12, 1)
		f.a.And64(X16, dst, X17)
		f.a.Sub64(X16, X12, X16)
		f.a.Add64(dst, dst, X16)
		f.a.Sub64(n, n, X16)
		loop := f.a.Len()
		f.a.CmpReg64(n, X12)
		tail := f.a.Bcond(condB)
		f.a.ZeroCacheLine(dst)
		f.a.Add64(dst, dst, X12)
		f.a.Sub64(n, n, X12)
		f.patchBranch26(f.a.Branch(), loop)
		f.patchBranch19(tail, f.a.Len())
		f.patchBranch19(nonzero, f.a.Len())
		f.patchBranch19(short, f.a.Len())
		f.patchBranch19(unsupported, f.a.Len())
	}
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) {
		f.cmpImm(n, 256, true)
		small := f.a.Bcond(condB)
		f.a.AndImm64(X16, dst, 31)
		aligned := f.a.Cbz64(X16)
		// Repeated fill stores are safe. Write an in-range prefix before
		// advancing to the first 32-byte aligned streaming destination.
		f.a.StpQ(vec, vec, dst, 0)
		f.a.MovImm64(X17, 32)
		f.a.Sub64(X16, X17, X16)
		f.a.Add64(dst, dst, X16)
		f.a.Sub64(n, n, X16)
		f.patchBranch19(aligned, f.a.Len())
		f.patchBranch19(small, f.a.Len())
	}
	if buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkMemoryLoops) {
		f.cmpImm(n, 1024, true)
		skip1024 := f.a.Bcond(condB)
		loop1024 := f.a.Len()
		for offset := int32(0); offset < 1024; offset += 32 {
			f.a.StpQ(vec, vec, dst, offset)
		}
		f.a.AddImm64(dst, dst, 1024)
		f.a.SubImm64(n, n, 1024)
		f.cmpImm(n, 1024, true)
		f.patchBranch19(f.a.Bcond(condAE), loop1024)
		f.patchBranch19(skip1024, f.a.Len())
	}
	f.cmpImm(n, 64, true)
	wideTail := f.a.Bcond(condB)
	wideLoop := f.a.Len()
	f.a.StpQ(vec, vec, dst, 0)
	f.a.StpQ(vec, vec, dst, 32)
	f.a.AddImm64(dst, dst, 64)
	f.a.SubImm64(n, n, 64)
	f.cmpImm(n, 64, true)
	f.patchBranch19(f.a.Bcond(condAE), wideLoop)
	f.patchBranch19(wideTail, f.a.Len())
	f.cmpImm(n, 32, true)
	vecTail := f.a.Bcond(condB)
	f.a.StpQ(vec, vec, dst, 0)
	f.a.AddImm64(dst, dst, 32)
	f.a.SubImm64(n, n, 32)
	f.patchBranch19(vecTail, f.a.Len())
	f.cmpImm(n, 16, true)
	wordTail := f.a.Bcond(condB)
	f.a.StrQ(dst, 0, vec)
	f.a.AddImm64(dst, dst, 16)
	f.a.SubImm64(n, n, 16)
	f.patchBranch19(wordTail, f.a.Len())
	f.cmpImm(n, 8, true)
	byteTail := f.a.Bcond(condB)
	f.a.Store64(pat, dst, 0)
	f.a.AddImm64(dst, dst, 8)
	f.a.SubImm64(n, n, 8)
	f.patchBranch19(byteTail, f.a.Len())
	done := f.a.Cbz64(n)
	loop := f.a.Len()
	f.a.Strb(pat, dst, 0)
	f.a.AddImm64(dst, dst, 1)
	f.a.SubImm64(n, n, 1)
	f.patchBranch19(f.a.Cbnz64(n), loop)
	f.patchBranch19(done, f.a.Len())
	f.patchBranch19(skip, f.a.Len())
}

// stageBulkOperands preserves the operand prefix while moving the three integer
// operands to the bulk helper's fixed registers. It follows the same capture,
// prefix flush, parallel move and deferred-load order used by register calls.
func (f *zT1Body) stageBulkOperands(targets [3]Reg) int {
	roots := f.rootsBottomToTop()
	d := len(roots)
	args := roots[d-3:]
	belowSlots := slotsOfTypes(f.logicalTypes(roots[:d-3]))
	var moves [3]regMove
	var deferred [3]deferredArg
	nMoves, nDeferred := 0, 0
	savedPinned := f.pinned
	for i, id := range args {
		root := f.s.node(id)
		capture := root.isDeferred()
		if root.elemKind() == ekValue {
			switch root.st.kind {
			case stReg, stLocalReg, stGlobReg, stMemRef, stFPSpill:
				capture = true
			case stSlot:
				capture = root.st.slotIndex() < belowSlots
			}
		}
		if capture {
			var reg Reg
			if root.elemKind() == ekValue && root.st.kind == stLocalReg {
				reg = root.st.reg
			} else {
				reg = f.materialize(root)
			}
			f.pinned = f.pinned.add(reg)
			moves[nMoves] = regMove{dst: targets[i], src: reg}
			nMoves++
		} else {
			deferred[nDeferred] = deferredArg{target: targets[i], root: id}
			nDeferred++
		}
	}
	f.flushBelow(f.s.node(args[0]))
	f.pinned = savedPinned
	var checkMoves func()
	if regallocCheckEnabled {
		checkMoves = f.checkBeginRegMoves(moves[:nMoves], false)
		defer checkMoves()
	}
	resolveRegMoves(moves[:nMoves], func(dst, src Reg) { f.a.MovReg64(dst, src) }, func(a, b Reg) {
		f.a.MovReg64(X16, a)
		f.a.MovReg64(a, b)
		f.a.MovReg64(b, X16)
	})
	if regallocCheckEnabled {
		checkMoves()
	}
	for _, arg := range deferred[:nDeferred] {
		root := f.s.node(arg.root)
		switch root.st.kind {
		case stConst:
			f.loadConst(arg.target, root.st)
		case stSlot:
			f.ld64(arg.target, SP, f.spillOff(root.st.slotIndex()))
		case stLocalRef:
			f.ld64(arg.target, SP, f.localOff(root.st.index()))
		default:
			panic("arm64: unsupported bulk operand")
		}
	}
	return d
}

// memoryCopy lowers memory.copy with memmove semantics (overlap-safe). The
// address-width operands are staged in X9/X10/X11; the bulk hint excludes
// fixed scratch registers from long-lived local/global pins.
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
	if !f.memoryAddr64(dstMemory) && !f.memoryAddr64(srcMemory) {
		if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
			if n := uint64(uint32(top.st.cval)); n <= 64 {
				f.stats.peep("memcopy-unroll")
				f.memoryCopyConst(int(n), dstMemory, srcMemory)
				return nil
			}
		}
	}
	f.materializePendingLoads()
	const dst, src, count, scratch = X9, X10, X11, X12
	d := f.stageBulkOperands([3]Reg{dst, src, count})
	if !f.memoryAddr64(dstMemory) {
		f.a.MovReg32(dst, dst)
	}
	if !f.memoryAddr64(srcMemory) {
		f.a.MovReg32(src, src)
	}
	if !f.memoryAddr64(dstMemory) || !f.memoryAddr64(srcMemory) {
		f.a.MovReg32(count, count)
	}
	f.absoluteBulkAddr(dstMemory, dst, count)
	f.absoluteBulkAddr(srcMemory, src, count)
	if filled {
		// Source and destination checks still precede every copy write. The
		// proven uniform source removes only the redundant source reads.
		f.a.MovImm64(X14, uint64(fillByte)*0x0101010101010101)
		f.fillLoop(dst, X14, count)
		f.setDepth(d - 3)
		f.stats.peep("bulk-fill-copy-forward")
		return nil
	}
	if f.memcopyQPairs {
		f.stats.peep("memcopy-qpairs")
	}

	// Hybrid dispatch: small dynamic copies take an inline 8-byte-chunk memmove
	// loop (WARP emitMemcpyNoBoundsCheck) — the byte-copy loop's per-element cost
	// dominates the string-append copies AssemblyScript's __renew makes constantly;
	// large copies fall through to the block byte-copy loops. joins26 collects the
	// unconditional B (imm26) exits, joins19 the CBZ (imm19) exits.
	// Three imm26 exits and two imm19 exits are emitted below. These are compiler-local
	// patch sites, not runtime state; append retains its ordinary growth path.
	var scratch26 [3]int
	var scratch19 [2]int
	joins26, joins19 := scratch26[:0], scratch19[:0]
	f.cmpImm(count, smallBulkMax, true)
	big := f.a.Bcond(condAE)

	f.cmpRR(src, dst, true)
	fwdSmall := f.a.Bcond(condA) // src > dst → forward copy is overlap-safe
	// dst >= src: copy backward, indexing [ptr+n-k] while counting n down.
	back8 := f.a.Len()
	f.cmpImm(count, 8, false)
	b8done := f.a.Bcond(condB)
	f.a.LoadIdx(scratch, src, count, -8, 8, false, true)
	f.a.StoreIdx(dst, count, scratch, -8, 8)
	f.a.SubImm32(count, count, 8) // n -= 8
	f.patchBranch26(f.a.Branch(), back8)
	f.patchBranch19(b8done, f.a.Len())
	if f.memcopyTail4 {
		f.cmpImm(count, 4, false)
		done := f.a.Bcond(condB)
		f.a.LoadIdx(scratch, src, count, -4, 4, false, false)
		f.a.StoreIdx(dst, count, scratch, -4, 4)
		f.a.SubImm32(count, count, 4)
		f.patchBranch19(done, f.a.Len())
	}
	joins19 = append(joins19, f.a.Cbz64(count)) // n == 0 → done
	back1 := f.a.Len()
	f.a.LoadIdx(scratch, src, count, -1, 1, false, false)
	f.a.StoreIdx(dst, count, scratch, -1, 1)
	f.a.SubImm32(count, count, 1)
	f.patchBranch19(f.a.Cbnz64(count), back1)
	joins26 = append(joins26, f.a.Branch())

	// src > dst: copy forward via a negative index climbing to zero (WARP's shape).
	f.patchBranch19(fwdSmall, f.a.Len())
	// Thirty-two bytes is a common small-array copy. Keep the scalar 8-byte store
	// width (which forwards efficiently into following i32 loads) but remove the
	// four counted-loop iterations when the dynamic length hits this exact shape.
	// Restrict the extra dispatch to call-free loop kernels with a bounded local
	// set; allocator-heavy string paths copy many other sizes and measurably lose
	// to even one additional branch in their hot helper.
	exact32 := -1
	if !f.usesCalls && f.hasLoop && f.nLocals >= 16 && f.nLocals <= 32 {
		f.cmpImm(count, 32, false)
		exact32 = f.a.Bcond(condE)
	}
	f.a.Add64(src, src, count)
	f.a.Add64(dst, dst, count)
	f.a.Sub64(count, ZR, count) // neg n (NEG = SUB from XZR)
	fwd8 := f.a.Len()
	f.cmpImmS(count, -8, true)
	f8done := f.a.Bcond(condG)
	f.a.LoadIdx(scratch, src, count, 0, 8, false, true)
	f.a.StoreIdx(dst, count, scratch, 0, 8)
	f.a.AddImm64(count, count, 8) // n += 8
	f.patchBranch26(f.a.Branch(), fwd8)
	f.patchBranch19(f8done, f.a.Len())
	if f.memcopyTail4 {
		f.cmpImmS(count, -4, true)
		done := f.a.Bcond(condG)
		f.a.LoadIdx(scratch, src, count, 0, 4, false, false)
		f.a.StoreIdx(dst, count, scratch, 0, 4)
		f.a.AddImm64(count, count, 4)
		f.patchBranch19(done, f.a.Len())
	}
	joins19 = append(joins19, f.a.Cbz64(count))
	fwd1 := f.a.Len()
	f.a.LoadIdx(scratch, src, count, 0, 1, false, false)
	f.a.StoreIdx(dst, count, scratch, 0, 1)
	f.a.AddImm64(count, count, 1)
	f.patchBranch19(f.a.Cbnz64(count), fwd1)
	joins26 = append(joins26, f.a.Branch())
	if exact32 >= 0 {
		f.patchBranch19(exact32, f.a.Len())
		for off := uint32(0); off < 32; off += 8 {
			f.a.Load32(X12, src, off)
			f.a.Load32(X13, src, off+4)
			f.a.Store32(X12, dst, off)
			f.a.Store32(X13, dst, off+4)
		}
		joins26 = append(joins26, f.a.Branch())
		f.stats.peep("memcopy-forward-32")
	}

	// Large: overlap-safe block copy. Copy backward only when the regions truly
	// overlap with dst ahead of src; a disjoint copy (dst >= src+n, e.g.
	// AssemblyScript __renew growing a buffer) is forward-safe, and the forward
	// byte loop is the common case — so route disjoint high-dst copies to the
	// forward loop instead of the slower backward one.
	f.patchBranch19(big, f.a.Len())
	f.cmpRR(dst, src, true)
	fwd := f.a.Bcond(condBE)                     // dst <= src → forward
	f.leaScaled(scratch, src, count, 0, 0, true) // scratch = src + n
	f.cmpRR(dst, scratch, true)
	fwdDisjoint := f.a.Bcond(condAE) // dst >= src+n → disjoint → forward
	f.copyBackLoop(dst, src, count)  // dst ahead of src and overlapping → backward
	done := f.a.Branch()
	f.patchBranch19(fwd, f.a.Len())
	f.patchBranch19(fwdDisjoint, f.a.Len())
	f.copyFwdLoop(dst, src, count) // forward
	f.patchBranch26(done, f.a.Len())
	for _, j := range joins26 {
		f.patchBranch26(j, f.a.Len())
	}
	for _, j := range joins19 {
		f.patchBranch19(j, f.a.Len())
	}
	f.setDepth(d - 3)
	return nil
}

// memoryFill lowers memory.fill (memset of the low byte of val) via a byte-fill
// loop.
func (f *zT1Body) memoryFill(r *wasm.Reader) error {
	f.filledCopyEnd = 0
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if !f.memoryAddr64(memoryIndex) {
		if top := f.s.back(); top != nil && top.elemKind() == ekValue && top.st.kind == stConst {
			if n := uint64(uint32(top.st.cval)); n <= 64 {
				f.memoryFillConst(int(n), memoryIndex)
				return nil
			}
		}
	}
	privateZero := f.privateZeroFill(memoryIndex)
	f.recordFilledCopy(r, memoryIndex)
	f.materializePendingLoads()
	f.flush()
	d := f.depth()
	countArg := f.s.back()
	valueArg := f.s.prev(countArg)
	dstArg := f.s.prev(valueArg)
	f.ld64(X9, SP, f.spillOff(dstArg.st.slotIndex()))    // dst offset
	f.ld64(X14, SP, f.spillOff(valueArg.st.slotIndex())) // fill byte (low 8 bits)
	f.ld64(X11, SP, f.spillOff(countArg.st.slotIndex())) // n
	if !f.memoryAddr64(memoryIndex) {
		f.a.MovReg32(X9, X9)
		f.a.MovReg32(X11, X11)
	}
	f.absoluteBulkAddr(memoryIndex, X9, X11)
	var zeroDone int
	var zeroSite privateZeroFillSite
	outline := privateZero && !f.a.ReserveBranch19
	if outline {
		f.a.CmpImm64LSL12(X11, privateZeroFillThreshold)
		short := f.a.Bcond(condB)
		zeroSite.entry = f.a.Branch()
		zeroSite.stores = f.a.Len()
		f.patchBranch19(short, zeroSite.stores)
	} else if privateZero {
		zeroDone = f.emitPrivateZeroFill()
	}

	// Byte-replicate the fill value once so the inline 8-byte chunk stores below
	// broadcast the pattern; the byte loop only reads the low byte.
	f.a.AndImm32(X14, X14, 0xFF) // keep the fill byte only
	f.a.MovImm64(X12, 0x0101010101010101)
	f.a.Mul64(X14, X14, X12) // replicate the byte across all 8 lanes

	// Small dynamic fills: inline 8-byte pattern stores; large fall through to the
	// byte-fill loop.
	f.cmpImm(X11, smallBulkMax, true)
	bigF := f.a.Bcond(condAE)
	fill8 := f.a.Len()
	f.cmpImm(X11, 8, false)
	f8done := f.a.Bcond(condB)
	f.a.StoreIdx(X9, X11, X14, -8, 8)
	f.a.SubImm32(X11, X11, 8)
	f.patchBranch26(f.a.Branch(), fill8)
	f.patchBranch19(f8done, f.a.Len())
	fillDone := f.a.Cbz64(X11)
	fill1 := f.a.Len()
	f.a.StoreIdx(X9, X11, X14, -1, 1)
	f.a.SubImm32(X11, X11, 1)
	f.patchBranch19(f.a.Cbnz64(X11), fill1)
	skipFill := f.a.Branch()
	f.patchBranch19(bigF, f.a.Len())
	f.fillLoop(X9, X14, X11) // [X9..] = X14[7:0], X11 times
	f.patchBranch26(skipFill, f.a.Len())
	f.patchBranch19(fillDone, f.a.Len())
	if outline {
		zeroSite.done = f.a.Len()
		f.privateZeroFillSites = append(f.privateZeroFillSites, zeroSite)
	} else if privateZero {
		f.patchBranch26(zeroDone, f.a.Len())
	}

	f.setDepth(d - 3)
	return nil
}

func (f *zT1Body) privateZeroFill(memory uint32) bool {
	if runtime.GOOS != "linux" || memory != 0 || f.m == nil || f.guardMode || f.interruptible ||
		f.threadedMemory0 || len(f.m.Memories) != 1 || f.m.ImportedMemCount() != 0 || f.m.Memories[0].Limits.Addr64 {
		return false
	}
	count := f.s.back()
	value := f.s.prev(f.s.baseOfValentBlock(count))
	if value.elemKind() != ekValue || value.st.kind != stConst || byte(value.st.cval) != 0 {
		return false
	}
	return count.elemKind() != ekValue || count.st.kind != stConst || uint32(count.st.cval) >= privateZeroFillThreshold
}

// memoryDirectoryEntry retains the original scaled fields for small indexes.
// For large valid directories, move their base by a page-aligned constant so
// every 32/64-bit field remains encodable without another scratch register.
// Module validation caps the directory at 4096 entries (at most 96 KiB).
func (f *zT1Body) memoryDirectoryEntry(dir Reg, memoryIndex uint32) int32 {
	offset := uint64(memoryIndex) * abi.MemoryDirEntryBytes
	if offset+abi.MemoryDirPolicyMaxPagesOffset <= 0xfff*4 {
		return int32(offset)
	}
	high := uint32(offset) &^ uint32(0xfff)
	f.a.AddImm64LSL12(dir, dir, high)
	return int32(offset & 0xfff)
}

// memorySize pushes the current linear-memory size in pages.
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
		f.ld32(out, linMemReg, -int32(bdCurPages))
	} else {
		dir := f.allocReg(maskOf(out))
		f.ld64(dir, linMemReg, -int32(offMemoryDirPtr))
		entry := f.memoryDirectoryEntry(dir, memoryIndex)
		f.ld64(dir, dir, entry+abi.MemoryDirBaseOffset)
		f.ld32(out, dir, -int32(bdCurPages))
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
// a pure size-cache update (matching the amd64 twin); the base never moves.
func (f *zT1Body) memoryGrow(r *wasm.Reader) error {
	memoryIndex, err := r.U32()
	if err != nil {
		return err
	}
	if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
		return f.sharedMemoryGrow(memoryIndex)
	}
	f.materializePendingTraps()
	f.invalidateBoundsCert()
	delta := f.materialize(f.popValue())
	f.pinned = f.pinned.add(delta)
	memory64 := f.memoryAddr64(memoryIndex)
	// Hoist all register allocations before any conditional branch so any spill
	// emitted by allocReg executes unconditionally on every path.
	res := f.allocReg(maskOf(delta))
	base := linMemReg
	entry := int32(memoryIndex) * abi.MemoryDirEntryBytes
	if memoryIndex != 0 {
		base = f.allocReg(maskOf(delta, res))
	}
	nw := f.allocReg(maskOf(delta, res, base))
	f.pinned = f.pinned.remove(delta)
	failDelta := -1
	if memory64 {
		f.a.LsrImm(nw, delta, 32, false)
		failDelta = f.zeroBranch(nw, true, false)
	}
	if memoryIndex != 0 {
		f.ld64(base, linMemReg, -int32(offMemoryDirPtr))
		entry = f.memoryDirectoryEntry(base, memoryIndex)
		f.ld64(base, base, entry)
	}
	f.ld32(res, base, -int32(bdCurPages))
	// memory.grow 0 cannot change memory state and always returns the current
	// size. Bypass maximum checks and cache publication; this operation is used
	// as a cheap size query by generated runtimes.
	zeroDelta := f.zeroBranch(delta, false, true)
	f.a.MovReg32(nw, res)
	f.a.Adds32(nw, nw, delta)
	failOverflow := f.a.Bcond(a64.CondCS)
	// Delta is dead after the addition. Reuse its register as tmp for the limit,
	// directory, and cache address to stay within the four-GP floor without
	// allocating after conditional branches.
	tmp := delta
	f.ld32(tmp, base, -int32(bdMaxPages))
	f.cmpRR(nw, tmp, false)
	failMax := f.a.Bcond(condA)
	f.ld64(tmp, linMemReg, -int32(offMemoryDirPtr))
	noPolicyDir := -1
	if memoryIndex == 0 {
		noPolicyDir = f.zeroBranch(tmp, true, true)
	}
	entry = f.memoryDirectoryEntry(tmp, memoryIndex)
	f.ld32(tmp, tmp, entry+abi.MemoryDirPolicyMaxPagesOffset)
	noPolicy := f.zeroBranch(tmp, false, true)
	f.cmpRR(nw, tmp, false)
	failPolicy := f.a.Bcond(condA)
	policyDone := f.a.Len()
	if noPolicyDir >= 0 {
		f.patchBranch19(noPolicyDir, policyDone)
	}
	f.patchBranch19(noPolicy, policyDone)
	f.st32(base, -int32(bdCurPages), nw)
	if memoryIndex != 0 {
		f.ld64(tmp, linMemReg, -int32(offMemoryDirPtr))
		entry = f.memoryDirectoryEntry(tmp, memoryIndex)
		f.st32(tmp, entry+abi.MemoryDirCurrentPagesOffset, nw)
	}
	if pageLog := f.memoryPageSizeLog2(memoryIndex); pageLog != 0 {
		f.shiftImm(shLSL, nw, pageLog, true)
	}
	if memoryIndex != 0 {
		f.st64(tmp, entry+abi.MemoryDirCurrentBytesOffset, nw)
	}
	f.a.SubImm64(tmp, base, uint32(bdCurBytes))
	f.a.Store64(nw, tmp, 0)
	f.st32(base, -8, nw) // legacy u32 cache; wraps only at exactly 4 GiB
	if memoryIndex == 0 && f.memSizeReg != regNone {
		// The successful path already has the new byte size in nw. Forward it to
		// the regional bounds cache instead of reloading the value just stored.
		f.a.MovReg64(f.memSizeReg, nw)
	} else if f.memSizeReg != regNone {
		// A nonzero import can alias memory zero; distinct memories must keep
		// their own primary bound rather than forwarding the grown size.
		// Shared primary memory caches its backing address instead of a size.
		f.loadMemoryCache()
	}
	if f.memSizeReg != regNone {
		if f.memLimitReg != regNone {
			f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
		}
	}

	done := f.a.Branch()
	if failDelta >= 0 {
		f.patchBranch19(failDelta, f.a.Len())
	}
	f.patchBranch19(failOverflow, f.a.Len())
	f.patchBranch19(failMax, f.a.Len())
	f.patchBranch19(failPolicy, f.a.Len())
	if memory64 {
		f.a.MovImm64(res, ^uint64(0))
	} else {
		f.a.MovImm64(res, uint64(0xffffffff))
	}
	if memoryIndex == 0 && f.memSizeReg != regNone {
		// Failure preserves the old memory size, so reload the cache only on this
		// path. Success forwarded nw before jumping here.
		f.ld64(f.memSizeReg, linMemReg, -int32(bdCurBytes))
		if f.memLimitReg != regNone {
			f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
		}
	}
	f.patchBranch26(done, f.a.Len())
	f.patchBranch19(zeroDelta, f.a.Len())
	f.release(nw)
	f.release(tmp)
	if memoryIndex != 0 {
		f.release(base)
	}
	if memory64 {
		f.pushReg(res, mtI64)
	} else {
		f.pushReg(res, mtI32)
	}
	return nil
}

// bulkBoundsCheck emits `trap unless base+n <= memBytes` for an unrolled bulk
// op. Constant paths always check, including signals-based mode: a zero-length
// operation has no later load/store to fault and must still reject base > size.
func (f *zT1Body) absoluteBulkAddr(memoryIndex uint32, offset, n Reg) {
	f.a.Adds64(X12, offset, n)
	f.trapIf(condAE, trapMemOOB)
	if !f.usesIndexedMemory(memoryIndex) {
		mb := f.memSizeReg
		if mb == regNone {
			mb = X13
			f.ld64(mb, linMemReg, -int32(bdCurBytes))
		}
		f.cmpRR(X12, mb, true)
		f.trapIf(condA, trapMemOOB)
		f.a.Add64(offset, offset, linMemReg)
		return
	}
	if memoryIndex == 0 && f.cachedSharedMemoryBase() != regNone {
		f.loadSharedMemoryBytes(X16, f.cachedSharedMemoryBase())
		f.cmpRR(X12, X16, true)
		f.trapIf(condA, trapMemOOB)
		f.a.Add64(offset, offset, f.cachedSharedMemoryBase())
		return
	}
	f.ld64(X13, linMemReg, -int32(offMemoryDirPtr))
	entry := f.memoryDirectoryEntry(X13, memoryIndex)
	if buildfeatures.Threads != 0 && f.memoryShared(memoryIndex) {
		f.ld64(X16, X13, entry+abi.MemoryDirBaseOffset)
		f.loadSharedMemoryBytes(X16, X16)
	} else {
		f.ld64(X16, X13, entry+abi.MemoryDirBaseOffset)
		f.ld64(X16, X16, -int32(bdCurBytes))
	}
	f.cmpRR(X12, X16, true)
	f.trapIf(condA, trapMemOOB)
	f.ld64(X12, X13, entry)
	f.a.Add64(offset, offset, X12)
}

// memoryShared selects the live shared extent instead of an instance directory snapshot.
func (f *zT1Fn) memoryShared(memoryIndex uint32) bool {
	if memoryIndex == 0 {
		return f.threadedMemory0
	}
	mt, ok := f.memoryType(memoryIndex)
	return ok && mt.Shared
}

func (f *zT1Body) minimumMemoryAccess(memoryIndex uint32, offset uint64, size int) bool {
	if !f.opt(optMemoryMinimumBounds) {
		return false
	}
	mt, ok := f.memoryType(memoryIndex)
	if !ok || !shared.ProvenMinimumAccess(mt, 0, offset, size) {
		return false
	}
	maximum, _ := f.unsignedAddressMaximum(f.s.back(), mt.Limits.Addr64, 32)
	return shared.ProvenMinimumAccess(mt, maximum, offset, size)
}

// The transient expression tree needs no new facts or per-local storage. A
// fixed node budget bounds recursive work; unknown expressions use the full
// unsigned domain. Address lowering still evaluates every source operation.
func (f *zT1Body) unsignedAddressMaximum(e *elem, wide bool, budget int) (uint64, int) {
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
		if !wide {
			if maximum, ok := f.localAddressMaximum(e); ok {
				return maximum, budget
			}
		}
		return limit, budget
	}
	if e.elemKind() != ekDeferred {
		return limit, budget
	}
	op := e.deferredOp()
	if wide && op == opZExt32 {
		return f.unsignedAddressMaximum(f.s.arg0(e), false, budget)
	}
	switch op {
	case opAdd, opAnd, opOr, opXor, opMul, opShl, opShrU:
	default:
		return limit, budget
	}
	left, right := f.s.arg0(e), f.s.arg1(e)
	// A constant-entry root loop may deliberately use a high unsigned counter
	// which wraps only in the address expression (for example, a negative
	// displacement counter walking a known positive memory span). Preserve its
	// proved interval through a constant add when both endpoints wrap equally.
	// This is narrower than generic modular range analysis and adds no retained
	// expression facts.
	if !wide && op == opAdd {
		base, constant := left, right
		if base != nil && base.elemKind() == ekValue && base.st.kind == stConst {
			base, constant = right, left
		}
		if constant != nil && constant.elemKind() == ekValue && constant.st.kind == stConst {
			if minimum, maximum, ok := f.rootLoopAddressRange(base); ok {
				bias := uint64(uint32(constant.st.cval))
				low, high := minimum+bias, maximum+bias
				if low>>32 == high>>32 {
					return uint64(uint32(high)), budget
				}
			}
		}
	}
	a, budget := f.unsignedAddressMaximum(left, wide, budget)
	b, budget := f.unsignedAddressMaximum(right, wide, budget)
	constant := uint64(0)
	known := right != nil && right.elemKind() == ekValue && right.st.kind == stConst && right.st.typ == typ
	if known {
		constant = uint64(right.st.cval)
	}
	return shared.UnsignedOperationMaximum(shared.IntOp(op), a, b, constant, known, wide), budget
}

func (f *zT1Body) conditionalBoundsSnapshot(setLocal int) [8]boundsCert {
	saved := f.boundsCerts
	for i := range saved {
		if saved[i].kind != 1 || int(saved[i].idx) == setLocal {
			saved[i] = boundsCert{}
		}
	}
	return saved
}

func (f *zT1Body) restoreConditionalBounds(saved [8]boundsCert) {
	for _, c := range saved {
		if c.kind != 0 {
			f.boundsCertUpdate(c.kind, c.idx, c.extent)
		}
	}
}

// unsignedAddressBound inspects at most sixteen deferred nodes. It does not
// materialize operands or discard their effects; unknown producers fail closed.
func (f *zT1Body) unsignedAddressBound(e *elem, remaining *int) (uint64, bool) {
	if e == nil || e.st.typ != mtI32 || *remaining <= 0 {
		return 0, false
	}
	(*remaining)--
	if e.elemKind() != ekValue && e.elemKind() != ekDeferred {
		return 0, false
	}
	if e.st.valueFacts().has(factBoolean) {
		return 1, true
	}
	if e.elemKind() == ekValue {
		if e.st.kind == stConst {
			return uint64(uint32(e.st.cval)), true
		}
		if e.st.kind == stMemRef && !e.st.memSigned() && e.st.memSize() > 0 && e.st.memSize() < 4 {
			return (uint64(1) << uint(8*e.st.memSize())) - 1, true
		}
		return 0, false
	}
	if e.elemKind() != ekDeferred {
		return 0, false
	}
	a, b := f.s.arg0(e), f.s.arg1(e)
	constant := func(x *elem) (uint32, bool) {
		if x != nil && x.elemKind() == ekValue && x.st.kind == stConst && x.st.typ == mtI32 {
			return uint32(x.st.cval), true
		}
		return 0, false
	}
	switch e.deferredOp() {
	case opAnd:
		if mask, ok := constant(b); ok {
			return uint64(mask), true
		}
		if mask, ok := constant(a); ok {
			return uint64(mask), true
		}
		if bound, ok := f.unsignedAddressBound(a, remaining); ok {
			return bound, true
		}
		return f.unsignedAddressBound(b, remaining)
	case opRemU:
		if divisor, ok := constant(b); ok && divisor != 0 {
			return uint64(divisor - 1), true
		}
	case opShrU:
		shift, ok := constant(b)
		if !ok {
			return 0, false
		}
		bound := uint64(^uint32(0))
		if known, ok := f.unsignedAddressBound(a, remaining); ok {
			bound = known
		}
		return bound >> (shift & 31), true
	case opShl:
		shift, ok := constant(b)
		if !ok {
			return 0, false
		}
		bound, ok := f.unsignedAddressBound(a, remaining)
		if !ok {
			return 0, false
		}
		bound <<= shift & 31
		if bound > 0xffffffff {
			return 0, false
		}
		return bound, true
	case opAdd, opMul:
		x, ok := f.unsignedAddressBound(a, remaining)
		if !ok {
			return 0, false
		}
		y, ok := f.unsignedAddressBound(b, remaining)
		if !ok {
			return 0, false
		}
		if e.deferredOp() == opAdd {
			x += y
		} else {
			x *= y
		}
		if x > 0xffffffff {
			return 0, false
		}
		return x, true
	}
	return 0, false
}

func (f *zT1Body) staticallyInBounds(off uint64, size int) bool {
	if f.m == nil || f.s == nil || off > 0xffffffff || size <= 0 {
		return false
	}
	remaining := 16
	bound, ok := f.unsignedAddressBound(f.s.back(), &remaining)
	if !ok {
		return false
	}
	memory, ok := f.m.MemoryType(0)
	if !ok || memory.Limits.Addr64 {
		return false
	}
	pageShift := memory.EffectivePageSizeLog2()
	if pageShift > 32 || memory.Limits.Min > (^uint64(0))>>pageShift {
		return false
	}
	return bound+off+uint64(size) <= memory.Limits.Min<<pageShift
}

type memLoadCacheEntry struct {
	endPC  uint32
	key    uint32 // local index or global index | memLoadCacheGlobalBit
	disp   int32
	reg    Reg
	size   uint8
	signed bool
	wide   bool
}

const memLoadCacheGlobalBit = uint32(1 << 30)

func (f *zT1Body) clearMemLoadCache() {
	f.memLoadCache = [4]memLoadCacheEntry{}
}

func (f *zT1Body) invalidateMemLoadKey(key uint32) {
	for i := range f.memLoadCache {
		if f.memLoadCache[i].endPC != 0 && f.memLoadCache[i].key == key {
			f.memLoadCache[i].endPC = 0
		}
	}
}

func (f *zT1Fn) recordMemLoadCache(key uint32, disp int32, size uint8, signed, wide bool, reg Reg) {
	if !f.opt(optStoreLoadFwd) || f.moduleEH || f.threadedMemory0 || f.memoryAddr64(0) || len(f.customInstructions) != 0 {
		return
	}
	if reg == SP || reg == X16 || reg == X17 || reg == ZR {
		return
	}
	// Replace any existing entry for the exact same (key, disp) or overwrite next slot.
	for i := range f.memLoadCache {
		e := &f.memLoadCache[i]
		if e.endPC != 0 && e.key == key && e.disp == disp && e.size == size && e.signed == signed && e.wide == wide {
			e.endPC = uint32(f.a.Len())
			e.reg = reg
			return
		}
	}
	f.memLoadCache[f.memLoadCacheNext&3] = memLoadCacheEntry{
		endPC:  uint32(f.a.Len()),
		key:    key,
		disp:   disp,
		reg:    reg,
		size:   size,
		signed: signed,
		wide:   wide,
	}
	f.memLoadCacheNext++
}

func (f *zT1Fn) lookupMemLoadCache(key uint32, disp int32, size uint8, signed, wide bool) (Reg, bool) {
	if !f.opt(optStoreLoadFwd) || f.moduleEH || f.threadedMemory0 || f.memoryAddr64(0) || len(f.customInstructions) != 0 {
		return regNone, false
	}
	for i := range f.memLoadCache {
		e := &f.memLoadCache[i]
		if e.endPC == 0 || e.key != key || e.disp != disp || e.size != size || e.signed != signed || e.wide != wide {
			continue
		}
		if f.verifyMemLoadCacheEntry(e.endPC, e.reg) {
			return e.reg, true
		}
		e.endPC = 0
	}
	return regNone, false
}

func (f *zT1Fn) verifyMemLoadCacheEntry(startPC uint32, source Reg) bool {
	start, end := int(startPC), f.a.Len()
	if end < start || end-start > 64 {
		return false
	}
	for pc := start; pc < end; pc += 4 {
		writes, ok := memLoadCacheWord(rdWord(f.a.B, pc))
		if !ok || writes&(uint32(1)<<source|uint32(1)<<linMemReg) != 0 {
			return false
		}
	}
	return true
}

// memLoadCacheWord verifies that an intervening AArch64 instruction cannot
// store to linear memory, branch, call, or clobber unknown GP registers.
func memLoadCacheWord(w uint32) (uint32, bool) {
	// Scalar unsigned-offset loads (any base) and stores ONLY to SP (frame).
	if w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 && w>>22&3 <= 1 {
		if w&(1<<22) != 0 {
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		return 0, (w>>5)&31 == 31 // SP frame store cannot alias linear memory
	}
	// FP/SIMD unsigned-offset loads (any base) and SP frame stores don't write GP or linear memory.
	if w&0x3b000000 == 0x39000000 && w&(1<<26) != 0 {
		if w&(1<<22) != 0 {
			return 0, true
		}
		return 0, (w>>5)&31 == 31
	}
	// Unscaled LDUR loads (no stores!).
	if w&0x3b200c00 == 0x38000000 && w&(1<<22) != 0 {
		if w&(1<<26) == 0 {
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		return 0, true
	}
	x, ok := guardedIntegerWord(w)
	return x.writes, ok
}

var bulkCopyVectorEnabled = true
var bulkMemoryLoopsEnabled = true

// Load the complete source before writing any destination bytes. Overlapping
// final vectors stay inside the checked span, including for unaligned lengths.
func (f *zT1Body) emitBulkCopyVector(n int, srcBase, src, dstBase, dst Reg) bool {
	if n < 16 || !(buildfeatures.BulkMemoryOperations != 0 && f.opt(optBulkCopyVector)) {
		return false
	}
	tail := n & 15
	exactTail := tail == 1 || tail == 2 || tail == 4 || tail == 8
	count := (n + 15) / 16
	if exactTail {
		count = n / 16
	}
	avoid := f.blockedFRegs(0)
	free := 0
	for _, r := range fpAllocRegs {
		if !avoid.has(r) {
			free++
		}
	}
	if free < count {
		return false
	}
	var regs [4]Reg
	var offsets [4]int32
	for i := 0; i < count; i++ {
		off := i * 16
		if !exactTail && i == count-1 {
			off = n - 16
		}
		offsets[i] = int32(off)
		regs[i] = f.allocFReg(avoid)
		avoid = avoid.add(regs[i])
		f.a.LdrQIdx(regs[i], srcBase, src, offsets[i])
	}
	tailReg := regNone
	if exactTail {
		tailReg = f.allocReg(maskOf(srcBase, src, dstBase, dst))
		f.a.LoadIdx(tailReg, srcBase, src, int32(count*16), tail, false, tail == 8)
	}
	for i := 0; i < count; i++ {
		f.a.StrQIdx(dstBase, dst, regs[i], offsets[i])
		f.releaseF(regs[i])
	}
	if tailReg != regNone {
		f.a.StoreIdx(dstBase, dst, tailReg, int32(count*16), tail)
		f.release(tailReg)
		f.stats.peep("memcopy-vector-exact-tail")
	}
	f.stats.peep("memcopy-vector")
	return true
}

var bulkFillCopyForwardEnabled = true

type bulkValueKey struct {
	value uint32
	local bool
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
	x := f.v128SplatScalar(v, 1)
	if owned {
		f.release(v)
	}
	addedPins := maskOf(x) &^ f.fpinned
	f.fpinned = f.fpinned.add(x)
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
	base, baseOwned := f.indexedMemoryBase(memoryIndex, maskOf(dst))
	for off := 0; off+16 < n; off += 16 {
		f.a.StrQIdx(base, dst, x, int32(off))
	}
	off := n - 16
	f.a.StrQIdx(base, dst, x, int32(off))
	if baseOwned {
		f.release(base)
	}
	f.fpinned &^= addedPins
	f.releaseF(x)
	if dstOwned {
		f.release(dst)
	}
}

var byteStorePairEnabled = true

var dominatedIndexedBaseEnabled = true

var dominatedIndexedKeyEnabled = true

// Control and helper opcodes end the proof even when they emit no native word.
// Every admitted native word is independently checked before forwarding.
var frameForwardOpcodes = [4]uint64{
	1<<0x01 | 3<<0x1a | 31<<0x20 | ((1<<23)-1)<<0x28,
	^uint64(1),
	^uint64(0),
	31,
}

// prepareLocalAddressBounds proves invariants over every assignment, rather
// than carrying assignment-version facts across control edges. Declared locals
// start at zero; parameters remain unknown. Only immediately adjacent constant,
// constant-mask, remainder, multiplication, and left-shift producers are admitted. Unknown writes
// invalidate a local for the entire function, including reads before the write.
// The independent bytecode/local limits bound the extra compilation work.
func (f *zT1Body) prepareLocalAddressBounds(body []byte) {
	if !f.opt(optMemoryMinimumBounds) || f.nLocals <= f.nParams || f.nLocals > 64 || len(body) > 4096 {
		return
	}
	memory, ok := f.memoryType(0)
	if !ok || memory.Limits.Addr64 || memory.Limits.Min == 0 {
		return
	}
	var bounds [64]uint32
	var invalid uint64
	var aligned8 uint64
	for i, typ := range f.localType {
		if i < f.nParams || typ != mtI32 {
			invalid |= uint64(1) << uint(i)
		} else {
			aligned8 |= uint64(1) << uint(i) // declared locals start at zero
		}
	}
	allLocals := uint64(1)<<uint(f.nLocals) - 1
	if invalid == allLocals && aligned8 == 0 {
		return
	}
	type producer struct {
		op       byte
		bound    uint32
		known    bool
		aligned8 bool
	}
	var previous, beforePrevious producer
	r := wasm.NewReader(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		current := producer{op: op}
		if op == 0x41 {
			value, err := r.I32()
			if err != nil {
				return
			}
			current.bound, current.known = uint32(value), true
			current.aligned8 = uint32(value)&7 == 0
		} else if op != 0x21 && op != 0x22 && (op < 0x45 || op > 0xc4) {
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
		}
		switch op {
		case 0x71: // i32.and: the immediately preceding constant is the RHS.
			if previous.op == 0x41 {
				current.bound, current.known = previous.bound, true
				current.aligned8 = previous.bound&7 == 0 || beforePrevious.aligned8
			}
		case 0x70: // i32.rem_u with a nonzero constant divisor.
			if previous.op == 0x41 && previous.bound != 0 {
				current.bound, current.known = previous.bound-1, true
			}
		case 0x74: // i32.shl: do not infer a wrapped upper bound.
			if previous.op == 0x41 {
				current.aligned8 = previous.bound&31 >= 3 || beforePrevious.aligned8
			}
			if previous.op == 0x41 && beforePrevious.known {
				maximum := uint64(beforePrevious.bound) << (previous.bound & 31)
				if maximum <= uint64(^uint32(0)) {
					current.bound, current.known = uint32(maximum), true
				}
			}
		case 0x6c: // multiplying by a multiple of eight clears the low three bits
			current.aligned8 = previous.op == 0x41 && (previous.aligned8 || beforePrevious.aligned8)
			if previous.op == 0x41 && beforePrevious.known {
				maximum := uint64(beforePrevious.bound) * uint64(previous.bound)
				if maximum <= uint64(^uint32(0)) {
					current.bound, current.known = uint32(maximum), true
				}
			}
		case 0x6a, 0x6b, 0x72, 0x73: // a known aligned producer and an aligned constant
			current.aligned8 = previous.op == 0x41 && previous.aligned8 && beforePrevious.aligned8
		case 0x21, 0x22: // local.set, local.tee
			index, err := r.U32()
			if err != nil || int(index) >= f.nLocals {
				return
			}
			bit := uint64(1) << index
			if !previous.aligned8 {
				aligned8 &^= bit
			}
			if !previous.known {
				invalid |= bit
			} else if previous.bound > bounds[index] {
				bounds[index] = previous.bound
			}
			// Both facts only weaken. Once every local is unknown and no
			// alignment survives, the remaining source cannot restore a proof.
			if invalid == allLocals && aligned8 == 0 {
				return
			}
		}
		beforePrevious, previous = previous, current
	}
	f.localAddressAligned8 = aligned8
	useful := false
	for i := 0; i < f.nLocals; i++ {
		if invalid&(uint64(1)<<uint(i)) != 0 {
			bounds[i] = ^uint32(0)
		}
		if bounds[i] != ^uint32(0) {
			useful = true
		}
	}
	if useful {
		f.localAddressBounds = append([]uint32(nil), bounds[:f.nLocals]...)
	}
}

var loopMemoryBaseEnabled = true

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

func (f *zT1Fn) finishTrapStubs(savedGPWrites regallocWriteMask, before int) {
	if regallocCheckEnabled {
		f.checkRestoreWrites(savedGPWrites)
	}
	f.stats.addGCTrapStubBytes(f.a.Len() - before)
}

func (f *zT1Fn) emitSharedTrapStubs() {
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

func (f *zT1Fn) emitTrapFromRegisters() {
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
func (f *zT1Body) memAddr64(off uint64, size int) (ea Reg, eaOwned bool, borrow int, disp int32) {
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

func (f *zT1Body) memAddrAt(memoryIndex uint32, off uint64, size int) (base, ea Reg, releaseBase, eaOwned bool, borrow int, disp int32) {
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
func (f *zT1Body) indexedMemAddr(memoryIndex uint32, off uint64, size int, borrowSharedBase bool) (base, ea Reg, disp int32) {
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
func (f *zT1Body) straightLineLoadExtent(r *wasm.Reader, kind uint8, idx uint32, extent int32) int32 {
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
func (f *zT1Body) boundsHoistable(kind uint8, idx uint32) bool {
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
func (f *zT1Body) trapUnlessLE(t, mb Reg) {
	f.cmpRR(t, mb, true)
	f.trapIf(condA, trapMemOOB)
}

// memoryInit lowers memory.init. The three i32 operands (dst, src, n) are read
// from canonical slots into the scratch registers X9/X10/X11. The source is
// immutable passive data, so a forward byte-copy loop is sufficient.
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
func (f *zT1Body) memoryInitConst(dataIdx uint32, n int) {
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
func (f *zT1Body) dataDrop(r *wasm.Reader) error {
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
func (f *zT1Body) emitPrivateZeroFill() int {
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

func (f *zT1Body) emitPrivateZeroEdge(dst, count Reg) {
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
func (f *zT1Fn) cachedSharedMemoryBase() Reg {
	if f.threadedMemory0 && f.memSizeReg == X27 && buildfeatures.Threads != 0 && f.opt(optSharedMemoryBase) {
		return f.memSizeReg
	}
	return regNone
}

func (f *zT1Fn) loadMemoryCache() {
	if f.cachedSharedMemoryBase() != regNone {
		f.ld64(f.memSizeReg, linMemReg, -int32(offMemoryDirPtr))
		f.ld64(f.memSizeReg, f.memSizeReg, abi.MemoryDirBaseOffset)
	} else {
		f.ld64(f.memSizeReg, linMemReg, -int32(bdCurBytes))
	}
}

// loadSharedMemoryBytes acquires the backing's authoritative size, rather
// than an instance directory snapshot that another grower can make stale.
func (f *zT1Body) loadSharedMemoryBytes(dst, base Reg) {
	f.a.SubImm64(dst, base, uint32(bdCurBytes))
	f.a.Ldar(dst, dst, 8)
}

func (f *zT1Fn) memoryPageSizeLog2(memoryIndex uint32) uint8 {
	if mt, ok := f.memoryType(memoryIndex); ok {
		return mt.EffectivePageSizeLog2()
	}
	return wasmPageLog
}

func (f *zT1Body) sharedMemorySize(memoryIndex uint32) {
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

func (f *zT1Body) sharedMemoryGrow(memoryIndex uint32) error {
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
func (f *zT1Body) emitSharedMemoryGrowZeroFastPath(slot int, memoryIndex uint32) int {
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

func (f *zT1Body) bulkDynamicBoundsCheck(base, n Reg, memoryIndex uint32) {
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

func (f *zT1Body) bulkBoundsCheck(base Reg, n int, memoryIndex uint32) {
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

func (f *zT1Body) indexedMemoryBase(memoryIndex uint32, avoid regMask) (Reg, bool) {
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
func (f *zT1Body) memoryFillConst(n int, memoryIndex uint32) {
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
func (f *zT1Body) memoryCopyConst(n int, dstMemory, srcMemory uint32) {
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

var memoryMinimumBoundsEnabled = true

// A narrow store followed by a load with the same width preserves the
// original i32 if its full interval fits the load's representation.
func (f *zT1Body) narrowStoredValueFits(value *elem, size int, signed bool) bool {
	limit := int64(1) << (size * 8)
	if !signed {
		maximum, _ := f.unsignedAddressMaximum(value, false, 32)
		return maximum < uint64(limit)
	}
	limit /= 2
	base, _, bias := f.splitConstantBias(value)
	if bias < -limit || bias >= limit {
		return false
	}
	maximum, _ := f.unsignedAddressMaximum(base, false, 32)
	return int64(maximum)+bias < limit
}

func (f *zT1Body) splitConstantBias(value *elem) (base, constant *elem, bias int64) {
	if value.elemKind() == ekDeferred && (value.deferredOp() == opAdd || value.deferredOp() == opSub) {
		left, right := f.s.arg0(value), f.s.arg1(value)
		if value.deferredOp() == opAdd && left != nil && left.elemKind() == ekValue && left.st.kind == stConst {
			left, right = right, left
		}
		if right != nil && right.elemKind() == ekValue && right.st.kind == stConst {
			bias = int64(int32(right.st.cval))
			if value.deferredOp() == opSub {
				bias = -bias
			}
			return left, right, bias
		}
	}
	return value, nil, 0
}

var regionalMemoryReadEnabled = true

// Detached regional references ordinarily need snapshots because eviction can
// no longer find them on the operand stack. An immediate memory address instead
// lends its register only for memAddr, pinned until lowering finishes. A load
// then publishes a tracked memRef; a store pins the returned address immediately.
func (f *zT1Body) popRegionalMemoryAddress() (*elem, bool) {
	return f.popValue(), false
}

// A conditional branch leaves the fallthrough path dominated by the checks
// immediately preceding it. A normal flush clears these facts for joins, but
// the fallthrough may retain local certificates whose source did not change.
// The usual control-boundary invalidation still applies at the eventual join.
var conditionalBoundsEnabled = true

// The proof covers plain i32 pairs, with no intervening atomic access.
// Only the immediately following identical pure address and full-width ordinary
// load may reuse this store's value. The real store and its bounds check remain.
// No intervening access, synchronization, callback, local write or trap is
// skipped. In the relaxed model this load may read its own preceding write;
// there is no intervening synchronization to order another write between them.
func (f *zT1Body) inspectIndexedStoredLoad(source *wasm.Reader, memoryIndex uint32, off uint64, size int, typ machineType) (int, bool) {
	if len(f.customInstructions) != 0 || size != 4 || typ != mtI32 {
		return 0, false
	}
	if memoryIndex == 0 {
		if !f.sharedStoreForward {
			return 0, false
		}
	} else {
		// Preserve the established ordering of mixed shared/private accesses.
		if f.threadedMemory0 || !f.storeForwardOK || profileEnabled && f.stats != nil && f.stats.RecordSources {
			return 0, false
		}
		memory, ok := f.memoryType(memoryIndex)
		if !ok || memory.Shared || memory.Limits.Addr64 {
			return 0, false
		}
	}
	end, op := f.inspectRepeatedStoredLoad(source, f.s.back(), memoryIndex, off, size)
	return end, op != 0
}

// If the reload preserves the full value and the next add cancels its bias,
// keep the original base for the forwarded result. Only the store needs the
// biased register.
func (f *zT1Body) forwardUnbiasedStore(source *wasm.Reader, value *elem, loadEnd int) (stored, forwarded Reg, end int) {
	base, constant, bias := f.splitConstantBias(value)
	if constant == nil || !base.isDeferred() || bias == 0 || bias < -4095 || bias > 4095 {
		return regNone, regNone, loadEnd
	}
	r := *source
	if err := r.JumpTo(loadEnd); err != nil {
		return regNone, regNone, loadEnd
	}
	if op, err := r.Byte(); err != nil || op != 0x41 {
		return regNone, regNone, loadEnd
	}
	if inverse, err := r.I32(); err != nil || int64(inverse) != -bias {
		return regNone, regNone, loadEnd
	}
	if op, err := r.Byte(); err != nil || op != 0x6a {
		return regNone, regNone, loadEnd
	}

	forwarded = f.materialize(base)
	f.pinned = f.pinned.add(forwarded)
	stored = f.allocReg(maskOf(forwarded))
	f.addDisp(stored, forwarded, int32(bias), false)
	f.erase(value)
	f.erase(constant)
	f.erase(base)
	return stored, forwarded, r.Offset()
}
