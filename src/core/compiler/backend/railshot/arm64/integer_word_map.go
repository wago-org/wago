// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

var integerWordMapEnabled = os.Getenv("WAGO_ARM64_NO_INTEGER_WORD_MAP") != "1"
var integerFloatMapEnabled = os.Getenv("WAGO_ARM64_NO_INTEGER_FLOAT_MAP") != "1"
var integerMapIntervalsEnabled = os.Getenv("WAGO_ARM64_NO_INTEGER_MAP_INTERVALS") != "1"

const integerWordMapWorkLimit = 4096

// One flat iteration, with mutable source cells and owned exact-i32 nodes.
// Initially only pure maps without loads are admitted: the full output range
// can be guarded without alias assumptions or speculative trapping arithmetic.
type integerWordMapPlan struct {
	nodes                       [128]shared.LoopExpression
	locals                      [32]shared.LoopLocal[machineType, int]
	stores                      [4]shared.LoopStore[int]
	n, localN, storeN           int
	index, pointer, limit, root int
	bias                        uint32
	offset                      uint64
	used                        [128]bool
	uses                        [128]uint8
	proofWork, proofLimit       int
	storeOp, conversion         byte
	negZeroLatch                bool
}

func (p *integerWordMapPlan) elementBytes() uint32 {
	switch p.storeOp {
	case 0x39:
		return 8
	case 0x3b:
		return 2
	case 0x3a:
		return 1
	default:
		return 4
	}
}

func (p *integerWordMapPlan) local(index int) *shared.LoopLocal[machineType, int] {
	i := shared.FindLoopLocal(p.locals[:p.localN], uint32(index))
	if i < 0 {
		return nil
	}
	return &p.locals[i]
}

func (p *integerWordMapPlan) increment(x, initial int) (uint32, bool) {
	n := p.nodes[x]
	if n.Op != 0x6a {
		return 0, false
	}
	a, b := n.Left, n.Right
	if a != initial {
		a, b = b, a
	}
	if a != initial || p.nodes[b].Op != 0x41 {
		return 0, false
	}
	return uint32(p.nodes[b].Bits), true
}

func (p *integerWordMapPlan) invariantLeaf(x int) bool {
	n := p.nodes[x]
	return n.Op == 0x41 || n.Op == 0x20 && !p.local(n.Left).Written
}

// Flatten only addition/subtraction in their exact modular i32 domain. There
// is one chosen source-local input; widened memory offsets stay separate.
func (p *integerWordMapPlan) affine(x, local int, visits *int) (coefficient, bias uint32, ok bool) {
	*visits++
	p.proofWork++
	if *visits > 128 || p.proofWork > p.proofLimit {
		return 0, 0, false
	}
	n := p.nodes[x]
	switch n.Op {
	case 0x41:
		return 0, uint32(n.Bits), true
	case 0x20:
		return 1, 0, n.Left == local
	case 0x6a, 0x6b:
		a, b, ok := p.affine(n.Left, local, visits)
		if !ok {
			return 0, 0, false
		}
		c, d, ok := p.affine(n.Right, local, visits)
		if !ok {
			return 0, 0, false
		}
		if n.Op == 0x6b {
			return a - c, b - d, true
		}
		return a + c, b + d, true
	}
	return 0, 0, false
}

