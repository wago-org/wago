// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"encoding/binary"
	"math"
	"math/bits"

	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

func gcStorageToV6Storage(k gc.StorageKind) (v6types.StorageKind, bool) {
	switch k {
	case gc.StorageI8:
		return v6types.StorageI8, true
	case gc.StorageI16:
		return v6types.StorageI16, true
	case gc.StorageI32:
		return v6types.StorageI32, true
	case gc.StorageF32:
		return v6types.StorageF32, true
	case gc.StorageF64:
		return v6types.StorageF64, true
	case gc.StorageI64, gc.StorageFuncRef, gc.StorageFuncRefNull, gc.StorageExternRef, gc.StorageExternRefNull:
		return v6types.StorageI64, true
	case gc.StorageV128:
		return v6types.StorageV128, true
	case gc.StorageRef, gc.StorageRefNull:
		return v6types.StorageGCWord, true
	default:
		return 0, false
	}
}

func v6FieldIsI31(ft wasm.FieldType) bool {
	if ft.Storage().Packed() {
		return false
	}
	vt := ft.Storage().Val()
	if vt.Kind() != wasm.ValRef {
		return false
	}
	h := vt.Ref().Heap()
	return h.Kind() == wasm.HeapAbs && h.Abs() == wasm.HeapI31
}

type irMergeIncoming struct {
	pred uint16
	val  uint16 // NoVal if void
	defs []uint16
}

type irCtrlFrame struct {
	kind         uint8 // 0=func, 1=block, 2=loop, 3=if, 4=unreachable, 5=inline
	resType      MachineType
	stackBase    int
	hdrBlk       uint16 // loop header (for loop) or merge block (for block/if/func)
	elseBlk      uint16 // for if
	hasElse      bool
	ifEntryDef   []uint16  // snapshot of curDefs at `if` entry
	loopPhis     []uint16  // phi indices (in fn.Phis) created at loop header
	paramPhis    [4]uint16 // phi indices (in fn.Phis) for parameterized loop inputs
	paramCount   uint8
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
	op    Op
	typ   MachineType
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
	typ   MachineType
	width uint8
}

type irGlobalCacheEntry struct {
	idx uint32
	val uint16
	typ MachineType
}

type irBuilder struct {
	target               *Target
	fn                   *Func
	m                    *wasm.Module
	funcIdx              int
	classifier           wasm.ModuleInstructionClassifier
	allowInline          bool
	regABIEnabled        bool
	inHotCaller          bool
	calleeClobbers       []CalleeClobber
	globalInitOnlyWriter []int32
	startGlobalConsts    []shared.StartGlobalConst
	startReachable       []bool
	startFuncIdx         int
	immutableTable       ImmutableTableHint
	gcTypeLayouts        []codegen.GCTypeLayout
	v6GCMode             bool
	v6AllocMode          bool
	v6NoRefRegABI        bool
	LazyCompile          bool
	nonNullParams        uint64
	nonI31Blk            uint16
	nonI31Val            uint16
	noExternRefChecked   bool
	noExternRef          bool
	structFwd            [8]irStructFieldFwd
	structFwdLen         uint8
	structFwdBlk         uint16
	structFwdEpoch       uint32
	localIsGCRef         []bool
	importedFuncs        int
	localTypes           []MachineType
	curBlk               uint16
	curDefs              []uint16
	valStack             []uint16
	ctrl                 []irCtrlFrame
	LoopDepth            uint8
	unreachable          bool
	memEpoch             uint32
	globalEpoch          uint32
	gcEpoch              uint32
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
	inlineCache          []int8           // 0=unknown, -1=no, 1=leaf, 2=1-call (reused per module)
	typeKeyCache         []uint64         // cached StructuralTypeKeyChecked(typeIdx) per module
	typeKeyState         []uint8          // 0=unknown, 1=valid, 2=invalid
	monoTableBuilt       bool             // true once monoByTypeKey is populated for b.m
	monoTableValid       bool             // false if table targets could not be statically scanned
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
		if len(b.immutableTable.PreparedTargets) > 0 {
			for local := range b.m.Code {
				if !BitMarked(b.immutableTable.PreparedTargets, local) {
					continue
				}
				declared, valid := b.m.FuncTypeIndex(uint32(local))
				if !valid {
					b.monoTableValid = false
					break
				}
				cand, valid := b.cachedTypeKey(declared.Index)
				if !valid {
					continue
				}
				if prev, exists := m[cand]; !exists {
					m[cand] = int32(local)
				} else if prev != int32(local) {
					m[cand] = -1
				}
			}
		} else {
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
		b.memCacheBlk = NoBlock
		b.memCacheLen = 0
	}
	if s.globValid {
		b.globalCache = s.glob
		b.globalCacheLen = s.globLen
		b.globalCacheBlk = toBlk
	} else {
		b.globalCacheBlk = NoBlock
		b.globalCacheLen = 0
	}
}

func (b *irBuilder) popIfCacheSnap() {
	if b.ifCacheDepth > 0 {
		b.ifCacheDepth--
	}
}

func (b *irBuilder) globalCacheLookup(idx uint32, typ MachineType) (uint16, bool) {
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

func (b *irBuilder) globalCacheSet(idx uint32, val uint16, typ MachineType) {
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
	n1 := &b.fn.Nodes[addr1]
	n2 := &b.fn.Nodes[addr2]
	if n1.Op == OpConstI32 && n2.Op == OpConstI32 {
		s1 := uint64(uint32(n1.Imm64)) + uint64(off1)
		e1 := s1 + uint64(w1)
		s2 := uint64(uint32(n2.Imm64)) + uint64(off2)
		e2 := s2 + uint64(w2)
		return e1 <= s2 || e2 <= s1
	}
	return false
}

func (b *irBuilder) memCacheLookup(addr uint16, off uint32, sub uint8, typ MachineType) (uint16, bool) {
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
		b.defPool = SlabCap[uint16](b.fn.TmpSlab, max(4096, n*64))
	}
	start := len(b.defPool)
	b.defPool = append(b.defPool, b.curDefs...)
	return b.defPool[start : start+n]
}

func (b *irBuilder) pushCtrl(fr irCtrlFrame) {
	if len(b.ctrl) < cap(b.ctrl) {
		b.ctrl = b.ctrl[:len(b.ctrl)+1]
		prev := &b.ctrl[len(b.ctrl)-1]
		if fr.incoming == nil {
			fr.incoming = prev.incoming[:0]
		}
		if fr.loopPhis == nil {
			fr.loopPhis = prev.loopPhis[:0]
		}
		*prev = fr
		return
	}
	b.ctrl = append(b.ctrl, fr)
}

func (b *irBuilder) newBlock(loopDepth uint8) (uint16, error) {
	if len(b.fn.Blocks) >= MaxBlocks {
		return NoBlock, ErrFallback
	}
	id := uint16(len(b.fn.Blocks))
	preds := SlabCap[uint16](b.fn.Slab, 2)
	nodes := SlabCap[uint16](b.fn.Slab, 16)
	if int(id) < cap(b.fn.Blocks) {
		b.fn.Blocks = b.fn.Blocks[:id+1]
		b.fn.Blocks[id] = Block{
			ID:         id,
			Preds:      preds,
			Nodes:      nodes,
			LoopDepth:  loopDepth,
			LoopEndBlk: NoBlock,
			Idom:       NoBlock,
			TermCond:   NoVal,
			Succ0:      NoBlock,
			Succ1:      NoBlock,
		}
		return id, nil
	}
	b.fn.Blocks = append(b.fn.Blocks, Block{
		ID:         id,
		Preds:      preds,
		Nodes:      nodes,
		LoopDepth:  loopDepth,
		LoopEndBlk: NoBlock,
		Idom:       NoBlock,
		TermCond:   NoVal,
		Succ0:      NoBlock,
		Succ1:      NoBlock,
	})
	return id, nil
}

func (b *irBuilder) addNode(n Node) (uint16, error) {
	if len(b.fn.Nodes) >= MaxNodes {
		return NoVal, ErrFallback
	}
	id := uint16(len(b.fn.Nodes))
	n.Block = b.curBlk
	n.PhysReg = RegNone
	n.HomeSlot = NoSlot
	b.fn.Nodes = append(b.fn.Nodes, n)
	flags := OpFlagTable[n.Op]
	if n.Typ == MtF32 || n.Typ == MtF64 {
		flags |= FlagFloat
	}
	b.fn.OpFlags |= flags
	if n.Op == OpPhi {
		b.fn.Blocks[b.curBlk].Phis = append(b.fn.Blocks[b.curBlk].Phis, id)
	} else {
		b.fn.Blocks[b.curBlk].Nodes = append(b.fn.Blocks[b.curBlk].Nodes, id)
	}
	return id, nil
}

func (b *irBuilder) addConst(op Op, typ MachineType, bits uint64) (uint16, error) {
	// Dominator-scoped GVN for constants.
	h := uint32(op)*31 ^ uint32(bits) ^ uint32(bits>>32)*17
	idx := uint16(h & 1023)
	slot := &b.gvn[idx]
	if slot.block != NoBlock && slot.op == op && slot.typ == typ && b.fn.Nodes[slot.val].Imm64 == bits {
		return slot.val, nil
	}
	id, err := b.addNode(Node{Op: op, Typ: typ, Imm64: bits})
	if err != nil {
		return NoVal, err
	}
	b.gvnSet(idx, irGVNEntry{block: b.curBlk, op: op, typ: typ, val: id})
	return id, nil
}

func (b *irBuilder) addGVNNode(n Node, useMemEpoch bool) (uint16, error) {
	ep := uint32(0)
	isGCRawAddr := n.Op == OpGCV6Decode || n.Op == OpGCV6ElemAddr ||
		(n.Op == OpI64Add && ((n.Arg0 != NoVal && b.fn.Nodes[n.Arg0].Op == OpGCV6Decode) || (n.Arg1 != NoVal && b.fn.Nodes[n.Arg1].Op == OpGCV6Decode)))
	if isGCRawAddr {
		ep = b.gcEpoch
	} else if useMemEpoch {
		if n.Op == OpGlobalGet {
			ep = b.globalEpoch
		} else {
			ep = b.memEpoch
		}
	}
	h := uint32(n.Op)*31 ^ uint32(n.Arg0)*131 ^ uint32(n.Arg1)*977 ^ n.Imm32*17 ^ uint32(n.Sub)*7 ^ ep*13
	idx := uint16(h & 1023)
	slot := &b.gvn[idx]
	if slot.block != NoBlock && (!b.v6AllocMode || !isGCRawAddr || slot.block == b.curBlk) && slot.epoch == ep && slot.op == n.Op && slot.typ == n.Typ &&
		slot.sub == n.Sub && slot.arg0 == n.Arg0 && slot.arg1 == n.Arg1 && slot.imm32 == n.Imm32 {
		return slot.val, nil
	}
	id, err := b.addNode(n)
	if err != nil {
		return NoVal, err
	}
	b.gvnSet(idx, irGVNEntry{
		block: b.curBlk, epoch: ep, op: n.Op, typ: n.Typ, sub: n.Sub,
		arg0: n.Arg0, arg1: n.Arg1, imm32: n.Imm32, val: id,
	})
	return id, nil
}

func (b *irBuilder) recordProvenBoundsCheck(idx, arrLen uint16) {
	if !b.v6GCMode || idx == NoVal || arrLen == NoVal {
		return
	}
	h := uint32(OpGCV6BoundsCheck)*31 ^ uint32(idx)*131 ^ uint32(arrLen)*977 ^ 0*17 ^ 0*7 ^ 0*13
	slotIdx := uint16(h & 1023)
	b.gvnSet(slotIdx, irGVNEntry{
		block: b.curBlk, epoch: 0, op: OpGCV6BoundsCheck, typ: MtNone, sub: 0,
		arg0: idx, arg1: arrLen, imm32: 0, val: 0,
	})
}

// resolveRecTypeIdx maps a rec-group-local TypeIdx (Rec: true) relative to
// ownerTypeIdx into its flattened module-global type index.
func (b *irBuilder) resolveRecTypeIdx(ownerTypeIdx uint32, tidx wasm.TypeIdx) uint32 {
	if !tidx.Rec || b.m == nil {
		return tidx.Index
	}
	var base uint32
	for _, g := range b.m.Types {
		n := uint32(len(g.SubTypes))
		if ownerTypeIdx < base+n {
			return base + tidx.Index
		}
		base += n
	}
	return tidx.Index
}

func (b *irBuilder) concreteHeapRefKind(ownerTypeIdx uint32, vt wasm.ValType) uint8 {
	if vt.Kind() != wasm.ValRef {
		return 0
	}
	rt := vt.Ref()
	ht := rt.Heap()
	isHeap := false
	switch ht.Kind() {
	case wasm.HeapAbs:
		a := ht.Abs()
		isHeap = a == wasm.HeapStruct || a == wasm.HeapArray
	case wasm.HeapTypeIndex:
		if b.m != nil {
			flatIdx := b.resolveRecTypeIdx(ownerTypeIdx, ht.Type())
			if st, ok := b.m.TypeSubType(flatIdx); ok && (st.Comp.Kind == wasm.CompStruct || st.Comp.Kind == wasm.CompArray) {
				isHeap = true
			}
		}
	case wasm.HeapDefType:
		if k, ok := ht.DefCompKind(); ok && (k == wasm.CompStruct || k == wasm.CompArray) {
			isHeap = true
		}
	}
	if !isHeap {
		return 0
	}
	if !rt.Nullable() {
		return 2
	}
	return 1
}

func (b *irBuilder) isTracedWasmRef(ownerTypeIdx uint32, vt wasm.ValType) bool {
	if vt.Kind() != wasm.ValRef {
		return false
	}
	ht := vt.Ref().Heap()
	switch ht.Kind() {
	case wasm.HeapAbs:
		a := ht.Abs()
		return a != wasm.HeapFunc && a != wasm.HeapNoFunc
	case wasm.HeapTypeIndex:
		if b.m != nil {
			flatIdx := b.resolveRecTypeIdx(ownerTypeIdx, ht.Type())
			if st, ok := b.m.TypeSubType(flatIdx); ok && st.Comp.Kind == wasm.CompFunc {
				return false
			}
		}
		return true
	case wasm.HeapDefType:
		if k, ok := ht.DefCompKind(); ok && k == wasm.CompFunc {
			return false
		}
		return true
	default:
		return true
	}
}

// propagateGCRefFlags computes the fixed point of Node.IsGCRef across phis,
// selects, copies, and ref.as_non_null so loop-carried or stack-merged GC refs
// are always rooted even when backedge phi inputs are appended after uses.
func (b *irBuilder) propagateGCRefFlags() {
	if !b.v6AllocMode {
		return
	}
	nodes := b.fn.Nodes
	changed := true
	for changed {
		changed = false
		for i := range b.fn.Phis {
			p := &b.fn.Phis[i]
			if nodes[p.ValID].IsGCRef {
				continue
			}
			for k := uint16(0); k < p.InCount; k++ {
				v := b.fn.PhiInputs[p.InStart+uint32(k)].Val
				if v != NoVal && int(v) < len(nodes) && nodes[v].IsGCRef {
					nodes[p.ValID].IsGCRef = true
					changed = true
					break
				}
			}
		}
		for i := range nodes {
			nd := &nodes[i]
			if nd.IsGCRef {
				continue
			}
			switch nd.Op {
			case OpGCV6AsNonNull, OpCopy:
				if nd.Arg0 != NoVal && int(nd.Arg0) < len(nodes) && nodes[nd.Arg0].IsGCRef {
					nd.IsGCRef = true
					changed = true
				}
			case OpSelect:
				if (nd.Arg0 != NoVal && int(nd.Arg0) < len(nodes) && nodes[nd.Arg0].IsGCRef) ||
					(nd.Arg1 != NoVal && int(nd.Arg1) < len(nodes) && nodes[nd.Arg1].IsGCRef) {
					nd.IsGCRef = true
					changed = true
				}
			}
		}
	}
}

func (b *irBuilder) createPhi(blk uint16, local uint16, typ MachineType, capIn uint16) (phiIdx int, valID uint16, err error) {
	if len(b.fn.Nodes) >= MaxNodes || len(b.fn.Phis) >= 65535 {
		return 0, NoVal, ErrFallback
	}
	phiIdx = len(b.fn.Phis)
	inStart := uint32(len(b.fn.PhiInputs))
	for i := uint16(0); i < capIn; i++ {
		b.fn.PhiInputs = append(b.fn.PhiInputs, PhiInput{Pred: NoBlock, Val: NoVal})
	}
	phiIsGC := int(local) < len(b.localIsGCRef) && b.localIsGCRef[local]
	valID = uint16(len(b.fn.Nodes))
	b.fn.Nodes = append(b.fn.Nodes, Node{
		Op: OpPhi, Typ: typ, Arg0: uint16(phiIdx), Block: blk,
		IsGCRef: phiIsGC, PhysReg: RegNone, HomeSlot: NoSlot,
	})
	b.fn.Blocks[blk].Phis = append(b.fn.Blocks[blk].Phis, valID)
	b.fn.Phis = append(b.fn.Phis, PhiDesc{
		ValID: valID, Local: local, Typ: typ, Block: blk,
		InStart: inStart, InCount: 0, InCap: capIn,
	})
	return phiIdx, valID, nil
}

func (b *irBuilder) appendPhiInput(phiIdx int, pred, val uint16) {
	p := &b.fn.Phis[phiIdx]
	if val != NoVal && int(val) < len(b.fn.Nodes) && b.fn.Nodes[val].IsGCRef {
		b.fn.Nodes[p.ValID].IsGCRef = true
	}
	if p.InCount < p.InCap {
		b.fn.PhiInputs[p.InStart+uint32(p.InCount)] = PhiInput{Pred: pred, Val: val}
		p.InCount++
		return
	}
	// Grow by copying to end of phiInputs.
	newCap := p.InCap * 2
	if newCap < 4 {
		newCap = 4
	}
	newStart := uint32(len(b.fn.PhiInputs))
	for i := uint16(0); i < p.InCount; i++ {
		b.fn.PhiInputs = append(b.fn.PhiInputs, b.fn.PhiInputs[p.InStart+uint32(i)])
	}
	b.fn.PhiInputs = append(b.fn.PhiInputs, PhiInput{Pred: pred, Val: val})
	for i := p.InCount + 1; i < newCap; i++ {
		b.fn.PhiInputs = append(b.fn.PhiInputs, PhiInput{Pred: NoBlock, Val: NoVal})
	}
	p.InStart = newStart
	p.InCount++
	p.InCap = newCap
}

func (b *irBuilder) addEdge(pred, succ uint16) {
	b.fn.Blocks[succ].Preds = append(b.fn.Blocks[succ].Preds, pred)
}

func (b *irBuilder) pushVal(v uint16) { b.valStack = append(b.valStack, v) }
func (b *irBuilder) popVal() (uint16, error) {
	if len(b.valStack) == 0 {
		return NoVal, ErrFallback
	}
	v := b.valStack[len(b.valStack)-1]
	b.valStack = b.valStack[:len(b.valStack)-1]
	return v, nil
}

func (b *irBuilder) recordBranchTo(targetIdx int, predBlk uint16, branchVal uint16) {
	b.recordBranchWithParams(targetIdx, predBlk, branchVal, nil)
}

