// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"math/bits"
	"os"
)

func scanLeafWrittenGlobals(body []byte, classifier *wasm.ModuleInstructionClassifier) (written uint64, writesHigh bool, ok bool) {
	return analysis.ScanLeafWrittenGlobals(body, classifier)
}

var waveClobberSummaryEnabled = os.Getenv("WAGO_ARM64_NO_WAVE_CLOBBERS") != "1"

// calleeClobberSummary records the exact conservative GP and FP register masks
// written by a completed Wave-0 leaf function. Callers in Wave 1+ consume this
// read-only summary deterministically (regardless of worker goroutine count).
type calleeClobberSummary = t2.CalleeClobber

// isWave0Leaf reports whether function i belongs to Wave 0 (pure leaf with no
// calls, tail transfers, or EH) and therefore can be compiled before Wave-1+
// callers to publish exact physical register clobber masks.
func isWave0Leaf(h funcHints, isHostAdapter bool) bool {
	if !waveClobberSummaryEnabled {
		return false
	}
	if h.flags.has(hintHasCall|hintHasNonDirectCall|hintModuleEH) || h.hasTailTransfer() {
		return false
	}
	return true
}

// buildModuleSCCWaves partitions module functions into deterministic Tarjan
// SCC topological waves so callers in wave w > 0 can consume exact transitive
// GP and FP clobber summaries from callees in strictly earlier waves (< w).
// Returns nil when only one wave exists or wave summaries are disabled.
func buildModuleSCCWaves(m *wasm.Module, allHints []funcHints, hostAdapters []bool) (waveGroups [][]int, funcWave []uint32, initClobbers []calleeClobberSummary) {
	n := len(m.Code)
	if !waveClobberSummaryEnabled || n <= 1 {
		return nil, nil, nil
	}
	infos := make([]analysis.SCCFuncInfo, n)
	for i := 0; i < n; i++ {
		h := allHints[i]
		infos[i] = analysis.SCCFuncInfo{
			IsWave0Leaf:   isWave0Leaf(h, hostAdapters[i]),
			HasDirectCall: h.flags.has(hintHasCall),
			OpaqueGlobals: h.flags.has(hintHasNonDirectCall|hintCallsImport|hintModuleEH) || h.hasTailTransfer(),
		}
	}
	plan := analysis.BuildSCCWaves(m, infos, false)
	if len(plan.WaveGroups) <= 1 {
		return nil, nil, nil
	}
	initClobbers = make([]calleeClobberSummary, n)
	for i, gw := range plan.GlobalWrites {
		if gw.Valid {
			initClobbers[i].WrittenGlobals = gw.WrittenGlobals
			initClobbers[i].WritesHighGlobal = gw.WritesHighGlobal
			initClobbers[i].NoMemWrite = gw.NoMemWrite
			initClobbers[i].NoGCWrite = gw.NoGCWrite
			initClobbers[i].GlobalsValid = true
		}
	}
	return plan.WaveGroups, plan.FuncWave, initClobbers
}

// recordClobberSummary computes the transitive GP and FP clobber mask for a
// compiled function i in wave myWave, unioning its own scanned register writes
// with the verified summaries of all direct internal callees in earlier waves.
func recordClobberSummary(i int, fnCode []byte, internalOff int, rl []callReloc, h funcHints, calleeClobbers []calleeClobberSummary, myWave uint32, funcWave []uint32) {
	recordClobberSummaryInto(i, fnCode, internalOff, rl, h, calleeClobbers, calleeClobbers, myWave, funcWave)
}

func recordClobberSummaryInto(i int, fnCode []byte, internalOff int, rl []callReloc, h funcHints, readFrom, writeTo []calleeClobberSummary, myWave uint32, funcWave []uint32) {
	if h.flags.has(hintHasNonDirectCall|hintCallsImport|hintModuleEH) || h.hasTailTransfer() || internalOff > len(fnCode) {
		return
	}
	cgp, cfp := arm64ScanClobbersWithBL(fnCode[internalOff:], len(rl) > 0)
	if cgp == ^regMask(0) && cfp == ^regMask(0) {
		return
	}
	for _, r := range rl {
		if r.gcObject || r.tail || !r.internal {
			return
		}
		tgt := int(r.target)
		if tgt < 0 || tgt >= len(readFrom) || funcWave[tgt] >= myWave || !readFrom[tgt].Valid {
			return
		}
		cgp |= regMask(readFrom[tgt].GP)
		cfp |= regMask(readFrom[tgt].FP)
	}
	cur := readFrom[i]
	cur.GP = t2.RegMask(cgp)
	cur.FP = t2.RegMask(cfp)
	cur.Valid = true
	writeTo[i] = cur
}

