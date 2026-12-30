// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"bytes"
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
	var startRefFuncs []int
	depth := 0
	aborted := false
	sawCall := false
	sawIndirect := false
	sawHostCall := false
	var prevOp byte
	var prevBits uint64

	r := wasm.NewReader(bodyOf(startLocal))
	for {
		op, err := r.Byte()
		if err != nil {
			break
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x06: // block, loop, if, try
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			depth++
			prevOp = 0
		case 0x1f: // try_table: catch clauses can exit start early
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			depth++
			aborted = true
			prevOp = 0
		case 0x05: // else
			prevOp = 0
		case 0x0b: // end
			if depth > 0 {
				depth--
			}
			prevOp = 0
		case 0x0c, 0x0d, 0xd5, 0xd6: // br, br_if, br_on_null, br_on_non_null
			lbl, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			if lbl >= uint32(depth) {
				aborted = true
			}
			prevOp = 0
		case 0x0e: // br_table
			cnt, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			for i := uint64(0); i <= uint64(cnt); i++ {
				lbl, err := r.U32()
				if err != nil {
					return nil, nil, -1
				}
				if lbl >= uint32(depth) {
					aborted = true
				}
			}
			prevOp = 0
		case 0x0f: // return (exits start regardless of block depth)
			aborted = true
			prevOp = 0
		case 0x12: // return_call
			idx, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			aborted = true
			sawCall = true
			if li := int(idx) - impF; li >= 0 && li < numFuncs {
				startDirectCallees = append(startDirectCallees, li)
			} else {
				sawHostCall = true
			}
			prevOp = 0
		case 0x13, 0x15: // return_call_indirect, return_call_ref
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			aborted = true
			sawCall = true
			sawIndirect = true
			prevOp = 0
		case 0x14: // call_ref
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			sawCall = true
			sawIndirect = true
			prevOp = 0
		case 0x00, 0x08, 0x09, 0x0a: // unreachable, throw, rethrow, throw_ref
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			if depth == 0 {
				aborted = true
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
			} else {
				sawHostCall = true
			}
			prevOp = 0
		case 0x11: // call_indirect
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
			sawCall = true
			sawIndirect = true
			prevOp = 0
		case 0xd2: // ref.func
			idx, err := r.U32()
			if err != nil {
				return nil, nil, -1
			}
			if li := int(idx) - impF; li >= 0 && li < numFuncs {
				startRefFuncs = append(startRefFuncs, li)
			} else {
				sawHostCall = true
			}
			prevOp = 0
		case 0xfb: // GC prefix (check br_on_cast / br_on_cast_fail)
			peek := *r
			sub, err := peek.U32()
			if err != nil {
				return nil, nil, -1
			}
			if sub == 24 || sub == 25 {
				if _, err := peek.Byte(); err != nil {
					return nil, nil, -1
				}
				lbl, err := peek.U32()
				if err != nil {
					return nil, nil, -1
				}
				if lbl >= uint32(depth) {
					aborted = true
				}
			}
			if err := cl.SkipImmediate(r, op); err != nil {
				return nil, nil, -1
			}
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

	invalidateAfterCall := func() ([]StartGlobalConst, []bool, int) {
		kept := false
		for i := range consts {
			if consts[i].Valid && !consts[i].BeforeFirstCall {
				consts[i].Valid = false
			}
			if consts[i].Valid {
				kept = true
			}
		}
		if !kept {
			return nil, nil, -1
		}
		return consts, nil, startLocal
	}

	var startReachable []bool
	if anyAfterCall {
		if sawHostCall {
			return invalidateAfterCall()
		}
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
		refFuncs := startRefFuncs
		tableEnqueued := false
		enqueueTableFuncs := func() bool {
			if tableEnqueued {
				return true
			}
			tableEnqueued = true
			// Imported tables/globals or ref-typed globals can supply arbitrary
			// funcrefs or host callbacks, and expression-based element segments
			// may embed ref.func inside constant expressions; bail out on
			// post-call constants rather than mis-propagating stale globals.
			if m.ImportedTableCount() > 0 || m.ImportedGlobalCount() > 0 {
				return false
			}
			for _, g := range m.Globals {
				if g.Type.Type.Kind() == wasm.ValRef {
					return false
				}
			}
			for _, e := range m.Elements {
				if len(e.Kind.Exprs) > 0 {
					return false
				}
				for _, fidx := range e.Kind.Funcs {
					if int(fidx) < impF {
						return false
					}
					enqueue(int(fidx) - impF)
				}
			}
			for _, li := range refFuncs {
				enqueue(li)
			}
			refFuncs = nil
			return true
		}
		if sawIndirect && !enqueueTableFuncs() {
			return invalidateAfterCall()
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
					if int(idx) < impF {
						return invalidateAfterCall()
					}
					enqueue(int(idx) - impF)
				case 0x11, 0x13, 0x14, 0x15: // call_indirect, return_call_indirect, call_ref, return_call_ref
					if err := cl.SkipImmediate(rr, op); err != nil {
						return nil, nil, -1
					}
					if !enqueueTableFuncs() {
						return invalidateAfterCall()
					}
				case 0xd2: // ref.func
					idx, err := rr.U32()
					if err != nil {
						return nil, nil, -1
					}
					if int(idx) < impF {
						return invalidateAfterCall()
					}
					li := int(idx) - impF
					if tableEnqueued {
						enqueue(li)
					} else {
						refFuncs = append(refFuncs, li)
					}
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

// BodyHasRefFunc reports whether a raw Wasm bytecode slice contains an actual
// `ref.func` (0xd2) opcode. It fast-paths on bytes.IndexByte(body, 0xd2) < 0
// and decodes instructions only when the byte 0xd2 appears, avoiding false
// positives on LEB128/float immediates that happen to contain 0xd2.
func BodyHasRefFunc(body []byte, cl *wasm.ModuleInstructionClassifier) bool {
	if bytes.IndexByte(body, 0xd2) < 0 {
		return false
	}
	r := wasm.NewReader(body)
	for {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0xd2 {
			return true
		}
		if err := cl.SkipImmediate(r, op); err != nil {
			return true // fail closed on decode error
		}
	}
}
