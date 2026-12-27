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

	"github.com/wago-org/wago/src/core/compiler/backend/railshot"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var pureLaneLoopEnabled = true

const (
	pureLaneMaxNodes      = 512
	pureLaneMaxLocals     = 64
	pureLaneMaxInd        = 4
	pureLaneMaxAcc        = 4
	pureLaneMaxAccTerms   = 6
	pureLaneMaxLoadGroups = 6
	pureLaneMaxDivConsts  = 4
	pureLaneMaxScanSize   = 1024
)

type pureLaneNode struct {
	op      byte
	a, b, c int16
	v       uint32 // constant value, or load relative byte offset within its load group
	loadGrp int8   // >= 0 for i32.load (0x28): index into plan.loadGroups
	memOff  uint32 // Wasm memarg offset for i32.load
}

type pureLaneInd struct {
	local int
	step  uint32 // modular i32 step (may be negative, e.g. 0xffffffff for -1)
}

type pureLaneLoadGroup struct {
	indIdx   int    // index into plan.inds[] (step must be 4 or 8)
	invLocal int    // invariant i32 local added to base, or -1 if none
	memOff   uint32 // common Wasm memarg offset
	baseBias uint32 // modular i32 bias of minimum-offset load in this group
	span     uint32 // maxDelta (bytes from min load to max load in this group)
	step     uint32 // 4 (contiguous) or 8 (stride-2)
}

type pureLaneAccKind uint8

const (
	pureLaneAccAdd pureLaneAccKind = iota + 1
	pureLaneAccXor
	pureLaneAccFNV
)

type pureLaneAcc struct {
	local   int
	kind    pureLaneAccKind
	nTerms  int
	terms   [pureLaneMaxAccTerms]int
	mulNode int // constant or invariant local node for FNV multiply
}

type pureLaneLatchKind uint8

const (
	pureLaneLatchCountdown pureLaneLatchKind = iota + 1 // counter += -stepMag; br_if(counter)
	pureLaneLatchNeUp                                   // counter += +stepMag; br_if(counter != limit)
	pureLaneLatchNeDown                                 // counter += -stepMag; br_if(counter != limit)
	pureLaneLatchLtU                                    // counter += +stepMag; br_if(counter <u limit)
)

type pureLanePlan struct {
	nodes       [pureLaneMaxNodes]pureLaneNode
	values      [pureLaneMaxLocals]int
	entryRead   [pureLaneMaxLocals]bool
	written     uint64
	n, locals   int
	inds        [pureLaneMaxInd]pureLaneInd
	nInd        int
	counterInd  int // index into inds[]
	latch       pureLaneLatchKind
	stepMag     uint32 // positive step magnitude for latch counter (power of 2: 1, 2, 4, 8)
	limitNode   int    // constant or invariant local node for ne/lt_u
	hasExitTail bool
	accs        [pureLaneMaxAcc]pureLaneAcc
	nAcc        int
	loadGroups  [pureLaneMaxLoadGroups]pureLaneLoadGroup
	nLoadGroups int
	hasLoads    bool
	isIndLocal  [pureLaneMaxLocals]bool
	isAccLocal  [pureLaneMaxLocals]bool
}

type pureLaneLayout struct {
	regs        [pureLaneMaxNodes]Reg
	refs        [pureLaneMaxNodes]int
	reachable   [pureLaneMaxNodes]bool
	constPinned [pureLaneMaxNodes]bool
	invPinned   [pureLaneMaxLocals]bool
	order       [pureLaneMaxNodes]int
	orderN      int
	height      [pureLaneMaxNodes]uint16
	indStride   [pureLaneMaxInd]Reg
	accVec      [pureLaneMaxAcc]Reg
	divConstVal [pureLaneMaxDivConsts]uint32
	divConstReg [pureLaneMaxDivConsts]Reg
	nDivConsts  int
	vZero       Reg
	vMask31     Reg
	tmp0        Reg
	tmp1        Reg
	tmpC        Reg
	needZero    bool
	needMask31  bool
	needDivTmp  bool
	needTmpC    bool
	mask        regMask
}

type pureLaneScratch struct {
	plan   pureLanePlan
	layout pureLaneLayout
	valid  [pureLaneMaxNodes]bool
}

func (f *fn) hasPureLanePrefix(r *wasm.Reader, allowLoads bool) bool {
	scan := *r
	for ops := 0; ops < 16; ops++ {
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= f.nLocals || f.localType[x] != mtI32 {
				return false
			}
		case 0x28:
			if !allowLoads {
				return false
			}
			if err := f.classifier.SkipScalarMemoryImmediate(&scan); err != nil {
				return false
			}
		case 0x41:
			if _, err := scan.I32(); err != nil {
				return false
			}
		case 0x1b, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			// Pure i32 op with no immediate.
		case 0x0d:
			if _, err := scan.U32(); err != nil {
				return false
			}
			return true
		default:
			return false
		}
	}
	return true
}

func (f *fn) inspectPureLane(r *wasm.Reader, sc *pureLaneScratch, allowLoads bool) bool {
	if f.nLocals > pureLaneMaxLocals {
		return false
	}
	p := &sc.plan
	*p = pureLanePlan{locals: f.nLocals, n: f.nLocals, counterInd: -1, limitNode: -1}
	for i := 0; i < p.locals; i++ {
		p.nodes[i] = pureLaneNode{op: 0x20, a: int16(i), loadGrp: -1}
		p.values[i] = i
	}
	scan := *r
	start := scan.Offset()
	var stack [64]int
	depth := 0
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	node := func(v pureLaneNode) int {
		if p.n == len(p.nodes) {
			return -1
		}
		v.loadGrp = -1
		p.nodes[p.n] = v
		p.n++
		return p.n - 1
	}
	for scan.Offset()-start < pureLaneMaxScanSize {
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, err := scan.U32()
			if err != nil || int(x) >= p.locals || f.localType[x] != mtI32 {
				return false
			}
			if op == 0x20 {
				if p.values[x] == int(x) {
					p.entryRead[x] = true
				}
				if !push(p.values[x]) {
					return false
				}
				continue
			}
			if depth == 0 {
				return false
			}
			p.values[x] = stack[depth-1]
			p.written |= uint64(1) << x
			if op == 0x21 {
				depth--
			}
		case 0x28:
			if !allowLoads || depth == 0 {
				return false
			}
			mem, off, err := f.readMemArg(&scan)
			if err != nil || mem != 0 || off > 1<<20 {
				return false
			}
			x := node(pureLaneNode{op: op, a: int16(stack[depth-1]), memOff: uint32(off)})
			if x < 0 {
				return false
			}
			p.hasLoads = true
			stack[depth-1] = x
		case 0x41:
			v, err := scan.I32()
			if err != nil {
				return false
			}
			if !push(node(pureLaneNode{op: op, v: uint32(v)})) {
				return false
			}
		case 0x45:
			if depth == 0 {
				return false
			}
			x := node(pureLaneNode{op: op, a: int16(stack[depth-1])})
			if x < 0 {
				return false
			}
			stack[depth-1] = x
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
			0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			if depth < 2 {
				return false
			}
			depth -= 2
			if !push(node(pureLaneNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1])})) {
				return false
			}
		case 0x1b:
			if depth < 3 {
				return false
			}
			depth -= 3
			if !push(node(pureLaneNode{op: op, a: int16(stack[depth]), b: int16(stack[depth+1]), c: int16(stack[depth+2])})) {
				return false
			}
		case 0x0d:
			label, err := scan.U32()
			if err != nil || label != 0 || depth != 1 {
				return false
			}
			next, err := scan.Byte()
			if err != nil {
				return false
			}
			if next == 0x0b {
				p.hasExitTail = false
			} else if next == 0x0c {
				if _, err := scan.U32(); err != nil {
					return false
				}
				end, err := scan.Byte()
				if err != nil || end != 0x0b {
					return false
				}
				p.hasExitTail = true
			} else {
				return false
			}
			return f.provePureLane(sc, stack[0])
		default:
			return false
		}
	}
	return false
}

