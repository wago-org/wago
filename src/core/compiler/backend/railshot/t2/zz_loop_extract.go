// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// ExtractedLoop describes a compact, self-contained inner Wasm `loop ... end`
// region inside a large T1 function that can be synthesized into a standalone
// T3 micro-kernel without paying T3 compile time on the enclosing function.
type ExtractedLoop struct {
	StartOff      int      // byte offset of the `0x03` (loop) opcode in the enclosing body
	EndOff        int      // byte offset immediately after the matching `0x0b` (end) opcode
	TouchedLocals []uint32 // sorted original local indices read or written in the loop
	WrittenMask   uint16   // bit i set iff TouchedLocals[i] is written by local.set / local.tee
	HasMem        bool
	HasFloat      bool
	NestDepth     int
}

const (
	extractMinLoopBytes = 16
	extractMaxLoopBytes = 1024
	extractMaxLocals    = 16
)

// ExtractHotLoops scans a Wasm function body in a single linear pass using
// wasm.ModuleInstructionClassifier and returns all compact, self-contained
// inner `loop ... end` regions eligible for standalone T3 micro-kernel
// extraction.
func ExtractHotLoops(m *wasm.Module, body []byte, localTypes []MachineType) []ExtractedLoop {
	if m == nil || len(body) < extractMinLoopBytes {
		return nil
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate

	type ctrlEntry struct {
		isLoop        bool
		startOff      int
		eligible      bool
		hasInnerLoop  bool
		hasMem        bool
		hasFloat      bool
		nLocals       int
		locals        [extractMaxLocals]uint32
		writtenMask   uint16
		loopDepthHere int
	}

	var stack []ctrlEntry
	var out []ExtractedLoop
	curLoopDepth := 0

	markAllIneligible := func() {
		for i := range stack {
			stack[i].eligible = false
		}
	}
	recordLocal := func(idx uint32, isWrite bool) {
		if int(idx) >= len(localTypes) {
			markAllIneligible()
			return
		}
		lt := localTypes[idx]
		if lt != MtI32 && lt != MtI64 && lt != MtF32 && lt != MtF64 {
			markAllIneligible()
			return
		}
		for i := range stack {
			e := &stack[i]
			if !e.isLoop || !e.eligible {
				continue
			}
			pos := -1
			for k := 0; k < e.nLocals; k++ {
				if e.locals[k] == idx {
					pos = k
					break
				}
			}
			if pos < 0 {
				if e.nLocals >= extractMaxLocals {
					e.eligible = false
					continue
				}
				pos = e.nLocals
				e.locals[pos] = idx
				e.nLocals++
			}
			if isWrite {
				e.writtenMask |= 1 << uint(pos)
			}
		}
	}
	checkBranchDepth := func(depth uint32) {
		// Any enclosing loop at stack index i is at relative depth (len(stack)-1-i).
		// A branch targeting depth > (len(stack)-1-i) escapes past that loop's `end`
		// to an outer frame, disqualifying that loop from self-contained extraction.
		top := len(stack) - 1
		for i := range stack {
			e := &stack[i]
			if !e.isLoop || !e.eligible {
				continue
			}
			rel := uint32(top - i)
			if depth > rel {
				e.eligible = false
			}
		}
	}

	for r.HasNext() {
		opOff := r.Offset()
		op, err := r.Byte()
		if err != nil {
			return out
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			btPos := r.Offset()
			bt, err := r.Byte()
			if err != nil {
				return out
			}
			// Rewind and skip full blocktype if multi-byte SLEB128.
			if bt != 0x40 && bt != 0x7f && bt != 0x7e && bt != 0x7d && bt != 0x7c && bt != 0x7b {
				if err := r.JumpTo(btPos); err != nil {
					return out
				}
				if _, err := r.S33(); err != nil {
					return out
				}
			}
			isLoop := op == 0x03
			if isLoop {
				for i := range stack {
					if stack[i].isLoop {
						stack[i].hasInnerLoop = true
					}
				}
				curLoopDepth++
			}
			stack = append(stack, ctrlEntry{
				isLoop:        isLoop,
				startOff:      opOff,
				eligible:      isLoop && bt == 0x40,
				loopDepthHere: curLoopDepth,
			})
			continue

		case 0x05: // else
			continue

		case 0x0b: // end
			if len(stack) == 0 {
				return out
			}
			e := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			endOff := r.Offset()
			if e.isLoop {
				curLoopDepth--
				span := endOff - e.startOff
				if e.eligible && !e.hasInnerLoop && span >= extractMinLoopBytes && span <= extractMaxLoopBytes && e.nLocals > 0 {
					// Sort locals ascending and remap WrittenMask to match sorted order.
					sorted := make([]uint32, e.nLocals)
					copy(sorted, e.locals[:e.nLocals])
					wMask := uint16(0)
					// Insertion sort (n <= 16).
					origPos := [extractMaxLocals]int{}
					for i := 0; i < e.nLocals; i++ {
						origPos[i] = i
					}
					for i := 1; i < e.nLocals; i++ {
						kv, kp := sorted[i], origPos[i]
						j := i - 1
						for j >= 0 && sorted[j] > kv {
							sorted[j+1] = sorted[j]
							origPos[j+1] = origPos[j]
							j--
						}
						sorted[j+1] = kv
						origPos[j+1] = kp
					}
					for i := 0; i < e.nLocals; i++ {
						if e.writtenMask&(1<<uint(origPos[i])) != 0 {
							wMask |= 1 << uint(i)
						}
					}
					out = append(out, ExtractedLoop{
						StartOff:      e.startOff,
						EndOff:        endOff,
						TouchedLocals: sorted,
						WrittenMask:   wMask,
						HasMem:        e.hasMem,
						HasFloat:      e.hasFloat,
						NestDepth:     e.loopDepthHere,
					})
				}
			}
			continue

		case 0x0c, 0x0d: // br, br_if
			d, err := r.U32()
			if err != nil {
				return out
			}
			checkBranchDepth(d)
			continue

		case 0x0e: // br_table
			cnt, err := r.U32()
			if err != nil {
				return out
			}
			for i := uint32(0); i <= cnt; i++ {
				d, err := r.U32()
				if err != nil {
					return out
				}
				checkBranchDepth(d)
			}
			continue

		case 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x06, 0x07, 0x08, 0x09, 0x18, 0x19, 0x1f, 0x40:
			// return, calls, tail calls, EH, memory.grow: disqualify enclosing loops.
			markAllIneligible()
			if classifier.ClassifyInto(r, op, &imm) != nil {
				return out
			}
			continue

		case 0x20: // local.get
			idx, err := r.U32()
			if err != nil {
				return out
			}
			recordLocal(idx, false)
			continue

		case 0x21, 0x22: // local.set, local.tee
			idx, err := r.U32()
			if err != nil {
				return out
			}
			recordLocal(idx, true)
			continue
		}

		if op == 0xfb || op == 0xfd || op == 0xfe {
			// Disqualify GC/SIMD/atomics from lightweight scalar micro-extraction.
			markAllIneligible()
		}
		if classifier.ClassifyInto(r, op, &imm) != nil {
			return out
		}
		if imm.TouchesMemory {
			for i := range stack {
				if stack[i].isLoop {
					stack[i].hasMem = true
				}
			}
		}
		if (op >= 0x43 && op <= 0x44) || (op >= 0x5b && op <= 0x66) || (op >= 0x8b && op <= 0xa6) {
			for i := range stack {
				if stack[i].isLoop {
					stack[i].hasFloat = true
				}
			}
		}
	}
	return out
}

// SynthesizeLoopBody rewrites an extracted `loop ... end` slice into a
// standalone Wasm function body with dense remapped local indices 0..K-1
// (matching el.TouchedLocals) and a trailing function `end` (0x0b).
func SynthesizeLoopBody(m *wasm.Module, body []byte, localTypes []MachineType, el ExtractedLoop) ([]byte, []MachineType, bool) {
	if m == nil || el.StartOff < 0 || el.EndOff > len(body) || el.StartOff >= el.EndOff || len(el.TouchedLocals) == 0 {
		return nil, nil, false
	}
	k := len(el.TouchedLocals)
	synthTypes := make([]MachineType, k)
	remap := make(map[uint32]uint32, k)
	for i, orig := range el.TouchedLocals {
		if int(orig) >= len(localTypes) {
			return nil, nil, false
		}
		synthTypes[i] = localTypes[orig]
		remap[orig] = uint32(i)
	}

	slice := body[el.StartOff:el.EndOff]
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	r := wasm.NewReader(slice)
	var imm wasm.InstructionImmediate
	out := make([]byte, 0, len(slice)+4)

	for r.HasNext() {
		start := r.Offset()
		op, err := r.Byte()
		if err != nil {
			return nil, nil, false
		}
		if op == 0x20 || op == 0x21 || op == 0x22 {
			origIdx, err := r.U32()
			if err != nil {
				return nil, nil, false
			}
			newIdx, ok := remap[origIdx]
			if !ok {
				return nil, nil, false
			}
			out = append(out, op)
			out = appendULEB128(out, newIdx)
			continue
		}
		if classifier.ClassifyInto(r, op, &imm) != nil {
			return nil, nil, false
		}
		out = append(out, slice[start:r.Offset()]...)
	}
	out = append(out, 0x0b) // function end
	return out, synthTypes, true
}

func appendULEB128(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}
