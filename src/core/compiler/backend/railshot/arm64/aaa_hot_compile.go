// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

func (sc *scratch) finishStackFunction() {
	_, reserved := sc.stack.nodeMemory()
	if reserved > sc.nodeScratchPeak {
		sc.nodeScratchPeak = reserved
	}
	limit := sc.retainedNodeLimit()
	if reserved <= limit {
		return
	}
	sc.resetOperandScratch()
	sc.nodeScratchDiscarded += sc.stack.finishFunctionWithLimit(limit)
}

func (sc *scratch) retainedNodeLimit() uint64 {
	if sc.nodeRetainedLimit != 0 {
		return uint64(sc.nodeRetainedLimit)
	}
	return shared.MaxRetainedStackArenaBytes
}

// finishStackWorker releases worker-owned node chunks after emission. Module
// finalization needs only the emitted code and metadata.
// A process may retain one pointer-free 6 KiB initial chunk; worker-retained
// resource counters exclude that fixed cache.
func (sc *scratch) finishStackWorker() {
	sc.scalar.FinishWorker()

	sc.resetOperandScratch()
	_, retained := sc.stack.nodeMemory()
	sc.nodeScratchDiscarded += retained
	clear(sc.stack.coldValues()[:cap(sc.stack.coldValues())])
	sc.stack.cacheInitialChunk()
	sc.stack.first = nil
	sc.stack.head = nil
	sc.stack.cur = 0
	sc.stack.mappedArena().close()
	sc.stack.sidecar = nil
	if sc.trapArena != nil {
		sc.trapSites[trapMemOOB] = nil
		sc.trapArena.close()
		sc.trapArena = nil
	}
}

func directPreparedMarked(bits []uint64, bit int) bool {
	return bit >= 0 && bit>>6 < len(bits) && bits[bit>>6]&(uint64(1)<<uint(bit&63)) != 0
}

func immutablePreparedTableTargets(m *wasm.Module, table immutableTableHint) ([]uint64, bool) {
	if !table.local || len(m.Tables) != 1 {
		return nil, false
	}
	targets := make([]uint64, (len(m.Code)+63)/64)
	addExpr := func(expr wasm.Expr) bool {
		e, err := wasm.ParseElementExpr(expr)
		if err != nil || e.HasGlobal {
			return false
		}
		if e.Null {
			return true
		}
		local := int(e.FuncIndex) - m.ImportedFuncCount()
		if local < 0 || local >= len(m.Code) {
			return false
		}
		targets[local>>6] |= uint64(1) << uint(local&63)
		return true
	}
	if m.Tables[0].Init != nil && !addExpr(*m.Tables[0].Init) {
		return nil, false
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue
		}
		if e.Mode.Table != 0 {
			return nil, false
		}
		switch e.Kind.Kind {
		case wasm.ElemFuncs:
			for _, idx := range e.Kind.Funcs {
				local := int(idx) - m.ImportedFuncCount()
				if local < 0 || local >= len(m.Code) {
					return nil, false
				}
				targets[local>>6] |= uint64(1) << uint(local&63)
			}
		case wasm.ElemFuncExprs, wasm.ElemTypedExprs:
			for _, expr := range e.Kind.Exprs {
				if !addExpr(expr) {
					return nil, false
				}
			}
		default:
			return nil, false
		}
	}
	return targets, true
}

type immutablePreparedIndex struct {
	valid      bool
	monoTarget map[uint64]int
	keyTargets map[uint64][]int
	c8         [256]uint32
	c16        map[uint16]uint32
	c32        map[uint32]uint32
}