func pureLanePow2Step(v uint32) bool {
	return v == 1 || v == 2 || v == 4 || v == 8
}

func (p *pureLanePlan) invariantLeaf(x int) bool {
	n := p.nodes[x]
	if n.op == 0x41 {
		return true
	}
	return n.op == 0x20 && p.written&(uint64(1)<<uint(n.a)) == 0
}

// affineLoadAddr decomposes an i32 address expression into:
//
//	indIdx (one induction with step 4 or 8) + optional invLocal + bias (mod 2^32).
func (p *pureLanePlan) affineLoadAddr(x int) (indIdx, invLocal int, bias uint32, ok bool) {
	indIdx, invLocal = -1, -1
	visits := 0
	var walk func(id int, neg bool) bool
	walk = func(id int, neg bool) bool {
		visits++
		if visits > 64 {
			return false
		}
		n := p.nodes[id]
		switch n.op {
		case 0x41:
			if neg {
				bias -= n.v
			} else {
				bias += n.v
			}
			return true
		case 0x20:
			if neg {
				return false
			}
			loc := int(n.a)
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
			return walk(int(n.a), neg) && walk(int(n.b), neg)
		case 0x6b:
			return walk(int(n.a), neg) && walk(int(n.b), !neg)
		default:
			return false
		}
	}
	if !walk(x, false) || indIdx < 0 {
		return -1, -1, 0, false
	}
	return indIdx, invLocal, bias, true
}

