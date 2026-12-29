// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"math"
	"math/bits"
)

// Spend only unused local-pin V registers, capped at four hot defined globals.
// Imported globals may alias; calls, EH and helper-bearing GC/custom lowering
// remain outside this proof. Mutable cells are synchronized on return/trap.
func (f *zT1Body) assignPinnedFloatGlobals(hints []shared.GlobalHint, hasCall bool, loopMin uint32, used, limit int) {
	if hasCall || f.makesCalls || f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || used >= limit {
		return
	}
	var candidates [4]gpCand
	globals := candidates[:min(len(candidates), limit-used)]
	count := 0
	for _, hint := range hints {
		if hint.Score < loopMin || int(hint.Index) < f.m.ImportedGlobalCount() || f.isModuleGlobal(int(hint.Index)) {
			continue
		}
		gt, ok := f.globalType(hint.Index)
		if !ok || !gt.Mutable {
			continue
		}
		typ := wasm.GlobalValueType(gt)
		if !wasm.EqualValType(typ, wasm.F32) && !wasm.EqualValType(typ, wasm.F64) {
			continue
		}
		count = insertGPCandidate(globals, count, gpCand{global: true, idx: hint.Index, score: hint.Score})
	}
	fpPool := pinnedFLocalRegs
	if f.calleeSavedABI {
		fpPool = pinnedFLocalRegsLeaf
	}
	pos := used
	for _, global := range globals[:count] {
		for pos < limit && f.fpinnedLocalMask.has(fpPool[pos]) {
			pos++
		}
		if pos >= limit {
			break
		}
		reg := fpPool[pos]
		pos++
		f.globalReg[global.idx] = reg | globalRegFloat
		f.recordGlobalPin(global.idx)
		f.fpinnedLocalMask = f.fpinnedLocalMask.add(reg)
		f.stats.addPinnedGlobalValue()
		f.stats.peep("float-global-value-pin")
	}
}

// Only an already-proved current base may lend its certificate to base+delta.
// Without that proof an out-of-bounds base can wrap into valid memory, so the
// ordinary effective-address check and unkeyed result must remain intact.
func (f *zT1Body) affineMemoryBoundsSource(e *elem) (kind uint8, idx, bias uint32) {
	if !floatLoadSpanEnabled || !f.boundsFacts || f.guardMode || f.threadedMemory0 || e == nil || !e.isDeferred() || e.st.typ != mtI32 || e.deferredOp() != opAdd {
		return
	}
	a, b := f.s.arg0(e), f.s.arg1(e)
	if a.elemKind() == ekValue && a.st.kind == stConst {
		a, b = b, a
	}
	if b.elemKind() != ekValue || b.st.kind != stConst || b.st.cval <= 0 || b.st.cval > 1<<20 || a.elemKind() != ekValue {
		return
	}
	k, x := boundsSource(a.st)
	d := uint32(b.st.cval)
	if k == 0 || !f.addressOffsetCannotWrap(d) || !f.boundsCertCovers(k, x, 1) {
		return
	}
	f.stats.peep("affine-memory-bounds-source")
	return k, x, d
}

// emitFloatConstPool appends deduplicated scalar constants after the terminating
// code and patches every LDR literal site. The pool is opaque to the native
// finalizer, which still remaps each PC-relative load when it compacts code.
func (f *zT1Fn) emitFloatConstPool() error {
	if len(f.scratchState().floatPool) == 0 {
		return nil
	}
	poolStart := f.a.Len()
	hasV128 := false
	for _, c := range f.scratchState().floatPool {
		if c.v128 {
			hasV128 = true
			break
		}
	}
	if hasV128 {
		for f.a.Len()&15 != 0 {
			f.a.B = append(f.a.B, 0, 0, 0, 0)
		}
		for _, c := range f.scratchState().floatPool {
			if !c.v128 {
				continue
			}
			off := f.a.Len()
			var raw [16]byte
			binary.LittleEndian.PutUint64(raw[0:8], c.bits)
			binary.LittleEndian.PutUint64(raw[8:16], c.hiBits)
			f.a.B = append(f.a.B, raw[:]...)
			for head := c.head; head != 0; {
				s := f.scratchState().floatPoolSites[head-1]
				if !f.a.PatchLiteral19(int(s.off), off) {
					return fmt.Errorf("arm64: v128 literal at %d is out of range from load at %d", off, s.off)
				}
				head = s.next
			}
		}
	}
	if f.a.Len()&7 != 0 {
		f.a.B = append(f.a.B, 0, 0, 0, 0)
	}
	for _, c := range f.scratchState().floatPool {
		if c.v128 {
			continue
		}
		off := f.a.Len()
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], c.bits)
		size := 4
		if c.f64 {
			size = 8
		}
		f.a.B = append(f.a.B, raw[:size]...)
		for head := c.head; head != 0; {
			s := f.scratchState().floatPoolSites[head-1]
			if !f.a.PatchLiteral19(int(s.off), off) {
				return fmt.Errorf("arm64: float literal at %d is out of range from load at %d", off, s.off)
			}
			head = s.next
		}
	}
	f.recordOpaqueData(poolStart, f.a.Len())
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.LiteralPoolBytes += f.a.Len() - poolStart
	}
	f.scratchState().floatPool = f.scratchState().floatPool[:0]
	f.scratchState().floatPoolSites = f.scratchState().floatPoolSites[:0]
	return nil
}

// Only compact scalar loops qualify. Reject control nesting, calls, growth,
// bulk operations and extensions before reserving any register. The lease ends
// at this loop's end, so calls elsewhere in the function may clobber its cache.
func (f *zT1Body) preloadScopedFloatConsts(source *wasm.Reader) {
	if !f.makesCalls || !f.scopedConstHints.flags.has(hintHasFloatConst) || !f.opt(optScopedLoopFloatConst) || len(f.fconsts) != 0 || f.moduleEH || f.loopInterruptible() || len(f.customInstructions) != 0 || len(f.ctrl) >= 65535 {
		return
	}
	scan := *source
	start := scan.Offset()
	var constants [8]storage
	n := 0
	var imm wasm.InstructionImmediate
	for scan.Offset()-start < 512 {
		op, err := scan.Byte()
		if err != nil {
			return
		}
		if op == 0x0b {
			available := 0
			blocked := f.blockedFRegs(0)
			for _, reg := range fpAllocRegs {
				if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
					available++
				}
			}
			if available < n+4 {
				return
			}
			for i := 0; i < n; i++ {
				if _, ok := f.preloadFloatConst(constants[i]); ok {
					f.fconsts[len(f.fconsts)-1].loopDepth = uint16(len(f.ctrl) + 1)
				}
			}
			if n != 0 {
				f.stats.peep("scoped-loop-float-const")
			}
			return
		}
		switch {
		case op == 0x43 || op == 0x44:
			st := storage{kind: stConst, typ: mtF32}
			if op == 0x43 {
				v, e := scan.LEU32()
				err = e
				st.cval = int64(v)
			} else {
				v, e := scan.LEU64()
				err = e
				st.typ = mtF64
				st.cval = int64(v)
			}
			if err != nil {
				return
			}
			found := false
			for i := 0; i < n; i++ {
				if constants[i].typ == st.typ && constants[i].cval == st.cval {
					found = true
				}
			}
			if !found {
				if n == len(constants) {
					return
				}
				constants[n] = st
				n++
			}
		case op == 0x0d:
			label, e := scan.U32()
			if e != nil || label != 0 {
				return
			}
		case op == 0x1a || op == 0x1b || op >= 0x20 && op <= 0x22 || op >= 0x28 && op <= 0x3e || op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0xbf:
			if f.classifier.ClassifyInto(&scan, op, &imm) != nil {
				return
			}
		default:
			return
		}
	}
}

func (f *zT1Body) releaseScopedFloatConsts(depth int) {
	if len(f.fconsts) == 0 || int(f.fconsts[0].loopDepth) != depth {
		return
	}
	for _, c := range f.fconsts {
		if regallocCheckEnabled {
			f.checkReleaseImmutableFP(c.reg)
		}
	}
	clear(f.fconsts)
	f.fconsts = f.fconsts[:0]
}

func (f *zT1Fn) occupyF(e *elem, r Reg) {
	if regallocCheckEnabled {
		f.checkOccupy(e, r, true)
	}

	f.fregUser[r] = f.s.id(e)
	if e.isDeferred() {
		f.s.removePendingDeferred()
	}
	e.st.kind, e.st.reg = stReg, r
	e.setElemKind(ekValue)
}