func (p *integerWordMapPlan) same(x, y int, delta uint32, visits *int) bool {
	*visits++
	p.proofWork++
	if *visits > 512 || p.proofWork > p.proofLimit {
		return false
	}
	a, b := p.nodes[x], p.nodes[y]
	av, bv := 0, 0
	ac, ab, ao := p.affine(x, p.index, &av)
	bc, bb, bo := p.affine(y, p.index, &bv)
	if ao && bo {
		return ac == bc && ab+ac*delta == bb
	}
	if a.Op != b.Op {
		return false
	}
	if a.Op == 0x20 {
		return a.Left == b.Left
	}
	if a.Op == 0x41 {
		return a.Bits == b.Bits
	}
	if a.Op == 0x28 {
		if a.Bits != b.Bits {
			return false
		}
		var av2, bv2 int
		ac2, ab2, ao2 := p.affine(a.Left, p.pointer, &av2)
		bc2, bb2, bo2 := p.affine(b.Left, p.pointer, &bv2)
		return ao2 && bo2 && ac2 == 1 && bc2 == 1 && ab2+delta*p.elementBytes() == bb2
	}
	if a.Op == 0x6a && b.Op == 0x6a && a.Left == b.Left && p.nodes[a.Right].Op == 0x41 && p.nodes[b.Right].Op == 0x41 {
		// Handle (inv + index) + c0 vs (inv + index) + (c0 + delta), e.g. PRNG seeded by row+col.
		inner := p.nodes[a.Left]
		if inner.Op == 0x6a {
			l, r := p.nodes[inner.Left], p.nodes[inner.Right]
			idxSide := (l.Op == 0x20 && l.Left == p.index && p.invariantLeaf(inner.Right)) ||
				(r.Op == 0x20 && r.Left == p.index && p.invariantLeaf(inner.Left))
			if idxSide && uint32(a.Right)+0 >= 0 && uint32(p.nodes[a.Right].Bits)+delta == uint32(p.nodes[b.Right].Bits) {
				return true
			}
		}
	}
	if a.Op == 0xb2 || a.Op == 0xb3 || a.Op == 0xb7 || a.Op == 0xb8 {
		return p.same(a.Left, b.Left, delta, visits)
	}
	return p.same(a.Left, b.Left, delta, visits) && p.same(a.Right, b.Right, delta, visits)
}

func (p *integerWordMapPlan) mark(x int, depth int) bool {
	p.proofWork++
	if depth > 12 || p.proofWork > p.proofLimit {
		return false
	}
	if p.used[x] {
		return true
	}
	p.used[x] = true
	n := p.nodes[x]
	switch n.Op {
	case 0x41:
		return true
	case 0x20:
		return n.Left == p.index || !p.local(n.Left).Written
	case 0x28:
		if p.storeOp != 0x36 || n.Bits != p.offset {
			return false
		}
		visits := 0
		c, b, ok := p.affine(n.Left, p.pointer, &visits)
		return ok && c == 1 && b == p.bias
	case 0x74, 0x75, 0x76:
		if p.nodes[n.Right].Op != 0x41 {
			return false
		}
		p.uses[n.Left]++
		return p.mark(n.Left, depth+1)
	case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73:
		p.uses[n.Left]++
		p.uses[n.Right]++
		return p.mark(n.Left, depth+1) && p.mark(n.Right, depth+1)
	}
	return false
}

func (p *integerWordMapPlan) finish(entryRead [32]bool) bool {
	return p.finishWithPointer(entryRead, -1)
}