func (f *fn) provePureLane(sc *pureLaneScratch, condNode int) bool {
	p := &sc.plan
	// 1. Identify all affine induction locals: local_next = local + const (const != 0).
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) == 0 {
			continue
		}
		v := p.nodes[p.values[local]]
		if v.op != 0x6a && v.op != 0x6b {
			continue
		}
		a, b := int(v.a), int(v.b)
		if v.op == 0x6a && p.nodes[a].op == 0x41 {
			a, b = b, a
		}
		if p.nodes[a].op != 0x20 || int(p.nodes[a].a) != local || p.nodes[b].op != 0x41 {
			continue
		}
		step := p.nodes[b].v
		if v.op == 0x6b {
			step = -step
		}
		if step == 0 {
			continue
		}
		if p.nInd == len(p.inds) {
			return false
		}
		p.inds[p.nInd] = pureLaneInd{local: local, step: step}
		p.isIndLocal[local] = true
		p.nInd++
	}
	if p.nInd == 0 {
		return false
	}

	// 2. Match loop latch condition against one of the induction locals.
	cond := p.nodes[condNode]
	switch cond.op {
	case 0x47: // i32.ne(counter_next, limit) or i32.ne(limit, counter_next)
		for i := 0; i < p.nInd; i++ {
			cLocal := p.inds[i].local
			step := p.inds[i].step
			negStep := -step
			var latch pureLaneLatchKind
			var stepMag uint32
			if pureLanePow2Step(step) {
				latch, stepMag = pureLaneLatchNeUp, step
			} else if pureLanePow2Step(negStep) {
				latch, stepMag = pureLaneLatchNeDown, negStep
			} else {
				continue
			}
			var lim int
			if int(cond.a) == p.values[cLocal] {
				lim = int(cond.b)
			} else if int(cond.b) == p.values[cLocal] {
				lim = int(cond.a)
			} else {
				continue
			}
			if !p.invariantLeaf(lim) {
				continue
			}
			p.counterInd = i
			p.latch = latch
			p.stepMag = stepMag
			p.limitNode = lim
			break
		}
	case 0x49: // i32.lt_u(counter_next, limit)
		for i := 0; i < p.nInd; i++ {
			cLocal := p.inds[i].local
			step := p.inds[i].step
			if !pureLanePow2Step(step) || int(cond.a) != p.values[cLocal] {
				continue
			}
			lim := int(cond.b)
			if !p.invariantLeaf(lim) {
				continue
			}
			p.counterInd = i
			p.latch = pureLaneLatchLtU
			p.stepMag = step
			p.limitNode = lim
			break
		}
	default:
		// Countdown-to-zero: br_if(counter_next) where step is -1, -2, -4, -8.
		for i := 0; i < p.nInd; i++ {
			cLocal := p.inds[i].local
			negStep := -p.inds[i].step
			if p.values[cLocal] == condNode && pureLanePow2Step(negStep) {
				p.counterInd = i
				p.latch = pureLaneLatchCountdown
				p.stepMag = negStep
				break
			}
		}
	}
	if p.counterInd < 0 {
		return false
	}

	// 3. Prove and group all i32.load nodes before bottom-up validity marking.
	type rawLoad struct {
		nodeID   int
		indIdx   int
		invLocal int
		memOff   uint32
		bias     uint32
	}
	var rawLoads [64]rawLoad
	nRawLoads := 0
	if p.hasLoads {
		for i := p.locals; i < p.n; i++ {
			if p.nodes[i].op != 0x28 {
				continue
			}
			if nRawLoads == len(rawLoads) {
				return false
			}
			indIdx, invLocal, bias, ok := p.affineLoadAddr(int(p.nodes[i].a))
			if !ok {
				return false
			}
			rawLoads[nRawLoads] = rawLoad{
				nodeID:   i,
				indIdx:   indIdx,
				invLocal: invLocal,
				memOff:   p.nodes[i].memOff,
				bias:     bias,
			}
			nRawLoads++
		}
		// Group loads by (indIdx, invLocal, memOff) within +/-1024 byte span.
		var grpAnchor [pureLaneMaxLoadGroups]uint32
		var grpMinRel [pureLaneMaxLoadGroups]int32
		var grpMaxRel [pureLaneMaxLoadGroups]int32
		for k := 0; k < nRawLoads; k++ {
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
					return false
				}
				g = p.nLoadGroups
				p.loadGroups[g] = pureLaneLoadGroup{
					indIdx:   rl.indIdx,
					invLocal: rl.invLocal,
					memOff:   rl.memOff,
					step:     p.inds[rl.indIdx].step,
				}
				grpAnchor[g] = rl.bias
				grpMinRel[g] = 0
				grpMaxRel[g] = 0
				p.nLoadGroups++
			}
			rel := int32(rl.bias - grpAnchor[g])
			if rel < -1024 || rel > 1024 {
				return false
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
				return false
			}
			p.loadGroups[g].baseBias = uint32(int32(grpAnchor[g]) + grpMinRel[g])
			p.loadGroups[g].span = uint32(span)
		}
		for k := 0; k < nRawLoads; k++ {
			rl := rawLoads[k]
			g := p.nodes[rl.nodeID].loadGrp
			delta := uint32(int32(rl.bias - p.loadGroups[g].baseBias))
			if delta > 2048 {
				return false
			}
			p.nodes[rl.nodeID].v = delta
		}
	}

	// 4. Mark lane-independent (valid) nodes bottom-up.
	// Also track proven non-negative [minV, maxV] bounds <= 0x7fffffff so
	// variable div_u/div_s with strictly positive divisor (e.g. (x&255)+1) is
	// proven trap-free (never 0 and never -1).
	var posMin [pureLaneMaxNodes]uint32
	var posMax [pureLaneMaxNodes]uint32
	var posOK [pureLaneMaxNodes]bool
	valid := &sc.valid
	clear(valid[:p.n])
	for i := 0; i < p.n; i++ {
		v := p.nodes[i]
		switch v.op {
		case 0x20:
			local := int(v.a)
			valid[i] = p.isIndLocal[local] || p.written&(uint64(1)<<uint(local)) == 0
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
			0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74:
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
						mask := uint32(0)
						if posMax[v.a] > 0 {
							mask = (^uint32(0)) >> uint(bits.LeadingZeros32(posMax[v.a]))
						}
						posMax[i] = mask | p.nodes[v.b].v
						posOK[i] = posMax[i] <= 0x7fffffff
					}
				}
			}
		case 0x75, 0x76:
			valid[i] = valid[v.a] && p.nodes[v.b].op == 0x41
		case 0x6e, 0x70:
			if valid[v.a] && p.nodes[v.a].op != 0x41 && p.nodes[v.b].op == 0x41 {
				d := p.nodes[v.b].v
				valid[i] = d >= 2
			} else if v.op == 0x6e && valid[v.a] && valid[v.b] && posOK[v.b] && posMin[v.b] >= 1 {
				valid[i] = true
			}
			if !valid[i] {
				return false
			}
		case 0x6d:
			if valid[v.a] && p.nodes[v.a].op != 0x41 && p.nodes[v.b].op == 0x41 {
				d := int32(p.nodes[v.b].v)
				valid[i] = d >= 2
			} else if valid[v.a] && valid[v.b] && posOK[v.b] && posMin[v.b] >= 1 {
				valid[i] = true
			}
			if !valid[i] {
				return false
			}
		case 0x1b:
			valid[i] = valid[v.a] && valid[v.b] && valid[v.c]
		}
	}

	// 5. Classify every remaining written local as scratch, additive reduction,
	// XOR reduction, or ordered FNV-1a fold.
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
		mulL, mulR := int(v.a), int(v.b)
		var xorID, mLeaf int
		if p.invariantLeaf(mulR) {
			xorID, mLeaf = mulL, mulR
		} else if p.invariantLeaf(mulL) {
			xorID, mLeaf = mulR, mulL
		} else {
			return false
		}
		if *mulNode >= 0 {
			prev := p.nodes[*mulNode]
			cur := p.nodes[mLeaf]
			if prev.op != cur.op || prev.v != cur.v || prev.a != cur.a {
				return false
			}
		}
		xv := p.nodes[xorID]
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
		if valid[xv.b] && p.nodes[xv.a].op == 0x73 && p.n < len(p.nodes) {
			iv := p.nodes[xv.a]
			if valid[iv.b] {
				saved := *mulNode
				*mulNode = mLeaf
				if peelFNV(int(iv.a), local, terms, mulNode) {
					if len(*terms) >= pureLaneMaxAccTerms || p.n >= len(p.nodes) {
						*mulNode = saved
						return false
					}
					comb := p.n
					p.nodes[comb] = pureLaneNode{op: 0x73, a: iv.b, b: xv.b, loadGrp: -1}
					valid[comb] = true
					p.n++
					*terms = append(*terms, comb)
					return true
				}
				*mulNode = saved
			}
			if valid[iv.a] {
				saved := *mulNode
				*mulNode = mLeaf
				if peelFNV(int(iv.b), local, terms, mulNode) {
					if len(*terms) >= pureLaneMaxAccTerms || p.n >= len(p.nodes) {
						*mulNode = saved
						return false
					}
					comb := p.n
					p.nodes[comb] = pureLaneNode{op: 0x73, a: iv.a, b: xv.b, loadGrp: -1}
					valid[comb] = true
					p.n++
					*terms = append(*terms, comb)
					return true
				}
				*mulNode = saved
			}
		}
		return false
	}

	var termBuf [pureLaneMaxAccTerms]int
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) == 0 || p.isIndLocal[local] {
			continue
		}
		x := p.values[local]
		if !p.entryRead[local] && valid[x] {
			continue
		}
		if p.nAcc == len(p.accs) {
			return false
		}
		terms := termBuf[:0]
		if peelAdd(x, local, &terms) && len(terms) > 0 {
			acc := pureLaneAcc{local: local, kind: pureLaneAccAdd, nTerms: len(terms)}
			copy(acc.terms[:], terms)
			p.accs[p.nAcc] = acc
			p.isAccLocal[local] = true
			p.nAcc++
			continue
		}
		v := p.nodes[x]
		if v.op == 0x73 {
			if int(v.a) == local && valid[v.b] {
				p.accs[p.nAcc] = pureLaneAcc{local: local, kind: pureLaneAccXor, nTerms: 1, terms: [pureLaneMaxAccTerms]int{int(v.b)}}
				p.isAccLocal[local] = true
				p.nAcc++
				continue
			}
			if int(v.b) == local && valid[v.a] {
				p.accs[p.nAcc] = pureLaneAcc{local: local, kind: pureLaneAccXor, nTerms: 1, terms: [pureLaneMaxAccTerms]int{int(v.a)}}
				p.isAccLocal[local] = true
				p.nAcc++
				continue
			}
		}
		terms = termBuf[:0]
		mulNode := -1
		if peelFNV(x, local, &terms, &mulNode) && len(terms) > 0 && mulNode >= 0 {
			acc := pureLaneAcc{local: local, kind: pureLaneAccFNV, nTerms: len(terms), mulNode: mulNode}
			copy(acc.terms[:], terms)
			p.accs[p.nAcc] = acc
			p.isAccLocal[local] = true
			p.nAcc++
			continue
		}
		return false
	}
	if p.nAcc == 0 {
		return false
	}
	// Skip tiny constant-trip inner loops (e.g. <= 24 iterations with multiple
	// inductions/invariants) where per-entry vector setup outweighs 4-wide savings.
	if p.limitNode >= 0 && p.nodes[p.limitNode].op == 0x41 && p.nodes[p.limitNode].v <= 24 && p.nInd >= 2 {
		return false
	}
	// When a pure-compute loop folds 3+ FNV terms per iteration (12+ scalar UMOV+EOR+MUL
	// steps per 4-wide vector iteration), require a substantial compute body so the
	// FP->GP extraction cost does not outweigh NEON parallelism (e.g. image-ycocg).
	if !p.hasLoads {
		fnvTerms := 0
		for i := 0; i < p.nAcc; i++ {
			if p.accs[i].kind == pureLaneAccFNV {
				fnvTerms += p.accs[i].nTerms
			}
		}
		if fnvTerms >= 3 && p.n-p.locals < 90 {
			return false
		}
	}
	// If loads are present and the only accumulator is FNV, require genuine compute
	// work in the body (avoid overhead on pure load-and-FNV hash loops).
	if p.hasLoads {
		allFNV := true
		for i := 0; i < p.nAcc; i++ {
			if p.accs[i].kind != pureLaneAccFNV {
				allFNV = false
			}
		}
		if allFNV {
			// Count non-trivial compute nodes inside the FNV terms.
			var seen [pureLaneMaxNodes]bool
			compute := 0
			var countCompute func(int)
			countCompute = func(x int) {
				if seen[x] {
					return
				}
				seen[x] = true
				n := p.nodes[x]
				switch n.op {
				case 0x20, 0x41, 0x28:
					return
				case 0x45, 0x75, 0x76, 0x6d, 0x6e, 0x70:
					compute++
					countCompute(int(n.a))
				case 0x1b:
					compute += 2
					countCompute(int(n.a))
					countCompute(int(n.b))
					countCompute(int(n.c))
				default:
					compute++
					countCompute(int(n.a))
					countCompute(int(n.b))
				}
			}
			for i := 0; i < p.nAcc; i++ {
				for t := 0; t < p.accs[i].nTerms; t++ {
					countCompute(p.accs[i].terms[t])
				}
			}
			if compute < 4 {
				return false
			}
		}
	} else if p.n-p.locals < 12 {
		return false
	}
	return true
}

