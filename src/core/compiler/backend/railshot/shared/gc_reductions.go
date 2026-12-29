// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "github.com/wago-org/wago/src/core/compiler/wasm"

// MatchGCArrayFillReduction proves a complete loop with one confined reference
// local whose constructor is immediately overwritten by a full fill and whose
// only read returns the induction variable.
func MatchGCArrayFillReduction(
	code []byte,
	nLocals int,
	isObjectLocal func(idx uint32) bool,
	isI32Local func(idx uint32) bool,
	stagedArraySubtype func(typeIdx uint32) (wasm.SubType, bool),
) (uint32, uint32, bool) {
	r := wasm.ReaderFrom(code)
	b := func(want byte) bool { v, err := r.Byte(); return err == nil && v == want }
	u := func(want uint32) bool { v, err := r.U32(); return err == nil && v == want }
	local := func() (uint32, bool) {
		if !b(0x20) {
			return 0, false
		}
		v, err := r.U32()
		return v, err == nil && int(v) < nLocals
	}
	if !b(0x03) || !b(0x40) {
		return 0, 0, false
	}
	acc, ok := local()
	if !ok || acc == 0 {
		return 0, 0, false
	}
	if !b(0x02) || !b(0x7f) || !b(0x41) {
		return 0, 0, false
	}
	initial, err := r.I32()
	if err != nil || initial != 0 || !b(0x41) {
		return 0, 0, false
	}
	length, err := r.I32()
	if err != nil || length <= 0 || length > 64 || length&(length-1) != 0 || !b(0xfb) || !u(6) {
		return 0, 0, false
	}
	source, err := r.U32()
	if err != nil {
		return 0, 0, false
	}
	typ, ok := stagedArraySubtype(source)
	if !ok || !typ.Final {
		return 0, 0, false
	}
	field := typ.Comp.Array
	if field.Mut() != wasm.Var || field.Storage().Packed() || field.Storage().Val() != wasm.I32 {
		return 0, 0, false
	}
	if !b(0x21) {
		return 0, 0, false
	}
	object, err := r.U32()
	if err != nil || object == 0 || object == acc || int(object) >= nLocals || !isObjectLocal(object) {
		return 0, 0, false
	}
	for i := 0; i < nLocals; i++ {
		if uint32(i) != object && !isI32Local(uint32(i)) {
			return 0, 0, false
		}
	}
	x, ok := local()
	if !ok || x != object || !b(0x41) {
		return 0, 0, false
	}
	start, err := r.I32()
	if err != nil || start != 0 {
		return 0, 0, false
	}
	counter, ok := local()
	if !ok || counter == 0 || counter == acc || counter == object || !b(0x41) {
		return 0, 0, false
	}
	fillLength, err := r.I32()
	if err != nil || fillLength != length || !b(0xfb) || !u(16) || !u(source) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != object {
		return 0, 0, false
	}
	index, ok := local()
	if !ok || index != counter || !b(0x41) {
		return 0, 0, false
	}
	mask, err := r.I32()
	if err != nil || mask != length-1 || !b(0x71) || !b(0xfb) || !u(11) || !u(source) {
		return 0, 0, false
	}
	if !b(0x0b) || !b(0x6a) || !b(0x21) || !u(acc) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != counter || !b(0x41) {
		return 0, 0, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !b(0x6a) || !b(0x21) || !u(counter) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != counter {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != 0 || !b(0x49) || !b(0x0d) || !u(0) || !b(0x0b) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != acc || !b(0x0b) {
		return 0, 0, false
	}
	if _, more := r.Peek(); more {
		return 0, 0, false
	}
	return source, uint32(length), true
}

// MatchGCArrayReduction proves the complete unsigned induction sum of
// immediately consumed uniform arrays.
func MatchGCArrayReduction(
	code []byte,
	nLocals int,
	stagedArraySubtype func(typeIdx uint32) (wasm.SubType, bool),
) (uint32, uint32, bool) {
	r := wasm.ReaderFrom(code)
	b := func(want byte) bool { v, err := r.Byte(); return err == nil && v == want }
	u := func(want uint32) bool { v, err := r.U32(); return err == nil && v == want }
	local := func() (uint32, bool) {
		if !b(0x20) {
			return 0, false
		}
		v, err := r.U32()
		return v, err == nil && int(v) < nLocals
	}
	if !b(0x03) || !b(0x40) {
		return 0, 0, false
	}
	acc, ok := local()
	if !ok || acc == 0 {
		return 0, 0, false
	}
	counter, ok := local()
	if !ok || counter == 0 || counter == acc || !b(0x41) {
		return 0, 0, false
	}
	length, err := r.I32()
	if err != nil || length <= 0 || length > 64 || length&(length-1) != 0 || !b(0xfb) || !u(6) {
		return 0, 0, false
	}
	source, err := r.U32()
	if err != nil {
		return 0, 0, false
	}
	typ, ok := stagedArraySubtype(source)
	if !ok || !typ.Final {
		return 0, 0, false
	}
	field := typ.Comp.Array
	if field.Storage().Packed() || field.Storage().Val() != wasm.I32 {
		return 0, 0, false
	}
	index, ok := local()
	if !ok || index != counter || !b(0x41) {
		return 0, 0, false
	}
	mask, err := r.I32()
	if err != nil || mask != length-1 || !b(0x71) || !b(0xfb) || !u(11) || !u(source) {
		return 0, 0, false
	}
	if !b(0x6a) || !b(0x21) || !u(acc) {
		return 0, 0, false
	}
	x, ok := local()
	if !ok || x != counter || !b(0x41) {
		return 0, 0, false
	}
	step, err := r.I32()
	if err != nil || step != 1 || !b(0x6a) || !b(0x21) || !u(counter) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != counter {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != 0 || !b(0x49) || !b(0x0d) || !u(0) || !b(0x0b) {
		return 0, 0, false
	}
	x, ok = local()
	if !ok || x != acc || !b(0x0b) {
		return 0, 0, false
	}
	if _, more := r.Peek(); more {
		return 0, 0, false
	}
	return source, uint32(length), true
}

// MatchGCStructReduction proves a complete, effect-free unsigned induction sum
// whose per-iteration scalar comes from an immediately consumed fresh struct.
func MatchGCStructReduction(
	code []byte,
	nLocals int,
	stagedStructType func(typeIdx uint32) (wasm.SubType, bool),
	constructorSubtypeProof func(source, target uint32) bool,
) (uint32, bool) {
	r := wasm.ReaderFrom(code)
	byteIs := func(want byte) bool { got, err := r.Byte(); return err == nil && got == want }
	local := func() (uint32, bool) {
		if !byteIs(0x20) {
			return 0, false
		}
		v, err := r.U32()
		return v, err == nil && int(v) < nLocals
	}
	immIs := func(want uint32) bool { got, err := r.U32(); return err == nil && got == want }
	if !byteIs(0x03) || !byteIs(0x40) {
		return 0, false
	}
	acc, ok := local()
	if !ok || acc == 0 {
		return 0, false
	}
	var locals [8]int
	fields := 0
	for fields < len(locals) {
		op, ok := r.Peek()
		if !ok {
			return 0, false
		}
		if op == 0xfb {
			break
		}
		if op == 0x20 {
			x, ok := local()
			if !ok {
				return 0, false
			}
			locals[fields] = int(x)
		} else if op == 0x41 {
			_, _ = r.Byte()
			if _, err := r.I32(); err != nil {
				return 0, false
			}
			locals[fields] = -1
		} else {
			return 0, false
		}
		fields++
	}
	if !byteIs(0xfb) || !immIs(0) {
		return 0, false
	}
	source, err := r.U32()
	if err != nil {
		return 0, false
	}
	st, ok := stagedStructType(source)
	if !ok || len(st.Comp.Fields) != fields {
		return 0, false
	}
	for _, field := range st.Comp.Fields {
		if field.Storage().Packed() || field.Storage().Val() != wasm.I32 {
			return 0, false
		}
	}
	if !byteIs(0xfb) {
		return 0, false
	}
	sub, err := r.U32()
	if err != nil {
		return 0, false
	}
	if sub == 22 || sub == 23 {
		exact, target, err := r.RefHeapType()
		if err != nil || target < 0 || (exact && uint32(target) != source) || (!exact && !constructorSubtypeProof(source, uint32(target))) {
			return 0, false
		}
		if !byteIs(0xfb) {
			return 0, false
		}
		sub, err = r.U32()
		if err != nil {
			return 0, false
		}
	}
	if sub != 2 {
		return 0, false
	}
	access, err := r.U32()
	if err != nil || !constructorSubtypeProof(source, access) {
		return 0, false
	}
	field, err := r.U32()
	if err != nil || int(field) >= fields {
		return 0, false
	}
	counter := locals[field]
	if counter <= 0 || uint32(counter) == acc {
		return 0, false
	}
	if !byteIs(0x6a) || !byteIs(0x21) || !immIs(acc) {
		return 0, false
	}
	x, ok := local()
	if !ok || x != uint32(counter) {
		return 0, false
	}
	if !byteIs(0x41) {
		return 0, false
	}
	step, err := r.I32()
	if err != nil || step != 1 {
		return 0, false
	}
	if !byteIs(0x6a) || !byteIs(0x21) || !immIs(uint32(counter)) {
		return 0, false
	}
	x, ok = local()
	if !ok || x != uint32(counter) {
		return 0, false
	}
	x, ok = local()
	if !ok || x != 0 {
		return 0, false
	}
	if !byteIs(0x49) || !byteIs(0x0d) || !immIs(0) || !byteIs(0x0b) {
		return 0, false
	}
	x, ok = local()
	if !ok || x != acc || !byteIs(0x0b) {
		return 0, false
	}
	if _, more := r.Peek(); more {
		return 0, false
	}
	return source, true
}
