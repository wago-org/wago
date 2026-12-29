// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/binary"
	goruntime "runtime"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// computeV6LeafNoCalls classifies each local function for direct native entry:
//
//	0: may call functions or has unbounded loops (use CallWithHostBasePrepared bounded=false)
//	1: pure leaf with general loops, never parks into Go (use CallPrepared)
//	2: straight-line bounded leaf with zero loops and zero parks (use CallPreparedBounded)
//	3: pure leaf with a single counted loop bounded by param 0 (use CallPreparedBounded when 0 <= arg0 <= 4096)
//	4: call-free GC function with non-nested counted loop(s) bounded by param 0 (use CallWithHostBasePrepared bounded=true when 0 <= arg0 <= 4096)
//	7: call-free GC function with 2-level nested counted loops bounded by param 0 (bounded=true when 0 <= arg0 <= 128)
//	8: call-free GC function with 3-level nested counted loops bounded by param 0 (bounded=true when 0 <= arg0 <= 32)
func computeV6LeafNoCalls(m *wasm.Module) []uint8 {
	if m == nil || len(m.Code) == 0 {
		return nil
	}
	imported := uint32(m.ImportedFuncCount())
	var loopFreeState [64]int8 // 0=unchecked, 1=loop+call free, -1=not
	isLoopFree := func(li int) bool {
		if li < 0 || li >= len(m.Code) || li >= len(loopFreeState) {
			return false
		}
		if loopFreeState[li] == 0 {
			if wasmBodyIsLoopCallFree(m.Code[li].BodyBytes) {
				loopFreeState[li] = 1
			} else {
				loopFreeState[li] = -1
			}
		}
		return loopFreeState[li] == 1
	}
	// Collect local functions that can ever be referenced as a funcref (declared
	// in Elements, Globals, or Tables) so closed-world call_indirect / call_ref
	// checks ignore unreferenced driver functions like `run`.
	var refFuncsBuilt bool
	var refFuncsAll bool
	var refFuncs [64]bool
	ensureRefFuncs := func() {
		if refFuncsBuilt {
			return
		}
		refFuncsBuilt = true
		nFuncs := len(m.FuncTypes)
		if nFuncs > len(refFuncs) {
			refFuncsAll = true
			return
		}
		markExpr := func(e wasm.Expr) bool {
			if len(e.BodyBytes) == 0 && len(e.Instrs) == 0 {
				return true
			}
			if len(e.Instrs) != 0 {
				for _, in := range e.Instrs {
					if in.Kind == wasm.InstrRefFunc && int(in.Index) < nFuncs {
						refFuncs[in.Index] = true
					}
				}
				return true
			}
			sr := wasm.NewReader(e.BodyBytes)
			for sr.HasNext() {
				op, err := sr.Byte()
				if err != nil {
					return false
				}
				switch op {
				case 0x0b:
					return true
				case 0xd2:
					idx, err := sr.U32()
					if err != nil {
						return false
					}
					if int(idx) < nFuncs {
						refFuncs[idx] = true
					}
				case 0xd0:
					if b, ok := sr.Peek(); ok && b == 0x62 {
						if _, err := sr.Byte(); err != nil {
							return false
						}
					}
					if _, err := sr.S33(); err != nil {
						return false
					}
				case 0x42:
					if _, err := sr.I64(); err != nil {
						return false
					}
				case 0x23:
					if _, err := sr.U32(); err != nil {
						return false
					}
				case 0x41:
					if _, err := sr.I32(); err != nil {
						return false
					}
				case 0x43:
					if _, err := sr.Bytes(4); err != nil {
						return false
					}
				case 0x44:
					if _, err := sr.Bytes(8); err != nil {
						return false
					}
				default:
					return false
				}
			}
			return true
		}
		for _, el := range m.Elements {
			if el.Kind.Kind == wasm.ElemFuncs {
				for _, fi := range el.Kind.Funcs {
					if int(fi) < nFuncs {
						refFuncs[fi] = true
					}
				}
			} else {
				for _, ex := range el.Kind.Exprs {
					if !markExpr(ex) {
						refFuncsAll = true
						return
					}
				}
			}
		}
		for _, g := range m.Globals {
			if !markExpr(g.Init) {
				refFuncsAll = true
				return
			}
		}
		for _, t := range m.Tables {
			if t.Init != nil && !markExpr(*t.Init) {
				refFuncsAll = true
				return
			}
		}
		// Exported functions are implicitly in C.refs and can be referenced by
		// `ref.func` in code bodies without an element/global/table declaration.
		for _, exp := range m.Exports {
			if exp.Index.Kind == wasm.ExternFunc && int(exp.Index.Index) < nFuncs {
				refFuncs[exp.Index.Index] = true
			}
		}
	}
	isTypeLoopFree := func(typeIdx uint32) bool {
		if imported > 0 || m.ImportedTableCount() > 0 || m.ImportedGlobalCount() > 0 {
			return false
		}
		for _, exp := range m.Exports {
			switch exp.Index.Kind {
			case wasm.ExternTable:
				return false
			case wasm.ExternGlobal:
				if gIdx := int(exp.Index.Index); gIdx < len(m.Globals) {
					gt := m.Globals[gIdx].Type
					if gt.Mutable && gt.Type.Kind() == wasm.ValRef {
						return false
					}
				}
			case wasm.ExternFunc:
				eIdx := int(exp.Index.Index)
				if eIdx < len(m.FuncTypes) {
					if eft, ok := m.TypeFunc(m.FuncTypes[eIdx].Index); ok {
						for _, pt := range eft.Params {
							if pt.Kind() == wasm.ValRef {
								return false
							}
						}
					}
				}
			}
		}
		wantKey, ok := m.StructuralTypeKeyChecked(typeIdx)
		if !ok {
			return false
		}
		if st, ok := m.TypeSubType(typeIdx); ok && !st.Final {
			if subs, _ := m.FunctionSubtypeTypeIndexes(typeIdx); len(subs) > 0 {
				return false
			}
		}
		ensureRefFuncs()
		found := false
		for li, ftIdx := range m.FuncTypes {
			if !refFuncsAll && !refFuncs[li] {
				continue
			}
			k, ok := m.StructuralTypeKeyChecked(ftIdx.Index)
			if !ok || k != wantKey {
				continue
			}
			found = true
			if !isLoopFree(li) {
				return false
			}
		}
		return found
	}
	hasGCTable := false
	for _, tb := range m.Tables {
		if tb.Type.Ref.Heap().Kind() != wasm.HeapAbs || tb.Type.Ref.Heap().Abs() != wasm.HeapFunc {
			hasGCTable = true
			break
		}
	}
	if !hasGCTable {
		for _, imp := range m.Imports {
			if imp.Type.Kind == wasm.ExternTable {
				tt := imp.Type.TableType()
				if tt.Ref.Heap().Kind() != wasm.HeapAbs || tt.Ref.Heap().Abs() != wasm.HeapFunc {
					hasGCTable = true
					break
				}
			}
		}
	}
	hasMutableGCGlobal := false
	for _, g := range m.Globals {
		if g.Type.Mutable && g.Type.Type.Kind() == wasm.ValRef {
			hasMutableGCGlobal = true
			break
		}
	}
	if !hasMutableGCGlobal {
		for _, imp := range m.Imports {
			if imp.Type.Kind == wasm.ExternGlobal {
				gt := imp.Type.GlobalType()
				if gt.Mutable && gt.Type.Kind() == wasm.ValRef {
					hasMutableGCGlobal = true
					break
				}
			}
		}
	}
	var countedHelperState [64]int8 // 0=unchecked, 1=depth1 counted, 2=depth2 counted, -1=not
	isCountedHelper := func(li int) (int, int) {
		if li < 0 || li >= len(m.Code) || li >= len(countedHelperState) {
			return 0, 0
		}
		ft, ok := m.LocalFuncType(li)
		if !ok {
			return 0, 0
		}
		if countedHelperState[li] == 0 {
			countedHelperState[li] = -1 // break any mutual recursion
			k := wasmBodyLeafKind(m.Code[li].BodyBytes, imported, len(ft.Params), hasGCTable, hasMutableGCGlobal, isLoopFree, isTypeLoopFree, nil)
			switch k {
			case 2, 3, 4, 5, 6:
				countedHelperState[li] = 1
			case 7:
				countedHelperState[li] = 2
			}
		}
		if countedHelperState[li] > 0 {
			return int(countedHelperState[li]), len(ft.Params)
		}
		return 0, 0
	}
	out := make([]uint8, len(m.Code))
	for i := range m.Exports {
		if m.Exports[i].Index.Kind != wasm.ExternFunc {
			continue
		}
		fidx := m.Exports[i].Index.Index
		if fidx < imported {
			continue
		}
		li := int(fidx - imported)
		if li < len(m.Code) && out[li] == 0 {
			paramCount := 0
			if ft, ok := m.LocalFuncType(li); ok {
				paramCount = len(ft.Params)
			}
			out[li] = wasmBodyLeafKind(m.Code[li].BodyBytes, imported, paramCount, hasGCTable, hasMutableGCGlobal, isLoopFree, isTypeLoopFree, isCountedHelper)
		}
	}
	return out
}

