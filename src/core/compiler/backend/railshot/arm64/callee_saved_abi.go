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
	"os"

	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

const (
	// Internal Wasm-to-Wasm callee-saved register sets on arm64.
	// X19..X23 (minus any module-pinned global) and D8..D14 (64-bit scalar FP)
	// are preserved across all internal Wasm-to-Wasm calls when calleeSavedABI
	// is active for the module.
	calleeSavedGPBaseMask  regMask = 1<<X19 | 1<<X20 | 1<<X21 | 1<<X22 | 1<<X23
	calleeSavedGPGuardMask regMask = calleeSavedGPBaseMask | 1<<X24 | 1<<X25 | 1<<X27
	calleeSavedFPMask      regMask = 1<<8 | 1<<9 | 1<<10 | 1<<11 | 1<<12 | 1<<13 | 1<<14
)

// pinnedFLocalRegsLeaf prefers caller-saved V-registers (V16..V31, V4..V7)
// before callee-saved V8..V14 so leaf functions pay zero prologue/epilogue
// save/restore overhead.
var pinnedFLocalRegsLeaf = []Reg{
	16, 17, 18, 19, 20, 21, 22, 23,
	24, 25, 26, 27, 28, 29, 30, 31,
	4, 5, 6, 7,
	8, 9, 10, 11, 12, 13, 14,
}

var calleeSavedABIEnabled = os.Getenv("WAGO_ARM64_NO_CALLEE_SAVED_ABI") != "1"

func moduleCalleeSavedMasks(m *wasm.Module, opts CompileOptions, policy CodegenPolicy, allHints []funcHints, modGlobals []moduleGlobalPin, guardMode bool) (regMask, regMask) {
	if !calleeSavedABIEnabled || profileEnabled || len(opts.CustomInstructions) != 0 || opts.Interruptible || policy.CompactNative {
		return 0, 0
	}
	hasAnyCall := false
	hasModuleEH := false
	for i := range allHints {
		if allHints[i].flags.has(hintModuleEH) {
			hasModuleEH = true
		}
		if allHints[i].flags.has(hintHasCall | hintHasNonDirectCall) {
			hasAnyCall = true
		}
	}
	if !hasAnyCall {
		return 0, 0
	}
	gp := calleeSavedGPBaseMask | 1<<X24 | 1<<X25
	if guardMode {
		gp = calleeSavedGPGuardMask
	}
	if hasModuleEH {
		// X22 carries the active exception-handler chain across internal calls.
		gp = gp.remove(ehReg)
	}
	if opts.GCFrameRoots != nil || opts.GCStructHelpers || opts.GCArrayHelpers || opts.GCV6ABI {
		gp = gp &^ (1<<X19 | 1<<X20 | 1<<X27)
		if !guardMode && len(m.Memories) > 0 {
			gp = gp &^ (1 << X24)
		}
	}
	for _, mg := range modGlobals {
		gp = gp.remove(mg.reg)
	}
	return gp, calleeSavedFPMask
}

func (f *fn) isCalleeSavedLocal(d localDef) bool {
	if !f.calleeSavedABI || d.reg == regNone {
		return false
	}
	if d.isFloat {
		return f.calleeSavedFPMask.has(d.reg)
	}
	return f.calleeSavedGPMask.has(d.reg)
}

func (f *fn) isCalleeSavedLocalIndex(x int) bool {
	if uint(x) < 64 {
		return f.calleeSavedLocalMask&(uint64(1)<<uint(x)) != 0
	}
	return f.isCalleeSavedLocalIndexSlow(x)
}

func (f *fn) isCalleeSavedLocalIndexSlow(x int) bool {
	if !f.calleeSavedABI || x < 0 || x >= len(f.locals) {
		return false
	}
	d := f.locals[x]
	if d.reg == regNone {
		return false
	}
	if d.isFloat {
		return f.calleeSavedFPMask.has(d.reg)
	}
	if f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(x)) {
		return false
	}
	return f.calleeSavedGPMask.has(d.reg)
}

