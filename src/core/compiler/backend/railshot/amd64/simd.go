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
	"fmt"
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"math"
	"os"
	"runtime"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// moduleLiteralIslandEnabled defers compact function pools to one module
// island. WAGO_AMD64_NOMODULELITERALS=1 is the byte/performance rollback oracle.
var moduleLiteralIslandEnabled = true

func moduleLiteralIsland(policy CodegenPolicy) bool {
	return moduleLiteralIslandEnabled && policy.CompactNative
}

func (f *fn) materializeV128(e *elem) Reg {
	if regallocCheckEnabled {
		f.checkUse(e)
	}

	if e.isDeferred() {
		panic("amd64: deferred v128 op not supported")
	}
	switch e.st.kind {
	case stReg:
		return e.st.reg
	case stConst:
		if e.st.typ == mtV128 && e.st.cval == 0 {
			x := f.allocFReg(0)
			opVPxor.emit(f, x, x, x)
			f.occupyF(e, x)
			return x
		}
	case stSlot:
		oldFloor := f.spillFloor
		if end := e.st.slotIndex() + e.st.typ.stackSlots(); end > f.spillFloor {
			f.spillFloor = end
		}
		x := f.allocFReg(0)
		f.spillFloor = oldFloor
		before := f.a.Len()
		f.mov128LoadDisp(x, RSP, f.spillOff(e.st.slotIndex()))
		if profileEnabled {
			f.recordProfileCodeSite(before, "vector-reload")
		}
		f.occupyF(e, x)
		return x
	case stLocalRef:
		x := f.allocFReg(0)
		f.loadFrameVector(x, f.localAddr(e.st.index()))
		f.occupyF(e, x)
		return x
	case stLocalReg:
		// Pinned v128 local: if relinquished to its frame slot after being popped
		// off f.s, reload from its home slot rather than reading the reused XMM.
		idx := e.st.index()
		if f.locals[idx].state == lsMem {
			x := f.allocFReg(0)
			f.loadFrameVector(x, f.localAddr(idx))
			f.occupyF(e, x)
			return x
		}
		x := f.allocFReg(maskOf(e.st.reg))
		before := f.a.Len()
		f.mov128(x, e.st.reg)
		if profileEnabled {
			f.recordProfileCodeSite(before, "vector-borrow-copy")
		}
		f.occupyF(e, x)
		return x
	}
	panic("amd64: cannot materialize v128 storage")
}

func (f *fn) pushVReg(r Reg) *elem {
	e := f.pushValue(storage{kind: stReg, typ: mtV128, reg: r})
	f.fregUser[r] = e
	return e
}

// v128ConstReg holds a v128.const value cached in a reserved XMM register.
type v128ConstReg struct {
	lo, hi uint64
	reg    Reg
}

// maxV128Consts bounds how many distinct repeated v128 constants get a reserved
// XMM register per function. Covers both wasm v128.const immediates and the fixed
// masks/tables that emulation lowerings (popcnt, swizzle, q15mulr) rebuild in a
// hot loop otherwise, so it is a little above the two an emulation typically needs.
const maxV128Consts = 4

// emulationConsts returns the fixed 128-bit constants a SIMD opcode's lowering
// materializes in-register. preloadV128Consts reserves them like wasm v128.const
// immediates so a hot loop builds them once at entry instead of every iteration.
// Keep in sync with the corresponding lowerings.
func emulationConsts(sub uint32) [][2]uint64 {
	switch sub {
	case 0x62: // i8x16.popcnt: low-nibble mask + nibble popcount LUT
		return [][2]uint64{
			{0x0f0f0f0f0f0f0f0f, 0x0f0f0f0f0f0f0f0f},
			{0x0302020102010100, 0x0403030203020201},
		}
	case 0x0e: // i8x16.swizzle: saturating-add bias (0x70) for out-of-range zeroing
		return [][2]uint64{
			{0x7070707070707070, 0x7070707070707070},
		}
	case 130: // i16x8.q15mulr_sat_s: INT16_MIN detect + INT16_MAX saturate
		return [][2]uint64{
			{0x8000800080008000, 0x8000800080008000},
			{0x7fff7fff7fff7fff, 0x7fff7fff7fff7fff},
		}
	case 251: // f32x4.convert_i32x4_u: low-16 mask + 65536.0f scale
		return [][2]uint64{
			{0x0000ffff0000ffff, 0x0000ffff0000ffff},
			{0x4780000047800000, 0x4780000047800000},
		}
	case 252: // i32x4.trunc_sat_f64x2_s_zero: INT32_MAX as f64 per lane
		return [][2]uint64{
			{0x41dfffffffc00000, 0x41dfffffffc00000},
		}
	case 253: // i32x4.trunc_sat_f64x2_u_zero: UINT32_MAX as f64 + 2^52 magic
		return [][2]uint64{
			{0x41efffffffe00000, 0x41efffffffe00000},
			{0x4330000000000000, 0x4330000000000000},
		}
	case 255: // f64x2.convert_low_i32x4_u: 2^52 magic bias
		return [][2]uint64{
			{0x4330000000000000, 0x4330000000000000},
		}
	}
	return nil
}

// v128ConstReg returns a fresh OWNED XMM register holding the 128-bit constant
// (lo,hi). A repeated const cached at entry (preloadV128Consts) is copied from its
// reserved register with one VMOVDQU instead of rebuilding the immediate.
func (f *fn) v128ConstReg(lo, hi uint64) Reg {
	x := f.allocFReg(0)
	if lo == 0 && hi == 0 {
		opVPxor.emit(f, x, x, x)
		return x
	}
	if c, ok := f.v128ConstCached(lo, hi); ok {
		f.mov128(x, c)
		return x
	}
	if !f.opt(optV128ConstCache) {
		f.buildV128Const(x, lo, hi) // A/B fallback: rebuild the immediate in-register
		return x
	}
	// Load from the function's trailing rip-relative constant pool with a single
	// MOVDQU, instead of rebuilding the 128-bit immediate (3-4 ops). This is what
	// makes real SIMD kernels — which use many constant tables/masks that overflow
	// the reserved-register cache — competitive: one load per use, no register
	// reserved.
	site := f.a.MovdquRipPlaceholder(x)
	f.recordV128Const(lo, hi, site)
	return x
}

// poolConst is one fixed-width constant in the function's trailing pool. Sites
// form an intrusive list in transient.poolSites, avoiding a byte allocation and
// a site-slice allocation for every distinct constant.
type poolConst struct {
	lo, hi uint64
	head   uint32 // poolSites index + 1; zero ends the list
	size   uint8
}

type literalKey struct {
	lo, hi uint64
	size   uint8
}

type moduleLiteral struct {
	key literalKey
	off int
}

type poolSite struct {
	off  uint32
	next uint32
}

// recordV128Const registers a MOVDQU rip-load site for the 128-bit constant.
func (f *fn) recordV128Const(lo, hi uint64, site int) {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], lo)
	binary.LittleEndian.PutUint64(b[8:16], hi)
	f.recordConst(b[:], site)
}

// recordConst registers a rip-load site for a constant, deduplicating by a fixed
// comparable key. Callers pass 4, 8, or 16 bytes; no input storage is retained.
func (f *fn) recordConst(data []byte, site int) {
	var raw [16]byte
	copy(raw[:], data)
	lo := binary.LittleEndian.Uint64(raw[:8])
	hi := binary.LittleEndian.Uint64(raw[8:])
	size := uint8(len(data))
	for i := range f.v128Pool {
		if c := &f.v128Pool[i]; c.lo == lo && c.hi == hi && c.size == size {
			f.poolSites = append(f.poolSites, poolSite{off: uint32(site), next: c.head})
			c.head = uint32(len(f.poolSites))
			return
		}
	}
	f.poolSites = append(f.poolSites, poolSite{off: uint32(site)})
	f.v128Pool = append(f.v128Pool, poolConst{lo: lo, hi: hi, head: uint32(len(f.poolSites)), size: size})
}

// emitV128ConstPool lays the collected constants after the function code (never
// executed — reached only via rip-relative loads) and patches every load's disp32
// to its constant. Call once at function finalization, after all code.
func (f *fn) emitV128ConstPool() {
	if len(f.v128Pool) == 0 {
		return
	}
	if diagnosticsEnabled && f.stats != nil {
		for _, c := range f.v128Pool {
			f.stats.literalKeys = append(f.stats.literalKeys, literalKey{lo: c.lo, hi: c.hi, size: c.size})
		}
	}
	if moduleLiteralIsland(f.policy) {
		f.literalWords = append(f.literalWords, uint64(len(f.v128Pool)))
		for _, c := range f.v128Pool {
			f.literalWords = append(f.literalWords, c.lo, c.hi, uint64(c.size))
		}
		for keyIndex, c := range f.v128Pool {
			for head := c.head; head != 0; {
				s := f.poolSites[head-1]
				f.literalWords = append(f.literalWords, uint64(s.off)<<32|uint64(uint32(keyIndex)))
				head = s.next
			}
		}
		f.v128Pool = f.v128Pool[:0]
		f.poolSites = f.poolSites[:0]
		return
	}
	poolStart := f.a.Len()
	var raw [16]byte
	for _, c := range f.v128Pool {
		off := f.a.Len()
		binary.LittleEndian.PutUint64(raw[:8], c.lo)
		binary.LittleEndian.PutUint64(raw[8:], c.hi)
		f.a.EmitBytes(raw[:c.size])
		for head := c.head; head != 0; {
			s := f.poolSites[head-1]
			f.a.PatchRel32(int(s.off), off)
			head = s.next
		}
	}
	f.v128Pool = f.v128Pool[:0]
	f.poolSites = f.poolSites[:0]
	if diagnosticsEnabled && f.stats != nil {
		f.stats.NativeSize.LiteralPoolBytes += f.a.Len() - poolStart
	}
}

func appendLiteralKey(dst []byte, key literalKey) []byte {
	var raw [16]byte
	binary.LittleEndian.PutUint64(raw[:8], key.lo)
	binary.LittleEndian.PutUint64(raw[8:], key.hi)
	return append(dst, raw[:key.size]...)
}

// buildModuleLiteralIsland lays out each key once, in deterministic
// function-and-first-pool order. It runs only during compaction; nil relocation
// input preserves the ordinary path without an allocation.
func literalPlanKey(words []uint64, index int) literalKey {
	base := 1 + 3*index
	return literalKey{lo: words[base], hi: words[base+1], size: uint8(words[base+2])}
}

func buildModuleLiteralIsland(words []uint64, offsets []uint32) ([]byte, []moduleLiteral) {
	if len(offsets) == 0 {
		return nil, nil
	}
	var code []byte
	var literals []moduleLiteral
	for function := 0; function+1 < len(offsets); function++ {
		plan := words[offsets[function]:offsets[function+1]]
		if len(plan) == 0 {
			continue
		}
		for keyIndex := 0; keyIndex < int(plan[0]); keyIndex++ {
			key := literalPlanKey(plan, keyIndex)
			found := false
			for _, literal := range literals {
				if literal.key == key {
					found = true
					break
				}
			}
			if found {
				continue
			}
			literals = append(literals, moduleLiteral{key: key, off: len(code)})
			code = appendLiteralKey(code, key)
		}
	}
	return code, literals
}

func patchModuleLiteralRelocs(code []byte, entry []int, words []uint64, offsets []uint32, islandBase int, literals []moduleLiteral) error {
	if len(offsets) == 0 {
		return nil
	}
	if islandBase < 0 || len(literals) == 0 {
		for function := 0; function+1 < len(offsets); function++ {
			if offsets[function] != offsets[function+1] {
				return fmt.Errorf("amd64: literal relocations without module island")
			}
		}
		return nil
	}
	for function := 0; function+1 < len(offsets); function++ {
		plan := words[offsets[function]:offsets[function+1]]
		if len(plan) == 0 {
			continue
		}
		keyCount := int(plan[0])
		for _, encoded := range plan[1+3*keyCount:] {
			site := uint32(encoded >> 32)
			keyIndex := int(uint32(encoded))
			at := entry[function] + int(site)
			if at < 0 || at+4 > len(code) {
				return fmt.Errorf("amd64: literal relocation out of range: function %d site %d", function, site)
			}
			key := literalPlanKey(plan, keyIndex)
			target := -1
			for _, literal := range literals {
				if literal.key == key {
					target = islandBase + literal.off
					break
				}
			}
			disp := int64(target) - int64(at+4)
			if target < 0 || disp < math.MinInt32 || disp > math.MaxInt32 {
				return fmt.Errorf("amd64: literal relocation out of rel32 range: function %d site %d", function, site)
			}
			binary.LittleEndian.PutUint32(code[at:], uint32(int32(disp)))
		}
	}
	return nil
}

func (f *fn) buildV128Const(x Reg, lo, hi uint64) {
	t := f.allocReg(0)
	f.a.MovImm64(t, lo)
	f.a.MovGprToXmm(x, t, true) // MOVQ zeroes the high 64 bits.
	if hi != 0 {
		f.a.MovImm64(t, hi)
		f.emitPinsrLane(x, t, 1, 8)
	}
	f.release(t)
}

// v128ConstMask blocks the reserved const registers from the XMM allocator, like
// fconstMask for scalar-float constants.
func (f *fn) v128ConstMask() regMask {
	var m regMask
	for _, c := range f.vconsts {
		m = m.add(c.reg)
	}
	return m
}

// v128ConstCached returns the reserved register holding (lo,hi), if any.
func (f *fn) v128ConstCached(lo, hi uint64) (Reg, bool) {
	for _, c := range f.vconsts {
		if c.lo == lo && c.hi == hi {
			return c.reg, true
		}
	}
	return regNone, false
}

// pinnedV128LocalCount counts the v128 locals held in a dedicated XMM register for
// the whole function — the baseline XMM pressure that gates const reservation.
func (f *fn) pinnedV128LocalCount() int {
	n := 0
	for i := range f.locals {
		if i >= len(f.localType) {
			break
		}
		if f.locals[i].reg != regNone && f.localType[i] == mtV128 {
			n++
		}
	}
	return n
}