func buildImmutablePreparedIndex(m *wasm.Module, targets []uint64) *immutablePreparedIndex {
	if len(targets) == 0 {
		return nil
	}
	imported := m.ImportedFuncCount()
	idx := &immutablePreparedIndex{
		valid:      true,
		monoTarget: make(map[uint64]int),
		keyTargets: make(map[uint64][]int),
		c16:        make(map[uint16]uint32),
		c32:        make(map[uint32]uint32),
	}
	for wi, word := range targets {
		for word != 0 {
			bit := bits.TrailingZeros64(word)
			word &= word - 1
			local := wi*64 + bit
			if local >= len(m.Code) {
				continue
			}
			declared, valid := m.FuncTypeIndex(uint32(imported + local))
			if !valid {
				idx.valid = false
				return idx
			}
			candidate, valid := m.StructuralTypeKeyChecked(declared.Index)
			if !valid {
				idx.valid = false
				return idx
			}
			if prev, exists := idx.monoTarget[candidate]; !exists {
				idx.monoTarget[candidate] = local
				idx.c8[candidate&0xff]++
				idx.c16[uint16(candidate)]++
				idx.c32[uint32(candidate)]++
			} else if prev != local {
				idx.monoTarget[candidate] = -1
			}
			idx.keyTargets[candidate] = append(idx.keyTargets[candidate], local)
		}
	}
	return idx
}

// immutablePreparedTableTypePreservesPins proves that every possible non-null
// target accepted by one call_indirect signature uses the caller-pin-preserving
// internal ABI. Targets of other table signatures cannot pass the ordinary
// dynamic type check and therefore do not constrain this call site.
func immutablePreparedTableTypePreservesPins(m *wasm.Module, targets []uint64, idx *immutablePreparedIndex, hints []funcHints, typeIdx uint32) bool {
	if targets == nil {
		return false
	}
	key, ok := m.StructuralTypeKeyChecked(typeIdx)
	if !ok {
		return false
	}
	accepted := []uint64{key}
	if target, subtype := m.TypeSubType(typeIdx); subtype && !target.Final {
		subtypes, _ := m.FunctionSubtypeTypeIndexes(typeIdx)
		for _, subtypeIdx := range subtypes {
			if candidate, valid := m.StructuralTypeKeyChecked(subtypeIdx); valid && candidate != key {
				accepted = append(accepted, candidate)
			}
		}
	}
	if idx != nil {
		if !idx.valid {
			return false
		}
		for _, acceptedKey := range accepted {
			for _, target := range idx.keyTargets[acceptedKey] {
				if target < len(hints) && !hints[target].flags.has(hintPreservesCallerPins) {
					return false
				}
			}
		}
		return true
	}
	for target := range hints {
		if !directPreparedMarked(targets, target) {
			continue
		}
		declared, valid := m.FuncTypeIndex(uint32(m.ImportedFuncCount() + target))
		if !valid {
			return false
		}
		candidate, valid := m.StructuralTypeKeyChecked(declared.Index)
		if !valid {
			return false
		}
		for _, acceptedKey := range accepted {
			if candidate == acceptedKey && !hints[target].flags.has(hintPreservesCallerPins) {
				return false
			}
		}
	}
	return true
}

func (f *fn) localOff(i int) int32 { return int32(f.frameHeaderBytes() + 8*int(f.localSlot[i])) }

// allLocalsRegisterHomed reports whether every local lives in a register for the
// whole activation (never uses its reserved frame slot). Only meaningful for
// call-free functions, where locals never leave their registers.
func (f *fn) allLocalsRegisterHomed() bool {
	if len(f.locals) < f.nLocals {
		return false
	}
	for i := 0; i < f.nLocals; i++ {
		if f.localType[i] == mtV128 || f.locals[i].reg == regNone {
			return false
		}
	}
	return true
}

// immutableLocalTableTarget returns the sole local function stored in table 0,
// or -1 when entries may name different functions (or use expression forms the
// narrow specialization does not prove). The immutable-table preconditions are
// checked by computeImmutableTableHint before this helper is used.
func immutableLocalTableTarget(m *wasm.Module) int {
	target := -1
	// A table initializer prefills every slot with its default element, so that
	// target is also a possible non-null entry (active elements below override
	// individual slots). Fold it into the monomorphic set; a non-ref.func/-ref.null
	// initializer we cannot prove disqualifies the direct-call specialization.
	if len(m.Tables) == 1 && m.Tables[0].Init != nil {
		ee, err := wasm.ParseElementExpr(*m.Tables[0].Init)
		if err != nil || ee.HasGlobal {
			return -1
		}
		if !ee.Null {
			local := int(ee.FuncIndex) - m.ImportedFuncCount()
			if local < 0 || local >= len(m.Code) {
				return -1
			}
			target = local
		}
	}
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue
		}
		if e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
			return -1
		}
		for _, idx := range e.Kind.Funcs {
			local := int(idx) - m.ImportedFuncCount()
			if local < 0 || local >= len(m.Code) {
				return -1
			}
			if target < 0 {
				target = local
			} else if target != local {
				return -1
			}
		}
	}
	return target
}

