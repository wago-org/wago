// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"encoding/binary"

	v6types "github.com/wago-org/wago/internal/gc/types"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

type zColdBuilder struct{ *irBuilder }

//go:noinline
func (b *zColdBuilder) lowerTableGet(r *wasm.Reader) error {
	tableIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	tt, ok := b.m.TableType(tableIdx)
	if !ok || tt.Limits.Addr64 {
		return ErrFallback
	}
	var sub uint8
	if !TableTypeIsCompactRef(b.m, tt) {
		sub = 4 // 32-byte funcref descriptor table
	}
	idxVal, err := b.popVal()
	if err != nil {
		return err
	}
	rt := wasm.RefVal(tt.Ref)
	id, err := b.addNode(Node{
		Op:      OpTableGet,
		Typ:     MtI64,
		Sub:     sub,
		Arg0:    idxVal,
		Arg1:    NoVal,
		Imm32:   tableIdx,
		IsGCRef: b.v6AllocMode && sub == 0 && b.isTracedWasmRef(0, rt),
		RefKind: b.concreteHeapRefKind(0, rt),
	})
	if err != nil {
		return err
	}
	b.pushVal(id)
	return nil
}

//go:noinline
func (b *zColdBuilder) lowerTableSet(r *wasm.Reader) error {
	tableIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	tt, ok := b.m.TableType(tableIdx)
	if !ok || tt.Limits.Addr64 {
		return ErrFallback
	}
	compact := TableTypeIsCompactRef(b.m, tt)
	// Under legacy GC (non-v6), GC object tables require runtime helpers.
	if compact && !b.v6GCMode {
		if tt.Ref.Heap().Kind() == wasm.HeapTypeIndex {
			return ErrFallback
		}
		if tt.Ref.Heap().Kind() == wasm.HeapAbs {
			switch tt.Ref.Heap().Abs() {
			case wasm.HeapAny, wasm.HeapEq, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
				return ErrFallback
			}
		}
	}
	val, err := b.popVal()
	if err != nil {
		return err
	}
	idxVal, err := b.popVal()
	if err != nil {
		return err
	}
	var sub uint8
	if !compact {
		sub = 4 // 32-byte funcref descriptor table
	} else if b.v6GCMode {
		sub = 2 // v6 GC table write barrier
	}
	if _, err := b.addNode(Node{
		Op:    OpTableSet,
		Typ:   MtNone,
		Sub:   sub,
		Arg0:  idxVal,
		Arg1:  val,
		Imm32: tableIdx,
	}); err != nil {
		return err
	}
	return nil
}

//go:noinline
func (b *zColdBuilder) lowerReturnCallRef(r *wasm.Reader) error {
	if (b.inlineDepth > 0 && !b.inTailInline) || !b.v6GCMode || b.LazyCompile || !b.moduleOnlyInternalFuncRefs() {
		return ErrFallback
	}
	typeIdx, err := r.U32()
	if err != nil {
		return ErrFallback
	}
	ft, ok := b.m.TypeFunc(typeIdx)
	if !ok || len(ft.Results) != len(b.ft.Results) {
		return ErrFallback
	}
	p := len(ft.Params)
	if len(b.valStack) < p+1 || len(b.fn.ExtraArgs)+p+1 > 65535 {
		return ErrFallback
	}
	for _, pt := range ft.Params {
		mt := MachineTypeOf(pt)
		if mt != MtI32 && mt != MtI64 && mt != MtF32 && mt != MtF64 {
			return ErrFallback
		}
	}
	// Direct devirtualization: if the callee ref is a known OpGCV6RefFunc,
	// lower straight to a direct return_call (enabling tail-inlining/self-loop).
	if topRef := b.valStack[len(b.valStack)-1]; topRef != NoVal && b.fn.Nodes[topRef].Op == OpGCV6RefFunc {
		fidx := int(b.fn.Nodes[topRef].Imm32)
		if _, err := b.popVal(); err != nil {
			return err
		}
		return b.lowerReturnCall(fidx)
	}
	// Closed-world monomorphic & bimorphic devirtualization for return_call_ref.
	if b.allowInline && b.inlineDepth == 0 {
		if targets, okClosed := b.closedWorldCallRefTargets(typeIdx, 2); okClosed && (len(targets) == 1 || len(targets) == 2) {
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
				return b.lowerReturnCall(b.importedFuncs + targets[0])
			}
			t0, t1 := targets[0], targets[1]
			c0, c1 := &b.m.Code[t0], &b.m.Code[t1]
			if p <= 8 && len(c0.BodyBytes) <= 128 && len(c1.BodyBytes) <= 128 &&
				b.inlineNodes < 4096 && len(b.fn.Nodes) < MaxNodes-512 && len(b.fn.Blocks) < MaxBlocks-16 &&
				b.canInlineTailCallee(c0.BodyBytes) && b.canInlineTailCallee(c1.BodyBytes) {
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
				entryBlk := b.curBlk
				b.fn.Blocks[entryBlk].Term = TermBranch
				b.fn.Blocks[entryBlk].TermCond = isT0
				b.fn.Blocks[entryBlk].Succ0 = blk0
				b.fn.Blocks[entryBlk].Succ1 = blk1
				b.addEdge(entryBlk, blk0)
				b.addEdge(entryBlk, blk1)
				savedDefs := append([]uint16(nil), b.curDefs...)
				gvnMark := len(b.gvnUndo)

				// Branch 0: tail-call t0
				b.curBlk = blk0
				b.unreachable = false
				b.carryCaches(entryBlk, blk0)
				for _, a := range args {
					b.pushVal(a)
				}
				if err := b.lowerReturnCall(b.importedFuncs + t0); err != nil {
					return err
				}

				// Branch 1: tail-call t1
				b.gvnUnwind(gvnMark)
				copy(b.curDefs, savedDefs)
				b.curBlk = blk1
				b.unreachable = false
				b.carryCaches(entryBlk, blk1)
				for _, a := range args {
					b.pushVal(a)
				}
				if err := b.lowerReturnCall(b.importedFuncs + t1); err != nil {
					return err
				}
				b.gvnUnwind(gvnMark)
				b.unreachable = true
				return nil
			}
		}
	}
	var sub uint8
	if b.callerRegABI {
		if !b.regABIEnabled || len(ft.Results) > 1 {
			return ErrFallback
		}
		calleeRegABI := SigFitsRegABI(b.target, ft) || (!b.v6NoRefRegABI && SigFitsV6RefRegABI(b.target, ft))
		if !calleeRegABI {
			return ErrFallback
		}
		sub = 1
	} else {
		if p > abi.TailArgsSlots {
			return ErrFallback
		}
		sub = 3
	}
	refVal, err := b.popVal()
	if err != nil {
		return err
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

		b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
	b.fn.ExtraArgs = SlabAppendOne(b.fn.Slab,

		b.fn.ExtraArgs, refVal)
	b.valStack = b.valStack[:len(b.valStack)-p]
	if _, err := b.addNode(Node{Op: OpTailCall, Typ: MtNone, Sub: sub, Arg0: uint16(argStart), Arg1: uint16(p + 1), Imm32: typeIdx}); err != nil {
		return err
	}
	b.fn.HasTailCall = true
	b.fn.Blocks[b.curBlk].Term = TermTailCall
	b.unreachable = true
	return nil
}