func (f *zT1Body) releaseF(r Reg) {
	if r != regNone {
		f.fregUser[r] = nilNodeID
	}
}

func (f *zT1Fn) storePinnedGlobalValue(g int, state Reg, cell Reg) {
	reg := globalRegValue(state)
	if globalRegIsFloat(state) {
		gt, _ := f.globalType(uint32(g))
		if wasm.EqualValType(wasm.GlobalValueType(gt), wasm.F64) {
			f.a.StrD(cell, 0, reg)
		} else {
			f.a.StrS(cell, 0, reg)
		}
	} else if f.globalIs64(g) {
		f.st64(cell, 0, reg)
	} else {
		f.st32(cell, 0, reg)
	}
}

func (f *zT1Fn) fconstMask() regMask {
	var m regMask
	for _, c := range f.fconsts {
		m = m.add(c.reg)
	}
	return m
}

func (f *zT1Fn) blockedFRegs(avoid regMask) regMask {
	return avoid.union(f.fpinned).union(f.fpinnedLocalMask).union(f.freserved).union(f.fconstMask()).union(f.v128ConstMask())
}

// allocFReg returns a free V register, spilling the deepest float-resident stack
// value if none is free.
func (f *zT1Fn) allocFReg(avoid regMask) Reg {
	block := f.blockedFRegs(avoid)
	for _, r := range fpAllocRegs {
		if f.fregUser[r] == nilNodeID && !block.has(r) {
			return r
		}
	}
	for e := f.s.next(f.s.head); e != f.s.head; e = f.s.next(e) {
		if e.elemKind() == ekValue && ((e.st.kind == stReg && e.st.typ.isXMM()) || e.st.kind == stFPSpill) && !block.has(e.st.reg) {
			r := e.st.reg
			f.spillF(e)
			return r
		}
	}
	panic(regExhausted{class: "FP/vector"})
}

// Keep float operands through an immediate branch or select, which can consume FCMP's
// NaN-correct flags directly instead of a CSET followed by an integer compare.
// memAddr reconciles earlier trapping operands before introducing a load, including
// comparison loads that will be materialized before a float/vector select fallback.
func (f *zT1Body) fcmpNext(r *wasm.Reader, kind wOp, f64 bool) {
	if f.opt(optSTFlags) {
		look := *r
		next, ok := look.Peek()
		if ok && next == 0x45 {
			_, _ = look.Byte()
			next, ok = look.Peek()
		}
		if ok && (next == 0x04 || next == 0x0d || next == 0x1b || next == 0x1c) {
			var op wOp
			switch kind {
			case opEq:
				op = opFEq
			case opNe:
				op = opFNe
			case opLtS:
				op = opFLt
			case opGtS:
				op = opFGt
			case opLeS:
				op = opFLe
			case opGeS:
				op = opFGe
			}
			f.boundPendingPacket()
			rightID := f.s.head.prev
			leftID := f.s.baseOfValentBlock(f.s.node(rightID)).prev
			id, node := f.s.alloc()
			node.st.typ = mtI32
			node.setElemKind(ekDeferred)
			node.setDeferredOp(op)
			node.setChildren(leftID, rightID)
			node.setDeferredDepth(1)
			if f.opt(optValueFacts) {
				node.st.setValueFacts(deferredResultFacts(op, mtI32))
			}
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				f.rememberProfileNode(node)
			}
			f.s.push(id, node)
			f.stats.peep("float-branch-defer")
			return
		}
	}
	f.fcmp(kind, f64)
}

func isFloatZeroConst(e *elem, f64 bool) bool {
	if e == nil || e.elemKind() != ekValue || e.st.kind != stConst {
		return false
	}
	if f64 {
		return uint64(e.st.cval)&^(uint64(1)<<63) == 0
	}
	return uint32(e.st.cval)&^(uint32(1)<<31) == 0
}

// floatZeroCompareCond maps a float relational op (deferred opF* or eager op*)
// against #0.0 to its NaN-exact ARM64 condition code. When swapped is true,
// the original comparison was `0.0 op x`, which is lowered as `FCMP x, #0.0`.
func floatZeroCompareCond(op wOp, swapped bool) Cond {
	switch op {
	case opFEq, opEq:
		return condE
	case opFNe, opNe:
		return condNE
	case opFLt, opLtS:
		if swapped {
			return condG // 0 < x <=> x > 0
		}
		return condS
	case opFLe, opLeS:
		if swapped {
			return condGE // 0 <= x <=> x >= 0
		}
		return condBE
	case opFGt, opGtS:
		if swapped {
			return condS // 0 > x <=> x < 0
		}
		return condG
	case opFGe, opGeS:
		if swapped {
			return condBE // 0 >= x <=> x <= 0
		}
		return condGE
	default:
		panic("arm64: invalid float comparison op")
	}
}

// Reconciliation runs before this final flag producer. No GP scratch is needed.
func (f *zT1Body) emitFloatCompareFlags(node *elem) Cond {
	return f.emitFloatCompareFlagsWithKnown(node, floatSelectOperandKey{}, regNone, floatSelectOperandKey{}, regNone)
}

func (f *zT1Body) emitFloatCompareFlagsWithKnown(node *elem, knownA floatSelectOperandKey, regA Reg, knownB floatSelectOperandKey, regB Reg) Cond {
	left, right := f.s.arg0(node), f.s.arg1(node)
	f64 := left.st.typ == mtF64
	op := node.deferredOp()
	resolveOperand := func(e *elem) (Reg, bool) {
		if k := makeFloatSelectOperandKey(e); k.valid {
			if knownA.valid && k == knownA {
				f.stats.peep("select-float-operand-dedup")
				return regA, false
			}
			if knownB.valid && k == knownB {
				f.stats.peep("select-float-operand-dedup")
				return regB, false
			}
		}
		return f.operandRegF(e)
	}
	if isFloatZeroConst(right, f64) || isFloatZeroConst(left, f64) {
		swapped := !isFloatZeroConst(right, f64)
		val := left
		if swapped {
			val = right
		}
		xr, own := resolveOperand(val)
		f.a.FcmpZero(xr, f64)
		if own {
			f.releaseF(xr)
		}
		f.consumeBlockBelow(node)
		f.stats.peep("float-compare-zero")
		return floatZeroCompareCond(op, swapped)
	}
	xa, ownA := resolveOperand(left)
	saved := f.fpinned
	f.fpinned = saved.add(xa)
	xb, ownB := resolveOperand(right)
	f.fpinned = saved
	var cc Cond
	cmpA, cmpB := xa, xb
	switch op {
	case opFEq:
		cc = condE
	case opFNe:
		cc = condNE
	case opFLt:
		cmpA, cmpB = xb, xa
		cc = condG
	case opFGt:
		cc = condG
	case opFLe:
		cmpA, cmpB = xb, xa
		cc = condGE
	case opFGe:
		cc = condGE
	default:
		panic("arm64: invalid deferred float comparison")
	}
	f.a.Fcmp(cmpA, cmpB, f64)
	if ownA {
		f.releaseF(xa)
	}
	if ownB {
		f.releaseF(xb)
	}
	f.consumeBlockBelow(node)
	return cc
}

func (f *zT1Body) condenseFloatCompare(node *elem, dest Reg) Reg {
	if dest == regNone {
		dest = f.allocReg(0)
	}
	saved := f.reserved
	f.reserved = saved.add(dest)
	cc := f.emitFloatCompareFlags(node)
	f.reserved = saved
	f.a.Cset32(dest, cc)
	f.occupy(node, dest)
	node.setDeferredOp(opNone)
	f.stats.peep("float-branch-materialize")
	return dest
}

// Sink scalar arithmetic into its global's V register. Earlier reads below the
// operands materialize before overwrite, preserving global.get read timing.
func (f *zT1Body) tryFbinGlobalSet(r *wasm.Reader, vop func(dst, s1, s2 Reg, f64 bool), f64 bool) (bool, error) {
	save := r.Offset()
	_, err := r.Byte()
	if err != nil {
		return false, err
	}
	x, err := r.U32()
	if err != nil {
		return false, err
	}
	reg, ok := f.pinnedGlobalValueReg(x)
	gt, valid := f.globalType(x)
	if !ok || !valid || !globalRegIsFloat(f.globalReg[x]) || wasm.EqualValType(wasm.GlobalValueType(gt), wasm.F64) != f64 {
		return false, r.JumpTo(save)
	}
	right := f.s.back()
	if right == nil {
		return false, r.JumpTo(save)
	}
	left := f.s.prev(f.s.baseOfValentBlock(right))
	f.invalidateBoundsCertFor(2, x)
	f.materializePendingTraps()
	f.realizeGlobalRefs(x, left)
	f.fbinInto(reg, vop, 0, f64)
	f.globalReg[x] |= globalRegDirty
	f.stats.peep("float-global-sink")
	return true, nil
}

