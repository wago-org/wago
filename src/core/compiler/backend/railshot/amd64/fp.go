// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"encoding/binary"
	"math"
	"os"
	"runtime"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// floatBits returns the bit pattern of v in the given float width.
func floatBits(v float64, f64 bool) uint64 {
	if f64 {
		return math.Float64bits(v)
	}
	return uint64(math.Float32bits(float32(v)))
}

// Floating point (f32/f64), ported from WARP's SSE lowering with the NaN- and
// signed-zero-correct sequences src/core/encoder/amd64 uses. Floats are handled eagerly:
// operands are materialized into XMM registers by a parallel allocator (fregUser/
// fpinned) and the result is pushed as an XMM-resident value. XMM and GP register
// namespaces are independent, so the integer condense engine is untouched.

// --- XMM allocator ---

func (f *fn) occupyF(e *elem, r Reg) {
	f.s.forgetSpill(e)
	if regallocCheckEnabled {
		f.checkOccupy(e, r, true)
	}

	f.s.canonicalSlots = false
	f.fregUser[r] = e
	if e.isDeferred() && e.valueType() != mtNone {
		e.st.typ = e.valueType()
	}
	e.setElemKind(ekValue)
	e.st.kind, e.st.reg, e.st.cval, e.st.aux = stReg, r, 0, 0
	if e.st.hasGCRoot() && e.st.hasLogicalRoot() {
		f.s.hasGCRoots = true
	}
}

func (f *fn) releaseF(r Reg) {
	if r != regNone {
		f.fregUser[r] = nil
	}
}

type floatConstReg struct {
	typ  machineType
	bits int64
	reg  Reg
}

func (f *fn) fconstMask() regMask {
	m := f.freserved
	for _, c := range f.fconsts {
		m = m.add(c.reg)
	}
	return m
}

// freeFReg finds an unowned XMM register without spilling or relinquishing a
// local pin. Function-persistent constants cannot borrow a local's register.
func (f *fn) freeFReg(avoid regMask) Reg {
	block := avoid.union(f.fpinned).union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	for r := Reg(0); r < 16; r++ {
		if f.fregUser[r] == nil && !block.has(r) {
			return r
		}
	}
	return regNone
}

// allocFReg returns a free XMM register, spilling the deepest float-resident stack
// value if none is free.
func (f *fn) allocFReg(avoid regMask) Reg {
	if r := f.freeFReg(avoid); r != regNone {
		return r
	}
	// Exclude f.fpinnedLocalMask: a stack value sitting in a relinquished
	// pinned-local XMM register has f.fregUser[r] == e and is spillable.
	block := avoid.union(f.fpinned).union(f.fconstMask()).union(f.v128ConstMask())
	for e := f.s.firstUnspilled(); e != f.s.head; e = f.s.next(e) {
		if e.isValue() && e.st.kind == stReg && e.st.typ.isXMM() && !block.has(e.st.reg) && f.fregUser[e.st.reg] == e {
			r := e.st.reg
			if profileEnabled {
				f.recordProfileFPressure(avoid, "fp-pressure-spill")
			}
			f.spillF(e)
			return r
		}
	}
	// Float and vector local pins are caches too. Home one at the exact pressure
	// point instead of recompiling the function without pins.
	if r := f.relinquishPinnedFLocal(avoid); r != regNone {
		if profileEnabled {
			f.recordProfileFPressure(avoid, "fp-pressure-local-relinquish")
		}
		return r
	}
	if profileEnabled {
		f.recordProfileFPressure(avoid, "fp-pressure-exhaustion")
	}
	panic(regExhausted{class: "FP/vector"})
}

func (f *fn) relinquishPinnedFLocal(avoid regMask) Reg {
	block := avoid.union(f.fpinned).union(f.fconstMask()).union(f.v128ConstMask())
	for i := len(f.pinnedLocals) - 1; i >= 0; i-- {
		x := f.pinnedLocals[i]
		d := f.locals[x]
		if !d.isFloat || d.state == lsConstZero || block.has(d.reg) || f.fregUser[d.reg] != nil {
			continue
		}
		borrowed := false
		for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
			if f.s.subtreeRefsLocal(e, x) {
				borrowed = true
				break
			}
		}
		if borrowed {
			continue
		}
		if d.state == lsReg {
			f.storeLocalReg(x, d.reg, true)
		}
		f.locals[x].state = lsMem
		f.pinRelinquished = true
		if diagnosticsEnabled && f.stats != nil {
			f.stats.PinRelinquishments++
		}
		f.stats.peep("fp-pin-relinquish")
		return d.reg
	}
	return regNone
}

// spillF evicts an XMM-resident float/vector value to a fresh frame slot.
func (f *fn) spillF(e *elem) {
	before := f.a.Len()
	defer func() { f.stats.addGCSpillReloadBytes(f.a.Len() - before) }()
	r := e.st.reg
	if e.st.typ == mtCustom {
		cold := f.s.elemCold(e)
		chunks := int((cold.custom.Size() + 31) / 32)
		slot := f.allocSpillSlots(chunks * 4)
		for i, reg := range cold.vregs {
			start := f.a.Len()
			f.a.YMovdquStoreDisp(RSP, f.spillOff(slot+i*4), reg)
			if profileEnabled {
				f.recordProfileCodeSite(start, "custom-spill")
			}
			f.fregUser[reg] = nil
		}
		f.replaceStorage(e, storage{kind: stSlot, typ: mtCustom, aux: uint32(slot)})
		return
	}
	if e.st.typ == mtV128 {
		slot := f.allocSpillSlots(2)
		f.mov128StoreDisp(RSP, f.spillOff(slot), r)
		if profileEnabled {
			f.recordProfileCodeSite(before, "vector-spill")
		}
		f.fregUser[r] = nil
		f.replaceStorage(e, storage{kind: stSlot, typ: e.st.typ, aux: uint32(slot)})
		return
	}
	slot := f.allocSpillSlot()
	f.a.FStoreDisp(RSP, f.spillOff(slot), r, true)
	if profileEnabled {
		f.recordProfileCodeSite(before, "fp-spill")
	}
	f.fregUser[r] = nil
	f.replaceStorage(e, storage{kind: stSlot, typ: e.st.typ, aux: uint32(slot)})
}

