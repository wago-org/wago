// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type irMergeIncoming struct {
	pred uint16
	val  uint16 // railIRNoVal if void
	defs []uint16
}

type irCtrlFrame struct {
	kind         uint8 // 0=func, 1=block, 2=loop, 3=if, 4=unreachable, 5=inline
	resType      machineType
	stackBase    int
	hdrBlk       uint16 // loop header (for loop) or merge block (for block/if/func)
	elseBlk      uint16 // for if
	hasElse      bool
	ifEntryDef   []uint16 // snapshot of curDefs at `if` entry
	loopPhis     []uint16 // phi indices (in fn.phis) created at loop header
	incoming     []irMergeIncoming
	gvnMark      int
	unreachable  bool
	hasCacheSnap bool
}

type irCacheSnap struct {
	mem       [8]irMemCacheEntry
	memLen    uint8
	memValid  bool
	glob      [16]irGlobalCacheEntry
	globLen   uint8
	globValid bool
}

type irGVNUndo struct {
	slot uint16
	prev irGVNEntry
}

type irGVNEntry struct {
	block uint16
	epoch uint32
	op    irOp
	typ   machineType
	sub   uint8
	arg0  uint16
	arg1  uint16
	imm32 uint32
	val   uint16
}

type irMemCacheEntry struct {
	addr  uint16
	val   uint16
	off   uint32
	sub   uint8
	typ   machineType
	width uint8
}

func irMemSubWidth(sub uint8) uint8 {
	switch sub &^ irMemFlagMask {
	case irMemI8S, irMemI8U:
		return 1
	case irMemI16S, irMemI16U:
		return 2
	case irMemI64, irMemF64:
		return 8
	default:
		return 4
	}
}

type irGlobalCacheEntry struct {
	idx uint32
	val uint16
	typ machineType
}

type irBuilder struct {
	fn                   *irFunc
	m                    *wasm.Module
	funcIdx              int
	classifier           wasm.ModuleInstructionClassifier
	inlineTargets        inlineTargetTable
	allowInline          bool
	inHotCaller          bool
	lazyCompile          bool
	calleeClobbers       []irCalleeClobber
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int
	immutableTable       immutableTableHint
	importedFuncs        int
	localTypes           []machineType
	curBlk               uint16
	curDefs              []uint16
	valStack             []uint16
	ctrl                 []irCtrlFrame
	loopDepth            uint8
	unreachable          bool
	memEpoch             uint32
	globalEpoch          uint32
	inlineDepth          int
	inlineNodes          int
	inliningStack        [8]int // local func indices currently being inlined (prevents recursion)
	gvn                  [1024]irGVNEntry
	gvnUndo              []irGVNUndo
	defPool              []uint16 // flat backing pool for frame def snapshots
	memCache             [8]irMemCacheEntry
	memCacheBlk          uint16
	memCacheLen          uint8
	globalCache          [16]irGlobalCacheEntry
	globalCacheBlk       uint16
	globalCacheLen       uint8
	ifCacheStack         [8]irCacheSnap
	ifCacheDepth         int
	inlineCache          []int8 // 0=unknown, -1=no, 1=leaf, 2=1-call (reused per module)
	partialInlineCache   map[int]guardedFastPathMatch
	typeKeyCache         []uint64         // cached StructuralTypeKeyChecked(typeIdx) per module
	typeKeyState         []uint8          // 0=unknown, 1=valid, 2=invalid
	monoTableBuilt       bool             // true once monoByTypeKey is populated for b.m
	monoTableValid       bool             // false if table elements could not be statically scanned
	monoByTypeKey        map[uint64]int32 // canon typeKey -> unique local funcIdx, or -1 if polymorphic
}

func (b *irBuilder) cachedTypeKey(typeIdx uint32) (uint64, bool) {
	if int(typeIdx) < len(b.typeKeyState) {
		switch b.typeKeyState[typeIdx] {
		case 1:
			return b.typeKeyCache[typeIdx], true
		case 2:
			return 0, false
		}
	}
	canon, ok := b.m.StructuralTypeKeyChecked(typeIdx)
	if int(typeIdx) < 16384 {
		if int(typeIdx) >= len(b.typeKeyState) {
			need := int(typeIdx) + 1
			if need < len(b.m.Types) {
				need = len(b.m.Types)
			}
			if need > 16384 {
				need = 16384
			}
			nk := make([]uint64, need)
			ns := make([]uint8, need)
			copy(nk, b.typeKeyCache)
			copy(ns, b.typeKeyState)
			b.typeKeyCache = nk
			b.typeKeyState = ns
		}
		if ok {
			b.typeKeyCache[typeIdx] = canon
			b.typeKeyState[typeIdx] = 1
		} else {
			b.typeKeyState[typeIdx] = 2
		}
	}
	return canon, ok
}

func (b *irBuilder) cachedMonoIndirectTarget(canon uint64) int64 {
	if !b.monoTableBuilt {
		b.monoTableBuilt = true
		b.monoTableValid = true
		m := make(map[uint64]int32, 32)
		for _, elem := range b.m.Elements {
			if elem.Mode.Kind != wasm.ElemActive || elem.Mode.Table != 0 {
				continue
			}
			if elem.Kind.Kind != wasm.ElemFuncs {
				b.monoTableValid = false
				break
			}
			for _, fIdx := range elem.Kind.Funcs {
				local := int(fIdx)
				if local < 0 || local >= len(b.m.Code) {
					b.monoTableValid = false
					break
				}
				declared, ok := b.m.FuncTypeIndex(uint32(local))
				if !ok {
					b.monoTableValid = false
					break
				}
				cand, ok := b.cachedTypeKey(declared.Index)
				if !ok {
					continue
				}
				if prev, exists := m[cand]; !exists {
					m[cand] = int32(local)
				} else if prev != int32(local) {
					m[cand] = -1
				}
			}
			if !b.monoTableValid {
				break
			}
		}
		if b.monoTableValid {
			b.monoByTypeKey = m
		}
	}
	if !b.monoTableValid || b.monoByTypeKey == nil {
		return -1
	}
	if v, ok := b.monoByTypeKey[canon]; ok && v >= 0 {
		return int64(v)
	}
	return -1
}

func (b *irBuilder) carryCaches(fromBlk, toBlk uint16) {
	if b.memCacheBlk == fromBlk {
		b.memCacheBlk = toBlk
	}
	if b.globalCacheBlk == fromBlk {
		b.globalCacheBlk = toBlk
	}
}

func (b *irBuilder) pushIfCacheSnap(entryBlk uint16) bool {
	if b.ifCacheDepth >= len(b.ifCacheStack) {
		return false
	}
	s := &b.ifCacheStack[b.ifCacheDepth]
	s.memValid = b.memCacheBlk == entryBlk && b.memCacheLen > 0
	if s.memValid {
		s.mem = b.memCache
		s.memLen = b.memCacheLen
	}
	s.globValid = b.globalCacheBlk == entryBlk && b.globalCacheLen > 0
	if s.globValid {
		s.glob = b.globalCache
		s.globLen = b.globalCacheLen
	}
	b.ifCacheDepth++
	return true
}

func (b *irBuilder) restoreIfCacheSnap(toBlk uint16) {
	if b.ifCacheDepth <= 0 {
		return
	}
	s := &b.ifCacheStack[b.ifCacheDepth-1]
	if s.memValid {
		b.memCache = s.mem
		b.memCacheLen = s.memLen
		b.memCacheBlk = toBlk
	} else {
		b.memCacheBlk = railIRNoBlock
		b.memCacheLen = 0
	}
	if s.globValid {
		b.globalCache = s.glob
		b.globalCacheLen = s.globLen
		b.globalCacheBlk = toBlk
	} else {
		b.globalCacheBlk = railIRNoBlock
		b.globalCacheLen = 0
	}
}

func (b *irBuilder) popIfCacheSnap() {
	if b.ifCacheDepth > 0 {
		b.ifCacheDepth--
	}
}

func (b *irBuilder) globalCacheLookup(idx uint32, typ machineType) (uint16, bool) {
	if b.globalCacheBlk != b.curBlk {
		return 0, false
	}
	for i := int(b.globalCacheLen) - 1; i >= 0; i-- {
		e := &b.globalCache[i]
		if e.idx == idx && e.typ == typ {
			return e.val, true
		}
	}
	return 0, false
}

func (b *irBuilder) globalCacheSet(idx uint32, val uint16, typ machineType) {
	if b.globalCacheBlk != b.curBlk {
		b.globalCacheBlk = b.curBlk
		b.globalCacheLen = 0
	}
	for i := 0; i < int(b.globalCacheLen); i++ {
		if b.globalCache[i].idx == idx {
			b.globalCache[i] = irGlobalCacheEntry{idx: idx, val: val, typ: typ}
			return
		}
	}
	if int(b.globalCacheLen) < len(b.globalCache) {
		b.globalCache[b.globalCacheLen] = irGlobalCacheEntry{idx: idx, val: val, typ: typ}
		b.globalCacheLen++
		return
	}
	copy(b.globalCache[:len(b.globalCache)-1], b.globalCache[1:])
	b.globalCache[len(b.globalCache)-1] = irGlobalCacheEntry{idx: idx, val: val, typ: typ}
}

func (b *irBuilder) memRangesDisjoint(addr1 uint16, off1 uint32, w1 uint8, addr2 uint16, off2 uint32, w2 uint8) bool {
	if addr1 == addr2 {
		s1, e1 := uint64(off1), uint64(off1)+uint64(w1)
		s2, e2 := uint64(off2), uint64(off2)+uint64(w2)
		return e1 <= s2 || e2 <= s1
	}
	n1 := &b.fn.nodes[addr1]
	n2 := &b.fn.nodes[addr2]
	if n1.op == irConstI32 && n2.op == irConstI32 {
		s1 := uint64(uint32(n1.imm64)) + uint64(off1)
		e1 := s1 + uint64(w1)
		s2 := uint64(uint32(n2.imm64)) + uint64(off2)
		e2 := s2 + uint64(w2)
		return e1 <= s2 || e2 <= s1
	}
	return false
}

func (b *irBuilder) memCacheLookup(addr uint16, off uint32, sub uint8, typ machineType) (uint16, bool) {
	if b.memCacheBlk != b.curBlk {
		return 0, false
	}
	for i := int(b.memCacheLen) - 1; i >= 0; i-- {
		e := &b.memCache[i]
		if e.addr == addr && e.off == off && e.sub == sub && e.typ == typ {
			return e.val, true
		}
	}
	return 0, false
}

func (b *irBuilder) memCacheInsert(entry irMemCacheEntry) {
	if b.memCacheBlk != b.curBlk {
		b.memCacheBlk = b.curBlk
		b.memCacheLen = 0
	}
	for i := 0; i < int(b.memCacheLen); i++ {
		e := &b.memCache[i]
		if e.addr == entry.addr && e.off == entry.off && e.sub == entry.sub && e.typ == entry.typ {
			*e = entry
			return
		}
	}
	if int(b.memCacheLen) < len(b.memCache) {
		b.memCache[b.memCacheLen] = entry
		b.memCacheLen++
		return
	}
	copy(b.memCache[:len(b.memCache)-1], b.memCache[1:])
	b.memCache[len(b.memCache)-1] = entry
}

func (b *irBuilder) memCacheKillOverlapping(addr uint16, off uint32, w uint8) {
	if b.memCacheBlk != b.curBlk {
		b.memCacheLen = 0
		return
	}
	out := 0
	for i := 0; i < int(b.memCacheLen); i++ {
		e := b.memCache[i]
		if b.memRangesDisjoint(e.addr, e.off, e.width, addr, off, w) {
			b.memCache[out] = e
			out++
		}
	}
	b.memCacheLen = uint8(out)
}

func (b *irBuilder) gvnSet(idx uint16, entry irGVNEntry) {
	b.gvnUndo = append(b.gvnUndo, irGVNUndo{slot: idx, prev: b.gvn[idx]})
	b.gvn[idx] = entry
}

func (b *irBuilder) gvnUnwind(mark int) {
	for len(b.gvnUndo) > mark {
		u := b.gvnUndo[len(b.gvnUndo)-1]
		b.gvnUndo = b.gvnUndo[:len(b.gvnUndo)-1]
		b.gvn[u.slot] = u.prev
	}
}

func (b *irBuilder) snapDefs() []uint16 {
	n := len(b.curDefs)
	if n == 0 {
		return nil
	}
	if len(b.defPool)+n > cap(b.defPool) {
		b.defPool = irArenaCap[uint16](b.fn.tmpArena, max(4096, n*64))
	}
	start := len(b.defPool)
	b.defPool = append(b.defPool, b.curDefs...)
	return b.defPool[start : start+n]
}

func (b *irBuilder) newBlock(loopDepth uint8) (uint16, error) {
	if len(b.fn.blocks) >= railIRMaxBlocks {
		return railIRNoBlock, errRailIRFallback
	}
	id := uint16(len(b.fn.blocks))
	preds := irArenaCap[uint16](b.fn.arena, 2)
	nodes := irArenaCap[uint16](b.fn.arena, 16)
	b.fn.blocks = append(b.fn.blocks, irBlock{
		id:         id,
		preds:      preds,
		nodes:      nodes,
		loopDepth:  loopDepth,
		loopEndBlk: railIRNoBlock,
		idom:       railIRNoBlock,
		termCond:   railIRNoVal,
		succ0:      railIRNoBlock,
		succ1:      railIRNoBlock,
	})
	return id, nil
}

func (b *irBuilder) addNode(n irNode) (uint16, error) {
	if len(b.fn.nodes) >= railIRMaxNodes {
		return railIRNoVal, errRailIRFallback
	}
	id := uint16(len(b.fn.nodes))
	n.block = b.curBlk
	n.physReg = regNone
	n.homeSlot = railIRNoSlot
	b.fn.nodes = append(b.fn.nodes, n)
	flags := irOpFlagTable[n.op]
	if n.typ.isFloat() {
		flags |= irFlagFloat
	}
	b.fn.opFlags |= flags
	if n.op == irPhi {
		b.fn.blocks[b.curBlk].phis = append(b.fn.blocks[b.curBlk].phis, id)
	} else {
		b.fn.blocks[b.curBlk].nodes = append(b.fn.blocks[b.curBlk].nodes, id)
	}
	return id, nil
}

func (b *irBuilder) addConst(op irOp, typ machineType, bits uint64) (uint16, error) {
	// Dominator-scoped GVN for constants.
	h := uint32(op)*31 ^ uint32(bits) ^ uint32(bits>>32)*17
	idx := uint16(h & 1023)
	slot := &b.gvn[idx]
	if slot.block != railIRNoBlock && slot.op == op && slot.typ == typ && b.fn.nodes[slot.val].imm64 == bits {
		return slot.val, nil
	}
	id, err := b.addNode(irNode{op: op, typ: typ, imm64: bits})
	if err != nil {
		return railIRNoVal, err
	}
	b.gvnSet(idx, irGVNEntry{block: b.curBlk, op: op, typ: typ, val: id})
	return id, nil
}

func (b *irBuilder) addGVNNode(n irNode, useMemEpoch bool) (uint16, error) {
	ep := uint32(0)
	if useMemEpoch {
		if n.op == irGlobalGet {
			ep = b.globalEpoch
		} else {
			ep = b.memEpoch
		}
	}
	h := uint32(n.op)*31 ^ uint32(n.arg0)*131 ^ uint32(n.arg1)*977 ^ n.imm32*17 ^ uint32(n.sub)*7 ^ ep*13
	idx := uint16(h & 1023)
	slot := &b.gvn[idx]
	if slot.block != railIRNoBlock && slot.epoch == ep && slot.op == n.op && slot.typ == n.typ &&
		slot.sub == n.sub && slot.arg0 == n.arg0 && slot.arg1 == n.arg1 && slot.imm32 == n.imm32 {
		return slot.val, nil
	}
	id, err := b.addNode(n)
	if err != nil {
		return railIRNoVal, err
	}
	b.gvnSet(idx, irGVNEntry{
		block: b.curBlk, epoch: ep, op: n.op, typ: n.typ, sub: n.sub,
		arg0: n.arg0, arg1: n.arg1, imm32: n.imm32, val: id,
	})
	return id, nil
}

func (b *irBuilder) createPhi(blk uint16, local uint16, typ machineType, capIn uint16) (phiIdx int, valID uint16, err error) {
	if len(b.fn.nodes) >= railIRMaxNodes {
		return 0, railIRNoVal, errRailIRFallback
	}
	phiIdx = len(b.fn.phis)
	inStart := uint32(len(b.fn.phiInputs))
	for i := uint16(0); i < capIn; i++ {
		b.fn.phiInputs = append(b.fn.phiInputs, irPhiInput{pred: railIRNoBlock, val: railIRNoVal})
	}
	valID = uint16(len(b.fn.nodes))
	b.fn.nodes = append(b.fn.nodes, irNode{
		op: irPhi, typ: typ, arg0: uint16(phiIdx), block: blk,
		physReg: regNone, homeSlot: railIRNoSlot,
	})
	b.fn.blocks[blk].phis = append(b.fn.blocks[blk].phis, valID)
	b.fn.phis = append(b.fn.phis, irPhiDesc{
		valID: valID, local: local, typ: typ, block: blk,
		inStart: inStart, inCount: 0, inCap: capIn,
	})
	return phiIdx, valID, nil
}

func (b *irBuilder) appendPhiInput(phiIdx int, pred, val uint16) {
	p := &b.fn.phis[phiIdx]
	if p.inCount < p.inCap {
		b.fn.phiInputs[p.inStart+uint32(p.inCount)] = irPhiInput{pred: pred, val: val}
		p.inCount++
		return
	}
	// Grow by copying to end of phiInputs.
	newCap := p.inCap * 2
	if newCap < 4 {
		newCap = 4
	}
	newStart := uint32(len(b.fn.phiInputs))
	for i := uint16(0); i < p.inCount; i++ {
		b.fn.phiInputs = append(b.fn.phiInputs, b.fn.phiInputs[p.inStart+uint32(i)])
	}
	b.fn.phiInputs = append(b.fn.phiInputs, irPhiInput{pred: pred, val: val})
	for i := p.inCount + 1; i < newCap; i++ {
		b.fn.phiInputs = append(b.fn.phiInputs, irPhiInput{pred: railIRNoBlock, val: railIRNoVal})
	}
	p.inStart = newStart
	p.inCount++
	p.inCap = newCap
}

