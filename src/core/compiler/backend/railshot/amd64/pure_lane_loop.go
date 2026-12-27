// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"math/bits"
	"runtime"

	railcore "github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var pureLaneLoopEnabled = true

const (
	pureLaneMaxLocals     = 64
	pureLaneMaxNodes      = 512
	pureLaneMaxBody       = 1024
	pureLaneMaxStack      = 32
	pureLaneMaxInds       = 6
	pureLaneMaxAccs       = 6
	pureLaneMaxAccTerms   = 6
	pureLaneMaxLoadGroups = 6
)

type pureLaneLatch uint8

const (
	plLatchCountdown pureLaneLatch = iota
	plLatchNEUp
	plLatchNEDown
	plLatchLTU
)

type pureLaneAccKind uint8

const (
	plAccAdd pureLaneAccKind = iota
	plAccXor
	plAccFNV
)

type pureLaneNode struct {
	op      byte
	a, b, c int16
	v       uint32
	memOff  uint32
	loadGrp int8
}

type pureLaneInd struct {
	local int
	step  uint32
}

type pureLaneAcc struct {
	local   int
	kind    pureLaneAccKind
	nTerms  int
	terms   [pureLaneMaxAccTerms]int
	mulNode int
}

type pureLaneLoadGroup struct {
	indIdx   int
	invLocal int
	memOff   uint32
	step     uint32
	baseBias uint32
	span     uint32
}

type pureLanePlan struct {
	locals      int
	n           int
	nodes       [pureLaneMaxNodes]pureLaneNode
	values      [pureLaneMaxLocals]int
	entryRead   [pureLaneMaxLocals]bool
	written     uint64
	isIndLocal  [pureLaneMaxLocals]bool
	isAccLocal  [pureLaneMaxLocals]bool
	nInd        int
	inds        [pureLaneMaxInds]pureLaneInd
	counterInd  int
	latch       pureLaneLatch
	limitNode   int
	stepMag     uint32
	nAcc        int
	accs        [pureLaneMaxAccs]pureLaneAcc
	hasLoads    bool
	nLoadGroups int
	loadGroups  [pureLaneMaxLoadGroups]pureLaneLoadGroup
}

func (p *pureLanePlan) affineLoadAddr(x int) (indIdx, invLocal int, bias uint32, ok bool) {
	indIdx, invLocal = -1, -1
	var walk func(int, int) bool
	walk = func(id, d int) bool {
		if d > 16 {
			return false
		}
		nd := p.nodes[id]
		switch nd.op {
		case 0x41:
			bias += nd.v
			return true
		case 0x20:
			loc := int(nd.a)
			if p.isIndLocal[loc] {
				if indIdx >= 0 {
					return false
				}
				for i := 0; i < p.nInd; i++ {
					if p.inds[i].local == loc {
						if p.inds[i].step != 4 && p.inds[i].step != 8 {
							return false
						}
						indIdx = i
						return true
					}
				}
				return false
			}
			if p.written&(uint64(1)<<uint(loc)) == 0 {
				if invLocal >= 0 {
					return false
				}
				invLocal = loc
				return true
			}
			return false
		case 0x6a:
			return walk(int(nd.a), d+1) && walk(int(nd.b), d+1)
		default:
			return false
		}
	}
	return indIdx, invLocal, bias, walk(x, 0) && indIdx >= 0
}