// preloadV128Consts scans the body for v128.const immediates used more than once
// and reserves an XMM register for each (up to maxV128Consts), materialized once at
// entry. Skipped for call-making functions (a call clobbers XMM). When 2+ v128
// locals are already pinned, wasm v128.const reservation is skipped (funneling a
// loop-carried const through one register serializes the loop, per bitselect), but
// emulation constants (read-only masks/tables, never loop-carried) are still
// reserved. Mirrors preloadFloatConsts / arm64 preloadV128Consts.
func (f *fn) preloadV128Consts(code []byte) {
	if f.makesCalls || f.syncHostCalls || !f.opt(optV128ConstCache) {
		return
	}
	f.stats.peep("v128-preload-scan")
	highPressure := f.pinnedV128LocalCount() >= 2
	var cand [8]struct {
		lo, hi uint64
		n      int
		emul   bool
	}
	nCand := 0
	addCand := func(lo, hi uint64, emul bool) {
		for i := 0; i < nCand; i++ {
			if cand[i].lo == lo && cand[i].hi == hi {
				cand[i].n++
				cand[i].emul = cand[i].emul || emul
				return
			}
		}
		if nCand < len(cand) {
			cand[nCand].lo, cand[nCand].hi = lo, hi
			cand[nCand].n, cand[nCand].emul = 1, emul
			nCand++
		}
	}
	r := wasm.NewReader(code)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		if op != 0xFD { // not the SIMD prefix
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			continue
		}
		afterPrefix := r.Offset()
		sub, err := r.U32()
		if err != nil {
			return
		}
		if sub == 12 { // v128.const: 16 immediate bytes follow
			lo, err := r.LEU64()
			if err != nil {
				return
			}
			hi, err := r.LEU64()
			if err != nil {
				return
			}
			addCand(lo, hi, false)
			continue
		}
		for _, c := range emulationConsts(sub) {
			addCand(c[0], c[1], true)
		}
		if err := r.JumpTo(afterPrefix); err != nil {
			return
		}
		if err := f.classifier.SkipImmediate(r, op); err != nil {
			return
		}
	}
	// Reserve emulation constants first (always beneficial, non-serializing), then
	// wasm v128.const immediates unless v128-local pressure is high. Unlike arm64
	// (which requires a static reuse count >= 2), reserve for any distinct non-zero
	// const: a const used once statically but inside a loop — the isa_simd reductions
	// — is rebuilt every iteration otherwise, and the 128-bit build on amd64 is 3
	// instructions. Bounded to maxV128Consts regs, so a rare straight-line single-use
	// const costs at most one extra copy.
	reserve := func(wantEmul bool) {
		for i := 0; i < nCand && len(f.vconsts) < maxV128Consts; i++ {
			if cand[i].emul != wantEmul {
				continue
			}
			if cand[i].lo == 0 && cand[i].hi == 0 {
				continue // the zero const is already a single VPXOR
			}
			if f.freeFRegCount() <= 6 {
				return
			}
			x := f.freeFReg(0)
			if x == regNone {
				return
			}
			f.buildV128Const(x, cand[i].lo, cand[i].hi)
			f.vconsts = append(f.vconsts, v128ConstReg{lo: cand[i].lo, hi: cand[i].hi, reg: x})
			if regallocCheckEnabled {
				f.checkImmutable(x, true, 16)
			}
		}
	}
	reserve(true)
	if !highPressure {
		reserve(false)
	}
}

func (f *fn) v128Const(lo, hi uint64) {
	e := f.pushVReg(f.v128ConstReg(lo, hi))
	if f.opt(optValueFacts) && (lo|hi)&0xf0f0f0f0f0f0f0f0 == 0 {
		e.st.setValueFacts(factBytesBelow16)
	}
}

func (f *fn) v128UnaryNot() {
	a := f.popValue()
	x, src := f.v128OutputOperand(a)
	m := f.allocFReg(maskOf(x, src))
	opVPcmpeqb.emit(f, m, m, m)
	opVPxor.emit(f, x, src, m)
	f.releaseF(m)
	f.pushVReg(x)
}

func (f *fn) v128IntegerNeg(op simdBinaryOp) {
	a := f.popValue()
	x, src := f.v128OutputOperand(a)
	z := f.allocFReg(maskOf(x, src))
	opVPxor.emit(f, z, z, z)
	op.emit(f, x, z, src)
	f.releaseF(z)
	f.pushVReg(x)
}

func (f *fn) v128Unary(op simdUnaryOp) {
	a := f.popValue()
	x, src := f.v128OutputOperand(a)
	op.emit(f, x, src)
	f.pushVReg(x)
}

func (f *fn) v128FloatRound(f64 bool, mode byte) {
	a := f.popValue()
	x, src := f.v128OutputOperand(a)
	f.emitVFRoundPacked(x, src, f64, mode)
	f.pushVReg(x)
}

func (f *fn) i8x16Popcnt() {
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)

	high := f.allocFReg(0)
	f.fpinned = f.fpinned.add(high)
	opVPsrlwImm.emit(f, high, x, 4)

	mask := f.v128ConstReg(0x0f0f0f0f0f0f0f0f, 0x0f0f0f0f0f0f0f0f)
	f.fpinned = f.fpinned.add(mask)
	lut := f.v128ConstReg(0x0302020102010100, 0x0403030203020201)

	opVPand.emit(f, x, x, mask)
	opVPand.emit(f, high, high, mask)
	f.fpinned = f.fpinned.remove(mask)
	f.releaseF(mask)

	opVPshufb.emit(f, x, lut, x)
	opVPshufb.emit(f, high, lut, high)
	f.releaseF(lut)
	opVPaddb.emit(f, x, x, high)

	f.fpinned = f.fpinned.remove(x).remove(high)
	f.releaseF(high)
	f.pushVReg(x)
}

func v128MaskBits(b [16]byte) (uint64, uint64) {
	return binary.LittleEndian.Uint64(b[0:8]), binary.LittleEndian.Uint64(b[8:16])
}

func (f *fn) v128ShuffleMask(dst, src Reg, lo, hi uint64) {
	if c, ok := f.v128ConstCached(lo, hi); ok {
		opVPshufb.emit(f, dst, src, c)
		return
	}
	if !f.cpuHas(shared.AMD64AVX | shared.AMD64SSSE3) {
		old := f.fpinned
		f.fpinned = old.union(maskOf(dst, src))
		m := f.v128ConstReg(lo, hi)
		opVPshufb.emit(f, dst, src, m)
		f.releaseF(m)
		f.fpinned = old
		return
	}
	site := f.a.VPshufbRipPlaceholder(dst, src)
	f.recordV128Const(lo, hi, site)
}

func v128LocalAlias(e *elem) (int, bool) {
	if e == nil || !e.isValue() || e.st.typ != mtV128 {
		return 0, false
	}
	switch e.st.kind {
	case stLocalRef, stLocalReg:
		return e.st.index(), true
	case stReg:
		if e.st.cval > 0 {
			return int(e.st.cval) - 1, true
		}
	}
	return 0, false
}

// forwardV128Local copies a still-live local.tee value from the operand stack.
// AssemblyScript's SIMD lowering names expression intermediates with local.tee
// and then immediately reads them back while the tee result remains live. The
// frame slot is still kept coherent by setLocal, but this read can use the
// register value directly and avoid an L1 load.
func (f *fn) forwardV128Local(x int, immediateSIMD bool) bool {
	for _, e := range f.fregUser {
		// Only linked register owners can supply a still-live stack alias.
		if e == nil || e.prev == 0 || e.next == 0 {
			continue
		}
		if !e.isValue() || e.st.kind != stReg || e.st.typ != mtV128 || e.st.cval != int64(x+1) {
			continue
		}
		facts := e.st.valueFacts()
		if immediateSIMD && e == f.s.back() && f.freeFReg(0) != regNone {
			// Only borrow as stLocalReg when at least one XMM register is free so
			// the next SIMD consumer cannot evict e before reading the alias.
			f.pushValue(storage{kind: stLocalReg, typ: mtV128, reg: e.st.reg, aux: uint32(x), meta: uint8(facts)})
			f.stats.peep("simd-local-forward")
			return true
		}
		dst := f.allocFReg(maskOf(e.st.reg))
		f.mov128(dst, e.st.reg)
		f.pushVReg(dst).st.setValueFacts(facts)
		f.stats.peep("simd-local-forward")
		return true
	}
	return false
}

// clearV128LocalAliases invalidates stack annotations for the previous version
// of x before local.set/tee installs a new version. The stack values themselves
// remain valid expression operands; they simply no longer represent x.
// Keep the filter on the platform qualified with native correctness and paired
// compilation measurements. Zero retains the original scan as an oracle.
var vectorAliasTypeFilterEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_VECTOR_ALIAS_TYPE_FILTER") != "0"

func (f *fn) clearV128LocalAliases(x int) {
	// Local types are fixed, including the rebased locals of an inline body.
	// Only vector assignments can invalidate a vector-local alias.
	if vectorAliasTypeFilterEnabled && f.localType[x] != mtV128 {
		return
	}
	for e := f.s.back(); e != nil && e != f.s.head; e = f.s.prev(e) {
		if e.isValue() && e.st.kind == stReg && e.st.typ == mtV128 && e.st.cval == int64(x+1) {
			e.st.cval = 0
		}
	}
}

func (f *fn) i8x16Swizzle() {
	idxElem := f.popValue()
	bounded := f.opt(optValueFacts) && idxElem.st.valueFacts().has(factBytesBelow16)
	srcElem := f.popValue()
	idx := f.materializeV128(idxElem)
	f.fpinned = f.fpinned.add(idx)
	src := f.materializeV128(srcElem)
	f.fpinned = f.fpinned.add(src)

	// PSHUFB zeros a lane only when its control byte has bit 7 set, and selects
	// with bits [3:0]. Wasm core swizzle zeros every unsigned byte index >= 16.
	// Saturating-add 0x70 to the index: 0..15 map to 0x70..0x7f (bit 7 clear,
	// low nibble preserved -> src[idx]); any index >= 16 reaches >= 0x80 (bit 7
	// set -> zero). One instruction replaces the xor/cmpgtb/and/or mask build.
	if bounded {
		f.stats.peep("simd-swizzle-in-range")
	} else {
		bias := f.v128ConstReg(0x7070707070707070, 0x7070707070707070)
		opVPaddusb.emit(f, idx, idx, bias)
		f.releaseF(bias)
	}

	opVPshufb.emit(f, src, src, idx)
	f.fpinned = f.fpinned.remove(idx).remove(src)
	f.releaseF(idx)
	f.pushVReg(src)
}

func (f *fn) i8x16Shuffle(r *wasm.Reader, lanes [16]byte) {
	bElem := f.popValue()
	aElem := f.popValue()
	if f.tryV128AlignShuffle(aElem, bElem, lanes) {
		return
	}
	var native simdBinaryOp
	switch lanes {
	case [16]byte{0, 1, 2, 3, 16, 17, 18, 19, 4, 5, 6, 7, 20, 21, 22, 23}:
		native = opVPunpckldq
	case [16]byte{8, 9, 10, 11, 24, 25, 26, 27, 12, 13, 14, 15, 28, 29, 30, 31}:
		native = opVPunpckhdq
	case [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23}:
		native = simdBinaryOp(0xc6) | simdHasImm | 0x44<<16
	case [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 24, 25, 26, 27, 28, 29, 30, 31}:
		native = simdBinaryOp(0xc6) | simdHasImm | 0xee<<16
	}
	if native != 0 {
		xa, aOwned := f.operandRegV128(aElem)
		f.fpinned = f.fpinned.add(xa)
		xb, bOwned := f.operandRegV128(bElem)
		f.fpinned = f.fpinned.add(xb)
		dst := f.allocFReg(maskOf(xa, xb))
		native.emit(f, dst, xa, xb)
		f.fpinned = f.fpinned.remove(xa).remove(xb)
		if aOwned && xa != dst {
			f.releaseF(xa)
		}
		if bOwned && xb != dst {
			f.releaseF(xb)
		}
		f.stats.peep("simd-shuffle-native")
		f.pushVReg(dst)
		return
	}
	aLocal, aAlias := v128LocalAlias(aElem)
	bLocal, bAlias := v128LocalAlias(bElem)
	sameLocal := aAlias && bAlias && aLocal == bLocal
	if sameLocal {
		var mask [16]byte
		for i, lane := range lanes {
			mask[i] = lane & 15
		}
		src, owned := f.operandRegV128(aElem)
		f.fpinned = f.fpinned.add(src)
		dst := f.allocFReg(maskOf(src))
		f.fpinned = f.fpinned.add(dst)
		lo, hi := v128MaskBits(mask)
		f.v128ShuffleMask(dst, src, lo, hi)
		f.fpinned = f.fpinned.remove(dst).remove(src)
		if owned && src != dst {
			f.releaseF(src)
		}
		f.stats.peep("simd-shuffle-same")
		f.pushVReg(dst)
		return
	}

	var aMask, bMask [16]byte
	for i := range aMask {
		aMask[i], bMask[i] = 0x80, 0x80
	}
	for i, lane := range lanes {
		if lane < 16 {
			aMask[i] = lane
		} else {
			bMask[i] = lane - 16
		}
	}

	if simdOutputBorrowEnabled {
		f.v128BorrowedShuffle(aElem, bElem, aMask, bMask)
		return
	}
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)

	lo, hi := v128MaskBits(aMask)
	f.v128ShuffleMask(xa, xa, lo, hi)
	lo, hi = v128MaskBits(bMask)
	f.v128ShuffleMask(xb, xb, lo, hi)
	f.fpinned = f.fpinned.remove(xa).remove(xb)
	opVPor.emit(f, xa, xa, xb)
	f.releaseF(xb)
	f.pushVReg(xa)
}

// operandRegV128 returns the register holding e for read-only use by a 3-operand
// VEX op. A pinned v128 local is used in place (no copy, not owned); anything else
// is materialized into an owned scratch.
func (f *fn) operandRegV128(e *elem) (Reg, bool) {
	if e.isValue() && e.st.kind == stLocalReg && f.locals[e.st.index()].state != lsMem {
		return e.st.reg, false
	}
	return f.materializeV128(e), true
}

// v128Bin lowers a two-operand v128 op. It copies the left operand when needed
// and reads the right in place when it is a pinned local.
func (f *fn) v128Bin(r *wasm.Reader, op simdBinaryOp) {
	b := f.popValue()
	a := f.popValue()
	var facts valueFacts
	if f.opt(optValueFacts) {
		facts = vectorBinaryFacts(op, a.st.valueFacts(), b.st.valueFacts())
	}
	xa, aOwned := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb, bOwned := f.operandRegV128(b)
	f.fpinned = f.fpinned.add(xb)
	dst := xa
	if !aOwned {
		if bOwned {
			dst = xb
		} else {
			dst = f.allocFReg(maskOf(xa, xb))
		}
	}
	op.emit(f, dst, xa, xb)
	f.fpinned = f.fpinned.remove(xa).remove(xb)
	if aOwned && xa != dst {
		f.releaseF(xa)
	}
	if bOwned && xb != dst {
		f.releaseF(xb)
	}
	f.pushVReg(dst).st.setValueFacts(facts)
}

func (f *fn) v128StackMem(e *elem) (int32, bool) {
	if e == nil || !e.isValue() || e.st.typ != mtV128 {
		return 0, false
	}
	switch e.st.kind {
	case stLocalRef:
		return f.localAddr(e.st.index()), true
	case stSlot:
		return f.spillOff(e.st.slotIndex()), true
	default:
		return 0, false
	}
}

// v128BinMem folds an unpinned local/spill operand into the r/m source of a
// commutative packed op. This is especially important once the 11 v128 pin slots
// are full: the remaining hot locals no longer need a load into a scratch XMM.
// Callers use 0F-map integer operations, so the descriptor's opcode also selects
// the corresponding AVX memory form.
func (f *fn) v128BinMem(r *wasm.Reader, op simdBinaryOp) {
	if !f.cpuHas(shared.AMD64AVX) {
		f.v128Bin(r, op)
		return
	}
	right := f.s.back()
	left := f.s.prev(f.s.baseOfValentBlock(right))
	memElem, regElem := right, left
	disp, ok := f.v128StackMem(memElem)
	if !ok {
		memElem, regElem = left, right // all callers are commutative
		if disp, ok = f.v128StackMem(memElem); !ok {
			f.v128Bin(r, op)
			return
		}
	}
	var facts valueFacts
	if f.opt(optValueFacts) {
		facts = vectorBinaryFacts(op, left.st.valueFacts(), right.st.valueFacts())
	}
	dst := regNone
	if regDisp, secondMem := f.v128StackMem(regElem); secondMem {
		dst = f.allocFReg(0)
		f.mov128LoadDisp(dst, RSP, regDisp)
		f.a.VSseMemDisp(1, byte(op), dst, dst, RSP, disp)
		f.erase(right)
		f.erase(left)
		f.stats.peep("simd-mem-fold")
		f.pushVReg(dst).st.setValueFacts(facts)
		return
	}
	src, owned := f.operandRegV128(regElem)
	f.fpinned = f.fpinned.add(src)
	dst = f.allocFReg(maskOf(src))
	f.a.VSseMemDisp(1, byte(op), dst, src, RSP, disp)
	f.fpinned = f.fpinned.remove(src)
	f.erase(right)
	f.erase(left)
	if owned && src != dst {
		f.releaseF(src)
	}
	f.stats.peep("simd-mem-fold")
	f.pushVReg(dst).st.setValueFacts(facts)
}

