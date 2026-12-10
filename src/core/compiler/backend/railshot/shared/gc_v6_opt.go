// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"bytes"
	"sync"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var srInstPool = sync.Pool{
	New: func() any {
		s := make([]srInst, 0, 128)
		return &s
	},
}

// OptimizeWasmGCModule runs general, spec-compliant WasmGC bytecode
// optimizations before frame-root planning and backend codegen:
//  1. Non-escaping struct local scalar replacement (with unread-field & dead-init elision)
//  2. Canonical top-tested loop rotation (2 branches/iter -> 1 branch/iter)
//  3. 1-level leaf base-case self-inlining for small recursive functions
//
// If any function is rewritten, it returns a shallow copy of m with a cloned
// Code slice and changed=true; the caller's *wasm.Module is never mutated.
func OptimizeWasmGCModule(m *wasm.Module) (*wasm.Module, bool) {
	return optimizeWasmGCModule(m, false)
}

// OptimizeWasmGCModuleInPlace is like OptimizeWasmGCModule, but mutates m.Code
// in place when the caller exclusively owns m (avoiding copying the entire
// wasm.Module struct).
func OptimizeWasmGCModuleInPlace(m *wasm.Module) bool {
	_, changed := optimizeWasmGCModule(m, true)
	return changed
}

func optimizeWasmGCModule(m *wasm.Module, inPlace bool) (*wasm.Module, bool) {
	if m == nil || len(m.Code) == 0 {
		return m, false
	}
	importedFuncs := uint32(m.ImportedFuncCount())
	var cloned []wasm.Func
	bufPtr := srInstPool.Get().(*[]srInst)
	instsBuf := *bufPtr
	for i := range m.Code {
		ft, ok := m.LocalFuncType(i)
		if !ok {
			continue
		}
		fn := m.Code[i]
		if len(fn.BodyBytes) == 0 {
			continue
		}
		changed := false
		body := fn.BodyBytes
		hasStructGet := bytes.Contains(body, []byte{0xfb, 0x02})
		canSR := hasStructGet && len(fn.Locals.Runs) > 0 && (bytes.Contains(body, []byte{0xfb, 0x00}) || bytes.Contains(body, []byte{0xfb, 0x01}))
		canRotate := bytes.Contains(body, []byte{0x03, 0x40}) && (bytes.Contains(body, []byte{0x0c, 0x01, 0x0b, 0x0b}) || bytes.Contains(body, []byte{0x02, 0x40, 0x03, 0x40}))
		canInlineRec := len(ft.Params) >= 1 && len(ft.Params) <= 2 && len(ft.Results) == 1 && len(body) <= 160 && len(body) >= 10 && bytes.IndexByte(body, 0x10) >= 0
		canCSE := hasStructGet && bytes.IndexByte(body, 0xd1) >= 0
		if !canSR && !canRotate && !canInlineRec && !canCSE {
			continue
		}

		// Decode once into pooled scratch buffer and only re-decode
		// when a pass rewrites fn.BodyBytes.
		insts, decoded := decodeSRInstsInto(body, instsBuf[:0])
		if decoded {
			instsBuf = insts
		} else {
			continue
		}

		if canSR {
			if f2, ok := scalarReplaceFunc(m, ft, fn, insts); ok {
				fn = f2
				changed = true
				insts, decoded = decodeSRInstsInto(fn.BodyBytes, instsBuf[:0])
				if decoded {
					instsBuf = insts
				} else {
					goto commit
				}
			}
		}
		if canRotate {
			for pass := 0; pass < 4; pass++ {
				f2, ok := rotateTopTestedLoopsFunc(fn, insts)
				if !ok {
					break
				}
				fn = f2
				changed = true
				insts, decoded = decodeSRInstsInto(fn.BodyBytes, instsBuf[:0])
				if decoded {
					instsBuf = insts
				} else {
					goto commit
				}
				if !bytes.Contains(fn.BodyBytes, []byte{0x0c, 0x01, 0x0b, 0x0b}) && !bytes.Contains(fn.BodyBytes, []byte{0x02, 0x40, 0x03, 0x40}) {
					break
				}
			}
		}
		if canInlineRec && len(fn.BodyBytes) <= 160 && len(fn.BodyBytes) >= 10 {
			recInlined := false
			if len(fn.BodyBytes) <= 96 {
				if f2, ok := inlineSelfRecursiveOneLevel(ft, fn, importedFuncs+uint32(i), insts); ok {
					fn = f2
					changed = true
					recInlined = true
					insts, decoded = decodeSRInstsInto(fn.BodyBytes, instsBuf[:0])
					if decoded {
						instsBuf = insts
					} else {
						goto commit
					}
				}
			}
			if !recInlined && len(ft.Params) == 1 {
				if f2, ok := inlineRecursiveLeafFunc(ft, fn, importedFuncs+uint32(i), insts); ok {
					fn = f2
					changed = true
					insts, decoded = decodeSRInstsInto(fn.BodyBytes, instsBuf[:0])
					if decoded {
						instsBuf = insts
					} else {
						goto commit
					}
				}
			}
		}
		if canCSE && bytes.Contains(fn.BodyBytes, []byte{0xfb, 0x02}) {
			if f2, ok := cseStructGetNullBranchFunc(m, ft, fn, insts); ok {
				fn = f2
				changed = true
			}
		}

	commit:
		if !changed {
			continue
		}
		if inPlace {
			m.Code[i] = fn
			if cloned == nil {
				cloned = m.Code
			}
			continue
		}
		if cloned == nil {
			cloned = make([]wasm.Func, len(m.Code))
			copy(cloned, m.Code)
		}
		cloned[i] = fn
	}
	*bufPtr = instsBuf[:0]
	srInstPool.Put(bufPtr)
	if cloned == nil {
		return m, false
	}
	if inPlace {
		return m, true
	}
	out := *m
	out.Code = cloned
	return &out, true
}

type srInst struct {
	start int
	end   int
	op    byte
	sub   uint32
	imm1  uint32
	imm2  uint32
}

type srCandidate struct {
	localIdx      uint32
	typeIdx       uint32
	fields        []wasm.FieldType
	escaped       bool
	writeCount    int
	fieldReadMask uint16
	fieldLocals   [16]uint32
}

type srRewriteKind uint8

const (
	srKeep srRewriteKind = iota
	srOmit
	srNewDefault
	srNewInit
	srFieldGet
	srFieldSet
)

type srRewrite struct {
	kind  srRewriteKind
	cand  int
	field uint32
}

func scalarReplaceFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(fn.BodyBytes) == 0 || !bytes.Contains(fn.BodyBytes, []byte{0xfb}) {
		return fn, false
	}

	nParams := uint32(len(ft.Params))
	nextLocal := nParams
	var candsBuf [8]srCandidate
	cands := candsBuf[:0]
	var localToCandArr [64]int8
	for k := range localToCandArr {
		localToCandArr[k] = -1
	}
	var localToCandMap map[uint32]int
	lookupCand := func(l uint32) (int, bool) {
		if l < uint32(len(localToCandArr)) {
			v := localToCandArr[l]
			return int(v), v >= 0
		}
		if localToCandMap == nil {
			return 0, false
		}
		v, ok := localToCandMap[l]
		return v, ok
	}

	for _, run := range fn.Locals.Runs {
		var structTypeIdx uint32
		var structFields []wasm.FieldType
		isCand := false
		if run.Type.Kind() == wasm.ValRef {
			rt := run.Type.Ref()
			if rt.Heap().Kind() == wasm.HeapTypeIndex {
				tidx := rt.Heap().Type().Index
				if st, ok := m.TypeSubType(tidx); ok && st.Comp.Kind == wasm.CompStruct &&
					len(st.Comp.Fields) >= 1 && len(st.Comp.Fields) <= 16 {
					allOK := true
					for _, fld := range st.Comp.Fields {
						if fld.Storage().Packed() {
							allOK = false
							break
						}
						vt := fld.Storage().Val()
						if vt.Kind() == wasm.ValNum {
							if wasm.EqualValType(vt, wasm.V128) {
								allOK = false
								break
							}
						} else if vt.Kind() == wasm.ValRef {
							if !vt.Ref().Nullable() {
								allOK = false
								break
							}
						} else {
							allOK = false
							break
						}
					}
					if allOK {
						structTypeIdx = tidx
						structFields = st.Comp.Fields
						isCand = true
					}
				}
			}
		}
		for k := uint32(0); k < run.Count; k++ {
			if isCand {
				idx := len(cands)
				cands = append(cands, srCandidate{
					localIdx: nextLocal,
					typeIdx:  structTypeIdx,
					fields:   structFields,
				})
				if nextLocal < uint32(len(localToCandArr)) {
					localToCandArr[nextLocal] = int8(idx)
				} else {
					if localToCandMap == nil {
						localToCandMap = make(map[uint32]int)
					}
					localToCandMap[nextLocal] = idx
				}
			}
			nextLocal++
		}
	}
	if len(cands) == 0 || len(cands) > 64 {
		return fn, false
	}

	if len(insts) == 0 {
		return fn, false
	}

	var rewritesBuf [256]srRewrite
	var rewrites []srRewrite
	if len(insts) <= len(rewritesBuf) {
		rewrites = rewritesBuf[:len(insts)]
	} else {
		rewrites = make([]srRewrite, len(insts))
	}
	var assigned uint64
	var ctrlStackBuf [32]uint64
	ctrlStack := ctrlStackBuf[:0]

	for i := 0; i < len(insts); i++ {
		ins := insts[i]
		switch ins.op {
		case 0x02, 0x03, 0x04:
			ctrlStack = append(ctrlStack, assigned)
		case 0x05:
			if len(ctrlStack) > 0 {
				assigned = ctrlStack[len(ctrlStack)-1]
			}
		case 0x0b:
			if len(ctrlStack) > 0 {
				assigned = ctrlStack[len(ctrlStack)-1]
				ctrlStack = ctrlStack[:len(ctrlStack)-1]
			}
		case 0x22:
			if ci, ok := lookupCand(ins.imm1); ok {
				cands[ci].escaped = true
			}
		case 0x21:
			ci, ok := lookupCand(ins.imm1)
			if !ok || cands[ci].escaped {
				continue
			}
			if i == 0 || insts[i-1].op != 0xfb || (insts[i-1].sub != 0 && insts[i-1].sub != 1) || insts[i-1].imm1 != cands[ci].typeIdx {
				cands[ci].escaped = true
				continue
			}
			cands[ci].writeCount++
			assigned |= 1 << uint(ci)
			rewrites[i-1] = srRewrite{kind: srOmit, cand: ci}
			if insts[i-1].sub == 1 {
				rewrites[i] = srRewrite{kind: srNewDefault, cand: ci}
			} else {
				rewrites[i] = srRewrite{kind: srNewInit, cand: ci}
			}
		case 0x20:
			ci, ok := lookupCand(ins.imm1)
			if !ok || cands[ci].escaped {
				continue
			}
			if assigned&(1<<uint(ci)) == 0 {
				cands[ci].escaped = true
				continue
			}
			if i+1 < len(insts) && insts[i+1].op == 0xfb && insts[i+1].sub == 2 && insts[i+1].imm1 == cands[ci].typeIdx {
				cands[ci].fieldReadMask |= 1 << insts[i+1].imm2
				rewrites[i] = srRewrite{kind: srOmit, cand: ci}
				rewrites[i+1] = srRewrite{kind: srFieldGet, cand: ci, field: insts[i+1].imm2}
				i++
				continue
			}
			if setIdx, ok := matchPureStructSetValue(insts, i, cands[ci].localIdx, cands[ci].typeIdx); ok {
				rewrites[i] = srRewrite{kind: srOmit, cand: ci}
				rewrites[setIdx] = srRewrite{kind: srFieldSet, cand: ci, field: insts[setIdx].imm2}
				continue
			}
			cands[ci].escaped = true
		}
	}

	surviving := 0
	for i := range cands {
		if !cands[i].escaped && cands[i].writeCount > 0 {
			surviving++
		}
	}
	if surviving == 0 {
		return fn, false
	}

	deadLocal := make(map[uint32]bool, surviving)
	for i := range cands {
		if !cands[i].escaped && cands[i].writeCount > 0 {
			deadLocal[cands[i].localIdx] = true
		}
	}
	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+surviving*4)
	curLocal := nParams
	for _, run := range fn.Locals.Runs {
		hasDead := false
		for k := uint32(0); k < run.Count; k++ {
			if deadLocal[curLocal+k] {
				hasDead = true
				break
			}
		}
		if !hasDead {
			newRuns = append(newRuns, run)
			curLocal += run.Count
			continue
		}
		for k := uint32(0); k < run.Count; k++ {
			if deadLocal[curLocal] {
				newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: wasm.I32})
			} else {
				newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: run.Type})
			}
			curLocal++
		}
	}
	for i := range cands {
		if cands[i].escaped || cands[i].writeCount == 0 {
			continue
		}
		for fi, fld := range cands[i].fields {
			if cands[i].fieldReadMask&(1<<uint(fi)) == 0 {
				continue
			}
			cands[i].fieldLocals[fi] = nextLocal
			newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: fld.Storage().Val()})
			nextLocal++
		}
	}
	if nextLocal > 65535 {
		return fn, false
	}

	out := make([]byte, 0, len(fn.BodyBytes)+surviving*16)
	for i, ins := range insts {
		rw := rewrites[i]
		if rw.kind != srKeep && (cands[rw.cand].escaped || cands[rw.cand].writeCount == 0) {
			rw.kind = srKeep
		}
		switch rw.kind {
		case srKeep:
			out = append(out, fn.BodyBytes[ins.start:ins.end]...)
		case srOmit:
		case srNewDefault:
			c := &cands[rw.cand]
			var overwrittenMask uint16
			for j := i + 1; j < len(insts); j++ {
				jr := rewrites[j]
				if jr.kind == srOmit && jr.cand == rw.cand {
					continue
				}
				if jr.kind == srFieldSet && jr.cand == rw.cand {
					overwrittenMask |= 1 << jr.field
					continue
				}
				op := insts[j].op
				if op <= 0x10 || (jr.kind == srFieldGet && jr.cand == rw.cand) {
					break
				}
			}
			for fi, fld := range c.fields {
				if c.fieldReadMask&(1<<uint(fi)) == 0 || overwrittenMask&(1<<uint(fi)) != 0 {
					continue
				}
				out = appendDefaultValue(out, fld.Storage().Val())
				out = append(out, 0x21)
				out = appendU32LEB(out, c.fieldLocals[fi])
			}
		case srNewInit:
			c := &cands[rw.cand]
			for fi := len(c.fields) - 1; fi >= 0; fi-- {
				if c.fieldReadMask&(1<<uint(fi)) == 0 {
					out = append(out, 0x1a)
					continue
				}
				out = append(out, 0x21)
				out = appendU32LEB(out, c.fieldLocals[fi])
			}
		case srFieldGet:
			c := &cands[rw.cand]
			out = append(out, 0x20)
			out = appendU32LEB(out, c.fieldLocals[rw.field])
		case srFieldSet:
			c := &cands[rw.cand]
			if c.fieldReadMask&(1<<rw.field) == 0 {
				out = append(out, 0x1a)
			} else {
				out = append(out, 0x21)
				out = appendU32LEB(out, c.fieldLocals[rw.field])
			}
		}
	}

	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	// Clean up trivial single-use synthetic field copies:
	//   local.get X; local.set F; ... local.get F -> ... local.get X
	if prop, ok := propagateSingleUseSyntheticLocals(fn.BodyBytes, cands); ok {
		fn.BodyBytes = prop
	}
	return fn, true
}

