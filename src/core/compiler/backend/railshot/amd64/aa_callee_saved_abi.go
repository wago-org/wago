// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"
	"math/bits"
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const (
	// Internal Wasm-to-Wasm callee-saved GP register sets on amd64.
	// R12..R14 (plus R15 in guard mode) are preserved across internal
	// Wasm-to-Wasm calls when calleeSavedABI is active for the module.
	// RBP is excluded because AMD64 inline/scalar-loop paths use it directly.
	calleeSavedGPBaseMask  regMask = 1<<R12 | 1<<R13 | 1<<R14
	calleeSavedGPGuardMask regMask = calleeSavedGPBaseMask | 1<<R15
	// XMM12..XMM15 are preserved across internal Wasm-to-Wasm calls for scalar
	// (non-SIMD) modules so hot FP values survive calls without spilling.
	calleeSavedFPBaseMask regMask = 1<<12 | 1<<13 | 1<<14 | 1<<15
)

var calleeSavedABIEnabled = os.Getenv("WAGO_AMD64_CALLEE_SAVED_ABI") != "0"

func moduleCalleeSavedMasks(m *wasm.Module, opts CompileOptions, policy CodegenPolicy, allHints []funcHints, modGlobals []moduleGlobalPin, guardMode bool) (regMask, regMask, bool) {
	if !calleeSavedABIEnabled || profileEnabled || len(opts.CustomInstructions) != 0 || opts.Interruptible || policy.CompactNative {
		return 0, 0, false
	}
	hasAnyCall := false
	hasModuleEH := false
	hasModuleSIMD := false
	for i := range allHints {
		if allHints[i].hasUnsupportedDynamicCall() {
			return 0, 0, false
		}
		if allHints[i].flags.has(hintModuleEH) {
			hasModuleEH = true
		}
		if allHints[i].flags.has(hintHasSIMD) {
			hasModuleSIMD = true
		}
		if allHints[i].flags.has(hintHasCall) || allHints[i].hasNonDirectCall() {
			hasAnyCall = true
		}
	}
	if !hasAnyCall {
		return 0, 0, false
	}
	gp := calleeSavedGPBaseMask
	threadedMem0 := false
	if mt, ok := m.MemoryType(0); ok && mt.Shared {
		threadedMem0 = true
	}
	if guardMode && !threadedMem0 {
		gp = calleeSavedGPGuardMask
	}
	if hasModuleEH {
		// RBP carries the active exception-handler chain across internal calls.
		gp = gp.remove(RBP)
	}
	if opts.GCFrameRoots != nil || opts.GCStructHelpers || opts.GCArrayHelpers || opts.GCV6ABI {
		return 0, 0, false
	}
	for _, mg := range modGlobals {
		gp = gp.remove(mg.reg)
	}
	return gp, calleeSavedFPBaseMask, hasModuleSIMD
}

