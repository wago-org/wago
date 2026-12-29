// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package analysis

import (
	"bytes"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// SCCFuncInfo summarizes the per-function flags needed by BuildSCCWaves.
type SCCFuncInfo struct {
	OmitStandalone bool
	IsWave0Leaf    bool
	HasDirectCall  bool
	OpaqueGlobals  bool // true if non-direct call, import call, EH, or tail transfer prevents exact writtenGlobals
}

// GlobalWriteSummary records the exact transitive set of globals written by a
// local function (computed purely from the Wasm call graph across SCC waves).
type GlobalWriteSummary struct {
	WrittenGlobals   uint64
	WritesHighGlobal bool
	Valid            bool
}

// SCCWavePlan is the arch-neutral output of BuildSCCWaves.
type SCCWavePlan struct {
	WaveGroups    [][]int
	FuncWave      []uint32
	CallsImport   []bool
	GlobalWrites  []GlobalWriteSummary
	IncludeOmit2W bool
}

// ScanLeafWrittenGlobals scans a call-free Wasm body for `global.set` opcodes.
func ScanLeafWrittenGlobals(body []byte, classifier *wasm.ModuleInstructionClassifier) (mask uint64, high bool, ok bool) {
	if len(body) == 0 || bytes.IndexByte(body, 0x24) < 0 {
		return 0, false, true
	}
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return 0, false, false
		}
		if op == 0x24 { // global.set
			g, err := r.U32()
			if err != nil {
				return 0, false, false
			}
			if g < 64 {
				mask |= 1 << g
			} else {
				high = true
			}
			continue
		}
		if classifier.ClassifyInto(r, op, &imm) != nil {
			return 0, false, false
		}
	}
	return mask, high, true
}