func (b *irBuilder) addEdge(pred, succ uint16) {
	b.fn.blocks[succ].preds = append(b.fn.blocks[succ].preds, pred)
}

func (b *irBuilder) pushVal(v uint16) { b.valStack = append(b.valStack, v) }
func (b *irBuilder) popVal() (uint16, error) {
	if len(b.valStack) == 0 {
		return railIRNoVal, errRailIRFallback
	}
	v := b.valStack[len(b.valStack)-1]
	b.valStack = b.valStack[:len(b.valStack)-1]
	return v, nil
}

func (b *irBuilder) recordBranchTo(targetIdx int, predBlk uint16, branchVal uint16) {
	fr := &b.ctrl[targetIdx]
	if fr.kind == 2 { // loop: add backedge inputs directly to loop header Phis
		b.addEdge(predBlk, fr.hdrBlk)
		for _, pi := range fr.loopPhis {
			loc := b.fn.phis[pi].local
			b.appendPhiInput(int(pi), predBlk, b.curDefs[loc])
		}
		return
	}
	b.addEdge(predBlk, fr.hdrBlk)
	fr.incoming = append(fr.incoming, irMergeIncoming{
		pred: predBlk,
		val:  branchVal,
		defs: b.snapDefs(),
	})
}

// scanLoopWrittenLocals finds all local indices modified inside a loop body.
func (b *irBuilder) scanLoopWrittenLocals(r *wasm.Reader) ([]uint16, bool) {
	peek := *r
	depth := 0
	var seen [railIRMaxLocals]bool
	var written []uint16
	var imm wasm.InstructionImmediate
	for peek.HasNext() {
		op, err := peek.Byte()
		if err != nil {
			return nil, false
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			if _, err := peek.I64(); err != nil {
				return nil, false
			}
			depth++
			continue
		case 0x0b: // end
			if depth == 0 {
				return written, true
			}
			depth--
			continue
		case 0x21, 0x22: // local.set, local.tee
			x, err := peek.U32()
			if err != nil || int(x) >= len(b.localTypes) {
				return nil, false
			}
			if !seen[x] {
				seen[x] = true
				written = append(written, uint16(x))
			}
			continue
		}
		if b.classifier.ClassifyInto(&peek, op, &imm) != nil {
			return nil, false
		}
	}
	return nil, false
}

func buildRailIR(
	m *wasm.Module,
	funcIdx int,
	ft *wasm.CompType,
	localTypes []machineType,
	body []byte,
	inlineTargets inlineTargetTable,
	allowInline bool,
	inHotCaller bool,
	calleeClobbers []irCalleeClobber,
	globalInitOnlyWriter []int32,
	startGlobalConsts []shared.StartGlobalConst,
	startReachable []bool,
	startFuncIdx int,
	immutableTable immutableTableHint,
	lazyCompile bool,
	reuseIR *irFunc,
) (*irFunc, error) {
	if len(localTypes) > railIRMaxLocals || len(ft.Results) > 1 {
		return nil, errRailIRFallback
	}
	for _, t := range localTypes {
		if t != mtI32 && t != mtI64 && t != mtF32 && t != mtF64 {
			return nil, errRailIRFallback
		}
	}
	resType := mtNone
	if len(ft.Results) == 1 {
		resType = mtOf(ft.Results[0])
		if resType != mtI32 && resType != mtI64 && resType != mtF32 && resType != mtF64 {
			return nil, errRailIRFallback
		}
	}

	var irf *irFunc
	if reuseIR != nil {
		irf = resetIRFunc(reuseIR)
	} else {
		irf = acquireIRFunc()
	}
	succeeded := false
	defer func() {
		if !succeeded && reuseIR == nil {
			releaseIRFunc(irf)
		}
	}()
	irf.nParams = len(ft.Params)
	irf.nLocals = len(localTypes)
	irf.resultType = resType

	a := irf.arena
	estNodes := max(128, len(body)/3)
	if estNodes > railIRMaxNodes {
		estNodes = railIRMaxNodes
	}
	irf.nodes = irArenaCap[irNode](a, estNodes)
	irf.phis = irArenaCap[irPhiDesc](a, max(32, estNodes/2))
	irf.phiInputs = irArenaCap[irPhiInput](a, max(64, estNodes))
	irf.extraArgs = irArenaCap[uint16](a, max(64, estNodes/2))
	irf.tableTargets = irArenaCap[uint16](a, 64)
	irf.rpo = irArenaCap[uint16](a, max(32, estNodes/4))
	irf.callSites = irArenaCap[irCallSitePos](a, 64)
	buildMark := irf.tmpArena.Mark()
	defer irf.tmpArena.Rewind(buildMark)
	irf.raDefPool = irArenaCap[uint16](irf.tmpArena, max(1024, len(localTypes)*32))

	if irf.builder == nil {
		irf.builder = &irBuilder{}
	}
	b := irf.builder
	var cachedCls wasm.ModuleInstructionClassifier
	var cachedIC []int8
	var cachedPIC map[int]guardedFastPathMatch
	var cachedTK []uint64
	var cachedTKS []uint8
	var cachedMonoBuilt, cachedMonoValid bool
	var cachedMonoMap map[uint64]int32
	if b.m == m {
		cachedCls = b.classifier
		cachedIC = b.inlineCache
		cachedPIC = b.partialInlineCache
		cachedTK = b.typeKeyCache
		cachedTKS = b.typeKeyState
		cachedMonoBuilt = b.monoTableBuilt
		cachedMonoValid = b.monoTableValid
		cachedMonoMap = b.monoByTypeKey
	} else {
		cachedCls = wasm.NewModuleInstructionClassifier(m, true)
		if nCode := len(m.Code); nCode <= 8192 {
			if cap(b.inlineCache) >= nCode {
				cachedIC = b.inlineCache[:nCode]
				clear(cachedIC)
			} else {
				cachedIC = make([]int8, nCode)
			}
		}
	}
	var cachedCtrl []irCtrlFrame
	if cap(b.ctrl) > 0 && cap(b.ctrl) <= 256 {
		allCtrl := b.ctrl[:cap(b.ctrl)]
		for i := range allCtrl {
			allCtrl[i].ifEntryDef = nil
			if cap(allCtrl[i].incoming) > 0 {
				clear(allCtrl[i].incoming[:cap(allCtrl[i].incoming)])
				allCtrl[i].incoming = allCtrl[i].incoming[:0]
			}
		}
		cachedCtrl = b.ctrl[:0]
	} else {
		cachedCtrl = make([]irCtrlFrame, 0, 32)
	}
	*b = irBuilder{
		fn:                   irf,
		m:                    m,
		funcIdx:              funcIdx,
		classifier:           cachedCls,
		inlineTargets:        inlineTargets,
		allowInline:          allowInline,
		inHotCaller:          inHotCaller,
		lazyCompile:          lazyCompile,
		calleeClobbers:       calleeClobbers,
		globalInitOnlyWriter: globalInitOnlyWriter,
		startGlobalConsts:    startGlobalConsts,
		startReachable:       startReachable,
		startFuncIdx:         startFuncIdx,
		immutableTable:       immutableTable,
		importedFuncs:        m.ImportedFuncCount(),
		localTypes:           localTypes,
		curDefs:              irArenaMake[uint16](irf.tmpArena, len(localTypes)),
		valStack:             irArenaCap[uint16](irf.tmpArena, 128),
		ctrl:                 cachedCtrl,
		gvnUndo:              irArenaCap[irGVNUndo](irf.tmpArena, 1024),
		defPool:              irf.raDefPool,
		inlineCache:          cachedIC,
		partialInlineCache:   cachedPIC,
		typeKeyCache:         cachedTK,
		typeKeyState:         cachedTKS,
		monoTableBuilt:       cachedMonoBuilt,
		monoTableValid:       cachedMonoValid,
		monoByTypeKey:        cachedMonoMap,
	}
	for i := range b.gvn {
		b.gvn[i].block = railIRNoBlock
	}

	entryBlk, err := b.newBlock(0)
	if err != nil {
		return nil, err
	}
	exitBlk, err := b.newBlock(0)
	if err != nil {
		return nil, err
	}
	b.curBlk = entryBlk

	// Initialize parameters as irParam nodes and declared locals as zero constants.
	for i := 0; i < len(ft.Params); i++ {
		id, err := b.addNode(irNode{op: irParam, typ: localTypes[i], imm32: uint32(i)})
		if err != nil {
			return nil, err
		}
		b.curDefs[i] = id
	}
	for i := len(ft.Params); i < len(localTypes); i++ {
		var cop irOp
		switch localTypes[i] {
		case mtI32:
			cop = irConstI32
		case mtI64:
			cop = irConstI64
		case mtF32:
			cop = irConstF32
		case mtF64:
			cop = irConstF64
		}
		id, err := b.addConst(cop, localTypes[i], 0)
		if err != nil {
			return nil, err
		}
		b.curDefs[i] = id
	}

	// Push function frame (targets exitBlk).
	b.ctrl = append(b.ctrl, irCtrlFrame{
		kind:      0,
		resType:   resType,
		stackBase: 0,
		hdrBlk:    exitBlk,
	})

	r := wasm.NewReader(body)
	if err := b.lowerStream(r, false); err != nil {
		return nil, err
	}
	irf.raDefPool = nil
	succeeded = true
	return irf, nil
}

func (b *irBuilder) decodeBlockType(r *wasm.Reader) (machineType, error) {
	bt, err := r.I64()
	if err != nil {
		return mtNone, errRailIRFallback
	}
	switch bt {
	case -0x40: // void (0x40)
		return mtNone, nil
	case -1: // i32 (0x7f)
		return mtI32, nil
	case -2: // i64 (0x7e)
		return mtI64, nil
	case -3: // f32 (0x7d)
		return mtF32, nil
	case -4: // f64 (0x7c)
		return mtF64, nil
	default:
		if bt >= 0 {
			ft, ok := b.m.TypeFunc(uint32(bt))
			if !ok || len(ft.Params) != 0 || len(ft.Results) > 1 {
				return mtNone, errRailIRFallback
			}
			if len(ft.Results) == 0 {
				return mtNone, nil
			}
			t := mtOf(ft.Results[0])
			if t == mtI32 || t == mtI64 || t == mtF32 || t == mtF64 {
				return t, nil
			}
		}
		return mtNone, errRailIRFallback
	}
}

