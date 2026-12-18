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
	"slices"
	"strings"
	"sync/atomic"
)

type irAltHomeKind uint8

const (
	irAltNone     irAltHomeKind = iota
	irAltFPScalar               // scalar XMM home (MOVD/MOVQ; bits 0..63 only)
	irAltFPLane32               // 32-bit XMM lane 0..3 (PINSRD/PEXTRD; SSE4.1)
	irAltFPLane64               // 64-bit XMM lane 0..1 (PINSRQ/PEXTRQ; SSE4.1)
)

type irAltHome struct {
	kind irAltHomeKind
	reg  Reg
	lane uint8
}

type irPosRange struct {
	start int32
	end   int32
}

type amd64AltHomePolicy struct {
	enableTierB1 bool // scalar XMM spill (MOVD/MOVQ)
	enableTierB2 bool // multi-lane XMM packing (PINSRD/PEXTRD, PINSRQ/PEXTRQ)
	enableTierD  bool // stack-slot re-compaction
}

func defaultAMD64AltHomePolicy() amd64AltHomePolicy {
	// On x86-64 (especially Zen 3 / modern Intel), GP register pressure is high
	// (10-12 allocatable GP regs) while XMM2..XMM15 (14 regs) are plentiful and
	// MOVD/MOVQ GP<->XMM is 2-3 cycles with zero EFLAGS clobber.
	p := amd64AltHomePolicy{
		enableTierB1: true,
		enableTierB2: true,
		enableTierD:  true,
	}
	v := strings.TrimSpace(strings.ToLower(os.Getenv("WAGO_AMD64_ALT_HOME")))
	switch v {
	case "", "default", "b1b2", "all":
		return p
	case "off", "0", "false", "none":
		return amd64AltHomePolicy{}
	case "b1":
		return amd64AltHomePolicy{enableTierB1: true, enableTierD: true}
	}
	return p
}

var amd64AltHomeCfg = defaultAMD64AltHomePolicy()

// SetAMD64AltHomeMode overrides the active AMD64 alt-home policy (used by tests/benchmarks).
func SetAMD64AltHomeMode(mode string) {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case "off", "0", "false", "none":
		amd64AltHomeCfg = amd64AltHomePolicy{}
	case "b1":
		amd64AltHomeCfg = amd64AltHomePolicy{enableTierB1: true, enableTierD: true}
	default:
		amd64AltHomeCfg = amd64AltHomePolicy{enableTierB1: true, enableTierB2: true, enableTierD: true}
	}
}

// AMD64AltHomeAuditStats tracks alt-home spill elimination across compiled functions.
type AMD64AltHomeAuditStats struct {
	SpillingFuncs  atomic.Int64
	TotalGPSpills  atomic.Int64
	TierB1Assigned atomic.Int64
	TierB2Assigned atomic.Int64
	SlotsSaved     atomic.Int64
}

var GlobalAMD64AltHomeAudit AMD64AltHomeAuditStats

func rangesOverlapAMD64(rs []irPosRange, s, e int32) bool {
	for _, r := range rs {
		if !(e <= r.start || s >= r.end) {
			return true
		}
	}
	return false
}