var floatLoadSpanEnabled = true

// A successful base access proves base < memoryBytes. A declared memory32
// maximum below 4GiB then gives a fixed amount of headroom for a positive
// wrapping i32 address addition. No assumption about the runtime input is used.
func (f *zT1Body) addressOffsetCannotWrap(delta uint32) bool {
	if delta == 0 || delta > 1<<20 || f.localBase != 0 {
		return false
	}
	m, ok := f.memoryType(0)
	if !ok || m.Shared || m.Limits.Addr64 || !m.Limits.HasMax {
		return false
	}
	pageSize := m.PageSize()
	return m.Limits.Max <= (1<<32)/pageSize && m.Limits.Max*pageSize+uint64(delta) <= 1<<32
}

// Consume only the optional const/add part of a copied-reader load address.
// The caller charges both skipped operations and leaves the load to its normal
// decoder. Rejection never changes the reader.
func (f *zT1Body) peekPositiveLoadOffset(r *wasm.Reader) (uint32, bool) {
	p := *r
	op, e := p.Byte()
	if e != nil || op != 0x41 {
		return 0, false
	}
	d, e := p.I32()
	if e != nil || d <= 0 || !f.addressOffsetCannotWrap(uint32(d)) {
		return 0, false
	}
	op, e = p.Byte()
	if e != nil || op != 0x6a {
		return 0, false
	}
	op, ok := p.Peek()
	if !ok || op < 0x28 || op > 0x35 {
		return 0, false
	}
	*r = p
	return uint32(d), true
}

var floatMemoryBorrowEnabled = true

var floatLiteralPoolEnabled = true

type floatPoolConst struct {
	bits uint64
	head uint32 // floatPoolSites index + 1; zero ends the list
	f64  bool

	hiBits uint64
	v128   bool
}

type floatPoolSite struct {
	off  uint32
	next uint32
}

// floatBits returns the bit pattern of v in the given float width.
func floatBits(v float64, f64 bool) uint64 {
	if f64 {
		return math.Float64bits(v)
	}
	return uint64(math.Float32bits(float32(v)))
}

// Floating point (f32/f64), ported from WARP's aarch64 NEON lowering with the NaN-
// and signed-zero-correct sequences. Floats are handled eagerly: operands are
// materialized into NEON V registers by a parallel allocator (fregUser/fpinned) and
// the result is pushed as a V-resident value. V (NEON) and GP register namespaces
// are independent, so the integer condense engine is untouched.

// --- V (NEON) allocator ---

type floatConstReg struct {
	typ       machineType
	bits      int64
	reg       Reg
	loopDepth uint16
}

const (
	maxPreloadedFloatConsts    = 12
	extraFloatConstMinUses     = 9
	extraFloatConstFreeReserve = 10
	loopFloatConstFreeReserve  = 12
)

// spillF evicts a V-resident float/vector value to a fresh frame slot.
func (f *zT1Fn) spillF(e *elem) {
	before := f.a.Len()
	defer func() { f.stats.addGCSpillReloadBytes(f.a.Len() - before) }()
	r := e.st.reg
	if e.st.typ == mtCustom {
		cold := f.s.elemCold(e)
		slot := f.allocSpillSlots(int(cold.custom.Size() / 8))
		for i, reg := range cold.vregs {
			start := f.a.Len()
			f.a.StrQ(SP, f.spillOff(slot+i*2), reg)
			if profileEnabled {
				f.recordProfileCodeSite(start, "custom-spill")
			}
			f.fregUser[reg] = nilNodeID
		}
		f.replaceStorage(e, storage{kind: stSlot, typ: mtCustom, aux: uint32(slot)})
		return
	}
	if e.st.typ == mtV128 {
		slot := f.allocSpillSlots(2)
		f.a.StrQ(a64.SP, f.spillOff(slot), r)
		if profileEnabled {
			f.recordProfileCodeSite(before, "vector-spill")
		}
		f.fregUser[r] = nilNodeID
		f.replaceStorage(e, storage{kind: stSlot, typ: e.st.typ, aux: uint32(slot)})
		return
	}
	slot := f.allocSpillSlot()
	f.a.StrF(a64.SP, f.spillOff(slot), r, true)
	if profileEnabled {
		f.recordProfileCodeSite(before, "fp-spill")
	}
	f.fregUser[r] = nilNodeID
	f.replaceStorage(e, storage{kind: stSlot, typ: e.st.typ, aux: uint32(slot)})
}

