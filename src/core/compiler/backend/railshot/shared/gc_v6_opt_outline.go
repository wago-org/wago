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

// outlineV6NoGCLoopSuffix splits functions that perform GC allocations in a
// top-level preamble and then execute a pure non-allocating compute loop suffix
// into (preamble + direct call to outlined no-GC loop helper). Because the
// outlined helper has zero GC allocations and zero traced-ref stores, the
// backend's v6FuncNoGC analysis admits it directly into RailIR-GC (full SSA
// regalloc, LICM, GVN, loop rotation, and signed/unsigned BCE).
// computeOptNoGCFuncs computes which local functions in m are transitively free
// of GC allocations, traced-ref stores, and indirect/imported calls.
func computeOptNoGCFuncs(m *wasm.Module, importedFuncs uint32, instsBuf []srInst) []bool {
	n := len(m.Code)
	noGC := make([]bool, n)
	var calls [][]int
	for i := 0; i < n; i++ {
		body := m.Code[i].BodyBytes
		if len(body) == 0 || len(body) > 16384 {
			continue
		}
		insts, ok := decodeSRInstsInto(body, instsBuf[:0])
		if !ok {
			continue
		}
		instsBuf = insts
		pure := true
		var myCalls []int
		for _, in := range insts {
			switch in.op {
			case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1f, 0x26, 0x40, 0xfc, 0xfd, 0xfe:
				pure = false
			case 0x10:
				cIdx := int(in.imm1) - int(importedFuncs)
				if cIdx < 0 || cIdx >= n {
					pure = false
				} else if cIdx != i {
					myCalls = append(myCalls, cIdx)
				}
			case 0x24:
				gt, gok := m.GlobalTypeByIndex(in.imm1)
				if !gok || gt.Type.Kind() == wasm.ValRef {
					pure = false
				}
			case 0xfb:
				switch in.sub {
				case 2, 3, 4, 11, 12, 13, 15, 27, 28, 29, 30:
				case 5: // struct.set (scalars and traced refs — inline write barrier, no GC alloc)
					st, sok := m.TypeSubType(in.imm1)
					if !sok || st.Comp.Kind != wasm.CompStruct || int(in.imm2) >= len(st.Comp.Fields) {
						pure = false
					} else if !st.Comp.Fields[in.imm2].Storage().Packed() && st.Comp.Fields[in.imm2].Storage().Val() == wasm.V128 {
						pure = false
					}
				case 14: // array.set (scalars and traced refs — inline write barrier, no GC alloc)
					st, sok := m.TypeSubType(in.imm1)
					if !sok || st.Comp.Kind != wasm.CompArray {
						pure = false
					} else if !st.Comp.Array.Storage().Packed() && st.Comp.Array.Storage().Val() == wasm.V128 {
						pure = false
					}
				case 20, 21, 22, 23:
					r := wasm.NewReader(body[in.start+1 : in.end])
					if _, err := r.U32(); err != nil {
						pure = false
					} else if _, heap, err := r.RefHeapType(); err != nil || heap < 0 || heap > 4095 {
						pure = false
					} else if st, sok := m.TypeSubType(uint32(heap)); !sok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
						pure = false
					}
				default:
					pure = false
				}
			}
			if !pure {
				break
			}
		}
		if pure {
			noGC[i] = true
			if len(myCalls) > 0 {
				if calls == nil {
					calls = make([][]int, n)
				}
				calls[i] = myCalls
			}
		}
	}
	if calls != nil {
		for iter := 0; iter < n; iter++ {
			changed := false
			for i := 0; i < n; i++ {
				if !noGC[i] || len(calls[i]) == 0 {
					continue
				}
				for _, c := range calls[i] {
					if !noGC[c] {
						noGC[i] = false
						changed = true
						break
					}
				}
			}
			if !changed {
				break
			}
		}
	}
	return noGC
}