// v128FloatMinMax lowers f32x4/f64x2 min/max with the branchless vectorized
// sequence that reproduces Wasm's NaN and signed-zero semantics: two commuted
// MINPS/MAXPS results are combined (OR for min so −0 wins, AND for max so +0
// wins), NaN lanes are forced on via an unordered compare, then canonicalized by
// clearing the low mantissa bits. This replaces a per-lane scalar extract/insert
// loop (~30 instructions) with ~7 vector instructions.
func (f *fn) v128FloatMinMax(f64, isMax bool) {
	bElem := f.popValue()
	aElem := f.popValue()
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)

	pp := byte(0) // ps
	if f64 {
		pp = 1 // pd
	}
	packed := simdFloatBinary(0x5d, f64, false)
	if isMax {
		packed = simdFloatBinary(0x5f, f64, false)
	}

	t := f.allocFReg(maskOf(xa, xb))
	f.fpinned = f.fpinned.add(t)
	c := f.allocFReg(maskOf(xa, xb, t))

	packed.emit(f, t, xa, xb)  // t  = op.emit(f, a, b)
	packed.emit(f, xa, xb, xa) // xa = op.emit(f, b, a); commuted copy differs only for ±0/NaN

	f.emitVFCmpPacked(c, t, xa, f64, 0x03) // c = unordered mask (all-ones in NaN lanes)
	if isMax {
		f.emitVSseRRR(pp, 0x54, t, t, xa) // andps: +0 beats −0 for max
	} else {
		f.emitVSseRRR(pp, 0x56, t, t, xa) // orps: −0 beats +0 for min
	}
	f.emitVSseRRR(pp, 0x56, t, t, c) // orps: force NaN lanes to all-ones
	if f64 {
		opVPsrlqImm.emit(f, c, c, 13) // low 51 bits: mantissa minus its MSB
	} else {
		opVPsrldImm.emit(f, c, c, 10) // low 22 bits: mantissa minus its MSB
	}
	f.emitVSseRRR(pp, 0x55, t, c, t) // andnps: clear those bits → canonical NaN, others unchanged

	f.releaseF(c)
	f.fpinned = f.fpinned.remove(xa).remove(xb).remove(t)
	f.releaseF(xa)
	f.releaseF(xb)
	f.pushVReg(t)
}

func (f *fn) v128Bitselect() {
	maskElem := f.popValue()
	bElem := f.popValue()
	aElem := f.popValue()
	if buildfeatures.SIMD != 0 && f.opt(optAVX512Ternary) && f.cpuHas(shared.AMD64AVX512) {
		oldPinned := f.fpinned
		mask := f.materializeV128(maskElem)
		f.fpinned = f.fpinned.add(mask)
		xb := f.materializeV128(bElem)
		f.fpinned = f.fpinned.add(xb)
		xa := f.materializeV128(aElem)
		// VPTERNLOGD indexes its immediate as dst:src1:src2. With
		// dst=a, src1=b, src2=mask, 0xe4 implements
		// (a & mask) | (b & ~mask).
		f.a.XPternlogd(xa, xb, mask, 0xe4)
		f.fpinned = oldPinned
		f.releaseF(mask)
		f.releaseF(xb)
		f.pushVReg(xa)
		f.stats.peep("simd-bitselect-ternary")
		return
	}
	mask := f.materializeV128(maskElem)
	f.fpinned = f.fpinned.add(mask)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)
	xa := f.materializeV128(aElem)
	opVPand.emit(f, xa, xa, mask)
	opVPandn.emit(f, xb, mask, xb)
	opVPor.emit(f, xa, xa, xb)
	f.fpinned = f.fpinned.remove(mask).remove(xb)
	f.releaseF(mask)
	f.releaseF(xb)
	f.pushVReg(xa)
}

func (f *fn) v128RelaxedMadd(f64, neg bool) {
	cElem := f.popValue()
	bElem := f.popValue()
	aElem := f.popValue()
	xa := f.materializeV128(aElem)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(bElem)
	f.fpinned = f.fpinned.add(xb)
	xc := f.materializeV128(cElem)

	if f.cpuHas(shared.AMD64AVX | shared.AMD64FMA) {
		if neg {
			f.a.VFNMAdd231Packed(xc, xa, xb, f64)
		} else {
			f.a.VFMAdd231Packed(xc, xa, xb, f64)
		}
		f.fpinned = f.fpinned.remove(xb)
		f.releaseF(xb)
		f.fpinned = f.fpinned.remove(xa)
		f.releaseF(xa)
		f.pushVReg(xc)
		return
	}

	f.emitVFPackedMul(xa, xa, xb, f64)
	f.fpinned = f.fpinned.remove(xb)
	f.releaseF(xb)
	if neg {
		f.emitVFPackedSub(xc, xc, xa, f64) // relaxed_nmadd: c - (a * b), without FMA.
		f.fpinned = f.fpinned.remove(xa)
		f.releaseF(xa)
		f.pushVReg(xc)
		return
	}
	f.emitVFPackedAdd(xa, xa, xc, f64)
	f.releaseF(xc)
	f.fpinned = f.fpinned.remove(xa)
	f.pushVReg(xa)
}

// v128I32x4TruncSat lowers every saturating float->i32 conversion with a
// branchless packed sequence, including the f64x2 *_zero forms.
func (f *fn) v128I32x4TruncSat(f64src, signed bool) {
	switch {
	case !f64src:
		f.v128TruncSatF32x4(signed)
	case signed:
		f.v128TruncSatF64x2SignedZero()
	default:
		f.v128TruncSatF64x2UnsignedZero()
	}
}

// v128TruncSatF64x2UnsignedZero lowers i32x4.trunc_sat_f64x2_u_zero: clamp to
// [0, UINT32_MAX], round toward zero, then extract the low 32 bits via the 2^52
// magic bias and a SHUFPS that packs lanes 0,2 and zeroes the upper half.
// The lowering is branchless.
func (f *fn) v128TruncSatF64x2UnsignedZero() {
	xx := f.materializeV128(f.popValue())
	f.fpinned = f.fpinned.add(xx)
	zero := f.allocFReg(maskOf(xx))
	f.fpinned = f.fpinned.add(zero)
	opVPxor.emit(f, zero, zero, zero)
	f.emitVSseRRR(1, 0x5f, xx, xx, zero) // MAXPD: clamp negatives/NaN to 0
	maxc := f.v128ConstReg(0x41efffffffe00000, 0x41efffffffe00000)
	f.emitVSseRRR(1, 0x5d, xx, xx, maxc) // MINPD: clamp to UINT32_MAX
	f.releaseF(maxc)
	f.emitVFRoundPacked(xx, xx, true, roundTrunc) // truncate toward zero
	magic := f.v128ConstReg(0x4330000000000000, 0x4330000000000000)
	f.emitVSseRRR(1, 0x58, xx, xx, magic) // ADDPD: 2^52 + uint32(vi) in low 32 bits
	f.releaseF(magic)
	f.emitVShufps(xx, xx, zero, 0b00_00_10_00) // pack lanes 0,2 -> dwords 0,1; upper = 0
	f.fpinned = f.fpinned.remove(zero)
	f.releaseF(zero)
	f.fpinned = f.fpinned.remove(xx)
	f.pushVReg(xx)
}

// v128TruncSatF64x2SignedZero lowers i32x4.trunc_sat_f64x2_s_zero: clamp NaN to 0
// and positive overflow to INT_MAX via MINPD against 2147483647.0, then narrow
// with CVTTPD2DQ (which handles negative overflow and zeroes the upper 2 lanes).
// The lowering is branchless.
func (f *fn) v128TruncSatF64x2SignedZero() {
	xx := f.materializeV128(f.popValue())
	f.fpinned = f.fpinned.add(xx)
	tmp := f.allocFReg(maskOf(xx))
	f.fpinned = f.fpinned.add(tmp)
	f.mov128(tmp, xx)
	f.emitVFCmpPacked(tmp, tmp, tmp, true, vfcmpEqOQ) // non-NaN mask
	maxc := f.v128ConstReg(0x41dfffffffc00000, 0x41dfffffffc00000)
	f.emitVSseRRR(0, 0x54, tmp, tmp, maxc) // ANDPS: 2147483647.0 where non-NaN, else 0
	f.releaseF(maxc)
	f.emitVSseRRR(1, 0x5d, xx, xx, tmp) // MINPD: clamp +overflow; NaN lane -> 0
	opVcvttpd2dq.emit(f, xx, xx)        // narrow to i32 low lanes, upper zeroed
	f.fpinned = f.fpinned.remove(tmp)
	f.releaseF(tmp)
	f.fpinned = f.fpinned.remove(xx)
	f.pushVReg(xx)
}

// v128TruncSatF32x4 lowers i32x4.trunc_sat_f32x4_{s,u} with no branches and no
// per-lane extract/insert. CVTTPS2DQ yields 0x80000000 for NaN and out-of-range
// lanes; the surrounding mask arithmetic patches NaN->0 and positive-overflow->
// INT_MAX (signed) / clamps to [0, UINT32_MAX] (unsigned), translated to
// 3-operand VEX.
func (f *fn) v128TruncSatF32x4(signed bool) {
	xx := f.materializeV128(f.popValue()) // owned; becomes the result
	f.fpinned = f.fpinned.add(xx)
	tmp := f.allocFReg(maskOf(xx))
	f.fpinned = f.fpinned.add(tmp)
	if signed {
		f.mov128(tmp, xx)
		f.emitVFCmpPacked(tmp, tmp, tmp, false, vfcmpEqOQ) // tmp = non-NaN mask
		f.emitVSseRRR(0, 0x54, xx, xx, tmp)                // ANDPS: NaN lanes -> +0.0
		f.emitVSseRRR(0, 0x57, tmp, tmp, xx)               // XORPS: tmp sign bit set iff lane negative
		opVcvttps2dq.emit(f, xx, xx)                       // trunc; 0x80000000 on NaN/overflow
		f.emitVSseRRR(0, 0x54, tmp, tmp, xx)               // ANDPS
		opVPsradImm.emit(f, tmp, tmp, 31)                  // all-ones where positive overflow
		opVPxor.emit(f, xx, xx, tmp)                       // 0x80000000 -> 0x7FFFFFFF for +overflow
	} else {
		zero := f.allocFReg(maskOf(xx, tmp))
		f.fpinned = f.fpinned.add(zero)
		tmp2 := f.allocFReg(maskOf(xx, tmp, zero))
		opVPxor.emit(f, zero, zero, zero)
		f.emitVSseRRR(0, 0x5F, xx, xx, zero) // MAXPS: clamp negatives and NaN to 0
		opVPcmpeqd.emit(f, tmp, tmp, tmp)
		opVPsrldImm.emit(f, tmp, tmp, 1)        // 0x7FFFFFFF
		opVcvtdq2ps.emit(f, tmp, tmp)           // 2147483647.0f
		f.mov128(tmp2, xx)                      // tmp2 = clamped value
		opVcvttps2dq.emit(f, xx, xx)            // low half: trunc of the clamped signed range
		f.emitVSseRRR(0, 0x5C, tmp2, tmp2, tmp) // SUBPS: tmp2 -= 2^31f
		f.emitVFCmpPacked(tmp, tmp, tmp2, false, vfcmpLeOQ)
		opVcvttps2dq.emit(f, tmp2, tmp2)
		opVPxor.emit(f, tmp2, tmp2, tmp)
		opVPxor.emit(f, tmp, tmp, tmp)
		opVPmaxsd.emit(f, tmp2, tmp2, tmp)
		opVPaddd.emit(f, xx, xx, tmp2) // recombine the two halves
		f.fpinned = f.fpinned.remove(zero)
		f.releaseF(zero)
		f.releaseF(tmp2)
	}
	f.fpinned = f.fpinned.remove(tmp)
	f.releaseF(tmp)
	f.fpinned = f.fpinned.remove(xx)
	f.pushVReg(xx)
}

// v128DemoteF64x2Zero lowers f32x4.demote_f64x2_zero to one VCVTPD2PS: it writes
// the two converted floats to the low 64 bits and zeroes the upper two lanes,
// exactly the Wasm semantics. Same x86 conversion (rounding, NaN quieting) as the
// prior per-lane CVTSD2SS loop.
func (f *fn) v128DemoteF64x2Zero() {
	src, owned := f.operandRegV128(f.popValue())
	out := f.allocFReg(maskOf(src))
	opVcvtpd2ps.emit(f, out, src)
	if owned {
		f.releaseF(src)
	}
	f.pushVReg(out)
}

// v128PromoteLowF32x4 lowers f64x2.promote_low_f32x4 to one VCVTPS2PD (low two
// f32 lanes -> two f64).
func (f *fn) v128PromoteLowF32x4() {
	src, owned := f.operandRegV128(f.popValue())
	out := f.allocFReg(maskOf(src))
	opVcvtps2pd.emit(f, out, src)
	if owned {
		f.releaseF(src)
	}
	f.pushVReg(out)
}

// v128I32x4ConvertToFloat lowers int->float conversions. Signed forms use one
// packed instruction (VCVTDQ2PS for f32x4, VCVTDQ2PD for the low two lanes to
// f64x2). The unsigned forms have no single pre-AVX512 packed op, so they use
// exact vector tricks: split-16 (hi*65536 + lo, rounded once) for u32->f32 and
// the 2^52 magic bias for u32->f64.
func (f *fn) v128I32x4ConvertToFloat(f64dst, signed bool) {
	if signed {
		src, owned := f.operandRegV128(f.popValue())
		out := f.allocFReg(maskOf(src))
		if f64dst {
			opVcvtdq2pd.emit(f, out, src)
		} else {
			opVcvtdq2ps.emit(f, out, src)
		}
		if owned {
			f.releaseF(src)
		}
		f.pushVReg(out)
		return
	}
	srcElem := f.popValue()
	var src Reg
	owned := true
	if simdOutputBorrowEnabled {
		src, owned = f.operandRegV128(srcElem)
		if !owned {
			f.stats.peep("simd-convert-input-borrow")
		}
	} else {
		src = f.materializeV128(srcElem)
	}
	f.fpinned = f.fpinned.add(src)

	if f64dst {
		// u32 -> f64 (low 2 lanes) is exact: zero-extend each u32 into a qword,
		// OR in 2^52, then subtract 2^52. (2^52 | u) - 2^52 == u with one exact
		// f64 result since u < 2^32 < 2^53.
		zero := f.allocFReg(maskOf(src))
		f.fpinned = f.fpinned.add(zero)
		opVPxor.emit(f, zero, zero, zero)
		zx := f.allocFReg(maskOf(src, zero))
		f.fpinned = f.fpinned.add(zx)
		opVPunpckldq.emit(f, zx, src, zero) // [u0,0,u1,0] -> qwords {u0,u1}
		f.fpinned = f.fpinned.remove(zero)
		f.releaseF(zero)
		magic := f.v128ConstReg(0x4330000000000000, 0x4330000000000000)
		opVPor.emit(f, zx, zx, magic)
		f.emitVFPackedSub(zx, zx, magic, true)
		f.releaseF(magic)
		f.fpinned = f.fpinned.remove(zx)
		f.fpinned = f.fpinned.remove(src)
		if owned {
			f.releaseF(src)
		}
		f.pushVReg(zx)
		return
	}

	// u32 -> f32: split each lane into low/high 16-bit halves. Both are in
	// [0,65535], exactly representable in f32, so convert each with the signed
	// CVTDQ2PS and recombine as hi*65536 + lo (hi*65536 is an exact power-of-two
	// scale, so the final add rounds once).
	mask := f.v128ConstReg(0x0000ffff0000ffff, 0x0000ffff0000ffff)
	f.fpinned = f.fpinned.add(mask)
	lo := f.allocFReg(maskOf(src, mask))
	f.fpinned = f.fpinned.add(lo)
	opVPand.emit(f, lo, src, mask)
	f.fpinned = f.fpinned.remove(mask)
	f.releaseF(mask)
	hi := f.allocFReg(maskOf(src, lo))
	f.fpinned = f.fpinned.add(hi)
	opVPsrldImm.emit(f, hi, src, 16)
	opVcvtdq2ps.emit(f, lo, lo)
	opVcvtdq2ps.emit(f, hi, hi)
	scale := f.v128ConstReg(0x4780000047800000, 0x4780000047800000) // 65536.0f
	f.emitVFPackedMul(hi, hi, scale, false)
	f.releaseF(scale)
	f.emitVFPackedAdd(lo, lo, hi, false)
	f.fpinned = f.fpinned.remove(hi)
	f.releaseF(hi)
	f.fpinned = f.fpinned.remove(lo)
	f.fpinned = f.fpinned.remove(src)
	if owned {
		f.releaseF(src)
	}
	f.pushVReg(lo)
}