func (p *integerWordMapPlan) finishWithPointer(entryRead [32]bool, forcedPointer int) bool {
	for _, cell := range p.locals[:p.localN] {
		if !cell.Written {
			continue
		}
		if forcedPointer >= 0 && int(cell.Index) != forcedPointer {
			continue
		}
		if int(cell.Index) == p.index && p.elementBytes() != 1 {
			continue
		}
		step, ok := p.increment(cell.Value, cell.Initial)
		if !ok || step != p.elementBytes()*uint32(p.storeN) {
			continue
		}
		p.pointer = int(cell.Index)
		bias := uint32(0xffffffff)
		var offsets [4]uint32
		valid := true
		for i, s := range p.stores[:p.storeN] {
			visits := 0
			c, b, ok := p.affine(s.Address, p.pointer, &visits)
			if !ok || c != 1 || b > 1<<20 || s.Offset != p.stores[0].Offset {
				valid = false
				break
			}
			offsets[i] = b
			if b < bias {
				bias = b
				p.root = s.Value
			}
		}
		if !valid {
			continue
		}
		var lanes uint8
		for i, s := range p.stores[:p.storeN] {
			d := offsets[i] - bias
			visits := 0
			width := p.elementBytes()
			if d%width != 0 || d/width >= uint32(p.storeN) || lanes&(1<<(d/width)) != 0 || !p.same(p.root, s.Value, d/width, &visits) {
				valid = false
				break
			}
			lanes |= 1 << (d / width)
		}
		if !valid {
			continue
		}
		for i, other := range p.locals[:p.localN] {
			if other.Written && entryRead[i] && int(other.Index) != p.index && int(other.Index) != p.pointer {
				valid = false
			}
		}
		if !valid {
			continue
		}
		p.used = [128]bool{}
		p.uses = [128]uint8{}
		p.conversion = 0
		if p.storeOp == 0x38 || p.storeOp == 0x39 {
			n := p.nodes[p.root]
			if p.storeOp == 0x38 && (n.Op == 0xb2 || n.Op == 0xb3) || p.storeOp == 0x39 && (n.Op == 0xb7 || n.Op == 0xb8) {
				p.root, p.conversion = n.Left, n.Op
			} else {
				continue
			}
		}
		p.bias, p.offset = bias, p.stores[0].Offset
		if !p.mark(p.root, 0) {
			continue
		}
		// Reject any i32.load that doesn't match a proved store address BEFORE that store.
		unusedLoad := false
		for i := 0; i < p.n; i++ {
			if p.nodes[i].Op == 0x28 {
				matched := false
				for k := 0; k < p.storeN; k++ {
					v := 0
					c, b, ok := p.affine(p.nodes[i].Left, p.pointer, &v)
					if ok && c == 1 && b == offsets[k] && p.nodes[i].Bits == p.offset && p.nodes[i].PC < p.stores[k].PC {
						matched = true
						break
					}
				}
				if !matched {
					unusedLoad = true
					break
				}
			}
		}
		if unusedLoad {
			continue
		}
		p.uses[p.root]++
		return true
	}
	return false
}

