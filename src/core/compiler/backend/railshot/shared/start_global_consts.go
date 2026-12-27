// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"encoding/binary"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// StartGlobalConst describes a non-exported mutable global whose sole write in
// the entire module is an unconditional top-level constant `global.set` inside
// the module's start function (`m.Start`).
type StartGlobalConst struct {
	Bits            uint64
	Valid           bool
	BeforeFirstCall bool
}

// ComputeStartGlobalConsts identifies mutable globals that are written exactly
// once in the entire module, unconditionally at depth 0 of the module's start
// function with a scalar constant, and never mutated thereafter.
//
// Because WebAssembly guarantees `m.Start` runs to completion before any export
// can be invoked (and `globalInitOnlyWriter` guarantees `m.Start` is uncalled
// and not in any table), any function not reachable from `m.Start` (or any
// function != startLocal when BeforeFirstCall is true) is guaranteed to observe
// the constant value.
func ComputeStartGlobalConsts(m *wasm.Module, globalInitOnlyWriter []int32) ([]StartGlobalConst, []bool, int) {
	if m == nil {
		return nil, nil, -1
	}
	return ComputeStartGlobalConstsWithBodies(m, globalInitOnlyWriter, len(m.Code), func(i int) []byte {
		return m.Code[i].BodyBytes
	})
}

func ComputeStartGlobalConstsWithBodies(m *wasm.Module, globalInitOnlyWriter []int32, numFuncs int, bodyOf func(int) []byte) ([]StartGlobalConst, []bool, int) {
	if m == nil || m.Start == nil || len(globalInitOnlyWriter) == 0 || numFuncs <= 0 {
		return nil, nil, -1
	}
	impF := m.ImportedFuncCount()
	startLocal := int(*m.Start) - impF
	if startLocal < 0 || startLocal >= numFuncs {
		return nil, nil, -1
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternFunc && ex.Index.Index == uint32(*m.Start) {
			return nil, nil, -1
		}
	}
	hasCandidate := false
	for _, w := range globalInitOnlyWriter {
		if w == int32(startLocal) {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return nil, nil, -1
	}

	cl := wasm.NewModuleInstructionClassifier(m, true)
	consts := make([]StartGlobalConst, len(globalInitOnlyWriter))
	writeCount := make([]uint8, len(globalInitOnlyWriter))
	var startDirectCallees []int
	depth := 0
	aborted := false
	sawCall := false
	sawIndirect := false
	var prevOp byte
	var prevBits uint64

	r := wasm.NewReader(bodyOf(startLocal))
	for {
		op, err := r.Byte()
		if err != nil {
			break
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x06, 0x1f: // block, loop, if, try, try_table
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			depth++
			prevOp = 0
		case 0x05: // else
			prevOp = 0
		case 0x0b: // end
			if depth > 0 {
				depth--
			}
			prevOp = 0
		case 0x0c, 0x0d, 0x0e, 0x0f, 0x08, 0x09, 0x0a, 0x12, 0x13, 0x14, 0x15:
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			if depth == 0 {
				aborted = true
			}
			if op == 0x12 || op == 0x13 || op == 0x14 || op == 0x15 {
				sawCall = true
				sawIndirect = true
			}
			prevOp = 0
		case 0x10: // call
			idx, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			sawCall = true
			if li := int(idx) - impF; li >= 0 && li < numFuncs {
				startDirectCallees = append(startDirectCallees, li)
			}
			prevOp = 0
		case 0x11: // call_indirect
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			sawCall = true
			sawIndirect = true
			prevOp = 0
		case 0x41: // i32.const
			v, err := r.I32()
			if err != nil {
				return nil, nil, -1
			}
			prevOp = 0x41
			prevBits = uint64(uint32(v))
		case 0x42: // i64.const
			v, err := r.I64()
			if err != nil {
				return nil, nil, -1
			}
			prevOp = 0x42
			prevBits = uint64(v)
		case 0x43: // f32.const
			bs, err := r.Bytes(4)
			if err != nil {
				return nil, nil, -1
			}
			prevOp = 0x43
			prevBits = uint64(binary.LittleEndian.Uint32(bs))
		case 0x44: // f64.const
			bs, err := r.Bytes(8)
			if err != nil {
				return nil, nil, -1
			}
			prevOp = 0x44
			prevBits = binary.LittleEndian.Uint64(bs)
		case 0x24: // global.set
			g, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			if int(g) < len(globalInitOnlyWriter) {
				if writeCount[g] < 2 {
					writeCount[g]++
				}
				if !aborted && depth == 0 && writeCount[g] == 1 &&
					globalInitOnlyWriter[g] == int32(startLocal) &&
					(prevOp == 0x41 || prevOp == 0x42 || prevOp == 0x43 || prevOp == 0x44) {
					consts[g] = StartGlobalConst{
						Bits:            prevBits,
						Valid:           true,
						BeforeFirstCall: !sawCall,
					}
				} else if writeCount[g] > 1 {
					consts[g].Valid = false
				}
			}
			prevOp = 0
		default:
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			prevOp = 0
		}
	}

	anyValid := false
	anyAfterCall := false
	for i := range consts {
		if consts[i].Valid {
			anyValid = true
			if !consts[i].BeforeFirstCall {
				anyAfterCall = true
			}
		}
	}
	if !anyValid {
		return nil, nil, -1
	}

	var startReachable []bool
	if anyAfterCall {
		nF := numFuncs
		startReachable = make([]bool, nF)
		startReachable[startLocal] = true
		queue := make([]int, 0, len(startDirectCallees)+8)
		enqueue := func(li int) {
			if li >= 0 && li < nF && !startReachable[li] {
				startReachable[li] = true
				queue = append(queue, li)
			}
		}
		for _, li := range startDirectCallees {
			enqueue(li)
		}
		tableEnqueued := false
		enqueueTableFuncs := func() {
			if tableEnqueued {
				return
			}
			tableEnqueued = true
			for _, e := range m.Elements {
				for _, fidx := range e.Kind.Funcs {
					enqueue(int(fidx) - impF)
				}
			}
		}
		if sawIndirect {
			enqueueTableFuncs()
		}
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			rr := wasm.NewReader(bodyOf(u))
			for {
				op, err := rr.Byte()
				if err != nil {
					break
				}
				switch op {
				case 0x10, 0x12: // call, return_call
					idx, err := rr.U32()
					if err != nil {
						return nil, nil, -1
					}
					enqueue(int(idx) - impF)
				case 0x11, 0x13, 0x14, 0x15: // call_indirect, return_call_indirect, call_ref, return_call_ref
					if err := cl.SkipImmediate(rr, op); err != nil {
						return nil, nil, -1
					}
					enqueueTableFuncs()
				default:
					if err := cl.SkipImmediate(rr, op); err != nil {
						return nil, nil, -1
					}
				}
			}
		}
	}

	return consts, startReachable, startLocal
}
