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

func (f *fn) inspectFloatMapLoop(source *wasm.Reader, p *floatMapPlan, integer bool) bool {
	*p = floatMapPlan{}
	p.integer = integer
	p.normalizedInduction = p.integer
	p.spanScale = 1
	p.counterScale = 1
	p.scatterBudget = floatMapScatterWorkLimit - int(f.floatMapScatterWork)
	p.limitLocal = -1
	p.workLimit = integerLoadMapWorkLimit - int(f.integerLoadMapWork)
	scan := *source
	start := scan.Offset()
	var stack [24]int
	var initialRead [32]bool
	var loadStage [128]uint8
	var stores [8]shared.LoopStore[int]
	depth, ns, n := 0, 0, 0
	push := func(x int) bool {
		if depth == len(stack) || x < 0 {
			return false
		}
		stack[depth] = x
		depth++
		return true
	}
	node := func(op byte, a, b int, bits uint64) int {
		if n == len(p.nodes) {
			return -1
		}
		p.nodes[n] = floatMapNode{bits: bits, a: int16(a), b: int16(b), op: op}
		n++
		return n - 1
	}
	local := func(index uint32) int {
		if slot := shared.FindLoopLocal(p.locals[:p.localN], index); slot >= 0 {
			return slot
		}
		if p.localN == len(p.locals) {
			return -1
		}
		id := node(0x20, int(index), 0, 0)
		if id < 0 {
			return -1
		}
		slot := p.localN
		p.locals[slot] = shared.LoopLocal[machineType, int]{Index: index, Type: f.localType[index], Initial: id, Value: id}
		p.localN++
		return slot
	}
	for scan.Offset()-start < 512 {
		if !p.spend() {
			return false
		}
		pos := scan.Offset()
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			x, e := scan.U32()
			if e != nil || x >= uint32(f.nLocals) {
				return false
			}
			slot := local(x)
			if slot < 0 {
				return false
			}
			cell := &p.locals[slot]
			if op == 0x20 {
				if cell.Value == cell.Initial {
					initialRead[slot] = true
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
		case 0x41, 0x43, 0x44:
			var bits uint64
			if op == 0x41 {
				v, e := scan.I32()
				err = e
				bits = uint64(uint32(v))
			} else if op == 0x43 {
				v, e := scan.LEU32()
				err = e
				bits = uint64(v)
			} else {
				bits, err = scan.LEU64()
			}
			if err != nil || !push(node(op, 0, 0, bits)) {
				return false
			}
		case 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x47, 0x92, 0x93, 0x94, 0x95, 0xa0, 0xa1, 0xa2, 0xa3:
			if depth < 2 {
				return false
			}
			depth -= 2
			if !push(node(op, stack[depth], stack[depth+1], 0)) {
				return false
			}
		case 0x28, 0x2a, 0x2b:
			mem, off, e := f.readMemArg(&scan)
			if e != nil || mem != 0 || (off > 1<<20 || off != 0 && !floatMapOffsetsEnabled) || depth == 0 {
				return false
			}
			x := node(op, stack[depth-1], 0, off)
			if x < 0 {
				return false
			}
			loadStage[x] = uint8(ns)
			stack[depth-1] = x
		case 0x36, 0x38, 0x39:
			mem, off, e := f.readMemArg(&scan)
			if e != nil || mem != 0 || (off > 1<<20 || off != 0 && !floatMapOffsetsEnabled) || depth < 2 || (ns == len(stores) || ns == 2 && !floatMapPacketsEnabled) {
				return false
			}
			depth -= 2
			stores[ns] = shared.LoopStore[int]{Address: stack[depth], Value: stack[depth+1], Offset: off, PC: uint32(pos)}
			ns++
			if p.integer != (op == 0x36) {
				return false
			}
			if ns == 1 {
				p.wide = op == 0x39
			} else if p.wide != (op == 0x39) {
				return false
			}
		case 0x0d:
			label, e := scan.U32()
			if e != nil || label != 0 || depth != 1 || ns == 0 {
				return false
			}
			end, e := scan.Byte()
			if e != nil || end != 0x0b {
				return false
			}
			if p.integer {
				if !p.finishIntegerInduction(stack[0], ns, initialRead[:]) {
					return false
				}
			} else if !p.finishFloatInduction(stack[0], ns, initialRead[:]) {
				if !floatMapInductionEnabled {
					return false
				}
				p.normalizedInduction = true
				if !p.finishIntegerInduction(stack[0], ns, initialRead[:]) {
					return false
				}
			}
			size := uint32(4)
			if p.wide {
				size = 8
			}
			p.count, p.dest, p.result = n, stores[0].Address, stores[0].Value
			p.destOffset = stores[0].Offset
			if !p.proveAddresses(f.localType) || p.addresses[p.dest].stride > 1 && p.counterScale <= 1 {
				return false
			}
			for i := 1; i < ns; i++ {
				visits := 0
				a, valid := p.affine(stores[i].Address, f.localType, &visits)
				if !valid {
					return false
				}
				a.offset = stores[i].Offset
				p.addresses[stores[i].Address] = a
			}
			if p.normalizedInduction && !p.integer {
				strided := false
				for i := 0; i < n; i++ {
					strided = strided || p.load(p.nodes[i].op) && p.addresses[i].stride > 1
				}
				if !strided {
					return false
				}
			}
			var used [128]uint8
			var storeMask uint8
			var mark func(int)
			mark = func(x int) {
				if !p.spend() {
					return
				}
				if used[x]&storeMask != 0 {
					return
				}
				used[x] |= storeMask
				v := p.nodes[x]
				if p.binary(v.op) {
					mark(v.left())
					mark(v.right())
				}
			}
			for i := 0; i < ns; i++ {
				storeMask = 1 << uint(i)
				mark(stores[i].Value)
			}
			for i := 0; i < n; i++ {
				if (p.nodes[i].op == 0x28 || p.nodes[i].op == 0x2a || p.nodes[i].op == 0x2b) && used[i] == 0 {
					return false
				}
			}
			for i := 1; i < ns; i++ {
				distance := uint32(i) * size
				if !p.sameMap(stores[0].Value, stores[i].Value, distance, 0) || !p.nextAddress(stores[0].Address, stores[i].Address, distance) {
					return false
				}
			}
			if !p.validExpression(p.result, 0) {
				return false
			}
			if floatMapInvariantsEnabled {
				p.labelInvariants()
			}
			// A non-invariant load may belong only to the store whose source
			// stage created it. Earlier captured values retain whole-range
			// disambiguation; invariant loads already have separate guards.
			p.orderedStoreLoads = true
			for i := 0; i < n; i++ {
				if p.load(p.nodes[i].op) && !p.invariant[i] && used[i] != uint8(1<<loadStage[i]) {
					p.orderedStoreLoads = false
				}
			}
			return true
		default:
			return false
		}
	}
	return false
}

func (f *fn) emitFloatMapLoop(source *wasm.Reader) {
	if !f.opt(optDotLoopVector) || f.loopInterruptible() || f.moduleEH || f.localBase != 0 || len(f.customInstructions) != 0 || len(f.intervalLast) != 0 || f.memoryAddr64(0) || f.threadedMemory0 {
		return
	}
	if !f.hasFloatMapPrefix(source, false) {
		return
	}
	f.emitFloatMapBody(source, false)
}

// Maps need a typed producer and a matching output store. Screen that prefix
// and unsupported carried locals before reserving the symbolic candidate frame.
func (f *fn) hasFloatMapPrefix(source *wasm.Reader, integer bool) bool {
	scan := *source
	start := scan.Offset()
	floating := false
	// These masks only reject; high local indices retain the full planner path.
	var initialReads, written uint64
	for scan.Offset()-start < 512 {
		op, e := scan.Byte()
		if e != nil {
			return false
		}
		switch op {
		case 0x20, 0x21, 0x22:
			local, e := scan.U32()
			if e != nil || local >= uint32(f.nLocals) {
				return false
			}
			typ := f.localType[local]
			if op == 0x20 {
				floating = floating || typ.isFloat()
				if local < 64 && typ != mtI32 && written&(uint64(1)<<local) == 0 {
					initialReads |= uint64(1) << local
				}
			} else if local < 64 && typ != mtI32 {
				if initialReads&(uint64(1)<<local) != 0 {
					return false
				}
				written |= uint64(1) << local
			}
		case 0x41:
			if _, e := scan.I32(); e != nil {
				return false
			}
		case 0x43, 0x44:
			width := 4
			if op == 0x44 {
				width = 8
			}
			if _, e := scan.Bytes(width); e != nil {
				return false
			}
			floating = true
		case 0x2a, 0x2b:
			floating = true
			if e := f.classifier.SkipScalarMemoryImmediate(&scan); e != nil {
				return false
			}
		case 0x28:
			if !floating {
				return false
			}
			if e := f.classifier.SkipScalarMemoryImmediate(&scan); e != nil {
				return false
			}
		case 0x36, 0x38, 0x39:
			return floating && integer == (op == 0x36)
		case 0x6a, 0x47:
			// These are also valid before the first floating producer.
		case 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x92, 0x93, 0x94, 0x95, 0xa0, 0xa1, 0xa2, 0xa3:
			if !floating {
				return false
			}
		default:
			return false
		}
	}
	return false
}

func (f *fn) emitFloatMapBody(source *wasm.Reader, integer bool) {
	var p *floatMapPlan
	if sc := f.sc; sc != nil {
		// A plan is complete before the next candidate begins. Allocate its
		// fixed-size workspace on demand and keep it for this worker.
		if sc.floatMapScratch == nil {
			sc.floatMapScratch = new(floatMapPlan)
		}
		p = sc.floatMapScratch
	} else {
		p = new(floatMapPlan)
	}
	if f.inspectFloatMapLoop(source, p, integer) && (p.counterScale <= 1 || f.a.Len() <= 64<<10) {
		f.emitFloatMapPlan(p)
	}
	if p.scatterCandidate {
		f.floatMapScatterWork = uint16(min(floatMapScatterWorkLimit, int(f.floatMapScatterWork)+p.work))
	}
	if p.integer {
		f.integerLoadMapWork = uint16(min(integerLoadMapWorkLimit, int(f.integerLoadMapWork)+p.work))
	}
}
