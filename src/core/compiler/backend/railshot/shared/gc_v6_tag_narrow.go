// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// ClosedWorldTagMap records, for closed-world WasmGC modules, base struct types
// whose immutable i32 field 0 uniquely identifies the concrete runtime subtype.
//
// Soundness invariant:
//   - The module has zero imports, no exported function taking a ValRef param,
//     and no exported global/table of ValRef type (closed world: no external
//     code can construct or inject instances of any module struct type).
//   - For every recorded base type B, field 0 is a `const i32` field, and EVERY
//     `struct.new` / `struct.new_default` of B or any subtype S <: B across all
//     functions and constant expressions passes a compile-time `i32.const K` for
//     field 0, with a strict bijection between tag K and concrete subtype S.
type ClosedWorldTagMap struct {
	bases map[uint32]*closedWorldBaseTags
}

type closedWorldBaseTags struct {
	byTag    map[int32]uint32 // tag K -> unique concrete subtype index
	tagCount int
	// Fast path for 2-tag ADTs (e.g., Option, Result, List, Rope):
	tag0, tag1 int32
	sub0, sub1 uint32
}

// HasBase reports whether baseTypeIdx has a proven closed-world tag->subtype map.
func (m *ClosedWorldTagMap) HasBase(baseTypeIdx uint32) bool {
	if m == nil {
		return false
	}
	_, ok := m.bases[baseTypeIdx]
	return ok
}

const ambiguousTagSub = ^uint32(0)

// LookupEq returns the unique concrete subtype when field 0 == tag.
func (m *ClosedWorldTagMap) LookupEq(baseTypeIdx uint32, tag int32) (uint32, bool) {
	if m == nil {
		return 0, false
	}
	b := m.bases[baseTypeIdx]
	if b == nil {
		return 0, false
	}
	sub, ok := b.byTag[tag]
	if !ok || sub == ambiguousTagSub {
		return 0, false
	}
	return sub, true
}

// LookupNe returns the unique concrete subtype when field 0 != tag.
// Only succeeds when the base type has exactly 2 constructed tags, neither ambiguous, and one of them is tag.
func (m *ClosedWorldTagMap) LookupNe(baseTypeIdx uint32, tag int32) (uint32, bool) {
	if m == nil {
		return 0, false
	}
	b := m.bases[baseTypeIdx]
	if b == nil || b.tagCount != 2 || b.sub0 == ambiguousTagSub || b.sub1 == ambiguousTagSub {
		return 0, false
	}
	if tag == b.tag0 {
		return b.sub1, true
	}
	if tag == b.tag1 {
		return b.sub0, true
	}
	return 0, false
}

// LookupBrTableDefault returns the unique concrete subtype for the default arm
// of a br_table with nLabels cases (0..nLabels-1), when all constructed tags
// outside 0..nLabels-1 collapse to a single non-ambiguous subtype.
func (m *ClosedWorldTagMap) LookupBrTableDefault(baseTypeIdx uint32, nLabels int) (uint32, bool) {
	if m == nil {
		return 0, false
	}
	b := m.bases[baseTypeIdx]
	if b == nil {
		return 0, false
	}
	found := false
	var sub uint32
	for tag, s := range b.byTag {
		if tag >= 0 && int(tag) < nLabels {
			continue
		}
		if s == ambiguousTagSub {
			return 0, false
		}
		if !found {
			sub = s
			found = true
		} else if sub != s {
			return 0, false
		}
	}
	return sub, found
}