// assignAltSpillHomes promotes stack-spilled GP values into unused XMM registers
// (Tier B1: MOVD/MOVQ; Tier B2: multi-lane PINSRD/PEXTRD / PINSRQ/PEXTRQ) and
// re-compacts any remaining stack spill slots (Tier D).
// Fast path: returns immediately with zero work when f.numSpillGP == 0.
func (f *irFunc) assignAltSpillHomes(calleeSavedFP regMask, hasSSE41 bool) {
	cfg := amd64AltHomeCfg
	if f.numSpillGP == 0 || (!cfg.enableTierB1 && !cfg.enableTierB2) {
		return
	}

	nNodes := len(f.nodes)
	if nNodes == 0 {
		return
	}

	// Build exact [start, end] map from f.intervals.
	ivStart := irArenaMake[int32](f.tmpArena, nNodes)
	ivEnd := irArenaMake[int32](f.tmpArena, nNodes)
	for i := range ivStart {
		ivStart[i] = -1
		ivEnd[i] = -1
	}
	for idx := range f.intervals {
		iv := &f.intervals[idx]
		v := int(iv.val)
		if v >= 0 && v < nNodes {
			if ivStart[v] < 0 || iv.start < ivStart[v] {
				ivStart[v] = iv.start
			}
			if iv.end > ivEnd[v] {
				ivEnd[v] = iv.end
			}
		}
	}

	// Collect spilled GP candidates and native FP busy ranges.
	type spillCand struct {
		v      uint16
		start  int32
		end    int32
		weight int64
		is64   bool
		clobFP regMask
	}
	var cands []spillCand
	var nativeFPBusy [16][]irPosRange
	var fpBusy [16][]irPosRange

	for i := 0; i < nNodes; i++ {
		nd := &f.nodes[i]
		if nd.dead {
			continue
		}
		if nd.typ.isFloat() {
			if nd.physReg != regNone && int(nd.physReg) < 16 {
				s, e := ivStart[i], ivEnd[i]
				if s < 0 {
					s, e = 0, 1<<30
				}
				r := irPosRange{start: s, end: e}
				nativeFPBusy[nd.physReg] = append(nativeFPBusy[nd.physReg], r)
				fpBusy[nd.physReg] = append(fpBusy[nd.physReg], r)
			}
			continue
		}
		if ivStart[i] < 0 {
			continue
		}
		if nd.physReg != regNone || nd.homeSlot == railIRNoSlot || nd.remat || nd.op.isConst() {
			continue
		}
		// Compute FP registers clobbered by any call site strictly inside [start, end].
		var clob regMask
		s, e := ivStart[i], ivEnd[i]
		for ci := range f.callSites {
			cs := &f.callSites[ci]
			if cs.nodeID == uint16(i) {
				continue
			}
			if s <= cs.pos && cs.pos <= e {
				clob |= cs.clobFP
			}
		}
		var w int64 = 1
		if i < len(f.raWeight) && f.raWeight[i] > 0 {
			w = int64(f.raWeight[i])
		}
		cands = append(cands, spillCand{
			v:      uint16(i),
			start:  s,
			end:    e,
			weight: w,
			is64:   nd.typ == mtI64,
			clobFP: clob,
		})
	}

	if len(cands) == 0 {
		return
	}

	GlobalAMD64AltHomeAudit.SpillingFuncs.Add(1)
	GlobalAMD64AltHomeAudit.TotalGPSpills.Add(int64(len(cands)))

	// Sort hottest candidates first so hot spills get 1-insn Tier B1 scalar XMM.
	slices.SortFunc(cands, func(a, b spillCand) int {
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		return int(a.v) - int(b.v)
	})

	// Build XMM candidate pool: XMM2..XMM15 (XMM0, XMM1 are reserved FP scratch).
	// Prefer caller-saved XMM regs first, then callee-saved XMM regs (Tier B1 only!).
	var xmmPool [14]Reg
	nPool := 0
	for r := Reg(2); r <= 15; r++ {
		if !calleeSavedFP.has(r) {
			xmmPool[nPool] = r
			nPool++
		}
	}
	for r := Reg(2); r <= 15; r++ {
		if calleeSavedFP.has(r) {
			xmmPool[nPool] = r
			nPool++
		}
	}

	// Per-XMM multi-lane state:
	//   fpMode[r] == 0: unused by alt-home
	//   fpMode[r] == 1: Tier B1 scalar (lane 0 only, MOVD/MOVQ; fpLane0Node[r] tracks node)
	//   fpMode[r] == 2: Tier B2 4x32-bit (PINSRD/PEXTRD)
	//   fpMode[r] == 3: Tier B2 2x64-bit (PINSRQ/PEXTRQ)
	var fpMode [16]uint8
	var fpLane0Node [16]uint16
	var fpLane0Is64 [16]bool
	var fpLaneBusy [16][4][]irPosRange

	altHomes := irArenaMake[irAltHome](f.arena, nNodes)
	assigned := 0

	for _, c := range cands {
		placed := false

		// Tier B1: dedicated scalar XMM register (MOVD/MOVQ).
		if cfg.enableTierB1 {
			for pi := 0; pi < nPool; pi++ {
				r := xmmPool[pi]
				if c.clobFP.has(r) || fpMode[r] != 0 {
					continue
				}
				if rangesOverlapAMD64(fpBusy[r], c.start, c.end) {
					continue
				}
				altHomes[c.v] = irAltHome{kind: irAltFPScalar, reg: r}
				f.nodes[c.v].homeSlot = railIRNoSlot
				rng := irPosRange{start: c.start, end: c.end}
				fpBusy[r] = append(fpBusy[r], rng)
				fpLaneBusy[r][0] = append(fpLaneBusy[r][0], rng)
				fpMode[r] = 1
				fpLane0Node[r] = c.v
				fpLane0Is64[r] = c.is64
				if calleeSavedFP.has(r) {
					f.usedCSFP = f.usedCSFP.add(r)
				}
				GlobalAMD64AltHomeAudit.TierB1Assigned.Add(1)
				assigned++
				placed = true
				break
			}
		}
		if placed {
			continue
		}

		// Tier B2: multi-lane XMM packing (PINSRD/PEXTRD for 4xi32, PINSRQ/PEXTRQ for 2xi64).
		// Caller-saved XMM regs only (calleeSaveFP only preserves low 64 bits!).
		if cfg.enableTierB2 && hasSSE41 {
			wantMode := uint8(2)
			nLanes := 4
			laneKind := irAltFPLane32
			if c.is64 {
				wantMode = 3
				nLanes = 2
				laneKind = irAltFPLane64
			}
			for pi := 0; pi < nPool; pi++ {
				r := xmmPool[pi]
				if calleeSavedFP.has(r) || c.clobFP.has(r) {
					continue
				}
				if rangesOverlapAMD64(nativeFPBusy[r], c.start, c.end) {
					continue
				}
				if fpMode[r] == 1 {
					if fpLane0Is64[r] != c.is64 {
						continue
					}
					// Upgrade lane 0 from scalar MOVD/MOVQ to PINSRD/PINSRQ so writes preserve upper lanes.
					l0 := fpLane0Node[r]
					if c.is64 {
						altHomes[l0].kind = irAltFPLane64
					} else {
						altHomes[l0].kind = irAltFPLane32
					}
					altHomes[l0].lane = 0
					fpMode[r] = wantMode
				} else if fpMode[r] != wantMode {
					continue
				}
				foundLane := -1
				for l := 0; l < nLanes; l++ {
					if !rangesOverlapAMD64(fpLaneBusy[r][l], c.start, c.end) {
						foundLane = l
						break
					}
				}
				if foundLane < 0 {
					continue
				}
				altHomes[c.v] = irAltHome{kind: laneKind, reg: r, lane: uint8(foundLane)}
				f.nodes[c.v].homeSlot = railIRNoSlot
				rng := irPosRange{start: c.start, end: c.end}
				fpBusy[r] = append(fpBusy[r], rng)
				fpLaneBusy[r][foundLane] = append(fpLaneBusy[r][foundLane], rng)
				GlobalAMD64AltHomeAudit.TierB2Assigned.Add(1)
				assigned++
				placed = true
				break
			}
		}
	}

	if assigned == 0 {
		return
	}
	f.altHomes = altHomes

	// Tier D: re-compact remaining stack-spilled GP slots and rebase FP spill slots.
	if cfg.enableTierD {
		oldNumGP := f.numSpillGP
		var remGP []uint16
		for i := 0; i < nNodes; i++ {
			nd := &f.nodes[i]
			if nd.dead || nd.typ.isFloat() || nd.physReg != regNone || nd.homeSlot == railIRNoSlot || altHomes[i].kind != irAltNone {
				continue
			}
			remGP = append(remGP, uint16(i))
		}
		var slotBusy [][]irPosRange
		for _, v := range remGP {
			s, e := ivStart[v], ivEnd[v]
			if s < 0 {
				s, e = 0, 1<<30
			}
			chosen := -1
			for si := range slotBusy {
				if !rangesOverlapAMD64(slotBusy[si], s, e) {
					chosen = si
					break
				}
			}
			if chosen < 0 {
				chosen = len(slotBusy)
				slotBusy = append(slotBusy, nil)
			}
			slotBusy[chosen] = append(slotBusy[chosen], irPosRange{start: s, end: e})
			f.nodes[v].homeSlot = int16(chosen)
		}
		newNumGP := len(slotBusy)
		if newNumGP < oldNumGP {
			delta := int16(oldNumGP - newNumGP)
			for i := 0; i < nNodes; i++ {
				nd := &f.nodes[i]
				if nd.dead || !nd.typ.isFloat() || nd.physReg != regNone || nd.homeSlot == railIRNoSlot {
					continue
				}
				if nd.homeSlot >= int16(oldNumGP) {
					nd.homeSlot -= delta
				}
			}
			f.numSpillGP = newNumGP
			GlobalAMD64AltHomeAudit.SlotsSaved.Add(int64(delta))
		}
	}
}
