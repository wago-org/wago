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

// elimLoopParamsFunc rewrites single-parameter, void-result loops of the form:
//
//	loop (param T)
//	  local.tee $L   (or local.set $L)
//	  ...
//	  br <depth-to-loop>
//	end
//
// into a canonical void loop (`loop` with blocktype 0x40):
//
//	local.set $L
//	loop
//	  [local.get $L]   // only if original started with local.tee $L
//	  ...
//	  local.set $L
//	  br <depth-to-loop>
//	end
//
// This eliminates the loop-parameter stack spill/reload round-trip on every
// backedge (e.g. MoonBit's standard `for` loop lowering) and unlocks void-loop
// rotation, array hoisting, and NEON loop vectorization.
func appendULEB32(dst []byte, v uint32) []byte {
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

func elimLoopParamsFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 4 {
		return fn, false
	}
	body := fn.BodyBytes
	// Build local type lookup (params + declared locals).
	nParams := len(ft.Params)
	nDecl := 0
	for _, run := range fn.Locals.Runs {
		nDecl += int(run.Count)
	}
	nLocals := nParams + nDecl
	if nLocals == 0 {
		return fn, false
	}
	localTypes := make([]wasm.ValType, 0, nLocals)
	localTypes = append(localTypes, ft.Params...)
	for _, run := range fn.Locals.Runs {
		for c := uint32(0); c < run.Count; c++ {
			localTypes = append(localTypes, run.Type)
		}
	}

	type loopInfo struct {
		loopIdx   int
		endIdx    int
		nParams   int
		locals    [6]uint32 // in pop order: locals[0] pops Params[nParams-1], ..., locals[nParams-1] pops Params[0]
		resultBT  byte      // 0x40 (void) or 0x7f/0x7e/0x7d/0x7c
		isTee     bool      // true if the last pop (locals[nParams-1]) was local.tee
		backedges []int
		valid     bool
	}
	var candidates []loopInfo
	// Track active control frames to match branches to candidate loops.
	type frame struct {
		op       byte
		candSlot int // index into candidates, or -1
	}
	stack := make([]frame, 0, 16)

	for i := 0; i < len(insts); i++ {
		in := insts[i]
		switch in.op {
		case 0x02, 0x04: // block, if
			stack = append(stack, frame{op: in.op, candSlot: -1})
		case 0x06, 0x1f: // try, try_table — bail conservatively
			return fn, false
		case 0x03: // loop
			candSlot := -1
			// Check if blocktype is a positive s33 type index with 1..6 params and 0..1 scalar result.
			if in.end > in.start+1 {
				bt := body[in.start+1]
				if bt < 0x40 || bt >= 0x80 {
					r2 := wasm.ReaderFrom(body[in.start+1 : in.end])
					if tidx, err := r2.S33(); err == nil && tidx >= 0 {
						if lft, ok := m.TypeFunc(uint32(tidx)); ok && len(lft.Params) >= 1 && len(lft.Params) <= 6 && len(lft.Results) <= 1 {
							resBT := byte(0x40)
							resOK := true
							if len(lft.Results) == 1 {
								switch lft.Results[0] {
								case wasm.I32:
									resBT = 0x7f
								case wasm.I64:
									resBT = 0x7e
								case wasm.F32:
									resBT = 0x7d
								case wasm.F64:
									resBT = 0x7c
								default:
									resOK = false
								}
							}
							k := len(lft.Params)
							if resOK && i+k < len(insts) {
								var locs [6]uint32
								match := true
								isTee := false
								for j := 0; j < k; j++ {
									opj := insts[i+1+j].op
									if j < k-1 {
										if opj != 0x21 { // must be local.set
											match = false
											break
										}
									} else {
										if opj != 0x21 && opj != 0x22 { // local.set or local.tee
											match = false
											break
										}
										isTee = opj == 0x22
									}
									loc := insts[i+1+j].imm1
									if int(loc) >= len(localTypes) || !wasm.EqualValType(localTypes[loc], lft.Params[k-1-j]) {
										match = false
										break
									}
									locs[j] = loc
								}
								if match {
									candSlot = len(candidates)
									candidates = append(candidates, loopInfo{
										loopIdx:  i,
										endIdx:   -1,
										nParams:  k,
										locals:   locs,
										resultBT: resBT,
										isTee:    isTee,
										valid:    true,
									})
								}
							}
						}
					}
				}
			}
			stack = append(stack, frame{op: 0x03, candSlot: candSlot})
		case 0x0b: // end
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if top.candSlot >= 0 {
					candidates[top.candSlot].endIdx = i
				}
			}
		case 0x0c: // br depth
			d := int(in.imm1)
			if d < len(stack) {
				target := stack[len(stack)-1-d]
				if target.candSlot >= 0 {
					candidates[target.candSlot].backedges = append(candidates[target.candSlot].backedges, i)
				}
			}
		case 0x0d, 0xd5, 0xd6: // br_if, br_on_null, br_on_non_null
			d := int(in.imm1)
			if d < len(stack) {
				target := stack[len(stack)-1-d]
				if target.candSlot >= 0 {
					// Conditional branch carrying a loop param cannot safely clobber $L on fallthrough.
					candidates[target.candSlot].valid = false
				}
			}
		case 0x0e: // br_table — invalidate only candidate loops actually targeted by br_table
			r2 := wasm.ReaderFrom(body[in.start+1 : in.end])
			cnt, err := r2.U32()
			if err != nil {
				for j := range stack {
					if stack[j].candSlot >= 0 {
						candidates[stack[j].candSlot].valid = false
					}
				}
			} else {
				for t := uint32(0); t <= cnt; t++ {
					lbl, err := r2.U32()
					if err != nil {
						for j := range stack {
							if stack[j].candSlot >= 0 {
								candidates[stack[j].candSlot].valid = false
							}
						}
						break
					}
					d := int(lbl)
					if d < len(stack) && stack[len(stack)-1-d].candSlot >= 0 {
						candidates[stack[len(stack)-1-d].candSlot].valid = false
					}
				}
			}
		case 0xfb:
			if in.sub == 0x18 || in.sub == 0x19 { // br_on_cast, br_on_cast_fail
				for j := range stack {
					if stack[j].candSlot >= 0 {
						candidates[stack[j].candSlot].valid = false
					}
				}
			}
		}
	}

	// Filter to valid candidates that have an end and at least one backedge.
	validCount := 0
	for i := range candidates {
		if candidates[i].valid && candidates[i].endIdx > candidates[i].loopIdx && len(candidates[i].backedges) > 0 {
			validCount++
		} else {
			candidates[i].valid = false
		}
	}
	if validCount == 0 {
		return fn, false
	}

	// Index actions by instruction index.
	// actionKind: 0 = keep, 1 = loop header, 2 = loop entry pop (set/tee), 3 = backedge br, 4 = omit
	actionKind := make([]uint8, len(insts))
	actionCand := make([]int, len(insts))
	for ci := range candidates {
		c := &candidates[ci]
		if !c.valid {
			continue
		}
		actionKind[c.loopIdx] = 1
		actionCand[c.loopIdx] = ci
		for j := 0; j < c.nParams-1; j++ {
			actionKind[c.loopIdx+1+j] = 4 // omit
		}
		actionKind[c.loopIdx+c.nParams] = 2
		actionCand[c.loopIdx+c.nParams] = ci
		for _, bi := range c.backedges {
			actionKind[bi] = 3
			actionCand[bi] = ci
		}
	}

	out := make([]byte, 0, len(body)+validCount*16)
	for i, in := range insts {
		switch actionKind[i] {
		case 0:
			out = append(out, body[in.start:in.end]...)
		case 1:
			c := &candidates[actionCand[i]]
			// local.set $L_0; ...; local.set $L_{k-1}; loop (resultBT)
			for j := 0; j < c.nParams; j++ {
				out = append(out, 0x21)
				out = appendULEB32(out, c.locals[j])
			}
			out = append(out, 0x03, c.resultBT)
		case 2:
			c := &candidates[actionCand[i]]
			if c.isTee {
				// local.get $L_{k-1} (replaces local.tee now that $L_{k-1} is already set)
				out = append(out, 0x20)
				out = appendULEB32(out, c.locals[c.nParams-1])
			}
		case 3:
			c := &candidates[actionCand[i]]
			// local.set $L_0; ...; local.set $L_{k-1}; br <depth>
			for j := 0; j < c.nParams; j++ {
				out = append(out, 0x21)
				out = appendULEB32(out, c.locals[j])
			}
			out = append(out, body[in.start:in.end]...)
		case 4:
			// omitted (moved before loop header and backedges)
		}
	}

	fn.BodyBytes = out
	return fn, true
}

// elimBlockResultLoopBackedgeFunc simplifies the canonical `wasm-opt -O3`
// loop lowering of MoonBit's `loop (param T)`:
//
//	loop (void)
//	  block (void)
//	    block (result T)
//	      ...
//	      br <to-block-T>    // carries next loop value
//	      ...
//	      br <to-block-void> // exits loop (no fallthrough)
//	    end
//	    local.set $L
//	    br 1                 // back to loop
//	  end
//	end
//
// When all branches to `block (result T)` are unconditional `br` and control
// does not fall through to `block (result T)`'s `end`, this rewrites it to:
//
//	loop (void)
//	  block (void)
//	    block (void)
//	      ...
//	      local.set $L
//	      br <to-loop>
//	      ...
//	      br <to-block-void>
//	    end
//	  end
//	end
//
// eliminating the block-result stack spill/reload stall and extra jump chain on
// every loop iteration across all `moonc+wasm-opt-O3` modules.
func elimBlockResultLoopBackedgeFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 9 {
		return fn, false
	}
	body := fn.BodyBytes

	type cand struct {
		innerBlockIdx int
		innerEndIdx   int
		localIdx      uint32
		backedges     []int
		valid         bool
	}
	var cands []cand

	// First pass: find matching `end` for every block/loop/if.
	matchEnd := make([]int, len(insts))
	for i := range matchEnd {
		matchEnd[i] = -1
	}
	ctrlStack := make([]int, 0, 16)
	for i, in := range insts {
		switch in.op {
		case 0x02, 0x03, 0x04:
			ctrlStack = append(ctrlStack, i)
		case 0x06, 0x1f: // bail on EH
			return fn, false
		case 0x0b:
			if len(ctrlStack) > 0 {
				open := ctrlStack[len(ctrlStack)-1]
				ctrlStack = ctrlStack[:len(ctrlStack)-1]
				matchEnd[open] = i
			}
		}
	}

	// Identify candidate triples:
	//   i:   loop (void: 0x03 0x40)
	//   i+1: block (void: 0x02 0x40)
	//   i+2: block (result T: 0x02 bt != 0x40, single-byte value type)
	// with matching ends:
	//   innerEnd = matchEnd[i+2]
	//   innerEnd+1: local.set $L (0x21)
	//   innerEnd+2: br 1 (0x0c 0x01)
	//   innerEnd+3 == matchEnd[i+1] (end of outer block)
	//   innerEnd+4 == matchEnd[i]   (end of loop)
	innerToCand := make([]int, len(insts))
	for i := range innerToCand {
		innerToCand[i] = -1
	}
	for i := 0; i+2 < len(insts); i++ {
		if insts[i].op != 0x03 || insts[i+1].op != 0x02 || insts[i+2].op != 0x02 {
			continue
		}
		if insts[i].end-insts[i].start != 2 || body[insts[i].start+1] != 0x40 {
			continue
		}
		if insts[i+1].end-insts[i+1].start != 2 || body[insts[i+1].start+1] != 0x40 {
			continue
		}
		if insts[i+2].end-insts[i+2].start < 2 || body[insts[i+2].start+1] == 0x40 {
			continue
		}
		// Only handle single-value block types (0x7f..0x7c or 0x63/0x64/0x68..0x70).
		bt := body[insts[i+2].start+1]
		if bt < 0x63 || bt > 0x7f {
			continue
		}
		innerEnd := matchEnd[i+2]
		if innerEnd <= i+3 || innerEnd+4 >= len(insts) {
			continue
		}
		if matchEnd[i+1] != innerEnd+3 || matchEnd[i] != innerEnd+4 {
			continue
		}
		if insts[innerEnd+1].op != 0x21 || insts[innerEnd+2].op != 0x0c || insts[innerEnd+2].imm1 != 1 {
			continue
		}
		// Ensure no fallthrough at innerEnd: previous inst must be unconditional control transfer.
		prevOp := insts[innerEnd-1].op
		if prevOp != 0x0c && prevOp != 0x0f && prevOp != 0x00 && prevOp != 0x12 && prevOp != 0x13 && prevOp != 0x15 {
			continue
		}
		ci := len(cands)
		cands = append(cands, cand{
			innerBlockIdx: i + 2,
			innerEndIdx:   innerEnd,
			localIdx:      insts[innerEnd+1].imm1,
			valid:         true,
		})
		innerToCand[i+2] = ci
	}
	if len(cands) == 0 {
		return fn, false
	}

	// Second pass: collect all branches targeting each candidate's innerBlockIdx.
	type frame struct {
		candSlot int
	}
	stack := make([]frame, 0, 16)
	for i, in := range insts {
		switch in.op {
		case 0x02, 0x03, 0x04:
			stack = append(stack, frame{candSlot: innerToCand[i]})
		case 0x0b:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case 0x0c: // br d
			d := int(in.imm1)
			if d < len(stack) {
				if cs := stack[len(stack)-1-d].candSlot; cs >= 0 {
					cands[cs].backedges = append(cands[cs].backedges, i)
				}
			}
		case 0x0d, 0xd5, 0xd6: // br_if / br_on_null / br_on_non_null
			d := int(in.imm1)
			if d < len(stack) {
				if cs := stack[len(stack)-1-d].candSlot; cs >= 0 {
					cands[cs].valid = false
				}
			}
		case 0x0e: // br_table — invalidate all active candidates conservatively
			for j := range stack {
				if stack[j].candSlot >= 0 {
					cands[stack[j].candSlot].valid = false
				}
			}
		case 0xfb:
			if in.sub == 24 || in.sub == 25 { // br_on_cast / br_on_cast_fail
				for j := range stack {
					if stack[j].candSlot >= 0 {
						cands[stack[j].candSlot].valid = false
					}
				}
			}
		}
	}

	validCount := 0
	for i := range cands {
		if cands[i].valid && len(cands[i].backedges) > 0 {
			validCount++
		} else {
			cands[i].valid = false
		}
	}
	if validCount == 0 {
		return fn, false
	}

	// actionKind: 0 = keep, 1 = inner block -> void, 2 = backedge br -> local.set $L; br (d+2), 3 = omit (local.set + br 1)
	actionKind := make([]uint8, len(insts))
	actionCand := make([]int, len(insts))
	for ci := range cands {
		c := &cands[ci]
		if !c.valid {
			continue
		}
		actionKind[c.innerBlockIdx] = 1
		actionCand[c.innerBlockIdx] = ci
		actionKind[c.innerEndIdx+1] = 3
		actionKind[c.innerEndIdx+2] = 3
		for _, bi := range c.backedges {
			actionKind[bi] = 2
			actionCand[bi] = ci
		}
	}

	out := make([]byte, 0, len(body)+validCount*8)
	for i, in := range insts {
		switch actionKind[i] {
		case 0:
			out = append(out, body[in.start:in.end]...)
		case 1:
			out = append(out, 0x02, 0x40) // void block
		case 2:
			c := &cands[actionCand[i]]
			out = append(out, 0x21)
			out = appendULEB32(out, c.localIdx)
			out = append(out, 0x0c)
			out = appendULEB32(out, in.imm1+2)
		case 3:
			// omit dead local.set $L and br 1
		}
	}
	fn.BodyBytes = out
	return fn, true
}