// fastReadU32 decodes an unsigned LEB128 u32 directly from body[i:] with a
// single-byte inline fast path (covers >99% of Wasm immediates).
func fastReadU32(body []byte, i int) (uint32, int, bool) {
	if i >= len(body) {
		return 0, i, false
	}
	b := body[i]
	if b < 0x80 {
		return uint32(b), i + 1, true
	}
	v := uint32(b & 0x7f)
	shift := uint(7)
	i++
	for i < len(body) && shift < 35 {
		b = body[i]
		i++
		v |= uint32(b&0x7f) << shift
		if b < 0x80 {
			return v, i, true
		}
		shift += 7
	}
	return 0, i, false
}

// fastSkipLEB skips a LEB128 immediate (s33, u32, i32, i64, u64) with a
// single-byte fast path.
func fastSkipLEB(body []byte, i int) (int, bool) {
	if i >= len(body) {
		return i, false
	}
	if body[i] < 0x80 {
		return i + 1, true
	}
	i++
	for i < len(body) {
		b := body[i]
		i++
		if b < 0x80 {
			return i, true
		}
	}
	return i, false
}

// fastReadI32 decodes a signed LEB128 i32 with a single-byte fast path.
func fastReadI32(body []byte, i int) (int32, int, bool) {
	if i >= len(body) {
		return 0, i, false
	}
	b := body[i]
	if b < 0x80 {
		if b&0x40 != 0 {
			return int32(b) | ^int32(0x7f), i + 1, true
		}
		return int32(b), i + 1, true
	}
	var v int32
	var shift uint
	for i < len(body) && shift < 35 {
		b = body[i]
		i++
		v |= int32(b&0x7f) << shift
		shift += 7
		if b < 0x80 {
			if shift < 32 && (b&0x40) != 0 {
				v |= ^int32(0) << shift
			}
			return v, i, true
		}
	}
	return 0, i, false
}

// fastSkipHeapType skips an encoded Wasm heaptype immediate, including
// custom-descriptors exact heap types (0x62 <typeidx>).
func fastSkipHeapType(body []byte, pos int) (int, bool) {
	if pos >= len(body) {
		return pos, false
	}
	if body[pos] == 0x62 {
		return fastSkipLEB(body, pos+1)
	}
	return fastSkipLEB(body, pos)
}

// fastSkipBlockType skips an encoded Wasm blocktype immediate, including
// typed-reference result types (0x63/0x64 <heaptype>).
func fastSkipBlockType(body []byte, pos int) (int, bool) {
	if pos >= len(body) {
		return pos, false
	}
	if body[pos] == 0x63 || body[pos] == 0x64 {
		return fastSkipHeapType(body, pos+1)
	}
	return fastSkipLEB(body, pos)
}