// materializeF ensures float value e lives in an XMM register and returns it.
func (f *fn) materializeF(e *elem) Reg {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	switch e.st.kind {
	case stReg:
		return e.st.reg
	case stConst:
		if !f.makesCalls && !f.syncHostCalls {
			if c, ok := f.floatConstReg(e.st); ok {
				x := f.allocFReg(maskOf(c))
				f.a.FMov(x, c, e.st.typ == mtF64)
				f.occupyF(e, x)
				return x
			}
		}
		x := f.allocFReg(0)
		f.loadFConst(x, e.st)
		f.occupyF(e, x)
		return x
	case stSlot:
		oldFloor := f.spillFloor
		if end := e.st.slotIndex() + e.st.typ.stackSlots(); end > f.spillFloor {
			f.spillFloor = end
		}
		x := f.allocFReg(0)
		f.spillFloor = oldFloor
		before := f.a.Len()
		f.a.FLoadDisp(x, RSP, f.spillOff(e.st.slotIndex()), true) // 8B; f32 uses the low 4
		if profileEnabled {
			f.recordProfileCodeSite(before, "fp-reload")
		}
		f.stats.addGCSpillReloadBytes(f.a.Len() - before)
		f.occupyF(e, x)
		return x
	case stLocalRef:
		x := f.allocFReg(0)
		f.loadFrameFloat(x, f.localAddr(e.st.index()), e.st.typ == mtF64)
		f.occupyF(e, x)
		return x
	case stLocalReg:
		// Borrowed pinned float local: if a sibling materialization relinquished
		// this local to its frame slot after it was popped off f.s, reload from
		// its home slot instead of reading the reused register.
		idx := e.st.index()
		if f.locals[idx].state == lsMem {
			x := f.allocFReg(0)
			f.loadFrameFloat(x, f.localAddr(idx), e.st.typ == mtF64)
			f.occupyF(e, x)
			return x
		}
		x := f.allocFReg(maskOf(e.st.reg))
		before := f.a.Len()
		f.a.FMov(x, e.st.reg, e.st.typ == mtF64)
		if profileEnabled {
			f.recordProfileCodeSite(before, "fp-borrow-copy")
		}
		f.occupyF(e, x)
		return x
	case stMemRef:
		x := f.allocFReg(0)
		f.loadFMemRef(x, e)
		f.releaseMemRef(e.st)
		f.occupyF(e, x)
		return x
	}
	panic("amd64: cannot materialize float storage")
}

// operandRegF returns a register holding e's value for READ-ONLY use as an SSE
// source operand (never written, so it need not be a private copy). A pinned float
// local is used directly and must not be released (owned=false); everything else is
// materialized into an owned scratch register the caller releases (owned=true).
// This avoids the movsd-to-scratch that materializeF emits for a pinned local when
// the value is only being read — the dominant per-op float overhead.
func (f *fn) operandRegF(e *elem) (reg Reg, owned bool) {
	if e.isValue() && e.st.kind == stLocalReg && f.locals[e.st.index()].state != lsMem {
		return e.st.reg, false
	}
	if e.isValue() && e.st.kind == stConst && e.st.typ.isFloat() && !f.makesCalls {
		if r, ok := f.floatConstReg(e.st); ok {
			return r, false
		}
	}
	return f.materializeF(e), true
}

func (f *fn) floatConstReg(st storage) (Reg, bool) {
	for _, c := range f.fconsts {
		if c.typ == st.typ && c.bits == st.cval {
			return c.reg, true
		}
	}
	return regNone, false
}

// preloadFloatConst installs a function-persistent constant before body
// lowering starts. Constants discovered later cannot be cached persistently:
// their first use may be inside one control-flow arm, while a later use is
// reachable from another arm that never initialized the register.
const (
	maxBaseFloatConsts     = 2
	maxExtraLoopFConsts    = 6
	extraFConstFreeReserve = 6
)

func (f *fn) freeFRegCount() int {
	blocked := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	n := 0
	for r := Reg(0); r < 16; r++ {
		if !blocked.has(r) && f.fregUser[r] == nil {
			n++
		}
	}
	return n
}

func (f *fn) preloadFloatConstWithLimit(st storage, limit, reserve int) (Reg, bool) {
	if r, ok := f.floatConstReg(st); ok {
		return r, true
	}
	if len(f.fconsts) >= limit {
		return regNone, false
	}
	if reserve > 0 && f.freeFRegCount() <= reserve {
		return regNone, false
	}
	x := f.freeFReg(0)
	if x == regNone {
		return regNone, false
	}
	f.loadFConst(x, st)
	f.fconsts = append(f.fconsts, floatConstReg{typ: st.typ, bits: st.cval, reg: x})
	if regallocCheckEnabled {
		f.checkImmutable(x, true, checkSize(st.typ))
	}
	return x, true
}

func (f *fn) preloadFloatConst(st storage) (Reg, bool) {
	return f.preloadFloatConstWithLimit(st, maxBaseFloatConsts, 0)
}

func (f *fn) preloadFloatConsts(code []byte) {
	if f.makesCalls || f.syncHostCalls {
		return
	}
	f.stats.peep("float-preload-scan")
	if floatConstRankingEnabled && len(f.fconsts) == 0 && len(code) <= floatConstRankingMaxBytes {
		choice, count, changed := f.rankFloatConsts(code)
		for _, st := range choice[:count] {
			f.preloadFloatConst(st)
		}
		if changed {
			f.stats.peep("float-preload-ranked")
		}
		f.preloadExtraLoopFloatConsts(code)
		f.funcFConstBase = len(f.fconsts)
		return
	}
	r := wasm.NewReader(code)
	for r.HasNext() && len(f.fconsts) < 2 {
		op, err := r.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x43: // f32.const
			bits, err := r.LEU32()
			if err != nil {
				return
			}
			f.preloadFloatConst(storage{kind: stConst, typ: mtF32, cval: int64(bits)})
		case 0x44: // f64.const
			bits, err := r.LEU64()
			if err != nil {
				return
			}
			f.preloadFloatConst(storage{kind: stConst, typ: mtF64, cval: int64(bits)})
		default:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
		}
	}
}