// propagateSingleUseSyntheticLocals eliminates trivial `local.get X; local.set F`
// followed closely by `local.get F` (with no intervening write to X or F, and
// only 1 write & 1 read of F in the entire function).
func propagateSingleUseSyntheticLocals(body []byte, cands []srCandidate) ([]byte, bool) {
	isSynth := make(map[uint32]bool)
	for i := range cands {
		if cands[i].escaped || cands[i].writeCount == 0 {
			continue
		}
		for fi := range cands[i].fields {
			if cands[i].fieldReadMask&(1<<uint(fi)) != 0 {
				isSynth[cands[i].fieldLocals[fi]] = true
			}
		}
	}
	if len(isSynth) == 0 {
		return body, false
	}
	var buf [128]srInst
	insts, ok := decodeSRInstsInto(body, buf[:0])
	if !ok {
		return body, false
	}
	reads := make(map[uint32]int)
	writes := make(map[uint32]int)
	for _, ins := range insts {
		if ins.op == 0x20 && isSynth[ins.imm1] {
			reads[ins.imm1]++
		} else if (ins.op == 0x21 || ins.op == 0x22) && isSynth[ins.imm1] {
			writes[ins.imm1]++
		}
	}
	omit := make([]bool, len(insts))
	replaceGet := make(map[int]uint32)
	changed := false
	for i := 1; i < len(insts); i++ {
		if insts[i].op != 0x21 || !isSynth[insts[i].imm1] {
			continue
		}
		f := insts[i].imm1
		if reads[f] != 1 || writes[f] != 1 {
			continue
		}
		if insts[i-1].op != 0x20 {
			continue
		}
		src := insts[i-1].imm1
		// Find the single `local.get f` before any control flow or write to src.
		for j := i + 1; j < len(insts) && j <= i+8; j++ {
			ins := insts[j]
			if ins.op == 0x20 && ins.imm1 == f {
				omit[i-1] = true
				omit[i] = true
				replaceGet[j] = src
				changed = true
				break
			}
			if ins.op <= 0x10 || ((ins.op == 0x21 || ins.op == 0x22) && ins.imm1 == src) {
				break
			}
		}
	}
	if !changed {
		return body, false
	}
	out := make([]byte, 0, len(body))
	for i, ins := range insts {
		if omit[i] {
			continue
		}
		if src, ok := replaceGet[i]; ok {
			out = append(out, 0x20)
			out = appendU32LEB(out, src)
			continue
		}
		out = append(out, body[ins.start:ins.end]...)
	}
	return out, true
}

