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

	"github.com/wago-org/wago/internal/buildfeatures"
	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/abi"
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
	case gc.StorageI64, gc.StorageFuncRef, gc.StorageFuncRefNull:
		return v6types.StorageI64, true
	case gc.StorageV128:
		return v6types.StorageV128, true
	case gc.StorageRef, gc.StorageRefNull, gc.StorageExternRef, gc.StorageExternRefNull:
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
	pred   uint16
	val    uint16    // NoVal if void (used when resCount == 1)
	vals   [4]uint16 // used when resCount > 1
	defOff uint32    // offset in b.defPool (len = len(b.curDefs))
}

type irCtrlFrame struct {
	kind          uint8 // 0=func, 1=block, 2=loop, 3=if, 4=unreachable, 5=inline
	resType       MachineType
	resTypes      [4]MachineType
	resCount      uint8
	stackBase     int
	hdrBlk        uint16 // loop header (for loop) or merge block (for block/if/func)
	elseBlk       uint16 // for if
	hasElse       bool
	ifEntryDefOff uint32    // offset in b.defPool of curDefs snapshot at `if` entry
	loopPhis      []uint16  // phi indices (in fn.Phis) created at loop header
	paramPhis     [4]uint16 // phi indices (in fn.Phis) for parameterized loop inputs
	paramCount    uint8
	incoming      []irMergeIncoming
	gvnMark       int
	unreachable   bool
	hasCacheSnap  bool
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
	ft                   *wasm.CompType
	funcIdx              int
	selfGlobalIdx        int
	callerRegABI         bool
	selfTailHdr          uint16
	selfTailPhis         []uint16
	selfTailZeros        []uint16
	inTailInline         bool
	classifier           wasm.ModuleInstructionClassifier
	allowInline          bool
	regABIEnabled        bool
	inHotCaller          bool
	lowerCallDirect      func(globalIdx int, coldSite bool) error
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
	smallModule          bool
	pgoWeights           []uint64
	pgoMaxWeight         uint64
	pgoHot               bool
	nonNullParams        uint64
	nonI31Blk            uint16
	nonI31Val            uint16
	noExternRefChecked   bool
	noExternRef          bool
	noDataDropChecked    bool
	noDataDrop           bool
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
	gvn                  []irGVNEntry
	gvnUndo              []irGVNUndo
	defPool              []uint16     // current chunk for frame def snapshots (on TmpSlab)
	defChunks            [32][]uint16 // chunk table (no copy-growth on TmpSlab)
	defChunkCount        uint8
	defChunksExtra       [][]uint16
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
		imported := b.m.ImportedFuncCount()
		m := make(map[uint64]int32, 32)
		if len(b.immutableTable.PreparedTargets) > 0 {
			for local := range b.m.Code {
				if !BitMarked(b.immutableTable.PreparedTargets, local) {
					continue
				}
				declared, valid := b.m.FuncTypeIndex(uint32(imported + local))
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
					local := int(fIdx) - imported
					if local < 0 || local >= len(b.m.Code) {
						b.monoTableValid = false
						break
					}
					declared, ok := b.m.FuncTypeIndex(uint32(fIdx))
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

// findPGOHotIndirectTarget scans immutable local table 0's active element
// segments and returns a single dominant (slot, absFuncIdx) matching canon
// when its PGO weight accounts for >= 70% of all compatible table targets.
func (b *irBuilder) findPGOHotIndirectTarget(canon uint64) (uint32, int, bool) {
	if len(b.pgoWeights) == 0 || b.m == nil {
		return 0, 0, false
	}
	tt, ok := b.m.TableType(0)
	if !ok || tt.Limits.Min == 0 || tt.Limits.Min > 4096 {
		return 0, 0, false
	}
	slotMap := make(map[uint32]uint32)
	for _, elem := range b.m.Elements {
		if elem.Mode.Kind != wasm.ElemActive || elem.Mode.Table != 0 {
			continue
		}
		if elem.Kind.Kind != wasm.ElemFuncs || len(elem.Mode.Offset.Instrs) != 0 {
			return 0, 0, false
		}
		ob := elem.Mode.Offset.BodyBytes
		if len(ob) < 2 || ob[0] != 0x41 {
			return 0, 0, false
		}
		or := wasm.NewReader(ob[1:])
		off, err := or.I32()
		if err != nil {
			return 0, 0, false
		}
		endOp, err := or.Byte()
		if err != nil || endOp != 0x0b || or.Offset() != len(ob)-1 {
			return 0, 0, false
		}
		uoff := uint64(uint32(off))
		for j, fIdx := range elem.Kind.Funcs {
			s := uoff + uint64(j)
			if s < tt.Limits.Min {
				slotMap[uint32(s)] = uint32(fIdx)
			}
		}
	}
	var totalW, bestW uint64
	var bestSlot uint32
	bestAbs := -1
	bestDup := false
	for slot, fIdx := range slotMap {
		abs := int(fIdx)
		local := abs - b.importedFuncs
		if local < 0 || local >= len(b.pgoWeights) {
			continue
		}
		dt, okDT := b.m.FuncTypeIndex(fIdx)
		if !okDT {
			continue
		}
		tk, okTK := b.cachedTypeKey(dt.Index)
		if !okTK || tk != canon {
			continue
		}
		w := b.pgoWeights[local]
		totalW += w
		if w > bestW {
			bestW = w
			bestSlot = slot
			bestAbs = abs
			bestDup = false
		} else if w == bestW && w > 0 && abs == bestAbs {
			bestDup = true
		}
	}
	if bestAbs < 0 || bestW == 0 || bestDup || bestW*10 < totalW*7 {
		return 0, 0, false
	}
	return bestSlot, bestAbs, true
}

// resolveImmutableTableSlot resolves a constant slot index in immutable local
// table 0 to its absolute function index when all active table-0 segments have
// constant i32 offsets and plain function indices.
type immutableTableMatch struct {
	slot    uint32
	absFunc int
}

// resolveImmutableTableMatchingSlots returns all (slot, absFunc) entries in
// immutable local table 0 whose final initialized function matches canonical
// signature canon, up to maxMatches. Returns ok=false if table 0 has non-const
// active segments, exceeds 4096 slots, contains matching imported functions, or
// has 0 or >maxMatches matches.
func (b *irBuilder) resolveImmutableTableMatchingSlots(canon uint64, maxMatches int) (matches [3]immutableTableMatch, n int, ok bool) {
	if maxMatches > len(matches) {
		maxMatches = len(matches)
	}
	tt, tok := b.m.TableType(0)
	if !tok || tt.Limits.Addr64 || tt.Limits.Min == 0 || tt.Limits.Min > 4096 {
		return matches, 0, false
	}
	nSlots := int(tt.Limits.Min)
	mark := b.fn.TmpSlab.Mark()
	defer b.fn.TmpSlab.Rewind(mark)
	slots := SlabMakeNoZero[int32](b.fn.TmpSlab, nSlots)
	for i := range slots {
		slots[i] = -1
	}
	for _, elem := range b.m.Elements {
		if elem.Mode.Kind != wasm.ElemActive || elem.Mode.Table != 0 {
			continue
		}
		if elem.Kind.Kind != wasm.ElemFuncs || len(elem.Mode.Offset.Instrs) != 0 {
			return matches, 0, false
		}
		ob := elem.Mode.Offset.BodyBytes
		if len(ob) < 2 || ob[0] != 0x41 {
			return matches, 0, false
		}
		or := wasm.NewReader(ob[1:])
		off, err := or.I32()
		if err != nil {
			return matches, 0, false
		}
		endOp, err := or.Byte()
		if err != nil || endOp != 0x0b || or.Offset() != len(ob)-1 {
			return matches, 0, false
		}
		uoff := uint64(uint32(off))
		if uoff > uint64(nSlots) || uint64(len(elem.Kind.Funcs)) > uint64(nSlots)-uoff {
			return matches, 0, false
		}
		for k, fidx := range elem.Kind.Funcs {
			slots[int(uoff)+k] = int32(fidx)
		}
	}
	for s, fidx := range slots {
		if fidx < 0 {
			continue
		}
		dt, okDT := b.m.FuncTypeIndex(uint32(fidx))
		if !okDT {
			return matches, 0, false
		}
		tk, okTK := b.cachedTypeKey(dt.Index)
		if !okTK || tk != canon {
			continue
		}
		if int(fidx) < b.importedFuncs {
			return matches, 0, false
		}
		if n >= maxMatches {
			return matches, 0, false
		}
		matches[n] = immutableTableMatch{slot: uint32(s), absFunc: int(fidx)}
		n++
	}
	return matches, n, n > 0
}

func (b *irBuilder) resolveImmutableTableSlot(slot uint32) (int, bool) {
	tt, ok := b.m.TableType(0)
	if !ok || uint64(slot) >= tt.Limits.Min {
		return 0, false
	}
	found := false
	target := 0
	for _, elem := range b.m.Elements {
		if elem.Mode.Kind != wasm.ElemActive || elem.Mode.Table != 0 {
			continue
		}
		if elem.Kind.Kind != wasm.ElemFuncs || len(elem.Mode.Offset.Instrs) != 0 {
			return 0, false
		}
		ob := elem.Mode.Offset.BodyBytes
		if len(ob) < 2 || ob[0] != 0x41 {
			return 0, false
		}
		or := wasm.NewReader(ob[1:])
		off, err := or.I32()
		if err != nil {
			return 0, false
		}
		endOp, err := or.Byte()
		if err != nil || endOp != 0x0b || or.Offset() != len(ob)-1 {
			return 0, false
		}
		uoff := uint64(uint32(off))
		uslot := uint64(slot)
		if uslot >= uoff && uslot-uoff < uint64(len(elem.Kind.Funcs)) {
			found = true
			target = int(elem.Kind.Funcs[uslot-uoff])
		}
	}
	return target, found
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
	if n1.Op == OpConstI64 && n2.Op == OpConstI64 {
		s1, c1 := bits.Add64(n1.Imm64, uint64(off1), 0)
		e1, c1b := bits.Add64(s1, uint64(w1), 0)
		s2, c2 := bits.Add64(n2.Imm64, uint64(off2), 0)
		e2, c2b := bits.Add64(s2, uint64(w2), 0)
		if (c1 | c1b | c2 | c2b) == 0 {
			return e1 <= s2 || e2 <= s1
		}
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
	b.gvnUndo = SlabAppendOne(b.fn.TmpSlab, b.gvnUndo, irGVNUndo{slot: idx, prev: b.gvn[idx]})
	b.gvn[idx] = entry
}

func (b *irBuilder) gvnUnwind(mark int) {
	for len(b.gvnUndo) > mark {
		u := b.gvnUndo[len(b.gvnUndo)-1]
		b.gvnUndo = b.gvnUndo[:len(b.gvnUndo)-1]
		b.gvn[u.slot] = u.prev
	}
}

func (b *irBuilder) defSlice(off uint32) []uint16 {
	n := uint32(len(b.curDefs))
	if n == 0 {
		return nil
	}
	ci := int(off >> 20)
	lo := off & 0xFFFFF
	var chunk []uint16
	if ci < len(b.defChunks) {
		chunk = b.defChunks[ci]
	} else {
		chunk = b.defChunksExtra[ci-len(b.defChunks)]
	}
	return chunk[lo : lo+n]
}

func (b *irBuilder) snapDefsOff() uint32 {
	n := len(b.curDefs)
	if n == 0 {
		return 0
	}
	if b.defChunkCount == 0 || len(b.defPool)+n > cap(b.defPool) {
		chunkCap := max(1024, n*16)
		if chunkCap > 0x100000 {
			chunkCap = 0x100000
		}
		if chunkCap < n {
			chunkCap = n
		}
		b.defPool = SlabCap[uint16](b.fn.TmpSlab, chunkCap)
		if int(b.defChunkCount) < len(b.defChunks) {
			b.defChunks[b.defChunkCount] = b.defPool
			b.defChunkCount++
		} else {
			b.defChunksExtra = append(b.defChunksExtra, b.defPool)
		}
	}
	ci := int(b.defChunkCount) + len(b.defChunksExtra) - 1
	start := uint32(len(b.defPool))
	b.defPool = append(b.defPool, b.curDefs...)
	if ci < len(b.defChunks) {
		b.defChunks[ci] = b.defPool
	} else {
		b.defChunksExtra[ci-len(b.defChunks)] = b.defPool
	}
	return uint32(ci)<<20 | start
}

func (b *irBuilder) pushCtrl(fr irCtrlFrame) {
	if len(b.ctrl) < cap(b.ctrl) {
		b.ctrl = b.ctrl[:len(b.ctrl)+1]
		prev := &b.ctrl[len(b.ctrl)-1]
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
	nodes := SlabCap[uint16](b.fn.Slab, 8)
	b.fn.AppendBlock(Block{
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
	b.fn.Nodes = SlabAppendOne(b.fn.Slab, b.fn.Nodes, n)
	flags := OpFlagTable[n.Op]
	if n.Typ == MtF32 || n.Typ == MtF64 {
		flags |= FlagFloat
	}
	b.fn.OpFlags |= flags
	if n.Op == OpPhi {
		b.fn.Blocks[b.curBlk].Phis = SlabAppendOne(b.fn.Slab, b.fn.Blocks[b.curBlk].Phis, id)
	} else {
		b.fn.Blocks[b.curBlk].Nodes = SlabAppendOne(b.fn.Slab, b.fn.Blocks[b.curBlk].Nodes, id)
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
		if !rt.Nullable() {
			return 3
		}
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
		b.fn.PhiInputs = SlabAppendOne(b.fn.Slab, b.fn.PhiInputs, PhiInput{Pred: NoBlock, Val: NoVal})
	}
	phiIsGC := int(local) < len(b.localIsGCRef) && b.localIsGCRef[local]
	valID = uint16(len(b.fn.Nodes))
	b.fn.Nodes = SlabAppendOne(b.fn.Slab, b.fn.Nodes, Node{
		Op: OpPhi, Typ: typ, Arg0: uint16(phiIdx), Block: blk,
		IsGCRef: phiIsGC, PhysReg: RegNone, HomeSlot: NoSlot,
	})
	b.fn.Blocks[blk].Phis = SlabAppendOne(b.fn.Slab, b.fn.Blocks[blk].Phis, valID)
	b.fn.Phis = SlabAppendOne(b.fn.Slab, b.fn.Phis, PhiDesc{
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
		b.fn.PhiInputs = SlabAppendOne(b.fn.Slab, b.fn.PhiInputs, b.fn.PhiInputs[p.InStart+uint32(i)])
	}
	b.fn.PhiInputs = SlabAppendOne(b.fn.Slab, b.fn.PhiInputs, PhiInput{Pred: pred, Val: val})
	for i := p.InCount + 1; i < newCap; i++ {
		b.fn.PhiInputs = SlabAppendOne(b.fn.Slab, b.fn.PhiInputs, PhiInput{Pred: NoBlock, Val: NoVal})
	}
	p.InStart = newStart
	p.InCount++
	p.InCap = newCap
}

func (b *irBuilder) addEdge(pred, succ uint16) {
	b.fn.Blocks[succ].Preds = SlabAppendOne(b.fn.Slab, b.fn.Blocks[succ].Preds, pred)
}

func (b *irBuilder) pushVal(v uint16) { b.valStack = SlabAppendOne(b.fn.TmpSlab, b.valStack, v) }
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
	b.recordBranchWithDefs(targetIdx, predBlk, branchVal, paramVals, ^uint32(0))
}

func (b *irBuilder) recordBranchWithDefs(targetIdx int, predBlk uint16, branchVal uint16, paramVals []uint16, sharedDefOff uint32) {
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
	defOff := sharedDefOff
	if defOff == ^uint32(0) {
		defOff = b.snapDefsOff()
	}
	inc := irMergeIncoming{
		pred:   predBlk,
		val:    branchVal,
		defOff: defOff,
	}
	if fr.resCount > 1 && len(paramVals) >= int(fr.resCount) {
		copy(inc.vals[:fr.resCount], paramVals[:fr.resCount])
	}
	fr.incoming = SlabAppendOne(b.fn.TmpSlab, fr.incoming, inc)
}

// scanLoopWrittenLocals finds all local indices modified inside a loop body.
func (b *irBuilder) scanLoopWrittenLocals(r *wasm.Reader, dst []uint16) ([]uint16, bool) {
	peek := *r
	depth := 0
	var seen [MaxLocals]bool
	written := dst[:0]
	var imm wasm.InstructionImmediate
	for peek.HasNext() {
		op, err := peek.Byte()
		if err != nil {
			return nil, false
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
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
	return (*irBuilder)(nil).build(cfg)
}

func (*irBuilder) build(cfg *BuildConfig) (*Func, error) {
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
	smallModule := cfg.SmallModule
	reuse := cfg.Reuse

	if len(localTypes) > MaxLocals || len(ft.Results) > 4 {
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
	var resTypes [4]MachineType
	numResults := uint8(len(ft.Results))
	for i, rt := range ft.Results {
		mt := MachineTypeOf(rt)
		if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
			return nil, ErrFallback
		}
		resTypes[i] = mt
	}
	if numResults == 1 {
		resType = resTypes[0]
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
	irf.ResultTypes = resTypes
	irf.NumResults = numResults
	if m != nil {
		if mt0, ok := m.MemoryType(0); ok && mt0.Limits.Addr64 {
			irf.MemAddr64 = true
		}
	}

	maybeCollectTinyGo(len(body))
	a := irf.Slab
	estNodes := max(64, len(body)/4+64)
	if estNodes > MaxNodes {
		estNodes = MaxNodes
	}
	estBlocks := max(16, len(body)/24+8)
	if estBlocks > MaxBlocks {
		estBlocks = MaxBlocks
	}
	irf.Nodes = nil
	if len(body) >= 1024 || a.HasCore() {
		if blocks, nodes, phis, phiInputs, extraArgs, ok := a.CoreSlices(); ok {
			irf.Blocks = blocks
			irf.Nodes = nodes
			irf.Phis = phis
			irf.PhiInputs = phiInputs
			irf.ExtraArgs = extraArgs
		}
	}
	if irf.Nodes == nil {
		if a != nil && a.arena != nil {
			irf.Blocks = SlabCap[Block](a, estBlocks)
		} else if cap(irf.Blocks) < estBlocks {
			growCap := max(estBlocks, cap(irf.Blocks)*2)
			if growCap > MaxBlocks {
				growCap = MaxBlocks
			}
			irf.Blocks = make([]Block, 0, growCap)
		}
		irf.Nodes = SlabCap[Node](a, estNodes)
		irf.Phis = SlabCap[PhiDesc](a, max(16, estNodes/8))
		irf.PhiInputs = SlabCap[PhiInput](a, max(32, estNodes/4))
		irf.ExtraArgs = SlabCap[uint16](a, max(16, estNodes/16))
	}
	irf.TableTargets = SlabCap[uint16](a, 32)
	irf.RPO = SlabCap[uint16](a, max(16, estNodes/8))
	irf.CallSites = SlabCap[CallSitePos](a, 32)
	buildMark := irf.TmpSlab.Mark()
	defer irf.TmpSlab.Rewind(buildMark)
	irf.RACurDefs = SlabMake[uint16](irf.TmpSlab, len(localTypes))
	irf.RAValStack = SlabCap[uint16](irf.TmpSlab, 128)
	irf.raGVNUndo = SlabCap[irGVNUndo](irf.TmpSlab, 256)
	irf.RADefPool = nil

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
		ft:                   ft,
		funcIdx:              funcIdx,
		selfGlobalIdx:        m.ImportedFuncCount() + funcIdx,
		callerRegABI:         regABIEnabled && (SigFitsRegABI(target, ft) || (v6GCMode && !v6NoRefRegABI && SigFitsV6RefRegABI(target, ft))),
		selfTailHdr:          NoBlock,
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
		noExternRefChecked:   cfg.ModuleNoExternRef != 0,
		noExternRef:          cfg.ModuleNoExternRef == 2,
		LazyCompile:          lazyCompile,
		smallModule:          smallModule,
		pgoWeights:           cfg.PGOWeights,
		pgoMaxWeight:         cfg.PGOMaxWeight,
		pgoHot:               len(cfg.PGOWeights) > 0 && cfg.PGOMaxWeight > 0 && funcIdx >= 0 && funcIdx < len(cfg.PGOWeights) && cfg.PGOWeights[funcIdx]*20 >= cfg.PGOMaxWeight,
		importedFuncs:        m.ImportedFuncCount(),
		localTypes:           localTypes,
		curDefs:              irf.RACurDefs,
		valStack:             irf.RAValStack,
		ctrl:                 irf.raCtrl[:0],
		gvn:                  SlabMakeNoZero[irGVNEntry](irf.TmpSlab, 1024),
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
	b.lowerCallDirect = b.lowerCall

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
		b.localIsGCRef = SlabMake[bool](irf.TmpSlab, len(localTypes))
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
			id, err := coldBuildHook(b, coldBuildConstV128Zero, nil)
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

	if cfg.HasTailCall && b.bodyHasSelfTailCall(body) {
		b.selfTailZeros = SlabMake[uint16](irf.TmpSlab, len(localTypes))
		copy(b.selfTailZeros, b.curDefs)
		hdrBlk, err := b.newBlock(1)
		if err != nil {
			return nil, err
		}
		entryBlk := b.curBlk
		b.fn.Blocks[entryBlk].Term = TermJump
		b.fn.Blocks[entryBlk].Succ0 = hdrBlk
		b.fn.Blocks[hdrBlk].Preds = SlabAppendOne(irf.Slab, b.fn.Blocks[hdrBlk].Preds, entryBlk)
		b.fn.Blocks[hdrBlk].IsLoopHdr = true
		b.selfTailHdr = hdrBlk
		b.selfTailPhis = SlabMake[uint16](irf.TmpSlab, len(localTypes))
		b.curBlk = hdrBlk
		b.LoopDepth = 1
		b.fn.HasAnyLoop = true
		for i := 0; i < len(localTypes); i++ {
			pi, vid, err := b.createPhi(hdrBlk, uint16(i), localTypes[i], 4)
			if err != nil {
				return nil, err
			}
			b.appendPhiInput(pi, entryBlk, b.curDefs[i])
			b.selfTailPhis[i] = uint16(pi)
			b.curDefs[i] = vid
		}
	}

	// Push function frame (targets exitBlk).
	b.pushCtrl(irCtrlFrame{
		kind:      0,
		resType:   resType,
		resTypes:  resTypes,
		resCount:  numResults,
		stackBase: 0,
		hdrBlk:    exitBlk,
	})

	r := wasm.NewReader(body)
	if err := b.lowerStream(r, false); err != nil {
		return nil, err
	}
	if b.selfTailHdr != NoBlock {
		b.fn.Blocks[b.selfTailHdr].IsLoopHdr = len(b.fn.Blocks[b.selfTailHdr].Preds) > 1
	}
	b.propagateGCRefFlags()
	irf.RACurDefs = nil
	irf.RAValStack = nil
	irf.raGVNUndo = nil
	irf.RADefPool = nil
	irf.TmpSlab.ReclaimIfLarge(slabReclaimThreshold)
	irf.ComputeRPO()
	succeeded = true
	return irf, nil
}

func (b *irBuilder) decodeLoopBlockType(r *wasm.Reader) (params [4]MachineType, nParams uint8, resTypes [4]MachineType, nResults uint8, err error) {
	if b.v6GCMode {
		if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
			if _, err := r.Byte(); err != nil {
				return params, 0, resTypes, 0, ErrFallback
			}
			if exact, ok := r.Peek(); ok && exact == 0x62 {
				if _, err := r.Byte(); err != nil {
					return params, 0, resTypes, 0, ErrFallback
				}
				if _, err := r.U32(); err != nil {
					return params, 0, resTypes, 0, ErrFallback
				}
			} else if _, err := r.I64(); err != nil {
				return params, 0, resTypes, 0, ErrFallback
			}
			resTypes[0] = MtI64
			return params, 0, resTypes, 1, nil
		}
	}
	bt, err := r.I64()
	if err != nil {
		return params, 0, resTypes, 0, ErrFallback
	}
	switch bt {
	case -0x40: // void (0x40)
		return params, 0, resTypes, 0, nil
	case -1: // i32 (0x7f)
		resTypes[0] = MtI32
		return params, 0, resTypes, 1, nil
	case -2: // i64 (0x7e)
		resTypes[0] = MtI64
		return params, 0, resTypes, 1, nil
	case -3: // f32 (0x7d)
		resTypes[0] = MtF32
		return params, 0, resTypes, 1, nil
	case -4: // f64 (0x7c)
		resTypes[0] = MtF64
		return params, 0, resTypes, 1, nil
	case -5: // v128 (0x7b)
		b.fn.HasV128 = true
		resTypes[0] = MtV128
		return params, 0, resTypes, 1, nil
	default:
		if b.v6GCMode && bt >= -22 && bt <= -16 {
			resTypes[0] = MtI64
			return params, 0, resTypes, 1, nil
		}
		if bt >= 0 {
			ft, ok := b.m.TypeFunc(uint32(bt))
			if !ok || len(ft.Params) > len(params) || len(ft.Results) > len(resTypes) {
				return params, 0, resTypes, 0, ErrFallback
			}
			for i, pt := range ft.Params {
				t := MachineTypeOf(pt)
				if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 && t != MtV128 {
					return params, 0, resTypes, 0, ErrFallback
				}
				if t == MtV128 {
					b.fn.HasV128 = true
				}
				params[i] = t
			}
			nParams = uint8(len(ft.Params))
			for i, rt := range ft.Results {
				t := MachineTypeOf(rt)
				if t != MtI32 && t != MtI64 && t != MtF32 && t != MtF64 && t != MtV128 {
					return params, 0, resTypes, 0, ErrFallback
				}
				if t == MtV128 {
					b.fn.HasV128 = true
				}
				resTypes[i] = t
			}
			nResults = uint8(len(ft.Results))
			return params, nParams, resTypes, nResults, nil
		}
		return params, 0, resTypes, 0, ErrFallback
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
			_, nParams, resTypes, nRes, err := b.decodeLoopBlockType(r)
			if err != nil {
				return err
			}
			if len(b.valStack) < int(nParams) {
				return ErrFallback
			}
			mergeBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			rt := MtNone
			if nRes > 0 {
				rt = resTypes[0]
			}
			b.pushCtrl(irCtrlFrame{
				kind: 1, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: len(b.valStack) - int(nParams), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
			})

		case 0x03: // loop
			paramTypes, nParams, resTypes, nRes, err := b.decodeLoopBlockType(r)
			if err != nil {
				return err
			}
			rt := MtNone
			if nRes > 0 {
				rt = resTypes[0]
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
			var writtenBuf [MaxLocals]uint16
			written, ok := b.scanLoopWrittenLocals(r, writtenBuf[:0])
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
			loopPhis := SlabCap[uint16](b.fn.TmpSlab, len(written))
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
				kind: 2, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: stackBase,
				hdrBlk: hdrBlk, loopPhis: loopPhis, paramPhis: paramPhis, paramCount: nParams,
				gvnMark: len(b.gvnUndo),
			})

		case 0x04: // if
			_, nParams, resTypes, nRes, err := b.decodeLoopBlockType(r)
			if err != nil {
				return err
			}
			rt := MtNone
			if nRes > 0 {
				rt = resTypes[0]
			}
			cond, err := b.popVal()
			if err != nil {
				return err
			}
			if len(b.valStack) < int(nParams) {
				return ErrFallback
			}
			// Build-time constant folding for `if (const)`: skip dead arm without
			// emitting blocks, nodes, or inlining calls inside dead code.
			if nParams == 0 {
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
							kind: 1, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
						})
						break
					}
					mergeBlk, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					b.pushCtrl(irCtrlFrame{
						kind: 6, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: len(b.valStack), hdrBlk: mergeBlk, gvnMark: len(b.gvnUndo),
					})
					break
				}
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

			entryDefOff := b.snapDefsOff()
			hasSnap := b.pushIfCacheSnap(entryBlk)
			stackBase := len(b.valStack) - int(nParams)
			var ifParams [4]uint16
			for j := uint8(0); j < nParams; j++ {
				ifParams[j] = b.valStack[stackBase+int(j)]
			}
			b.pushCtrl(irCtrlFrame{
				kind: 3, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: stackBase,
				hdrBlk: mergeBlk, elseBlk: elseBlk, ifEntryDefOff: entryDefOff, gvnMark: len(b.gvnUndo),
				paramPhis: ifParams, paramCount: nParams,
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
			var pVals [4]uint16
			var pSlice []uint16
			if fr.resCount > 1 {
				rN := int(fr.resCount)
				if len(b.valStack) < rN {
					return ErrFallback
				}
				base := len(b.valStack) - rN
				copy(pVals[:rN], b.valStack[base:])
				b.valStack = b.valStack[:base]
				pSlice = pVals[:rN]
			} else if fr.resType != MtNone {
				v, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermJump
			b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
			b.recordBranchWithParams(len(b.ctrl)-1, b.curBlk, v, pSlice)
			fr.hasElse = true
			b.gvnUnwind(fr.gvnMark)
			b.valStack = b.valStack[:fr.stackBase]
			for j := uint8(0); j < fr.paramCount; j++ {
				b.pushVal(fr.paramPhis[j])
			}
			if nLoc := len(b.curDefs); nLoc > 0 {
				copy(b.curDefs, b.defSlice(fr.ifEntryDefOff))
			}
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
			} else if fr.kind != 2 && fr.resCount > 1 {
				if len(b.valStack) < int(fr.resCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(fr.resCount)
				copy(pVals[:fr.resCount], b.valStack[base:])
				b.valStack = b.valStack[:base]
				pSlice = pVals[:fr.resCount]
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
			} else if fr.kind != 2 && fr.resCount > 1 {
				if len(b.valStack) < int(fr.resCount) {
					return ErrFallback
				}
				base := len(b.valStack) - int(fr.resCount)
				copy(pVals[:fr.resCount], b.valStack[base:]) // br_if peeks values for fallthrough!
				pSlice = pVals[:fr.resCount]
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
			if err != nil || cnt > 2048 {
				return ErrFallback
			}
			var labelsBuf [257]uint32
			var labels []uint32
			if cnt < uint32(len(labelsBuf)) {
				labels = labelsBuf[:cnt+1]
			} else {
				labels = SlabMake[uint32](b.fn.TmpSlab, int(cnt+1))
			}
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
			} else if defFr.kind != 2 && defFr.resCount > 1 {
				rN := int(defFr.resCount)
				if len(b.valStack) < rN {
					return ErrFallback
				}
				base := len(b.valStack) - rN
				copy(pVals[:rN], b.valStack[base:])
				b.valStack = b.valStack[:base]
				pSlice = pVals[:rN]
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
			// Deduplicate target frames and share a single curDefs snapshot across
			// all br_table targets: byte-dispatch tables often map 200+ entries to
			// the same default target, which otherwise duplicates Preds, PhiInputs,
			// fr.incoming, and curDefs snapshots hundreds of times.
			sharedDefOff := ^uint32(0)
			var seenSmall [8]uint64
			var seenBig []uint64
			if len(b.ctrl) > 512 {
				seenBig = SlabMake[uint64](b.fn.TmpSlab, (len(b.ctrl)+63)/64)
			}
			markSeen := func(ti int) bool {
				w := ti >> 6
				bit := uint64(1) << uint(ti&63)
				if seenBig != nil {
					if seenBig[w]&bit != 0 {
						return false
					}
					seenBig[w] |= bit
					return true
				}
				if seenSmall[w]&bit != 0 {
					return false
				}
				seenSmall[w] |= bit
				return true
			}
			for j := uint32(0); j < cnt; j++ {
				ti := len(b.ctrl) - 1 - int(labels[j])
				if ti < 0 {
					return ErrFallback
				}
				if b.ctrl[ti].kind == 2 && int(b.ctrl[ti].paramCount) != len(pSlice) {
					return ErrFallback
				}
				b.fn.TableTargets = SlabAppendOne(b.fn.Slab, b.fn.TableTargets, b.ctrl[ti].hdrBlk)
				if markSeen(ti) {
					if b.ctrl[ti].kind != 2 && sharedDefOff == ^uint32(0) {
						sharedDefOff = b.snapDefsOff()
					}
					b.recordBranchWithDefs(ti, cur, v, pSlice, sharedDefOff)
				}
			}
			if markSeen(defIdx) {
				if b.ctrl[defIdx].kind != 2 && sharedDefOff == ^uint32(0) {
					sharedDefOff = b.snapDefsOff()
				}
				b.recordBranchWithDefs(defIdx, cur, v, pSlice, sharedDefOff)
			}
			b.fn.Blocks[cur].Term = TermBrTable
			b.fn.OpFlags |= FlagBrTable
			b.fn.Blocks[cur].TermCond = cond
			b.fn.Blocks[cur].Succ0 = defFr.hdrBlk
			b.fn.Blocks[cur].TableStart = tStart
			b.fn.Blocks[cur].TableCount = cnt
			b.unreachable = true

		case 0x0f: // return
			if len(b.ctrl) > 0 && b.ctrl[0].kind == 5 {
				fr0 := &b.ctrl[0]
				if fr0.resCount > 1 {
					rN := int(fr0.resCount)
					if len(b.valStack) < rN {
						return ErrFallback
					}
					var retVals [4]uint16
					base := len(b.valStack) - rN
					copy(retVals[:rN], b.valStack[base:])
					b.valStack = b.valStack[:base]
					b.fn.Blocks[b.curBlk].Term = TermJump
					b.fn.Blocks[b.curBlk].Succ0 = fr0.hdrBlk
					b.recordBranchWithParams(0, b.curBlk, NoVal, retVals[:rN])
				} else {
					var v uint16 = NoVal
					if fr0.resType != MtNone {
						v, err = b.popVal()
						if err != nil {
							return err
						}
					}
					// Return inside an inlined callee: branch to the inline merge block!
					b.fn.Blocks[b.curBlk].Term = TermJump
					b.fn.Blocks[b.curBlk].Succ0 = fr0.hdrBlk
					b.recordBranchTo(0, b.curBlk, v)
				}
			} else if b.fn.NumResults > 1 {
				rN := int(b.fn.NumResults)
				if len(b.valStack) < rN || len(b.fn.ExtraArgs)+rN > 65535 {
					return ErrFallback
				}
				argStart := len(b.fn.ExtraArgs)
				b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

					b.fn.ExtraArgs, b.valStack[len(b.valStack)-rN:])
				b.valStack = b.valStack[:len(b.valStack)-rN]
				if _, err := b.addNode(Node{Op: OpReturn, Typ: MtNone, Arg0: uint16(argStart), Arg1: uint16(rN)}); err != nil {
					return err
				}
				b.fn.Blocks[b.curBlk].Term = TermReturn
				b.fn.Blocks[b.curBlk].TermCond = NoVal
			} else {
				var v uint16 = NoVal
				if b.fn.ResultType != MtNone {
					v, err = b.popVal()
					if err != nil {
						return err
					}
				}
				b.fn.Blocks[b.curBlk].Term = TermReturn
				b.fn.Blocks[b.curBlk].TermCond = v
			}
			b.unreachable = true

		case 0x08: // throw
			tag, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			tagType, ok := shared.TagType(b.m, tag)
			if !ok {
				return ErrFallback
			}
			var ft wasm.CompType
			if !b.m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > 8 {
				return ErrFallback
			}
			p := len(ft.Params)
			if len(b.valStack) < p || len(b.fn.ExtraArgs)+p > 65535 {
				return ErrFallback
			}
			for _, pt := range ft.Params {
				mt := MachineTypeOf(pt)
				if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
					return ErrFallback
				}
			}
			argStart := len(b.fn.ExtraArgs)
			b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

				b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
			b.valStack = b.valStack[:len(b.valStack)-p]
			if _, err := b.addNode(Node{Op: OpThrow, Typ: MtNone, Arg0: uint16(argStart), Arg1: uint16(p), Imm32: tag}); err != nil {
				return err
			}
			b.fn.HasThrow = true
			b.fn.Blocks[b.curBlk].Term = TermTrap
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

		case 0x12: // return_call
			idx, err := r.U32()
			if err != nil {
				return ErrFallback
			}
			if err := b.lowerReturnCall(int(idx)); err != nil {
				return err
			}

		case 0x14: // call_ref
			if _, err := coldBuildHook(b, coldBuildCallRef, r); err != nil {
				return err
			}

		case 0x15: // return_call_ref
			if _, err := coldBuildHook(b, coldBuildReturnCallRef, r); err != nil {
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
			if b.localTypes[x] == MtF64 {
				if folded, err := b.tryFoldNewtonSqrtIR(r, x); err != nil {
					return err
				} else if folded {
					break
				}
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
			effectivelyConst := !gt.Mutable ||
				(int(g) < len(b.globalInitOnlyWriter) &&
					(b.globalInitOnlyWriter[g] == -1 ||
						(b.globalInitOnlyWriter[g] >= 0 && b.funcIdx >= 0 && b.funcIdx != int(b.globalInitOnlyWriter[g]))))
			var sub uint8
			if effectivelyConst {
				sub = 1 // immutable global: never invalidated by calls or global.set
			}
			id, err := b.addGVNNode(Node{Op: OpGlobalGet, Typ: mt, Sub: sub, Imm32: g, IsGCRef: b.v6AllocMode && b.isTracedWasmRef(0, gt.Type), RefKind: b.concreteHeapRefKind(0, gt.Type)}, !effectivelyConst)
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
			var setSub uint8
			if b.v6GCMode {
				gt, ok := b.globalType(g)
				if !ok {
					return ErrFallback
				}
				if gt.Type.Kind() == wasm.ValRef {
					setSub = 2 // v6 GC global write barrier
				}
			}
			v, err := b.popVal()
			if err != nil {
				return err
			}
			b.globalEpoch++
			if _, err := b.addNode(Node{Op: OpGlobalSet, Typ: MtNone, Sub: setSub, Arg0: v, Imm32: g}); err != nil {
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

		case 0x25: // table.get
			if _, err := coldBuildHook(b, coldBuildTableGet, r); err != nil {
				return err
			}

		case 0x26: // table.set
			if _, err := coldBuildHook(b, coldBuildTableSet, r); err != nil {
				return err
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
			mt := MtI32
			if b.fn.MemAddr64 {
				mt = MtI64
			}
			// Fixed-size memory (min == max, non-shared): fold memory.size to a constant!
			if mt0, ok := b.m.MemoryType(0); ok && !mt0.Shared && mt0.Limits.HasMax && mt0.Limits.Max == mt0.Limits.Min {
				opConst := OpConstI32
				if mt == MtI64 {
					opConst = OpConstI64
				}
				id, err := b.addNode(Node{Op: opConst, Typ: mt, Imm64: mt0.Limits.Min})
				if err != nil {
					return err
				}
				b.pushVal(id)
				break
			}
			id, err := b.addNode(Node{Op: OpMemSize, Typ: mt})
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
			mt := MtI32
			if b.fn.MemAddr64 {
				mt = MtI64
			}
			id, err := b.addNode(Node{Op: OpMemGrow, Typ: mt, Arg0: delta, Arg1: NoVal})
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
				(vn.Op == OpGCV6RefCast && vn.Sub&1 == 0) ||
				vn.RefKind == 2 || vn.RefKind == 3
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
			} else if rk == 0 {
				rk = 3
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
			if _, err := coldBuildHook(b, coldBuildV6GCOp, r); err != nil {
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
			if fr.resCount > 1 {
				rN := int(fr.resCount)
				if len(b.valStack) < rN {
					return ErrFallback
				}
				var vals [4]uint16
				copy(vals[:rN], b.valStack[len(b.valStack)-rN:])
				b.valStack = b.valStack[:fr.stackBase]
				for j := 0; j < rN; j++ {
					b.pushVal(vals[j])
				}
				return nil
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
		if !b.unreachable {
			inc := irMergeIncoming{pred: b.curBlk, val: NoVal}
			if fr.resCount > 1 {
				rN := int(fr.resCount)
				if len(b.valStack) < rN {
					return ErrFallback
				}
				copy(inc.vals[:rN], b.valStack[len(b.valStack)-rN:])
			} else if fr.resType != MtNone {
				var err error
				inc.val, err = b.popVal()
				if err != nil {
					return err
				}
			}
			b.fn.Blocks[b.curBlk].Term = TermJump
			b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
			b.addEdge(b.curBlk, fr.hdrBlk)
			fr.incoming = SlabAppendOne(b.fn.TmpSlab, fr.incoming, inc)
		}
		b.valStack = b.valStack[:fr.stackBase]
		b.curBlk = fr.hdrBlk
		if len(fr.incoming) == 0 {
			b.unreachable = true
			return nil
		}
		b.unreachable = false
		if fr.resCount > 1 {
			rN := int(fr.resCount)
			for j := 0; j < rN; j++ {
				if len(fr.incoming) == 1 {
					b.pushVal(fr.incoming[0].vals[j])
				} else {
					first := fr.incoming[0].vals[j]
					same := true
					for k := 1; k < len(fr.incoming); k++ {
						if fr.incoming[k].vals[j] != first {
							same = false
							break
						}
					}
					if same {
						b.pushVal(first)
					} else {
						pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resTypes[j], uint16(len(fr.incoming)))
						if err != nil {
							return err
						}
						for _, inc := range fr.incoming {
							b.appendPhiInput(pi, inc.pred, inc.vals[j])
						}
						b.pushVal(vid)
					}
				}
			}
		} else if fr.resType != MtNone {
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
			if fr.resCount > 1 {
				rN := int(fr.resCount)
				if len(b.valStack) < rN || len(b.fn.ExtraArgs)+rN > 65535 {
					return ErrFallback
				}
				argStart := len(b.fn.ExtraArgs)
				b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

					b.fn.ExtraArgs, b.valStack[len(b.valStack)-rN:])
				b.valStack = b.valStack[:len(b.valStack)-rN]
				if _, err := b.addNode(Node{Op: OpReturn, Typ: MtNone, Arg0: uint16(argStart), Arg1: uint16(rN)}); err != nil {
					return err
				}
				b.fn.Blocks[b.curBlk].Term = TermReturn
				b.fn.Blocks[b.curBlk].TermCond = NoVal
			} else {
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
		}
		// Wire exitBlk if any `br 0` targeted function frame.
		if len(fr.incoming) > 0 {
			b.curBlk = fr.hdrBlk
			b.unreachable = false
			if fr.resCount > 1 {
				rN := int(fr.resCount)
				if len(b.fn.ExtraArgs)+rN > 65535 {
					return ErrFallback
				}
				var retVals [4]uint16
				for j := 0; j < rN; j++ {
					if len(fr.incoming) == 1 {
						retVals[j] = fr.incoming[0].vals[j]
					} else {
						pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resTypes[j], uint16(len(fr.incoming)))
						if err != nil {
							return err
						}
						for _, inc := range fr.incoming {
							b.appendPhiInput(pi, inc.pred, inc.vals[j])
						}
						retVals[j] = vid
					}
				}
				argStart := len(b.fn.ExtraArgs)
				b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

					b.fn.ExtraArgs, retVals[:rN])
				if _, err := b.addNode(Node{Op: OpReturn, Typ: MtNone, Arg0: uint16(argStart), Arg1: uint16(rN)}); err != nil {
					return err
				}
				b.fn.Blocks[fr.hdrBlk].Term = TermReturn
				b.fn.Blocks[fr.hdrBlk].TermCond = NoVal
			} else {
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
		if fr.resCount > 1 {
			rN := int(fr.resCount)
			if len(b.valStack) < rN {
				return ErrFallback
			}
			var vals [4]uint16
			copy(vals[:rN], b.valStack[len(b.valStack)-rN:])
			b.valStack = b.valStack[:fr.stackBase]
			for j := 0; j < rN; j++ {
				b.pushVal(vals[j])
			}
			return nil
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
		inc := irMergeIncoming{pred: fr.elseBlk, val: NoVal, defOff: fr.ifEntryDefOff}
		if fr.resCount > 1 {
			if fr.paramCount != fr.resCount {
				return ErrFallback
			}
			copy(inc.vals[:fr.resCount], fr.paramPhis[:fr.resCount])
		} else if fr.paramCount == 1 && fr.resType != MtNone {
			inc.val = fr.paramPhis[0]
		} else if fr.paramCount > 0 {
			return ErrFallback
		}
		b.fn.Blocks[fr.elseBlk].Term = TermJump
		b.fn.Blocks[fr.elseBlk].Succ0 = fr.hdrBlk
		b.addEdge(fr.elseBlk, fr.hdrBlk)
		fr.incoming = SlabAppendOne(b.fn.TmpSlab, fr.incoming, inc)
	}
	if !b.unreachable {
		inc := irMergeIncoming{pred: b.curBlk, val: NoVal, defOff: b.snapDefsOff()}
		if fr.resCount > 1 {
			rN := int(fr.resCount)
			if len(b.valStack) < rN {
				return ErrFallback
			}
			base := len(b.valStack) - rN
			copy(inc.vals[:rN], b.valStack[base:])
			b.valStack = b.valStack[:base]
		} else if fr.resType != MtNone {
			var err error
			inc.val, err = b.popVal()
			if err != nil {
				return err
			}
		}
		b.fn.Blocks[b.curBlk].Term = TermJump
		b.fn.Blocks[b.curBlk].Succ0 = fr.hdrBlk
		b.addEdge(b.curBlk, fr.hdrBlk)
		fr.incoming = SlabAppendOne(b.fn.TmpSlab, fr.incoming, inc)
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
		if nLoc := len(b.curDefs); nLoc > 0 {
			copy(b.curDefs, b.defSlice(fr.incoming[0].defOff))
		}
		if fr.resCount > 1 {
			for j := 0; j < int(fr.resCount); j++ {
				b.pushVal(fr.incoming[0].vals[j])
			}
		} else if fr.resType != MtNone {
			b.pushVal(fr.incoming[0].val)
		}
		return nil
	}
	if fr.kind == 3 && fr.hasCacheSnap {
		b.popIfCacheSnap()
	}

	// Merge locals: create Phi only for locals with differing incoming ValueIDs.
	nLoc := len(b.curDefs)
	if nLoc > 0 {
		d0 := b.defSlice(fr.incoming[0].defOff)
		for loc := 0; loc < nLoc; loc++ {
			first := d0[loc]
			same := true
			for k := 1; k < len(fr.incoming); k++ {
				if b.defSlice(fr.incoming[k].defOff)[loc] != first {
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
				b.appendPhiInput(pi, inc.pred, b.defSlice(inc.defOff)[loc])
			}
			b.curDefs[loc] = vid
		}
	}
	if fr.resCount > 1 {
		for j := 0; j < int(fr.resCount); j++ {
			first := fr.incoming[0].vals[j]
			same := true
			for k := 1; k < len(fr.incoming); k++ {
				if fr.incoming[k].vals[j] != first {
					same = false
					break
				}
			}
			if same {
				b.pushVal(first)
			} else {
				pi, vid, err := b.createPhi(fr.hdrBlk, 0xFFFF, fr.resTypes[j], uint16(len(fr.incoming)))
				if err != nil {
					return err
				}
				for _, inc := range fr.incoming {
					b.appendPhiInput(pi, inc.pred, inc.vals[j])
				}
				b.pushVal(vid)
			}
		}
	} else if fr.resType != MtNone {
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
	case 0x02, 0x03, 0x04: // nested block/loop/if
		_, _, resTypes, nRes, err := b.decodeLoopBlockType(r)
		if err != nil {
			return err
		}
		rt := MtNone
		if nRes > 0 {
			rt = resTypes[0]
		}
		b.pushCtrl(irCtrlFrame{kind: 4, resType: rt, resTypes: resTypes, resCount: nRes, stackBase: len(b.valStack), unreachable: true})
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
		for j := uint8(0); j < fr.paramCount; j++ {
			b.pushVal(fr.paramPhis[j])
		}
		if nLoc := len(b.curDefs); nLoc > 0 {
			copy(b.curDefs, b.defSlice(fr.ifEntryDefOff))
		}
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
	hasGCAlloc := false
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false, 0, 0
		}
		switch op {
		case 0x11: // call_indirect: allow in tiny loop helpers (<= 160B) when table 0 is immutable local
			if len(body) > 160 || !b.immutableTable.Local {
				return false, 0, 0
			}
			tidx, err := r.U32()
			if err != nil {
				return false, 0, 0
			}
			tblIdx, err := r.U32()
			if err != nil || tblIdx != 0 {
				return false, 0, 0
			}
			if cft, ok := b.m.TypeFunc(tidx); !ok || len(cft.Results) > 1 || (!SigFitsRegABI(b.target, cft) && (b.v6AllocMode || len(cft.Params) > 64)) {
				return false, 0, 0
			}
			calls++
			if calls > 2 {
				return false, 0, 0
			}
			continue
		case 0x14: // call_ref: allow in tiny closure/vtable wrappers (<= 160B) only when lowerCallRef can succeed
			if len(body) > 160 || !b.v6GCMode || !b.regABIEnabled || b.LazyCompile || !b.moduleOnlyInternalFuncRefs() {
				return false, 0, 0
			}
			tidx, err := r.U32()
			if err != nil {
				return false, 0, 0
			}
			if cft, ok := b.m.TypeFunc(tidx); !ok || len(cft.Results) > 1 || (!SigFitsRegABI(b.target, cft) && (b.v6NoRefRegABI || !SigFitsV6RefRegABI(b.target, cft))) {
				return false, 0, 0
			}
			calls++
			if calls > 2 {
				return false, 0, 0
			}
			continue
		case 0x12, 0x13, 0x15, 0xfe:
			return false, 0, 0
		case 0x3f: // memory.size: reject multi-memory memIdx != 0
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return false, 0, 0
			}
			continue
		case 0x40: // memory.grow: allow in tiny push/append helpers (treated as a call)
			if len(body) > 224 {
				return false, 0, 0
			}
			memIdx, err := r.U32()
			if err != nil || memIdx != 0 {
				return false, 0, 0
			}
			calls++
			if calls > 4 {
				return false, 0, 0
			}
			continue
		case 0xfc: // saturating truncs + memory.copy/fill on mem 0 only
			peek := *r
			sub, errSub := peek.U32()
			if errSub != nil {
				return false, 0, 0
			}
			if sub > 7 && sub != 10 && sub != 11 {
				return false, 0, 0
			}
			if sub == 10 {
				m0, e0 := peek.U32()
				m1, e1 := peek.U32()
				if e0 != nil || e1 != nil || m0 != 0 || m1 != 0 {
					return false, 0, 0
				}
			} else if sub == 11 {
				m0, e0 := peek.U32()
				if e0 != nil || m0 != 0 {
					return false, 0, 0
				}
			}
		case 0xfd: // reject unsupported v128 sub-ops or multi-memory SIMD loads/stores before poisoning caller
			peek := *r
			sub, errSub := peek.U32()
			if errSub != nil || sub > 275 || (sub >= 256 && buildfeatures.RelaxedSIMD == 0) {
				return false, 0, 0
			}
			if sub <= 11 || (sub >= 84 && sub <= 93) {
				if al, eAl := peek.U32(); eAl != nil || al >= 64 {
					return false, 0, 0
				}
			}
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
			// (struct.get, array.get, array.len, ref.test/cast, br_on_cast, i31),
			// or tiny allocating leaves (returned via negative loops=-1 sentinel).
			peek := *r
			sub, errSub := peek.U32()
			if errSub != nil {
				return false, 0, 0
			}
			switch sub {
			case 2, 3, 4, 5, 11, 12, 13, 14, 15, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30:
			case 16, 17:
				if len(body) > 96 {
					return false, 0, 0
				}
			case 0, 1:
				if !b.v6AllocMode || len(body) > 192 {
					return false, 0, 0
				}
				hasGCAlloc = true
			case 6, 7, 8:
				if !b.v6AllocMode || len(body) > 96 {
					return false, 0, 0
				}
				hasGCAlloc = true
			default:
				return false, 0, 0
			}
		case 0x03:
			loops++
			if loops > 3 || (loops > 1 && len(body) > 768) {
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
			fidx, err := r.U32()
			if err != nil {
				return false, 0, 0
			}
			if int(fidx) < b.importedFuncs {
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
		if op >= 0x28 && op <= 0x3e && imm.MemAlign >= 64 {
			return false, 0, 0
		}
	}
	if loops > 0 && calls > 0 {
		// Allow compact 1-loop helpers with 1..2 calls (e.g. bounds/helper calls)
		// to inline into enclosing loops at depth 0 (sentinel: loops = 100 + calls).
		if loops == 1 && calls <= 2 && len(body) <= 512 {
			return true, calls, 100 + calls
		}
		return false, 0, 0
	}
	if loops > 0 && coldTraps > 0 {
		if len(body) > 896 {
			return false, 0, 0
		}
		return true, 0, loops
	}
	if coldTraps > 0 && calls == 0 && loops == 0 {
		if len(body) > 1024 {
			return false, 0, 0
		}
		return true, -1, 0 // -1 = cold-trap-only leaf (no live calls)
	}
	if hasGCAlloc {
		if calls != 0 || loops != 0 {
			return false, 0, 0
		}
		return true, 0, -1 // -1 = pure allocating leaf (only inline into already-allocating callers)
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
	regABI := b.regABIEnabled && ok && (SigFitsRegABI(b.target, ft) || (b.v6GCMode && !b.v6NoRefRegABI && SigFitsV6RefRegABI(b.target, ft)))
	wrapperOK := b.target.Caps.SupportsWrapperCall && (SigFitsWrapperABI(ft) || (b.v6GCMode && SigFitsV6WrapperABI(ft)))
	if !ok || (!regABI && !wrapperOK) {
		return ErrFallback
	}
	// Zero-copy ValueID inlining for small acyclic local callees.
	// Leaf callees inline up to 512..640B in loops; callees with 1..2 calls
	// (e.g. fast-path check + cold panic/grow) use a tighter size cap so we
	// don't multiply call sites, code size, and compile time.
	// Reserve inlining budget for hot loops: cold top-level setup code (loopDepth == 0)
	// caps out at 2048..3072 inline nodes so it cannot starve hot inner loops later in
	// the same function (which get up to 10240 inline nodes).
	eagerFull := b.LazyCompile || b.smallModule || b.pgoHot || (b.inHotCaller && len(b.m.Code) >= 10000)
	// PGO-guided cold callee suppression: when a profile is active and a callee
	// was never executed (weight == 0), avoid inlining non-trivial bodies so cold
	// error/formatting/setup helpers don't bloat hot callers or compile time.
	pgoColdCallee := len(b.pgoWeights) > 0 && localIdx < len(b.pgoWeights) && b.pgoWeights[localIdx] == 0
	pgoHotCallee := len(b.pgoWeights) > 0 && b.pgoMaxWeight > 0 && localIdx < len(b.pgoWeights) && b.pgoWeights[localIdx]*20 >= b.pgoMaxWeight
	callerLen := len(b.m.Code[b.funcIdx].BodyBytes)
	maxInlineNodes := 3072
	if b.LoopDepth > 0 {
		if !eagerFull && len(b.m.Code) >= 512 && callerLen > 8192 {
			maxInlineNodes = 3072
		} else if callerLen > 8192 {
			maxInlineNodes = 4096
		} else if callerLen > 4096 {
			maxInlineNodes = 6144
		} else if len(b.m.Code) <= 512 || eagerFull {
			maxInlineNodes = 16384
		} else {
			maxInlineNodes = 10240
		}
	} else if !eagerFull && (callerLen > 16384 || len(b.m.Code) >= 32) {
		maxInlineNodes = 1024
	}
	maxInlineBlocks := MaxBlocks - 16
	if !b.v6GCMode && !eagerFull {
		maxInlineBlocks = 3072
		if len(b.m.Code) >= 512 && (b.LoopDepth == 0 || len(b.m.Code[b.funcIdx].BodyBytes) > 8192) {
			maxInlineBlocks = 512
		} else if len(b.m.Code) >= 64 && b.LoopDepth == 0 {
			maxInlineBlocks = 768
		}
	}
	tinyLeafInLoop := b.LoopDepth > 0 && len(b.m.Code[localIdx].BodyBytes) <= 96 && len(b.fn.Blocks) < 1536
	if len(ft.Results) <= 4 && b.inlineDepth < 6 && b.allowInline && b.inlineNodes < maxInlineNodes && len(b.fn.Nodes) < MaxNodes-512 && (len(b.fn.Blocks) < maxInlineBlocks || tinyLeafInLoop) {
		c := &b.m.Code[localIdx]
		isSelfRec := localIdx == b.funcIdx
		isRec := isSelfRec
		for d := 0; d < b.inlineDepth; d++ {
			if b.inliningStack[d] == localIdx {
				isRec = true
				break
			}
		}
		// 1-to-2 level self-recursion unrolling for compact recursive kernels (eliminates
		// 50-75% of recursive call frames in tree/DFS/quicksort/AST/Scheme/OCaml/C/Rust).
		allowSelfOnce := isSelfRec && (!b.v6GCMode || !b.v6AllocMode) &&
			(b.LoopDepth == 0 || (b.inlineDepth == 0 && (b.target.Arch != ArchARM64 || len(ft.Params) <= 3))) &&
			((b.inlineDepth == 0 && len(c.BodyBytes) <= 512 && len(b.fn.Nodes) < 3072 && (eagerFull || b.inHotCaller || b.LoopDepth > 0 || len(b.m.Code) <= 512)) ||
				(b.inlineDepth == 1 && !b.inTailInline && len(c.BodyBytes) <= 128 && len(b.fn.Nodes) < 1024 && (eagerFull || b.inHotCaller || len(b.m.Code) <= 256)))
		if allowSelfOnce {
			isRec = false
		}
		hasConstArg := false
		if b.LoopDepth == 0 && b.inlineDepth == 0 && eagerFull && !isRec && len(ft.Params) > 0 && len(b.valStack) >= len(ft.Params) && len(b.fn.Nodes) < 2048 {
			base := len(b.valStack) - len(ft.Params)
			for ai := 0; ai < len(ft.Params); ai++ {
				if av := b.valStack[base+ai]; av != NoVal && int(av) < len(b.fn.Nodes) && b.fn.Nodes[av].Op.IsConst() {
					hasConstArg = true
					break
				}
			}
		}
		maxInlineBytes := 256
		if b.inlineDepth >= 3 {
			maxInlineBytes = 96
		} else if allowSelfOnce {
			maxInlineBytes = 512
		} else if b.LoopDepth == 0 && !b.inHotCaller && !eagerFull && len(b.m.Code) >= 32 {
			if b.inlineDepth == 0 {
				maxInlineBytes = 64
			} else {
				maxInlineBytes = 0
			}
		} else if !regABI && b.LoopDepth > 0 && b.inlineDepth == 0 {
			maxInlineBytes = 2048
		} else if b.LoopDepth >= 2 {
			if len(b.m.Code) <= 256 || eagerFull {
				maxInlineBytes = 1536
			} else {
				maxInlineBytes = 640
			}
		} else if b.LoopDepth > 0 || b.inHotCaller {
			if len(b.m.Code) <= 256 || eagerFull {
				maxInlineBytes = 1280
			} else {
				maxInlineBytes = 512
			}
		} else if hasConstArg {
			maxInlineBytes = 1024
		}
		if pgoHotCallee && b.inlineDepth <= 1 && maxInlineBytes < 512 {
			maxInlineBytes = 512
		}
		if pgoColdCallee && len(c.BodyBytes) > 24 {
			maxInlineBytes = 0
		}
		if !isRec && len(c.BodyBytes) <= maxInlineBytes {
			var okInline bool
			var calleeCalls, calleeLoops int
			var calleeGCAlloc bool
			var calleeLoopAndCalls bool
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
				} else if st == 6 {
					calleeGCAlloc = true
				} else if st == 7 {
					calleeLoops = 1
					calleeCalls = 1
					calleeLoopAndCalls = true
				}
			} else {
				okInline, calleeCalls, calleeLoops = b.canInlineCallee(c.BodyBytes)
				if calleeLoops < 0 {
					calleeGCAlloc = true
					calleeLoops = 0
				} else if calleeLoops >= 100 {
					calleeLoopAndCalls = true
					calleeLoops = 1
				}
				if localIdx < len(b.inlineCache) {
					if !okInline {
						b.inlineCache[localIdx] = -1
					} else if calleeGCAlloc {
						b.inlineCache[localIdx] = 6
					} else if calleeLoopAndCalls {
						b.inlineCache[localIdx] = 7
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
			// Only inline a GC-allocating helper into a non-allocating caller when
			// it is a compact loop-body constructor (<= 128B) that escape analysis /
			// scalar replacement can eliminate without keeping HasGCAlloc set.
			if calleeGCAlloc && !b.fn.HasGCAlloc && !(b.LoopDepth > 0 && len(c.BodyBytes) <= 128) {
				okInline = false
			}
			allowThis := okInline && ((calleeCalls == 0 && calleeLoops == 0) ||
				(calleeLoopAndCalls && b.LoopDepth > 0 && b.inlineDepth == 0 && ((callerLen <= 2048 && len(c.BodyBytes) <= 192 && len(b.fn.Nodes) < 1024) || ((len(b.m.Code) <= 256 || eagerFull) && callerLen <= 4096 && len(c.BodyBytes) <= 512 && len(b.fn.Nodes) < 3072))) ||
				(!regABI && b.LoopDepth > 0 && b.inlineDepth == 0 && calleeCalls == 0 && len(c.BodyBytes) <= 2048) ||
				(allowSelfOnce && calleeLoops == 0 && ((b.inlineDepth == 0 && calleeCalls <= 4) || (b.inlineDepth == 1 && calleeCalls <= 2))) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && b.inlineDepth < 3 && (len(c.BodyBytes) <= 64 || (b.LoopDepth > 0 && len(c.BodyBytes) <= 256 && len(b.fn.Nodes) < 4096))) ||
				(calleeCalls < 0 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.LoopDepth > 0 && (len(c.BodyBytes) <= 512 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 1024 && len(b.fn.Nodes) < 4096))) || (b.inHotCaller && (len(c.BodyBytes) <= 256 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 768))))) ||
				(calleeLoops > 0 && calleeCalls == 0 && (b.inlineDepth == 0 || (b.inlineDepth == 1 && (len(b.m.Code) <= 256 || eagerFull) && len(b.fn.Nodes) < 3072 && len(c.BodyBytes) <= 384)) && ((b.LoopDepth > 0 && (len(c.BodyBytes) <= 256 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 1280 && len(b.fn.Nodes) < 4096))) || (b.inHotCaller && b.inlineDepth == 0 && (len(c.BodyBytes) <= 640 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 1024))) || (hasConstArg && len(c.BodyBytes) <= 1024) || len(c.BodyBytes) <= 160)) ||
				(calleeCalls > 0 && calleeCalls <= 2 && calleeLoops == 0 && (b.inlineDepth < 2 || (b.inlineDepth < 3 && len(c.BodyBytes) <= 96)) && (b.LoopDepth > 0 || b.inHotCaller) && (len(c.BodyBytes) <= 224 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 768))) ||
				(calleeCalls == 1 && calleeLoops == 0 && b.inlineDepth == 0 && b.LoopDepth >= 2 && (len(c.BodyBytes) <= 640 || ((len(b.m.Code) <= 256 || eagerFull) && len(c.BodyBytes) <= 1280))) ||
				(calleeCalls > 2 && calleeCalls <= 8 && calleeLoops == 0 && b.inlineDepth < 2 && ((b.LoopDepth > 0 && len(c.BodyBytes) <= 384) || (b.inHotCaller && len(c.BodyBytes) <= 192))))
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
						if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 && !(b.target.Caps.SupportsV128 && mt == MtV128) {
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
					var resTypes [4]MachineType
					resCount := uint8(len(ft.Results))
					for ri, rt := range ft.Results {
						mt := MachineTypeOf(rt)
						if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 && !(b.target.Caps.SupportsV128 && mt == MtV128) {
							typesOK = false
							break
						}
						resTypes[ri] = mt
					}
					if resCount == 1 {
						resT = resTypes[0]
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
							newLocalIsGCRef = SlabMake[bool](b.fn.TmpSlab, nLoc)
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
						newDefs := SlabMake[uint16](b.fn.TmpSlab, nLoc)
						for i := p - 1; i >= 0; i-- {
							v, _ := b.popVal()
							newDefs[i] = v
						}
						for i := p; i < nLoc; i++ {
							if lTypes[i] == MtV128 {
								z, err := coldBuildHook(b, coldBuildConstV128Zero, nil)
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
						ic := b.fn.raInlineCtrl[b.inlineDepth][:0]
						b.ctrl = ic
						b.pushCtrl(irCtrlFrame{
							kind:      5,
							resType:   resT,
							resTypes:  resTypes,
							resCount:  resCount,
							stackBase: len(b.valStack),
							hdrBlk:    inlineExitBlk,
							gvnMark:   len(b.gvnUndo),
						})
						nodesBefore := len(b.fn.Nodes)
						b.inliningStack[b.inlineDepth] = localIdx
						savedTailInline := b.inTailInline
						b.inTailInline = false
						b.inlineDepth++
						subR := wasm.NewReader(c.BodyBytes)
						err = b.lowerStream(subR, true)
						b.inlineDepth--
						b.inTailInline = savedTailInline
						if cap(b.ctrl) <= 256 {
							b.fn.raInlineCtrl[b.inlineDepth] = b.ctrl[:0]
						} else {
							b.fn.raInlineCtrl[b.inlineDepth] = nil
						}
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
	b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

		b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
	b.valStack = b.valStack[:len(b.valStack)-p]
	if !(localIdx >= 0 && localIdx < len(b.calleeClobbers) && b.calleeClobbers[localIdx].NoMemWrite) {
		b.memEpoch++
		b.memCacheLen = 0
	}
	b.globalEpoch++
	b.globalCacheLen = 0
	b.fn.HasAnyCall = true
	if len(ft.Results) > 4 {
		return ErrFallback
	}
	var resTypes [4]MachineType
	for i, rt := range ft.Results {
		mt := MachineTypeOf(rt)
		if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
			return ErrFallback
		}
		resTypes[i] = mt
	}
	resT := MtNone
	if len(ft.Results) >= 1 {
		resT = resTypes[0]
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
		IsGCRef: b.v6AllocMode && len(ft.Results) >= 1 && b.isTracedWasmRef(calleeOwnerTypeIdx, ft.Results[0]),
		RefKind: func() uint8 {
			if len(ft.Results) >= 1 {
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
	if len(ft.Results) >= 1 {
		b.pushVal(id)
		for j := 1; j < len(ft.Results); j++ {
			rid, err := b.addNode(Node{
				Op: OpResult, Typ: resTypes[j], Sub: uint8(j), Arg0: id, Arg1: NoVal,
				IsGCRef: b.v6AllocMode && b.isTracedWasmRef(calleeOwnerTypeIdx, ft.Results[j]),
				RefKind: b.concreteHeapRefKind(calleeOwnerTypeIdx, ft.Results[j]),
			})
			if err != nil {
				return err
			}
			b.pushVal(rid)
		}
	}
	return nil
}

func (b *irBuilder) bodyDirectlyTailCalls(body []byte, targetGlobal int) bool {
	r := wasm.NewReader(body)
	for {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x12 {
			idx, err := r.U32()
			if err != nil {
				return false
			}
			if int(idx) == targetGlobal {
				return true
			}
			continue
		}
		if err := b.classifier.SkipImmediate(r, op); err != nil {
			return false
		}
	}
}

func (b *irBuilder) bodyHasSelfTailCall(body []byte) bool {
	r := wasm.NewReader(body)
	checked := 0
	for {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if op == 0x12 {
			idx, err := r.U32()
			if err != nil {
				return false
			}
			if int(idx) == b.selfGlobalIdx {
				return true
			}
			if b.allowInline && checked < 8 {
				checked++
				li := int(idx) - b.importedFuncs
				if li >= 0 && li < len(b.m.Code) && len(b.m.Code[li].BodyBytes) <= 320 &&
					b.bodyDirectlyTailCalls(b.m.Code[li].BodyBytes, b.selfGlobalIdx) {
					return true
				}
			}
			continue
		}
		if err := b.classifier.SkipImmediate(r, op); err != nil {
			return false
		}
	}
}

func (b *irBuilder) canInlineTailCallee(body []byte) bool {
	if len(body) > 320 {
		return false
	}
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	calls := 0
	loops := 0
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x08, 0x11, 0x13, 0x14, 0x15, 0xfe:
			return false
		case 0x12:
			fidx, err := r.U32()
			if err != nil {
				return false
			}
			if int(fidx) == b.selfGlobalIdx && b.selfTailHdr != NoBlock {
				continue
			}
			li := int(fidx) - b.importedFuncs
			if li < 0 || li >= len(b.m.Code) {
				return false
			}
			tcft, ok := b.m.LocalFuncType(li)
			if !ok {
				return false
			}
			if b.callerRegABI {
				if len(tcft.Results) > 1 || (!SigFitsRegABI(b.target, tcft) && (!b.v6GCMode || b.v6NoRefRegABI || !SigFitsV6RefRegABI(b.target, tcft))) {
					return false
				}
			} else if len(tcft.Params) > abi.TailArgsSlots || len(tcft.Results) != len(b.ft.Results) {
				return false
			}
			continue
		case 0x0e:
			cnt, err := r.U32()
			if err != nil || cnt > 32 {
				return false
			}
			for j := uint32(0); j <= cnt; j++ {
				if _, err := r.U32(); err != nil {
					return false
				}
			}
			continue
		case 0xfb:
			if !b.v6GCMode {
				return false
			}
			peek := *r
			sub, errSub := peek.U32()
			if errSub != nil {
				return false
			}
			switch sub {
			case 2, 3, 4, 5, 11, 12, 13, 14, 15, 20, 21, 22, 23, 24, 25, 28, 29, 30:
			case 0, 1, 6, 7, 8:
				if !b.v6AllocMode || !b.fn.HasGCAlloc || len(body) > 128 {
					return false
				}
			default:
				return false
			}
		case 0x03:
			loops++
			if loops > 1 {
				return false
			}
			if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
				if _, err := r.Byte(); err != nil {
					return false
				}
				if _, _, err := r.RefHeapType(); err != nil {
					return false
				}
			} else if _, err := r.I64(); err != nil {
				return false
			}
			continue
		case 0x10:
			fidx, err := r.U32()
			if err != nil {
				return false
			}
			li := int(fidx) - b.importedFuncs
			if li < 0 || li >= len(b.m.Code) {
				return false
			}
			ccft, ok := b.m.LocalFuncType(li)
			if !ok {
				return false
			}
			regOK := b.regABIEnabled && (SigFitsRegABI(b.target, ccft) || (b.v6GCMode && !b.v6NoRefRegABI && SigFitsV6RefRegABI(b.target, ccft)))
			wrapOK := b.target.Caps.SupportsWrapperCall && (SigFitsWrapperABI(ccft) || (b.v6GCMode && SigFitsV6WrapperABI(ccft)))
			if !regOK && !wrapOK {
				return false
			}
			calls++
			if calls > 2 {
				return false
			}
			continue
		case 0x02, 0x04:
			if next, ok := r.Peek(); ok && (next == 0x63 || next == 0x64) {
				if _, err := r.Byte(); err != nil {
					return false
				}
				if _, _, err := r.RefHeapType(); err != nil {
					return false
				}
			} else if _, err := r.I64(); err != nil {
				return false
			}
			continue
		case 0x05, 0x0b, 0x00, 0x01, 0x0f, 0x1a, 0x1b:
			continue
		}
		if b.classifier.ClassifyInto(r, op, &imm) != nil {
			return false
		}
	}
	return true
}

func (b *irBuilder) lowerReturnCall(globalIdx int) error {
	if b.inlineDepth != 0 && !b.inTailInline {
		return ErrFallback
	}
	if b.selfTailHdr != NoBlock && globalIdx == b.selfGlobalIdx {
		np := len(b.ft.Params)
		if len(b.valStack) < np {
			return ErrFallback
		}
		base := len(b.valStack) - np
		for i := 0; i < np; i++ {
			b.appendPhiInput(int(b.selfTailPhis[i]), b.curBlk, b.valStack[base+i])
		}
		b.valStack = b.valStack[:base]
		for i := np; i < len(b.selfTailPhis); i++ {
			b.appendPhiInput(int(b.selfTailPhis[i]), b.curBlk, b.selfTailZeros[i])
		}
		b.fn.Blocks[b.selfTailHdr].Preds = SlabAppendOne(b.fn.Slab, b.fn.Blocks[b.selfTailHdr].Preds, b.curBlk)
		b.fn.Blocks[b.curBlk].Term = TermJump
		b.fn.Blocks[b.curBlk].Succ0 = b.selfTailHdr
		b.unreachable = true
		return nil
	}
	if globalIdx < b.importedFuncs {
		return ErrFallback
	}
	localIdx := globalIdx - b.importedFuncs
	cft, ok := b.m.LocalFuncType(localIdx)
	if !ok {
		return ErrFallback
	}
	// Inline compact non-self return_call callees in tail position (depth 0),
	// turning mutual tail recursion (f -> return_call g -> return_call f) into a
	// direct zero-call loop back to selfTailHdr and eliminating leaf tail calls!
	if b.inlineDepth == 0 && b.allowInline && localIdx != b.funcIdx && localIdx < len(b.m.Code) &&
		len(cft.Results) == len(b.ft.Results) && len(cft.Results) <= 4 &&
		len(b.fn.Nodes) < MaxNodes-512 && b.inlineNodes < 6144 {
		c := &b.m.Code[localIdx]
		if b.canInlineTailCallee(c.BodyBytes) {
			p := len(cft.Params)
			nLoc := p
			for _, lr := range c.Locals.Runs {
				nLoc += int(lr.Count)
			}
			if nLoc <= 48 && len(b.valStack) >= p {
				lTypes := SlabCap[MachineType](b.fn.TmpSlab, nLoc)
				typesOK := true
				for _, pt := range cft.Params {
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
				var resTypes [4]MachineType
				resCount := uint8(len(cft.Results))
				for ri, rt := range cft.Results {
					mt := MachineTypeOf(rt)
					if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
						typesOK = false
						break
					}
					resTypes[ri] = mt
				}
				if resCount == 1 {
					resT = resTypes[0]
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
						if localIdx < len(b.m.FuncTypes) {
							calleeOwnerTypeIdx = b.m.FuncTypes[localIdx].Index
						}
						newLocalIsGCRef = SlabMake[bool](b.fn.TmpSlab, nLoc)
						for i, pt := range cft.Params {
							newLocalIsGCRef[i] = b.isTracedWasmRef(calleeOwnerTypeIdx, pt)
						}
						li := len(cft.Params)
						for _, lr := range c.Locals.Runs {
							isGC := b.isTracedWasmRef(calleeOwnerTypeIdx, lr.Type)
							for k := uint32(0); k < lr.Count && li < nLoc; k++ {
								newLocalIsGCRef[li] = isGC
								li++
							}
						}
					}
					newDefs := SlabMake[uint16](b.fn.TmpSlab, nLoc)
					for i := p - 1; i >= 0; i-- {
						v, _ := b.popVal()
						newDefs[i] = v
					}
					for i := p; i < nLoc; i++ {
						if lTypes[i] == MtV128 {
							z, err := coldBuildHook(b, coldBuildConstV128Zero, nil)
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
					ic := b.fn.raInlineCtrl[0][:0]
					b.ctrl = ic
					b.pushCtrl(irCtrlFrame{
						kind:      5,
						resType:   resT,
						resTypes:  resTypes,
						resCount:  resCount,
						stackBase: len(b.valStack),
						hdrBlk:    inlineExitBlk,
						gvnMark:   len(b.gvnUndo),
					})
					nodesBefore := len(b.fn.Nodes)
					b.inliningStack[0] = localIdx
					b.inTailInline = true
					b.inlineDepth = 1
					subR := wasm.NewReader(c.BodyBytes)
					err = b.lowerStream(subR, true)
					b.inlineDepth = 0
					b.inTailInline = false
					if cap(b.ctrl) <= 256 {
						b.fn.raInlineCtrl[0] = b.ctrl[:0]
					} else {
						b.fn.raInlineCtrl[0] = nil
					}
					b.inlineNodes += len(b.fn.Nodes) - nodesBefore
					b.curDefs = savedDefs
					b.localTypes = savedTypes
					b.localIsGCRef = savedLocalIsGCRef
					b.ctrl = savedCtrl
					b.LoopDepth = savedLoopDepth
					if err != nil {
						return err
					}
					// If the tail-inlined callee can return normally, emit caller TermReturn.
					if !b.unreachable {
						if b.fn.NumResults > 1 {
							rN := int(b.fn.NumResults)
							if len(b.valStack) < rN || len(b.fn.ExtraArgs)+rN > 65535 {
								return ErrFallback
							}
							argStart := len(b.fn.ExtraArgs)
							b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

								b.fn.ExtraArgs, b.valStack[len(b.valStack)-rN:])
							b.valStack = b.valStack[:len(b.valStack)-rN]
							if _, err := b.addNode(Node{Op: OpReturn, Typ: MtNone, Arg0: uint16(argStart), Arg1: uint16(rN)}); err != nil {
								return err
							}
							b.fn.Blocks[b.curBlk].Term = TermReturn
							b.fn.Blocks[b.curBlk].TermCond = NoVal
						} else {
							var rv uint16 = NoVal
							if b.fn.ResultType != MtNone {
								rv, err = b.popVal()
								if err != nil {
									return err
								}
							}
							b.fn.Blocks[b.curBlk].Term = TermReturn
							b.fn.Blocks[b.curBlk].TermCond = rv
						}
						b.unreachable = true
					}
					return nil
				}
			}
		}
	}
	p := len(cft.Params)
	if len(b.valStack) < p || len(b.fn.ExtraArgs)+p > 65535 {
		return ErrFallback
	}
	for _, pt := range cft.Params {
		mt := MachineTypeOf(pt)
		if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
			return ErrFallback
		}
	}
	var sub uint8
	if b.callerRegABI {
		if len(cft.Results) > 1 {
			return ErrFallback
		}
		calleeRegABI := b.regABIEnabled && (SigFitsRegABI(b.target, cft) || (b.v6GCMode && !b.v6NoRefRegABI && SigFitsV6RefRegABI(b.target, cft)))
		if !calleeRegABI {
			return ErrFallback
		}
		sub = 0
	} else {
		if p > abi.TailArgsSlots || len(cft.Results) != len(b.ft.Results) {
			return ErrFallback
		}
		sub = 2
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

		b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
	b.valStack = b.valStack[:len(b.valStack)-p]
	if _, err := b.addNode(Node{Op: OpTailCall, Typ: MtNone, Sub: sub, Arg0: uint16(argStart), Arg1: uint16(p), Imm32: uint32(localIdx)}); err != nil {
		return err
	}
	b.fn.HasTailCall = true
	b.fn.Blocks[b.curBlk].Term = TermTailCall
	b.unreachable = true
	return nil
}

func TableTypeIsCompactRef(m *wasm.Module, tt wasm.TableType) bool {
	if tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
		if m == nil {
			return false
		}
		sub, ok := m.TypeSubType(tt.Ref.Heap().Type().Index)
		return ok && (sub.Comp.Kind == wasm.CompStruct || sub.Comp.Kind == wasm.CompArray)
	}
	if tt.Ref.Exact() {
		return wasm.EqualValType(wasm.RefVal(tt.Ref), wasm.ExternRef)
	}
	if tt.Ref.Heap().Kind() != wasm.HeapAbs {
		return false
	}
	switch tt.Ref.Heap().Abs() {
	case wasm.HeapExtern, wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone, wasm.HeapNoExtern, wasm.HeapExn, wasm.HeapNoExn:
		return true
	default:
		return false
	}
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
	if tableIdx != 0 || !b.immutableTable.Local {
		return ErrFallback
	}
	tt, ok := b.m.TableType(0)
	if !ok || (tt.Limits.Addr64 && b.target.Arch != ArchARM64 && b.target.Arch != ArchAMD64) {
		return ErrFallback
	}
	ft, ok := b.m.TypeFunc(typeIdx)
	if !ok || len(ft.Results) > 1 {
		return ErrFallback
	}
	if target, tok := b.m.TypeSubType(typeIdx); !tok || !target.Final {
		return ErrFallback
	}
	canon, ok := b.cachedTypeKey(typeIdx)
	if !ok {
		return ErrFallback
	}
	useRegABI := b.immutableTable.InternalEntries && SigFitsRegABI(b.target, ft)
	callSub := uint8(0)
	if !useRegABI {
		// Only use wrapper-ABI call_indirect (Sub == 3) when the signature itself
		// does not fit regABI (so T1 would also use wrapper ABI). When SigFitsRegABI
		// holds with !InternalEntries, T1's runtime regABI fork is faster than
		// forcing every indirect call through the stack wrapper.
		if SigFitsRegABI(b.target, ft) || b.v6AllocMode || len(ft.Params) > 64 {
			return ErrFallback
		}
		for _, pt := range ft.Params {
			mt := MachineTypeOf(pt)
			if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
				return ErrFallback
			}
		}
		callSub = 3
	}
	monoLocal := int64(-1)
	if useRegABI && (b.immutableTable.PreparedLocal || b.immutableTable.Local) {
		if target, tok := b.m.TypeSubType(typeIdx); tok && target.Final {
			if b.immutableTable.Typed && b.immutableTable.TypeKey == canon && b.immutableTable.MonomorphicTarget >= 0 {
				monoLocal = int64(b.immutableTable.MonomorphicTarget)
			} else if len(b.immutableTable.PreparedTargets) > 0 || (len(b.m.Tables) > 0 && b.m.Tables[0].Init == nil) {
				monoLocal = b.cachedMonoIndirectTarget(canon)
			}
		}
	}
	p := len(ft.Params)
	if len(b.valStack) < p+1 || len(b.fn.ExtraArgs)+p+1 > 65535 {
		return ErrFallback
	}
	idxVal, err := b.popVal()
	if err != nil {
		return err
	}
	// Devirtualize constant-index call_indirect against an immutable local table
	// directly to a static call (enabling inlining and eliminating table dispatch).
	if idxVal != NoVal && b.immutableTable.Local && len(b.m.Tables) > 0 && b.m.Tables[0].Init == nil {
		idxNd := &b.fn.Nodes[idxVal]
		if (idxNd.Op == OpConstI32 && !tt.Limits.Addr64) || (idxNd.Op == OpConstI64 && tt.Limits.Addr64 && idxNd.Imm64 <= 0xFFFFFFFF) {
			cidx := uint32(idxNd.Imm64)
			if absTarget, okSlot := b.resolveImmutableTableSlot(cidx); okSlot && absTarget >= b.importedFuncs {
				if dt, okDT := b.m.FuncTypeIndex(uint32(absTarget)); okDT {
					if tk, okTK := b.cachedTypeKey(dt.Index); okTK && tk == canon {
						return b.lowerCall(absTarget, false)
					}
				}
			}
		}
		// Closed-table hot-loop inline PIC (1..2 compact targets):
		// inside loops, when immutable local table 0 has only 1..2 initialized
		// compact local targets matching canon (<= 160B each so they inline),
		// lower call_indirect to explicit slot checks + lowerCall (eliminating
		// call overhead and register clobbers inside the loop), trapping on any
		// unmatched slot (spec-exact).
		if useRegABI && b.allowInline && b.inlineDepth == 0 && b.LoopDepth > 0 && !tt.Limits.Addr64 &&
			p <= 8 && len(ft.Results) <= 1 &&
			b.inlineNodes < 4096 && len(b.fn.Nodes) < MaxNodes-512 && len(b.fn.Blocks) < MaxBlocks-24 {
			if matches, nMatch, okM := b.resolveImmutableTableMatchingSlots(canon, 2); okM {
				allCompact := true
				for mi := 0; mi < nMatch; mi++ {
					li := matches[mi].absFunc - b.importedFuncs
					if li < 0 || li >= len(b.m.Code) || len(b.m.Code[li].BodyBytes) > 160 {
						allCompact = false
						break
					}
				}
				if allCompact {
					var argsBuf [8]uint16
					args := argsBuf[:p]
					for i := p - 1; i >= 0; i-- {
						v, err := b.popVal()
						if err != nil {
							return err
						}
						args[i] = v
					}
					mergeBlk, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					missBlk, err := b.newBlock(b.LoopDepth)
					if err != nil {
						return err
					}
					savedDefs := append([]uint16(nil), b.curDefs...)
					gvnMark := len(b.gvnUndo)
					var armEndBlks [3]uint16
					var armDefs [3][]uint16
					var armRes [3]uint16
					nArms := 0
					hasRes := len(ft.Results) == 1
					resT := MtNone
					if hasRes {
						resT = MachineTypeOf(ft.Results[0])
						if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
							return ErrFallback
						}
					}

					for mi := 0; mi < nMatch; mi++ {
						slotConst, err := b.addConst(OpConstI32, MtI32, uint64(uint32(matches[mi].slot)))
						if err != nil {
							return err
						}
						isHit, err := b.addGVNNode(Node{Op: OpI32Eq, Typ: MtI32, Arg0: idxVal, Arg1: slotConst}, false)
						if err != nil {
							return err
						}
						armBlk, err := b.newBlock(b.LoopDepth)
						if err != nil {
							return err
						}
						nextChk := missBlk
						if mi+1 < nMatch {
							nextChk, err = b.newBlock(b.LoopDepth)
							if err != nil {
								return err
							}
						}
						chkBlk := b.curBlk
						b.fn.Blocks[chkBlk].Term = TermBranch
						b.fn.Blocks[chkBlk].TermCond = isHit
						b.fn.Blocks[chkBlk].Succ0 = armBlk
						b.fn.Blocks[chkBlk].Succ1 = nextChk
						b.addEdge(chkBlk, armBlk)
						b.addEdge(chkBlk, nextChk)

						b.curBlk = armBlk
						b.unreachable = false
						copy(b.curDefs, savedDefs)
						b.carryCaches(chkBlk, armBlk)
						for _, a := range args {
							b.pushVal(a)
						}
						if err := b.lowerCall(matches[mi].absFunc, false); err != nil {
							return err
						}
						if !b.unreachable {
							var rv uint16 = NoVal
							if hasRes {
								rv, err = b.popVal()
								if err != nil {
									return err
								}
							}
							endBlk := b.curBlk
							b.fn.Blocks[endBlk].Term = TermJump
							b.fn.Blocks[endBlk].Succ0 = mergeBlk
							b.addEdge(endBlk, mergeBlk)
							armEndBlks[nArms] = endBlk
							armDefs[nArms] = append([]uint16(nil), b.curDefs...)
							armRes[nArms] = rv
							nArms++
						}
						b.gvnUnwind(gvnMark)
						b.curBlk = nextChk
						b.unreachable = false
						copy(b.curDefs, savedDefs)
						b.memCacheLen = 0
						b.globalCacheLen = 0
					}
					// Cold miss block: emit standard OpCallIndirect so out-of-bounds,
					// uninitialized element, and signature-mismatch trap messages remain
					// 100% spec-exact.
					argStart := len(b.fn.ExtraArgs)
					b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab, b.fn.ExtraArgs, args)
					b.fn.ExtraArgs = SlabAppendOne(b.fn.Slab, b.fn.ExtraArgs, idxVal)
					b.fn.HasAnyCall = true
					missID, err := b.addNode(Node{
						Op: OpCallIndirect, Typ: resT, Sub: callSub, Arg0: uint16(argStart), Arg1: uint16(p + 1), Imm32: typeIdx, Imm64: uint64(monoLocal),
						IsGCRef: b.v6AllocMode && hasRes && b.isTracedWasmRef(typeIdx, ft.Results[0]),
						RefKind: func() uint8 {
							if hasRes {
								return b.concreteHeapRefKind(typeIdx, ft.Results[0])
							}
							return 0
						}(),
					})
					if err != nil {
						return err
					}
					b.fn.Blocks[missBlk].Term = TermJump
					b.fn.Blocks[missBlk].Succ0 = mergeBlk
					b.addEdge(missBlk, mergeBlk)
					armEndBlks[nArms] = missBlk
					armDefs[nArms] = savedDefs
					if hasRes {
						armRes[nArms] = missID
					} else {
						armRes[nArms] = NoVal
					}
					nArms++
					b.gvnUnwind(gvnMark)

					b.curBlk = mergeBlk
					b.memEpoch++
					b.memCacheLen = 0
					b.globalEpoch++
					b.globalCacheLen = 0
					if nArms == 0 {
						b.unreachable = true
						return nil
					}
					b.unreachable = false
					if nArms == 1 {
						copy(b.curDefs, armDefs[0])
						if hasRes {
							b.pushVal(armRes[0])
						}
						return nil
					}
					for li := range b.curDefs {
						first := armDefs[0][li]
						same := true
						for k := 1; k < nArms; k++ {
							if armDefs[k][li] != first {
								same = false
								break
							}
						}
						if same {
							b.curDefs[li] = first
						} else {
							phiIdx, phiVal, err := b.createPhi(mergeBlk, uint16(li), b.localTypes[li], uint16(nArms))
							if err != nil {
								return err
							}
							for k := 0; k < nArms; k++ {
								b.appendPhiInput(phiIdx, armEndBlks[k], armDefs[k][li])
							}
							b.curDefs[li] = phiVal
						}
					}
					if hasRes {
						first := armRes[0]
						same := true
						for k := 1; k < nArms; k++ {
							if armRes[k] != first {
								same = false
								break
							}
						}
						if same {
							b.pushVal(first)
						} else {
							resMT := MachineTypeOf(ft.Results[0])
							phiIdx, phiVal, err := b.createPhi(mergeBlk, 0xFFFF, resMT, uint16(nArms))
							if err != nil {
								return err
							}
							for k := 0; k < nArms; k++ {
								b.appendPhiInput(phiIdx, armEndBlks[k], armRes[k])
							}
							b.pushVal(phiVal)
						}
					}
					return nil
				}
			}
		}
	}
	// PGO-guided speculative 1-way inline PIC for call_indirect on immutable
	// local table 0: when a single compatible table slot dominates the PGO weight
	// (>= 70% of compatible targets), emit `if idx == hotSlot { call hotTarget }
	// else { call_indirect }`, enabling direct call + inlining on the hot path
	// while preserving exact indirect-call/trap semantics on misses.
	if len(b.pgoWeights) > 0 && monoLocal < 0 && useRegABI && b.immutableTable.Local &&
		len(b.m.Tables) > 0 && b.m.Tables[0].Init == nil && !tt.Limits.Addr64 &&
		b.inlineDepth == 0 && len(b.fn.Blocks)+4 < MaxBlocks {
		if hotSlot, hotAbs, okHot := b.findPGOHotIndirectTarget(canon); okHot {
			resT := MtNone
			if len(ft.Results) == 1 {
				resT = MachineTypeOf(ft.Results[0])
				if resT != MtI32 && resT != MtI64 && resT != MtF32 && resT != MtF64 {
					return ErrFallback
				}
			}
			savedArgs := make([]uint16, p)
			copy(savedArgs, b.valStack[len(b.valStack)-p:])
			b.valStack = b.valStack[:len(b.valStack)-p]

			slotConst, err := b.addConst(OpConstI32, MtI32, uint64(hotSlot))
			if err != nil {
				return err
			}
			cmpID, err := b.addNode(Node{Op: OpI32Eq, Typ: MtI32, Arg0: idxVal, Arg1: slotConst, Arg2: NoVal})
			if err != nil {
				return err
			}
			fastBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			slowBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			joinBlk, err := b.newBlock(b.LoopDepth)
			if err != nil {
				return err
			}
			srcBlk := b.curBlk
			b.fn.Blocks[srcBlk].Term = TermBranch
			b.fn.Blocks[srcBlk].TermCond = cmpID
			b.fn.Blocks[srcBlk].Succ0 = fastBlk
			b.fn.Blocks[srcBlk].Succ1 = slowBlk
			b.addEdge(srcBlk, fastBlk)
			b.addEdge(srcBlk, slowBlk)

			gvnMark := len(b.gvnUndo)
			b.curBlk = fastBlk
			for _, a := range savedArgs {
				b.pushVal(a)
			}
			if err := b.lowerCall(hotAbs, false); err != nil {
				return err
			}
			fastExit := b.curBlk
			fastDead := fastExit == NoBlock || b.fn.Blocks[fastExit].Term != TermNone
			var fastRes uint16 = NoVal
			if !fastDead && resT != MtNone {
				fastRes, err = b.popVal()
				if err != nil {
					return err
				}
			}
			if !fastDead {
				b.fn.Blocks[fastExit].Term = TermJump
				b.fn.Blocks[fastExit].Succ0 = joinBlk
				b.addEdge(fastExit, joinBlk)
			}

			b.gvnUnwind(gvnMark)
			b.curBlk = slowBlk
			argStart := len(b.fn.ExtraArgs)
			b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab, b.fn.ExtraArgs, savedArgs)
			b.fn.ExtraArgs = SlabAppendOne(b.fn.Slab, b.fn.ExtraArgs, idxVal)
			b.fn.HasAnyCall = true
			if b.v6AllocMode {
				b.gcEpoch++
			}
			slowRes, err := b.addNode(Node{
				Op: OpCallIndirect, Typ: resT, Sub: callSub, Arg0: uint16(argStart), Arg1: uint16(p + 1), Imm32: typeIdx, Imm64: uint64(monoLocal),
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
			b.fn.Blocks[slowBlk].Term = TermJump
			b.fn.Blocks[slowBlk].Succ0 = joinBlk
			b.addEdge(slowBlk, joinBlk)

			b.gvnUnwind(gvnMark)
			b.curBlk = joinBlk
			b.memEpoch++
			b.memCacheLen = 0
			b.globalEpoch++
			b.globalCacheLen = 0
			if resT != MtNone {
				if fastDead {
					b.pushVal(slowRes)
				} else {
					phiIdx, phiVal, err := b.createPhi(joinBlk, 0xFFFF, resT, 2)
					if err != nil {
						return err
					}
					b.appendPhiInput(phiIdx, fastExit, fastRes)
					b.appendPhiInput(phiIdx, slowBlk, slowRes)
					b.pushVal(phiVal)
				}
			}
			return nil
		}
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

		b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
	b.fn.ExtraArgs = SlabAppendOne(b.fn.Slab,

		b.fn.ExtraArgs, idxVal)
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
		Op: OpCallIndirect, Typ: resT, Sub: callSub, Arg0: uint16(argStart), Arg1: uint16(p + 1), Imm32: typeIdx, Imm64: uint64(monoLocal),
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
	if b.m == nil || b.LazyCompile || len(b.m.Imports) != 0 || b.m.ImportedTagCount() != 0 {
		return false
	}
	for _, exp := range b.m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternTable, wasm.ExternTag:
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

func (b *irBuilder) readMemOffset(r *wasm.Reader) (uint32, error) {
	if b.fn.MemAddr64 {
		off64, err := r.U64()
		if err != nil || off64 > 0xFFFF_FFFF {
			return 0, ErrFallback
		}
		return uint32(off64), nil
	}
	off, err := r.U32()
	if err != nil {
		return 0, ErrFallback
	}
	return off, nil
}

func (b *irBuilder) lowerLoad(r *wasm.Reader, op byte) error {
	align, err := r.U32()
	if err != nil || align >= 64 {
		return ErrFallback
	}
	off, err := b.readMemOffset(r)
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
	off, err := b.readMemOffset(r)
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
		_, err := coldBuildHook(b, coldBuildSIMD, r)
		return err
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
	// Exact elimination of int-to-float-to-zero boolean roundtrips:
	// f64/f32.eq/ne(convert_i32_u/s(x), ±0.0) is bit-exact identical to
	// i32.eqz(x) / i32.ne(x, 0) (every i32 converts non-zero iff x != 0 and never NaN).
	if op == OpF64Eq || op == OpF64Ne || op == OpF32Eq || op == OpF32Ne {
		isF64Cmp := op == OpF64Eq || op == OpF64Ne
		isZeroConst := func(nd *Node) bool {
			if isF64Cmp {
				return nd.Op == OpConstF64 && (nd.Imm64&0x7FFFFFFFFFFFFFFF) == 0
			}
			return nd.Op == OpConstF32 && (nd.Imm64&0x7FFFFFFF) == 0
		}
		var convNd *Node
		if isZeroConst(rn) {
			convNd = ln
		} else if isZeroConst(ln) {
			convNd = rn
		}
		if convNd != nil {
			var isIntConv bool
			if isF64Cmp {
				isIntConv = convNd.Op == OpF64ConvertI32U || convNd.Op == OpF64ConvertI32S
			} else {
				isIntConv = convNd.Op == OpF32ConvertI32U || convNd.Op == OpF32ConvertI32S
			}
			if isIntConv && convNd.Arg0 != NoVal {
				x := convNd.Arg0
				if op == OpF64Eq || op == OpF32Eq {
					id, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: x, Arg1: NoVal}, false)
					return id, true, err
				}
				// Ne against 0.0: if x is already a 0/1 boolean, return x directly!
				xn := &b.fn.Nodes[x]
				if xn.Op.IsCompare() || xn.Op == OpI32Eqz || xn.Op == OpI64Eqz {
					return x, true, nil
				}
				z, err := b.addConst(OpConstI32, MtI32, 0)
				if err != nil {
					return NoVal, false, err
				}
				id, err := b.addGVNNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: x, Arg1: z}, false)
				return id, true, err
			}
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
	// Bit-exact IEEE-754 float strength reductions:
	//   x / (±2^k) -> x * (±2^-k) when both ±2^k and ±2^-k are normal powers of 2
	//   x * 2.0    -> x + x
	if op == OpF32Div && rn.Op == OpConstF32 {
		bits := uint32(rn.Imm64)
		exp := (bits >> 23) & 0xFF
		mant := bits & 0x7FFFFF
		if mant == 0 && exp >= 2 && exp <= 253 {
			invBits := (bits & 0x80000000) | ((254 - exp) << 23)
			cID, err := b.addConst(OpConstF32, MtF32, uint64(invBits))
			if err != nil {
				return NoVal, false, err
			}
			id, err := b.addGVNNode(Node{Op: OpF32Mul, Typ: MtF32, Arg0: lhs, Arg1: cID}, false)
			return id, true, err
		}
	}
	if op == OpF64Div && rn.Op == OpConstF64 {
		bits := rn.Imm64
		exp := (bits >> 52) & 0x7FF
		mant := bits & 0xFFFFFFFFFFFFF
		if mant == 0 && exp >= 2 && exp <= 2045 {
			invBits := (bits & (1 << 63)) | ((2046 - exp) << 52)
			cID, err := b.addConst(OpConstF64, MtF64, invBits)
			if err != nil {
				return NoVal, false, err
			}
			id, err := b.addGVNNode(Node{Op: OpF64Mul, Typ: MtF64, Arg0: lhs, Arg1: cID}, false)
			return id, true, err
		}
	}
	if op == OpF32Mul {
		if rn.Op == OpConstF32 && uint32(rn.Imm64) == 0x40000000 {
			id, err := b.addGVNNode(Node{Op: OpF32Add, Typ: MtF32, Arg0: lhs, Arg1: lhs}, false)
			return id, true, err
		}
		if ln.Op == OpConstF32 && uint32(ln.Imm64) == 0x40000000 {
			id, err := b.addGVNNode(Node{Op: OpF32Add, Typ: MtF32, Arg0: rhs, Arg1: rhs}, false)
			return id, true, err
		}
	}
	if op == OpF64Mul {
		if rn.Op == OpConstF64 && rn.Imm64 == 0x4000000000000000 {
			id, err := b.addGVNNode(Node{Op: OpF64Add, Typ: MtF64, Arg0: lhs, Arg1: lhs}, false)
			return id, true, err
		}
		if ln.Op == OpConstF64 && ln.Imm64 == 0x4000000000000000 {
			id, err := b.addGVNNode(Node{Op: OpF64Add, Typ: MtF64, Arg0: rhs, Arg1: rhs}, false)
			return id, true, err
		}
	}
	return NoVal, false, nil
}

// tryFoldNewtonSqrtIR recognizes unrolled fixed-point Newton-Raphson f64
// square-root chains starting at `local.tee rawY`:
//
//	local.tee Y
//	(local.get X; local.get Y; f64.div; f64.add; f64.const 0.5; f64.mul; [local.tee Y]) × K
//
// For K >= 23, emits a bit-exact IEEE-754 range-guarded hardware OpF64Sqrt
// fast path (`g(sqrt(x)) = (s + x/s)*0.5`, proven bit-identical to y_{K-1}
// and y_K for x in [2^-28, 2^28) and |exp(y0) - ((exp(x)+1023)>>1)| <= 14)
// falling back to a compact register-resident fixed-point-checked SSA loop.
// Works identically in both top-level and inlined functions across all targets.
func (b *irBuilder) tryFoldNewtonSqrtIR(r *wasm.Reader, rawY uint32) (bool, error) {
	next, ok := r.Peek()
	if !ok || next != 0x20 {
		return false, nil
	}
	matchStep := func(s *wasm.Reader, wantX bool, rawX *uint32) bool {
		op, err := s.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		x, err := s.U32()
		if err != nil {
			return false
		}
		if wantX {
			if x == rawY {
				return false
			}
			*rawX = x
		} else if x != *rawX {
			return false
		}
		op, err = s.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		y, err := s.U32()
		if err != nil || y != rawY {
			return false
		}
		op1, err1 := s.Byte()
		op2, err2 := s.Byte()
		op3, err3 := s.Byte()
		if err1 != nil || err2 != nil || err3 != nil || op1 != 0xa3 || op2 != 0xa0 || op3 != 0x44 {
			return false
		}
		bs, err := s.Bytes(8)
		if err != nil || binary.LittleEndian.Uint64(bs) != 0x3fe0000000000000 {
			return false
		}
		op4, err := s.Byte()
		if err != nil || op4 != 0xa2 {
			return false
		}
		return true
	}

	scan := *r
	var rawX uint32
	if !matchStep(&scan, true, &rawX) {
		return false, nil
	}
	if int(rawX) >= len(b.localTypes) || b.localTypes[rawX] != MtF64 {
		return false, nil
	}
	steps := 1
	endScan := scan
	for steps < 64 {
		probe := scan
		op, err := probe.Byte()
		if err != nil || op != 0x22 {
			break
		}
		y, err := probe.U32()
		if err != nil || y != rawY {
			break
		}
		if !matchStep(&probe, false, &rawX) {
			break
		}
		steps++
		scan = probe
		endScan = probe
	}
	if steps < 23 || len(b.fn.Blocks)+8 >= MaxBlocks || len(b.fn.Nodes)+64 >= MaxNodes {
		return false, nil
	}

	y0 := b.valStack[len(b.valStack)-1]
	xVal := b.curDefs[rawX]
	curBlk := b.curBlk

	// Emit all needed constants in curBlk (which dominates every block below).
	half, err := b.addConst(OpConstF64, MtF64, 0x3fe0000000000000)
	if err != nil {
		return false, err
	}
	kConst, err := b.addConst(OpConstI32, MtI32, uint64(steps))
	if err != nil {
		return false, err
	}
	c1, err := b.addConst(OpConstI32, MtI32, 1)
	if err != nil {
		return false, err
	}
	c0, err := b.addConst(OpConstI32, MtI32, 0)
	if err != nil {
		return false, err
	}

	doneBlk, err := b.newBlock(b.LoopDepth)
	if err != nil {
		return false, err
	}
	donePrevIdx, donePrevVal, err := b.createPhi(doneBlk, uint16(rawY), MtF64, 3)
	if err != nil {
		return false, err
	}
	doneResIdx, doneResVal, err := b.createPhi(doneBlk, 0xFFFF, MtF64, 3)
	if err != nil {
		return false, err
	}

	loopHdr, err := b.newBlock(b.LoopDepth + 1)
	if err != nil {
		return false, err
	}
	loopCheck, err := b.newBlock(b.LoopDepth + 1)
	if err != nil {
		return false, err
	}
	b.fn.Blocks[loopHdr].IsLoopHdr = true
	b.fn.Blocks[loopHdr].Unrolled = true
	b.fn.Blocks[loopHdr].LoopEndBlk = loopCheck
	b.fn.HasAnyLoop = true

	yPhiIdx, yPhiVal, err := b.createPhi(loopHdr, uint16(rawY), MtF64, 2)
	if err != nil {
		return false, err
	}
	cntPhiIdx, cntPhiVal, err := b.createPhi(loopHdr, 0xFFFF, MtI32, 2)
	if err != nil {
		return false, err
	}

	if steps >= 23 {
		// Bit-exact fast path check:
		//   xe = uint64(xbits) >> 52; (xe - 995) <= 56
		//   ye = uint64(ybits) >> 52; (ye - ((xe+1023)>>1) + 14) <= 28
		c52, err := b.addConst(OpConstI64, MtI64, 52)
		if err != nil {
			return false, err
		}
		c995, err := b.addConst(OpConstI64, MtI64, 995)
		if err != nil {
			return false, err
		}
		c56, err := b.addConst(OpConstI64, MtI64, 56)
		if err != nil {
			return false, err
		}
		c1023, err := b.addConst(OpConstI64, MtI64, 1023)
		if err != nil {
			return false, err
		}
		c1i64, err := b.addConst(OpConstI64, MtI64, 1)
		if err != nil {
			return false, err
		}
		c14, err := b.addConst(OpConstI64, MtI64, 14)
		if err != nil {
			return false, err
		}
		c28, err := b.addConst(OpConstI64, MtI64, 28)
		if err != nil {
			return false, err
		}
		xbits, err := b.addNode(Node{Op: OpI64ReinterpretF64, Typ: MtI64, Arg0: xVal, Arg1: NoVal, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		ybits, err := b.addNode(Node{Op: OpI64ReinterpretF64, Typ: MtI64, Arg0: y0, Arg1: NoVal, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		xe, err := b.addNode(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: xbits, Arg1: c52, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		ye, err := b.addNode(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: ybits, Arg1: c52, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		xeSub, err := b.addNode(Node{Op: OpI64Sub, Typ: MtI64, Arg0: xe, Arg1: c995, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		okX, err := b.addNode(Node{Op: OpI64LeU, Typ: MtI32, Arg0: xeSub, Arg1: c56, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		xePlus, err := b.addNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: xe, Arg1: c1023, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		halfExp, err := b.addNode(Node{Op: OpI64ShrU, Typ: MtI64, Arg0: xePlus, Arg1: c1i64, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		yeSub, err := b.addNode(Node{Op: OpI64Sub, Typ: MtI64, Arg0: ye, Arg1: halfExp, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		yeBias, err := b.addNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: yeSub, Arg1: c14, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		okY, err := b.addNode(Node{Op: OpI64LeU, Typ: MtI32, Arg0: yeBias, Arg1: c28, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		fastCond, err := b.addNode(Node{Op: OpI32And, Typ: MtI32, Arg0: okX, Arg1: okY, Arg2: NoVal})
		if err != nil {
			return false, err
		}

		fastBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return false, err
		}
		b.fn.Blocks[curBlk].Term = TermBranch
		b.fn.Blocks[curBlk].TermCond = fastCond
		b.fn.Blocks[curBlk].Succ0 = fastBlk
		b.fn.Blocks[curBlk].Succ1 = loopHdr
		b.addEdge(curBlk, fastBlk)
		b.addEdge(curBlk, loopHdr)
		b.appendPhiInput(yPhiIdx, curBlk, y0)
		b.appendPhiInput(cntPhiIdx, curBlk, kConst)

		b.curBlk = fastBlk
		sq, err := b.addNode(Node{Op: OpF64Sqrt, Typ: MtF64, Arg0: xVal, Arg1: NoVal, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		q, err := b.addNode(Node{Op: OpF64Div, Typ: MtF64, Arg0: xVal, Arg1: sq, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		sum, err := b.addNode(Node{Op: OpF64Add, Typ: MtF64, Arg0: sq, Arg1: q, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		g, err := b.addNode(Node{Op: OpF64Mul, Typ: MtF64, Arg0: sum, Arg1: half, Arg2: NoVal})
		if err != nil {
			return false, err
		}
		b.fn.Blocks[fastBlk].Term = TermJump
		b.fn.Blocks[fastBlk].Succ0 = doneBlk
		b.addEdge(fastBlk, doneBlk)
		b.appendPhiInput(donePrevIdx, fastBlk, g)
		b.appendPhiInput(doneResIdx, fastBlk, g)
	} else {
		b.fn.Blocks[curBlk].Term = TermJump
		b.fn.Blocks[curBlk].Succ0 = loopHdr
		b.addEdge(curBlk, loopHdr)
		b.appendPhiInput(yPhiIdx, curBlk, y0)
		b.appendPhiInput(cntPhiIdx, curBlk, kConst)
	}

	// Compact fixed-point-checked fallback loop:
	b.curBlk = loopHdr
	lq, err := b.addNode(Node{Op: OpF64Div, Typ: MtF64, Arg0: xVal, Arg1: yPhiVal, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	lsum, err := b.addNode(Node{Op: OpF64Add, Typ: MtF64, Arg0: yPhiVal, Arg1: lq, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	yNext, err := b.addNode(Node{Op: OpF64Mul, Typ: MtF64, Arg0: lsum, Arg1: half, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	bPrev, err := b.addNode(Node{Op: OpI64ReinterpretF64, Typ: MtI64, Arg0: yPhiVal, Arg1: NoVal, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	bNext, err := b.addNode(Node{Op: OpI64ReinterpretF64, Typ: MtI64, Arg0: yNext, Arg1: NoVal, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	fpEq, err := b.addNode(Node{Op: OpI64Eq, Typ: MtI32, Arg0: bPrev, Arg1: bNext, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	b.fn.Blocks[loopHdr].Term = TermBranch
	b.fn.Blocks[loopHdr].TermCond = fpEq
	b.fn.Blocks[loopHdr].Succ0 = doneBlk
	b.fn.Blocks[loopHdr].Succ1 = loopCheck
	b.addEdge(loopHdr, doneBlk)
	b.addEdge(loopHdr, loopCheck)
	b.appendPhiInput(donePrevIdx, loopHdr, yPhiVal)
	b.appendPhiInput(doneResIdx, loopHdr, yNext)

	b.curBlk = loopCheck
	cntNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: cntPhiVal, Arg1: c1, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	cntZero, err := b.addNode(Node{Op: OpI32Eq, Typ: MtI32, Arg0: cntNext, Arg1: c0, Arg2: NoVal})
	if err != nil {
		return false, err
	}
	b.fn.Blocks[loopCheck].Term = TermBranch
	b.fn.Blocks[loopCheck].TermCond = cntZero
	b.fn.Blocks[loopCheck].Succ0 = doneBlk
	b.fn.Blocks[loopCheck].Succ1 = loopHdr
	b.addEdge(loopCheck, doneBlk)
	b.addEdge(loopCheck, loopHdr)
	b.appendPhiInput(donePrevIdx, loopCheck, yPhiVal)
	b.appendPhiInput(doneResIdx, loopCheck, yNext)
	b.appendPhiInput(yPhiIdx, loopCheck, yNext)
	b.appendPhiInput(cntPhiIdx, loopCheck, cntNext)

	b.curBlk = doneBlk
	b.curDefs[rawY] = donePrevVal
	b.valStack[len(b.valStack)-1] = doneResVal
	*r = endScan
	return true, nil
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

// lowerV6AbstractRefTest lowers ref.test / ref.test_null / br_on_cast against
// any abstract heap type (-13..-22) using pure v6 32-bit WasmRef bit/header checks.