func outlineV6NoGCLoopSuffix(m *wasm.Module, fnIdx int, importedFuncs uint32, noGCFuncs []bool, instsBuf []srInst) bool {
	if fnIdx < 0 || fnIdx >= len(m.Code) {
		return false
	}
	fn := m.Code[fnIdx]
	body := fn.BodyBytes
	if len(body) < 48 || len(body) > 32768 {
		return false
	}
	if bytes.IndexByte(body, 0xfb) < 0 || bytes.IndexByte(body, 0x03) < 0 {
		return false
	}
	ft, ok := m.LocalFuncType(fnIdx)
	if !ok || len(ft.Results) > 1 {
		return false
	}
	if len(ft.Results) == 1 {
		rt := resolveRecValType(m, m.FuncTypes[fnIdx].Index, ft.Results[0])
		if rt == wasm.V128 {
			return false
		}
	}
	insts, ok := decodeSRInstsInto(body, instsBuf)
	if !ok || len(insts) < 16 || insts[len(insts)-1].op != 0x0b {
		return false
	}

	// Build flat localTypes slice for fn.
	nLocals := len(ft.Params)
	for _, run := range fn.Locals.Runs {
		nLocals += int(run.Count)
	}
	if nLocals > 64 {
		return false
	}
	localTypes := make([]wasm.ValType, 0, nLocals)
	localTypes = append(localTypes, ft.Params...)
	for _, run := range fn.Locals.Runs {
		for k := uint32(0); k < run.Count; k++ {
			localTypes = append(localTypes, run.Type)
		}
	}
	fnTypeIdx := m.FuncTypes[fnIdx].Index
	for i, vt := range localTypes {
		vt = resolveRecValType(m, fnTypeIdx, vt)
		if vt == wasm.V128 {
			return false
		}
		localTypes[i] = vt
	}

	// Helper: check if an instruction is a pure non-allocating op allowed in the
	// outlined v6NoGC suffix.
	isNoGCSuffixInst := func(in srInst) bool {
		op := in.op
		switch op {
		case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1f, 0x26, 0x40, 0xfc, 0xfd, 0xfe:
			return false
		case 0x10: // direct call: allow calls to proven v6NoGC local helpers
			cIdx := int(in.imm1) - int(importedFuncs)
			return cIdx >= 0 && cIdx < len(noGCFuncs) && noGCFuncs[cIdx]
		case 0x24: // global.set
			gt, gok := m.GlobalTypeByIndex(in.imm1)
			return gok && gt.Type.Kind() != wasm.ValRef
		case 0xfb:
			switch in.sub {
			case 2, 3, 4, 11, 12, 13, 15, 27, 28, 29, 30:
				return true
			case 5: // struct.set (scalars and traced refs — inline write barrier, no GC alloc)
				st, sok := m.TypeSubType(in.imm1)
				if !sok || st.Comp.Kind != wasm.CompStruct || int(in.imm2) >= len(st.Comp.Fields) {
					return false
				}
				f := st.Comp.Fields[in.imm2]
				return f.Storage().Packed() || f.Storage().Val() != wasm.V128
			case 14: // array.set (scalars and traced refs — inline write barrier, no GC alloc)
				st, sok := m.TypeSubType(in.imm1)
				if !sok || st.Comp.Kind != wasm.CompArray {
					return false
				}
				f := st.Comp.Array
				return f.Storage().Packed() || f.Storage().Val() != wasm.V128
			case 20, 21, 22, 23: // ref.test / ref.cast concrete struct/array
				r := wasm.NewReader(body[in.start+1 : in.end])
				if _, err := r.U32(); err != nil {
					return false
				}
				_, heap, err := r.RefHeapType()
				if err != nil || heap < 0 || heap > 4095 {
					return false
				}
				st, sok := m.TypeSubType(uint32(heap))
				return sok && (st.Comp.Kind == wasm.CompStruct || st.Comp.Kind == wasm.CompArray)
			default:
				return false
			}
		default:
			return true
		}
	}

	// Find last non-noGC instruction index across the entire body.
	lastAllocIdx := -1
	for idx := 0; idx < len(insts)-1; idx++ {
		if !isNoGCSuffixInst(insts[idx]) {
			lastAllocIdx = idx
		}
	}
	if lastAllocIdx < 0 {
		return false // already 100% v6NoGC
	}

	// Decode blocktype (pops, pushes) for 0x02/0x03/0x04.
	blockArity := func(in srInst) (int, int, bool) {
		r := wasm.NewReader(body[in.start+1 : in.end])
		if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
			return 0, 1, true
		}
		bt, err := r.I64()
		if err != nil {
			return 0, 0, false
		}
		if bt == -0x40 {
			return 0, 0, true
		}
		if bt < 0 {
			return 0, 1, true
		}
		bft, ok := m.TypeFunc(uint32(bt))
		if !ok {
			return 0, 0, false
		}
		return len(bft.Params), len(bft.Results), true
	}

	// Walk depth-0 instructions maintaining exact operand stack height to find
	// the earliest stack-empty cut point > lastAllocIdx whose suffix has a loop.
	stackDepth := 0
	cutIdx := -1
	endIdx := len(insts) - 1 // final function 0x0b
	for idx := 0; idx < endIdx; idx++ {
		if idx > lastAllocIdx && stackDepth == 0 {
			hasLoop := false
			for j := idx; j < endIdx; j++ {
				if insts[j].op == 0x03 {
					hasLoop = true
					break
				}
			}
			if hasLoop && insts[endIdx].start-insts[idx].start >= 48 {
				cutIdx = idx
				break
			}
			return false
		}
		in := insts[idx]
		op := in.op
		switch op {
		case 0x00, 0x0c, 0x0e, 0x0f, 0x12, 0x13, 0x15: // unconditional transfer at depth 0
			return false
		case 0x01: // nop
		case 0x02, 0x03, 0x04: // block, loop, if at depth 0: skip to matching end
			bp, br, ok := blockArity(in)
			if !ok {
				return false
			}
			if op == 0x04 {
				bp++
			}
			if stackDepth < bp {
				return false
			}
			d := 1
			j := idx + 1
			for j < endIdx && d > 0 {
				jop := insts[j].op
				if jop == 0x02 || jop == 0x03 || jop == 0x04 || jop == 0x06 || jop == 0x1f {
					d++
				} else if jop == 0x0b {
					d--
				}
				j++
			}
			if d != 0 {
				return false
			}
			stackDepth = stackDepth - bp + br
			idx = j - 1
		case 0x1a, 0x21, 0x24: // drop, local.set, global.set
			stackDepth--
		case 0x1b, 0x1c: // select
			stackDepth -= 2
		case 0x20, 0x23, 0x3f, 0x41, 0x42, 0x43, 0x44, 0xd0, 0xd2: // pushes 1
			stackDepth++
		case 0x22, 0x25, 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
			0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x40, 0x45, 0x50,
			0x67, 0x68, 0x69, 0x79, 0x7a, 0x7b,
			0x8b, 0x8c, 0x8d, 0x8e, 0x8f, 0x90, 0x91,
			0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f,
			0xa7, 0xa8, 0xa9, 0xaa, 0xab, 0xac, 0xad, 0xae, 0xaf,
			0xb0, 0xb1, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9,
			0xba, 0xbb, 0xbc, 0xbd, 0xbe, 0xbf, 0xc0, 0xc1, 0xc2, 0xc3, 0xc4,
			0xd1, 0xd4: // pops 1, pushes 1
		case 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x26: // stores: pops 2
			stackDepth -= 2
		case 0x10: // call
			cIdx := int(in.imm1) - int(importedFuncs)
			var cft *wasm.CompType
			if cIdx >= 0 && cIdx < len(m.Code) {
				cft, _ = m.LocalFuncType(cIdx)
			} else {
				return false
			}
			if cft == nil {
				return false
			}
			stackDepth = stackDepth - len(cft.Params) + len(cft.Results)
		case 0xfb:
			switch in.sub {
			case 0: // struct.new
				st, sok := m.TypeSubType(in.imm1)
				if !sok || st.Comp.Kind != wasm.CompStruct {
					return false
				}
				stackDepth = stackDepth - len(st.Comp.Fields) + 1
			case 1: // struct.new_default
				stackDepth++
			case 2, 3, 4, 7, 15, 20, 21, 22, 23, 26, 27, 28, 29, 30: // pops 1, pushes 1
			case 5: // struct.set: pops 2
				stackDepth -= 2
			case 6, 9, 10, 11, 12, 13: // array.new, array.new_data/elem, array.get*: pops 2, pushes 1
				stackDepth--
			case 8: // array.new_fixed: pops imm2, pushes 1
				stackDepth = stackDepth - int(in.imm2) + 1
			case 14: // array.set: pops 3
				stackDepth -= 3
			case 16, 18, 19: // array.fill, array.init_*: pops 4
				stackDepth -= 4
			case 17: // array.copy: pops 5
				stackDepth -= 5
			default:
				return false
			}
		default:
			if (op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66) ||
				(op >= 0x6a && op <= 0x78) || (op >= 0x7c && op <= 0x8a) ||
				(op >= 0x92 && op <= 0x98) || (op >= 0xa0 && op <= 0xa6) || op == 0xd3 {
				stackDepth-- // binary op: pops 2, pushes 1
			} else {
				return false
			}
		}
		if stackDepth < 0 {
			return false
		}
	}
	if cutIdx < 0 {
		return false
	}
	// Preserve tiny flat non-struct single-level array loops for Level 1's
	// NEON SIMD array vectorizer (tryEmitV6ArrayVecLoop).
	if len(body) <= 220 {
		hasStruct := false
		maxLoopD := 0
		curLoopD := 0
		var ctrlStack [32]byte
		sp := 0
		for _, in := range insts[:endIdx] {
			switch in.op {
			case 0x02, 0x04, 0x06, 0x1f:
				if sp < len(ctrlStack) {
					ctrlStack[sp] = in.op
				}
				sp++
			case 0x03:
				if sp < len(ctrlStack) {
					ctrlStack[sp] = 0x03
				}
				sp++
				curLoopD++
				if curLoopD > maxLoopD {
					maxLoopD = curLoopD
				}
			case 0x0b:
				if sp > 0 {
					sp--
					if sp < len(ctrlStack) && ctrlStack[sp] == 0x03 {
						curLoopD--
					}
				}
			case 0xfb:
				if in.sub <= 5 {
					hasStruct = true
				}
			}
		}
		if !hasStruct && maxLoopD <= 1 {
			return false
		}
	}
	// If the preamble itself contains a loop and the suffix is tiny (< 128 B),
	// outlining turns a leaf allocation-loop function into a non-leaf caller
	// for minimal gain. Skip in that case.
	if insts[endIdx].start-insts[cutIdx].start < 128 {
		for idx := 0; idx < cutIdx; idx++ {
			if insts[idx].op == 0x03 {
				return false
			}
		}
	}

	// Compute live-in locals (written before cutIdx or param, and used in suffix)
	// and suffix-only locals (used only in suffix). Track both any-write and
	// depth-0 unconditional write so non-defaultable locals conditionally written
	// before cutIdx are never read uninitialized at the callsite.
	var writtenBefore [64]bool
	var writtenUncond [64]bool
	for p := 0; p < len(ft.Params); p++ {
		writtenBefore[p] = true
		writtenUncond[p] = true
	}
	{
		d := 0
		for idx := 0; idx < cutIdx; idx++ {
			in := insts[idx]
			switch in.op {
			case 0x02, 0x03, 0x04, 0x06, 0x1f:
				d++
			case 0x0b:
				if d > 0 {
					d--
				}
			case 0x21, 0x22:
				if int(in.imm1) < nLocals {
					writtenBefore[in.imm1] = true
					if d == 0 {
						writtenUncond[in.imm1] = true
					}
				}
			}
		}
	}
	var usedInSuffix [64]bool
	var writtenInSuffix [64]bool
	for idx := cutIdx; idx < endIdx; idx++ {
		in := insts[idx]
		if (in.op == 0x20 || in.op == 0x21 || in.op == 0x22) && int(in.imm1) < nLocals {
			usedInSuffix[in.imm1] = true
			if in.op == 0x21 || in.op == 0x22 {
				writtenInSuffix[in.imm1] = true
			}
		}
	}

	// Track which live-in locals are provably non-null (assigned at depth 0
	// from struct.new*/array.new* and never overwritten before cutIdx) and
	// which i32 live-in locals equal array.len(arrLoc) at cutIdx.
	var nonNullAtCut [64]bool
	var lenAliasArr [64]int8 // lenAliasArr[lenLoc] = arrLoc (or -1)
	for i := range lenAliasArr {
		lenAliasArr[i] = -1
	}
	{
		d := 0
		for idx := 0; idx < cutIdx; idx++ {
			in := insts[idx]
			switch in.op {
			case 0x02, 0x03, 0x04, 0x06, 0x1f:
				d++
			case 0x0b:
				if d > 0 {
					d--
				}
			case 0x21, 0x22: // local.set / local.tee
				loc := in.imm1
				if int(loc) < nLocals {
					// Clear any lenAlias pointing to or from loc.
					lenAliasArr[loc] = -1
					for k := 0; k < nLocals; k++ {
						if lenAliasArr[k] == int8(loc) {
							lenAliasArr[k] = -1
						}
					}
					nonNullAtCut[loc] = false
					if d == 0 && idx >= 1 && insts[idx-1].op == 0xfb {
						prev := insts[idx-1]
						if prev.sub == 0 || prev.sub == 1 || prev.sub == 6 || prev.sub == 7 || prev.sub == 8 || prev.sub == 9 || prev.sub == 10 {
							nonNullAtCut[loc] = true
						}
						// Match: `local.get $lenLoc; array.new_default $T; local.set/tee $arrLoc`
						// or     `<init>; local.get $lenLoc; array.new $T; local.set/tee $arrLoc`
						if (prev.sub == 7 || prev.sub == 6) && idx >= 2 && insts[idx-2].op == 0x20 {
							lenLoc := insts[idx-2].imm1
							if int(lenLoc) < nLocals && localTypes[lenLoc] == wasm.I32 {
								lenAliasArr[lenLoc] = int8(loc)
							}
						}
					}
				}
			}
		}
	}

	var liveIn []uint32
	var liveInPromotedNN [64]bool
	var suffixOnly []uint32
	var paramTypes []wasm.ValType
	gpParams, fpParams := 0, 0
	var remap [64]uint32
	for x := 0; x < nLocals; x++ {
		if !usedInSuffix[x] {
			continue
		}
		vt := localTypes[x]
		if writtenBefore[x] {
			// A non-defaultable (non-null ref) local that was only conditionally
			// written before cutIdx cannot be unconditionally local.get'd at the callsite.
			if !writtenUncond[x] && vt.Kind() == wasm.ValRef && !vt.Ref().Nullable() {
				return false
			}
			if vt.Kind() == wasm.ValNum && (vt.Num() == wasm.NumF32 || vt.Num() == wasm.NumF64) {
				fpParams++
			} else {
				gpParams++
			}
			// If a nullable ref local is provably non-null at cutIdx AND never
			// written in the suffix, pass it as non-null ref to the helper (caller
			// emits a single ref.as_non_null) so RailIR-GC knows it is non-null.
			if nonNullAtCut[x] && !writtenInSuffix[x] && vt.Kind() == wasm.ValRef && vt.Ref().Nullable() && !vt.Ref().Exact() {
				vt = wasm.RefVal(wasm.Ref(false, vt.Ref().Heap(), false))
				liveInPromotedNN[len(liveIn)] = true
			}
			remap[x] = uint32(len(liveIn))
			liveIn = append(liveIn, uint32(x))
			paramTypes = append(paramTypes, vt)
		} else {
			suffixOnly = append(suffixOnly, uint32(x))
		}
	}
	// Require helper signature to fit sigFitsV6RefRegABI (<= 8 GP, <= 8 FP params).
	if gpParams > 8 || fpParams > 8 {
		return false
	}
	var helperRuns []wasm.LocalRun
	for _, x := range suffixOnly {
		remap[x] = uint32(len(liveIn)) + uint32(len(helperRuns))
		helperRuns = append(helperRuns, wasm.LocalRun{Count: 1, Type: localTypes[x]})
	}

	// Build helper body:
	// First, for any liveIn i32 param whose value equals array.len(arrLoc) at
	// cutIdx (and arrLoc is also liveIn), re-bind `lenParam = array.len(arrParam)`
	// so RailIR-GC's SSA BCE knows the exact relationship between loop bounds
	// and array length!
	helperBody := make([]byte, 0, insts[endIdx].start-insts[cutIdx].start+16)
	for _, x := range liveIn {
		if arr := lenAliasArr[x]; arr >= 0 && usedInSuffix[arr] && writtenBefore[arr] {
			helperBody = append(helperBody, 0x20)
			helperBody = appendULEB32(helperBody, remap[arr])
			helperBody = append(helperBody, 0xfb, 15) // array.len
			helperBody = append(helperBody, 0x21)
			helperBody = appendULEB32(helperBody, remap[x])
		}
	}
	for idx := cutIdx; idx < endIdx; idx++ {
		in := insts[idx]
		if in.op == 0x20 || in.op == 0x21 || in.op == 0x22 {
			helperBody = append(helperBody, in.op)
			helperBody = appendULEB32(helperBody, remap[in.imm1])
		} else {
			helperBody = append(helperBody, body[in.start:in.end]...)
		}
	}
	helperBody = append(helperBody, 0x0b)

	// Append helper type and function to m.
	resTypes := make([]wasm.ValType, len(ft.Results))
	for i, rt := range ft.Results {
		resTypes[i] = resolveRecValType(m, fnTypeIdx, rt)
	}
	helperTypeIdx := m.AppendFuncType(paramTypes, resTypes)
	helperLocalIdx := uint32(len(m.Code))
	m.FuncTypes = append(m.FuncTypes, helperTypeIdx)
	m.Code = append(m.Code, wasm.Func{
		Locals:    wasm.Locals{Runs: helperRuns},
		BodyBytes: helperBody,
	})

	// Rewrite caller body: [0 .. cutIdx-1] + local.get liveIn... + call helper + end.
	callerBody := make([]byte, 0, insts[cutIdx].start+len(liveIn)*4+8)
	callerBody = append(callerBody, body[:insts[cutIdx].start]...)
	for li, x := range liveIn {
		callerBody = append(callerBody, 0x20)
		callerBody = appendULEB32(callerBody, x)
		if liveInPromotedNN[li] {
			callerBody = append(callerBody, 0xd4) // ref.as_non_null
		}
	}
	callerBody = append(callerBody, 0x10)
	callerBody = appendULEB32(callerBody, importedFuncs+helperLocalIdx)
	callerBody = append(callerBody, 0x0b)
	m.Code[fnIdx].BodyBytes = callerBody
	return true
}