func (b *irBuilder) recordBranchWithParams(targetIdx int, predBlk uint16, branchVal uint16, paramVals []uint16) {
	fr := &b.ctrl[targetIdx]
	if fr.kind == 2 { // loop: add backedge inputs directly to loop header Phis
		b.addEdge(predBlk, fr.hdrBlk)
		for _, pi := range fr.loopPhis {
			loc := b.fn.Phis[pi].Local
			b.appendPhiInput(int(pi), predBlk, b.curDefs[loc])
		}
		for j := uint8(0); j < fr.paramCount; j++ {
			b.appendPhiInput(int(fr.paramPhis[j]), predBlk, paramVals[j])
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
	var seen [MaxLocals]bool
	var written []uint16
	var imm wasm.InstructionImmediate
	for peek.HasNext() {
		op, err := peek.Byte()
		if err != nil {
			return nil, false
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			if b.v6GCMode {
				if next, ok := peek.Peek(); ok && (next == 0x63 || next == 0x64) {
					if _, err := peek.Byte(); err != nil {
						return nil, false
					}
					if _, _, err := peek.RefHeapType(); err != nil {
						return nil, false
					}
					depth++
					continue
				}
			}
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

// Build lowers a Wasm function body into the unified Tier 2/3 SSA IR.
func Build(cfg *BuildConfig) (*Func, error) {
	if cfg == nil || cfg.Module == nil || cfg.FuncType == nil {
		return nil, ErrFallback
	}
	target := cfg.Target
	if target == nil {
		target = &TargetARM64
	}
	m := cfg.Module
	funcIdx := cfg.FuncIdx
	ft := cfg.FuncType
	localTypes := cfg.LocalTypes
	body := cfg.Body
	allowInline := cfg.AllowInline
	regABIEnabled := cfg.RegABIEnabled
	inHotCaller := cfg.InHotCaller
	calleeClobbers := cfg.CalleeClobbers
	globalInitOnlyWriter := cfg.GlobalInitOnlyWriter
	startGlobalConsts := cfg.StartGlobalConsts
	startReachable := cfg.StartReachable
	startFuncIdx := cfg.StartFuncIdx
	immutableTable := cfg.ImmutableTable
	gcTypeLayouts := cfg.GCTypeLayouts
	v6GCMode := cfg.V6GCMode && target.Caps.SupportsGCV6
	v6AllocMode := cfg.V6AllocMode && v6GCMode
	v6NoRefRegABI := cfg.V6NoRefRegABI
	lazyCompile := cfg.LazyCompile
	reuse := cfg.Reuse

	if len(localTypes) > MaxLocals || len(ft.Results) > 1 {
		return nil, ErrFallback
	}
	for i, t := range localTypes {
		if i < len(ft.Params) {
			if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 {
				return nil, ErrFallback
			}
		} else {
			if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 && !(target.Caps.SupportsV128 && t == MtV128) {
				return nil, ErrFallback
			}
		}
	}
	resType := MtNone
	if len(ft.Results) == 1 {
		resType = MachineTypeOf(ft.Results[0])
		if resType != MtI32 && resType != MtI64 && resType != MtF32 && resType != MtF64 {
			return nil, ErrFallback
		}
	}

	var irf *Func
	if reuse != nil {
		irf = ResetFunc(reuse)
	} else {
		irf = AcquireFunc()
	}
	succeeded := false
	defer func() {
		if !succeeded && reuse == nil {
			ReleaseFunc(irf)
		}
	}()
	irf.Target = target
	irf.NParams = len(ft.Params)
	irf.NLocals = len(localTypes)
	irf.ResultType = resType

	a := irf.Slab
	estNodes := max(128, len(body))
	if estNodes > MaxNodes {
		estNodes = MaxNodes
	}
	irf.Nodes = SlabCap[Node](a, estNodes)
	irf.Phis = SlabCap[PhiDesc](a, max(32, estNodes/2))
	irf.PhiInputs = SlabCap[PhiInput](a, max(64, estNodes))
	irf.ExtraArgs = SlabCap[uint16](a, max(64, estNodes/2))
	irf.TableTargets = SlabCap[uint16](a, 64)
	irf.RPO = SlabCap[uint16](a, max(32, estNodes/4))
	irf.CallSites = SlabCap[CallSitePos](a, 64)
	buildMark := irf.TmpSlab.Mark()
	defer irf.TmpSlab.Rewind(buildMark)
	irf.RACurDefs = SlabMake[uint16](irf.TmpSlab, len(localTypes))
	irf.RAValStack = SlabCap[uint16](irf.TmpSlab, 128)
	irf.raGVNUndo = SlabCap[irGVNUndo](irf.TmpSlab, 1024)
	irf.RADefPool = SlabCap[uint16](irf.TmpSlab, max(1024, len(localTypes)*32))

	if irf.builder == nil {
		irf.builder = &irBuilder{}
	}
	b := irf.builder
	var cachedCls wasm.ModuleInstructionClassifier
	var cachedIC []int8
	var cachedTK []uint64
	var cachedTKS []uint8
	var cachedMonoBuilt, cachedMonoValid bool
	var cachedMonoMap map[uint64]int32
	if b.m == m {
		cachedCls = b.classifier
		cachedIC = b.inlineCache
		cachedTK = b.typeKeyCache
		cachedTKS = b.typeKeyState
		if !lazyCompile && len(b.immutableTable.PreparedTargets) == len(immutableTable.PreparedTargets) &&
			(len(immutableTable.PreparedTargets) == 0 || &b.immutableTable.PreparedTargets[0] == &immutableTable.PreparedTargets[0]) {
			cachedMonoBuilt = b.monoTableBuilt
			cachedMonoValid = b.monoTableValid
			cachedMonoMap = b.monoByTypeKey
		}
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
	*b = irBuilder{
		target:               target,
		fn:                   irf,
		m:                    m,
		funcIdx:              funcIdx,
		classifier:           cachedCls,
		allowInline:          allowInline,
		regABIEnabled:        regABIEnabled,
		inHotCaller:          inHotCaller,
		calleeClobbers:       calleeClobbers,
		globalInitOnlyWriter: globalInitOnlyWriter,
		startGlobalConsts:    startGlobalConsts,
		startReachable:       startReachable,
		startFuncIdx:         startFuncIdx,
		immutableTable:       immutableTable,
		gcTypeLayouts:        gcTypeLayouts,
		v6GCMode:             v6GCMode,
		v6AllocMode:          v6AllocMode,
		v6NoRefRegABI:        v6NoRefRegABI,
		LazyCompile:          lazyCompile,
		importedFuncs:        m.ImportedFuncCount(),
		localTypes:           localTypes,
		curDefs:              irf.RACurDefs,
		valStack:             irf.RAValStack,
		ctrl:                 irf.raCtrl[:0],
		gvnUndo:              irf.raGVNUndo,
		defPool:              irf.RADefPool,
		inlineCache:          cachedIC,
		typeKeyCache:         cachedTK,
		typeKeyState:         cachedTKS,
		monoTableBuilt:       cachedMonoBuilt,
		monoTableValid:       cachedMonoValid,
		monoByTypeKey:        cachedMonoMap,
	}
	defer func() {
		if cap(b.ctrl) <= 1024 {
			irf.raCtrl = b.ctrl[:0]
		} else {
			irf.raCtrl = nil
		}
	}()
	for i := range b.gvn {
		b.gvn[i].block = NoBlock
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

	// Build localIsGCRef when v6AllocMode is active so exact GC stackmaps can
	// root every live traced WasmRef across struct.new / allocating calls.
	fnOwnerTypeIdx := uint32(0)
	if funcIdx >= 0 && funcIdx < len(m.FuncTypes) {
		fnOwnerTypeIdx = m.FuncTypes[funcIdx].Index
	}
	if v6AllocMode {
		b.localIsGCRef = make([]bool, len(localTypes))
		for i, pt := range ft.Params {
			b.localIsGCRef[i] = b.isTracedWasmRef(fnOwnerTypeIdx, pt)
		}
		li := len(ft.Params)
		for _, lr := range m.Code[funcIdx].Locals.Runs {
			isGC := b.isTracedWasmRef(fnOwnerTypeIdx, lr.Type)
			for k := uint32(0); k < lr.Count && li < len(b.localIsGCRef); k++ {
				b.localIsGCRef[li] = isGC
				li++
			}
		}
	}

	// Initialize parameters as OpParam nodes and declared locals as zero constants.
	for i := 0; i < len(ft.Params); i++ {
		if i < 64 && ft.Params[i].Kind() == wasm.ValRef && !ft.Params[i].Ref().Nullable() {
			b.nonNullParams |= 1 << uint(i)
		}
		isGC := i < len(b.localIsGCRef) && b.localIsGCRef[i]
		rk := b.concreteHeapRefKind(fnOwnerTypeIdx, ft.Params[i])
		id, err := b.addNode(Node{Op: OpParam, Typ: localTypes[i], Imm32: uint32(i), IsGCRef: isGC, RefKind: rk})
		if err != nil {
			return nil, err
		}
		b.curDefs[i] = id
	}
	irf.NonNullParams = b.nonNullParams
	for i := len(ft.Params); i < len(localTypes); i++ {
		if localTypes[i] == MtV128 {
			id, err := b.addConstV128(0, 0)
			if err != nil {
				return nil, err
			}
			b.curDefs[i] = id
			continue
		}
		var cop Op
		switch localTypes[i] {
		case MtI32:
			cop = OpConstI32
		case MtI64:
			cop = OpConstI64
		case MtF32:
			cop = OpConstF32
		case MtF64:
			cop = OpConstF64
		}
		id, err := b.addConst(cop, localTypes[i], 0)
		if err != nil {
			return nil, err
		}
		b.curDefs[i] = id
	}

	// Push function frame (targets exitBlk).
	b.pushCtrl(irCtrlFrame{
		kind:      0,
		resType:   resType,
		stackBase: 0,
		hdrBlk:    exitBlk,
	})

	r := wasm.NewReader(body)
	if err := b.lowerStream(r, false); err != nil {
		return nil, err
	}
	b.propagateGCRefFlags()
	irf.RACurDefs = nil
	irf.RAValStack = nil
	irf.raGVNUndo = nil
	irf.RADefPool = nil
	irf.ComputeRPO()
	succeeded = true
	return irf, nil
}

func (b *irBuilder) decodeLoopBlockType(r *wasm.Reader) (params [4]MachineType, nParams uint8, res MachineType, err error) {
	if b.v6GCMode {
		if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
			if _, err := r.Byte(); err != nil {
				return params, 0, MtNone, ErrFallback
			}
			if exact, ok := r.Peek(); ok && exact == 0x62 {
				if _, err := r.Byte(); err != nil {
					return params, 0, MtNone, ErrFallback
				}
				if _, err := r.U32(); err != nil {
					return params, 0, MtNone, ErrFallback
				}
			} else if _, err := r.I64(); err != nil {
				return params, 0, MtNone, ErrFallback
			}
			return params, 0, MtI64, nil
		}
	}
	bt, err := r.I64()
	if err != nil {
		return params, 0, MtNone, ErrFallback
	}
	switch bt {
	case -0x40: // void (0x40)
		return params, 0, MtNone, nil
	case -1: // i32 (0x7f)
		return params, 0, MtI32, nil
	case -2: // i64 (0x7e)
		return params, 0, MtI64, nil
	case -3: // f32 (0x7d)
		return params, 0, MtF32, nil
	case -4: // f64 (0x7c)
		return params, 0, MtF64, nil
	case -5: // v128 (0x7b)
		b.fn.HasV128 = true
		return params, 0, MtV128, nil
	default:
		if b.v6GCMode && bt >= -22 && bt <= -16 {
			return params, 0, MtI64, nil
		}
		if bt >= 0 {
			ft, ok := b.m.TypeFunc(uint32(bt))
			if !ok || (!b.v6GCMode && len(ft.Params) != 0) || len(ft.Params) > len(params) || len(ft.Results) > 1 {
				return params, 0, MtNone, ErrFallback
			}
			for i, pt := range ft.Params {
				t := MachineTypeOf(pt)
				if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 && t != MtV128 {
					return params, 0, MtNone, ErrFallback
				}
				if t == MtV128 {
					b.fn.HasV128 = true
				}
				params[i] = t
			}
			nParams = uint8(len(ft.Params))
			if len(ft.Results) == 1 {
				t := MachineTypeOf(ft.Results[0])
				if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 && t != MtV128 {
					return params, 0, MtNone, ErrFallback
				}
				if t == MtV128 {
					b.fn.HasV128 = true
				}
				res = t
			}
			return params, nParams, res, nil
		}
		return params, 0, MtNone, ErrFallback
	}
}

// irStructFieldFwd tracks a recent struct.set in the current basic block so an
// immediate struct.get on the same decoded struct address and field offset can
// forward the stored register value without a memory load or store-to-load stall.
type irStructFieldFwd struct {
	addr uint16
	val  uint16
	off  uint32
	sk   v6types.StorageKind
}

func (b *irBuilder) decodeBlockType(r *wasm.Reader) (MachineType, error) {
	if b.v6GCMode {
		if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
			if _, err := r.Byte(); err != nil {
				return MtNone, ErrFallback
			}
			if _, _, err := r.RefHeapType(); err != nil {
				return MtNone, ErrFallback
			}
			return MtI64, nil
		}
	}
	bt, err := r.I64()
	if err != nil {
		return MtNone, ErrFallback
	}
	switch bt {
	case -0x40: // void (0x40)
		return MtNone, nil
	case -1: // i32 (0x7f)
		return MtI32, nil
	case -2: // i64 (0x7e)
		return MtI64, nil
	case -3: // f32 (0x7d)
		return MtF32, nil
	case -4: // f64 (0x7c)
		return MtF64, nil
	case -5: // v128 (0x7b)
		b.fn.HasV128 = true
		return MtV128, nil
	default:
		if b.v6GCMode && bt >= -22 && bt <= -16 {
			// Abstract reference valtypes (0x6a..0x70): arrayref..funcref -> MtI64.
			return MtI64, nil
		}
		if bt >= 0 {
			ft, ok := b.m.TypeFunc(uint32(bt))
			if !ok || len(ft.Params) != 0 || len(ft.Results) > 1 {
				return MtNone, ErrFallback
			}
			if len(ft.Results) == 0 {
				return MtNone, nil
			}
			t := MachineTypeOf(ft.Results[0])
			if t == MtI32 || t == MtI64 || t == MtF32 || t == MtF64 || t == MtV128 {
				if t == MtV128 {
					b.fn.HasV128 = true
				}
				return t, nil
			}
		}
		return MtNone, ErrFallback
	}
}

func (b *irBuilder) lowerStream(r *wasm.Reader, inlined bool) error {
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return ErrFallback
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
			b.fn.Blocks[b.curBlk].Term = TermTrap
			b.unreachable = true

		case 0x01: // nop

		case 0x02: // block
			rt, err := b.decodeBlockType(r)
			if err != nil {
				return err
			}
			mergeBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			b.pushCtrl(irCtrlFrame{
				kind: 1, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
			})

		case 0x03: // loop
			paramTypes, nParams, rt, err := b.decodeLoopBlockType(r)
			if err != nil {
				return err
			}
			var initVals [4]uint16
			if nParams > 0 {
				if len(b.valStack) < int(nParams) {
					return ErrFallback
				}
				base := len(b.valStack) - int(nParams)
				for j := uint8(0); j < nParams; j++ {
					initVals[j] = b.valStack[base+int(j)]
				}
				b.valStack = b.valStack[:base]
			}
			written, ok := b.scanLoopWrittenLocals(r)
			if !ok {
				return ErrFallback
			}
			b.LoopDepth++
			b.fn.HasAnyLoop = true
			b.memEpoch++
			b.globalEpoch++
			if b.v6AllocMode {
				b.gcEpoch++
			}
			hdrBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			b.fn.Blocks[hdrBlk].IsLoopHdr = true
			// Terminate preheader -> hdrBlk.
			preBlk := b.curBlk
			b.fn.Blocks[preBlk].Term = TermJump
			b.fn.Blocks[preBlk].Succ0 = hdrBlk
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
			stackBase := len(b.valStack)
			var paramPhis [4]uint16
			for j := uint8(0); j < nParams; j++ {
				pi, vid, err := b.createPhi(hdrBlk, 0xFFFF, paramTypes[j], 2)
				if err != nil {
					return err
				}
				b.appendPhiInput(pi, preBlk, initVals[j])
				paramPhis[j] = uint16(pi)
				b.pushVal(vid)
			}
			b.pushCtrl(irCtrlFrame{
				kind: 2, resType: rt, stackBase: stackBase,
				hdrBlk: hdrBlk, loopPhis: loopPhis, paramPhis: paramPhis, paramCount: nParams,
				gvnMark: len(b.gvnUndo),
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
			// Build-time constant folding for `if (const)`: skip dead arm without
			// emitting blocks, nodes, or inlining calls inside dead code.
			if cnd := &b.fn.Nodes[cond]; cnd.Op == OpConstI32 {
				if uint32(cnd.Imm64) == 0 {
					hitElse, err := b.skipConstIfArm(r, true)
					if err != nil {
						return err
					}
					if !hitElse {
						break
					}
					mergeBlk, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					b.pushCtrl(irCtrlFrame{
						kind: 1, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
					})
					break
				}
				mergeBlk, err := b.newBlock(b.LoopDepth)
				if err != nil {
					return err
				}
				b.pushCtrl(irCtrlFrame{
					kind: 6, resType: rt, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
				})
				break
			}
			thenBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			elseBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			mergeBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			entryBlk := b.curBlk
			b.fn.Blocks[entryBlk].Term = TermBranch
			b.fn.Blocks[entryBlk].TermCond = cond
			b.fn.Blocks[entryBlk].Succ0 = thenBlk
			b.fn.Blocks[entryBlk].Succ1 = elseBlk
			b.addEdge(entryBlk, thenBlk)
			b.addEdge(entryBlk, elseBlk)

			entryDefs := b.snapDefs()
			hasSnap := b.pushIfCacheSnap(entryBlk)
			b.pushCtrl(irCtrlFrame{
				kind: 3, resType: rt, stackBase: len(b.valStack),
				hdrBlk: mergeBlk, elseBlk: elseBlk, ifEntryDef: entryDefs, gvnMark: len(b.gvnUndo),
				hasCacheSnap: hasSnap,
			})
			b.carryCaches(entryBlk, thenBlk)
			b.curBlk = thenBlk
			if b.v6GCMode && cond != NoVal && int(cond) < len(b.fn.Nodes) {
				if cnd := &b.fn.Nodes[cond]; cnd.Op == OpI32LtU {
					b.recordProvenBoundsCheck(cnd.Arg0, cnd.Arg1)
				}
			}

		case 0x05: // else
			fr := &b.ctrl[len(b.ctrl)-1]
			if fr.kind == 6 {
				// Const-true `if`: skip dead `else` arm up to matching `end` and close frame.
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
				return ErrFallback
			}
			// Fallthrough of `then` arm into mergeBlk.
			var v uint16 = NoVal
			if fr.resType != MtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermJump
			b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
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
				return ErrFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return ErrFallback
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = NoVal
			var pVals [4]uint16
			var pSlice []uint16
			if fr.kind == 2 && fr.paramCount > 0 {
				if len(b.valStack) < int(fr.paramCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(fr.paramCount)
				copy(pVals[:fr.paramCount], b.valStack[base:])
				b.valStack = b.valStack[:base]
				pSlice = pVals[:fr.paramCount]
			} else if fr.kind != 2 && fr.resType != MtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermJump
			b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
			b.recordBranchWithParams(tIdx, b.curBlk, v, pSlice)
			b.unreachable = true

		case 0x0d: // br_if
			label, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return ErrFallback
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = NoVal
			var pVals [4]uint16
			var pSlice []uint16
			if fr.kind == 2 && fr.paramCount > 0 {
				if len(b.valStack) < int(fr.paramCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(fr.paramCount)
				copy(pVals[:fr.paramCount], b.valStack[base:]) // br_if peeks values for fallthrough!
				pSlice = pVals[:fr.paramCount]
			} else if fr.kind != 2 && fr.resType != MtNone {
				if len(b.valStack) == 0 {
					return ErrFallback
				}
				v = b.valStack[len(b.valStack)-1] // br_if peeks value for fallthrough!
			}
			fallBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			cur := b.curBlk
			b.fn.Blocks[cur].Term = TermBranch
			b.fn.Blocks[cur].TermCond = cond
			b.fn.Blocks[cur].Succ0 = fr.hdrBlk
			b.fn.Blocks[cur].Succ1 = fallBlk
			b.recordBranchWithParams(tIdx, cur, v, pSlice)
			b.addEdge(cur, fallBlk)
			b.carryCaches(cur, fallBlk)
			b.curBlk = fallBlk
			if b.v6GCMode && cond != NoVal && int(cond) < len(b.fn.Nodes) {
				if cnd := &b.fn.Nodes[cond]; cnd.Op == OpI32GeU {
					b.recordProvenBoundsCheck(cnd.Arg0, cnd.Arg1)
				}
			}

		case 0x0e: // br_table
			cnt, err := r.U32()
			if err != nil || cnt > 256 {
				return ErrFallback
			}
			var labels [257]uint32
			for j := uint32(0); j <= cnt; j++ {
				labels[j], err = r.U32()
				if err != nil {
					return ErrFallback
				}
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			defIdx := len(b.ctrl) - 1 - int(labels[cnt])
			if defIdx < 0 {
				return ErrFallback
			}
			defFr := &b.ctrl[defIdx]
			var v uint16 = NoVal
			var pVals [4]uint16
			var pSlice []uint16
			if defFr.kind == 2 && defFr.paramCount > 0 {
				if len(b.valStack) < int(defFr.paramCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(defFr.paramCount)
				copy(pVals[:defFr.paramCount], b.valStack[base:])
				b.valStack = b.valStack[:base]
				pSlice = pVals[:defFr.paramCount]
				if defFr.paramCount == 1 {
					v = pVals[0]
				}
			} else if defFr.kind != 2 && defFr.resType != MtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
				pVals[0] = v
				pSlice = pVals[:1]
			}
			cur := b.curBlk
			tStart := uint32(len(b.fn.TableTargets))
			for j := uint32(0); j < cnt; j++ {
				ti := len(b.ctrl) - 1 - int(labels[j])
				if ti < 0 {
					return ErrFallback
				}
				if b.ctrl[ti].kind == 2 && int(b.ctrl[ti].paramCount) != len(pSlice) {
					return ErrFallback
				}
				b.fn.TableTargets = append(b.fn.TableTargets, b.ctrl[ti].hdrBlk)
				b.recordBranchWithParams(ti, cur, v, pSlice)
			}
			b.recordBranchWithParams(defIdx, cur, v, pSlice)
			b.fn.Blocks[cur].Term = TermBrTable
			b.fn.OpFlags |= FlagBrTable
			b.fn.Blocks[cur].TermCond = cond
			b.fn.Blocks[cur].Succ0 = defFr.hdrBlk
			b.fn.Blocks[cur].TableStart = tStart
			b.fn.Blocks[cur].TableCount = cnt
			b.unreachable = true

		case 0x0f: // return
			var v uint16 = NoVal
			retType := b.fn.ResultType
			if len(b.ctrl) > 0 && b.ctrl[0].kind == 5 {
				retType = b.ctrl[0].resType
			}
			if retType != MtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			if len(b.ctrl) > 0 && b.ctrl[0].kind == 5 {
				// Return inside an inlined callee: branch to the inline merge block!
				b.fn.Blocks[b.curBlk].Term = TermJump
				b.fn.Blocks[b.curBlk].Succ0 = b.ctrl[0].hdrBlk
				b.recordBranchTo(0, b.curBlk, v)
			} else {
				b.fn.Blocks[b.curBlk].Term = TermReturn
				b.fn.Blocks[b.curBlk].TermCond = v
			}
			b.unreachable = true

		case 0x10: // call
			idx, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			if err := b.lowerCall(int(idx), b.isColdCallSite(r)); err != nil {
				return err
			}

		case 0x11: // call_indirect
			if err := b.lowerCallIndirect(r); err != nil {
				return err
			}

		case 0x14: // call_ref
			if err := b.lowerCallRef(r); err != nil {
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
					return ErrFallback
				}
				vt, err := r.Byte()
				if err != nil {
					return ErrFallback
				}
				if vt != 0x7f && vt != 0x7e && vt != 0x7d && vt != 0x7c {
					if !b.v6GCMode {
						return ErrFallback
					}
					if vt == 0x63 || vt == 0x64 {
						if _, _, err := r.RefHeapType(); err != nil {
							return ErrFallback
						}
					}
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
			if cnd := &b.fn.Nodes[cond]; cnd.Op == OpConstI32 {
				if uint32(cnd.Imm64) != 0 {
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
			// instruction already quiets any signaling NaN (FRINT*/FSQRT/FADD/FSUB/FMUL/FDIV).
			if folded, ok := b.tryFoldQuietNaNSelect(valTrue, valFalse, cond); ok {
				b.pushVal(folded)
				continue
			}
			typ := b.fn.Nodes[valTrue].Typ
			selGC := b.fn.Nodes[valTrue].IsGCRef || b.fn.Nodes[valFalse].IsGCRef
			id, err := b.addNode(Node{Op: OpSelect, Typ: typ, Arg0: valTrue, Arg1: valFalse, Arg2: cond, IsGCRef: selGC})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x20: // local.get
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return ErrFallback
			}
			b.pushVal(b.curDefs[x])

		case 0x21: // local.set
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return ErrFallback
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			b.curDefs[x] = v

		case 0x22: // local.tee
			x, err := r.U32()
			if err != nil || int(x) >= len(b.curDefs) {
				return ErrFallback
			}
			if len(b.valStack) == 0 {
				return ErrFallback
			}
			if b.localTypes[x] == MtF64 && !inlined && hasNewtonSqrtChain(r, x) {
				return ErrFallback
			}
			b.curDefs[x] = b.valStack[len(b.valStack)-1]

		case 0x23: // global.get
			g, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			gt, ok := b.globalType(g)
			if !ok {
				return ErrFallback
			}
			mt := MachineTypeOf(wasm.GlobalValueType(gt))
			if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
				return ErrFallback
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
					var cop Op
					switch mt {
					case MtI32:
						cop = OpConstI32
					case MtI64:
						cop = OpConstI64
					case MtF32:
						cop = OpConstF32
					case MtF64:
						cop = OpConstF64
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
			var sub uint8
			if !gt.Mutable {
				sub = 1 // immutable global: never invalidated by calls or global.set
			}
			id, err := b.addGVNNode(Node{Op: OpGlobalGet, Typ: mt, Sub: sub, Imm32: g, IsGCRef: b.v6AllocMode && b.isTracedWasmRef(0, gt.Type), RefKind: b.concreteHeapRefKind(0, gt.Type)}, gt.Mutable)
			if err != nil {
				return err
			}
			b.globalCacheSet(g, id, mt)
			b.pushVal(id)

		case 0x24: // global.set
			g, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			if b.v6GCMode {
				if gt, ok := b.globalType(g); !ok || gt.Type.Kind() == wasm.ValRef {
					return ErrFallback
				}
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			b.globalEpoch++
			if _, err := b.addNode(Node{Op: OpGlobalSet, Typ: MtNone, Arg0: v, Imm32: g}); err != nil {
				return err
			}
			b.globalCacheSet(g, v, b.fn.Nodes[v].Typ)
			if gt, ok := b.globalType(g); ok {
				mt := MachineTypeOf(wasm.GlobalValueType(gt))
				if mt == MtI32 || mt == MtI64 || mt == MtF32 || mt == MtF64 {
					h := uint32(OpGlobalGet)*31 ^ uint32(0)*131 ^ uint32(0)*977 ^ g*17 ^ uint32(0)*7 ^ b.globalEpoch*13
					b.gvnSet(uint16(h&1023), irGVNEntry{
						block: b.curBlk, epoch: b.globalEpoch, op: OpGlobalGet, typ: mt,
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
				return ErrFallback
			}
			id, err := b.addNode(Node{Op: OpMemSize, Typ: MtI32})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x40: // memory.grow
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return ErrFallback
			}
			delta, err := b.popVal()
			if err != nil {
				return err
			}
			id, err := b.addNode(Node{Op: OpMemGrow, Typ: MtI32, Arg0: delta, Arg1: NoVal})
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x41: // i32.const
			v, err := r.I32()
			if err != nil {
				return ErrFallback
			}
			id, err := b.addConst(OpConstI32, MtI32, uint64(uint32(v)))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x42: // i64.const
			v, err := r.I64()
			if err != nil {
				return ErrFallback
			}
			id, err := b.addConst(OpConstI64, MtI64, uint64(v))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x43: // f32.const
			bs, err := r.Bytes(4)
			if err != nil {
				return ErrFallback
			}
			id, err := b.addConst(OpConstF32, MtF32, uint64(binary.LittleEndian.Uint32(bs)))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0x44: // f64.const
			bs, err := r.Bytes(8)
			if err != nil {
				return ErrFallback
			}
			id, err := b.addConst(OpConstF64, MtF64, binary.LittleEndian.Uint64(bs))
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd0: // ref.null
			if !b.v6GCMode {
				return ErrFallback
			}
			if _, _, err := r.RefHeapType(); err != nil {
				return ErrFallback
			}
			id, err := b.addConst(OpConstI64, MtI64, 0)
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd1: // ref.is_null
			if !b.v6GCMode {
				return ErrFallback
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			id, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: v, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd2: // ref.func
			if !b.v6GCMode {
				return ErrFallback
			}
			fidx, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			id, err := b.addGVNNode(Node{Op: OpGCV6RefFunc, Typ: MtI64, Imm32: fidx, Arg0: NoVal, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd3: // ref.eq
			if !b.v6GCMode {
				return ErrFallback
			}
			rhs, err := b.popVal()
			if err != nil {
				return err
			}
			lhs, err := b.popVal()
			if err != nil {
				return err
			}
			id, err := b.addGVNNode(Node{Op: OpI64Eq, Typ: MtI32, Arg0: lhs, Arg1: rhs}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd4: // ref.as_non_null
			if !b.v6GCMode {
				return ErrFallback
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			vn := &b.fn.Nodes[v]
			isKnownNonNull := (vn.Op == OpParam && vn.Imm32 < 64 && b.nonNullParams&(1<<vn.Imm32) != 0) ||
				vn.Op == OpGCV6AsNonNull ||
				vn.Op == OpGCV6StructAlloc ||
				vn.Op == OpGCV6ArrayAlloc ||
				(vn.Op == OpGCV6RefCast && vn.Sub&1 == 0)
			if !isKnownNonNull && vn.Op == OpGlobalGet {
				if gt, ok := b.m.GlobalTypeByIndex(vn.Imm32); ok && gt.Type.Kind() == wasm.ValRef && !gt.Type.Ref().Nullable() {
					isKnownNonNull = true
				}
			}
			if isKnownNonNull {
				b.pushVal(v)
				continue
			}
			rk := b.fn.Nodes[v].RefKind
			if rk == 1 {
				rk = 2
			}
			id, err := b.addGVNNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: v, Arg1: NoVal, IsGCRef: b.fn.Nodes[v].IsGCRef, RefKind: rk}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)

		case 0xd5: // br_on_null
			if !b.v6GCMode {
				return ErrFallback
			}
			label, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return ErrFallback
			}
			ref, err := b.popVal()
			if err != nil {
				return err
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = NoVal
			var pVals [4]uint16
			var pSlice []uint16
			if fr.kind == 2 && fr.paramCount > 0 {
				if len(b.valStack) < int(fr.paramCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(fr.paramCount)
				copy(pVals[:fr.paramCount], b.valStack[base:])
				pSlice = pVals[:fr.paramCount]
			} else if fr.kind != 2 && fr.resType != MtNone {
				if len(b.valStack) == 0 {
					return ErrFallback
				}
				v = b.valStack[len(b.valStack)-1]
			}
			cond, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
			fallBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			cur := b.curBlk
			b.fn.Blocks[cur].Term = TermBranch
			b.fn.Blocks[cur].TermCond = cond
			b.fn.Blocks[cur].Succ0 = fr.hdrBlk
			b.fn.Blocks[cur].Succ1 = fallBlk
			b.recordBranchWithParams(tIdx, cur, v, pSlice)
			b.addEdge(cur, fallBlk)
			b.carryCaches(cur, fallBlk)
			b.curBlk = fallBlk
			if b.v6GCMode && cond != NoVal && int(cond) < len(b.fn.Nodes) {
				if cnd := &b.fn.Nodes[cond]; cnd.Op == OpI32GeU {
					b.recordProvenBoundsCheck(cnd.Arg0, cnd.Arg1)
				}
			}
			b.pushVal(ref)

		case 0xd6: // br_on_non_null
			if !b.v6GCMode {
				return ErrFallback
			}
			label, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			tIdx := len(b.ctrl) - 1 - int(label)
			if tIdx < 0 {
				return ErrFallback
			}
			ref, err := b.popVal()
			if err != nil {
				return err
			}
			fr := &b.ctrl[tIdx]
			var v uint16 = NoVal
			var pVals [4]uint16
			var pSlice []uint16
			if fr.kind == 2 && fr.paramCount > 0 {
				if fr.paramCount != 1 {
					return ErrFallback
				}
				pVals[0] = ref
				pSlice = pVals[:1]
			} else if fr.kind != 2 && fr.resType != MtNone {
				v = ref
			}
			zero, err := b.addConst(OpConstI64, MtI64, 0)
			if err != nil {
				return err
			}
			cond, err := b.addGVNNode(Node{Op: OpI64Ne, Typ: MtI32, Arg0: ref, Arg1: zero}, false)
			if err != nil {
				return err
			}
			fallBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			cur := b.curBlk
			b.fn.Blocks[cur].Term = TermBranch
			b.fn.Blocks[cur].TermCond = cond
			b.fn.Blocks[cur].Succ0 = fr.hdrBlk
			b.fn.Blocks[cur].Succ1 = fallBlk
			b.recordBranchWithParams(tIdx, cur, v, pSlice)
			b.addEdge(cur, fallBlk)
			b.carryCaches(cur, fallBlk)
			b.curBlk = fallBlk
			if b.v6GCMode && cond != NoVal && int(cond) < len(b.fn.Nodes) {
				if cnd := &b.fn.Nodes[cond]; cnd.Op == OpI32GeU {
					b.recordProvenBoundsCheck(cnd.Arg0, cnd.Arg1)
				}
			}

		case 0xfb: // WasmGC non-allocating ops (RailIR-GC)
			if !b.v6GCMode {
				return ErrFallback
			}
			if err := b.lowerV6GCOp(r); err != nil {
				return err
			}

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

func (b *irBuilder) immutableGlobalConst(g uint32, mt MachineType) (Op, uint64, bool) {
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
		var cop Op
		var bits uint64
		switch {
		case mt == MtI32 && op == 0x41:
			v, e := r.I32()
			if e != nil {
				return 0, 0, false
			}
			cop, bits = OpConstI32, uint64(uint32(v))
		case mt == MtI64 && op == 0x42:
			v, e := r.I64()
			if e != nil {
				return 0, 0, false
			}
			cop, bits = OpConstI64, uint64(v)
		case mt == MtF32 && op == 0x43:
			bs, e := r.Bytes(4)
			if e != nil {
				return 0, 0, false
			}
			cop, bits = OpConstF32, uint64(binary.LittleEndian.Uint32(bs))
		case mt == MtF64 && op == 0x44:
			bs, e := r.Bytes(8)
			if e != nil {
				return 0, 0, false
			}
			cop, bits = OpConstF64, binary.LittleEndian.Uint64(bs)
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
	case mt == MtI32 && ins.Kind == wasm.InstrI32Const:
		return OpConstI32, uint64(uint32(ins.I32)), true
	case mt == MtI64 && ins.Kind == wasm.InstrI64Const:
		return OpConstI64, uint64(ins.I64), true
	case mt == MtF32 && ins.Kind == wasm.InstrF32Const:
		return OpConstF32, uint64(ins.F32Bits), true
	case mt == MtF64 && ins.Kind == wasm.InstrF64Const:
		return OpConstF64, ins.F64Bits, true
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
			// caller GVN, X16 host-base caching, and intra-block host-base
			// promotion work seamlessly across the inlined call.
			var v uint16 = NoVal
			if fr.resType != MtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.valStack = b.valStack[:fr.stackBase]
			if fr.resType != MtNone {
				b.pushVal(v)
			}
			return nil
		}
		b.gvnUnwind(fr.gvnMark)
		if !b.unreachable {
			var v uint16 = NoVal
			if fr.resType != MtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermJump
			b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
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
		if fr.resType != MtNone {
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
			var v uint16 = NoVal
			if fr.resType != MtNone {
				var err error
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermReturn
			b.fn.Blocks[b.curBlk].TermCond = v
		}
		// Wire exitBlk if any `br 0` targeted function frame.
		if len(fr.incoming) > 0 {
			b.curBlk = fr.hdrBlk
			b.unreachable = false
			var retVal uint16 = NoVal
			if fr.resType != MtNone {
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
			b.fn.Blocks[fr.hdrBlk].Term = TermReturn
			b.fn.Blocks[fr.hdrBlk].TermCond = retVal
		}
		return nil
	}

	if fr.kind == 2 { // loop end
		b.gvnUnwind(fr.gvnMark)
		b.memEpoch++
		b.globalEpoch++
		if b.v6AllocMode {
			b.gcEpoch++
		}
		b.LoopDepth--
		b.fn.Blocks[fr.hdrBlk].LoopEndBlk = b.curBlk
		if b.unreachable {
			b.valStack = b.valStack[:fr.stackBase]
			return nil
		}
		return nil
	}

	// block (1), const-true if (6), or if (3)
	if (fr.kind == 1 || fr.kind == 6) && !b.unreachable && len(fr.incoming) == 0 {
		// Straight-line block/const-if with no early `br`: stay in b.curBlk and
		// reclaim the unused mergeBlk if it was the last allocated block.
		if int(fr.hdrBlk) == len(b.fn.Blocks)-1 && len(b.fn.Blocks[fr.hdrBlk].Preds) == 0 && len(b.fn.Blocks[fr.hdrBlk].Nodes) == 0 {
			b.fn.Blocks = b.fn.Blocks[:len(b.fn.Blocks)-1]
		}
		var v uint16 = NoVal
		if fr.resType != MtNone {
			var err error
			v, err = b.popVal()
			if err != nil {
				return err
			}
		}
		b.valStack = b.valStack[:fr.stackBase]
		if fr.resType != MtNone {
			b.pushVal(v)
		}
		return nil
	}
	b.gvnUnwind(fr.gvnMark)
	if fr.kind == 3 && !fr.hasElse {
		// Implicit empty else arm from elseBlk -> mergeBlk.
		b.fn.Blocks[fr.elseBlk].Term = TermJump
		b.fn.Blocks[fr.elseBlk].Succ0 = fr.hdrBlk
		b.addEdge(fr.elseBlk, fr.hdrBlk)
		fr.incoming = append(fr.incoming, irMergeIncoming{
			pred: fr.elseBlk, val: NoVal, defs: fr.ifEntryDef,
		})
	}
	if !b.unreachable {
		var v uint16 = NoVal
		if fr.resType != MtNone {
			var err error
			v, err = b.popVal()
			if err != nil {
				return err
			}
		}
		b.fn.Blocks[b.curBlk].Term = TermJump
		b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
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
		if fr.resType != MtNone {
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
	if fr.resType != MtNone {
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
			return false, ErrFallback
		}
		switch op {
		case 0x02, 0x03, 0x04:
			if b.v6GCMode {
				if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
					if _, err := r.Byte(); err != nil {
						return false, ErrFallback
					}
					if _, _, err := r.RefHeapType(); err != nil {
						return false, ErrFallback
					}
					depth++
					continue
				}
			}
			if _, err := r.I64(); err != nil {
				return false, ErrFallback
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
			return false, ErrFallback
		}
	}
	return false, ErrFallback
}

func (b *irBuilder) skipUnreachableOp(r *wasm.Reader, op byte, inlined bool) error {
	switch op {
	case 0x02, 0x04: // nested block/if
		rt, err := b.decodeBlockType(r)
		if err != nil {
			return err
		}
		b.pushCtrl(irCtrlFrame{kind: 4, resType: rt, stackBase: len(b.valStack), unreachable: true})
		return nil
	case 0x03: // nested loop
		_, _, rt, err := b.decodeLoopBlockType(r)
		if err != nil {
			return err
		}
		b.pushCtrl(irCtrlFrame{kind: 4, resType: rt, stackBase: len(b.valStack), unreachable: true})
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
			return ErrFallback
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
			return ErrFallback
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
		case 0x11, 0x12, 0x13, 0x14, 0x15, 0x40, 0xfd, 0xfe:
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
		case 0xfb:
			if !b.v6GCMode {
				return false, 0, 0
			}
			// Only inline GC callees whose 0xfb ops are non-allocating/pure
			// (struct.get, array.get, array.len, ref.test/cast, br_on_cast, i31).
			peek := *r
			sub, errSub := peek.U32()
			if errSub != nil {
				return false, 0, 0
			}
			switch sub {
			case 2, 3, 4, 11, 12, 13, 15, 20, 21, 22, 23, 24, 25, 28, 29, 30:
			default:
				return false, 0, 0
			}
		case 0x03:
			loops++
			if loops > 1 {
				return false, 0, 0
			}
			if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
				if _, err := r.Byte(); err != nil {
					return false, 0, 0
				}
				if _, _, err := r.RefHeapType(); err != nil {
					return false, 0, 0
				}
			} else if _, err := r.I64(); err != nil {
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
			if b.v6GCMode && !b.v6AllocMode {
				maxCalls = 4
			} else if len(body) <= 160 {
				maxCalls = 8
			}
			if calls > maxCalls {
				return false, 0, 0
			}
			continue
		case 0x02, 0x04:
			if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
				if _, err := r.Byte(); err != nil {
					return false, 0, 0
				}
				if _, _, err := r.RefHeapType(); err != nil {
					return false, 0, 0
				}
			} else if _, err := r.I64(); err != nil {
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
		return true, -1, 0 // -1 = cold-trap-only leaf (no live calls)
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
		return b.LoopDepth > 0
	case 0x0c: // br <depth> exiting an enclosing loop
		if b.LoopDepth == 0 {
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
		return ErrFallback // imports fall back to Level 1
	}
	ft, ok := b.m.LocalFuncType(localIdx)
	regABI := b.regABIEnabled && ok && (SigFitsRegABI(b.target, ft) || (b.v6GCMode && !b.v6NoRefRegABI && SigFitsV6RefRegABI(b.target, ft))) && len(ft.Results) <= 1
	if !ok || (!regABI && !(b.target.Caps.SupportsWrapperCall && SigFitsWrapperABI(ft))) {
		return ErrFallback
	}
	// Zero-copy ValueID inlining for small acyclic local callees.
	// Leaf callees inline up to 512..640B in loops; callees with 1..2 calls
	// (e.g. fast-path check + cold panic/grow) use a tighter size cap so we
	// don't multiply call sites, code size, and compile time.
	// Reserve inlining budget for hot loops: cold top-level setup code (loopDepth == 0)
	// caps out at 2048..3072 inline nodes so it cannot starve hot inner loops later in
	// the same function (which get up to 10240 inline nodes).
	maxInlineNodes := 3072
	if b.LoopDepth > 0 {
		if !b.LazyCompile && len(b.m.Code) >= 64 && len(b.m.Code[b.funcIdx].BodyBytes) > 8192 {
			maxInlineNodes = 3072
		} else {
			maxInlineNodes = 10240
		}
	} else if !b.LazyCompile && (len(b.m.Code[b.funcIdx].BodyBytes) > 16384 || len(b.m.Code) >= 32) {
		maxInlineNodes = 1024
	}
	maxInlineBlocks := MaxBlocks - 16
	if !b.v6GCMode && !b.LazyCompile {
		maxInlineBlocks = 2560
		if len(b.m.Code) >= 64 && (b.LoopDepth == 0 || len(b.m.Code[b.funcIdx].BodyBytes) > 8192) {
			maxInlineBlocks = 512
		}
	}
	if b.inlineDepth < 6 && b.allowInline && b.inlineNodes < maxInlineNodes && len(b.fn.Nodes) < MaxNodes-512 && len(b.fn.Blocks) < maxInlineBlocks {
		c := &b.m.Code[localIdx]
		isSelfRec := localIdx == b.funcIdx
		isRec := isSelfRec
		for d := 0; d < b.inlineDepth; d++ {
			if b.inliningStack[d] == localIdx {
				isRec = true
				break
			}
		}
		allowSelfOnce := isSelfRec && b.inlineDepth == 0 && b.v6GCMode && !b.v6AllocMode && len(c.BodyBytes) <= 128
		if allowSelfOnce {
			isRec = false
		}
		maxInlineBytes := 256
		if b.inlineDepth >= 3 {
			maxInlineBytes = 96
		} else if b.LoopDepth == 0 && !b.inHotCaller && !b.LazyCompile && len(b.m.Code) >= 32 {
			if b.inlineDepth == 0 {
				maxInlineBytes = 64
			} else {
				maxInlineBytes = 0
			}
		} else if !regABI && b.LoopDepth > 0 && b.inlineDepth == 0 {
			maxInlineBytes = 2048
		} else if b.LoopDepth >= 2 {
			maxInlineBytes = 640
		} else if b.LoopDepth > 0 || b.inHotCaller {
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
				(!regABI && b.LoopDepth > 0 && b.inlineDepth == 0 && calleeCalls == 0 && len(c.BodyBytes) <= 2048) ||
				(allowSelfOnce && calleeLoops == 0 && calleeCalls <= 4) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && len(c.BodyBytes) <= 48) ||
				(calleeCalls < 0 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.LoopDepth > 0 && len(c.BodyBytes) <= 512) || (b.inHotCaller && len(c.BodyBytes) <= 256))) ||
				(calleeLoops > 0 && calleeCalls == 0 && b.inlineDepth == 0 && ((b.LoopDepth > 0 && len(c.BodyBytes) <= 256) || len(c.BodyBytes) <= 160)) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && (b.inlineDepth < 2 || (b.inlineDepth < 3 && len(c.BodyBytes) <= 96)) && (b.LoopDepth > 0 || b.inHotCaller) && len(c.BodyBytes) <= 224) ||
				(calleeCalls == 1 && calleeLoops == 0 && b.inlineDepth == 0 && b.LoopDepth >= 2 && len(c.BodyBytes) <= 640) ||
				(calleeCalls > 2 && calleeCalls <= 8 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.LoopDepth > 0 && len(c.BodyBytes) <= 224) || (b.inHotCaller && len(c.BodyBytes) <= 160))))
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
				if !regABI && b.LoopDepth > 0 && b.inlineDepth == 0 {
					maxLoc = 96
				}
				if nLoc <= maxLoc && len(b.valStack) >= p {
					lTypes := SlabCap[MachineType](b.fn.TmpSlab, nLoc)
					typesOK := true
					for _, pt := range ft.Params {
						mt := MachineTypeOf(pt)
						if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
							typesOK = false
							break
						}
						lTypes = append(lTypes, mt)
					}
					for _, lr := range c.Locals.Runs {
						mt := MachineTypeOf(lr.Type)
						if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 && !(b.target.Caps.SupportsV128 && mt == MtV128) {
							typesOK = false
							break
						}
						for range lr.Count {
							lTypes = append(lTypes, mt)
						}
					}
					resT := MtNone
					if len(ft.Results) == 1 {
						resT = MachineTypeOf(ft.Results[0])
						if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
							typesOK = false
						}
					}
					if typesOK {
						inlineExitBlk, err := b.newBlock(b.LoopDepth)
						if err != nil {
							return err
						}
						savedDefs := b.curDefs
						savedTypes := b.localTypes
						savedLocalIsGCRef := b.localIsGCRef
						savedCtrl := b.ctrl
						savedLoopDepth := b.LoopDepth
						var newLocalIsGCRef []bool
						if b.v6AllocMode {
							calleeOwnerTypeIdx := uint32(0)
							if localIdx >= 0 && localIdx < len(b.m.FuncTypes) {
								calleeOwnerTypeIdx = b.m.FuncTypes[localIdx].Index
							}
							newLocalIsGCRef = make([]bool, nLoc)
							for i, pt := range ft.Params {
								newLocalIsGCRef[i] = b.isTracedWasmRef(calleeOwnerTypeIdx, pt)
							}
							li := len(ft.Params)
							for _, lr := range c.Locals.Runs {
								isGC := b.isTracedWasmRef(calleeOwnerTypeIdx, lr.Type)
								for k := uint32(0); k < lr.Count && li < nLoc; k++ {
									newLocalIsGCRef[li] = isGC
									li++
								}
							}
						}
						newDefs := make([]uint16, nLoc)
						for i := p - 1; i >= 0; i-- {
							v, _ := b.popVal()
							newDefs[i] = v
						}
						for i := p; i < nLoc; i++ {
							if lTypes[i] == MtV128 {
								z, err := b.addConstV128(0, 0)
								if err != nil {
									b.curDefs = savedDefs
									b.localTypes = savedTypes
									b.localIsGCRef = savedLocalIsGCRef
									return err
								}
								newDefs[i] = z
								continue
							}
							var cop Op
							switch lTypes[i] {
							case MtI32:
								cop = OpConstI32
							case MtI64:
								cop = OpConstI64
							case MtF32:
								cop = OpConstF32
							case MtF64:
								cop = OpConstF64
							}
							z, err := b.addConst(cop, lTypes[i], 0)
							if err != nil {
								b.curDefs = savedDefs
								b.localTypes = savedTypes
								b.localIsGCRef = savedLocalIsGCRef
								return err
							}
							newDefs[i] = z
						}
						b.curDefs = newDefs
						b.localTypes = lTypes
						b.localIsGCRef = newLocalIsGCRef
						b.ctrl = []irCtrlFrame{{
							kind:      5,
							resType:   resT,
							stackBase: len(b.valStack),
							hdrBlk:    inlineExitBlk,
							gvnMark:   len(b.gvnUndo),
						}}
						nodesBefore := len(b.fn.Nodes)
						b.inliningStack[b.inlineDepth] = localIdx
						b.inlineDepth++
						subR := wasm.NewReader(c.BodyBytes)
						err = b.lowerStream(subR, true)
						b.inlineDepth--
						b.inlineNodes += len(b.fn.Nodes) - nodesBefore
						b.curDefs = savedDefs
						b.localTypes = savedTypes
						b.localIsGCRef = savedLocalIsGCRef
						b.ctrl = savedCtrl
						b.LoopDepth = savedLoopDepth
						return err
					}
				}
			}
		}
	}

	p := len(ft.Params)
	if len(b.valStack) < p || len(b.fn.ExtraArgs)+p > 65535 {
		return ErrFallback
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = append(b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:]...)
	b.valStack = b.valStack[:len(b.valStack)-p]
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.HasAnyCall = true
	resT := MtNone
	if len(ft.Results) == 1 {
		resT = MachineTypeOf(ft.Results[0])
		if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
			return ErrFallback
		}
	}
	callSub := uint8(0)
	if !regABI {
		callSub = 1
	}
	calleeOwnerTypeIdx := uint32(0)
	if localIdx >= 0 && localIdx < len(b.m.FuncTypes) {
		calleeOwnerTypeIdx = b.m.FuncTypes[localIdx].Index
	}
	id, err := b.addNode(Node{
		Op: OpCall, Typ: resT, Sub: callSub, Arg0: uint16(argStart), Arg1: uint16(p), Imm32: uint32(localIdx),
		IsGCRef: b.v6AllocMode && len(ft.Results) == 1 && b.isTracedWasmRef(calleeOwnerTypeIdx, ft.Results[0]),
		RefKind: func() uint8 {
			if len(ft.Results) == 1 {
				return b.concreteHeapRefKind(calleeOwnerTypeIdx, ft.Results[0])
			}
			return 0
		}(),
	})
	if err != nil {
		return err
	}
	if b.v6AllocMode {
		// Callee may trigger GC and relocate heap objects; invalidate cached OpGCV6Decode.
		b.gcEpoch++
	}
	if resT != MtNone {
		b.pushVal(id)
	}
	return nil
}

func (b *irBuilder) lowerCallIndirect(r *wasm.Reader) error {
	typeIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	tableIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	if tableIdx != 0 || b.m.ImportedFuncCount() != 0 || !b.immutableTable.InternalEntries {
		return ErrFallback
	}
	if tt, ok := b.m.TableType(0); !ok || tt.Limits.Addr64 {
		return ErrFallback
	}
	ft, ok := b.m.TypeFunc(typeIdx)
	if !ok || !SigFitsRegABI(b.target, ft) || len(ft.Results) > 1 {
		return ErrFallback
	}
	if target, tok := b.m.TypeSubType(typeIdx); !tok || !target.Final {
		return ErrFallback
	}
	canon, ok := b.cachedTypeKey(typeIdx)
	if !ok {
		return ErrFallback
	}
	monoLocal := int64(-1)
	if (b.immutableTable.PreparedLocal || b.immutableTable.Local) && b.m.ImportedFuncCount() == 0 {
		if target, tok := b.m.TypeSubType(typeIdx); tok && target.Final {
			if b.immutableTable.Typed && b.immutableTable.TypeKey == canon && b.immutableTable.MonomorphicTarget >= 0 {
				monoLocal = int64(b.immutableTable.MonomorphicTarget)
			} else if len(b.immutableTable.PreparedTargets) > 0 || (len(b.m.Tables) > 0 && b.m.Tables[0].Init == nil) {
				monoLocal = b.cachedMonoIndirectTarget(canon)
			}
		}
	}
	if monoLocal < 0 && !b.immutableTable.InternalEntries {
		return ErrFallback
	}
	p := len(ft.Params)
	if len(b.valStack) < p+1 || len(b.fn.ExtraArgs)+p+1 > 65535 {
		return ErrFallback
	}
	idxVal, err := b.popVal()
	if err != nil {
		return err
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = append(b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:]...)
	b.fn.ExtraArgs = append(b.fn.ExtraArgs, idxVal)
	b.valStack = b.valStack[:len(b.valStack)-p]
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.HasAnyCall = true
	if b.v6AllocMode {
		b.gcEpoch++
	}
	resT := MtNone
	if len(ft.Results) == 1 {
		resT = MachineTypeOf(ft.Results[0])
		if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
			return ErrFallback
		}
	}
	id, err := b.addNode(Node{
		Op: OpCallIndirect, Typ: resT, Arg0: uint16(argStart), Arg1: uint16(p + 1), Imm32: typeIdx, Imm64: uint64(monoLocal),
		IsGCRef: b.v6AllocMode && len(ft.Results) == 1 && b.isTracedWasmRef(typeIdx, ft.Results[0]),
		RefKind: func() uint8 {
			if len(ft.Results) == 1 {
				return b.concreteHeapRefKind(typeIdx, ft.Results[0])
			}
			return 0
		}(),
	})
	if err != nil {
		return err
	}
	if resT != MtNone {
		b.pushVal(id)
	}
	return nil
}

func (b *irBuilder) moduleOnlyInternalFuncRefs() bool {
	if b.m == nil || b.LazyCompile || len(b.m.Imports) != 0 || len(b.m.Tags) != 0 || b.m.ImportedTagCount() != 0 {
		return false
	}
	for _, exp := range b.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternTable:
			return false
		case wasm.ExternGlobal:
			gIdx := int(exp.Index.Index)
			if gIdx < len(b.m.Globals) && b.m.Globals[gIdx].Type.Type.Kind() == wasm.ValRef {
				return false
			}
		case wasm.ExternFunc:
			eIdx := int(exp.Index.Index)
			if eIdx < len(b.m.FuncTypes) {
				if eft, ok := b.m.TypeFunc(b.m.FuncTypes[eIdx].Index); ok {
					for _, pt := range eft.Params {
						if pt.Kind() == wasm.ValRef {
							return false
						}
					}
					for _, rt := range eft.Results {
						if rt.Kind() == wasm.ValRef {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func (b *irBuilder) lowerCallRef(r *wasm.Reader) error {
	if !b.v6GCMode || !b.regABIEnabled || len(b.m.Tables) != 0 || b.LazyCompile || !b.moduleOnlyInternalFuncRefs() {
		return ErrFallback
	}
	typeIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	ft, ok := b.m.TypeFunc(typeIdx)
	if !ok || (!SigFitsRegABI(b.target, ft) && (b.v6NoRefRegABI || !SigFitsV6RefRegABI(b.target, ft))) || len(ft.Results) > 1 {
		return ErrFallback
	}
	p := len(ft.Params)
	if len(b.valStack) < p+1 || len(b.fn.ExtraArgs)+p+1 > 65535 {
		return ErrFallback
	}
	// Closed-world devirtualization for call_ref when there are no imported
	// functions/tables and only 1 (monomorphic) or 2 tiny leaf (bimorphic)
	// local functions in the module match the call_ref signature.
	if b.allowInline && b.inlineDepth == 0 && b.m.ImportedFuncCount() == 0 && len(b.m.Imports) == 0 && len(b.m.Tables) == 0 {
		if targets, okClosed := b.closedWorldCallRefTargets(typeIdx); okClosed && (len(targets) == 1 || len(targets) == 2) {
			if len(targets) == 1 {
				refVal, err := b.popVal()
				if err != nil {
					return err
				}
				if b.fn.Nodes[refVal].RefKind != 2 && b.fn.Nodes[refVal].RefKind != 3 {
					if _, err := b.addNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: refVal, Arg1: NoVal, RefKind: 2}); err != nil {
						return err
					}
				}
				return b.lowerCall(b.importedFuncs+targets[0], false)
			}
			// Bimorphic: both targets must be small call-free, loop-free leaves.
			t0, t1 := targets[0], targets[1]
			c0, c1 := &b.m.Code[t0], &b.m.Code[t1]
			if len(c0.BodyBytes) <= 64 && len(c1.BodyBytes) <= 64 &&
				b.inlineNodes < 4096 && len(b.fn.Nodes) < MaxNodes-512 && len(b.fn.Blocks) < MaxBlocks-16 {
				ok0, calls0, loops0 := b.canInlineCallee(c0.BodyBytes)
				ok1, calls1, loops1 := b.canInlineCallee(c1.BodyBytes)
				if ok0 && ok1 && calls0 == 0 && loops0 == 0 && calls1 == 0 && loops1 == 0 {
					refVal, err := b.popVal()
					if err != nil {
						return err
					}
					if b.fn.Nodes[refVal].RefKind != 2 && b.fn.Nodes[refVal].RefKind != 3 {
						if _, err := b.addNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: refVal, Arg1: NoVal, RefKind: 2}); err != nil {
							return err
						}
					}
					var argsBuf [8]uint16
					args := argsBuf[:p]
					for i := p - 1; i >= 0; i-- {
						v, err := b.popVal()
						if err != nil {
							return err
						}
						args[i] = v
					}
					fn0Ref, err := b.addGVNNode(Node{Op: OpGCV6RefFunc, Typ: MtI64, Imm32: uint32(t0)}, false)
					if err != nil {
						return err
					}
					isT0, err := b.addGVNNode(Node{Op: OpI64Eq, Typ: MtI32, Arg0: refVal, Arg1: fn0Ref}, false)
					if err != nil {
						return err
					}
					blk0, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					blk1, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					mergeBlk, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					entryBlk := b.curBlk
					b.fn.Blocks[entryBlk].Term = TermBranch
					b.fn.Blocks[entryBlk].TermCond = isT0
					b.fn.Blocks[entryBlk].Succ0 = blk0
					b.fn.Blocks[entryBlk].Succ1 = blk1
					b.addEdge(entryBlk, blk0)
					b.addEdge(entryBlk, blk1)
					savedDefs := append([]uint16(nil), b.curDefs...)
					gvnMark := len(b.gvnUndo)

					// Branch 0: inline t0
					b.curBlk = blk0
					b.unreachable = false
					b.carryCaches(entryBlk, blk0)
					for _, a := range args {
						b.pushVal(a)
					}
					if err := b.lowerCall(b.importedFuncs+t0, false); err != nil {
						return err
					}
					var res0 uint16 = NoVal
					if len(ft.Results) == 1 {
						res0, err = b.popVal()
						if err != nil {
							return err
						}
					}
					end0 := b.curBlk
					if !b.unreachable {
						b.fn.Blocks[end0].Term = TermJump
						b.fn.Blocks[end0].Succ0 = mergeBlk
						b.addEdge(end0, mergeBlk)
					}

					// Branch 1: inline t1
					b.gvnUnwind(gvnMark)
					copy(b.curDefs, savedDefs)
					b.curBlk = blk1
					b.unreachable = false
					b.carryCaches(entryBlk, blk1)
					for _, a := range args {
						b.pushVal(a)
					}
					if err := b.lowerCall(b.importedFuncs+t1, false); err != nil {
						return err
					}
					var res1 uint16 = NoVal
					if len(ft.Results) == 1 {
						res1, err = b.popVal()
						if err != nil {
							return err
						}
					}
					end1 := b.curBlk
					if !b.unreachable {
						b.fn.Blocks[end1].Term = TermJump
						b.fn.Blocks[end1].Succ0 = mergeBlk
						b.addEdge(end1, mergeBlk)
					}

					b.gvnUnwind(gvnMark)
					copy(b.curDefs, savedDefs)
					b.curBlk = mergeBlk
					b.unreachable = false
					b.memEpoch++
					b.memCacheLen = 0
					b.globalEpoch++
					b.globalCacheLen = 0
					if len(ft.Results) == 1 {
						resT := MachineTypeOf(ft.Results[0])
						phiIdx, phiVal, err := b.createPhi(mergeBlk, 0xFFFF, resT, 2)
						if err != nil {
							return err
						}
						if res0 != NoVal {
							b.appendPhiInput(phiIdx, end0, res0)
						}
						if res1 != NoVal {
							b.appendPhiInput(phiIdx, end1, res1)
						}
						b.pushVal(phiVal)
					}
					return nil
				}
			}
		}
	}
	refVal, err := b.popVal()
	if err != nil {
		return err
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = append(b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:]...)
	b.fn.ExtraArgs = append(b.fn.ExtraArgs, refVal)
	b.valStack = b.valStack[:len(b.valStack)-p]
	b.memEpoch++
	b.memCacheLen = 0
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.HasAnyCall = true
	if b.v6AllocMode {
		b.gcEpoch++
	}
	resT := MtNone
	if len(ft.Results) == 1 {
		resT = MachineTypeOf(ft.Results[0])
		if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
			return ErrFallback
		}
	}
	// When len(m.Tables) == 0 && !lazyCompile && moduleOnlyInternalFuncRefs,
	// instantiate.go publishes FuncRefEntryInternal (direct register ABI) for
	// all sigFitsRegABI and sigFitsV6RefRegABI functions.
	id, err := b.addNode(Node{
		Op: OpCallIndirect, Typ: resT, Sub: 1,
		Arg0: uint16(argStart), Arg1: uint16(p + 1),
		Imm32: typeIdx, Imm64: ^uint64(0),
		IsGCRef: b.v6AllocMode && len(ft.Results) == 1 && b.isTracedWasmRef(typeIdx, ft.Results[0]),
		RefKind: func() uint8 {
			if len(ft.Results) == 1 {
				return b.concreteHeapRefKind(typeIdx, ft.Results[0])
			}
			return 0
		}(),
	})
	if err != nil {
		return err
	}
	if resT != MtNone {
		b.pushVal(id)
	}
	return nil
}

func (b *irBuilder) lowerLoad(r *wasm.Reader, op byte) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	addr, err := b.popVal()
	if err != nil {
		return err
	}
	var mt MachineType
	var sub uint8
	switch op {
	case 0x28:
		mt, sub = MtI32, MemI32
	case 0x29:
		mt, sub = MtI64, MemI64
	case 0x2a:
		mt, sub = MtF32, MemF32
	case 0x2b:
		mt, sub = MtF64, MemF64
	case 0x2c:
		mt, sub = MtI32, MemI8S
	case 0x2d:
		mt, sub = MtI32, MemI8U
	case 0x2e:
		mt, sub = MtI32, MemI16S
	case 0x2f:
		mt, sub = MtI32, MemI16U
	case 0x30:
		mt, sub = MtI64, MemI8S
	case 0x31:
		mt, sub = MtI64, MemI8U
	case 0x32:
		mt, sub = MtI64, MemI16S
	case 0x33:
		mt, sub = MtI64, MemI16U
	case 0x34:
		mt, sub = MtI64, MemI32S
	case 0x35:
		mt, sub = MtI64, MemI32U
	default:
		return ErrFallback
	}
	if hit, ok := b.memCacheLookup(addr, off, sub, mt); ok {
		b.pushVal(hit)
		return nil
	}
	id, err := b.addGVNNode(Node{Op: OpLoad, Typ: mt, Sub: sub, Arg0: addr, Imm32: off}, true)
	if err != nil {
		return err
	}
	b.memCacheInsert(irMemCacheEntry{
		addr: addr, val: id, off: off, sub: sub, typ: mt, width: MemSubWidth(sub),
	})
	b.pushVal(id)
	return nil
}

func (b *irBuilder) lowerStore(r *wasm.Reader, op byte) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := r.U32()
	if err != nil {
		return ErrFallback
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
		sub = MemI32
	case 0x37:
		sub = MemI64
	case 0x38:
		sub = MemF32
	case 0x39:
		sub = MemF64
	case 0x3a, 0x3c:
		sub = MemI8U
	case 0x3b, 0x3d:
		sub = MemI16U
	case 0x3e:
		sub = MemI32
	default:
		return ErrFallback
	}
	b.memEpoch++
	b.memCacheKillOverlapping(addr, off, MemSubWidth(sub))
	_, err = b.addNode(Node{Op: OpStore, Typ: MtNone, Sub: sub, Arg0: addr, Arg1: val, Imm32: off})
	if err != nil {
		return err
	}
	// Same-block write-through store-to-load forwarding: exact-width stores
	// (i32/i64/f32/f64) guarantee the immediately following load of the same
	// (addr, off, width) cannot trap OOB and reads `val` under this memEpoch.
	if op >= 0x36 && op <= 0x39 {
		var loadTyp MachineType
		switch op {
		case 0x36:
			loadTyp = MtI32
		case 0x37:
			loadTyp = MtI64
		case 0x38:
			loadTyp = MtF32
		case 0x39:
			loadTyp = MtF64
		}
		b.memCacheInsert(irMemCacheEntry{
			addr: addr, val: val, off: off, sub: sub, typ: loadTyp, width: MemSubWidth(sub),
		})
		h := uint32(OpLoad)*31 ^ uint32(addr)*131 ^ uint32(0)*977 ^ off*17 ^ uint32(sub)*7 ^ b.memEpoch*13
		b.gvnSet(uint16(h&1023), irGVNEntry{
			block: b.curBlk, epoch: b.memEpoch, op: OpLoad, typ: loadTyp, sub: sub,
			arg0: addr, arg1: 0, imm32: off, val: val,
		})
	}
	return nil
}

func (b *irBuilder) lowerScalarOp(r *wasm.Reader, op byte) error {
	if op == 0xfd {
		return b.lowerSIMD(r)
	}
	// 0xFC prefix: saturating float-to-int truncations (0x00..0x07) and
	// bulk memory ops memory.copy (0x0a) / memory.fill (0x0b) on memory 0.
	if op == 0xfc {
		sub, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		if sub <= 7 {
			a, err := b.popVal()
			if err != nil {
				return err
			}
			ops := [8]Op{
				OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
				OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
			}
			mt := MtI32
			if sub >= 4 {
				mt = MtI64
			}
			id, err := b.addGVNNode(Node{Op: ops[sub], Typ: mt, Arg0: a}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
		}
		if sub == 10 { // memory.copy
			dstMem, err := r.U32()
			if err != nil || dstMem != 0 {
				return ErrFallback
			}
			srcMem, err := r.U32()
			if err != nil || srcMem != 0 {
				return ErrFallback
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
			if _, err := b.addNode(Node{Op: OpMemCopy, Typ: MtNone, Arg0: dst, Arg1: src, Arg2: n}); err != nil {
				return err
			}
			b.memEpoch++
			b.memCacheLen = 0
			return nil
		}
		if sub == 11 { // memory.fill
			dstMem, err := r.U32()
			if err != nil || dstMem != 0 {
				return ErrFallback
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
			if _, err := b.addNode(Node{Op: OpMemFill, Typ: MtNone, Arg0: dst, Arg1: val, Arg2: n}); err != nil {
				return err
			}
			b.memEpoch++
			b.memCacheLen = 0
			return nil
		}
		return ErrFallback
	}

	// Unary ops
	var uop Op
	var utyp MachineType
	isUnary := true
	switch op {
	case 0x45:
		uop, utyp = OpI32Eqz, MtI32
	case 0x50:
		uop, utyp = OpI64Eqz, MtI32
	case 0x67:
		uop, utyp = OpI32Clz, MtI32
	case 0x68:
		uop, utyp = OpI32Ctz, MtI32
	case 0x69:
		uop, utyp = OpI32Popcnt, MtI32
	case 0x79:
		uop, utyp = OpI64Clz, MtI64
	case 0x7a:
		uop, utyp = OpI64Ctz, MtI64
	case 0x7b:
		uop, utyp = OpI64Popcnt, MtI64
	case 0x8b:
		uop, utyp = OpF32Abs, MtF32
	case 0x8c:
		uop, utyp = OpF32Neg, MtF32
	case 0x8d:
		uop, utyp = OpF32Ceil, MtF32
	case 0x8e:
		uop, utyp = OpF32Floor, MtF32
	case 0x8f:
		uop, utyp = OpF32Trunc, MtF32
	case 0x90:
		uop, utyp = OpF32Nearest, MtF32
	case 0x91:
		uop, utyp = OpF32Sqrt, MtF32
	case 0x99:
		uop, utyp = OpF64Abs, MtF64
	case 0x9a:
		uop, utyp = OpF64Neg, MtF64
	case 0x9b:
		uop, utyp = OpF64Ceil, MtF64
	case 0x9c:
		uop, utyp = OpF64Floor, MtF64
	case 0x9d:
		uop, utyp = OpF64Trunc, MtF64
	case 0x9e:
		uop, utyp = OpF64Nearest, MtF64
	case 0x9f:
		uop, utyp = OpF64Sqrt, MtF64
	case 0xa7:
		uop, utyp = OpI32WrapI64, MtI32
	case 0xa8:
		uop, utyp = OpI32TruncF32S, MtI32
	case 0xa9:
		uop, utyp = OpI32TruncF32U, MtI32
	case 0xaa:
		uop, utyp = OpI32TruncF64S, MtI32
	case 0xab:
		uop, utyp = OpI32TruncF64U, MtI32
	case 0xac:
		uop, utyp = OpI64ExtendI32S, MtI64
	case 0xad:
		uop, utyp = OpI64ExtendI32U, MtI64
	case 0xae:
		uop, utyp = OpI64TruncF32S, MtI64
	case 0xaf:
		uop, utyp = OpI64TruncF32U, MtI64
	case 0xb0:
		uop, utyp = OpI64TruncF64S, MtI64
	case 0xb1:
		uop, utyp = OpI64TruncF64U, MtI64
	case 0xb2:
		uop, utyp = OpF32ConvertI32S, MtF32
	case 0xb3:
		uop, utyp = OpF32ConvertI32U, MtF32
	case 0xb4:
		uop, utyp = OpF32ConvertI64S, MtF32
	case 0xb5:
		uop, utyp = OpF32ConvertI64U, MtF32
	case 0xb6:
		uop, utyp = OpF32DemoteF64, MtF32
	case 0xb7:
		uop, utyp = OpF64ConvertI32S, MtF64
	case 0xb8:
		uop, utyp = OpF64ConvertI32U, MtF64
	case 0xb9:
		uop, utyp = OpF64ConvertI64S, MtF64
	case 0xba:
		uop, utyp = OpF64ConvertI64U, MtF64
	case 0xbb:
		uop, utyp = OpF64PromoteF32, MtF64
	case 0xbc:
		uop, utyp = OpI32ReinterpretF32, MtI32
	case 0xbd:
		uop, utyp = OpI64ReinterpretF64, MtI64
	case 0xbe:
		uop, utyp = OpF32ReinterpretI32, MtF32
	case 0xbf:
		uop, utyp = OpF64ReinterpretI64, MtF64
	case 0xc0:
		uop, utyp = OpI32Extend8S, MtI32
	case 0xc1:
		uop, utyp = OpI32Extend16S, MtI32
	case 0xc2:
		uop, utyp = OpI64Extend8S, MtI64
	case 0xc3:
		uop, utyp = OpI64Extend16S, MtI64
	case 0xc4:
		uop, utyp = OpI64Extend32S, MtI64
	default:
		isUnary = false
	}
	if isUnary {
		a, err := b.popVal()
		if err != nil {
			return err
		}
		if uop == OpI32Eqz {
			an := &b.fn.Nodes[a]
			if an.Op == OpConstI32 {
				var res uint64
				if uint32(an.Imm64) == 0 {
					res = 1
				}
				id, err := b.addConst(OpConstI32, MtI32, res)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			if ones, _ := b.knownBits32(a, 4); ones != 0 {
				id, err := b.addConst(OpConstI32, MtI32, 0)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i32.eqz(intCmp(x, y)) -> invertIntCmp(intCmp)(x, y).
			if inv := InvertIntCmpOp(an.Op); inv != OpNop {
				id, err := b.addGVNNode(Node{Op: inv, Typ: MtI32, Arg0: an.Arg0, Arg1: an.Arg1}, false)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i32.eqz(x %s 2^k) -> i32.eqz(x & (2^k - 1)) for positive pow2.
			if an.Op == OpI32RemS && an.Arg1 != NoVal && b.fn.Nodes[an.Arg1].Op == OpConstI32 {
				if d := int32(b.fn.Nodes[an.Arg1].Imm64); d > 0 && (d&(d-1)) == 0 {
					mask, err := b.addConst(OpConstI32, MtI32, uint64(d-1))
					if err != nil {
						return err
					}
					a, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: an.Arg0, Arg1: mask}, false)
					if err != nil {
						return err
					}
				}
			}
		}
		if uop == OpI64Eqz {
			an := &b.fn.Nodes[a]
			if an.Op == OpConstI64 {
				var res uint64
				if an.Imm64 == 0 {
					res = 1
				}
				id, err := b.addConst(OpConstI32, MtI32, res)
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
			// Fold i64.eqz(x %s 2^k) -> i64.eqz(x & (2^k - 1)) for positive pow2.
			if an.Op == OpI64RemS && an.Arg1 != NoVal && b.fn.Nodes[an.Arg1].Op == OpConstI64 {
				if d := int64(b.fn.Nodes[an.Arg1].Imm64); d > 0 && (d&(d-1)) == 0 {
					mask, err := b.addConst(OpConstI64, MtI64, uint64(d-1))
					if err != nil {
						return err
					}
					a, err = b.addGVNNode(Node{Op: OpI64And, Typ: MtI64, Arg0: an.Arg0, Arg1: mask}, false)
					if err != nil {
						return err
					}
				}
			}
		}
		if an := &b.fn.Nodes[a]; an.Op.IsConst() {
			var cop Op
			var cbits uint64
			switch {
			case uop == OpI32ReinterpretF32 && an.Op == OpConstF32:
				cop, cbits = OpConstI32, uint64(uint32(an.Imm64))
			case uop == OpI64ReinterpretF64 && an.Op == OpConstF64:
				cop, cbits = OpConstI64, an.Imm64
			case uop == OpF32ReinterpretI32 && an.Op == OpConstI32:
				cop, cbits = OpConstF32, uint64(uint32(an.Imm64))
			case uop == OpF64ReinterpretI64 && an.Op == OpConstI64:
				cop, cbits = OpConstF64, an.Imm64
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
		if uop.IsPure() {
			id, err = b.addGVNNode(Node{Op: uop, Typ: utyp, Arg0: a}, false)
		} else {
			id, err = b.addNode(Node{Op: uop, Typ: utyp, Arg0: a})
		}
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil
	}

	// Binary ops
	var bop Op
	var btyp MachineType
	switch op {
	case 0x46:
		bop, btyp = OpI32Eq, MtI32
	case 0x47:
		bop, btyp = OpI32Ne, MtI32
	case 0x48:
		bop, btyp = OpI32LtS, MtI32
	case 0x49:
		bop, btyp = OpI32LtU, MtI32
	case 0x4a:
		bop, btyp = OpI32GtS, MtI32
	case 0x4b:
		bop, btyp = OpI32GtU, MtI32
	case 0x4c:
		bop, btyp = OpI32LeS, MtI32
	case 0x4d:
		bop, btyp = OpI32LeU, MtI32
	case 0x4e:
		bop, btyp = OpI32GeS, MtI32
	case 0x4f:
		bop, btyp = OpI32GeU, MtI32
	case 0x51:
		bop, btyp = OpI64Eq, MtI32
	case 0x52:
		bop, btyp = OpI64Ne, MtI32
	case 0x53:
		bop, btyp = OpI64LtS, MtI32
	case 0x54:
		bop, btyp = OpI64LtU, MtI32
	case 0x55:
		bop, btyp = OpI64GtS, MtI32
	case 0x56:
		bop, btyp = OpI64GtU, MtI32
	case 0x57:
		bop, btyp = OpI64LeS, MtI32
	case 0x58:
		bop, btyp = OpI64LeU, MtI32
	case 0x59:
		bop, btyp = OpI64GeS, MtI32
	case 0x5a:
		bop, btyp = OpI64GeU, MtI32
	case 0x5b:
		bop, btyp = OpF32Eq, MtI32
	case 0x5c:
		bop, btyp = OpF32Ne, MtI32
	case 0x5d:
		bop, btyp = OpF32Lt, MtI32
	case 0x5e:
		bop, btyp = OpF32Gt, MtI32
	case 0x5f:
		bop, btyp = OpF32Le, MtI32
	case 0x60:
		bop, btyp = OpF32Ge, MtI32
	case 0x61:
		bop, btyp = OpF64Eq, MtI32
	case 0x62:
		bop, btyp = OpF64Ne, MtI32
	case 0x63:
		bop, btyp = OpF64Lt, MtI32
	case 0x64:
		bop, btyp = OpF64Gt, MtI32
	case 0x65:
		bop, btyp = OpF64Le, MtI32
	case 0x66:
		bop, btyp = OpF64Ge, MtI32
	case 0x6a:
		bop, btyp = OpI32Add, MtI32
	case 0x6b:
		bop, btyp = OpI32Sub, MtI32
	case 0x6c:
		bop, btyp = OpI32Mul, MtI32
	case 0x6d:
		bop, btyp = OpI32DivS, MtI32
	case 0x6e:
		bop, btyp = OpI32DivU, MtI32
	case 0x6f:
		bop, btyp = OpI32RemS, MtI32
	case 0x70:
		bop, btyp = OpI32RemU, MtI32
	case 0x71:
		bop, btyp = OpI32And, MtI32
	case 0x72:
		bop, btyp = OpI32Or, MtI32
	case 0x73:
		bop, btyp = OpI32Xor, MtI32
	case 0x74:
		bop, btyp = OpI32Shl, MtI32
	case 0x75:
		bop, btyp = OpI32ShrS, MtI32
	case 0x76:
		bop, btyp = OpI32ShrU, MtI32
	case 0x77:
		bop, btyp = OpI32Rotl, MtI32
	case 0x78:
		bop, btyp = OpI32Rotr, MtI32
	case 0x7c:
		bop, btyp = OpI64Add, MtI64
	case 0x7d:
		bop, btyp = OpI64Sub, MtI64
	case 0x7e:
		bop, btyp = OpI64Mul, MtI64
	case 0x7f:
		bop, btyp = OpI64DivS, MtI64
	case 0x80:
		bop, btyp = OpI64DivU, MtI64
	case 0x81:
		bop, btyp = OpI64RemS, MtI64
	case 0x82:
		bop, btyp = OpI64RemU, MtI64
	case 0x83:
		bop, btyp = OpI64And, MtI64
	case 0x84:
		bop, btyp = OpI64Or, MtI64
	case 0x85:
		bop, btyp = OpI64Xor, MtI64
	case 0x86:
		bop, btyp = OpI64Shl, MtI64
	case 0x87:
		bop, btyp = OpI64ShrS, MtI64
	case 0x88:
		bop, btyp = OpI64ShrU, MtI64
	case 0x89:
		bop, btyp = OpI64Rotl, MtI64
	case 0x8a:
		bop, btyp = OpI64Rotr, MtI64
	case 0x92:
		bop, btyp = OpF32Add, MtF32
	case 0x93:
		bop, btyp = OpF32Sub, MtF32
	case 0x94:
		bop, btyp = OpF32Mul, MtF32
	case 0x95:
		bop, btyp = OpF32Div, MtF32
	case 0x96:
		bop, btyp = OpF32Min, MtF32
	case 0x97:
		bop, btyp = OpF32Max, MtF32
	case 0x98:
		bop, btyp = OpF32Copysign, MtF32
	case 0xa0:
		bop, btyp = OpF64Add, MtF64
	case 0xa1:
		bop, btyp = OpF64Sub, MtF64
	case 0xa2:
		bop, btyp = OpF64Mul, MtF64
	case 0xa3:
		bop, btyp = OpF64Div, MtF64
	case 0xa4:
		bop, btyp = OpF64Min, MtF64
	case 0xa5:
		bop, btyp = OpF64Max, MtF64
	case 0xa6:
		bop, btyp = OpF64Copysign, MtF64
	default:
		return ErrFallback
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
	if b.fn.Nodes[lhs].Op.IsConst() && !b.fn.Nodes[rhs].Op.IsConst() {
		switch bop {
		case OpI32Add, OpI32Mul, OpI32And, OpI32Or, OpI32Xor, OpI32Eq, OpI32Ne,
			OpI64Add, OpI64Mul, OpI64And, OpI64Or, OpI64Xor, OpI64Eq, OpI64Ne:
			lhs, rhs = rhs, lhs
		case OpI32LtS:
			bop, lhs, rhs = OpI32GtS, rhs, lhs
		case OpI32GtS:
			bop, lhs, rhs = OpI32LtS, rhs, lhs
		case OpI32LeS:
			bop, lhs, rhs = OpI32GeS, rhs, lhs
		case OpI32GeS:
			bop, lhs, rhs = OpI32LeS, rhs, lhs
		case OpI32LtU:
			bop, lhs, rhs = OpI32GtU, rhs, lhs
		case OpI32GtU:
			bop, lhs, rhs = OpI32LtU, rhs, lhs
		case OpI32LeU:
			bop, lhs, rhs = OpI32GeU, rhs, lhs
		case OpI32GeU:
			bop, lhs, rhs = OpI32LeU, rhs, lhs
		case OpI64LtS:
			bop, lhs, rhs = OpI64GtS, rhs, lhs
		case OpI64GtS:
			bop, lhs, rhs = OpI64LtS, rhs, lhs
		case OpI64LeS:
			bop, lhs, rhs = OpI64GeS, rhs, lhs
		case OpI64GeS:
			bop, lhs, rhs = OpI64LeS, rhs, lhs
		case OpI64LtU:
			bop, lhs, rhs = OpI64GtU, rhs, lhs
		case OpI64GtU:
			bop, lhs, rhs = OpI64LtU, rhs, lhs
		case OpI64LeU:
			bop, lhs, rhs = OpI64GeU, rhs, lhs
		case OpI64GeU:
			bop, lhs, rhs = OpI64LeU, rhs, lhs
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
	if bop.IsPure() {
		id, err = b.addGVNNode(Node{Op: bop, Typ: btyp, Arg0: lhs, Arg1: rhs}, false)
	} else {
		id, err = b.addNode(Node{Op: bop, Typ: btyp, Arg0: lhs, Arg1: rhs})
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
	if depth <= 0 || v == NoVal || int(v) >= len(b.fn.Nodes) {
		return 0, 0
	}
	nd := &b.fn.Nodes[v]
	if nd.Dead {
		return 0, 0
	}
	switch nd.Op {
	case OpConstI32:
		c := uint32(nd.Imm64)
		return c, ^c
	case OpCopy:
		return b.knownBits32(nd.Arg0, depth-1)
	case OpI32Or:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
		return o0 | o1, z0 & z1
	case OpI32And:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
		return o0 & o1, z0 | z1
	case OpI32Xor:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
		return (o0 & z1) | (z0 & o1), (o0 & o1) | (z0 & z1)
	case OpI32Shl:
		if nd.Arg1 != NoVal && b.fn.Nodes[nd.Arg1].Op == OpConstI32 {
			k := uint32(b.fn.Nodes[nd.Arg1].Imm64) & 31
			o0, z0 := b.knownBits32(nd.Arg0, depth-1)
			return o0 << k, (z0 << k) | ((uint32(1) << k) - 1)
		}
	case OpI32ShrU:
		if nd.Arg1 != NoVal && b.fn.Nodes[nd.Arg1].Op == OpConstI32 {
			k := uint32(b.fn.Nodes[nd.Arg1].Imm64) & 31
			o0, z0 := b.knownBits32(nd.Arg0, depth-1)
			return o0 >> k, (z0 >> k) | ^(^uint32(0) >> k)
		}
	case OpSelect:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
		return o0 & o1, z0 & z1
	case OpI32Add, OpI32Sub:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
		return ((o0 & z1) | (z0 & o1)) & 1, ((o0 & o1) | (z0 & z1)) & 1
	case OpI32Mul:
		o0, z0 := b.knownBits32(nd.Arg0, depth-1)
		o1, z1 := b.knownBits32(nd.Arg1, depth-1)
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
	case OpI32Eqz, OpI32Eq, OpI32Ne, OpI32LtS, OpI32LtU, OpI32GtS, OpI32GtU, OpI32LeS, OpI32LeU, OpI32GeS, OpI32GeU,
		OpI64Eqz, OpI64Eq, OpI64Ne, OpI64LtS, OpI64LtU, OpI64GtS, OpI64GtU, OpI64LeS, OpI64LeU, OpI64GeS, OpI64GeU:
		return 0, 0xFFFFFFFE
	}
	return 0, 0
}

func (b *irBuilder) tryFoldBinary(op Op, typ MachineType, lhs, rhs uint16) (uint16, bool, error) {
	ln := &b.fn.Nodes[lhs]
	rn := &b.fn.Nodes[rhs]
	// f32/f64 comparison constant folding (returns exact 0/1 i32).
	if ln.Op == OpConstF32 && rn.Op == OpConstF32 {
		a := math.Float32frombits(uint32(ln.Imm64))
		c := math.Float32frombits(uint32(rn.Imm64))
		var cond bool
		folded := true
		switch op {
		case OpF32Eq:
			cond = a == c
		case OpF32Ne:
			cond = a != c
		case OpF32Lt:
			cond = a < c
		case OpF32Gt:
			cond = a > c
		case OpF32Le:
			cond = a <= c
		case OpF32Ge:
			cond = a >= c
		default:
			folded = false
		}
		if folded {
			var res uint64
			if cond {
				res = 1
			}
			id, err := b.addConst(OpConstI32, MtI32, res)
			return id, true, err
		}
	}
	if ln.Op == OpConstF64 && rn.Op == OpConstF64 {
		a := math.Float64frombits(ln.Imm64)
		c := math.Float64frombits(rn.Imm64)
		var cond bool
		folded := true
		switch op {
		case OpF64Eq:
			cond = a == c
		case OpF64Ne:
			cond = a != c
		case OpF64Lt:
			cond = a < c
		case OpF64Gt:
			cond = a > c
		case OpF64Le:
			cond = a <= c
		case OpF64Ge:
			cond = a >= c
		default:
			folded = false
		}
		if folded {
			var res uint64
			if cond {
				res = 1
			}
			id, err := b.addConst(OpConstI32, MtI32, res)
			return id, true, err
		}
	}
	// i32 algebraic & constant folding
	if rn.Op == OpConstI32 {
		c := uint32(rn.Imm64)
		if ln.Op == OpConstI32 {
			a := uint32(ln.Imm64)
			var res uint32
			folded := true
			switch op {
			case OpI32Add:
				res = a + c
			case OpI32Sub:
				res = a - c
			case OpI32Mul:
				res = a * c
			case OpI32DivU:
				if c != 0 {
					res = a / c
				} else {
					folded = false
				}
			case OpI32RemU:
				if c != 0 {
					res = a % c
				} else {
					folded = false
				}
			case OpI32And:
				res = a & c
			case OpI32Or:
				res = a | c
			case OpI32Xor:
				res = a ^ c
			case OpI32Shl:
				res = a << (c & 31)
			case OpI32ShrU:
				res = a >> (c & 31)
			case OpI32ShrS:
				res = uint32(int32(a) >> (c & 31))
			case OpI32Eq:
				if a == c {
					res = 1
				}
			case OpI32Ne:
				if a != c {
					res = 1
				}
			case OpI32LtS:
				if int32(a) < int32(c) {
					res = 1
				}
			case OpI32LtU:
				if a < c {
					res = 1
				}
			case OpI32GtS:
				if int32(a) > int32(c) {
					res = 1
				}
			case OpI32GtU:
				if a > c {
					res = 1
				}
			case OpI32LeS:
				if int32(a) <= int32(c) {
					res = 1
				}
			case OpI32LeU:
				if a <= c {
					res = 1
				}
			case OpI32GeS:
				if int32(a) >= int32(c) {
					res = 1
				}
			case OpI32GeU:
				if a >= c {
					res = 1
				}
			default:
				folded = false
			}
			if folded {
				id, err := b.addConst(OpConstI32, MtI32, uint64(res))
				return id, true, err
			}
		}
		switch op {
		case OpI32LtS, OpI32GeS:
			// Sign-bit test: (x ^ c) < 0  <=>  x < 0 when int32(c) >= 0 (bit 31 == 0).
			if c == 0 && ln.Op == OpI32Xor && ln.Arg0 != NoVal && ln.Arg1 != NoVal {
				if xn := &b.fn.Nodes[ln.Arg1]; xn.Op == OpConstI32 && int32(xn.Imm64) >= 0 {
					id, err := b.addGVNNode(Node{Op: op, Typ: MtI32, Arg0: ln.Arg0, Arg1: rhs}, false)
					return id, true, err
				}
			}
		case OpI32Add, OpI32Sub, OpI32Or, OpI32Xor:
			if c == 0 {
				return lhs, true, nil
			}
		case OpI32ShrS:
			if (c & 31) == 0 {
				return lhs, true, nil
			}
			if (c&31) == 24 && ln.Op == OpI32Shl && b.fn.Nodes[ln.Arg1].Op == OpConstI32 && (b.fn.Nodes[ln.Arg1].Imm64&31) == 24 {
				id, err := b.addGVNNode(Node{Op: OpI32Extend8S, Typ: MtI32, Arg0: ln.Arg0}, false)
				return id, true, err
			}
			if (c&31) == 16 && ln.Op == OpI32Shl && b.fn.Nodes[ln.Arg1].Op == OpConstI32 && (b.fn.Nodes[ln.Arg1].Imm64&31) == 16 {
				id, err := b.addGVNNode(Node{Op: OpI32Extend16S, Typ: MtI32, Arg0: ln.Arg0}, false)
				return id, true, err
			}
		case OpI32Shl, OpI32ShrU, OpI32Rotl, OpI32Rotr:
			if (c & 31) == 0 {
				return lhs, true, nil
			}
			// Distribute shr_u(select(c0, c1, cond), k) -> cond!=0 / cond==0 / const
			// when both select arms are constants yielding 0/1 (or equal) results,
			// and distribute shr_u(..., 31) across nested selects and sign-bit xors.
			if op == OpI32ShrU && (c&31) == 31 && ln.Op == OpI32Xor && ln.Arg0 != NoVal && ln.Arg1 != NoVal {
				var other uint16 = NoVal
				if b.fn.Nodes[ln.Arg1].Op == OpConstI32 && uint32(b.fn.Nodes[ln.Arg1].Imm64) == 0x80000000 {
					other = ln.Arg0
				} else if b.fn.Nodes[ln.Arg0].Op == OpConstI32 && uint32(b.fn.Nodes[ln.Arg0].Imm64) == 0x80000000 {
					other = ln.Arg1
				}
				if other != NoVal {
					if s, okS, errS := b.tryFoldBinary(OpI32ShrU, MtI32, other, rhs); errS != nil {
						return NoVal, false, errS
					} else if okS {
						sn := &b.fn.Nodes[s]
						if sn.Op == OpConstI32 {
							id, err := b.addConst(OpConstI32, MtI32, uint64(uint32(sn.Imm64)^1))
							return id, true, err
						}
						id, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: s}, false)
						return id, true, err
					}
				}
			}
			if op == OpI32ShrU && ln.Op == OpSelect {
				a0 := &b.fn.Nodes[ln.Arg0]
				a1 := &b.fn.Nodes[ln.Arg1]
				sh := c & 31
				if a0.Op == OpConstI32 && a1.Op == OpConstI32 {
					r0 := uint32(a0.Imm64) >> sh
					r1 := uint32(a1.Imm64) >> sh
					if r0 == r1 {
						id, err := b.addConst(OpConstI32, MtI32, uint64(r0))
						return id, true, err
					}
					if r0 == 1 && r1 == 0 {
						cnd := &b.fn.Nodes[ln.Arg2]
						if cnd.Op == OpI32Eqz || (cnd.Op >= OpI32Eq && cnd.Op <= OpI32GeU) || (cnd.Op >= OpI64Eq && cnd.Op <= OpI64GeU) {
							return ln.Arg2, true, nil
						}
						z, err := b.addConst(OpConstI32, MtI32, 0)
						if err != nil {
							return NoVal, false, err
						}
						id, err := b.addGVNNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: ln.Arg2, Arg1: z}, false)
						return id, true, err
					}
					if r0 == 0 && r1 == 1 {
						id, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: ln.Arg2}, false)
						return id, true, err
					}
				} else if sh == 31 && (a0.Op == OpSelect || a0.Op == OpConstI32 || a0.Op == OpI32Xor) &&
					(a1.Op == OpSelect || a1.Op == OpConstI32 || a1.Op == OpI32Xor) {
					r0, ok0, err0 := b.tryFoldBinary(OpI32ShrU, MtI32, ln.Arg0, rhs)
					if err0 != nil {
						return NoVal, false, err0
					}
					r1, ok1, err1 := b.tryFoldBinary(OpI32ShrU, MtI32, ln.Arg1, rhs)
					if err1 != nil {
						return NoVal, false, err1
					}
					if ok0 && ok1 {
						if r0 == r1 {
							return r0, true, nil
						}
						cond := ln.Arg2
						if r1 == cond {
							// select(r0, cond, cond) == r0 & cond (both in {0, 1})
							if b.fn.Nodes[r0].Op == OpConstI32 {
								if uint32(b.fn.Nodes[r0].Imm64) == 0 {
									return r0, true, nil
								}
								return cond, true, nil
							}
							id, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: r0, Arg1: cond}, true)
							return id, true, err
						}
						if r0 == cond {
							// select(cond, r1, cond) == cond | r1 (both in {0, 1})
							if b.fn.Nodes[r1].Op == OpConstI32 {
								if uint32(b.fn.Nodes[r1].Imm64) != 0 {
									return r1, true, nil
								}
								return cond, true, nil
							}
							id, err := b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: cond, Arg1: r1}, true)
							return id, true, err
						}
						id, err := b.addNode(Node{Op: OpSelect, Typ: MtI32, Arg0: r0, Arg1: r1, Arg2: cond})
						return id, true, err
					}
				}
			}
		case OpI32Mul:
			if c == 1 {
				return lhs, true, nil
			}
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint32(0) {
				zero, err := b.addConst(OpConstI32, MtI32, 0)
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: zero, Arg1: lhs}, false)
				return id, true, err
			}
			if bits.OnesCount32(c) == 1 {
				sh, err := b.addConst(OpConstI32, MtI32, uint64(bits.TrailingZeros32(c)))
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI32Shl, Typ: MtI32, Arg0: lhs, Arg1: sh}, false)
				return id, true, err
			}
		case OpI32DivU:
			if c != 0 && bits.OnesCount32(c) == 1 {
				sh, err := b.addConst(OpConstI32, MtI32, uint64(bits.TrailingZeros32(c)))
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI32ShrU, Typ: MtI32, Arg0: lhs, Arg1: sh}, false)
				return id, true, err
			}
		case OpI32RemU:
			if c != 0 && bits.OnesCount32(c) == 1 {
				mask, err := b.addConst(OpConstI32, MtI32, uint64(c-1))
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: lhs, Arg1: mask}, false)
				return id, true, err
			}
		case OpI32Eq:
			if c == 0 {
				if inv := InvertIntCmpOp(ln.Op); inv != OpNop {
					id, err := b.addGVNNode(Node{Op: inv, Typ: MtI32, Arg0: ln.Arg0, Arg1: ln.Arg1}, false)
					return id, true, err
				}
				if ln.Op == OpI32RemS && ln.Arg1 != NoVal && b.fn.Nodes[ln.Arg1].Op == OpConstI32 {
					if d := int32(b.fn.Nodes[ln.Arg1].Imm64); d > 0 && (d&(d-1)) == 0 {
						mask, err := b.addConst(OpConstI32, MtI32, uint64(d-1))
						if err != nil {
							return NoVal, false, err
						}
						lhs, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ln.Arg0, Arg1: mask}, false)
						if err != nil {
							return NoVal, false, err
						}
					}
				}
				id, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: lhs}, false)
				return id, true, err
			}
		case OpI32Ne:
			if c == 0 {
				if ln.Op == OpI32Eqz || ln.Op == OpI64Eqz || (ln.Op >= OpI32Eq && ln.Op <= OpI64GeU) {
					return lhs, true, nil
				}
				if ln.Op == OpI32RemS && ln.Arg1 != NoVal && b.fn.Nodes[ln.Arg1].Op == OpConstI32 {
					if d := int32(b.fn.Nodes[ln.Arg1].Imm64); d > 0 && (d&(d-1)) == 0 {
						mask, err := b.addConst(OpConstI32, MtI32, uint64(d-1))
						if err != nil {
							return NoVal, false, err
						}
						andID, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ln.Arg0, Arg1: mask}, false)
						if err != nil {
							return NoVal, false, err
						}
						id, err := b.addGVNNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: andID, Arg1: rhs}, false)
						return id, true, err
					}
				}
			}
		case OpI32And:
			if c == 0 {
				return rhs, true, nil
			}
			if c == 0xFFFFFFFF {
				return lhs, true, nil
			}
		}
	}
	// i64 constant & identity folding
	if rn.Op == OpConstI64 {
		c := rn.Imm64
		if ln.Op == OpConstI64 {
			a := ln.Imm64
			var res uint64
			folded := true
			switch op {
			case OpI64Add:
				res = a + c
			case OpI64Sub:
				res = a - c
			case OpI64Mul:
				res = a * c
			case OpI64And:
				res = a & c
			case OpI64Or:
				res = a | c
			case OpI64Xor:
				res = a ^ c
			case OpI64Shl:
				res = a << (c & 63)
			case OpI64ShrU:
				res = a >> (c & 63)
			case OpI64ShrS:
				res = uint64(int64(a) >> (c & 63))
			default:
				folded = false
			}
			if folded {
				id, err := b.addConst(OpConstI64, MtI64, res)
				return id, true, err
			}
		}
		switch op {
		case OpI64Add, OpI64Sub, OpI64Or, OpI64Xor:
			if c == 0 {
				return lhs, true, nil
			}
		case OpI64Mul:
			if c == 1 {
				return lhs, true, nil
			}
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint64(0) {
				zero, err := b.addConst(OpConstI64, MtI64, 0)
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI64Sub, Typ: MtI64, Arg0: zero, Arg1: lhs}, false)
				return id, true, err
			}
			if bits.OnesCount64(c) == 1 {
				sh, err := b.addConst(OpConstI64, MtI64, uint64(bits.TrailingZeros64(c)))
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI64Shl, Typ: MtI64, Arg0: lhs, Arg1: sh}, false)
				return id, true, err
			}
		case OpI64DivU:
			if c != 0 && bits.OnesCount64(c) == 1 {
				sh, err := b.addConst(OpConstI64, MtI64, uint64(bits.TrailingZeros64(c)))
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: lhs, Arg1: sh}, false)
				return id, true, err
			}
		case OpI64RemU:
			if c != 0 && bits.OnesCount64(c) == 1 {
				mask, err := b.addConst(OpConstI64, MtI64, c-1)
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI64And, Typ: MtI64, Arg0: lhs, Arg1: mask}, false)
				return id, true, err
			}
		case OpI64And:
			if c == 0 {
				return rhs, true, nil
			}
			if c == ^uint64(0) {
				return lhs, true, nil
			}
		}
	}
	// f32/f64 constant folding (exact IEEE-754)
	if op >= OpF32Add && op <= OpF32Div && ln.Op == OpConstF32 && rn.Op == OpConstF32 {
		a := math.Float32frombits(uint32(ln.Imm64))
		c := math.Float32frombits(uint32(rn.Imm64))
		var res float32
		switch op {
		case OpF32Add:
			res = a + c
		case OpF32Sub:
			res = a - c
		case OpF32Mul:
			res = a * c
		case OpF32Div:
			res = a / c
		}
		id, err := b.addConst(OpConstF32, MtF32, uint64(math.Float32bits(res)))
		return id, true, err
	}
	if op >= OpF64Add && op <= OpF64Div && ln.Op == OpConstF64 && rn.Op == OpConstF64 {
		a := math.Float64frombits(ln.Imm64)
		c := math.Float64frombits(rn.Imm64)
		var res float64
		switch op {
		case OpF64Add:
			res = a + c
		case OpF64Sub:
			res = a - c
		case OpF64Mul:
			res = a * c
		case OpF64Div:
			res = a / c
		}
		id, err := b.addConst(OpConstF64, MtF64, math.Float64bits(res))
		return id, true, err
	}
	return NoVal, false, nil
}