func (f *fn) v128Shift(op simdBinaryOp, opImm simdShiftImmediate, countMask int32) {
	countElem := f.popValue()
	f.v128ShiftCount(countElem, op, opImm, countMask)
}

func (f *fn) v128ShiftCount(countElem *elem, op simdBinaryOp, opImm simdShiftImmediate, countMask int32) {
	if countElem.isValue() && countElem.st.kind == stConst {
		x, src := f.v128OutputOperand(f.popValue())
		opImm.emit(f, x, src, byte(countElem.st.cval&int64(countMask)))
		f.stats.peep("simd-shift-imm")
		f.pushVReg(x)
		return
	}
	count := f.materialize(countElem)
	f.a.AluRI(4, count, countMask, false) // Wasm shifts use count modulo lane width.

	value := f.popValue()
	x, src := f.v128OutputOperand(value)
	countX := f.allocFReg(maskOf(x, src))
	f.a.MovGprToXmm(countX, count, false)
	f.release(count)

	op.emit(f, x, src, countX)
	f.releaseF(countX)
	f.pushVReg(x)
}

// i32x4ShrU recognizes the canonical SIMD rotate-right expansion
//
//	(local.tee $x value) >> k | (local.get $x) << (32-k)
//
// while the duplicated local read and OR are still in the byte stream. Emitting
// both immediate shifts from one source avoids materializing the same v128 local
// twice. The peephole is exact and leaves the reader untouched on any mismatch.
func (f *fn) i32x4ShrU(r *wasm.Reader) {
	countElem := f.popValue()
	value := f.s.back()
	if valueLocal, valueAlias := v128LocalAlias(value); countElem.isValue() &&
		countElem.st.kind == stConst && valueAlias {
		save := r.Offset()
		localOp, err1 := r.Byte()
		localIdx, err2 := r.U32()
		constOp, err3 := r.Byte()
		leftCount, err4 := r.I32()
		prefix1, err5 := r.Byte()
		shiftOp, err6 := r.U32()
		prefix2, err7 := r.Byte()
		orOp, err8 := r.U32()
		rightCount := int32(countElem.st.cval) & 31
		if err1 == nil && err2 == nil && err3 == nil && err4 == nil &&
			err5 == nil && err6 == nil && err7 == nil && err8 == nil &&
			localOp == 0x20 && int(localIdx)+f.localBase == valueLocal &&
			constOp == 0x41 && (leftCount&31) == ((32-rightCount)&31) &&
			prefix1 == 0xfd && shiftOp == 171 &&
			prefix2 == 0xfd && orOp == 80 {
			srcElem := f.popValue()
			src, owned := f.operandRegV128(srcElem)
			if buildfeatures.SIMD != 0 && f.opt(optAVX512VRotate) && f.cpuHas(shared.AMD64AVX512) {
				out := src
				if !owned {
					f.fpinned = f.fpinned.add(src)
					out = f.allocFReg(maskOf(src))
					f.fpinned = f.fpinned.remove(src)
				}
				f.a.XPrordImm(out, src, byte(rightCount))
				f.stats.peep("simd-rotr-avx512")
				f.pushVReg(out)
				return
			}
			f.fpinned = f.fpinned.add(src)
			out := f.allocFReg(maskOf(src))
			f.fpinned = f.fpinned.add(out)
			tmp := f.allocFReg(maskOf(src, out))
			opVPslldImm.emit(f, tmp, src, byte(leftCount&31))
			opVPsrldImm.emit(f, out, src, byte(rightCount))
			opVPor.emit(f, out, out, tmp)
			f.releaseF(tmp)
			f.fpinned = f.fpinned.remove(out).remove(src)
			if owned {
				f.releaseF(src)
			}
			f.stats.peep("simd-rotr-imm")
			f.pushVReg(out)
			return
		}
		_ = r.JumpTo(save)
	}
	f.v128ShiftCount(countElem, opVPsrld, opVPsrldImm, 31)
}

// i8x16 shift kinds, used to pick the constant-count fast path.
const (
	i8ShiftShl  = 0
	i8ShiftShrS = 1
	i8ShiftShrU = 2
)

// bcastByte replicates a byte across all 8 bytes of a uint64.
func bcastByte(b byte) uint64 { return uint64(b) * 0x0101010101010101 }

// i8x16Shift lowers i8x16.{shl,shr_s,shr_u}. A compile-time-constant count takes
// a fast path (immediate word shift + a constant byte mask — the shape real SIMD
// code like UTF-8 nibble extraction uses); a runtime count falls back to the
// general widen/shift/pack sequence below.
func (f *fn) i8x16Shift(op simdBinaryOp, kind int) {
	signed := kind == i8ShiftShrS
	countElem := f.popValue()
	if countElem.isValue() && countElem.st.kind == stConst {
		f.i8x16ShiftConst(kind, byte(countElem.st.cval&7))
		return
	}
	count := f.materialize(countElem)
	f.a.AluRI(4, count, 7, false) // Wasm shifts use count modulo 8 for i8 lanes.

	value := f.popValue()
	x := f.materializeV128(value)
	f.fpinned = f.fpinned.add(x)
	countX := f.allocFReg(maskOf(x))
	f.fpinned = f.fpinned.add(countX)
	f.a.MovGprToXmm(countX, count, false)
	f.release(count)

	hi := f.allocFReg(0)
	opVPor.emit(f, hi, x, x)
	if signed {
		opVPunpcklbw.emit(f, x, x, x)
		opVPunpckhbw.emit(f, hi, hi, hi)
		opVPsrawImm.emit(f, x, x, 8)
		opVPsrawImm.emit(f, hi, hi, 8)
	} else {
		z := f.allocFReg(maskOf(x, hi, countX))
		opVPxor.emit(f, z, z, z)
		opVPunpcklbw.emit(f, x, x, z)
		opVPunpckhbw.emit(f, hi, hi, z)
		f.releaseF(z)
	}

	op.emit(f, x, x, countX)
	op.emit(f, hi, hi, countX)
	f.fpinned = f.fpinned.remove(countX)
	f.releaseF(countX)

	if signed {
		opVPpacksswb.emit(f, x, x, hi)
	} else {
		mask := f.allocFReg(maskOf(x, hi))
		opVPcmpeqw.emit(f, mask, mask, mask) // 0xffff per word
		opVPsrlwImm.emit(f, mask, mask, 8)   // 0x00ff per word (in-register, no const load)
		opVPand.emit(f, x, x, mask)
		opVPand.emit(f, hi, hi, mask)
		f.releaseF(mask)
		opVPpackuswb.emit(f, x, x, hi)
	}
	f.releaseF(hi)
	f.fpinned = f.fpinned.remove(x)
	f.pushVReg(x)
}

// i8x16ShiftConst lowers a byte-lane shift by a compile-time constant n (0..7).
// x86 has no packed byte shift, but for a known n it is a 16-bit lane shift plus
// a constant byte mask that clears the bits that crossed lane boundaries — two to
// four ops with all-constant masks (cacheable), versus the runtime widen/pack.
func (f *fn) i8x16ShiftConst(kind int, n byte) {
	value := f.popValue()
	facts := value.st.valueFacts() & factBytesBelow16
	if !f.opt(optValueFacts) {
		facts = 0
	} else if kind == i8ShiftShrU && n >= 4 {
		facts = factBytesBelow16
	} else if n != 0 && kind != i8ShiftShrU {
		facts = 0
	}
	x := f.materializeV128(value)
	if n == 0 {
		f.pushVReg(x).st.setValueFacts(facts) // shift by 0 is the identity
		return
	}
	f.fpinned = f.fpinned.add(x)
	switch kind {
	case i8ShiftShl:
		opVPsllwImm.emit(f, x, x, n)
		m := f.v128ConstReg(bcastByte((0xff<<n)&0xff), bcastByte((0xff<<n)&0xff))
		opVPand.emit(f, x, x, m)
		f.releaseF(m)
	case i8ShiftShrU:
		opVPsrlwImm.emit(f, x, x, n)
		m := f.v128ConstReg(bcastByte(0xff>>n), bcastByte(0xff>>n))
		opVPand.emit(f, x, x, m)
		f.releaseF(m)
	default: // i8ShiftShrS: logical shift + mask, then (t ^ bias) - bias sign-extends
		opVPsrlwImm.emit(f, x, x, n)
		m := f.v128ConstReg(bcastByte(0xff>>n), bcastByte(0xff>>n))
		opVPand.emit(f, x, x, m)
		f.releaseF(m)
		bias := f.v128ConstReg(bcastByte(0x80>>n), bcastByte(0x80>>n))
		opVPxor.emit(f, x, x, bias)
		opVPsubb.emit(f, x, x, bias)
		f.releaseF(bias)
	}
	f.fpinned = f.fpinned.remove(x)
	f.pushVReg(x).st.setValueFacts(facts)
}

func (f *fn) i16x8Shift(op simdBinaryOp, opImm simdShiftImmediate) {
	f.v128Shift(op, opImm, 15)
}

func (f *fn) i32x4Shift(op simdBinaryOp, opImm simdShiftImmediate) {
	f.v128Shift(op, opImm, 31)
}

func (f *fn) i64x2Shift(op simdBinaryOp, opImm simdShiftImmediate) {
	f.v128Shift(op, opImm, 63)
}

func (f *fn) i64x2ShrS() {
	countElem := f.popValue()
	count := f.materialize(countElem)
	f.a.AluRI(4, count, 63, false) // Wasm shifts use count modulo lane width.
	if count != RCX {
		f.spillIfUsed(RCX)
		f.a.MovReg64(RCX, count)
		f.release(count)
	}
	f.pinned = f.pinned.add(RCX)

	value := f.popValue()
	x := f.materializeV128(value)
	lo := f.allocReg(maskOf(RCX))
	f.pinned = f.pinned.add(lo)
	hi := f.allocReg(maskOf(RCX, lo))

	f.a.MovXmmToGpr(lo, x, true)
	f.emitPextrLane(hi, x, 1, 8)
	f.a.ShiftCL(7, lo, true) // sar lo, cl
	f.a.ShiftCL(7, hi, true) // sar hi, cl
	f.a.MovGprToXmm(x, lo, true)
	f.emitPinsrLane(x, hi, 1, 8)

	f.release(hi)
	f.pinned = f.pinned.remove(lo)
	f.release(lo)
	f.pinned = f.pinned.remove(RCX)
	f.release(RCX)
	f.pushVReg(x)
}

// i64x2Abs computes abs = (x ^ sign) - sign, where sign is the per-qword sign
// mask obtained as (0 > x) via VPCMPGTQ — no scalar lane extraction.
func (f *fn) i64x2Abs() {
	value := f.popValue()
	x := f.materializeV128(value)
	sign := f.allocFReg(maskOf(x))
	opVPxor.emit(f, sign, sign, sign) // zero
	opVPcmpgtq.emit(f, sign, sign, x) // sign = (0 > x) → all-ones per negative qword
	opVPxor.emit(f, x, x, sign)
	opVPsubq.emit(f, x, x, sign)
	f.releaseF(sign)
	f.pushVReg(x)
}

func (f *fn) i64x2Mul() {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	// 64-bit lane multiply without VPMULLQ (AVX-512): split each qword into
	// 32-bit halves and recompose r = aLo*bLo + ((aLo*bHi + aHi*bLo) << 32).
	// VPMULUDQ multiplies the low 32 bits of each qword lane (32x32->64), so
	// this stays fully in XMM and avoids the slow per-lane XMM<->GPR shuffles.
	cross := f.allocFReg(maskOf(xa, xb))
	f.fpinned = f.fpinned.add(cross)
	t := f.allocFReg(maskOf(xa, xb, cross))

	opVPsrlqImm.emit(f, cross, xb, 32)   // cross = bHi
	opVPmuludq.emit(f, cross, cross, xa) // cross = aLo * bHi
	opVPsrlqImm.emit(f, t, xa, 32)       // t = aHi
	opVPmuludq.emit(f, t, t, xb)         // t = aHi * bLo
	opVPaddq.emit(f, cross, cross, t)    // cross = aLo*bHi + aHi*bLo
	opVPsllqImm.emit(f, cross, cross, 32)
	opVPmuludq.emit(f, xa, xa, xb) // xa = aLo * bLo
	opVPaddq.emit(f, xa, xa, cross)

	f.releaseF(t)
	f.fpinned = f.fpinned.remove(cross)
	f.releaseF(cross)
	f.fpinned = f.fpinned.remove(xb)
	f.releaseF(xb)
	f.fpinned = f.fpinned.remove(xa)
	f.pushVReg(xa)
}

func (f *fn) i16x8ExtendI8x16(signed, high bool) {
	v := f.popValue()
	x := f.materializeV128(v)
	if signed {
		if high {
			opVPunpckhbw.emit(f, x, x, x)
		} else {
			opVPunpcklbw.emit(f, x, x, x)
		}
		opVPsrawImm.emit(f, x, x, 8)
		f.pushVReg(x)
		return
	}

	z := f.allocFReg(maskOf(x))
	opVPxor.emit(f, z, z, z)
	if high {
		opVPunpckhbw.emit(f, x, x, z)
	} else {
		opVPunpcklbw.emit(f, x, x, z)
	}
	f.releaseF(z)
	f.pushVReg(x)
}

func (f *fn) i16x8ExtaddPairwiseI8x16(signed bool) {
	v := f.popValue()
	x := f.materializeV128(v)
	// VPMADDUBSW multiplies unsigned*signed byte pairs and adds adjacent
	// results into i16 lanes: with a vector of 1s it becomes a pairwise add.
	// Sums of two i8/u8 fit in i16, so no saturation occurs. Put the operand
	// carrying the value's signedness on the matching input.
	ones := f.allocFReg(maskOf(x))
	opVPcmpeqb.emit(f, ones, ones, ones) // 0xFF per byte
	opVPabsb.emit(f, ones, ones)         // 0x01 per byte
	if signed {
		opVPmaddubsw.emit(f, x, ones, x) // ones (unsigned) * x (signed)
	} else {
		opVPmaddubsw.emit(f, x, x, ones) // x (unsigned) * ones (signed)
	}
	f.releaseF(ones)
	f.pushVReg(x)
}