func (f *fn) refreshCalleeSavedLocalMask() {
	if !f.calleeSavedABI {
		f.calleeSavedLocalMask = 0
		return
	}
	var mask uint64
	limit := min(len(f.locals), 64)
	tracksGC := f.tracksGCFrameRoots()
	for x := 0; x < limit; x++ {
		d := f.locals[x]
		if d.reg == regNone {
			continue
		}
		if d.isFloat {
			if f.calleeSavedFPMask.has(d.reg) {
				mask |= uint64(1) << uint(x)
			}
		} else if (!tracksGC || !f.gcFrameRoots.TracksLocal(uint32(x))) && f.calleeSavedGPMask.has(d.reg) {
			mask |= uint64(1) << uint(x)
		}
	}
	f.calleeSavedLocalMask = mask
}

// publishCalleeSavedLocalsForEH writes any dirty callee-saved pinned locals to
// their frame homes before a call or throw inside an active try_table, so a
// catch route can reload them after unwinding skips intermediate epilogues.
// On the normal (non-throwing) return path, the callee still preserves those
// registers, so their state transitions from lsReg to lsStackReg.
func (f *fn) publishCalleeSavedLocalsForEH() {
	if !f.calleeSavedABI || f.ehTryDepth == 0 || f.pinSlotMask == 0 {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		if !f.isCalleeSavedLocalIndex(x) {
			continue
		}
		d := f.locals[x]
		if !f.usesCalls {
			f.storeLocalReg(x, d.reg, d.isFloat)
			continue
		}
		if d.state == lsReg {
			f.storeLocalReg(x, d.reg, d.isFloat)
			f.locals[x].state = lsStackReg
		}
	}
}

func (f *fn) hasSharedMemory() bool {
	for i := range f.m.Memories {
		if f.memoryShared(uint32(i)) {
			return true
		}
	}
	return false
}

// computeCalleeSaveArea determines which callee-saved registers this function
// must preserve in its prologue/epilogue, reserves all remaining callee-saved
// registers from transient/temp/NEON allocation, and sizes the frame save area.
func (f *fn) computeCalleeSaveArea(hints *funcHintView, gcTypeLayouts []codegen.GCTypeLayout) {
	if !f.calleeSavedABI {
		return
	}
	saveGP := f.pinnedLocalMask & f.calleeSavedGPMask
	saveFP := f.fpinnedLocalMask & f.calleeSavedFPMask
	if f.memLimitReg != regNone {
		saveGP |= maskOf(f.memLimitReg) & f.calleeSavedGPMask
	}
	if f.trapCellReg != regNone {
		saveGP |= maskOf(f.trapCellReg) & f.calleeSavedGPMask
	}
	if f.cacheImportDispatch {
		saveGP |= maskOf(X25) & f.calleeSavedGPMask
	}
	if f.cacheNativeImportTarget {
		saveGP |= maskOf(X24) & f.calleeSavedGPMask
	}
	// Any function that may enter the Go runtime (host import, legacy GC helper,
	// shared memory.grow / atomic.wait, or indirect call when imports exist)
	// can have all callee-saved registers clobbered by Go, and any function with
	// a try_table catch handler can resume after an unwind skips callees'
	// epilogues. Preserve the full set so our caller sees its original values.
	// Note: under v6 GC ABI (f.gcDisableLegacyHandleCast), GC helpers go through
	// the parked host bridge (resume_arm64.s) which preserves X19..X27 and D8..D15,
	// and inline v6 shortcuts never touch X21/X22/X23/X25 or D8..D14, so v6 GC
	// functions only need to save the callee-saved registers they actually use.
	mayCallGo := hints.flags.has(hintCallsImport) ||
		(hints.flags.has(hintHasNonDirectCall) && (f.m.ImportedFuncCount() > 0 || (!f.gcDisableLegacyHandleCast && len(gcTypeLayouts) > 0) || f.hasSharedMemory())) ||
		f.ehTryCap > 0 || (!f.gcDisableLegacyHandleCast && (f.gcStructHelpers || f.gcArrayHelpers || f.gcFrameRoots != nil))
	if mayCallGo {
		saveGP = f.calleeSavedGPMask
		saveFP = f.calleeSavedFPMask
	}
	f.calleeSaveGP = saveGP
	f.calleeSaveFP = saveFP
	// Reserve all unused callee-saved registers so transient GP/FP allocators,
	// loop leases, and NEON loop vectorizers never touch them.
	f.reserved = f.reserved.union(f.calleeSavedGPMask &^ saveGP)
	f.freserved = f.freserved.union(f.calleeSavedFPMask &^ saveFP)
	totalRegs := saveGP.count() + saveFP.count()
	if totalRegs > 0 {
		f.calleeSaveBytes = align16(8 * totalRegs)
	}
	f.refreshCalleeSavedLocalMask()
}

