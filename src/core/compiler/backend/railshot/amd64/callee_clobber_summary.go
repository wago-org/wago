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
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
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
func buildModuleSCCWavesAMD64(m *wasm.Module, allHints []funcHints, hostAdapters []bool, inlineTargets inlineTargetTable) (waveGroups [][]int, funcWave []uint32, callsImport []bool, initClobbers []irCalleeClobber) {
	n := len(m.Code)
	if !waveClobberSummaryEnabledAMD64 || n <= 1 {
		return nil, nil, nil, nil
	}
	hasLeaf, hasCaller := false, false
	for i := 0; i < n; i++ {
		if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
			continue
		}
		if isWave0LeafAMD64(allHints[i]) {
			hasLeaf = true
		} else {
			hasCaller = true
		}
		if hasLeaf && hasCaller {
			break
		}
	}
	if !hasLeaf || !hasCaller {
		return nil, nil, nil, nil
	}
	if n >= 24 {
		var w0, w1 []int
		funcWave = make([]uint32, n)
		callsImport = make([]bool, n)
		for i := 0; i < n; i++ {
			if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
				continue
			}
			if isWave0LeafAMD64(allHints[i]) {
				w0 = append(w0, i)
				funcWave[i] = 0
			} else {
				w1 = append(w1, i)
				funcWave[i] = 1
				callsImport[i] = true
			}
		}
		if len(w0) == 0 || len(w1) == 0 {
			return nil, nil, nil, nil
		}
		if n <= 512 {
			initClobbers = make([]irCalleeClobber, n)
			imported := m.ImportedFuncCount()
			classifier := wasm.NewModuleInstructionClassifier(m, true)
			edges := make([][]int, n)
			ownWG := make([]uint64, n)
			ownWH := make([]bool, n)
			failed := make([]bool, n)
			for i := 0; i < n; i++ {
				h := allHints[i]
				if h.flags.has(hintModuleEH|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall() {
					failed[i] = true
					continue
				}
				body := m.Code[i].BodyBytes
				if len(body) == 0 {
					continue
				}
				needCalls := h.flags.has(hintHasCall)
				needGlobals := bytes.IndexByte(body, 0x24) >= 0
				if !needCalls && !needGlobals {
					continue
				}
				r := wasm.NewReader(body)
				var imm wasm.InstructionImmediate
				var callees []int
				for r.HasNext() {
					op, err := r.Byte()
					if err != nil {
						failed[i] = true
						break
					}
					if op == 0x24 {
						g, err := r.U32()
						if err != nil {
							failed[i] = true
							break
						}
						if g < 64 {
							ownWG[i] |= 1 << g
						} else {
							ownWH[i] = true
						}
						continue
					}
					if op == 0x10 {
						idx, err := r.U32()
						if err != nil {
							failed[i] = true
							break
						}
						local := int(idx) - imported
						if local < 0 || local >= n {
							failed[i] = true
							break
						}
						dup := false
						for _, prev := range callees {
							if prev == local {
								dup = true
								break
							}
						}
						if !dup {
							callees = append(callees, local)
						}
						continue
					}
					if classifier.ClassifyInto(r, op, &imm) != nil {
						failed[i] = true
						break
					}
				}
				if !failed[i] {
					edges[i] = callees
				}
			}
			gWaves, gNumWaves := shared.ComputeSCCWaves(n, edges)
			gLists := make([][]int, gNumWaves)
			for i := 0; i < n; i++ {
				gLists[gWaves[i]] = append(gLists[gWaves[i]], i)
			}
			wgArr := make([]uint64, n)
			whArr := make([]bool, n)
			okArr := make([]bool, n)
			for w := uint32(0); w < gNumWaves; w++ {
				wl := gLists[w]
				hasIntra := false
				for _, i := range wl {
					if failed[i] {
						continue
					}
					wg, wh, ok := ownWG[i], ownWH[i], true
					for _, tgt := range edges[i] {
						if gWaves[tgt] > w {
							ok = false
							break
						}
						if gWaves[tgt] == w {
							hasIntra = true
							continue
						}
						if !initClobbers[tgt].GlobalsValid {
							ok = false
							break
						}
						wg |= initClobbers[tgt].WrittenGlobals
						wh = wh || initClobbers[tgt].WritesHighGlobal
					}
					if ok {
						wgArr[i], whArr[i], okArr[i] = wg, wh, true
					}
				}
				if hasIntra {
					converged := false
					for iter := 0; iter < 16; iter++ {
						changed := false
						for _, i := range wl {
							if !okArr[i] {
								continue
							}
							for _, tgt := range edges[i] {
								if gWaves[tgt] != w {
									continue
								}
								if !okArr[tgt] {
									okArr[i] = false
									changed = true
									break
								}
								nwg, nwh := wgArr[i]|wgArr[tgt], whArr[i] || whArr[tgt]
								if nwg != wgArr[i] || nwh != whArr[i] {
									wgArr[i], whArr[i], changed = nwg, nwh, true
								}
							}
						}
						if !changed {
							converged = true
							break
						}
					}
					if !converged {
						for _, i := range wl {
							okArr[i] = false
						}
					}
				}
				for _, i := range wl {
					if okArr[i] {
						initClobbers[i].WrittenGlobals = wgArr[i]
						initClobbers[i].WritesHighGlobal = whArr[i]
						initClobbers[i].GlobalsValid = true
					}
				}
			}
			return [][]int{w0, w1}, funcWave, callsImport, initClobbers
		}
		return [][]int{w0, w1}, funcWave, callsImport, nil
	}
	imported := m.ImportedFuncCount()
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	edges := make([][]int, n)
	callsImport = make([]bool, n)
	ownWrittenGlobals := make([]uint64, n)
	ownWritesHigh := make([]bool, n)
	scanFailed := make([]bool, n)
	for i := 0; i < n; i++ {
		h := allHints[i]
		needCalls := h.flags.has(hintHasCall) && !h.flags.has(hintModuleEH|hintHasTailCall) && !h.hasNonDirectCall() && !h.hasUnsupportedDynamicCall()
		body := m.Code[i].BodyBytes
		if len(body) == 0 {
			continue
		}
		needGlobals := bytes.IndexByte(body, 0x24) >= 0
		if !needCalls && !needGlobals {
			continue
		}
		r := wasm.NewReader(body)
		var imm wasm.InstructionImmediate
		var callees []int
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				scanFailed[i] = true
				break
			}
			if op == 0x24 { // global.set
				g, err := r.U32()
				if err != nil {
					scanFailed[i] = true
					break
				}
				if g < 64 {
					ownWrittenGlobals[i] |= 1 << g
				} else {
					ownWritesHigh[i] = true
				}
				continue
			}
			if op == 0x10 { // call
				idx, err := r.U32()
				if err != nil {
					scanFailed[i] = true
					break
				}
				local := int(idx) - imported
				if local < 0 {
					callsImport[i] = true
				} else if local < n {
					dup := false
					for _, prev := range callees {
						if prev == local {
							dup = true
							break
						}
					}
					if !dup {
						callees = append(callees, local)
					}
				}
				continue
			}
			if classifier.ClassifyInto(r, op, &imm) != nil {
				scanFailed[i] = true
				break
			}
		}
		if !callsImport[i] {
			edges[i] = callees
		}
	}
	waves, numWaves := shared.ComputeSCCWaves(n, edges)
	if numWaves <= 1 {
		return nil, nil, nil, nil
	}
	// Compute exact transitive writtenGlobals (including recursive SCCs) from
	// the Wasm call graph in topological wave order.
	initClobbers = make([]irCalleeClobber, n)
	waveLists := make([][]int, numWaves)
	for i := 0; i < n; i++ {
		waveLists[waves[i]] = append(waveLists[waves[i]], i)
	}
	wgArr := make([]uint64, n)
	whArr := make([]bool, n)
	okArr := make([]bool, n)
	for w := uint32(0); w < numWaves; w++ {
		wl := waveLists[w]
		hasIntra := false
		for _, i := range wl {
			h := allHints[i]
			if scanFailed[i] || callsImport[i] || h.flags.has(hintModuleEH|hintHasTailCall) || h.hasNonDirectCall() || h.hasUnsupportedDynamicCall() {
				continue
			}
			wg := ownWrittenGlobals[i]
			wh := ownWritesHigh[i]
			ok := true
			for _, tgt := range edges[i] {
				if waves[tgt] > w {
					ok = false
					break
				}
				if waves[tgt] == w {
					hasIntra = true
					continue
				}
				if !initClobbers[tgt].GlobalsValid {
					ok = false
					break
				}
				wg |= initClobbers[tgt].WrittenGlobals
				if initClobbers[tgt].WritesHighGlobal {
					wh = true
				}
			}
			if ok {
				wgArr[i] = wg
				whArr[i] = wh
				okArr[i] = true
			}
		}
		if hasIntra {
			const maxFixedPoint = 16
			converged := false
			for iter := 0; iter < maxFixedPoint; iter++ {
				changed := false
				for _, i := range wl {
					if !okArr[i] {
						continue
					}
					for _, tgt := range edges[i] {
						if waves[tgt] != w {
							continue
						}
						if !okArr[tgt] {
							okArr[i] = false
							changed = true
							break
						}
						nwg := wgArr[i] | wgArr[tgt]
						nwh := whArr[i] || whArr[tgt]
						if nwg != wgArr[i] || nwh != whArr[i] {
							wgArr[i] = nwg
							whArr[i] = nwh
							changed = true
						}
					}
				}
				if !changed {
					converged = true
					break
				}
			}
			if !converged {
				for _, i := range wl {
					okArr[i] = false
				}
			}
		}
		for _, i := range wl {
			if okArr[i] {
				initClobbers[i].WrittenGlobals = wgArr[i]
				initClobbers[i].WritesHighGlobal = whArr[i]
				initClobbers[i].GlobalsValid = true
			}
		}
	}
	const maxWaves = 8
	if numWaves > maxWaves {
		for i := range waves {
			if waves[i] >= maxWaves {
				waves[i] = maxWaves - 1
			}
		}
		numWaves = maxWaves
	}
	counts := make([]int, numWaves)
	for i := 0; i < n; i++ {
		if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
			continue
		}
		counts[waves[i]]++
	}
	groups := make([][]int, numWaves)
	for w := uint32(0); w < numWaves; w++ {
		if counts[w] > 0 {
			groups[w] = make([]int, 0, counts[w])
		}
	}
	for i := 0; i < n; i++ {
		if inlineTargets.omitStandaloneBody(i, hostAdapters[i]) {
			continue
		}
		groups[waves[i]] = append(groups[waves[i]], i)
	}
	return groups, waves, callsImport, initClobbers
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
			if nd.Typ.IsFloat() {
				fp = fp.add(Reg(nd.PhysReg))
			} else {
				gp = gp.add(Reg(nd.PhysReg))
			}
		}
		if nd.Typ.IsFloat() {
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
				writeTo[i].GlobalsValid = true
			}
			return
		}
		tgt := int(r.target)
		if tgt < 0 || tgt >= len(readFrom) || funcWave[tgt] >= myWave || !readFrom[tgt].Valid {
			if readFrom[i].GlobalsValid {
				writeTo[i].WrittenGlobals = readFrom[i].WrittenGlobals
				writeTo[i].WritesHighGlobal = readFrom[i].WritesHighGlobal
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
	}
}
