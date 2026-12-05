// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"bytes"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Integer addition is associative modulo 2^32. A bounded proof recognizes
// contiguous signed-absolute-difference reductions without reordering effects.
type AbsReducePlan struct {
	Counter, Index, Acc, BaseA, BaseB int
	BiasA, BiasB                      uint32
	StrideLocal                       int
	StrideValue                       uint32
	StrideIsLocal                     bool
	Lanes                             int
}

// Decode a small prefix before reserving symbolic scratch. Unsupported effects
// and prefixes without a signed shift retain ordinary scalar lowering.
func hasAbsReducePrefix(source *wasm.Reader, classifier wasm.ModuleInstructionClassifier) bool {
	scan := *source
	window := scan.BytesLeft()
	if window > 128 {
		window = 128
	}
	data, err := scan.Bytes(window)
	if err != nil || bytes.IndexByte(data, 0x75) < 0 {
		return false
	}
	scan = *source
	start := scan.Offset()
	last31 := false
	var imm wasm.InstructionImmediate
	for scan.Offset()-start < 128 {
		op, e := scan.Byte()
		if e != nil {
			return false
		}
		if op == 0x41 {
			v, e := scan.I32()
			if e != nil {
				return false
			}
			last31 = v == 31
			continue
		}
		if op == 0x75 && last31 {
			return true
		}
		last31 = false
		switch op {
		case 0x20, 0x21, 0x22, 0x28, 0x6a, 0x6b, 0x73, 0x75:
		default:
			return false
		}
		if classifier.ClassifyInto(&scan, op, &imm) != nil {
			return false
		}
	}
	return false
}

// InspectAbsReduceLoop proves the complete source body before allowing a vector prefix.
// The caller supplies the already-validated count of i32 locals.
func InspectAbsReduceLoop(source *wasm.Reader, nLocals int, classifier wasm.ModuleInstructionClassifier) (AbsReducePlan, bool) {
	if nLocals > 32 || !hasAbsReducePrefix(source, classifier) {
		return AbsReducePlan{}, false
	}
	return inspectAbsReduceBody(source, nLocals, classifier)
}