func wasmBodyIsLoopCallFree(body []byte) bool {
	if len(body) == 0 || len(body) > 512 {
		return false
	}
	i, n := 0, len(body)
	for i < n {
		op := body[i]
		i++
		var ok bool
		switch op {
		case 0x03, // loop
			0x06, 0x07, 0x08, 0x09, 0x0A, // throw/try/catch
			0x10, 0x11, 0x12, 0x13, 0x14, 0x15, // calls
			0x1F,       // try_table
			0x25, 0x26, // table.get/set
			0x40,             // memory.grow
			0xFC, 0xFD, 0xFE: // misc/simd/threads
			return false
		case 0x02, 0x04:
			if i, ok = fastSkipBlockType(body, i); !ok {
				return false
			}
		case 0x0C, 0x0D, 0x20, 0x21, 0x22, 0x23, 0x24, 0x3F, 0x41, 0x42, 0xD2, 0xD5, 0xD6:
			if i, ok = fastSkipLEB(body, i); !ok {
				return false
			}
		case 0xD0: // ref.null <heaptype>
			if i, ok = fastSkipHeapType(body, i); !ok {
				return false
			}
		case 0x0E: // br_table
			var cnt uint32
			if cnt, i, ok = fastReadU32(body, i); !ok {
				return false
			}
			for j := uint32(0); j <= cnt; j++ {
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			}
		case 0x1C: // select t*
			return false
		case 0x43:
			i += 4
			if i > n {
				return false
			}
		case 0x44:
			i += 8
			if i > n {
				return false
			}
		case 0xFB:
			var sub uint32
			if sub, i, ok = fastReadU32(body, i); !ok {
				return false
			}
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16:
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			case 20, 21, 22, 23: // ref.test / ref.cast <heaptype>
				if i, ok = fastSkipHeapType(body, i); !ok {
					return false
				}
			case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			case 15, 26, 27, 28, 29, 30:
			case 24, 25:
				i++ // flags byte
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
				if i, ok = fastSkipHeapType(body, i); !ok {
					return false
				}
				if i, ok = fastSkipHeapType(body, i); !ok {
					return false
				}
			default:
				return false
			}
		default:
			if op >= 0x28 && op <= 0x3E {
				var flags uint32
				if flags, i, ok = fastReadU32(body, i); !ok {
					return false
				}
				if flags&0x40 != 0 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return false
					}
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			}
		}
	}
	return true
}