func (f *fn) calleeSaveBaseOff() int32 {
	if f.compactFrameHeader {
		return 0
	}
	return frameHdrBytes
}

func (f *fn) emitCalleeSaveMasksAt(saveGP, saveFP regMask, off int32) {
	var gp [8]Reg
	ng := 0
	for m := saveGP; m != 0; m &= m - 1 {
		gp[ng] = Reg(bits.TrailingZeros32(uint32(m)))
		ng++
	}
	for i := 0; i < ng; i += 2 {
		if i+1 < ng {
			f.a.StpOffset(gp[i], gp[i+1], SP, off)
			off += 16
		} else {
			f.st64(SP, off, gp[i])
			off += 8
		}
	}
	var fp [8]Reg
	nf := 0
	for m := saveFP; m != 0; m &= m - 1 {
		fp[nf] = Reg(bits.TrailingZeros32(uint32(m)))
		nf++
	}
	for i := 0; i < nf; i += 2 {
		if i+1 < nf {
			f.a.StpD(fp[i], fp[i+1], SP, off)
			off += 16
		} else {
			f.a.FStoreDisp(SP, off, fp[i], true)
			off += 8
		}
	}
}

// reconcileWrapperCallLocals restores any callee-saved pinned locals on the
// cold wrapper/cross-instance arm of a descriptor call diamond so both arms
// converge with identical register residency at the join label.
func (f *fn) reconcileWrapperCallLocals(fastLocals []localDef) {
	if !f.calleeSavedABI || f.pinSlotMask == 0 {
		return
	}
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		if x >= len(fastLocals) || x >= len(f.locals) {
			continue
		}
		fast := fastLocals[x]
		if (fast.state == lsReg || fast.state == lsStackReg) && f.locals[x].state == lsMem {
			f.loadLocalReg(x, fast.reg, fast.isFloat)
			f.locals[x].state = fast.state
		}
	}
}

func (f *fn) emitCalleeRestoreMasksAt(saveGP, saveFP regMask, off int32) {
	var gp [8]Reg
	ng := 0
	for m := saveGP; m != 0; m &= m - 1 {
		gp[ng] = Reg(bits.TrailingZeros32(uint32(m)))
		ng++
	}
	for i := 0; i < ng; i += 2 {
		if i+1 < ng {
			f.a.LdpOffset(gp[i], gp[i+1], SP, off)
			off += 16
		} else {
			f.ld64(gp[i], SP, off)
			off += 8
		}
	}
	var fp [8]Reg
	nf := 0
	for m := saveFP; m != 0; m &= m - 1 {
		fp[nf] = Reg(bits.TrailingZeros32(uint32(m)))
		nf++
	}
	for i := 0; i < nf; i += 2 {
		if i+1 < nf {
			f.a.LdpD(fp[i], fp[i+1], SP, off)
			off += 16
		} else {
			f.a.FLoadDisp(fp[i], SP, off, true)
			off += 8
		}
	}
}

func (f *fn) calleeSavedFullBytes() int32 {
	if !f.calleeSavedABI {
		return 0
	}
	n := f.calleeSavedGPMask.count() + f.calleeSavedFPMask.count()
	if n == 0 {
		return 0
	}
	return int32(align16(8 * n))
}

func (f *fn) emitCalleeSavePrologue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	f.emitCalleeSaveMasksAt(f.calleeSaveGP, f.calleeSaveFP, f.calleeSaveBaseOff())
}

func (f *fn) emitCalleeRestoreEpilogue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	f.emitCalleeRestoreMasksAt(f.calleeSaveGP, f.calleeSaveFP, f.calleeSaveBaseOff())
}