// BuildSCCWaves partitions module functions into deterministic topological
// Tarjan SCC waves and computes exact transitive writtenGlobals across the
// call graph (including self-recursive and mutually-recursive SCCs).
// Returns an empty plan (WaveGroups == nil) when only one wave exists.
func BuildSCCWaves(m *wasm.Module, infos []SCCFuncInfo, skipOmittedInTwoWave bool) SCCWavePlan {
	n := len(m.Code)
	if n <= 1 || len(infos) != n {
		return SCCWavePlan{}
	}
	hasLeaf, hasCaller := false, false
	for i := 0; i < n; i++ {
		if infos[i].OmitStandalone {
			continue
		}
		if infos[i].IsWave0Leaf {
			hasLeaf = true
		} else {
			hasCaller = true
		}
		if hasLeaf && hasCaller {
			break
		}
	}
	if !hasLeaf || !hasCaller {
		return SCCWavePlan{}
	}

	imported := m.ImportedFuncCount()

	// Fast 2-wave partition for larger multi-function modules (n >= 24):
	// Wave 0 = pure leaves, Wave 1 = all callers, plus exact transitive
	// writtenGlobals for n <= 512.
	if n >= 24 {
		var w0, w1 []int
		funcWave := make([]uint32, n)
		callsImport := make([]bool, n)
		for i := 0; i < n; i++ {
			if skipOmittedInTwoWave && infos[i].OmitStandalone {
				continue
			}
			if infos[i].IsWave0Leaf {
				w0 = append(w0, i)
				funcWave[i] = 0
			} else {
				w1 = append(w1, i)
				funcWave[i] = 1
				callsImport[i] = true
			}
		}
		if len(w0) == 0 || len(w1) == 0 {
			return SCCWavePlan{}
		}
		gWrites := make([]GlobalWriteSummary, n)
		if n <= 512 {
			computeTransitiveGlobalWrites(m, imported, infos, gWrites, callsImport, false)
		} else {
			var classifier wasm.ModuleInstructionClassifier
			classifierInit := false
			for _, i := range w0 {
				body := m.Code[i].BodyBytes
				if len(body) == 0 || bytes.IndexByte(body, 0x24) < 0 {
					gWrites[i].Valid = true
					continue
				}
				if !classifierInit {
					classifier = wasm.NewModuleInstructionClassifier(m, true)
					classifierInit = true
				}
				if wg, wh, ok := ScanLeafWrittenGlobals(body, &classifier); ok {
					gWrites[i] = GlobalWriteSummary{WrittenGlobals: wg, WritesHighGlobal: wh, Valid: true}
				}
			}
		}
		return SCCWavePlan{
			WaveGroups:   [][]int{w0, w1},
			FuncWave:     funcWave,
			CallsImport:  callsImport,
			GlobalWrites: gWrites,
		}
	}

	// Exact Tarjan SCC topological waves for smaller modules (n < 24).
	callsImport := make([]bool, n)
	gWrites := make([]GlobalWriteSummary, n)
	waves, numWaves := computeTransitiveGlobalWrites(m, imported, infos, gWrites, callsImport, true)
	if numWaves <= 1 {
		return SCCWavePlan{}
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
		if infos[i].OmitStandalone {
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
		if infos[i].OmitStandalone {
			continue
		}
		groups[waves[i]] = append(groups[waves[i]], i)
	}
	return SCCWavePlan{
		WaveGroups:   groups,
		FuncWave:     waves,
		CallsImport:  callsImport,
		GlobalWrites: gWrites,
	}
}

func computeTransitiveGlobalWrites(m *wasm.Module, imported int, infos []SCCFuncInfo, out []GlobalWriteSummary, callsImport []bool, recordCallsImport bool) ([]uint32, uint32) {
	n := len(m.Code)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	edges := make([][]int, n)
	edgePool := make([]int, 0, n*3)
	ownWG := make([]uint64, n)
	ownWH := make([]bool, n)
	failed := make([]bool, n)
	for i := 0; i < n; i++ {
		info := infos[i]
		if !recordCallsImport && info.OpaqueGlobals {
			failed[i] = true
			continue
		}
		body := m.Code[i].BodyBytes
		if len(body) == 0 {
			continue
		}
		needCalls := info.HasDirectCall && (!recordCallsImport || !info.OpaqueGlobals)
		needGlobals := bytes.IndexByte(body, 0x24) >= 0
		if !needCalls && !needGlobals {
			continue
		}
		r := wasm.NewReader(body)
		var imm wasm.InstructionImmediate
		edgeStart := len(edgePool)
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				failed[i] = true
				break
			}
			if op == 0x24 { // global.set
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
			if op == 0x10 { // call
				idx, err := r.U32()
				if err != nil {
					failed[i] = true
					break
				}
				local := int(idx) - imported
				if local < 0 {
					if recordCallsImport {
						callsImport[i] = true
					} else {
						failed[i] = true
						break
					}
				} else if local < n && needCalls {
					dup := false
					for _, prev := range edgePool[edgeStart:] {
						if prev == local {
							dup = true
							break
						}
					}
					if !dup {
						edgePool = append(edgePool, local)
					}
				}
				continue
			}
			if classifier.ClassifyInto(r, op, &imm) != nil {
				failed[i] = true
				break
			}
		}
		if !failed[i] && (!recordCallsImport || !callsImport[i]) && needCalls && len(edgePool) > edgeStart {
			edges[i] = edgePool[edgeStart:len(edgePool):len(edgePool)]
		} else {
			edgePool = edgePool[:edgeStart]
		}
	}

	waves, numWaves := shared.ComputeSCCWaves(n, edges)
	// Pack waveLists into a single contiguous backing slice (zero per-wave appends).
	waveCounts := make([]int, numWaves)
	for i := 0; i < n; i++ {
		waveCounts[waves[i]]++
	}
	waveFlat := make([]int, n)
	waveOff := make([]int, numWaves)
	cur := 0
	for w := uint32(0); w < numWaves; w++ {
		waveOff[w] = cur
		cur += waveCounts[w]
	}
	wavePos := make([]int, numWaves)
	copy(wavePos, waveOff)
	for i := 0; i < n; i++ {
		w := waves[i]
		waveFlat[wavePos[w]] = i
		wavePos[w]++
	}
	wgArr := make([]uint64, n)
	whArr := make([]bool, n)
	okArr := make([]bool, n)
	for w := uint32(0); w < numWaves; w++ {
		wl := waveFlat[waveOff[w] : waveOff[w]+waveCounts[w]]
		hasIntra := false
		for _, i := range wl {
			if failed[i] || infos[i].OpaqueGlobals || (recordCallsImport && callsImport[i]) {
				continue
			}
			wg, wh, ok := ownWG[i], ownWH[i], true
			for _, tgt := range edges[i] {
				if waves[tgt] > w {
					ok = false
					break
				}
				if waves[tgt] == w {
					hasIntra = true
					continue
				}
				if !out[tgt].Valid {
					ok = false
					break
				}
				wg |= out[tgt].WrittenGlobals
				wh = wh || out[tgt].WritesHighGlobal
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
						if waves[tgt] != w {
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
				out[i] = GlobalWriteSummary{
					WrittenGlobals:   wgArr[i],
					WritesHighGlobal: whArr[i],
					Valid:            true,
				}
			}
		}
	}
	return waves, numWaves
}