//go:noinline
func (b *zColdBuilder) lowerCallRef(r *wasm.Reader) error {
	if !b.v6GCMode || !b.regABIEnabled || b.LazyCompile || !b.moduleOnlyInternalFuncRefs() {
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
	// Direct devirtualization: if the callee ref is a known OpGCV6RefFunc,
	// lower straight to a direct call (enabling inlining even with imports/tables).
	if topRef := b.valStack[len(b.valStack)-1]; topRef != NoVal && b.fn.Nodes[topRef].Op == OpGCV6RefFunc {
		fidx := int(b.fn.Nodes[topRef].Imm32)
		if _, err := b.popVal(); err != nil {
			return err
		}
		return b.lowerCallDirect(fidx, false)
	}
	// Closed-world RTA devirtualization for call_ref when there are no imported
	// functions/tables and only 1 (monomorphic) or 2..4 (N-way guarded direct
	// call / inline PIC) declared ref.func targets match the call_ref signature.
	if b.allowInline && b.inlineDepth == 0 {
		if targets, okClosed := b.closedWorldCallRefTargets(typeIdx, 4); okClosed && len(targets) >= 1 && len(targets) <= 4 {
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
				return b.lowerCallDirect(b.importedFuncs+targets[0], false)
			}
			// N-way guarded direct-call / inline PIC (2..4 targets):
			// Every target is lowered via lowerCallDirect (which inlines tiny leaves
			// and emits fast reg-ABI direct OpCall with full clobber summaries otherwise).
			if p <= 8 && len(ft.Results) <= 1 &&
				b.inlineNodes < 4096 && len(b.fn.Nodes) < MaxNodes-512 && len(b.fn.Blocks) < MaxBlocks-24 {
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
				mergeBlk, err := b.newBlock(b.LoopDepth)
				if err != nil {
					return err
				}
				savedDefs := append([]uint16(nil), b.curDefs...)
				gvnMark := len(b.gvnUndo)
				var armEndBlks [4]uint16
				var armDefs [4][]uint16
				var armRes [4]uint16
				nArms := 0
				hasRes := len(ft.Results) == 1

				for ti, tgt := range targets {
					isLast := ti == len(targets)-1
					var armBlk, nextCheckBlk uint16
					if !isLast {
						fnRef, err := b.addGVNNode(Node{Op: OpGCV6RefFunc, Typ: MtI64, Imm32: uint32(tgt)}, false)
						if err != nil {
							return err
						}
						isTgt, err := b.addGVNNode(Node{Op: OpI64Eq, Typ: MtI32, Arg0: refVal, Arg1: fnRef}, false)
						if err != nil {
							return err
						}
						armBlk, err = b.newBlock(b.LoopDepth)
						if err != nil {
							return err
						}
						nextCheckBlk, err = b.newBlock(b.LoopDepth)
						if err != nil {
							return err
						}
						chkBlk := b.curBlk
						b.fn.Blocks[chkBlk].Term = TermBranch
						b.fn.Blocks[chkBlk].TermCond = isTgt
						b.fn.Blocks[chkBlk].Succ0 = armBlk
						b.fn.Blocks[chkBlk].Succ1 = nextCheckBlk
						b.addEdge(chkBlk, armBlk)
						b.addEdge(chkBlk, nextCheckBlk)
						b.curBlk = armBlk
						b.unreachable = false
						b.carryCaches(chkBlk, armBlk)
					} else {
						armBlk = b.curBlk
						b.unreachable = false
					}
					copy(b.curDefs, savedDefs)
					for _, a := range args {
						b.pushVal(a)
					}
					if err := b.lowerCallDirect(b.importedFuncs+tgt, false); err != nil {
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
					if !isLast {
						b.curBlk = nextCheckBlk
						b.unreachable = false
						copy(b.curDefs, savedDefs)
						b.memCacheLen = 0
						b.globalCacheLen = 0
					}
				}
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
	refVal, err := b.popVal()
	if err != nil {
		return err
	}
	argStart := len(b.fn.ExtraArgs)
	b.fn.ExtraArgs = SlabAppendSlice(b.fn.Slab,

		b.fn.ExtraArgs, b.valStack[len(b.valStack)-p:])
	b.fn.ExtraArgs = SlabAppendOne(b.fn.Slab,

		b.fn.ExtraArgs, refVal)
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
	// When !lazyCompile && moduleOnlyInternalFuncRefs, instantiate.go publishes
	// FuncRefEntryInternal (direct register ABI) for sigFitsRegABI and
	// sigFitsV6RefRegABI functions; when v6NoRefRegABI is set, ref-taking v6
	// callees use the wrapper entry (Sub == 2).
	callRefSub := uint8(1)
	if !SigFitsRegABI(b.target, ft) && b.v6NoRefRegABI {
		callRefSub = 2
	}
	id, err := b.addNode(Node{
		Op: OpCallIndirect, Typ: resT, Sub: callRefSub,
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

func (b *zColdBuilder) v6StructFieldLayout(typeIdx, fieldIdx uint32) (uint32, v6types.StorageKind, bool) {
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

func (b *zColdBuilder) v6ArrayElemLayout(typeIdx uint32) (v6types.StorageKind, bool) {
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

func (b *zColdBuilder) v6StructFieldIsI31(typeIdx, fieldIdx uint32) bool {
	if b.m == nil {
		return false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(st.Comp.Fields) {
		return false
	}
	return v6FieldIsI31(st.Comp.Fields[fieldIdx])
}

func (b *zColdBuilder) v6ArrayElemIsI31(typeIdx uint32) bool {
	if b.m == nil {
		return false
	}
	st, ok := b.m.TypeSubType(typeIdx)
	if !ok || st.Comp.Kind != wasm.CompArray {
		return false
	}
	return v6FieldIsI31(st.Comp.Array)
}

func (b *zColdBuilder) v6ConcreteCastType(heap int64, exactTarget bool) (typeIdx uint32, nonFinal bool, depth uint8, ok bool) {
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

//go:noinline
func (b *zColdBuilder) lowerV6GCOp(r *wasm.Reader) error {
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
			if err != nil || nElems > 64 || len(b.valStack) < int(nElems) {
				return ErrFallback
			}
			objSize := (8 + uint64(nElems)*uint64(elemSize) + 7) &^ 7
			if objSize > 65536 {
				return ErrFallback
			}
			st, ok := b.m.TypeSubType(typeIdx)
			if !ok || st.Comp.Kind != wasm.CompArray {
				return ErrFallback
			}
			ef := st.Comp.Array.Storage()
			nonNullableRef := !ef.Packed() && ef.Val().Kind() == wasm.ValRef && !ef.Val().Ref().Nullable()
			var elems [64]uint16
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
			initArg := uint16(NoVal)
			subAlloc := allocSub
			startStore := uint32(0)
			if nonNullableRef && nElems > 0 {
				// Cold helper requires a valid non-null initial value for non-nullable
				// element types; initialize with elems[0] and store remaining elems.
				initArg = elems[0]
				subAlloc |= 4
				startStore = 1
			} else if objSize > 256 {
				subAlloc |= 1
			}
			id, err := b.addNode(Node{
				Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: subAlloc,
				Arg0: lenID, Arg1: initArg,
				Imm32: typeIdx, Imm64: uint64(elemSize),
				IsGCRef: true,
			})
			if err != nil {
				return err
			}
			if nElems > startStore {
				addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: id, Arg1: NoVal}, false)
				if err != nil {
					return err
				}
				stKind := memKind
				if stKind == MemI32U {
					stKind = MemI32
				}
				if objSize > 256 && !ptrFree && !b.v6ArrayElemIsI31(typeIdx) {
					stKind |= MemRefBarrierFlag
				}
				for i := startStore; i < nElems; i++ {
					if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: stKind, Flags: FlagGCArrayAccess, Arg0: addr, Arg1: elems[i], Imm32: 8 + i*elemSize}); err != nil {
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

	case 9: // array.new_data (const passive segment, no data.drop)
		if !b.v6AllocMode || b.m == nil {
			return ErrFallback
		}
		typeIdx, err := r.U32()
		if err != nil || int(typeIdx) >= len(b.gcTypeLayouts) {
			return ErrFallback
		}
		dataIdx, err := r.U32()
		if err != nil || int(dataIdx) >= b.m.NumDataSegments() {
			return ErrFallback
		}
		sk, ok := b.v6ArrayElemLayout(typeIdx)
		if !ok || v6types.IsTracedRef(sk) {
			return ErrFallback
		}
		memKind, resMT, _, ok := v6StorageToIRMem(sk, false)
		if !ok {
			return ErrFallback
		}
		elemSize := uint64(MemSizeBytes(memKind))
		if elemSize == 0 || elemSize > 8 {
			return ErrFallback
		}
		lenVal, err := b.popVal()
		if err != nil {
			return err
		}
		offVal, err := b.popVal()
		if err != nil {
			return err
		}
		if b.fn.Nodes[offVal].Op != OpConstI32 || b.fn.Nodes[lenVal].Op != OpConstI32 {
			return ErrFallback
		}
		off := uint64(uint32(b.fn.Nodes[offVal].Imm64))
		nElems := uint64(uint32(b.fn.Nodes[lenVal].Imm64))
		if nElems > 64 {
			return ErrFallback
		}
		seg := b.m.DataSegment(int(dataIdx))
		if seg.Mode.Kind != wasm.DataPassive || off+nElems*elemSize > uint64(len(seg.Init)) {
			return ErrFallback
		}
		// Ensure no function in the module can drop this passive data segment.
		if !b.noDataDropChecked {
			b.noDataDropChecked = true
			b.noDataDrop = true
			classifier := wasm.NewModuleInstructionClassifier(b.m, true)
			var imm wasm.InstructionImmediate
			for fi := range b.m.Code {
				body := b.m.Code[fi].BodyBytes
				if len(body) == 0 {
					continue
				}
				rr := wasm.NewReader(body)
				for rr.HasNext() {
					op, err := rr.Byte()
					if err != nil {
						b.noDataDrop = false
						break
					}
					if err := classifier.ClassifyInto(rr, op, &imm); err != nil {
						b.noDataDrop = false
						break
					}
					if op == 0xfc && imm.Subopcode == 9 { // data.drop
						b.noDataDrop = false
						break
					}
				}
				if !b.noDataDrop {
					break
				}
			}
		}
		if !b.noDataDrop {
			return ErrFallback
		}
		objSize := (8 + nElems*elemSize + 7) &^ 7
		if objSize > 65536 || len(b.fn.Nodes)+int(nElems)*2+8 >= MaxNodes {
			return ErrFallback
		}
		b.memEpoch++
		b.memCacheLen = 0
		b.gcEpoch++
		b.fn.HasGCAlloc = true
		allocSub := uint8(2) // ptrFree
		if objSize > 256 {
			allocSub |= 1
		}
		id, err := b.addNode(Node{
			Op: OpGCV6ArrayAlloc, Typ: MtI64, Sub: allocSub,
			Arg0: lenVal, Arg1: NoVal,
			Imm32: typeIdx, Imm64: elemSize,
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
			var cop Op
			switch resMT {
			case MtI32:
				cop = OpConstI32
			case MtI64:
				cop = OpConstI64
			case MtF32:
				cop = OpConstF32
			case MtF64:
				cop = OpConstF64
			default:
				return ErrFallback
			}
			for i := uint64(0); i < nElems; i++ {
				p := off + i*elemSize
				var bits uint64
				switch elemSize {
				case 1:
					bits = uint64(seg.Init[p])
				case 2:
					bits = uint64(binary.LittleEndian.Uint16(seg.Init[p : p+2]))
				case 4:
					bits = uint64(binary.LittleEndian.Uint32(seg.Init[p : p+4]))
				case 8:
					bits = binary.LittleEndian.Uint64(seg.Init[p : p+8])
				}
				cVal, err := b.addConst(cop, resMT, bits)
				if err != nil {
					return err
				}
				if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: stKind, Flags: FlagGCArrayAccess, Arg0: addr, Arg1: cVal, Imm32: uint32(8 + i*elemSize)}); err != nil {
					return err
				}
			}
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
		var elemRK uint8
		isImmutArr := false
		if st, ok := b.m.TypeSubType(typeIdx); ok && st.Comp.Kind == wasm.CompArray {
			isImmutArr = st.Comp.Array.Mut() == wasm.Const
			if ef := st.Comp.Array.Storage(); !ef.Packed() {
				elemRK = b.concreteHeapRefKind(typeIdx, ef.Val())
			}
		}
		getSub := memKind
		if isImmutArr {
			getSub |= MemConstBaseFlag
		}
		if idxNd := &b.fn.Nodes[idx]; idxNd.Op == OpConstI32 {
			elemSize := uint64(MemSizeBytes(memKind))
			off := 8 + uint64(uint32(idxNd.Imm64))*elemSize
			if off+elemSize <= 65536 {
				id, err := b.addNode(Node{Op: OpGCV6StructGet, Typ: resMT, Sub: getSub, Flags: FlagGCArrayAccess, Arg0: addr, Arg1: NoVal, Imm32: uint32(off), IsGCRef: v6types.IsTracedRef(sk), RefKind: elemRK})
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
		id, err := b.addNode(Node{Op: OpGCV6ArrayLoad, Typ: resMT, Sub: getSub, Arg0: payload, Arg1: idx, IsGCRef: v6types.IsTracedRef(sk), RefKind: elemRK})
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
				if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Flags: FlagGCArrayAccess, Arg0: addr, Arg1: val, Imm32: uint32(off)}); err != nil {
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
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Flags: FlagGCArrayAccess, Arg0: elemAddr, Arg1: val, Imm32: 0}); err != nil {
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

	case 16: // array.fill
		typeIdx, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		if len(b.fn.Blocks) >= MaxBlocks-8 || len(b.fn.Nodes) >= MaxNodes-48 {
			return ErrFallback
		}
		sk, ok := b.v6ArrayElemLayout(typeIdx)
		if !ok {
			return ErrFallback
		}
		memKind, _, shift, ok := v6StorageToIRMem(sk, false)
		if !ok {
			return ErrFallback
		}
		if memKind == MemI32U {
			memKind = MemI32
		}
		if v6types.IsTracedRef(sk) && !b.v6ArrayElemIsI31(typeIdx) {
			memKind |= MemRefBarrierFlag
		}
		nVal, err := b.popVal()
		if err != nil {
			return err
		}
		val, err := b.popVal()
		if err != nil {
			return err
		}
		dVal, err := b.popVal()
		if err != nil {
			return err
		}
		ref, err := b.popVal()
		if err != nil {
			return err
		}
		if b.fn.Nodes[ref].RefKind != 2 {
			ref, err = b.addGVNNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: ref, Arg1: NoVal, IsGCRef: b.fn.Nodes[ref].IsGCRef, RefKind: 2}, false)
			if err != nil {
				return err
			}
		}
		addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		arrLen, err := b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: addr, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		d64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: dVal, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		n64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: nVal, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		end64, err := b.addGVNNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: d64, Arg1: n64}, false)
		if err != nil {
			return err
		}
		len64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: arrLen, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		oob, err := b.addGVNNode(Node{Op: OpI64GtU, Typ: MtI32, Arg0: end64, Arg1: len64}, false)
		if err != nil {
			return err
		}
		trapBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		okBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		preBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		loopBlk, err := b.newBlock(b.LoopDepth + 1)
		if err != nil {
			return err
		}
		doneBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		cur := b.curBlk
		b.fn.Blocks[cur].Term = TermBranch
		b.fn.Blocks[cur].TermCond = oob
		b.fn.Blocks[cur].Succ0 = trapBlk
		b.fn.Blocks[cur].Succ1 = okBlk
		b.addEdge(cur, trapBlk)
		b.addEdge(cur, okBlk)
		b.fn.Blocks[trapBlk].Term = TermTrap
		b.fn.Blocks[trapBlk].TermTrapCode = TrapCastFailure

		b.curBlk = okBlk
		b.fn.Blocks[okBlk].Term = TermBranch
		b.fn.Blocks[okBlk].TermCond = nVal
		b.fn.Blocks[okBlk].Succ0 = preBlk
		b.fn.Blocks[okBlk].Succ1 = doneBlk
		b.addEdge(okBlk, preBlk)
		b.addEdge(okBlk, doneBlk)

		b.curBlk = preBlk
		eight, err := b.addConst(OpConstI64, MtI64, 8)
		if err != nil {
			return err
		}
		payload, err := b.addNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: addr, Arg1: eight})
		if err != nil {
			return err
		}
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return err
		}
		b.fn.Blocks[preBlk].Term = TermJump
		b.fn.Blocks[preBlk].Succ0 = loopBlk
		b.addEdge(preBlk, loopBlk)

		b.curBlk = loopBlk
		b.fn.Blocks[loopBlk].IsLoopHdr = true
		b.fn.HasAnyLoop = true
		idxPhiIdx, idxPhi, err := b.createPhi(loopBlk, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		remPhiIdx, remPhi, err := b.createPhi(loopBlk, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		elemAddr, err := b.addNode(Node{Op: OpGCV6ElemAddr, Typ: MtI64, Sub: shift, Arg0: payload, Arg1: idxPhi})
		if err != nil {
			return err
		}
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: memKind, Flags: FlagGCArrayAccess, Arg0: elemAddr, Arg1: val, Imm32: 0}); err != nil {
			return err
		}
		idxNext, err := b.addNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: idxPhi, Arg1: one})
		if err != nil {
			return err
		}
		remNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: remPhi, Arg1: one})
		if err != nil {
			return err
		}
		b.appendPhiInput(idxPhiIdx, preBlk, dVal)
		b.appendPhiInput(idxPhiIdx, loopBlk, idxNext)
		b.appendPhiInput(remPhiIdx, preBlk, nVal)
		b.appendPhiInput(remPhiIdx, loopBlk, remNext)
		b.fn.Blocks[loopBlk].Term = TermBranch
		b.fn.Blocks[loopBlk].TermCond = remNext
		b.fn.Blocks[loopBlk].Succ0 = loopBlk
		b.fn.Blocks[loopBlk].Succ1 = doneBlk
		b.addEdge(loopBlk, loopBlk)
		b.addEdge(loopBlk, doneBlk)

		b.curBlk = doneBlk
		b.memEpoch++
		b.memCacheLen = 0
		return nil

	case 17: // array.copy
		dstType, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		srcType, err := r.U32()
		if err != nil {
			return ErrFallback
		}
		if len(b.fn.Blocks) >= MaxBlocks-12 || len(b.fn.Nodes) >= MaxNodes-64 {
			return ErrFallback
		}
		dstSK, ok := b.v6ArrayElemLayout(dstType)
		if !ok {
			return ErrFallback
		}
		srcSK, ok := b.v6ArrayElemLayout(srcType)
		if !ok {
			return ErrFallback
		}
		dstMemKind, _, dstShift, ok := v6StorageToIRMem(dstSK, false)
		if !ok {
			return ErrFallback
		}
		srcMemKind, srcResMT, _, ok := v6StorageToIRMem(srcSK, false)
		if !ok || MemSizeBytes(dstMemKind) != MemSizeBytes(srcMemKind) {
			return ErrFallback
		}
		if dstMemKind == MemI32U {
			dstMemKind = MemI32
		}
		isTraced := v6types.IsTracedRef(dstSK)
		if isTraced && !b.v6ArrayElemIsI31(dstType) {
			dstMemKind |= MemRefBarrierFlag
		}
		nVal, err := b.popVal()
		if err != nil {
			return err
		}
		sVal, err := b.popVal()
		if err != nil {
			return err
		}
		srcRef, err := b.popVal()
		if err != nil {
			return err
		}
		dVal, err := b.popVal()
		if err != nil {
			return err
		}
		dstRef, err := b.popVal()
		if err != nil {
			return err
		}
		if b.fn.Nodes[dstRef].RefKind != 2 {
			dstRef, err = b.addGVNNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: dstRef, Arg1: NoVal, IsGCRef: b.fn.Nodes[dstRef].IsGCRef, RefKind: 2}, false)
			if err != nil {
				return err
			}
		}
		if b.fn.Nodes[srcRef].RefKind != 2 {
			srcRef, err = b.addGVNNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Arg0: srcRef, Arg1: NoVal, IsGCRef: b.fn.Nodes[srcRef].IsGCRef, RefKind: 2}, false)
			if err != nil {
				return err
			}
		}
		dstAddr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: dstRef, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		srcAddr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: srcRef, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		dstLen, err := b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: dstAddr, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		srcLen, err := b.addGVNNode(Node{Op: OpGCV6ArrayLen, Typ: MtI32, Arg0: srcAddr, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		n64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: nVal, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		d64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: dVal, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		s64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: sVal, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		dEnd64, err := b.addGVNNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: d64, Arg1: n64}, false)
		if err != nil {
			return err
		}
		sEnd64, err := b.addGVNNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: s64, Arg1: n64}, false)
		if err != nil {
			return err
		}
		dLen64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: dstLen, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		sLen64, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: srcLen, Arg1: NoVal}, false)
		if err != nil {
			return err
		}
		oob1, err := b.addGVNNode(Node{Op: OpI64GtU, Typ: MtI32, Arg0: dEnd64, Arg1: dLen64}, false)
		if err != nil {
			return err
		}
		oob2, err := b.addGVNNode(Node{Op: OpI64GtU, Typ: MtI32, Arg0: sEnd64, Arg1: sLen64}, false)
		if err != nil {
			return err
		}
		oob, err := b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: oob1, Arg1: oob2}, false)
		if err != nil {
			return err
		}

		trapBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		okBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		dirBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		fwdPre, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		fwdLoop, err := b.newBlock(b.LoopDepth + 1)
		if err != nil {
			return err
		}
		bwdPre, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}
		bwdLoop, err := b.newBlock(b.LoopDepth + 1)
		if err != nil {
			return err
		}
		doneBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return err
		}

		cur := b.curBlk
		b.fn.Blocks[cur].Term = TermBranch
		b.fn.Blocks[cur].TermCond = oob
		b.fn.Blocks[cur].Succ0 = trapBlk
		b.fn.Blocks[cur].Succ1 = okBlk
		b.addEdge(cur, trapBlk)
		b.addEdge(cur, okBlk)
		b.fn.Blocks[trapBlk].Term = TermTrap
		b.fn.Blocks[trapBlk].TermTrapCode = TrapCastFailure

		b.curBlk = okBlk
		b.fn.Blocks[okBlk].Term = TermBranch
		b.fn.Blocks[okBlk].TermCond = nVal
		b.fn.Blocks[okBlk].Succ0 = dirBlk
		b.fn.Blocks[okBlk].Succ1 = doneBlk
		b.addEdge(okBlk, dirBlk)
		b.addEdge(okBlk, doneBlk)

		b.curBlk = dirBlk
		eight, err := b.addConst(OpConstI64, MtI64, 8)
		if err != nil {
			return err
		}
		dstPayload, err := b.addNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: dstAddr, Arg1: eight})
		if err != nil {
			return err
		}
		srcPayload, err := b.addNode(Node{Op: OpI64Add, Typ: MtI64, Arg0: srcAddr, Arg1: eight})
		if err != nil {
			return err
		}
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return err
		}
		sameArr, err := b.addNode(Node{Op: OpI64Eq, Typ: MtI32, Arg0: dstRef, Arg1: srcRef})
		if err != nil {
			return err
		}
		dGtS, err := b.addNode(Node{Op: OpI32GtU, Typ: MtI32, Arg0: dVal, Arg1: sVal})
		if err != nil {
			return err
		}
		goBwd, err := b.addNode(Node{Op: OpI32And, Typ: MtI32, Arg0: sameArr, Arg1: dGtS})
		if err != nil {
			return err
		}
		b.fn.Blocks[dirBlk].Term = TermBranch
		b.fn.Blocks[dirBlk].TermCond = goBwd
		b.fn.Blocks[dirBlk].Succ0 = bwdPre
		b.fn.Blocks[dirBlk].Succ1 = fwdPre
		b.addEdge(dirBlk, bwdPre)
		b.addEdge(dirBlk, fwdPre)

		b.curBlk = fwdPre
		b.fn.Blocks[fwdPre].Term = TermJump
		b.fn.Blocks[fwdPre].Succ0 = fwdLoop
		b.addEdge(fwdPre, fwdLoop)

		b.curBlk = fwdLoop
		b.fn.Blocks[fwdLoop].IsLoopHdr = true
		b.fn.HasAnyLoop = true
		fdPhiIdx, fdPhi, err := b.createPhi(fwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		fsPhiIdx, fsPhi, err := b.createPhi(fwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		frPhiIdx, frPhi, err := b.createPhi(fwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		fVal, err := b.addNode(Node{Op: OpGCV6ArrayLoad, Typ: srcResMT, Sub: srcMemKind, Arg0: srcPayload, Arg1: fsPhi, IsGCRef: isTraced})
		if err != nil {
			return err
		}
		fDstElem, err := b.addNode(Node{Op: OpGCV6ElemAddr, Typ: MtI64, Sub: dstShift, Arg0: dstPayload, Arg1: fdPhi})
		if err != nil {
			return err
		}
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: dstMemKind, Flags: FlagGCArrayAccess, Arg0: fDstElem, Arg1: fVal, Imm32: 0}); err != nil {
			return err
		}
		fdNext, err := b.addNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: fdPhi, Arg1: one})
		if err != nil {
			return err
		}
		fsNext, err := b.addNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: fsPhi, Arg1: one})
		if err != nil {
			return err
		}
		frNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: frPhi, Arg1: one})
		if err != nil {
			return err
		}
		b.appendPhiInput(fdPhiIdx, fwdPre, dVal)
		b.appendPhiInput(fdPhiIdx, fwdLoop, fdNext)
		b.appendPhiInput(fsPhiIdx, fwdPre, sVal)
		b.appendPhiInput(fsPhiIdx, fwdLoop, fsNext)
		b.appendPhiInput(frPhiIdx, fwdPre, nVal)
		b.appendPhiInput(frPhiIdx, fwdLoop, frNext)
		b.fn.Blocks[fwdLoop].Term = TermBranch
		b.fn.Blocks[fwdLoop].TermCond = frNext
		b.fn.Blocks[fwdLoop].Succ0 = fwdLoop
		b.fn.Blocks[fwdLoop].Succ1 = doneBlk
		b.addEdge(fwdLoop, fwdLoop)
		b.addEdge(fwdLoop, doneBlk)

		b.curBlk = bwdPre
		nMinus1, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: nVal, Arg1: one})
		if err != nil {
			return err
		}
		dLast, err := b.addNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: dVal, Arg1: nMinus1})
		if err != nil {
			return err
		}
		sLast, err := b.addNode(Node{Op: OpI32Add, Typ: MtI32, Arg0: sVal, Arg1: nMinus1})
		if err != nil {
			return err
		}
		b.fn.Blocks[bwdPre].Term = TermJump
		b.fn.Blocks[bwdPre].Succ0 = bwdLoop
		b.addEdge(bwdPre, bwdLoop)

		b.curBlk = bwdLoop
		b.fn.Blocks[bwdLoop].IsLoopHdr = true
		bdPhiIdx, bdPhi, err := b.createPhi(bwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		bsPhiIdx, bsPhi, err := b.createPhi(bwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		brPhiIdx, brPhi, err := b.createPhi(bwdLoop, 0xffff, MtI32, 2)
		if err != nil {
			return err
		}
		bVal, err := b.addNode(Node{Op: OpGCV6ArrayLoad, Typ: srcResMT, Sub: srcMemKind, Arg0: srcPayload, Arg1: bsPhi, IsGCRef: isTraced})
		if err != nil {
			return err
		}
		bDstElem, err := b.addNode(Node{Op: OpGCV6ElemAddr, Typ: MtI64, Sub: dstShift, Arg0: dstPayload, Arg1: bdPhi})
		if err != nil {
			return err
		}
		if _, err := b.addNode(Node{Op: OpGCV6StructSet, Typ: MtNone, Sub: dstMemKind, Flags: FlagGCArrayAccess, Arg0: bDstElem, Arg1: bVal, Imm32: 0}); err != nil {
			return err
		}
		bdNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: bdPhi, Arg1: one})
		if err != nil {
			return err
		}
		bsNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: bsPhi, Arg1: one})
		if err != nil {
			return err
		}
		brNext, err := b.addNode(Node{Op: OpI32Sub, Typ: MtI32, Arg0: brPhi, Arg1: one})
		if err != nil {
			return err
		}
		b.appendPhiInput(bdPhiIdx, bwdPre, dLast)
		b.appendPhiInput(bdPhiIdx, bwdLoop, bdNext)
		b.appendPhiInput(bsPhiIdx, bwdPre, sLast)
		b.appendPhiInput(bsPhiIdx, bwdLoop, bsNext)
		b.appendPhiInput(brPhiIdx, bwdPre, nVal)
		b.appendPhiInput(brPhiIdx, bwdLoop, brNext)
		b.fn.Blocks[bwdLoop].Term = TermBranch
		b.fn.Blocks[bwdLoop].TermCond = brNext
		b.fn.Blocks[bwdLoop].Succ0 = bwdLoop
		b.fn.Blocks[bwdLoop].Succ1 = doneBlk
		b.addEdge(bwdLoop, bwdLoop)
		b.addEdge(bwdLoop, doneBlk)

		b.curBlk = doneBlk
		b.memEpoch++
		b.memCacheLen = 0
		return nil

	case 20, 21: // ref.test, ref.test_null
		exactTarget, heap, err := r.RefHeapType()
		if err != nil {
			return ErrFallback
		}
		if !exactTarget && heap < 0 {
			ref, err := b.popVal()
			if err != nil {
				return err
			}
			id, ok, err := b.lowerV6AbstractRefTest(ref, heap, sub == 21)
			if err != nil {
				return err
			}
			if !ok {
				return ErrFallback
			}
			b.pushVal(id)
			return nil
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
		} else {
			if rk == 3 {
				flags |= 128 // statically non-null abstract ref
			}
			if !nonFinal {
				if b.curBlk == b.nonI31Blk && ref == b.nonI31Val {
					flags |= 4 // skip i31 tag check (proven non-i31 on br_on_cast i31 fallthrough)
				}
				if b.moduleHasNoExternRef() {
					flags |= 8 // skip externref tag check (module cannot produce externrefs)
				}
				if flags&(4|8) == (4 | 8) {
					flags |= 64
				}
			}
		}
		if !nonFinal && flags&(64|128) == (64|128) {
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
			id, err := b.addGVNNode(Node{Op: OpI32Eq, Typ: MtI32, Arg0: objHdr, Arg1: expHdr}, false)
			if err != nil {
				return err
			}
			b.pushVal(id)
			return nil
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
		if !exactTarget && heap < 0 {
			ref, err := b.popVal()
			if err != nil {
				return err
			}
			id, ok, err := b.lowerV6AbstractRefCast(ref, heap, sub == 23)
			if err != nil {
				return err
			}
			if !ok {
				return ErrFallback
			}
			if !b.unreachable {
				b.pushVal(id)
			}
			return nil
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
		} else {
			if rk == 3 {
				flags |= 128 // statically non-null abstract ref
			}
			if !nonFinal {
				if b.curBlk == b.nonI31Blk && ref == b.nonI31Val {
					flags |= 4 // skip i31 tag check (proven non-i31 on br_on_cast i31 fallthrough)
				}
				if b.moduleHasNoExternRef() {
					flags |= 8 // skip externref tag check (module cannot produce externrefs)
				}
				if flags&(4|8) == (4 | 8) {
					flags |= 64
				}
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
		isAbstractTarget := !exact2 && heap2 < 0
		isI31Target := !exact2 && heap2 == -20 // HeapI31 (0x6c)
		var typeIdx uint32
		var nonFinal bool
		var depth uint8
		if !isAbstractTarget {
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
			if int(fr.paramCount) > len(pVals) || len(b.valStack) < int(fr.paramCount)-1 {
				return ErrFallback
			}
			nExtra := int(fr.paramCount) - 1
			copy(pVals[:nExtra], b.valStack[len(b.valStack)-nExtra:])
			pVals[nExtra] = ref
			pSlice = pVals[:fr.paramCount]
		} else if fr.kind != 2 && fr.resCount > 1 {
			nExtra := int(fr.resCount) - 1
			if len(b.valStack) < nExtra {
				return ErrFallback
			}
			copy(pVals[:nExtra], b.valStack[len(b.valStack)-nExtra:])
			pVals[nExtra] = ref
			pSlice = pVals[:fr.resCount]
		} else if fr.kind != 2 && fr.resType != MtNone {
			v = ref
		}
		var cond uint16
		if isAbstractTarget {
			var ok bool
			cond, ok, err = b.lowerV6AbstractRefTest(ref, heap2, castFlags&0x02 != 0)
			if err != nil {
				return err
			}
			if !ok {
				return ErrFallback
			}
			if isI31Target && castFlags&0x02 == 0 && sub == 24 && (v != NoVal || len(pSlice) > 0) {
				// Taken branch of br_on_cast to non-null (ref i31): tag non-null
				// so downstream i31.get_s/u elides the redundant null check!
				nn, err := b.addNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Sub: 1, Arg0: ref, Arg1: NoVal, RefKind: 3})
				if err != nil {
					return err
				}
				if len(pSlice) > 0 {
					pSlice[len(pSlice)-1] = nn
				} else {
					v = nn
				}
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
			} else if rk == 3 {
				testFlags |= 128 // statically non-null abstract ref
			}
			if heap1 >= 0 || heap1 == -21 || heap1 == -22 {
				// Source heap type in br_on_cast is a concrete struct/array type
				// (or abstract struct/array): value cannot be i31 or externref!
				testFlags |= 64
			} else if !nonFinal && testFlags&64 == 0 {
				if b.curBlk == b.nonI31Blk && ref == b.nonI31Val {
					testFlags |= 4
				}
				if b.moduleHasNoExternRef() {
					testFlags |= 8
				}
				if testFlags&(4|8) == (4 | 8) {
					testFlags |= 64
				}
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

	case 28: // ref.i31: zero-extended 32-bit ((uint32(v) << 1) | 1), always non-null (bit 0 == 1)
		v, err := b.popVal()
		if err != nil {
			return err
		}
		if vn := &b.fn.Nodes[v]; vn.Op == OpConstI32 {
			res, err := b.addConst(OpConstI64, MtI64, uint64((uint32(vn.Imm64)<<1)|1))
			if err != nil {
				return err
			}
			b.fn.Nodes[res].RefKind = 3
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
		res, err := b.addGVNNode(Node{Op: OpI64ExtendI32U, Typ: MtI64, Arg0: tagged, Arg1: NoVal, RefKind: 3}, false)
		if err != nil {
			return err
		}
		b.pushVal(res)
		return nil

	case 26, 27: // any.convert_extern, extern.convert_any (0-insn identity in unified v6 WasmRef ABI)
		if len(b.valStack) == 0 {
			return ErrFallback
		}
		if b.v6AllocMode {
			top := b.valStack[len(b.valStack)-1]
			if top != NoVal && int(top) < len(b.fn.Nodes) {
				b.fn.Nodes[top].IsGCRef = true
			}
		}
		return nil

	case 29, 30: // i31.get_s, i31.get_u
		v, err := b.popVal()
		if err != nil {
			return err
		}
		if vn := &b.fn.Nodes[v]; vn.Op == OpConstI64 && vn.Imm64 != 0 {
			var c uint32
			if sub == 29 {
				c = uint32(int32(uint32(vn.Imm64)) >> 1)
			} else {
				c = uint32(vn.Imm64) >> 1
			}
			res, err := b.addConst(OpConstI32, MtI32, uint64(c))
			if err != nil {
				return err
			}
			b.pushVal(res)
			return nil
		} else if vn.Op == OpI64ExtendI32U && vn.Arg0 != NoVal {
			if orN := &b.fn.Nodes[vn.Arg0]; orN.Op == OpI32Or && orN.Arg0 != NoVal && orN.Arg1 != NoVal &&
				b.fn.Nodes[orN.Arg1].Op == OpConstI32 && b.fn.Nodes[orN.Arg1].Imm64 == 1 {
				if shlN := &b.fn.Nodes[orN.Arg0]; shlN.Op == OpI32Shl && shlN.Arg0 != NoVal && shlN.Arg1 != NoVal &&
					b.fn.Nodes[shlN.Arg1].Op == OpConstI32 && b.fn.Nodes[shlN.Arg1].Imm64 == 1 {
					if sub == 30 {
						mask, err := b.addConst(OpConstI32, MtI32, 0x7fffffff)
						if err != nil {
							return err
						}
						res, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: shlN.Arg0, Arg1: mask}, false)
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
					res, err := b.addGVNNode(Node{Op: OpI32ShrS, Typ: MtI32, Arg0: orN.Arg0, Arg1: one}, false)
					if err != nil {
						return err
					}
					b.pushVal(res)
					return nil
				}
			}
		}
		nv := v
		if b.fn.Nodes[v].RefKind != 2 && b.fn.Nodes[v].RefKind != 3 {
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

// collectDeclaredLocalFuncRefs returns a boolean slice indexed by local function
// index reporting which local functions appear in Wasm's C.refs set (element
// segments, global/table init expressions, or exports). By Wasm validation rules,
// no other function can ever be materialized as a funcref / typed ref $t value.
func collectDeclaredLocalFuncRefs(m *wasm.Module) []bool {
	n := len(m.Code)
	declared := make([]bool, n)
	if n == 0 {
		return declared
	}
	imported := m.ImportedFuncCount()
	mark := func(fidx uint32) {
		li := int(fidx) - imported
		if li >= 0 && li < n {
			declared[li] = true
		}
	}
	var classifier wasm.ModuleInstructionClassifier
	classifierInit := false
	scanExpr := func(e *wasm.Expr) {
		if e == nil {
			return
		}
		if len(e.BodyBytes) > 0 {
			if !classifierInit {
				classifier = wasm.NewModuleInstructionClassifier(m, true)
				classifierInit = true
			}
			r := wasm.NewReader(e.BodyBytes)
			var imm wasm.InstructionImmediate
			for r.HasNext() {
				op, err := r.Byte()
				if err != nil {
					break
				}
				if op == 0xd2 { // ref.func
					idx, err := r.U32()
					if err != nil {
						break
					}
					mark(idx)
					continue
				}
				if classifier.ClassifyInto(r, op, &imm) != nil {
					break
				}
			}
			return
		}
		for _, ins := range e.Instrs {
			if ins.Kind == wasm.InstrRefFunc {
				mark(ins.Index)
			}
		}
	}
	for i := range m.Elements {
		el := &m.Elements[i]
		for _, fi := range el.Kind.Funcs {
			mark(uint32(fi))
		}
		for j := range el.Kind.Exprs {
			scanExpr(&el.Kind.Exprs[j])
		}
	}
	for i := range m.Globals {
		scanExpr(&m.Globals[i].Init)
	}
	for i := range m.Tables {
		if m.Tables[i].Init != nil {
			scanExpr(m.Tables[i].Init)
		}
	}
	for _, exp := range m.Exports {
		if exp.Index.Kind == wasm.ExternFunc {
			mark(exp.Index.Index)
		}
	}
	return declared
}

func (b *zColdBuilder) closedWorldCallRefTargets(typeIdx uint32, maxTargets int) ([]int, bool) {
	if !b.moduleOnlyInternalFuncRefs() || maxTargets <= 0 {
		return nil, false
	}
	declared := collectDeclaredLocalFuncRefs(b.m)
	reqRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: typeIdx}), false)
	var targets []int
	for i := range b.m.Code {
		if !declared[i] {
			continue
		}
		if i >= len(b.m.FuncTypes) {
			return nil, false
		}
		ftIdx := b.m.FuncTypes[i].Index
		actRef := wasm.Ref(false, wasm.IndexedHeap(wasm.TypeIdx{Index: ftIdx}), false)
		if b.m.ReferenceTypeSubtype(actRef, reqRef) {
			targets = append(targets, i)
			if len(targets) > maxTargets {
				return nil, false
			}
		}
	}
	return targets, len(targets) > 0
}

// ModuleHasNoExternRef reports whether m cannot produce or import any externref
// value, allowing v6 GC casts to skip the externref tag check.
func ModuleHasNoExternRef(m *wasm.Module) bool {
	if m == nil || len(m.Imports) != 0 {
		return false
	}
	resolveRec := func(ownerTypeIdx uint32, tidx wasm.TypeIdx) uint32 {
		if !tidx.Rec {
			return tidx.Index
		}
		var base uint32
		for _, g := range m.Types {
			n := uint32(len(g.SubTypes))
			if ownerTypeIdx < base+n {
				return base + tidx.Index
			}
			base += n
		}
		return tidx.Index
	}
	visited := make(map[uint32]bool)
	var heapMayContainExtern func(ownerTypeIdx uint32, ht wasm.HeapType) bool
	var valMayContainExtern func(ownerTypeIdx uint32, vt wasm.ValType) bool
	heapMayContainExtern = func(ownerTypeIdx uint32, ht wasm.HeapType) bool {
		switch ht.Kind() {
		case wasm.HeapAbs:
			abs := ht.Abs()
			return abs == wasm.HeapExtern || abs == wasm.HeapNoExtern || abs == wasm.HeapAny ||
				abs == wasm.HeapEq || abs == wasm.HeapStruct || abs == wasm.HeapArray
		case wasm.HeapTypeIndex:
			flatIdx := resolveRec(ownerTypeIdx, ht.Type())
			if visited[flatIdx] {
				return false
			}
			visited[flatIdx] = true
			st, ok := m.TypeSubType(flatIdx)
			if !ok || !st.Final {
				return true
			}
			switch st.Comp.Kind {
			case wasm.CompStruct:
				for _, fld := range st.Comp.Fields {
					s := fld.Storage()
					if !s.Packed() && valMayContainExtern(flatIdx, s.Val()) {
						return true
					}
				}
			case wasm.CompArray:
				s := st.Comp.Array.Storage()
				if !s.Packed() && valMayContainExtern(flatIdx, s.Val()) {
					return true
				}
			case wasm.CompFunc:
				for _, rt := range st.Comp.Results {
					if valMayContainExtern(flatIdx, rt) {
						return true
					}
				}
			default:
				return true
			}
			return false
		default:
			return true
		}
	}
	valMayContainExtern = func(ownerTypeIdx uint32, vt wasm.ValType) bool {
		if vt.Kind() != wasm.ValRef {
			return false
		}
		return heapMayContainExtern(ownerTypeIdx, vt.Ref().Heap())
	}
	for _, exp := range m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternFunc:
			fi := int(exp.Index.Index) - m.ImportedFuncCount()
			if ft, ok := m.LocalFuncType(fi); ok {
				for _, pt := range ft.Params {
					if valMayContainExtern(0, pt) {
						return false
					}
				}
			}
		case wasm.ExternGlobal:
			gt, ok := m.GlobalTypeByIndex(exp.Index.Index)
			if !ok {
				return false
			}
			if gt.Type.Kind() == wasm.ValRef && (gt.Mutable || valMayContainExtern(0, gt.Type)) {
				return false
			}
		case wasm.ExternTable:
			tt, ok := m.TableType(exp.Index.Index)
			if !ok || heapMayContainExtern(0, tt.Ref.Heap()) {
				return false
			}
		}
	}
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	var imm wasm.InstructionImmediate
	for i := range m.Code {
		r := wasm.NewReader(m.Code[i].BodyBytes)
		for r.Offset() < len(m.Code[i].BodyBytes) {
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
			if err := classifier.ClassifyInto(r, op, &imm); err != nil {
				return false
			}
		}
	}
	return true
}