// arm64ScanClobbers scans an emitted AArch64 function body [internalOff:] and
// returns a conservative superset of all GP (X0..X30) and FP (V0..V31)
// registers written by any instruction in the function. Unknown opcodes or
// call instructions conservatively return all-clobbered (^regMask(0)).
func arm64ScanClobbers(code []byte) (gp, fp regMask) {
	return arm64ScanClobbersWithBL(code, false)
}

func arm64ScanClobbersWithBL(code []byte, allowDirectBL bool) (gp, fp regMask) {
	if len(code) == 0 || len(code)&3 != 0 {
		return ^regMask(0), ^regMask(0)
	}
	const allGP = ^regMask(0)
	const allFP = ^regMask(0)
	addGP := func(r uint32) {
		if r < 31 {
			gp |= 1 << r
		}
	}
	addFP := func(r uint32) {
		if r < 32 {
			fp |= 1 << r
		}
	}

	for off := 0; off < len(code); off += 4 {
		w := binary.LittleEndian.Uint32(code[off : off+4])
		op0 := (w >> 25) & 0xF
		switch {
		case op0 == 0x8 || op0 == 0x9: // Data Processing - Immediate (100x)
			// PC-rel (ADR/ADRP), Add/Sub imm, Logical imm, Move wide, Bitfield, Extract
			addGP(w & 31)

		case op0 == 0xA || op0 == 0xB: // Branches, Exception Generating and System (101x)
			top6 := w >> 26
			switch {
			case top6 == 0x25: // BL imm26
				if allowDirectBL {
					addGP(30) // LR
					continue
				}
				return allGP, allFP
			case top6 == 0x05: // B imm26
				continue
			case (w & 0xFE000010) == 0x54000000: // B.cond
				continue
			case (w & 0x7E000000) == 0x34000000: // CBZ / CBNZ
				continue
			case (w & 0x7E000000) == 0x36000000: // TBZ / TBNZ
				continue
			case (w & 0xFFFFFC1F) == 0xD65F0000: // RET
				continue
			case (w & 0xFFFFFC1F) == 0xD61F0000: // BR (trap stub or br_table)
				continue
			case (w & 0xFFFFFC1F) == 0xD63F0000: // BLR -> conservatively clobber all
				return allGP, allFP
			case w == 0xD503201F: // NOP
				continue
			case (w & 0xFFFFF01F) == 0xD503301F: // DMB/DSB/ISB
				continue
			case (w & 0xFFE0001F) == 0xD4200000: // BRK (trap)
				continue
			default:
				return allGP, allFP
			}

		case op0 == 0x5 || op0 == 0xD: // Data Processing - Register (x101)
			addGP(w & 31)

		case (op0 & 0x5) == 0x4: // Loads and Stores (x1x0)
			// Bit 26 distinguishes SIMD/FP (1) vs GP (0).
			isSIMD := (w>>26)&1 != 0
			op1 := (w >> 28) & 0x3
			op2 := (w >> 23) & 0x3
			if op1 == 0 && (w>>24)&1 == 0 && (w>>22)&1 == 0 {
				// Exclusives / atomics / LD1/ST1: conservatively mark Rt, Rt2, Rs (STLXR/STXR status), Rn.
				if isSIMD {
					addFP(w & 31)
					addFP((w >> 10) & 31)
				} else {
					addGP(w & 31)
					addGP((w >> 10) & 31)
					addGP((w >> 16) & 31)
				}
				if (w>>21)&1 != 0 {
					addGP((w >> 5) & 31)
				}
				continue
			}
			// Load/Store Register Pair (non-temporal/pre/offset/post: bits 29:27 = 101, bits 25:23 = 000..011)
			if (w>>27)&0x7 == 0x5 && op2 <= 3 {
				isLoad := (w>>22)&1 != 0
				if isLoad {
					if isSIMD {
						addFP(w & 31)
						addFP((w >> 10) & 31)
					} else {
						addGP(w & 31)
						addGP((w >> 10) & 31)
					}
				}
				// Pre/post-indexed pair writes Rn.
				if op2 == 1 || op2 == 3 {
					addGP((w >> 5) & 31)
				}
				continue
			}
			// Load/Store Register (unsigned offset, unscaled, reg-offset, pre/post-index)
			if (w>>27)&0x7 == 0x7 {
				opc := (w >> 22) & 0x3
				isLoad := opc != 0 && !(isSIMD && opc == 2)
				if isLoad {
					if isSIMD {
						addFP(w & 31)
					} else {
						addGP(w & 31)
					}
				}
				// Pre/post-index writeback writes Rn.
				if (w>>24)&1 == 0 && (w>>21)&1 == 0 {
					mode := (w >> 10) & 0x3
					if mode == 1 || mode == 3 {
						addGP((w >> 5) & 31)
					}
				}
				continue
			}
			// Load literal (LDR Wt/Xt/St/Dt/Qt, label)
			if (w>>27)&0x7 == 0x3 && (w>>24)&1 == 0 {
				if isSIMD {
					addFP(w & 31)
				} else {
					addGP(w & 31)
				}
				continue
			}
			// Fallback for any other load/store (e.g. LSE atomics): mark Rt and Rs.
			if isSIMD {
				addFP(w & 31)
			} else {
				addGP(w & 31)
				addGP((w >> 16) & 31)
			}

		case op0 == 0x7 || op0 == 0xF: // Data Processing - Scalar FP and Advanced SIMD (x111)
			// FCMP / FCMPE: writes NZCV only.
			if (w & 0x5F20FC00) == 0x1E202000 {
				continue
			}
			// Scalar FP <-> GP conversion/move (bit 28=0, bits 27:24=1110, bit 21=1, bits 15:10=000000):
			// FCVTZS/U, FCVTNS/U, FCVTAS/U, FCVTMS/U, FCVTPS/U, FMOV Wd/Xd <- Sn/Dn
			if (w & 0x5F20FC00) == 0x1E200000 {
				opcode := (w >> 16) & 0x7
				rmode := (w >> 19) & 0x3
				// FMOV GP->FP (opcode 7) and SCVTF/UCVTF GP->FP (opcode 2,3) write FP;
				// FMOV FP->GP (opcode 6) and FCVT* FP->GP (opcode 0,1,4,5) write GP.
				if opcode == 7 || (rmode == 0 && (opcode == 2 || opcode == 3)) {
					addFP(w & 31)
				} else {
					addGP(w & 31)
				}
				continue
			}
			// SIMD UMOV / SMOV (lane -> GP): 0 Q 001110000 imm5 0 01x1 1 Rn Rd
			if (w & 0xBFE0EC00) == 0x0E002C00 {
				addGP(w & 31)
				continue
			}
			// All other scalar FP and Advanced SIMD instructions write Vd = w & 31.
			addFP(w & 31)

		default:
			return allGP, allFP
		}
	}
	return gp, fp
}