// ComputeClosedWorldTagSubtypes analyzes m and returns a ClosedWorldTagMap if m
// is closed-world and has at least one ADT base struct with unique const-i32 tags.
func ComputeClosedWorldTagSubtypes(m *wasm.Module) *ClosedWorldTagMap {
	if m == nil || len(m.Code) == 0 || len(m.Imports) != 0 || len(m.Types) == 0 {
		return nil
	}
	// Closed-world check: no exported function may accept a ValRef parameter,
	// and no exported global or table may hold a ValRef.
	for _, exp := range m.Exports {
		switch exp.Index.Kind {
		case wasm.ExternFunc:
			localIdx := int(exp.Index.Index)
			if localIdx < 0 || localIdx >= len(m.Code) {
				return nil
			}
			ft, ok := m.LocalFuncType(localIdx)
			if !ok {
				return nil
			}
			for _, pt := range ft.Params {
				if pt.Kind() == wasm.ValRef {
					return nil
				}
			}
		case wasm.ExternGlobal:
			if int(exp.Index.Index) < len(m.Globals) && m.Globals[exp.Index.Index].Type.Type.Kind() == wasm.ValRef {
				return nil
			}
		case wasm.ExternTable:
			if int(exp.Index.Index) < len(m.Tables) {
				return nil
			}
		}
	}

	// Count total flattened types and map each struct type to its root const-i32-field-0 base.
	totalTypes := uint32(0)
	for _, g := range m.Types {
		totalTypes += uint32(len(g.SubTypes))
	}
	if totalTypes == 0 || totalTypes > 4096 {
		return nil
	}
	hasConstI32Field0 := make([]bool, totalTypes)
	fieldCount := make([]int, totalTypes)
	superOf := make([]int32, totalTypes)
	isStruct := make([]bool, totalTypes)
	for i := uint32(0); i < totalTypes; i++ {
		superOf[i] = -1
		st, ok := m.TypeSubType(i)
		if !ok || st.Comp.Kind != wasm.CompStruct {
			continue
		}
		isStruct[i] = true
		fieldCount[i] = len(st.Comp.Fields)
		if len(st.Comp.Fields) >= 1 {
			f0 := st.Comp.Fields[0]
			if f0.Mut() == wasm.Const && !f0.Storage().Packed() && f0.Storage().Val() == wasm.I32 {
				hasConstI32Field0[i] = true
			}
		}
		if len(st.Supers) == 1 {
			sup := st.Supers[0]
			supIdx := sup.Index
			if sup.Rec {
				var base uint32
				for _, g := range m.Types {
					n := uint32(len(g.SubTypes))
					if i < base+n {
						supIdx = base + sup.Index
						break
					}
					base += n
				}
			}
			if supIdx < totalTypes {
				superOf[i] = int32(supIdx)
			}
		}
	}

	// Find root base for each struct type that has const i32 field 0.
	rootBase := make([]int32, totalTypes)
	hasSubtypes := make([]bool, totalTypes)
	for i := uint32(0); i < totalTypes; i++ {
		rootBase[i] = -1
		if !hasConstI32Field0[i] {
			continue
		}
		cur := int32(i)
		for superOf[cur] >= 0 && hasConstI32Field0[superOf[cur]] {
			cur = superOf[cur]
		}
		rootBase[i] = cur
		if cur != int32(i) {
			hasSubtypes[cur] = true
		}
	}

	anyCandidate := false
	for i := uint32(0); i < totalTypes; i++ {
		if hasSubtypes[i] {
			anyCandidate = true
			break
		}
	}
	if !anyCandidate {
		return nil
	}

	disqualified := make([]bool, totalTypes)
	tagMaps := make(map[uint32]map[int32]uint32)

	recordCtor := func(typeIdx uint32, tag int32, hasConstTag bool) {
		if typeIdx >= totalTypes || rootBase[typeIdx] < 0 {
			return
		}
		base := uint32(rootBase[typeIdx])
		if !hasSubtypes[base] || disqualified[base] {
			return
		}
		if !hasConstTag {
			disqualified[base] = true
			return
		}
		tm := tagMaps[base]
		if tm == nil {
			tm = make(map[int32]uint32, 4)
			tagMaps[base] = tm
		}
		if prev, exists := tm[tag]; exists && prev != typeIdx {
			// Mark only this colliding tag as ambiguous; other non-colliding
			// tags under the same base type remain 100% uniquely proven.
			tm[tag] = ambiguousTagSub
			return
		}
		tm[tag] = typeIdx
	}

	// Helper to scan an instruction stream (function body or const expr) and track
	// a lightweight constant-i32 value stack to recover field-0 constants on struct.new.
	type stackSlot struct {
		isConst bool
		val     int32
	}
	type ctrlSlot struct {
		height int
		resN   int
	}
	var stk []stackSlot
	var ctrl []ctrlSlot
	pushUnknown := func() { stk = append(stk, stackSlot{}) }
	popN := func(n int) {
		if n >= len(stk) {
			stk = stk[:0]
		} else if n > 0 {
			stk = stk[:len(stk)-n]
		}
	}
	blockArity := func(btBytes []byte) (paramN, resN int, ok bool) {
		if len(btBytes) == 0 {
			return 0, 0, false
		}
		b0 := btBytes[0]
		switch b0 {
		case 0x40:
			return 0, 0, true
		case 0x7f, 0x7e, 0x7d, 0x7c, 0x7b, 0x70, 0x6f, 0x6e, 0x6d, 0x6c, 0x6b, 0x6a, 0x69, 0x68, 0x64, 0x63:
			return 0, 1, true
		default:
			r := wasm.NewReader(btBytes)
			v, err := r.I64()
			if err != nil || v < 0 {
				return 0, 0, false
			}
			if ft, ok := m.TypeFunc(uint32(v)); ok {
				return len(ft.Params), len(ft.Results), true
			}
			return 0, 0, false
		}
	}
	scanBody := func(body []byte) bool {
		if len(body) == 0 {
			return true
		}
		insts, ok := decodeSRInstsInto(body, nil)
		if !ok {
			return false
		}
		stk = stk[:0]
		ctrl = ctrl[:0]
		for _, in := range insts {
			op := in.op
			switch {
			case op == 0x02 || op == 0x03 || op == 0x04: // block, loop, if
				if op == 0x04 {
					popN(1) // condition
				}
				pN, rN, ok := blockArity(body[in.start+1 : in.end])
				if !ok {
					stk = stk[:0]
					ctrl = ctrl[:0]
					continue
				}
				h := len(stk) - pN
				if h < 0 {
					h = 0
				}
				if op == 0x03 && pN > 0 {
					// Loop parameters can receive non-constant values on backedges.
					for s := h; s < len(stk); s++ {
						stk[s].isConst = false
					}
				}
				ctrl = append(ctrl, ctrlSlot{height: h, resN: rN})
			case op == 0x05: // else
				if len(ctrl) > 0 {
					top := ctrl[len(ctrl)-1]
					if top.height <= len(stk) {
						stk = stk[:top.height]
					} else {
						stk = stk[:0]
					}
				} else {
					stk = stk[:0]
				}
			case op == 0x0b: // end
				if len(ctrl) > 0 {
					top := ctrl[len(ctrl)-1]
					ctrl = ctrl[:len(ctrl)-1]
					if top.height <= len(stk) {
						stk = stk[:top.height]
					} else {
						stk = stk[:0]
					}
					for k := 0; k < top.resN; k++ {
						pushUnknown()
					}
				} else {
					stk = stk[:0]
				}
			case op == 0x41: // i32.const
				stk = append(stk, stackSlot{isConst: true, val: int32(in.imm1)})
			case op == 0x20 || op == 0x23 || op == 0x42 || op == 0x43 || op == 0x44 || op == 0xd0 || op == 0xd2:
				pushUnknown()
			case op == 0x1a || op == 0x21 || op == 0x24:
				popN(1)
			case op == 0x22 || op == 0xd1 || op == 0xd4 || op == 0x45 || op == 0x50 ||
				(op >= 0x67 && op <= 0x69) || (op >= 0x79 && op <= 0x7b) ||
				(op >= 0x8b && op <= 0x91) || (op >= 0x99 && op <= 0x9f) ||
				(op >= 0xa7 && op <= 0xc4):
				// unary: pops 1, pushes 1 unknown
				popN(1)
				pushUnknown()
			case (op >= 0x46 && op <= 0x4f) || (op >= 0x51 && op <= 0x66) ||
				(op >= 0x6a && op <= 0x78) || (op >= 0x7c && op <= 0x8a) ||
				(op >= 0x92 && op <= 0x98) || (op >= 0xa0 && op <= 0xa6) || op == 0xd3:
				popN(2)
				pushUnknown()
			case op == 0x1b || op == 0x1c: // select
				popN(3)
				pushUnknown()
			case op == 0x28 || op == 0x29 || op == 0x2a || op == 0x2b ||
				(op >= 0x2c && op <= 0x35): // loads
				popN(1)
				pushUnknown()
			case op >= 0x36 && op <= 0x3e: // stores
				popN(2)
			case op == 0x10: // call
				localIdx := int(in.imm1)
				if localIdx >= 0 && localIdx < len(m.Code) {
					if cft, ok := m.LocalFuncType(localIdx); ok {
						popN(len(cft.Params))
						for range cft.Results {
							pushUnknown()
						}
						continue
					}
				}
				stk = stk[:0]
			case op == 0x14: // call_ref
				if cft, ok := m.TypeFunc(in.imm1); ok {
					popN(len(cft.Params) + 1)
					for range cft.Results {
						pushUnknown()
					}
				} else {
					stk = stk[:0]
				}
			case op == 0xfb:
				switch in.sub {
				case 0: // struct.new
					tidx := in.imm1
					nf := 0
					if tidx < totalTypes && isStruct[tidx] {
						nf = fieldCount[tidx]
					}
					if nf > 0 && len(stk) >= nf {
						s0 := stk[len(stk)-nf]
						recordCtor(tidx, s0.val, s0.isConst)
						popN(nf)
					} else {
						recordCtor(tidx, 0, false)
						stk = stk[:0]
					}
					pushUnknown()
				case 1: // struct.new_default
					recordCtor(in.imm1, 0, true)
					pushUnknown()
				case 2, 3, 4, 15, 20, 21, 22, 23, 26, 27, 28, 29, 30:
					popN(1)
					pushUnknown()
				case 5: // struct.set
					popN(2)
				case 6: // array.new
					popN(2)
					pushUnknown()
				case 7: // array.new_default
					popN(1)
					pushUnknown()
				case 8: // array.new_fixed
					popN(int(in.imm2))
					pushUnknown()
				case 9, 10: // array.new_data, array.new_elem
					popN(2)
					pushUnknown()
				case 11, 12, 13: // array.get*
					popN(2)
					pushUnknown()
				case 14: // array.set
					popN(3)
				case 16: // array.fill
					popN(4)
				case 17: // array.copy
					popN(5)
				default:
					stk = stk[:0]
				}
			case op == 0x0d: // br_if: pops condition only (leaves stack below intact)
				popN(1)
			case op == 0x0c || op == 0x0e || op == 0x0f || op == 0x00: // br, br_table, return, unreachable
				if len(ctrl) > 0 {
					h := ctrl[len(ctrl)-1].height
					if h < len(stk) {
						stk = stk[:h]
					}
				} else {
					stk = stk[:0]
				}
			case op == 0x25: // table.get
				popN(1)
				pushUnknown()
			case op == 0x26: // table.set
				popN(2)
			case op == 0xfc:
				if in.sub <= 7 {
					popN(1)
					pushUnknown()
				} else {
					stk = stk[:0]
				}
			case op == 0x01: // nop
			default:
				// Other control flow (try_table, etc.): reset const stack.
				stk = stk[:0]
				ctrl = ctrl[:0]
			}
		}
		return true
	}

	// Scan global initializers, table initializers, element segment initializers, and all function bodies.
	for i := range m.Globals {
		if !scanBody(m.Globals[i].Init.BodyBytes) {
			return nil
		}
	}
	for i := range m.Tables {
		if m.Tables[i].Init != nil && !scanBody(m.Tables[i].Init.BodyBytes) {
			return nil
		}
	}
	for i := range m.Elements {
		if !scanBody(m.Elements[i].Mode.Offset.BodyBytes) {
			return nil
		}
		for _, expr := range m.Elements[i].Kind.Exprs {
			if !scanBody(expr.BodyBytes) {
				return nil
			}
		}
	}
	for i := range m.Code {
		if !scanBody(m.Code[i].BodyBytes) {
			return nil
		}
	}

	out := make(map[uint32]*closedWorldBaseTags, len(tagMaps))
	for base, tm := range tagMaps {
		if disqualified[base] || len(tm) == 0 {
			continue
		}
		hasAnyUnique := false
		for _, s := range tm {
			if s != ambiguousTagSub {
				hasAnyUnique = true
				break
			}
		}
		if !hasAnyUnique {
			continue
		}
		entry := &closedWorldBaseTags{
			byTag:    tm,
			tagCount: len(tm),
		}
		if len(tm) == 2 {
			idx := 0
			for k, s := range tm {
				if idx == 0 {
					entry.tag0, entry.sub0 = k, s
				} else {
					entry.tag1, entry.sub1 = k, s
				}
				idx++
			}
		}
		out[base] = entry
	}
	if len(out) == 0 {
		return nil
	}
	return &ClosedWorldTagMap{bases: out}
}