func (f *fn) i16x8ExtmulI8x16(signed, high bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	if signed {
		if high {
			opVPunpckhbw.emit(f, xa, xa, xa)
			opVPunpckhbw.emit(f, xb, xb, xb)
		} else {
			opVPunpcklbw.emit(f, xa, xa, xa)
			opVPunpcklbw.emit(f, xb, xb, xb)
		}
		opVPsrawImm.emit(f, xa, xa, 8)
		opVPsrawImm.emit(f, xb, xb, 8)
	} else {
		z := f.allocFReg(maskOf(xa, xb))
		opVPxor.emit(f, z, z, z)
		if high {
			opVPunpckhbw.emit(f, xa, xa, z)
			opVPunpckhbw.emit(f, xb, xb, z)
		} else {
			opVPunpcklbw.emit(f, xa, xa, z)
			opVPunpcklbw.emit(f, xb, xb, z)
		}
		f.releaseF(z)
	}
	f.fpinned = f.fpinned.remove(xa).remove(xb)
	opVPmullw.emit(f, xa, xa, xb)
	f.releaseF(xb)
	f.pushVReg(xa)
}

func (f *fn) i32x4ExtendI16x8(signed, high bool) {
	v := f.popValue()
	x := f.materializeV128(v)
	if signed {
		if high {
			opVPunpckhwd.emit(f, x, x, x)
		} else {
			opVPunpcklwd.emit(f, x, x, x)
		}
		opVPsradImm.emit(f, x, x, 16)
		f.pushVReg(x)
		return
	}

	z := f.allocFReg(maskOf(x))
	opVPxor.emit(f, z, z, z)
	if high {
		opVPunpckhwd.emit(f, x, x, z)
	} else {
		opVPunpcklwd.emit(f, x, x, z)
	}
	f.releaseF(z)
	f.pushVReg(x)
}

func (f *fn) i32x4ExtmulI16x8(signed, high bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	if signed {
		if high {
			opVPunpckhwd.emit(f, xa, xa, xa)
			opVPunpckhwd.emit(f, xb, xb, xb)
		} else {
			opVPunpcklwd.emit(f, xa, xa, xa)
			opVPunpcklwd.emit(f, xb, xb, xb)
		}
		opVPsradImm.emit(f, xa, xa, 16)
		opVPsradImm.emit(f, xb, xb, 16)
	} else {
		z := f.allocFReg(maskOf(xa, xb))
		opVPxor.emit(f, z, z, z)
		if high {
			opVPunpckhwd.emit(f, xa, xa, z)
			opVPunpckhwd.emit(f, xb, xb, z)
		} else {
			opVPunpcklwd.emit(f, xa, xa, z)
			opVPunpcklwd.emit(f, xb, xb, z)
		}
		f.releaseF(z)
	}
	f.fpinned = f.fpinned.remove(xa).remove(xb)
	opVPmulld.emit(f, xa, xa, xb)
	f.releaseF(xb)
	f.pushVReg(xa)
}

func (f *fn) i32x4ExtaddPairwiseI16x8(signed bool) {
	v := f.popValue()
	x := f.materializeV128(v)
	if signed {
		// VPMADDWD with a vector of 1s is a signed pairwise 16->32 add.
		ones := f.allocFReg(maskOf(x))
		opVPcmpeqw.emit(f, ones, ones, ones) // 0xFFFF per word
		opVPsrlwImm.emit(f, ones, ones, 15)  // 0x0001 per word
		opVPmaddwd.emit(f, x, x, ones)
		f.releaseF(ones)
		f.pushVReg(x)
		return
	}
	hi := f.allocFReg(maskOf(x))
	opVPor.emit(f, hi, x, x)
	{
		z := f.allocFReg(maskOf(x, hi))
		opVPxor.emit(f, z, z, z)
		opVPunpcklwd.emit(f, x, x, z)
		opVPunpckhwd.emit(f, hi, hi, z)
		f.releaseF(z)
	}
	opVPhaddd.emit(f, x, x, hi)
	f.releaseF(hi)
	f.pushVReg(x)
}

func (f *fn) i64x2ExtendI32x4(signed, high bool) {
	v := f.popValue()
	x := f.materializeV128(v)

	z := f.allocFReg(maskOf(x))
	opVPxor.emit(f, z, z, z)
	if signed {
		sign := f.allocFReg(maskOf(x, z))
		opVPcmpgtd.emit(f, sign, z, x) // sign dword = -1 when lane < 0, else 0.
		if high {
			opVPunpckhdq.emit(f, x, x, sign)
		} else {
			opVPunpckldq.emit(f, x, x, sign)
		}
		f.releaseF(sign)
	} else if high {
		opVPunpckhdq.emit(f, x, x, z)
	} else {
		opVPunpckldq.emit(f, x, x, z)
	}
	f.releaseF(z)
	f.pushVReg(x)
}

func (f *fn) i64x2ExtmulI32x4(signed, high bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	shuffle := byte(0x10) // lanes 0,1 -> dword positions 0,2 for PMULDQ/PMULUDQ.
	if high {
		shuffle = 0x32 // lanes 2,3 -> dword positions 0,2.
	}
	f.a.Pshufd(xa, xa, shuffle)
	f.a.Pshufd(xb, xb, shuffle)

	f.fpinned = f.fpinned.remove(xa).remove(xb)
	if signed {
		opVPmuldq.emit(f, xa, xa, xb)
	} else {
		opVPmuludq.emit(f, xa, xa, xb)
	}
	f.releaseF(xb)
	f.pushVReg(xa)
}

func (f *fn) relaxedDotI8x16I7x16PairSInto(dst, tmp, tmp2, xa, xb Reg, pair int, min, max Reg) {
	lane := byte(pair * 2)
	f.emitPextrLane(dst, xa, lane, 1)
	f.a.Movsx8(dst, dst, false)
	f.emitPextrLane(tmp, xb, lane, 1)
	f.a.Movsx8(tmp, tmp, false)
	f.a.IMul(dst, tmp, false)

	f.emitPextrLane(tmp, xa, lane+1, 1)
	f.a.Movsx8(tmp, tmp, false)
	f.emitPextrLane(tmp2, xb, lane+1, 1)
	f.a.Movsx8(tmp2, tmp2, false)
	f.a.IMul(tmp, tmp2, false)
	f.a.Add32(dst, tmp)

	// Deterministic relaxed choice: signed i8×signed i8 products with a signed
	// saturating i16 pair sum. This matches the portable Wasm relaxed-dot
	// semantics without requiring AVX2/VNNI dot-product instructions.
	f.a.Cmp32(dst, min)
	f.a.Cmovcc(condL, dst, min, false)
	f.a.Cmp32(dst, max)
	f.a.Cmovcc(condG, dst, max, false)
}

func (f *fn) relaxedDotI8x16I7x16Setup() (xa, xb, out, r0, r1, r2, r3, min, max Reg) {
	b := f.popValue()
	a := f.popValue()
	xa = f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb = f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)
	out = f.allocFReg(maskOf(xa, xb))
	f.fpinned = f.fpinned.add(out)
	opVPxor.emit(f, out, out, out)

	r0 = f.allocReg(0)
	f.pinned = f.pinned.add(r0)
	r1 = f.allocReg(maskOf(r0))
	f.pinned = f.pinned.add(r1)
	r2 = f.allocReg(maskOf(r0, r1))
	f.pinned = f.pinned.add(r2)
	r3 = f.allocReg(maskOf(r0, r1, r2))
	f.pinned = f.pinned.add(r3)
	min = f.allocReg(maskOf(r0, r1, r2, r3))
	f.pinned = f.pinned.add(min)
	max = f.allocReg(maskOf(r0, r1, r2, r3, min))
	f.a.MovImm64(min, uint64(uint32(0xffff8000)))
	f.a.MovImm64(max, 32767)
	return xa, xb, out, r0, r1, r2, r3, min, max
}

func (f *fn) relaxedDotI8x16I7x16Teardown(xa, xb, out, r0, r1, r2, r3, min, max Reg) {
	f.release(max)
	f.pinned = f.pinned.remove(min)
	f.release(min)
	f.pinned = f.pinned.remove(r3)
	f.release(r3)
	f.pinned = f.pinned.remove(r2)
	f.release(r2)
	f.pinned = f.pinned.remove(r1)
	f.release(r1)
	f.pinned = f.pinned.remove(r0)
	f.release(r0)
	f.fpinned = f.fpinned.remove(xa).remove(xb).remove(out)
	f.releaseF(xb)
	f.releaseF(xa)
}

func (f *fn) i16x8RelaxedDotI8x16I7x16S() {
	xa, xb, out, r0, r1, r2, r3, min, max := f.relaxedDotI8x16I7x16Setup()
	for pair := 0; pair < 8; pair++ {
		f.relaxedDotI8x16I7x16PairSInto(r0, r1, r2, xa, xb, pair, min, max)
		f.a.Pinsrw(out, r0, byte(pair))
	}
	f.relaxedDotI8x16I7x16Teardown(xa, xb, out, r0, r1, r2, r3, min, max)
	f.pushVReg(out)
}

func (f *fn) i32x4RelaxedDotI8x16I7x16AddS() {
	cElem := f.popValue()
	xc := f.materializeV128(cElem)
	f.fpinned = f.fpinned.add(xc)
	xa, xb, out, r0, r1, r2, r3, min, max := f.relaxedDotI8x16I7x16Setup()
	for lane := 0; lane < 4; lane++ {
		f.relaxedDotI8x16I7x16PairSInto(r0, r1, r2, xa, xb, lane*2, min, max)
		f.relaxedDotI8x16I7x16PairSInto(r1, r2, r3, xa, xb, lane*2+1, min, max)
		f.a.Add32(r0, r1)
		f.emitPextrLane(r1, xc, byte(lane), 4)
		f.a.Add32(r0, r1)
		f.emitPinsrLane(out, r0, byte(lane), 4)
	}
	f.relaxedDotI8x16I7x16Teardown(xa, xb, out, r0, r1, r2, r3, min, max)
	f.fpinned = f.fpinned.remove(xc)
	f.releaseF(xc)
	f.pushVReg(out)
}

func (f *fn) i16x8Q15mulrSatS() {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.add(xb)

	min := f.v128ConstReg(0x8000800080008000, 0x8000800080008000)
	f.fpinned = f.fpinned.add(min)
	mask := f.allocFReg(0)
	f.fpinned = f.fpinned.add(mask)
	opVPcmpeqw.emit(f, mask, xa, min)
	tmp := f.allocFReg(0)
	opVPcmpeqw.emit(f, tmp, xb, min)
	opVPand.emit(f, mask, mask, tmp)
	f.releaseF(tmp)
	f.fpinned = f.fpinned.remove(min)
	f.releaseF(min)

	opVPmulhrsw.emit(f, xa, xa, xb)
	f.fpinned = f.fpinned.remove(xb)
	f.releaseF(xb)

	max := f.v128ConstReg(0x7fff7fff7fff7fff, 0x7fff7fff7fff7fff)
	opVPand.emit(f, max, max, mask)
	opVPandn.emit(f, xa, mask, xa)
	opVPor.emit(f, xa, xa, max)
	f.releaseF(max)
	f.fpinned = f.fpinned.remove(xa).remove(mask)
	f.releaseF(mask)
	f.pushVReg(xa)
}

func (f *fn) v128BinNot(op simdBinaryOp) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	op.emit(f, xa, xa, xb)
	f.releaseF(xb)
	m := f.allocFReg(maskOf(xa))
	opVPcmpeqb.emit(f, m, m, m)
	opVPxor.emit(f, xa, xa, m)
	f.releaseF(m)
	f.pushVReg(xa)
}

func (f *fn) v128SignedCmp(op simdBinaryOp, swap, invert bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb := f.materializeV128(b)
	f.fpinned = f.fpinned.remove(xa)
	if swap {
		op.emit(f, xa, xb, xa)
	} else {
		op.emit(f, xa, xa, xb)
	}
	f.releaseF(xb)
	if invert {
		m := f.allocFReg(maskOf(xa))
		opVPcmpeqb.emit(f, m, m, m)
		opVPxor.emit(f, xa, xa, m)
		f.releaseF(m)
	}
	f.pushVReg(xa)
}

// v128UnsignedCmp lowers the unsigned lane compares without the sign-bias
// constant the previous version rebuilt each call. It uses the unsigned min/max:
// ge_u(a,b) = (maxu(a,b) == a), le_u(a,b) = (minu(a,b) == a); gt_u/lt_u are those
// inverted. mmOp is VPMAXU* (ge/lt) or VPMINU* (le/gt), eqOp the lane-width
// VPCMPEQ, invert requests the NOT for the strict forms.
func (f *fn) v128UnsignedCmp(mmOp, eqOp simdBinaryOp, invert bool) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a)
	f.fpinned = f.fpinned.add(xa)
	xb, bOwned := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(xa)
	t := f.allocFReg(maskOf(xa, xb))
	mmOp.emit(f, t, xa, xb) // min/max of the two
	eqOp.emit(f, xa, t, xa) // xa = (min/max == a)
	f.releaseF(t)
	if bOwned {
		f.releaseF(xb)
	}
	if invert {
		m := f.allocFReg(maskOf(xa))
		opVPcmpeqb.emit(f, m, m, m)
		opVPxor.emit(f, xa, xa, m)
		f.releaseF(m)
	}
	f.pushVReg(xa)
}

// i64x2SignedCmp lowers the i64x2 signed compares via VPCMPGTQ (one instruction
// for gt_s/lt_s; a trailing bitwise-NOT for ge_s/le_s), replacing the per-lane
// scalar extract/Cmp64/setcc/reinsert emulation. cc is the wasm compare:
// condG=gt_s, condL=lt_s, condLE=le_s, condGE=ge_s.
func (f *fn) i64x2SignedCmp(cc Cond) {
	b := f.popValue()
	a := f.popValue()
	xa := f.materializeV128(a) // op writes into xa
	f.fpinned = f.fpinned.add(xa)
	xb, bOwned := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(xa)

	// gt_s = gt(a,b); lt_s = gt(b,a); le_s = !gt(a,b); ge_s = !gt(b,a).
	swap := cc == condL || cc == condGE
	invert := cc == condLE || cc == condGE
	if swap {
		opVPcmpgtq.emit(f, xa, xb, xa)
	} else {
		opVPcmpgtq.emit(f, xa, xa, xb)
	}
	if invert {
		ones := f.allocFReg(maskOf(xa, xb))
		opVPcmpeqd.emit(f, ones, ones, ones) // all-ones (x == x per dword)
		opVPxor.emit(f, xa, xa, ones)
		f.releaseF(ones)
	}
	if bOwned {
		f.releaseF(xb)
	}
	f.pushVReg(xa)
}

const (
	vfcmpEqOQ  = 0x00 // ordered, quiet: false for NaN lanes
	vfcmpNeqUQ = 0x04 // unordered or not-equal, quiet: true for NaN lanes
	vfcmpLtOQ  = 0x11 // ordered, quiet
	vfcmpLeOQ  = 0x12 // ordered, quiet
	vfcmpGeOQ  = 0x1d // ordered, quiet
	vfcmpGtOQ  = 0x1e // ordered, quiet
)

func (f *fn) v128FCmp(r *wasm.Reader, f64 bool, pred byte) {
	f.v128Bin(r, simdFloatBinary(0xc2, f64, false)|simdHasImm|simdBinaryOp(pred)<<16)
}

