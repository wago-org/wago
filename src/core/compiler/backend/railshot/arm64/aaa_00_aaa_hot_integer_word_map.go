// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Ordinary loops avoid the large candidate frame. All failed probes, including
// the screen, are charged to one finite per-function work counter.
func (f *fn) hasIntegerWordMapPrefix(source *wasm.Reader) bool {
	r := *source
	for i := 0; i < 24 && f.integerWordMapWork < integerWordMapWorkLimit; i++ {
		f.integerWordMapWork++
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			return true
		case 0x20, 0x21, 0x22:
			if _, err := r.U32(); err != nil {
				return false
			}
		case 0x41:
			if _, err := r.I32(); err != nil {
				return false
			}
		case 0x28:
			if i < 2 || f.classifier.SkipScalarMemoryImmediate(&r) != nil {
				return false
			}
		case 0x6a, 0x6b:
			// Fixed-width arithmetic has no immediate.
		default:
			return false
		}
	}
	return false
}

func (f *fn) inspectIntegerWordMap(source *wasm.Reader, p *integerWordMapPlan) bool {
	*p = integerWordMapPlan{}
	ok := f.scanIntegerWordMap(source, p)
	f.integerWordMapWork = uint16(min(integerWordMapWorkLimit, int(f.integerWordMapWork)+p.proofWork))
	return ok
}

