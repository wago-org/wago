// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"bytes"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// computePrivateGlobalOwners identifies non-imported, non-exported mutable scalar
// globals referenced by at most one local function in the module. Returns a slice
// indexed by global index: local funcIdx if uniquely owned, -1 if unused, -2 if
// shared across multiple functions, imported, exported, immutable, or non-scalar.
func computePrivateGlobalOwners(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	owner := make([]int32, nGlobals)
	for i := range owner {
		owner[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			owner[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok || !gt.Mutable {
			owner[g] = -2
			continue
		}
		vt := wasm.GlobalValueType(gt)
		if vt.Kind() == wasm.ValRef {
			owner[g] = -2
			continue
		}
		switch mtOf(vt) {
		case mtI32, mtI64, mtF32, mtF64:
		default:
			owner[g] = -2
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			owner[ex.Index.Index] = -2
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || owner[g] == -2 {
				continue
			}
			if owner[g] == -1 {
				owner[g] = int32(fnIdx)
			} else if owner[g] != int32(fnIdx) {
				owner[g] = -2
			}
		}
	}
	return owner
}

// computeGlobalInitOnlyWriters identifies non-imported, non-exported globals
// that are either never written by any global.set (-1) or only written by a
// single uncalled, non-table-referenced local function W (when the module has
// no imported functions that could re-enter W). For every function funcIdx != W,
// such globals are immutable for the entire duration of the call.
func computeGlobalInitOnlyWriters(m *wasm.Module, nGlobals int, allHints []funcHints, sparseGlobals []shared.GlobalHint) []int32 {
	if nGlobals <= 0 || len(allHints) == 0 || len(sparseGlobals) == 0 {
		return nil
	}
	writer := make([]int32, nGlobals)
	for i := range writer {
		writer[i] = -1
	}
	importedGlobals := m.ImportedGlobalCount()
	for g := 0; g < nGlobals; g++ {
		if g < importedGlobals {
			writer[g] = -2
			continue
		}
		gt, ok := m.GlobalTypeByIndex(uint32(g))
		if !ok {
			writer[g] = -2
			continue
		}
		if !gt.Mutable {
			writer[g] = -1
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind == wasm.ExternGlobal && int(ex.Index.Index) < nGlobals {
			if gt, ok := m.GlobalTypeByIndex(uint32(ex.Index.Index)); ok && gt.Mutable {
				writer[ex.Index.Index] = -2
			}
		}
	}
	for fnIdx := range allHints {
		s := allHints[fnIdx].globalStart
		c := allHints[fnIdx].globalCount
		if c == 0 {
			continue
		}
		for _, gh := range sparseGlobals[s : s+c] {
			if !gh.Written {
				continue
			}
			g := int(gh.Index)
			if g < 0 || g >= nGlobals || writer[g] == -2 {
				continue
			}
			if writer[g] == -1 {
				writer[g] = int32(fnIdx)
			} else if writer[g] != int32(fnIdx) {
				writer[g] = -2
			}
		}
	}
	hasImports := m.ImportedFuncCount() > 0
	var inTable []bool
	var exportedFuncs []bool
	nonFuncElems := false
	if !hasImports {
		importedFuncs := m.ImportedFuncCount()
		if m.TableCount() > 0 {
			for _, ex := range m.Exports {
				if ex.Index.Kind == wasm.ExternFunc {
					li := int(ex.Index.Index) - importedFuncs
					if li >= 0 && li < len(allHints) {
						if exportedFuncs == nil {
							exportedFuncs = make([]bool, len(allHints))
						}
						exportedFuncs[li] = true
					}
				}
			}
		}
		for _, e := range m.Elements {
			if e.Kind.Kind != wasm.ElemFuncs {
				nonFuncElems = true
				break
			}
			for _, fidx := range e.Kind.Funcs {
				li := int(fidx) - importedFuncs
				if li >= 0 && li < len(allHints) {
					if inTable == nil {
						inTable = make([]bool, len(allHints))
					}
					inTable[li] = true
				}
			}
		}
		if !nonFuncElems {
			exprHasRefFunc := func(e wasm.Expr) bool {
				if bytes.IndexByte(e.BodyBytes, 0xd2) >= 0 {
					return true
				}
				for _, in := range e.Instrs {
					if in.Kind == wasm.InstrRefFunc {
						return true
					}
				}
				return false
			}
			for i := range m.Globals {
				if exprHasRefFunc(m.Globals[i].Init) {
					nonFuncElems = true
					break
				}
			}
			if !nonFuncElems {
				for i := range m.Tables {
					if m.Tables[i].Init != nil && exprHasRefFunc(*m.Tables[i].Init) {
						nonFuncElems = true
						break
					}
				}
			}
			if !nonFuncElems {
				for i := range m.Code {
					if exprHasRefFunc(m.Code[i].Body) || bytes.IndexByte(m.Code[i].BodyBytes, 0xd2) >= 0 {
						nonFuncElems = true
						break
					}
				}
			}
		}
	}
	anyUseful := false
	for g := 0; g < nGlobals; g++ {
		w := writer[g]
		if w >= 0 {
			if hasImports || nonFuncElems || int(w) >= len(allHints) || allHints[w].inlineCallSites != 0 ||
				(inTable != nil && inTable[w]) || (exportedFuncs != nil && exportedFuncs[w]) {
				writer[g] = -2
			} else {
				anyUseful = true
			}
		} else if w == -1 {
			if gt, ok := m.GlobalTypeByIndex(uint32(g)); ok && gt.Mutable {
				anyUseful = true
			}
		}
	}
	if !anyUseful {
		return nil
	}
	return writer
}

// promotePrivateGlobals promotes dead-on-entry single-function private globals in
// leaf functions into pure SSA values and Phis, eliminating redundant global memory
// traffic and unlocking if-conversion on branches that return struct values via
// module-private scratch globals.
func (f *irFunc) promotePrivateGlobals(funcIdx int, privateGlobalOwner []int32, modGlobals []moduleGlobalPin) bool {
	if f.hasAnyCall || len(privateGlobalOwner) == 0 || funcIdx < 0 || len(f.rpo) == 0 {
		return false
	}
	isPinned := func(g uint32) bool {
		for _, mg := range modGlobals {
			if mg.global == g {
				return true
			}
		}
		return false
	}
	var cands []uint32
	var candTyps []machineType
	seen := make(map[uint32]int, 8)
	for _, bid := range f.rpo {
		for _, nid := range f.blocks[bid].nodes {
			nd := &f.nodes[nid]
			if nd.dead || (nd.op != irGlobalGet && nd.op != irGlobalSet) {
				continue
			}
			g := nd.imm32
			if int(g) >= len(privateGlobalOwner) || privateGlobalOwner[g] != int32(funcIdx) || isPinned(g) {
				continue
			}
			var t machineType
			if nd.op == irGlobalGet {
				t = nd.typ
			} else if nd.arg0 != railIRNoVal && int(nd.arg0) < len(f.nodes) {
				t = f.nodes[nd.arg0].typ
			} else {
				continue
			}
			if idx, ok := seen[g]; ok {
				if candTyps[idx] != t {
					candTyps[idx] = mtNone
				}
			} else if len(cands) < 16 {
				seen[g] = len(cands)
				cands = append(cands, g)
				candTyps = append(candTyps, t)
			}
		}
	}
	if len(cands) == 0 {
		return false
	}
	nBlks := len(f.blocks)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	inRPO := irArenaMake[bool](f.tmpArena, nBlks)
	for _, bid := range f.rpo {
		inRPO[bid] = true
	}
	hasSet := irArenaMake[bool](f.tmpArena, nBlks)
	defIn := irArenaMake[bool](f.tmpArena, nBlks)
	defOut := irArenaMake[bool](f.tmpArena, nBlks)
	lastDef := irArenaMake[uint16](f.tmpArena, nBlks)
	inVal := irArenaMake[uint16](f.tmpArena, nBlks)
	usedRec := irArenaMake[bool](f.tmpArena, nBlks)
	var remap map[uint16]uint16
	promoted := false

	for ci, g := range cands {
		gTyp := candTyps[ci]
		if gTyp != mtI32 && gTyp != mtI64 && gTyp != mtF32 && gTyp != mtF64 {
			continue
		}
		if len(f.nodes)+nBlks >= int(railIRNoVal) || len(f.phis)+nBlks >= 65500 {
			break
		}
		clear(hasSet)
		clear(defIn)
		clear(defOut)
		anySet := false
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					hasSet[bid] = true
					anySet = true
				}
			}
		}
		if !anySet {
			continue
		}
		// Forward must-def fixed point: defIn[b] is true iff every path from
		// entry (block 0) to b writes global g before entering b.
		for _, bid := range f.rpo {
			if bid != 0 {
				defIn[bid] = true
				defOut[bid] = true
			} else {
				defIn[bid] = false
				defOut[bid] = hasSet[bid]
			}
		}
		for changed := true; changed; {
			changed = false
			for _, bid := range f.rpo {
				if bid == 0 {
					continue
				}
				b := &f.blocks[bid]
				allDef := true
				reachPreds := 0
				for _, p := range b.preds {
					if !inRPO[p] {
						continue
					}
					reachPreds++
					if !defOut[p] {
						allDef = false
						break
					}
				}
				if reachPreds == 0 {
					allDef = false
				}
				out := allDef || hasSet[bid]
				if defIn[bid] != allDef || defOut[bid] != out {
					defIn[bid] = allDef
					defOut[bid] = out
					changed = true
				}
			}
		}
		// Verify g is dead-on-entry: every irGlobalGet(g) must be preceded by a
		// write on all paths from entry.
		deadOnEntry := true
		for _, bid := range f.rpo {
			defined := defIn[bid]
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irGlobalGet && nd.imm32 == g {
					if !defined {
						deadOnEntry = false
						break
					}
				} else if nd.op == irGlobalSet && nd.imm32 == g {
					defined = true
				}
			}
			if !deadOnEntry {
				break
			}
		}
		if !deadOnEntry {
			continue
		}

		baseNodes := len(f.nodes)
		basePhis := len(f.phis)
		basePhiInputs := len(f.phiInputs)
		var addedPhiBlks []uint16
		// Record last definition per block and construct minimal SSA Phis lazily.
		for i := range lastDef {
			lastDef[i] = railIRNoVal
			inVal[i] = railIRNoVal
			usedRec[i] = false
		}
		for _, bid := range f.rpo {
			cur := uint16(railIRNoVal)
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					cur = nd.arg0
				}
			}
			lastDef[bid] = cur
		}
		var readBefore func(bid uint16) uint16
		readAtEnd := func(bid uint16) uint16 {
			if lastDef[bid] != railIRNoVal {
				return lastDef[bid]
			}
			return readBefore(bid)
		}
		readBefore = func(bid uint16) uint16 {
			if inVal[bid] != railIRNoVal {
				usedRec[bid] = true
				return inVal[bid]
			}
			b := &f.blocks[bid]
			var rpreds [8]uint16
			rp := rpreds[:0]
			for _, p := range b.preds {
				if inRPO[p] {
					rp = append(rp, p)
				}
			}
			if len(rp) == 1 {
				v := readAtEnd(rp[0])
				inVal[bid] = v
				return v
			}
			if len(rp) == 0 || len(f.nodes)+1 >= int(railIRNoVal) || len(f.phis)+1 >= 65500 {
				return railIRNoVal
			}
			phiIdx := uint16(len(f.phis))
			phiNodeID := uint16(len(f.nodes))
			f.phis = append(f.phis, irPhiDesc{valID: phiNodeID, local: 0xFFFF, typ: gTyp, block: bid})
			f.nodes = append(f.nodes, irNode{
				op: irPhi, typ: gTyp, arg0: phiIdx, arg1: railIRNoVal, arg2: railIRNoVal, block: bid,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			inVal[bid] = phiNodeID
			inputs := make([]irPhiInput, len(rp))
			same := uint16(railIRNoVal)
			allSame := true
			for i, p := range rp {
				v := readAtEnd(p)
				if v == railIRNoVal {
					f.nodes[phiNodeID].dead = true
					return railIRNoVal
				}
				inputs[i] = irPhiInput{pred: p, val: v}
				if v == phiNodeID {
					continue
				}
				if same == railIRNoVal {
					same = v
				} else if same != v {
					allSame = false
				}
			}
			if allSame && same != railIRNoVal && !usedRec[bid] {
				f.nodes[phiNodeID].dead = true
				inVal[bid] = same
				return same
			}
			start := uint32(len(f.phiInputs))
			f.phiInputs = append(f.phiInputs, inputs...)
			f.phis[phiIdx].inStart = start
			f.phis[phiIdx].inCount = uint16(len(inputs))
			f.phis[phiIdx].inCap = uint16(len(inputs))
			f.blocks[bid].phis = append(f.blocks[bid].phis, phiNodeID)
			addedPhiBlks = append(addedPhiBlks, bid)
			return phiNodeID
		}

		// Collect get -> SSA value remappings; abort this global only if capacity hit.
		var gRemap []struct{ from, to uint16 }
		okG := true
		for _, bid := range f.rpo {
			cur := uint16(railIRNoVal)
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nd.op == irGlobalSet && nd.imm32 == g {
					cur = nd.arg0
				} else if nd.op == irGlobalGet && nd.imm32 == g {
					if cur == railIRNoVal {
						cur = readBefore(bid)
					}
					if cur == railIRNoVal {
						okG = false
						break
					}
					gRemap = append(gRemap, struct{ from, to uint16 }{nid, cur})
				}
			}
			if !okG {
				break
			}
		}
		if !okG {
			for i := len(addedPhiBlks) - 1; i >= 0; i-- {
				pb := &f.blocks[addedPhiBlks[i]]
				if len(pb.phis) > 0 {
					pb.phis = pb.phis[:len(pb.phis)-1]
				}
			}
			f.nodes = f.nodes[:baseNodes]
			f.phis = f.phis[:basePhis]
			f.phiInputs = f.phiInputs[:basePhiInputs]
			continue
		}
		for _, bid := range f.rpo {
			for _, nid := range f.blocks[bid].nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op == irGlobalSet && nd.imm32 == g {
					nd.op = irNop
					nd.arg0 = railIRNoVal
					nd.arg1 = railIRNoVal
					nd.arg2 = railIRNoVal
					nd.imm32 = 0
					nd.dead = true
				}
			}
		}
		for _, pair := range gRemap {
			if remap == nil {
				remap = make(map[uint16]uint16, 16)
			}
			remap[pair.from] = pair.to
			f.nodes[pair.from].dead = true
		}
		promoted = true
	}

	if len(remap) > 0 {
		sub := func(v uint16) uint16 {
			for {
				nv, ok := remap[v]
				if !ok {
					return v
				}
				v = nv
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			if b.termCond != railIRNoVal {
				b.termCond = sub(b.termCond)
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() {
					continue
				}
				f.remapNodeArgs(nd, sub)
			}
		}
		for pi := range f.phis {
			p := &f.phis[pi]
			if f.nodes[p.valID].dead {
				continue
			}
			for k := uint16(0); k < p.inCount; k++ {
				inp := &f.phiInputs[p.inStart+uint32(k)]
				inp.val = sub(inp.val)
			}
		}
	}
	return promoted
}

// forwardLocalGlobals eliminates same-block redundant irGlobalGet instructions
// that follow an irGlobalSet or earlier irGlobalGet of the same global with no