// pushFReg pushes an XMM-resident float value of the given type.
func (f *fn) pushFReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.fregUser[r] = e
	return e
}

// loadFConst materializes a float constant's bits into XMM r (via a GP scratch).
func (f *fn) loadFConst(r Reg, st storage) {
	f64 := st.typ == mtF64
	if f.opt(optV128ConstCache) {
		// Load from the trailing rip-relative constant pool with one MOVSD/MOVSS,
		// instead of building the bit pattern through a GPR (movabs + movq). Float-
		// heavy loops (float.run/spectralnorm/blake) otherwise rebuild every constant
		// each iteration once they overflow the tiny reserved-register cache.
		site := f.a.MovsRipPlaceholder(r, f64)
		if f64 {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], uint64(st.cval))
			f.recordConst(b[:], site)
		} else {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], uint32(st.cval))
			f.recordConst(b[:], site)
		}
		return
	}
	t := f.allocReg(0)
	if f64 {
		f.a.MovImm64(t, uint64(st.cval))
		f.a.MovGprToXmm(r, t, true)
	} else {
		f.a.MovImm32(t, int32(uint32(st.cval)))
		f.a.MovGprToXmm(r, t, false)
	}
	f.release(t)
}

// loadFMask materializes a 32/64-bit mask into XMM dst from the constant pool,
// with the older GP-scratch sequence retained as the optimization control.
func (f *fn) loadFMask(dst Reg, mask64 uint64, mask32 uint32, f64 bool) {
	if f.opt(optV128ConstCache) {
		bits := uint64(mask32)
		if f64 {
			bits = mask64
		}
		f.loadFConst(dst, storage{typ: mtOf2(f64), cval: int64(bits)})
		f.stats.peep("float-mask-const-pool")
		return
	}
	t := f.allocReg(0)
	if f64 {
		f.a.MovImm64(t, mask64)
		f.a.MovGprToXmm(dst, t, true)
	} else {
		f.a.MovImm32(t, int32(mask32))
		f.a.MovGprToXmm(dst, t, false)
	}
	f.release(t)
}

// IEEE-754 sign/magnitude masks for neg, abs, copysign.
const (
	fSignMask32 uint32 = 0x80000000
	fMagMask32  uint32 = 0x7FFFFFFF
	fSignMask64 uint64 = 0x8000000000000000
	fMagMask64  uint64 = 0x7FFFFFFFFFFFFFFF
)

// Rounding-mode immediates for ROUNDSS/SD (bit 3 suppresses the inexact
// exception, matching wasm's non-trapping rounding).
const (
	roundNearest byte = 0x08
	roundFloor   byte = 0x09
	roundCeil    byte = 0x0A
	roundTrunc   byte = 0x0B
)

// --- float op handlers ---

func (f *fn) fconst(bits uint64, typ machineType) {
	f.pushValue(storage{kind: stConst, typ: typ, cval: int64(bits)})
}

// WAGO_AMD64_NO_FLOAT_FRAME_MEM=1 is the rollback switch. Keep the default on
// the native platform qualified with execution and corpus gates.
var floatFrameMemEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_NO_FLOAT_FRAME_MEM") != "1"

// foldFloatMem admits exact-width deferred loads and canonical scalar frame
// homes as arithmetic memory operands. Pinned locals retain their register form.
func (f *fn) foldFloatMem(e *elem, f64 bool) bool {
	if !e.isValue() || e.st.typ != mtOf2(f64) {
		return false
	}
	if e.st.kind == stMemRef {
		return e.st.memSize() == fsize(f64)
	}
	return f.opt(optFloatFrameMem) && (e.st.kind == stSlot || e.st.kind == stLocalRef)
}

// fMemCommutable reports whether an SSE arithmetic memOp is commutative, so its
// operands may be swapped to expose a foldable memory operand: addss/addsd (0x58)
// and mulss/mulsd (0x59). subss/subsd and divss/divsd are not.
func fMemCommutable(memOp byte) bool { return memOp == 0x58 || memOp == 0x59 }

func (f *fn) fbin(memOp byte, f64 bool) {
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	defer func() { f.spillFloor = oldFloor }()
	b := f.popValue()
	a := f.popValue()
	if commuteFMemEnabled && fMemCommutable(memOp) && f.foldFloatMem(a, f64) && !f.foldFloatMem(b, f64) {
		a, b = b, a
		f.stats.peep("fcommute_mem")
	}
	if f.foldFloatMem(b, f64) {
		f.fbinMemRight(a, b, memOp, f64)
		return
	}
	s1, o1 := f.operandRegF(a)
	f.fpinned = f.fpinned.add(s1)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f, s1, true, f64)
	}
	s2, o2 := f.operandRegF(b)
	// Destination: reuse an owned operand's register in place (it is being
	// consumed), else a fresh register so a borrowed pinned local isn't clobbered.
	var dst Reg
	switch {
	case o1:
		dst = s1
	case o2:
		dst = s2
	default:
		// Both operands are borrowed pinned locals (or relinquished/cached
		// read-only sources); s1 is fpinned here, so avoid s2 explicitly too.
		dst = f.allocFReg(maskOf(s2))
	}
	f.fpinned = f.fpinned.remove(s1)
	if regallocCheckEnabled {
		checkRestoreRead(f, read)
	}
	f.scalarBinary(memOp, dst, s1, s2, f64)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
	f.pushFReg(dst, mtOf2(f64))
}