// materializeF ensures float value e lives in a V register and returns it.
func (f *zT1Body) materializeF(e *elem) Reg {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	switch e.st.kind {
	case stReg:
		return e.st.reg
	case stConst:
		if c, ok := f.floatConstReg(e.st); ok {
			x := f.allocFReg(maskOf(c))
			f.a.FmovReg(x, c, e.st.typ == mtF64)
			f.occupyF(e, x)
			return x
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
		f.a.LdrF(x, a64.SP, f.spillOff(e.st.slotIndex()), true) // 8B; f32 uses the low 4
		if profileEnabled {
			f.recordProfileCodeSite(before, "fp-reload")
		}
		f.stats.addGCSpillReloadBytes(f.a.Len() - before)
		f.occupyF(e, x)
		return x
	case stLocalRef:
		x := f.allocFReg(0)
		f.fld(x, SP, f.localOff(e.st.index()), e.st.typ == mtF64)
		f.occupyF(e, x)
		return x
	case stLocalReg, stGlobReg:
		// Borrowed pinned float local/global: copy into an owned V register so the caller
		// may clobber it without corrupting the local.
		x := f.allocFReg(0)
		f.a.FmovReg(x, e.st.reg, e.st.typ == mtF64)
		f.occupyF(e, x)
		return x
	case stMemRef:
		x := f.allocFReg(0)
		f.loadFMemRef(x, e)
		f.releaseMemRef(e.st)
		f.occupyF(e, x)
		return x
	}
	panic("arm64: cannot materialize float storage")
}

// operandRegF returns a register holding e's value for READ-ONLY use as a NEON
// source operand (never written, so it need not be a private copy). A pinned float
// local/global is used directly and must not be released (owned=false); everything else is
// materialized into an owned scratch register the caller releases (owned=true).
// This avoids the fmov-to-scratch that materializeF emits for a pinned local when
// the value is only being read — the dominant per-op float overhead.
func (f *zT1Body) operandRegF(e *elem) (reg Reg, owned bool) {
	if e.elemKind() == ekValue && (e.st.kind == stLocalReg || e.st.kind == stGlobReg) {
		return e.st.reg, false
	}
	if e.elemKind() == ekValue && e.st.kind == stConst && e.st.typ.isFloat() {
		if r, ok := f.floatConstReg(e.st); ok {
			return r, false
		}
	}
	return f.materializeF(e), true
}

func (f *zT1Body) floatConstReg(st storage) (Reg, bool) {
	for _, c := range f.fconsts {
		if c.typ == st.typ && c.bits == st.cval {
			return c.reg, true
		}
	}
	return regNone, false
}

// Persistent constants must be initialized before control-flow-dependent body
// execution. Constants missed by preload use ordinary materialization.
func (f *zT1Body) preloadFloatConst(st storage) (Reg, bool) {
	if r, ok := f.floatConstReg(st); ok {
		return r, true
	}
	if len(f.fconsts) >= maxPreloadedFloatConsts {
		return regNone, false
	}
	if f.fconsts == nil {
		f.fconsts = f.fconstBacking[:0]
	}
	x := f.allocFReg(0)
	f.loadFConst(x, st)
	f.fconsts = append(f.fconsts, floatConstReg{typ: st.typ, bits: st.cval, reg: x})
	if regallocCheckEnabled {
		f.checkImmutable(x, true, checkSize(st.typ))
	}
	return x, true
}

func (f *zT1Body) preloadFloatConsts(code []byte) {
	if f.makesCalls {
		return
	}
	// Tally constants before reserving the two cache registers. The old first-seen
	// policy was cheap, but frequently spent both registers on one-shot setup
	// values while repeatedly materializing hot constants in the function body.
	// Keep the scan allocation-free and bounded: up to 32 distinct constants are
	// ranked without growing compile-time memory with input size. If a function
	// exceeds that cap, conservatively fall back to the old first-two policy rather
	// than rank an incomplete set. Ties retain bytecode order, also preserving the
	// old choice for functions whose constants are all used equally often.
	var cand [32]floatConstCandidate
	var loopHeat [32]int
	var ctrlIsLoop [64]bool
	ctrlDepth, loopDepth := 0, 0
	nCand := 0
	r := wasm.NewReader(code)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		var typ machineType
		var bits int64
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			if ctrlDepth < len(ctrlIsLoop) {
				ctrlIsLoop[ctrlDepth] = op == 0x03
			}
			ctrlDepth++
			if op == 0x03 {
				loopDepth++
			}
			continue
		case 0x0b: // end
			if ctrlDepth > 0 {
				ctrlDepth--
				if ctrlDepth < len(ctrlIsLoop) && ctrlIsLoop[ctrlDepth] {
					loopDepth--
				}
			}
			continue
		case 0x43: // f32.const
			v, err := r.LEU32()
			if err != nil {
				return
			}
			typ, bits = mtF32, int64(v)
		case 0x44: // f64.const
			v, err := r.LEU64()
			if err != nil {
				return
			}
			typ, bits = mtF64, int64(v)
		default:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			continue
		}
		heat := 0
		if loopDepth > 0 {
			d := loopDepth
			if d > 4 {
				d = 4
			}
			heat = 1 << uint(d-1)
		}
		found := false
		for i := 0; i < nCand; i++ {
			if cand[i].typ == typ && cand[i].bits == bits {
				cand[i].n++
				loopHeat[i] += heat
				found = true
				break
			}
		}
		if !found {
			if nCand == len(cand) {
				avail := f.countFreeFPRegs()
				minRes := 4
				if f.pinnedV128LocalCount() > 0 || bytes.IndexByte(code, 0xfd) >= 0 {
					minRes = v128ConstTransientRegReserve
				}
				for i := 0; i < 2 && avail > minRes; i++ {
					f.preloadFloatConst(storage{kind: stConst, typ: cand[i].typ, cval: cand[i].bits})
					avail--
				}
				return
			}
			cand[nCand].typ, cand[nCand].bits, cand[nCand].n = typ, bits, 1
			loopHeat[nCand] = heat
			nCand++
		}
	}
	if nCand == 0 {
		return
	}
	choice := [2]int{0, -1}
	if nCand > 1 {
		choice[1] = 1
	}
	best := [2]int{-1, -1}
	for i := 0; i < nCand; i++ {
		if best[0] < 0 || cand[i].n > cand[best[0]].n {
			best[1], best[0] = best[0], i
		} else if best[1] < 0 || cand[i].n > cand[best[1]].n {
			best[1] = i
		}
	}
	// Static frequency is only a proxy for dynamic heat: a syntactically rarer
	// constant can sit in a deeper loop. Replace the first-seen choices only with
	// decisive evidence (at least twice their combined occurrence count). This
	// keeps marginal reorderings from perturbing register pressure and scheduling.
	firstN, bestN := cand[choice[0]].n, cand[best[0]].n
	if choice[1] >= 0 {
		firstN += cand[choice[1]].n
	}
	if best[1] >= 0 {
		bestN += cand[best[1]].n
	}
	if bestN >= 2*firstN {
		choice = best
	} else if floatConstSlotRankingEnabled {
		previous := choice
		choice = rankSingleFloatConstReplacement(cand[:nCand], choice, best)
		if choice != previous {
			f.stats.peep("fp-cache-slot-ranking")
		}
	}
	oldSuppress := f.suppressFloatLiteral
	f.suppressFloatLiteral = true
	initAvail := f.countFreeFPRegs()
	initMinRes := 4
	if f.pinnedV128LocalCount() > 0 || bytes.IndexByte(code, 0xfd) >= 0 {
		initMinRes = v128ConstTransientRegReserve
	}
	for _, i := range choice {
		if i >= 0 && initAvail > initMinRes {
			f.preloadFloatConst(storage{kind: stConst, typ: cand[i].typ, cval: cand[i].bits})
			initAvail--
		}
	}
	// Keep a few additional genuinely repeated constants when the FP register
	// file has ample transient capacity. This is deliberately more selective
	// than the first two entries: an extra immutable register must avoid enough
	// materializations to justify reducing the operand pool for the whole
	// function.
	available := -1
	for len(f.fconsts) < maxPreloadedFloatConsts && len(f.fconsts) < nCand {
		bestExtra := -1
		bestScore := 0
		for i := 0; i < nCand; i++ {
			score := 0
			if loopHeat[i] > 0 {
				// Prioritize literal-pool loop constants (which otherwise emit L1 loads)
				// above FMOV-immediate constants.
				bits := uint64(cand[i].bits)
				if cand[i].typ == mtF32 {
					bits = uint64(uint32(cand[i].bits))
				}
				cost := 4
				if bits == 0 {
					cost = 1
				} else if _, ok := encodeFPImmediate(bits, cand[i].typ == mtF64); ok {
					cost = 1
				}
				score = 1000 + loopHeat[i]*cost
			} else if cand[i].n >= extraFloatConstMinUses {
				score = cand[i].n
			} else {
				continue
			}
			selected := false
			for _, c := range f.fconsts {
				if c.typ == cand[i].typ && c.bits == cand[i].bits {
					selected = true
					break
				}
			}
			if !selected && (bestExtra < 0 || score > bestScore) {
				bestExtra = i
				bestScore = score
			}
		}
		if bestExtra < 0 {
			break
		}
		if available < 0 {
			available = 0
			blocked := f.blockedFRegs(0)
			for _, reg := range fpAllocRegs {
				if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
					available++
				}
			}
		}
		reserve := extraFloatConstFreeReserve
		if len(f.fconsts) >= 5 {
			reserve = loopFloatConstFreeReserve
		}
		if available <= reserve {
			break
		}
		f.preloadFloatConst(storage{kind: stConst, typ: cand[bestExtra].typ, cval: cand[bestExtra].bits})
		available--
		f.stats.peep("fp-cache-extra-repeated")
	}
	f.suppressFloatLiteral = oldSuppress
}

func (f *zT1Body) countFreeFPRegs() int {
	n := 0
	blocked := f.blockedFRegs(0)
	for _, reg := range fpAllocRegs {
		if !blocked.has(reg) && f.fregUser[reg] == nilNodeID {
			n++
		}
	}
	return n
}

// pushFReg pushes a V-resident float value of the given type.
func (f *zT1Body) pushFReg(r Reg, typ machineType) *elem {
	e := f.pushValue(storage{kind: stReg, typ: typ, reg: r})
	f.fregUser[r] = f.s.head.prev
	return e
}

// loadFConst materializes a float constant's bits into V register r (via a GP
// scratch).
func (f *zT1Body) loadFConst(r Reg, st storage) {
	if f.opt(optFPImmediateConst) {
		bits := uint64(st.cval)
		if st.typ == mtF32 {
			bits = uint64(uint32(st.cval))
		}
		if bits == 0 {
			f.a.FmovFromGpr(r, a64.ZR, st.typ == mtF64)
			f.stats.peep("fp-immediate-zero")
			return
		}
		if imm8, ok := encodeFPImmediate(bits, st.typ == mtF64); ok {
			f.a.FmovImm(r, imm8, st.typ == mtF64)
			f.stats.peep("fp-immediate-const")
			return
		}
	}
	if f.floatLiteralPool && !f.suppressFloatLiteral {
		f.recordFloatLiteral(uint64(st.cval), st.typ == mtF64, f.a.LdrLiteralF(r, st.typ == mtF64))
		f.stats.peep("fp-literal-const")
		return
	}
	t := f.allocReg(0)
	if st.typ == mtF64 {
		f.a.MovImm64(t, uint64(st.cval))
		f.a.FmovFromGpr(r, t, true)
	} else {
		f.a.MovImm32(t, int32(uint32(st.cval)))
		f.a.FmovFromGpr(r, t, false)
	}
	f.release(t)
}