func (b *irBuilder) lowerStream(r *wasm.Reader, inlined bool) error {
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return errRailIRFallback
		}
		if b.unreachable {
			if err := b.skipUnreachableOp(r, op, inlined); err != nil {
				return err
			}
			if inlined && len(b.ctrl) == 0 {
				return nil
			}
			continue
		}
		switch op {
		case 0x00: // unreachable
			b.fn.blocks[b.curBlk].term = irTermTrap
			b.unreachable = true

		case 0x01: // nop

		case 0x02: // block
			rt, err := b.decodeBlockType(r)
			if err != nil {
				return err
			}
			mergeBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			b.ctrl = append(b.ctrl, irCtrlFrame{
				kind: 1, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
			})

		case 0x03: // loop
			rt, err := b.decodeBlockType(r)
			if err != nil {
				return err
			}
			written, ok := b.scanLoopWrittenLocals(r)
			if !ok {
				return errRailIRFallback
			}
			b.loopDepth++
			b.fn.hasAnyLoop = true
			b.memEpoch++
			b.globalEpoch++
			hdrBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			b.fn.blocks[hdrBlk].isLoopHdr = true
			// Terminate preheader -> hdrBlk.
			preBlk := b.curBlk
			b.fn.blocks[preBlk].term = irTermJump
			b.fn.blocks[preBlk].succ0 = hdrBlk
			b.addEdge(preBlk, hdrBlk)

			b.curBlk = hdrBlk
			loopPhis := make([]uint16, 0, len(written))
			for _, loc := range written {
				pi, vid, err := b.createPhi(hdrBlk, loc, b.localTypes[loc], 2)
				if err != nil {
					return err
				}
				b.appendPhiInput(pi, preBlk, b.curDefs[loc])
				b.curDefs[loc] = vid
				loopPhis = append(loopPhis, uint16(pi))
			}
			b.ctrl = append(b.ctrl, irCtrlFrame{
				kind: 2, resType: rt, stackBase: len(b.valStack),
				hdrBlk: hdrBlk, loopPhis: loopPhis, gvnMark: len(b.gvnUndo),
			})

		case 0x04: // if
			rt, err := b.decodeBlockType(r)
			if err != nil {
				return err
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			if cnd := &b.fn.nodes[cond]; cnd.op == irConstI32 {
				if uint32(cnd.imm64) == 0 {
					hitElse, err := b.skipConstIfArm(r, true)
					if err != nil {
						return err
					}
					if !hitElse {
						break
					}
					mergeBlk, err := b.newBlock(b.loopDepth)
					if err != nil {
						return err
					}
					b.ctrl = append(b.ctrl, irCtrlFrame{
						kind: 1, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
					})
					break
				}
				mergeBlk, err := b.newBlock(b.loopDepth)
				if err != nil {
					return err
				}
				b.ctrl = append(b.ctrl, irCtrlFrame{
					kind: 6, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
				})
				break
			}
			thenBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			elseBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			mergeBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			entryBlk := b.curBlk
			b.fn.blocks[entryBlk].term = irTermBranch
			b.fn.blocks[entryBlk].termCond = cond
			b.fn.blocks[entryBlk].succ0 = thenBlk
			b.fn.blocks[entryBlk].succ1 = elseBlk
			b.addEdge(entryBlk, thenBlk)
			b.addEdge(entryBlk, elseBlk)

			entryDefs := b.snapDefs()
			hasSnap := b.pushIfCacheSnap(entryBlk)
			b.ctrl = append(b.ctrl, irCtrlFrame{
				kind: 3, resType: rt, stackBase: len(b.valStack),
				hdrBlk: mergeBlk, elseBlk: elseBlk, ifEntryDef: entryDefs, gvnMark: len(b.gvnUndo),
				hasCacheSnap: hasSnap,
			})
			b.carryCaches(entryBlk, thenBlk)
			b.curBlk = thenBlk

		case 0x05: // else
			fr := &b.ctrl[len(b.ctrl)-1]
			if fr.kind == 6 {
				if _, err := b.skipConstIfArm(r, false); err != nil {
					return err
				}
				if err := b.handleEnd(); err != nil {
					return err
				}
				if inlined && len(b.ctrl) == 0 {
					return nil
				}
				break
			}
			if fr.kind != 3 || fr.hasElse {
				return errRailIRFallback
			}
			// Fallthrough of `then` arm into mergeBlk.
			var v uint16 = railIRNoVal
			if fr.resType != mtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.blocks[b.curBlk].term = irTermJump
			b.fn.blocks[b.curBlk].succ0 = fr.hdrBlk
			b.recordBranchTo(len(b.ctrl)-1, b.curBlk, v)
			fr.hasElse = true
			b.gvnUnwind(fr.gvnMark)
			b.valStack = b.valStack[:fr.stackBase]
			copy(b.curDefs, fr.ifEntryDef)
			b.curBlk = fr.elseBlk
			if fr.hasCacheSnap {
				b.restoreIfCacheSnap(fr.elseBlk)
			}

		case 0x0b: // end
			if inlined && len(b.ctrl) == 0 {
				return nil
			}
			if err := b.handleEnd(); err != nil {
				return err
			}
			if inlined && len(b.ctrl) == 0 {
				return nil
			}

		case 0x0c: // br
			label, err := r.U32()
			if err != nil {
				return errRailIRFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return errRailIRFallback
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = railIRNoVal
			if fr.kind != 2 && fr.resType != mtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.blocks[b.curBlk].term = irTermJump
			b.fn.blocks[b.curBlk].succ0 = fr.hdrBlk
			b.recordBranchTo(tIdx, b.curBlk, v)
			b.unreachable = true

		case 0x0d: // br_if
			label, err := r.U32()
			if err != nil {
				return errRailIRFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return errRailIRFallback
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = railIRNoVal
			if fr.kind != 2 && fr.resType != mtNone {
				if len(b.valStack) == 0 {
					return errRailIRFallback
				}
				v = b.valStack[len(b.valStack)-1] // br_if peeks value for fallthrough!
			}
			fallBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				return err
			}
			cur := b.curBlk
			b.fn.blocks[cur].term = irTermBranch
			b.fn.blocks[cur].termCond = cond
			b.fn.blocks[cur].succ0 = fr.hdrBlk
			b.fn.blocks[cur].succ1 = fallBlk
			b.recordBranchTo(tIdx, cur, v)
			b.addEdge(cur, fallBlk)
			b.carryCaches(cur, fallBlk)
			b.curBlk = fallBlk

		case 0x0e: // br_table
			cnt, err := r.U32()
			if err != nil || cnt > 256 {
				return errRailIRFallback
			}
			var labels [257]uint32
			for j := uint32(0); j <= cnt; j++ {
				labels[j], err = r.U32()
				if err != nil {
					return errRailIRFallback
				}
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			defIdx := len(b.ctrl) - 1 - int(labels[cnt])
			if defIdx < 0 {
				return errRailIRFallback
			}
			defFr := &b.ctrl[defIdx]
			var v uint16 = railIRNoVal
			if defFr.kind != 2 && defFr.resType != mtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			cur := b.curBlk
			tStart := uint32(len(b.fn.tableTargets))
			for j := uint32(0); j < cnt; j++ {
				ti := len(b.ctrl) - 1 - int(labels[j])
				if ti < 0 {
					return errRailIRFallback
				}
				b.fn.tableTargets = append(b.fn.tableTargets, b.ctrl[ti].hdrBlk)
				b.recordBranchTo(ti, cur, v)
			}
			b.recordBranchTo(defIdx, cur, v)
			b.fn.blocks[cur].term = irTermBrTable
			b.fn.opFlags |= irFlagBrTable
			b.fn.blocks[cur].termCond = cond
			b.fn.blocks[cur].succ0 = defFr.hdrBlk
			b.fn.blocks[cur].tableStart = tStart
			b.fn.blocks[cur].tableCount = cnt
			b.unreachable = true

		case 0x0f: // return
			var v uint16 = railIRNoVal
			retType := b.fn.resultType
			if len(b.ctrl) > 0 && b.ctrl[0].kind == 5 {
				retType = b.ctrl[0].resType
			}
			if retType != mtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			if len(b.ctrl) > 0 && b.ctrl[0].kind == 5 {
				// Return inside an inlined callee: branch to the inline merge block!
				b.fn.blocks[b.curBlk].term = irTermJump
				b.fn.blocks[b.curBlk].succ0 = b.ctrl[0].hdrBlk
				b.recordBranchTo(0, b.curBlk, v)
			} else {
				b.fn.blocks[b.curBlk].term = irTermReturn
				b.fn.blocks[b.curBlk].termCond = v
			}
			b.unreachable = true

		case 0x10: // call
			idx, err := r.U32()
			if err != nil {
				return errRailIRFallback
			}
			if err := b.lowerCall(int(idx), b.isColdCallSite(r)); err != nil {
				return err
			}

		case 0x11: // call_indirect
			if err := b.lowerCallIndirect(r); err != nil {
				return err
			}

		case 0x1a: // drop
			if _, err := b.popVal(); err != nil {
				return err
			}

		case 0x1b, 0x1c: // select / select t*
			if op == 0x1c {
				nTypes, err := r.U32()
				if err != nil || nTypes != 1 {
					return errRailIRFallback
				}
				vt, err := r.Byte()
				if err != nil || (vt != 0x7f && vt != 0x7e && vt != 0x7d && vt != 0x7c) {
					return errRailIRFallback
				}
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			valFalse, err := b.popVal()
			if err != nil {
				return err
			}
			valTrue, err := b.popVal()
			if err != nil {
				return err
			}
			if valTrue == valFalse {
				b.pushVal(valTrue)
				continue
			}
			if cnd := &b.fn.nodes[cond]; cnd.op == irConstI32 {
				if uint32(cnd.imm64) != 0 {
					b.pushVal(valTrue)
				} else {
					b.pushVal(valFalse)
				}
				continue
			}
			if ones, _ := b.knownBits32(cond, 4); ones != 0 {
				b.pushVal(valTrue)
				continue
			}
			// Fold redundant IEEE-754 quiet-NaN canonicalization emitted by LLVM/SIMDe:
			//   select(f32.reinterpret_i32(i32.reinterpret_f32(y) | 0x7FC00000), y, y != y) -> y
			// (and the f64 / y == y equivalents) when y is produced by an op whose hardware
			// instruction already quiets any signaling NaN (VROUND*/VSQRT*/VADD*/VSUB*/VMUL*/VDIV*).
			if folded, ok := b.tryFoldQuietNaNSelect(valTrue, valFalse, cond); ok {
				b.pushVal(folded)
				continue
			}
			typ := b.fn.nodes[valTrue].typ
			id, err := b.addNode(irNode{op: irSelect, typ: typ, arg0: valTrue, arg1: valFalse, arg2: cond})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x20: // local.get
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return errRailIRFallback
			}
			b.pushVal(b.curDefs[x])

		case 0x21: // local.set
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return errRailIRFallback
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			b.curDefs[x] = v

		case 0x22: // local.tee
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return errRailIRFallback
			}
			if len(b.valStack) == 0 {
				return errRailIRFallback
			}
			if b.localTypes[x] == mtF64 && !inlined && hasNewtonSqrtChain(r, x) {
				return errRailIRFallback
			}
			b.curDefs[x] = b.valStack[len(b.valStack)-1]

		case 0x23: // global.get
			g, err := r.U32()
			if err != nil {
				return errRailIRFallback
			}
			gt, ok := b.globalType(g)
			if !ok {
				return errRailIRFallback
			}
			mt := mtOf(wasm.GlobalValueType(gt))
			if mt != mtI32 && mt != mtI64 && mt != mtF32 && mt != mtF64 {
				return errRailIRFallback
			}
			if !gt.Mutable || (int(g) < len(b.globalInitOnlyWriter) && b.globalInitOnlyWriter[g] == -1) {
				if cop, cbits, ok := b.immutableGlobalConst(g, mt); ok {
					id, err := b.addConst(cop, mt, cbits)
					if err != nil {
						return err
					}
					b.pushVal(id)
					break
				}
			}
			if int(g) < len(b.startGlobalConsts) && b.startGlobalConsts[g].Valid && b.funcIdx != b.startFuncIdx {
				sc := b.startGlobalConsts[g]
				if sc.BeforeFirstCall || (b.startReachable != nil && b.funcIdx >= 0 && b.funcIdx < len(b.startReachable) && !b.startReachable[b.funcIdx]) {
					var cop irOp
					switch mt {
					case mtI32:
						cop = irConstI32
					case mtI64:
						cop = irConstI64
					case mtF32:
						cop = irConstF32
					case mtF64:
						cop = irConstF64
					}
					if cop != 0 {
						id, err := b.addConst(cop, mt, sc.Bits)
						if err != nil {
							return err
						}
						b.pushVal(id)
						break
					}
				}
			}
			if hit, ok := b.globalCacheLookup(g, mt); ok {
				b.pushVal(hit)
				break
			}
			isReadOnly := !gt.Mutable || (int(g) < len(b.globalInitOnlyWriter) &&
				(b.globalInitOnlyWriter[g] == -1 || (b.globalInitOnlyWriter[g] >= 0 && b.globalInitOnlyWriter[g] != int32(b.funcIdx))))
			var sub uint8
			if isReadOnly {
				sub = 1 // immutable / init-only global: never invalidated by calls or global.set
			}
			id, err := b.addGVNNode(irNode{op: irGlobalGet, typ: mt, sub: sub, imm32: g}, !isReadOnly)
			if err != nil {
				return err
			}
			b.globalCacheSet(g, id, mt)
			b.pushVal(id)

		case 0x24: // global.set
			g, err := r.U32()
			if err != nil {
				return errRailIRFallback
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			b.globalEpoch++
			if _, err := b.addNode(irNode{op: irGlobalSet, typ: mtNone, arg0: v, imm32: g}); err != nil {
				return err
			}
			b.globalCacheSet(g, v, b.fn.nodes[v].typ)
			if gt, ok := b.globalType(g); ok {
				mt := mtOf(wasm.GlobalValueType(gt))
				if mt == mtI32 || mt == mtI64 || mt == mtF32 || mt == mtF64 {
					h := uint32(irGlobalGet)*31 ^ uint32(0)*131 ^ uint32(0)*977 ^ g*17 ^ uint32(0)*7 ^ b.globalEpoch*13
					b.gvnSet(uint16(h&1023), irGVNEntry{
						block: b.curBlk, epoch: b.globalEpoch, op: irGlobalGet, typ: mt,
						arg0: 0, arg1: 0, imm32: g, val: v,
					})
				}
			}

		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35:
			if err := b.lowerLoad(r, op); err != nil {
				return err
			}

		case 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			if err := b.lowerStore(r, op); err != nil {
				return err
			}

		case 0x3f: // memory.size
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return errRailIRFallback
			}
			id, err := b.addNode(irNode{op: irMemSize, typ: mtI32})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x40: // memory.grow
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return errRailIRFallback
			}
			delta, err := b.popVal()
			if err != nil {
				return err
			}
			id, err := b.addNode(irNode{op: irMemGrow, typ: mtI32, arg0: delta, arg1: railIRNoVal})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x41: // i32.const
			v, err := r.I32()
			if err != nil {
				return errRailIRFallback
			}
			id, err := b.addConst(irConstI32, mtI32, uint64(uint32(v)))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x42: // i64.const
			v, err := r.I64()
			if err != nil {
				return errRailIRFallback
			}
			id, err := b.addConst(irConstI64, mtI64, uint64(v))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x43: // f32.const
			bs, err := r.Bytes(4)
			if err != nil {
				return errRailIRFallback
			}
			id, err := b.addConst(irConstF32, mtF32, uint64(binary.LittleEndian.Uint32(bs)))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x44: // f64.const
			bs, err := r.Bytes(8)
			if err != nil {
				return errRailIRFallback
			}
			id, err := b.addConst(irConstF64, mtF64, binary.LittleEndian.Uint64(bs))
			if err != nil {
				return err
			}
			b.pushVal(id)

		default:
			if err := b.lowerScalarOp(r, op); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *irBuilder) globalType(g uint32) (wasm.GlobalType, bool) {
	return b.m.GlobalTypeByIndex(g)
}

func (b *irBuilder) immutableGlobalConst(g uint32, mt machineType) (irOp, uint64, bool) {
	imported := b.m.ImportedGlobalCount()
	if int(g) < imported {
		return 0, 0, false
	}
	local := int(g) - imported
	if local >= len(b.m.Globals) {
		return 0, 0, false
	}
	gl := b.m.Globals[local]
	if gl.Type.Mutable && (int(g) >= len(b.globalInitOnlyWriter) || b.globalInitOnlyWriter[g] != -1) {
		return 0, 0, false
	}
	if len(gl.Init.BodyBytes) != 0 {
		r := wasm.ReaderFrom(gl.Init.BodyBytes)
		op, err := r.Byte()
		if err != nil {
			return 0, 0, false
		}
		var cop irOp
		var bits uint64
		switch {
		case mt == mtI32 && op == 0x41:
			v, e := r.I32()
			if e != nil {
				return 0, 0, false
			}
			cop, bits = irConstI32, uint64(uint32(v))
		case mt == mtI64 && op == 0x42:
			v, e := r.I64()
			if e != nil {
				return 0, 0, false
			}
			cop, bits = irConstI64, uint64(v)
		case mt == mtF32 && op == 0x43:
			bs, e := r.Bytes(4)
			if e != nil {
				return 0, 0, false
			}
			cop, bits = irConstF32, uint64(binary.LittleEndian.Uint32(bs))
		case mt == mtF64 && op == 0x44:
			bs, e := r.Bytes(8)
			if e != nil {
				return 0, 0, false
			}
			cop, bits = irConstF64, binary.LittleEndian.Uint64(bs)
		default:
			return 0, 0, false
		}
		end, e := r.Byte()
		if e != nil || end != 0x0b || r.HasNext() {
			return 0, 0, false
		}
		return cop, bits, true
	}
	if len(gl.Init.Instrs) != 1 {
		return 0, 0, false
	}
	ins := gl.Init.Instrs[0]
	switch {
	case mt == mtI32 && ins.Kind == wasm.InstrI32Const:
		return irConstI32, uint64(uint32(ins.I32)), true
	case mt == mtI64 && ins.Kind == wasm.InstrI64Const:
		return irConstI64, uint64(ins.I64), true
	case mt == mtF32 && ins.Kind == wasm.InstrF32Const:
		return irConstF32, uint64(ins.F32Bits), true
	case mt == mtF64 && ins.Kind == wasm.InstrF64Const:
		return irConstF64, ins.F64Bits, true
	default:
		return 0, 0, false
	}
}

func (b *irBuilder) handleEnd() error {
	idx := len(b.ctrl) - 1
	fr := b.ctrl[idx]
	b.ctrl = b.ctrl[:idx]

	if fr.kind == 5 { // end of inlined callee (with control flow)
		if !b.unreachable && len(fr.incoming) == 0 {
			// Straight-line callee exit (no early returns): stay in b.curBlk so
			// caller GVN and fusion work seamlessly across the inlined call.
			var v uint16 = railIRNoVal
			if fr.resType != mtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.valStack = b.valStack[:fr.stackBase]
			if fr.resType != mtNone {
				b.pushVal(v)
			}
			return nil
		}
		b.gvnUnwind(fr.gvnMark)
		if !b.unreachable {
			var v uint16 = railIRNoVal
			if fr.resType != mtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.blocks[b.curBlk].term = irTermJump
			b.fn.blocks[b.curBlk].succ0 = fr.hdrBlk
			b.addEdge(b.curBlk, fr.hdrBlk)
			fr.incoming = append(fr.incoming, irMergeIncoming{
				pred: b.curBlk, val: v,
			})
		}
		b.valStack = b.valStack[:fr.stackBase]
		b.curBlk = fr.hdrBlk
		if len(fr.incoming) == 0 {
			b.unreachable = true
			return nil
		}
		b.unreachable = false
		if fr.resType != mtNone {
			if len(fr.incoming) == 1 {
				b.pushVal(fr.incoming[0].val)
			} else {
				first := fr.incoming[0].val
				same := true
				for k := 1; k < len(fr.incoming); k++ {
					if fr.incoming[k].val != first {
						same = false
						break
					}
				}
				if same {
					b.pushVal(first)
				} else {
					pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resType, uint16(len(fr.incoming)))
					if err != nil {
						return err
					}
					for _, inc := range fr.incoming {
						b.appendPhiInput(pi, inc.pred, inc.val)
					}
					b.pushVal(vid)
				}
			}
		}
		return nil
	}

	if fr.kind == 0 { // function end
		if !b.unreachable {
			var v uint16 = railIRNoVal
			if fr.resType != mtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.blocks[b.curBlk].term = irTermReturn
			b.fn.blocks[b.curBlk].termCond = v
		}
		// Wire exitBlk if any `br 0` targeted function frame.
		if len(fr.incoming) > 0 {
			b.curBlk = fr.hdrBlk
			b.unreachable = false
			var retVal uint16 = railIRNoVal
			if fr.resType != mtNone {
				if len(fr.incoming) == 1 {
					retVal = fr.incoming[0].val
				} else {
					pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resType, uint16(len(fr.incoming)))
					if err != nil {
						return err
					}
					for _, inc := range fr.incoming {
						b.appendPhiInput(pi, inc.pred, inc.val)
					}
					retVal = vid
				}
			}
			b.fn.blocks[fr.hdrBlk].term = irTermReturn
			b.fn.blocks[fr.hdrBlk].termCond = retVal
		}
		return nil
	}

	if fr.kind == 2 { // loop end
		b.gvnUnwind(fr.gvnMark)
		b.memEpoch++
		b.globalEpoch++
		b.loopDepth--
		if !b.unreachable && b.curBlk != fr.hdrBlk && len(b.fn.blocks[b.curBlk].nodes) == 0 {
			b.fn.blocks[b.curBlk].loopDepth = b.loopDepth
		} else {
			b.fn.blocks[fr.hdrBlk].loopEndBlk = b.curBlk
		}
		if b.unreachable {
			b.valStack = b.valStack[:fr.stackBase]
			return nil
		}
		return nil
	}

	// block (1), const-true if (6), or if (3)
	if (fr.kind == 1 || fr.kind == 6) && !b.unreachable && len(fr.incoming) == 0 {
		if int(fr.hdrBlk) == len(b.fn.blocks)-1 && len(b.fn.blocks[fr.hdrBlk].preds) == 0 && len(b.fn.blocks[fr.hdrBlk].nodes) == 0 {
			b.fn.blocks = b.fn.blocks[:len(b.fn.blocks)-1]
		}
		var v uint16 = railIRNoVal
		if fr.resType != mtNone {
			var err error
			v, err = b.popVal()
			if err != nil {
				return err
			}
		}
		b.valStack = b.valStack[:fr.stackBase]
		if fr.resType != mtNone {
			b.pushVal(v)
		}
		return nil
	}
	b.gvnUnwind(fr.gvnMark)
	if fr.kind == 3 && !fr.hasElse {
		// Implicit empty else arm from elseBlk -> mergeBlk.
		b.fn.blocks[fr.elseBlk].term = irTermJump
		b.fn.blocks[fr.elseBlk].succ0 = fr.hdrBlk
		b.addEdge(fr.elseBlk, fr.hdrBlk)
		fr.incoming = append(fr.incoming, irMergeIncoming{
			pred: fr.elseBlk, val: railIRNoVal, defs: fr.ifEntryDef,
		})
	}
	if !b.unreachable {
		var v uint16 = railIRNoVal
		if fr.resType != mtNone {
			var err error
			v, err = b.popVal()
			if err != nil {
				return err
			}
		}
		b.fn.blocks[b.curBlk].term = irTermJump
		b.fn.blocks[b.curBlk].succ0 = fr.hdrBlk
		b.addEdge(b.curBlk, fr.hdrBlk)
		fr.incoming = append(fr.incoming, irMergeIncoming{
			pred: b.curBlk, val: v, defs: b.snapDefs(),
		})
	}

	prevCur := b.curBlk
	b.valStack = b.valStack[:fr.stackBase]
	b.curBlk = fr.hdrBlk
	if len(fr.incoming) == 0 {
		if fr.kind == 3 && fr.hasCacheSnap {
			b.popIfCacheSnap()
		}
		b.unreachable = true
		return nil
	}
	b.unreachable = false
	if len(fr.incoming) == 1 {
		if fr.kind == 3 && !fr.hasElse && fr.incoming[0].pred == fr.elseBlk && fr.hasCacheSnap {
			b.restoreIfCacheSnap(fr.hdrBlk)
		} else if fr.incoming[0].pred == prevCur {
			b.carryCaches(prevCur, fr.hdrBlk)
		}
		if fr.kind == 3 && fr.hasCacheSnap {
			b.popIfCacheSnap()
		}
		copy(b.curDefs, fr.incoming[0].defs)
		if fr.resType != mtNone {
			b.pushVal(fr.incoming[0].val)
		}
		return nil
	}
	if fr.kind == 3 && fr.hasCacheSnap {
		b.popIfCacheSnap()
	}

	// Merge locals: create Phi only for locals with differing incoming ValueIDs.
	nLoc := len(b.curDefs)
	for loc := 0; loc < nLoc; loc++ {
		first := fr.incoming[0].defs[loc]
		same := true
		for k := 1; k < len(fr.incoming); k++ {
			if fr.incoming[k].defs[loc] != first {
				same = false
				break
			}
		}
		if same {
			b.curDefs[loc] = first
			continue
		}
		pi, vid, err := b.createPhi(fr.hdrBlk, uint16(loc), b.localTypes[loc], uint16(len(fr.incoming)))
		if err != nil {
			return err
		}
		for _, inc := range fr.incoming {
			b.appendPhiInput(pi, inc.pred, inc.defs[loc])
		}
		b.curDefs[loc] = vid
	}
	if fr.resType != mtNone {
		first := fr.incoming[0].val
		same := true
		for k := 1; k < len(fr.incoming); k++ {
			if fr.incoming[k].val != first {
				same = false
				break
			}
		}
		if same {
			b.pushVal(first)
		} else {
			pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resType, uint16(len(fr.incoming)))
			if err != nil {
				return err
			}
			for _, inc := range fr.incoming {
				b.appendPhiInput(pi, inc.pred, inc.val)
			}
			b.pushVal(vid)
		}
	}
	return nil
}