// propagateCalleePreservesFP finalizes the per-function calleePreservesFPHintMask
// summary across the module. On entry, calleePreservesFPHintMask is set for
// byte-backed functions whose own body contains no FP/SIMD/bulk/indirect/import/EH
// opcodes. This pass validates that their signatures and declared locals are
// integer-only, clears the bit for non-leaf functions that may reach an FP-using
// callee, and propagates transitively through direct local calls.
func propagateCalleePreservesFP(m *wasm.Module, allHints []funcHints) {
	n := len(allHints)
	if n == 0 {
		return
	}
	imported := m.ImportedFuncCount()
	// Pass 1: validate signature and declared locals; separate leaf vs calling candidates.
	var calling []int
	for i := 0; i < n; i++ {
		if !allHints[i].preservesFP() {
			continue
		}
		ft, ok := m.LocalFuncType(i)
		if !ok || !sigIsIntOnly(ft) || !funcLocalsIntOnly(m.Code[i].Locals) {
			allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
			continue
		}
		if allHints[i].flags.has(hintHasCall) {
			// Optimistically keep bit set during fixed-point pruning, or clear if
			// body is too large / exceeds bounded scan budget.
			if len(calling) >= 512 || len(m.Code[i].BodyBytes) > 4096 {
				allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
				continue
			}
			calling = append(calling, i)
		}
	}
	if len(calling) == 0 {
		return
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	// Fixed-point pruning (at most 4 passes): clear any calling function that
	// directly calls a function whose preservesFP bit is false.
	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, i := range calling {
			if !allHints[i].preservesFP() {
				continue
			}
			if !allDirectCalleesPreserveFP(m.Code[i].BodyBytes, &classifier, imported, allHints) {
				allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
				changed = true
			}
		}
		if !changed {
			return
		}
	}
	// If fixed-point did not stabilize in 4 passes, conservatively clear remaining
	// calling functions (leaf functions remain unaffected).
	for _, i := range calling {
		if allHints[i].preservesFP() && !allDirectCalleesPreserveFP(m.Code[i].BodyBytes, &classifier, imported, allHints) {
			allHints[i].immediateFreeOps &^= calleePreservesFPHintMask
		}
	}
}