func moduleExportsTable(m *wasm.Module) bool {
	for i := range m.Exports {
		if m.Exports[i].Index.Kind == wasm.ExternTable {
			return true
		}
	}
	return false
}

func immutableLocalTableTypeWithPolicy(m *wasm.Module, policy CodegenPolicy) (uint64, bool) {
	if !policy.EnabledOption(optImmutableTableType) || len(m.Tables) != 1 || m.Tables[0].Init != nil {
		return 0, false
	}
	var want uint64
	found := false
	for i := range m.Elements {
		e := &m.Elements[i]
		if e.Mode.Kind != wasm.ElemActive {
			continue // cannot reach the table without table.init, already excluded
		}
		if e.Mode.Table != 0 || e.Kind.Kind != wasm.ElemFuncs {
			return 0, false
		}
		for _, idx := range e.Kind.Funcs {
			typeIdx, ok := m.FuncTypeIndex(uint32(idx))
			if !ok {
				return 0, false
			}
			key, ok := m.StructuralTypeKeyChecked(typeIdx.Index)
			if !ok {
				return 0, false
			}
			if !found {
				want, found = key, true
			} else if key != want {
				return 0, false
			}
		}
	}
	return want, found
}

func (f *fn) appendReturnSite(site int) {
	if site < 0 || site&3 != 0 || site/4 >= 1<<26-1 {
		f.setRepresentationLimit(functionRepresentationReturnSite)
		return
	}
	sc := f.scratchState()
	word := rdWord(f.a.B, site)
	wrWord(f.a.B, site, word&0xfc000000|sc.retSiteHead)
	sc.retSiteHead = uint32(site/4 + 1)
}

func callSafePinPool(pool []Reg) []Reg {
	safe := pool[:0]
	for _, reg := range pool {
		if reg >= X19 && reg <= X25 {
			safe = append(safe, reg)
		}
	}
	return safe
}

// withoutReg returns pool with r removed (order preserved).
func withoutReg(pool []Reg, r Reg) []Reg {
	out := pool[:0]
	for _, p := range pool {
		if p != r {
			out = append(out, p)
		}
	}
	return out
}

// derivePinnedGlobals loads each pinned global's cell pointer into its dedicated
// register, once, in the prologue (linMemReg = linMem must already be set). A no-op when
// no globals are pinned. Every later access reads/writes through the register.
func (f *fn) globalIs64(g int) bool {
	gt, _ := f.globalType(uint32(g))
	return wasm.EqualValType(wasm.GlobalValueType(gt), wasm.I64)
}

func globalRegIsFloat(state Reg) bool { return state != regNone && state&globalRegFloat != 0 }