func (b *irBuilder) skipConstIfArm(r *wasm.Reader, stopAtElse bool) (bool, error) {
	depth := 0
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false, errRailIRFallback
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if _, err := r.I64(); err != nil {
				return false, errRailIRFallback
			}
			depth++
			continue
		case 0x05:
			if depth == 0 && stopAtElse {
				return true, nil
			}
			continue
		case 0x0b:
			if depth == 0 {
				return false, nil
			}
			depth--
			continue
		}
		if b.classifier.ClassifyInto(r, op, &imm) != nil {
			return false, errRailIRFallback
		}
	}
	return false, errRailIRFallback
}

func (b *irBuilder) skipUnreachableOp(r *wasm.Reader, op byte, inlined bool) error {
	switch op {
	case 0x02, 0x03, 0x04: // nested block/loop/if
		rt, err := b.decodeBlockType(r)
		if err != nil {
			return err
		}
		b.ctrl = append(b.ctrl, irCtrlFrame{kind: 4, resType: rt, stackBase: len(b.valStack), unreachable: true})
		return nil
	case 0x05: // else
		fr := &b.ctrl[len(b.ctrl)-1]
		if fr.unreachable {
			return nil
		}
		if fr.kind == 6 {
			if _, err := b.skipConstIfArm(r, false); err != nil {
				return err
			}
			return b.handleEnd()
		}
		if fr.kind != 3 || fr.hasElse {
			return errRailIRFallback
		}
		fr.hasElse = true
		b.gvnUnwind(fr.gvnMark)
		b.valStack = b.valStack[:fr.stackBase]
		copy(b.curDefs, fr.ifEntryDef)
		b.curBlk = fr.elseBlk
		if fr.hasCacheSnap {
			b.restoreIfCacheSnap(fr.elseBlk)
		}
		b.unreachable = false
		return nil
	case 0x0b: // end
		if inlined && len(b.ctrl) == 0 {
			return nil
		}
		fr := b.ctrl[len(b.ctrl)-1]
		if fr.unreachable {
			b.ctrl = b.ctrl[:len(b.ctrl)-1]
			return nil
		}
		return b.handleEnd()
	default:
		var imm wasm.InstructionImmediate
		if b.classifier.ClassifyInto(r, op, &imm) != nil {
			return errRailIRFallback
		}
		return nil
	}
}

// canInlineCallee checks whether body contains only ops supported by RailIR
// inlining, returning (ok, callCount, loopCount).
func (b *irBuilder) canInlineCallee(body []byte) (bool, int, int) {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	calls := 0
	coldTraps := 0
	loops := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false, 0, 0
		}
		switch op {
		case 0x11, 0x12, 0x13, 0x14, 0x15, 0x40, 0xfb, 0xfd, 0xfe:
			return false, 0, 0
		case 0x0e: // br_table: allow compact switches (<= 32 targets) in inlined callees
			cnt, err := r.U32()
			if err != nil || cnt > 32 {
				return false, 0, 0
			}
			for j := uint32(0); j <= cnt; j++ {
				if _, err := r.U32(); err != nil {
					return false, 0, 0
				}
			}
			continue
		case 0x03:
			loops++
			if loops > 1 {
				return false, 0, 0
			}
			if _, err := r.I64(); err != nil {
				return false, 0, 0
			}
			continue
		case 0x10:
			if _, err := r.U32(); err != nil {
				return false, 0, 0
			}
			peek := *r
			if nextOp, err := peek.Byte(); err == nil && nextOp == 0x00 {
				coldTraps++
				if coldTraps > 8 {
					return false, 0, 0
				}
				continue
			}
			calls++
			maxCalls := 2
			if len(body) <= 160 {
				maxCalls = 8
			}
			if calls > maxCalls {
				return false, 0, 0
			}
			continue
		case 0x02, 0x04:
			if _, err := r.I64(); err != nil {
				return false, 0, 0
			}
			continue
		case 0x05, 0x0b, 0x00, 0x01, 0x0f, 0x1a, 0x1b:
			continue
		}
		if b.classifier.ClassifyInto(r, op, &imm) != nil {
			return false, 0, 0
		}
	}
	if loops > 0 && calls > 0 {
		return false, 0, 0
	}
	if loops > 0 && coldTraps > 0 {
		if len(body) > 256 {
			return false, 0, 0
		}
		return true, 0, loops
	}
	if coldTraps > 0 && calls == 0 && loops == 0 {
		if len(body) > 512 {
			return false, 0, 0
		}
		return true, -1, 0
	}
	return true, calls, loops
}

// isColdCallSite peeks at the opcode immediately following a `call` to detect
// cold exception/panic/loop-exiting call sites (unreachable, return inside a
// loop, or br exiting an enclosing loop). Avoids bloating callers with 30x
// inlined copies of multi-call throw/panic handlers.
func (b *irBuilder) isColdCallSite(r *wasm.Reader) bool {
	if r == nil {
		return false
	}
	next, ok := r.Peek()
	if !ok {
		return false
	}
	switch next {
	case 0x00: // unreachable
		return true
	case 0x0f: // return inside a loop
		return b.loopDepth > 0
	case 0x0c: // br <depth> exiting an enclosing loop
		if b.loopDepth == 0 {
			return false
		}
		saved := r.Offset()
		_, _ = r.Byte()
		depth, err := r.U32()
		_ = r.JumpTo(saved)
		if err != nil || int(depth) >= len(b.ctrl) {
			return false
		}
		targetIdx := len(b.ctrl) - 1 - int(depth)
		for i := len(b.ctrl) - 1; i > targetIdx; i-- {
			if b.ctrl[i].kind == 2 { // loop
				return true
			}
		}
	}
	return false
}

func (b *irBuilder) lowerCall(globalIdx int, coldSite bool) error {
	localIdx := globalIdx - b.importedFuncs
	if localIdx < 0 || localIdx >= len(b.m.Code) {
		return errRailIRFallback // imports fall back to Level 1
	}
	ft, ok := b.m.LocalFuncType(localIdx)
	regABI := ok && sigFitsRegABI(ft) && len(ft.Results) <= 1
	if !ok || (!sigFitsRegABI(ft) && !sigFitsRailIRWrapperABI(ft)) || len(ft.Results) > 1 {
		return errRailIRFallback
	}
	// Zero-copy ValueID inlining for small acyclic local callees.
	// Leaf callees inline up to 512..640B in loops; callees with 1..2 calls
	// use a tighter size cap to avoid multiplying call sites and compile time.
	// Reserve inlining budget for hot loops: cold top-level setup code (loopDepth == 0)
	// caps out at 2048..3072 inline nodes so it cannot starve hot inner loops later in
	// the same function (which get up to 10240 inline nodes).
	maxInlineNodes := 3072
	if b.loopDepth > 0 {
		if !b.lazyCompile && len(b.m.Code) >= 64 && len(b.m.Code[b.funcIdx].BodyBytes) > 8192 {
			maxInlineNodes = 3072
		} else {
			maxInlineNodes = 10240
		}
	} else if !b.lazyCompile && (len(b.m.Code[b.funcIdx].BodyBytes) > 16384 || len(b.m.Code) >= 32) {
		maxInlineNodes = 1024
	}
	maxInlineBlocks := railIRMaxBlocks - 16
	if !b.lazyCompile && len(b.m.Code) >= 64 && (b.loopDepth == 0 || len(b.m.Code[b.funcIdx].BodyBytes) > 8192) {
		maxInlineBlocks = 512
	}
	if b.inlineDepth < 6 && b.allowInline && b.inlineNodes < maxInlineNodes && len(b.fn.nodes) < railIRMaxNodes-512 && len(b.fn.blocks) < maxInlineBlocks {
		c := &b.m.Code[localIdx]
		isRec := localIdx == b.funcIdx
		for d := 0; d < b.inlineDepth; d++ {
			if b.inliningStack[d] == localIdx {
				isRec = true
				break
			}
		}
		maxInlineBytes := 256
		if b.inlineDepth >= 3 {
			maxInlineBytes = 96
		} else if b.loopDepth == 0 && !b.inHotCaller && !b.lazyCompile && len(b.m.Code) >= 256 {
			if b.inlineDepth == 0 {
				maxInlineBytes = 64
			} else {
				maxInlineBytes = 0
			}
		} else if !regABI && b.loopDepth > 0 && b.inlineDepth == 0 {
			maxInlineBytes = 2048
		} else if b.loopDepth >= 2 {
			maxInlineBytes = 640
		} else if b.loopDepth > 0 || b.inHotCaller {
			maxInlineBytes = 512
		}
		if !isRec && len(c.BodyBytes) <= maxInlineBytes {
			var okInline bool
			var calleeCalls, calleeLoops int
			if localIdx < len(b.inlineCache) && b.inlineCache[localIdx] != 0 {
				st := b.inlineCache[localIdx]
				okInline = st > 0
				if st == 2 {
					calleeCalls = 1
				} else if st == 3 {
					calleeLoops = 1
				} else if st == 4 {
					calleeCalls = -1
				} else if st == 5 {
					calleeCalls = 3
				}
			} else {
				okInline, calleeCalls, calleeLoops = b.canInlineCallee(c.BodyBytes)
				if localIdx < len(b.inlineCache) {
					if !okInline {
						b.inlineCache[localIdx] = -1
					} else if calleeLoops > 0 {
						b.inlineCache[localIdx] = 3
					} else if calleeCalls == 0 {
						b.inlineCache[localIdx] = 1
					} else if calleeCalls < 0 {
						b.inlineCache[localIdx] = 4
					} else if calleeCalls <= 2 {
						b.inlineCache[localIdx] = 2
					} else {
						b.inlineCache[localIdx] = 5
					}
				}
			}
			allowThis := okInline && ((calleeCalls == 0 && calleeLoops == 0) ||
				(!regABI && b.loopDepth > 0 && b.inlineDepth == 0 && calleeCalls == 0 && len(c.BodyBytes) <= 2048) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && len(c.BodyBytes) <= 48) ||
				(calleeCalls < 0 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.loopDepth > 0 && len(c.BodyBytes) <= 512) || (b.inHotCaller && len(c.BodyBytes) <= 256))) ||
				(calleeLoops > 0 && calleeCalls == 0 && b.inlineDepth == 0 && ((b.loopDepth > 0 && len(c.BodyBytes) <= 256) || len(c.BodyBytes) <= 160)) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && (b.inlineDepth < 2 || (b.inlineDepth < 3 && len(c.BodyBytes) <= 96)) && (b.loopDepth > 0 || b.inHotCaller) && len(c.BodyBytes) <= 224) ||
				(calleeCalls == 1 && calleeLoops == 0 && b.inlineDepth == 0 && b.loopDepth >= 2 && len(c.BodyBytes) <= 640) ||
				(calleeCalls > 2 && calleeCalls <= 8 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.loopDepth > 0 && len(c.BodyBytes) <= 224) || (b.inHotCaller && len(c.BodyBytes) <= 160))))
			if coldSite && (calleeCalls != 0 || calleeLoops != 0 || len(c.BodyBytes) > 32) {
				allowThis = false
			}
			if allowThis {
				p := len(ft.Params)
				nLoc := p
				for _, lr := range c.Locals.Runs {
					nLoc += int(lr.Count)
				}
				maxLoc := 48
				if !regABI && b.loopDepth > 0 && b.inlineDepth == 0 {
					maxLoc = 96
				}
				if nLoc <= maxLoc && len(b.valStack) >= p {
					lTypes := make([]machineType, 0, nLoc)
					typesOK := true
					for _, pt := range ft.Params {
						mt := mtOf(pt)
						if mt != mtI32 && mt != mtI64 && mt != mtF32 && mt != mtF64 {
							typesOK = false
							break
						}
						lTypes = append(lTypes, mt)
					}
					for _, lr := range c.Locals.Runs {
						mt := mtOf(lr.Type)
						if mt != mtI32 && mt != mtI64 && mt != mtF32 && mt != mtF64 {
							typesOK = false
							break
						}
						for range lr.Count {
							lTypes = append(lTypes, mt)
						}
					}
					resT := mtNone
					if len(ft.Results) == 1 {
						resT = mtOf(ft.Results[0])
						if resT != mtI32 && resT != mtI64 && resT != mtF32 && resT != mtF64 {
							typesOK = false
						}
					}
					if typesOK {
						inlineExitBlk, err := b.newBlock(b.loopDepth)
						if err != nil {
							return err
						}
						savedDefs := b.curDefs
						savedTypes := b.localTypes
						savedCtrl := b.ctrl
						savedLoopDepth := b.loopDepth
						newDefs := make([]uint16, nLoc)
						for i := p - 1; i >= 0; i-- {
							v, _ := b.popVal()
							newDefs[i] = v
						}
						for i := p; i < nLoc; i++ {
							var cop irOp
							switch lTypes[i] {
							case mtI32:
								cop = irConstI32
							case mtI64:
								cop = irConstI64
							case mtF32:
								cop = irConstF32
							case mtF64:
								cop = irConstF64
							}
							z, err := b.addConst(cop, lTypes[i], 0)
							if err != nil {
								b.curDefs = savedDefs
								return err
							}
							newDefs[i] = z
						}
						b.curDefs = newDefs
						b.localTypes = lTypes
						b.ctrl = []irCtrlFrame{{
							kind:      5,
							resType:   resT,
							stackBase: len(b.valStack),
							hdrBlk:    inlineExitBlk,
							gvnMark:   len(b.gvnUndo),
						}}
						nodesBefore := len(b.fn.nodes)
						b.inliningStack[b.inlineDepth] = localIdx
						b.inlineDepth++
						subR := wasm.NewReader(c.BodyBytes)
						err = b.lowerStream(subR, true)
						b.inlineDepth--
						b.inlineNodes += len(b.fn.nodes) - nodesBefore
						b.curDefs = savedDefs
						b.localTypes = savedTypes
						b.ctrl = savedCtrl
						b.loopDepth = savedLoopDepth
						return err
					}
				}
			}
		}
	}

	// Partial inlining (guarded fast-path outlining): for a larger callee whose
	// top-level body is `if (pure_guard(args)) { slow_body } [else { fast }] epilogue`,
	// inline only the cheap guard and branch to `call callee(args)` on the cold path.
	if !coldSite && b.allowInline &&
		(b.loopDepth > 0 || b.inHotCaller || b.lazyCompile || len(b.m.Code) < 256) &&
		b.inlineDepth < 5 && b.inlineNodes < maxInlineNodes &&
		len(b.fn.nodes) < railIRMaxNodes-512 && len(b.fn.blocks) < maxInlineBlocks &&
		localIdx != b.funcIdx && len(b.m.Code[localIdx].BodyBytes) > 80 && len(b.m.Code[localIdx].BodyBytes) <= 4096 {
		isRec := false
		for d := 0; d < b.inlineDepth; d++ {
			if b.inliningStack[d] == localIdx {
				isRec = true
				break
			}
		}
		if !isRec {
			if done, err := b.tryPartialInlineGuardedCallee(globalIdx, localIdx, ft); err != nil {
				return err
			} else if done {
				return nil
			}
		}
	}

	p := len(ft.Params)
	if len(b.valStack) < p {
		return errRailIRFallback
	}
	argStart := len(b.fn.extraArgs)
	b.fn.extraArgs = append(b.fn.extraArgs, b.valStack[len(b.valStack)-p:]...)
	b.valStack = b.valStack[:len(b.valStack)-p]
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.hasAnyCall = true
	resT := mtNone
	if len(ft.Results) == 1 {
		resT = mtOf(ft.Results[0])
		if resT != mtI32 && resT != mtI64 && resT != mtF32 && resT != mtF64 {
			return errRailIRFallback
		}
	}
	id, err := b.addNode(irNode{
		op: irCall, typ: resT, arg0: uint16(argStart), arg1: uint16(p), imm32: uint32(localIdx),
	})
	if err != nil {
		return err
	}
	if resT != mtNone {
		b.pushVal(id)
	}
	return nil
}

func isGuardedFastPathPureOp(op byte) bool {
	switch op {
	case 0x01, 0x1a, 0x1b,
		0x20, 0x21, 0x22, 0x23,
		0x41, 0x42,
		0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
		0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c,
		0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
		0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e,
		0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a,
		0xa7, 0xac, 0xad:
		return true
	}
	return false
}

