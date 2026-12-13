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
				if ivStart[d] < ls || ivEnd[d] > le || !canReuse[d] {
					if ls < ivStart[d] {
						ivStart[d] = ls
					}
					if le > ivEnd[d] {
						ivEnd[d] = le
					}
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
		ft         *wasm.CompType
		body       []byte
		insts      []srInst // excluding trailing function end
		baseLocal  uint32
		nonNullMsk uint64
		declTypes  []wasm.ValType
		needBlock  bool
		blockBT    byte
	}
	var cands map[uint32]*helperCand
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	var addedRuns []wasm.LocalRun
	inlinedSites := 0
	addedBytes := 0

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
				if c != nil && inlinedSites < 8 && addedBytes+len(c.body) <= 2048 {
					inlinedSites++
					addedBytes += len(c.body)
				}
				continue
			}
		}
		callee := m.Code[calleeLocalIdx]
		if len(callee.BodyBytes) == 0 || len(callee.BodyBytes) > 256 {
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
		if !ok || len(cInsts) < 2 || len(cInsts) > 80 || cInsts[len(cInsts)-1].op != 0x0b {
			if cands == nil {
				cands = make(map[uint32]*helperCand, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		// Verify declared locals are scalar (i32/i64/f32/f64) so zero-init is trivial
		// and does not inflate GC ref local register pressure in the caller.
		var declTypes []wasm.ValType
		declOK := true
		for _, run := range callee.Locals.Runs {
			if run.Type != wasm.I32 && run.Type != wasm.I64 && run.Type != wasm.F32 && run.Type != wasm.F64 {
				declOK = false
				break
			}
			for k := uint32(0); k < run.Count; k++ {
				declTypes = append(declTypes, run.Type)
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
		for ck, ci := range cInsts[:len(cInsts)-1] {
			switch ci.op {
			case 0x02, 0x03, 0x04:
				ctrlDepth++
			case 0x0b:
				if ctrlDepth == 0 {
					eligible = false
				} else {
					ctrlDepth--
				}
			case 0x10: // direct call: allow only cold terminating `call $panic; unreachable`
				if ci.imm1 == ins.imm1 || !(ck+1 < len(cInsts) && cInsts[ck+1].op == 0x00) {
					eligible = false
				}
			case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x11, 0x12, 0x13, 0x14, 0x15, 0x18, 0x19, 0x1f, 0xd5, 0xd6:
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
		blockBT := byte(0x40)
		if eligible && needBlock && len(calleeFT.Results) == 1 {
			bt, ok := singleByteResultBT(calleeFT.Results[0])
			if !ok {
				eligible = false
			} else {
				blockBT = bt
			}
		}
		if cands == nil {
			cands = make(map[uint32]*helperCand, 4)
		}
		if !eligible || inlinedSites >= 8 || addedBytes+len(callee.BodyBytes) > 2048 {
			cands[ins.imm1] = nil
			continue
		}

		base := nextLocal
		var nnMask uint64
		for pIdx, pt := range calleeFT.Params {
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
		for _, dt := range declTypes {
			addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: dt})
			nextLocal++
		}
		cands[ins.imm1] = &helperCand{
			ft:         calleeFT,
			body:       callee.BodyBytes,
			insts:      cInsts[:len(cInsts)-1],
			baseLocal:  base,
			nonNullMsk: nnMask,
			declTypes:  declTypes,
			needBlock:  needBlock,
			blockBT:    blockBT,
		}
		inlinedSites++
		addedBytes += len(callee.BodyBytes)
	}

	if inlinedSites == 0 {
		return fn, false
	}

	out := make([]byte, 0, len(fn.BodyBytes)+addedBytes+inlinedSites*16)
	sitesLeft := 8
	bytesLeft := 2048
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
					out = appendDefaultValue(out, dt)
					out = append(out, 0x21)
					out = appendULEB32(out, c.baseLocal+uint32(len(c.ft.Params)+di))
				}
				if c.needBlock {
					out = append(out, 0x02, c.blockBT)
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
			case 0x12:
				if pi.imm1 == selfIdx {
					callsBack = true
				}
			case 0x10:
				if pi.imm1 == selfIdx {
					// Check if tail-position call in peer (followed by return or end chain to func end).
					if pk+1 < len(pInsts) && (pInsts[pk+1].op == 0x0f || pInsts[pk+1].op == 0x0b) {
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
					if pi.op == 0x10 && pi.imm1 == selfIdx && (pk == len(c.insts)-1 || c.insts[pk+1].op == 0x0f || c.insts[pk+1].op == 0x0b) {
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
		var writtenFields [64]bool // conservative: fieldIdx < 64 written by any struct.set in loop
		anyStructSetBigField := false
		var derefAtEntry [64]bool // localIdx dereferenced unconditionally at depth 0 before any branch
		seenBranchAt0 := false

		for k := i + 1; k < len(insts); k++ {
			in := insts[k]
			switch in.op {
			case 0x02, 0x03, 0x04:
				if in.op == 0x03 {
					hasInnerLoop = true
				}
				if depth == 0 && in.op == 0x04 {
					seenBranchAt0 = true
				}
				depth++
			case 0x06, 0x1f:
				hasEH = true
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
					if in.imm2 < 64 {
						writtenFields[in.imm2] = true
					} else {
						anyStructSetBigField = true
					}
				case 24, 25: // br_on_cast
					if depth == 0 {
						seenBranchAt0 = true
					}
				}
			}
		}
	loopScanned:
		if endIdx < 0 || hasEH || hasCall || hasInnerLoop {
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
				if anyStructSetBigField || (fidx < 64 && writtenFields[fidx]) {
					continue
				}
			}
			// Determine result ValType of struct.get*
			var resVT wasm.ValType
			if fld.Storage().Packed() {
				resVT = wasm.I32
			} else {
				resVT = fld.Storage().Val()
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
			// Scan a tiny condition sequence (up to 8 pure scalar ops) leading to `if (result T)`.
			ifIdx := -1
			condOK := true
			for k := i + 2; k < len(insts) && k <= i+10; k++ {
				op := insts[k].op
				if op == 0x04 {
					ifIdx = k
					break
				}
				switch op {
				case 0x20, 0x41, 0x42, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
					0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
				default:
					condOK = false
				}
				if !condOK {
					break
				}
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
					if ok && st.Comp.Kind == wasm.CompStruct && len(st.Comp.Fields) == 1 {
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
	// Group referenced functions by conservative (paramCount, resultCount) compatibility
	// against each CompFunc type: if a referenced function f has the exact same typeIdx
	// OR the same (paramCount, resultCount) arity (which conservatively covers both
	// canonical ISO-recursive equality and function subtyping), count it as a possible
	// target for typeIdx.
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
		fP, fR := len(fst.Comp.Params), len(fst.Comp.Results)
		for tidx := uint32(0); tidx < totalTypes; tidx++ {
			tst, ok := m.TypeSubType(tidx)
			if !ok || tst.Comp.Kind != wasm.CompFunc {
				continue
			}
			if tidx == fTypeIdx || (len(tst.Comp.Params) == fP && len(tst.Comp.Results) == fR) {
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