func (f *zT1Fn) recordFloatLiteral(bits uint64, f64 bool, site int) {
	if !f64 {
		bits = uint64(uint32(bits))
	}
	for i := range f.scratchState().floatPool {
		c := &f.scratchState().floatPool[i]
		if !c.v128 && c.bits == bits && c.f64 == f64 {
			f.scratchState().floatPoolSites = append(f.scratchState().floatPoolSites, floatPoolSite{off: uint32(site), next: c.head})
			c.head = uint32(len(f.scratchState().floatPoolSites))
			f.recordPCRelative(site)
			return
		}
	}
	f.scratchState().floatPoolSites = append(f.scratchState().floatPoolSites, floatPoolSite{off: uint32(site)})
	f.scratchState().floatPool = append(f.scratchState().floatPool, floatPoolConst{bits: bits, head: uint32(len(f.scratchState().floatPoolSites)), f64: f64})
	f.recordPCRelative(site)
}

func (f *zT1Fn) recordV128Literal(lo, hi uint64, site int) {
	for i := range f.scratchState().floatPool {
		c := &f.scratchState().floatPool[i]
		if c.v128 && c.bits == lo && c.hiBits == hi {
			f.scratchState().floatPoolSites = append(f.scratchState().floatPoolSites, floatPoolSite{off: uint32(site), next: c.head})
			c.head = uint32(len(f.scratchState().floatPoolSites))
			f.recordPCRelative(site)
			return
		}
	}
	f.scratchState().floatPoolSites = append(f.scratchState().floatPoolSites, floatPoolSite{off: uint32(site)})
	f.scratchState().floatPool = append(f.scratchState().floatPool, floatPoolConst{bits: lo, hiBits: hi, head: uint32(len(f.scratchState().floatPoolSites)), v128: true})
	f.recordPCRelative(site)
}

// encodeFPImmediate is the inverse of ARM's VFPExpandImm for f32/f64. The
// representable set is exact: one sign bit, a constrained exponent, the high
// four fraction bits, and zero in every remaining fraction bit.
func encodeFPImmediate(bits uint64, f64 bool) (uint8, bool) {
	var sign, exponent, fraction uint64
	var repeatBits uint64
	if f64 {
		sign = bits >> 63
		exponent = bits >> 52 & 0x7ff
		fraction = bits & (uint64(1)<<52 - 1)
		if fraction&(uint64(1)<<48-1) != 0 {
			return 0, false
		}
		repeatBits = exponent >> 2 & 0xff
	} else {
		bits = uint64(uint32(bits))
		sign = bits >> 31
		exponent = bits >> 23 & 0xff
		fraction = bits & (uint64(1)<<23 - 1)
		if fraction&(uint64(1)<<19-1) != 0 {
			return 0, false
		}
		repeatBits = exponent >> 2 & 0x1f
	}
	b6 := repeatBits & 1
	repeatMask := uint64(0x1f)
	topBit := uint64(7)
	fracShift := uint(19)
	if f64 {
		repeatMask = 0xff
		topBit = 10
		fracShift = 48
	}
	if repeatBits != b6*repeatMask || exponent>>topBit != b6^1 {
		return 0, false
	}
	return uint8(sign<<7 | b6<<6 | (exponent&3)<<4 | fraction>>fracShift), true
}

// loadFMask materializes a 32/64-bit bit mask into V register dst (via a GP
// scratch).
func (f *zT1Body) loadFMask(dst Reg, mask64 uint64, mask32 uint32, f64 bool) {
	t := f.allocReg(0)
	if f64 {
		f.a.MovImm64(t, mask64)
		f.a.FmovFromGpr(dst, t, true)
	} else {
		f.a.MovImm32(t, int32(mask32))
		f.a.FmovFromGpr(dst, t, false)
	}
	f.release(t)
}

// IEEE-754 sign/magnitude masks for scalar sign operations.
const (
	fSignMask32 uint32 = 0x80000000
	fMagMask32  uint32 = 0x7fffffff
	fSignMask64 uint64 = 0x8000000000000000
	fMagMask64  uint64 = 0x7fffffffffffffff
)

// Rounding modes for FRINT* (nearest/floor/ceil/trunc), matching wasm's
// non-trapping rounding. The encoder maps these selectors to
// FRINTN/FRINTM/FRINTP/FRINTZ.
const (
	roundNearest byte = 'n'
	roundFloor   byte = 'm'
	roundCeil    byte = 'p'
	roundTrunc   byte = 'z'
)

// --- float op handlers ---

func (f *zT1Body) fconst(bits uint64, typ machineType) {
	f.pushValue(storage{kind: stConst, typ: typ, cval: int64(bits)})
}

// fbin lowers add/sub/mul/div via the 3-operand form dst = s1 <op> s2. Both
// operands are read directly (a pinned local is borrowed, never copied), and the
// result lands in a reused owned-operand register or a fresh one — so no operand is
// pre-copied to scratch.
//
// arm64 has no memory-source float ops (§4a): a stMemRef right operand is not
// folded here; operandRegF materializes it with an explicit LDR (loadFMemRef).
// memOp is retained for caller-signature parity with the amd64 twin and is unused.
func (f *zT1Body) fbin(vop func(dst, s1, s2 Reg, f64 bool), memOp byte, f64, poolRHS bool) {
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	b := f.popValue()
	a := f.popValue()
	s1, o1 := f.operandRegF(a)
	f.fpinned = f.fpinned.add(s1)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f.zT1Fn, s1, true, f64)
	}
	oldSuppress := f.suppressFloatLiteral
	f.suppressFloatLiteral = !poolRHS
	s2, o2 := f.operandRegF(b)
	f.suppressFloatLiteral = oldSuppress
	f.spillFloor = oldFloor
	// Destination: reuse an owned operand's register in place (it is being
	// consumed), else a fresh register so a borrowed pinned local isn't clobbered.
	var dst Reg
	switch {
	case o1:
		dst = s1
	case o2:
		dst = s2
	default:
		// Both operands are borrowed pinned locals (blocked from allocation via the
		// pinned-local mask); s1 is also fpinned here, so a fresh dst avoids both.
		dst = f.allocFReg(0)
	}
	f.fpinned = f.fpinned.remove(s1)
	if regallocCheckEnabled {
		checkRestoreRead(f.zT1Fn, read)
	}
	vop(dst, s1, s2, f64)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
	f.pushFReg(dst, mtOf2(f64))
}

func (f *zT1Body) fbinInto(dst Reg, vop func(dst, s1, s2 Reg, f64 bool), memOp byte, f64 bool) {
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	b := f.popValue()
	a := f.popValue()
	s1, o1 := f.operandRegF(a)
	f.fpinned = f.fpinned.add(s1)
	var read regallocReadMask
	if regallocCheckEnabled {
		read = checkProtectRead(f.zT1Fn, s1, true, f64)
	}
	s2, o2 := f.operandRegF(b)
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.remove(s1)
	if regallocCheckEnabled {
		checkRestoreRead(f.zT1Fn, read)
	}
	vop(dst, s1, s2, f64)
	if o1 && dst != s1 {
		f.releaseF(s1)
	}
	if o2 && dst != s2 {
		f.releaseF(s2)
	}
}

// scalarFMinMaxInto implements wasm min/max for one scalar lane. Branch on the
// ordered compare; equal uses bitwise zero fixups, distinct ordered operands use
// scalar FMIN/FMAX, and unordered propagates a quiet NaN through scalar add.
func (f *zT1Body) scalarFMinMaxInto(xa, xb Reg, f64, isMax bool) {
	// ARM64 scalar FMIN/FMAX (not FMINNM/FMAXNM) implements exact Wasm semantics:
	// propagates NaN (quieting sNaN) and orders -0.0 < +0.0 in a single instruction.
	if isMax {
		f.a.Fmax(xa, xa, xb, f64)
	} else {
		f.a.Fmin(xa, xa, xb, f64)
	}
}

// fminmaxInto lowers scalar wasm min/max through the NaN and signed-zero helper.
// When dst is supplied, it is a pinned local's V register and the result
// is sunk there directly; otherwise an owned operand register is reused.
func (f *zT1Body) fminmaxInto(dst Reg, f64, isMax bool) {
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	b := f.popValue()
	a := f.popValue()
	xa, xaOwned := f.operandRegF(a)
	f.fpinned = f.fpinned.add(xa)
	xb, xbOwned := f.operandRegF(b) // read-only: compared and combined into xa
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.remove(xa)
	if dst == regNone {
		if xaOwned {
			dst = xa
		} else {
			dst = f.allocFReg(maskOf(xa, xb))
		}
	}
	if dst == xb && dst != xa {
		f.scalarFMinMaxInto(dst, xa, f64, isMax)
	} else {
		if dst != xa {
			f.a.FmovReg(dst, xa, f64)
		}
		f.scalarFMinMaxInto(dst, xb, f64, isMax)
	}
	if xaOwned && dst != xa {
		f.releaseF(xa)
	}
	if xbOwned {
		f.releaseF(xb)
	}
	f.pushFReg(dst, mtOf2(f64))
}