func (f *fn) fbinInto(dst Reg, memOp byte, f64 bool) {
	oldFloor := f.spillFloor
	f.spillFloor = f.curSpillSlot()
	defer func() { f.spillFloor = oldFloor }()
	b := f.popValue()
	a := f.popValue()
	if hi, lo, ok := f.constantFloatDivision(memOp, f64, b); ok {
		src, owned := f.operandRegF(a)
		f.fpinned = f.fpinned.add(src)
		f.emitConstantFloatDivision(dst, src, uint64(b.st.cval), hi, lo)
		f.fpinned = f.fpinned.remove(src)
		if owned && dst != src {
			f.releaseF(src)
		}
		return
	}
	if commuteFMemEnabled && fMemCommutable(memOp) && f.foldFloatMem(a, f64) && !f.foldFloatMem(b, f64) {
		a, b = b, a
		f.stats.peep("fcommute_mem")
	}
	if f.foldFloatMem(b, f64) {
		f.fbinMemRightInto(dst, a, b, memOp, f64)
		return
	}
	s1, o1 := f.operandRegF(a)
	f.fpinned = f.fpinned.add(s1)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f, s1, true, f64)
	}
	s2, o2 := f.operandRegF(b)
	f.fpinned = f.fpinned.remove(s1)
	if regallocCheckEnabled {
		checkRestoreRead(f, read)
	}
	f.scalarBinary(memOp, dst, s1, s2, f64)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
}

func (f *fn) fbinMemRight(a, b *elem, memOp byte, f64 bool) {
	src, owned := f.operandRegF(a)
	useVEX := f.opt(optVEXFloatMem) && f.cpuHas(shared.AMD64AVX)
	dst := src
	if !owned {
		dst = f.allocFReg(maskOf(src))
		if !useVEX {
			f.a.FMov(dst, src, f64)
		}
	}
	if regallocCheckEnabled {
		f.checkConsumeMemRef(b)
	}
	f.emitFloatMemSource(dst, src, b.st, memOp, f64, useVEX)
	f.pushFReg(dst, mtOf2(f64))
}

func (f *fn) fbinMemRightInto(dst Reg, a, b *elem, memOp byte, f64 bool) {
	src, owned := f.operandRegF(a)
	useVEX := f.opt(optVEXFloatMem) && f.cpuHas(shared.AMD64AVX)
	if !useVEX && dst != src {
		f.a.FMov(dst, src, f64)
	}
	if regallocCheckEnabled {
		f.checkConsumeMemRef(b)
	}
	f.emitFloatMemSource(dst, src, b.st, memOp, f64, useVEX)
	if owned && dst != src {
		f.releaseF(src)
	}
}

// emitFloatMemSource folds one exact-width scalar source without allocating a
// temporary XMM. Frame locals and spill slots are canonical nontrapping homes.
func (f *fn) emitFloatMemSource(dst, src Reg, st storage, memOp byte, f64, useVEX bool) {
	if st.kind == stMemRef {
		addr := st.reg
		ownedAddr := false
		if borrow := st.memBorrow(); borrow >= 0 && f.locals[borrow].state == lsMem {
			addr = f.allocReg(0)
			f.loadFrameInt(addr, f.localAddr(borrow), f.localType[borrow])
			ownedAddr = true
		}
		if useVEX {
			f.a.VFMemIdx(memOp, dst, src, RBX, addr, st.memDisp(), f64)
		} else {
			f.a.SseIdx(scalarFloatPrefix(f64), memOp, dst, RBX, addr, st.memDisp())
		}
		if ownedAddr {
			f.release(addr)
		}
		f.releaseMemRef(st)
		return
	}
	var off int32
	if st.kind == stLocalRef {
		off = f.localAddr(st.index())
	} else {
		off = f.spillOff(st.slotIndex())
	}
	if useVEX {
		pp := byte(2)
		if f64 {
			pp = 3
		}
		f.a.VSseMemDisp(pp, memOp, dst, src, RSP, off)
	} else {
		f.a.FAluDisp(memOp, dst, RSP, off, f64)
	}
	f.stats.peep("float-frame-mem")
}

// scalarFMinMaxInto implements wasm min/max for one scalar lane, which x86
// minss/maxss get wrong on signed zeros and NaN. Branch on the ordered compare;
// equal uses bitwise zero fixups, distinct ordered operands use packed min/max,
// and unordered propagates a quiet NaN through scalar add.
func (f *fn) scalarFMinMaxInto(xa, xb Reg, f64, isMax bool) {
	f.a.Ucomis(xa, xb, f64)
	jnan := f.a.JccPlaceholder(condP)
	jdist := f.a.JccPlaceholder(condNE)

	var prefix, bitOp byte
	if f64 {
		prefix = 0x66
	}
	if isMax {
		bitOp = 0x54 // andps/pd: max(-0,+0) = +0
	} else {
		bitOp = 0x56 // orps/pd: min(+0,-0) = -0
	}
	f.a.SseRR(prefix, bitOp, xa, xb, false)
	jdone := f.a.JmpPlaceholder()

	f.a.PatchRel32(jdist, f.a.Len())
	packedPrefix := byte(0)
	if f64 {
		packedPrefix = 0x66
	}
	if isMax {
		f.a.SseRR(packedPrefix, 0x5F, xa, xb, false) // maxps/pd
	} else {
		f.a.SseRR(packedPrefix, 0x5D, xa, xb, false) // minps/pd
	}
	jdone2 := f.a.JmpPlaceholder()

	f.a.PatchRel32(jnan, f.a.Len())
	f.a.FAdd(xa, xb, f64) // NaN + x -> quiet NaN.

	f.a.PatchRel32(jdone, f.a.Len())
	f.a.PatchRel32(jdone2, f.a.Len())
}

// fminmax lowers scalar wasm min/max through the shared lane helper used by SIMD.
func (f *fn) fminmax(f64, isMax bool) {
	oldFloor := f.spillFloor
	if floor := f.curSpillSlot(); floor > f.spillFloor {
		f.spillFloor = floor
	}
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeF(a)
	f.fpinned = f.fpinned.add(xa)
	xb, xbOwned := f.operandRegF(b) // read-only: compared and combined into xa
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.remove(xa)
	f.scalarFMinMaxInto(xa, xb, f64, isMax)
	if xbOwned {
		f.releaseF(xb)
	}
	f.pushFReg(xa, mtOf2(f64))
}

func (f *fn) fsqrt(f64 bool) {
	src, owned := f.operandRegF(f.popValue())
	dst := src
	if !owned { // borrowed pinned local: write a fresh dest, leave the local intact
		dst = f.allocFReg(maskOf(src))
	}
	// VEX 3-operand vsqrtsd dst,src,src: sqrt(src) with the upper bits taken from
	// src, so the write to dst has no false dependency on dst's prior value (which
	// would serialize independent sqrts across a loop — see raytrace).
	if f.cpuHas(shared.AMD64AVX) {
		f.a.VFSqrt(dst, src, src, f64)
	} else {
		f.a.FSqrt(dst, src, f64)
	}
	f.pushFReg(dst, mtOf2(f64))
}