// prologue: frameless body — pin linMem in linMemReg (moved from X1 per WARP's
// convention), save FP/LR in call-making functions, reserve the frame with one
// `SUB SP,SP,#frameSize`, stash the results ptr in the SP-relative header, load
// params into their register or slot, zero declared locals.
func (f *fn) prologue(localScores []uint32) {
	a := f.a
	if f.makesCalls {
		a.StpPre(FP, LR, SP, -16) // save FP/LR frame record (BL clobbers LR)
		a.AddImm64(FP, SP, 0)     // MOV X29, SP — frame pointer for backtraces
	}
	// Frame reserve: a fixed MOVZ/MOVK X16 + `SUB SP,SP,X16` sequence whose two mov
	// immediates are patched with frameSize after the body (the SUB-imm form is only
	// 12 bits, so we materialize the size in the backend scratch X16 — uniform for
	// any frame size). See CONTRACT §4h option 1.
	f.subRspAt = a.Len()
	if f.smallFrameSlot {
		a.SubImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0) // frame size lo 16 bits; patched after body
		a.Movk64(X16, 0, 1) // frame size hi 16 bits
		a.SubSPReg(X16)     // SUB SP, SP, X16
	}
	a.MovReg64(linMemReg, X1) // linMem → linMemReg (pinned for the whole function)
	if f.trapCellReg != regNone {
		f.ld64(f.trapCellReg, linMemReg, -int32(offTrapCellPtr))
	}
	f.st64(SP, frResultsOff, X3) // results ptr (trap cell ptr lives in basedata)
	f.emitCalleeSavePrologue()
	if f.memSizeReg != regNone {
		// Offset-0 entry: establish the module-wide memBytes cache. Direct wasm→wasm
		// register-ABI calls skip this (the caller's value is valid by construction).
		f.loadMemoryCache()
		if f.memLimitReg != regNone {
			f.a.SubImm64(f.memLimitReg, f.memSizeReg, uint32(f.memLimitExtent))
		}
	}
	f.emitStackFenceCheck(linMemReg, X16)
	f.emitInterruptCheck(false)
	f.entryTrapEnd = a.Len()
	if f.cacheImportDispatch {
		f.ld64(X25, linMemReg, -int32(offImportDispatchPtr))
	}
	if f.cacheNativeImportTarget {
		f.ld64(X24, X25, coreruntime.ImportDispatchCodePtrOffset)
		f.a.AddImm64(X24, X24, coreruntime.NativeScalarLeafRegisterEntryOffset)
	}
	// Copy v128 params through V0 before loading any pinned scalar float params.
	// V0 is only a prologue scratch here; keeping these copies first prevents a
	// future pin-pool change from letting a later v128 copy clobber an already-live
	// scalar param register. X0 is the serArgs base (wrapper-ABI arg 0).
	paramOff := int32(0)
	for i, pt := range f.ft.Params {
		if f.localType[i] == mtV128 {
			if pr, _, ok := f.pinReg(i); ok {
				a.VMovdquLoadDisp(pr, X0, paramOff) // pinned v128 param → its V register
			} else {
				a.VMovdquLoadDisp(0, X0, paramOff)
				a.VMovdquStoreDisp(SP, f.localOff(i), 0)
			}
		}
		paramOff += abiValSize(pt)
	}
	x0ParamOff := int32(-1) // a param pinned in X0 must load LAST: X0 is the args base
	x0ParamI32 := false
	pairParams := f.opt(optEntryParamPairs)
	pendingParam := pendingWrapperParamHome{}
	paramOff = 0
	for i, pt := range f.ft.Params {
		if f.localType[i] != mtV128 {
			if pr, isFloat, ok := f.pinReg(i); ok && !isFloat {
				if pr == X0 {
					x0ParamOff = paramOff
					x0ParamI32 = f.canonicalI32Local(i)
				} else if f.canonicalI32Local(i) {
					f.ld32(pr, X0, paramOff)
					f.stats.peep("entry-i32-param-canonicalize")
				} else {
					f.ld64(pr, X0, paramOff) // pinned int param → its GP register
				}
			} else if ok && isFloat {
				a.FLoadDisp(pr, X0, paramOff, f.localType[i] == mtF64) // pinned float param → V reg
			} else if f.canonicalI32Local(i) {
				if pairParams {
					f.flushWrapperParamHome(pendingParam)
					pendingParam = pendingWrapperParamHome{}
				}
				f.ld32(X16, X0, paramOff)
				f.st64(SP, f.localOff(i), X16)
				f.stats.peep("entry-i32-param-canonicalize")
			} else {
				if pairParams {
					pendingParam = f.queueWrapperParamHome(pendingParam, paramOff, f.localOff(i))
				} else {
					// X16 (backend scratch) is the copy temp: X0 is the serArgs base and
					// must stay live for the remaining param loads (amd64 used RAX here,
					// but on arm64 that role register aliases the args base).
					f.ld64(X16, X0, paramOff)
					f.st64(SP, f.localOff(i), X16)
				}
			}
		}
		paramOff += abiValSize(pt)
	}
	if pairParams {
		f.flushWrapperParamHome(pendingParam)
	}
	if x0ParamOff >= 0 {
		if x0ParamI32 {
			f.ld32(X0, X0, x0ParamOff)
			f.stats.peep("entry-i32-param-canonicalize")
		} else {
			f.ld64(X0, X0, x0ParamOff)
		}
	}
	f.zeroDeclaredLocals(localScores)
	f.derivePinnedGlobals()
	f.deriveModuleGlobals() // offset-0 entry: cells → module-pinned registers
}