func (f *zT1Body) fminmax(f64, isMax bool) {
	f.fminmaxInto(regNone, f64, isMax)
}

func (f *zT1Body) fsqrt(f64 bool) {
	src, owned := f.operandRegF(f.popValue())
	dst := src
	if !owned { // borrowed pinned local: write a fresh dest, leave the local intact
		dst = f.allocFReg(maskOf(src))
	}
	f.a.Fsqrt(dst, src, f64)
	f.pushFReg(dst, mtOf2(f64))
}

// fsignInto writes a local assignment directly with the native sign op,
// preserving signaling NaN payloads. The regular path uses a bitwise mask
// and produces an owned value.
func (f *zT1Body) fsignInto(dst Reg, f64, neg bool) {
	src, owned := f.operandRegF(f.popValue())
	if dst == regNone {
		saved := f.fpinned
		f.fpinned = saved.add(src)
		m := f.allocFReg(0)
		f.fpinned = f.fpinned.add(m)
		if neg {
			f.loadFMask(m, fSignMask64, fSignMask32, f64)
		} else {
			f.loadFMask(m, fMagMask64, fMagMask32, f64)
		}
		f.fpinned = saved
		dst = src
		if !owned {
			dst = f.allocFReg(maskOf(src, m))
		}
		if neg {
			f.a.Eor16b(dst, src, m)
		} else {
			f.a.And16b(dst, src, m)
		}
		f.releaseF(m)
	} else {
		if neg {
			f.a.NeonFneg(dst, src, f64)
		} else {
			f.a.NeonFabs(dst, src, f64)
		}
		f.stats.peep("float-native-sign")
	}
	if owned && dst != src {
		f.releaseF(src)
	}
	f.pushFReg(dst, mtOf2(f64))
}

func (f *zT1Body) fsign(f64, neg bool) { f.fsignInto(regNone, f64, neg) }

func (f *zT1Body) fround(f64 bool, mode byte) {
	src, owned := f.operandRegF(f.popValue())
	dst := src
	if !owned { // borrowed pinned local: round into a fresh dest, leave the local intact
		dst = f.allocFReg(maskOf(src))
	}
	f.a.Frint(dst, src, f64, mode)
	f.pushFReg(dst, mtOf2(f64))
}

// tryRoundedF32ToU32 fuses an f32 integral-rounding operation followed by
// i32.trunc_f32_u. Once rounded, every finite input is integral. No valid f32
// result converts to UINT32_MAX: the greatest representable f32 below 2^32 is
// 2^32-256. FCVTZU therefore leaves UINT32_MAX as an unambiguous upper-overflow
// sentinel, while FCMP #0 rejects negative values and unordered NaNs. This is
// deliberately limited to f32 and the immediately adjacent unsigned i32
// conversion; general truncation also accepts fractional values in (-1, 0).
func (f *zT1Body) tryRoundedF32ToU32(r *wasm.Reader, mode byte) bool {
	next, ok := r.Peek()
	if !ok || next != 0xa9 || profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	_, _ = r.Byte() // consume i32.trunc_f32_u

	f.materializePendingTraps()
	src, owned := f.operandRegF(f.popValue())
	dst := src
	if !owned {
		dst = f.allocFReg(maskOf(src))
	}
	f.a.Frint(dst, src, false, mode)
	f.a.FcmpZero(dst, false)
	f.trapIf(a64.CondLT, trapTruncOverflow) // negative or unordered (NaN)

	result := f.allocReg(0)
	f.a.Fcvtzu(result, dst, false, false)
	f.a.CmnImm32(result, 1)
	f.trapIf(a64.CondEQ, trapTruncOverflow) // rounded value >= 2^32 or +Inf
	if owned {
		f.releaseF(src)
	} else {
		f.releaseF(dst)
	}
	f.pushReg(result, mtI32)
	f.stats.peep("rounded-f32-u32-trunc")
	return true
}

// fcopysign selects the sign bit from b and all other bits from a. BSL is
// bitwise, so even signaling NaN payloads are preserved without FP arithmetic.
func (f *zT1Body) fcopysign(f64 bool) {
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	b := f.popValue()
	a := f.popValue()
	if a.st.kind == stConst && b.st.kind == stConst {
		f.spillFloor = oldFloor
		sign := uint64(fSignMask32)
		if f64 {
			sign = fSignMask64
		}
		f.fconst(uint64(a.st.cval)&^sign|uint64(b.st.cval)&sign, mtOf2(f64))
		return
	}
	saved := f.fpinned
	xa, ownA := f.operandRegF(a)
	f.fpinned = saved.add(xa)
	xb, ownB := f.operandRegF(b)
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.add(xb)
	dst := f.allocFReg(maskOf(xa, xb))
	f.fpinned = f.fpinned.add(dst)
	f.loadFMask(dst, fSignMask64, fSignMask32, f64)
	f.a.NeonBsl16b(dst, xb, xa)
	f.fpinned = saved
	if ownA {
		f.releaseF(xa)
	}
	if ownB {
		f.releaseF(xb)
	}
	f.pushFReg(dst, mtOf2(f64))
	f.stats.peep("float-copysign-bsl")
}

// fcmp lowers a NaN-correct float comparison to a 0/1 i32 result. arm64 FCMP sets
// NZCV with a defined unordered result (V set, Z clear), so each wasm float compare
// lowers directly to FCMP + Cset with the float condition (§4b) — no parity dance.
func (f *zT1Body) fcmp(kind wOp, f64 bool) {
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	b := f.popValue()
	a := f.popValue()
	if isFloatZeroConst(b, f64) || isFloatZeroConst(a, f64) {
		swapped := !isFloatZeroConst(b, f64)
		val := a
		if swapped {
			val = b
		}
		xr, owned := f.operandRegF(val)
		f.spillFloor = oldFloor
		dst := f.allocReg(0)
		f.a.FcmpZero(xr, f64)
		f.a.Cset32(dst, floatZeroCompareCond(kind, swapped))
		if owned {
			f.releaseF(xr)
		}
		f.stats.peep("float-compare-zero")
		f.pushReg(dst, mtI32)
		return
	}
	xa, xaOwned := f.operandRegF(a) // read-only: only compared
	saved := f.fpinned
	f.fpinned = saved.add(xa)
	xb, xbOwned := f.operandRegF(b) // read-only: only compared
	f.spillFloor = oldFloor
	f.fpinned = f.fpinned.add(xb)
	dst := f.allocReg(0)
	f.emitFCmpCset(kind, xa, xb, f64, dst)
	f.fpinned = saved
	if xaOwned {
		f.releaseF(xa)
	}
	if xbOwned {
		f.releaseF(xb)
	}
	f.pushReg(dst, mtI32)
}

// emitFCmpCset emits FCMP plus the NaN-correct CSET for a float relational op,
// landing a 0/1 i32 boolean in dst. The ordered ops (gt/ge/lt/le) use GT/GE
// (unordered clears N=V, so NaN yields false); lt/le swap the operands. Shared by
// fcmp (eager boolean).
func (f *zT1Body) emitFCmpCset(kind wOp, xa, xb Reg, f64 bool, dst Reg) {
	if xa == xb && (kind == opLtS || kind == opGtS) {
		// Inputs have been evaluated; strict self-relations are false even for NaN.
		f.a.MovImm32(dst, 0)
		f.stats.peep("float-self-compare-zero")
		return
	}
	switch kind {
	case opEq: // ordered equal: EQ requires Z=1, which unordered does not set
		f.a.Fcmp(xa, xb, f64)
		f.a.Cset32(dst, condE)
	case opNe: // not-equal or unordered: NE (Z=0) is set on both
		f.a.Fcmp(xa, xb, f64)
		f.a.Cset32(dst, condNE)
	case opGtS: // fc gt
		f.a.Fcmp(xa, xb, f64)
		f.a.Cset32(dst, a64.CondGT)
	case opGeS: // fc ge
		f.a.Fcmp(xa, xb, f64)
		f.a.Cset32(dst, a64.CondGE)
	case opLtS: // a<b == b>a
		f.a.Fcmp(xb, xa, f64)
		f.a.Cset32(dst, a64.CondGT)
	case opLeS: // a<=b == b>=a
		f.a.Fcmp(xb, xa, f64)
		f.a.Cset32(dst, a64.CondGE)
	}
}