// v128FloatSignOp lowers f32x4/f64x2 abs (ANDPS, op 0x54) and neg (XORPS, op
// 0x57). The lane mask is built in-register — all-ones (VPCMPEQD) then an
// immediate shift — so there is no per-op 128-bit constant load (previously
// ~4-5 instructions from v128ConstReg). abs mask = 0x7fff… (all-ones >> 1);
// neg mask = 0x8000… (all-ones << lanebits-1).
func (f *fn) v128FloatSignOp(f64, isAbs bool, op byte) {
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	mask := f.allocFReg(maskOf(x))
	opVPcmpeqd.emit(f, mask, mask, mask) // all-ones (x == x per dword)
	switch {
	case isAbs && f64:
		opVPsrlqImm.emit(f, mask, mask, 1)
	case isAbs:
		opVPsrldImm.emit(f, mask, mask, 1)
	case f64:
		opVPsllqImm.emit(f, mask, mask, 63)
	default:
		opVPslldImm.emit(f, mask, mask, 31)
	}
	f.fpinned = f.fpinned.remove(x)
	pp := byte(0)
	if f64 {
		pp = 1
	}
	f.emitVSseRRR(pp, op, x, x, mask)
	f.releaseF(mask)
	f.pushVReg(x)
}

// Keep the default on the platform qualified with native corpus measurements.
var simdReductionBorrowEnabled = runtime.GOOS == "linux" && os.Getenv("WAGO_AMD64_SIMD_REDUCTION_BORROW") != "0"

// Boolean reductions only inspect their input. Keep a pinned vector local in
// place; the general materializer copies it because other consumers overwrite it.
func (f *fn) reductionOperand(v *elem) (Reg, bool) {
	if buildfeatures.SIMD != 0 && f.opt(optSIMDReductionBorrow) {
		x, owned := f.operandRegV128(v)
		if !owned {
			f.stats.peep("simd-reduction-borrow")
		}
		return x, owned
	}
	return f.materializeV128(v), true
}

func (f *fn) v128Movemask() Reg {
	v := f.popValue()
	x, owned := f.reductionOperand(v)
	r := f.allocReg(0)
	opVPmovmskb.emit(f, r, x)
	if owned {
		f.releaseF(x)
	}
	return r
}

func (f *fn) v128AnyTrue() {
	v := f.popValue()
	x, owned := f.reductionOperand(v)
	f.emitVPtest(x, x)
	if owned {
		f.releaseF(x)
	}
	r := f.allocReg(0)
	f.a.SetccReg(condNE, r)
	f.pushReg(r, mtI32)
	f.stats.peep("simd-anytrue-vptest")
}

// tryV128AndAnyTrue selects `(a & b) != 0` before v128.and materializes its
// result. VPTEST sets ZF directly from the bitwise intersection, eliminating
// the temporary vector, zero vector, byte compare, movemask, and integer cmp.
func matchNextSIMDOp(r *wasm.Reader, want uint32) bool {
	save := r.Offset()
	prefix, err := r.Byte()
	if err != nil || prefix != 0xfd {
		_ = r.JumpTo(save)
		return false
	}
	sub, err := r.U32()
	if err != nil || sub != want {
		_ = r.JumpTo(save)
		return false
	}
	return true
}

func matchNextSIMDBooleanOp(r *wasm.Reader) (uint32, bool) {
	save := r.Offset()
	prefix, err := r.Byte()
	if err == nil && prefix == 0xfd {
		var sub uint32
		sub, err = r.U32()
		if err == nil && (sub == 78 || sub == 80 || sub == 81) {
			return sub, true
		}
	}
	_ = r.JumpTo(save)
	return 0, false
}

func v128BooleanOp(op uint32, a, b bool) bool {
	switch op {
	case 78:
		return a && b
	case 80:
		return a || b
	case 81:
		return a != b
	default:
		panic("amd64: non-boolean v128 opcode in ternary selector")
	}
}

// v128BooleanTernaryImm builds VPTERNLOGD's truth table for the logical
// expression outer(a,inner(b,c)). role maps its destructive destination, src1,
// and src2 registers to the corresponding logical input indexes.
func v128BooleanTernaryImm(inner, outer uint32, role [3]int) byte {
	var imm byte
	for index := 0; index < 8; index++ {
		var logical [3]bool
		logical[role[0]] = index&4 != 0
		logical[role[1]] = index&2 != 0
		logical[role[2]] = index&1 != 0
		if v128BooleanOp(outer, logical[0], v128BooleanOp(inner, logical[1], logical[2])) {
			imm |= 1 << index
		}
	}
	return imm
}

func (f *fn) topThreeV128Values() bool {
	top := f.s.back()
	if top == nil || top == f.s.head || !top.isValue() || top.st.typ != mtV128 {
		return false
	}
	middle := f.s.prev(f.s.baseOfValentBlock(top))
	if middle == f.s.head || !middle.isValue() || middle.st.typ != mtV128 {
		return false
	}
	bottom := f.s.prev(f.s.baseOfValentBlock(middle))
	return bottom != f.s.head && bottom.isValue() && bottom.st.typ == mtV128
}

// tryV128BooleanTernary fuses adjacent eager AND/OR/XOR operations into one
// destructive 128-bit VPTERNLOGD. Its fixed three-input match and register
// ownership decisions avoid retaining any additional per-function state.
func (f *fn) tryV128BooleanTernary(r *wasm.Reader, inner uint32) bool {
	if !f.topThreeV128Values() {
		return false
	}
	save := r.Offset()
	outer, ok := matchNextSIMDBooleanOp(r)
	if !ok {
		return false
	}
	if !f.cpuHas(shared.AMD64AVX512) {
		_ = r.JumpTo(save)
		return false
	}

	c := f.popValue()
	b := f.popValue()
	a := f.popValue()
	oldPinned := f.fpinned
	var regs [3]Reg
	var owned [3]bool
	regs[0], owned[0] = f.operandRegV128(a)
	f.fpinned = f.fpinned.add(regs[0])
	regs[1], owned[1] = f.operandRegV128(b)
	f.fpinned = f.fpinned.add(regs[1])
	regs[2], owned[2] = f.operandRegV128(c)
	f.fpinned = f.fpinned.add(regs[2])

	dstIndex := -1
	for i := range regs {
		if owned[i] {
			dstIndex = i
			break
		}
	}
	dst := regNone
	if dstIndex >= 0 {
		dst = regs[dstIndex]
	} else {
		dstIndex = 0
		dst = f.allocFReg(maskOf(regs[0], regs[1], regs[2]))
		f.mov128(dst, regs[0])
	}

	role := [3]int{dstIndex, -1, -1}
	rolePos := 1
	for i := range regs {
		if i != dstIndex {
			role[rolePos] = i
			rolePos++
		}
	}
	imm := v128BooleanTernaryImm(inner, outer, role)
	f.a.XPternlogd(dst, regs[role[1]], regs[role[2]], imm)
	f.fpinned = oldPinned
	for i, reg := range regs {
		if owned[i] && reg != dst {
			f.releaseF(reg)
		}
	}
	f.pushVReg(dst)
	f.stats.peep("simd-ternary-boolean")
	return true
}

func (f *fn) tryV128AndAnyTrue(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) || !matchNextSIMDOp(r, 83) {
		return false
	}
	b := f.popValue()
	a := f.popValue()
	sa, oa := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(sa)
	sb, ob := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(sa)
	f.emitVPtest(sa, sb)
	if oa {
		f.releaseF(sa)
	}
	if ob {
		f.releaseF(sb)
	}
	result := f.allocReg(0)
	f.a.SetccReg(condNE, result)
	f.pushReg(result, mtI32)
	f.stats.peep("simd-and-anytrue")
	return true
}

// tryV128NotAnd selects `a & ~b` when producers spell it as v128.not followed
// immediately by v128.and. The Wasm v128.andnot opcode and VPANDN use opposite
// source order, so VPANDN(dst,b,a) is the exact one-instruction result.
func (f *fn) tryV128NotAnd(r *wasm.Reader) bool {
	if !(buildfeatures.SIMD != 0 && f.opt(optSIMDSuperopt)) || !matchNextSIMDOp(r, 78) {
		return false
	}
	b := f.popValue()
	a := f.popValue()
	sa, oa := f.operandRegV128(a)
	f.fpinned = f.fpinned.add(sa)
	sb, ob := f.operandRegV128(b)
	f.fpinned = f.fpinned.remove(sa)
	dst := sa
	if !oa {
		if ob {
			dst = sb
		} else {
			dst = f.allocFReg(maskOf(sa, sb))
		}
	}
	opVPandn.emit(f, dst, sb, sa)
	if oa && dst != sa {
		f.releaseF(sa)
	}
	if ob && dst != sb {
		f.releaseF(sb)
	}
	f.pushVReg(dst)
	f.stats.peep("simd-not-and")
	return true
}

func (f *fn) v128AllTrue(cmpEqZero simdBinaryOp) {
	v := f.popValue()
	x := f.materializeV128(v)
	z := f.allocFReg(maskOf(x))
	opVPxor.emit(f, z, z, z)
	cmpEqZero.emit(f, x, x, z) // lanes are all-ones only where the original lane was zero.
	f.releaseF(z)
	r := f.allocReg(0)
	opVPmovmskb.emit(f, r, x)
	f.releaseF(x)
	f.a.TestSelf(r, false)
	f.a.SetccReg(condE, r)
	f.pushReg(r, mtI32)
}

func (f *fn) i8x16AllTrue() { f.v128AllTrue(opVPcmpeqb) }

func (f *fn) i16x8AllTrue() { f.v128AllTrue(opVPcmpeqw) }

func (f *fn) i32x4AllTrue() { f.v128AllTrue(opVPcmpeqd) }

func (f *fn) i64x2AllTrue() { f.v128AllTrue(opVPcmpeqq) }

func (f *fn) i8x16Bitmask() {
	r := f.v128Movemask()
	f.pushReg(r, mtI32)
}

func (f *fn) i16x8Bitmask() {
	// Sign-saturate-pack the 8 words to 8 bytes (each byte keeps its word's sign),
	// then VPMOVMSKB gives all 8 lane signs in the low byte.
	v := f.popValue()
	x := f.materializeV128(v)
	opVPacksswb.emit(f, x, x, x)
	r := f.allocReg(0)
	opVPmovmskb.emit(f, r, x)
	f.releaseF(x)
	f.a.AluRI(4, r, 0x00ff, false) // keep the low 8 lane bits
	f.pushReg(r, mtI32)
}

func (f *fn) i32x4Bitmask() {
	v := f.popValue()
	x, owned := f.reductionOperand(v)
	r := f.allocReg(0)
	opVMovmskps.emit(f, r, x) // 4 lane sign bits directly
	if owned {
		f.releaseF(x)
	}
	f.pushReg(r, mtI32)
}

func (f *fn) i64x2Bitmask() {
	v := f.popValue()
	x, owned := f.reductionOperand(v)
	r := f.allocReg(0)
	opVMovmskpd.emit(f, r, x) // 2 lane sign bits directly
	if owned {
		f.releaseF(x)
	}
	f.pushReg(r, mtI32)
}

func (f *fn) v128SplatScalar(r Reg, size int) Reg {
	switch size {
	case 1:
		f.a.AluRI(4, r, 0xff, false) // keep only the low i8 lane, zeroing the high half.
		pat := f.allocReg(maskOf(r))
		f.a.MovImm64(pat, 0x0101010101010101)
		f.a.IMul(r, pat, true)
		f.release(pat)
		x := f.allocFReg(0)
		f.a.MovGprToXmm(x, r, true)
		f.a.Punpcklqdq(x, x)
		return x
	case 2:
		f.a.AluRI(4, r, 0xffff, false)
		pat := f.allocReg(maskOf(r))
		f.a.MovImm64(pat, 0x0001000100010001)
		f.a.IMul(r, pat, true)
		f.release(pat)
		x := f.allocFReg(0)
		f.a.MovGprToXmm(x, r, true)
		f.a.Punpcklqdq(x, x)
		return x
	case 4:
		x := f.allocFReg(0)
		f.a.MovGprToXmm(x, r, false)
		f.a.Pshufd(x, x, 0x00)
		return x
	case 8:
		x := f.allocFReg(0)
		f.a.MovGprToXmm(x, r, true)
		f.a.Punpcklqdq(x, x)
		return x
	}
	panic("amd64: invalid scalar splat width")
}

func (f *fn) v128Splat(kind uint32) {
	s := f.popValue()
	switch kind {
	case 15: // i8x16.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 1)
		f.release(r)
		f.pushVReg(x)
	case 16: // i16x8.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 2)
		f.release(r)
		f.pushVReg(x)
	case 17: // i32x4.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 4)
		f.release(r)
		f.pushVReg(x)
	case 18: // i64x2.splat
		r := f.materialize(s)
		x := f.v128SplatScalar(r, 8)
		f.release(r)
		f.pushVReg(x)
	case 19: // f32x4.splat
		x := f.materializeF(s)
		f.a.Pshufd(x, x, 0x00)
		f.pushVReg(x)
	case 20: // f64x2.splat
		x := f.materializeF(s)
		f.a.Punpcklqdq(x, x)
		f.pushVReg(x)
	}
}

func (f *fn) v128ExtractLane(kind uint32, lane byte) {
	v := f.popValue()
	x := f.materializeV128(v)
	switch kind {
	case 21, 22: // i8x16.extract_lane_s/u
		r := f.allocReg(0)
		f.emitPextrLane(r, x, lane, 1)
		if kind == 21 {
			f.a.Movsx8(r, r, false)
		}
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 24, 25: // i16x8.extract_lane_s/u
		r := f.allocReg(0)
		f.a.Pextrw(r, x, lane)
		if kind == 24 {
			f.a.Movsx16(r, r, false)
		}
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 27: // i32x4.extract_lane
		r := f.allocReg(0)
		f.emitPextrLane(r, x, lane, 4)
		f.releaseF(x)
		f.pushReg(r, mtI32)
	case 29: // i64x2.extract_lane
		r := f.allocReg(0)
		f.emitPextrLane(r, x, lane, 8)
		f.releaseF(x)
		f.pushReg(r, mtI64)
	case 31: // f32x4.extract_lane
		if lane != 0 {
			f.a.Pshufd(x, x, lane)
		}
		f.pushFReg(x, mtF32)
	case 33: // f64x2.extract_lane
		if lane != 0 {
			f.a.Pshufd(x, x, 0xee)
		}
		f.pushFReg(x, mtF64)
	}
}

func (f *fn) v128ReplaceLane(kind uint32, lane byte) {
	s := f.popValue()
	v := f.popValue()
	x := f.materializeV128(v)
	switch kind {
	case 23: // i8x16.replace_lane
		r := f.materialize(s)
		f.emitPinsrLane(x, r, lane, 1)
		f.release(r)
	case 26: // i16x8.replace_lane
		r := f.materialize(s)
		f.a.Pinsrw(x, r, lane)
		f.release(r)
	case 28: // i32x4.replace_lane
		r := f.materialize(s)
		f.emitPinsrLane(x, r, lane, 4)
		f.release(r)
	case 30: // i64x2.replace_lane
		r := f.materialize(s)
		f.emitPinsrLane(x, r, lane, 8)
		f.release(r)
	case 32: // f32x4.replace_lane
		f.fpinned = f.fpinned.add(x)
		sx := f.materializeF(s)
		r := f.allocReg(0)
		f.a.MovXmmToGpr(r, sx, false)
		f.releaseF(sx)
		f.fpinned = f.fpinned.remove(x)
		f.emitPinsrLane(x, r, lane, 4)
		f.release(r)
	case 34: // f64x2.replace_lane
		f.fpinned = f.fpinned.add(x)
		sx := f.materializeF(s)
		r := f.allocReg(0)
		f.a.MovXmmToGpr(r, sx, true)
		f.releaseF(sx)
		f.fpinned = f.fpinned.remove(x)
		f.emitPinsrLane(x, r, lane, 8)
		f.release(r)
	}
	f.pushVReg(x)
}