func (f *fn) queueWrapperParamHome(p pendingWrapperParamHome, argOff, localOff int32) pendingWrapperParamHome {
	if p.valid && argOff == p.argOff+8 && localOff == p.localOff+8 && p.argOff <= 504 && p.localOff <= 504 {
		f.a.LdpOffset(X16, X17, X0, p.argOff)
		f.a.StpOffset(X16, X17, SP, p.localOff)
		f.stats.peep("entry-param-pair-wrapper")
		return pendingWrapperParamHome{}
	}
	if p.valid {
		f.ld64(X16, X0, p.argOff)
		f.st64(SP, p.localOff, X16)
	}
	return pendingWrapperParamHome{argOff: argOff, localOff: localOff, valid: true}
}

func (f *fn) flushWrapperParamHome(p pendingWrapperParamHome) {
	if p.valid {
		f.ld64(X16, X0, p.argOff)
		f.st64(SP, p.localOff, X16)
	}
}

func (f *fn) queueDeclaredZeroSlot(pending, off int32) int32 {
	if pending >= 0 && off == pending+8 && pending <= 504 {
		f.a.StpOffset(ZR, ZR, SP, pending)
		f.stats.peep("entry-zero-pair")
		return -1
	}
	if pending >= 0 {
		f.st64(SP, pending, ZR)
	}
	return off
}

// epilogue: copy results from their canonical slots to the results buffer, restore
// FP/LR (call-making functions), and return. Every reaching path (fallthrough end,
// return, br to the function label) has already placed the results in slots
// [0, resultN).
func (f *fn) epilogue() {
	// Every reaching path has already placed results in canonical slots.
	var returnWrites regallocWriteMask
	if regallocCheckEnabled {
		returnWrites = f.checkTerminalWrites()
	}
	a := f.a
	f.storeModuleGlobals(X2)     // Go exit: module-pinned registers → cells
	f.ld64(X1, SP, frResultsOff) // results ptr (X1 is free at the epilogue)
	resSlot := 0
	out := int32(0)
	for _, rt := range f.ft.Results {
		if mtOf(rt) == mtV128 {
			a.VMovdquLoadDisp(0, SP, f.spillOff(resSlot))
			a.VMovdquStoreDisp(X1, out, 0)
			resSlot += 2
		} else {
			f.ld64(X0, SP, f.spillOff(resSlot))
			f.st64(X1, out, X0)
			resSlot++
		}
		out += abiValSize(rt)
	}
	f.emitCalleeRestoreEpilogue()
	f.addRspAt = a.Len()
	if f.smallFrameSlot {
		a.AddImm64(SP, SP, 0)
	} else {
		a.Movz64(X16, 0, 0) // undo the frame; imm patched after body
		a.Movk64(X16, 0, 1)
		a.AddSPReg(X16)
	}
	if f.makesCalls {
		a.LdpPost(FP, LR, SP, 16) // restore FP/LR
	}
	a.Ret()
	if regallocCheckEnabled {
		f.checkRestoreWrites(returnWrites)
	}
}

func abiValSize(t wasm.ValType) int32 {
	if wasm.EqualValType(t, wasm.V128) {
		return 16
	}
	return 8
}
