// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"bytes"
	"sync/atomic"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var srInstSlot atomic.Pointer[[]srInst]

func acquireSRInstBuf() *[]srInst {
	if p := srInstSlot.Swap(nil); p != nil {
		return p
	}
	s := make([]srInst, 0, 128)
	return &s
}

func releaseSRInstBuf(p *[]srInst) {
	if p != nil && cap(*p) <= 4096 {
		*p = (*p)[:0]
		srInstSlot.Store(p)
	}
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

//go:noinline
func optimizeWasmGCModule(m *wasm.Module, inPlace bool) (*wasm.Module, bool) {
	if m == nil || len(m.Code) == 0 {
		return m, false
	}
	importedFuncs := uint32(m.ImportedFuncCount())
	uniqueCallRef := computeClosedWorldUniqueCallRefTargets(m)
	var cloned []wasm.Func
	bufPtr := acquireSRInstBuf()
	instsBuf := *bufPtr
	for i := len(m.Code) - 1; i >= 0; i-- {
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
		hasGC := bytes.IndexByte(body, 0xfb) >= 0
		hasLoop := bytes.IndexByte(body, 0x03) >= 0
		hasCall := bytes.IndexByte(body, 0x10) >= 0 || bytes.IndexByte(body, 0x12) >= 0
		hasCallRef := len(uniqueCallRef) > 0 && (bytes.IndexByte(body, 0x14) >= 0 || bytes.IndexByte(body, 0x15) >= 0)
		canSR := hasGC && len(fn.Locals.Runs) > 0
		canRotate := hasLoop
		canTailRec := hasCall && len(ft.Params) >= 1 && len(ft.Params) <= 8 && len(ft.Results) <= 1 && len(body) <= 512 && len(body) >= 10
		canInlineRec := len(ft.Params) >= 1 && len(ft.Params) <= 2 && len(ft.Results) == 1 && len(body) <= 160 && len(body) >= 10 && hasCall
		canCSE := hasGC
		canInlineLeaf := hasCall && len(body) <= 4096
		if !canSR && !canRotate && !canTailRec && !canInlineRec && !canCSE && !canInlineLeaf && !hasCallRef {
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

		if hasCallRef {
			if f2, ok := devirtualizeCallRefFunc(fn, insts, uniqueCallRef); ok {
				fn = f2
				changed = true
				hasCall = true
				canInlineLeaf = len(fn.BodyBytes) <= 4096
				insts, decoded = decodeSRInstsInto(fn.BodyBytes, instsBuf[:0])
				if decoded {
					instsBuf = insts
				} else {
					goto commit
				}
			}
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
				f2, ok := rotateTopTestedLoopsFunc(m, fn, insts)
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
			}
		}
		if canTailRec {
			if bytes.IndexByte(fn.BodyBytes, 0x10) >= 0 {
				if f2, ok := optimizeTailPositionCallsFunc(m, ft, fn, importedFuncs, insts); ok {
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
			if f2, ok := tailRecToLoopFunc(ft, fn, importedFuncs+uint32(i), insts); ok {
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
		if canInlineRec && len(fn.BodyBytes) <= 160 && len(fn.BodyBytes) >= 10 {
			recInlined := false
			if len(fn.BodyBytes) <= 96 {
				if f2, ok := inlineSelfRecursiveOneLevel(m, ft, fn, importedFuncs+uint32(i), insts); ok {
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
				if f2, ok := inlineRecursiveLeafFunc(m, ft, fn, importedFuncs+uint32(i), insts); ok {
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
		if canInlineLeaf && bytes.IndexByte(fn.BodyBytes, 0x10) >= 0 {
			if f2, ok := inlineDirectLeafCallsFunc(m, ft, fn, importedFuncs, importedFuncs+uint32(i), insts); ok {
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
		if canCSE && bytes.IndexByte(fn.BodyBytes, 0xfb) >= 0 {
			if bytes.IndexByte(fn.BodyBytes, 0xd1) >= 0 {
				if f2, ok := cseStructGetNullBranchFunc(m, ft, fn, insts); ok {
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
			if f2, ok := cseImmutableStructGetFunc(m, ft, fn, insts); ok {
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
	releaseSRInstBuf(bufPtr)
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
	if len(fn.BodyBytes) == 0 || bytes.IndexByte(fn.BodyBytes, 0xfb) < 0 {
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
			newRuns = append(newRuns, wasm.LocalRun{Count: 1, Type: resolveRecValType(m, cands[i].typeIdx, fld.Storage().Val())})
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
				if op <= 0x15 || op == 0xd5 || op == 0xd6 || (op == 0xfb && (insts[j].sub == 24 || insts[j].sub == 25)) || (jr.kind == srFieldGet && jr.cand == rw.cand) {
					break
				}
			}
			for fi, fld := range c.fields {
				if c.fieldReadMask&(1<<uint(fi)) == 0 || overwrittenMask&(1<<uint(fi)) != 0 {
					continue
				}
				out = appendDefaultValue(out, resolveRecValType(m, c.typeIdx, fld.Storage().Val()))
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
		if orig, ok := replaceGet[i-1]; ok {
			src = orig
		}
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
func rotateTopTestedLoopsFunc(m *wasm.Module, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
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
					case 0x0e, 0xd5, 0xd6:
						bodyOK = false
					case 0xfb:
						if insts[j].sub == 24 || insts[j].sub == 25 {
							bodyOK = false
						}
					}
					if ifEnd >= 0 || !bodyOK {
						break
					}
				}
				if bodyOK && ifEnd >= bodyStartIdx+1 && ifEnd+1 < len(insts) &&
					insts[ifEnd-1].op == 0x0c && insts[ifEnd-1].imm1 == 1 && insts[ifEnd+1].op == 0x0b {
					// Soundness: removing the trailing unconditional `br 1` is only valid
					// when the loop body leaves net stack height 0 (no extra values discarded
					// by stack-polymorphic `br`).
					if h, ok := gcOptExactStackEffect(m, fn.BodyBytes, insts[bodyStartIdx:ifEnd-1], true); !ok || h != 0 {
						continue
					}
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
			case 0x0e, 0xd5, 0xd6:
				bodyOK = false
			case 0xfb:
				if insts[j].sub == 24 || insts[j].sub == 25 {
					bodyOK = false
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
		// Soundness: removing the trailing unconditional `br 0` is only valid when
		// the loop body leaves net stack height 0 (no extra values discarded by `br`).
		if h, ok := gcOptExactStackEffect(m, fn.BodyBytes, insts[i+6:loopEnd-1], true); !ok || h != 0 {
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
func inlineRecursiveLeafFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) != 1 || len(ft.Results) != 1 || len(fn.BodyBytes) > 160 || len(fn.BodyBytes) < 10 || len(insts) < 8 {
		return fn, false
	}
	ownerTypeIdx := uint32(0)
	if selfIdx >= uint32(m.ImportedFuncCount()) {
		li := int(selfIdx) - m.ImportedFuncCount()
		if li >= 0 && li < len(m.FuncTypes) {
			ownerTypeIdx = m.FuncTypes[li].Index
		}
	}
	paramType := resolveRecValType(m, ownerTypeIdx, ft.Params[0])
	resultType := resolveRecValType(m, ownerTypeIdx, ft.Results[0])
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
		switch op {
		case 0x00, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a,
			0x0c, 0x0d, 0x0e, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x1f, 0xd5, 0xd6:
			return fn, false
		case 0x0f:
			// Only a final `return` directly before `end` is allowed.
			if j+1 >= len(insts) || insts[j+1].op != 0x0b {
				return fn, false
			}
		case 0xfb:
			if insts[j].sub == 24 || insts[j].sub == 25 {
				return fn, false
			}
		}
		if (op == 0x20 || op == 0x21 || op == 0x22) && insts[j].imm1 == 0 {
			return fn, false
		}
	}
	if ifEnd < 5 || insts[ifEnd-1].op != 0x0f {
		return fn, false
	}
	// Soundness: leafExpr is pasted directly into the caller without allocating
	// fresh zero-initialized callee locals, so reject any local.get/set/tee, and
	// verify leafExpr produces net stack height == 1 (removing `return` must not
	// leak extra values discarded by stack-polymorphic `return`).
	for j := 3; j < ifEnd-1; j++ {
		if insts[j].op == 0x20 || insts[j].op == 0x21 || insts[j].op == 0x22 {
			return fn, false
		}
	}
	if h, ok := gcOptExactStackEffect(m, fn.BodyBytes, insts[3:ifEnd-1], false); !ok || h != 1 {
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
		ctrlDepth := 0
		for j := ifEnd + 1; j < len(insts)-1; j++ {
			ins := insts[j]
			switch ins.op {
			case 0x02, 0x03, 0x04, 0x06, 0x1f:
				ctrlDepth++
			case 0x0b:
				if ctrlDepth > 0 {
					ctrlDepth--
				}
			case 0x0c, 0x0d, 0xd5, 0xd6:
				// Branch targeting outer function label would hit the new `if (p==1/2)` block.
				if int(ins.imm1) >= ctrlDepth {
					allSub1 = false
				}
			case 0x0e: // br_table: conservatively decline
				allSub1 = false
			case 0xfb:
				if ins.sub == 24 || ins.sub == 25 {
					allSub1 = false
				}
			case 0x21: // local.set 0 mutates param 0
				if ins.imm1 == 0 {
					allSub1 = false
				}
			case 0x22: // local.tee 0 only allowed as part of a recognized sub1Span
				if ins.imm1 == 0 {
					isSpanTee := j+1 < len(insts) && insts[j+1].op == 0x10 && insts[j+1].imm1 == selfIdx
					if !isSpanTee {
						allSub1 = false
					}
				}
			case 0x10:
				if ins.imm1 == selfIdx {
					if !teeMutated && j >= ifEnd+4 &&
						insts[j-3].op == 0x20 && insts[j-3].imm1 == 0 &&
						insts[j-2].op == 0x41 && len(fn.BodyBytes[insts[j-2].start:insts[j-2].end]) == 2 && fn.BodyBytes[insts[j-2].start+1] == 1 &&
						insts[j-1].op == 0x6b { // i32.sub
						sub1Spans = append(sub1Spans, sub1Span{j - 3, j})
					} else if !teeMutated && ctrlDepth == 0 && j >= ifEnd+5 &&
						insts[j-4].op == 0x20 && insts[j-4].imm1 == 0 &&
						insts[j-3].op == 0x41 && len(fn.BodyBytes[insts[j-3].start:insts[j-3].end]) == 2 && fn.BodyBytes[insts[j-3].start+1] == 1 &&
						insts[j-2].op == 0x6b &&
						insts[j-1].op == 0x22 && insts[j-1].imm1 == 0 { // i32.sub; local.tee 0 (strictly dominating at ctrlDepth == 0)
						sub1Spans = append(sub1Spans, sub1Span{j - 4, j})
						teeMutated = true
					} else if teeMutated && j >= ifEnd+2 &&
						insts[j-1].op == 0x20 && insts[j-1].imm1 == 0 { // local.get 0 (already decremented by local.tee 0)
						sub1Spans = append(sub1Spans, sub1Span{j - 1, j})
					} else {
						allSub1 = false
					}
				}
			}
			if !allSub1 {
				break
			}
		}
		if allSub1 && teeMutated {
			// If local.tee 0 was stripped by sub1Spans, any read of local 0 outside
			// sub1Spans after the tee would read the un-decremented value.
			spanIdx := 0
			for j := ifEnd + 1; j < len(insts)-1; j++ {
				if spanIdx < len(sub1Spans) && j >= sub1Spans[spanIdx].start && j <= sub1Spans[spanIdx].end {
					if j == sub1Spans[spanIdx].end {
						spanIdx++
					}
					continue
				}
				if insts[j].op == 0x20 && insts[j].imm1 == 0 {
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

			// If leaf1 is small (<= 32 bytes) and does not access any local outside
			// sub1Spans (so pasting leaf1 inside p == 2 does not read outer param 0
			// or stale callee locals), also specialize p == 2 (leaf2) to eliminate
			// 75% of all recursive calls in divide-and-conquer trees!
			leaf1UnsafeForInline := false
			spanIdx := 0
			for j := ifEnd + 1; j < len(insts)-1; j++ {
				if spanIdx < len(sub1Spans) && j >= sub1Spans[spanIdx].start && j <= sub1Spans[spanIdx].end {
					if j == sub1Spans[spanIdx].end {
						spanIdx++
					}
					continue
				}
				op := insts[j].op
				if op == 0x20 || op == 0x21 || op == 0x22 ||
					op == 0x0f || op == 0x12 || op == 0x13 || op == 0x15 {
					leaf1UnsafeForInline = true
					break
				}
			}
			var leaf2 []byte
			if len(leaf1) <= 32 && !leaf1UnsafeForInline {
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
		fvt := resolveRecValType(m, typeIdx, st.Comp.Fields[fieldIdx].Storage().Val())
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
		if rt.Exact() {
			out = append(out, 0x62)
		}
		if rt.Heap().Kind() == wasm.HeapTypeIndex {
			return appendS33LEB(out, int64(rt.Heap().Type().Index))
		}
		// wasm.AbsHeapType stores the single-byte signed-LEB128 opcode byte (e.g.
		// 0x6E for anyref). Emit it verbatim rather than encoding as positive s33.
		return append(out, byte(rt.Heap().Abs()))
	default:
		return append(out, 0x41, 0x00)
	}
}

// gcOptBlockTypeArity decodes the (params, results) arity of a blocktype byte
// sequence starting at body[off:]. Returns ok=false on unrecognized encodings.
func gcOptBlockTypeArity(m *wasm.Module, body []byte, off int) (params, results int, ok bool) {
	if off >= len(body) {
		return 0, 0, false
	}
	b := body[off]
	switch b {
	case 0x40:
		return 0, 0, true
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x7b, 0x70, 0x6f, 0x6e, 0x6d, 0x6c, 0x6b, 0x6a, 0x69, 0x68, 0x67, 0x66, 0x65:
		return 0, 1, true
	case 0x63, 0x64:
		return 0, 1, true
	}
	// Non-negative s33 type index.
	var val int64
	var shift uint
	pos := off
	for {
		if pos >= len(body) || shift >= 35 {
			return 0, 0, false
		}
		by := body[pos]
		pos++
		val |= int64(by&0x7f) << shift
		shift += 7
		if by&0x80 == 0 {
			if by&0x40 != 0 {
				return 0, 0, false
			}
			break
		}
	}
	if m == nil {
		return 0, 0, false
	}
	st, found := m.TypeSubType(uint32(val))
	if !found || st.Comp.Kind != wasm.CompFunc {
		return 0, 0, false
	}
	return len(st.Comp.Params), len(st.Comp.Results), true
}

// gcOptExactStackEffect computes the exact non-polymorphic net operand-stack
// height change of insts[0..len(insts)-1], failing closed (ok=false) if any
// depth-0 stack-polymorphic or unrecognized instruction occurs or if stack
// height ever drops below 0. When allowControl is true, structured block/loop/if
// subtrees at depth 0 are accounted by their validated blocktype arity.
func gcOptExactStackEffect(m *wasm.Module, body []byte, insts []srInst, allowControl bool) (int, bool) {
	h := 0
	for j := 0; j < len(insts); j++ {
		ins := insts[j]
		op := ins.op
		var pops, pushes int
		switch op {
		case 0x01: // nop
		case 0x02, 0x03, 0x04: // block, loop, if
			if !allowControl {
				return 0, false
			}
			bp, br, ok := gcOptBlockTypeArity(m, body, ins.start+1)
			if !ok {
				return 0, false
			}
			if op == 0x04 {
				bp++ // i32 condition
			}
			h -= bp
			if h < 0 {
				return 0, false
			}
			h += br
			// Skip validated structured body to its matching end.
			depth := 1
			for depth > 0 {
				j++
				if j >= len(insts) {
					return 0, false
				}
				switch insts[j].op {
				case 0x02, 0x03, 0x04, 0x1f:
					depth++
				case 0x0b:
					depth--
				}
			}
			continue
		case 0x00, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0e, 0x0f, 0x12, 0x13, 0x15, 0x1f:
			return 0, false
		case 0x0d: // br_if at depth 0 (only pops condition if not taken, wait: fail-closed)
			return 0, false
		case 0x10: // call
			if m == nil {
				return 0, false
			}
			ft, ok := m.FuncSignature(ins.imm1)
			if !ok {
				return 0, false
			}
			pops, pushes = len(ft.Params), len(ft.Results)
		case 0x11, 0x14: // call_indirect, call_ref
			if m == nil {
				return 0, false
			}
			st, ok := m.TypeSubType(ins.imm1)
			if !ok || st.Comp.Kind != wasm.CompFunc {
				return 0, false
			}
			pops, pushes = len(st.Comp.Params)+1, len(st.Comp.Results)
		case 0x1a: // drop
			pops, pushes = 1, 0
		case 0x1b, 0x1c: // select
			pops, pushes = 3, 1
		case 0x20, 0x23, 0x3f, 0x41, 0x42, 0x43, 0x44, 0xd0, 0xd2: // local.get, global.get, mem.size, const, ref.null, ref.func
			pops, pushes = 0, 1
		case 0x21, 0x24: // local.set, global.set
			pops, pushes = 1, 0
		case 0x22, 0x25, 0x40, 0xd1, 0xd4, 0x45, 0x50: // local.tee, table.get, mem.grow, ref.is_null, ref.as_non_null, eqz
			pops, pushes = 1, 1
		case 0x26: // table.set
			pops, pushes = 2, 0
		case 0xd3: // ref.eq
			pops, pushes = 2, 1
		case 0xfb:
			switch ins.sub {
			case 0: // struct.new
				if m == nil {
					return 0, false
				}
				st, ok := m.TypeSubType(ins.imm1)
				if !ok || st.Comp.Kind != wasm.CompStruct {
					return 0, false
				}
				pops, pushes = len(st.Comp.Fields), 1
			case 1: // struct.new_default
				pops, pushes = 0, 1
			case 2, 3, 4, 7, 15, 20, 21, 22, 23, 26, 27, 28, 29, 30:
				pops, pushes = 1, 1
			case 5: // struct.set
				pops, pushes = 2, 0
			case 6, 9, 10, 11, 12, 13: // array.new, new_data/elem, array.get*
				pops, pushes = 2, 1
			case 8: // array.new_fixed
				pops, pushes = int(ins.imm2), 1
			case 14: // array.set
				pops, pushes = 3, 0
			case 16, 18, 19: // array.fill, array.init_data/elem
				pops, pushes = 4, 0
			case 17: // array.copy
				pops, pushes = 5, 0
			default:
				return 0, false
			}
		case 0xfc:
			switch ins.sub {
			case 0, 1, 2, 3, 4, 5, 6, 7: // saturating trunc
				pops, pushes = 1, 1
			case 8, 10, 11, 12, 14, 17: // mem/table bulk 3-arg ops
				pops, pushes = 3, 0
			case 9, 13: // data.drop, elem.drop
				pops, pushes = 0, 0
			case 15: // table.grow
				pops, pushes = 2, 1
			case 16: // table.size
				pops, pushes = 0, 1
			default:
				return 0, false
			}
		default:
			switch {
			case op >= 0x28 && op <= 0x35: // loads
				pops, pushes = 1, 1
			case op >= 0x36 && op <= 0x3e: // stores
				pops, pushes = 2, 0
			case (op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66) ||
				(op >= 0x6a && op <= 0x78) || (op >= 0x7c && op <= 0x8a) ||
				(op >= 0x92 && op <= 0x98) || (op >= 0xa0 && op <= 0xa6): // binary numeric
				pops, pushes = 2, 1
			case (op >= 0x67 && op <= 0x69) || (op >= 0x79 && op <= 0x7b) ||
				(op >= 0x8b && op <= 0x91) || (op >= 0x99 && op <= 0x9f) ||
				(op >= 0xa7 && op <= 0xc4): // unary numeric & conversions
				pops, pushes = 1, 1
			default:
				return 0, false
			}
		}
		h -= pops
		if h < 0 {
			return 0, false
		}
		h += pushes
	}
	return h, true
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

func skipSRHeapType(r *wasm.Reader) bool {
	if b, ok := r.Peek(); ok && b == 0x62 {
		if _, err := r.Byte(); err != nil {
			return false
		}
	}
	_, err := r.S33()
	return err == nil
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
				if !skipSRHeapType(&r) {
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
		case 0x0c, 0x0d, 0x10, 0x12, 0x14, 0x15, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x3f, 0x40, 0xd2, 0xd5, 0xd6:
			v, err := r.U32()
			if err != nil {
				return nil, false
			}
			imm1 = v
		case 0x0e: // br_table: vec(labelidx) + default labelidx
			cnt, err := r.U32()
			if err != nil || cnt > 4096 {
				return nil, false
			}
			for k := uint32(0); k <= cnt; k++ {
				if _, err := r.U32(); err != nil {
					return nil, false
				}
			}
		case 0x11, 0x13: // call_indirect, return_call_indirect: typeidx + tableidx
			v1, err := r.U32()
			if err != nil {
				return nil, false
			}
			v2, err := r.U32()
			if err != nil {
				return nil, false
			}
			imm1, imm2 = v1, v2
		case 0x1c: // typed select: vec(valtype)
			cnt, err := r.U32()
			if err != nil || cnt > 16 {
				return nil, false
			}
			for k := uint32(0); k < cnt; k++ {
				vt, err := r.Byte()
				if err != nil {
					return nil, false
				}
				if vt == 0x63 || vt == 0x64 {
					if !skipSRHeapType(&r) {
						return nil, false
					}
				}
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
			0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37,
			0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			align, err := r.U32()
			if err != nil {
				return nil, false
			}
			if align&0x40 != 0 {
				// Multi-memory memarg: bit 6 indicates an explicit memory index.
				if _, err := r.U32(); err != nil {
					return nil, false
				}
			}
			if _, err := r.U64(); err != nil {
				return nil, false
			}
		case 0x41:
			v, err := r.I32()
			if err != nil {
				return nil, false
			}
			imm1 = uint32(v)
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
			if !skipSRHeapType(&r) {
				return nil, false
			}
		case 0xfb:
			s, err := r.U32()
			if err != nil {
				return nil, false
			}
			sub = s
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16:
				v, err := r.U32()
				if err != nil {
					return nil, false
				}
				imm1 = v
			case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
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
				if !skipSRHeapType(&r) {
					return nil, false
				}
			case 24, 25: // br_on_cast / br_on_cast_fail: flags byte + labelidx + ht1 + ht2
				if _, err := r.Byte(); err != nil {
					return nil, false
				}
				lbl, err := r.U32()
				if err != nil {
					return nil, false
				}
				imm1 = lbl
				if !skipSRHeapType(&r) {
					return nil, false
				}
				if !skipSRHeapType(&r) {
					return nil, false
				}
			default:
				return nil, false
			}
		case 0xfc: // saturating float-to-int & bulk memory/table ops
			s, err := r.U32()
			if err != nil {
				return nil, false
			}
			sub = s
			switch {
			case sub <= 7: // i32/i64.trunc_sat_f32/f64_s/u (no immediates)
			case sub == 9 || sub == 11 || sub == 13 || sub == 15 || sub == 16 || sub == 17:
				if _, err := r.U32(); err != nil {
					return nil, false
				}
			case sub == 8 || sub == 10 || sub == 12 || sub == 14:
				if _, err := r.U32(); err != nil {
					return nil, false
				}
				if _, err := r.U32(); err != nil {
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
// tailRecToLoopFunc converts self-recursive tail calls (`call self` right before
// `return` or the function's final `end`) into a `loop` jumping back to the
// function header with updated parameter locals. Eliminates 50% of calls in
// quicksort and 100% of calls in tail-recursive list/tree walks.
func tailRecToLoopFunc(ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) == 0 || len(ft.Params) > 8 || len(ft.Results) > 1 || len(insts) < 4 {
		return fn, false
	}
	// Block type byte for the wrapping `loop`: 0x40 (void) or simple scalar value type.
	var loopBT byte
	if len(ft.Results) == 0 {
		loopBT = 0x40
	} else {
		switch ft.Results[0] {
		case wasm.I32:
			loopBT = 0x7f
		case wasm.I64:
			loopBT = 0x7e
		case wasm.F32:
			loopBT = 0x7d
		case wasm.F64:
			loopBT = 0x7c
		default:
			return fn, false
		}
	}
	// Collect non-param locals (must be defaultable so we can re-zero on backedge).
	var nonParamLocals []wasm.ValType
	for _, run := range fn.Locals.Runs {
		if _, wasNonNull, ok := toDefaultableSRValType(run.Type); !ok || wasNonNull {
			return fn, false
		}
		for k := uint32(0); k < run.Count; k++ {
			nonParamLocals = append(nonParamLocals, run.Type)
		}
	}
	if len(nonParamLocals) > 12 {
		return fn, false
	}

	// Scan instructions: reject EH/br_table/outer-label branches, and locate tail self-calls.
	type tailSite struct {
		idx    int
		depth  int
		hasRet bool // true if followed by `return` (0x0f)
	}
	var sites []tailSite
	ctrlDepth := 0
	for i, ins := range insts {
		switch ins.op {
		case 0x02, 0x03, 0x04: // block, loop, if
			ctrlDepth++
		case 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0e, 0x1f: // EH, br_table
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
				// Branches targeting the function's outer label would hit the new loop header.
				return fn, false
			}
		case 0xfb:
			if ins.sub == 24 || ins.sub == 25 { // br_on_cast / br_on_cast_fail
				return fn, false
			}
		case 0x10: // call
			if ins.imm1 == selfIdx {
				if i+1 < len(insts) && insts[i+1].op == 0x0f {
					sites = append(sites, tailSite{idx: i, depth: ctrlDepth, hasRet: true})
				} else if i == len(insts)-2 && insts[i+1].op == 0x0b && ctrlDepth == 0 {
					sites = append(sites, tailSite{idx: i, depth: 0, hasRet: false})
				}
			}
		case 0x12: // return_call
			if ins.imm1 == selfIdx {
				sites = append(sites, tailSite{idx: i, depth: ctrlDepth, hasRet: false})
			}
		}
	}
	if len(sites) == 0 {
		return fn, false
	}

	// Check which non-param locals are read before being written at depth 0 (only those need re-zeroing).
	needZero := make([]bool, len(nonParamLocals))
	writtenAt0 := make([]bool, len(nonParamLocals))
	zDepth := 0
	for i, ins := range insts {
		switch ins.op {
		case 0x02, 0x03, 0x04:
			zDepth++
		case 0x0b:
			if i < len(insts)-1 && zDepth > 0 {
				zDepth--
			}
		case 0x20: // local.get
			if int(ins.imm1) >= len(ft.Params) {
				k := int(ins.imm1) - len(ft.Params)
				if k < len(nonParamLocals) && !writtenAt0[k] {
					needZero[k] = true
				}
			}
		case 0x21, 0x22: // local.set, local.tee
			if zDepth == 0 && int(ins.imm1) >= len(ft.Params) {
				k := int(ins.imm1) - len(ft.Params)
				if k < len(nonParamLocals) {
					writtenAt0[k] = true
				}
			}
		}
	}

	out := make([]byte, 0, len(fn.BodyBytes)+32)
	out = append(out, 0x03, loopBT) // loop (result ...)
	sitePos := 0
	for i := 0; i < len(insts)-1; i++ {
		if sitePos < len(sites) && sites[sitePos].idx == i {
			st := sites[sitePos]
			sitePos++
			// Pop tail-call arguments into param locals [P-1 .. 0].
			for p := len(ft.Params) - 1; p >= 0; p-- {
				out = append(out, 0x21) // local.set p
				out = appendU32LEB(out, uint32(p))
			}
			// Re-zero only non-param locals that may be read before being written.
			for k, vt := range nonParamLocals {
				if !needZero[k] {
					continue
				}
				out = appendDefaultValue(out, vt)
				out = append(out, 0x21)
				out = appendU32LEB(out, uint32(len(ft.Params)+k))
			}
			// Jump back to the wrapping `loop` header (at label `st.depth`).
			out = append(out, 0x0c)
			out = appendU32LEB(out, uint32(st.depth))
			if st.hasRet {
				i++ // consume trailing `return`
			}
			continue
		}
		ins := insts[i]
		out = append(out, fn.BodyBytes[ins.start:ins.end]...)
	}
	out = append(out, 0x0b) // end loop
	out = append(out, 0x0b) // end func

	outFn := fn
	outFn.BodyBytes = out
	return outFn, true
}

// optimizeTailPositionCallsFunc rewrites direct calls (`call $callee`, 0x10)
// that sit in strict tail position into `return_call $callee` (0x12) when the
// callee is a local function with matching signature and the caller has no EH.
func optimizeTailPositionCallsFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, importedFuncs uint32, insts []srInst) (wasm.Func, bool) {
	if buildfeatures.TailCall == 0 {
		return fn, false
	}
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
	hasCondExit := false
	for _, in := range insts {
		if in.op == 0x06 || in.op == 0x1f { // try, try_table
			return fn, false
		}
		if in.op == 0x04 || in.op == 0x0d || in.op == 0x0e || in.op == 0xd5 || in.op == 0xd6 {
			hasCondExit = true
		}
	}
	if !hasCondExit {
		return fn, false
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

// computeClosedWorldUniqueCallRefTargets identifies defined function types in a
// closed-world module that have exactly one reachable first-class function value.
func computeClosedWorldUniqueCallRefTargets(m *wasm.Module) map[uint32]uint32 {
	if m == nil || len(m.Imports) != 0 || len(m.Elements) == 0 || len(m.Code) == 0 {
		return nil
	}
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
				if in.op == 0xd2 {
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

	totalTypes := uint32(0)
	for i := range m.Types {
		totalTypes += uint32(len(m.Types[i].SubTypes))
	}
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
		if !fKeyOK {
			return nil
		}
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
			if !match {
				tKey, tKeyOK := m.StructuralTypeKeyChecked(tidx)
				if !tKeyOK {
					return nil
				}
				if tKey == fKey {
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
// into `ref.as_non_null; drop; call/return_call $target`, preserving null-trap semantics.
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
				out = append(out, 0xd4, 0x1a) // ref.as_non_null; drop
				if in.op == 0x14 {
					out = append(out, 0x10) // call
				} else {
					out = append(out, 0x12) // return_call
				}
				out = appendU32LEB(out, target)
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

func inlineSelfRecursiveOneLevel(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	if len(ft.Params) < 1 || len(ft.Params) > 2 || len(ft.Results) != 1 || len(fn.BodyBytes) > 96 || len(insts) < 6 {
		return fn, false
	}
	ownerTypeIdx := uint32(0)
	if selfIdx >= uint32(m.ImportedFuncCount()) {
		li := int(selfIdx) - m.ImportedFuncCount()
		if li >= 0 && li < len(m.FuncTypes) {
			ownerTypeIdx = m.FuncTypes[li].Index
		}
	}
	var cloneLocalTypes []wasm.ValType
	var nonNullLocalMask uint64
	for p, pt := range ft.Params {
		dt, wasNonNull, ok := toDefaultableSRValType(resolveRecValType(m, ownerTypeIdx, pt))
		if !ok {
			return fn, false
		}
		if wasNonNull && p < 64 {
			nonNullLocalMask |= 1 << uint(p)
		}
		cloneLocalTypes = append(cloneLocalTypes, dt)
	}
	resCloneType, resWasNonNull, ok := toDefaultableSRValType(resolveRecValType(m, ownerTypeIdx, ft.Results[0]))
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
		case 0xfb:
			if ins.sub == 24 || ins.sub == 25 {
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
	if selfCalls < 1 || selfCalls > maxCalls || len(fn.BodyBytes)*selfCalls > 512 {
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

// inlineDirectLeafCallsFunc inlines tiny non-recursive same-module leaf
// functions (<= 20 instructions, 0 local declarations, no control flow or calls)
// directly into their callers, eliminating call overhead and exposing cross-call
// null-check/field-CSE opportunities on both ARM64 and AMD64.
func inlineDirectLeafCallsFunc(m *wasm.Module, callerFT *wasm.CompType, fn wasm.Func, importedFuncs, selfIdx uint32, insts []srInst) (wasm.Func, bool) {
	type leafCandidate struct {
		ft         *wasm.CompType
		body       []byte
		insts      []srInst
		baseLocal  uint32
		nonNullMsk uint64
	}
	var cands map[uint32]*leafCandidate
	nextLocal := uint32(len(callerFT.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}
	var addedRuns []wasm.LocalRun
	inlinedCount := 0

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
				if c != nil {
					inlinedCount++
				}
				continue
			}
		}
		callee := m.Code[calleeLocalIdx]
		if len(callee.Locals.Runs) != 0 || len(callee.BodyBytes) == 0 || len(callee.BodyBytes) > 48 {
			if cands == nil {
				cands = make(map[uint32]*leafCandidate, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		calleeFT, ok := m.LocalFuncType(calleeLocalIdx)
		if !ok || len(calleeFT.Params) > 4 || len(calleeFT.Results) > 1 {
			if cands == nil {
				cands = make(map[uint32]*leafCandidate, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		cInsts, ok := decodeSRInstsInto(callee.BodyBytes, nil)
		if !ok || len(cInsts) < 2 || len(cInsts) > 20 || cInsts[len(cInsts)-1].op != 0x0b {
			if cands == nil {
				cands = make(map[uint32]*leafCandidate, 4)
			}
			cands[ins.imm1] = nil
			continue
		}
		pureLeaf := true
		for _, ci := range cInsts[:len(cInsts)-1] {
			switch ci.op {
			case 0x00, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b,
				0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15,
				0x18, 0x19, 0x1f, 0xd5, 0xd6:
				pureLeaf = false
			case 0xfb:
				if ci.sub == 24 || ci.sub == 25 { // br_on_cast / br_on_cast_fail
					pureLeaf = false
				}
			}
			if !pureLeaf {
				break
			}
		}
		if cands == nil {
			cands = make(map[uint32]*leafCandidate, 4)
		}
		if !pureLeaf {
			cands[ins.imm1] = nil
			continue
		}
		base := nextLocal
		calleeOwnerTypeIdx := uint32(0)
		if calleeLocalIdx >= 0 && calleeLocalIdx < len(m.FuncTypes) {
			calleeOwnerTypeIdx = m.FuncTypes[calleeLocalIdx].Index
		}
		var nnMask uint64
		for pIdx, pt := range calleeFT.Params {
			locType := resolveRecValType(m, calleeOwnerTypeIdx, pt)
			if locType.Kind() == wasm.ValRef && !locType.Ref().Nullable() {
				locType = wasm.RefVal(wasm.Ref(true, locType.Ref().Heap(), locType.Ref().Exact()))
				if pIdx < 64 {
					nnMask |= 1 << uint(pIdx)
				}
			}
			addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: locType})
			nextLocal++
		}
		cands[ins.imm1] = &leafCandidate{
			ft:         calleeFT,
			body:       callee.BodyBytes,
			insts:      cInsts[:len(cInsts)-1],
			baseLocal:  base,
			nonNullMsk: nnMask,
		}
		inlinedCount++
	}
	if inlinedCount == 0 {
		return fn, false
	}

	out := make([]byte, 0, len(fn.BodyBytes)+inlinedCount*32)
	for _, ins := range insts {
		if ins.op == 0x10 {
			if c := cands[ins.imm1]; c != nil {
				// Pop arguments into the callee's parameter locals in reverse order.
				for p := len(c.ft.Params) - 1; p >= 0; p-- {
					out = append(out, 0x21) // local.set
					out = appendU32LEB(out, c.baseLocal+uint32(p))
				}
				for _, ci := range c.insts {
					switch ci.op {
					case 0x20, 0x21, 0x22:
						out = append(out, ci.op)
						out = appendU32LEB(out, c.baseLocal+ci.imm1)
						if (ci.op == 0x20 || ci.op == 0x22) && ci.imm1 < 64 && c.nonNullMsk&(1<<ci.imm1) != 0 {
							out = append(out, 0xd4) // ref.as_non_null
						}
					default:
						out = append(out, c.body[ci.start:ci.end]...)
					}
				}
				continue
			}
		}
		out = append(out, fn.BodyBytes[ins.start:ins.end]...)
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	outFn := fn
	outFn.Locals.Runs = newRuns
	outFn.BodyBytes = out
	return outFn, true
}

// resolveRecValType converts a recursive-group-local TypeIdx (Rec: true) inside
// vt into its flattened module-global TypeIdx (Rec: false) relative to ownerTypeIdx.
// Declared function locals (fn.Locals.Runs) must always use module-global TypeIdx.
func resolveRecValType(m *wasm.Module, ownerTypeIdx uint32, vt wasm.ValType) wasm.ValType {
	if vt.Kind() != wasm.ValRef {
		return vt
	}
	rt := vt.Ref()
	if rt.Heap().Kind() != wasm.HeapTypeIndex || !rt.Heap().Type().Rec {
		return vt
	}
	var base uint32
	for _, g := range m.Types {
		n := uint32(len(g.SubTypes))
		if ownerTypeIdx < base+n {
			globalIdx := base + rt.Heap().Type().Index
			return wasm.RefVal(wasm.Ref(rt.Nullable(), wasm.IndexedHeap(wasm.TypeIdx{Index: globalIdx, Rec: false}), rt.Exact()))
		}
		base += n
	}
	return vt
}

// cseImmutableStructGetFunc eliminates redundant (local.get $x; struct.get $T $f)
// loads on immutable (const) struct fields when the first load dominates later
// loads with no intervening write to $x or control-flow join. Tees the first load
// into a fresh local $tmp and replaces dominated duplicates with local.get $tmp.
func cseImmutableStructGetFunc(m *wasm.Module, ft *wasm.CompType, fn wasm.Func, insts []srInst) (wasm.Func, bool) {
	if len(insts) < 6 {
		return fn, false
	}
	nextLocal := uint32(len(ft.Params))
	for _, r := range fn.Locals.Runs {
		nextLocal += r.Count
	}

	type csePlan struct {
		firstGetIdx int
		tmpLocal    uint32
		nonNullRef  bool
		replaces    []int // index of local.get (followed by struct.get at +1)
	}
	var plans []csePlan
	claimed := make([]bool, len(insts))
	var addedRuns []wasm.LocalRun

	for i := 0; i+1 < len(insts); i++ {
		if claimed[i] {
			continue
		}
		g0 := insts[i]
		s0 := insts[i+1]
		if g0.op != 0x20 || s0.op != 0xfb || (s0.sub != 2 && s0.sub != 3 && s0.sub != 4) {
			continue
		}
		localIdx := g0.imm1
		typeIdx := s0.imm1
		fieldIdx := s0.imm2
		getSub := s0.sub

		// Verify field is immutable (const) so no intervening struct.set or call can mutate it.
		st, ok := m.TypeSubType(typeIdx)
		if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(st.Comp.Fields) {
			continue
		}
		field := st.Comp.Fields[fieldIdx]
		isConst := field.Mut() == wasm.Const
		var valType wasm.ValType
		if field.Storage().Packed() {
			valType = wasm.I32
		} else {
			valType = resolveRecValType(m, typeIdx, field.Storage().Val())
		}

		// Scan forward within the dominated region (depth >= 0, stopping at else at depth 0,
		// end at depth < 0, loop at depth 0, or any write to localIdx).
		// For mutable fields, also stop at any call or struct.set to the same fieldIdx.
		depth := 0
		var replaces []int
		for j := i + 2; j < len(insts); j++ {
			ins := insts[j]
			if ins.op == 0x02 || ins.op == 0x04 || ins.op == 0x1f {
				depth++
				continue
			}
			if ins.op == 0x03 {
				// Entering a loop could be re-entered from a backedge that modified localIdx;
				// only safe if localIdx is never written inside the loop, so conservatively stop.
				break
			}
			if ins.op == 0x05 {
				if depth == 0 {
					break
				}
				continue
			}
			if ins.op == 0x0b {
				if depth == 0 {
					break
				}
				depth--
				continue
			}
			if (ins.op == 0x21 || ins.op == 0x22) && ins.imm1 == localIdx {
				break
			}
			if !isConst {
				if ins.op == 0x10 || ins.op == 0x11 || ins.op == 0x14 ||
					(ins.op == 0xfb && ins.sub == 5 && ins.imm2 == fieldIdx) {
					break
				}
			}
			if j+1 < len(insts) && !claimed[j] &&
				ins.op == 0x20 && ins.imm1 == localIdx &&
				insts[j+1].op == 0xfb && insts[j+1].sub == getSub &&
				insts[j+1].imm1 == typeIdx && insts[j+1].imm2 == fieldIdx {
				replaces = append(replaces, j)
				j++ // skip paired struct.get
			}
		}
		if len(replaces) == 0 || len(plans) >= 4 || nextLocal >= 60 {
			continue
		}
		tmpLocal := nextLocal
		nextLocal++
		locType := valType
		nonNull := false
		if valType.Kind() == wasm.ValRef && !valType.Ref().Nullable() {
			locType = wasm.RefVal(wasm.Ref(true, valType.Ref().Heap(), valType.Ref().Exact()))
			nonNull = true
		}
		addedRuns = append(addedRuns, wasm.LocalRun{Count: 1, Type: locType})
		claimed[i] = true
		claimed[i+1] = true
		for _, r := range replaces {
			claimed[r] = true
			claimed[r+1] = true
		}
		plans = append(plans, csePlan{
			firstGetIdx: i + 1,
			tmpLocal:    tmpLocal,
			nonNullRef:  nonNull,
			replaces:    replaces,
		})
	}
	if len(plans) == 0 {
		return fn, false
	}

	teeAt := make(map[int]csePlan, len(plans))
	repAt := make(map[int]csePlan, len(plans)*2)
	for _, p := range plans {
		teeAt[p.firstGetIdx] = p
		for _, r := range p.replaces {
			repAt[r] = p
		}
	}

	out := make([]byte, 0, len(fn.BodyBytes)+len(plans)*4)
	for i := 0; i < len(insts); i++ {
		if p, ok := repAt[i]; ok {
			out = append(out, 0x20) // local.get tmpLocal
			out = appendU32LEB(out, p.tmpLocal)
			if p.nonNullRef {
				out = append(out, 0xd4) // ref.as_non_null
			}
			i++ // skip paired struct.get
			continue
		}
		out = append(out, fn.BodyBytes[insts[i].start:insts[i].end]...)
		if p, ok := teeAt[i]; ok {
			out = append(out, 0x22) // local.tee tmpLocal
			out = appendU32LEB(out, p.tmpLocal)
			if p.nonNullRef {
				out = append(out, 0xd4) // preserve non-null type on stack after widening local.tee
			}
		}
	}

	newRuns := make([]wasm.LocalRun, 0, len(fn.Locals.Runs)+len(addedRuns))
	newRuns = append(newRuns, fn.Locals.Runs...)
	newRuns = append(newRuns, addedRuns...)
	outFn := fn
	outFn.Locals.Runs = newRuns
	outFn.BodyBytes = out
	return outFn, true
}