func (f *fn) simdMemAddr(memoryIndex uint32, off uint64, size int) (base, ea Reg, disp int32, baseOwned, eaOwned bool) {
	if f.usesIndexedMemory(memoryIndex) {
		base, ea, disp = f.indexedMemAddr(memoryIndex, off, size)
		f.pinned = f.pinned.add(base).add(ea)
		return base, ea, disp, true, true
	}
	if f.memoryAddr64(0) {
		ea, eaOwned, _, disp = f.memAddr64(off, size)
		return RBX, ea, disp, false, eaOwned
	}
	ea, eaOwned, _, disp = f.memAddr(uint32(off), size, true, 0)
	return RBX, ea, disp, false, eaOwned
}

func (f *fn) releaseSIMDMemAddr(base, ea Reg, baseOwned, eaOwned bool) {
	if baseOwned {
		f.pinned = f.pinned.remove(base).remove(ea)
		f.release(base)
	}
	if eaOwned {
		f.release(ea)
	}
}

func (f *fn) v128Load(r *wasm.Reader) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	if handled, err := f.trySIMDLoadExtract(r, memoryIndex, off); handled || err != nil {
		return err
	}

	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, 16)
	x := f.allocFReg(0)
	f.mov128LoadIdx(x, base, ea, disp)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	f.pushVReg(x)
	return nil
}

func (f *fn) v128LoadExtend(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, 8)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, 8, false, true)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	x := f.allocFReg(0)
	f.a.MovGprToXmm(x, t, true)
	f.release(t)

	switch sub {
	case 1: // v128.load8x8_s
		opVPunpcklbw.emit(f, x, x, x)
		opVPsrawImm.emit(f, x, x, 8)
	case 2: // v128.load8x8_u
		z := f.allocFReg(maskOf(x))
		opVPxor.emit(f, z, z, z)
		opVPunpcklbw.emit(f, x, x, z)
		f.releaseF(z)
	case 3: // v128.load16x4_s
		opVPunpcklwd.emit(f, x, x, x)
		opVPsradImm.emit(f, x, x, 16)
	case 4: // v128.load16x4_u
		z := f.allocFReg(maskOf(x))
		opVPxor.emit(f, z, z, z)
		opVPunpcklwd.emit(f, x, x, z)
		f.releaseF(z)
	case 5: // v128.load32x2_s
		z := f.allocFReg(maskOf(x))
		opVPxor.emit(f, z, z, z)
		sign := f.allocFReg(maskOf(x, z))
		opVPcmpgtd.emit(f, sign, z, x)
		opVPunpckldq.emit(f, x, x, sign)
		f.releaseF(sign)
		f.releaseF(z)
	case 6: // v128.load32x2_u
		z := f.allocFReg(maskOf(x))
		opVPxor.emit(f, z, z, z)
		opVPunpckldq.emit(f, x, x, z)
		f.releaseF(z)
	default:
		panic("amd64: invalid SIMD load-extend opcode")
	}
	f.pushVReg(x)
	return nil
}

func simdLoadSplatSize(sub uint32) int {
	switch sub {
	case 7:
		return 1
	case 8:
		return 2
	case 9:
		return 4
	case 10:
		return 8
	}
	panic("amd64: invalid SIMD load-splat opcode")
}

func (f *fn) v128LoadSplat(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := simdLoadSplatSize(sub)
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	x := f.v128SplatScalar(t, size)
	f.release(t)
	f.pushVReg(x)
	return nil
}

func simdLoadZeroSize(sub uint32) int {
	switch sub {
	case 92:
		return 4
	case 93:
		return 8
	}
	panic("amd64: invalid SIMD load-zero opcode")
}

func (f *fn) v128LoadZero(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	size := simdLoadZeroSize(sub)
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	x := f.allocFReg(0)
	f.a.MovGprToXmm(x, t, size == 8)
	f.release(t)
	f.pushVReg(x)
	return nil
}

func (f *fn) v128Store(r *wasm.Reader) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	f.materializePendingLoads()
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	load, reuseAddress := f.inspectSIMDStoreLoadAddress(r, memoryIndex, off)
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, 16)
	f.mov128StoreIdx(base, ea, x, disp)
	f.fpinned = f.fpinned.remove(x)
	f.releaseF(x)
	var loadErr error
	if reuseAddress {
		loadErr = f.emitSIMDStoreLoadAddress(r, load, base, ea, disp)
	}
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	return loadErr
}

func simdLaneMemSize(sub uint32) int {
	switch sub {
	case 84, 88:
		return 1
	case 85, 89:
		return 2
	case 86, 90:
		return 4
	case 87, 91:
		return 8
	}
	panic("amd64: invalid SIMD lane memory opcode")
}

func (f *fn) v128LoadLane(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	lane, err := r.Byte()
	if err != nil {
		return err
	}
	size := simdLaneMemSize(sub)

	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	f.a.LoadIdx(t, base, ea, disp, size, false, size == 8)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	f.fpinned = f.fpinned.remove(x)
	switch size {
	case 1:
		f.emitPinsrLane(x, t, lane, 1)
	case 2:
		f.a.Pinsrw(x, t, lane)
	case 4:
		f.emitPinsrLane(x, t, lane, 4)
	case 8:
		f.emitPinsrLane(x, t, lane, 8)
	}
	f.release(t)
	f.pushVReg(x)
	return nil
}

func (f *fn) v128StoreLane(r *wasm.Reader, sub uint32) error {
	memoryIndex, off, err := f.readMemArg(r)
	if err != nil {
		return err
	}
	lane, err := r.Byte()
	if err != nil {
		return err
	}
	size := simdLaneMemSize(sub)

	f.materializePendingLoads()
	v := f.popValue()
	x := f.materializeV128(v)
	f.fpinned = f.fpinned.add(x)
	base, ea, disp, baseOwned, eaOwned := f.simdMemAddr(memoryIndex, off, size)
	t := f.allocReg(maskOf(base, ea))
	switch size {
	case 1:
		f.emitPextrLane(t, x, lane, 1)
	case 2:
		f.a.Pextrw(t, x, lane)
	case 4:
		f.emitPextrLane(t, x, lane, 4)
	case 8:
		f.emitPextrLane(t, x, lane, 8)
	}
	f.a.StoreIdx(base, ea, t, disp, size)
	f.release(t)
	f.fpinned = f.fpinned.remove(x)
	f.releaseSIMDMemAddr(base, ea, baseOwned, eaOwned)
	f.releaseF(x)
	return nil
}