func (f *fn) inspectPureLaneLoop(source *wasm.Reader) (*pureLanePlan, bool) {
	if f.nLocals == 0 || f.nLocals > pureLaneMaxLocals {
		return nil, false
	}
	p := &pureLanePlan{locals: f.nLocals, n: f.nLocals, counterInd: -1, limitNode: -1}
	for i := 0; i < f.nLocals; i++ {
		p.nodes[i] = pureLaneNode{op: 0x20, a: int16(i), loadGrp: -1}
		p.values[i] = i
	}
	scan := *source
	start := scan.Offset()
	var stack [pureLaneMaxStack]int
	depth := 0
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	addNode := func(nd pureLaneNode) int {
		if p.n == len(p.nodes) {
			return -1
		}
		nd.loadGrp = -1
		p.nodes[p.n] = nd
		p.n++
		return p.n - 1
	}

	var condID int
	matchedEnd := false
	for scan.Offset()-start < pureLaneMaxBody {
		op, err := scan.Byte()
		if err != nil {
			return nil, false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= f.nLocals || f.localType[x] != mtI32 {
				return nil, false
			}
			if op == 0x20 {
				if p.values[x] == int(x) {
					p.entryRead[x] = true
				}
				if !push(p.values[x]) {
					return nil, false
				}
			} else {
				if depth == 0 {
					return nil, false
				}
				p.values[x] = stack[depth-1]
				p.written |= uint64(1) << x
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			v, err := scan.I32()
			if err != nil || !push(addNode(pureLaneNode{op: op, v: uint32(v)})) {
				return nil, false
			}
		case 0x45: // i32.eqz
			if depth < 1 {
				return nil, false
			}
			x := addNode(pureLaneNode{op: op, a: int16(stack[depth-1])})
			if x < 0 {
				return nil, false
			}
			stack[depth-1] = x
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			if depth < 2 {
				return nil, false
			}
			depth -= 2
			if !push(addNode(pureLaneNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return nil, false
			}
		case 0x1b: // select
			if depth < 3 {
				return nil, false
			}
			depth -= 3
			if !push(addNode(pureLaneNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1]), c: int16(stack[depth+2])})) {
				return nil, false
			}
		case 0x28: // i32.load
			if depth == 0 {
				return nil, false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return nil, false
			}
			x := addNode(pureLaneNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return nil, false
			}
			stack[depth-1] = x
			p.hasLoads = true
		case 0x0d: // br_if 0; end
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return nil, false
			}
			end, err := scan.Byte()
			if err != nil || end != 0x0b {
				return nil, false
			}
			condID = stack[0]
			matchedEnd = true
		default:
			return nil, false
		}
		if matchedEnd {
			break
		}
	}
	if !matchedEnd {
		return nil, false
	}

	// 1. Identify affine inductions: loc = loc + const_nonzero.
	for loc := 0; loc < p.locals; loc++ {
		if p.written&(uint64(1)<<uint(loc)) == 0 || !p.entryRead[loc] {
			continue
		}
		v := p.nodes[p.values[loc]]
		if v.op != 0x6a {
			continue
		}
		a, b := int(v.a), int(v.b)
		if p.nodes[a].op == 0x41 {
			a, b = b, a
		}
		if a == loc && p.nodes[b].op == 0x41 && p.nodes[b].v != 0 {
			if p.nInd == len(p.inds) {
				return nil, false
			}
			p.inds[p.nInd] = pureLaneInd{local: loc, step: p.nodes[b].v}
			p.isIndLocal[loc] = true
			p.nInd++
		}
	}
	if p.nInd == 0 {
		return nil, false
	}

	// 2. Match loop latch condition against an induction.
	cond := p.nodes[condID]
	for i := 0; i < p.nInd; i++ {
		loc := p.inds[i].local
		step := p.inds[i].step
		if condID == p.values[loc] && int32(step) < 0 {
			mag := uint32(-int32(step))
			if mag&(mag-1) == 0 && mag <= 16 {
				p.counterInd = i
				p.latch = plLatchCountdown
				p.stepMag = mag
				break
			}
		} else if cond.op == 0x47 || cond.op == 0x49 {
			var lim int
			okC := false
			if cond.op == 0x47 {
				if int(cond.a) == p.values[loc] {
					lim, okC = int(cond.b), true
				} else if int(cond.b) == p.values[loc] {
					lim, okC = int(cond.a), true
				}
			} else if int(cond.a) == p.values[loc] {
				lim, okC = int(cond.b), true
			}
			if !okC {
				continue
			}
			ln := p.nodes[lim]
			if ln.op != 0x41 && !(ln.op == 0x20 && p.written&(uint64(1)<<uint(ln.a)) == 0) {
				continue
			}
			if int32(step) > 0 && step&(step-1) == 0 && step <= 16 {
				p.counterInd = i
				p.limitNode = lim
				p.stepMag = step
				if cond.op == 0x47 {
					p.latch = plLatchNEUp
				} else {
					p.latch = plLatchLTU
				}
				break
			} else if cond.op == 0x47 && int32(step) < 0 {
				mag := uint32(-int32(step))
				if mag&(mag-1) == 0 && mag <= 16 {
					p.counterInd = i
					p.limitNode = lim
					p.stepMag = mag
					p.latch = plLatchNEDown
					break
				}
			}
		}
	}
	if p.counterInd < 0 {
		return nil, false
	}

	// 3. Prove and group all read-only i32.load nodes.
	if p.hasLoads {
		type rawLoad struct {
			nodeID   int
			indIdx   int
			invLocal int
			memOff   uint32
			bias     uint32
		}
		var rawLoads [64]rawLoad
		nRaw := 0
		for i := p.locals; i < p.n; i++ {
			if p.nodes[i].op != 0x28 {
				continue
			}
			if nRaw == len(rawLoads) {
				return nil, false
			}
			indIdx, invLocal, bias, ok := p.affineLoadAddr(int(p.nodes[i].a))
			if !ok {
				return nil, false
			}
			rawLoads[nRaw] = rawLoad{i, indIdx, invLocal, p.nodes[i].memOff, bias}
			nRaw++
		}
		var grpAnchor [pureLaneMaxLoadGroups]uint32
		var grpMinRel [pureLaneMaxLoadGroups]int32
		var grpMaxRel [pureLaneMaxLoadGroups]int32
		for k := 0; k < nRaw; k++ {
			rl := rawLoads[k]
			g := -1
			for j := 0; j < p.nLoadGroups; j++ {
				lg := &p.loadGroups[j]
				if lg.indIdx == rl.indIdx && lg.invLocal == rl.invLocal && lg.memOff == rl.memOff {
					rel := int32(rl.bias - grpAnchor[j])
					if rel >= -1024 && rel <= 1024 {
						g = j
						break
					}
				}
			}
			if g < 0 {
				if p.nLoadGroups == len(p.loadGroups) {
					return nil, false
				}
				g = p.nLoadGroups
				p.loadGroups[g] = pureLaneLoadGroup{
					indIdx:   rl.indIdx,
					invLocal: rl.invLocal,
					memOff:   rl.memOff,
					step:     p.inds[rl.indIdx].step,
				}
				grpAnchor[g] = rl.bias
				p.nLoadGroups++
			}
			rel := int32(rl.bias - grpAnchor[g])
			if rel < -1024 || rel > 1024 {
				return nil, false
			}
			if rel < grpMinRel[g] {
				grpMinRel[g] = rel
			}
			if rel > grpMaxRel[g] {
				grpMaxRel[g] = rel
			}
			p.nodes[rl.nodeID].loadGrp = int8(g)
		}
		for g := 0; g < p.nLoadGroups; g++ {
			span := grpMaxRel[g] - grpMinRel[g]
			if span < 0 || span > 2048 {
				return nil, false
			}
			p.loadGroups[g].baseBias = uint32(int32(grpAnchor[g]) + grpMinRel[g])
			p.loadGroups[g].span = uint32(span)
		}
		for k := 0; k < nRaw; k++ {
			rl := rawLoads[k]
			g := p.nodes[rl.nodeID].loadGrp
			delta := uint32(int32(rl.bias - p.loadGroups[g].baseBias))
			if delta > 2048 {
				return nil, false
			}
			p.nodes[rl.nodeID].v = delta
		}
	}

	// 4. Mark lane-independent (valid) nodes bottom-up and track proven strictly-positive divisors.
	var valid [pureLaneMaxNodes]bool
	var posMin [pureLaneMaxNodes]uint32
	var posMax [pureLaneMaxNodes]uint32
	var posOK [pureLaneMaxNodes]bool
	for i := 0; i < p.n; i++ {
		v := p.nodes[i]
		switch v.op {
		case 0x20:
			loc := int(v.a)
			valid[i] = p.isIndLocal[loc] || p.written&(uint64(1)<<uint(loc)) == 0
		case 0x28:
			valid[i] = v.loadGrp >= 0
		case 0x41:
			valid[i] = true
			if v.v <= 0x7fffffff {
				posMin[i], posMax[i], posOK[i] = v.v, v.v, true
			}
		case 0x45:
			valid[i] = valid[v.a]
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73:
			valid[i] = valid[v.a] && valid[v.b]
			if valid[i] {
				if v.op == 0x71 {
					if p.nodes[v.b].op == 0x41 && p.nodes[v.b].v <= 0x7fffffff {
						posMin[i], posMax[i], posOK[i] = 0, p.nodes[v.b].v, true
					} else if p.nodes[v.a].op == 0x41 && p.nodes[v.a].v <= 0x7fffffff {
						posMin[i], posMax[i], posOK[i] = 0, p.nodes[v.a].v, true
					}
				} else if v.op == 0x6a && posOK[v.a] && posOK[v.b] {
					if uint64(posMax[v.a])+uint64(posMax[v.b]) <= 0x7fffffff {
						posMin[i] = posMin[v.a] + posMin[v.b]
						posMax[i] = posMax[v.a] + posMax[v.b]
						posOK[i] = true
					}
				} else if v.op == 0x72 {
					if p.nodes[v.b].op == 0x41 && p.nodes[v.b].v >= 1 && p.nodes[v.b].v <= 0x7fffffff && posOK[v.a] {
						posMin[i] = p.nodes[v.b].v
						// Sound upper bound for x | c with 0 <= x <= posMax[a]:
						// x can set any bit below bits.Len32(posMax[a]).
						mask := uint32((uint64(1) << bits.Len32(posMax[v.a])) - 1)
						posMax[i] = mask | p.nodes[v.b].v
						posOK[i] = posMax[i] <= 0x7fffffff
					}
				}
			}
		case 0x74, 0x75, 0x76:
			valid[i] = valid[v.a] && p.nodes[v.b].op == 0x41
		case 0x6e, 0x70:
			if valid[v.a] && p.nodes[v.a].op != 0x41 && p.nodes[v.b].op == 0x41 {
				valid[i] = p.nodes[v.b].v >= 2
			} else if v.op == 0x6e && valid[v.a] && valid[v.b] && posOK[v.b] && posMin[v.b] >= 1 {
				valid[i] = true
			}
		case 0x6d, 0x6f:
			if valid[v.a] && p.nodes[v.a].op != 0x41 && p.nodes[v.b].op == 0x41 {
				valid[i] = int32(p.nodes[v.b].v) >= 2
			} else if v.op == 0x6d && valid[v.a] && valid[v.b] && posOK[v.b] && posMin[v.b] >= 1 {
				valid[i] = true
			}
		case 0x1b:
			valid[i] = valid[v.a] && valid[v.b] && valid[v.c]
		}
	}

	// 5. Classify remaining written locals as scratch, add/xor reduction, or ordered FNV-1a.
	var peelAdd func(x, local int, terms *[]int) bool
	peelAdd = func(x, local int, terms *[]int) bool {
		if x == local {
			return true
		}
		v := p.nodes[x]
		if v.op != 0x6a {
			return false
		}
		if valid[v.b] && peelAdd(int(v.a), local, terms) {
			if len(*terms) >= pureLaneMaxAccTerms {
				return false
			}
			*terms = append(*terms, int(v.b))
			return true
		}
		if valid[v.a] && peelAdd(int(v.b), local, terms) {
			if len(*terms) >= pureLaneMaxAccTerms {
				return false
			}
			*terms = append(*terms, int(v.a))
			return true
		}
		return false
	}

	var peelFNV func(x, local int, terms *[]int, mulNode *int) bool
	peelFNV = func(x, local int, terms *[]int, mulNode *int) bool {
		if x == local {
			return true
		}
		v := p.nodes[x]
		if v.op != 0x6c {
			return false
		}
		var xLeaf, mLeaf int
		if p.nodes[v.b].op == 0x41 || (p.nodes[v.b].op == 0x20 && p.written&(uint64(1)<<uint(p.nodes[v.b].a)) == 0) {
			xLeaf, mLeaf = int(v.a), int(v.b)
		} else if p.nodes[v.a].op == 0x41 || (p.nodes[v.a].op == 0x20 && p.written&(uint64(1)<<uint(p.nodes[v.a].a)) == 0) {
			xLeaf, mLeaf = int(v.b), int(v.a)
		} else {
			return false
		}
		if *mulNode >= 0 && *mulNode != mLeaf {
			if !(p.nodes[*mulNode].op == 0x41 && p.nodes[mLeaf].op == 0x41 && p.nodes[*mulNode].v == p.nodes[mLeaf].v) {
				return false
			}
		}
		xv := p.nodes[xLeaf]
		if xv.op != 0x73 {
			return false
		}
		if valid[xv.b] {
			saved := *mulNode
			*mulNode = mLeaf
			if peelFNV(int(xv.a), local, terms, mulNode) {
				if len(*terms) >= pureLaneMaxAccTerms {
					*mulNode = saved
					return false
				}
				*terms = append(*terms, int(xv.b))
				return true
			}
			*mulNode = saved
		}
		if valid[xv.a] {
			saved := *mulNode
			*mulNode = mLeaf
			if peelFNV(int(xv.b), local, terms, mulNode) {
				if len(*terms) >= pureLaneMaxAccTerms {
					*mulNode = saved
					return false
				}
				*terms = append(*terms, int(xv.a))
				return true
			}
			*mulNode = saved
		}
		return false
	}

	var termBuf [pureLaneMaxAccTerms]int
	for loc := 0; loc < p.locals; loc++ {
		if p.written&(uint64(1)<<uint(loc)) == 0 || p.isIndLocal[loc] {
			continue
		}
		x := p.values[loc]
		if !p.entryRead[loc] && valid[x] {
			continue
		}
		if p.nAcc == len(p.accs) {
			return nil, false
		}
		terms := termBuf[:0]
		if peelAdd(x, loc, &terms) && len(terms) > 0 {
			acc := pureLaneAcc{local: loc, kind: plAccAdd, nTerms: len(terms)}
			copy(acc.terms[:], terms)
			p.accs[p.nAcc] = acc
			p.isAccLocal[loc] = true
			p.nAcc++
			continue
		}
		v := p.nodes[x]
		if v.op == 0x73 {
			if int(v.a) == loc && valid[v.b] {
				p.accs[p.nAcc] = pureLaneAcc{local: loc, kind: plAccXor, nTerms: 1, terms: [pureLaneMaxAccTerms]int{int(v.b)}}
				p.isAccLocal[loc] = true
				p.nAcc++
				continue
			}
			if int(v.b) == loc && valid[v.a] {
				p.accs[p.nAcc] = pureLaneAcc{local: loc, kind: plAccXor, nTerms: 1, terms: [pureLaneMaxAccTerms]int{int(v.a)}}
				p.isAccLocal[loc] = true
				p.nAcc++
				continue
			}
		}
		terms = termBuf[:0]
		mulNode := -1
		if peelFNV(x, loc, &terms, &mulNode) && len(terms) > 0 && mulNode >= 0 {
			acc := pureLaneAcc{local: loc, kind: plAccFNV, nTerms: len(terms), mulNode: mulNode}
			copy(acc.terms[:], terms)
			p.accs[p.nAcc] = acc
			p.isAccLocal[loc] = true
			p.nAcc++
			continue
		}
		return nil, false
	}
	if p.nAcc == 0 {
		return nil, false
	}
	// Skip tiny constant-trip loops (<= 24 iters) or tiny 3-term FNV pure-compute loops.
	if p.limitNode >= 0 && p.nodes[p.limitNode].op == 0x41 && p.nodes[p.limitNode].v <= 24 && p.nInd >= 2 {
		return nil, false
	}
	if !p.hasLoads {
		totalFNV := 0
		for i := 0; i < p.nAcc; i++ {
			if p.accs[i].kind == plAccFNV {
				totalFNV += p.accs[i].nTerms
			}
		}
		if totalFNV >= 3 && p.n-p.locals < 90 {
			return nil, false
		}
	}
	return p, true
}