// fsignInto can write an immediate local assignment directly, eliminating the
// result copy. Both the AVX three-operand and SSE2 paths preserve source bits.
func (f *fn) fsignInto(dst Reg, op byte, mask64 uint64, mask32 uint32, f64 bool) Reg {
	saved := f.fpinned
	if dst != regNone {
		f.fpinned = f.fpinned.add(dst)
	}
	src, owned := f.operandRegF(f.popValue())
	f.fpinned = f.fpinned.add(src)
	m := f.allocFReg(0)
	f.fpinned = f.fpinned.add(m)
	f.loadFMask(m, mask64, mask32, f64)
	if dst == regNone {
		dst = src
		if !owned {
			dst = f.allocFReg(maskOf(src, m))
		}
	}
	var pp byte
	if f64 {
		pp = 0b01
	}
	f.scalarLogic(pp, op, dst, src, m)
	f.fpinned = saved
	f.releaseF(m)
	if owned && dst != src {
		f.releaseF(src)
	}
	return dst
}

func (f *fn) fsign(op byte, mask64 uint64, mask32 uint32, f64 bool) {
	f.pushFReg(f.fsignInto(regNone, op, mask64, mask32, f64), mtOf2(f64))
}

func (f *fn) fneg(f64 bool) { f.fsign(0x57, fSignMask64, fSignMask32, f64) }
func (f *fn) fabs(f64 bool) { f.fsign(0x54, fMagMask64, fMagMask32, f64) }

func (f *fn) fround(f64 bool, mode byte) {
	src, owned := f.operandRegF(f.popValue())
	dst := src
	if !owned { // borrowed pinned local: round into a fresh dest, leave the local intact
		dst = f.allocFReg(maskOf(src))
	}
	f.scalarRound(dst, src, f64, mode)
	f.pushFReg(dst, mtOf2(f64))
}

// fcopysign uses one mask through either of these equivalent identities:
//
//	b ^ ((a ^ b) & magnitudeMask)
//	a ^ ((a ^ b) & signMask)
//
// Select the form that can reuse an owned operand. The VEX three-operand
// sequence also reads pinned float locals directly instead of copying both.
func (f *fn) fcopysignInto(dst Reg, f64 bool) Reg {
	oldFloor := f.spillFloor
	if floor := f.curSpillSlot(); floor > f.spillFloor {
		f.spillFloor = floor
	}
	b := f.popValue()
	a := f.popValue()
	saved := f.fpinned
	if dst != regNone {
		f.fpinned = f.fpinned.add(dst)
	}
	xa, xaOwned := f.operandRegF(a)
	f.fpinned = f.fpinned.add(xa)
	xb, xbOwned := f.operandRegF(b)
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.add(xb)

	// The last XOR must read an original operand that the destination did
	// not overwrite. Equal inputs are an identity, including signaling NaNs.
	if xa == xb {
		if dst == regNone {
			dst = xa
			if !xaOwned && !xbOwned {
				dst = f.allocFReg(maskOf(xa))
			}
		}
		if dst != xa {
			f.a.FMov(dst, xa, f64)
		}
		f.fpinned = saved
		if (xaOwned || xbOwned) && dst != xa {
			f.releaseF(xa)
		}
		f.stats.peep("float-copysign-self")
		return dst
	}
	useMagnitude := false
	switch {
	case dst != regNone:
		useMagnitude = dst == xa
	case xbOwned:
		dst = xb // preserve a; finish with a ^ sign(a^b)
	case xaOwned:
		dst = xa
		useMagnitude = true // preserve b; finish with b ^ magnitude(a^b)
	default:
		dst = f.allocFReg(maskOf(xa, xb))
	}
	f.fpinned = f.fpinned.add(dst)
	m := f.allocFReg(maskOf(dst))
	f.fpinned = f.fpinned.add(m)
	if useMagnitude {
		f.loadFMask(m, fMagMask64, fMagMask32, f64)
	} else {
		f.loadFMask(m, fSignMask64, fSignMask32, f64)
	}
	var pp byte
	if f64 {
		pp = 0b01
	}
	f.scalarLogic(pp, 0x57, dst, xa, xb) // dst = a ^ b
	f.scalarLogic(pp, 0x54, dst, dst, m) // retain magnitude or sign difference
	if useMagnitude {
		f.scalarLogic(pp, 0x57, dst, xb, dst) // dst = b ^ magnitude(a^b)
	} else {
		f.scalarLogic(pp, 0x57, dst, xa, dst) // dst = a ^ sign(a^b)
	}
	f.releaseF(m)
	f.fpinned = saved
	if xaOwned && xa != dst {
		f.releaseF(xa)
	}
	if xbOwned && xb != dst {
		f.releaseF(xb)
	}
	f.stats.peep("fcopysign-xor-mask")
	return dst
}

func (f *fn) fcopysign(f64 bool) {
	f.pushFReg(f.fcopysignInto(regNone, f64), mtOf2(f64))
}

// fcmp lowers a NaN-correct float comparison to a 0/1 i32 result.
func (f *fn) fcmp(kind wOp, f64 bool) {
	oldFloor := f.spillFloor
	if floor := f.curSpillSlot(); floor > f.spillFloor {
		f.spillFloor = floor
	}
	b := f.popValue()
	a := f.popValue()
	xa, xaOwned := f.operandRegF(a) // read-only: only compared
	saved := f.fpinned
	f.fpinned = saved.add(xa)
	xb, xbOwned := f.operandRegF(b) // read-only: only compared
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.add(xb)
	dst := f.allocReg(0)
	f.emitFCmpSetcc(kind, xa, xb, f64, dst)
	f.fpinned = saved
	if xaOwned {
		f.releaseF(xa)
	}
	if xbOwned {
		f.releaseF(xb)
	}
	f.pushReg(dst, mtI32)
}