func (f *fn) emitIntegerWordMapPlan(p *integerWordMapPlan) {
	// Simulate the fixed topological schedule before leasing native scratch.
	uses := p.uses
	live, peak, constants := 0, 0, 0
	for i, n := range p.nodes[:p.n] {
		if !p.used[i] {
			continue
		}
		if p.invariantLeaf(i) {
			constants++
			continue
		}
		live++
		if live > peak {
			peak = live
		}
		if n.Op != 0x20 && n.Op != 0x28 {
			uses[n.Left]--
			if uses[n.Left] == 0 && !p.invariantLeaf(n.Left) {
				live--
			}
			if n.Op != 0x74 && n.Op != 0x75 && n.Op != 0x76 {
				uses[n.Right]--
				if uses[n.Right] == 0 && !p.invariantLeaf(n.Right) {
					live--
				}
			}
		}
	}
	if constants > 8 {
		return
	}
	available := 0
	blocked := f.blockedFRegs(0)
	for _, r := range fpAllocRegs {
		if !blocked.has(r) && f.fregUser[r] == nilNodeID {
			available++
		}
	}
	conversionScratch := 0
	if p.conversion != 0 || p.storeOp == 0x3a || p.storeOp == 0x3b {
		conversionScratch = 1
	}
	if available < constants+peak+1+conversionScratch {
		f.stats.peep("integer-word-map-pressure-reject")
		return
	}
	oldPinned, oldFPinned := f.pinned, f.fpinned
	var gp [4]Reg
	for i := range gp {
		gp[i] = regNone
	}
	defer func() {
		f.pinned, f.fpinned = oldPinned, oldFPinned
		for _, r := range gp {
			if r != regNone {
				f.release(r)
			}
		}
	}()
	for i := range gp {
		gp[i] = f.allocRegOrNone(0)
		if gp[i] == regNone {
			f.stats.peep("integer-word-map-gp-reject")
			return
		}
		f.pinned = f.pinned.add(gp[i])
	}
	pointer, index, remaining, size := gp[0], gp[1], gp[2], gp[3]
	read := func(local int, r Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.recoverLocal(local)
			f.a.MovReg32(r, reg)
		} else if f.locals[local].state == lsConstZero {
			f.a.MovImm64(r, 0)
		} else {
			f.ld32(r, SP, f.localOff(local))
		}
	}
	// Recover all homes before a runtime guard can bypass an invariant reload.
	for _, cell := range p.locals[:p.localN] {
		f.recoverLocal(int(cell.Index))
	}
	for _, local := range []int{p.index, p.pointer} {
		if f.locals[local].state == lsConstZero {
			f.materializeZeroLocal(local, true)
		}
	}
	read(p.index, index)
	read(p.pointer, pointer)
	var guards [8]int
	ng := 0
	guard := func(c Cond) { guards[ng] = f.a.Bcond(c); ng++ }
	shift := uint8(2)
	switch p.elementBytes() {
	case 8:
		shift = 3
	case 2:
		shift = 1
	case 1:
		shift = 0
	}
	if p.negZeroLatch {
		// pointer counts up to 0 by elementBytes*storeN; remaining bytes = -pointer (mod 2^32).
		f.a.Sub32(remaining, a64.ZR, pointer)
		if shift > 0 {
			f.a.TstImm32(remaining, (uint32(1)<<shift)-1)
			guard(condNE)
			f.a.LsrImm32(remaining, remaining, shift)
		}
		f.cmpImm(remaining, uint32(4+p.storeN), false)
		guard(condB)
		if p.storeN != 1 {
			f.a.TstImm32(remaining, uint32(p.storeN-1))
			guard(condNE)
		}
	} else {
		limit := p.nodes[p.limit]
		if limit.Op == 0x41 {
			f.a.MovImm64(remaining, limit.Bits)
		} else {
			read(limit.Left, remaining)
		}
		f.cmpRR(index, remaining, false)
		guard(condAE)
		f.a.Sub32(remaining, remaining, index)
		f.cmpImm(remaining, uint32(4+p.storeN), false)
		guard(condB)
		if p.storeN != 1 {
			f.a.TstImm32(remaining, uint32(p.storeN-1))
			guard(condNE)
		}
	}
	f.floatMapOffset(pointer, pointer, uint64(p.bias), false, X16)
	if shift > 0 {
		f.a.LslImm64(X16, remaining, shift)
		f.a.Add64(X16, pointer, X16)
	} else {
		f.a.Add64(X16, pointer, remaining)
	}
	if p.offset != 0 {
		f.floatMapOffset(X16, X16, p.offset, true, X17)
	}
	f.ld64(size, linMemReg, -int32(bdCurBytes))
	f.cmpRR(X16, size, true)
	guard(condA)
	f.a.MovImm64(X17, 1<<32)
	f.cmpRR(X16, X17, true)
	guard(condA)
	if p.offset != 0 {
		f.floatMapOffset(pointer, pointer, p.offset, true, X16)
	}
	f.a.Add64(pointer, pointer, linMemReg)
	var values [128]Reg
	var persistent [9]Reg
	np := 0
	alloc := func() Reg { r := f.allocFReg(0); f.fpinned = f.fpinned.add(r); return r }
	release := func(r Reg) { f.fpinned = f.fpinned.remove(r); f.releaseF(r) }
	for i, n := range p.nodes[:p.n] {
		if !p.used[i] || !p.invariantLeaf(i) {
			continue
		}
		r := alloc()
		values[i] = r
		persistent[np] = r
		np++
		if n.Op == 0x41 {
			f.a.MovImm64(X16, n.Bits)
		} else {
			read(n.Left, X16)
		}
		f.a.NeonDupGprS(r, X16)
	}
	lanes := alloc()
	persistent[np] = lanes
	np++
	for i := byte(0); i < 4; i++ {
		f.a.MovImm64(X16, uint64(i))
		f.a.NeonInsS(lanes, X16, i)
	}
	loop := f.a.Len()
	uses = p.uses
	for i, n := range p.nodes[:p.n] {
		if !p.used[i] || p.invariantLeaf(i) {
			continue
		}
		out := alloc()
		values[i] = out
		if n.Op == 0x20 {
			f.a.NeonDupGprS(out, index)
			f.a.NeonAddS(out, out, lanes)
			continue
		}
		if n.Op == 0x28 {
			f.a.LdrQ(out, pointer, 0)
			continue
		}
		a, b := values[n.Left], values[n.Right]
		switch n.Op {
		case 0x6a:
			f.a.NeonAddS(out, a, b)
		case 0x6b:
			f.a.NeonSubS(out, a, b)
		case 0x6c:
			f.a.NeonMulS(out, a, b)
		case 0x71:
			f.a.NeonAnd16b(out, a, b)
		case 0x72:
			f.a.NeonOrr16b(out, a, b)
		case 0x73:
			f.a.NeonEor16b(out, a, b)
		case 0x74, 0x75, 0x76:
			shift := uint8(p.nodes[n.Right].Bits & 31)
			if shift == 0 {
				f.a.NeonMov16b(out, a)
			} else if n.Op == 0x74 {
				f.a.NeonShlS(out, a, shift)
			} else if n.Op == 0x75 {
				f.a.NeonSshrS(out, a, shift)
			} else {
				f.a.NeonUshrS(out, a, shift)
			}
		}
		uses[n.Left]--
		if uses[n.Left] == 0 && !p.invariantLeaf(n.Left) {
			release(a)
		}
		if n.Op != 0x74 && n.Op != 0x75 && n.Op != 0x76 {
			uses[n.Right]--
			if uses[n.Right] == 0 && !p.invariantLeaf(n.Right) {
				release(b)
			}
		}
	}
	if p.conversion == 0 {
		switch p.storeOp {
		case 0x3a:
			out := alloc()
			f.a.NeonXtnHfromS(out, values[p.root])
			f.a.NeonXtnBfromH(out, out)
			f.a.StrS(pointer, 0, out)
			release(out)
		case 0x3b:
			out := alloc()
			f.a.NeonXtnHfromS(out, values[p.root])
			f.a.StrD(pointer, 0, out)
			release(out)
		default:
			f.a.StrQ(pointer, 0, values[p.root])
		}
	} else {
		out, input := alloc(), values[p.root]
		switch p.conversion {
		case 0xb2:
			f.a.NeonScvtfSfromS(out, input)
		case 0xb3:
			f.a.NeonUcvtfSfromS(out, input)
		case 0xb7:
			f.a.NeonSxtlDfromS(out, input)
			f.a.NeonScvtfDfromD(out, out)
		case 0xb8:
			f.a.NeonUxtlDfromS(out, input)
			f.a.NeonUcvtfDfromD(out, out)
		}
		f.a.StrQ(pointer, 0, out)
		if p.elementBytes() == 8 {
			if p.conversion == 0xb7 {
				f.a.NeonSxtl2DfromS(out, input)
				f.a.NeonScvtfDfromD(out, out)
			} else {
				f.a.NeonUxtl2DfromS(out, input)
				f.a.NeonUcvtfDfromD(out, out)
			}
			f.a.StrQ(pointer, 16, out)
		}
		release(out)
	}
	if !p.invariantLeaf(p.root) {
		release(values[p.root])
	}
	f.a.AddImm64(pointer, pointer, 4*p.elementBytes())
	f.a.AddImm32(index, index, 4)
	f.a.SubImm32(remaining, remaining, 4)
	f.cmpImm(remaining, uint32(4+p.storeN), false)
	f.patchBranch19(f.a.Bcond(condAE), loop)
	// Leave at least one original source iteration. It publishes every changed
	// temporary and index/pointer home without a function liveness analysis.
	publish := func(local int, value Reg) {
		if reg, _, pin := f.pinReg(local); pin {
			f.a.MovReg32(reg, value)
			f.markLocalDirty(local)
		} else {
			f.st64(SP, f.localOff(local), value)
			f.locals[local].state = lsMem
		}
	}
	publish(p.index, index)
	if p.pointer != p.index {
		f.a.Sub64(X16, pointer, linMemReg)
		f.a.MovImm64(X17, uint64(p.bias)+p.offset)
		f.a.Sub32(X16, X16, X17)
		publish(p.pointer, X16)
	}
	for i := 0; i < ng; i++ {
		f.patchBranch19(guards[i], f.a.Len())
	}
	for _, r := range persistent[:np] {
		release(r)
	}
	f.setFactsForLocal(p.index, 0)
	f.setFactsForLocal(p.pointer, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.stats.peep("integer-word-map-vector")
}