// buildAMD64CalleeClobbers builds deterministic read-only clobber summaries for
// pure integer leaf functions (which are guaranteed to clobber zero XMM registers).
func buildAMD64CalleeClobbers(m *wasm.Module, allHints []funcHints, calleeSavedGP regMask) []irCalleeClobber {
	n := len(m.Code)
	if n == 0 || !waveClobberSummaryEnabledAMD64 {
		return nil
	}
	var out []irCalleeClobber
	// A leaf compiled without callee-saved ABI may clobber R12..R15 too; only
	// exclude registers actually preserved by the module's callee-saved mask.
	const allGP = regMask(1<<RAX | 1<<RCX | 1<<RDX | 1<<RSI | 1<<RDI | 1<<RBP | 1<<R8 | 1<<R9 | 1<<R10 | 1<<R11 | 1<<R12 | 1<<R13 | 1<<R14 | 1<<R15)
	allCallerGP := allGP &^ calleeSavedGP
	var classifier wasm.ModuleInstructionClassifier
	classifierInit := false
	for i := 0; i < n; i++ {
		h := allHints[i]
		// Record exact writtenGlobals for every call-free function (fast-path when no 0x24 byte).
		if !h.flags.has(hintHasCall|hintModuleEH|hintHasTailCall) && !h.hasNonDirectCall() && !h.hasUnsupportedDynamicCall() {
			body := m.Code[i].BodyBytes
			var wg uint64
			var wh bool
			gOK := true
			if len(body) > 0 && bytes.IndexByte(body, 0x24) >= 0 {
				if !classifierInit {
					classifier = wasm.NewModuleInstructionClassifier(m, true)
					classifierInit = true
				}
				r := wasm.NewReader(body)
				var imm wasm.InstructionImmediate
				for r.HasNext() {
					op, err := r.Byte()
					if err != nil {
						gOK = false
						break
					}
					if op == 0x24 { // global.set
						g, err := r.U32()
						if err != nil {
							gOK = false
							break
						}
						if g < 64 {
							wg |= 1 << g
						} else {
							wh = true
						}
						continue
					}
					if classifier.ClassifyInto(r, op, &imm) != nil {
						gOK = false
						break
					}
				}
			}
			if gOK {
				if out == nil {
					out = make([]irCalleeClobber, n)
				}
				out[i].WrittenGlobals = wg
				out[i].WritesHighGlobal = wh
				out[i].GlobalsValid = true
			}
		}
		if h.flags.has(hintHasCall|hintModuleEH|hintHasSIMD|hintUsesBulkMem|hintHasFloatConst|hintHasLoop|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall() {
			continue
		}
		ft, ok := m.LocalFuncType(i)
		if !ok {
			continue
		}
		intOnly := true
		for _, pt := range ft.Params {
			if pt != wasm.I32 && pt != wasm.I64 {
				intOnly = false
				break
			}
		}
		if intOnly {
			for _, rt := range ft.Results {
				if rt != wasm.I32 && rt != wasm.I64 {
					intOnly = false
					break
				}
			}
		}
		if intOnly {
			for _, lr := range m.Code[i].Locals.Runs {
				if lr.Type != wasm.I32 && lr.Type != wasm.I64 {
					intOnly = false
					break
				}
			}
		}
		if !intOnly {
			continue
		}
		if out == nil {
			out = make([]irCalleeClobber, n)
		}
		out[i].GP = t2.RegMask(allCallerGP)
		out[i].FP = 0
		out[i].Valid = true
	}
	return out
}

func (f *zT1Fn) isCalleeSavedLocalIndex(x int) bool {
	if uint(x) < 64 {
		return f.calleeSavedLocalMask&(uint64(1)<<uint(x)) != 0
	}
	return f.isCalleeSavedLocalIndexSlow(x)
}

func (f *zT1Fn) isCalleeSavedLocalIndexSlow(x int) bool {
	if !f.calleeSavedABI || x < 0 || x >= len(f.locals) {
		return false
	}
	d := f.locals[x]
	if d.reg == regNone {
		return false
	}
	if f.gcFrameRoots != nil && f.gcFrameRoots.Candidate && f.gcFrameRoots.TracksLocal(uint32(x)) {
		return false
	}
	if d.isFloat {
		return f.calleeSavedFPMask.has(d.reg)
	}
	return f.calleeSavedGPMask.has(d.reg)
}

func (f *zT1Fn) refreshCalleeSavedLocalMask() {
	if !f.calleeSavedABI {
		f.calleeSavedLocalMask = 0
		return
	}
	var mask uint64
	limit := min(len(f.locals), 64)
	tracksGC := f.gcFrameRoots != nil && f.gcFrameRoots.Candidate
	for x := 0; x < limit; x++ {
		d := f.locals[x]
		if d.reg == regNone {
			continue
		}
		if tracksGC && f.gcFrameRoots.TracksLocal(uint32(x)) {
			continue
		}
		if d.isFloat {
			if f.calleeSavedFPMask.has(d.reg) {
				mask |= uint64(1) << uint(x)
			}
		} else if f.calleeSavedGPMask.has(d.reg) {
			mask |= uint64(1) << uint(x)
		}
	}
	f.calleeSavedLocalMask = mask
}

// reconcileWrapperCallLocals restores any callee-saved pinned locals on the
// cold wrapper/cross-instance arm of a descriptor call diamond so both arms
// converge with identical register residency at the join label.
func (f *zT1Fn) reconcileWrapperCallLocals(fastLocals []localDef) {
	if !f.calleeSavedABI || len(f.pinnedLocals) == 0 {
		return
	}
	for _, x := range f.pinnedLocals {
		if x < 0 || x >= len(fastLocals) || x >= len(f.locals) {
			continue
		}
		fast := fastLocals[x]
		if (fast.state == lsReg || fast.state == lsStackReg) && f.locals[x].state == lsMem {
			f.loadLocalReg(x, fast.reg, fast.isFloat)
			f.locals[x].state = fast.state
		}
	}
}

// publishCalleeSavedLocalsForEH writes any dirty callee-saved pinned locals to
// their frame homes before a call or throw inside an active try_table, so a
// catch route can reload them after unwinding skips intermediate epilogues.
func (f *zT1Fn) publishCalleeSavedLocalsForEH() {
	if !f.calleeSavedABI || f.ehTryDepth == 0 || len(f.pinnedLocals) == 0 {
		return
	}
	for _, x := range f.pinnedLocals {
		if !f.isCalleeSavedLocalIndex(x) {
			continue
		}
		d := f.locals[x]
		if !f.usesCalls && !f.pinRelinquished {
			f.storeLocalReg(x, d.reg, d.isFloat)
			continue
		}
		if d.state == lsReg {
			f.storeLocalReg(x, d.reg, d.isFloat)
			f.locals[x].state = lsStackReg
		}
	}
}

func (f *zT1Fn) hasSharedMemory() bool {
	for i := range f.m.Memories {
		if f.memoryShared(uint32(i)) {
			return true
		}
	}
	return false
}

// computeCalleeSaveArea determines which callee-saved registers this function
// must preserve in its prologue/epilogue, reserves all remaining callee-saved
// registers from transient allocation, and sizes the frame save area.
func (f *zT1Fn) computeCalleeSaveArea(hints *funcHintView, gcTypeLayouts []codegen.GCTypeLayout) {
	if !f.calleeSavedABI {
		return
	}
	saveGP := f.pinnedLocalMask & f.calleeSavedGPMask
	saveFP := f.fpinnedLocalMask & f.calleeSavedFPMask
	if f.moduleGlobalRegionalLease != regNone {
		saveGP |= maskOf(f.moduleGlobalRegionalLease) & f.calleeSavedGPMask
	}
	if f.nativeImportTargetCached {
		saveGP |= maskOf(R15) & f.calleeSavedGPMask
	}
	// Any function that may enter Go or catch an unwound exception preserves
	// the full internal callee-saved GP and FP sets for its caller.
	mayCallGo := (hints.flags.has(hintHasCall) && f.m.ImportedFuncCount() > 0) ||
		hints.hasNonDirectCall() ||
		f.ehTryCap > 0 || f.gcStructHelpers || f.gcArrayHelpers || f.gcFrameRoots != nil || f.memSizeRegionalLease ||
		f.scalarSummary.Eligible
	if mayCallGo {
		saveGP = f.calleeSavedGPMask
		saveFP = f.calleeSavedFPMask
	}
	if f.calleeSaveFP16 && hints.flags.has(hintHasSIMD) {
		saveFP = f.calleeSavedFPMask
	}
	f.calleeSaveGP = saveGP
	f.calleeSaveFP = saveFP
	f.reserved = f.reserved.union(f.calleeSavedGPMask &^ saveGP)
	f.freserved = f.freserved.union(f.calleeSavedFPMask &^ saveFP)
	fpStride := 8
	if f.calleeSaveFP16 {
		fpStride = 16
	}
	if total := 8*saveGP.count() + fpStride*saveFP.count(); total > 0 {
		f.calleeSaveBytes = align16(total)
	}
	f.refreshCalleeSavedLocalMask()
}

func (f *zT1Fn) calleeSaveBaseOff() int32 {
	if f.compactFrameHeader {
		return 0
	}
	return frameHdrBytes
}

func (f *zT1Fn) emitCalleeSavePrologue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	off := f.calleeSaveBaseOff()
	for m := f.calleeSaveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		f.a.Store64(RSP, off, r)
		off += 8
	}
	for m := f.calleeSaveFP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		if f.calleeSaveFP16 {
			if f.cpuHas(shared.AMD64AVX) {
				f.a.VMovdquStoreDisp(RSP, off, r)
			} else {
				f.a.MovdquStoreDisp(RSP, off, r)
			}
			off += 16
		} else {
			f.a.FStoreDisp(RSP, off, r, true)
			off += 8
		}
	}
}