// rotateTopTestedLoopsFunc rotates canonical top-tested Wasm loops:
//
//	block (void)
//	  loop (void)
//	    <A> <B> <i32_cmp>
//	    br_if 1
//	    <body>      (no br/br_if exiting the loop/block; ends with br 0)
//	    br 0
//	  end
//	end
//
// into a guarded bottom-tested loop (1 branch/iteration instead of 2):
//
//	<A> <B> <inverted_cmp>
//	if (void)
//	  loop (void)
//	    <body>
//	    <A> <B> <inverted_cmp>
//	    br_if 0
//	  end
//	end
func rotateTopTestedLoopsFunc(fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(fn.BodyBytes) < 14 || len(insts) < 8 {
		return fn, false
	}

	var out []byte
	pos := 0
	changed := false

	for i := 0; i+7 < len(insts); i++ {
		// Pattern B (Binaryen wasm-opt -O3 canonical loop):
		//   B1: loop (void) <A> <B> <cmp> i32.eqz if (void) <body> br 1 end end
		//   B2: loop (void) <A> <B> <cmp>         if (void) <body> br 1 end end
		//   B3: loop (void) <local.get> ref.is_null i32.eqz if (void) <body> br 1 end end
		if insts[i].op == 0x03 && fn.BodyBytes[insts[i].start+1] == 0x40 {
			var condBuf [24]byte
			var condEmit []byte
			bodyStartIdx := -1
			if i+8 < len(insts) &&
				isPureI32Leaf(insts[i+1]) && isPureI32Leaf(insts[i+2]) &&
				insts[i+4].op == 0x45 && insts[i+5].op == 0x04 && fn.BodyBytes[insts[i+5].start+1] == 0x40 {
				if invCmp, ok := invertI32Cmp(insts[i+3].op); ok {
					condEmit = append(condBuf[:0], fn.BodyBytes[insts[i+1].start:insts[i+2].end]...)
					condEmit = append(condEmit, invCmp)
					bodyStartIdx = i + 6
				}
			} else if i+7 < len(insts) &&
				isPureI32Leaf(insts[i+1]) && isPureI32Leaf(insts[i+2]) &&
				insts[i+4].op == 0x04 && fn.BodyBytes[insts[i+4].start+1] == 0x40 {
				if _, ok := invertI32Cmp(insts[i+3].op); ok {
					condEmit = fn.BodyBytes[insts[i+1].start:insts[i+3].end]
					bodyStartIdx = i + 5
				}
			} else if i+7 < len(insts) &&
				insts[i+1].op == 0x20 && insts[i+2].op == 0xd1 && insts[i+3].op == 0x45 &&
				insts[i+4].op == 0x04 && fn.BodyBytes[insts[i+4].start+1] == 0x40 {
				condEmit = fn.BodyBytes[insts[i+1].start:insts[i+3].end]
				bodyStartIdx = i + 5
			}
			if bodyStartIdx > 0 {
				depth := 0
				ifEnd := -1
				bodyOK := true
				for j := bodyStartIdx; j < len(insts); j++ {
					op := insts[j].op
					switch op {
					case 0x02, 0x03, 0x04:
						depth++
					case 0x05:
						if depth == 0 {
							bodyOK = false
						}
					case 0x0b:
						if depth == 0 {
							ifEnd = j
						} else {
							depth--
						}
					case 0x0c, 0x0d:
						if int(insts[j].imm1) >= depth {
							if !(depth == 0 && op == 0x0c && insts[j].imm1 == 1 && j+1 < len(insts) && insts[j+1].op == 0x0b) {
								bodyOK = false
							}
						}
					}
					if ifEnd >= 0 || !bodyOK {
						break
					}
				}
				if bodyOK && ifEnd >= bodyStartIdx+1 && ifEnd+1 < len(insts) &&
					insts[ifEnd-1].op == 0x0c && insts[ifEnd-1].imm1 == 1 && insts[ifEnd+1].op == 0x0b {
					if !changed {
						out = make([]byte, 0, len(fn.BodyBytes)+16)
						changed = true
					}
					out = append(out, fn.BodyBytes[pos:insts[i].start]...)
					bodyBytes := fn.BodyBytes[insts[bodyStartIdx].start:insts[ifEnd-1].start]

					out = append(out, condEmit...)
					out = append(out, 0x04, 0x40, 0x03, 0x40)
					out = append(out, bodyBytes...)
					out = append(out, condEmit...)
					out = append(out, 0x0d, 0x00, 0x0b, 0x0b)

					pos = insts[ifEnd+1].end
					i = ifEnd + 1
					continue
				}
			}
		}

		// Pattern A: block (0x02 0x40), loop (0x03 0x40)
		if insts[i].op != 0x02 || insts[i+1].op != 0x03 {
			continue
		}
		if fn.BodyBytes[insts[i].start+1] != 0x40 || fn.BodyBytes[insts[i+1].start+1] != 0x40 {
			continue
		}
		// Match pure condition: <A> <B> <invertible i32 cmp> br_if 1
		a, b, cmp, brif := insts[i+2], insts[i+3], insts[i+4], insts[i+5]
		if !isPureI32Leaf(a) || !isPureI32Leaf(b) {
			continue
		}
		invCmp, ok := invertI32Cmp(cmp.op)
		if !ok || brif.op != 0x0d || brif.imm1 != 1 {
			continue
		}
		// Find matching end of loop and end of block.
		depth := 0
		loopEnd := -1
		bodyOK := true
		for j := i + 6; j < len(insts); j++ {
			op := insts[j].op
			switch op {
			case 0x02, 0x03, 0x04:
				depth++
			case 0x0b:
				if depth == 0 {
					loopEnd = j
				} else {
					depth--
				}
			case 0x0c, 0x0d: // br / br_if
				// Allow the trailing `br 0` right before loopEnd; reject any
				// other branch targeting the loop or enclosing block.
				if int(insts[j].imm1) >= depth {
					if !(depth == 0 && op == 0x0c && insts[j].imm1 == 0 && j+1 < len(insts) && insts[j+1].op == 0x0b) {
						bodyOK = false
					}
				}
			}
			if loopEnd >= 0 || !bodyOK {
				break
			}
		}
		if !bodyOK || loopEnd < i+7 || loopEnd+1 >= len(insts) {
			continue
		}
		// Must have trailing `br 0` at loopEnd-1 and block `end` at loopEnd+1.
		if insts[loopEnd-1].op != 0x0c || insts[loopEnd-1].imm1 != 0 || insts[loopEnd+1].op != 0x0b {
			continue
		}

		// Emit prefix up to i, then the rotated guarded bottom-tested loop!
		if !changed {
			out = make([]byte, 0, len(fn.BodyBytes)+16)
			changed = true
		}
		out = append(out, fn.BodyBytes[pos:insts[i].start]...)
		condAB := fn.BodyBytes[a.start:b.end]
		bodyBytes := fn.BodyBytes[insts[i+6].start:insts[loopEnd-1].start]

		// <A> <B> <invCmp> if (void) loop (void) <body> <A> <B> <invCmp> br_if 0 end end
		out = append(out, condAB...)
		out = append(out, invCmp, 0x04, 0x40, 0x03, 0x40)
		out = append(out, bodyBytes...)
		out = append(out, condAB...)
		out = append(out, invCmp, 0x0d, 0x00, 0x0b, 0x0b)

		pos = insts[loopEnd+1].end
		i = loopEnd + 1
	}

	if !changed {
		return fn, false
	}
	out = append(out, fn.BodyBytes[pos:]...)
	fn.BodyBytes = out
	return fn, true
}

func isPureI32Leaf(ins srInst) bool {
	return ins.op == 0x20 || ins.op == 0x41
}

func invertI32Cmp(op byte) (byte, bool) {
	switch op {
	case 0x46: // i32.eq -> i32.ne
		return 0x47, true
	case 0x47: // i32.ne -> i32.eq
		return 0x46, true
	case 0x48: // i32.lt_s -> i32.ge_s
		return 0x4e, true
	case 0x49: // i32.lt_u -> i32.ge_u
		return 0x4f, true
	case 0x4a: // i32.gt_s -> i32.le_s
		return 0x4c, true
	case 0x4b: // i32.gt_u -> i32.le_u
		return 0x4d, true
	case 0x4c: // i32.le_s -> i32.gt_s
		return 0x4a, true
	case 0x4d: // i32.le_u -> i32.gt_u
		return 0x4b, true
	case 0x4e: // i32.ge_s -> i32.lt_s
		return 0x48, true
	case 0x4f: // i32.ge_u -> i32.lt_u
		return 0x49, true
	default:
		return 0, false
	}
}

