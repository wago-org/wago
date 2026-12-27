// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	goruntime "runtime"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// zeroBranch emits a branch on a register's zero/nonzero value. Every caller is
// an explicit compiler-authored test whose next consumer is this branch, so no
// later instruction observes the CMP flags removed by the compact form.
func (f *fn) zeroBranch(reg Reg, wide, onZero bool) int {
	f.stats.peep("direct-zero-branch")
	return f.emitZeroBranch(reg, wide, onZero)
}

func (f *fn) emitZeroBranch(reg Reg, wide, onZero bool) int {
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

func (f *fn) trapIfZero(reg Reg, wide, onZero bool, code uint32) {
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
func (f *fn) trapAlways(code uint32) {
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
func (f *fn) boundsCertCovers(kind uint8, idx uint32, extent int32) bool {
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
func (f *fn) boundsCertUpdate(kind uint8, idx uint32, extent int32) {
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
func (f *fn) inLoop() bool {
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
func (f *fn) nextLoadMatchesStore(r *wasm.Reader, addrLocal int, off uint64, size int, typ machineType) bool {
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
func (f *fn) bulkCopyRegs() [4]Reg {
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
func (f *fn) copyFwdLoop(dst, src, n Reg) {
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
func (f *fn) copyBackLoop(dst, src, n Reg) {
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
func (f *fn) fillLoop(dst, pat, n Reg) {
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
func (f *fn) stageBulkOperands(targets [3]Reg) int {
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
func (f *fn) memoryCopy(r *wasm.Reader) error {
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
func (f *fn) memoryFill(r *wasm.Reader) error {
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

func (f *fn) privateZeroFill(memory uint32) bool {
	if goruntime.GOOS != "linux" || memory != 0 || f.m == nil || f.guardMode || f.interruptible ||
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
func (f *fn) memoryDirectoryEntry(dir Reg, memoryIndex uint32) int32 {
	offset := uint64(memoryIndex) * abi.MemoryDirEntryBytes
	if offset+abi.MemoryDirPolicyMaxPagesOffset <= 0xfff*4 {
		return int32(offset)
	}
	high := uint32(offset) &^ uint32(0xfff)
	f.a.AddImm64LSL12(dir, dir, high)
	return int32(offset & 0xfff)
}

// memorySize pushes the current linear-memory size in pages.
func (f *fn) memorySize(r *wasm.Reader) error {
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
func (f *fn) memoryGrow(r *wasm.Reader) error {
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
func (f *fn) absoluteBulkAddr(memoryIndex uint32, offset, n Reg) {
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
func (f *fn) memoryShared(memoryIndex uint32) bool {
	if memoryIndex == 0 {
		return f.threadedMemory0
	}
	mt, ok := f.memoryType(memoryIndex)
	return ok && mt.Shared
}