func wasmBodyLeafKind(body []byte, imported uint32, paramCount int, hasGCTable, hasMutableGCGlobal bool, isLoopFree func(int) bool, isTypeLoopFree func(uint32) bool, isCountedHelper func(int) (int, int)) uint8 {
	if len(body) == 0 {
		return 0
	}
	hasParkingGC := false
	hasAnyGC := false
	loopCount := 0
	countedLoopCount := 0
	type loopTrack struct {
		relDepth       int
		branchInLoop   int
		incLocal       int
		incCount       int
		decLocal       int
		decCount       int
		aliasTmp       int
		aliasSrc       int
		backedgeIdx    int
		backedgeOK     bool
		backedgeDec    bool
		backedgeSawInc bool
		backedgeSawDec bool
		constBound     bool
		topGuardIdx    int
		topGuardOK     bool
		topGuardDec    bool
		topGuardConst  bool
		topExitIdx     int
		topExitOK      bool
		topExitConst   bool
		writtenMask    uint64 // locals overwritten by non-inc/non-dec writes inside this loop
	}
	var loops [3]loopTrack
	nLoops := 0
	ctrlDepth := 0
	maxNest := 0
	innerAllConst := true
	tooDeep := false
	param0Written := false
	var negInitMask uint64
	// Non-zero parameters (1..paramCount-1) are caller-supplied and may be negative.
	for p := 1; p < paramCount && p < 64; p++ {
		negInitMask |= 1 << uint(p)
	}
	var boundedLocalMask uint64 = 1 // bit 0 = param0
	var w0, w1, w2, w3 uint32       // sliding window of last 4 opcodes/imms: (op << 24) | imm
	i, n := 0, len(body)
	for i < n {
		op := body[i]
		i++
		var ok bool
		var winImm uint32
		switch op {
		case 0x10: // direct call: bounded if target is loop-free or a top-level counted-loop helper
			var target uint32
			if target, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if target < imported {
				return 0
			}
			tli := int(target - imported)
			if isLoopFree != nil && isLoopFree(tli) {
				// loop-free call-free helper: allowed anywhere
			} else if nLoops == 0 && isCountedHelper != nil {
				hd, arity := isCountedHelper(tli)
				isSmallBoundVal := func(w uint32) bool {
					return (!param0Written && w == (0x20<<24)) || ((w>>24) == 0x41 && (w&0x00C00000) == 0 && (w&0x00FFFFFF) <= 128)
				}
				isSinglePush := func(w uint32) bool {
					return (w>>24) == 0x20 || (w>>24) == 0x41
				}
				arg0OK := (arity == 1 && isSmallBoundVal(w3)) ||
					(arity == 2 && isSmallBoundVal(w2) && isSinglePush(w3))
				if hd == 0 || !arg0OK {
					return 0
				}
				if hd > maxNest {
					maxNest = hd
				}
			} else {
				return 0
			}
			hasParkingGC = true
			hasAnyGC = true
			winImm = target
		case 0x11: // call_indirect: bounded if closed-world and every matching target is loop-free
			var typeIdx uint32
			if typeIdx, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if i, ok = fastSkipLEB(body, i); !ok { // tableIdx
				return 0
			}
			if isTypeLoopFree == nil || !isTypeLoopFree(typeIdx) {
				return 0
			}
			// A funcref call_indirect target can allocate or touch GC heap even when
			// the module has no GC-object tables, so treat it like call/call_ref.
			hasParkingGC = true
			hasAnyGC = true
			winImm = typeIdx
		case 0x14: // call_ref: bounded if every function of this type in the module is loop-free & call-free
			var typeIdx uint32
			if typeIdx, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if isTypeLoopFree == nil || !isTypeLoopFree(typeIdx) {
				return 0
			}
			hasParkingGC = true
			hasAnyGC = true
			winImm = typeIdx
		case 0x25, 0x26: // table.get / table.set (O(1), no loops)
			if i, ok = fastSkipLEB(body, i); !ok {
				return 0
			}
			if hasGCTable {
				hasParkingGC = true
				hasAnyGC = true
			}
		case 0xFC: // misc: allow trunc_sat_* (subcodes 0..7) which are 1-instruction scalar ops
			var sub uint32
			if sub, i, ok = fastReadU32(body, i); !ok || sub > 7 {
				return 0
			}
		case 0x06, 0x07, 0x08, 0x09, 0x0A, // throw / try / catch
			0x12, 0x13, 0x15, // return_call* / return_call_ref
			0x1F,       // try_table
			0x40,       // memory.grow
			0xFD, 0xFE: // simd / threads
			return 0
		case 0xFB: // v6 GC ops
			hasAnyGC = true
			var sub uint32
			if sub, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			switch sub {
			case 0, 1, 6, 7, 14, 16: // struct.new, struct.new_default, array.new, array.new_default, array.set, array.fill
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 5, 8, 9, 10, 17, 18, 19: // struct.set, array.new_fixed/data/elem, array.copy, array.init_data/elem
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 2, 3, 4: // struct.get / get_s / get_u (v128 / >64KiB offsets park in Go helper)
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 11, 12, 13: // array.get / get_s / get_u (v128 arrays park in Go helper)
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 15, 28, 29, 30: // array.len, ref.i31, i31.get_s/u
			case 20, 21, 22, 23: // ref.test / ref.test_null / ref.cast / ref.cast_null
				hasParkingGC = true
				if i, ok = fastSkipHeapType(body, i); !ok {
					return 0
				}
			case 26, 27: // any.convert_extern, extern.convert_any
				hasParkingGC = true
			case 24, 25: // br_on_cast / br_on_cast_fail
				hasParkingGC = true
				if i >= n {
					return 0
				}
				i++ // flags byte
				var lbl uint32
				if lbl, i, ok = fastReadU32(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipHeapType(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipHeapType(body, i); !ok {
					return 0
				}
				for k := 0; k < nLoops; k++ {
					if int(lbl) == loops[k].relDepth-1 {
						loops[k].branchInLoop += 2
					}
				}
			default:
				return 0
			}
			winImm = sub
		case 0xD5, 0xD6: // br_on_null / br_on_non_null
			var lbl uint32
			if lbl, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			for k := 0; k < nLoops; k++ {
				if int(lbl) == loops[k].relDepth-1 {
					loops[k].branchInLoop += 2
				}
			}
			winImm = lbl
		case 0x03: // loop
			if i, ok = fastSkipBlockType(body, i); !ok {
				return 0
			}
			ctrlDepth++
			loopCount++
			for k := 0; k < nLoops; k++ {
				loops[k].relDepth++
			}
			if nLoops < len(loops) {
				loops[nLoops] = loopTrack{
					relDepth:    1,
					incLocal:    -1,
					decLocal:    -1,
					aliasTmp:    -1,
					aliasSrc:    -1,
					backedgeIdx: -1,
					topGuardIdx: -1,
					topExitIdx:  -1,
				}
				nLoops++
				if nLoops > maxNest {
					maxNest = nLoops
				}
			} else {
				tooDeep = true
			}
		case 0x02, 0x04: // block / if
			if i, ok = fastSkipBlockType(body, i); !ok {
				return 0
			}
			ctrlDepth++
			if op == 0x04 && nLoops > 0 && loops[nLoops-1].relDepth == 1 {
				lt := &loops[nLoops-1]
				w1Const := (w1>>24) == 0x41 && (w1&0x00800000) == 0 && (w1&0x00FFFFFF) <= 4096
				w0Const := (w0>>24) == 0x41 && (w0&0x00800000) == 0 && (w0&0x00FFFFFF) <= 4096
				w1Bound := ((w1>>24) == 0x20 && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0) || w1Const
				w0Bound := ((w0>>24) == 0x20 && (w0&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w0&0x00FFFFFF)) != 0) || w0Const
				if w1Bound && (w2>>24) == 0x20 && (w3>>24) == 0x4a {
					lt.topGuardIdx = int(w2 & 0x00FFFFFF)
					lt.topGuardOK = true
					lt.topGuardConst = w1Const && (w1&0x00FFFFFF) <= 32
				} else if w0Bound && (w1>>24) == 0x20 && ((w2>>24) == 0x4c || (w2>>24) == 0x4d) && (w3>>24) == 0x45 {
					lt.topGuardIdx = int(w1 & 0x00FFFFFF)
					lt.topGuardOK = true
					lt.topGuardConst = w0Const && (w0&0x00FFFFFF) <= 32
				} else if (w0>>24) == 0x20 && (w0&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w0&0x00FFFFFF)) != 0 &&
					(w1>>24) == 0x41 && (w1&0x00FFFFFF) == 0 && (w2>>24) == 0x4c && (w3>>24) == 0x45 {
					// !(i <= 0) => i > 0 countdown loop with i initialized to a bounded local
					lt.topGuardIdx = int(w0 & 0x00FFFFFF)
					lt.topGuardOK = true
					lt.topGuardDec = true
				} else if (w1>>24) == 0x20 && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0 &&
					(w2>>24) == 0x41 && (w2&0x00FFFFFF) == 0 && (w3>>24) == 0x4a {
					// i > 0 countdown loop
					lt.topGuardIdx = int(w1 & 0x00FFFFFF)
					lt.topGuardOK = true
					lt.topGuardDec = true
				}
			}
			for k := 0; k < nLoops; k++ {
				loops[k].relDepth++
			}
		case 0x05: // else: exits the top-guard `then` arm
			if nLoops > 0 && loops[nLoops-1].relDepth == 2 {
				loops[nLoops-1].topGuardOK = false
			}
		case 0x0b: // end
			if ctrlDepth > 0 {
				ctrlDepth--
			}
			for k := 0; k < nLoops; k++ {
				loops[k].relDepth--
			}
			if nLoops > 0 && loops[nLoops-1].relDepth == 0 {
				lt := loops[nLoops-1]
				nLoops--
				upOK := !lt.backedgeDec && lt.branchInLoop == 1 && lt.backedgeOK && lt.backedgeSawInc && lt.incCount == 1 && lt.incLocal == lt.backedgeIdx &&
					lt.backedgeIdx > 0 && lt.backedgeIdx < 64 && negInitMask&(1<<lt.backedgeIdx) == 0 && lt.writtenMask&(1<<lt.backedgeIdx) == 0
				downOK := lt.backedgeDec && lt.branchInLoop == 1 && lt.backedgeOK && lt.backedgeSawDec && lt.decCount == 1 && lt.decLocal == lt.backedgeIdx &&
					lt.backedgeIdx > 0 && lt.backedgeIdx < 64 && boundedLocalMask&(1<<lt.backedgeIdx) != 0 && lt.writtenMask&(1<<lt.backedgeIdx) == 0
				if upOK || downOK {
					countedLoopCount++
					if nLoops > 0 && !lt.constBound {
						innerAllConst = false
					}
				}
			}
		case 0x0C, 0x0D: // br, br_if
			var lbl uint32
			if lbl, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if nLoops > 0 {
				lt := &loops[nLoops-1]
				if lt.relDepth == 1 && op == 0x0D && lbl == 0 {
					lt.branchInLoop++
					cmpOp := byte(w3 >> 24)
					w0Const := (w0>>24) == 0x41 && (w0&0x00800000) == 0 && (w0&0x00FFFFFF) <= 4096
					w1Const := (w1>>24) == 0x41 && (w1&0x00800000) == 0 && (w1&0x00FFFFFF) <= 4096
					w2Const := (w2>>24) == 0x41 && (w2&0x00800000) == 0 && (w2&0x00FFFFFF) <= 4096
					w0Bound := ((w0>>24) == 0x20 && (w0&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w0&0x00FFFFFF)) != 0) || w0Const
					w1Bound := ((w1>>24) == 0x20 && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0) || w1Const
					w2Bound := ((w2>>24) == 0x20 && (w2&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w2&0x00FFFFFF)) != 0) || w2Const
					if w1Bound && ((w2>>24) == 0x20 || (w2>>24) == 0x22) && (cmpOp == 0x4a || cmpOp == 0x4b || cmpOp == 0x4e) {
						lt.backedgeIdx = int(w2 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
						lt.constBound = w1Const && (w1&0x00FFFFFF) <= 32
					} else if ((w1>>24) == 0x20 || (w1>>24) == 0x22) && w2Bound && (cmpOp == 0x48 || cmpOp == 0x49 || cmpOp == 0x4c) {
						lt.backedgeIdx = int(w1 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
						lt.constBound = w2Const && (w2&0x00FFFFFF) <= 32
					} else if w0Bound && ((w1>>24) == 0x20 || (w1>>24) == 0x22) && ((w2>>24) == 0x4c || (w2>>24) == 0x4d) && cmpOp == 0x45 {
						// Rotated top-tested loop: !(bound <= i) => bound > i
						lt.backedgeIdx = int(w1 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
						lt.constBound = w0Const && (w0&0x00FFFFFF) <= 32
					} else if ((w0>>24) == 0x20 || (w0>>24) == 0x22) && w1Bound && ((w2>>24) == 0x4e || (w2>>24) == 0x4f) && cmpOp == 0x45 {
						// Rotated top-tested loop: !(i >= bound) => i < bound
						lt.backedgeIdx = int(w0 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
						lt.constBound = w1Const && (w1&0x00FFFFFF) <= 32
					} else if ((w0>>24) == 0x20 || (w0>>24) == 0x22) && (w0&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w0&0x00FFFFFF)) != 0 &&
						(w1>>24) == 0x41 && (w1&0x00FFFFFF) == 0 && (w2>>24) == 0x4c && cmpOp == 0x45 {
						// Rotated countdown loop: !(i <= 0) => i > 0
						lt.backedgeIdx = int(w0 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeDec = true
						lt.backedgeSawDec = lt.decCount == 1 && lt.decLocal == lt.backedgeIdx
					} else if ((w1>>24) == 0x20 || (w1>>24) == 0x22) && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0 &&
						(w2>>24) == 0x41 && (w2&0x00FFFFFF) == 0 && cmpOp == 0x4a {
						// Countdown loop: i > 0
						lt.backedgeIdx = int(w1 & 0x00FFFFFF)
						lt.backedgeOK = true
						lt.backedgeDec = true
						lt.backedgeSawDec = lt.decCount == 1 && lt.decLocal == lt.backedgeIdx
					}
				} else if lt.relDepth == 1 && op == 0x0D && lbl == 1 && lt.branchInLoop == 0 && !lt.topExitOK {
					// block { loop { br_if 1 (i >= bound); ...; i += 1; br 0 } }
					cmpOp := byte(w3 >> 24)
					w1Const := (w1>>24) == 0x41 && (w1&0x00800000) == 0 && (w1&0x00FFFFFF) <= 4096
					w2Const := (w2>>24) == 0x41 && (w2&0x00800000) == 0 && (w2&0x00FFFFFF) <= 4096
					w1Bound := ((w1>>24) == 0x20 && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0) || w1Const
					w2Bound := ((w2>>24) == 0x20 && (w2&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w2&0x00FFFFFF)) != 0) || w2Const
					if ((w1>>24) == 0x20 || (w1>>24) == 0x22) && w2Bound && (cmpOp == 0x4e || cmpOp == 0x4f || cmpOp == 0x4a) {
						lt.topExitIdx = int(w1 & 0x00FFFFFF)
						lt.topExitOK = true
						lt.topExitConst = w2Const && (w2&0x00FFFFFF) <= 32
					} else if w1Bound && ((w2>>24) == 0x20 || (w2>>24) == 0x22) && (cmpOp == 0x4c || cmpOp == 0x4d || cmpOp == 0x48) {
						lt.topExitIdx = int(w2 & 0x00FFFFFF)
						lt.topExitOK = true
						lt.topExitConst = w1Const && (w1&0x00FFFFFF) <= 32
					}
				} else if lt.relDepth == 1 && op == 0x0C && lbl == 0 && lt.topExitOK {
					lt.branchInLoop++
					lt.backedgeIdx = lt.topExitIdx
					lt.backedgeOK = true
					lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
					lt.constBound = lt.topExitConst
				} else if lt.relDepth == 2 && op == 0x0C && lbl == 1 && lt.topGuardOK {
					lt.branchInLoop++
					lt.backedgeIdx = lt.topGuardIdx
					lt.backedgeOK = true
					lt.backedgeDec = lt.topGuardDec
					lt.backedgeSawInc = lt.incCount == 1 && lt.incLocal == lt.backedgeIdx
					lt.backedgeSawDec = lt.decCount == 1 && lt.decLocal == lt.backedgeIdx
					lt.constBound = lt.topGuardConst
				} else if int(lbl) == lt.relDepth-1 {
					lt.branchInLoop += 2
				}
				for k := 0; k < nLoops-1; k++ {
					if int(lbl) == loops[k].relDepth-1 {
						loops[k].branchInLoop += 2
					}
				}
			}
			winImm = lbl
		case 0x20, 0x21, 0x22, 0x23, 0x24, 0x3F: // local.*, global.*, memory.size
			if op == 0x23 || op == 0x24 {
				hasAnyGC = true
				if op == 0x24 && hasMutableGCGlobal {
					// global.set on a GC-ref global can park into gcSATBFlush during DREDGE marking.
					hasParkingGC = true
				}
			}
			var imm uint32
			if imm, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if (op == 0x21 || op == 0x22) && imm == 0 {
				param0Written = true
			}
			if (op == 0x21 || op == 0x22) && imm > 0 && imm < 64 {
				// Record non-negative constant initialization before any loop that uses imm.
				inInnerInc := false
				inInnerDec := false
				if nLoops > 0 {
					lt := &loops[nLoops-1]
					stepOK := (w2>>24) == 0x41 && (w2&0x00C00000) == 0 && (w2&0x00FFFFFF) >= 1
					atLoopLevel := lt.relDepth == 1 || (lt.relDepth == 2 && lt.topGuardOK)
					if atLoopLevel && w1 == (0x20<<24|imm) && stepOK && (w3>>24) == 0x6a {
						lt.incLocal = int(imm)
						lt.incCount++
						inInnerInc = true
					} else if atLoopLevel && lt.aliasTmp >= 0 && w3 == (0x20<<24|uint32(lt.aliasTmp)) && int(imm) == lt.aliasSrc {
						// Binaryen pattern: tmp = i + K; ...; i = tmp
						lt.incLocal = int(imm)
						lt.incCount++
						lt.aliasTmp = -1
						lt.aliasSrc = -1
						inInnerInc = true
					} else if atLoopLevel && (w1>>24) == 0x20 && (w1&0x00FFFFFF) != imm && stepOK && (w3>>24) == 0x6a {
						// Record tmp = src + K for subsequent `src = tmp`
						lt.aliasTmp = int(imm)
						lt.aliasSrc = int(w1 & 0x00FFFFFF)
						lt.writtenMask |= 1 << imm
					} else if atLoopLevel && w1 == (0x20<<24|imm) && stepOK && (w3>>24) == 0x6b {
						lt.decLocal = int(imm)
						lt.decCount++
						inInnerDec = true
					} else {
						lt.writtenMask |= 1 << imm
						if int(imm) == lt.aliasTmp || int(imm) == lt.aliasSrc {
							lt.aliasTmp = -1
							lt.aliasSrc = -1
						}
						if int(imm) == lt.incLocal {
							lt.incCount += 2
							inInnerInc = true
						}
						if int(imm) == lt.decLocal {
							lt.decCount += 2
							inInnerDec = true
						}
					}
					for k := 0; k < nLoops-1; k++ {
						loops[k].writtenMask |= 1 << imm
						if int(imm) == loops[k].incLocal {
							loops[k].incCount += 2
						}
						if int(imm) == loops[k].decLocal {
							loops[k].decCount += 2
						}
					}
				}
				if !inInnerInc && !inInnerDec {
					// Only mark init safe when unconditionally executed before loops (ctrlDepth == 0).
					if ctrlDepth == 0 && (w3>>24) == 0x41 && (w3&0x00C00000) == 0 {
						negInitMask &^= 1 << imm
					} else {
						negInitMask |= 1 << imm
					}
				}
				// Track locals bounded by <= max(param0, 4096) for loop bounds.
				isBoundedVal := false
				if ctrlDepth == 0 {
					if (w3>>24) == 0x41 && (w3&0x00C00000) == 0 && (w3&0x00FFFFFF) <= 4096 {
						isBoundedVal = true
					} else if (w3>>24) == 0x20 && (w3&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w3&0x00FFFFFF)) != 0 {
						if (w3&0x00FFFFFF) != 0 || !param0Written {
							isBoundedVal = true
						}
					} else if ((w3>>24) == 0x75 || (w3>>24) == 0x76 || (w3>>24) == 0x6d || (w3>>24) == 0x6e) &&
						(w1>>24) == 0x20 && (w1&0x00FFFFFF) < 64 && boundedLocalMask&(1<<(w1&0x00FFFFFF)) != 0 &&
						((w1&0x00FFFFFF) != 0 || !param0Written) &&
						(w2>>24) == 0x41 && (w2&0x00C00000) == 0 && (w2&0x00FFFFFF) >= 1 {
						// boundedLocal >> K, boundedLocal / K (never underflows below 0)
						isBoundedVal = true
					}
				}
				if isBoundedVal {
					boundedLocalMask |= 1 << imm
				} else if !inInnerDec {
					boundedLocalMask &^= 1 << imm
				}
			}
			winImm = imm
		case 0x0E: // br_table
			var cnt uint32
			if cnt, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			for j := uint32(0); j <= cnt; j++ {
				var tlbl uint32
				if tlbl, i, ok = fastReadU32(body, i); !ok {
					return 0
				}
				for k := 0; k < nLoops; k++ {
					if int(tlbl) == loops[k].relDepth-1 {
						loops[k].branchInLoop += 2
					}
				}
			}
			winImm = cnt
		case 0x1C: // select t*
			var cnt uint32
			if cnt, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			for j := uint32(0); j < cnt; j++ {
				if i >= n {
					return 0
				}
				b := body[i]
				i++
				if b == 0x63 || b == 0x64 {
					if i, ok = fastSkipHeapType(body, i); !ok {
						return 0
					}
				}
			}
		case 0x41: // i32.const
			var v int32
			if v, i, ok = fastReadI32(body, i); !ok {
				return 0
			}
			if v < 0 {
				winImm = 0x00800000
			} else if v > 4096 {
				winImm = 0x00400000
			} else {
				winImm = uint32(v)
			}
		case 0x42, 0xD2: // i64.const, ref.func
			if i, ok = fastSkipLEB(body, i); !ok {
				return 0
			}
		case 0xD0: // ref.null <heaptype>
			if i, ok = fastSkipHeapType(body, i); !ok {
				return 0
			}
		case 0x43: // f32.const
			i += 4
			if i > n {
				return 0
			}
		case 0x44: // f64.const
			i += 8
			if i > n {
				return 0
			}
		default:
			if op >= 0x28 && op <= 0x3E { // memory load/store
				var flags uint32
				if flags, i, ok = fastReadU32(body, i); !ok {
					return 0
				}
				if flags&0x40 != 0 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return 0
					}
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			}
		}
		w0, w1, w2 = w1, w2, w3
		w3 = (uint32(op) << 24) | (winImm & 0x00FFFFFF)
	}
	if loopCount == 0 {
		if maxNest >= 2 {
			if param0Written {
				return 0
			}
			return 7
		}
		if hasParkingGC {
			return 4
		}
		if !hasAnyGC {
			return 5
		}
		return 2
	}
	if !tooDeep && !param0Written && countedLoopCount == loopCount && loopCount <= 8 {
		if maxNest == 1 {
			if hasParkingGC {
				return 4
			}
			if !hasAnyGC {
				return 6
			}
			return 3
		}
		if maxNest == 2 {
			if innerAllConst {
				return 4 // outer <= arg0, inner <= 32 -> <= 32*arg0 (bounded for arg0 <= 4096)
			}
			return 7
		}
		if maxNest == 3 {
			return 8
		}
	}
	if hasParkingGC {
		return 0
	}
	return 1
}