// inlineRecursiveLeafFunc performs 1-level leaf base-case self-inlining for
// small 1-param, 1-result self-recursive functions that begin with:
//
//	local.get 0
//	(i32.eqz | ref.is_null)
//	if (void)
//	  <pure/alloc leaf expr not referencing local 0>
//	  return
//	end
//	<recursive body containing 1..2 `call selfIdx`>
//
// Eliminates ~50% of all recursive calls in divide-and-conquer / tree functions
// (e.g. BinaryTrees make_tree & check_tree, list traversals).
func inlineRecursiveLeafFunc(ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || len(fn.BodyBytes) > 160 || len(fn.BodyBytes) < 10 || len(insts) < 8 {
		return fn, false
	}
	paramType := ft.Params[0]
	resultType := ft.Results[0]
	// Match prologue leaf guard:
	//   [0] local.get 0
	//   [1] i32.eqz (0x45) OR ref.is_null (0xd1)
	//   [2] if (void) (0x04 0x40)
	if insts[0].op != 0x20 || insts[0].imm1 != 0 {
		return fn, false
	}
	condOp := insts[1].op
	if condOp != 0x45 && condOp != 0xd1 {
		return fn, false
	}
	if insts[2].op != 0x04 || fn.BodyBytes[insts[2].start+1] != 0x40 {
		return fn, false
	}
	// Find matching `end` of the leaf `if`, ensuring leaf body has no nested
	// control flow, no calls, does not reference local 0, and ends with `return`.
	ifEnd := -1
	for j := 3; j < len(insts); j++ {
		op := insts[j].op
		if op == 0x0b {
			ifEnd = j
			break
		}
		if op == 0x02 || op == 0x03 || op == 0x04 || op == 0x05 || op == 0x0c || op == 0x0d || op == 0x10 {
			return fn, false
		}
		if (op == 0x20 || op == 0x21 || op == 0x22) && insts[j].imm1 == 0 {
			return fn, false
		}
	}
	if ifEnd < 5 || insts[ifEnd-1].op != 0x0f {
		return fn, false
	}
	leafExpr := fn.BodyBytes[insts[3].start:insts[ifEnd-1].start]

	// Count self-calls in the remainder of the function (after ifEnd).
	selfCalls := 0
	for j := ifEnd + 1; j < len(insts); j++ {
		if insts[j].op == 0x10 && insts[j].imm1 == selfIdx {
			selfCalls++
		}
	}
	if selfCalls == 0 || selfCalls > 2 {
		return fn, false
	}

	// Fast specialization for `if (i32.eqz local0) { return leaf0 }` where every
	// recursive call has the exact argument `local.get 0; i32.const 1; i32.sub; call selfIdx`:
	// Add `if (local0 == 1) { return <body with each (p-1; call self) replaced by leaf0> }`
	// directly after the `p == 0` guard! Zero temp locals, zero if/else merges,
	// eliminates 50% of all recursive calls!
	if condOp == 0x45 && wasm.EqualValType(paramType, wasm.I32) {
		allSub1 := true
		type sub1Span struct{ start, end int }
		var sub1Spans []sub1Span
		teeMutated := false
		for j := ifEnd + 1; j < len(insts); j++ {
			if insts[j].op == 0x10 && insts[j].imm1 == selfIdx {
				if !teeMutated && j >= ifEnd+4 &&
					insts[j-3].op == 0x20 && insts[j-3].imm1 == 0 &&
					insts[j-2].op == 0x41 && len(fn.BodyBytes[insts[j-2].start:insts[j-2].end]) == 2 && fn.BodyBytes[insts[j-2].start+1] == 1 &&
					insts[j-1].op == 0x6b { // i32.sub
					sub1Spans = append(sub1Spans, sub1Span{j - 3, j})
				} else if !teeMutated && j >= ifEnd+5 &&
					insts[j-4].op == 0x20 && insts[j-4].imm1 == 0 &&
					insts[j-3].op == 0x41 && len(fn.BodyBytes[insts[j-3].start:insts[j-3].end]) == 2 && fn.BodyBytes[insts[j-3].start+1] == 1 &&
					insts[j-2].op == 0x6b &&
					insts[j-1].op == 0x22 && insts[j-1].imm1 == 0 { // i32.sub; local.tee 0
					sub1Spans = append(sub1Spans, sub1Span{j - 4, j})
					teeMutated = true
				} else if teeMutated && j >= ifEnd+2 &&
					insts[j-1].op == 0x20 && insts[j-1].imm1 == 0 { // local.get 0 (already decremented by local.tee 0)
					sub1Spans = append(sub1Spans, sub1Span{j - 1, j})
				} else {
					allSub1 = false
					break
				}
			}
		}
		if allSub1 && len(sub1Spans) == selfCalls && insts[len(insts)-1].op == 0x0b {
			// Build leaf1 body = body[ifEnd+1 .. len-2] with each (p-1; call self) replaced by leaf0.
			var leaf1 []byte
			p := insts[ifEnd+1].start
			for _, sp := range sub1Spans {
				leaf1 = append(leaf1, fn.BodyBytes[p:insts[sp.start].start]...)
				leaf1 = append(leaf1, leafExpr...)
				p = insts[sp.end].end
			}
			leaf1 = append(leaf1, fn.BodyBytes[p:insts[len(insts)-1].start]...)

			// If leaf1 is small (<= 32 bytes), also specialize p == 2 (leaf2)
			// to eliminate 75% of all recursive calls in divide-and-conquer trees!
			var leaf2 []byte
			if len(leaf1) <= 32 {
				p = insts[ifEnd+1].start
				for _, sp := range sub1Spans {
					leaf2 = append(leaf2, fn.BodyBytes[p:insts[sp.start].start]...)
					leaf2 = append(leaf2, leaf1...)
					p = insts[sp.end].end
				}
				leaf2 = append(leaf2, fn.BodyBytes[p:insts[len(insts)-1].start]...)
			}

			// Emit:
			//   <orig p==0 guard>
			//   [local.get 0; i32.const 2; i32.eq; if (void) <leaf2> return end]
			//   local.get 0; i32.const 1; i32.eq; if (void) <leaf1> return end
			//   <orig recursive body>
			guardEnd := insts[ifEnd].end
			out := make([]byte, 0, len(fn.BodyBytes)+len(leaf1)+len(leaf2)+32)
			out = append(out, fn.BodyBytes[:guardEnd]...)
			if len(leaf2) > 0 {
				out = append(out, 0x20, 0x00, 0x41, 0x02, 0x46, 0x04, 0x40)
				out = append(out, leaf2...)
				out = append(out, 0x0f, 0x0b)
			}
			out = append(out, 0x20, 0x00, 0x41, 0x01, 0x46, 0x04, 0x40)
			out = append(out, leaf1...)
			out = append(out, 0x0f, 0x0b)
			out = append(out, fn.BodyBytes[guardEnd:]...)
			fn.BodyBytes = out
			return fn, true
		}
	}

	// Synthetic temp locals need nullable/numeric defaultability.
	if paramType.Kind() == wasm.ValRef && !paramType.Ref().Nullable() {
		return fn, false
	}
	if resultType.Kind() == wasm.ValRef && !resultType.Ref().Nullable() {
		return fn, false
	}

	// Compute total existing locals so we can append $argTmp and $resTmp.
	nextLocal := uint32(len(ft.Params))
	for _, run := range fn.Locals.Runs {
		nextLocal += run.Count
	}
	if nextLocal+2 > 65535 {
		return fn, false
	}
	// Use typed `if (result i32/i64)` directly when result is a single numeric
	// type (zero $resTmp local / stack traffic!); fall back to `if (void)` + $resTmp
	// for reference results so no new module type index is required.
	var typedBlock byte
	if wasm.EqualValType(resultType, wasm.I32) {
		typedBlock = 0x7f
	} else if wasm.EqualValType(resultType, wasm.I64) {
		typedBlock = 0x7e
	}

	argTmp := nextLocal
	resTmp := nextLocal + 1
	newRuns := make([]wasm.LocalRun, len(fn.Locals.Runs), len(fn.Locals.Runs)+2)
	copy(newRuns, fn.Locals.Runs)
	if typedBlock != 0 {
		newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: paramType})
	} else {
		newRuns = append(newRuns,
			wasm.LocalRun{Count: 1, Type: paramType},
			wasm.LocalRun{Count: 1, Type: resultType},
		)
	}

	out := make([]byte, 0, len(fn.BodyBytes)+selfCalls*(len(leafExpr)+20))
	pos := 0
	for j := ifEnd + 1; j < len(insts); j++ {
		if insts[j].op == 0x10 && insts[j].imm1 == selfIdx {
			out = append(out, fn.BodyBytes[pos:insts[j].start]...)
			out = append(out, 0x22) // local.tee $argTmp
			out = appendU32LEB(out, argTmp)
			if typedBlock != 0 {
				out = append(out, condOp, 0x04, typedBlock) // if (result i32/i64)
				out = append(out, leafExpr...)
				out = append(out, 0x05) // else
				out = append(out, 0x20) // local.get $argTmp
				out = appendU32LEB(out, argTmp)
				out = append(out, fn.BodyBytes[insts[j].start:insts[j].end]...)
				out = append(out, 0x0b) // end
			} else {
				out = append(out, condOp, 0x04, 0x40) // if (void)
				out = append(out, leafExpr...)
				out = append(out, 0x21) // local.set $resTmp
				out = appendU32LEB(out, resTmp)
				out = append(out, 0x05) // else
				out = append(out, 0x20) // local.get $argTmp
				out = appendU32LEB(out, argTmp)
				out = append(out, fn.BodyBytes[insts[j].start:insts[j].end]...)
				out = append(out, 0x21) // local.set $resTmp
				out = appendU32LEB(out, resTmp)
				out = append(out, 0x0b) // end
				out = append(out, 0x20) // local.get $resTmp
				out = appendU32LEB(out, resTmp)
			}
			pos = insts[j].end
		}
	}
	out = append(out, fn.BodyBytes[pos:]...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

// cseStructGetNullBranchFunc eliminates redundant struct.get loads in the
// canonical null-check-and-step idiom:
//
//	local.get $x; struct.get $T $f; ref.is_null; if (void) <then> else local.get $x; struct.get $T $f; <rest> end
//
// Rewrites to:
//
//	local.get $x; struct.get $T $f; local.tee $tmp; ref.is_null; if (void) <then> else local.get $tmp; <rest> end
//
// Cuts struct.get loads, null checks, and cage decodes in half for tree/list descents.
func cseStructGetNullBranchFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 10 {
		return fn, false
	}
	nextLocal := uint32(len(ft.Params))
	for _, run := range fn.Locals.Runs {
		nextLocal += run.Count
	}

	var out []byte
	var newRuns []wasm.LocalRun
	pos := 0
	changed := false

	for i := 0; i+8 < len(insts); i++ {
		// Match: local.get $x; struct.get $T $f; ref.is_null; if (void)
		if insts[i].op != 0x20 ||
			insts[i+1].op != 0xfb || insts[i+1].sub != 2 ||
			insts[i+2].op != 0xd1 ||
			insts[i+3].op != 0x04 || fn.BodyBytes[insts[i+3].start+1] != 0x40 {
			continue
		}
		x := insts[i].imm1
		typeIdx := insts[i+1].imm1
		fieldIdx := insts[i+1].imm2
		st, ok := m.TypeSubType(typeIdx)
		if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(st.Comp.Fields) {
			continue
		}
		fvt := st.Comp.Fields[fieldIdx].Storage().Val()
		if fvt.Kind() != wasm.ValRef || !fvt.Ref().Nullable() {
			continue
		}
		// Find matching `else` at depth 0 of this `if` (no nested control in `then`).
		elseIdx := -1
		thenOK := true
		for j := i + 4; j < len(insts); j++ {
			op := insts[j].op
			if op == 0x05 {
				elseIdx = j
				break
			}
			if op == 0x02 || op == 0x03 || op == 0x04 || op == 0x0b {
				thenOK = false
				break
			}
		}
		if !thenOK || elseIdx < 0 || elseIdx+2 >= len(insts) {
			continue
		}
		// Check if `else` immediately starts with the identical `local.get $x; struct.get $T $f`.
		if insts[elseIdx+1].op != 0x20 || insts[elseIdx+1].imm1 != x ||
			insts[elseIdx+2].op != 0xfb || insts[elseIdx+2].sub != 2 ||
			insts[elseIdx+2].imm1 != typeIdx || insts[elseIdx+2].imm2 != fieldIdx {
			continue
		}
		if nextLocal >= 65535 {
			break
		}
		tmpLocal := nextLocal
		nextLocal++
		if !changed {
			out = make([]byte, 0, len(fn.BodyBytes)+16)
			newRuns = make([]wasm.LocalRun, len(fn.Locals.Runs), len(fn.Locals.Runs)+2)
			copy(newRuns, fn.Locals.Runs)
			changed = true
		}
		newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: fvt})

		// Emit up through `struct.get $T $f`, then `local.tee $tmp`, then
		// `ref.is_null ... else`, then `local.get $tmp` replacing the duplicate load.
		out = append(out, fn.BodyBytes[pos:insts[i+1].end]...)
		out = append(out, 0x22) // local.tee $tmp
		out = appendU32LEB(out, tmpLocal)
		out = append(out, fn.BodyBytes[insts[i+2].start:insts[elseIdx].end]...)
		out = append(out, 0x20) // local.get $tmp
		out = appendU32LEB(out, tmpLocal)
		pos = insts[elseIdx+2].end
		i = elseIdx + 2
	}
	if !changed {
		return fn, false
	}
	out = append(out, fn.BodyBytes[pos:]...)
	fn.Locals.Runs = newRuns
	fn.BodyBytes = out
	return fn, true
}