// hasNewtonSqrtChain detects a long (>= 23 step) unrolled fixed-point
// Newton-Raphson sqrt chain immediately following `local.tee rawY`, where
// Level 1's bit-exact tryFoldNewtonSqrt replaces the entire chain with a
// single hardware FSQRT. Shorter chains (< 23 steps) do not qualify for the
// FSQRT fast path and are much better kept in RailIR so the surrounding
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

func v6StorageToIRMem(sk v6types.StorageKind, signed bool) (uint8, MachineType, uint8, bool) {
	switch sk {
	case v6types.StorageI8:
		if signed {
			return MemI8S, MtI32, 0, true
		}
		return MemI8U, MtI32, 0, true
	case v6types.StorageI16:
		if signed {
			return MemI16S, MtI32, 1, true
		}
		return MemI16U, MtI32, 1, true
	case v6types.StorageI32:
		return MemI32, MtI32, 2, true
	case v6types.StorageI64:
		return MemI64, MtI64, 3, true
	case v6types.StorageF32:
		return MemF32, MtF32, 2, true
	case v6types.StorageF64:
		return MemF64, MtF64, 3, true
	case v6types.StorageGCWord:
		return MemI32U, MtI64, 2, true
	default:
		return 0, MtNone, 0, false
	}
}

func (b *irBuilder) v6StructFieldLayout(typeIdx, fieldIdx uint32) (uint32, v6types.StorageKind, bool) {
	if int(typeIdx) >= len(b.gcTypeLayouts) {
		return 0, 0, false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompStruct {
		return 0, 0, false
	}
	layout := b.gcTypeLayouts[typeIdx]
	if int(fieldIdx) >= len(layout.FieldLayout) {
		return 0, 0, false
	}
	var off uint32 = v6types.ObjectHeaderSize
	for i := uint32(0); i <= fieldIdx; i++ {
		sk, ok := gcStorageToV6Storage(layout.FieldLayout[i].Storage)
		if !ok {
			return 0, 0, false
		}
		align := v6types.StorageAlign(sk)
		size := v6types.StorageSize(sk)
		off = (off + align - 1) &^ (align - 1)
		if i == fieldIdx {
			return off, sk, true
		}
		off += size
	}
	return 0, 0, false
}

func (b *irBuilder) v6ArrayElemLayout(typeIdx uint32) (v6types.StorageKind, bool) {
	if int(typeIdx) >= len(b.gcTypeLayouts) {
		return 0, false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompArray {
		return 0, false
	}
	layout := b.gcTypeLayouts[typeIdx]
	return gcStorageToV6Storage(layout.ElemLayout.Storage)
}

func (b *irBuilder) v6StructFieldIsI31(typeIdx, fieldIdx uint32) bool {
	if b.m == nil {
		return false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(st.Comp.Fields) {
		return false
	}
	return v6FieldIsI31(st.Comp.Fields[fieldIdx])
}

func (b *irBuilder) v6ArrayElemIsI31(typeIdx uint32) bool {
	if b.m == nil {
		return false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompArray {
		return false
	}
	return v6FieldIsI31(st.Comp.Array)
}

func (b *irBuilder) v6ConcreteCastType(heap int64, exactTarget bool) (typeIdx uint32, nonFinal bool, depth uint8, ok bool) {
	if b.m == nil || heap < 0 || heap > 4095 {
		return 0, false, 0, false
	}
	typeIdx = uint32(heap)
	st, sok := b.m.TypeSubType(typeIdx)
	if !sok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
		return 0, false, 0, false
	}
	if st.Final || exactTarget {
		return typeIdx, false, 0, true
	}
	cur := st
	curIdx := typeIdx
	d := 0
	for len(cur.Supers) > 0 && d < 16 {
		nextIdx := b.resolveRecTypeIdx(curIdx, cur.Supers[0])
		next, nok := b.m.TypeSubType(nextIdx)
		if !nok {
			return 0, false, 0, false
		}
		cur = next
		curIdx = nextIdx
		d++
	}
	if d >= 16 {
		return 0, false, 0, false
	}
	return typeIdx, true, uint8(d), true
}

func (b *irBuilder) lowerV6GCOp(r *wasm.Reader) error {
	sub, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	switch sub {
	case 0, 1: // struct.new, struct.new_default
		if !b.v6AllocMode {
			return ErrFallback
		}
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		if int(typeIdx) >= len(b.gcTypeLayouts) {
			return ErrFallback
		}
		lay := b.gcTypeLayouts[typeIdx]
		if lay.Type == nil || lay.Type.Comp.Kind != wasm.CompStruct || len(lay.FieldLayout) > 16 {
			return ErrFallback
		}
		nFields := len(lay.FieldLayout)
		var fieldOffs [16]uint32
		var fieldMem [16]uint8
		ptrFree := true
		var off uint32 = v6types.ObjectHeaderSize
		for fi := 0; fi < nFields; fi++ {
			sk, ok := gcStorageToV6Storage(lay.FieldLayout[fi].Storage)
			if !ok || sk == v6types.StorageV128 {
				return ErrFallback
			}
			if v6types.IsTracedRef(sk) {
				ptrFree = false
			}
			mk, _, _, ok := v6StorageToIRMem(sk, false)
			if !ok {
				return ErrFallback
			}
			if mk == MemI32U {
				mk = MemI32
			}
			align := v6types.StorageAlign(sk)
			sz := v6types.StorageSize(sk)
			off = (off + align - 1) &^ (align - 1)
			fieldOffs[fi] = off
			fieldMem[fi] = mk
			off += sz
		}
		objSize := (off + 7) &^ 7
		if objSize == 0 || objSize > 8192 || objSize > 4096 {
			return ErrFallback
		}
		var fieldVals [16]uint16
		if sub == 0 {
			for fi := nFields - 1; fi >= 0; fi-- {
				fv, err := b.popVal()
				if err != nil {
					return err
				}
				fieldVals[fi] = fv
			}
		}
		var allocSub uint8
		if sub == 1 {
			allocSub |= 1 // zeroFields
		}
		if ptrFree {
			allocSub |= 2 // ptrFree
		}
		refID, err := b.addNode(Node{
			Op: OpGCV6StructAlloc, Typ: MtI64, Sub: allocSub,
			Arg0: NoVal, Arg1: NoVal, Imm32: typeIdx, Imm64: uint64(objSize),
			IsGCRef: true,
		})
		if err != nil {
			return err
		}
		b.fn.HasGCAlloc = true
		b.memEpoch++
		b.gcEpoch++
		if sub == 0 && nFields > 0 {
			addr, err := b.addNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: refID, Arg1: NoVal})
			if err != nil {
				return err
			}
			for fi := 0; fi < nFields; fi++ {
				if _, err := b.addNode(Node{
					Op: OpGCV6StructSet, Typ: MtNone, Sub: fieldMem[fi],
					Arg0: addr, Arg1: fieldVals[fi], Imm32: fieldOffs[fi],
				}); err != nil {
					return err
				}
			}
		}
		b.pushVal(refID)
		return nil

	case 6, 7, 8: // array.new (6), array.new_default (7), array.new_fixed (8)
		// Lower small constant-length arrays (<= 16 elems, <= 256B, inline header)
		// in RailIR-GC so struct+small-array functions get full SSA LICM/GVN/BCE.
		// Large/dynamic arrays stay on Level 1 (dynamic inline nursery alloc & NEON).
		if !b.v6AllocMode {
			return ErrFallback
		}
		typeIdx, err := r.U32()
		if err != nil || int(typeIdx) >= len(b.gcTypeLayouts) {
			return ErrFallback
		}
		sk, ok := b.v6ArrayElemLayout(typeIdx)
		if !ok {
			return ErrFallback
		}
		memKind, _, _, ok := v6StorageToIRMem(sk, false)
		if !ok {
			return ErrFallback
		}
		elemSize := uint32(MemSizeBytes(memKind))
		if elemSize == 0 || elemSize > 8 {
			return ErrFallback
		}
		ptrFree := !v6types.IsTracedRef(sk)
		var allocSub uint8
		if ptrFree {
			allocSub |= 2
		}
		if sub == 8 { // array.new_fixed
			nElems, err := r.U32()
			if err != nil || nElems > 16 || len(b.valStack) < int(nElems) {
				return ErrFallback
			}
			objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
			if objSize > 256 {
				return ErrFallback
			}
			// Cold stub dispatches to gcArrayAllocDefault, so require defaultable element type.
			st, ok := b.m.TypeSubType(typeIdx)
			if !ok || st.Comp.Kind != wasm.CompArray {
				return ErrFallback
			}
			ef := st.Comp.Array.Storage()
			if !ef.Packed() && ef.Val().Kind() == wasm.ValRef && !ef.Val().Ref().Nullable() {
				return ErrFallback
			}
			var elems [16]uint16
			for i := int(nElems) - 1; i >= 0; i-- {
				v, err := b.popVal()
				if err != nil {
					return err
				}
				elems[i] = v
			}
			lenID, err := b.addConst(OpConstI32, MtI32, uint64(nElems))
			if err != nil {
				return err
			}
			b.memEpoch++
			b.memCacheLen = 0
			b.gcEpoch++
			b.fn.HasGCAlloc = true
			id, err := b.addNode(Node{
				Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: allocSub,
				Arg0: lenID, Arg1: NoVal,
				Imm32: typeIdx, Imm64: uint64(elemSize),
				IsGCRef: true,
			})
			if err != nil {
				return err
			}
			if nElems > 0 {
				addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: id, Arg1: NoVal}, false)
				if err != nil {
					return err
				}
				stKind := memKind
				if stKind == MemI32U {
					stKind = MemI32
				}
				for i := uint32(0); i < nElems; i++ {
					if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: stKind, Arg0: addr, Arg1: elems[i], Imm32: 8 + i*elemSize}); err != nil {
						return err
					}
				}
			}
			b.pushVal(id)
			return nil
		}
		// array.new (6) or array.new_default (7)
		lenVal, err := b.popVal()
		if err != nil {
			return err
		}
		// Allow any constant or dynamic length in RailIR: small (<= 16 elems,
		// <= 256B) arrays use the inline bump-alloc fast path in emitGCV6ArrayAlloc;
		// larger/dynamic arrays dispatch via the cold helper stub so functions that
		// allocate a buffer before a hot loop (e.g. i31-tagged-values) stay in RailIR!
		initVal := uint16(NoVal)
		if sub == 6 { // array.new
			iv, err := b.popVal()
			if err != nil {
				return err
			}
			if (b.fn.Nodes[iv].Typ).IsFPBank() {
				return ErrFallback
			}
			initVal = iv
			allocSub |= 4
		} else {
			allocSub |= 1 // zeroElems
		}
		b.memEpoch++
		b.memCacheLen = 0
		b.gcEpoch++
		b.fn.HasGCAlloc = true
		id, err := b.addNode(Node{
			Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: allocSub,
			Arg0: lenVal, Arg1: initVal,
			Imm32: typeIdx, Imm64: uint64(elemSize),
			IsGCRef: true,
		})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 2, 3, 4: // struct.get, struct.get_s, struct.get_u
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		fieldIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		off, sk, ok := b.v6StructFieldLayout(typeIdx, fieldIdx)
		if !ok {
			return ErrFallback
		}
		memKind, resMT, _, ok := v6StorageToIRMem(sk, sub == 3)
		if !ok || uint64(off)+uint64(MemSizeBytes(memKind&^MemFlagMask)) > 65536 {
			return ErrFallback
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		// Same-block store-to-load forwarding: if a preceding struct.set in
		// this block wrote (addr, off) with no intervening memory/call mutation,
		// forward the stored register value directly to eliminate memory stalls.
		if b.structFwdLen > 0 && b.structFwdBlk == b.curBlk && b.structFwdEpoch == b.memEpoch {
			for i := uint8(0); i < b.structFwdLen; i++ {
				if e := b.structFwd[i]; e.addr == addr && e.off == off && e.sk == sk {
					fwd := e.val
					switch sk {
					case v6types.StorageI8:
						if sub == 3 {
							fwd, err = b.addGVNNode(Node{Op: OpI32Extend8S, Typ: MtI32, Arg0: fwd, Arg1: NoVal}, false)
						} else {
							mask, mErr := b.addConst(OpConstI32, MtI32, 0xff)
							if mErr != nil {
								return mErr
							}
							fwd, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: fwd, Arg1: mask}, false)
						}
					case v6types.StorageI16:
						if sub == 3 {
							fwd, err = b.addGVNNode(Node{Op: OpI32Extend16S, Typ: MtI32, Arg0: fwd, Arg1: NoVal}, false)
						} else {
							mask, mErr := b.addConst(OpConstI32, MtI32, 0xffff)
							if mErr != nil {
								return mErr
							}
							fwd, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: fwd, Arg1: mask}, false)
						}
					}
					if err != nil {
						return err
					}
					b.pushVal(fwd)
					return nil
				}
			}
		}
		isConstField := false
		var fieldRK uint8
		if st, ok := b.m.TypeSubType(typeIdx); ok && st.Comp.Kind == wasm.CompStruct && int(fieldIdx) < len(st.Comp.Fields) {
			f := st.Comp.Fields[fieldIdx]
			isConstField = f.Mut() == wasm.Const
			if !f.Storage().Packed() {
				vt := f.Storage().Val()
				fieldRK = b.concreteHeapRefKind(typeIdx, vt)
				if fieldRK == 0 && vt.Kind() == wasm.ValRef && !vt.Ref().Nullable() {
					fieldRK = 3 // non-null funcref/abstract ref (elides null check in call_ref)
				}
			}
		}
		getSub := memKind
		if isConstField {
			getSub |= MemConstBaseFlag // immutable struct field: safe for LICM across stores/calls
		}
		id, err := b.addGVNNode(Node{Op: OpGCV6StructGet, Typ: resMT, Sub: getSub, Arg0: addr, Arg1: NoVal, Imm32: off, IsGCRef: v6types.IsTracedRef(sk), RefKind: fieldRK}, !isConstField)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 5: // struct.set (scalars and traced refs with inline SATB + card barrier)
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		fieldIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		off, sk, ok := b.v6StructFieldLayout(typeIdx, fieldIdx)
		if !ok {
			return ErrFallback
		}
		needsBarrier := v6types.IsTracedRef(sk) && !b.v6StructFieldIsI31(typeIdx, fieldIdx)
		memKind, _, _, ok := v6StorageToIRMem(sk, false)
		if !ok || uint64(off)+uint64(MemSizeBytes(memKind&^MemFlagMask)) > 65536 {
			return ErrFallback
		}
		if memKind == MemI32U {
			memKind = MemI32
		}
		if needsBarrier {
			memKind |= MemRefBarrierFlag
		}
		val, err := b.popVal()
		if err != nil {
			return err
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Arg0: addr, Arg1: val, Imm32: off}); err != nil {
			return err
		}
		if b.structFwdBlk != b.curBlk || b.structFwdEpoch != b.memEpoch {
			b.structFwdLen = 0
			b.structFwdBlk = b.curBlk
		} else {
			// Retain only entries for the exact same decoded struct addr so
			// aliasing through a different ref can never observe stale values.
			dst := uint8(0)
			for i := uint8(0); i < b.structFwdLen; i++ {
				if b.structFwd[i].addr == addr && b.structFwd[i].off != off {
					b.structFwd[dst] = b.structFwd[i]
					dst++
				}
			}
			b.structFwdLen = dst
		}
		if b.structFwdLen < uint8(len(b.structFwd)) {
			b.structFwd[b.structFwdLen] = irStructFieldFwd{addr: addr, val: val, off: off, sk: sk}
			b.structFwdLen++
		}
		b.memEpoch++
		b.structFwdEpoch = b.memEpoch
		return nil

	case 11, 12, 13: // array.get, array.get_s, array.get_u
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		sk, ok := b.v6ArrayElemLayout(typeIdx)
		if !ok {
			return ErrFallback
		}
		memKind, resMT, _, ok := v6StorageToIRMem(sk, sub == 12)
		if !ok {
			return ErrFallback
		}
		idx, err := b.popVal()
		if err != nil {
			return err
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		var arrLen uint16
		if rn := &b.fn.Nodes[ref]; rn.Op == OpGCV6ArrayAlloc && rn.Arg0 != NoVal && b.fn.Nodes[rn.Arg0].Op == OpConstI32 {
			arrLen = rn.Arg0
		} else {
			arrLen, err = b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: addr, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
		}
		if !(b.fn.Nodes[idx].Op == OpConstI32 && b.fn.Nodes[arrLen].Op == OpConstI32 && uint32(b.fn.Nodes[idx].Imm64) < uint32(b.fn.Nodes[arrLen].Imm64)) {
			if _, err := b.addGVNNode(Node{Op: OpGCV6BoundsCheck, Typ: MtNone, Arg0: idx, Arg1: arrLen}, false); err != nil {
				return err
			}
		}
		if idxNd := &b.fn.Nodes[idx]; idxNd.Op == OpConstI32 {
			elemSize := uint64(MemSizeBytes(memKind))
			off := 8 + uint64(uint32(idxNd.Imm64))*elemSize
			if off+elemSize <= 65536 {
				id, err := b.addNode(Node{Op: OpGCV6StructGet, Typ: resMT, Sub: memKind, Arg0: addr, Arg1: NoVal, Imm32: uint32(off), IsGCRef: v6types.IsTracedRef(sk)})
				if err != nil {
					return err
				}
				b.pushVal(id)
				return nil
			}
		}
		eight, err := b.addConst(OpConstI64, MtI64, 8)
		if err != nil {
			return err
		}
		payload, err := b.addGVNNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: addr, Arg1: eight}, false)
		if err != nil {
			return err
		}
		id, err := b.addNode(Node{Op: OpGCV6ArrayLoad, Typ: resMT, Sub: memKind, Arg0: payload, Arg1: idx, IsGCRef: v6types.IsTracedRef(sk)})
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 14: // array.set (scalars and traced refs with inline SATB + card barrier)
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		sk, ok := b.v6ArrayElemLayout(typeIdx)
		if !ok {
			return ErrFallback
		}
		needsBarrier := v6types.IsTracedRef(sk) && !b.v6ArrayElemIsI31(typeIdx)
		memKind, _, shift, ok := v6StorageToIRMem(sk, false)
		if !ok {
			return ErrFallback
		}
		if memKind == MemI32U {
			memKind = MemI32
		}
		if needsBarrier {
			memKind |= MemRefBarrierFlag
		}
		val, err := b.popVal()
		if err != nil {
			return err
		}
		idx, err := b.popVal()
		if err != nil {
			return err
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		var arrLen uint16
		if rn := &b.fn.Nodes[ref]; rn.Op == OpGCV6ArrayAlloc && rn.Arg0 != NoVal && b.fn.Nodes[rn.Arg0].Op == OpConstI32 {
			arrLen = rn.Arg0
		} else {
			arrLen, err = b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: addr, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
		}
		if !(b.fn.Nodes[idx].Op == OpConstI32 && b.fn.Nodes[arrLen].Op == OpConstI32 && uint32(b.fn.Nodes[idx].Imm64) < uint32(b.fn.Nodes[arrLen].Imm64)) {
			if _, err := b.addGVNNode(Node{Op: OpGCV6BoundsCheck, Typ: MtNone, Arg0: idx, Arg1: arrLen}, false); err != nil {
				return err
			}
		}
		if idxNd := &b.fn.Nodes[idx]; idxNd.Op == OpConstI32 {
			elemSize := uint64(MemSizeBytes(memKind &^ MemFlagMask))
			off := 8 + uint64(uint32(idxNd.Imm64))*elemSize
			if off+elemSize <= 65536 {
				if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Arg0: addr, Arg1: val, Imm32: uint32(off)}); err != nil {
					return err
				}
				b.memEpoch++
				return nil
			}
		}
		eight, err := b.addConst(OpConstI64, MtI64, 8)
		if err != nil {
			return err
		}
		payload, err := b.addGVNNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: addr, Arg1: eight}, false)
		if err != nil {
			return err
		}
		elemAddr, err := b.addGVNNode(Node{Op: OpGCV6ElemAddr, Typ: MtI64, Sub: shift, Arg0: payload, Arg1: idx}, false)
		if err != nil {
			return err
		}
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Arg0: elemAddr, Arg1: val, Imm32: 0}); err != nil {
			return err
		}
		b.memEpoch++
		return nil

	case 15: // array.len
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		if rn := &b.fn.Nodes[ref]; rn.Op == OpGCV6ArrayAlloc && rn.Arg0 != NoVal && b.fn.Nodes[rn.Arg0].Op == OpConstI32 {
			b.pushVal(rn.Arg0)
			return nil
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		id, err := b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: addr, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 20, 21: // ref.test, ref.test_null
		exactTarget, heap, err := r.RefHeapType()
		if err != nil {
			return ErrFallback
		}
		typeIdx, nonFinal, depth, ok := b.v6ConcreteCastType(heap, exactTarget)
		if !ok {
			return ErrFallback
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		var flags uint8
		if sub == 21 {
			flags |= 1
		}
		if nonFinal {
			flags |= 2 | (depth << 2)
		}
		if rk := b.fn.Nodes[ref].RefKind; rk == 1 || rk == 2 {
			flags |= 64 // skip i31/extern tag checks (statically concrete struct/array ref)
			if rk == 2 {
				flags |= 128 // skip null check (statically non-null)
			}
		} else if !nonFinal {
			if b.curBlk == b.nonI31Blk && ref == b.nonI31Val {
				flags |= 4 // skip i31 tag check (proven non-i31 on br_on_cast i31 fallthrough)
			}
			if b.moduleHasNoExternRef() {
				flags |= 8 // skip externref tag check (module cannot produce externrefs)
			}
		}
		id, err := b.addGVNNode(Node{Op: OpGCV6RefTest, Typ: MtI32, Sub: flags, Arg0: ref, Arg1: NoVal, Imm32: typeIdx}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 22, 23: // ref.cast, ref.cast_null
		exactTarget, heap, err := r.RefHeapType()
		if err != nil {
			return ErrFallback
		}
		typeIdx, nonFinal, depth, ok := b.v6ConcreteCastType(heap, exactTarget)
		if !ok {
			return ErrFallback
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		var flags uint8
		if sub == 23 {
			flags |= 1
		}
		if nonFinal {
			flags |= 2 | (depth << 2)
		}
		if rk := b.fn.Nodes[ref].RefKind; rk == 1 || rk == 2 {
			flags |= 64 // skip i31/extern tag checks (statically concrete struct/array ref)
			if rk == 2 {
				flags |= 128 // skip null check (statically non-null)
			}
		} else if !nonFinal {
			if b.curBlk == b.nonI31Blk && ref == b.nonI31Val {
				flags |= 4 // skip i31 tag check (proven non-i31 on br_on_cast i31 fallthrough)
			}
			if b.moduleHasNoExternRef() {
				flags |= 8 // skip externref tag check (module cannot produce externrefs)
			}
		}
		resRK := uint8(2)
		if sub == 23 {
			resRK = 1
		}
		expHdr := NoVal
		if !nonFinal {
			var errHdr error
			expHdr, errHdr = b.addGVNNode(Node{Op: OpGCV6TypeHeader, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Imm32: typeIdx}, false)
			if errHdr != nil {
				return errHdr
			}
		}
		id, err := b.addGVNNode(Node{Op: OpGCV6RefCast, Typ: MtI64, Sub: flags, Arg0: ref, Arg1: expHdr, Imm32: typeIdx, IsGCRef: true, RefKind: resRK}, false)
		if err != nil {
			return err
		}
		b.pushVal(id)
		return nil

	case 24, 25: // br_on_cast, br_on_cast_fail
		castFlags, err := r.Byte()
		if err != nil {
			return ErrFallback
		}
		label, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		_, heap1, err := r.RefHeapType()
		if err != nil {
			return ErrFallback
		}
		exact2, heap2, err := r.RefHeapType()
		if err != nil {
			return ErrFallback
		}
		isI31Target := !exact2 && heap2 == -20 // HeapI31 (0x6c)
		var typeIdx uint32
		var nonFinal bool
		var depth uint8
		if !isI31Target {
			var ok bool
			typeIdx, nonFinal, depth, ok = b.v6ConcreteCastType(heap2, exact2)
			if !ok {
				return ErrFallback
			}
		}
		tIdx := len(b.ctrl) - 1 - int(label)
		if tIdx < 0 {
			return ErrFallback
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		fr := &b.ctrl[tIdx]
		var v uint16 = NoVal
		var pVals [4]uint16
		var pSlice []uint16
		if fr.kind == 2 && fr.paramCount > 0 {
			if fr.paramCount != 1 {
				return ErrFallback
			}
			pVals[0] = ref
			pSlice = pVals[:1]
		} else if fr.kind != 2 && fr.resType != MtNone {
			v = ref
		}
		var cond uint16
		if isI31Target {
			// In Wago v6 cage ABI, i31 refs have bit 0 == 1 ((val << 1) | 1),
			// while null is 0 and all heap/extern refs have bit 0 == 0.
			one, err := b.addConst(OpConstI32, MtI32, 1)
			if err != nil {
				return err
			}
			cond, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ref, Arg1: one}, false)
			if err != nil {
				return err
			}
			if castFlags&0x02 != 0 {
				// Target is (ref null i31): null (0) also matches!
				isNull, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal}, false)
				if err != nil {
					return err
				}
				cond, err = b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: cond, Arg1: isNull}, false)
				if err != nil {
					return err
				}
			} else if sub == 24 && v != NoVal {
				// Taken branch of br_on_cast to non-null (ref i31): tag non-null
				// so downstream i31.get_s/u elides the redundant null check!
				nn, err := b.addNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Sub: 1, Arg0: ref, Arg1: NoVal, RefKind: 2})
				if err != nil {
					return err
				}
				v = nn
			}
		} else {
			var testFlags uint8
			if castFlags&0x02 != 0 {
				testFlags |= 1
			}
			if nonFinal {
				testFlags |= 2 | (depth << 2)
			}
			if rk := b.fn.Nodes[ref].RefKind; rk == 1 || rk == 2 {
				testFlags |= 64 // skip i31/extern tag checks (statically concrete struct/array ref)
				if rk == 2 {
					testFlags |= 128 // skip null check (statically non-null)
				}
			}
			if heap1 >= 0 {
				// Source heap type in br_on_cast is a concrete struct/array type:
				// value cannot be i31 or externref!
				testFlags |= 64
			}
			if castFlags&0x01 == 0 {
				testFlags |= 128 // source ref type is statically non-null
			}
			if !nonFinal && testFlags&(64|128) == (64|128) {
				// Fast decomposed check for statically non-null concrete ref -> final type:
				// GVN-shares OpGCV6Decode and the object HeaderWord load across chained
				// br_on_cast dispatches AND fuses OpI32Eq into CMP + B.EQ in TermBranch!
				addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
				if err != nil {
					return err
				}
				objHdr, err := b.addGVNNode(Node{Op: OpGCV6StructGet, Typ: MtI32, Sub: MemI32 | MemConstBaseFlag, Arg0: addr, Arg1: NoVal, Imm32: 0}, false)
				if err != nil {
					return err
				}
				expHdr, err := b.addGVNNode(Node{Op: OpGCV6TypeHeader, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Imm32: typeIdx}, false)
				if err != nil {
					return err
				}
				cond, err = b.addGVNNode(Node{Op: OpI32Eq, Typ: MtI32, Arg0: objHdr, Arg1: expHdr}, false)
				if err != nil {
					return err
				}
			} else {
				cond, err = b.addGVNNode(Node{Op: OpGCV6RefTest, Typ: MtI32, Sub: testFlags, Arg0: ref, Arg1: NoVal, Imm32: typeIdx}, false)
				if err != nil {
					return err
				}
			}
		}
		if sub == 25 {
			cond, err = b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: cond, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
		}
		fallBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		cur := b.curBlk
		b.fn.Blocks[cur].Term = TermBranch
		b.fn.Blocks[cur].TermCond = cond
		b.fn.Blocks[cur].Succ0 = fr.hdrBlk
		b.fn.Blocks[cur].Succ1 = fallBlk
		b.recordBranchWithParams(tIdx, cur, v, pSlice)
		b.addEdge(cur, fallBlk)
		b.carryCaches(cur, fallBlk)
		b.curBlk = fallBlk
		if isI31Target && sub == 24 {
			b.nonI31Blk = fallBlk
			b.nonI31Val = ref
		}
		b.pushVal(ref)
		return nil

	case 28: // ref.i31: zero-extended 32-bit ((uint32(v) << 1) | 1)
		v, err := b.popVal()
		if err != nil {
			return err
		}
		if vn := &b.fn.Nodes[v]; vn.Op == OpConstI32 {
			res, err := b.addConst(OpConstI64, MtI64, uint64((uint32(vn.Imm64)<<1)|1))
			if err != nil {
				return err
			}
			b.pushVal(res)
			return nil
		}
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return err
		}
		shl, err := b.addGVNNode(Node{Op: OpI32Shl, Typ: MtI32, Arg0: v, Arg1: one}, false)
		if err != nil {
			return err
		}
		tagged, err := b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: shl, Arg1: one}, false)
		if err != nil {
			return err
		}
		res, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: tagged, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		b.pushVal(res)
		return nil

	case 29, 30: // i31.get_s, i31.get_u
		v, err := b.popVal()
		if err != nil {
			return err
		}
		nv := v
		if b.fn.Nodes[v].RefKind != 2 {
			nv, err = b.addGVNNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: v, Arg1: NoVal}, false)
			if err != nil {
				return err
			}
		}
		w, err := b.addGVNNode(Node{Op: OpI32WrapI64, Typ: MtI32, Arg0: nv, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return err
		}
		op := OpI32ShrS
		if sub == 30 {
			op = OpI32ShrU
		}
		res, err := b.addGVNNode(Node{Op: op, Typ: MtI32, Arg0: w, Arg1: one}, false)
		if err != nil {
			return err
		}
		b.pushVal(res)
		return nil

	default:
		return ErrFallback
	}
}