func (f *fn) scanIntegerWordMap(source *wasm.Reader, p *integerWordMapPlan) bool {
	r := *source
	start := r.Offset()
	var stack [24]int
	var entryRead [32]bool
	depth := 0
	add := func(op byte, a, b int, bits uint64, pc int) int {
		if p.n == len(p.nodes) {
			return -1
		}
		x := p.n
		p.n++
		p.nodes[x] = shared.LoopExpression{Op: op, Type: wasm.I32, Left: a, Right: b, Bits: bits, PC: uint32(pc)}
		switch op {
		case 0xb2, 0xb3:
			p.nodes[x].Type = wasm.F32
		case 0xb7, 0xb8:
			p.nodes[x].Type = wasm.F64
		}
		return x
	}
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	for ops := 0; ops < 128 && r.Offset()-start < 512 && f.integerWordMapWork < integerWordMapWorkLimit; ops++ {
		f.integerWordMapWork++
		pc := r.Offset()
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, err := r.U32()
			if err != nil || x >= uint32(f.nLocals) || (f.localType[x] != mtI32 && f.localType[x] != mtF32 && f.localType[x] != mtF64) {
				return false
			}
			slot := shared.FindLoopLocal(p.locals[:p.localN], x)
			if slot < 0 {
				if p.localN == len(p.locals) {
					return false
				}
				id := add(0x20, int(x), 0, 0, pc)
				if id < 0 {
					return false
				}
				if f.localType[x] == mtF32 {
					p.nodes[id].Type = wasm.F32
				} else if f.localType[x] == mtF64 {
					p.nodes[id].Type = wasm.F64
				}
				slot = p.localN
				p.localN++
				p.locals[slot] = shared.LoopLocal[machineType, int]{Index: x, Type: f.localType[x], Initial: id, Value: id}
			}
			cell := &p.locals[slot]
			if op == 0x20 {
				if cell.Value == cell.Initial {
					entryRead[slot] = true
				}
				if !push(cell.Value) {
					return false
				}
			} else {
				if depth == 0 {
					return false
				}
				cell.Assign(stack[depth-1], 0)
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			x, err := r.I32()
			if err != nil || !push(add(op, 0, 0, uint64(uint32(x)), pc)) {
				return false
			}
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x47, 0x49:
			if depth < 2 {
				return false
			}
			depth -= 2
			if !push(add(op, stack[depth], stack[depth+1], 0, pc)) {
				return false
			}
		case 0xb2, 0xb3, 0xb7, 0xb8:
			if !integerFloatMapEnabled || depth == 0 || p.nodes[stack[depth-1]].Type != wasm.I32 {
				return false
			}
			x := add(op, stack[depth-1], 0, 0, pc)
			if x < 0 {
				return false
			}
			stack[depth-1] = x
		case 0x28:
			mem, offset, err := f.readMemArg(&r)
			if err != nil || mem != 0 || offset > 1<<20 || depth == 0 {
				return false
			}
			x := add(op, stack[depth-1], 0, offset, pc)
			if x < 0 {
				return false
			}
			stack[depth-1] = x
		case 0x36, 0x38, 0x39, 0x3a, 0x3b:
			if (op == 0x38 || op == 0x39) && !integerFloatMapEnabled {
				return false
			}
			mem, offset, err := f.readMemArg(&r)
			if err != nil || mem != 0 || offset > 1<<20 || depth < 2 || p.storeN == len(p.stores) {
				return false
			}
			depth -= 2
			if p.storeN == 0 {
				p.storeOp = op
			} else if p.storeOp != op {
				return false
			}
			p.stores[p.storeN] = shared.LoopStore[int]{Address: stack[depth], Value: stack[depth+1], Offset: offset, PC: uint32(pc)}
			p.storeN++
		case 0x0d:
			label, err := r.U32()
			if err != nil || label != 0 || depth != 1 || p.storeN == 0 || p.storeN == 3 {
				return false
			}
			end, err := r.Byte()
			if err != nil {
				return false
			}
			if end == 0x0c {
				// Trailing exit branch after br_if(0) is safe because the vector
				// prefix always leaves >= 1 iteration for the original scalar loop.
				if _, err := r.U32(); err != nil {
					return false
				}
				end, err = r.Byte()
				if err != nil {
					return false
				}
			}
			if end != 0x0b || r.Offset()-start > 512 {
				return false
			}
			condition := p.nodes[stack[0]]
			p.proofLimit = integerWordMapWorkLimit - int(f.integerWordMapWork)
			if condition.Op == 0x47 || condition.Op == 0x49 {
				// Match the positive index update on either side of !=, but only
				// on the left of the unsigned ordered comparison.
				for _, cell := range p.locals[:p.localN] {
					if !cell.Written {
						continue
					}
					step, valid := p.increment(cell.Value, cell.Initial)
					if !valid || step != uint32(p.storeN) {
						continue
					}
					limit := condition.Right
					if condition.Left != cell.Value {
						if condition.Op != 0x47 || condition.Right != cell.Value {
							continue
						}
						limit = condition.Left
					}
					p.index, p.limit = int(cell.Index), limit
					if !p.invariantLeaf(limit) {
						continue
					}
					if p.finish(entryRead) {
						return true
					}
				}
				return false
			}
			// Negative pointer count-up-to-zero latch: ptr += elemBytes*storeN; br_if(ptr).
			for _, ptrCell := range p.locals[:p.localN] {
				if !ptrCell.Written || ptrCell.Value != stack[0] {
					continue
				}
				ptrStep, valid := p.increment(ptrCell.Value, ptrCell.Initial)
				if !valid || ptrStep != p.elementBytes()*uint32(p.storeN) {
					continue
				}
				p.negZeroLatch = true
				for _, idxCell := range p.locals[:p.localN] {
					if !idxCell.Written {
						continue
					}
					idxStep, ok := p.increment(idxCell.Value, idxCell.Initial)
					if !ok || idxStep != uint32(p.storeN) {
						continue
					}
					p.index = int(idxCell.Index)
					if p.finishWithPointer(entryRead, int(ptrCell.Index)) {
						return true
					}
				}
				p.negZeroLatch = false
			}
			return false
		default:
			return false
		}
	}
	return false
}

func (f *fn) emitIntegerWordMap(source *wasm.Reader) {
	if !integerWordMapEnabled {
		return
	}
	// The driver canonicalizes interval residents at the source loop boundary.
	// This prefix reads and publishes ordinary homes with isolated scratch; it
	// never consumes source-offset last-use hints or advances their cursors.
	// The unchanged scalar body alone resumes source residency and ownership.
	if len(f.intervalLast) != 0 && (!integerMapIntervalsEnabled || !f.intervalControl || f.intervalActive != 0) {
		return
	}
	if !f.hasIntegerWordMapPrefix(source) {
		return
	}
	f.emitIntegerWordMapBody(source)
}

func (f *fn) emitIntegerWordMapBody(source *wasm.Reader) {
	var p *integerWordMapPlan
	if sc := f.sc; sc != nil {
		if sc.wordMapScratch == nil {
			sc.wordMapScratch = new(integerWordMapPlan)
		}
		p = sc.wordMapScratch
	} else {
		p = new(integerWordMapPlan)
	}
	if !f.inspectIntegerWordMap(source, p) {
		return
	}
	f.stats.peep("integer-word-map-recognized")
	f.emitIntegerWordMapPlan(p)
}