// tryInvokeCachedV6GC is a low-overhead direct Invoke fast path for standalone
// v6 WasmGC instances with no Go host imports and numeric (i32/i64) signatures.
// It preserves Store.EnterNative()/LeaveNative() handshake safety (Invariant 12)
// and exact GC frame-root collection while bypassing invokeEntry/resourceCleanup.
func (in *Instance) tryInvokeCachedV6GC(export string, args []uint64) ([]uint64, error, bool) {
	if in.rt != nil || len(in.syncHosts) != 0 || in.c == nil {
		return nil, nil, false
	}
	if (in.refStore != nil && !in.refStore.private) || in.needsAtomicWaitContext() || hasHostInvocationBindings() {
		return nil, nil, false
	}
	state := in.pluginState.Load()
	if state == nil || state.invokeMu.state.shared != &in.invocationState.word {
		return nil, nil, false
	}
	if !in.invocationState.word.CompareAndSwap(0, instanceFastAdmission) {
		return nil, nil, false
	}
	hasV6GC := in.gc != nil && in.gc.V6Store() != nil
	hasGCFrameRoots := hasV6GC && in.syncMode && in.c.genericGCFrameRoots() != nil && in.gc.CollectsOnAllocation()
	if hasV6GC {
		if !hasGCFrameRoots && len(in.c.v6LeafNoCalls) == 0 {
			in.endFastInvocation(state)
			return nil, nil, false
		}
	} else if in.gc != nil || len(in.c.v6LeafNoCalls) == 0 {
		in.endFastInvocation(state)
		return nil, nil, false
	}
	if state.guestStorageBorrow.Load() != 0 || !in.usesIndependentExecution() || !in.preparedFastStateValid() || in.memoryDir != nil || in.threadedMemoryZero {
		in.endFastInvocation(state)
		return nil, nil, false
	}

	ic := &in.ic[0]
	if !ic.valid || !sameExportName(ic.export, export) {
		ic = in.findInvokeCache(export)
	}
	if ic == nil || !ic.valid || ic.v6FastState == 2 || len(args) != int(ic.paramSlots) {
		in.endFastInvocation(state)
		return nil, nil, false
	}
	if ic.v6FastState == 0 {
		if ic.li < 0 || ic.li >= len(in.c.Funcs) || ic.li >= len(in.c.Entry) ||
			ic.paramSlots > 4 || ic.resultSlots > 1 ||
			ic.hasFuncRefParams || ic.hasFuncRefResults {
			ic.v6FastState = 2
			in.endFastInvocation(state)
			return nil, nil, false
		}
		sig := in.c.Funcs[ic.li]
		if (referenceSignaturesBuilt && (hasReferenceValType(sig.Params) || hasReferenceValType(sig.Results))) ||
			(guardedGrowthForImage && ic.li < len(in.c.InternalEntry) && guardedMemoryGrowEntry(in.c.InternalEntry[ic.li])) ||
			len(in.serArgs) < int(ic.paramSlots)*8 || len(in.results) < int(ic.resultSlots)*8 ||
			(hasV6GC && len(in.ctrl) < runtime.HostCtrlFrameBytes) || len(in.trap) < 4 {
			ic.v6FastState = 2
			in.endFastInvocation(state)
			return nil, nil, false
		}
		var wideMask uint8
		for i, pt := range sig.Params {
			if pt == ValI64 || pt == ValF64 {
				wideMask |= 1 << uint(i)
			} else if pt != ValI32 && pt != ValF32 {
				ic.v6FastState = 2
				in.endFastInvocation(state)
				return nil, nil, false
			}
		}
		resWide := false
		for _, rt := range sig.Results {
			if rt == ValI64 || rt == ValF64 {
				resWide = true
			} else if rt != ValI32 && rt != ValF32 {
				ic.v6FastState = 2
				in.endFastInvocation(state)
				return nil, nil, false
			}
		}
		ic.scalarWideMask = wideMask
		ic.scalarResultWide = resWide
		ic.v6FastState = 1
	}

	var leafKind uint8
	if ic.li < len(in.c.v6LeafNoCalls) {
		leafKind = in.c.v6LeafNoCalls[ic.li]
	}
	pureNoGC := leafKind == 5 || (leafKind == 6 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 4096)))
	if hasV6GC && !hasGCFrameRoots && !pureNoGC {
		in.endFastInvocation(state)
		return nil, nil, false
	}
	if !hasV6GC && leafKind != 2 && leafKind != 5 && !((leafKind == 3 || leafKind == 6) && len(args) >= 1 && int32(args[0]) >= 0 && int32(args[0]) <= 4096) {
		in.endFastInvocation(state)
		return nil, nil, false
	}

	// Marshal scalar args directly into in.serArgs.
	wideMask := ic.scalarWideMask
	for i := range args {
		if wideMask&(1<<uint(i)) != 0 {
			binary.LittleEndian.PutUint64(in.serArgs[i*8:], args[i])
		} else {
			binary.LittleEndian.PutUint64(in.serArgs[i*8:], uint64(uint32(args[i])))
		}
	}

	entry := in.base + uintptr(in.c.Entry[ic.li])
	if !in.v6StackFenceSet {
		in.jm.SetStackFence(in.eng.StackLimit())
		in.v6StackFenceSet = true
	}
	var err error
	if hasV6GC && pureNoGC {
		// Pure numeric bounded leaf with zero 0xFB GC opcodes and zero globals:
		// touches zero cage memory, zero WasmRefs, and zero MutatorCtx fields.
		err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
	} else if hasV6GC {
		st := in.gc.V6Store()
		st.EnterNative()
		switch leafKind {
		case 2:
			err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
		case 3:
			if len(args) >= 1 && int32(args[0]) >= 0 && int32(args[0]) <= 4096 {
				err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
			} else {
				err = in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
			}
		case 1:
			err = in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
		default:
			if in.v6Dispatch == nil {
				if err := runtime.InitHostCtrlFrame(in.ctrl); err != nil {
					st.LeaveNative()
					in.endFastInvocation(state)
					return nil, err, true
				}
				in.jm.SetCustomCtx(uintptr(unsafe.Pointer(&in.ctrl[0])))
				trapSlot := in.jm.LinMemBase() - abi.TrapCellPtrOffset
				*(*uint64)(*(*unsafe.Pointer)(unsafe.Pointer(&trapSlot))) = uint64(offHeapSlicePtr(in.trap))
				in.v6Activation = hostLoopActivation{
					root:                        in,
					ctrl:                        offHeapSlicePtr(in.ctrl),
					state:                       state,
					parkedNativeContextReusable: true,
				}
				in.v6Dispatch = in.v6Activation.dispatch
			} else if in.v6Activation.state != state {
				in.v6Activation.ctrl = offHeapSlicePtr(in.ctrl)
				in.v6Activation.state = state
				in.v6Activation.invocation = hostInvocationContext{}
			}
			bounded := (leafKind == 4 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 4096))) ||
				(leafKind == 7 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 128))) ||
				(leafKind == 8 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 32)))
			err = in.callV6HostLoopPrepared(entry, bounded, state)
		}
		st.LeaveNativeCleanBoundary()
	} else {
		err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
	}
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)

	if err != nil {
		err = in.decorateTrap(err)
		in.endFastInvocation(state)
		return nil, err, true
	}

	var out []uint64
	if ic.resultSlots == 1 {
		out = in.resultVals[:1]
		if ic.scalarResultWide {
			out[0] = binary.LittleEndian.Uint64(in.results)
		} else {
			out[0] = uint64(binary.LittleEndian.Uint32(in.results))
		}
	}
	in.endFastInvocation(state)
	return out, nil, true
}