func (b *irBuilder) closedWorldCallRefTargets(typeIdx uint32) ([]int, bool) {
	if b.m == nil || b.m.ImportedFuncCount() != 0 || len(b.m.Imports) != 0 || len(b.m.Tables) != 0 {
		return nil, false
	}
	canon, ok := b.cachedTypeKey(typeIdx)
	if !ok {
		return nil, false
	}
	var targets []int
	for i := range b.m.Code {
		if i >= len(b.m.FuncTypes) {
			return nil, false
		}
		ftIdx := b.m.FuncTypes[i].Index
		fc, ok := b.cachedTypeKey(ftIdx)
		if !ok {
			return nil, false
		}
		if fc == canon {
			targets = append(targets, i)
			if len(targets) > 2 {
				return nil, false
			}
		}
	}
	return targets, len(targets) > 0
}

func (b *irBuilder) moduleHasNoExternRef() bool {
	if b.noExternRefChecked {
		return b.noExternRef
	}
	b.noExternRefChecked = true
	if b.m == nil || len(b.m.Imports) != 0 {
		return false
	}
	isExtern := func(vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		ht := vt.Ref().Heap()
		if ht.Kind() != wasm.HeapAbs {
			return false
		}
		abs := ht.Abs()
		return abs == wasm.HeapExtern || abs == wasm.HeapNoExtern || abs == wasm.HeapAny
	}
	for _, exp := range b.m.Exports {
		if exp.Index.Kind == wasm.ExternFunc {
			fi := int(exp.Index.Index) - b.m.ImportedFuncCount()
			if ft, ok := b.m.LocalFuncType(fi); ok {
				for _, pt := range ft.Params {
					if isExtern(pt) {
						return false
					}
				}
			}
		}
	}
	var imm wasm.InstructionImmediate
	for i := range b.m.Code {
		r := wasm.NewReader(b.m.Code[i].BodyBytes)
		for r.Offset() < len(b.m.Code[i].BodyBytes) {
			op, err := r.Byte()
			if err != nil {
				return false
			}
			if op == 0xfb {
				peek := *r
				if sub, err := peek.U32(); err != nil || sub == 26 { // 0x1a = any.convert_extern
					return false
				}
			}
			if err := b.classifier.ClassifyInto(r, op, &imm); err != nil {
				return false
			}
		}
	}
	b.noExternRef = true
	return true
}