func (f *fn) emitFD(r *wasm.Reader) error {
	// Protect any spilled operand slots that multi-operand SIMD ops pop off f.s
	// before materializing, so spillF cannot overwrite an unread sibling slot.
	oldFloor := f.spillFloor
	if cur := f.curSpillSlot(); cur > f.spillFloor {
		f.spillFloor = cur
	}
	defer func() { f.spillFloor = oldFloor }()
	sub, err := r.U32()
	if err != nil {
		return err
	}
	switch sub {
	case 0: // v128.load
		return f.v128Load(r)
	case 1, 2, 3, 4, 5, 6: // v128.load{8x8,16x4,32x2}_{s,u}
		return f.v128LoadExtend(r, sub)
	case 7, 8, 9, 10: // v128.load{8,16,32,64}_splat
		return f.v128LoadSplat(r, sub)
	case 11: // v128.store
		return f.v128Store(r)
	case 92, 93: // v128.load{32,64}_zero
		return f.v128LoadZero(r, sub)
	case 84, 85, 86, 87: // v128.load{8,16,32,64}_lane
		return f.v128LoadLane(r, sub)
	case 88, 89, 90, 91: // v128.store{8,16,32,64}_lane
		return f.v128StoreLane(r, sub)
	case 12: // v128.const
		var b [16]byte
		for i := range b {
			v, err := r.Byte()
			if err != nil {
				return err
			}
			b[i] = v
		}
		f.v128Const(binary.LittleEndian.Uint64(b[0:8]), binary.LittleEndian.Uint64(b[8:16]))
	case 13: // i8x16.shuffle
		var lanes [16]byte
		for i := range lanes {
			lane, err := r.Byte()
			if err != nil {
				return err
			}
			if lane >= 32 {
				return fmt.Errorf("amd64: invalid i8x16.shuffle lane %d", lane)
			}
			lanes[i] = lane
		}
		f.i8x16Shuffle(r, lanes)
	case 14: // i8x16.swizzle
		f.i8x16Swizzle()
	case 256: // i8x16.relaxed_swizzle: deterministic raw PSHUFB semantics.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, opVPshufb)
	case 257: // i32x4.relaxed_trunc_f32x4_s: conservative saturating choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128I32x4TruncSat(false, true)
	case 258: // i32x4.relaxed_trunc_f32x4_u: conservative saturating choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128I32x4TruncSat(false, false)
	case 259: // i32x4.relaxed_trunc_f64x2_s_zero: conservative saturating choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128I32x4TruncSat(true, true)
	case 260: // i32x4.relaxed_trunc_f64x2_u_zero: conservative saturating choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128I32x4TruncSat(true, false)
	case 261: // f32x4.relaxed_madd: deterministic MULPS + ADDPS choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(false, false)
	case 262: // f32x4.relaxed_nmadd: deterministic MULPS then subtract from addend.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(false, true)
	case 263: // f64x2.relaxed_madd: deterministic MULPD + ADDPD choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(true, false)
	case 264: // f64x2.relaxed_nmadd: deterministic MULPD then subtract from addend.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128RelaxedMadd(true, true)
	case 265, 266, 267, 268: // relaxed_laneselect: deterministic bitselect choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bitselect()
	case 269: // f32x4.relaxed_min: deterministic native MINPS choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, simdFloatBinary(0x5d, false, false))
	case 270: // f32x4.relaxed_max: deterministic native MAXPS choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, simdFloatBinary(0x5f, false, false))
	case 271: // f64x2.relaxed_min: deterministic native MINPD choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, simdFloatBinary(0x5d, true, false))
	case 272: // f64x2.relaxed_max: deterministic native MAXPD choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, simdFloatBinary(0x5f, true, false))
	case 273: // i16x8.relaxed_q15mulr_s: deterministic raw PMULHRSW choice.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.v128Bin(r, opVPmulhrsw)
	case 274: // i16x8.relaxed_dot_i8x16_i7x16_s: deterministic signed scalar dot with i16 saturation.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.i16x8RelaxedDotI8x16I7x16S()
	case 275: // i32x4.relaxed_dot_i8x16_i7x16_add_s: deterministic signed scalar dot-add.
		if buildfeatures.RelaxedSIMD == 0 {
			return fmt.Errorf("relaxed-simd is disabled in this build")
		}
		f.i32x4RelaxedDotI8x16I7x16AddS()
	case 15, 16, 17, 18, 19, 20: // splat
		f.v128Splat(sub)
	case 21, 22, 24, 25, 27, 29, 31, 33: // extract_lane
		lane, err := r.Byte()
		if err != nil {
			return err
		}
		f.v128ExtractLane(sub, lane)
	case 23, 26, 28, 30, 32, 34: // replace_lane
		lane, err := r.Byte()
		if err != nil {
			return err
		}
		f.v128ReplaceLane(sub, lane)
	case 35: // i8x16.eq
		f.v128Bin(r, opVPcmpeqb)
	case 36: // i8x16.ne
		f.v128BinNot(opVPcmpeqb)
	case 37: // i8x16.lt_s
		f.v128SignedCmp(opVPcmpgtb, true, false)
	case 38: // i8x16.lt_u
		f.v128UnsignedCmp(opVPmaxub, opVPcmpeqb, true)
	case 39: // i8x16.gt_s
		f.v128Bin(r, opVPcmpgtb)
	case 40: // i8x16.gt_u
		f.v128UnsignedCmp(opVPminub, opVPcmpeqb, true)
	case 41: // i8x16.le_s
		f.v128SignedCmp(opVPcmpgtb, false, true)
	case 42: // i8x16.le_u
		f.v128UnsignedCmp(opVPminub, opVPcmpeqb, false)
	case 43: // i8x16.ge_s
		f.v128SignedCmp(opVPcmpgtb, true, true)
	case 44: // i8x16.ge_u
		f.v128UnsignedCmp(opVPmaxub, opVPcmpeqb, false)
	case 45: // i16x8.eq
		f.v128Bin(r, opVPcmpeqw)
	case 46: // i16x8.ne
		f.v128BinNot(opVPcmpeqw)
	case 47: // i16x8.lt_s
		f.v128SignedCmp(opVPcmpgtw, true, false)
	case 48: // i16x8.lt_u
		f.v128UnsignedCmp(opVPmaxuw, opVPcmpeqw, true)
	case 49: // i16x8.gt_s
		f.v128Bin(r, opVPcmpgtw)
	case 50: // i16x8.gt_u
		f.v128UnsignedCmp(opVPminuw, opVPcmpeqw, true)
	case 51: // i16x8.le_s
		f.v128SignedCmp(opVPcmpgtw, false, true)
	case 52: // i16x8.le_u
		f.v128UnsignedCmp(opVPminuw, opVPcmpeqw, false)
	case 53: // i16x8.ge_s
		f.v128SignedCmp(opVPcmpgtw, true, true)
	case 54: // i16x8.ge_u
		f.v128UnsignedCmp(opVPmaxuw, opVPcmpeqw, false)
	case 55: // i32x4.eq
		f.v128Bin(r, opVPcmpeqd)
	case 56: // i32x4.ne
		f.v128BinNot(opVPcmpeqd)
	case 57: // i32x4.lt_s
		f.v128SignedCmp(opVPcmpgtd, true, false)
	case 58: // i32x4.lt_u
		f.v128UnsignedCmp(opVPmaxud, opVPcmpeqd, true)
	case 59: // i32x4.gt_s
		f.v128Bin(r, opVPcmpgtd)
	case 60: // i32x4.gt_u
		f.v128UnsignedCmp(opVPminud, opVPcmpeqd, true)
	case 61: // i32x4.le_s
		f.v128SignedCmp(opVPcmpgtd, false, true)
	case 62: // i32x4.le_u
		f.v128UnsignedCmp(opVPminud, opVPcmpeqd, false)
	case 63: // i32x4.ge_s
		f.v128SignedCmp(opVPcmpgtd, true, true)
	case 64: // i32x4.ge_u
		f.v128UnsignedCmp(opVPmaxud, opVPcmpeqd, false)
	case 65: // f32x4.eq
		f.v128FCmp(r, false, vfcmpEqOQ)
	case 66: // f32x4.ne
		f.v128FCmp(r, false, vfcmpNeqUQ)
	case 67: // f32x4.lt
		f.v128FCmp(r, false, vfcmpLtOQ)
	case 68: // f32x4.gt
		f.v128FCmp(r, false, vfcmpGtOQ)
	case 69: // f32x4.le
		f.v128FCmp(r, false, vfcmpLeOQ)
	case 70: // f32x4.ge
		f.v128FCmp(r, false, vfcmpGeOQ)
	case 71: // f64x2.eq
		f.v128FCmp(r, true, vfcmpEqOQ)
	case 72: // f64x2.ne
		f.v128FCmp(r, true, vfcmpNeqUQ)
	case 73: // f64x2.lt
		f.v128FCmp(r, true, vfcmpLtOQ)
	case 74: // f64x2.gt
		f.v128FCmp(r, true, vfcmpGtOQ)
	case 75: // f64x2.le
		f.v128FCmp(r, true, vfcmpLeOQ)
	case 76: // f64x2.ge
		f.v128FCmp(r, true, vfcmpGeOQ)
	case 101: // i8x16.narrow_i16x8_s
		f.v128Bin(r, opVPpacksswb)
	case 102: // i8x16.narrow_i16x8_u
		f.v128Bin(r, opVPpackuswb)
	case 103: // f32x4.ceil
		f.v128FloatRound(false, roundCeil)
	case 104: // f32x4.floor
		f.v128FloatRound(false, roundFloor)
	case 105: // f32x4.trunc
		f.v128FloatRound(false, roundTrunc)
	case 106: // f32x4.nearest
		f.v128FloatRound(false, roundNearest)
	case 107: // i8x16.shl
		f.i8x16Shift(opVPsllw, i8ShiftShl)
	case 108: // i8x16.shr_s
		f.i8x16Shift(opVPsraw, i8ShiftShrS)
	case 109: // i8x16.shr_u
		f.i8x16Shift(opVPsrlw, i8ShiftShrU)
	case 110: // i8x16.add
		f.v128Bin(r, opVPaddb)
	case 111: // i8x16.add_sat_s
		f.v128Bin(r, opVPaddsb)
	case 112: // i8x16.add_sat_u
		f.v128Bin(r, opVPaddusb)
	case 113: // i8x16.sub
		f.v128Bin(r, opVPsubb)
	case 114: // i8x16.sub_sat_s
		f.v128Bin(r, opVPsubsb)
	case 115: // i8x16.sub_sat_u
		f.v128Bin(r, opVPsubusb)
	case 116: // f64x2.ceil
		f.v128FloatRound(true, roundCeil)
	case 117: // f64x2.floor
		f.v128FloatRound(true, roundFloor)
	case 118: // i8x16.min_s
		f.v128Bin(r, opVPminsb)
	case 119: // i8x16.min_u
		f.v128Bin(r, opVPminub)
	case 120: // i8x16.max_s
		f.v128Bin(r, opVPmaxsb)
	case 121: // i8x16.max_u
		f.v128Bin(r, opVPmaxub)
	case 122: // f64x2.trunc
		f.v128FloatRound(true, roundTrunc)
	case 123: // i8x16.avgr_u
		f.v128Bin(r, opVPavgb)
	case 124: // i16x8.extadd_pairwise_i8x16_s
		f.i16x8ExtaddPairwiseI8x16(true)
	case 125: // i16x8.extadd_pairwise_i8x16_u
		f.i16x8ExtaddPairwiseI8x16(false)
	case 126: // i32x4.extadd_pairwise_i16x8_s
		f.i32x4ExtaddPairwiseI16x8(true)
	case 127: // i32x4.extadd_pairwise_i16x8_u
		f.i32x4ExtaddPairwiseI16x8(false)
	case 130: // i16x8.q15mulr_sat_s
		f.i16x8Q15mulrSatS()
	case 133: // i16x8.narrow_i32x4_s
		f.v128Bin(r, opVPpackssdw)
	case 134: // i16x8.narrow_i32x4_u
		f.v128Bin(r, opVPpackusdw)
	case 135: // i16x8.extend_low_i8x16_s
		f.i16x8ExtendI8x16(true, false)
	case 136: // i16x8.extend_high_i8x16_s
		f.i16x8ExtendI8x16(true, true)
	case 137: // i16x8.extend_low_i8x16_u
		f.i16x8ExtendI8x16(false, false)
	case 138: // i16x8.extend_high_i8x16_u
		f.i16x8ExtendI8x16(false, true)
	case 139: // i16x8.shl
		f.i16x8Shift(opVPsllw, opVPsllwImm)
	case 140: // i16x8.shr_s
		f.i16x8Shift(opVPsraw, opVPsrawImm)
	case 141: // i16x8.shr_u
		f.i16x8Shift(opVPsrlw, opVPsrlwImm)
	case 142: // i16x8.add
		f.v128Bin(r, opVPaddw)
	case 143: // i16x8.add_sat_s
		f.v128Bin(r, opVPaddsw)
	case 144: // i16x8.add_sat_u
		f.v128Bin(r, opVPaddusw)
	case 145: // i16x8.sub
		f.v128Bin(r, opVPsubw)
	case 146: // i16x8.sub_sat_s
		f.v128Bin(r, opVPsubsw)
	case 147: // i16x8.sub_sat_u
		f.v128Bin(r, opVPsubusw)
	case 148: // f64x2.nearest
		f.v128FloatRound(true, roundNearest)
	case 149: // i16x8.mul
		f.v128Bin(r, opVPmullw)
	case 150: // i16x8.min_s
		f.v128Bin(r, opVPminsw)
	case 151: // i16x8.min_u
		f.v128Bin(r, opVPminuw)
	case 152: // i16x8.max_s
		f.v128Bin(r, opVPmaxsw)
	case 153: // i16x8.max_u
		f.v128Bin(r, opVPmaxuw)
	case 155: // i16x8.avgr_u
		f.v128Bin(r, opVPavgw)
	case 156: // i16x8.extmul_low_i8x16_s
		f.i16x8ExtmulI8x16(true, false)
	case 157: // i16x8.extmul_high_i8x16_s
		f.i16x8ExtmulI8x16(true, true)
	case 158: // i16x8.extmul_low_i8x16_u
		f.i16x8ExtmulI8x16(false, false)
	case 159: // i16x8.extmul_high_i8x16_u
		f.i16x8ExtmulI8x16(false, true)
	case 167: // i32x4.extend_low_i16x8_s
		f.i32x4ExtendI16x8(true, false)
	case 168: // i32x4.extend_high_i16x8_s
		f.i32x4ExtendI16x8(true, true)
	case 169: // i32x4.extend_low_i16x8_u
		f.i32x4ExtendI16x8(false, false)
	case 170: // i32x4.extend_high_i16x8_u
		f.i32x4ExtendI16x8(false, true)
	case 171: // i32x4.shl
		f.i32x4Shift(opVPslld, opVPslldImm)
	case 172: // i32x4.shr_s
		f.i32x4Shift(opVPsrad, opVPsradImm)
	case 173: // i32x4.shr_u
		f.i32x4ShrU(r)
	case 199: // i64x2.extend_low_i32x4_s
		f.i64x2ExtendI32x4(true, false)
	case 200: // i64x2.extend_high_i32x4_s
		f.i64x2ExtendI32x4(true, true)
	case 201: // i64x2.extend_low_i32x4_u
		f.i64x2ExtendI32x4(false, false)
	case 202: // i64x2.extend_high_i32x4_u
		f.i64x2ExtendI32x4(false, true)
	case 203: // i64x2.shl
		f.i64x2Shift(opVPsllq, opVPsllqImm)
	case 204: // i64x2.shr_s
		f.i64x2ShrS()
	case 205: // i64x2.shr_u
		f.i64x2Shift(opVPsrlq, opVPsrlqImm)
	case 174: // i32x4.add
		f.v128BinMem(r, opVPaddd)
	case 177: // i32x4.sub
		f.v128Bin(r, opVPsubd)
	case 181: // i32x4.mul
		f.v128Bin(r, opVPmulld)
	case 182: // i32x4.min_s
		f.v128Bin(r, opVPminsd)
	case 183: // i32x4.min_u
		f.v128Bin(r, opVPminud)
	case 184: // i32x4.max_s
		f.v128Bin(r, opVPmaxsd)
	case 185: // i32x4.max_u
		f.v128Bin(r, opVPmaxud)
	case 186: // i32x4.dot_i16x8_s
		f.v128Bin(r, opVPmaddwd)
	case 188: // i32x4.extmul_low_i16x8_s
		f.i32x4ExtmulI16x8(true, false)
	case 189: // i32x4.extmul_high_i16x8_s
		f.i32x4ExtmulI16x8(true, true)
	case 190: // i32x4.extmul_low_i16x8_u
		f.i32x4ExtmulI16x8(false, false)
	case 191: // i32x4.extmul_high_i16x8_u
		f.i32x4ExtmulI16x8(false, true)
	case 206: // i64x2.add
		f.v128Bin(r, opVPaddq)
	case 209: // i64x2.sub
		f.v128Bin(r, opVPsubq)
	case 213: // i64x2.mul
		f.i64x2Mul()
	case 220: // i64x2.extmul_low_i32x4_s
		f.i64x2ExtmulI32x4(true, false)
	case 221: // i64x2.extmul_high_i32x4_s
		f.i64x2ExtmulI32x4(true, true)
	case 222: // i64x2.extmul_low_i32x4_u
		f.i64x2ExtmulI32x4(false, false)
	case 223: // i64x2.extmul_high_i32x4_u
		f.i64x2ExtmulI32x4(false, true)
	case 214: // i64x2.eq
		f.v128Bin(r, opVPcmpeqq)
	case 215: // i64x2.ne
		f.v128BinNot(opVPcmpeqq)
	case 216: // i64x2.lt_s
		f.i64x2SignedCmp(condL)
	case 217: // i64x2.gt_s
		f.i64x2SignedCmp(condG)
	case 218: // i64x2.le_s
		f.i64x2SignedCmp(condLE)
	case 219: // i64x2.ge_s
		f.i64x2SignedCmp(condGE)
	case 224: // f32x4.abs
		f.v128FloatSignOp(false, true, 0x54)
	case 225: // f32x4.neg
		f.v128FloatSignOp(false, false, 0x57)
	case 227: // f32x4.sqrt
		f.v128Unary(0x51)
	case 228: // f32x4.add
		f.v128Bin(r, simdFloatBinary(0x58, false, false))
	case 229: // f32x4.sub
		f.v128Bin(r, simdFloatBinary(0x5c, false, false))
	case 230: // f32x4.mul
		f.v128Bin(r, simdFloatBinary(0x59, false, false))
	case 231: // f32x4.div
		f.v128Bin(r, simdFloatBinary(0x5e, false, false))
	case 232: // f32x4.min
		f.v128FloatMinMax(false, false)
	case 233: // f32x4.max
		f.v128FloatMinMax(false, true)
	case 234: // f32x4.pmin: deterministic pseudo-min with first operand winning equal/NaN-second lanes.
		f.v128Bin(r, simdFloatBinary(0x5d, false, true))
	case 235: // f32x4.pmax: deterministic pseudo-max with first operand winning equal/NaN-second lanes.
		f.v128Bin(r, simdFloatBinary(0x5f, false, true))
	case 236: // f64x2.abs
		f.v128FloatSignOp(true, true, 0x54)
	case 237: // f64x2.neg
		f.v128FloatSignOp(true, false, 0x57)
	case 239: // f64x2.sqrt
		f.v128Unary(0x51 | 1<<8)
	case 240: // f64x2.add
		f.v128Bin(r, simdFloatBinary(0x58, true, false))
	case 241: // f64x2.sub
		f.v128Bin(r, simdFloatBinary(0x5c, true, false))
	case 242: // f64x2.mul
		f.v128Bin(r, simdFloatBinary(0x59, true, false))
	case 243: // f64x2.div
		f.v128Bin(r, simdFloatBinary(0x5e, true, false))
	case 244: // f64x2.min
		f.v128FloatMinMax(true, false)
	case 245: // f64x2.max
		f.v128FloatMinMax(true, true)
	case 246: // f64x2.pmin: deterministic pseudo-min with first operand winning equal/NaN-second lanes.
		f.v128Bin(r, simdFloatBinary(0x5d, true, true))
	case 247: // f64x2.pmax: deterministic pseudo-max with first operand winning equal/NaN-second lanes.
		f.v128Bin(r, simdFloatBinary(0x5f, true, true))
	case 248: // i32x4.trunc_sat_f32x4_s
		f.v128I32x4TruncSat(false, true)
	case 249: // i32x4.trunc_sat_f32x4_u
		f.v128I32x4TruncSat(false, false)
	case 250: // f32x4.convert_i32x4_s
		f.v128I32x4ConvertToFloat(false, true)
	case 251: // f32x4.convert_i32x4_u
		f.v128I32x4ConvertToFloat(false, false)
	case 252: // i32x4.trunc_sat_f64x2_s_zero
		f.v128I32x4TruncSat(true, true)
	case 253: // i32x4.trunc_sat_f64x2_u_zero
		f.v128I32x4TruncSat(true, false)
	case 254: // f64x2.convert_low_i32x4_s
		f.v128I32x4ConvertToFloat(true, true)
	case 255: // f64x2.convert_low_i32x4_u
		f.v128I32x4ConvertToFloat(true, false)
	case 83: // v128.any_true
		f.v128AnyTrue()
	case 94: // f32x4.demote_f64x2_zero
		f.v128DemoteF64x2Zero()
	case 95: // f64x2.promote_low_f32x4
		f.v128PromoteLowF32x4()
	case 99: // i8x16.all_true
		f.i8x16AllTrue()
	case 100: // i8x16.bitmask
		f.i8x16Bitmask()
	case 131: // i16x8.all_true
		f.i16x8AllTrue()
	case 132: // i16x8.bitmask
		f.i16x8Bitmask()
	case 163: // i32x4.all_true
		f.i32x4AllTrue()
	case 164: // i32x4.bitmask
		f.i32x4Bitmask()
	case 195: // i64x2.all_true
		f.i64x2AllTrue()
	case 196: // i64x2.bitmask
		f.i64x2Bitmask()
	case 96: // i8x16.abs
		f.v128Unary(opVPabsb)
	case 97: // i8x16.neg
		f.v128IntegerNeg(opVPsubb)
	case 98: // i8x16.popcnt
		f.i8x16Popcnt()
	case 128: // i16x8.abs
		f.v128Unary(opVPabsw)
	case 129: // i16x8.neg
		f.v128IntegerNeg(opVPsubw)
	case 160: // i32x4.abs
		f.v128Unary(opVPabsd)
	case 161: // i32x4.neg
		f.v128IntegerNeg(opVPsubd)
	case 192: // i64x2.abs
		f.i64x2Abs()
	case 193: // i64x2.neg
		f.v128IntegerNeg(opVPsubq)
	case 77: // v128.not
		if f.tryV128NotAnd(r) {
			break
		}
		f.v128UnaryNot()
	case 78: // v128.and
		if f.tryV128AndAnyTrue(r) {
			break
		}
		if buildfeatures.SIMD != 0 && f.opt(optAVX512Ternary) && f.tryV128BooleanTernary(r, 78) {
			break
		}
		f.v128BinMem(r, opVPand)
	case 79: // v128.andnot (a & ~b). VPANDN(dst, s1, s2) = ~s1 & s2, so
		// VPANDN(dst, b, a) = ~b & a = the Wasm result in one instruction.
		b := f.popValue()
		a := f.popValue()
		sa, oa := f.operandRegV128(a)
		f.fpinned = f.fpinned.add(sa)
		sb, ob := f.operandRegV128(b)
		f.fpinned = f.fpinned.remove(sa)
		dst := f.allocFReg(maskOf(sa, sb))
		opVPandn.emit(f, dst, sb, sa)
		if oa {
			f.releaseF(sa)
		}
		if ob {
			f.releaseF(sb)
		}
		f.pushVReg(dst)
	case 80: // v128.or
		if buildfeatures.SIMD != 0 && f.opt(optAVX512Ternary) && f.tryV128BooleanTernary(r, 80) {
			break
		}
		f.v128BinMem(r, opVPor)
	case 81: // v128.xor
		if buildfeatures.SIMD != 0 && f.opt(optAVX512Ternary) && f.tryV128BooleanTernary(r, 81) {
			break
		}
		f.v128BinMem(r, opVPxor)
	case 82: // v128.bitselect: (a & mask) | (b & ~mask)
		f.v128Bitselect()
	default:
		return fmt.Errorf("amd64: unsupported 0xFD opcode %d", sub)
	}
	return nil
}