func (f *fn) planPureLaneVectors(sc *pureLaneScratch) bool {
	p := &sc.plan
	v := &sc.layout
	*v = pureLaneLayout{vZero: regNone, vMask31: regNone, tmp0: regNone, tmp1: regNone, tmpC: regNone}
	for i := 0; i < p.n; i++ {
		v.regs[i] = regNone
	}
	for i := 0; i < p.nInd; i++ {
		v.indStride[i] = regNone
	}
	for i := 0; i < p.nAcc; i++ {
		v.accVec[i] = regNone
	}

	// Mark reachable nodes and compute Sethi-Ullman subtree heights so DFS
	// post-order schedules deep subtrees first (critical for 32-tap FIR!).
	var mark func(int) uint16
	mark = func(x int) uint16 {
		if v.reachable[x] {
			return v.height[x]
		}
		v.reachable[x] = true
		n := p.nodes[x]
		var h uint16
		switch n.op {
		case 0x20, 0x41:
			h = 1
		case 0x28:
			if p.loadGroups[n.loadGrp].step == 8 {
				v.needDivTmp = true
			}
			h = 1
		case 0x45:
			v.needZero = true
			v.refs[n.a]++
			h = mark(int(n.a)) + 1
		case 0x75, 0x76:
			v.refs[n.a]++
			h = mark(int(n.a)) + 1
		case 0x74:
			v.refs[n.a]++
			ha := mark(int(n.a))
			if p.nodes[n.b].op != 0x41 {
				v.needMask31 = true
				v.needDivTmp = true
				v.refs[n.b]++
				hb := mark(int(n.b))
				if hb > ha {
					ha = hb
				}
			}
			h = ha + 1
		case 0x6d, 0x6e, 0x70:
			v.needDivTmp = true
			v.needTmpC = true
			v.refs[n.a]++
			ha := mark(int(n.a))
			if p.nodes[n.b].op != 0x41 {
				v.refs[n.b]++
				hb := mark(int(n.b))
				if hb > ha {
					ha = hb
				}
			}
			h = ha + 2
		case 0x1b:
			v.needZero = true
			v.refs[n.a]++
			v.refs[n.b]++
			v.refs[n.c]++
			ha, hb, hc := mark(int(n.a)), mark(int(n.b)), mark(int(n.c))
			if hb > ha {
				ha = hb
			}
			if hc > ha {
				ha = hc
			}
			h = ha + 1
		default:
			v.refs[n.a]++
			v.refs[n.b]++
			ha, hb := mark(int(n.a)), mark(int(n.b))
			if hb > ha {
				ha = hb
			}
			h = ha + 1
		}
		v.height[x] = h
		return h
	}
	root := func(x int) { v.refs[x]++; mark(x) }
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			root(p.accs[i].terms[t])
		}
	}
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) == 0 || p.isIndLocal[local] || p.isAccLocal[local] {
			continue
		}
		x := p.values[local]
		if p.nodes[x].op != 0x41 {
			root(x)
		}
	}
	// Ensure any induction that cannot be reconstructed at exit from `count` or
	// a direct load group (invLocal < 0) stays in a vector register.
	for i := 0; i < p.nInd; i++ {
		indLocal := p.inds[i].local
		if v.reachable[indLocal] {
			continue
		}
		if i == p.counterInd && p.latch == pureLaneLatchCountdown {
			continue
		}
		hasDirectLoadGrp := false
		for g := 0; g < p.nLoadGroups; g++ {
			if p.loadGroups[g].indIdx == i && p.loadGroups[g].invLocal < 0 {
				hasDirectLoadGrp = true
				break
			}
		}
		if !hasDirectLoadGrp {
			root(indLocal)
		}
	}

	// Build Sethi-Ullman post-order evaluation schedule for all reachable compute/load nodes.
	var emitted [pureLaneMaxNodes]bool
	var schedule func(int)
	schedule = func(x int) {
		if emitted[x] {
			return
		}
		emitted[x] = true
		n := p.nodes[x]
		switch n.op {
		case 0x20, 0x41:
			return
		case 0x28:
			v.order[v.orderN] = x
			v.orderN++
			return
		case 0x45, 0x75, 0x76:
			schedule(int(n.a))
		case 0x6d, 0x6e, 0x70:
			if p.nodes[n.b].op == 0x41 {
				schedule(int(n.a))
			} else if v.height[n.b] > v.height[n.a] {
				schedule(int(n.b))
				schedule(int(n.a))
			} else {
				schedule(int(n.a))
				schedule(int(n.b))
			}
		case 0x74:
			if p.nodes[n.b].op == 0x41 {
				schedule(int(n.a))
			} else if v.height[n.b] > v.height[n.a] {
				schedule(int(n.b))
				schedule(int(n.a))
			} else {
				schedule(int(n.a))
				schedule(int(n.b))
			}
		case 0x1b:
			// Schedule deepest child first.
			c0, c1, c2 := int(n.a), int(n.b), int(n.c)
			if v.height[c1] > v.height[c0] {
				c0, c1 = c1, c0
			}
			if v.height[c2] > v.height[c1] {
				c1, c2 = c2, c1
			}
			if v.height[c1] > v.height[c0] {
				c0, c1 = c1, c0
			}
			schedule(c0)
			schedule(c1)
			schedule(c2)
		default:
			if v.height[n.b] > v.height[n.a] {
				schedule(int(n.b))
				schedule(int(n.a))
			} else {
				schedule(int(n.a))
				schedule(int(n.b))
			}
		}
		v.order[v.orderN] = x
		v.orderN++
	}
	for i := 0; i < p.nAcc; i++ {
		for t := 0; t < p.accs[i].nTerms; t++ {
			schedule(p.accs[i].terms[t])
		}
	}
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) == 0 || p.isIndLocal[local] || p.isAccLocal[local] {
			continue
		}
		x := p.values[local]
		if p.nodes[x].op != 0x41 {
			schedule(x)
		}
	}

	// Count deduplicated constant uses and invariant local uses across reachable nodes.
	type leafEntry struct {
		isLocal bool
		val     uint32
		local   int
		uses    int
	}
	var leaves [pureLaneMaxNodes]leafEntry
	nLeaves := 0
	for i := 0; i < p.locals; i++ {
		if !v.reachable[i] || p.isIndLocal[i] {
			continue
		}
		leaves[nLeaves] = leafEntry{isLocal: true, local: i, uses: v.refs[i]}
		nLeaves++
	}
	for i := p.locals; i < p.n; i++ {
		if !v.reachable[i] || p.nodes[i].op != 0x41 {
			continue
		}
		val := p.nodes[i].v
		idx := -1
		for k := 0; k < nLeaves; k++ {
			if !leaves[k].isLocal && leaves[k].val == val {
				idx = k
				break
			}
		}
		if idx < 0 {
			idx = nLeaves
			leaves[idx] = leafEntry{val: val}
			nLeaves++
		}
		leaves[idx].uses += v.refs[i]
	}

	inuse := f.blockedFRegs(0)
	alloc := func() Reg {
		for _, r := range fpAllocRegs {
			if !inuse.has(r) && f.fregUser[r] == nilNodeID {
				inuse = inuse.add(r)
				v.mask = v.mask.add(r)
				return r
			}
		}
		return regNone
	}

	if v.needZero {
		v.vZero = alloc()
		if v.vZero == regNone {
			return false
		}
	}
	if v.needMask31 {
		v.vMask31 = alloc()
		if v.vMask31 == regNone {
			return false
		}
	}
	if v.needDivTmp {
		v.tmp0 = alloc()
		v.tmp1 = alloc()
		if v.tmp0 == regNone || v.tmp1 == regNone {
			return false
		}
	}
	for i := 0; i < p.nAcc; i++ {
		if p.accs[i].kind == pureLaneAccAdd || p.accs[i].kind == pureLaneAccXor {
			v.accVec[i] = alloc()
			if v.accVec[i] == regNone {
				return false
			}
		}
	}
	for i := 0; i < p.nInd; i++ {
		indLocal := p.inds[i].local
		if !v.reachable[indLocal] {
			continue
		}
		v.regs[indLocal] = alloc()
		if v.regs[indLocal] == regNone {
			return false
		}
		step4 := p.inds[i].step * 4
		for j := 0; j < i; j++ {
			if v.indStride[j] != regNone && p.inds[j].step*4 == step4 {
				v.indStride[i] = v.indStride[j]
				break
			}
		}
		if v.indStride[i] == regNone {
			v.indStride[i] = alloc()
			if v.indStride[i] == regNone {
				return false
			}
		}
	}

	// Preload magic-multiply & divisor constants for constant div/rem once before loop.
	addDivConst := func(val uint32) {
		for k := 0; k < v.nDivConsts; k++ {
			if v.divConstVal[k] == val {
				return
			}
		}
		if v.nDivConsts < len(v.divConstVal) {
			reg := alloc()
			if reg != regNone {
				v.divConstVal[v.nDivConsts] = val
				v.divConstReg[v.nDivConsts] = reg
				v.nDivConsts++
			}
		}
	}
	for oi := 0; oi < v.orderN; oi++ {
		n := p.nodes[v.order[oi]]
		if (n.op == 0x6d || n.op == 0x6e || n.op == 0x70) && p.nodes[n.b].op == 0x41 {
			d := p.nodes[n.b].v
			if d&(d-1) != 0 {
				if n.op == 0x6d {
					magic, _, _ := railshot.MagicS(uint64(d), 32)
					addDivConst(uint32(magic))
				} else {
					magic, _, _ := railshot.MagicU(uint64(d), 32)
					addDivConst(uint32(magic))
					if n.op == 0x70 {
						addDivConst(d)
					}
				}
			}
		}
	}

	freeRegs := 0
	for _, r := range fpAllocRegs {
		if !inuse.has(r) && f.fregUser[r] == nilNodeID {
			freeRegs++
		}
	}
	// Reserve headroom for DAG temporaries (at least 6 free regs) and tmpC.
	pinBudget := freeRegs - 6
	if pinBudget < 0 {
		pinBudget = 0
	}
	if nLeaves > pinBudget {
		v.needTmpC = true
		if pinBudget > 0 {
			pinBudget--
		}
	}
	if v.needTmpC {
		v.tmpC = alloc()
		if v.tmpC == regNone {
			return false
		}
	}

	// Pin highest-use constants & invariant locals up to pinBudget.
	pinnedCount := 0
	var chosen [pureLaneMaxNodes]bool
	for pinnedCount < pinBudget && pinnedCount < nLeaves {
		best := -1
		for k := 0; k < nLeaves; k++ {
			if chosen[k] {
				continue
			}
			if leaves[k].uses < 2 && nLeaves > pinBudget {
				continue
			}
			if best < 0 || leaves[k].uses > leaves[best].uses {
				best = k
			}
		}
		if best < 0 {
			break
		}
		chosen[best] = true
		reg := alloc()
		if reg == regNone {
			break
		}
		if leaves[best].isLocal {
			loc := leaves[best].local
			v.regs[loc] = reg
			v.invPinned[loc] = true
		} else {
			val := leaves[best].val
			for i := p.locals; i < p.n; i++ {
				if v.reachable[i] && p.nodes[i].op == 0x41 && p.nodes[i].v == val {
					v.regs[i] = reg
					v.constPinned[i] = true
				}
			}
		}
		pinnedCount++
	}

	isUnpinnedLeaf := func(id int) bool {
		n := p.nodes[id]
		if n.op == 0x41 {
			return !v.constPinned[id]
		}
		if n.op == 0x20 && !p.isIndLocal[n.a] {
			return !v.invPinned[n.a]
		}
		return false
	}

	for i := 0; i < p.n; i++ {
		if v.reachable[i] && isUnpinnedLeaf(i) && v.tmpC == regNone {
			v.needTmpC = true
			v.tmpC = alloc()
			if v.tmpC == regNone {
				return false
			}
		}
	}

	// Simulate register allocation in scheduled order.
	refs := v.refs
	consume := func(x int) {
		refs[x]--
		if refs[x] == 0 && p.nodes[x].op != 0x20 && p.nodes[x].op != 0x41 {
			inuse = inuse.remove(v.regs[x])
		}
	}
	for oi := 0; oi < v.orderN; oi++ {
		i := v.order[oi]
		n := p.nodes[i]
		if n.op != 0x28 && n.op != 0x45 && n.op != 0x75 && n.op != 0x76 && n.op != 0x6d && n.op != 0x6e && n.op != 0x70 {
			unpinned := 0
			if isUnpinnedLeaf(int(n.a)) {
				unpinned++
			}
			if (n.op != 0x74 || p.nodes[n.b].op != 0x41) && isUnpinnedLeaf(int(n.b)) {
				unpinned++
			}
			if n.op == 0x1b && isUnpinnedLeaf(int(n.c)) {
				unpinned++
			}
			if unpinned > 1 && v.tmp0 == regNone {
				v.tmp0 = alloc()
				if v.tmp0 == regNone {
					return false
				}
			}
			if unpinned > 2 {
				return false
			}
		}
		v.regs[i] = alloc()
		if v.regs[i] == regNone {
			return false
		}
		switch n.op {
		case 0x28:
		case 0x45, 0x75, 0x76:
			consume(int(n.a))
		case 0x6d, 0x6e, 0x70:
			consume(int(n.a))
			if p.nodes[n.b].op != 0x41 {
				consume(int(n.b))
			}
		case 0x74:
			consume(int(n.a))
			if p.nodes[n.b].op != 0x41 {
				consume(int(n.b))
			}
		case 0x1b:
			consume(int(n.a))
			consume(int(n.b))
			consume(int(n.c))
		default:
			consume(int(n.a))
			consume(int(n.b))
		}
	}
	return true
}