// emitFCmpSetcc emits a NaN-correct float comparison, landing a 0/1 i32 boolean
// in dst. Strict self-relations need only a zeroing instruction. The ordered ops (gt/ge/lt/le)
// use the CF-clear `above`/`above-equal` forms (via operand swap for lt/le) so
// unordered (NaN) yields false; eq/ne combine the equal/parity bits. Shared by
// fcmp (eager boolean).
func (f *fn) emitFCmpSetcc(kind wOp, xa, xb Reg, f64 bool, dst Reg) {
	if xa == xb {
		// Both inputs have already been evaluated. Strict self-relations are
		// always false; eq/le/ge are true exactly when the input is ordered.
		// Clear before producing flags and preserve the input bits.
		cc := condNP
		if kind == opNe {
			cc = condP
		}
		f.a.AluRR(aluTable[opXor].rr, dst, dst, false)
		if kind != opLtS && kind != opGtS {
			f.a.Ucomis(xa, xb, f64)
			f.a.SetccReg8(cc, dst)
		}
		f.stats.peep("float-self-compare-full-width")
		return
	}

	switch kind {
	case opEq, opNe:
		// Allocation can realize pending loads. Finish it before the flag
		// producer while both input XMM registers remain protected.
		t := f.allocReg(maskOf(dst))
		first, parity, combine := condE, condNP, opAnd
		if kind == opNe {
			first, parity, combine = condNE, condP, opOr
		}
		f.a.Ucomis(xa, xb, f64)
		f.a.SetccReg(first, dst)
		f.a.SetccReg(parity, t)
		f.a.AluRR(aluTable[combine].rr, dst, t, false)
		f.release(t)
	case opGtS: // fc gt
		f.a.Ucomis(xa, xb, f64)
		f.a.SetccReg(condA, dst)
	case opGeS: // fc ge
		f.a.Ucomis(xa, xb, f64)
		f.a.SetccReg(condAE, dst)
	case opLtS: // a<b == b>a (NaN-safe CF form)
		f.a.Ucomis(xb, xa, f64)
		f.a.SetccReg(condA, dst)
	case opLeS: // a<=b == b>=a
		f.a.Ucomis(xb, xa, f64)
		f.a.SetccReg(condAE, dst)
	}
}

// i2f converts a signed integer to float. srcWide selects an i64 source.
func (f *fn) i2f(f64, srcWide bool) {
	gpr := f.materialize(f.popValue())
	xmm := f.allocFReg(0)
	f.scalarZero(xmm) // break CVTSI2SD's false dep on xmm (loop pipelining)
	f.a.Cvtsi2f(xmm, gpr, f64, srcWide)
	f.release(gpr)
	f.pushFReg(xmm, mtOf2(f64))
}

// i2fU converts an unsigned integer to float. For u32, zero-extend to i64 and do
// a signed convert (exact). For u64 with the top bit set, halve round-to-odd.
func (f *fn) i2fU(f64, srcWide bool) {
	if !srcWide { // u32: zero-extend then signed i64 convert
		gpr := f.materialize(f.popValue())
		f.a.MovRegReg32(gpr, gpr) // clear upper 32
		xmm := f.allocFReg(0)
		// CVTSI2SD merges into the low 64 of xmm, so it carries a false dependency
		// on xmm's previous value — which serializes independent conversions across a
		// loop (each cvtsi2sd waits on the prior one via the reused register). Break
		// it with a zeroing idiom so the conversions/downstream ops pipeline.
		f.scalarZero(xmm)
		f.a.Cvtsi2f(xmm, gpr, f64, true)
		f.release(gpr)
		f.pushFReg(xmm, mtOf2(f64))
		return
	}
	gpr := f.materialize(f.popValue())
	f.pinned = f.pinned.add(gpr)
	// Scratch allocation may spill a live value. Do it before either native
	// branch, and before acquiring an unowned XMM temporary.
	half := f.allocReg(maskOf(gpr))
	xmm := f.allocFReg(0)
	f.scalarZero(xmm) // break CVTSI2SD's false dep on xmm (both branches below)
	f.a.TestSelf(gpr, true)
	big := f.a.JccPlaceholder(condS)
	f.a.Cvtsi2f(xmm, gpr, f64, true)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(big, f.a.Len())
	f.a.MovReg64(half, gpr)
	f.a.ShiftImm(5, half, 1, true) // shr half,1
	f.a.AluRI(4, gpr, 1, true)     // and gpr,1
	f.a.AluRR(0x09, half, gpr, true)
	f.a.Cvtsi2f(xmm, half, f64, true)
	f.a.FAdd(xmm, xmm, f64)
	f.release(half)
	f.a.PatchRel32(done, f.a.Len())
	f.pinned = f.pinned.remove(gpr)
	f.release(gpr)
	f.pushFReg(xmm, mtOf2(f64))
}

// truncLimitBits returns the exclusive source-width float bounds outside which a
// trunc to the given integer type must trap (x valid iff min < x < max). Mirrors
// src/core/encoder/amd64 / WARP FloatTruncLimitsExcl.
func truncLimitBits(signed, f64src, dstWide bool) (minBits, maxBits uint64) {
	switch {
	case !f64src && signed && !dstWide:
		return 0xCF000001, 0x4F000000
	case !f64src && signed && dstWide:
		return 0xDF000001, 0x5F000000
	case !f64src && !signed && !dstWide:
		return 0xBF800000, 0x4F800000
	case !f64src && !signed && dstWide:
		return 0xBF800000, 0x5F800000
	case f64src && signed && !dstWide:
		return 0xC1E0000000200000, 0x41E0000000000000
	case f64src && signed && dstWide:
		return 0xC3E0000000000001, 0x43E0000000000000
	case f64src && !signed && !dstWide:
		return 0xBFF0000000000000, 0x41F0000000000000
	default:
		return 0xBFF0000000000000, 0x43F0000000000000
	}
}

// loadFConstBits materializes raw float bits into a fresh XMM register.
func (f *fn) loadFConstBits(bits uint64, f64 bool) Reg {
	x := f.allocFReg(0)
	f.loadFConst(x, storage{typ: mtOf2(f64), cval: int64(bits)})
	return x
}