func matchPureStructSetValue(insts []srInst, getIdx int, localIdx, typeIdx uint32) (int, bool) {
	depth := 0
	limit := getIdx + 10
	if limit > len(insts) {
		limit = len(insts)
	}
	for j := getIdx + 1; j < limit; j++ {
		ins := insts[j]
		if depth == 1 && ins.op == 0xfb && ins.sub == 5 && ins.imm1 == typeIdx {
			return j, true
		}
		switch {
		case ins.op == 0x20:
			if ins.imm1 == localIdx {
				return 0, false
			}
			depth++
		case ins.op == 0x23 || (ins.op >= 0x41 && ins.op <= 0x44) || ins.op == 0xd0:
			depth++
		case ins.op == 0x45 || ins.op == 0x50 ||
			(ins.op >= 0x67 && ins.op <= 0x69) ||
			(ins.op >= 0x79 && ins.op <= 0x7b) ||
			(ins.op >= 0x8b && ins.op <= 0x91) ||
			(ins.op >= 0x99 && ins.op <= 0x9f) ||
			(ins.op >= 0xa7 && ins.op <= 0xc4):
			if depth < 1 {
				return 0, false
			}
		case (ins.op >= 0x46 && ins.op <= 0x4f) ||
			(ins.op >= 0x51 && ins.op <= 0x5a) ||
			(ins.op >= 0x6a && ins.op <= 0x78) ||
			(ins.op >= 0x7c && ins.op <= 0x8a) ||
			(ins.op >= 0x92 && ins.op <= 0x98) ||
			(ins.op >= 0xa0 && ins.op <= 0xa6):
			if depth < 2 {
				return 0, false
			}
			depth--
		default:
			return 0, false
		}
	}
	return 0, false
}

