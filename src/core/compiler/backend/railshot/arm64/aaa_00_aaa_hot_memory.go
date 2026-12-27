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
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Settle only byte-check padding before optional generated loop prefixes.
// The ordinary phase padding may contain unrelated removals, whose established
// placement remains unchanged. This runs before either fast or scalar backedge.
func (f *fn) settleByteBoundsPhase() {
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
func (f *fn) emitTrapRecord(code, function uint32) {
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

func (f *fn) emitTrapUnwind() {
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
func (f *fn) emitInterruptCheck(preserveLayout bool) {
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
func (f *fn) trapIf(cc Cond, code uint32) {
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

func (f *fn) trapSite(branch int) trapSite {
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
func (f *fn) prepareEntryTrapPins() {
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
func (f *fn) emitTrapStubs() {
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
func (f *fn) memAddr(off uint64, size int, aliasPinned bool, rangeExtent int32, guard bool) (ea Reg, eaOwned bool, borrow int, disp int32) {
	ea, eaOwned, borrow, disp, _ = f.memAddrMode(off, size, aliasPinned, rangeExtent, guard, false)
	return
}

// memAddrMode optionally leaves an otherwise noncanonical memory32 index in
// its W-register form when the eventual load can encode UXTW itself.
// Explicit bounds arithmetic still receives the canonical 64-bit value.
func (f *fn) memAddrMode(off uint64, size int, aliasPinned bool, rangeExtent int32, guard, allowUXTW bool) (ea Reg, eaOwned bool, borrow int, disp int32, uxtw bool) {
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
func (f *fn) usesIndexedMemory(index uint32) bool {
	return buildfeatures.MultiMemory != 0 && index != 0 ||
		buildfeatures.Threads != 0 && f.threadedMemory0
}

func (f *fn) readMemArg(r *wasm.Reader) (memoryIndex uint32, off uint64, err error) {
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

func (f *fn) loadDefinedAddressLocal(e *elem) bool {
	return e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stLocalRef) &&
		e.st.aux < 64 && f.loadDefinedLocals&(uint64(1)<<e.st.aux) != 0
}

// invalidateBoundsCert drops every straight-line bounds certificate.
func (f *fn) invalidateBoundsCert() {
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
func (f *fn) invalidateBoundsCertFor(kind uint8, idx uint32) {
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
func (f *fn) loadRangeExtent(r *wasm.Reader, off uint64, size int) int32 {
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
func (f *fn) memLoad(r *wasm.Reader, size int, signed, wide bool) error {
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
func (f *fn) memStore(r *wasm.Reader, size int) error {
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
		read = checkProtectRead(f, vreg, false, vtyp.is64())
	}
	addrLocal, addrOK := localAddressKey(f.s.back())
	ea, eaOwned, _, disp, uxtw := f.memAddrMode(off, size, true, 0, guard, true)
	f.pinned = f.pinned.add(ea)
	f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, size)
	if regallocCheckEnabled {
		checkRestoreRead(f, read)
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
	if !address64 && f.storeForwardOK && vOwned && addrOK &&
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
func (f *fn) prepareStoreForward(op byte) {
	if !f.storeFwd.valid {
		return
	}
	if op == 0x20 || (op >= 0x28 && op <= 0x35) { // local.get or scalar load
		return
	}
	f.invalidateStoreForward()
}

func (f *fn) invalidateStoreForward() {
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

func (f *fn) forwardStoredLoad(off uint64, size int, signed, wide bool) bool {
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
func (f *fn) emitPrivateZeroFillStubs() {
	for _, site := range f.privateZeroFillSites {
		f.patchBranch26(site.entry, f.a.Len())
		done := f.emitPrivateZeroFill()
		f.patchBranch26(f.a.Branch(), site.stores)
		f.patchBranch26(done, site.done)
	}
}