func (b *irBuilder) matchGuardedFastPathCallee(body []byte) guardedFastPathMatch {
	var m guardedFastPathMatch
	m.fastStart, m.fastEnd = -1, -1
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	foundIf := false
	for r.HasNext() {
		pos := r.Offset()
		if pos > 80 {
			break
		}
		op, err := r.Byte()
		if err != nil {
			break
		}
		if op == 0x04 {
			m.prefixEnd = pos
			foundIf = true
			break
		}
		if !isGuardedFastPathPureOp(op) {
			break
		}
		if b.classifier.ClassifyInto(r, op, &imm) != nil {
			break
		}
	}
	if foundIf && m.prefixEnd > 0 {
		if bt, err := r.I64(); err == nil && (bt == -64 || bt == -1 || bt == -2 || bt == -3 || bt == -4) {
			if hitElse, err := b.skipConstIfArm(r, true); err == nil {
				elseOK := true
				if hitElse {
					m.fastStart = r.Offset()
					m.fastEnd = -1
					for r.HasNext() {
						pos := r.Offset()
						op, err := r.Byte()
						if err != nil {
							elseOK = false
							break
						}
						if op == 0x0b {
							m.fastEnd = pos
							break
						}
						if pos-m.fastStart > 24 || !isGuardedFastPathPureOp(op) || b.classifier.ClassifyInto(r, op, &imm) != nil {
							elseOK = false
							break
						}
					}
					if m.fastEnd < 0 {
						elseOK = false
					}
				}
				if elseOK {
					m.epiStart = r.Offset()
					m.epiEnd = -1
					for r.HasNext() {
						pos := r.Offset()
						op, err := r.Byte()
						if err != nil {
							break
						}
						if op == 0x0b {
							m.epiEnd = pos
							break
						}
						if pos-m.epiStart > 24 || !isGuardedFastPathPureOp(op) || b.classifier.ClassifyInto(r, op, &imm) != nil {
							break
						}
					}
					if m.epiEnd >= 0 && !r.HasNext() {
						m.ok = true
						return m
					}
				}
			}
		}
	}
	return b.matchFastInThenCallee(body)
}

func (b *irBuilder) matchFastInThenCallee(body []byte) guardedFastPathMatch {
	var m guardedFastPathMatch
	if len(body) < 16 {
		return m
	}
	impCount := b.m.ImportedFuncCount()
	var imm wasm.InstructionImmediate
	isAllowedOp := func(r *wasm.Reader, op byte, maxCallBytes int) bool {
		if isGuardedFastPathPureOp(op) {
			return b.classifier.ClassifyInto(r, op, &imm) == nil
		}
		if op == 0x10 {
			fidx, err := r.U32()
			if err != nil {
				return false
			}
			li := int(fidx) - impCount
			if li < 0 || li >= len(b.m.Code) {
				return false
			}
			return len(b.m.Code[li].BodyBytes) <= maxCallBytes
		}
		return false
	}

	r := wasm.NewReader(body)
	hasOuterBlock := false
	if next, ok := r.Peek(); ok && next == 0x02 {
		_, _ = r.Byte()
		bt, err := r.I64()
		if err != nil || bt != -64 {
			return m
		}
		hasOuterBlock = true
	}
	m.prefixStart = r.Offset()
	foundIf1 := false
	for r.HasNext() {
		pos := r.Offset()
		if pos-m.prefixStart > 64 {
			return m
		}
		op, err := r.Byte()
		if err != nil {
			return m
		}
		if op == 0x04 {
			m.prefixEnd = pos
			foundIf1 = true
			break
		}
		if !isAllowedOp(r, op, 160) {
			return m
		}
	}
	if !foundIf1 || m.prefixEnd <= m.prefixStart {
		return m
	}
	bt1, err := r.I64()
	if err != nil || (bt1 != -64 && bt1 != -1 && bt1 != -2 && bt1 != -3 && bt1 != -4) {
		return m
	}

	segStart := r.Offset()
	hasInnerBlock := false
	foundIf2 := false
	foundDirectElse := false
	for r.HasNext() {
		pos := r.Offset()
		if pos-segStart > 96 {
			return m
		}
		op, err := r.Byte()
		if err != nil {
			return m
		}
		if op == 0x05 && !hasInnerBlock {
			m.fastStart = segStart
			m.fastEnd = pos
			foundDirectElse = true
			break
		}
		if op == 0x02 && !hasInnerBlock {
			btIn, err := r.I64()
			if err != nil || (btIn != -64 && btIn != -1 && btIn != -2 && btIn != -3 && btIn != -4) {
				return m
			}
			m.mid1Start = segStart
			m.mid1End = pos
			hasInnerBlock = true
			segStart = r.Offset()
			continue
		}
		if op == 0x04 {
			m.p2Start = segStart
			m.p2End = pos
			foundIf2 = true
			break
		}
		if !isAllowedOp(r, op, 160) {
			return m
		}
	}
	if foundIf2 {
		if m.p2End <= m.p2Start {
			return m
		}
		bt2, err := r.I64()
		if err != nil || (bt2 != -64 && bt2 != -1 && bt2 != -2 && bt2 != -3 && bt2 != -4) {
			return m
		}
		m.hasGuard2 = true
		m.fastStart = r.Offset()
		m.fastEnd = -1
		sawBr1 := false
		for r.HasNext() {
			pos := r.Offset()
			if pos-m.fastStart > 128 {
				return m
			}
			op, err := r.Byte()
			if err != nil {
				return m
			}
			if op == 0x05 {
				if m.fastEnd < 0 {
					m.fastEnd = pos
				}
				break
			}
			if op == 0x0c && hasInnerBlock {
				depth, err := r.U32()
				if err != nil || depth != 1 {
					return m
				}
				m.fastEnd = pos
				sawBr1 = true
				next, ok := r.Peek()
				if !ok || next != 0x05 {
					return m
				}
				continue
			}
			if !isAllowedOp(r, op, 64) {
				return m
			}
		}
		if m.fastEnd < 0 {
			return m
		}
		if _, err := b.skipConstIfArm(r, false); err != nil {
			return m
		}
		if hasInnerBlock {
			if !sawBr1 {
				return m
			}
			if _, err := b.skipConstIfArm(r, false); err != nil {
				return m
			}
		}
		op, err := r.Byte()
		if err != nil || op != 0x05 {
			return m
		}
	} else if !foundDirectElse {
		return m
	}

	if _, err := b.skipConstIfArm(r, false); err != nil {
		return m
	}

	m.epiStart = r.Offset()
	m.epiEnd = -1
	epiHasReturn := false
	for r.HasNext() {
		pos := r.Offset()
		if pos-m.epiStart > 48 {
			return m
		}
		op, err := r.Byte()
		if err != nil {
			return m
		}
		if op == 0x0b {
			if m.epiEnd < 0 {
				m.epiEnd = pos
			}
			break
		}
		if op == 0x0f {
			m.epiEnd = pos
			epiHasReturn = true
			next, ok := r.Peek()
			if !ok || next != 0x0b {
				return m
			}
			continue
		}
		if !isAllowedOp(r, op, 160) {
			return m
		}
	}
	if m.epiEnd < 0 {
		return m
	}
	if hasOuterBlock {
		if !epiHasReturn {
			return m
		}
	} else if r.HasNext() {
		return m
	}
	m.fastInThen = true
	m.ok = true
	return m
}

type guardedFastPathMatch struct {
	prefixStart, prefixEnd int
	mid1Start, mid1End     int
	p2Start, p2End         int
	fastStart, fastEnd     int
	epiStart, epiEnd       int
	fastInThen             bool
	hasGuard2              bool
	ok                     bool
}

func (b *irBuilder) tryPartialInlineGuardedCallee(globalIdx, localIdx int, ft *wasm.CompType) (bool, error) {
	c := &b.m.Code[localIdx]
	p := len(ft.Params)
	if p == 0 || p > 8 || len(b.valStack) < p || len(b.fn.extraArgs)+p > 65535 {
		return false, nil
	}
	nLoc := p
	for _, lr := range c.Locals.Runs {
		nLoc += int(lr.Count)
	}
	if nLoc > 16 {
		return false, nil
	}
	resT := mtNone
	if len(ft.Results) == 1 {
		resT = mtOf(ft.Results[0])
		if resT != mtI32 && resT != mtI64 && resT != mtF32 && resT != mtF64 {
			return false, nil
		}
	}
	var m guardedFastPathMatch
	if cached, found := b.partialInlineCache[localIdx]; found {
		m = cached
	} else {
		m = b.matchGuardedFastPathCallee(c.BodyBytes)
		if b.partialInlineCache == nil {
			b.partialInlineCache = make(map[int]guardedFastPathMatch, 8)
		}
		b.partialInlineCache[localIdx] = m
	}
	if !m.ok {
		return false, nil
	}
	var lTypesBuf [16]machineType
	lTypes := lTypesBuf[:0]
	for _, pt := range ft.Params {
		mt := mtOf(pt)
		if mt != mtI32 && mt != mtI64 && mt != mtF32 && mt != mtF64 {
			return false, nil
		}
		lTypes = append(lTypes, mt)
	}
	for _, lr := range c.Locals.Runs {
		mt := mtOf(lr.Type)
		if mt != mtI32 && mt != mtI64 && mt != mtF32 && mt != mtF64 {
			return false, nil
		}
		for range lr.Count {
			lTypes = append(lTypes, mt)
		}
	}

	var callArgs [8]uint16
	argBase := len(b.valStack) - p
	copy(callArgs[:p], b.valStack[argBase:])
	b.valStack = b.valStack[:argBase]

	savedDefs := b.curDefs
	savedTypes := b.localTypes
	savedCtrl := b.ctrl
	savedStackBase := len(b.valStack)
	savedInlineDepth := b.inlineDepth
	savedInlineNodes := b.inlineNodes

	entryBlk := b.curBlk
	nodesBefore := len(b.fn.nodes)
	blocksBefore := len(b.fn.blocks)
	phisBefore := len(b.fn.phis)
	phiInputsBefore := len(b.fn.phiInputs)
	extraArgsBefore := len(b.fn.extraArgs)
	entryNodesBefore := len(b.fn.blocks[entryBlk].nodes)
	hasAnyCallBefore := b.fn.hasAnyCall
	memEpochBefore := b.memEpoch
	globalEpochBefore := b.globalEpoch
	gvnMark := len(b.gvnUndo)

	rollback := func() {
		b.fn.nodes = b.fn.nodes[:nodesBefore]
		b.fn.blocks = b.fn.blocks[:blocksBefore]
		b.fn.phis = b.fn.phis[:phisBefore]
		b.fn.phiInputs = b.fn.phiInputs[:phiInputsBefore]
		b.fn.extraArgs = b.fn.extraArgs[:extraArgsBefore]
		eb := &b.fn.blocks[entryBlk]
		eb.nodes = eb.nodes[:entryNodesBefore]
		eb.term = irTermNone
		eb.termCond = railIRNoVal
		eb.succ0 = railIRNoBlock
		eb.succ1 = railIRNoBlock
		b.fn.hasAnyCall = hasAnyCallBefore
		b.memEpoch = memEpochBefore
		b.memCacheLen = 0
		b.globalEpoch = globalEpochBefore
		b.globalCacheLen = 0
		b.gvnUnwind(gvnMark)
		b.curBlk = entryBlk
		b.valStack = append(b.valStack[:savedStackBase], callArgs[:p]...)
		b.curDefs, b.localTypes, b.ctrl = savedDefs, savedTypes, savedCtrl
		b.inlineDepth = savedInlineDepth
		b.inlineNodes = savedInlineNodes
	}
	isPureSince := func(startNode int) bool {
		if b.memEpoch != memEpochBefore || b.globalEpoch != globalEpochBefore {
			return false
		}
		for k := startNode; k < len(b.fn.nodes); k++ {
			op := b.fn.nodes[k].op
			if !op.isPure() && op != irGlobalGet {
				return false
			}
		}
		return true
	}

	var newDefsBuf [16]uint16
	newDefs := newDefsBuf[:nLoc]
	copy(newDefs[:p], callArgs[:p])
	for i := p; i < nLoc; i++ {
		var cop irOp
		switch lTypes[i] {
		case mtI32:
			cop = irConstI32
		case mtI64:
			cop = irConstI64
		case mtF32:
			cop = irConstF32
		case mtF64:
			cop = irConstF64
		}
		z, err := b.addConst(cop, lTypes[i], 0)
		if err != nil {
			rollback()
			return false, err
		}
		newDefs[i] = z
	}

	b.curDefs = newDefs
	b.localTypes = lTypes
	b.ctrl = nil
	b.inliningStack[b.inlineDepth] = localIdx
	b.inlineDepth++

	if m.fastInThen {
		if err := b.lowerStream(wasm.NewReader(c.BodyBytes[m.prefixStart:m.prefixEnd]), false); err != nil {
			rollback()
			return false, nil
		}
		if !isPureSince(nodesBefore) || len(b.valStack) <= savedStackBase {
			rollback()
			return false, nil
		}
		cond1, err := b.popVal()
		if err != nil {
			rollback()
			return false, nil
		}
		if c1 := &b.fn.nodes[cond1]; c1.op == irConstI32 && uint32(c1.imm64) == 0 {
			rollback()
			return false, nil
		}
		guard1Blk := b.curBlk
		c1AlwaysTrue := b.fn.nodes[cond1].op == irConstI32 && uint32(b.fn.nodes[cond1].imm64) != 0

		slowBlk, err := b.newBlock(b.loopDepth)
		if err != nil {
			rollback()
			return false, err
		}
		fastBlk, err := b.newBlock(b.loopDepth)
		if err != nil {
			rollback()
			return false, err
		}
		mergeBlk, err := b.newBlock(b.loopDepth)
		if err != nil {
			rollback()
			return false, err
		}
		needSlow := false
		if m.hasGuard2 {
			midBlk, err := b.newBlock(b.loopDepth)
			if err != nil {
				rollback()
				return false, err
			}
			if c1AlwaysTrue {
				b.fn.blocks[guard1Blk].term = irTermJump
				b.fn.blocks[guard1Blk].succ0 = midBlk
				b.addEdge(guard1Blk, midBlk)
			} else {
				b.fn.blocks[guard1Blk].term = irTermBranch
				b.fn.blocks[guard1Blk].termCond = cond1
				b.fn.blocks[guard1Blk].succ0 = midBlk
				b.fn.blocks[guard1Blk].succ1 = slowBlk
				b.addEdge(guard1Blk, midBlk)
				b.addEdge(guard1Blk, slowBlk)
				needSlow = true
			}
			b.curBlk = midBlk
			midNodeStart := len(b.fn.nodes)
			if m.mid1End > m.mid1Start {
				if err := b.lowerStream(wasm.NewReader(c.BodyBytes[m.mid1Start:m.mid1End]), false); err != nil {
					rollback()
					return false, nil
				}
			}
			if err := b.lowerStream(wasm.NewReader(c.BodyBytes[m.p2Start:m.p2End]), false); err != nil {
				rollback()
				return false, nil
			}
			if !isPureSince(midNodeStart) || len(b.valStack) <= savedStackBase {
				rollback()
				return false, nil
			}
			cond2, err := b.popVal()
			if err != nil {
				rollback()
				return false, nil
			}
			if c2 := &b.fn.nodes[cond2]; c2.op == irConstI32 && uint32(c2.imm64) == 0 {
				rollback()
				return false, nil
			}
			guard2Blk := b.curBlk
			if c2 := &b.fn.nodes[cond2]; c2.op == irConstI32 && uint32(c2.imm64) != 0 {
				b.fn.blocks[guard2Blk].term = irTermJump
				b.fn.blocks[guard2Blk].succ0 = fastBlk
				b.addEdge(guard2Blk, fastBlk)
			} else {
				b.fn.blocks[guard2Blk].term = irTermBranch
				b.fn.blocks[guard2Blk].termCond = cond2
				b.fn.blocks[guard2Blk].succ0 = fastBlk
				b.fn.blocks[guard2Blk].succ1 = slowBlk
				b.addEdge(guard2Blk, fastBlk)
				b.addEdge(guard2Blk, slowBlk)
				needSlow = true
			}
		} else {
			if c1AlwaysTrue {
				b.fn.blocks[guard1Blk].term = irTermJump
				b.fn.blocks[guard1Blk].succ0 = fastBlk
				b.addEdge(guard1Blk, fastBlk)
			} else {
				b.fn.blocks[guard1Blk].term = irTermBranch
				b.fn.blocks[guard1Blk].termCond = cond1
				b.fn.blocks[guard1Blk].succ0 = fastBlk
				b.fn.blocks[guard1Blk].succ1 = slowBlk
				b.addEdge(guard1Blk, fastBlk)
				b.addEdge(guard1Blk, slowBlk)
				needSlow = true
			}
		}

		var slowRes uint16 = railIRNoVal
		if needSlow {
			b.curBlk = slowBlk
			argStart := len(b.fn.extraArgs)
			b.fn.extraArgs = append(b.fn.extraArgs, callArgs[:p]...)
			b.fn.hasAnyCall = true
			slowRes, err = b.addNode(irNode{
				op:       irCall,
				typ:      resT,
				arg0:     uint16(argStart),
				arg1:     uint16(p),
				imm32:    uint32(localIdx),
				physReg:  regNone,
				homeSlot: railIRNoSlot,
			})
			if err != nil {
				rollback()
				return false, err
			}
			b.fn.blocks[slowBlk].term = irTermJump
			b.fn.blocks[slowBlk].succ0 = mergeBlk
			b.addEdge(slowBlk, mergeBlk)
		}

		b.curBlk = fastBlk
		b.valStack = b.valStack[:savedStackBase]
		if m.fastEnd > m.fastStart {
			if err := b.lowerStream(wasm.NewReader(c.BodyBytes[m.fastStart:m.fastEnd]), false); err != nil {
				rollback()
				return false, nil
			}
		}
		if m.epiEnd > m.epiStart {
			if err := b.lowerStream(wasm.NewReader(c.BodyBytes[m.epiStart:m.epiEnd]), false); err != nil {
				rollback()
				return false, nil
			}
		}
		var fastRes uint16 = railIRNoVal
		if resT != mtNone {
			if len(b.valStack) <= savedStackBase {
				rollback()
				return false, nil
			}
			fastRes, err = b.popVal()
			if err != nil {
				rollback()
				return false, nil
			}
		}
		fastEndBlk := b.curBlk
		b.fn.blocks[fastEndBlk].term = irTermJump
		b.fn.blocks[fastEndBlk].succ0 = mergeBlk
		b.addEdge(fastEndBlk, mergeBlk)

		b.gvnUnwind(gvnMark)
		b.curBlk = mergeBlk
		b.valStack = b.valStack[:savedStackBase]
		if resT != mtNone {
			if !needSlow || slowRes == fastRes {
				b.pushVal(fastRes)
			} else {
				pi, vid, err := b.createPhi(mergeBlk, 0xFFFF, resT, 2)
				if err != nil {
					rollback()
					return false, err
				}
				b.appendPhiInput(pi, slowBlk, slowRes)
				b.appendPhiInput(pi, fastEndBlk, fastRes)
				b.pushVal(vid)
			}
		}
		if needSlow {
			b.memEpoch++
			b.memCacheLen = 0
			b.globalEpoch++
			b.globalCacheLen = 0
		}
		b.inlineNodes += len(b.fn.nodes) - nodesBefore
		b.curDefs, b.localTypes, b.ctrl = savedDefs, savedTypes, savedCtrl
		b.inlineDepth = savedInlineDepth
		return true, nil
	}

	prefixEnd, elseStart, elseEnd, epiStart, epiEnd := m.prefixEnd, m.fastStart, m.fastEnd, m.epiStart, m.epiEnd
	if err := b.lowerStream(wasm.NewReader(c.BodyBytes[:prefixEnd]), false); err != nil {
		rollback()
		return false, err
	}
	cond, err := b.popVal()
	if err != nil {
		rollback()
		return false, err
	}

	if cnd := &b.fn.nodes[cond]; cnd.op == irConstI32 && uint32(cnd.imm64) == 0 {
		if elseStart >= 0 && elseEnd > elseStart {
			if err := b.lowerStream(wasm.NewReader(c.BodyBytes[elseStart:elseEnd]), false); err != nil {
				rollback()
				return false, err
			}
		}
		if epiEnd > epiStart {
			if err := b.lowerStream(wasm.NewReader(c.BodyBytes[epiStart:epiEnd]), false); err != nil {
				rollback()
				return false, err
			}
		}
		var fastRes uint16 = railIRNoVal
		if resT != mtNone {
			fastRes, err = b.popVal()
			if err != nil {
				rollback()
				return false, err
			}
		}
		b.valStack = b.valStack[:savedStackBase]
		if resT != mtNone {
			b.pushVal(fastRes)
		}
		b.inlineNodes += len(b.fn.nodes) - nodesBefore
		b.curDefs, b.localTypes, b.ctrl = savedDefs, savedTypes, savedCtrl
		b.inlineDepth = savedInlineDepth
		return true, nil
	}

	if cnd := &b.fn.nodes[cond]; cnd.op == irConstI32 && uint32(cnd.imm64) != 0 {
		rollback()
		return false, nil
	}

	slowBlk, err := b.newBlock(b.loopDepth)
	if err != nil {
		rollback()
		return false, err
	}
	fastBlk, err := b.newBlock(b.loopDepth)
	if err != nil {
		rollback()
		return false, err
	}
	mergeBlk, err := b.newBlock(b.loopDepth)
	if err != nil {
		rollback()
		return false, err
	}
	b.fn.blocks[entryBlk].term = irTermBranch
	b.fn.blocks[entryBlk].termCond = cond
	b.fn.blocks[entryBlk].succ0 = slowBlk
	b.fn.blocks[entryBlk].succ1 = fastBlk
	b.addEdge(entryBlk, slowBlk)
	b.addEdge(entryBlk, fastBlk)

	b.curBlk = slowBlk
	argStart := len(b.fn.extraArgs)
	b.fn.extraArgs = append(b.fn.extraArgs, callArgs[:p]...)
	b.fn.hasAnyCall = true
	slowRes, err := b.addNode(irNode{
		op:       irCall,
		typ:      resT,
		arg0:     uint16(argStart),
		arg1:     uint16(p),
		imm32:    uint32(localIdx),
		physReg:  regNone,
		homeSlot: railIRNoSlot,
	})
	if err != nil {
		rollback()
		return false, err
	}
	b.fn.blocks[slowBlk].term = irTermJump
	b.fn.blocks[slowBlk].succ0 = mergeBlk
	b.addEdge(slowBlk, mergeBlk)

	b.curBlk = fastBlk
	b.valStack = b.valStack[:savedStackBase]
	if elseStart >= 0 && elseEnd > elseStart {
		if err := b.lowerStream(wasm.NewReader(c.BodyBytes[elseStart:elseEnd]), false); err != nil {
			rollback()
			return false, err
		}
	}
	if epiEnd > epiStart {
		if err := b.lowerStream(wasm.NewReader(c.BodyBytes[epiStart:epiEnd]), false); err != nil {
			rollback()
			return false, err
		}
	}
	var fastRes uint16 = railIRNoVal
	if resT != mtNone {
		fastRes, err = b.popVal()
		if err != nil {
			rollback()
			return false, err
		}
	}
	fastEndBlk := b.curBlk
	b.fn.blocks[fastEndBlk].term = irTermJump
	b.fn.blocks[fastEndBlk].succ0 = mergeBlk
	b.addEdge(fastEndBlk, mergeBlk)

	b.gvnUnwind(gvnMark)
	b.curBlk = mergeBlk
	b.valStack = b.valStack[:savedStackBase]
	if resT != mtNone {
		if slowRes == fastRes {
			b.pushVal(fastRes)
		} else {
			pi, vid, err := b.createPhi(mergeBlk, 0xFFFF, resT, 2)
			if err != nil {
				rollback()
				return false, err
			}
			b.appendPhiInput(pi, slowBlk, slowRes)
			b.appendPhiInput(pi, fastEndBlk, fastRes)
			b.pushVal(vid)
		}
	}
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.inlineNodes += len(b.fn.nodes) - nodesBefore
	b.curDefs, b.localTypes, b.ctrl = savedDefs, savedTypes, savedCtrl
	b.inlineDepth = savedInlineDepth
	return true, nil
}