// optimizeTailPositionCallsFunc rewrites direct calls (`call $callee`, 0x10)
// that sit in strict tail position into `return_call $callee` (0x12) when the
// callee is a local function with matching result types and the caller has no EH.
func optimizeTailPositionCallsFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, importedFuncs uint32, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 2 || len(ft.Params) == 0 || len(ft.Params) > 4 || len(ft.Results) != 1 {
		return fn, false
	}
	isScalarInt := func(t wasm.ValType) bool {
		return t == wasm.I32 || t == wasm.I64
	}
	for _, p := range ft.Params {
		if !isScalarInt(p) {
			return fn, false
		}
	}
	if !isScalarInt(ft.Results[0]) {
		return fn, false
	}
	for _, in := range insts {
		if in.op == 0x06 || in.op == 0x1f { // try, try_table
			return fn, false
		}
	}

	isTailPos := func(k int) bool {
		j := k + 1
		for j < len(insts) {
			op := insts[j].op
			if op == 0x0f { // return
				return true
			}
			if op == 0x0b { // end
				j++
				continue
			}
			if op == 0x05 { // else — skip matching else ... end
				depth := 1
				j++
				for j < len(insts) && depth > 0 {
					switch insts[j].op {
					case 0x02, 0x03, 0x04:
						depth++
					case 0x0b:
						depth--
					}
					j++
				}
				if depth != 0 {
					return false
				}
				continue
			}
			return false
		}
		return true
	}

	var out []byte
	for k, in := range insts {
		if in.op != 0x10 {
			continue
		}
		callee := in.imm1
		if callee < importedFuncs {
			continue
		}
		localIdx := int(callee - importedFuncs)
		calleeFT, ok := m.LocalFuncType(localIdx)
		if !ok || len(calleeFT.Params) != len(ft.Params) || len(calleeFT.Results) != 1 || calleeFT.Results[0] != ft.Results[0] {
			continue
		}
		match := true
		for p := range ft.Params {
			if calleeFT.Params[p] != ft.Params[p] {
				match = false
				break
			}
		}
		if !match || !isTailPos(k) {
			continue
		}
		if out == nil {
			out = make([]byte, len(fn.BodyBytes))
			copy(out, fn.BodyBytes)
		}
		out[in.start] = 0x12 // return_call
	}
	if out == nil {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// coalesceWasmGCLocalsFunc performs linear-time conservative live-range
// coalescing of declared locals of the exact same ValType, and drops unused
// declared locals. This drastically shrinks stack frames, prologue zero-init
// stores, and GC root maps for compiler-generated WasmGC (e.g. MoonBit pattern
// matching functions with 50-200 mutually exclusive locals).
func coalesceWasmGCLocalsFunc(ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	nParams := len(ft.Params)
	nDecl := 0
	for _, run := range fn.Locals.Runs {
		nDecl += int(run.Count)
	}
	if nDecl < 8 || len(insts) == 0 || len(insts) > 16384 {
		return fn, false
	}

	// Bail on exception handling conservatively.
	for _, in := range insts {
		if in.op == 0x06 || in.op == 0x1f {
			return fn, false
		}
	}

	declTypes := make([]wasm.ValType, 0, nDecl)
	for _, run := range fn.Locals.Runs {
		for c := uint32(0); c < run.Count; c++ {
			declTypes = append(declTypes, run.Type)
		}
	}

	type loopRange struct {
		start int
		end   int
	}
	var loops []loopRange
	type scopeEntry struct {
		id       int
		op       byte
		loopSlot int
	}
	nextScopeID := 1
	scopeStack := make([]scopeEntry, 1, 16)
	scopeStack[0] = scopeEntry{id: 0, op: 0x02, loopSlot: -1}

	used := make([]bool, nDecl)
	firstIdx := make([]int, nDecl)
	lastIdx := make([]int, nDecl)
	firstIsWrite := make([]bool, nDecl)
	firstScope := make([]int, nDecl)
	allInFirstScope := make([]bool, nDecl)

	scopeOnStack := func(id int) bool {
		for j := len(scopeStack) - 1; j >= 0; j-- {
			if scopeStack[j].id == id {
				return true
			}
		}
		return false
	}

	for i, in := range insts {
		switch in.op {
		case 0x02, 0x04: // block, if
			scopeStack = append(scopeStack, scopeEntry{id: nextScopeID, op: in.op, loopSlot: -1})
			nextScopeID++
		case 0x03: // loop
			ls := len(loops)
			loops = append(loops, loopRange{start: i, end: len(insts) - 1})
			scopeStack = append(scopeStack, scopeEntry{id: nextScopeID, op: 0x03, loopSlot: ls})
			nextScopeID++
		case 0x05: // else — new scope ID so then-arm writes never dominate else-arm reads
			if len(scopeStack) > 0 {
				scopeStack[len(scopeStack)-1].id = nextScopeID
				nextScopeID++
			}
		case 0x0b: // end
			if len(scopeStack) > 1 {
				top := scopeStack[len(scopeStack)-1]
				scopeStack = scopeStack[:len(scopeStack)-1]
				if top.loopSlot >= 0 {
					loops[top.loopSlot].end = i
				}
			}
		case 0x20, 0x21, 0x22: // local.get, local.set, local.tee
			if int(in.imm1) < nParams {
				continue
			}
			d := int(in.imm1) - nParams
			if d >= nDecl {
				return fn, false
			}
			curScope := scopeStack[len(scopeStack)-1].id
			if !used[d] {
				used[d] = true
				firstIdx[d] = i
				lastIdx[d] = i
				firstIsWrite[d] = in.op == 0x21 || in.op == 0x22
				firstScope[d] = curScope
				allInFirstScope[d] = true
			} else {
				lastIdx[d] = i
				if allInFirstScope[d] && !scopeOnStack(firstScope[d]) {
					allInFirstScope[d] = false
				}
			}
		}
	}

	// Build conservative live intervals [ivStart, ivEnd].
	ivStart := make([]int, nDecl)
	ivEnd := make([]int, nDecl)
	canReuse := make([]bool, nDecl)
	for d := 0; d < nDecl; d++ {
		if !used[d] {
			continue
		}
		if firstIsWrite[d] && allInFirstScope[d] {
			ivStart[d] = firstIdx[d]
			ivEnd[d] = lastIdx[d]
			canReuse[d] = true
		} else {
			// Might read implicit zero-initialization: live from function entry and cannot reuse a dirty slot.
			ivStart[d] = 0
			ivEnd[d] = lastIdx[d]
			canReuse[d] = false
		}
	}

	// Extend live intervals across any enclosing loop from innermost to outermost
	// whenever the local is not strictly written-before-read within that loop.
	for li := len(loops) - 1; li >= 0; li-- {
		ls, le := loops[li].start, loops[li].end
		for d := 0; d < nDecl; d++ {
			if !used[d] {
				continue
			}
			if ivStart[d] <= le && ivEnd[d] >= ls {
				if ls < ivStart[d] {
					ivStart[d] = ls
				}
				if le > ivEnd[d] {
					ivEnd[d] = le
				}
			}
		}
	}

	// Order used locals by ivStart (insertion sort — nDecl is small, typically <= 256).
	order := make([]int, 0, nDecl)
	for d := 0; d < nDecl; d++ {
		if used[d] {
			order = append(order, d)
		}
	}
	for i := 1; i < len(order); i++ {
		key := order[i]
		j := i - 1
		for j >= 0 && ivStart[order[j]] > ivStart[key] {
			order[j+1] = order[j]
			j--
		}
		order[j+1] = key
	}

	// Greedily assign each used declared local to a coalesced slot of identical ValType.
	type slotInfo struct {
		typ wasm.ValType
		end int
	}
	slots := make([]slotInfo, 0, len(order))
	remap := make([]uint32, nDecl)
	for _, d := range order {
		typ := declTypes[d]
		assigned := -1
		if canReuse[d] {
			for si := range slots {
				if slots[si].typ == typ && slots[si].end < ivStart[d] {
					assigned = si
					slots[si].end = ivEnd[d]
					break
				}
			}
		}
		if assigned < 0 {
			assigned = len(slots)
			slots = append(slots, slotInfo{typ: typ, end: ivEnd[d]})
		}
		remap[d] = uint32(nParams + assigned)
	}

	// Only rewrite if we actually reduced the declared local count.
	if len(slots) >= nDecl {
		return fn, false
	}

	// Rebuild compressed wasm.LocalRun slice.
	runs := make([]wasm.LocalRun, 0, len(slots))
	for _, s := range slots {
		if len(runs) > 0 && runs[len(runs)-1].Type == s.typ {
			runs[len(runs)-1].Count++
		} else {
			runs = append(runs, wasm.LocalRun{Count: 1, Type: s.typ})
		}
	}

	// Rewrite local.get / local.set / local.tee indices in fn.BodyBytes.
	body := fn.BodyBytes
	out := make([]byte, 0, len(body))
	for _, in := range insts {
		if (in.op == 0x20 || in.op == 0x21 || in.op == 0x22) && int(in.imm1) >= nParams {
			out = append(out, in.op)
			out = appendULEB32(out, remap[int(in.imm1)-nParams])
		} else {
			out = append(out, body[in.start:in.end]...)
		}
	}

	fn.Locals = wasm.Locals{Runs: runs}
	fn.BodyBytes = out
	return fn, true
}

// inlineStructuredHelpersFunc inlines small, call-free local helper functions
// (up to 80 instructions, including if/else/block/loop/return and declared
// scalar/nullable locals) into their callers. Combined with
// coalesceWasmGCLocalsFunc, this eliminates call overhead for MoonBit
// collection/container methods (HashMap, Fenwick, Heap, UnionFind, etc.).
func inlineStructuredHelpersFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, importedFuncs, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(insts) == 0 || len(fn.BodyBytes) > 4096 {
		return fn, false
	}
	type helperCand struct {
		ft           *wasm.CompType
		body         []byte
		insts        []srInst // excluding trailing function end
		baseLocal    uint32
		nonNullMsk   uint64
		declTypes    []wasm.ValType
		declSkipInit uint64
		needBlock    bool
		blockBT      []byte
	}
	var cands map[uint32]*helperCand
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	var addedRuns []wasm.LocalRun
	inlinedSites := 0
	addedBytes := 0
	callerTiny := len(fn.BodyBytes) <= 96
	callerSelfRec := false
	for _, ins := range insts {
		if (ins.op == 0x10 || ins.op == 0x12) && ins.imm1 == selfIdx {
			callerSelfRec = true
			break
		}
	}

	singleByteResultBT := func(vt wasm.ValType) (byte, bool) {
		switch vt {
		case wasm.I32:
			return 0x7f, true
		case wasm.I64:
			return 0x7e, true
		case wasm.F32:
			return 0x7d, true
		case wasm.F64:
			return 0x7c, true
		default:
			return 0, false
		}
	}

	for _, ins := range insts {
		if ins.op != 0x10 || ins.imm1 == selfIdx || ins.imm1 < importedFuncs {
			continue
		}
		calleeLocalIdx := int(ins.imm1 - importedFuncs)
		if calleeLocalIdx < 0 || calleeLocalIdx >= len(m.Code) {
			continue
		}
		if cands != nil {
			if c, seen := cands[ins.imm1]; seen {
				if c != nil && (inlinedSites < 12 || (inlinedSites < 24 && len(c.body) <= 64)) &&
					addedBytes+len(c.body) <= 3072 {
					inlinedSites++
					addedBytes += len(c.body)
				}
				continue
			}
		}
		callee := m.Code[calleeLocalIdx]
		if len(callee.BodyBytes) == 0 || len(callee.BodyBytes) > 384 || ((callerTiny || callerSelfRec) && len(callee.BodyBytes) > 96) {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		calleeFT, ok := m.LocalFuncType(calleeLocalIdx)
		if !ok || len(calleeFT.Params) > 6 || len(calleeFT.Results) > 1 {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		cInsts, ok := decodeSRInstsInto(callee.BodyBytes, nil)
		if !ok || len(cInsts) < 2 || len(cInsts) > 120 || cInsts[len(cInsts)-1].op != 0x0b {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		// Verify declared locals (scalars and nullable/non-nullable refs, no v128).
		var declTypes []wasm.ValType
		declOK := true
		calleeTypeIdx := m.FuncTypes[calleeLocalIdx].Index
		for _, run := range callee.Locals.Runs {
			rt := resolveRecValType(m, calleeTypeIdx, run.Type)
			if rt == wasm.V128 {
				declOK = false
				break
			}
			for k := uint32(0); k < run.Count; k++ {
				declTypes = append(declTypes, rt)
			}
		}
		if !declOK || len(declTypes) > 8 || len(calleeFT.Params)+len(declTypes) > 12 {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		// Check params have no v128.
		for _, pt := range calleeFT.Params {
			if pt == wasm.V128 {
				declOK = false
				break
			}
		}
		if !declOK {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}

		// Scan callee body: allow block/loop/if/else/br/br_if/return and cold
		// terminating `call $panic; unreachable`; reject other calls/EH/br_table/br_on_*.
		eligible := true
		needBlock := false
		ctrlDepth := 0
		ifDepth := 0
		guardedCalls := 0
		callRefs := 0
		tinyGuardedEligible := len(callee.BodyBytes) <= 96 && len(cInsts) <= 36
		tinyCallRefEligible := len(callee.BodyBytes) <= 128 && len(cInsts) <= 40
		for ck, ci := range cInsts[:len(cInsts)-1] {
			switch ci.op {
			case 0x02, 0x03:
				ctrlDepth++
			case 0x04:
				ctrlDepth++
				ifDepth++
			case 0x0b:
				if ctrlDepth == 0 {
					eligible = false
				} else {
					ctrlDepth--
					if ifDepth > ctrlDepth {
						ifDepth = ctrlDepth
					}
				}
			case 0x10: // direct call: allow cold terminating `call $panic; unreachable` or 1 guarded call in tiny helpers
				isPanic := ck+1 < len(cInsts) && cInsts[ck+1].op == 0x00
				if ci.imm1 == ins.imm1 || ci.imm1 == selfIdx {
					eligible = false
				} else if isPanic {
					// cold terminating panic call
				} else if tinyGuardedEligible && ifDepth > 0 && guardedCalls == 0 {
					guardedCalls++
				} else {
					eligible = false
				}
			case 0x14: // call_ref: allow at most 1 in tiny higher-order helpers (e.g. Result::bind, Option::map)
				if tinyCallRefEligible && callRefs == 0 {
					callRefs++
				} else {
					eligible = false
				}
			case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x11, 0x12, 0x13, 0x15, 0x18, 0x19, 0x1f, 0xd5, 0xd6:
				eligible = false
			case 0x0f: // return
				needBlock = true
			case 0x0c, 0x0d: // br, br_if
				if int(ci.imm1) == ctrlDepth {
					needBlock = true
				} else if int(ci.imm1) > ctrlDepth {
					eligible = false
				}
			case 0xfb:
				if ci.sub == 24 || ci.sub == 25 { // br_on_cast / br_on_cast_fail
					eligible = false
				}
			}
			if !eligible {
				break
			}
		}
		if ctrlDepth != 0 {
			eligible = false
		}
		if (guardedCalls > 0 || callRefs > 0) && (len(callee.BodyBytes) > 256 || len(cInsts) > 80) {
			eligible = false
		}
		blockBT := []byte{0x40}
		if eligible && needBlock && len(calleeFT.Results) == 1 {
			resVT := resolveRecValType(m, calleeTypeIdx, calleeFT.Results[0])
			if bt, ok := singleByteResultBT(resVT); ok {
				blockBT = []byte{bt}
			} else if resVT.Kind() == wasm.ValRef && resVT.Ref().Heap().Kind() == wasm.HeapTypeIndex && !resVT.Ref().Exact() {
				lead := byte(0x64)
				if resVT.Ref().Nullable() {
					lead = 0x63
				}
				var enc [8]byte
				n := 0
				enc[n] = lead
				n++
				v := int64(resVT.Ref().Heap().Type().Index)
				for {
					b := byte(v & 0x7f)
					v >>= 7
					if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
						enc[n] = b
						n++
						break
					}
					enc[n] = b | 0x80
					n++
				}
				blockBT = append([]byte(nil), enc[:n]...)
			} else {
				eligible = false
			}
		}
		if cands == nil {
			cands = make(map[uint32]*helperCand, 4)
		}
		if !eligible || (inlinedSites >= 12 && !(inlinedSites < 24 && len(callee.BodyBytes) <= 64)) || addedBytes+len(callee.BodyBytes) > 3072 {
			cands[ins.imm1] = nil
			continue
		}

		// Detect declared locals unconditionally written in entry straight-line block
		// before any read or control-flow op (skip dead zero-init).
		var declSkipInit uint64
		var declSeenRead uint64
		nP := uint32(len(calleeFT.Params))
		for _, ci := range cInsts[:len(cInsts)-1] {
			if ci.op == 0x02 || ci.op == 0x03 || ci.op == 0x04 || ci.op == 0x05 ||
				ci.op == 0x0b || ci.op == 0x0c || ci.op == 0x0d || ci.op == 0x0e || ci.op == 0x0f {
				break
			}
			if ci.op == 0x20 && ci.imm1 >= nP {
				di := ci.imm1 - nP
				if di < 64 {
					declSeenRead |= 1 << di
				}
			} else if (ci.op == 0x21 || ci.op == 0x22) && ci.imm1 >= nP {
				di := ci.imm1 - nP
				if di < 64 && declSeenRead&(1<<di) == 0 {
					declSkipInit |= 1 << di
				}
			}
		}

		base := nextLocal
		var nnMask uint64
		for pIdx, pt := range calleeFT.Params {
			pt = resolveRecValType(m, calleeTypeIdx, pt)
			locType := pt
			if pt.Kind() == wasm.ValRef && !pt.Ref().Nullable() {
				locType = wasm.RefVal(wasm.Ref(true, pt.Ref().Heap(), pt.Ref().Exact()))
				if pIdx < 64 {
					nnMask |= 1 << uint(pIdx)
				}
			}
			addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: locType})
			nextLocal++
		}
		for di, dt := range declTypes {
			locType := dt
			if dt.Kind() == wasm.ValRef && !dt.Ref().Nullable() {
				locType = wasm.RefVal(wasm.Ref(true, dt.Ref().Heap(), dt.Ref().Exact()))
				if int(nP)+di < 64 {
					nnMask |= 1 << uint(int(nP)+di)
				}
				if di < 64 {
					declSkipInit |= 1 << uint(di)
				}
			}
			declTypes[di] = locType
			addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: locType})
			nextLocal++
		}
		cands[ins.imm1] = &helperCand{
			ft:           calleeFT,
			body:         callee.BodyBytes,
			insts:        cInsts[:len(cInsts)-1],
			baseLocal:    base,
			nonNullMsk:   nnMask,
			declTypes:    declTypes,
			declSkipInit: declSkipInit,
			needBlock:    needBlock,
			blockBT:      blockBT,
		}
		inlinedSites++
		addedBytes += len(callee.BodyBytes)
	}

	if inlinedSites == 0 {
		return fn, false
	}

	out := make([]byte, 0, len(fn.BodyBytes)+addedBytes+inlinedSites*16)
	sitesLeft := 24
	bytesLeft := 3072
	for _, ins := range insts {
		if ins.op == 0x10 && sitesLeft > 0 {
			if c := cands[ins.imm1]; c != nil && len(c.body) <= bytesLeft {
				sitesLeft--
				bytesLeft -= len(c.body)
				// Pop arguments into callee parameter locals in reverse order.
				for p := len(c.ft.Params) - 1; p >= 0; p-- {
					out = append(out, 0x21)
					out = appendULEB32(out, c.baseLocal+uint32(p))
				}
				// Default-initialize callee declared locals for fresh call-frame semantics.
				for di, dt := range c.declTypes {
					if di < 64 && c.declSkipInit&(1<<uint(di)) != 0 {
						continue
					}
					out = appendDefaultValue(out, dt)
					out = append(out, 0x21)
					out = appendULEB32(out, c.baseLocal+uint32(len(c.ft.Params)+di))
				}
				if c.needBlock {
					out = append(out, 0x02)
					out = append(out, c.blockBT...)
				}
				depth := 0
				for _, ci := range c.insts {
					switch ci.op {
					case 0x02, 0x03, 0x04:
						depth++
						out = append(out, c.body[ci.start:ci.end]...)
					case 0x0b:
						depth--
						out = append(out, 0x0b)
					case 0x0f: // return -> br depth (to wrapping block)
						out = append(out, 0x0c)
						out = appendULEB32(out, uint32(depth))
					case 0x20, 0x21, 0x22:
						out = append(out, ci.op)
						out = appendULEB32(out, c.baseLocal+ci.imm1)
						if (ci.op == 0x20 || ci.op == 0x22) && ci.imm1 < 64 && c.nonNullMsk&(1<<ci.imm1) != 0 {
							out = append(out, 0xd4) // ref.as_non_null
						}
					default:
						out = append(out, c.body[ci.start:ci.end]...)
					}
				}
				if c.needBlock {
					out = append(out, 0x0b)
				}
				continue
			}
		}
		out = append(out, fn.BodyBytes[ins.start:ins.end]...)
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// fuseShortCircuitAndIfFunc simplifies short-circuit `&&` control patterns
// emitted by MoonBit / wasm-opt for `while (A && B)` and `if (A && B)`:
//
//	Pattern 1:
//	  if (result i32) <B> else i32.const 0 end
//	  if (void) <body> end
//	->
//	  if (void) <B> if (void) <body_shifted> end end
//
//	Pattern 2:
//	  if (result i32) <B> else i32.const 0 end
//	  br_if $d   (when target frame $d has void branch arity)
//	->
//	  if (void) <B> br_if ($d+1) end
//
// This eliminates materializing the intermediate boolean (cset/mov #0/cbz) and
// removes two branches per iteration in hot short-circuit loops.
func fuseShortCircuitAndIfFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 7 {
		return fn, false
	}
	body := fn.BodyBytes

	// Quick pre-scan: bail in O(N) if there is no `if (result i32)` (0x04 0x7f).
	hasIfI32 := false
	for _, in := range insts {
		if in.op == 0x04 && in.end == in.start+2 && body[in.start+1] == 0x7f {
			hasIfI32 = true
			break
		}
	}
	if !hasIfI32 {
		return fn, false
	}

	// Track whether each enclosing control frame has void branch arity (for Pattern 2).
	// Frame 0 is the function body (not void-branch-checked here; mark false conservatively).
	frameVoidBranch := make([]bool, 1, 16)
	frameVoidBranch[0] = false

	// Helper: find matching `else` (at depth 0, or -1) and matching `end` for block/if at startIdx.
	findIfBounds := func(startIdx int) (elseIdx, endIdx int, ok bool) {
		depth := 0
		elseIdx = -1
		for k := startIdx + 1; k < len(insts); k++ {
			switch insts[k].op {
			case 0x02, 0x03, 0x04:
				depth++
			case 0x06, 0x1f: // try / try_table: decline
				return -1, -1, false
			case 0x05:
				if depth == 0 {
					elseIdx = k
				}
			case 0x0b:
				if depth == 0 {
					return elseIdx, k, true
				}
				depth--
			}
		}
		return -1, -1, false
	}

	// Check that `<B>` (insts[bStart:bEnd]) has no branch targeting the `if (result i32)`
	// frame itself (depth == relDepth) and no try/try_table/br_on_cast.
	validateB := func(bStart, bEnd int) bool {
		relDepth := 0
		for k := bStart; k < bEnd; k++ {
			in := insts[k]
			switch in.op {
			case 0x02, 0x03, 0x04:
				relDepth++
			case 0x06, 0x1f:
				return false
			case 0x0b:
				relDepth--
			case 0x0c, 0x0d, 0xd5, 0xd6:
				if int(in.imm1) == relDepth {
					return false
				}
			case 0x0e: // br_table: check all targets
				r := wasm.ReaderFrom(body[in.start+1 : in.end])
				cnt, err := r.U32()
				if err != nil {
					return false
				}
				for j := uint32(0); j <= cnt; j++ {
					lbl, err := r.U32()
					if err != nil || int(lbl) == relDepth {
						return false
					}
				}
			case 0xfb:
				if in.sub == 24 || in.sub == 25 { // br_on_cast / br_on_cast_fail
					return false
				}
			}
		}
		return relDepth == 0
	}

	// Check that `<body>` (insts[bodyStart:bodyEnd]) has no try/try_table/br_on_cast
	// so all branch immediates can be shifted cleanly.
	validateBody := func(bodyStart, bodyEnd int) bool {
		for k := bodyStart; k < bodyEnd; k++ {
			in := insts[k]
			if in.op == 0x06 || in.op == 0x1f {
				return false
			}
			if in.op == 0xfb && (in.sub == 24 || in.sub == 25) {
				return false
			}
		}
		return true
	}

	// Emit `<body>` shifting any branch targeting depth > relDepth by +1.
	emitShiftedBody := func(dst []byte, bodyStart, bodyEnd int) []byte {
		relDepth := 0
		for k := bodyStart; k < bodyEnd; k++ {
			in := insts[k]
			switch in.op {
			case 0x02, 0x03, 0x04:
				relDepth++
				dst = append(dst, body[in.start:in.end]...)
			case 0x0b:
				relDepth--
				dst = append(dst, 0x0b)
			case 0x0c, 0x0d, 0xd5, 0xd6:
				if int(in.imm1) > relDepth {
					dst = append(dst, in.op)
					dst = appendULEB32(dst, in.imm1+1)
				} else {
					dst = append(dst, body[in.start:in.end]...)
				}
			case 0x0e: // br_table
				r := wasm.ReaderFrom(body[in.start+1 : in.end])
				cnt, err := r.U32()
				if err != nil {
					dst = append(dst, body[in.start:in.end]...)
					continue
				}
				dst = append(dst, 0x0e)
				dst = appendULEB32(dst, cnt)
				for j := uint32(0); j <= cnt; j++ {
					lbl, _ := r.U32()
					if int(lbl) > relDepth {
						lbl++
					}
					dst = appendULEB32(dst, lbl)
				}
			default:
				dst = append(dst, body[in.start:in.end]...)
			}
		}
		return dst
	}

	var out []byte
	changed := false
	for i := 0; i < len(insts); {
		in := insts[i]
		// Check for short-circuit `&&`: `if (result i32) <B> else i32.const 0 end`
		if in.op == 0x04 && in.end == in.start+2 && body[in.start+1] == 0x7f {
			elseIdx, endIdx, ok := findIfBounds(i)
			if ok && elseIdx > i && endIdx == elseIdx+2 &&
				insts[elseIdx+1].op == 0x41 && insts[elseIdx+1].end == insts[elseIdx+1].start+2 && body[insts[elseIdx+1].start+1] == 0x00 &&
				endIdx+1 < len(insts) && validateB(i+1, elseIdx) {
				next := insts[endIdx+1]
				// Pattern 1: followed by `if (void) <body> end` (no else)
				if next.op == 0x04 && next.end == next.start+2 && body[next.start+1] == 0x40 {
					bodyElse, bodyEnd, ok2 := findIfBounds(endIdx + 1)
					if ok2 && bodyElse == -1 && validateBody(endIdx+2, bodyEnd) {
						if !changed {
							out = make([]byte, 0, len(body))
							out = append(out, body[:in.start]...)
							changed = true
						}
						// Emit: if (void) <B> if (void) <body_shifted> end end
						out = append(out, 0x04, 0x40)
						out = append(out, body[insts[i+1].start:insts[elseIdx].start]...)
						out = append(out, 0x04, 0x40)
						out = emitShiftedBody(out, endIdx+2, bodyEnd)
						out = append(out, 0x0b, 0x0b)
						i = bodyEnd + 1
						continue
					}
				}
				// Pattern 2: followed by `br_if $d` where target frame $d has void branch arity
				if next.op == 0x0d {
					d := int(next.imm1)
					targetFrameIdx := len(frameVoidBranch) - 1 - d
					if targetFrameIdx >= 0 && frameVoidBranch[targetFrameIdx] {
						if !changed {
							out = make([]byte, 0, len(body))
							out = append(out, body[:in.start]...)
							changed = true
						}
						// Emit: if (void) <B> br_if ($d+1) end
						out = append(out, 0x04, 0x40)
						out = append(out, body[insts[i+1].start:insts[elseIdx].start]...)
						out = append(out, 0x0d)
						out = appendULEB32(out, next.imm1+1)
						out = append(out, 0x0b)
						i = endIdx + 2
						continue
					}
				}
			}
			// Check for short-circuit `||`: `if (result i32) i32.const 1 else <B> end`
			if ok && elseIdx == i+2 && endIdx > elseIdx+1 &&
				insts[i+1].op == 0x41 && insts[i+1].end == insts[i+1].start+2 && body[insts[i+1].start+1] == 0x01 &&
				endIdx+1 < len(insts) && validateB(elseIdx+1, endIdx) {
				next := insts[endIdx+1]
				// Pattern 3: followed by `br_if $d` where target frame $d has void branch arity
				// -> `if (void) br ($d+1) else <B> br_if ($d+1) end`
				if next.op == 0x0d {
					d := int(next.imm1)
					targetFrameIdx := len(frameVoidBranch) - 1 - d
					if targetFrameIdx >= 0 && frameVoidBranch[targetFrameIdx] {
						if !changed {
							out = make([]byte, 0, len(body))
							out = append(out, body[:in.start]...)
							changed = true
						}
						out = append(out, 0x04, 0x40, 0x0c)
						out = appendULEB32(out, next.imm1+1)
						out = append(out, 0x05)
						out = append(out, body[insts[elseIdx+1].start:insts[endIdx].start]...)
						out = append(out, 0x0d)
						out = appendULEB32(out, next.imm1+1)
						out = append(out, 0x0b)
						i = endIdx + 2
						continue
					}
				}
				// Pattern 4: followed by a small `if (void) <body> end` (no else, <= 6 insts)
				// -> `if (void) <body> else <B> if (void) <body_shifted+1> end end`
				// The outermost `if (void)` consumes A directly, matching Wasm's block-entry stack rules.
				if next.op == 0x04 && next.end == next.start+2 && body[next.start+1] == 0x40 {
					bodyElse, bodyEnd, ok2 := findIfBounds(endIdx + 1)
					if ok2 && bodyElse == -1 && bodyEnd-(endIdx+2) <= 6 && validateBody(endIdx+2, bodyEnd) {
						if !changed {
							out = make([]byte, 0, len(body))
							out = append(out, body[:in.start]...)
							changed = true
						}
						out = append(out, 0x04, 0x40)
						out = append(out, body[insts[endIdx+2].start:insts[bodyEnd].start]...)
						out = append(out, 0x05)
						out = append(out, body[insts[elseIdx+1].start:insts[endIdx].start]...)
						out = append(out, 0x04, 0x40)
						out = emitShiftedBody(out, endIdx+2, bodyEnd)
						out = append(out, 0x0b, 0x0b)
						i = bodyEnd + 1
						continue
					}
				}
			}
		}

		// Maintain enclosing frame void-branch stack.
		switch in.op {
		case 0x02, 0x04: // block, if: branch arity is result arity (void iff blocktype == 0x40)
			frameVoidBranch = append(frameVoidBranch, in.end == in.start+2 && body[in.start+1] == 0x40)
		case 0x03: // loop: branch arity is param arity (void iff blocktype == 0x40 or single-valtype >= 0x40)
			isVoidParam := in.end == in.start+2 && body[in.start+1] >= 0x40 && body[in.start+1] < 0x80
			frameVoidBranch = append(frameVoidBranch, isVoidParam)
		case 0x06, 0x1f:
			frameVoidBranch = append(frameVoidBranch, false)
		case 0x0b:
			if len(frameVoidBranch) > 1 {
				frameVoidBranch = frameVoidBranch[:len(frameVoidBranch)-1]
			}
		}

		if changed {
			out = append(out, body[in.start:in.end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// inlineMutualTailCallFunc inlines small same-signature mutual tail-call peers:
// when function A executes `return_call B` (0x12) and B is a small 0-local
// function that executes `return_call A`, inlining B into A turns the mutual
// tail-call cycle into a direct self-tail-call that `tailRecToLoopFunc` lowers
// into a single tight register loop.
func inlineMutualTailCallFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, importedFuncs, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) == 0 || len(ft.Params) > 8 || len(ft.Results) > 1 || len(fn.Locals.Runs) != 0 {
		return fn, false
	}
	hasPeerTail := false
	for _, ins := range insts {
		if ins.op == 0x12 && ins.imm1 != selfIdx && ins.imm1 >= importedFuncs {
			hasPeerTail = true
			break
		}
	}
	if !hasPeerTail {
		return fn, false
	}

	type peerCand struct {
		body  []byte
		insts []srInst
	}
	var cands map[uint32]*peerCand
	found := false

	isTailCallPos := func(list []srInst, idx int) bool {
		if idx+1 < len(list) && list[idx+1].op == 0x0f {
			return true
		}
		for j := idx + 1; j < len(list); j++ {
			if list[j].op != 0x0b {
				return false
			}
		}
		return true
	}
	for _, ins := range insts {
		if ins.op != 0x12 || ins.imm1 == selfIdx || ins.imm1 < importedFuncs {
			continue
		}
		if cands != nil {
			if _, seen := cands[ins.imm1]; seen {
				continue
			}
		} else {
			cands = make(map[uint32]*peerCand, 2)
		}
		peerLocal := int(ins.imm1 - importedFuncs)
		if peerLocal < 0 || peerLocal >= len(m.Code) {
			cands[ins.imm1] = nil
			continue
		}
		peerFT, ok := m.LocalFuncType(peerLocal)
		if !ok || len(peerFT.Params) != len(ft.Params) || len(peerFT.Results) != len(ft.Results) {
			cands[ins.imm1] = nil
			continue
		}
		sameSig := true
		for p := range ft.Params {
			if !wasm.EqualValType(ft.Params[p], peerFT.Params[p]) {
				sameSig = false
				break
			}
		}
		for r := range ft.Results {
			if !wasm.EqualValType(ft.Results[r], peerFT.Results[r]) {
				sameSig = false
				break
			}
		}
		if !sameSig {
			cands[ins.imm1] = nil
			continue
		}
		peer := m.Code[peerLocal]
		if len(peer.Locals.Runs) != 0 || len(peer.BodyBytes) == 0 || len(peer.BodyBytes) > 96 {
			cands[ins.imm1] = nil
			continue
		}
		pInsts, ok := decodeSRInstsInto(peer.BodyBytes, nil)
		if !ok || len(pInsts) < 2 || len(pInsts) > 32 || pInsts[len(pInsts)-1].op != 0x0b {
			cands[ins.imm1] = nil
			continue
		}
		// Require peer to call back to selfIdx via return_call and have no loops/EH/br_table/outer branches.
		callsBack := false
		eligible := true
		depth := 0
		for pk, pi := range pInsts[:len(pInsts)-1] {
			switch pi.op {
			case 0x02, 0x04:
				depth++
			case 0x03, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x1f:
				eligible = false
			case 0x0b:
				if depth == 0 {
					eligible = false
				} else {
					depth--
				}
			case 0x0c, 0x0d, 0xd5, 0xd6:
				if int(pi.imm1) >= depth {
					eligible = false
				}
			case 0xfb:
				if pi.sub == 24 || pi.sub == 25 { // br_on_cast / br_on_cast_fail
					eligible = false
				}
			case 0x12:
				if pi.imm1 == selfIdx {
					callsBack = true
				}
			case 0x10:
				if pi.imm1 == selfIdx {
					// Check if genuine tail-position call in peer (followed by return or
					// an unbroken chain of `end` opcodes to the end of the peer function).
					if isTailCallPos(pInsts, pk) {
						callsBack = true
					}
				}
			}
			if !eligible {
				break
			}
		}
		if !eligible || !callsBack || depth != 0 {
			cands[ins.imm1] = nil
			continue
		}
		cands[ins.imm1] = &peerCand{body: peer.BodyBytes, insts: pInsts[:len(pInsts)-1]}
		found = true
	}
	if !found {
		return fn, false
	}

	out := make([]byte, 0, len(fn.BodyBytes)+64)
	for _, ins := range insts {
		if ins.op == 0x12 {
			if c := cands[ins.imm1]; c != nil {
				for p := len(ft.Params) - 1; p >= 0; p-- {
					out = append(out, 0x21)
					out = appendULEB32(out, uint32(p))
				}
				for pk, pi := range c.insts {
					if pi.op == 0x10 && pi.imm1 == selfIdx && isTailCallPos(c.insts, pk) {
						out = append(out, 0x12)
						out = appendULEB32(out, selfIdx)
					} else {
						out = append(out, c.body[pi.start:pi.end]...)
					}
				}
				out = append(out, 0x0f) // return after peer body falls through
				continue
			}
		}
		out = append(out, fn.BodyBytes[ins.start:ins.end]...)
	}
	fn.BodyBytes = out
	return fn, true
}

// hoistLoopInvariantStructGetFunc performs loop-invariant code motion (LICM)
// for `local.get $L; struct.get* $T $F` inside call-free loops (and immutable
// struct fields inside any loop).
//
// In MoonBit, `Array[T]` is a 2-field WasmGC struct `{buf: FixedArray[T], len: i32}`.
// Hoisting `arr.buf` and `arr.len` into locals outside the loop eliminates
// repeated struct loads AND unlocks Railshot's `tryHoistV6LoopArray` (which
// hoists the backing array's raw payload pointer + length + BCE into registers).
func hoistLoopInvariantStructGetFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 8 || len(m.Types) == 0 {
		return fn, false
	}
	body := fn.BodyBytes
	// Require at least one loop and one 0xfb instruction.
	hasLoop, hasFB := false, false
	for _, in := range insts {
		if in.op == 0x03 {
			hasLoop = true
		} else if in.op == 0xfb {
			hasFB = true
		}
	}
	if !hasLoop || !hasFB {
		return fn, false
	}

	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	if nextLocal >= 56 {
		return fn, false // stay within arm64 64-local fast bitmask
	}
	// Track which locals have non-nullable reference types (can never trap on null).
	var nonNullRefLocal [64]bool
	{
		li := 0
		for _, pt := range ft.Params {
			if li < 64 && pt.Kind() == wasm.ValRef && !pt.Ref().Nullable() {
				nonNullRefLocal[li] = true
			}
			li++
		}
		for _, run := range fn.Locals.Runs {
			isNN := run.Type.Kind() == wasm.ValRef && !run.Type.Ref().Nullable()
			for c := uint32(0); c < run.Count; c++ {
				if li < 64 && isNN {
					nonNullRefLocal[li] = true
				}
				li++
			}
		}
	}

	type hoistKey struct {
		localIdx     uint32
		typeIdx      uint32
		fieldIdx     uint32
		sub          uint32 // 2=struct.get, 3=struct.get_s, 4=struct.get_u
		hasAsNonNull bool   // true if matched `local.get $L; ref.as_non_null; struct.get*`
	}
	type hoistItem struct {
		key        hoistKey
		hoistLoc   uint32
		wasNonNull bool
	}
	type loopPlan struct {
		loopIdx int
		endIdx  int
		items   []hoistItem
	}

	var plans []loopPlan
	var addedRuns []wasm.LocalRun

	// Scan outermost-to-innermost loops (skip nested loops inside an already-planned loop
	// to keep single-pass rewriting simple; multiple passes handle nesting cleanly).
	for i := 0; i < len(insts); i++ {
		if insts[i].op != 0x03 {
			continue
		}
		// Only hoist on parameterless loops (blocktype 0x40 or single-valtype 0x70..0x7f).
		if insts[i].end != insts[i].start+2 || body[insts[i].start+1] < 0x40 || body[insts[i].start+1] >= 0x80 {
			continue
		}
		// Find matching `end` of this loop.
		depth := 0
		endIdx := -1
		hasCall := false
		hasEH := false
		hasInnerLoop := false
		var writtenLocals [64]bool
		type typeFieldPair struct {
			typeIdx  uint32
			fieldIdx uint32
		}
		var writtenTF [16]typeFieldPair
		writtenTFN := 0
		writtenTFOverflow := false
		var derefAtEntry [64]bool // localIdx dereferenced unconditionally at depth 0 before any branch
		seenBranchAt0 := false

		for k := i + 1; k < len(insts); k++ {
			in := insts[k]
			switch in.op {
			case 0x02, 0x03, 0x04:
				if in.op == 0x03 {
					hasInnerLoop = true
				}
				if depth == 0 {
					seenBranchAt0 = true
				}
				depth++
			case 0x06, 0x1f:
				hasEH = true
				if depth == 0 {
					seenBranchAt0 = true
				}
			case 0x0b:
				if depth == 0 {
					endIdx = k
					goto loopScanned
				}
				depth--
			case 0x0c, 0x0d, 0x0e, 0x0f, 0xd5, 0xd6:
				if depth == 0 {
					seenBranchAt0 = true
				}
			case 0x10:
				// A direct call immediately followed by `unreachable` (0x00) is a cold
				// terminating trap path (e.g. MoonBit's bounds-check `call $panic; unreachable`)
				// that can never return to the loop.
				if k+1 < len(insts) && insts[k+1].op == 0x00 {
					if depth == 0 {
						seenBranchAt0 = true
					}
				} else {
					hasCall = true
					if depth == 0 {
						seenBranchAt0 = true
					}
				}
			case 0x11, 0x12, 0x13, 0x14, 0x15:
				hasCall = true
				if depth == 0 {
					seenBranchAt0 = true
				}
			case 0x21, 0x22: // local.set / local.tee
				if in.imm1 < 64 {
					writtenLocals[in.imm1] = true
				}
			case 0xfb:
				switch in.sub {
				case 2, 3, 4: // struct.get / get_s / get_u
					if depth == 0 && !seenBranchAt0 {
						if k > i+1 && insts[k-1].op == 0x20 && insts[k-1].imm1 < 64 {
							derefAtEntry[insts[k-1].imm1] = true
						} else if k > i+2 && insts[k-1].op == 0xd4 && insts[k-2].op == 0x20 && insts[k-2].imm1 < 64 {
							derefAtEntry[insts[k-2].imm1] = true
						}
					}
				case 5: // struct.set
					if depth == 0 {
						seenBranchAt0 = true
					}
					if !writtenTFOverflow {
						dup := false
						for wi := 0; wi < writtenTFN; wi++ {
							if writtenTF[wi].typeIdx == in.imm1 && writtenTF[wi].fieldIdx == in.imm2 {
								dup = true
								break
							}
						}
						if !dup {
							if writtenTFN < len(writtenTF) {
								writtenTF[writtenTFN] = typeFieldPair{typeIdx: in.imm1, fieldIdx: in.imm2}
								writtenTFN++
							} else {
								writtenTFOverflow = true
							}
						}
					}
				default:
					if depth == 0 {
						seenBranchAt0 = true
					}
				}
			default:
				if depth == 0 && !seenBranchAt0 {
					// Only pure, non-trapping, side-effect-free ops may precede a
					// derefAtEntry proof. Any store, trap (div/rem/trunc/unreachable/
					// memory/table/array), or global write stops derefAtEntry so a
					// hoisted struct.get never reorders a null trap before an earlier
					// side effect or distinct trap.
					op := in.op
					pure := op == 0x01 || op == 0x1a || op == 0x1b || op == 0x1c ||
						op == 0x20 || op == 0x23 ||
						(op >= 0x41 && op <= 0x6c) ||
						(op >= 0x71 && op <= 0x7e) ||
						(op >= 0x83 && op <= 0xa7) ||
						(op >= 0xb2 && op <= 0xc4) ||
						op == 0xd0 || op == 0xd1 || op == 0xd2 || op == 0xd3 ||
						(op == 0xd4 && k+1 < len(insts) && insts[k+1].op == 0xfb && (insts[k+1].sub == 2 || insts[k+1].sub == 3 || insts[k+1].sub == 4))
					if !pure {
						seenBranchAt0 = true
					}
				}
			}
		}
	loopScanned:
		if endIdx < 0 || hasEH || hasInnerLoop {
			continue
		}

		// Collect candidate invariant `local.get $L; [ref.as_non_null;] struct.get* $T $F` inside this loop.
		// Track occurrence count and nested-loop presence so we don't bloat locals
		// (causing register spills in high-local loops) for single-use scalar fields.
		type candInfo struct {
			key         hoistKey
			defVT       wasm.ValType
			wasNonNull  bool
			isRef       bool
			count       int
			inInnerLoop bool
		}
		var cands []candInfo
		innerLoopDepth := 0
		for k := i + 1; k < endIdx; k++ {
			in := insts[k]
			if in.op == 0x03 {
				innerLoopDepth++
				continue
			} else if in.op == 0x0b && innerLoopDepth > 0 {
				// Conservative: track only loop depth approximately? Better: track exact loop stack.
				innerLoopDepth--
				continue
			}
			if k < i+2 || in.op != 0xfb || (in.sub != 2 && in.sub != 3 && in.sub != 4) {
				continue
			}
			var loc uint32
			hasAsNonNull := false
			if insts[k-1].op == 0x20 && insts[k-1].imm1 < 64 {
				loc = insts[k-1].imm1
			} else if k >= i+3 && insts[k-1].op == 0xd4 && insts[k-2].op == 0x20 && insts[k-2].imm1 < 64 {
				loc = insts[k-2].imm1
				hasAsNonNull = true
			} else {
				continue
			}
			if writtenLocals[loc] || (!derefAtEntry[loc] && !nonNullRefLocal[loc]) {
				continue
			}
			tidx, fidx := in.imm1, in.imm2
			st, ok := m.TypeSubType(tidx)
			if !ok || st.Comp.Kind != wasm.CompStruct || int(fidx) >= len(st.Comp.Fields) {
				continue
			}
			fld := st.Comp.Fields[fidx]
			if fld.Mut() != 0 {
				if hasCall || writtenTFOverflow {
					continue
				}
				aliased := false
				for wi := 0; wi < writtenTFN; wi++ {
					wf := writtenTF[wi]
					if wf.fieldIdx != fidx {
						continue
					}
					if wf.typeIdx == tidx {
						aliased = true
						break
					}
					// In WasmGC, two final struct types can still alias if they are
					// iso-recursively structurally identical (e.g. duplicate types).
					wst, wok := m.TypeSubType(wf.typeIdx)
					if !wok || !st.Final || !wst.Final {
						aliased = true
						break
					}
					k1, ok1 := m.StructuralTypeKeyChecked(tidx)
					k2, ok2 := m.StructuralTypeKeyChecked(wf.typeIdx)
					if !ok1 || !ok2 || k1 == k2 {
						aliased = true
						break
					}
				}
				if aliased {
					continue
				}
			}
			// Determine result ValType of struct.get*
			var resVT wasm.ValType
			if fld.Storage().Packed() {
				resVT = wasm.I32
			} else {
				resVT = resolveRecValType(m, tidx, fld.Storage().Val())
			}
			defVT, wasNonNull, ok := toDefaultableSRValType(resVT)
			if !ok {
				continue
			}
			key := hoistKey{localIdx: loc, typeIdx: tidx, fieldIdx: fidx, sub: in.sub, hasAsNonNull: hasAsNonNull}
			foundIdx := -1
			for idx := range cands {
				if cands[idx].key == key {
					foundIdx = idx
					break
				}
			}
			if foundIdx >= 0 {
				cands[foundIdx].count++
				if innerLoopDepth > 0 {
					cands[foundIdx].inInnerLoop = true
				}
			} else {
				cands = append(cands, candInfo{
					key:         key,
					defVT:       defVT,
					wasNonNull:  wasNonNull,
					isRef:       resVT.Kind() == wasm.ValRef,
					count:       1,
					inInnerLoop: innerLoopDepth > 0,
				})
			}
		}
		maxItems := 6
		if nextLocal >= 12 {
			maxItems = 4
		}
		var items []hoistItem
		for _, c := range cands {
			// Hoist ref fields (unlocks array hoisting), multi-use fields, or
			// any field when the function has plenty of free registers.
			if !c.isRef && c.count < 2 && !c.inInnerLoop && nextLocal >= 14 {
				continue
			}
			if len(items) >= maxItems || nextLocal >= 60 {
				break
			}
			hLoc := nextLocal
			nextLocal++
			addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: c.defVT})
			items = append(items, hoistItem{key: c.key, hoistLoc: hLoc, wasNonNull: c.wasNonNull})
		}
		if len(items) > 0 {
			plans = append(plans, loopPlan{loopIdx: i, endIdx: endIdx, items: items})
			i = endIdx // skip nested loops in this pass
		}
	}

	if len(plans) == 0 {
		return fn, false
	}

	out := make([]byte, 0, len(body)+len(plans)*24)
	planPos := 0
	for i := 0; i < len(insts); {
		if planPos < len(plans) && i == plans[planPos].loopIdx {
			p := plans[planPos]
			planPos++
			// Emit hoisted loads right before `loop`:
			//   local.get $L; [ref.as_non_null;] struct.get* $T $F; local.set $H
			for _, it := range p.items {
				out = append(out, 0x20)
				out = appendULEB32(out, it.key.localIdx)
				if it.key.hasAsNonNull {
					out = append(out, 0xd4)
				}
				out = append(out, 0xfb)
				out = appendULEB32(out, it.key.sub)
				out = appendULEB32(out, it.key.typeIdx)
				out = appendULEB32(out, it.key.fieldIdx)
				out = append(out, 0x21)
				out = appendULEB32(out, it.hoistLoc)
			}
			// Emit loop header
			out = append(out, body[insts[i].start:insts[i].end]...)
			i++
			// Rewrite loop body [loopIdx+1 .. endIdx]
			for i <= p.endIdx {
				if i+1 < p.endIdx && insts[i].op == 0x20 {
					var key hoistKey
					step := 0
					if insts[i+1].op == 0xfb && (insts[i+1].sub == 2 || insts[i+1].sub == 3 || insts[i+1].sub == 4) {
						key = hoistKey{
							localIdx: insts[i].imm1,
							typeIdx:  insts[i+1].imm1,
							fieldIdx: insts[i+1].imm2,
							sub:      insts[i+1].sub,
						}
						step = 2
					} else if i+2 < p.endIdx && insts[i+1].op == 0xd4 && insts[i+2].op == 0xfb &&
						(insts[i+2].sub == 2 || insts[i+2].sub == 3 || insts[i+2].sub == 4) {
						key = hoistKey{
							localIdx:     insts[i].imm1,
							typeIdx:      insts[i+2].imm1,
							fieldIdx:     insts[i+2].imm2,
							sub:          insts[i+2].sub,
							hasAsNonNull: true,
						}
						step = 3
					}
					if step > 0 {
						matched := -1
						for idx, it := range p.items {
							if it.key == key {
								matched = idx
								break
							}
						}
						if matched >= 0 {
							it := p.items[matched]
							out = append(out, 0x20)
							out = appendULEB32(out, it.hoistLoc)
							if it.wasNonNull {
								out = append(out, 0xd4) // ref.as_non_null
							}
							i += step
							continue
						}
					}
				}
				out = append(out, body[insts[i].start:insts[i].end]...)
				i++
			}
			continue
		}
		out = append(out, body[insts[i].start:insts[i].end]...)
		i++
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// elideExternAnyRoundtripFunc eliminates dead `extern.convert_any; local.set $E;
// local.get $E; any.convert_extern` round-trips when $E is only ever read by
// that immediate `any.convert_extern` (and also direct `extern.convert_any;
// any.convert_extern` pairs). By WasmGC spec, any.convert_extern(extern.convert_any(x))
// is an exact identity for all anyref values.
func elideExternAnyRoundtripFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 2 {
		return fn, false
	}
	hasConvert := false
	for _, in := range insts {
		if in.op == 0xfb && (in.sub == 26 || in.sub == 27) {
			hasConvert = true
			break
		}
	}
	if !hasConvert {
		return fn, false
	}
	// Count local.get reads for locals < 64.
	var getCount [64]int
	var setCount [64]int
	for _, in := range insts {
		if in.op == 0x20 && in.imm1 < 64 {
			getCount[in.imm1]++
		} else if (in.op == 0x21 || in.op == 0x22) && in.imm1 < 64 {
			setCount[in.imm1]++
		}
	}
	// Verify every read of local $E is preceded by `extern.convert_any; local.set $E`
	// and followed by `any.convert_extern`.
	var roundtripPairs [64]int
	for i := 0; i+3 < len(insts); i++ {
		if insts[i].op == 0xfb && insts[i].sub == 27 &&
			insts[i+1].op == 0x21 && insts[i+1].imm1 < 64 &&
			insts[i+2].op == 0x20 && insts[i+2].imm1 == insts[i+1].imm1 &&
			insts[i+3].op == 0xfb && insts[i+3].sub == 26 {
			roundtripPairs[insts[i+1].imm1]++
		}
	}
	var deadLocal [64]bool
	for loc := 0; loc < 64; loc++ {
		if roundtripPairs[loc] > 0 && roundtripPairs[loc] == getCount[loc] && roundtripPairs[loc] == setCount[loc] {
			deadLocal[loc] = true
		}
	}

	body := fn.BodyBytes
	var out []byte
	changed := false
	for i := 0; i < len(insts); {
		// Direct pair: extern.convert_any; any.convert_extern -> no-op
		if i+1 < len(insts) && insts[i].op == 0xfb && insts[i].sub == 27 &&
			insts[i+1].op == 0xfb && insts[i+1].sub == 26 {
			if !changed {
				out = make([]byte, 0, len(body))
				out = append(out, body[:insts[i].start]...)
				changed = true
			}
			i += 2
			continue
		}
		// 4-op dead-local roundtrip: extern.convert_any; local.set $E; local.get $E; any.convert_extern -> no-op
		if i+3 < len(insts) && insts[i].op == 0xfb && insts[i].sub == 27 &&
			insts[i+1].op == 0x21 && insts[i+1].imm1 < 64 && deadLocal[insts[i+1].imm1] &&
			insts[i+2].op == 0x20 && insts[i+2].imm1 == insts[i+1].imm1 &&
			insts[i+3].op == 0xfb && insts[i+3].sub == 26 {
			if !changed {
				out = make([]byte, 0, len(body))
				out = append(out, body[:insts[i].start]...)
				changed = true
			}
			i += 4
			continue
		}
		if changed {
			out = append(out, body[insts[i].start:insts[i].end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// sinkArraySetOperandsFunc rewrites:
//
//	local.get $A; local.get $I; <if (result T) ... end>; array.set $Arr
//
// into:
//
//	<if (result T) ... end>; local.set $tmp; local.get $A; local.get $I; local.get $tmp; array.set $Arr
//
// when the `if` block does not modify $A or $I and has no calls/EH/outer-branches.
// This eliminates operand-stack spills of $A and $I across the `if` AND lets
// Railshot's v6ArraySetPreFlushShortcut see $A and $I as direct locals (unlocking
// hoisted array base/len and BCE).
func sinkArraySetOperandsFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 6 {
		return fn, false
	}
	body := fn.BodyBytes
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	if nextLocal >= 60 {
		return fn, false
	}
	// Map single-byte or 2-byte abstract ref blocktype to (defaultable local ValType, wasNonNull).
	parseBTValType := func(b []byte) (wasm.ValType, bool, bool) {
		if len(b) == 1 {
			switch b[0] {
			case 0x7f:
				return wasm.I32, false, true
			case 0x7e:
				return wasm.I64, false, true
			case 0x7d:
				return wasm.F32, false, true
			case 0x7c:
				return wasm.F64, false, true
			case 0x6e: // anyref
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false)), false, true
			case 0x6d: // eqref
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapEq), false)), false, true
			case 0x6f: // externref
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false)), false, true
			case 0x6b: // structref
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapStruct), false)), false, true
			case 0x6a: // arrayref
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapArray), false)), false, true
			}
			return wasm.ValType{}, false, false
		}
		if len(b) == 2 && (b[0] == 0x63 || b[0] == 0x64) {
			wasNN := b[0] == 0x64
			switch b[1] {
			case 0x6e:
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapAny), false)), wasNN, true
			case 0x6d:
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapEq), false)), wasNN, true
			case 0x6f:
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapExtern), false)), wasNN, true
			case 0x6b:
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapStruct), false)), wasNN, true
			case 0x6a:
				return wasm.RefVal(wasm.Ref(true, wasm.AbsHeap(wasm.HeapArray), false)), wasNN, true
			}
		}
		return wasm.ValType{}, false, false
	}

	var out []byte
	var addedRuns []wasm.LocalRun
	changed := false
	for i := 0; i < len(insts); {
		// Look for: local.get $A; local.get $I; <cond...>; if (result T) ... end; array.set $Arr
		// Specifically, scan forward from `if (result T)` at insts[k] where k >= i+2.
		// Even cleaner: trigger when insts[i] == local.get $A, insts[i+1] == local.get $I,
		// and find a pure single-result expression followed by `if (result T) ... end; array.set`.
		if i+5 < len(insts) && insts[i].op == 0x20 && insts[i+1].op == 0x20 && nextLocal < 60 {
			locA := insts[i].imm1
			locI := insts[i+1].imm1
			// Scan a condition sequence (up to 16 pure/read-only ops) leading to `if (result T)`,
			// tracking exact stack height so it never dips below 0 (consuming $A/$I) and ends at +1.
			ifIdx := -1
			condOK := true
			condHeight := 0
			for k := i + 2; k < len(insts) && k <= i+18; k++ {
				op := insts[k].op
				if op == 0x04 {
					if condHeight == 1 {
						ifIdx = k
					} else {
						condOK = false
					}
					break
				}
				var pops, pushes int
				switch op {
				case 0x20, 0x41, 0x42:
					pops, pushes = 0, 1
				case 0x45:
					pops, pushes = 1, 1
				case 0x22: // local.tee to a local other than locA/locI
					if insts[k].imm1 == locA || insts[k].imm1 == locI {
						condOK = false
					}
					pops, pushes = 1, 1
				case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
					0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
					pops, pushes = 2, 1
				case 0xfb:
					switch insts[k].sub {
					case 2, 3, 4, 15:
						pops, pushes = 1, 1
					case 11, 12, 13:
						pops, pushes = 2, 1
					default:
						condOK = false
					}
				default:
					condOK = false
				}
				if !condOK || condHeight < pops {
					condOK = false
					break
				}
				condHeight = condHeight - pops + pushes
			}
			if condOK && ifIdx > i+2 && insts[ifIdx].end <= insts[ifIdx].start+3 {
				if vt, wasNN, ok := parseBTValType(body[insts[ifIdx].start+1 : insts[ifIdx].end]); ok {
					// Find matching `end` of this `if`, verifying no writes to locA/locI, no calls/EH/outer-branches.
					depth := 0
					endIdx := -1
					bodyOK := true
					for k := ifIdx + 1; k < len(insts); k++ {
						in := insts[k]
						switch in.op {
						case 0x02, 0x03, 0x04:
							depth++
						case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1f:
							bodyOK = false
						case 0x0b:
							if depth == 0 {
								endIdx = k
								goto foundIfEnd
							}
							depth--
						case 0x0c, 0x0d, 0xd5, 0xd6:
							if int(in.imm1) > depth {
								bodyOK = false
							}
						case 0x21, 0x22:
							if in.imm1 == locA || in.imm1 == locI {
								bodyOK = false
							}
						}
						if !bodyOK {
							break
						}
					}
				foundIfEnd:
					if bodyOK && endIdx > ifIdx && endIdx+1 < len(insts) &&
						insts[endIdx+1].op == 0xfb && insts[endIdx+1].sub == 14 {
						if !changed {
							out = make([]byte, 0, len(body)+16)
							out = append(out, body[:insts[i].start]...)
							changed = true
						}
						tmpLoc := nextLocal
						nextLocal++
						addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: vt})
						// Emit: <cond> <if (result T) ... end>; local.set $tmp; local.get $A; local.get $I; local.get $tmp; [ref.as_non_null;] array.set
						out = append(out, body[insts[i+2].start:insts[endIdx].end]...)
						out = append(out, 0x21)
						out = appendULEB32(out, tmpLoc)
						out = append(out, 0x20)
						out = appendULEB32(out, locA)
						out = append(out, 0x20)
						out = appendULEB32(out, locI)
						out = append(out, 0x20)
						out = appendULEB32(out, tmpLoc)
						if wasNN {
							out = append(out, 0xd4)
						}
						out = append(out, body[insts[endIdx+1].start:insts[endIdx+1].end]...)
						i = endIdx + 2
						continue
					}
				}
			}
		}
		if changed {
			out = append(out, body[insts[i].start:insts[i].end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// scalarReplaceLocalBoxesFunc performs sound intra-basic-block scalar
// replacement for non-escaping locals holding either a 1-field scalar
// struct.new or a ref.i31:
//
//	struct.new $S; local.set $L; ...; local.get $L; [ref.cast[_null] $S;] struct.get $S 0
//	ref.i31;       local.set $L; ...; local.get $L; [ref.cast[_null] i31;] i31.get_{s,u}
//
// A local $L (not a param) is eligible only if it has no local.tee, no
// struct.set on any of its boxed types, and EVERY local.get $L in the entire
// function is a matched unbox dominated by a same-basic-block box+set.
func scalarReplaceLocalBoxesFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 5 {
		return fn, false
	}
	body := fn.BodyBytes
	paramCount := uint32(len(ft.Params))
	nextLocal := paramCount
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	if nextLocal == paramCount {
		return fn, false
	}

	// Quick pre-scan: must have at least one struct.new (0xfb 0) or ref.i31 (0xfb 28).
	hasCandidateOp := false
	for _, in := range insts {
		if in.op == 0xfb && (in.sub == 0 || in.sub == 28) {
			hasCandidateOp = true
			break
		}
	}
	if !hasCandidateOp {
		return fn, false
	}

	type boxDef struct {
		isI31    bool
		typeIdx  uint32 // for struct.new
		valType  wasm.ValType
		setIdx   int // index of local.set $L (box is setIdx-1)
		tmpLocal uint32
	}
	type unboxUse struct {
		defIdx  int // index into defs
		endIdx  int // inclusive end instruction index of matched unbox sequence
		i31Kind int // 0=struct.get, 1=i31.get_s, 2=i31.get_u
	}

	isBasicBlockBoundary := func(in srInst) bool {
		switch in.op {
		case 0x00, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a,
			0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15,
			0x1f, 0xd5, 0xd6:
			return true
		case 0xfb:
			return in.sub == 24 || in.sub == 25
		}
		return false
	}

	decodeRefCastHeap := func(in srInst) (int64, bool) {
		if in.op != 0xfb || (in.sub != 22 && in.sub != 23) {
			return 0, false
		}
		r := wasm.NewReader(body[in.start:in.end])
		if _, err := r.Byte(); err != nil {
			return 0, false
		}
		if _, err := r.U32(); err != nil {
			return 0, false
		}
		b, ok := r.Peek()
		if !ok || b == 0x62 { // decline exact heap type
			return 0, false
		}
		ht, err := r.S33()
		if err != nil {
			return 0, false
		}
		return ht, true
	}

	// Track per-local eligibility: disqualified if param, local.tee, or any
	// unmatched local.get in the function.
	disqualified := make(map[uint32]bool)
	activeDef := make(map[uint32]int) // local -> index into defs in current BB
	var defs []boxDef
	uses := make(map[int]unboxUse) // local.get inst index -> unboxUse
	defBySet := make(map[int]int)  // local.set inst index -> def index
	localHasUse := make(map[uint32]bool)
	mutatedStructTypes := make(map[uint32]bool)

	for _, in := range insts {
		if in.op == 0xfb && in.sub == 5 { // struct.set
			mutatedStructTypes[in.imm1] = true
		}
		if in.op == 0x22 { // local.tee
			disqualified[in.imm1] = true
		}
	}

	for i := 0; i < len(insts); i++ {
		in := insts[i]
		if isBasicBlockBoundary(in) {
			clear(activeDef)
			continue
		}
		if in.op == 0x21 { // local.set $L
			loc := in.imm1
			delete(activeDef, loc)
			if loc < paramCount || disqualified[loc] {
				continue
			}
			if i > 0 && insts[i-1].op == 0xfb {
				prev := insts[i-1]
				if prev.sub == 0 && !mutatedStructTypes[prev.imm1] {
					st, ok := m.TypeSubType(prev.imm1)
					if ok && st.Comp.Kind == wasm.CompStruct && len(st.Comp.Fields) == 1 && !moduleStructTypeMutated(m, prev.imm1) {
						fld := st.Comp.Fields[0]
						if !fld.Storage().Packed() {
							vt := fld.Storage().Val()
							if vt == wasm.I32 || vt == wasm.I64 || vt == wasm.F32 || vt == wasm.F64 {
								dIdx := len(defs)
								defs = append(defs, boxDef{
									typeIdx: prev.imm1,
									valType: vt,
									setIdx:  i,
								})
								activeDef[loc] = dIdx
								defBySet[i] = dIdx
							}
						}
					}
				} else if prev.sub == 28 { // ref.i31
					dIdx := len(defs)
					defs = append(defs, boxDef{
						isI31:   true,
						valType: wasm.I32,
						setIdx:  i,
					})
					activeDef[loc] = dIdx
					defBySet[i] = dIdx
				}
			}
			continue
		}
		if in.op == 0x20 { // local.get $L
			loc := in.imm1
			if loc < paramCount || disqualified[loc] {
				continue
			}
			dIdx, hasDef := activeDef[loc]
			if !hasDef {
				disqualified[loc] = true
				continue
			}
			d := &defs[dIdx]
			j := i + 1
			if j < len(insts) && insts[j].op == 0xfb && (insts[j].sub == 22 || insts[j].sub == 23) {
				ht, ok := decodeRefCastHeap(insts[j])
				if !ok {
					disqualified[loc] = true
					continue
				}
				if d.isI31 {
					if ht != -20 {
						disqualified[loc] = true
						continue
					}
				} else {
					if ht != int64(d.typeIdx) {
						disqualified[loc] = true
						continue
					}
				}
				j++
			}
			if j >= len(insts) || insts[j].op != 0xfb {
				disqualified[loc] = true
				continue
			}
			if d.isI31 {
				if insts[j].sub == 29 { // i31.get_s
					uses[i] = unboxUse{defIdx: dIdx, endIdx: j, i31Kind: 1}
					localHasUse[loc] = true
					i = j
					continue
				}
				if insts[j].sub == 30 { // i31.get_u
					uses[i] = unboxUse{defIdx: dIdx, endIdx: j, i31Kind: 2}
					localHasUse[loc] = true
					i = j
					continue
				}
				disqualified[loc] = true
				continue
			}
			if insts[j].sub == 2 && insts[j].imm1 == d.typeIdx && insts[j].imm2 == 0 {
				uses[i] = unboxUse{defIdx: dIdx, endIdx: j, i31Kind: 0}
				localHasUse[loc] = true
				i = j
				continue
			}
			disqualified[loc] = true
		}
	}

	// Filter to locals that are NOT disqualified and have at least one matched use.
	var addedRuns []wasm.LocalRun
	activeDefs := make([]bool, len(defs))
	anyActive := false
	for dIdx := range defs {
		loc := insts[defs[dIdx].setIdx].imm1
		if disqualified[loc] || !localHasUse[loc] {
			continue
		}
		defs[dIdx].tmpLocal = nextLocal
		nextLocal++
		addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: defs[dIdx].valType})
		activeDefs[dIdx] = true
		anyActive = true
	}
	if !anyActive {
		return fn, false
	}

	out := make([]byte, 0, len(body)+16)
	for i := 0; i < len(insts); {
		if i+1 < len(insts) {
			if dIdx, ok := defBySet[i+1]; ok && activeDefs[dIdx] {
				// Replace `struct.new $S; local.set $L` or `ref.i31; local.set $L`
				// with `local.set $tmpLocal`.
				out = append(out, 0x21)
				out = appendULEB32(out, defs[dIdx].tmpLocal)
				i += 2
				continue
			}
		}
		if u, ok := uses[i]; ok && activeDefs[u.defIdx] {
			tmp := defs[u.defIdx].tmpLocal
			out = append(out, 0x20)
			out = appendULEB32(out, tmp)
			switch u.i31Kind {
			case 1: // i31.get_s -> (x << 1) >>s 1
				out = append(out, 0x41, 0x01, 0x74, 0x41, 0x01, 0x75)
			case 2: // i31.get_u -> x & 0x7fffffff
				out = append(out, 0x41, 0xff, 0xff, 0xff, 0xff, 0x07, 0x71)
			}
			i = u.endIdx + 1
			continue
		}
		out = append(out, body[insts[i].start:insts[i].end]...)
		i++
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// computeClosedWorldUniqueCallRefTargets identifies defined function types in a
// closed-world module that have exactly one reachable first-class function
// value (via elem segments, global/table initializers, or ref.func instructions).
// For such types, any non-null value passed to call_ref/return_call_ref is
// guaranteed to be that unique function.
func computeClosedWorldUniqueCallRefTargets(m *wasm.Module) map[uint32]uint32 {
	if m == nil || len(m.Imports) != 0 || len(m.Elements) == 0 || len(m.Code) == 0 {
		return nil
	}
	// Ensure no export can inject an external funcref at runtime.
	for _, ex := range m.Exports {
		switch ex.Index.Kind {
		case wasm.ExternTable:
			return nil
		case wasm.ExternGlobal:
			if int(ex.Index.Index) < len(m.Globals) && m.Globals[ex.Index.Index].Type.Mutable {
				return nil
			}
		case wasm.ExternFunc:
			ft, ok := m.LocalFuncType(int(ex.Index.Index))
			if !ok {
				return nil
			}
			for _, p := range ft.Params {
				if p.Kind() == wasm.ValRef {
					return nil
				}
			}
		}
	}

	// Quick check: does any function body contain call_ref (0x14) or return_call_ref (0x15)?
	hasCallRef := false
	for i := range m.Code {
		b := m.Code[i].BodyBytes
		if bytes.IndexByte(b, 0x14) >= 0 || bytes.IndexByte(b, 0x15) >= 0 {
			hasCallRef = true
			break
		}
	}
	if !hasCallRef {
		return nil
	}

	// Collect all functions referenced as first-class funcrefs anywhere in m.
	refFuncs := make(map[uint32]struct{}, 8)
	var scratch []srInst
	scanExprForRefFunc := func(e wasm.Expr) bool {
		if len(e.BodyBytes) != 0 {
			if bytes.IndexByte(e.BodyBytes, 0xd2) < 0 {
				return true
			}
			insts, ok := decodeSRInstsInto(e.BodyBytes, scratch[:0])
			if !ok {
				return false
			}
			scratch = insts
			for _, in := range insts {
				if in.op == 0xd2 { // ref.func
					refFuncs[in.imm1] = struct{}{}
				}
			}
			return true
		}
		return len(e.Instrs) == 0
	}
	for _, el := range m.Elements {
		for _, fidx := range el.Kind.Funcs {
			refFuncs[uint32(fidx)] = struct{}{}
		}
		for _, ex := range el.Kind.Exprs {
			if !scanExprForRefFunc(ex) {
				return nil
			}
		}
	}
	for _, g := range m.Globals {
		if !scanExprForRefFunc(g.Init) {
			return nil
		}
	}
	for _, tb := range m.Tables {
		if tb.Init != nil && !scanExprForRefFunc(*tb.Init) {
			return nil
		}
	}
	for i := range m.Code {
		b := m.Code[i].BodyBytes
		if bytes.IndexByte(b, 0xd2) < 0 {
			continue
		}
		insts, ok := decodeSRInstsInto(b, scratch[:0])
		if !ok {
			return nil
		}
		scratch = insts
		for _, in := range insts {
			if in.op == 0xd2 {
				refFuncs[in.imm1] = struct{}{}
			}
		}
	}
	if len(refFuncs) == 0 {
		return nil
	}

	// Count total flat defined types in m and collect all CompFunc types.
	totalTypes := uint32(0)
	for i := range m.Types {
		totalTypes += uint32(len(m.Types[i].SubTypes))
	}
	// Group referenced functions by exact canonical structural type equality.
	// Non-final types with subtypes are excluded so we never devirtualize a
	// call_ref whose dynamic target could be a subtype with a different typeIdx.
	counts := make(map[uint32]int)
	unique := make(map[uint32]uint32)
	for fidx := range refFuncs {
		if int(fidx) >= len(m.FuncTypes) {
			return nil
		}
		fTypeIdx := m.FuncTypes[fidx].Index
		fst, ok := m.TypeSubType(fTypeIdx)
		if !ok || fst.Comp.Kind != wasm.CompFunc {
			return nil
		}
		fKey, fKeyOK := m.StructuralTypeKeyChecked(fTypeIdx)
		for tidx := uint32(0); tidx < totalTypes; tidx++ {
			tst, ok := m.TypeSubType(tidx)
			if !ok || tst.Comp.Kind != wasm.CompFunc {
				continue
			}
			if !tst.Final {
				if subs, _ := m.FunctionSubtypeTypeIndexes(tidx); len(subs) > 0 {
					continue
				}
			}
			match := tidx == fTypeIdx
			if !match && fKeyOK {
				if tKey, ok := m.StructuralTypeKeyChecked(tidx); ok && tKey == fKey {
					match = true
				}
			}
			if match {
				counts[tidx]++
				unique[tidx] = fidx
			}
		}
	}

	result := make(map[uint32]uint32)
	for tidx, c := range counts {
		if c == 1 {
			result[tidx] = unique[tidx]
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// devirtualizeCallRefFunc rewrites closed-world single-target call_ref/return_call_ref
// into `ref.as_non_null; drop; call/return_call $target`, preserving exact null-trap
// semantics while enabling direct calls and subsequent inlining.
func devirtualizeCallRefFunc(fn wasm.Func, insts []srInst, uniqueTargets map[uint32]uint32) (wasm.Func, bool) {
	body := fn.BodyBytes
	var out []byte
	changed := false
	for _, in := range insts {
		if in.op == 0x14 || in.op == 0x15 {
			if target, ok := uniqueTargets[in.imm1]; ok {
				if !changed {
					out = make([]byte, 0, len(body)+16)
					out = append(out, body[:in.start]...)
					changed = true
				}
				// Preserve exact null-funcref trap before dropping the funcref.
				out = append(out, 0xd4, 0x1a) // ref.as_non_null; drop
				if in.op == 0x14 {
					out = append(out, 0x10) // call
				} else {
					out = append(out, 0x12) // return_call
				}
				out = appendULEB32(out, target)
				continue
			}
		}
		if changed {
			out = append(out, body[in.start:in.end]...)
		}
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// ifElseToSelectFunc converts small, strictly pure, non-trapping if/else
// diamonds into branchless Wasm `select` instructions (lowered to ARM64 CSEL),
// eliminating costly branch mispredictions in binary search, tree/heap
// comparisons, and DP min/max updates:
//
//	Pattern A: if (result T) <pureA> else <pureB> end
//	Pattern B: if <pureA>; local.set $X else <pureB>; local.set $X end
//	Pattern C: if <pureA>; local.set $X else <pureB>; local.set $Y end
func ifElseToSelectFunc(ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 6 {
		return fn, false
	}
	body := fn.BodyBytes
	if bytes.IndexByte(body, 0x05) < 0 { // must have at least one `else`
		return fn, false
	}
	localTypes := make([]wasm.ValType, 0, len(ft.Params)+16)
	localTypes = append(localTypes, ft.Params...)
	for _, r := range fn.Locals.Runs {
		for k := uint32(0); k < r.Count; k++ {
			localTypes = append(localTypes, r.Type)
		}
	}
	nextLocal := uint32(len(localTypes))
	if nextLocal >= 62 {
		return fn, false
	}
	isScalarNumeric := func(vt wasm.ValType) bool {
		return vt == wasm.I32 || vt == wasm.I64 || vt == wasm.F32 || vt == wasm.F64
	}
	pureExprProducesOne := func(ops []srInst) bool {
		if len(ops) == 0 || len(ops) > 9 {
			return false
		}
		depth := 0
		for _, in := range ops {
			op := in.op
			switch {
			case op == 0x20 || (op >= 0x41 && op <= 0x44): // local.get, const
				depth++
			case op == 0x45 || op == 0x50 ||
				(op >= 0x67 && op <= 0x69) || (op >= 0x79 && op <= 0x7b) ||
				(op >= 0x8b && op <= 0x91) || (op >= 0x99 && op <= 0x9f) ||
				op == 0xa7 || op == 0xac || op == 0xad ||
				(op >= 0xb2 && op <= 0xb9) || (op >= 0xbc && op <= 0xc4): // pure unary
				if depth < 1 {
					return false
				}
			case (op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66) ||
				(op >= 0x6a && op <= 0x6c) || (op >= 0x71 && op <= 0x78) ||
				(op >= 0x7c && op <= 0x7e) || (op >= 0x83 && op <= 0x8a) ||
				(op >= 0x92 && op <= 0x98) || (op >= 0xa0 && op <= 0xa6): // pure binary (no div/rem)
				if depth < 2 {
					return false
				}
				depth--
			default:
				return false
			}
		}
		return depth == 1
	}
	readsLocal := func(ops []srInst, loc uint32) bool {
		for _, in := range ops {
			if in.op == 0x20 && in.imm1 == loc {
				return true
			}
		}
		return false
	}

	var out []byte
	changed := false
	condLocal := uint32(0)
	hasCondLocal := false
	getCondLocal := func() uint32 {
		if !hasCondLocal {
			condLocal = nextLocal
			nextLocal++
			hasCondLocal = true
		}
		return condLocal
	}

	for i := 0; i < len(insts); {
		in := insts[i]
		if in.op == 0x04 && i+4 < len(insts) {
			btLen := in.end - in.start - 1
			if btLen == 1 {
				bt := body[in.start+1]
				// Find matching else and end with zero nested control inside.
				elseIdx := -1
				endIdx := -1
				ok := true
				for k := i + 1; k < len(insts) && k <= i+22; k++ {
					op := insts[k].op
					if op == 0x02 || op == 0x03 || op == 0x04 {
						ok = false
						break
					}
					if op == 0x05 {
						if elseIdx >= 0 {
							ok = false
							break
						}
						elseIdx = k
					} else if op == 0x0b {
						endIdx = k
						break
					}
				}
				if ok && elseIdx > i+1 && endIdx > elseIdx+1 {
					thenOps := insts[i+1 : elseIdx]
					elseOps := insts[elseIdx+1 : endIdx]
					if bt == 0x7f || bt == 0x7e || bt == 0x7d || bt == 0x7c {
						// Pattern A-OR / A-AND: `<bool_cmp>; if (result i32) i32.const 1 else <pure_bool_cmp> end` -> `<pure_bool_cmp>; i32.or`
						// (and symmetric `&&` -> `i32.and`) with zero temp locals and zero branches.
						prevIsBool := i > 0 && ((insts[i-1].op >= 0x45 && insts[i-1].op <= 0x66) || insts[i-1].op == 0xd1 || insts[i-1].op == 0xd3)
						if bt == 0x7f && prevIsBool {
							if len(thenOps) == 1 && thenOps[0].op == 0x41 && thenOps[0].end-thenOps[0].start == 2 && body[thenOps[0].start+1] == 0x01 &&
								pureExprProducesOne(elseOps) &&
								(elseOps[len(elseOps)-1].op >= 0x45 && elseOps[len(elseOps)-1].op <= 0x66) {
								if !changed {
									out = make([]byte, 0, len(body)+16)
									out = append(out, body[:in.start]...)
									changed = true
								}
								out = append(out, body[elseOps[0].start:elseOps[len(elseOps)-1].end]...)
								out = append(out, 0x72) // i32.or
								i = endIdx + 1
								continue
							}
							if len(elseOps) == 1 && elseOps[0].op == 0x41 && elseOps[0].end-elseOps[0].start == 2 && body[elseOps[0].start+1] == 0x00 &&
								pureExprProducesOne(thenOps) &&
								(thenOps[len(thenOps)-1].op >= 0x45 && thenOps[len(thenOps)-1].op <= 0x66) {
								if !changed {
									out = make([]byte, 0, len(body)+16)
									out = append(out, body[:in.start]...)
									changed = true
								}
								out = append(out, body[thenOps[0].start:thenOps[len(thenOps)-1].end]...)
								out = append(out, 0x71) // i32.and
								i = endIdx + 1
								continue
							}
						}
						// Pattern A: if (result T) <pureA> else <pureB> end
						if pureExprProducesOne(thenOps) && pureExprProducesOne(elseOps) {
							if !changed {
								out = make([]byte, 0, len(body)+32)
								out = append(out, body[:in.start]...)
								changed = true
							}
							cl := getCondLocal()
							out = append(out, 0x21)
							out = appendULEB32(out, cl)
							out = append(out, body[thenOps[0].start:thenOps[len(thenOps)-1].end]...)
							out = append(out, body[elseOps[0].start:elseOps[len(elseOps)-1].end]...)
							out = append(out, 0x20)
							out = appendULEB32(out, cl)
							out = append(out, 0x1b) // select
							i = endIdx + 1
							continue
						}
					} else if bt == 0x40 {
						// Pattern B/C: if <pureA>; local.set $X else <pureB>; local.set $Y end
						if len(thenOps) >= 2 && len(elseOps) >= 2 &&
							thenOps[len(thenOps)-1].op == 0x21 && elseOps[len(elseOps)-1].op == 0x21 {
							locX := thenOps[len(thenOps)-1].imm1
							locY := elseOps[len(elseOps)-1].imm1
							tExpr := thenOps[:len(thenOps)-1]
							eExpr := elseOps[:len(elseOps)-1]
							if int(locX) < len(localTypes) && int(locY) < len(localTypes) &&
								isScalarNumeric(localTypes[locX]) && isScalarNumeric(localTypes[locY]) &&
								pureExprProducesOne(tExpr) && pureExprProducesOne(eExpr) {
								if locX == locY {
									// Pattern B: same local
									if !changed {
										out = make([]byte, 0, len(body)+32)
										out = append(out, body[:in.start]...)
										changed = true
									}
									cl := getCondLocal()
									out = append(out, 0x21)
									out = appendULEB32(out, cl)
									out = append(out, body[tExpr[0].start:tExpr[len(tExpr)-1].end]...)
									out = append(out, body[eExpr[0].start:eExpr[len(eExpr)-1].end]...)
									out = append(out, 0x20)
									out = appendULEB32(out, cl)
									out = append(out, 0x1b, 0x21)
									out = appendULEB32(out, locX)
									i = endIdx + 1
									continue
								} else if len(tExpr) <= 3 && len(eExpr) <= 3 && !readsLocal(eExpr, locX) {
									// Pattern C: two distinct scalar locals (e.g. binary search lo/hi)
									if !changed {
										out = make([]byte, 0, len(body)+48)
										out = append(out, body[:in.start]...)
										changed = true
									}
									cl := getCondLocal()
									out = append(out, 0x21)
									out = appendULEB32(out, cl)
									// locX = select(tExpr, locX, cond)
									out = append(out, body[tExpr[0].start:tExpr[len(tExpr)-1].end]...)
									out = append(out, 0x20)
									out = appendULEB32(out, locX)
									out = append(out, 0x20)
									out = appendULEB32(out, cl)
									out = append(out, 0x1b, 0x21)
									out = appendULEB32(out, locX)
									// locY = select(locY, eExpr, cond)
									out = append(out, 0x20)
									out = appendULEB32(out, locY)
									out = append(out, body[eExpr[0].start:eExpr[len(eExpr)-1].end]...)
									out = append(out, 0x20)
									out = appendULEB32(out, cl)
									out = append(out, 0x1b, 0x21)
									out = appendULEB32(out, locY)
									i = endIdx + 1
									continue
								}
							}
						}
					}
				}
			}
		}
		if changed {
			out = append(out, body[in.start:in.end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	if hasCondLocal {
		newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+1)
		newRuns = append(newRuns, fn.Locals.Runs...)
		newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: wasm.I32})
		fn.Locals.Runs = newRuns
	}
	fn.BodyBytes = out
	return fn, true
}

// simplifyMoonBitLoopWrapperFunc flattens the canonical loop wrapper emitted
// by MoonBit (`moonc`) for `for`/`while` loops:
//
//	loop
//	  block
//	    block (result T...)
//	      <cond>
//	      if
//	        <body>
//	        <next...>
//	        br 1
//	      end
//	      br 1
//	    end
//	    local.set $L1 ...
//	    br 1
//	  end
//	end
//
// into the flat canonical form:
//
//	loop
//	  <cond>
//	  if
//	    <body>
//	    <next...>
//	    local.set $L1 ...
//	    br 1
//	  end
//	end
//
// This removes two enclosing block frames and one branch per iteration, and
// unlocks rotateTopTestedLoopsFunc (1-branch bottom-tested loops),
// tryHoistV6LoopArray BCE, and tryHoistV6LoopAlloc.
func simplifyMoonBitLoopWrapperFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 12 {
		return fn, false
	}
	body := fn.BodyBytes
	var out []byte
	changed := false

	for i := 0; i < len(insts); {
		if i+11 < len(insts) &&
			insts[i].op == 0x03 && insts[i].end-insts[i].start == 2 && body[insts[i].start+1] == 0x40 &&
			insts[i+1].op == 0x02 && insts[i+1].end-insts[i+1].start == 2 && body[insts[i+1].start+1] == 0x40 &&
			insts[i+2].op == 0x02 {
			// Scan forward from i+3 for straight-line <cond> ending in `if (void)` (0x04 0x40).
			ifIdx := -1
			for k := i + 3; k < len(insts) && k < i+24; k++ {
				op := insts[k].op
				if op == 0x04 && insts[k].end-insts[k].start == 2 && body[insts[k].start+1] == 0x40 {
					ifIdx = k
					break
				}
				if op == 0x00 || (op >= 0x02 && op <= 0x0f) || op == 0x1f || op == 0xd5 || op == 0xd6 ||
					(op == 0xfb && (insts[k].sub == 24 || insts[k].sub == 25)) {
					break
				}
			}
			if ifIdx > i+3 {
				// Find matching `end` of `if` while checking that no branch inside
				// the `if` body targets `block (result) @2` (d+1) or outside `block @1` (>= d+3),
				// except the trailing `br 1` right before `end` of `if`.
				d := 0
				ifEnd := -1
				bodyOK := true
				for k := ifIdx + 1; k < len(insts); k++ {
					in := insts[k]
					switch in.op {
					case 0x02, 0x03, 0x04:
						d++
					case 0x05: // else at depth 0 means this `if` has an else arm; decline
						if d == 0 {
							bodyOK = false
						}
					case 0x0b:
						if d == 0 {
							ifEnd = k
							goto foundIfEnd
						}
						d--
					case 0x0c, 0x0d, 0xd5, 0xd6:
						if int(in.imm1) == d+1 {
							// Only allowed as the trailing `br 1` at depth 0 right before `ifEnd`.
							if !(d == 0 && in.op == 0x0c && k+1 < len(insts) && insts[k+1].op == 0x0b) {
								bodyOK = false
							}
						} else if int(in.imm1) >= d+2 {
							// Remap `br (d+2)` (break to outer block @1) only for simple br/br_if;
							// decline anything targeting >= d+3.
							if int(in.imm1) > d+2 || (in.op != 0x0c && in.op != 0x0d) {
								bodyOK = false
							}
						}
					case 0x0e: // br_table: allow only if all labels < d+1
						r := wasm.NewReader(body[in.start:in.end])
						_, _ = r.Byte()
						cnt, err := r.U32()
						if err != nil {
							bodyOK = false
						} else {
							for j := uint32(0); j <= cnt; j++ {
								lbl, err := r.U32()
								if err != nil || int(lbl) >= d+1 {
									bodyOK = false
									break
								}
							}
						}
					case 0xfb:
						if in.sub == 24 || in.sub == 25 {
							if int(in.imm1) >= d+1 {
								bodyOK = false
							}
						}
					}
					if !bodyOK {
						break
					}
				}
			foundIfEnd:
				if bodyOK && ifEnd > ifIdx+1 &&
					insts[ifEnd-1].op == 0x0c && insts[ifEnd-1].imm1 == 1 &&
					ifEnd+5 < len(insts) &&
					insts[ifEnd+1].op == 0x0c && insts[ifEnd+1].imm1 == 1 &&
					insts[ifEnd+2].op == 0x0b {
					// Match 1..4 `local.set` instructions followed by `br 1; end; end`.
					setStart := ifEnd + 3
					setEnd := setStart
					for setEnd < len(insts) && setEnd < setStart+4 && insts[setEnd].op == 0x21 {
						setEnd++
					}
					if setEnd > setStart && setEnd+2 < len(insts) &&
						insts[setEnd].op == 0x0c && insts[setEnd].imm1 == 1 &&
						insts[setEnd+1].op == 0x0b &&
						insts[setEnd+2].op == 0x0b {
						if !changed {
							out = make([]byte, 0, len(body))
							out = append(out, body[:insts[i].start]...)
							changed = true
						}
						// Emit flat `loop (void) <cond> if (void) <body_remapped> <local.set...> br 1 end end`.
						out = append(out, 0x03, 0x40)
						out = append(out, body[insts[i+3].start:insts[ifIdx].start]...)
						out = append(out, 0x04, 0x40)
						// Emit body [ifIdx+1 .. ifEnd-2], remapping `br/br_if (d+2)` -> `br/br_if d`.
						bd := 0
						for k := ifIdx + 1; k < ifEnd-1; k++ {
							in := insts[k]
							switch in.op {
							case 0x02, 0x03, 0x04:
								bd++
								out = append(out, body[in.start:in.end]...)
							case 0x0b:
								bd--
								out = append(out, 0x0b)
							case 0x0c, 0x0d:
								if int(in.imm1) == bd+2 {
									out = append(out, in.op)
									out = appendULEB32(out, uint32(bd))
								} else {
									out = append(out, body[in.start:in.end]...)
								}
							default:
								out = append(out, body[in.start:in.end]...)
							}
						}
						// Emit the trailing local.sets + `br 1` + `end` (if) + `end` (loop).
						out = append(out, body[insts[setStart].start:insts[setEnd].start]...)
						out = append(out, 0x0c, 0x01, 0x0b, 0x0b)
						i = setEnd + 3
						continue
					}
				}
			}
		}
		if changed {
			out = append(out, body[insts[i].start:insts[i].end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// moduleStructTypeMutated reports whether any function in module m can mutate
// struct type `tidx` (or whether m has imports/exported ref surfaces that could
// allow a foreign mutator to write to a mutable field of `tidx`).
func moduleStructTypeMutated(m *wasm.Module, tidx uint32) bool {
	if m == nil {
		return true
	}
	st, ok := m.TypeSubType(tidx)
	if !ok || st.Comp.Kind != wasm.CompStruct {
		return true
	}
	allConst := true
	for _, f := range st.Comp.Fields {
		if f.Mut() != wasm.Const {
			allConst = false
			break
		}
	}
	if allConst {
		return false
	}
	// Mutable fields may be mutated by foreign code if the module has imports or
	// exports any reference-carrying table/global/func.
	if m.ImportedFuncCount() != 0 || m.ImportedTableCount() != 0 || m.ImportedGlobalCount() != 0 {
		return true
	}
	for _, exp := range m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternTable:
			return true
		case wasm.ExternGlobal:
			if int(exp.Index.Index) < len(m.Globals) && m.Globals[exp.Index.Index].Type.Type.Kind() == wasm.ValRef {
				return true
			}
		case wasm.ExternFunc:
			if ft, ok := m.LocalFuncType(int(exp.Index.Index)); ok {
				for _, pt := range ft.Params {
					if pt.Kind() == wasm.ValRef {
						return true
					}
				}
				for _, rt := range ft.Results {
					if rt.Kind() == wasm.ValRef {
						return true
					}
				}
			}
		}
	}
	var scratch []srInst
	for i := range m.Code {
		b := m.Code[i].BodyBytes
		if bytes.IndexByte(b, 0xfb) < 0 {
			continue
		}
		ins, ok := decodeSRInstsInto(b, scratch[:0])
		if !ok {
			return true
		}
		scratch = ins
		targetKey, targetKeyOK := m.StructuralTypeKeyChecked(tidx)
		targetST, targetSTOK := m.TypeSubType(tidx)
		for _, in := range ins {
			if in.op == 0xfb && in.sub == 5 {
				if in.imm1 == tidx {
					return true
				}
				if !targetKeyOK || !targetSTOK {
					return true
				}
				wKey, wKeyOK := m.StructuralTypeKeyChecked(in.imm1)
				if !wKeyOK || wKey == targetKey {
					return true
				}
				// A write through a supertype of tidx can also mutate tidx instances.
				wst, wstOK := m.TypeSubType(in.imm1)
				if !wstOK || !wst.Final || !targetST.Final {
					return true
				}
			}
		}
	}
	return false
}

// elideDeadClosureAllocFunc removes dead 1-field closure struct allocations
// left behind after devirtualizeCallRefFunc + helper inlining, where:
//   - a local $L is only written by `ref.func $f; struct.new $T; local.tee/set $L`
//   - every `local.get $L` is immediately `struct.get $T 0; ref.as_non_null; drop`
//   - any value left on the stack by `local.tee $L` flows straight into a dead
//     `local.set $dead` (a local never read in the function) or `drop`.
func elideDeadClosureAllocFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 6 {
		return fn, false
	}
	body := fn.BodyBytes
	if bytes.IndexByte(body, 0xd2) < 0 || bytes.IndexByte(body, 0xd4) < 0 {
		return fn, false
	}
	paramCount := uint32(len(ft.Params))

	// Count reads per local and find structs mutated by struct.set.
	localReads := make(map[uint32]int)
	mutatedTypes := make(map[uint32]bool)
	for _, in := range insts {
		if in.op == 0x20 { // local.get
			localReads[in.imm1]++
		} else if in.op == 0xfb && in.sub == 5 {
			mutatedTypes[in.imm1] = true
		}
	}

	// Track per-local candidate closure definitions: `ref.func; struct.new $T; local.set/tee $L`.
	type closureDef struct {
		startIdx int // index of ref.func
		setIdx   int // index of local.set/tee
		isTee    bool
		typeIdx  uint32
		deadSink int // for local.tee: index of matching `local.set $dead` / `drop`, or -1
	}
	defsByLocal := make(map[uint32][]closureDef)
	disqualified := make(map[uint32]bool)
	dropSpan := make(map[int]int) // startIdx -> endIdx (inclusive) to skip
	dropSink := make(map[int]int) // startIdx -> separate sink index (`local.set $dead` / `drop`) to skip

	// Simple stack-delta helper for straight-line ops between `local.tee/get $L` and its dead sink.
	opEffect := func(in srInst) (pops, pushes int, ok bool) {
		op := in.op
		switch {
		case op == 0x20 || op == 0x23 || (op >= 0x41 && op <= 0x44) || op == 0xd0 || op == 0xd2:
			return 0, 1, true
		case op == 0x1a || op == 0x21 || op == 0x24:
			return 1, 0, true
		case op == 0x22 || op == 0xd1 || op == 0xd4 || op == 0x45 || op == 0x50 ||
			(op >= 0x67 && op <= 0x69) || (op >= 0x79 && op <= 0x7b) ||
			(op >= 0x8b && op <= 0x91) || (op >= 0x99 && op <= 0x9f) ||
			(op >= 0xa7 && op <= 0xc4):
			return 1, 1, true
		case (op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66) ||
			(op >= 0x6a && op <= 0x78) || (op >= 0x7c && op <= 0x8a) ||
			(op >= 0x92 && op <= 0x98) || (op >= 0xa0 && op <= 0xa6) || op == 0xd3:
			return 2, 1, true
		case op == 0x1b: // select
			return 3, 1, true
		case op == 0xfb:
			switch in.sub {
			case 2, 3, 4, 15, 20, 21, 22, 23, 26, 27, 28, 29, 30:
				return 1, 1, true
			case 11, 12, 13:
				return 2, 1, true
			}
		}
		return 0, 0, false
	}

	for i := 0; i < len(insts); i++ {
		in := insts[i]
		if in.op == 0x21 || in.op == 0x22 {
			loc := in.imm1
			if loc < paramCount {
				continue
			}
			if i >= 2 && insts[i-2].op == 0xd2 && insts[i-1].op == 0xfb && insts[i-1].sub == 0 && !mutatedTypes[insts[i-1].imm1] {
				tidx := insts[i-1].imm1
				st, ok := m.TypeSubType(tidx)
				if ok && st.Comp.Kind == wasm.CompStruct && len(st.Comp.Fields) == 1 && !moduleStructTypeMutated(m, tidx) {
					defsByLocal[loc] = append(defsByLocal[loc], closureDef{
						startIdx: i - 2,
						setIdx:   i,
						isTee:    in.op == 0x22,
						typeIdx:  tidx,
						deadSink: -1,
					})
					continue
				}
			}
			disqualified[loc] = true
		}
	}
	if len(defsByLocal) == 0 {
		return fn, false
	}

	// Verify EVERY local.get $L for candidate $L is strictly dominated by a
	// `local.set/tee $L (struct.new $T (ref.func ...))` (so eliding struct.get/
	// ref.as_non_null never deletes a real null trap!) and is either:
	//   1. `local.get $L; struct.get $T 0; ref.as_non_null; drop`, or
	//   2. `local.get $L [; ref.as_non_null]` whose pushed value flows straight
	//      into `drop` or `local.set $dead` (never read) with no intervening control flow.
	domDefined := make(map[uint32]bool, len(defsByLocal))
	var domScopes []map[uint32]bool
	cloneDom := func(src map[uint32]bool) map[uint32]bool {
		dst := make(map[uint32]bool, len(src))
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}
	for i := 0; i < len(insts); i++ {
		switch insts[i].op {
		case 0x02, 0x04: // block, if: outer definitions dominate body
			domScopes = append(domScopes, cloneDom(domDefined))
			continue
		case 0x03: // loop: outer definitions dominate loop entry, definitions inside do not dominate after end
			domScopes = append(domScopes, cloneDom(domDefined))
			continue
		case 0x05: // else: restore pre-if definitions
			if len(domScopes) > 0 {
				domDefined = cloneDom(domScopes[len(domScopes)-1])
			} else {
				clear(domDefined)
			}
			continue
		case 0x0b: // end: restore outer definitions (drops definitions made only inside the closed block/if/loop)
			if len(domScopes) > 0 {
				domDefined = domScopes[len(domScopes)-1]
				domScopes = domScopes[:len(domScopes)-1]
			} else {
				clear(domDefined)
			}
			continue
		case 0x21, 0x22:
			loc := insts[i].imm1
			if _, ok := defsByLocal[loc]; ok && !disqualified[loc] {
				domDefined[loc] = true
			}
			continue
		}
		if insts[i].op != 0x20 {
			continue
		}
		loc := insts[i].imm1
		defs, ok := defsByLocal[loc]
		if !ok || disqualified[loc] {
			continue
		}
		if i+3 < len(insts) &&
			insts[i+1].op == 0xfb && insts[i+1].sub == 2 && insts[i+1].imm2 == 0 &&
			insts[i+2].op == 0xd4 && insts[i+3].op == 0x1a {
			// Check that typeIdx matches all defs of $L AND a def strictly dominates this read.
			match := domDefined[loc]
			for _, d := range defs {
				if d.typeIdx != insts[i+1].imm1 {
					match = false
					break
				}
			}
			if match {
				dropSpan[i] = i + 3
				continue
			}
		}
		// Pattern 2: `local.get $L [; ref.as_non_null]` -> dead sink.
		// If `ref.as_non_null` is present, require a dominating def so we never drop a null trap.
		if defs[0].setIdx < i {
			endGet := i
			if i+1 < len(insts) && insts[i+1].op == 0xd4 {
				if !domDefined[loc] {
					disqualified[loc] = true
					continue
				}
				endGet = i + 1
			}
			depth := 1
			sink := -1
			for k := endGet + 1; k < len(insts) && k <= endGet+24; k++ {
				pops, pushes, ok := opEffect(insts[k])
				if !ok {
					break
				}
				if depth-pops < 1 {
					if depth == 1 && pops == 1 && pushes == 0 &&
						(insts[k].op == 0x1a || (insts[k].op == 0x21 && localReads[insts[k].imm1] == 0)) {
						sink = k
					}
					break
				}
				depth = depth - pops + pushes
			}
			if sink >= 0 {
				dropSpan[i] = endGet
				dropSink[i] = sink
				continue
			}
		}
		disqualified[loc] = true
	}

	skip := make([]bool, len(insts))
	anyRemoved := false
	for loc, defs := range defsByLocal {
		if disqualified[loc] {
			continue
		}
		allDefsRemovable := true
		for di := range defs {
			d := &defs[di]
			if !d.isTee {
				continue
			}
			// Find the exact instruction that consumes the value pushed by `local.tee $L`.
			depth := 1
			sink := -1
			for k := d.setIdx + 1; k < len(insts); k++ {
				if end, isDrop := dropSpan[k]; isDrop {
					if _, hasSink := dropSink[k]; !hasSink {
						k = end
						continue
					}
				}
				pops, pushes, ok := opEffect(insts[k])
				if !ok {
					break
				}
				if depth-pops < 1 {
					if depth == 1 && pops == 1 && pushes == 0 &&
						(insts[k].op == 0x1a || (insts[k].op == 0x21 && insts[k].imm1 >= paramCount && localReads[insts[k].imm1] == 0)) {
						sink = k
					}
					break
				}
				depth = depth - pops + pushes
			}
			if sink < 0 {
				allDefsRemovable = false
				break
			}
			d.deadSink = sink
		}
		if !allDefsRemovable {
			continue
		}
		// Mark all dead `local.get $L; struct.get $T 0; ref.as_non_null; drop` spans.
		for sIdx, eIdx := range dropSpan {
			if insts[sIdx].imm1 == loc {
				for k := sIdx; k <= eIdx; k++ {
					skip[k] = true
				}
				if sinkIdx, ok := dropSink[sIdx]; ok {
					skip[sinkIdx] = true
				}
				anyRemoved = true
			}
		}
		// Mark all `ref.func; struct.new $T; local.set/tee $L` and dead sinks.
		for _, d := range defs {
			for k := d.startIdx; k <= d.setIdx; k++ {
				skip[k] = true
			}
			if d.deadSink >= 0 {
				skip[d.deadSink] = true
			}
			anyRemoved = true
		}
	}

	if !anyRemoved {
		return fn, false
	}
	out := make([]byte, 0, len(body))
	for i, in := range insts {
		if skip[i] {
			continue
		}
		out = append(out, body[in.start:in.end]...)
	}
	fn.BodyBytes = out
	return fn, true
}

// fuseRotateShiftsFunc rewrites shift-or rotate idioms emitted by MoonBit
// (which does not emit Wasm rotl/rotr directly) into single Wasm rotate opcodes
// (lowered to a single ARM64 ROR instruction):
//
//	local.get $x; i32.const K; i32.shl;   local.get $x; i32.const (32-K); i32.shr_u; i32.or -> local.get $x; i32.const K; i32.rotl
//	local.get $x; i32.const K; i32.shr_u; local.get $x; i32.const (32-K); i32.shl;   i32.or -> local.get $x; i32.const K; i32.rotr
//	(and the symmetric i64 forms with K + (64-K) == 64).
func fuseRotateShiftsFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 7 {
		return fn, false
	}
	body := fn.BodyBytes
	readI32Const := func(in srInst) (int32, bool) {
		if in.op != 0x41 {
			return 0, false
		}
		r := wasm.NewReader(body[in.start+1 : in.end])
		v, err := r.I32()
		return v, err == nil
	}
	readI64Const := func(in srInst) (int64, bool) {
		if in.op != 0x42 {
			return 0, false
		}
		r := wasm.NewReader(body[in.start+1 : in.end])
		v, err := r.I64()
		return v, err == nil
	}
	var out []byte
	changed := false
	for i := 0; i < len(insts); {
		// Variable-amount rotate:
		//   local.get $x; local.get $n; i32.shr_u; local.get $x; i32.const 32; local.get $n; i32.sub; i32.shl; i32.or -> local.get $x; local.get $n; i32.rotr
		//   local.get $x; local.get $n; i32.shl;   local.get $x; i32.const 32; local.get $n; i32.sub; i32.shr_u; i32.or -> local.get $x; local.get $n; i32.rotl
		//   (and symmetric i64 forms with 64)
		if i+8 < len(insts) &&
			insts[i].op == 0x20 && insts[i+1].op == 0x20 &&
			insts[i+3].op == 0x20 && insts[i+3].imm1 == insts[i].imm1 &&
			insts[i+5].op == 0x20 && insts[i+5].imm1 == insts[i+1].imm1 {
			op1, opSub, op2, opOr := insts[i+2].op, insts[i+6].op, insts[i+7].op, insts[i+8].op
			if opOr == 0x72 && opSub == 0x6b && ((op1 == 0x76 && op2 == 0x74) || (op1 == 0x74 && op2 == 0x76)) {
				if k, ok := readI32Const(insts[i+4]); ok && k == 32 {
					if !changed {
						out = make([]byte, 0, len(body))
						out = append(out, body[:insts[i].start]...)
						changed = true
					}
					out = append(out, body[insts[i].start:insts[i+2].start]...)
					if op1 == 0x76 {
						out = append(out, 0x78) // i32.rotr
					} else {
						out = append(out, 0x77) // i32.rotl
					}
					i += 9
					continue
				}
			}
			if opOr == 0x84 && opSub == 0x7d && ((op1 == 0x88 && op2 == 0x86) || (op1 == 0x86 && op2 == 0x88)) {
				if k, ok := readI64Const(insts[i+4]); ok && k == 64 {
					if !changed {
						out = make([]byte, 0, len(body))
						out = append(out, body[:insts[i].start]...)
						changed = true
					}
					out = append(out, body[insts[i].start:insts[i+2].start]...)
					if op1 == 0x88 {
						out = append(out, 0x8a) // i64.rotr
					} else {
						out = append(out, 0x89) // i64.rotl
					}
					i += 9
					continue
				}
			}
		}
		if i+6 < len(insts) && insts[i].op == 0x20 && insts[i+3].op == 0x20 && insts[i].imm1 == insts[i+3].imm1 {
			op1, op2, opOr := insts[i+2].op, insts[i+5].op, insts[i+6].op
			// 32-bit rotate: (shl K | shr_u (32-K)) or (shr_u K | shl (32-K))
			if opOr == 0x72 && ((op1 == 0x74 && op2 == 0x76) || (op1 == 0x76 && op2 == 0x74)) {
				k1, ok1 := readI32Const(insts[i+1])
				k2, ok2 := readI32Const(insts[i+4])
				if ok1 && ok2 && k1 > 0 && k1 < 32 && k2 == 32-k1 {
					if !changed {
						out = make([]byte, 0, len(body))
						out = append(out, body[:insts[i].start]...)
						changed = true
					}
					out = append(out, body[insts[i].start:insts[i+2].start]...) // local.get $x; i32.const k1
					if op1 == 0x74 {
						out = append(out, 0x77) // i32.rotl
					} else {
						out = append(out, 0x78) // i32.rotr
					}
					i += 7
					continue
				}
			}
			// 64-bit rotate: (shl K | shr_u (64-K)) or (shr_u K | shl (64-K))
			if opOr == 0x84 && ((op1 == 0x86 && op2 == 0x88) || (op1 == 0x88 && op2 == 0x86)) {
				k1, ok1 := readI64Const(insts[i+1])
				k2, ok2 := readI64Const(insts[i+4])
				if ok1 && ok2 && k1 > 0 && k1 < 64 && k2 == 64-k1 {
					if !changed {
						out = make([]byte, 0, len(body))
						out = append(out, body[:insts[i].start]...)
						changed = true
					}
					out = append(out, body[insts[i].start:insts[i+2].start]...) // local.get $x; i64.const k1
					if op1 == 0x86 {
						out = append(out, 0x89) // i64.rotl
					} else {
						out = append(out, 0x8a) // i64.rotr
					}
					i += 7
					continue
				}
			}
		}
		if changed {
			out = append(out, body[insts[i].start:insts[i].end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// fuseMinMaxSelectFunc eliminates duplicate expression evaluation and branch
// mispredictions in MoonBit's `@cmp.maximum` / `@cmp.minimum` pattern:
//
//	local.tee $t; <exprB>; cmp; if (result T) local.get $t else <exprB> end
//
// where `<exprB>` is byte-for-byte identical in both places and performs only
// read-only scalar/GC operations (including `array.get` / `struct.get`),
// rewriting it into:
//
//	local.tee $t; <exprB>; local.tee $tmpB; cmp; local.set $tmpC;
//	local.get $t; local.get $tmpB; local.get $tmpC; select
func fuseMinMaxSelectFunc(ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 9 {
		return fn, false
	}
	body := fn.BodyBytes
	if bytes.IndexByte(body, 0x05) < 0 {
		return fn, false
	}
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	if nextLocal >= 60 {
		return fn, false
	}
	isReadOnlyExprB := func(ops []srInst) bool {
		if len(ops) == 0 || len(ops) > 8 {
			return false
		}
		for _, in := range ops {
			op := in.op
			switch {
			case op == 0x20 || (op >= 0x41 && op <= 0x44):
			case (op >= 0x67 && op <= 0x6c) || (op >= 0x71 && op <= 0x78) ||
				(op >= 0x79 && op <= 0x7e) || (op >= 0x83 && op <= 0x8a) ||
				(op >= 0x8b && op <= 0xa6) || (op >= 0xa7 && op <= 0xc4):
			case op == 0xfb && (in.sub == 2 || in.sub == 3 || in.sub == 4 ||
				in.sub == 11 || in.sub == 12 || in.sub == 13 || in.sub == 15):
			default:
				return false
			}
		}
		return true
	}
	var out []byte
	var addedRuns []wasm.LocalRun
	changed := false
	for i := 0; i < len(insts); {
		if insts[i].op == 0x22 && i+7 < len(insts) { // local.tee $t
			locT := insts[i].imm1
			// Scan forward up to 8 ops for a comparison op followed by `if (result i32/i64/f32/f64)`.
			cmpIdx := -1
			for k := i + 2; k < len(insts)-4 && k <= i+9; k++ {
				op := insts[k].op
				if ((op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66)) &&
					insts[k+1].op == 0x04 && insts[k+1].end-insts[k+1].start == 2 {
					cmpIdx = k
					break
				}
			}
			if cmpIdx > i+1 {
				bt := body[insts[cmpIdx+1].start+1]
				var vt wasm.ValType
				hasVT := true
				switch bt {
				case 0x7f:
					vt = wasm.I32
				case 0x7e:
					vt = wasm.I64
				case 0x7d:
					vt = wasm.F32
				case 0x7c:
					vt = wasm.F64
				default:
					hasVT = false
				}
				exprB := insts[i+1 : cmpIdx]
				exprBLen := len(exprB)
				// Match: if (result T); local.get $t; else; <identical exprB>; end
				if hasVT && cmpIdx+4+exprBLen < len(insts) &&
					insts[cmpIdx+2].op == 0x20 && insts[cmpIdx+2].imm1 == locT &&
					insts[cmpIdx+3].op == 0x05 &&
					insts[cmpIdx+4+exprBLen].op == 0x0b &&
					isReadOnlyExprB(exprB) {
					b1 := body[exprB[0].start:exprB[exprBLen-1].end]
					b2 := body[insts[cmpIdx+4].start:insts[cmpIdx+4+exprBLen-1].end]
					if bytes.Equal(b1, b2) && nextLocal+2 <= 62 {
						if !changed {
							out = make([]byte, 0, len(body)+32)
							out = append(out, body[:insts[i].start]...)
							changed = true
						}
						tmpB := nextLocal
						tmpC := nextLocal + 1
						nextLocal += 2
						addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: vt}, wasm.LocalRun{Count: 1, Type: wasm.I32})
						// Emit: local.tee $t; <exprB>; local.tee $tmpB; <cmp>; local.set $tmpC;
						//       local.get $t; local.get $tmpB; local.get $tmpC; select
						out = append(out, body[insts[i].start:insts[cmpIdx].start]...) // local.tee $t; <exprB>
						out = append(out, 0x22)
						out = appendULEB32(out, tmpB)
						out = append(out, body[insts[cmpIdx].start:insts[cmpIdx].end]...) // <cmp>
						out = append(out, 0x21)
						out = appendULEB32(out, tmpC)
						out = append(out, 0x20)
						out = appendULEB32(out, locT)
						out = append(out, 0x20)
						out = appendULEB32(out, tmpB)
						out = append(out, 0x20)
						out = appendULEB32(out, tmpC)
						out = append(out, 0x1b) // select
						i = cmpIdx + 4 + exprBLen + 1
						continue
					}
				}
			}
		}
		if changed {
			out = append(out, body[insts[i].start:insts[i].end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// devirtualizeLocalClosureCallRefFunc resolves intra-function call_ref sites
// whose closure struct was created in the same function via:
//
//	ref.func $F; struct.new $Env; local.set/tee $P ... local.get $P; struct.get $Env 0; call_ref $T
//
// where $P is single-assignment (not a param, written only once in the function,
// dominating all its uses) and $Env is a non-mutated 1-field struct. Rewrites
// `local.get $P; struct.get $Env 0; call_ref $T` to direct `call $F`.
func devirtualizeLocalClosureCallRefFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 6 {
		return fn, false
	}
	body := fn.BodyBytes
	if bytes.IndexByte(body, 0x14) < 0 || bytes.IndexByte(body, 0xd2) < 0 {
		return fn, false
	}
	paramCount := uint32(len(ft.Params))
	mutatedTypes := make(map[uint32]bool)
	for _, in := range insts {
		if in.op == 0xfb && in.sub == 5 {
			mutatedTypes[in.imm1] = true
		}
	}

	type knownClosure struct {
		funcIdx uint32
		envType uint32
	}
	// Track locals whose ONLY non-default write in the function is
	// `ref.func $F; struct.new $Env; local.set/tee $P` at a dominating point.
	// Note: inlineStructuredHelpersFunc emits `ref.null; local.set $P` default-init
	// only for declared locals, NOT for parameters; parameters receive the argument
	// via a single `local.set $P` right before the inlined body!
	// Even better: track live knownClosure per local in a single forward pass with
	// structured control-flow scoping (save/clear on loop/else/end, preserve into block/if!).
	type scopeEntry struct {
		saved map[uint32]knownClosure
	}
	known := make(map[uint32]knownClosure, 4)
	var scopes []scopeEntry
	cloneMap := func(src map[uint32]knownClosure) map[uint32]knownClosure {
		dst := make(map[uint32]knownClosure, len(src))
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}

	// Pre-scan: collect which locals are modified inside loops so entering a loop clears them.
	// Simpler & 100% sound: clear `known` on `loop` (`0x03`) entry and on `end` (`0x0b`)!
	// On `block`/`if`, push a copy of `known` so `else` restores pre-`if` `known`!
	// And inside `block`/`if`, any `local.set $P` made BEFORE the `block`/`if` remains valid!
	var out []byte
	changed := false
	for i := 0; i < len(insts); {
		in := insts[i]
		switch in.op {
		case 0x02, 0x04: // block, if: dominates body
			scopes = append(scopes, scopeEntry{saved: cloneMap(known)})
		case 0x03: // loop: backedge may overwrite locals; clear known
			scopes = append(scopes, scopeEntry{saved: cloneMap(known)})
			clear(known)
		case 0x05: // else: restore pre-if known
			if len(scopes) > 0 {
				known = cloneMap(scopes[len(scopes)-1].saved)
			} else {
				clear(known)
			}
		case 0x0b: // end: merge point; clear known conservatively (or restore only unmodified? clear is 100% sound)
			if len(scopes) > 0 {
				scopes = scopes[:len(scopes)-1]
			}
			clear(known)
		case 0x21, 0x22: // local.set / local.tee
			loc := in.imm1
			delete(known, loc)
			if loc >= paramCount && i >= 2 && insts[i-2].op == 0xd2 && insts[i-1].op == 0xfb && insts[i-1].sub == 0 {
				envType := insts[i-1].imm1
				if !mutatedTypes[envType] && !moduleStructTypeMutated(m, envType) {
					if st, ok := m.TypeSubType(envType); ok && st.Comp.Kind == wasm.CompStruct && len(st.Comp.Fields) == 1 {
						known[loc] = knownClosure{funcIdx: insts[i-2].imm1, envType: envType}
					}
				}
			}
		case 0x20: // local.get $P [; ref.as_non_null]; struct.get $Env 0; call_ref $T
			if kc, ok := known[in.imm1]; ok {
				j := i + 1
				if j < len(insts) && insts[j].op == 0xd4 {
					j++
				}
				if j+1 < len(insts) &&
					insts[j].op == 0xfb && insts[j].sub == 2 && insts[j].imm1 == kc.envType && insts[j].imm2 == 0 &&
					insts[j+1].op == 0x14 {
					if !changed {
						out = make([]byte, 0, len(body))
						out = append(out, body[:in.start]...)
						changed = true
					}
					// Rewrite `local.get $P; [ref.as_non_null;] struct.get $Env 0; call_ref $T` -> `call $F`!
					// (ref.func $F is guaranteed non-null; $P is guaranteed non-null from struct.new.)
					out = append(out, 0x10)
					out = appendULEB32(out, kc.funcIdx)
					i = j + 2
					continue
				}
			}
		}
		if changed {
			out = append(out, body[in.start:in.end]...)
		}
		i++
	}
	if !changed {
		return fn, false
	}
	fn.BodyBytes = out
	return fn, true
}

// elideGuardedBoundsChecksFunc removes redundant explicit bounds-check traps
// (`if ((i < 0) || (i >= arr.len)) unreachable` or `if (uint32(i) >= arr.len) unreachable`)
// immediately dominated by a signed loop/if guard proving `i < arr.len` (and, when
// `i` is a proven non-negative counter, `i >= 0`).
func elideGuardedBoundsChecksFunc(ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	body := fn.BodyBytes
	nParams := uint32(len(ft.Params))
	var nonNeg uint64
	lidx := nParams
	for _, run := range fn.Locals.Runs {
		isI32 := run.Type.Kind() == wasm.ValNum && run.Type.Num() == wasm.NumI32
		for k := uint32(0); k < run.Count; k++ {
			if isI32 && lidx < 64 {
				nonNeg |= 1 << lidx
			}
			lidx++
		}
	}

	type lenExpr struct {
		isStruct bool
		arr1     uint32
		arr2     uint32
		typeIdx  uint32
		fieldIdx uint32
		lenLocal uint32
	}

	isVoidIf := func(in srInst) bool {
		return in.op == 0x04 && in.end == in.start+2 && body[in.start+1] == 0x40
	}
	readI32Const := func(in srInst) (int32, bool) {
		if in.op != 0x41 {
			return 0, false
		}
		r := wasm.NewReader(body[in.start+1 : in.end])
		v, err := r.I32()
		return v, err == nil
	}

	matchGuard := func(k int) (idx uint32, le lenExpr, ok bool) {
		if k < 3 {
			return 0, lenExpr{}, false
		}
		op := insts[k].op
		var wantGT, wantLT byte
		if isVoidIf(insts[k]) {
			wantGT, wantLT = 0x4a, 0x48 // gt_s, lt_s
		} else if op == 0x0d { // br_if
			wantGT, wantLT = 0x4c, 0x4e // le_s, ge_s
		} else {
			return 0, lenExpr{}, false
		}
		cmpOp := insts[k-1].op
		if cmpOp == wantGT {
			if insts[k-2].op != 0x20 {
				return 0, lenExpr{}, false
			}
			idx = insts[k-2].imm1
			p := k - 3
			if p >= 1 && insts[p].op == 0xfb && insts[p].sub == 2 {
				le.isStruct = true
				le.typeIdx = insts[p].imm1
				le.fieldIdx = insts[p].imm2
				p--
				hasTee := false
				if p >= 1 && insts[p].op == 0x22 {
					le.arr2 = insts[p].imm1
					hasTee = true
					p--
				}
				if p >= 1 && insts[p].op == 0xd4 {
					p--
				}
				if p >= 0 && insts[p].op == 0x20 {
					le.arr1 = insts[p].imm1
					if !hasTee {
						le.arr2 = le.arr1
					}
					return idx, le, true
				}
			} else if p >= 0 && insts[p].op == 0x20 {
				le.lenLocal = insts[p].imm1
				return idx, le, true
			}
		} else if cmpOp == wantLT {
			p := k - 2
			if p >= 2 && insts[p].op == 0xfb && insts[p].sub == 2 {
				le.isStruct = true
				le.typeIdx = insts[p].imm1
				le.fieldIdx = insts[p].imm2
				p--
				hasTee := false
				if p >= 2 && insts[p].op == 0x22 {
					le.arr2 = insts[p].imm1
					hasTee = true
					p--
				}
				if p >= 2 && insts[p].op == 0xd4 {
					p--
				}
				if p >= 1 && insts[p].op == 0x20 && insts[p-1].op == 0x20 {
					le.arr1 = insts[p].imm1
					if !hasTee {
						le.arr2 = le.arr1
					}
					return insts[p-1].imm1, le, true
				}
			} else if p >= 1 && insts[p].op == 0x20 && insts[p-1].op == 0x20 {
				le.lenLocal = insts[p].imm1
				return insts[p-1].imm1, le, true
			}
		}
		return 0, lenExpr{}, false
	}

	if nonNeg != 0 {
		var gstack [32]uint64
		var scopeWritten [32]uint64
		var elseWritten [32]uint64
		gdepth := 0
		var curGuarded uint64
		for k := 0; k < len(insts); k++ {
			in := insts[k]
			switch in.op {
			case 0x02, 0x03, 0x04:
				if gdepth < len(gstack) {
					gstack[gdepth] = curGuarded
					scopeWritten[gdepth] = 0
					elseWritten[gdepth] = 0
				} else {
					scopeWritten[len(scopeWritten)-1] = ^uint64(0)
					curGuarded = 0
				}
				gdepth++
				if in.op == 0x03 {
					// A loop backedge can re-enter with an unguarded index value.
					curGuarded = 0
				} else if in.op == 0x04 {
					if idx, _, ok := matchGuard(k); ok && idx < 64 {
						curGuarded |= 1 << idx
					}
				}
			case 0x05:
				if gdepth > 0 && gdepth-1 < len(gstack) {
					d := gdepth - 1
					elseWritten[d] = scopeWritten[d]
					scopeWritten[d] = 0
					curGuarded = gstack[d]
				} else {
					curGuarded = 0
				}
			case 0x0b:
				if gdepth > 0 {
					gdepth--
					if gdepth < len(gstack) {
						totalW := elseWritten[gdepth] | scopeWritten[gdepth]
						curGuarded = gstack[gdepth] &^ totalW
						if gdepth > 0 && gdepth-1 < len(scopeWritten) {
							scopeWritten[gdepth-1] |= totalW
						}
					} else {
						curGuarded = 0
					}
				}
			case 0x0d:
				if idx, _, ok := matchGuard(k); ok && idx < 64 {
					curGuarded |= 1 << idx
				}
			case 0x21, 0x22:
				L := in.imm1
				if L < 64 {
					if gdepth > 0 && gdepth-1 < len(scopeWritten) {
						scopeWritten[gdepth-1] |= 1 << L
					}
					if nonNeg&(1<<L) != 0 {
						wasGuarded := curGuarded&(1<<L) != 0
						curGuarded &^= 1 << L
						safe := false
						if k >= 1 {
							if cv, ok := readI32Const(insts[k-1]); ok && cv >= 0 {
								safe = true
							}
						}
						if !safe && wasGuarded && k >= 3 &&
							insts[k-1].op == 0x6a &&
							insts[k-3].op == 0x20 && insts[k-3].imm1 == L {
							if cv, ok := readI32Const(insts[k-2]); ok && cv == 1 {
								safe = true
							}
						}
						if !safe {
							nonNeg &^= 1 << L
						}
					}
				}
			}
		}
	}

	matchLenAt := func(pos int, le lenExpr) (int, bool) {
		if pos >= len(insts) || insts[pos].op != 0x20 {
			return 0, false
		}
		if !le.isStruct {
			if insts[pos].imm1 == le.lenLocal {
				return pos + 1, true
			}
			return 0, false
		}
		l := insts[pos].imm1
		if l != le.arr1 && l != le.arr2 {
			return 0, false
		}
		p := pos + 1
		if p < len(insts) && insts[p].op == 0xd4 {
			p++
		}
		if p < len(insts) && insts[p].op == 0xfb && insts[p].sub == 2 && insts[p].imm1 == le.typeIdx && insts[p].imm2 == le.fieldIdx {
			return p + 1, true
		}
		return 0, false
	}

	type delSpan struct {
		start, end int
	}
	var dels []delSpan
	for k := 0; k < len(insts); k++ {
		idx, le, ok := matchGuard(k)
		if !ok {
			continue
		}
		j := k + 1
		if j >= len(insts) {
			continue
		}
		isNonNeg := idx < 64 && nonNeg&(1<<idx) != 0

		// Pattern 1: local.get idx; i32.const 0; i32.lt_s; local.get idx; <len>; i32.ge_s; i32.or; if(void); unreachable; end
		if j+9 < len(insts) &&
			insts[j].op == 0x20 && insts[j].imm1 == idx &&
			insts[j+2].op == 0x48 &&
			insts[j+3].op == 0x20 && insts[j+3].imm1 == idx {
			if c0, ok0 := readI32Const(insts[j+1]); ok0 && c0 == 0 {
				if next, ok := matchLenAt(j+4, le); ok && next+4 < len(insts) &&
					insts[next].op == 0x4e &&
					insts[next+1].op == 0x72 &&
					isVoidIf(insts[next+2]) &&
					insts[next+3].op == 0x00 &&
					insts[next+4].op == 0x0b {
					if isNonNeg {
						dels = append(dels, delSpan{insts[j].start, insts[next+4].end})
					} else {
						dels = append(dels, delSpan{insts[j+3].start, insts[next+1].end})
					}
					k = next + 4
					continue
				}
			}
		}

		// Pattern 2: local.get idx; <len>; i32.ge_u; if(void); unreachable; end
		if isNonNeg && j+5 < len(insts) && insts[j].op == 0x20 && insts[j].imm1 == idx {
			if next, ok := matchLenAt(j+1, le); ok && next+3 < len(insts) &&
				insts[next].op == 0x4f &&
				isVoidIf(insts[next+1]) &&
				insts[next+2].op == 0x00 &&
				insts[next+3].op == 0x0b {
				dels = append(dels, delSpan{insts[j].start, insts[next+3].end})
				k = next + 3
				continue
			}
		}
	}

	if len(dels) == 0 {
		return fn, false
	}
	out := make([]byte, 0, len(body))
	pos := 0
	for _, d := range dels {
		out = append(out, body[pos:d.start]...)
		pos = d.end
	}
	out = append(out, body[pos:]...)
	fn.BodyBytes = out
	return fn, true
}

// inlineColdGuardedFastPathFunc performs cold-branch partial inlining on calls
// to medium/large helpers (like MoonBit's Array::push, 200-2000 bytes) whose
// body has the form:
//
//	<read-only preamble producing i32 cold condition>
//	if (void)
//	  <large cold body, e.g. realloc / panic>
//	end
//	<tiny straight-line fast tail>
//	end
//
// At each callsite `call $F`, this rewrites the call to:
//
//	<store args to p0..pN>
//	<remapped preamble>
//	if (result R)
//	  local.get p0 .. local.get pN; call $F
//	else
//	  <remapped fast tail>
//	end
//
// Only locals actually referenced by the preamble or fast tail are allocated in
// the caller (reused across all callsites of $F in the same caller), so cold
// realloc locals never inflate caller register pressure.
func inlineColdGuardedFastPathFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, importedFuncs, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(fn.BodyBytes) > 8192 {
		return fn, false
	}
	singleByteResultBT := func(vt wasm.ValType) (byte, bool) {
		switch vt {
		case wasm.I32:
			return 0x7f, true
		case wasm.I64:
			return 0x7e, true
		case wasm.F32:
			return 0x7d, true
		case wasm.F64:
			return 0x7c, true
		default:
			return 0, false
		}
	}

	type coldSplitCand struct {
		ft           *wasm.CompType
		body         []byte
		preamble     []srInst
		tail         []srInst
		localMap     [64]uint32
		nonNullMsk   uint64
		paramLocals  []uint32
		needInit     []uint32
		needInitType []wasm.ValType
		resultBT     byte
		estBytes     int
	}

	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	var addedRuns []wasm.LocalRun
	var cands map[uint32]*coldSplitCand
	inlinedSites := 0
	addedBytes := 0

	// Helper to look up declared local ValType in callee.
	calleeLocalType := func(cft *wasm.CompType, cfn wasm.Func, idx uint32) (wasm.ValType, bool) {
		if int(idx) < len(cft.Params) {
			return cft.Params[idx], true
		}
		cur := uint32(len(cft.Params))
		for _, run := range cfn.Locals.Runs {
			if idx < cur+run.Count {
				return run.Type, true
			}
			cur += run.Count
		}
		return wasm.I32, false
	}

	for _, ins := range insts {
		if ins.op != 0x10 || ins.imm1 == selfIdx || ins.imm1 < importedFuncs {
			continue
		}
		calleeLocalIdx := int(ins.imm1 - importedFuncs)
		if calleeLocalIdx < 0 || calleeLocalIdx >= len(m.Code) {
			continue
		}
		if cands != nil {
			if c, seen := cands[ins.imm1]; seen {
				if c != nil && inlinedSites < 16 && addedBytes+c.estBytes <= 1536 {
					inlinedSites++
					addedBytes += c.estBytes
				}
				continue
			}
		}
		if cands == nil {
			cands = make(map[uint32]*coldSplitCand, 4)
		}
		callee := m.Code[calleeLocalIdx]
		if len(callee.BodyBytes) < 80 || len(callee.BodyBytes) > 2048 {
			cands[ins.imm1] = nil
			continue
		}
		calleeFT, ok := m.LocalFuncType(calleeLocalIdx)
		if !ok || len(calleeFT.Params) == 0 || len(calleeFT.Params) > 4 || len(calleeFT.Results) > 1 {
			cands[ins.imm1] = nil
			continue
		}
		resBT := byte(0x40)
		if len(calleeFT.Results) == 1 {
			bt, ok := singleByteResultBT(calleeFT.Results[0])
			if !ok {
				cands[ins.imm1] = nil
				continue
			}
			resBT = bt
		}
		cInsts, ok := decodeSRInstsInto(callee.BodyBytes, nil)
		if !ok || len(cInsts) < 6 || cInsts[len(cInsts)-1].op != 0x0b {
			cands[ins.imm1] = nil
			continue
		}

		// 1. Scan read-only preamble until the first `if (void)` (0x04 0x40),
		// tracking exact stack height so the preamble leaves exactly 1 condition value.
		ifIdx := -1
		preOK := true
		preHeight := 0
		for k := 0; k < len(cInsts)-1 && k < 24; k++ {
			ci := cInsts[k]
			if ci.op == 0x04 && ci.end == ci.start+2 && callee.BodyBytes[ci.start+1] == 0x40 {
				if preHeight == 1 {
					ifIdx = k
				} else {
					preOK = false
				}
				break
			}
			var pops, pushes int
			switch ci.op {
			case 0x20, 0x41, 0x42:
				pops, pushes = 0, 1
			case 0x21:
				pops, pushes = 1, 0
			case 0x22, 0xd1, 0xd4, 0x45, 0x50:
				pops, pushes = 1, 1
			case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
				0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
				0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78:
				pops, pushes = 2, 1
			case 0xfb:
				if ci.sub == 2 || ci.sub == 3 || ci.sub == 4 || ci.sub == 15 {
					pops, pushes = 1, 1
				} else {
					preOK = false
				}
			default:
				preOK = false
			}
			if !preOK || preHeight < pops {
				preOK = false
				break
			}
			preHeight = preHeight - pops + pushes
		}
		if !preOK || ifIdx < 2 {
			cands[ins.imm1] = nil
			continue
		}
		// Ensure preamble does NOT overwrite any parameter local (so the cold call can pass original params).
		nParams := uint32(len(calleeFT.Params))
		for k := 0; k < ifIdx; k++ {
			if (cInsts[k].op == 0x21 || cInsts[k].op == 0x22) && cInsts[k].imm1 < nParams {
				preOK = false
				break
			}
		}
		if !preOK {
			cands[ins.imm1] = nil
			continue
		}

		// 2. Find matching `end` of `if (void)` at depth 0; reject if there is an `else` at depth 0.
		depth := 1
		coldEndIdx := -1
		hasTopElse := false
		for k := ifIdx + 1; k < len(cInsts)-1; k++ {
			switch cInsts[k].op {
			case 0x02, 0x03, 0x04:
				depth++
			case 0x05:
				if depth == 1 {
					hasTopElse = true
				}
			case 0x0b:
				depth--
				if depth == 0 {
					coldEndIdx = k
				}
			}
			if coldEndIdx >= 0 || hasTopElse {
				break
			}
		}
		if coldEndIdx < 0 || hasTopElse {
			cands[ins.imm1] = nil
			continue
		}
		coldBytes := cInsts[coldEndIdx].end - cInsts[ifIdx].start
		if coldBytes < 48 {
			cands[ins.imm1] = nil
			continue
		}

		// 3. Validate fast tail: straight-line, small (<= 30 insts, <= 96 bytes), zero calls/branches.
		tail := cInsts[coldEndIdx+1 : len(cInsts)-1]
		if len(tail) == 0 || len(tail) > 30 {
			cands[ins.imm1] = nil
			continue
		}
		tailBytes := tail[len(tail)-1].end - tail[0].start
		if tailBytes > 96 {
			cands[ins.imm1] = nil
			continue
		}
		tailOK := true
		for _, ti := range tail {
			switch ti.op {
			case 0x1a, 0x1b, 0x20, 0x21, 0x22, 0x41, 0x42, 0x43, 0x44, 0xd0, 0xd1, 0xd3, 0xd4,
				0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
				0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
				0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78:
			case 0xfb:
				switch ti.sub {
				case 2, 3, 4, 5, 11, 12, 13, 14, 15, 26, 27, 28, 29, 30:
				default:
					tailOK = false
				}
			default:
				tailOK = false
			}
			if !tailOK {
				break
			}
		}
		if !tailOK {
			cands[ins.imm1] = nil
			continue
		}

		// 4. Collect ONLY locals referenced in preamble + tail and verify their types are valid.
		var usedLocs [64]bool
		usedCount := 0
		for p := uint32(0); p < nParams; p++ {
			usedLocs[p] = true
			usedCount++
		}
		var writtenBeforeRead [64]bool
		var readBeforeWrite [64]bool
		locOverflow := false
		scanLocs := func(seq []srInst) {
			for _, si := range seq {
				switch si.op {
				case 0x20:
					if si.imm1 >= 64 {
						locOverflow = true
						return
					}
					if !usedLocs[si.imm1] {
						usedLocs[si.imm1] = true
						usedCount++
					}
					if si.imm1 >= nParams && !writtenBeforeRead[si.imm1] {
						readBeforeWrite[si.imm1] = true
					}
				case 0x21, 0x22:
					if si.imm1 >= 64 {
						locOverflow = true
						return
					}
					if !usedLocs[si.imm1] {
						usedLocs[si.imm1] = true
						usedCount++
					}
					if si.imm1 >= nParams && !readBeforeWrite[si.imm1] {
						writtenBeforeRead[si.imm1] = true
					}
				}
			}
		}
		scanLocs(cInsts[:ifIdx])
		scanLocs(tail)
		if locOverflow || usedCount > 10 || nextLocal+uint32(usedCount) > 60 {
			cands[ins.imm1] = nil
			continue
		}

		// Allocate caller locals for params + referenced non-param locals.
		var localMap [64]uint32
		var nonNullMsk uint64
		paramLocals := make([]uint32, nParams)
		var needInit []uint32
		var needInitType []wasm.ValType
		var candRuns []wasm.LocalRun
		calleeTypeIdx := m.FuncTypes[calleeLocalIdx]
		typesOK := true
		tmpNext := nextLocal
		for p := uint32(0); p < nParams; p++ {
			pt := resolveRecValType(m, calleeTypeIdx.Index, calleeFT.Params[p])
			if pt == wasm.V128 {
				typesOK = false
				break
			}
			// Make non-null ref params nullable in caller local declarations.
			locVT := pt
			if pt.Kind() == wasm.ValRef && !pt.Ref().Nullable() {
				locVT = wasm.RefVal(wasm.Ref(true, pt.Ref().Heap(), pt.Ref().Exact()))
				if p < 64 {
					nonNullMsk |= 1 << p
				}
			}
			localMap[p] = tmpNext
			paramLocals[p] = tmpNext
			candRuns = append(candRuns, wasm.LocalRun{Count: 1, Type: locVT})
			tmpNext++
		}
		if typesOK {
			// Deterministic order for non-param locals.
			for orig := nParams; orig < 64; orig++ {
				if !usedLocs[orig] {
					continue
				}
				lt, ok := calleeLocalType(calleeFT, callee, orig)
				if !ok || lt == wasm.V128 {
					typesOK = false
					break
				}
				lt = resolveRecValType(m, calleeTypeIdx.Index, lt)
				locVT := lt
				if lt.Kind() == wasm.ValRef && !lt.Ref().Nullable() {
					locVT = wasm.RefVal(wasm.Ref(true, lt.Ref().Heap(), lt.Ref().Exact()))
					nonNullMsk |= 1 << orig
				}
				localMap[orig] = tmpNext
				candRuns = append(candRuns, wasm.LocalRun{Count: 1, Type: locVT})
				if readBeforeWrite[orig] {
					needInit = append(needInit, tmpNext)
					needInitType = append(needInitType, locVT)
				}
				tmpNext++
			}
		}
		estBytes := (cInsts[ifIdx-1].end - cInsts[0].start) + tailBytes + int(nParams)*6 + 16
		if !typesOK || inlinedSites >= 16 || addedBytes+estBytes > 1536 {
			cands[ins.imm1] = nil
			continue
		}
		nextLocal = tmpNext
		addedRuns = append(addedRuns, candRuns...)
		cands[ins.imm1] = &coldSplitCand{
			ft:           calleeFT,
			body:         callee.BodyBytes,
			preamble:     cInsts[:ifIdx],
			tail:         tail,
			localMap:     localMap,
			nonNullMsk:   nonNullMsk,
			paramLocals:  paramLocals,
			needInit:     needInit,
			needInitType: needInitType,
			resultBT:     resBT,
			estBytes:     estBytes,
		}
		inlinedSites++
		addedBytes += estBytes
	}

	if inlinedSites == 0 {
		return fn, false
	}

	emitRemapped := func(out []byte, c *coldSplitCand, seq []srInst) []byte {
		for _, si := range seq {
			switch si.op {
			case 0x20, 0x21, 0x22:
				mapped := c.localMap[si.imm1]
				out = append(out, si.op)
				out = appendULEB32(out, mapped)
				// If original local was non-null ref param/local stored in nullable caller local,
				// append ref.as_non_null on local.get AND local.tee!
				if (si.op == 0x20 || si.op == 0x22) && si.imm1 < 64 && c.nonNullMsk&(1<<si.imm1) != 0 {
					out = append(out, 0xd4)
				}
			default:
				out = append(out, c.body[si.start:si.end]...)
			}
		}
		return out
	}

	out := make([]byte, 0, len(fn.BodyBytes)+addedBytes+inlinedSites*16)
	sitesLeft := 16
	bytesLeft := 1536
	for _, ins := range insts {
		if ins.op == 0x10 && sitesLeft > 0 {
			if c := cands[ins.imm1]; c != nil && c.estBytes <= bytesLeft {
				sitesLeft--
				bytesLeft -= c.estBytes
				// Pop args into param locals in reverse order.
				for p := len(c.paramLocals) - 1; p >= 0; p-- {
					out = append(out, 0x21)
					out = appendULEB32(out, c.paramLocals[p])
				}
				// Default-init any declared local read before written.
				for di, loc := range c.needInit {
					out = appendDefaultValue(out, c.needInitType[di])
					out = append(out, 0x21)
					out = appendULEB32(out, loc)
				}
				// Emit remapped preamble (leaves cold-path i32 condition on stack).
				out = emitRemapped(out, c, c.preamble)
				// if (resultBT) { cold: call original $F } else { fast tail } end
				out = append(out, 0x04, c.resultBT)
				for p, ploc := range c.paramLocals {
					out = append(out, 0x20)
					out = appendULEB32(out, ploc)
					if c.ft.Params[p].Kind() == wasm.ValRef && !c.ft.Params[p].Ref().Nullable() {
						out = append(out, 0xd4)
					}
				}
				out = append(out, 0x10)
				out = appendULEB32(out, ins.imm1)
				out = append(out, 0x05) // else
				out = emitRemapped(out, c, c.tail)
				out = append(out, 0x0b) // end
				continue
			}
		}
		out = append(out, fn.BodyBytes[ins.start:ins.end]...)
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// inlineRecursiveBaseCaseFunc specializes self-recursive callsites (`call $self`)
// by inlining ONLY the function's trivial base case (null-ref guard, param-eq
// guard, or ADT tag-0 leaf arm) at each callsite. Unlike full 1-level self-inlining,
// this adds ~18 bytes per callsite, works on functions up to 1,024 bytes and 1..3
// params, and eliminates 50%+ of recursive BL calls and caller-saved spills.
func inlineRecursiveBaseCaseFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) == 0 || len(ft.Params) > 3 || len(ft.Results) != 1 || len(fn.BodyBytes) < 12 || len(fn.BodyBytes) > 1024 {
		return fn, false
	}
	body := fn.BodyBytes
	// Count self-calls and reject if 0 or > 8.
	selfCalls := 0
	for _, in := range insts {
		if in.op == 0x10 && in.imm1 == selfIdx {
			selfCalls++
		}
	}
	if selfCalls == 0 || selfCalls > 8 {
		return fn, false
	}
	appendSLEB33 := func(dst []byte, v int64) []byte {
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
				return append(dst, b)
			}
			dst = append(dst, b|0x80)
		}
	}
	ownerTypeIdx := uint32(0)
	if selfIdx >= uint32(m.ImportedFuncCount()) {
		li := int(selfIdx) - m.ImportedFuncCount()
		if li >= 0 && li < len(m.FuncTypes) {
			ownerTypeIdx = m.FuncTypes[li].Index
		}
	}
	resVT := resolveRecValType(m, ownerTypeIdx, ft.Results[0])
	var resBT []byte
	switch resVT {
	case wasm.I32:
		resBT = []byte{0x7f}
	case wasm.I64:
		resBT = []byte{0x7e}
	default:
		if resVT.Kind() == wasm.ValRef && resVT.Ref().Nullable() {
			ht := resVT.Ref().Heap()
			if ht.Kind() == wasm.HeapTypeIndex {
				resBT = append([]byte{0x63}, appendSLEB33(nil, int64(ht.Type().Index))...)
			} else {
				return fn, false
			}
		} else {
			return fn, false
		}
	}

	readI32Const := func(in srInst) (int32, bool) {
		if in.op != 0x41 {
			return 0, false
		}
		r := wasm.NewReader(body[in.start+1 : in.end])
		v, err := r.I32()
		return v, err == nil
	}
	isVoidIf := func(in srInst) bool {
		return in.op == 0x04 && in.end == in.start+2 && body[in.start+1] == 0x40
	}

	// Base case representation:
	//   kind 1: param 0 is null -> return baseExprBytes (e.g. ref.null $T or i32.const C)
	//   kind 2: param pA == param pB (i32) -> return baseExprBytes (i32.const C)
	//   kind 3: param p0.tag == 0 -> return baseExprBytes (i32.const C) OR p0.(castType).valField
	baseKind := 0
	var pA, pB uint32
	var baseExpr []byte
	var tagType, tagField uint32
	var hasCast bool
	var castType uint32
	var valType, valField uint32
	var baseIsConst bool

	// Match Kind 1: `local.get 0; ref.is_null; if (result R) { <const/ref.null> } else { ... } end; end`
	// or `local.get 0; ref.is_null; if (void) { <const/ref.null>; return } end`
	if len(insts) >= 8 && insts[0].op == 0x20 && insts[0].imm1 == 0 && insts[1].op == 0xd1 && insts[2].op == 0x04 {
		if isVoidIf(insts[2]) {
			if (insts[3].op == 0x41 || insts[3].op == 0x42 || insts[3].op == 0xd0) && insts[4].op == 0x0f && insts[5].op == 0x0b {
				baseKind = 1
				baseExpr = body[insts[3].start:insts[3].end]
			}
		} else if (insts[3].op == 0x41 || insts[3].op == 0x42 || insts[3].op == 0xd0) && insts[4].op == 0x05 {
			// Verify matching `end` of `if` is the second-to-last instruction (followed only by func `end`).
			depth := 1
			endIdx := -1
			for k := 5; k < len(insts); k++ {
				switch insts[k].op {
				case 0x02, 0x03, 0x04:
					depth++
				case 0x0b:
					depth--
					if depth == 0 {
						endIdx = k
					}
				}
				if endIdx >= 0 {
					break
				}
			}
			if endIdx == len(insts)-2 && insts[len(insts)-1].op == 0x0b {
				baseKind = 1
				baseExpr = body[insts[3].start:insts[3].end]
			}
		}
	}

	// Match Kind 2: `local.get pA; local.get pB; i32.eq; if ...`
	if baseKind == 0 && resVT == wasm.I32 && len(insts) >= 8 &&
		insts[0].op == 0x20 && int(insts[0].imm1) < len(ft.Params) &&
		insts[1].op == 0x20 && int(insts[1].imm1) < len(ft.Params) &&
		insts[2].op == 0x46 && insts[3].op == 0x04 {
		if isVoidIf(insts[3]) && insts[4].op == 0x41 && insts[5].op == 0x0f && insts[6].op == 0x0b {
			baseKind = 2
			pA, pB = insts[0].imm1, insts[1].imm1
			baseExpr = body[insts[4].start:insts[4].end]
		} else if insts[3].end == insts[3].start+2 && body[insts[3].start+1] == 0x7f &&
			insts[4].op == 0x41 && insts[5].op == 0x05 {
			depth := 1
			endIdx := -1
			for k := 6; k < len(insts); k++ {
				switch insts[k].op {
				case 0x02, 0x03, 0x04:
					depth++
				case 0x0b:
					depth--
					if depth == 0 {
						endIdx = k
					}
				}
				if endIdx >= 0 {
					break
				}
			}
			if endIdx == len(insts)-2 && insts[len(insts)-1].op == 0x0b {
				baseKind = 2
				pA, pB = insts[0].imm1, insts[1].imm1
				baseExpr = body[insts[4].start:insts[4].end]
			}
		}
	}

	// Match Kind 3a: `local.get 0; [ref.as_non_null;] struct.get $Base $tagF; [local.tee $t;] (i32.eqz | i32.const 0; i32.eq); if (result i32) { i32.const C } else { ... } end; end`
	if baseKind == 0 && resVT == wasm.I32 && len(insts) >= 10 && insts[0].op == 0x20 && insts[0].imm1 == 0 {
		k := 1
		if k < len(insts) && insts[k].op == 0xd4 {
			k++
		}
		if k+4 < len(insts) && insts[k].op == 0xfb && insts[k].sub == 2 {
			bt, bf := insts[k].imm1, insts[k].imm2
			k++
			if k < len(insts) && insts[k].op == 0x22 {
				k++
			}
			condOK := false
			if k < len(insts) && insts[k].op == 0x45 {
				condOK = true
				k++
			} else if k+1 < len(insts) && insts[k+1].op == 0x46 {
				if cv, ok := readI32Const(insts[k]); ok && cv == 0 {
					condOK = true
					k += 2
				}
			}
			if condOK && k+2 < len(insts) && insts[k].op == 0x04 && insts[k].end == insts[k].start+2 && body[insts[k].start+1] == 0x7f &&
				insts[k+1].op == 0x41 && insts[k+2].op == 0x05 {
				depth := 1
				endIdx := -1
				for j := k + 3; j < len(insts); j++ {
					switch insts[j].op {
					case 0x02, 0x03, 0x04:
						depth++
					case 0x0b:
						depth--
						if depth == 0 {
							endIdx = j
						}
					}
					if endIdx >= 0 {
						break
					}
				}
				if endIdx == len(insts)-2 && insts[len(insts)-1].op == 0x0b {
					baseKind = 3
					pA = 0
					tagType, tagField = bt, bf
					baseIsConst = true
					baseExpr = body[insts[k+1].start:insts[k+1].end]
				}
			}
		}
	}

	if baseKind == 0 {
		return fn, false
	}

	// Allocate temp locals for the call arguments (reused across all self-callsites).
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	if nextLocal+uint32(len(ft.Params)) > 60 {
		return fn, false
	}
	var addedRuns []wasm.LocalRun
	var argLocs [3]uint32
	var argNonNull [3]bool
	for p, pt := range ft.Params {
		if pt == wasm.V128 {
			return fn, false
		}
		locVT := resolveRecValType(m, ownerTypeIdx, pt)
		if locVT.Kind() == wasm.ValRef && !locVT.Ref().Nullable() {
			locVT = wasm.RefVal(wasm.Ref(true, locVT.Ref().Heap(), locVT.Ref().Exact()))
			argNonNull[p] = true
		}
		argLocs[p] = nextLocal
		addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: locVT})
		nextLocal++
	}

	out := make([]byte, 0, len(body)+selfCalls*32)
	for _, in := range insts {
		if in.op == 0x10 && in.imm1 == selfIdx {
			// Pop args into temp locals in reverse order.
			for p := len(ft.Params) - 1; p >= 0; p-- {
				out = append(out, 0x21)
				out = appendULEB32(out, argLocs[p])
			}
			// Emit base-case condition.
			switch baseKind {
			case 1:
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[0])
				out = append(out, 0xd1) // ref.is_null
			case 2:
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[pA])
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[pB])
				out = append(out, 0x46) // i32.eq
			case 3:
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[pA])
				if argNonNull[pA] {
					out = append(out, 0xd4)
				}
				out = append(out, 0xfb, 0x02)
				out = appendULEB32(out, tagType)
				out = appendULEB32(out, tagField)
				out = append(out, 0x45) // i32.eqz
			}
			// if (result R)
			out = append(out, 0x04)
			out = append(out, resBT...)
			// Base-case result:
			if baseKind == 3 && !baseIsConst {
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[pA])
				if argNonNull[pA] {
					out = append(out, 0xd4)
				}
				if hasCast {
					out = append(out, 0xfb, 22) // ref.cast (non-null)
					out = appendSLEB33(out, int64(castType))
				}
				out = append(out, 0xfb, 0x02)
				out = appendULEB32(out, valType)
				out = appendULEB32(out, valField)
			} else {
				out = append(out, baseExpr...)
			}
			// else: call $self(args...)
			out = append(out, 0x05)
			for p := 0; p < len(ft.Params); p++ {
				out = append(out, 0x20)
				out = appendULEB32(out, argLocs[p])
				if argNonNull[p] {
					out = append(out, 0xd4)
				}
			}
			out = append(out, 0x10)
			out = appendULEB32(out, selfIdx)
			out = append(out, 0x0b)
			continue
		}
		out = append(out, body[in.start:in.end]...)
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}