func funcLocalsIntOnly(locals wasm.Locals) bool {
	for _, r := range locals.Runs {
		if !isIntValType(r.Type) {
			return false
		}
	}
	return true
}

func allDirectCalleesPreserveFP(body []byte, classifier *wasm.ModuleInstructionClassifier, imported int, allHints []funcHints) bool {
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x10 { // call
			idx, err := r.U32()
			if err != nil {
				return false
			}
			localIdx := int(idx) - imported
			if localIdx < 0 || localIdx >= len(allHints) || !allHints[localIdx].preservesFP() {
				return false
			}
			continue
		}
		if err := classifier.SkipImmediate(&r, op); err != nil {
			return false
		}
	}
	return true
}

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

func (f *zT1Fn) isCalleeSavedLocal(d localDef) bool {
	if !f.calleeSavedABI || d.reg == regNone {
		return false
	}
	if d.isFloat {
		return f.calleeSavedFPMask.has(d.reg)
	}
	return f.calleeSavedGPMask.has(d.reg)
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
	if d.isFloat {
		return f.calleeSavedFPMask.has(d.reg)
	}
	if f.tracksGCFrameRoots() && f.gcFrameRoots.TracksLocal(uint32(x)) {
		return false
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
func (f *zT1Fn) publishCalleeSavedLocalsForEH() {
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
// registers from transient/temp/NEON allocation, and sizes the frame save area.
func (f *zT1Fn) computeCalleeSaveArea(hints *funcHintView, gcTypeLayouts []codegen.GCTypeLayout) {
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
		hints.flags.has(hintHasNonDirectCall) ||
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

func (f *zT1Fn) calleeSaveBaseOff() int32 {
	if f.compactFrameHeader {
		return 0
	}
	return frameHdrBytes
}

func (f *zT1Fn) emitCalleeSaveMasksAt(saveGP, saveFP regMask, off int32) {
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
func (f *zT1Fn) reconcileWrapperCallLocals(fastLocals []localDef) {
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

func (f *zT1Fn) emitCalleeRestoreMasksAt(saveGP, saveFP regMask, off int32) {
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

func (f *zT1Fn) calleeSavedFullBytes() int32 {
	if !f.calleeSavedABI {
		return 0
	}
	n := f.calleeSavedGPMask.count() + f.calleeSavedFPMask.count()
	if n == 0 {
		return 0
	}
	return int32(align16(8 * n))
}

func (f *zT1Fn) emitCalleeSavePrologue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	f.emitCalleeSaveMasksAt(f.calleeSaveGP, f.calleeSaveFP, f.calleeSaveBaseOff())
}

func (f *zT1Fn) emitCalleeRestoreEpilogue() {
	if f.calleeSaveBytes == 0 {
		return
	}
	f.emitCalleeRestoreMasksAt(f.calleeSaveGP, f.calleeSaveFP, f.calleeSaveBaseOff())
}