func inspectAbsReduceBody(source *wasm.Reader, nLocals int, classifier wasm.ModuleInstructionClassifier) (p AbsReducePlan, ok bool) {
	var nodes [256]absReduceNode
	var values [32]int
	var written, initialRead [32]bool
	var stack [24]int
	n, depth := nLocals, 0
	for i := 0; i < n; i++ {
		nodes[i] = absReduceNode{op: 0x20, a: i}
		values[i] = i
	}
	makeNode := func(v absReduceNode) int {
		if n == len(nodes) {
			return -1
		}
		nodes[n] = v
		n++
		return n - 1
	}
	push := func(x int) bool {
		if x < 0 || depth == len(stack) {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	scan := *source
	start := scan.Offset()
	for scan.Offset()-start < 1024 {
		op, e := scan.Byte()
		if e != nil {
			return p, false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, e := scan.U32()
			if e != nil || x >= uint32(nLocals) {
				return p, false
			}
			if op == 0x20 {
				if values[x] == int(x) {
					initialRead[x] = true
				}
				if !push(values[x]) {
					return p, false
				}
			} else {
				if depth == 0 {
					return p, false
				}
				values[x] = stack[depth-1]
				written[x] = true
				if op == 0x21 {
					depth--
				}
			}
		case 0x41:
			v, e := scan.I32()
			if e != nil || !push(makeNode(absReduceNode{op: op, v: uint32(v)})) {
				return p, false
			}
		case 0x6a, 0x6b, 0x73, 0x75:
			if depth < 2 {
				return p, false
			}
			depth -= 2
			if !push(makeNode(absReduceNode{op: op, a: stack[depth], b: stack[depth+1]})) {
				return p, false
			}
		case 0x28:
			var immediate wasm.InstructionImmediate
			e := classifier.ClassifyInto(&scan, op, &immediate)
			if e != nil || immediate.MemIndex != 0 || immediate.MemOffset != 0 || depth == 0 {
				return p, false
			}
			x := makeNode(absReduceNode{op: op, a: stack[depth-1]})
			if x < 0 {
				return p, false
			}
			stack[depth-1] = x
		case 0x0d:
			label, e := scan.U32()
			if e != nil || label != 0 || depth != 1 {
				return p, false
			}
			end, e := scan.Byte()
			if e != nil || end != 0x0b {
				return p, false
			}
			inc := nodes[stack[0]]
			if inc.op != 0x6a {
				return p, false
			}
			local, step := nodes[inc.a], nodes[inc.b]
			if local.op != 0x20 {
				local, step = step, local
			}
			if local.op != 0x20 || step.op != 0x41 || step.v != 0xffffffff || values[local.a] != stack[0] {
				return p, false
			}
			p.Counter = local.a
			return proveAbsReduce(nodes[:n], values[:nLocals], written[:nLocals], initialRead[:nLocals], p)
		default:
			return p, false
		}
	}
	return p, false
}

func proveAbsReduce(nodes []absReduceNode, values []int, written, initialRead []bool, p AbsReducePlan) (AbsReducePlan, bool) {
	var pairs [8][2]int
	for acc := range values {
		if !written[acc] || !initialRead[acc] || acc == p.Counter {
			continue
		}
		count, accReads, visits := 0, 0, 0
		var sum func(int) bool
		sum = func(x int) bool {
			visits++
			if visits > 256 {
				return false
			}
			v := nodes[x]
			if v.op == 0x20 && v.a == acc {
				accReads++
				return true
			}
			if v.op == 0x6a {
				return sum(v.a) && sum(v.b)
			}
			if v.op != 0x6b || count == len(pairs) {
				return false
			}
			xor, sign := nodes[v.a], nodes[v.b]
			if xor.op != 0x73 || sign.op != 0x75 || nodes[sign.b].op != 0x41 || nodes[sign.b].v != 31 {
				return false
			}
			diff, signRef := xor.a, xor.b
			if signRef != v.b {
				diff, signRef = signRef, diff
			}
			if signRef != v.b || diff != sign.a || nodes[diff].op != 0x6b {
				return false
			}
			a, b := nodes[diff].a, nodes[diff].b
			if nodes[a].op != 0x28 || nodes[b].op != 0x28 {
				return false
			}
			pairs[count] = [2]int{a, b}
			count++
			return true
		}
		if !sum(values[acc]) || accReads != 1 || count != 4 && count != 8 {
			continue
		}
		for index := range values {
			if !written[index] || !initialRead[index] || index == acc || index == p.Counter {
				continue
			}
			advance := nodes[values[index]]
			if advance.op != 0x6a {
				continue
			}
			idx, stride := nodes[advance.a], nodes[advance.b]
			if idx.op != 0x20 || idx.a != index {
				idx, stride = stride, idx
			}
			if idx.op != 0x20 || idx.a != index || stride.op != 0x41 && (stride.op != 0x20 || written[stride.a]) {
				continue
			}
			valid := true
			for i := range values {
				if written[i] && initialRead[i] && i != acc && i != index && i != p.Counter {
					valid = false
				}
			}
			if !valid {
				continue
			}
			var offsets [8][2]uint32
			var bases [2]int
			for i := 0; i < count && valid; i++ {
				for j := 0; j < 2; j++ {
					base, off, ok := affineAbsReduceAddress(nodes, nodes[pairs[i][j]].a, index)
					if !ok || written[base] {
						valid = false
						break
					}
					if i == 0 {
						bases[j] = base
					} else if bases[j] != base {
						valid = false
						break
					}
					offsets[i][j] = off
				}
			}
			if !valid {
				continue
			}
			mins := offsets[0]
			for i := 1; i < count; i++ {
				for j := 0; j < 2; j++ {
					if offsets[i][j] < mins[j] {
						mins[j] = offsets[i][j]
					}
				}
			}
			var seen uint32
			for i := 0; i < count; i++ {
				a, b := offsets[i][0]-mins[0], offsets[i][1]-mins[1]
				if a != b || a%4 != 0 || a/4 >= uint32(count) || seen&(1<<(a/4)) != 0 {
					valid = false
					break
				}
				seen |= 1 << (a / 4)
			}
			// Every source memory effect must belong to the proven reduction.
			for x, v := range nodes {
				if v.op == 0x28 {
					used := false
					for i := 0; i < count; i++ {
						if pairs[i][0] == x || pairs[i][1] == x {
							used = true
						}
					}
					if !used {
						valid = false
					}
				}
			}
			if valid {
				p.Acc, p.Index, p.BaseA, p.BaseB, p.BiasA, p.BiasB, p.Lanes = acc, index, bases[0], bases[1], mins[0], mins[1], count
				p.StrideIsLocal = stride.op == 0x20
				p.StrideLocal, p.StrideValue = stride.a, stride.v
				return p, true
			}
		}
	}
	return p, false
}

type absReduceNode struct {
	op   byte
	a, b int
	v    uint32
}

func affineAbsReduceAddress(nodes []absReduceNode, x int, counter int) (base int, offset uint32, ok bool) {
	var locals [2]int
	n := 0
	visits := 0
	var visit func(int) bool
	visit = func(x int) bool {
		visits++
		if visits > 128 {
			return false
		}
		v := nodes[x]
		switch v.op {
		case 0x20:
			if n == 2 {
				return false
			}
			locals[n] = v.a
			n++
			return true
		case 0x41:
			if v.v > 1<<20 || uint64(offset)+uint64(v.v) > 1<<20 {
				return false
			}
			offset += v.v
			return true
		case 0x6a:
			return visit(v.a) && visit(v.b)
		}
		return false
	}
	if !visit(x) || n != 2 || locals[0] == locals[1] {
		return 0, 0, false
	}
	if locals[0] == counter {
		return locals[1], offset, true
	}
	if locals[1] == counter {
		return locals[0], offset, true
	}
	return 0, 0, false
}
