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
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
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
func buildModuleSCCWaves(m *wasm.Module, allHints []funcHints, hostAdapters []bool, inlineTargets inlineTargetTable) (waveGroups [][]int, funcWave []uint32, initClobbers []calleeClobberSummary) {
	n := len(m.Code)
	if !waveClobberSummaryEnabled || n <= 1 {
		return nil, nil, nil
	}
	infos := make([]analysis.SCCFuncInfo, n)
	for i := 0; i < n; i++ {
		h := allHints[i]
		infos[i] = analysis.SCCFuncInfo{
			OmitStandalone: inlineTargets.omitStandaloneBody(i, hostAdapters[i]),
			IsWave0Leaf:    isWave0Leaf(h, hostAdapters[i]),
			HasDirectCall:  h.flags.has(hintHasCall),
			OpaqueGlobals:  h.flags.has(hintHasNonDirectCall|hintCallsImport|hintModuleEH) || h.hasTailTransfer(),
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
				// Exclusives / atomics / LD1/ST1: conservatively mark Rt, Rt2, Rn.
				if isSIMD {
					addFP(w & 31)
					addFP((w >> 10) & 31)
				} else {
					addGP(w & 31)
					addGP((w >> 10) & 31)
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