func (b *irBuilder) tryFoldQuietNaNSelect(valTrue, valFalse, cond uint16) (uint16, bool) {
	if cond == NoVal || valTrue == NoVal || valFalse == NoVal {
		return 0, false
	}
	cnd := &b.fn.Nodes[cond]
	var yID, qID uint16
	var isF64 bool
	switch cnd.Op {
	case OpF32Ne:
		if cnd.Arg0 != cnd.Arg1 || cnd.Arg0 != valFalse {
			return 0, false
		}
		yID, qID, isF64 = valFalse, valTrue, false
	case OpF32Eq:
		if cnd.Arg0 != cnd.Arg1 || cnd.Arg0 != valTrue {
			return 0, false
		}
		yID, qID, isF64 = valTrue, valFalse, false
	case OpF64Ne:
		if cnd.Arg0 != cnd.Arg1 || cnd.Arg0 != valFalse {
			return 0, false
		}
		yID, qID, isF64 = valFalse, valTrue, true
	case OpF64Eq:
		if cnd.Arg0 != cnd.Arg1 || cnd.Arg0 != valTrue {
			return 0, false
		}
		yID, qID, isF64 = valTrue, valFalse, true
	default:
		return 0, false
	}
	yn := &b.fn.Nodes[yID]
	if isF64 {
		switch yn.Op {
		case OpF64Nearest, OpF64Floor, OpF64Ceil, OpF64Trunc, OpF64Sqrt, OpF64Add, OpF64Sub, OpF64Mul, OpF64Div:
		default:
			return 0, false
		}
		qn := &b.fn.Nodes[qID]
		if qn.Op != OpF64ReinterpretI64 || qn.Arg0 == NoVal {
			return 0, false
		}
		orn := &b.fn.Nodes[qn.Arg0]
		if orn.Op != OpI64Or || orn.Arg0 == NoVal || orn.Arg1 == NoVal {
			return 0, false
		}
		var bitsID, maskID uint16
		if b.fn.Nodes[orn.Arg1].Op == OpConstI64 {
			bitsID, maskID = orn.Arg0, orn.Arg1
		} else if b.fn.Nodes[orn.Arg0].Op == OpConstI64 {
			bitsID, maskID = orn.Arg1, orn.Arg0
		} else {
			return 0, false
		}
		mask := b.fn.Nodes[maskID].Imm64
		if mask != 0x7FF8000000000000 && mask != 0x0008000000000000 {
			return 0, false
		}
		bn := &b.fn.Nodes[bitsID]
		if bn.Op == OpI64ReinterpretF64 && bn.Arg0 == yID {
			return yID, true
		}
		return 0, false
	}
	switch yn.Op {
	case OpF32Nearest, OpF32Floor, OpF32Ceil, OpF32Trunc, OpF32Sqrt, OpF32Add, OpF32Sub, OpF32Mul, OpF32Div:
	default:
		return 0, false
	}
	qn := &b.fn.Nodes[qID]
	if qn.Op != OpF32ReinterpretI32 || qn.Arg0 == NoVal {
		return 0, false
	}
	orn := &b.fn.Nodes[qn.Arg0]
	if orn.Op != OpI32Or || orn.Arg0 == NoVal || orn.Arg1 == NoVal {
		return 0, false
	}
	var bitsID, maskID uint16
	if b.fn.Nodes[orn.Arg1].Op == OpConstI32 {
		bitsID, maskID = orn.Arg0, orn.Arg1
	} else if b.fn.Nodes[orn.Arg0].Op == OpConstI32 {
		bitsID, maskID = orn.Arg1, orn.Arg0
	} else {
		return 0, false
	}
	mask := uint32(b.fn.Nodes[maskID].Imm64)
	if mask != 0x7FC00000 && mask != 0x00400000 {
		return 0, false
	}
	bn := &b.fn.Nodes[bitsID]
	if bn.Op == OpI32ReinterpretF32 && bn.Arg0 == yID {
		return yID, true
	}
	return 0, false
}
