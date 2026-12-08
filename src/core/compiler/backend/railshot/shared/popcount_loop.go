// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "github.com/wago-org/wago/src/core/compiler/wasm"

const (
	PopcountLoopMaxCells = 8
	popcountLoopStack    = 16
)

type popcountValueKind uint8

const (
	popcountValueConst popcountValueKind = iota + 1
	popcountValueAffine
	popcountValueNext
)

type popcountLoopValue struct {
	kind popcountValueKind
	cell int
	bias uint32
}

// PopcountLoopCell describes one i32 local participating in a proved
// x' = x & (x - 1) recurrence.
type PopcountLoopCell struct {
	Index   uint32
	Delta   uint32
	Written bool
	Pop     bool
}

// PopcountLoopPlan is the architecture-independent summary of a closed i32
// post-test Kernighan popcount loop with arbitrary independent affine updates.
type PopcountLoopPlan struct {
	Cells [PopcountLoopMaxCells]PopcountLoopCell
	N     int
	Pop   int
	End   int
}

// InspectPopcountLoop recognizes the closed i32 recurrence x' = x & (x - 1)
// together with any independent affine updates a' = a + constant. Update order
// and commutative operand order are immaterial; unsupported effects or
// cross-local dependencies reject the candidate without mutating source.
func InspectPopcountLoop(source *wasm.Reader, isI32Local func(uint32) bool, p *PopcountLoopPlan) bool {
	r := *source
	start := r.Offset()
	*p = PopcountLoopPlan{Pop: -1}

	cellFor := func(index uint32) int {
		for i := 0; i < p.N; i++ {
			if p.Cells[i].Index == index {
				return i
			}
		}
		if p.N == len(p.Cells) || !isI32Local(index) {
			return -1
		}
		i := p.N
		p.N++
		p.Cells[i].Index = index
		return i
	}

	var stack [popcountLoopStack]popcountLoopValue
	depth := 0
	push := func(v popcountLoopValue) bool {
		if depth == len(stack) {
			return false
		}
		stack[depth] = v
		depth++
		return true
	}

	for ops := 0; ops < 64 && r.Offset()-start < 256; ops++ {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x01: // nop
		case 0x20: // local.get
			index, err := r.U32()
			if err != nil {
				return false
			}
			cell := cellFor(index)
			if cell < 0 {
				return false
			}
			c := p.Cells[cell]
			v := popcountLoopValue{kind: popcountValueAffine, cell: cell, bias: c.Delta}
			if c.Pop {
				v.kind = popcountValueNext
			}
			if !push(v) {
				return false
			}
		case 0x41: // i32.const
			value, err := r.I32()
			if err != nil || !push(popcountLoopValue{kind: popcountValueConst, cell: -1, bias: uint32(value)}) {
				return false
			}
		case 0x6a, 0x6b: // i32.add / i32.sub
			if depth < 2 {
				return false
			}
			a, b := stack[depth-2], stack[depth-1]
			var v popcountLoopValue
			switch {
			case a.kind == popcountValueConst && b.kind == popcountValueConst:
				v = a
				if op == 0x6a {
					v.bias += b.bias
				} else {
					v.bias -= b.bias
				}
			case a.kind == popcountValueAffine && b.kind == popcountValueConst:
				v = a
				if op == 0x6a {
					v.bias += b.bias
				} else {
					v.bias -= b.bias
				}
			case op == 0x6a && a.kind == popcountValueConst && b.kind == popcountValueAffine:
				v = b
				v.bias += a.bias
			default:
				return false
			}
			depth--
			stack[depth-1] = v
		case 0x71: // i32.and
			if depth < 2 {
				return false
			}
			a, b := stack[depth-2], stack[depth-1]
			if a.kind != popcountValueAffine || b.kind != popcountValueAffine || a.cell != b.cell || p.Cells[a.cell].Written ||
				!((a.bias == 0 && b.bias == ^uint32(0)) || (b.bias == 0 && a.bias == ^uint32(0))) {
				return false
			}
			depth--
			stack[depth-1] = popcountLoopValue{kind: popcountValueNext, cell: a.cell}
		case 0x21, 0x22: // local.set / local.tee
			index, err := r.U32()
			if err != nil || depth == 0 {
				return false
			}
			cell := cellFor(index)
			v := stack[depth-1]
			if cell < 0 || v.cell != cell {
				return false
			}
			switch v.kind {
			case popcountValueAffine:
				if p.Cells[cell].Pop {
					return false
				}
				p.Cells[cell].Delta = v.bias
				p.Cells[cell].Written = true
			case popcountValueNext:
				if p.Pop >= 0 && p.Pop != cell {
					return false
				}
				p.Cells[cell].Written = true
				p.Cells[cell].Pop = true
				p.Pop = cell
			default:
				return false
			}
			if op == 0x21 {
				depth--
			}
		case 0x1a: // drop
			if depth == 0 {
				return false
			}
			depth--
		case 0x0d: // br_if 0; end
			label, err := r.U32()
			if err != nil || label != 0 || depth != 1 || p.Pop < 0 || stack[0].kind != popcountValueNext || stack[0].cell != p.Pop {
				return false
			}
			end, yes := r.Peek()
			if !yes || end != 0x0b || r.Offset()-start > 256 {
				return false
			}
			p.End = r.Offset()
			return true
		default:
			return false
		}
	}
	return false
}