func (b *irBuilder) lowerCallIndirect(r *wasm.Reader) error {
	typeIdx, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	tableIdx, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	if tableIdx != 0 || !b.immutableTable.internalEntries {
		return errRailIRFallback
	}
	if tt, ok := b.m.TableType(0); !ok || tt.Limits.Addr64 {
		return errRailIRFallback
	}
	ft, ok := b.m.TypeFunc(typeIdx)
	if !ok || !sigFitsRegABI(ft) || len(ft.Results) > 1 {
		return errRailIRFallback
	}
	if target, tok := b.m.TypeSubType(typeIdx); !tok || !target.Final {
		return errRailIRFallback
	}
	canon, ok := b.cachedTypeKey(typeIdx)
	if !ok {
		return errRailIRFallback
	}
	monoLocal := int64(-1)
	if b.immutableTable.local && b.m.ImportedFuncCount() == 0 {
		if b.immutableTable.typed && b.immutableTable.typeKey == canon && b.immutableTable.monomorphicTarget >= 0 {
			monoLocal = int64(b.immutableTable.monomorphicTarget)
		} else if b.m.Tables[0].Init == nil {
			monoLocal = b.cachedMonoIndirectTarget(canon)
		}
	}
	p := len(ft.Params)
	if len(b.valStack) < p+1 {
		return errRailIRFallback
	}
	idxVal, err := b.popVal()
	if err != nil {
		return err
	}
	argStart := len(b.fn.extraArgs)
	b.fn.extraArgs = append(b.fn.extraArgs, b.valStack[len(b.valStack)-p:]...)
	b.fn.extraArgs = append(b.fn.extraArgs, idxVal)
	b.valStack = b.valStack[:len(b.valStack)-p]
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.hasAnyCall = true
	resT := mtNone
	if len(ft.Results) == 1 {
		resT = mtOf(ft.Results[0])
		if resT != mtI32 && resT != mtI64 && resT != mtF32 && resT != mtF64 {
			return errRailIRFallback
		}
	}
	id, err := b.addNode(irNode{
		op: irCallIndirect, typ: resT, arg0: uint16(argStart), arg1: uint16(p + 1), imm32: typeIdx, imm64: uint64(monoLocal),
	})
	if err != nil {
		return err
	}
	if resT != mtNone {
		b.pushVal(id)
	}
	return nil
}

func (b *irBuilder) lowerLoad(r *wasm.Reader, op byte) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return errRailIRFallback
	}
	off, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	var mt machineType
	var sub uint8
	switch op {
	case 0x28:
		mt, sub = mtI32, irMemI32
	case 0x29:
		mt, sub = mtI64, irMemI64
	case 0x2a:
		mt, sub = mtF32, irMemF32
	case 0x2b:
		mt, sub = mtF64, irMemF64
	case 0x2c:
		mt, sub = mtI32, irMemI8S
	case 0x2d:
		mt, sub = mtI32, irMemI8U
	case 0x2e:
		mt, sub = mtI32, irMemI16S
	case 0x2f:
		mt, sub = mtI32, irMemI16U
	case 0x30:
		mt, sub = mtI64, irMemI8S
	case 0x31:
		mt, sub = mtI64, irMemI8U
	case 0x32:
		mt, sub = mtI64, irMemI16S
	case 0x33:
		mt, sub = mtI64, irMemI16U
	case 0x34:
		mt, sub = mtI64, irMemI32S
	case 0x35:
		mt, sub = mtI64, irMemI32U
	default:
		return errRailIRFallback
	}
	if hit, ok := b.memCacheLookup(addr, off, sub, mt); ok {
		b.pushVal(hit)
		return nil
	}
	id, err := b.addGVNNode(irNode{op: irLoad, typ: mt, sub: sub, arg0: addr, imm32: off}, true)
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr: addr, val: id, off: off, sub: sub, typ: mt, width: irMemSubWidth(sub),
	})
	b.pushVal(id)
	return nil
}

func (b *irBuilder) lowerStore(r *wasm.Reader, op byte) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return errRailIRFallback
	}
	off, err := r.U32()
	if err != nil {
		return errRailIRFallback
	}
	val, err := b.popVal()
	if err != nil {
		return err
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	var sub uint8
	switch op {
	case 0x36:
		sub = irMemI32
	case 0x37:
		sub = irMemI64
	case 0x38:
		sub = irMemF32
	case 0x39:
		sub = irMemF64
	case 0x3a, 0x3c:
		sub = irMemI8U
	case 0x3b, 0x3d:
		sub = irMemI16U
	case 0x3e:
		sub = irMemI32
	default:
		return errRailIRFallback
	}
	b.memEpoch++
	b.memCacheKillOverlapping(addr, off, irMemSubWidth(sub))
	_, err = b.addNode(irNode{op: irStore, typ: mtNone, sub: sub, arg0: addr, arg1: val, imm32: off})
	if err != nil {
		return err
	}
	// Same-block write-through store-to-load forwarding: exact-width stores
	// (i32/i64/f32/f64) guarantee the immediately following load of the same
	// (addr, off, width) cannot trap OOB and reads `val` under this memEpoch.
	if op >= 0x36 && op <= 0x39 {
		var loadTyp machineType
		switch op {
		case 0x36:
			loadTyp = mtI32
		case 0x37:
			loadTyp = mtI64
		case 0x38:
			loadTyp = mtF32
		case 0x39:
			loadTyp = mtF64
		}
		b.memCacheInsert(irMemCacheEntry{
			addr: addr, val: val, off: off, sub: sub, typ: loadTyp, width: irMemSubWidth(sub),
		})
		h := uint32(irLoad)*31 ^ uint32(addr)*131 ^ uint32(0)*977 ^ off*17 ^ uint32(sub)*7 ^ b.memEpoch*13
		b.gvnSet(uint16(h&1023), irGVNEntry{
			block: b.curBlk, epoch: b.memEpoch, op: irLoad, typ: loadTyp, sub: sub,
			arg0: addr, arg1: 0, imm32: off, val: val,
		})
	}
	return nil
}

