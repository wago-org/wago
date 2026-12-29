// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	v6types "github.com/wago-org/wago/internal/gc/types"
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

func resolveV6RecTypeIdx(m *wasm.Module, ownerTypeIdx uint32, tidx wasm.TypeIdx) uint32 {
	if !tidx.Rec || m == nil {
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

// ComputeV6FuncNoGC computes per-local-function transitive no-GC and read-only
// summaries for v6 GC modules. Functions marked noGC can never trigger a
// collection along any transitive call path, so GC-reference locals can stay in
// callee-saved GP registers and bypass GC frame-root spills/reloads.
func ComputeV6FuncNoGC(m *wasm.Module, layouts []codegen.GCTypeLayout) ([]bool, []bool) {
	n := len(m.Code)
	if n == 0 {
		return nil, nil
	}
	importedFuncs := uint32(m.ImportedFuncCount())
	canGC := make([]bool, n)
	mutates := make([]bool, n)
	edges := make([][]int, n)

	isInlineStructField := func(typeIdx, fieldIdx uint32, isSet bool) bool {
		if int(typeIdx) >= len(layouts) {
			return false
		}
		lay := layouts[typeIdx]
		if lay.Type == nil || lay.Type.Comp.Kind != wasm.CompStruct || int(fieldIdx) >= len(lay.FieldLayout) {
			return false
		}
		var off uint32 = v6types.ObjectHeaderSize
		for i := uint32(0); i <= fieldIdx; i++ {
			sk, ok := gcStorageToV6Storage(lay.FieldLayout[i].Storage)
			if !ok || sk == v6types.StorageV128 {
				return false
			}
			align := v6types.StorageAlign(sk)
			sz := v6types.StorageSize(sk)
			off = (off + align - 1) &^ (align - 1)
			if i == fieldIdx {
				if off >= 16380 || (sz == 1 && off >= 4096) || (sz == 2 && off >= 8190) {
					return false
				}
				if isSet {
					if sz != 4 && sz != 8 {
						return false
					}
					if v6types.IsTracedRef(sk) && !v6FieldIsI31(lay.Type.Comp.Fields[fieldIdx]) {
						return false
					}
				}
				return true
			}
			off += sz
		}
		return false
	}
	isInlineArrayElem := func(typeIdx uint32, isSet bool) bool {
		if int(typeIdx) >= len(layouts) {
			return false
		}
		lay := layouts[typeIdx]
		if lay.Type == nil || lay.Type.Comp.Kind != wasm.CompArray {
			return false
		}
		sk, ok := gcStorageToV6Storage(lay.ElemLayout.Storage)
		if !ok || sk == v6types.StorageV128 {
			return false
		}
		if isSet && v6types.IsTracedRef(sk) && !v6FieldIsI31(lay.Type.Comp.Array) {
			return false
		}
		return true
	}
	isInlineCastTarget := func(heap int64) bool {
		if heap < 0 {
			switch heap {
			case -20, -15, -18, -19, -21, -22:
				return true
			default:
				return false
			}
		}
		tidx := uint32(heap)
		if tidx > 4095 {
			return false
		}
		st, ok := m.TypeSubType(tidx)
		if !ok || (st.Comp.Kind != wasm.CompStruct && st.Comp.Kind != wasm.CompArray) {
			return false
		}
		depth := 0
		cur := st
		curIdx := tidx
		for len(cur.Supers) > 0 {
			depth++
			if depth >= gc.NativeInstanceViewV6SuperDisplayMaxDepth {
				return false
			}
			nextIdx := resolveV6RecTypeIdx(m, curIdx, cur.Supers[0])
			next, ok := m.TypeSubType(nextIdx)
			if !ok {
				return false
			}
			cur = next
			curIdx = nextIdx
		}
		return true
	}

	for i := 0; i < n; i++ {
		r := wasm.NewReader(m.Code[i].BodyBytes)
		var localEdges []int
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				canGC[i] = true
				break
			}
			switch op {
			case 0x00, 0x01, 0x05, 0x0B, 0x0F, 0x1A, 0x1B, 0xD1, 0xD3, 0xD4:
			case 0x02, 0x03, 0x04: // block, loop, if
				if nb, ok := r.Peek(); ok && (nb == 0x63 || nb == 0x64) {
					_, _ = r.Byte()
					if _, _, err := r.RefHeapType(); err != nil {
						canGC[i] = true
					}
				} else if _, err := r.I64(); err != nil {
					canGC[i] = true
				}
			case 0x0C, 0x0D, 0xD5, 0xD6: // br, br_if, br_on_null, br_on_non_null
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x0E: // br_table
				cnt, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				for j := uint32(0); j <= cnt; j++ {
					if _, err := r.U32(); err != nil {
						canGC[i] = true
						break
					}
				}
			case 0x10, 0x12: // call, return_call
				callee, err := r.U32()
				if err != nil || callee < importedFuncs || int(callee-importedFuncs) >= n {
					canGC[i] = true
					break
				}
				cLocal := int(callee - importedFuncs)
				if cLocal != i {
					localEdges = append(localEdges, cLocal)
				}
			case 0x1C: // select t* (conservative)
				canGC[i] = true
			case 0xD0: // ref.null
				if _, _, err := r.RefHeapType(); err != nil {
					canGC[i] = true
				}
			case 0x20, 0x21, 0x22, 0x23, 0x25, 0x3F, 0xD2:
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x24: // global.set
				mutates[i] = true
				if _, err := r.U32(); err != nil {
					canGC[i] = true
				}
			case 0x28, 0x29, 0x2A, 0x2B, 0x2C, 0x2D, 0x2E, 0x2F,
				0x30, 0x31, 0x32, 0x33, 0x34, 0x35,
				0x36, 0x37, 0x38, 0x39, 0x3A, 0x3B, 0x3C, 0x3D, 0x3E:
				if op >= 0x36 {
					mutates[i] = true
				}
				align, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				if align&0x40 != 0 {
					if _, err := r.U32(); err != nil {
						canGC[i] = true
						break
					}
				}
				if _, err := r.U64(); err != nil {
					canGC[i] = true
				}
			case 0x41:
				if _, err := r.I32(); err != nil {
					canGC[i] = true
				}
			case 0x42:
				if _, err := r.I64(); err != nil {
					canGC[i] = true
				}
			case 0x43:
				if _, err := r.LEU32(); err != nil {
					canGC[i] = true
				}
			case 0x44:
				if _, err := r.LEU64(); err != nil {
					canGC[i] = true
				}
			case 0xFB:
				sub, err := r.U32()
				if err != nil {
					canGC[i] = true
					break
				}
				switch sub {
				case 2, 3, 4: // struct.get*
					tidx, err1 := r.U32()
					fidx, err2 := r.U32()
					if err1 != nil || err2 != nil || !isInlineStructField(tidx, fidx, false) {
						canGC[i] = true
					}
				case 5: // struct.set (pointer-free only)
					mutates[i] = true
					tidx, err1 := r.U32()
					fidx, err2 := r.U32()
					if err1 != nil || err2 != nil || !isInlineStructField(tidx, fidx, true) {
						canGC[i] = true
					}
				case 11, 12, 13: // array.get*
					tidx, err1 := r.U32()
					if err1 != nil || !isInlineArrayElem(tidx, false) {
						canGC[i] = true
					}
				case 14: // array.set (pointer-free only)
					mutates[i] = true
					tidx, err1 := r.U32()
					if err1 != nil || !isInlineArrayElem(tidx, true) {
						canGC[i] = true
					}
				case 15, 28, 29, 30: // array.len, i31.*
				case 20, 21, 22, 23: // ref.test / ref.cast
					_, h, err1 := r.RefHeapType()
					if err1 != nil || !isInlineCastTarget(h) {
						canGC[i] = true
					}
				case 24, 25: // br_on_cast / br_on_cast_fail
					_, err1 := r.Byte()
					_, err2 := r.U32()
					_, _, err3 := r.RefHeapType()
					_, h2, err4 := r.RefHeapType()
					if err1 != nil || err2 != nil || err3 != nil || err4 != nil || !isInlineCastTarget(h2) {
						canGC[i] = true
					}
				default:
					canGC[i] = true
				}
			default:
				if op < 0x45 || op > 0xC4 {
					canGC[i] = true
				}
			}
			if canGC[i] {
				break
			}
		}
		if !canGC[i] && len(localEdges) > 0 {
			edges[i] = localEdges
		}
	}

	// Fixed-point propagation: if i calls j and canGC[j] (or mutates[j]), propagate to i.
	for i := 0; i < n; i++ {
		if canGC[i] {
			mutates[i] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i := 0; i < n; i++ {
			if canGC[i] && mutates[i] {
				continue
			}
			for _, callee := range edges[i] {
				if canGC[callee] && !canGC[i] {
					canGC[i] = true
					mutates[i] = true
					changed = true
					break
				}
				if mutates[callee] && !mutates[i] {
					mutates[i] = true
					changed = true
				}
			}
		}
	}

	noGC := make([]bool, n)
	readOnly := make([]bool, n)
	for i := 0; i < n; i++ {
		noGC[i] = !canGC[i]
		readOnly[i] = !canGC[i] && !mutates[i]
	}
	return noGC, readOnly
}