// i2f converts a signed integer to float. srcWide selects an i64 source.
func (f *zT1Body) i2f(f64, srcWide bool) {
	gpr, owned := f.materializeRead(f.popValue())
	xmm := f.allocFReg(0)
	f.a.Scvtf(xmm, gpr, f64, srcWide)
	if owned {
		f.release(gpr)
	} else {
		f.stats.peep("int-float-read")
	}
	f.pushFReg(xmm, mtOf2(f64))
}

// i2fU converts an unsigned integer directly with AArch64 UCVTF. Besides being
// shorter than the old branch-and-bias sequence, the native instruction handles
// the full u64 range and IEEE rounding without relying on width-flag conventions.
func (f *zT1Body) i2fU(r *wasm.Reader, f64, srcWide bool) {
	if f.tryUnsignedCopySign(r, f64) {
		return
	}
	gpr, owned := f.materializeRead(f.popValue())
	xmm := f.allocFReg(0)
	f.a.Ucvtf(xmm, gpr, f64, srcWide)
	if owned {
		f.release(gpr)
	} else {
		f.stats.peep("int-float-read")
	}
	f.pushFReg(xmm, mtOf2(f64))
}

// An unsigned conversion always produces a positive sign, including for zero.
// Abs and neg only set or flip that bit, so a subsequent copysign can use an
// equivalent signed zero as its sign operand.
func (f *zT1Body) tryUnsignedCopySign(r *wasm.Reader, f64 bool) bool {
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	abs, neg, copysign := byte(0x8b), byte(0x8c), byte(0x98)
	sign := uint64(fSignMask32)
	if f64 {
		abs, neg, copysign, sign = 0x99, 0x9a, 0xa6, fSignMask64
	}
	probe := *r
	var bits uint64
	for {
		op, ok := probe.Peek()
		if !ok {
			return false
		}
		switch op {
		case abs:
			bits = 0
		case neg:
			bits ^= sign
		case copysign:
			_, _ = probe.Byte()
			*r = probe
			f.dropValue() // preserve any traps from evaluating the integer
			f.fconst(bits, mtOf2(f64))
			f.fcopysign(f64)
			f.stats.peep("unsigned-float-copysign")
			return true
		default:
			return false
		}
		_, _ = probe.Byte()
	}
}

// Fold u32-to-f64, multiplication by an exact binary fraction, and
// truncation to i64. A numerator of at most 21 bits times a u32 is exact
// in f64, and division by a small power of two cannot round or saturate.
// tryFoldUnsignedSqrtSquare replaces trunc_u(sqrt(float(x) * float(x)))
// with the unchanged u32 x when both conversions read the same local.
// Binary64 represents every u32 exactly. For x in binade k, half an ulp
// of x² is 2^(2k-53) or 2^(2k-52), depending on its binade. Both are smaller
// than the distance from x² to the squares of the midpoints around x.
// The rounded product therefore
// still has correctly rounded sqrt x. Powers of two and zero square exactly.
func (f *zT1Body) tryFoldUnsignedSqrtSquare(r *wasm.Reader) bool {
	if next, ok := r.Peek(); !ok || next != 0x20 || len(f.intervalLast) != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	value := f.s.back()
	if value == nil || value.elemKind() != ekValue || value.st.typ != mtI32 ||
		value.st.kind != stLocalReg && value.st.kind != stLocalRef {
		return false
	}
	probe := *r
	_, _ = probe.Byte() // local.get
	idx, err := probe.U32()
	if err != nil {
		return false
	}
	local := uint32(int(idx) + f.localBase)
	if value.st.aux != local {
		return false
	}
	for _, want := range [...]byte{0xb8, 0xa2, 0x9f, 0xab} { // convert_u, mul, sqrt, trunc_u
		if op, err := probe.Byte(); err != nil || op != want {
			return false
		}
	}
	*r = probe
	// The removed truncation would have written a W register. Match it even
	// when a serialized parameter already carries nonzero high bits.
	facts := value.st.valueFacts()
	if !facts.has(factUpper32Zero) {
		src, owned := f.materializeRead(f.popValue())
		dst := src
		if !owned {
			dst = f.allocReg(maskOf(src))
		}
		f.a.MovReg32(dst, src)
		f.pushReg(dst, mtI32).st.setValueFacts(facts | factUpper32Zero)
	}
	f.stats.peep("u32-f64-sqrt-square")
	return true
}

func (f *zT1Body) tryExactUnsignedScale(r *wasm.Reader) bool {
	if next, ok := r.Peek(); !ok || next != 0x44 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return false
	}
	probe := *r
	_, _ = probe.Byte() // f64.const
	value, err := probe.LEU64()
	if err != nil || value>>63 != 0 {
		return false
	}
	exp := int((value >> 52) & 0x7ff)
	if exp == 0 || exp == 0x7ff {
		return false
	}
	mantissa := value&(1<<52-1) | 1<<52
	zeros := bits.TrailingZeros64(mantissa)
	numerator := mantissa >> zeros
	shift := 1023 + 52 - exp - zeros
	if shift < 0 || shift > 32 || numerator >= 1<<21 {
		return false
	}
	mul, _ := probe.Byte()
	prefix, _ := probe.Byte()
	sat, err := probe.U32()
	if mul != 0xa2 || prefix != 0xfc || err != nil || sat != 6 && sat != 7 {
		return false
	}
	*r = probe

	operand := f.popValue()
	upper32Zero := operand.st.valueFacts().has(factUpper32Zero)
	x, owned := f.materializeRead(operand)
	dst := f.allocReg(maskOf(x))
	if upper32Zero && f.exactUnsignedScaleShiftAdd(dst, x, numerator, shift) {
		f.stats.peep("exact-u32-f64-scale-shift-add")
	} else {
		f.a.MovImm32(dst, int32(numerator))
		f.a.Umull(dst, x, dst)
		if shift != 0 {
			f.a.LsrImm(dst, dst, uint8(shift), false)
		}
	}
	if owned {
		f.release(x)
	}
	f.pushReg(dst, mtI64)
	f.stats.peep("exact-u32-f64-scale")
	return true
}

// exactUnsignedScaleShiftAdd selects short addition chains for exact
// numerator/2^shift scales. Splitting numerator=q*2^shift+r gives
// floor(numerator*x/2^shift) = q*x + floor(r*x/2^shift). When r is a power of
// two and q has a one-instruction shifted form, this avoids integer multiply.
func (f *zT1Body) exactUnsignedScaleShiftAdd(dst, x Reg, numerator uint64, shift int) bool {
	if shift <= 0 || shift >= 64 {
		return false
	}
	mask := uint64(1)<<shift - 1
	remainder := numerator & mask
	if remainder == 0 || remainder&(remainder-1) != 0 {
		return false
	}
	rightShift := uint8(shift - bits.TrailingZeros64(remainder))
	quotient := numerator >> shift
	switch {
	case quotient == 0:
		f.a.LsrImm(dst, x, rightShift, false)
	case quotient == 1:
		f.a.AddShiftedReg(dst, x, x, a64.RegShiftLSR, rightShift, false)
	case quotient&(quotient-1) == 0:
		leftShift := uint8(bits.TrailingZeros64(quotient))
		f.a.LslImm(dst, x, leftShift, false)
		f.a.AddShiftedReg(dst, dst, x, a64.RegShiftLSR, rightShift, false)
	case (quotient-1)&(quotient-2) == 0:
		leftShift := uint8(bits.TrailingZeros64(quotient - 1))
		f.a.AddShifted(dst, x, x, leftShift, false)
		f.a.AddShiftedReg(dst, dst, x, a64.RegShiftLSR, rightShift, false)
	default:
		return false
	}
	return true
}

// truncLimitBits returns the exclusive source-width float bounds outside which a
// trunc to the given integer type must trap (x valid iff min < x < max). Mirrors
// WARP FloatTruncLimitsExcl.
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

// loadFConstBits materializes raw float bits into a fresh V register.
func (f *zT1Body) loadFConstBits(bits uint64, f64 bool) Reg {
	x := f.allocFReg(0)
	f.loadFConst(x, storage{typ: mtOf2(f64), cval: int64(bits)})
	return x
}