func (f *fn) emitPureLaneLoop(source *wasm.Reader) {
	if !pureLaneLoopEnabled || runtime.Compiler == "tinygo" || f.byteReduceLoop != nil || f.usesCalls || f.interruptible || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources ||
		!f.cpuHas(shared.AMD64SSE41) {
		return
	}
	p, ok := f.inspectPureLaneLoop(source)
	if !ok {
		return
	}

	// Determine live roots (accumulator terms) and compute use counts + Sethi-Ullman order.
	var needed [pureLaneMaxNodes]bool
	var mark func(int)
	mark = func(id int) {
		if id < 0 || needed[id] {
			return
		}
		needed[id] = true
		nd := p.nodes[id]
		switch nd.op {
		case 0x20, 0x41:
		case 0x28:
		case 0x45:
			mark(int(nd.a))
		case 0x1b:
			mark(int(nd.a))
			mark(int(nd.b))
			mark(int(nd.c))
		default:
			mark(int(nd.a))
			mark(int(nd.b))
		}
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			mark(p.accs[i].terms[t])
		}
	}

	// Count persistent XMM registers:
	// - 1 per live induction local used in expression (non-load-only)
	// - 1 per additive/XOR accumulator
	// - 2 reserved scratch XMMs (vTmp0, vTmp1) + 1 vZero (if select/eqz/cmp) + 1 vSignBit (if unsigned cmp)
	var indUsedInExpr [pureLaneMaxInds]bool
	for i := 0; i < p.nInd; i++ {
		if needed[p.inds[i].local] {
			indUsedInExpr[i] = true
		}
	}
	nIndVecs := 0
	for i := 0; i < p.nInd; i++ {
		if indUsedInExpr[i] {
			nIndVecs++
		}
	}
	nAccVecs := 0
	for i := 0; i < p.nAcc; i++ {
		if p.accs[i].kind != plAccFNV {
			nAccVecs++
		}
	}

	// Collect free XMM registers.
	fpBlocked := f.fpinned.union(f.fpinnedLocalMask).union(f.fconstMask()).union(f.v128ConstMask())
	var freeXMM [16]Reg
	nFreeXMM := 0
	for reg := Reg(0); reg < 16; reg++ {
		if !fpBlocked.has(reg) && f.fregUser[reg] == nil {
			freeXMM[nFreeXMM] = reg
			nFreeXMM++
		}
	}
	// Need persistent vecs + 3 eval scratch vecs + at least 3 eval stack vecs.
	const scratchXMM = 3 // vTmp0, vTmp1, vTmp2
	persistentXMM := nIndVecs + nAccVecs
	if nFreeXMM < persistentXMM+scratchXMM+3 {
		return
	}

	// Collect free GP registers: need remIters, doneIters, tmpGP + 1 base ptr per load group.
	gpBlocked := f.pinned.union(f.pinnedLocalMask).union(f.reserved).add(RAX).add(RDX)
	needGP := 3 + p.nLoadGroups
	var freeGP [12]Reg
	nFreeGP := 0
	for _, reg := range gpAlloc {
		if gpBlocked.has(reg) || f.regUser[reg] != nil {
			continue
		}
		freeGP[nFreeGP] = reg
		nFreeGP++
		if nFreeGP == needGP {
			break
		}
	}
	if nFreeGP < needGP {
		return
	}

	// Schedule expression DAG using Sethi-Ullman order and simulate peak XMM usage.
	var useCount [pureLaneMaxNodes]int16
	for i := p.locals; i < p.n; i++ {
		if !needed[i] {
			continue
		}
		nd := p.nodes[i]
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			useCount[nd.a]++
		case 0x1b:
			useCount[nd.a]++
			useCount[nd.b]++
			useCount[nd.c]++
		default:
			useCount[nd.a]++
			useCount[nd.b]++
		}
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			useCount[p.accs[i].terms[t]]++
		}
	}

	var suCost [pureLaneMaxNodes]int8
	for i := 0; i < p.n; i++ {
		if !needed[i] {
			continue
		}
		nd := p.nodes[i]
		switch nd.op {
		case 0x20, 0x41, 0x28:
			suCost[i] = 1
		case 0x45:
			suCost[i] = suCost[nd.a]
		case 0x1b:
			c1, c2, c3 := suCost[nd.a], suCost[nd.b], suCost[nd.c]
			if c1 < c2 {
				c1, c2 = c2, c1
			}
			if c1 < c3 {
				c1, c3 = c3, c1
			}
			if c2 < c3 {
				c2, c3 = c3, c2
			}
			suCost[i] = max(c1, max(c2+1, c3+2))
		default:
			ca, cb := suCost[nd.a], suCost[nd.b]
			if ca == cb {
				suCost[i] = ca + 1
			} else if ca > cb {
				suCost[i] = ca
			} else {
				suCost[i] = cb
			}
		}
	}

	var order [pureLaneMaxNodes]int16
	nOrder := 0
	var emitted [pureLaneMaxNodes]bool
	var visit func(int)
	visit = func(id int) {
		if id < p.locals || emitted[id] {
			return
		}
		nd := p.nodes[id]
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			visit(int(nd.a))
		case 0x1b:
			kids := [3]int{int(nd.a), int(nd.b), int(nd.c)}
			if suCost[kids[0]] < suCost[kids[1]] {
				kids[0], kids[1] = kids[1], kids[0]
			}
			if suCost[kids[0]] < suCost[kids[2]] {
				kids[0], kids[2] = kids[2], kids[0]
			}
			if suCost[kids[1]] < suCost[kids[2]] {
				kids[1], kids[2] = kids[2], kids[1]
			}
			visit(kids[0])
			visit(kids[1])
			visit(kids[2])
		default:
			if suCost[nd.a] >= suCost[nd.b] {
				visit(int(nd.a))
				visit(int(nd.b))
			} else {
				visit(int(nd.b))
				visit(int(nd.a))
			}
		}
		emitted[id] = true
		order[nOrder] = int16(id)
		nOrder++
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			visit(p.accs[i].terms[t])
		}
	}

	// Dry-run register allocation on the scheduled order to guarantee zero spills.
	evalPoolN := nFreeXMM - persistentXMM - scratchXMM
	var simRem [pureLaneMaxNodes]int16
	copy(simRem[:p.n], useCount[:p.n])
	simLive := 0
	simMax := 0
	// Pre-mark induction locals as persistent (don't consume evalPool).
	isPers := func(id int) bool {
		return id < p.locals && p.isIndLocal[id]
	}
	// Note: invariant locals are loaded on demand when evaluated as leaves unless we count them in order;
	// keep invariant locals loaded lazily when referenced as operand (adds <= 1 temp already in scratchXMM).
	for oi := 0; oi < nOrder; oi++ {
		id := int(order[oi])
		nd := p.nodes[id]
		// Free consumed operands that are non-persistent intermediate nodes.
		dec := func(kid int) {
			if kid >= p.locals {
				simRem[kid]--
				if simRem[kid] == 0 {
					simLive--
				}
			}
		}
		simLive++
		if simLive > simMax {
			simMax = simLive
		}
		switch nd.op {
		case 0x41, 0x28:
		case 0x45:
			dec(int(nd.a))
		case 0x1b:
			dec(int(nd.a))
			dec(int(nd.b))
			dec(int(nd.c))
		default:
			dec(int(nd.a))
			dec(int(nd.b))
		}
		_ = isPers
	}
	if simMax > evalPoolN {
		return
	}

	// Commit register reservations & regalloccheck protection!
	var localPins regallocReadMask
	if regallocCheckEnabled {
		localPins = f.checkProtectLocalPins()
		defer checkRestoreRead(f, localPins)
	}
	oldPinned, oldFPinned := f.pinned, f.fpinned
	f.pinned = f.pinned.add(RAX).add(RDX)
	for i := 0; i < needGP; i++ {
		f.pinned = f.pinned.add(freeGP[i])
	}
	for i := 0; i < nFreeXMM; i++ {
		f.fpinned = f.fpinned.add(freeXMM[i])
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for i := 0; i < needGP; i++ {
			f.release(freeGP[i])
		}
		for i := 0; i < nFreeXMM; i++ {
			f.releaseF(freeXMM[i])
		}
	}()

	remIters, doneIters, tmpGP := freeGP[0], freeGP[1], freeGP[2]
	var lgPtrs [pureLaneMaxLoadGroups]Reg
	for g := 0; g < p.nLoadGroups; g++ {
		lgPtrs[g] = freeGP[3+g]
	}

	xmmCursor := 0
	takeXMM := func() Reg { r := freeXMM[xmmCursor]; xmmCursor++; return r }
	vTmp0, vTmp1, vTmp2 := takeXMM(), takeXMM(), takeXMM()
	var indVecs [pureLaneMaxInds]Reg
	for i := 0; i < p.nInd; i++ {
		indVecs[i] = regNone
		if indUsedInExpr[i] {
			indVecs[i] = takeXMM()
		}
	}
	var accVecs [pureLaneMaxAccs]Reg
	for i := 0; i < p.nAcc; i++ {
		accVecs[i] = regNone
		if p.accs[i].kind != plAccFNV {
			accVecs[i] = takeXMM()
		}
	}
	evalRegs := freeXMM[xmmCursor:nFreeXMM]

	read32 := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovRegReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.XorSelf32(dst)
		} else {
			f.loadFrameInt(dst, f.localAddr(local), mtI32)
		}
	}
	publish32 := func(local int, val Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			if regallocCheckEnabled {
				f.checkAllowLocalPinWrite(localPins, local)
			}
			f.a.MovRegReg32(reg, val)
			f.markLocalDirty(local)
		} else {
			f.storeFrameInt(f.localAddr(local), val, mtI32)
			f.locals[local].state = lsMem
		}
	}
	for loc := 0; loc < p.locals; loc++ {
		if p.entryRead[loc] || p.isIndLocal[loc] || p.isAccLocal[loc] {
			f.recoverLocal(loc)
		}
	}

	var guards [24]int
	ngd := 0
	guard := func(cc Cond) {
		guards[ngd] = f.a.JccPlaceholder(cc)
		ngd++
	}

	// Compute remaining Wasm iterations into remIters.
	cntLoc := p.inds[p.counterInd].local
	read32(cntLoc, RAX)
	stepShift := uint8(bits.TrailingZeros32(p.stepMag))
	switch p.latch {
	case plLatchCountdown:
		if p.stepMag > 1 {
			f.a.TestImm(RAX, p.stepMag-1, false)
			guard(condNE)
		}
		f.a.MovRegReg32(remIters, RAX)
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case plLatchNEUp:
		if p.nodes[p.limitNode].op == 0x41 {
			f.a.MovImm32(remIters, int32(p.nodes[p.limitNode].v))
		} else {
			read32(int(p.nodes[p.limitNode].a), remIters)
		}
		f.a.Sub32(remIters, RAX)
		if p.stepMag > 1 {
			f.a.TestImm(remIters, p.stepMag-1, false)
			guard(condNE)
		}
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case plLatchNEDown:
		if p.nodes[p.limitNode].op == 0x41 {
			f.a.MovImm32(RDX, int32(p.nodes[p.limitNode].v))
		} else {
			read32(int(p.nodes[p.limitNode].a), RDX)
		}
		f.a.MovRegReg32(remIters, RAX)
		f.a.Sub32(remIters, RDX)
		if p.stepMag > 1 {
			f.a.TestImm(remIters, p.stepMag-1, false)
			guard(condNE)
		}
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
	case plLatchLTU:
		if p.nodes[p.limitNode].op == 0x41 {
			f.a.MovImm32(RDX, int32(p.nodes[p.limitNode].v))
		} else {
			read32(int(p.nodes[p.limitNode].a), RDX)
		}
		f.a.Cmp32(RAX, RDX)
		guard(condAE)
		f.a.MovRegReg32(remIters, RDX)
		f.a.Sub32(remIters, RAX)
		if stepShift > 0 {
			f.a.ShiftImm(5, remIters, stepShift, false)
		}
		// Prevent unsigned 32-bit wrap of cntLoc + remIters*step.
		f.a.MovRegReg32(RDX, remIters)
		if stepShift > 0 {
			f.a.ShiftImm(4, RDX, stepShift, true)
		}
		f.a.Add64(RDX, RAX)
		f.a.MovImm64(RAX, 1<<32)
		f.a.Cmp64(RDX, RAX)
		guard(condAE)
	}

	// Require at least 8 iterations (leave >= 1 for scalar tail).
	f.a.AluRI(cmpDigit, remIters, 8, false)
	guard(condB)

	// doneIters = (remIters - 1) &^ 3
	f.a.MovRegReg32(doneIters, remIters)
	f.a.AluRI(5, doneIters, 1, false)
	f.a.AluRI(4, doneIters, ^int32(3), false)

	// Bounds & 32-bit wrap checks for all load groups.
	for g := 0; g < p.nLoadGroups; g++ {
		lg := p.loadGroups[g]
		read32(p.inds[lg.indIdx].local, lgPtrs[g])
		if lg.invLocal >= 0 {
			read32(lg.invLocal, RAX)
			f.a.Add32(lgPtrs[g], RAX)
		}
		if lg.baseBias != 0 {
			f.a.AluRI(0, lgPtrs[g], int32(lg.baseBias), false)
		}
		// Max byte touched = lgPtr + (doneIters-1)*step + span + 4 <= 1<<32 and <= memSize.
		// (For step == 8, LdrQ+LdrQ reads 32 bytes from [off, off+32), so pad by +4 bytes to cover off+28..off+31 safely.)
		extra := uint64(lg.span) + 4
		if lg.step == 8 {
			extra += 4
		}
		f.a.MovRegReg32(RAX, doneIters)
		f.a.AluRI(5, RAX, 1, false)
		if lg.step == 4 {
			f.a.ShiftImm(4, RAX, 2, true)
		} else {
			f.a.ShiftImm(4, RAX, 3, true)
		}
		f.a.Add64(RAX, lgPtrs[g])
		f.a.MovImm64(RDX, extra)
		f.a.Add64(RAX, RDX)
		f.a.MovImm64(RDX, 1<<32)
		f.a.Cmp64(RAX, RDX)
		guard(condA)
		if lg.memOff != 0 {
			f.a.MovImm64(RDX, uint64(lg.memOff))
			f.a.Add64(lgPtrs[g], RDX)
			f.a.Add64(RAX, RDX)
		}
		if f.memSizeReg != regNone {
			f.a.Cmp64(RAX, f.memSizeReg)
		} else {
			f.a.Load64(RDX, RBX, -bdCurBytes)
			f.a.Cmp64(RAX, RDX)
		}
		guard(condA)
		f.a.Add64(lgPtrs[g], RBX)
	}

	// Helper: broadcast 32-bit immediate into XMM dst.
	splatConst := func(dst Reg, v uint32) {
		if v == 0 {
			f.a.SseRR(0x66, 0xef, dst, dst, false)
			return
		}
		f.a.MovImm32(RAX, int32(v))
		f.a.MovGprToXmm(dst, RAX, false)
		f.a.Pshufd(dst, dst, 0x00)
	}
	// Helper: initialize induction vector [x, x+s, x+2s, x+3s].
	for i := 0; i < p.nInd; i++ {
		if indVecs[i] == regNone {
			continue
		}
		read32(p.inds[i].local, RAX)
		f.a.MovGprToXmm(indVecs[i], RAX, false)
		f.a.Pshufd(indVecs[i], indVecs[i], 0x00)
		s := p.inds[i].step
		f.a.MovImm64(RAX, uint64(s)<<32)
		f.a.MovGprToXmm(vTmp0, RAX, true)
		f.a.MovImm64(RAX, uint64(2*s)|(uint64(3*s)<<32))
		f.a.MovGprToXmm(vTmp1, RAX, true)
		f.a.Punpcklqdq(vTmp0, vTmp1)
		opVPaddd.emit(f, indVecs[i], indVecs[i], vTmp0)
	}
	// Initialize additive/XOR accumulator vectors to 0 (we combine with scalar entry at exit).
	for i := 0; i < p.nAcc; i++ {
		if accVecs[i] != regNone {
			f.a.SseRR(0x66, 0xef, accVecs[i], accVecs[i], false)
		}
	}

	// Main 4-wide loop.
	f.a.MovRegReg32(remIters, doneIters)
	f.a.AlignLoop32()
	loop := f.a.Len()

	var nodeReg [pureLaneMaxNodes]Reg
	for i := 0; i < p.n; i++ {
		nodeReg[i] = regNone
	}
	for i := 0; i < p.nInd; i++ {
		if indVecs[i] != regNone {
			nodeReg[p.inds[i].local] = indVecs[i]
		}
	}
	var remUse [pureLaneMaxNodes]int16
	copy(remUse[:p.n], useCount[:p.n])
	var poolFree [16]bool
	for i := range evalRegs {
		poolFree[i] = true
	}
	allocEval := func() Reg {
		for i := range evalRegs {
			if poolFree[i] {
				poolFree[i] = false
				return evalRegs[i]
			}
		}
		return vTmp0
	}
	freeEval := func(r Reg) {
		for i, er := range evalRegs {
			if er == r {
				poolFree[i] = true
				return
			}
		}
	}
	// Load operand node into a register (either already computed or invariant local into scratch).
	getOp := func(id int, scratch Reg) Reg {
		if nodeReg[id] != regNone {
			return nodeReg[id]
		}
		nd := p.nodes[id]
		if nd.op == 0x20 {
			read32(int(nd.a), RAX)
			f.a.MovGprToXmm(scratch, RAX, false)
			f.a.Pshufd(scratch, scratch, 0x00)
			return scratch
		}
		splatConst(scratch, nd.v)
		return scratch
	}
	releaseOp := func(id int) {
		if id >= p.locals {
			remUse[id]--
			if remUse[id] == 0 {
				freeEval(nodeReg[id])
				nodeReg[id] = regNone
			}
		}
	}

	// Helper: unsigned 32x32->high32 across 4 lanes using SSE2 PMULUDQ:
	//   dst = mulhi_u32(src, magic) (clobbers vTmp0, vTmp1, vTmp2).
	emitMulHiU32 := func(dst, src Reg, magic uint32) {
		splatConst(vTmp2, magic)
		f.a.SseRR(0x66, 0x6f, dst, src, false)
		f.a.SseRR(0x66, 0xf4, dst, vTmp2, false)   // even lanes (0, 2) -> dwords 1, 3
		f.a.Pshufd(vTmp1, src, 0xf5)               // odd lanes (1, 3) into dwords 0, 2
		f.a.SseRR(0x66, 0xf4, vTmp1, vTmp2, false) // odd lanes (1, 3) -> dwords 1, 3
		f.emitVShufps(dst, dst, vTmp1, 0xdd)       // [e0_hi, e2_hi, o1_hi, o3_hi]
		f.a.Pshufd(dst, dst, 0xd8)                 // [e0_hi, o1_hi, e2_hi, o3_hi]
	}
	// Helper: signed 32x32->high32 across 4 lanes using SSE4.1 PMULDQ:
	emitMulHiS32 := func(dst, src Reg, magic int32) {
		splatConst(vTmp2, uint32(magic))
		f.a.SseRR(0x66, 0x6f, dst, src, false)
		f.a.SseMapRR(0x66, 0x38, 0x28, dst, vTmp2)   // PMULDQ even lanes
		f.a.Pshufd(vTmp1, src, 0xf5)                 // odd lanes (1, 3) into dwords 0, 2
		f.a.SseMapRR(0x66, 0x38, 0x28, vTmp1, vTmp2) // PMULDQ odd lanes
		f.emitVShufps(dst, dst, vTmp1, 0xdd)
		f.a.Pshufd(dst, dst, 0xd8)
	}

	for oi := 0; oi < nOrder; oi++ {
		id := int(order[oi])
		nd := p.nodes[id]
		dst := allocEval()
		switch nd.op {
		case 0x41:
			splatConst(dst, nd.v)
		case 0x28:
			g := nd.loadGrp
			off := int32(nd.v)
			if p.loadGroups[g].step == 4 {
				f.mov128LoadDisp(dst, lgPtrs[g], off)
			} else {
				f.mov128LoadDisp(dst, lgPtrs[g], off)
				f.mov128LoadDisp(vTmp0, lgPtrs[g], off+16)
				f.emitVShufps(dst, dst, vTmp0, 0x88)
			}
		case 0x45: // eqz
			ra := getOp(int(nd.a), vTmp0)
			f.a.SseRR(0x66, 0xef, vTmp1, vTmp1, false)
			opVPcmpeqd.emit(f, dst, ra, vTmp1)
			opVPsrldImm.emit(f, dst, dst, 31)
			releaseOp(int(nd.a))
		case 0x6a:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPaddd.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6b:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPsubd.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6c:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPmulld.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x71:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPand.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x72:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPor.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x73:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			opVPxor.emit(f, dst, ra, rb)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x74:
			ra := getOp(int(nd.a), vTmp0)
			opVPslldImm.emit(f, dst, ra, byte(p.nodes[nd.b].v&31))
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x75:
			ra := getOp(int(nd.a), vTmp0)
			opVPsradImm.emit(f, dst, ra, byte(p.nodes[nd.b].v&31))
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x76:
			ra := getOp(int(nd.a), vTmp0)
			opVPsrldImm.emit(f, dst, ra, byte(p.nodes[nd.b].v&31))
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x46, 0x47, 0x48, 0x4a, 0x4c, 0x4e:
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			switch nd.op {
			case 0x46:
				opVPcmpeqd.emit(f, dst, ra, rb)
				opVPsrldImm.emit(f, dst, dst, 31)
			case 0x47:
				opVPcmpeqd.emit(f, dst, ra, rb)
				splatConst(vTmp2, 1)
				opVPaddd.emit(f, dst, dst, vTmp2)
			case 0x48: // lt_s
				opVPcmpgtd.emit(f, dst, rb, ra)
				opVPsrldImm.emit(f, dst, dst, 31)
			case 0x4a: // gt_s
				opVPcmpgtd.emit(f, dst, ra, rb)
				opVPsrldImm.emit(f, dst, dst, 31)
			case 0x4c: // le_s = !(a > b)
				opVPcmpgtd.emit(f, dst, ra, rb)
				splatConst(vTmp2, 1)
				opVPaddd.emit(f, dst, dst, vTmp2)
			case 0x4e: // ge_s = !(b > a)
				opVPcmpgtd.emit(f, dst, rb, ra)
				splatConst(vTmp2, 1)
				opVPaddd.emit(f, dst, dst, vTmp2)
			}
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x49, 0x4b, 0x4d, 0x4f: // unsigned compares
			ra, rb := getOp(int(nd.a), vTmp0), getOp(int(nd.b), vTmp1)
			splatConst(vTmp2, 0x80000000)
			opVPxor.emit(f, vTmp0, ra, vTmp2)
			opVPxor.emit(f, vTmp1, rb, vTmp2)
			switch nd.op {
			case 0x49: // lt_u
				opVPcmpgtd.emit(f, dst, vTmp1, vTmp0)
				opVPsrldImm.emit(f, dst, dst, 31)
			case 0x4b: // gt_u
				opVPcmpgtd.emit(f, dst, vTmp0, vTmp1)
				opVPsrldImm.emit(f, dst, dst, 31)
			case 0x4d: // le_u
				opVPcmpgtd.emit(f, dst, vTmp0, vTmp1)
				splatConst(vTmp2, 1)
				opVPaddd.emit(f, dst, dst, vTmp2)
			case 0x4f: // ge_u
				opVPcmpgtd.emit(f, dst, vTmp1, vTmp0)
				splatConst(vTmp2, 1)
				opVPaddd.emit(f, dst, dst, vTmp2)
			}
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x1b: // select(a, b, cond)
			ra := getOp(int(nd.a), vTmp0)
			rb := getOp(int(nd.b), vTmp1)
			rc := getOp(int(nd.c), vTmp2)
			// Reuse dst as mask = (rc == 0)
			f.a.SseRR(0x66, 0xef, dst, dst, false)
			opVPcmpeqd.emit(f, dst, rc, dst) // mask: all-1s if cond == 0 (choose b), 0 if cond != 0 (choose a)
			opVPandn.emit(f, vTmp2, dst, ra) // ~mask & a
			opVPand.emit(f, dst, dst, rb)    // mask & b
			opVPor.emit(f, dst, dst, vTmp2)
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
			releaseOp(int(nd.c))
		case 0x6e, 0x70: // div_u / rem_u
			ra := getOp(int(nd.a), vTmp0)
			if p.nodes[nd.b].op == 0x41 {
				d := p.nodes[nd.b].v
				if d&(d-1) == 0 {
					sh := byte(bits.TrailingZeros32(d))
					if nd.op == 0x6e {
						opVPsrldImm.emit(f, dst, ra, sh)
					} else {
						splatConst(vTmp1, d-1)
						opVPand.emit(f, dst, ra, vTmp1)
					}
				} else {
					magic, shift, add := railcore.MagicU(uint64(d), 32)
					emitMulHiU32(dst, ra, uint32(magic))
					if add {
						opVPsubd.emit(f, vTmp1, ra, dst)
						opVPsrldImm.emit(f, vTmp1, vTmp1, 1)
						opVPaddd.emit(f, dst, dst, vTmp1)
					}
					if shift > 0 {
						opVPsrldImm.emit(f, dst, dst, byte(shift))
					}
					if nd.op == 0x70 {
						splatConst(vTmp1, d)
						opVPmulld.emit(f, dst, dst, vTmp1)
						opVPsubd.emit(f, dst, ra, dst)
					}
				}
			} else {
				// Proven-positive variable div_u: 4 scalar DIVs.
				rb := getOp(int(nd.b), vTmp1)
				for lane := byte(0); lane < 4; lane++ {
					f.a.Pextrd(RAX, ra, lane)
					f.a.Pextrd(tmpGP, rb, lane)
					f.a.XorSelf32(RDX)
					f.a.Div(tmpGP, false)
					f.a.Pinsrd(dst, RAX, lane)
				}
			}
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		case 0x6d, 0x6f: // div_s / rem_s
			ra := getOp(int(nd.a), vTmp0)
			if p.nodes[nd.b].op == 0x41 {
				d := int32(p.nodes[nd.b].v)
				if d > 0 && d&(d-1) == 0 {
					sh := byte(bits.TrailingZeros32(uint32(d)))
					opVPsradImm.emit(f, vTmp1, ra, 31)
					if sh < 32 {
						opVPsrldImm.emit(f, vTmp1, vTmp1, 32-sh)
					}
					opVPaddd.emit(f, dst, ra, vTmp1)
					opVPsradImm.emit(f, dst, dst, sh)
				} else {
					magic, shift, addN := railcore.MagicS(uint64(d), 32)
					emitMulHiS32(dst, ra, int32(magic))
					if addN {
						opVPaddd.emit(f, dst, dst, ra)
					}
					if shift > 0 {
						opVPsradImm.emit(f, dst, dst, byte(shift))
					}
					opVPsrldImm.emit(f, vTmp1, dst, 31)
					opVPaddd.emit(f, dst, dst, vTmp1)
				}
				if nd.op == 0x6f {
					splatConst(vTmp1, uint32(d))
					opVPmulld.emit(f, dst, dst, vTmp1)
					opVPsubd.emit(f, dst, ra, dst)
				}
			} else {
				// Proven-positive variable div_s: 4 scalar IDIVs.
				rb := getOp(int(nd.b), vTmp1)
				for lane := byte(0); lane < 4; lane++ {
					f.a.Pextrd(RAX, ra, lane)
					f.a.Pextrd(tmpGP, rb, lane)
					f.a.Cdq(false)
					f.a.Idiv(tmpGP, false)
					f.a.Pinsrd(dst, RAX, lane)
				}
			}
			releaseOp(int(nd.a))
			releaseOp(int(nd.b))
		}
		nodeReg[id] = dst
	}

	// Fold accumulator terms into accVecs (for Add/Xor) or scalar local (for ordered FNV-1a).
	for i := 0; i < p.nAcc; i++ {
		acc := p.accs[i]
		switch acc.kind {
		case plAccAdd:
			for t := 0; t < acc.nTerms; t++ {
				rt := getOp(acc.terms[t], vTmp0)
				opVPaddd.emit(f, accVecs[i], accVecs[i], rt)
				releaseOp(acc.terms[t])
			}
		case plAccXor:
			rt := getOp(acc.terms[0], vTmp0)
			opVPxor.emit(f, accVecs[i], accVecs[i], rt)
			releaseOp(acc.terms[0])
		case plAccFNV:
			read32(acc.local, tmpGP)
			if p.nodes[acc.mulNode].op == 0x41 {
				f.a.MovImm32(RDX, int32(p.nodes[acc.mulNode].v))
			} else {
				read32(int(p.nodes[acc.mulNode].a), RDX)
			}
			for lane := byte(0); lane < 4; lane++ {
				for t := 0; t < acc.nTerms; t++ {
					rt := getOp(acc.terms[t], vTmp0)
					f.a.Pextrd(RAX, rt, lane)
					f.a.Xor32(tmpGP, RAX)
					f.a.IMul(tmpGP, RDX, false)
				}
			}
			publish32(acc.local, tmpGP)
			for t := 0; t < acc.nTerms; t++ {
				releaseOp(acc.terms[t])
			}
		}
	}

	// Advance induction vectors by 4*step and load group base pointers by 4*step.
	for i := 0; i < p.nInd; i++ {
		if indVecs[i] != regNone {
			splatConst(vTmp0, 4*p.inds[i].step)
			opVPaddd.emit(f, indVecs[i], indVecs[i], vTmp0)
		}
	}
	for g := 0; g < p.nLoadGroups; g++ {
		f.a.AluRI(0, lgPtrs[g], int32(4*p.loadGroups[g].step), true)
	}
	f.a.AluRI(5, remIters, 4, false)
	f.a.PatchRel32(f.a.JccPlaceholder(condNE), loop)

	// Horizontal reduction for Add/Xor accumulators and publish back.
	for i := 0; i < p.nAcc; i++ {
		acc := p.accs[i]
		if acc.kind == plAccFNV {
			continue
		}
		v := accVecs[i]
		f.a.Pshufd(vTmp0, v, 0x4e)
		if acc.kind == plAccAdd {
			opVPaddd.emit(f, v, v, vTmp0)
			f.a.Pshufd(vTmp0, v, 0xb1)
			opVPaddd.emit(f, v, v, vTmp0)
			f.a.MovXmmToGpr(RAX, v, false)
			read32(acc.local, RDX)
			f.a.Add32(RDX, RAX)
		} else {
			opVPxor.emit(f, v, v, vTmp0)
			f.a.Pshufd(vTmp0, v, 0xb1)
			opVPxor.emit(f, v, v, vTmp0)
			f.a.MovXmmToGpr(RAX, v, false)
			read32(acc.local, RDX)
			f.a.Xor32(RDX, RAX)
		}
		publish32(acc.local, RDX)
	}

	// Advance all induction locals by doneIters * step and publish.
	for i := 0; i < p.nInd; i++ {
		loc := p.inds[i].local
		step := p.inds[i].step
		read32(loc, RAX)
		f.a.MovImm32(RDX, int32(step))
		f.a.IMul(RDX, doneIters, false)
		f.a.Add32(RAX, RDX)
		publish32(loc, RAX)
	}

	for i := 0; i < ngd; i++ {
		f.a.PatchRel32(guards[i], f.a.Len())
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	if p.hasLoads {
		f.stats.peep("pure-lane-load-vector")
	} else {
		f.stats.peep("pure-lane-vector")
	}
}