func (b *irBuilder) lowerScalarOp(r *wasm.Reader, op byte) error {
	// 0xFC prefix: saturating float-to-int truncations (0x00..0x07) and
	// bulk memory ops memory.copy (0x0a) / memory.fill (0x0b) on memory 0.
	if op == 0xfc {
		sub, err := r.U32()
		if err != nil {
			return errRailIRFallback
		}
		if sub <= 7 {
			a, err := b.popVal()
			if err != nil {
				return err
			}
			ops := [8]irOp{
				irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
				irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
			}
			mt := mtI32
			if sub >= 4 {
				mt = mtI64
			}
			id, err := b.addGVNNode(irNode{op: ops[sub], typ: mt, arg0: a}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
		if sub == 10 { // memory.copy
			dstMem, err := r.U32()
			if err != nil || dstMem != 0 {
				return errRailIRFallback
			}
			srcMem, err := r.U32()
			if err != nil || srcMem != 0 {
				return errRailIRFallback
			}
			n, err := b.popVal()
			if err != nil {
				return err
			}
			src, err := b.popVal()
			if err != nil {
				return err
			}
			dst, err := b.popVal()
			if err != nil {
				return err
			}
			if _, err := b.addNode(irNode{op: irMemCopy, typ: mtNone, arg0: dst, arg1: src, arg2: n}); err != nil {
				return err
			}
			b.memEpoch++
			b.memCacheLen = 0
			return nil
		}
		if sub == 11 { // memory.fill
			dstMem, err := r.U32()
			if err != nil || dstMem != 0 {
				return errRailIRFallback
			}
			n, err := b.popVal()
			if err != nil {
				return err
			}
			val, err := b.popVal()
			if err != nil {
				return err
			}
			dst, err := b.popVal()
			if err != nil {
				return err
			}
			if _, err := b.addNode(irNode{op: irMemFill, typ: mtNone, arg0: dst, arg1: val, arg2: n}); err != nil {
				return err
			}
			b.memEpoch++
			b.memCacheLen = 0
			return nil
		}
		return errRailIRFallback
	}

	// Unary ops
	var uop irOp
	var utyp machineType
	isUnary := true
	switch op {
	case 0x45:
		uop, utyp = irI32Eqz, mtI32
	case 0x50:
		uop, utyp = irI64Eqz, mtI32
	case 0x67:
		uop, utyp = irI32Clz, mtI32
	case 0x68:
		uop, utyp = irI32Ctz, mtI32
	case 0x69:
		uop, utyp = irI32Popcnt, mtI32
	case 0x79:
		uop, utyp = irI64Clz, mtI64
	case 0x7a:
		uop, utyp = irI64Ctz, mtI64
	case 0x7b:
		uop, utyp = irI64Popcnt, mtI64
	case 0x8b:
		uop, utyp = irF32Abs, mtF32
	case 0x8c:
		uop, utyp = irF32Neg, mtF32
	case 0x8d:
		uop, utyp = irF32Ceil, mtF32
	case 0x8e:
		uop, utyp = irF32Floor, mtF32
	case 0x8f:
		uop, utyp = irF32Trunc, mtF32
	case 0x90:
		uop, utyp = irF32Nearest, mtF32
	case 0x91:
		uop, utyp = irF32Sqrt, mtF32
	case 0x99:
		uop, utyp = irF64Abs, mtF64
	case 0x9a:
		uop, utyp = irF64Neg, mtF64
	case 0x9b:
		uop, utyp = irF64Ceil, mtF64
	case 0x9c:
		uop, utyp = irF64Floor, mtF64
	case 0x9d:
		uop, utyp = irF64Trunc, mtF64
	case 0x9e:
		uop, utyp = irF64Nearest, mtF64
	case 0x9f:
		uop, utyp = irF64Sqrt, mtF64
	case 0xa7:
		uop, utyp = irI32WrapI64, mtI32
	case 0xa8:
		uop, utyp = irI32TruncF32S, mtI32
	case 0xa9:
		uop, utyp = irI32TruncF32U, mtI32
	case 0xaa:
		uop, utyp = irI32TruncF64S, mtI32
	case 0xab:
		uop, utyp = irI32TruncF64U, mtI32
	case 0xae:
		uop, utyp = irI64TruncF32S, mtI64
	case 0xaf:
		uop, utyp = irI64TruncF32U, mtI64
	case 0xb0:
		uop, utyp = irI64TruncF64S, mtI64
	case 0xb1:
		uop, utyp = irI64TruncF64U, mtI64
	case 0xb5:
		uop, utyp = irF32ConvertI64U, mtF32
	case 0xba:
		uop, utyp = irF64ConvertI64U, mtF64
	case 0xac:
		uop, utyp = irI64ExtendI32S, mtI64
	case 0xad:
		uop, utyp = irI64ExtendI32U, mtI64
	case 0xb2:
		uop, utyp = irF32ConvertI32S, mtF32
	case 0xb3:
		uop, utyp = irF32ConvertI32U, mtF32
	case 0xb4:
		uop, utyp = irF32ConvertI64S, mtF32
	case 0xb6:
		uop, utyp = irF32DemoteF64, mtF32
	case 0xb7:
		uop, utyp = irF64ConvertI32S, mtF64
	case 0xb8:
		uop, utyp = irF64ConvertI32U, mtF64
	case 0xb9:
		uop, utyp = irF64ConvertI64S, mtF64
	case 0xbb:
		uop, utyp = irF64PromoteF32, mtF64
	case 0xbc:
		uop, utyp = irI32ReinterpretF32, mtI32
	case 0xbd:
		uop, utyp = irI64ReinterpretF64, mtI64
	case 0xbe:
		uop, utyp = irF32ReinterpretI32, mtF32
	case 0xbf:
		uop, utyp = irF64ReinterpretI64, mtF64
	case 0xc0:
		uop, utyp = irI32Extend8S, mtI32
	case 0xc1:
		uop, utyp = irI32Extend16S, mtI32
	case 0xc2:
		uop, utyp = irI64Extend8S, mtI64
	case 0xc3:
		uop, utyp = irI64Extend16S, mtI64
	case 0xc4:
		uop, utyp = irI64Extend32S, mtI64
	default:
		isUnary = false
	}
	if isUnary {
		a, err := b.popVal()
		if err != nil {
			return err
		}
		if uop == irI32Eqz {
			an := &b.fn.nodes[a]
			if an.op == irConstI32 {
				var res uint64
				if uint32(an.imm64) == 0 {
					res = 1
				}
				id, err := b.addConst(irConstI32, mtI32, res)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			if ones, _ := b.knownBits32(a, 4); ones != 0 {
				id, err := b.addConst(irConstI32, mtI32, 0)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i32.eqz(intCmp(x, y)) -> invertIntCmp(intCmp)(x, y) so branches
			// on `lt_s; eqz; br_if` fuse directly into a single CMP + Jcc without
			// materializing a boolean via SETcc + MOVZX + TEST.
			if inv := invertIntCmpOp(an.op); inv != irNop {
				id, err := b.addGVNNode(irNode{op: inv, typ: mtI32, arg0: an.arg0, arg1: an.arg1}, false)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i32.eqz(x %s 2^k) -> i32.eqz(x & (2^k - 1)) for positive pow2.
			if an.op == irI32RemS && an.arg1 != railIRNoVal && b.fn.nodes[an.arg1].op == irConstI32 {
				if d := int32(b.fn.nodes[an.arg1].imm64); d > 0 && (d&(d-1)) == 0 {
					mask, err := b.addConst(irConstI32, mtI32, uint64(d-1))
					if err != nil {
						return err
					}
					a, err = b.addGVNNode(irNode{op: irI32And, typ: mtI32, arg0: an.arg0, arg1: mask}, false)
					if err != nil {
						return err
					}
				}
			}
		}
		if uop == irI64Eqz {
			an := &b.fn.nodes[a]
			if an.op == irConstI64 {
				var res uint64
				if an.imm64 == 0 {
					res = 1
				}
				id, err := b.addConst(irConstI32, mtI32, res)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i64.eqz(x %s 2^k) -> i64.eqz(x & (2^k - 1)) for positive pow2.
			if an.op == irI64RemS && an.arg1 != railIRNoVal && b.fn.nodes[an.arg1].op == irConstI64 {
				if d := int64(b.fn.nodes[an.arg1].imm64); d > 0 && (d&(d-1)) == 0 {
					mask, err := b.addConst(irConstI64, mtI64, uint64(d-1))
					if err != nil {
						return err
					}
					a, err = b.addGVNNode(irNode{op: irI64And, typ: mtI64, arg0: an.arg0, arg1: mask}, false)
					if err != nil {
						return err
					}
				}
			}
		}
		if an := &b.fn.nodes[a]; an.op.isConst() {
			var cop irOp
			var cbits uint64
			switch {
			case uop == irI32ReinterpretF32 && an.op == irConstF32:
				cop, cbits = irConstI32, uint64(uint32(an.imm64))
			case uop == irI64ReinterpretF64 && an.op == irConstF64:
				cop, cbits = irConstI64, an.imm64
			case uop == irF32ReinterpretI32 && an.op == irConstI32:
				cop, cbits = irConstF32, uint64(uint32(an.imm64))
			case uop == irF64ReinterpretI64 && an.op == irConstI64:
				cop, cbits = irConstF64, an.imm64
			}
			if cop != 0 {
				id, err := b.addConst(cop, utyp, cbits)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
		}
		var id uint16
		if uop.isPure() {
			id, err = b.addGVNNode(irNode{op: uop, typ: utyp, arg0: a}, false)
		} else {
			id, err = b.addNode(irNode{op: uop, typ: utyp, arg0: a})
		}
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil
	}

	// Binary ops
	var bop irOp
	var btyp machineType
	switch op {
	case 0x46:
		bop, btyp = irI32Eq, mtI32
	case 0x47:
		bop, btyp = irI32Ne, mtI32
	case 0x48:
		bop, btyp = irI32LtS, mtI32
	case 0x49:
		bop, btyp = irI32LtU, mtI32
	case 0x4a:
		bop, btyp = irI32GtS, mtI32
	case 0x4b:
		bop, btyp = irI32GtU, mtI32
	case 0x4c:
		bop, btyp = irI32LeS, mtI32
	case 0x4d:
		bop, btyp = irI32LeU, mtI32
	case 0x4e:
		bop, btyp = irI32GeS, mtI32
	case 0x4f:
		bop, btyp = irI32GeU, mtI32
	case 0x51:
		bop, btyp = irI64Eq, mtI32
	case 0x52:
		bop, btyp = irI64Ne, mtI32
	case 0x53:
		bop, btyp = irI64LtS, mtI32
	case 0x54:
		bop, btyp = irI64LtU, mtI32
	case 0x55:
		bop, btyp = irI64GtS, mtI32
	case 0x56:
		bop, btyp = irI64GtU, mtI32
	case 0x57:
		bop, btyp = irI64LeS, mtI32
	case 0x58:
		bop, btyp = irI64LeU, mtI32
	case 0x59:
		bop, btyp = irI64GeS, mtI32
	case 0x5a:
		bop, btyp = irI64GeU, mtI32
	case 0x5b:
		bop, btyp = irF32Eq, mtI32
	case 0x5c:
		bop, btyp = irF32Ne, mtI32
	case 0x5d:
		bop, btyp = irF32Lt, mtI32
	case 0x5e:
		bop, btyp = irF32Gt, mtI32
	case 0x5f:
		bop, btyp = irF32Le, mtI32
	case 0x60:
		bop, btyp = irF32Ge, mtI32
	case 0x61:
		bop, btyp = irF64Eq, mtI32
	case 0x62:
		bop, btyp = irF64Ne, mtI32
	case 0x63:
		bop, btyp = irF64Lt, mtI32
	case 0x64:
		bop, btyp = irF64Gt, mtI32
	case 0x65:
		bop, btyp = irF64Le, mtI32
	case 0x66:
		bop, btyp = irF64Ge, mtI32
	case 0x6a:
		bop, btyp = irI32Add, mtI32
	case 0x6b:
		bop, btyp = irI32Sub, mtI32
	case 0x6c:
		bop, btyp = irI32Mul, mtI32
	case 0x6d:
		bop, btyp = irI32DivS, mtI32
	case 0x6e:
		bop, btyp = irI32DivU, mtI32
	case 0x6f:
		bop, btyp = irI32RemS, mtI32
	case 0x70:
		bop, btyp = irI32RemU, mtI32
	case 0x71:
		bop, btyp = irI32And, mtI32
	case 0x72:
		bop, btyp = irI32Or, mtI32
	case 0x73:
		bop, btyp = irI32Xor, mtI32
	case 0x74:
		bop, btyp = irI32Shl, mtI32
	case 0x75:
		bop, btyp = irI32ShrS, mtI32
	case 0x76:
		bop, btyp = irI32ShrU, mtI32
	case 0x77:
		bop, btyp = irI32Rotl, mtI32
	case 0x78:
		bop, btyp = irI32Rotr, mtI32
	case 0x7c:
		bop, btyp = irI64Add, mtI64
	case 0x7d:
		bop, btyp = irI64Sub, mtI64
	case 0x7e:
		bop, btyp = irI64Mul, mtI64
	case 0x7f:
		bop, btyp = irI64DivS, mtI64
	case 0x80:
		bop, btyp = irI64DivU, mtI64
	case 0x81:
		bop, btyp = irI64RemS, mtI64
	case 0x82:
		bop, btyp = irI64RemU, mtI64
	case 0x83:
		bop, btyp = irI64And, mtI64
	case 0x84:
		bop, btyp = irI64Or, mtI64
	case 0x85:
		bop, btyp = irI64Xor, mtI64
	case 0x86:
		bop, btyp = irI64Shl, mtI64
	case 0x87:
		bop, btyp = irI64ShrS, mtI64
	case 0x88:
		bop, btyp = irI64ShrU, mtI64
	case 0x89:
		bop, btyp = irI64Rotl, mtI64
	case 0x8a:
		bop, btyp = irI64Rotr, mtI64
	case 0x92:
		bop, btyp = irF32Add, mtF32
	case 0x93:
		bop, btyp = irF32Sub, mtF32
	case 0x94:
		bop, btyp = irF32Mul, mtF32
	case 0x95:
		bop, btyp = irF32Div, mtF32
	case 0x96:
		bop, btyp = irF32Min, mtF32
	case 0x97:
		bop, btyp = irF32Max, mtF32
	case 0x98:
		bop, btyp = irF32Copysign, mtF32
	case 0xa0:
		bop, btyp = irF64Add, mtF64
	case 0xa1:
		bop, btyp = irF64Sub, mtF64
	case 0xa2:
		bop, btyp = irF64Mul, mtF64
	case 0xa3:
		bop, btyp = irF64Div, mtF64
	case 0xa4:
		bop, btyp = irF64Min, mtF64
	case 0xa5:
		bop, btyp = irF64Max, mtF64
	case 0xa6:
		bop, btyp = irF64Copysign, mtF64
	default:
		return errRailIRFallback
	}
	rhs, err := b.popVal()
	if err != nil {
		return err
	}
	lhs, err := b.popVal()
	if err != nil {
		return err
	}
	// Canonicalize constants to RHS for commutative ops and integer comparisons
	// so tryFoldBinary, GVN, and immediate-operand codegen fire unconditionally.
	if b.fn.nodes[lhs].op.isConst() && !b.fn.nodes[rhs].op.isConst() {
		switch bop {
		case irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor, irI32Eq, irI32Ne,
			irI64Add, irI64Mul, irI64And, irI64Or, irI64Xor, irI64Eq, irI64Ne:
			lhs, rhs = rhs, lhs
		case irI32LtS:
			bop, lhs, rhs = irI32GtS, rhs, lhs
		case irI32GtS:
			bop, lhs, rhs = irI32LtS, rhs, lhs
		case irI32LeS:
			bop, lhs, rhs = irI32GeS, rhs, lhs
		case irI32GeS:
			bop, lhs, rhs = irI32LeS, rhs, lhs
		case irI32LtU:
			bop, lhs, rhs = irI32GtU, rhs, lhs
		case irI32GtU:
			bop, lhs, rhs = irI32LtU, rhs, lhs
		case irI32LeU:
			bop, lhs, rhs = irI32GeU, rhs, lhs
		case irI32GeU:
			bop, lhs, rhs = irI32LeU, rhs, lhs
		case irI64LtS:
			bop, lhs, rhs = irI64GtS, rhs, lhs
		case irI64GtS:
			bop, lhs, rhs = irI64LtS, rhs, lhs
		case irI64LeS:
			bop, lhs, rhs = irI64GeS, rhs, lhs
		case irI64GeS:
			bop, lhs, rhs = irI64LeS, rhs, lhs
		case irI64LtU:
			bop, lhs, rhs = irI64GtU, rhs, lhs
		case irI64GtU:
			bop, lhs, rhs = irI64LtU, rhs, lhs
		case irI64LeU:
			bop, lhs, rhs = irI64GeU, rhs, lhs
		case irI64GeU:
			bop, lhs, rhs = irI64LeU, rhs, lhs
		}
	}
	// Online constant folding & algebraic simplification.
	if folded, ok, err := b.tryFoldBinary(bop, btyp, lhs, rhs); err != nil {
		return err
	} else if ok {
		b.pushVal(folded)
		return nil
	}
	var id uint16
	if bop.isPure() {
		id, err = b.addGVNNode(irNode{op: bop, typ: btyp, arg0: lhs, arg1: rhs}, false)
	} else {
		id, err = b.addNode(irNode{op: bop, typ: btyp, arg0: lhs, arg1: rhs})
	}
	if err != nil {
		return err
	}
	b.pushVal(id)
	return nil
}

// knownBits32 conservatively computes bitmasks of bits provably 1 (ones) and
// provably 0 (zeros) in the 32-bit value v.
func (b *irBuilder) knownBits32(v uint16, depth int) (ones, zeros uint32) {
	if depth <= 0 || v == railIRNoVal || int(v) >= len(b.fn.nodes) {
		return 0, 0
	}
	nd := &b.fn.nodes[v]
	if nd.dead {
		return 0, 0
	}
	switch nd.op {
	case irConstI32:
		c := uint32(nd.imm64)
		return c, ^c
	case irCopy:
		return b.knownBits32(nd.arg0, depth-1)
	case irI32Or:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		return o0 | o1, z0 & z1
	case irI32And:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		return o0 & o1, z0 | z1
	case irI32Xor:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		return (o0 & z1) | (z0 & o1), (o0 & o1) | (z0 & z1)
	case irI32Shl:
		if nd.arg1 != railIRNoVal && b.fn.nodes[nd.arg1].op == irConstI32 {
			k := uint32(b.fn.nodes[nd.arg1].imm64) & 31
			o0, z0 := b.knownBits32(nd.arg0, depth-1)
			return o0 << k, (z0 << k) | ((uint32(1) << k) - 1)
		}
	case irI32ShrU:
		if nd.arg1 != railIRNoVal && b.fn.nodes[nd.arg1].op == irConstI32 {
			k := uint32(b.fn.nodes[nd.arg1].imm64) & 31
			o0, z0 := b.knownBits32(nd.arg0, depth-1)
			return o0 >> k, (z0 >> k) | ^(^uint32(0) >> k)
		}
	case irSelect:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		return o0 & o1, z0 & z1
	case irI32Add, irI32Sub:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		return ((o0 & z1) | (z0 & o1)) & 1, ((o0 & o1) | (z0 & z1)) & 1
	case irI32Mul:
		o0, z0 := b.knownBits32(nd.arg0, depth-1)
		o1, z1 := b.knownBits32(nd.arg1, depth-1)
		var ones uint32
		if o0&o1&1 != 0 {
			ones = 1
		}
		tz := bits.TrailingZeros32(^z0) + bits.TrailingZeros32(^z1)
		var zeros uint32
		if tz >= 32 {
			zeros = 0xFFFFFFFF
		} else if tz > 0 {
			zeros = (uint32(1) << uint(tz)) - 1
		}
		return ones, zeros
	case irI32Eqz, irI32Eq, irI32Ne, irI32LtS, irI32LtU, irI32GtS, irI32GtU, irI32LeS, irI32LeU, irI32GeS, irI32GeU,
		irI64Eqz, irI64Eq, irI64Ne, irI64LtS, irI64LtU, irI64GtS, irI64GtU, irI64LeS, irI64LeU, irI64GeS, irI64GeU:
		return 0, 0xFFFFFFFE
	}
	return 0, 0
}

func (b *irBuilder) tryFoldBinary(op irOp, typ machineType, lhs, rhs uint16) (uint16, bool, error) {
	ln := &b.fn.nodes[lhs]
	rn := &b.fn.nodes[rhs]
	// f32/f64 comparison constant folding (returns exact 0/1 i32).
	if ln.op == irConstF32 && rn.op == irConstF32 {
		a := math.Float32frombits(uint32(ln.imm64))
		c := math.Float32frombits(uint32(rn.imm64))
		var cond bool
		folded := true
		switch op {
		case irF32Eq:
			cond = a == c
		case irF32Ne:
			cond = a != c
		case irF32Lt:
			cond = a < c
		case irF32Gt:
			cond = a > c
		case irF32Le:
			cond = a <= c
		case irF32Ge:
			cond = a >= c
		default:
			folded = false
		}
		if folded {
			var res uint64
			if cond {
				res = 1
			}
			id, err := b.addConst(irConstI32, mtI32, res)
			return id, true, err
		}
	}
	if ln.op == irConstF64 && rn.op == irConstF64 {
		a := math.Float64frombits(ln.imm64)
		c := math.Float64frombits(rn.imm64)
		var cond bool
		folded := true
		switch op {
		case irF64Eq:
			cond = a == c
		case irF64Ne:
			cond = a != c
		case irF64Lt:
			cond = a < c
		case irF64Gt:
			cond = a > c
		case irF64Le:
			cond = a <= c
		case irF64Ge:
			cond = a >= c
		default:
			folded = false
		}
		if folded {
			var res uint64
			if cond {
				res = 1
			}
			id, err := b.addConst(irConstI32, mtI32, res)
			return id, true, err
		}
	}
	// i32 algebraic & constant folding
	if rn.op == irConstI32 {
		c := uint32(rn.imm64)
		if ln.op == irConstI32 {
			a := uint32(ln.imm64)
			var res uint32
			folded := true
			switch op {
			case irI32Add:
				res = a + c
			case irI32Sub:
				res = a - c
			case irI32Mul:
				res = a * c
			case irI32DivU:
				if c != 0 {
					res = a / c
				} else {
					folded = false
				}
			case irI32RemU:
				if c != 0 {
					res = a % c
				} else {
					folded = false
				}
			case irI32And:
				res = a & c
			case irI32Or:
				res = a | c
			case irI32Xor:
				res = a ^ c
			case irI32Shl:
				res = a << (c & 31)
			case irI32ShrU:
				res = a >> (c & 31)
			case irI32ShrS:
				res = uint32(int32(a) >> (c & 31))
			case irI32Eq:
				if a == c {
					res = 1
				}
			case irI32Ne:
				if a != c {
					res = 1
				}
			case irI32LtS:
				if int32(a) < int32(c) {
					res = 1
				}
			case irI32LtU:
				if a < c {
					res = 1
				}
			case irI32GtS:
				if int32(a) > int32(c) {
					res = 1
				}
			case irI32GtU:
				if a > c {
					res = 1
				}
			case irI32LeS:
				if int32(a) <= int32(c) {
					res = 1
				}
			case irI32LeU:
				if a <= c {
					res = 1
				}
			case irI32GeS:
				if int32(a) >= int32(c) {
					res = 1
				}
			case irI32GeU:
				if a >= c {
					res = 1
				}
			default:
				folded = false
			}
			if folded {
				id, err := b.addConst(irConstI32, mtI32, uint64(res))
				return id, true, err
			}
		}
		switch op {
		case irI32LtS, irI32GeS:
			// Sign-bit test: (x ^ c) < 0  <=>  x < 0 when int32(c) >= 0 (bit 31 == 0).
			if c == 0 && ln.op == irI32Xor && ln.arg0 != railIRNoVal && ln.arg1 != railIRNoVal {
				if xn := &b.fn.nodes[ln.arg1]; xn.op == irConstI32 && int32(xn.imm64) >= 0 {
					id, err := b.addGVNNode(irNode{op: op, typ: mtI32, arg0: ln.arg0, arg1: rhs}, false)
					return id, true, err
				}
			}
		case irI32Add, irI32Sub, irI32Or, irI32Xor:
			if c == 0 {
				return lhs, true, nil
			}
		case irI32ShrS:
			if (c & 31) == 0 {
				return lhs, true, nil
			}
			if (c&31) == 24 && ln.op == irI32Shl && b.fn.nodes[ln.arg1].op == irConstI32 && (b.fn.nodes[ln.arg1].imm64&31) == 24 {
				id, err := b.addGVNNode(irNode{op: irI32Extend8S, typ: mtI32, arg0: ln.arg0}, false)
				return id, true, err
			}
			if (c&31) == 16 && ln.op == irI32Shl && b.fn.nodes[ln.arg1].op == irConstI32 && (b.fn.nodes[ln.arg1].imm64&31) == 16 {
				id, err := b.addGVNNode(irNode{op: irI32Extend16S, typ: mtI32, arg0: ln.arg0}, false)
				return id, true, err
			}
		case irI32Shl, irI32ShrU, irI32Rotl, irI32Rotr:
			if (c & 31) == 0 {
				return lhs, true, nil
			}
			// Distribute shr_u(select(c0, c1, cond), k) -> cond!=0 / cond==0 / const
			// when both select arms are constants yielding 0/1 (or equal) results,
			// and distribute shr_u(..., 31) across nested selects and sign-bit xors.
			if op == irI32ShrU && (c&31) == 31 && ln.op == irI32Xor && ln.arg0 != railIRNoVal && ln.arg1 != railIRNoVal {
				var other uint16 = railIRNoVal
				if b.fn.nodes[ln.arg1].op == irConstI32 && uint32(b.fn.nodes[ln.arg1].imm64) == 0x80000000 {
					other = ln.arg0
				} else if b.fn.nodes[ln.arg0].op == irConstI32 && uint32(b.fn.nodes[ln.arg0].imm64) == 0x80000000 {
					other = ln.arg1
				}
				if other != railIRNoVal {
					if s, okS, errS := b.tryFoldBinary(irI32ShrU, mtI32, other, rhs); errS != nil {
						return railIRNoVal, false, errS
					} else if okS {
						sn := &b.fn.nodes[s]
						if sn.op == irConstI32 {
							id, err := b.addConst(irConstI32, mtI32, uint64(uint32(sn.imm64)^1))
							return id, true, err
						}
						id, err := b.addGVNNode(irNode{op: irI32Eqz, typ: mtI32, arg0: s}, false)
						return id, true, err
					}
				}
			}
			if op == irI32ShrU && ln.op == irSelect {
				a0 := &b.fn.nodes[ln.arg0]
				a1 := &b.fn.nodes[ln.arg1]
				sh := c & 31
				if a0.op == irConstI32 && a1.op == irConstI32 {
					r0 := uint32(a0.imm64) >> sh
					r1 := uint32(a1.imm64) >> sh
					if r0 == r1 {
						id, err := b.addConst(irConstI32, mtI32, uint64(r0))
						return id, true, err
					}
					if r0 == 1 && r1 == 0 {
						cnd := &b.fn.nodes[ln.arg2]
						if cnd.op == irI32Eqz || (cnd.op >= irI32Eq && cnd.op <= irI32GeU) || (cnd.op >= irI64Eq && cnd.op <= irI64GeU) {
							return ln.arg2, true, nil
						}
						z, err := b.addConst(irConstI32, mtI32, 0)
						if err != nil {
							return railIRNoVal, false, err
						}
						id, err := b.addGVNNode(irNode{op: irI32Ne, typ: mtI32, arg0: ln.arg2, arg1: z}, false)
						return id, true, err
					}
					if r0 == 0 && r1 == 1 {
						id, err := b.addGVNNode(irNode{op: irI32Eqz, typ: mtI32, arg0: ln.arg2}, false)
						return id, true, err
					}
				} else if sh == 31 && (a0.op == irSelect || a0.op == irConstI32 || a0.op == irI32Xor) &&
					(a1.op == irSelect || a1.op == irConstI32 || a1.op == irI32Xor) {
					r0, ok0, err0 := b.tryFoldBinary(irI32ShrU, mtI32, ln.arg0, rhs)
					if err0 != nil {
						return railIRNoVal, false, err0
					}
					r1, ok1, err1 := b.tryFoldBinary(irI32ShrU, mtI32, ln.arg1, rhs)
					if err1 != nil {
						return railIRNoVal, false, err1
					}
					if ok0 && ok1 {
						if r0 == r1 {
							return r0, true, nil
						}
						cond := ln.arg2
						if r1 == cond {
							if b.fn.nodes[r0].op == irConstI32 {
								if uint32(b.fn.nodes[r0].imm64) == 0 {
									return r0, true, nil
								}
								return cond, true, nil
							}
							id, err := b.addGVNNode(irNode{op: irI32And, typ: mtI32, arg0: r0, arg1: cond}, true)
							return id, true, err
						}
						if r0 == cond {
							if b.fn.nodes[r1].op == irConstI32 {
								if uint32(b.fn.nodes[r1].imm64) != 0 {
									return r1, true, nil
								}
								return cond, true, nil
							}
							id, err := b.addGVNNode(irNode{op: irI32Or, typ: mtI32, arg0: cond, arg1: r1}, true)
							return id, true, err
						}
						id, err := b.addNode(irNode{op: irSelect, typ: mtI32, arg0: r0, arg1: r1, arg2: cond})
						return id, true, err
					}
				}
			}
		case irI32Mul:
			if c == 1 {
				return lhs, true, nil
			}
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint32(0) {
				zero, err := b.addConst(irConstI32, mtI32, 0)
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI32Sub, typ: mtI32, arg0: zero, arg1: lhs}, false)
				return id, true, err
			}
			if bits.OnesCount32(c) == 1 {
				sh, err := b.addConst(irConstI32, mtI32, uint64(bits.TrailingZeros32(c)))
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI32Shl, typ: mtI32, arg0: lhs, arg1: sh}, false)
				return id, true, err
			}
		case irI32DivU:
			if c != 0 && bits.OnesCount32(c) == 1 {
				sh, err := b.addConst(irConstI32, mtI32, uint64(bits.TrailingZeros32(c)))
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI32ShrU, typ: mtI32, arg0: lhs, arg1: sh}, false)
				return id, true, err
			}
		case irI32RemU:
			if c != 0 && bits.OnesCount32(c) == 1 {
				mask, err := b.addConst(irConstI32, mtI32, uint64(c-1))
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI32And, typ: mtI32, arg0: lhs, arg1: mask}, false)
				return id, true, err
			}
		case irI32Eq:
			if c == 0 {
				if inv := invertIntCmpOp(ln.op); inv != irNop {
					id, err := b.addGVNNode(irNode{op: inv, typ: mtI32, arg0: ln.arg0, arg1: ln.arg1}, false)
					return id, true, err
				}
				if ln.op == irI32RemS && ln.arg1 != railIRNoVal && b.fn.nodes[ln.arg1].op == irConstI32 {
					if d := int32(b.fn.nodes[ln.arg1].imm64); d > 0 && (d&(d-1)) == 0 {
						mask, err := b.addConst(irConstI32, mtI32, uint64(d-1))
						if err != nil {
							return railIRNoVal, false, err
						}
						lhs, err = b.addGVNNode(irNode{op: irI32And, typ: mtI32, arg0: ln.arg0, arg1: mask}, false)
						if err != nil {
							return railIRNoVal, false, err
						}
					}
				}
				id, err := b.addGVNNode(irNode{op: irI32Eqz, typ: mtI32, arg0: lhs}, false)
				return id, true, err
			}
		case irI32Ne:
			if c == 0 {
				if ln.op == irI32Eqz || ln.op == irI64Eqz || (ln.op >= irI32Eq && ln.op <= irI64GeU) {
					return lhs, true, nil
				}
				if ln.op == irI32RemS && ln.arg1 != railIRNoVal && b.fn.nodes[ln.arg1].op == irConstI32 {
					if d := int32(b.fn.nodes[ln.arg1].imm64); d > 0 && (d&(d-1)) == 0 {
						mask, err := b.addConst(irConstI32, mtI32, uint64(d-1))
						if err != nil {
							return railIRNoVal, false, err
						}
						andID, err := b.addGVNNode(irNode{op: irI32And, typ: mtI32, arg0: ln.arg0, arg1: mask}, false)
						if err != nil {
							return railIRNoVal, false, err
						}
						id, err := b.addGVNNode(irNode{op: irI32Ne, typ: mtI32, arg0: andID, arg1: rhs}, false)
						return id, true, err
					}
				}
			}
		case irI32And:
			if c == 0 {
				return rhs, true, nil
			}
			if c == 0xFFFFFFFF {
				return lhs, true, nil
			}
		}
	}
	// i64 constant & identity folding
	if rn.op == irConstI64 {
		c := rn.imm64
		if ln.op == irConstI64 {
			a := ln.imm64
			var res uint64
			folded := true
			switch op {
			case irI64Add:
				res = a + c
			case irI64Sub:
				res = a - c
			case irI64Mul:
				res = a * c
			case irI64And:
				res = a & c
			case irI64Or:
				res = a | c
			case irI64Xor:
				res = a ^ c
			case irI64Shl:
				res = a << (c & 63)
			case irI64ShrU:
				res = a >> (c & 63)
			case irI64ShrS:
				res = uint64(int64(a) >> (c & 63))
			default:
				folded = false
			}
			if folded {
				id, err := b.addConst(irConstI64, mtI64, res)
				return id, true, err
			}
		}
		switch op {
		case irI64Add, irI64Sub, irI64Or, irI64Xor:
			if c == 0 {
				return lhs, true, nil
			}
		case irI64Mul:
			if c == 1 {
				return lhs, true, nil
			}
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint64(0) {
				zero, err := b.addConst(irConstI64, mtI64, 0)
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI64Sub, typ: mtI64, arg0: zero, arg1: lhs}, false)
				return id, true, err
			}
			if bits.OnesCount64(c) == 1 {
				sh, err := b.addConst(irConstI64, mtI64, uint64(bits.TrailingZeros64(c)))
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI64Shl, typ: mtI64, arg0: lhs, arg1: sh}, false)
				return id, true, err
			}
		case irI64DivU:
			if c != 0 && bits.OnesCount64(c) == 1 {
				sh, err := b.addConst(irConstI64, mtI64, uint64(bits.TrailingZeros64(c)))
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI64ShrU, typ: mtI64, arg0: lhs, arg1: sh}, false)
				return id, true, err
			}
		case irI64RemU:
			if c != 0 && bits.OnesCount64(c) == 1 {
				mask, err := b.addConst(irConstI64, mtI64, c-1)
				if err != nil {
					return railIRNoVal, false, err
				}
				id, err := b.addGVNNode(irNode{op: irI64And, typ: mtI64, arg0: lhs, arg1: mask}, false)
				return id, true, err
			}
		case irI64And:
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint64(0) {
				return lhs, true, nil
			}
		}
	}
	// f32/f64 constant folding (exact IEEE-754)
	if op >= irF32Add && op <= irF32Div && ln.op == irConstF32 && rn.op == irConstF32 {
		a := math.Float32frombits(uint32(ln.imm64))
		c := math.Float32frombits(uint32(rn.imm64))
		var res float32
		switch op {
		case irF32Add:
			res = a + c
		case irF32Sub:
			res = a - c
		case irF32Mul:
			res = a * c
		case irF32Div:
			res = a / c
		}
		id, err := b.addConst(irConstF32, mtF32, uint64(math.Float32bits(res)))
		return id, true, err
	}
	if op >= irF64Add && op <= irF64Div && ln.op == irConstF64 && rn.op == irConstF64 {
		a := math.Float64frombits(ln.imm64)
		c := math.Float64frombits(rn.imm64)
		var res float64
		switch op {
		case irF64Add:
			res = a + c
		case irF64Sub:
			res = a - c
		case irF64Mul:
			res = a * c
		case irF64Div:
			res = a / c
		}
		id, err := b.addConst(irConstF64, mtF64, math.Float64bits(res))
		return id, true, err
	}
	return railIRNoVal, false, nil
}