func (b *zColdBuilder) moduleHasNoExternRef() bool {
	if b.noExternRefChecked {
		return b.noExternRef
	}
	b.noExternRefChecked = true
	b.noExternRef = ModuleHasNoExternRef(b.m)
	return b.noExternRef
}

func (b *zColdBuilder) lowerV6AbstractRefTest(ref uint16, heap int64, nullable bool) (uint16, bool, error) {
	switch heap {
	case -15, -14, -13: // none, nofunc, noextern
		if !nullable {
			c, err := b.addConst(OpConstI32, MtI32, 0)
			return c, true, err
		}
		id, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal}, false)
		return id, true, err

	case -18, -17, -16: // any, extern, func
		if nullable {
			c, err := b.addConst(OpConstI32, MtI32, 1)
			return c, true, err
		}
		zero, err := b.addConst(OpConstI64, MtI64, 0)
		if err != nil {
			return NoVal, false, err
		}
		id, err := b.addGVNNode(Node{Op: OpI64Ne, Typ: MtI32, Arg0: ref, Arg1: zero}, false)
		return id, true, err

	case -20: // i31: bit 0 == 1 (or null if nullable)
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return NoVal, false, err
		}
		cond, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ref, Arg1: one}, false)
		if err != nil {
			return NoVal, false, err
		}
		if nullable {
			isNull, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal}, false)
			if err != nil {
				return NoVal, false, err
			}
			cond, err = b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: cond, Arg1: isNull}, false)
			if err != nil {
				return NoVal, false, err
			}
		}
		return cond, true, nil

	case -19: // eq: i31 | struct | array (excludes extern handles >= ExternValBase)
		if b.moduleHasNoExternRef() {
			if nullable {
				c, err := b.addConst(OpConstI32, MtI32, 1)
				return c, true, err
			}
			zero, err := b.addConst(OpConstI64, MtI64, 0)
			if err != nil {
				return NoVal, false, err
			}
			id, err := b.addGVNNode(Node{Op: OpI64Ne, Typ: MtI32, Arg0: ref, Arg1: zero}, false)
			return id, true, err
		}
		one, err := b.addConst(OpConstI32, MtI32, 1)
		if err != nil {
			return NoVal, false, err
		}
		isI31, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ref, Arg1: one}, false)
		if err != nil {
			return NoVal, false, err
		}
		minC, err := b.addConst(OpConstI64, MtI64, uint64(v6types.HeapRefMin))
		if err != nil {
			return NoVal, false, err
		}
		rngC, err := b.addConst(OpConstI64, MtI64, uint64(v6types.ExternValBase-v6types.HeapRefMin))
		if err != nil {
			return NoVal, false, err
		}
		subV, err := b.addGVNNode(Node{Op: OpI64Sub, Typ: MtI64, Arg0: ref, Arg1: minC}, false)
		if err != nil {
			return NoVal, false, err
		}
		inHeap, err := b.addGVNNode(Node{Op: OpI64LtU, Typ: MtI32, Arg0: subV, Arg1: rngC}, false)
		if err != nil {
			return NoVal, false, err
		}
		cond, err := b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: isI31, Arg1: inHeap}, false)
		if err != nil {
			return NoVal, false, err
		}
		if nullable {
			isNull, err := b.addGVNNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal}, false)
			if err != nil {
				return NoVal, false, err
			}
			cond, err = b.addGVNNode(Node{Op: OpI32Or, Typ: MtI32, Arg0: cond, Arg1: isNull}, false)
			if err != nil {
				return NoVal, false, err
			}
		}
		return cond, true, nil

	case -21, -22: // struct (-21) or array (-22)
		rk := b.fn.Nodes[ref].RefKind
		if rk == 2 {
			addr, err := b.addGVNNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal}, false)
			if err != nil {
				return NoVal, false, err
			}
			hdr, err := b.addGVNNode(Node{Op: OpGCV6StructGet, Typ: MtI32, Sub: MemI32 | MemConstBaseFlag, Arg0: addr, Arg1: NoVal, Imm32: 0}, false)
			if err != nil {
				return NoVal, false, err
			}
			flagC, err := b.addConst(OpConstI32, MtI32, uint64(v6types.HeaderFlagIsArray))
			if err != nil {
				return NoVal, false, err
			}
			masked, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: hdr, Arg1: flagC}, false)
			if err != nil {
				return NoVal, false, err
			}
			if heap == -21 {
				id, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: masked, Arg1: NoVal}, false)
				return id, true, err
			}
			zero32, err := b.addConst(OpConstI32, MtI32, 0)
			if err != nil {
				return NoVal, false, err
			}
			id, err := b.addGVNNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: masked, Arg1: zero32}, false)
			return id, true, err
		}
		var isHeapObj uint16
		var err error
		if rk == 1 {
			zero64, err := b.addConst(OpConstI64, MtI64, 0)
			if err != nil {
				return NoVal, false, err
			}
			isHeapObj, err = b.addGVNNode(Node{Op: OpI64Ne, Typ: MtI32, Arg0: ref, Arg1: zero64}, false)
			if err != nil {
				return NoVal, false, err
			}
		} else {
			one, err := b.addConst(OpConstI32, MtI32, 1)
			if err != nil {
				return NoVal, false, err
			}
			odd, err := b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: ref, Arg1: one}, false)
			if err != nil {
				return NoVal, false, err
			}
			notOdd, err := b.addGVNNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: odd, Arg1: NoVal}, false)
			if err != nil {
				return NoVal, false, err
			}
			minC, err := b.addConst(OpConstI64, MtI64, uint64(v6types.HeapRefMin))
			if err != nil {
				return NoVal, false, err
			}
			rngC, err := b.addConst(OpConstI64, MtI64, uint64(v6types.ExternValBase-v6types.HeapRefMin))
			if err != nil {
				return NoVal, false, err
			}
			subV, err := b.addGVNNode(Node{Op: OpI64Sub, Typ: MtI64, Arg0: ref, Arg1: minC}, false)
			if err != nil {
				return NoVal, false, err
			}
			inHeap, err := b.addGVNNode(Node{Op: OpI64LtU, Typ: MtI32, Arg0: subV, Arg1: rngC}, false)
			if err != nil {
				return NoVal, false, err
			}
			isHeapObj, err = b.addGVNNode(Node{Op: OpI32And, Typ: MtI32, Arg0: notOdd, Arg1: inHeap}, false)
			if err != nil {
				return NoVal, false, err
			}
		}
		loadBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return NoVal, false, err
		}
		nonHeapBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return NoVal, false, err
		}
		mergeBlk, err := b.newBlock(b.LoopDepth)
		if err != nil {
			return NoVal, false, err
		}
		cur := b.curBlk
		b.fn.Blocks[cur].Term = TermBranch
		b.fn.Blocks[cur].TermCond = isHeapObj
		b.fn.Blocks[cur].Succ0 = loadBlk
		b.fn.Blocks[cur].Succ1 = nonHeapBlk
		b.addEdge(cur, loadBlk)
		b.addEdge(cur, nonHeapBlk)

		gvnMark := len(b.gvnUndo)
		b.curBlk = loadBlk
		addr, err := b.addNode(Node{Op: OpGCV6Decode, Typ: MtI64, Arg0: ref, Arg1: NoVal})
		if err != nil {
			return NoVal, false, err
		}
		hdr, err := b.addNode(Node{Op: OpGCV6StructGet, Typ: MtI32, Sub: MemI32 | MemConstBaseFlag, Arg0: addr, Arg1: NoVal, Imm32: 0})
		if err != nil {
			return NoVal, false, err
		}
		flagC, err := b.addConst(OpConstI32, MtI32, uint64(v6types.HeaderFlagIsArray))
		if err != nil {
			return NoVal, false, err
		}
		masked, err := b.addNode(Node{Op: OpI32And, Typ: MtI32, Arg0: hdr, Arg1: flagC})
		if err != nil {
			return NoVal, false, err
		}
		var heapRes uint16
		if heap == -21 {
			heapRes, err = b.addNode(Node{Op: OpI32Eqz, Typ: MtI32, Arg0: masked, Arg1: NoVal})
		} else {
			zero32, errZ := b.addConst(OpConstI32, MtI32, 0)
			if errZ != nil {
				return NoVal, false, errZ
			}
			heapRes, err = b.addNode(Node{Op: OpI32Ne, Typ: MtI32, Arg0: masked, Arg1: zero32})
		}
		if err != nil {
			return NoVal, false, err
		}
		b.fn.Blocks[loadBlk].Term = TermJump
		b.fn.Blocks[loadBlk].Succ0 = mergeBlk
		b.addEdge(loadBlk, mergeBlk)
		b.gvnUnwind(gvnMark)

		b.curBlk = nonHeapBlk
		var nonHeapRes uint16
		if nullable {
			nonHeapRes, err = b.addNode(Node{Op: OpI64Eqz, Typ: MtI32, Arg0: ref, Arg1: NoVal})
		} else {
			nonHeapRes, err = b.addConst(OpConstI32, MtI32, 0)
		}
		if err != nil {
			return NoVal, false, err
		}
		b.fn.Blocks[nonHeapBlk].Term = TermJump
		b.fn.Blocks[nonHeapBlk].Succ0 = mergeBlk
		b.addEdge(nonHeapBlk, mergeBlk)
		b.gvnUnwind(gvnMark)

		b.curBlk = mergeBlk
		pi, phiVal, err := b.createPhi(mergeBlk, 0xFFFF, MtI32, 2)
		if err != nil {
			return NoVal, false, err
		}
		b.appendPhiInput(pi, loadBlk, heapRes)
		b.appendPhiInput(pi, nonHeapBlk, nonHeapRes)
		return phiVal, true, nil

	default:
		return NoVal, false, nil
	}
}