// f2iTrunc converts float→int with truncation, trapping (TruncOverflow) on NaN or
// out-of-range. srcF64 selects the source width; dstWide the i64 destination.
func (f *fn) f2iTrunc(dstWide, srcF64, signed bool) {
	f.materializePendingTraps()
	x := f.materializeF(f.popValue())
	f.fpinned = f.fpinned.add(x)

	minBits, maxBits := truncLimitBits(signed, srcF64, dstWide)
	lo := f.loadFConstBits(minBits, srcF64)
	f.a.Ucomis(x, lo, srcF64)
	f.releaseF(lo)
	f.trapIf(condBE, trapTruncOverflow) // NaN or x <= lower-exclusive limit
	hi := f.loadFConstBits(maxBits, srcF64)
	f.a.Ucomis(x, hi, srcF64)
	f.releaseF(hi)
	f.trapIf(condAE, trapTruncOverflow) // x >= upper-exclusive limit

	r := f.allocReg(0)
	switch {
	case signed:
		f.a.Cvttf2si(r, x, srcF64, dstWide)
	case !dstWide: // u32: a 64-bit signed cvtt is exact on [0, 2^32)
		f.a.Cvttf2si(r, x, srcF64, true)
	default: // u64
		f.truncU64InRange(x, r, srcF64)
	}
	f.fpinned = f.fpinned.remove(x)
	f.releaseF(x)
	f.pushReg(r, mtOfInt(dstWide))
}

// truncU64InRange converts x, already proven in [0, 2^64), to u64: a signed cvtt
// overflows for x >= 2^63, so bias by cvtt(x - 2^63) + 2^63.
func (f *fn) truncU64InRange(x, r Reg, srcF64 bool) {
	// Acquire scratch before branching so every path executes any emitted spill.
	// Pin it while loading the bound, which may itself need GP scratch.
	t := f.allocReg(maskOf(r))
	f.pinned = f.pinned.add(t)
	p63 := f.loadFConstBits(floatBits2p63(srcF64), srcF64)
	f.a.Ucomis(x, p63, srcF64)
	simple := f.a.JccPlaceholder(condB)
	f.a.FSub(x, p63, srcF64)
	f.a.Cvttf2si(r, x, srcF64, true)
	f.a.MovImm64(t, 0x8000000000000000)
	f.a.Add64(r, t)
	f.pinned = f.pinned.remove(t)
	f.release(t)
	done := f.a.JmpPlaceholder()
	f.a.PatchRel32(simple, f.a.Len())
	f.a.Cvttf2si(r, x, srcF64, true)
	f.a.PatchRel32(done, f.a.Len())
	f.releaseF(p63)
}

// floatBits2p63 returns the bit pattern of 2^63 in the given float width.
func floatBits2p63(f64 bool) uint64 { return floatBits(math.Ldexp(1, 63), f64) }

// --- saturating float→int truncation (0xFC 0-7): NaN→0, out-of-range clamps ---

func (f *fn) truncSat(f64src, dstWide, signed bool) {
	x := f.materializeF(f.popValue())
	f.fpinned = f.fpinned.add(x)
	r := f.allocReg(0)
	f.pinned = f.pinned.add(r)
	switch {
	case signed:
		f.truncSatSigned(x, r, f64src, dstWide)
	case dstWide:
		f.truncSatU64(x, r, f64src)
	default:
		f.truncSatU32(x, r, f64src)
	}
	f.pinned = f.pinned.remove(r)
	f.fpinned = f.fpinned.remove(x)
	f.releaseF(x)
	f.pushReg(r, mtOfInt(dstWide))
}

func (f *fn) truncSatSigned(x, r Reg, f64src, dstWide bool) {
	n := 32
	if dstWide {
		n = 64
	}
	// Materializing the bound may spill a live XMM or GP value. The NaN path
	// must execute that spill too, even though it does not compare the bound.
	hi := f.loadFConstBits(floatBits(math.Ldexp(1, n-1), f64src), f64src)
	f.a.Cvttf2si(r, x, f64src, dstWide)
	f.a.Ucomis(x, x, f64src)
	notNaN := f.a.JccPlaceholder(condNP)
	f.a.XorSelf32(r) // NaN → 0
	toEnd := f.a.JmpPlaceholder()
	f.a.PatchRel32(notNaN, f.a.Len())
	f.a.Ucomis(x, hi, f64src)
	f.releaseF(hi)
	below := f.a.JccPlaceholder(condB)
	if dstWide {
		f.a.MovImm64(r, 0x7FFFFFFFFFFFFFFF)
	} else {
		f.a.MovImm32(r, 0x7FFFFFFF)
	}
	f.a.PatchRel32(below, f.a.Len())
	f.a.PatchRel32(toEnd, f.a.Len())
}

func (f *fn) truncSatU32(x, r Reg, f64src bool) {
	f.a.Cvttf2si(r, x, f64src, true) // i64 trunc; low 32 is the in-range u32
	zero := f.loadFConstBits(floatBits(0, f64src), f64src)
	f.a.Ucomis(x, zero, f64src)
	f.releaseF(zero)
	pos := f.a.JccPlaceholder(condA)
	f.a.XorSelf32(r) // NaN/≤0 → 0
	toEnd := f.a.JmpPlaceholder()
	f.a.PatchRel32(pos, f.a.Len())
	hi := f.loadFConstBits(floatBits(math.Ldexp(1, 32), f64src), f64src)
	f.a.Ucomis(x, hi, f64src)
	f.releaseF(hi)
	below := f.a.JccPlaceholder(condB)
	f.a.MovImm32(r, -1) // ≥2^32 → 0xFFFFFFFF
	f.a.PatchRel32(below, f.a.Len())
	f.a.PatchRel32(toEnd, f.a.Len())
}