// callV6HostLoopPrepared executes the prepared native entry directly with zero
// defer overhead on the common tc==0 fast path, and wraps host-callback / trap
// completion with recoverNativeSyncPanicCompletion so GC helper traps
// (gcStructHelperTrap) convert to ordinary Wasm trap errors and never bypass
// LeaveNativeCleanBoundary or invocation admission cleanup.
func (in *Instance) callV6HostLoopPrepared(entry uintptr, bounded bool, state *instancePluginState) error {
	if ok, err := in.eng.CallWithHostBasePreparedFast(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results, bounded); ok {
		return err
	}
	return in.finishV6HostLoopPrepared(bounded, state)
}

func (in *Instance) finishV6HostLoopPrepared(bounded bool, state *instancePluginState) (err error) {
	completed := false
	defer func() {
		if !completed {
			if in.gc != nil {
				if st := in.gc.V6Store(); st != nil {
					st.LeaveNative()
				}
			}
			in.endFastInvocation(state)
		}
	}()
	returned := false
	defer recoverNativeSyncPanicCompletion(&err, &returned)
	err = in.eng.FinishHostBasePrepared(in.serArgs, in.jm.LinMemBase(), in.trap, in.results, in.ctrl, in.v6Dispatch, bounded)
	returned = true
	completed = true
	return err
}