func (f *fn) emitPureLaneLoop(r *wasm.Reader) {
	allowLoads := f.loopMemory && f.opt(optDotLoopVector) && !f.memoryAddr64(0) && !f.threadedMemory0
	if !pureLaneLoopEnabled || !f.hasPureLanePrefix(r, allowLoads) {
		return
	}
	var sc *pureLaneScratch
	if f.sc != nil {
		if f.sc.pureLane == nil {
			f.sc.pureLane = new(pureLaneScratch)
		}
		sc = f.sc.pureLane
	} else {
		sc = new(pureLaneScratch)
	}
	if !f.inspectPureLane(r, sc, allowLoads) {
		return
	}
	if !f.planPureLaneVectors(sc) {
		f.stats.peep("pure-lane-pressure-reject")
		return
	}
	f.emitPureLanePlan(sc)
}

func (f *fn) emitPureLanePlan(sc *pureLaneScratch) {
	p := &sc.plan
	v := &sc.layout

	oldPinned, oldFPinned := f.pinned, f.fpinned
	var gpLeased [2 + 2*pureLaneMaxAcc + pureLaneMaxLoadGroups]Reg
	nGP := 0
	allocGP := func() Reg {
		r := f.allocRegOrNone(0)
		if r != regNone {
			f.pinned = f.pinned.add(r)
			gpLeased[nGP] = r
			nGP++
		}
		return r
	}
	releaseGP := func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for i := 0; i < nGP; i++ {
			f.release(gpLeased[i])
		}
	}

	count := allocGP()
	if count == regNone {
		releaseGP()
		return
	}
	var grpReg [pureLaneMaxLoadGroups]Reg
	var memSizeGP Reg = regNone
	if p.nLoadGroups > 0 {
		for g := 0; g < p.nLoadGroups; g++ {
			grpReg[g] = allocGP()
			if grpReg[g] == regNone {
				releaseGP()
				return
			}
		}
		if f.memSizeReg != regNone {
			memSizeGP = f.memSizeReg
		} else {
			memSizeGP = allocGP()
			if memSizeGP == regNone {
				releaseGP()
				return
			}
		}
	}
	var fnvAccReg [pureLaneMaxAcc]Reg
	var fnvMulReg [pureLaneMaxAcc]Reg
	for i := 0; i < p.nAcc; i++ {
		if p.accs[i].kind != pureLaneAccFNV {
			continue
		}
		fnvAccReg[i] = allocGP()
		if fnvAccReg[i] == regNone {
			releaseGP()
			return
		}
		mn := p.nodes[p.accs[i].mulNode]
		sharedMul := regNone
		for j := 0; j < i; j++ {
			if p.accs[j].kind == pureLaneAccFNV {
				prev := p.nodes[p.accs[j].mulNode]
				if prev.op == mn.op && prev.v == mn.v && prev.a == mn.a {
					sharedMul = fnvMulReg[j]
					break
				}
			}
		}
		if sharedMul != regNone {
			fnvMulReg[i] = sharedMul
		} else {
			fnvMulReg[i] = allocGP()
			if fnvMulReg[i] == regNone {
				releaseGP()
				return
			}
		}
	}

	read := func(local int, dst Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(dst, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(dst, 0)
		} else {
			f.ld32(dst, SP, f.localOff(local))
		}
	}
	write := func(local int, src Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.a.MovReg32(reg, src)
		} else {
			f.st64(SP, f.localOff(local), src)
		}
	}

	// Recover/materialize zero locals before guards so both vector and scalar paths agree.
	for local := 0; local < p.locals; local++ {
		need := p.written&(uint64(1)<<uint(local)) != 0 || v.reachable[local]
		for g := 0; g < p.nLoadGroups; g++ {
			if p.inds[p.loadGroups[g].indIdx].local == local || p.loadGroups[g].invLocal == local {
				need = true
			}
		}
		if need && f.locals[local].state == lsConstZero {
			_, _, pinned := f.pinReg(local)
			f.materializeZeroLocal(local, !pinned)
		}
	}
	if p.limitNode >= 0 && p.nodes[p.limitNode].op == 0x20 {
		limLocal := int(p.nodes[p.limitNode].a)
		if f.locals[limLocal].state == lsConstZero {
			_, _, pinned := f.pinReg(limLocal)
			f.materializeZeroLocal(limLocal, !pinned)
		}
	}

	var toScalar [4 + 2*pureLaneMaxLoadGroups]int
	nGuard := 0
	guard := func(cc Cond) { toScalar[nGuard] = f.a.Bcond(cc); nGuard++ }

	// Compute remaining unsigned distance in `count` (units of stepMag).
	counterLocal := p.inds[p.counterInd].local
	switch p.latch {
	case pureLaneLatchCountdown:
		read(counterLocal, count)
	case pureLaneLatchNeUp:
		read(counterLocal, X16)
		lim := p.nodes[p.limitNode]
		if lim.op == 0x41 {
			f.a.MovImm64(count, uint64(lim.v))
		} else {
			read(int(lim.a), count)
		}
		f.a.Sub32(count, count, X16)
	case pureLaneLatchNeDown:
		read(counterLocal, count)
		lim := p.nodes[p.limitNode]
		if lim.op == 0x41 {
			f.a.MovImm64(X16, uint64(lim.v))
		} else {
			read(int(lim.a), X16)
		}
		f.a.Sub32(count, count, X16)
	case pureLaneLatchLtU:
		read(counterLocal, X16)
		lim := p.nodes[p.limitNode]
		if lim.op == 0x41 {
			f.a.MovImm64(count, uint64(lim.v))
		} else {
			read(int(lim.a), count)
		}
		f.cmpRR(X16, count, false)
		guard(condAE)
		f.a.Sub32(count, count, X16)
	}

	if p.stepMag > 1 && p.latch != pureLaneLatchLtU {
		f.a.TstImm32(count, p.stepMag-1)
		guard(condNE)
	}
	chunk := 4 * p.stepMag
	f.a.CmpImm32(count, chunk)
	if p.hasExitTail {
		guard(condBE)
	} else {
		guard(condB)
	}

	// Range & 32-bit wrap guard for each read-only load group.
	if p.nLoadGroups > 0 {
		if f.memSizeReg == regNone {
			f.ld64(memSizeGP, linMemReg, -int32(bdCurBytes))
		}
		stepShift := uint8(bits.TrailingZeros32(p.stepMag))
		for g := 0; g < p.nLoadGroups; g++ {
			lg := p.loadGroups[g]
			indLocal := p.inds[lg.indIdx].local
			// Compute start32 = uint32(indLocal + invLocal + baseBias) in grpReg[g].
			read(indLocal, grpReg[g])
			if lg.invLocal >= 0 {
				read(lg.invLocal, X16)
				f.a.Add32(grpReg[g], grpReg[g], X16)
			}
			if lg.baseBias != 0 {
				f.a.MovImm64(X16, uint64(lg.baseBias))
				f.a.Add32(grpReg[g], grpReg[g], X16)
			}
			// Compute vecIters = (count >> stepShift) &^ 3 (or (count - 1) for exit tail),
			// then vecBytes = vecIters * lg.step.
			if p.hasExitTail {
				f.a.SubImm32(X16, count, 1)
			} else {
				f.a.MovReg32(X16, count)
			}
			if stepShift > 0 {
				f.a.LsrImm32(X16, X16, stepShift)
			}
			f.a.AndImm32(X16, X16, ^uint32(3))
			loadShift := uint8(2) // step == 4
			if lg.step == 8 {
				loadShift = 3
			}
			f.a.LslImm64(X16, X16, loadShift)
			// X16 = start32 + vecBytes + span (all 64-bit, checking no 32-bit wrap).
			f.a.Add64(X16, grpReg[g], X16)
			if lg.span != 0 {
				f.a.AddImm64(X16, X16, lg.span)
			}
			// Verify no 32-bit address wrap across [start32, start32 + vecBytes + span).
			f.a.MovImm64(X17, 1<<32)
			f.cmpRR(X16, X17, true)
			guard(condA)
			// Verify linear-memory bounds including Wasm memOff.
			if lg.memOff != 0 {
				f.a.MovImm64(X17, uint64(lg.memOff))
				f.a.Add64(X16, X16, X17)
			}
			f.cmpRR(X16, memSizeGP, true)
			guard(condA)
			// Convert grpReg[g] to host pointer: linMemReg + start32 + memOff.
			if lg.memOff != 0 {
				f.a.MovImm64(X16, uint64(lg.memOff))
				f.a.Add64(grpReg[g], grpReg[g], X16)
			}
			f.a.Add64(grpReg[g], grpReg[g], linMemReg)
		}
	}

	f.fpinned = f.fpinned.union(v.mask)

	if v.vZero != regNone {
		f.a.NeonEor16b(v.vZero, v.vZero, v.vZero)
	}
	if v.vMask31 != regNone {
		f.a.MovImm64(X16, 31)
		f.a.NeonDupGprS(v.vMask31, X16)
	}
	for i := 0; i < p.nInd; i++ {
		indLocal := p.inds[i].local
		if !v.reachable[indLocal] {
			continue
		}
		read(indLocal, X16)
		f.a.NeonDupGprS(v.regs[indLocal], X16)
		step := int64(int32(p.inds[i].step))
		if step > 4095 || step < -4095 {
			f.a.MovImm64(X17, uint64(p.inds[i].step))
		}
		for lane := byte(1); lane < 4; lane++ {
			if step >= 0 && step <= 4095 {
				f.a.AddImm32(X16, X16, uint32(step))
			} else if step < 0 && step >= -4095 {
				f.a.SubImm32(X16, X16, uint32(-step))
			} else {
				f.a.Add32(X16, X16, X17)
			}
			f.a.NeonInsS(v.regs[indLocal], X16, lane)
		}
		first := true
		for j := 0; j < i; j++ {
			if v.indStride[j] == v.indStride[i] {
				first = false
				break
			}
		}
		if first {
			f.a.MovImm64(X16, uint64(p.inds[i].step*4))
			f.a.NeonDupGprS(v.indStride[i], X16)
		}
	}
	for local := 0; local < p.locals; local++ {
		if !v.reachable[local] || p.isIndLocal[local] || !v.invPinned[local] {
			continue
		}
		read(local, X16)
		f.a.NeonDupGprS(v.regs[local], X16)
	}
	var initedMask regMask
	for i := p.locals; i < p.n; i++ {
		if !v.reachable[i] || p.nodes[i].op != 0x41 || !v.constPinned[i] {
			continue
		}
		reg := v.regs[i]
		if initedMask.has(reg) {
			continue
		}
		initedMask = initedMask.add(reg)
		f.a.MovImm64(X16, uint64(p.nodes[i].v))
		f.a.NeonDupGprS(reg, X16)
	}
	for k := 0; k < v.nDivConsts; k++ {
		f.a.MovImm64(X16, uint64(v.divConstVal[k]))
		f.a.NeonDupGprS(v.divConstReg[k], X16)
	}
	findDivConst := func(val uint32, fallback Reg) Reg {
		for k := 0; k < v.nDivConsts; k++ {
			if v.divConstVal[k] == val {
				return v.divConstReg[k]
			}
		}
		f.a.MovImm64(X16, uint64(val))
		f.a.NeonDupGprS(fallback, X16)
		return fallback
	}
	for i := 0; i < p.nAcc; i++ {
		switch p.accs[i].kind {
		case pureLaneAccAdd, pureLaneAccXor:
			f.a.NeonEor16b(v.accVec[i], v.accVec[i], v.accVec[i])
		case pureLaneAccFNV:
			read(p.accs[i].local, fnvAccReg[i])
			firstMul := true
			for j := 0; j < i; j++ {
				if p.accs[j].kind == pureLaneAccFNV && fnvMulReg[j] == fnvMulReg[i] {
					firstMul = false
					break
				}
			}
			if firstMul {
				mn := p.nodes[p.accs[i].mulNode]
				if mn.op == 0x41 {
					f.a.MovImm64(fnvMulReg[i], uint64(mn.v))
				} else {
					read(int(mn.a), fnvMulReg[i])
				}
			}
		}
	}

	loadOp := func(nodeID int, scratch Reg) Reg {
		n := p.nodes[nodeID]
		if n.op == 0x41 && !v.constPinned[nodeID] {
			f.a.MovImm64(X16, uint64(n.v))
			f.a.NeonDupGprS(scratch, X16)
			return scratch
		}
		if n.op == 0x20 && !p.isIndLocal[n.a] && !v.invPinned[n.a] {
			read(int(n.a), X16)
			f.a.NeonDupGprS(scratch, X16)
			return scratch
		}
		return v.regs[nodeID]
	}
	loadPair := func(na, nb int) (Reg, Reg) {
		a := loadOp(na, v.tmpC)
		bs := v.tmpC
		if a == v.tmpC {
			bs = v.tmp0
		}
		return a, loadOp(nb, bs)
	}

	for f.a.Len()%32 != 0 {
		f.a.Nop()
	}
	loop := f.a.Len()
	for oi := 0; oi < v.orderN; oi++ {
		i := v.order[oi]
		n := p.nodes[i]
		dst := v.regs[i]
		switch n.op {
		case 0x28: // i32.load
			g := n.loadGrp
			lg := p.loadGroups[g]
			delta := int32(n.v)
			if lg.step == 4 {
				f.a.LdrQ(dst, grpReg[g], delta)
			} else {
				// step == 8: extract 4 stride-2 words via LdrQ + LdrQ + UZP1.4S.
				f.a.LdrQ(v.tmp0, grpReg[g], delta)
				f.a.LdrQ(v.tmp1, grpReg[g], delta+16)
				f.a.NeonUzp1S(dst, v.tmp0, v.tmp1)
			}
		case 0x45:
			a := loadOp(int(n.a), v.tmpC)
			f.a.NeonCmeqS(dst, a, v.vZero)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x46:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmeqS(dst, a, b)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x47:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmeqS(dst, a, b)
			f.a.NeonNot16b(dst, dst)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x48:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmgtS(dst, b, a)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x49:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmhiS(dst, b, a)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4a:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmgtS(dst, a, b)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4b:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmhiS(dst, a, b)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4c:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmgeS(dst, b, a)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4d:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmhsS(dst, b, a)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4e:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmgeS(dst, a, b)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x4f:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonCmhsS(dst, a, b)
			f.a.NeonUshrS(dst, dst, 31)
		case 0x6a:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonAddS(dst, a, b)
		case 0x6b:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonSubS(dst, a, b)
		case 0x6c:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonMulS(dst, a, b)
		case 0x71:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonAnd16b(dst, a, b)
		case 0x72:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonOrr16b(dst, a, b)
		case 0x73:
			a, b := loadPair(int(n.a), int(n.b))
			f.a.NeonEor16b(dst, a, b)
		case 0x74:
			if p.nodes[n.b].op == 0x41 {
				a := loadOp(int(n.a), v.tmpC)
				shift := uint8(p.nodes[n.b].v & 31)
				if shift == 0 {
					f.a.NeonOrr16b(dst, a, a)
				} else {
					f.a.NeonShlS(dst, a, shift)
				}
			} else {
				a, b := loadPair(int(n.a), int(n.b))
				f.a.NeonAnd16b(v.tmp1, b, v.vMask31)
				f.a.NeonUshlS(dst, a, v.tmp1)
			}
		case 0x75:
			a := loadOp(int(n.a), v.tmpC)
			shift := uint8(p.nodes[n.b].v & 31)
			if shift == 0 {
				f.a.NeonOrr16b(dst, a, a)
			} else {
				f.a.NeonSshrS(dst, a, shift)
			}
		case 0x76:
			a := loadOp(int(n.a), v.tmpC)
			shift := uint8(p.nodes[n.b].v & 31)
			if shift == 0 {
				f.a.NeonOrr16b(dst, a, a)
			} else {
				f.a.NeonUshrS(dst, a, shift)
			}
		case 0x6e, 0x70:
			if p.nodes[n.b].op != 0x41 {
				// Variable unsigned division with statically proven nonzero divisor.
				a, b := loadPair(int(n.a), int(n.b))
				for lane := byte(0); lane < 4; lane++ {
					f.a.NeonUmovS(X16, a, lane)
					f.a.NeonUmovS(X17, b, lane)
					f.a.Udiv32(X16, X16, X17)
					f.a.NeonInsS(dst, X16, lane)
				}
				break
			}
			a := loadOp(int(n.a), v.tmpC)
			d := p.nodes[n.b].v
			if d&(d-1) == 0 {
				k := uint8(bits.TrailingZeros32(d))
				if n.op == 0x6e {
					f.a.NeonUshrS(dst, a, k)
				} else {
					f.a.MovImm64(X16, uint64(d-1))
					f.a.NeonDupGprS(v.tmp0, X16)
					f.a.NeonAnd16b(dst, a, v.tmp0)
				}
			} else {
				magic, shift, add := railshot.MagicU(uint64(d), 32)
				vMagic := findDivConst(uint32(magic), dst)
				f.a.NeonUmullDfromS(v.tmp0, a, vMagic)
				f.a.NeonUmull2DfromS(v.tmp1, a, vMagic)
				f.a.NeonUzp2S(dst, v.tmp0, v.tmp1)
				if add {
					f.a.NeonSubS(v.tmp0, a, dst)
					f.a.NeonUshrS(v.tmp0, v.tmp0, 1)
					f.a.NeonAddS(dst, dst, v.tmp0)
				}
				if shift > 0 {
					f.a.NeonUshrS(dst, dst, uint8(shift))
				}
				if n.op == 0x70 {
					vD := findDivConst(d, v.tmp1)
					f.a.NeonMulS(v.tmp0, dst, vD)
					f.a.NeonSubS(dst, a, v.tmp0)
				}
			}
		case 0x6d:
			if p.nodes[n.b].op != 0x41 {
				// Variable signed division with statically proven positive divisor (>= 1).
				a, b := loadPair(int(n.a), int(n.b))
				for lane := byte(0); lane < 4; lane++ {
					f.a.NeonUmovS(X16, a, lane)
					f.a.NeonUmovS(X17, b, lane)
					f.a.Sdiv32(X16, X16, X17)
					f.a.NeonInsS(dst, X16, lane)
				}
				break
			}
			a := loadOp(int(n.a), v.tmpC)
			d := uint32(p.nodes[n.b].v)
			if d&(d-1) == 0 {
				k := uint8(bits.TrailingZeros32(d))
				f.a.NeonSshrS(v.tmp0, a, 31)
				f.a.NeonUshrS(v.tmp0, v.tmp0, 32-k)
				f.a.NeonAddS(dst, a, v.tmp0)
				f.a.NeonSshrS(dst, dst, k)
			} else {
				magic, shift, addN := railshot.MagicS(uint64(d), 32)
				vMagic := findDivConst(uint32(magic), dst)
				f.a.NeonSmullDfromS(v.tmp0, a, vMagic)
				f.a.NeonSmull2DfromS(v.tmp1, a, vMagic)
				f.a.NeonUzp2S(dst, v.tmp0, v.tmp1)
				if addN {
					f.a.NeonAddS(dst, dst, a)
				}
				if shift > 0 {
					f.a.NeonSshrS(dst, dst, uint8(shift))
				}
				f.a.NeonUshrS(v.tmp0, dst, 31)
				f.a.NeonAddS(dst, dst, v.tmp0)
			}
		case 0x1b:
			a := loadOp(int(n.a), v.tmpC)
			bScratch := v.tmpC
			if a == v.tmpC {
				bScratch = v.tmp0
			}
			b := loadOp(int(n.b), bScratch)
			cScratch := bScratch
			if b == bScratch {
				if bScratch == v.tmpC {
					cScratch = v.tmp0
				} else {
					cScratch = dst
				}
			}
			c := loadOp(int(n.c), cScratch)
			f.a.NeonCmeqS(dst, c, v.vZero)
			f.a.NeonBsl16b(dst, b, a)
		}
	}

	// Accumulate all reductions.
	for i := 0; i < p.nAcc; i++ {
		acc := p.accs[i]
		switch acc.kind {
		case pureLaneAccAdd:
			for t := 0; t < acc.nTerms; t++ {
				tr := loadOp(acc.terms[t], v.tmpC)
				f.a.NeonAddS(v.accVec[i], v.accVec[i], tr)
			}
		case pureLaneAccXor:
			tr := loadOp(acc.terms[0], v.tmpC)
			f.a.NeonEor16b(v.accVec[i], v.accVec[i], tr)
		case pureLaneAccFNV:
			accR := fnvAccReg[i]
			mulR := fnvMulReg[i]
			for lane := byte(0); lane < 4; lane++ {
				for t := 0; t < acc.nTerms; t++ {
					tid := acc.terms[t]
					tn := p.nodes[tid]
					if tn.op == 0x41 && !v.constPinned[tid] {
						f.a.MovImm64(X16, uint64(tn.v))
					} else if tn.op == 0x20 && !p.isIndLocal[tn.a] && !v.invPinned[tn.a] {
						read(int(tn.a), X16)
					} else {
						f.a.NeonUmovS(X16, v.regs[tid], lane)
					}
					f.a.Eor32(accR, accR, X16)
					f.a.Mul32(accR, accR, mulR)
				}
			}
		}
	}

	// Advance induction vectors and load group host pointers.
	for i := 0; i < p.nInd; i++ {
		indLocal := p.inds[i].local
		if v.reachable[indLocal] {
			f.a.NeonAddS(v.regs[indLocal], v.regs[indLocal], v.indStride[i])
		}
	}
	for g := 0; g < p.nLoadGroups; g++ {
		f.a.AddImm64(grpReg[g], grpReg[g], 4*p.loadGroups[g].step)
	}
	f.a.SubImm32(count, count, chunk)
	f.a.CmpImm32(count, chunk)
	if p.hasExitTail {
		f.patchBranch19(f.a.Bcond(condA), loop)
	} else {
		f.patchBranch19(f.a.Bcond(condAE), loop)
	}

	// Commit final accumulator values.
	for i := 0; i < p.nAcc; i++ {
		acc := p.accs[i]
		switch acc.kind {
		case pureLaneAccAdd:
			f.a.NeonAddvS(v.accVec[i], v.accVec[i])
			f.a.NeonUmovS(X16, v.accVec[i], 0)
			read(acc.local, X17)
			f.a.Add32(X16, X16, X17)
			write(acc.local, X16)
		case pureLaneAccXor:
			read(acc.local, X17)
			for lane := byte(0); lane < 4; lane++ {
				f.a.NeonUmovS(X16, v.accVec[i], lane)
				f.a.Eor32(X17, X17, X16)
			}
			write(acc.local, X17)
		case pureLaneAccFNV:
			write(acc.local, fnvAccReg[i])
		}
	}

	// Commit final induction locals.
	for i := 0; i < p.nInd; i++ {
		indLocal := p.inds[i].local
		if v.reachable[indLocal] {
			f.a.NeonUmovS(X16, v.regs[indLocal], 0)
			write(indLocal, X16)
			continue
		}
		if i == p.counterInd && p.latch == pureLaneLatchCountdown {
			write(indLocal, count)
			continue
		}
		// Reconstruct from a direct load group (invLocal < 0).
		for g := 0; g < p.nLoadGroups; g++ {
			lg := p.loadGroups[g]
			if lg.indIdx == i && lg.invLocal < 0 {
				f.a.Sub64(X16, grpReg[g], linMemReg)
				sub := uint64(lg.baseBias) + uint64(lg.memOff)
				if sub != 0 {
					f.a.MovImm64(X17, sub)
					f.a.Sub32(X16, X16, X17)
				}
				write(indLocal, X16)
				break
			}
		}
	}
	// Commit written scratch locals (lane 3 of their last-iteration expression).
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) == 0 || p.isIndLocal[local] || p.isAccLocal[local] {
			continue
		}
		x := p.values[local]
		xn := p.nodes[x]
		if xn.op == 0x41 {
			f.a.MovImm64(X16, uint64(xn.v))
		} else if xn.op == 0x20 && !p.isIndLocal[xn.a] && !v.invPinned[xn.a] {
			read(int(xn.a), X16)
		} else if x < p.locals && p.isIndLocal[x] {
			indIdx := -1
			for j := 0; j < p.nInd; j++ {
				if p.inds[j].local == x {
					indIdx = j
					break
				}
			}
			f.a.NeonUmovS(X16, v.regs[x], 0)
			f.a.MovImm64(X17, uint64(p.inds[indIdx].step))
			f.a.Sub32(X16, X16, X17)
		} else {
			f.a.NeonUmovS(X16, v.regs[x], 3)
		}
		write(local, X16)
	}

	if !p.hasExitTail {
		finished := f.a.Cbz32(count)
		f.pureReduce = &pureReduceJoin{depth: len(f.ctrl) + 1, site: finished, written: p.written}
	}
	for i := 0; i < nGuard; i++ {
		f.patchBranch19(toScalar[i], f.a.Len())
	}
	releaseGP()
	for local := 0; local < p.locals; local++ {
		if p.written&(uint64(1)<<uint(local)) != 0 {
			f.setFactsForLocal(local, 0)
			if _, _, pin := f.pinReg(local); pin {
				f.locals[local].state = lsReg
			} else {
				f.locals[local].state = lsMem
			}
		}
	}
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	if p.hasLoads {
		f.stats.peep("pure-lane-load-vector")
	} else {
		f.stats.peep("pure-lane-vector")
	}
}