func (f *fn) truncSatU64(x, r Reg, f64src bool) {
	// All native paths share the allocator's spill state. Reserve the bias
	// scratch before the first split and protect it during bound materialization.
	t := f.allocReg(maskOf(r))
	f.pinned = f.pinned.add(t)
	zero := f.loadFConstBits(floatBits(0, f64src), f64src)
	f.a.Ucomis(x, zero, f64src)
	f.releaseF(zero)
	pos := f.a.JccPlaceholder(condA)
	f.a.XorSelf32(r)
	end0 := f.a.JmpPlaceholder()
	f.a.PatchRel32(pos, f.a.Len())
	hi := f.loadFConstBits(floatBits(math.Ldexp(1, 64), f64src), f64src)
	f.a.Ucomis(x, hi, f64src)
	f.releaseF(hi)
	inRange := f.a.JccPlaceholder(condB)
	f.a.MovImm64(r, 0xFFFFFFFFFFFFFFFF) // ≥2^64 → all ones
	endMax := f.a.JmpPlaceholder()
	f.a.PatchRel32(inRange, f.a.Len())
	p63 := f.loadFConstBits(floatBits2p63(f64src), f64src)
	f.a.Ucomis(x, p63, f64src)
	simple := f.a.JccPlaceholder(condB)
	f.a.FSub(x, p63, f64src)
	f.a.Cvttf2si(r, x, f64src, true)
	f.a.MovImm64(t, 0x8000000000000000)
	f.a.Add64(r, t)
	f.pinned = f.pinned.remove(t)
	f.release(t)
	biasEnd := f.a.JmpPlaceholder()
	f.a.PatchRel32(simple, f.a.Len())
	f.a.Cvttf2si(r, x, f64src, true)
	f.a.PatchRel32(biasEnd, f.a.Len())
	f.releaseF(p63)
	f.a.PatchRel32(endMax, f.a.Len())
	f.a.PatchRel32(end0, f.a.Len())
}

func (f *fn) fpromote() { // f32 → f64
	x := f.materializeF(f.popValue())
	f.a.Cvtss2sd(x, x)
	f.pushFReg(x, mtF64)
}
func (f *fn) fdemote() { // f64 → f32
	x := f.materializeF(f.popValue())
	f.a.Cvtsd2ss(x, x)
	f.pushFReg(x, mtF32)
}

func (f *fn) reinterpretIntToFloat(wide bool) {
	gpr := f.materialize(f.popValue())
	xmm := f.allocFReg(0)
	f.a.MovGprToXmm(xmm, gpr, wide)
	f.release(gpr)
	f.pushFReg(xmm, mtOf2(wide))
}
func (f *fn) reinterpretFloatToInt(wide bool) {
	xmm := f.materializeF(f.popValue())
	gpr := f.allocReg(0)
	f.a.MovXmmToGpr(gpr, xmm, wide)
	f.releaseF(xmm)
	f.pushReg(gpr, mtOfInt(wide))
}

// fload / fstore reuse the integer bounds-checked effective-address path.
func (f *fn) fload(r *wasm.Reader, f64 bool) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := 4
	if f64 {
		size = 8
	}
	if f.usesIndexedMemory(memoryIndex) {
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size)
		xmm := f.allocFReg(0)
		f.a.FLoadIdx(xmm, base, ea, disp, f64)
		f.release(base)
		f.release(ea)
		f.pushFReg(xmm, mtOf2(f64))
		return nil
	}
	if f.memoryAddr64(0) {
		ea, eaOwned, borrow, disp := f.memAddr64(off, size)
		e := f.pushValue(fmemRefStorage(ea, disp, f64, borrow))
		if eaOwned {
			f.regUser[ea] = e
		}
		return nil
	}
	ea, eaOwned, borrow, disp := f.memAddr(uint32(off), size, true, 0)
	e := f.pushValue(fmemRefStorage(ea, disp, f64, borrow))
	if eaOwned {
		f.regUser[ea] = e
	}
	return nil
}

// Borrow store inputs only on the platform with native qualification.
var floatStoreBorrowEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_FLOAT_STORE_BORROW") != "0"

func (f *fn) fstore(r *wasm.Reader, f64 bool) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := 4
	if f64 {
		size = 8
	}
	f.materializePendingLoads() // deferred loads must read pre-store memory
	value := f.popValue()
	var xmm Reg
	owned := true
	if f.opt(optFloatStoreBorrow) {
		xmm, owned = f.operandRegF(value)
		if !owned {
			f.stats.peep("float-store-borrow")
		}
	} else {
		xmm = f.materializeF(value)
	}
	f.fpinned = f.fpinned.add(xmm)
	if f.usesIndexedMemory(memoryIndex) {
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size)
		f.a.FStoreIdx(base, ea, xmm, disp, f64)
		f.release(base)
		f.release(ea)
	} else if f.memoryAddr64(0) {
		ea, eaOwned, _, disp := f.memAddr64(off, size)
		f.a.FStoreIdx(RBX, ea, xmm, disp, f64)
		if eaOwned {
			f.release(ea)
		}
	} else {
		ea, eaOwned, _, disp := f.memAddr(uint32(off), size, true, 0)
		f.a.FStoreIdx(RBX, ea, xmm, disp, f64)
		if eaOwned {
			f.release(ea)
		}
	}
	f.fpinned = f.fpinned.remove(xmm)
	if owned {
		f.releaseF(xmm)
	}
	return nil
}

// helpers

func (f *fn) loadFMemRef(dst Reg, e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(e)
		defer f.switchProfileOrigin(previous)
	}
	st := e.st
	addr := st.reg
	ownedAddr := false
	if borrow := st.memBorrow(); borrow >= 0 && f.locals[borrow].state == lsMem {
		addr = f.allocReg(0)
		f.loadFrameInt(addr, f.localAddr(borrow), f.localType[borrow])
		ownedAddr = true
	}
	f.a.FLoadIdx(dst, RBX, addr, st.memDisp(), st.typ == mtF64)
	if ownedAddr {
		f.release(addr)
	}
}

func fsize(f64 bool) int {
	if f64 {
		return 8
	}
	return 4
}

func scalarFloatPrefix(f64 bool) byte {
	if f64 {
		return 0xF2
	}
	return 0xF3
}

func mtOf2(f64 bool) machineType {
	if f64 {
		return mtF64
	}
	return mtF32
}
func mtOfInt(wide bool) machineType {
	if wide {
		return mtI64
	}
	return mtI32
}