// hasNewtonSqrtChain detects a long (>= 23 step) unrolled fixed-point
// Newton-Raphson sqrt chain immediately following `local.tee rawY`, where
// Level 1's bit-exact tryFoldNewtonSqrt replaces the entire chain with a
// single hardware SQRTSD. Shorter chains (< 23 steps) do not qualify for the
// SQRTSD fast path and are much better kept in RailIR so the surrounding
// function retains SSA register allocation, LICM, GVN, and BCE.
func hasNewtonSqrtChain(r *wasm.Reader, rawY uint32) bool {
	scan := *r
	var rawX uint32
	for step := 0; step < 23; step++ {
		if step > 0 {
			op, err := scan.Byte()
			if err != nil || op != 0x22 {
				return false
			}
			y, err := scan.U32()
			if err != nil || y != rawY {
				return false
			}
		}
		op, err := scan.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		x, err := scan.U32()
		if err != nil {
			return false
		}
		if step == 0 {
			if x == rawY {
				return false
			}
			rawX = x
		} else if x != rawX {
			return false
		}
		op, err = scan.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		y, err := scan.U32()
		if err != nil || y != rawY {
			return false
		}
		op1, err1 := scan.Byte()
		op2, err2 := scan.Byte()
		op3, err3 := scan.Byte()
		if err1 != nil || err2 != nil || err3 != nil || op1 != 0xa3 || op2 != 0xa0 || op3 != 0x44 {
			return false
		}
		bs, err := scan.Bytes(8)
		if err != nil || binary.LittleEndian.Uint64(bs) != 0x3fe0000000000000 {
			return false
		}
		op4, err := scan.Byte()
		if err != nil || op4 != 0xa2 {
			return false
		}
	}
	return true
}

func (b *irBuilder) tryFoldQuietNaNSelect(valTrue, valFalse, cond uint16) (uint16, bool) {
	if cond == railIRNoVal || valTrue == railIRNoVal || valFalse == railIRNoVal {
		return 0, false
	}
	cnd := &b.fn.nodes[cond]
	var yID, qID uint16
	var isF64 bool
	switch cnd.op {
	case irF32Ne:
		if cnd.arg0 != cnd.arg1 || cnd.arg0 != valFalse {
			return 0, false
		}
		yID, qID, isF64 = valFalse, valTrue, false
	case irF32Eq:
		if cnd.arg0 != cnd.arg1 || cnd.arg0 != valTrue {
			return 0, false
		}
		yID, qID, isF64 = valTrue, valFalse, false
	case irF64Ne:
		if cnd.arg0 != cnd.arg1 || cnd.arg0 != valFalse {
			return 0, false
		}
		yID, qID, isF64 = valFalse, valTrue, true
	case irF64Eq:
		if cnd.arg0 != cnd.arg1 || cnd.arg0 != valTrue {
			return 0, false
		}
		yID, qID, isF64 = valTrue, valFalse, true
	default:
		return 0, false
	}
	yn := &b.fn.nodes[yID]
	if isF64 {
		switch yn.op {
		case irF64Nearest, irF64Floor, irF64Ceil, irF64Trunc, irF64Sqrt, irF64Add, irF64Sub, irF64Mul, irF64Div:
		default:
			return 0, false
		}
		qn := &b.fn.nodes[qID]
		if qn.op != irF64ReinterpretI64 || qn.arg0 == railIRNoVal {
			return 0, false
		}
		orn := &b.fn.nodes[qn.arg0]
		if orn.op != irI64Or || orn.arg0 == railIRNoVal || orn.arg1 == railIRNoVal {
			return 0, false
		}
		var bitsID, maskID uint16
		if b.fn.nodes[orn.arg1].op == irConstI64 {
			bitsID, maskID = orn.arg0, orn.arg1
		} else if b.fn.nodes[orn.arg0].op == irConstI64 {
			bitsID, maskID = orn.arg1, orn.arg0
		} else {
			return 0, false
		}
		mask := b.fn.nodes[maskID].imm64
		if mask != 0x7FF8000000000000 && mask != 0x0008000000000000 {
			return 0, false
		}
		bn := &b.fn.nodes[bitsID]
		if bn.op == irI64ReinterpretF64 && bn.arg0 == yID {
			return yID, true
		}
		return 0, false
	}
	switch yn.op {
	case irF32Nearest, irF32Floor, irF32Ceil, irF32Trunc, irF32Sqrt, irF32Add, irF32Sub, irF32Mul, irF32Div:
	default:
		return 0, false
	}
	qn := &b.fn.nodes[qID]
	if qn.op != irF32ReinterpretI32 || qn.arg0 == railIRNoVal {
		return 0, false
	}
	orn := &b.fn.nodes[qn.arg0]
	if orn.op != irI32Or || orn.arg0 == railIRNoVal || orn.arg1 == railIRNoVal {
		return 0, false
	}
	var bitsID, maskID uint16
	if b.fn.nodes[orn.arg1].op == irConstI32 {
		bitsID, maskID = orn.arg0, orn.arg1
	} else if b.fn.nodes[orn.arg0].op == irConstI32 {
		bitsID, maskID = orn.arg1, orn.arg0
	} else {
		return 0, false
	}
	mask := uint32(b.fn.nodes[maskID].imm64)
	if mask != 0x7FC00000 && mask != 0x00400000 {
		return 0, false
	}
	bn := &b.fn.nodes[bitsID]
	if bn.op == irI32ReinterpretF32 && bn.arg0 == yID {
		return yID, true
	}
	return 0, false
}