func appendDefaultValue(out []byte, vt wasm.ValType) []byte {
	switch {
	case wasm.EqualValType(vt, wasm.I32):
		return append(out, 0x41, 0x00)
	case wasm.EqualValType(vt, wasm.I64):
		return append(out, 0x42, 0x00)
	case wasm.EqualValType(vt, wasm.F32):
		return append(out, 0x43, 0, 0, 0, 0)
	case wasm.EqualValType(vt, wasm.F64):
		return append(out, 0x44, 0, 0, 0, 0, 0, 0, 0, 0)
	case vt.Kind() == wasm.ValRef:
		out = append(out, 0xd0)
		rt := vt.Ref()
		if rt.Heap().Kind() == wasm.HeapTypeIndex {
			return appendS33LEB(out, int64(rt.Heap().Type().Index))
		}
		return appendS33LEB(out, int64(rt.Heap().Abs()))
	default:
		return append(out, 0x41, 0x00)
	}
}

func appendU32LEB(out []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func appendS33LEB(out []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

func decodeSRInstsInto(body []byte, out []srInst) ([]srInst, bool) {
	r := wasm.ReaderFrom(body)
	for r.HasNext() {
		start := r.Offset()
		op, err := r.Byte()
		if err != nil {
			return nil, false
		}
		var sub, imm1, imm2 uint32
		switch op {
		case 0x00, 0x01, 0x05, 0x0b, 0x0f, 0x1a, 0x1b, 0xd1, 0xd3, 0xd4:
		case 0x02, 0x03, 0x04:
			bt, err := r.Byte()
			if err != nil {
				return nil, false
			}
			switch bt {
			case 0x40, 0x7f, 0x7e, 0x7d, 0x7c, 0x7b, 0x70, 0x6f, 0x6e, 0x6d, 0x6c, 0x6b, 0x6a, 0x69, 0x68:
				// Single-byte void, numeric, or abstract heap-ref blocktype.
			case 0x63, 0x64: // (ref null ht) / (ref ht)
				if _, err := r.S33(); err != nil {
					return nil, false
				}
			default:
				if bt < 0x40 || bt >= 0x80 {
					// Positive s33 type index.
					r2 := wasm.ReaderFrom(body[start+1:])
					v, err := r2.S33()
					if err != nil || v < 0 {
						return nil, false
					}
					for r.Offset() < start+1+r2.Offset() {
						if _, err := r.Byte(); err != nil {
							return nil, false
						}
					}
				} else {
					return nil, false
				}
			}
		case 0x0c, 0x0d, 0x10, 0x20, 0x21, 0x22, 0x23, 0x24, 0xd2:
			v, err := r.U32()
			if err != nil {
				return nil, false
			}
			imm1 = v
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
			0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37,
			0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			if _, err := r.U32(); err != nil {
				return nil, false
			}
			if _, err := r.U32(); err != nil {
				return nil, false
			}
		case 0x41:
			if _, err := r.I32(); err != nil {
				return nil, false
			}
		case 0x42:
			if _, err := r.I64(); err != nil {
				return nil, false
			}
		case 0x43:
			if _, err := r.Bytes(4); err != nil {
				return nil, false
			}
		case 0x44:
			if _, err := r.Bytes(8); err != nil {
				return nil, false
			}
		case 0xd0:
			if _, err := r.S33(); err != nil {
				return nil, false
			}
		case 0xfb:
			s, err := r.U32()
			if err != nil {
				return nil, false
			}
			sub = s
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14:
				v, err := r.U32()
				if err != nil {
					return nil, false
				}
				imm1 = v
			case 2, 3, 4, 5:
				v1, err := r.U32()
				if err != nil {
					return nil, false
				}
				v2, err := r.U32()
				if err != nil {
					return nil, false
				}
				imm1, imm2 = v1, v2
			case 15, 26, 27, 28, 29, 30:
			case 20, 21, 22, 23: // ref.test / ref.test_null / ref.cast / ref.cast_null
				if _, err := r.S33(); err != nil {
					return nil, false
				}
			default:
				return nil, false
			}
		default:
			if op >= 0x45 && op <= 0xc4 {
			} else {
				return nil, false
			}
		}
		out = append(out, srInst{
			start: start,
			end:   r.Offset(),
			op:    op,
			sub:   sub,
			imm1:  imm1,
			imm2:  imm2,
		})
	}
	return out, true
}

func toDefaultableSRValType(vt wasm.ValType) (wasm.ValType, bool, bool) {
	if vt.Kind() == wasm.ValNum {
		if wasm.EqualValType(vt, wasm.V128) {
			return vt, false, false
		}
		return vt, false, true
	}
	if vt.Kind() == wasm.ValRef {
		rt := vt.Ref()
		if rt.Nullable() {
			return vt, false, true
		}
		return wasm.RefVal(wasm.Ref(true, rt.Heap(), rt.Exact())), true, true
	}
	return vt, false, false
}

// inlineSelfRecursiveOneLevel performs 1-level Wasm-to-Wasm self-inlining for
// small, loop-free 1..2-param recursive functions (<= 96 B, 1..2 self-calls;
// or <= 64 B, 1..4 self-calls), halving recursive call overhead (e.g. mergesort
// merge, binary/n-ary/quadtree alloc & check, BST sum, union-find, AST eval).
func inlineSelfRecursiveOneLevel(ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) < 1 || len(ft.Params) > 2 || len(ft.Results) != 1 || len(fn.BodyBytes) > 96 || len(insts) < 6 {
		return fn, false
	}
	var cloneLocalTypes []wasm.ValType
	var nonNullLocalMask uint64
	for p, pt := range ft.Params {
		dt, wasNonNull, ok := toDefaultableSRValType(pt)
		if !ok {
			return fn, false
		}
		if wasNonNull && p < 64 {
			nonNullLocalMask |= 1 << uint(p)
		}
		cloneLocalTypes = append(cloneLocalTypes, dt)
	}
	resCloneType, resWasNonNull, ok := toDefaultableSRValType(ft.Results[0])
	if !ok {
		return fn, false
	}
	for _, run := range fn.Locals.Runs {
		dt, wasNonNull, ok := toDefaultableSRValType(run.Type)
		if !ok {
			return fn, false
		}
		for k := uint32(0); k < run.Count; k++ {
			idx := len(cloneLocalTypes)
			if wasNonNull && idx < 64 {
				nonNullLocalMask |= 1 << uint(idx)
			}
			cloneLocalTypes = append(cloneLocalTypes, dt)
		}
	}
	if len(cloneLocalTypes) > 6 {
		return fn, false
	}

	// Verify eligibility: 1..2 self-calls (or 1..4 for tiny <= 64 B bodies),
	// zero loops/EH/br_table, no branch targeting the function's outer label.
	selfCalls := 0
	ctrlDepth := 0
	for i, ins := range insts {
		switch ins.op {
		case 0x02, 0x04: // block, if
			ctrlDepth++
		case 0x03, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1f:
			return fn, false
		case 0x0b: // end
			if i == len(insts)-1 {
				if ctrlDepth != 0 {
					return fn, false
				}
			} else {
				if ctrlDepth == 0 {
					return fn, false
				}
				ctrlDepth--
			}
		case 0x0c, 0x0d, 0xd5, 0xd6: // br, br_if, br_on_null, br_on_non_null
			if int(ins.imm1) >= ctrlDepth {
				return fn, false
			}
		case 0x10: // call
			if ins.imm1 == selfIdx {
				selfCalls++
			}
		}
	}
	maxCalls := 2
	if len(fn.BodyBytes) <= 64 {
		maxCalls = 4
	}
	if selfCalls < 1 || selfCalls > maxCalls {
		return fn, false
	}

	// Helper to build one cloned inline body using locals [baseLocal, baseLocal+origN)
	// and result local resLocal, optionally splicing innerClone at each self-call.
	buildClone := func(baseLocal, resLocal uint32, innerClone []byte) []byte {
		var clone []byte
		for p := len(ft.Params) - 1; p >= 0; p-- {
			clone = append(clone, 0x21) // local.set (baseLocal + p)
			clone = appendU32LEB(clone, baseLocal+uint32(p))
		}
		for l := len(ft.Params); l < len(cloneLocalTypes); l++ {
			clone = appendDefaultValue(clone, cloneLocalTypes[l])
			clone = append(clone, 0x21)
			clone = appendU32LEB(clone, baseLocal+uint32(l))
		}
		clone = append(clone, 0x02, 0x40) // block (void)
		cDepth := 0
		for i, ins := range insts {
			if i == len(insts)-1 && ins.op == 0x0b {
				// Fallthrough of cloned body: store result into resLocal (unless preceded by return/unreachable).
				prevOp := insts[i-1].op
				if prevOp != 0x0f && prevOp != 0x00 {
					clone = append(clone, 0x21)
					clone = appendU32LEB(clone, resLocal)
				}
				clone = append(clone, 0x0b) // end block (void)
				break
			}
			switch ins.op {
			case 0x02, 0x04:
				cDepth++
				clone = append(clone, fn.BodyBytes[ins.start:ins.end]...)
			case 0x0b:
				cDepth--
				clone = append(clone, 0x0b)
			case 0x0f: // return -> local.set resLocal; br cDepth
				clone = append(clone, 0x21)
				clone = appendU32LEB(clone, resLocal)
				clone = append(clone, 0x0c)
				clone = appendU32LEB(clone, uint32(cDepth))
			case 0x10:
				if innerClone != nil && ins.imm1 == selfIdx {
					clone = append(clone, innerClone...)
				} else {
					clone = append(clone, fn.BodyBytes[ins.start:ins.end]...)
				}
			case 0x20, 0x21, 0x22: // remap local index
				clone = append(clone, ins.op)
				clone = appendU32LEB(clone, baseLocal+ins.imm1)
				if (ins.op == 0x20 || ins.op == 0x22) && ins.imm1 < 64 && nonNullLocalMask&(1<<ins.imm1) != 0 {
					clone = append(clone, 0xd4) // ref.as_non_null
				}
			default:
				clone = append(clone, fn.BodyBytes[ins.start:ins.end]...)
			}
		}
		clone = append(clone, 0x20) // local.get resLocal
		clone = appendU32LEB(clone, resLocal)
		if resWasNonNull {
			clone = append(clone, 0xd4) // ref.as_non_null
		}
		return clone
	}

	origN := uint32(len(cloneLocalTypes))
	baseLocal1 := origN
	resLocal1 := baseLocal1 + origN
	clone := buildClone(baseLocal1, resLocal1, nil)
	extraSets := 1

	// Splice cloned body at each `call selfIdx` in the outer function.
	out := make([]byte, 0, len(fn.BodyBytes)+selfCalls*len(clone))
	for _, ins := range insts {
		if ins.op == 0x10 && ins.imm1 == selfIdx {
			out = append(out, clone...)
		} else {
			out = append(out, fn.BodyBytes[ins.start:ins.end]...)
		}
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+extraSets*(len(cloneLocalTypes)+1))
	newRuns = append(newRuns, fn.Locals.Runs...)
	for s := 0; s < extraSets; s++ {
		for _, vt := range cloneLocalTypes {
			newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: vt})
		}
		newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: resCloneType})
	}

	outFn := fn
	outFn.Locals.Runs = newRuns
	outFn.BodyBytes = out
	return outFn, true
}