func (f *zT1Fn) emitCalleeRestoreEpilogue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	off := f.calleeSaveBaseOff()
	for m := f.calleeSaveGP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		f.a.Load64(r, RSP, off)
		off += 8
	}
	for m := f.calleeSaveFP; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		if f.calleeSaveFP16 {
			if f.cpuHas(shared.AMD64AVX) {
				f.a.VMovdquLoadDisp(r, RSP, off)
			} else {
				f.a.MovdquLoadDisp(r, RSP, off)
			}
			off += 16
		} else {
			f.a.FLoadDisp(r, RSP, off, true)
			off += 8
		}
	}
}

func (f *zT1Fn) tailTrampolineCalleeSaveBytes() int {
	if !f.calleeSavedABI {
		return 0
	}
	fpStride := 8
	if f.calleeSaveFP16 {
		fpStride = 16
	}
	return f.calleeSavedGPMask.count()*8 + f.calleeSavedFPMask.count()*fpStride
}

func (f *zT1Fn) emitTailTrampolineCalleeSave(off int32) {
	if !f.calleeSavedABI {
		return
	}
	for m := f.calleeSavedGPMask; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		f.a.Store64(RSP, off, r)
		off += 8
	}
	for m := f.calleeSavedFPMask; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		if f.calleeSaveFP16 {
			if f.cpuHas(shared.AMD64AVX) {
				f.a.VMovdquStoreDisp(RSP, off, r)
			} else {
				f.a.MovdquStoreDisp(RSP, off, r)
			}
			off += 16
		} else {
			f.a.FStoreDisp(RSP, off, r, true)
			off += 8
		}
	}
}

func (f *zT1Fn) emitTailTrampolineCalleeRestore(off int32) {
	if !f.calleeSavedABI {
		return
	}
	for m := f.calleeSavedGPMask; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		f.a.Load64(r, RSP, off)
		off += 8
	}
	for m := f.calleeSavedFPMask; m != 0; m &= m - 1 {
		r := Reg(bits.TrailingZeros32(uint32(m)))
		if f.calleeSaveFP16 {
			if f.cpuHas(shared.AMD64AVX) {
				f.a.VMovdquLoadDisp(r, RSP, off)
			} else {
				f.a.MovdquLoadDisp(r, RSP, off)
			}
			off += 16
		} else {
			f.a.FLoadDisp(r, RSP, off, true)
			off += 8
		}
	}
}
