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

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var floatConstRankingEnabled = os.Getenv("WAGO_AMD64_FLOAT_CONST_RANKING") != "0"

const floatConstRankingMaxBytes = 4096

// Port ARM64's conservative frequency choice without changing cache ownership:
// both registers are initialized at entry and remain reserved. Larger bodies
// keep the first-two scan. Thirty-two distinct candidates fit fixed scratch;
// overflow restores first-seen choices rather than ranking an incomplete set.
func (f *fn) rankFloatConsts(code []byte) (choice [2]storage, count int, changed bool) {
	var candidates [32]struct {
		bits int64
		n    uint16
		typ  machineType
	}
	n := 0
	first := func() {
		count = min(n, len(choice))
		for i := 0; i < count; i++ {
			choice[i] = storage{kind: stConst, typ: candidates[i].typ, cval: candidates[i].bits}
		}
	}
	r := wasm.NewReader(code)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		var typ machineType
		var bits int64
		switch op {
		case 0x43:
			value, err := r.LEU32()
			if err != nil {
				return choice, 0, false
			}
			typ, bits = mtF32, int64(value)
		case 0x44:
			value, err := r.LEU64()
			if err != nil {
				return choice, 0, false
			}
			typ, bits = mtF64, int64(value)
		default:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return choice, 0, false
			}
			continue
		}
		at := 0
		for at < n && (candidates[at].typ != typ || candidates[at].bits != bits) {
			at++
		}
		if at == n {
			if n == len(candidates) {
				first()
				return
			}
			candidates[at].typ, candidates[at].bits = typ, bits
			n++
		}
		candidates[at].n++
	}
	first()
	if n <= 2 {
		return
	}
	best := [2]int{-1, -1}
	for i := 0; i < n; i++ {
		if best[0] < 0 || candidates[i].n > candidates[best[0]].n {
			best[1], best[0] = best[0], i
		} else if best[1] < 0 || candidates[i].n > candidates[best[1]].n {
			best[1] = i
		}
	}
	// Static occurrence count is only a proxy for loop heat. Preserve the old
	// order unless the new pair has at least twice the combined occurrences.
	if int(candidates[best[0]].n)+int(candidates[best[1]].n) < 2*(int(candidates[0].n)+int(candidates[1].n)) {
		return
	}
	for i, at := range best {
		choice[i] = storage{kind: stConst, typ: candidates[at].typ, cval: candidates[at].bits}
	}
	changed = best != [2]int{0, 1}
	return
}

// preloadExtraLoopFloatConsts hoists up to 4 additional repeated loop float
// constants (slots 2..5) whenever ample free XMM registers remain.
func (f *fn) preloadExtraLoopFloatConsts(code []byte) {
	if len(f.fconsts) >= maxExtraLoopFConsts || f.freeFRegCount() <= extraFConstFreeReserve {
		return
	}
	var cands [32]struct {
		bits     int64
		loopUses uint16
		typ      machineType
	}
	n := 0
	loopDepth := 0
	var blockStack [64]bool
	bDepth := 0
	r := wasm.NewReader(code)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		switch op {
		case 0x02, 0x04:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			if bDepth < len(blockStack) {
				blockStack[bDepth] = false
				bDepth++
			}
		case 0x03:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
			if bDepth < len(blockStack) {
				blockStack[bDepth] = true
				bDepth++
			}
			loopDepth++
		case 0x0b:
			if bDepth > 0 {
				bDepth--
				if blockStack[bDepth] && loopDepth > 0 {
					loopDepth--
				}
			}
		case 0x43, 0x44:
			var typ machineType
			var bits int64
			if op == 0x43 {
				v, err := r.LEU32()
				if err != nil {
					return
				}
				typ, bits = mtF32, int64(v)
			} else {
				v, err := r.LEU64()
				if err != nil {
					return
				}
				typ, bits = mtF64, int64(v)
			}
			if loopDepth == 0 || bits == 0 {
				continue
			}
			st := storage{kind: stConst, typ: typ, cval: bits}
			if _, ok := f.floatConstReg(st); ok {
				continue
			}
			at := 0
			for at < n && (cands[at].typ != typ || cands[at].bits != bits) {
				at++
			}
			if at == n {
				if n == len(cands) {
					continue
				}
				cands[at].typ, cands[at].bits = typ, bits
				n++
			}
			cands[at].loopUses++
		default:
			if err := f.classifier.SkipImmediate(r, op); err != nil {
				return
			}
		}
	}
	for len(f.fconsts) < maxExtraLoopFConsts && f.freeFRegCount() > extraFConstFreeReserve {
		best := -1
		for i := 0; i < n; i++ {
			if cands[i].loopUses >= 2 && (best < 0 || cands[i].loopUses > cands[best].loopUses) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		st := storage{kind: stConst, typ: cands[best].typ, cval: cands[best].bits}
		cands[best].loopUses = 0
		if _, ok := f.preloadFloatConstWithLimit(st, maxExtraLoopFConsts, extraFConstFreeReserve); ok {
			f.stats.peep("fp-cache-extra-repeated")
		} else {
			break
		}
	}
}
