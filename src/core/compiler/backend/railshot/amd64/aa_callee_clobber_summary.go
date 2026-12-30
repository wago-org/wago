// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/analysis"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var waveClobberSummaryEnabledAMD64 = os.Getenv("WAGO_AMD64_NO_WAVE_CLOBBERS") != "1"

// isWave0LeafAMD64 reports whether function i belongs to Wave 0 (pure leaf with
// no calls, tail calls, or EH) and therefore can be compiled before Wave-1+
// callers to publish exact physical register clobber masks.
func isWave0LeafAMD64(h funcHints) bool {
	if !waveClobberSummaryEnabledAMD64 {
		return false
	}
	if h.flags.has(hintHasCall|hintModuleEH|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall() {
		return false
	}
	return true
}

// buildModuleSCCWavesAMD64 partitions module functions into deterministic Tarjan
// SCC topological waves so callers in wave w > 0 can consume exact transitive
// GP and FP clobber summaries from callees in strictly earlier waves (< w).
func buildModuleSCCWavesAMD64(m *wasm.Module, allHints []funcHints, hostAdapters []bool) (waveGroups [][]int, funcWave []uint32, callsImport []bool, initClobbers []irCalleeClobber) {
	n := len(m.Code)
	if !waveClobberSummaryEnabledAMD64 || n <= 1 {
		return nil, nil, nil, nil
	}
	infos := make([]analysis.SCCFuncInfo, n)
	for i := 0; i < n; i++ {
		h := allHints[i]
		infos[i] = analysis.SCCFuncInfo{
			IsWave0Leaf:   isWave0LeafAMD64(h),
			HasDirectCall: h.flags.has(hintHasCall),
			OpaqueGlobals: h.flags.has(hintModuleEH|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall(),
		}
	}
	plan := analysis.BuildSCCWaves(m, infos, true)
	if len(plan.WaveGroups) <= 1 {
		return nil, nil, nil, nil
	}
	initClobbers = make([]irCalleeClobber, n)
	for i, gw := range plan.GlobalWrites {
		if gw.Valid {
			initClobbers[i].WrittenGlobals = gw.WrittenGlobals
			initClobbers[i].WritesHighGlobal = gw.WritesHighGlobal
			initClobbers[i].NoMemWrite = gw.NoMemWrite
			initClobbers[i].NoGCWrite = gw.NoGCWrite
			initClobbers[i].GlobalsValid = true
		}
	}
	return plan.WaveGroups, plan.FuncWave, plan.CallsImport, initClobbers
}

// computeAMD64RailIRClobbers computes the exact conservative GP and FP register
// masks written by a RailIR-compiled function body (excluding direct callees'
// transitive clobbers, which are unioned by recordAMD64ClobberSummaryInto).
func computeAMD64RailIRClobbers(ir *irFunc, calleeSavedGP, calleeSavedFP regMask, calleeSavedABI, guardMode bool) (gp, fp regMask) {
	gp = regMask(1<<RAX | 1<<RCX | 1<<RDX)
	if !guardMode {
		gp = gp.add(R15)
	}
	fp = regMask(ir.SIMDClobFP)
	gp |= regMask(ir.SIMDClobGP)
	for i := range ir.AltHomes {
		ah := ir.AltHomes[i]
		if ah.Kind == irAltHi32 {
			gp = gp.add(Reg(ah.Reg))
		} else if ah.Kind != irAltNone {
			fp = fp.add(Reg(ah.Reg))
		}
	}
	for i := range ir.Nodes {
		nd := &ir.Nodes[i]
		if nd.Dead {
			continue
		}
		if Reg(nd.PhysReg) != regNone {
			if nd.Typ.IsFPBank() {
				fp = fp.add(Reg(nd.PhysReg))
			} else {
				gp = gp.add(Reg(nd.PhysReg))
			}
		}
		if nd.Typ.IsFPBank() {
			fp |= regMask(1<<0 | 1<<1)
		}
		switch nd.Op {
		case irMemCopy, irMemFill:
			fp |= regMask(1<<0 | 1<<1)
		case irF32Eq, irF32Ne, irF32Lt, irF32Gt, irF32Le, irF32Ge,
			irF64Eq, irF64Ne, irF64Lt, irF64Gt, irF64Le, irF64Ge,
			irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
			irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
			irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
			irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
			irI32ReinterpretF32, irI64ReinterpretF64:
			fp |= regMask(1<<0 | 1<<1)
		case irCall:
			nGP, nFP := 0, 0
			for ai := uint16(0); ai < nd.Arg1; ai++ {
				if ir.Nodes[ir.ExtraArgs[nd.Arg0+ai]].Typ.IsFloat() {
					if nFP < len(fpArgRegs) {
						fp = fp.add(fpArgRegs[nFP])
					}
					nFP++
				} else {
					if nGP < len(intArgRegs) {
						gp = gp.add(intArgRegs[nGP])
					}
					nGP++
				}
			}
			if machineType(nd.Typ) != mtNone {
				if nd.Typ.IsFloat() {
					fp = fp.add(fpArgRegs[0])
				} else {
					gp = gp.add(intArgRegs[0])
				}
			}
		}
	}
	if calleeSavedABI {
		gp &^= calleeSavedGP
		fp &^= calleeSavedFP
	}
	return gp, fp
}

// recordAMD64ClobberSummaryInto records the transitive GP and FP clobber mask
// for a compiled AMD64 function i in wave myWave, unioning its own register
// writes with the verified summaries of all direct internal callees in earlier
// waves.
func recordAMD64ClobberSummaryInto(i int, rl []callReloc, h funcHints, hasImportCall bool, railIRClobber irCalleeClobber, calleeSavedGP, calleeSavedFP regMask, readFrom, writeTo []irCalleeClobber, myWave uint32, funcWave []uint32) {
	if hasImportCall || h.flags.has(hintModuleEH|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall() {
		return
	}
	if !railIRClobber.Valid {
		// Preserve any pre-computed static summary (e.g. pure int leaf or writtenGlobals) if present.
		if readFrom[i].Valid || readFrom[i].GlobalsValid {
			writeTo[i] = readFrom[i]
		}
		return
	}
	cgp, cfp := railIRClobber.GP, railIRClobber.FP
	wg := readFrom[i].WrittenGlobals
	wh := readFrom[i].WritesHighGlobal
	gValid := readFrom[i].GlobalsValid
	for _, r := range rl {
		if r.gcStub != 0 || !r.internal {
			if readFrom[i].GlobalsValid {
				writeTo[i].WrittenGlobals = readFrom[i].WrittenGlobals
				writeTo[i].WritesHighGlobal = readFrom[i].WritesHighGlobal
				writeTo[i].NoMemWrite = readFrom[i].NoMemWrite
				writeTo[i].NoGCWrite = readFrom[i].NoGCWrite
				writeTo[i].GlobalsValid = true
			}
			return
		}
		tgt := int(r.target)
		if tgt < 0 || tgt >= len(readFrom) || funcWave[tgt] >= myWave || !readFrom[tgt].Valid {
			if readFrom[i].GlobalsValid {
				writeTo[i].WrittenGlobals = readFrom[i].WrittenGlobals
				writeTo[i].WritesHighGlobal = readFrom[i].WritesHighGlobal
				writeTo[i].NoMemWrite = readFrom[i].NoMemWrite
				writeTo[i].NoGCWrite = readFrom[i].NoGCWrite
				writeTo[i].GlobalsValid = true
			}
			return
		}
		cgp |= readFrom[tgt].GP
		cfp |= readFrom[tgt].FP
		if !gValid {
			continue
		}
		if readFrom[tgt].GlobalsValid {
			wg |= readFrom[tgt].WrittenGlobals
			if readFrom[tgt].WritesHighGlobal {
				wh = true
			}
		} else {
			gValid = false
		}
	}
	if calleeSavedGP != 0 {
		cgp &^= t2.RegMask(calleeSavedGP)
		cfp &^= t2.RegMask(calleeSavedFP)
	}
	writeTo[i] = irCalleeClobber{
		GP:               t2.RegMask(cgp),
		FP:               t2.RegMask(cfp),
		WrittenGlobals:   wg,
		Valid:            true,
		GlobalsValid:     gValid,
		WritesHighGlobal: wh,
		NoMemWrite:       readFrom[i].NoMemWrite,
		NoGCWrite:        readFrom[i].NoGCWrite,
	}
}