// f2iTrunc converts float→int with truncation, trapping (TruncOverflow) on NaN or
// out-of-range. srcF64 selects the source width; dstWide the i64 destination.
func (f *zT1Body) f2iTrunc(dstWide, srcF64, signed bool) {
	f.materializePendingTraps()
	x, owned := f.operandRegF(f.popValue())
	f.fpinned = f.fpinned.add(x)

	minBits, maxBits := truncLimitBits(signed, srcF64, dstWide)
	lo := f.loadFConstBits(minBits, srcF64)
	f.a.Fcmp(x, lo, srcF64)
	f.releaseF(lo)
	f.trapIf(a64.CondLE, trapTruncOverflow) // x <= lower-exclusive limit, or unordered (NaN)
	hi := f.loadFConstBits(maxBits, srcF64)
	f.a.Fcmp(x, hi, srcF64)
	f.releaseF(hi)
	f.trapIf(a64.CondGE, trapTruncOverflow) // x >= upper-exclusive limit

	r := f.allocReg(0)
	if signed {
		f.a.Fcvtzs(r, x, srcF64, dstWide)
	} else {
		f.a.Fcvtzu(r, x, srcF64, dstWide)
	}
	f.fpinned = f.fpinned.remove(x)
	if owned {
		f.releaseF(x)
	}
	f.pushReg(r, mtOfInt(dstWide))
}

// --- saturating float→int truncation (0xFC 0-7): NaN→0, out-of-range clamps ---

// AArch64 FCVTZS/FCVTZU already provide WebAssembly's saturating semantics:
// truncate toward zero, clamp to the destination range, and map NaN to zero.
// Reading the operand allows a pinned float local/global to stay borrowed.
func (f *zT1Body) truncSat(f64src, dstWide, signed bool) {
	x, owned := f.operandRegF(f.popValue())
	r := f.allocReg(0)
	if signed {
		f.a.Fcvtzs(r, x, f64src, dstWide)
	} else {
		f.a.Fcvtzu(r, x, f64src, dstWide)
	}
	if owned {
		f.releaseF(x)
	}
	f.pushReg(r, mtOfInt(dstWide))
}

func (f *zT1Body) fpromote() { // f32 → f64
	x := f.materializeF(f.popValue())
	f.a.FcvtS2D(x, x)
	f.pushFReg(x, mtF64)
}
func (f *zT1Body) fdemote() { // f64 → f32
	x := f.materializeF(f.popValue())
	f.a.FcvtD2S(x, x)
	f.pushFReg(x, mtF32)
}

func (f *zT1Body) reinterpretIntToFloat(wide bool) {
	gpr, owned := f.materializeRead(f.popValue())
	xmm := f.allocFReg(0)
	f.a.FmovFromGpr(xmm, gpr, wide)
	if owned {
		f.release(gpr)
	} else {
		f.stats.peep("reinterpret-read")
	}
	f.pushFReg(xmm, mtOf2(wide))
}
func (f *zT1Body) reinterpretFloatToInt(wide bool) {
	value := f.popValue()
	if value.st.kind == stConst {
		bits := value.st.cval
		if !wide {
			bits = int64(int32(bits))
		}
		f.pushValue(storage{kind: stConst, typ: mtOfInt(wide), cval: bits})
		return
	}
	xmm, owned := f.operandRegF(value)
	gpr := f.allocReg(0)
	f.a.FmovToGpr(gpr, xmm, wide)
	if owned {
		f.releaseF(xmm)
	} else {
		f.stats.peep("reinterpret-read")
	}
	f.pushReg(gpr, mtOfInt(wide))
}

// fload / fstore reuse the integer bounds-checked effective-address path.
func (f *zT1Body) fload(r *wasm.Reader, f64 bool) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := 4
	if f64 {
		size = 8
	}
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size, true)
		x := f.allocFReg(0)
		f.a.LdrFIdx(x, base, ea, disp, f64)
		f.release(base)
		f.release(ea)
		f.pushFReg(x, mtF32)
		if f64 {
			f.s.back().st.typ = mtF64
		}
		return nil
	}
	addrLocal, addrOK := localAddressKey(f.s.back())
	aliasLocal := -1
	if addrOK {
		aliasLocal = addrLocal
	}
	rangeExtent := int32(0)
	if floatLoadSpanEnabled && f.localBase == 0 {
		rangeExtent = f.loadRangeExtent(r, off, size)
	}
	ea, eaOwned, borrow, disp, uxtw := f.memAddrMode(off, size, true, rangeExtent, f.guardMode, true)
	if !eaOwned && borrow < 0 {
		// Borrowed pinned global: emit float load immediately with zero address copy.
		out := f.allocFReg(0)
		if uxtw {
			f.a.LdrFIdxUXTW(out, linMemReg, ea, disp, f64)
		} else {
			f.a.LdrFIdx(out, linMemReg, ea, disp, f64)
		}
		typ := mtF32
		if f64 {
			typ = mtF64
		}
		f.pushFReg(out, typ)
		f.stats.peep("global-base-direct-load")
		return nil
	}
	st := fmemRefStorage(ea, disp, f64, borrow, aliasLocal)
	if uxtw {
		st = st.withMemUXTW()
	}
	if !f.guardMode {
		st.markMemBoundsProven()
	}
	f.pushValue(st)
	if eaOwned {
		f.regUser[ea] = f.s.head.prev
	}
	return nil
}

func (f *zT1Body) fstore(r *wasm.Reader, f64 bool) error {
	f.clearMemLoadCache()
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := 4
	if f64 {
		size = 8
	}
	f.materializePendingTraps()
	value := f.popValue()
	var xmm Reg
	owned := true
	if f.opt(optFloatMemoryBorrow) {
		xmm, owned = f.operandRegF(value)
		if !owned {
			f.stats.peep("float-store-borrow")
		}
	} else {
		xmm = f.materializeF(value)
	}
	previousPins := f.fpinned
	f.fpinned = f.fpinned.add(xmm)
	if f.usesIndexedMemory(memoryIndex) {
		f.materializePendingLoads()
		base, ea, disp := f.indexedMemAddr(memoryIndex, off, size, true)
		f.a.StrFIdx(base, ea, xmm, disp, f64)
		f.release(base)
		f.release(ea)
		f.fpinned = previousPins
		if owned {
			f.releaseF(xmm)
		}
		return nil
	}
	addrLocal, addrOK := localAddressKey(f.s.back())
	ea, eaOwned, _, disp, uxtw := f.memAddrMode(off, size, true, 0, f.guardMode, true)
	f.pinned = f.pinned.add(ea)
	f.materializePendingLoadsBeforeStore(ea, addrLocal, addrOK, disp, size)
	if uxtw {
		f.a.StrFIdxUXTW(linMemReg, ea, xmm, disp, f64)
	} else {
		f.a.StrFIdx(linMemReg, ea, xmm, disp, f64)
	}
	f.pinned = f.pinned.remove(ea)
	f.fpinned = previousPins
	if eaOwned {
		f.release(ea)
	}
	if owned {
		f.releaseF(xmm)
	}
	return nil
}

// helpers

func (f *zT1Fn) loadFMemRef(dst Reg, e *elem) {
	if regallocCheckEnabled {
		f.checkConsumeMemRef(e)
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileNode(e)
		defer f.switchProfileOrigin(previous)
	}
	st := e.st
	if st.memUXTW() {
		f.a.LdrFIdxUXTW(dst, linMemReg, st.reg, st.memDisp(), st.typ == mtF64)
	} else {
		f.a.LdrFIdx(dst, linMemReg, st.reg, st.memDisp(), st.typ == mtF64)
	}
}

func fsize(f64 bool) int {
	if f64 {
		return 8
	}
	return 4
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

var floatConstSlotRankingEnabled = true

type floatConstCandidate struct {
	typ  machineType
	bits int64
	n    int
}

// An unchanged hot entry must not hide decisive evidence for replacing the
// other entry. Keep its original register slot and the existing two-to-one
// threshold for the one changed lease. Disjoint pair changes use the old rule.
func rankSingleFloatConstReplacement(candidates []floatConstCandidate, first, best [2]int) [2]int {
	if first[1] < 0 || best[1] < 0 {
		return first
	}
	shared := 0
	stale := -1
	for slot, index := range first {
		if index == best[0] || index == best[1] {
			shared++
		} else {
			stale = slot
		}
	}
	if shared != 1 {
		return first
	}
	replacement := best[0]
	if replacement == first[0] || replacement == first[1] {
		replacement = best[1]
	}
	if candidates[replacement].n >= 2*candidates[first[stale]].n {
		first[stale] = replacement
	}
	return first
}

var scopedLoopFloatConstsEnabled = true