// lowerV6AbstractRefCast lowers ref.cast / ref.cast_null against any abstract
// heap type (-13..-22) with out-of-line TrapCastFailure blocks and RefKind refinement.
func (b *zColdBuilder) lowerV6AbstractRefCast(ref uint16, heap int64, nullable bool) (uint16, bool, error) {
	isGCRef := b.fn.Nodes[ref].IsGCRef
	switch heap {
	case -18, -17, -16: // any, extern, func
		if nullable {
			return ref, true, nil
		}
	case -15, -14, -13: // none, nofunc, noextern
		if !nullable {
			b.fn.Blocks[b.curBlk].Term = TermTrap
			b.fn.Blocks[b.curBlk].TermTrapCode = TrapCastFailure
			b.unreachable = true
			return NoVal, true, nil
		}
	}
	cond, ok, err := b.lowerV6AbstractRefTest(ref, heap, nullable)
	if err != nil || !ok {
		return NoVal, ok, err
	}
	okBlk, err := b.newBlock(b.LoopDepth)
	if err != nil {
		return NoVal, false, err
	}
	trapBlk, err := b.newBlock(b.LoopDepth)
	if err != nil {
		return NoVal, false, err
	}
	cur := b.curBlk
	b.fn.Blocks[cur].Term = TermBranch
	b.fn.Blocks[cur].TermCond = cond
	b.fn.Blocks[cur].Succ0 = okBlk
	b.fn.Blocks[cur].Succ1 = trapBlk
	b.addEdge(cur, okBlk)
	b.addEdge(cur, trapBlk)
	b.fn.Blocks[trapBlk].Term = TermTrap
	b.fn.Blocks[trapBlk].TermTrapCode = TrapCastFailure
	b.carryCaches(cur, okBlk)
	b.curBlk = okBlk

	var resRK uint8
	switch heap {
	case -21, -22: // struct or array
		if nullable {
			resRK = 1
		} else {
			resRK = 2
		}
	default:
		if !nullable {
			resRK = 3 // statically non-null (e.g. non-null i31 -> elides i31.get null check)
		}
	}
	if resRK != 0 && b.fn.Nodes[ref].RefKind != resRK {
		nn, err := b.addNode(Node{Op: OpGCV6AsNonNull, Typ: MtI64, Sub: 1, Arg0: ref, Arg1: NoVal, IsGCRef: isGCRef, RefKind: resRK})
		if err != nil {
			return NoVal, false, err
		}
		return nn, true, nil
	}
	return ref, true, nil
}
