// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"errors"
	"fmt"
)

func (c *Collector) NewStruct(typeID TypeID) (Ref, error) { return c.NewStructDefault(typeID) }

func (c *Collector) NewStructDefault(typeID TypeID) (Ref, error) {
	return c.NewStructDefaultWithRoots(typeID, nil)
}

func (c *Collector) NewStructWithRoots(typeID TypeID, values []Value, roots RootSet) (Ref, error) {
	return c.v6NewStruct(typeID, values, false, roots)
}

func (c *Collector) NewStructWithRootScratch(typeID TypeID, values []Value, roots RootSet, _ *InitializerRootScratch) (Ref, error) {
	return c.v6NewStruct(typeID, values, false, roots)
}

func (c *Collector) NewStructWordsPrevalidatedWithRootScratch(typeID TypeID, words []uint64, roots RootSet, _ *InitializerWordRootScratch) (Ref, error) {
	return c.v6NewStructWords(typeID, words, roots)
}

func (c *Collector) NewStructUninitializedWithRoots(typeID TypeID, roots RootSet) (Ref, error) {
	return c.v6NewStruct(typeID, nil, false, roots)
}

func (c *Collector) NewStructDefaultWithRoots(typeID TypeID, roots RootSet) (Ref, error) {
	return c.v6NewStruct(typeID, nil, true, roots)
}

func (c *Collector) ReserveDeadStructAllocation(typeID TypeID, roots RootSet) (Ref, error) {
	return c.v6NewStruct(typeID, nil, false, roots)
}

func (c *Collector) NewArray(typeID TypeID, length uint32, init Value) (Ref, error) {
	return c.NewArrayWithRoots(typeID, length, init, nil)
}

func (c *Collector) CheckArrayAllocation(typeID TypeID, length uint32) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	if int(typeID) >= len(c.types) {
		return fmt.Errorf("gc: unknown type %d", typeID)
	}
	d := c.types[typeID]
	if d.Kind != KindArray {
		return errors.New("gc: not array")
	}
	_, err := ArraySize(d, length)
	return err
}

func (c *Collector) ReserveDeadArrayAllocation(typeID TypeID, length uint32, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, nil, nil, false, roots)
}

func (c *Collector) ReserveDeadDefaultArrayAllocation(typeID TypeID, length uint32, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, nil, nil, true, roots)
}

func (c *Collector) NewArrayFixedWithRoots(typeID TypeID, values []Value, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, uint32(len(values)), nil, values, false, roots)
}

func (c *Collector) NewArrayFixedPrevalidatedWithRoots(typeID TypeID, values []Value, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, uint32(len(values)), nil, values, false, roots)
}

func (c *Collector) NewArrayFixedWithRootScratch(typeID TypeID, values []Value, roots RootSet, _ *ArrayInitializerRootScratch) (Ref, error) {
	return c.v6NewArray(typeID, uint32(len(values)), nil, values, false, roots)
}

func (c *Collector) NewArrayFixedPrevalidatedWithRootScratch(typeID TypeID, values []Value, roots RootSet, _ *ArrayInitializerRootScratch) (Ref, error) {
	return c.v6NewArray(typeID, uint32(len(values)), nil, values, false, roots)
}

func (c *Collector) NewArrayWithRootScratch(typeID TypeID, length uint32, init Value, roots RootSet, _ *ArrayInitializerRootScratch) (Ref, error) {
	return c.v6NewArray(typeID, length, &init, nil, false, roots)
}

func (c *Collector) NewArrayWithRoots(typeID TypeID, length uint32, init Value, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, &init, nil, false, roots)
}

func (c *Collector) NewRefArrayWithRoots(typeID TypeID, length uint32, init RootSlot, roots RootSet) (Ref, error) {
	if init == nil {
		return Null(), errors.New("gc: nil array initializer root slot")
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	v := RefValue(init.GetRef())
	return c.v6NewArray(typeID, length, &v, nil, false, withExtraRoot(roots, init))
}

func (c *Collector) NewArrayDefault(typeID TypeID, length uint32) (Ref, error) {
	return c.NewArrayDefaultWithRoots(typeID, length, nil)
}

func (c *Collector) NewArrayUninitializedWithRoots(typeID TypeID, length uint32, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, nil, nil, false, roots)
}

func (c *Collector) NewArrayDefaultWithRoots(typeID TypeID, length uint32, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, nil, nil, true, roots)
}

func (c *Collector) NewArrayDefaultPrevalidatedWithRoots(typeID TypeID, length uint32, roots RootSet) (Ref, error) {
	return c.v6NewArray(typeID, length, nil, nil, true, roots)
}

func (c *Collector) ObjectType(ref Ref) (TypeID, error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, err
	}
	return d.ID, nil
}

func (c *Collector) ArrayLen(ref Ref) (uint32, error) {
	return c.v6ArrayLen(ref)
}

func (c *Collector) ArrayLenTyped(ref Ref, required TypeID, exact bool) (length uint32, actual TypeID, matched bool, err error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, 0, false, err
	}
	actual = d.ID
	if !c.typeMatches(actual, required, exact) {
		return 0, actual, false, nil
	}
	length, err = c.v6ArrayLen(ref)
	return length, actual, err == nil, err
}

func (c *Collector) StructGet(ref Ref, field uint32) (Value, error) {
	return c.v6StructGet(ref, int(field))
}

func (c *Collector) StructGetTyped(ref Ref, required TypeID, exact bool, field uint32) (value Value, actual TypeID, matched bool, err error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return Value{}, 0, false, err
	}
	actual = d.ID
	if !c.typeMatches(actual, required, exact) {
		return Value{}, actual, false, nil
	}
	value, err = c.v6StructGet(ref, int(field))
	return value, actual, err == nil, err
}

func (c *Collector) StructGetFinalRef(ref Ref, required TypeID, field uint32) (value Ref, matched bool, err error) {
	v, _, matched, err := c.StructGetTyped(ref, required, true, field)
	if err != nil || !matched {
		return Null(), matched, err
	}
	return v.Ref, true, nil
}

func (c *Collector) StructSet(ref Ref, field uint32, value Value) error {
	return c.v6StructSet(ref, int(field), value)
}

func (c *Collector) StructSetTyped(ref Ref, required TypeID, exact bool, field uint32, value Value) (actual TypeID, matched bool, err error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, false, err
	}
	actual = d.ID
	if !c.typeMatches(actual, required, exact) {
		return actual, false, nil
	}
	err = c.v6StructSet(ref, int(field), value)
	return actual, err == nil, err
}

func (c *Collector) ArrayGet(ref Ref, index uint32) (Value, error) {
	return c.v6ArrayGet(ref, index)
}

func (c *Collector) ArrayGetTyped(ref Ref, required TypeID, exact bool, index uint32) (value Value, actual TypeID, matched bool, err error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return Value{}, 0, false, err
	}
	actual = d.ID
	if !c.typeMatches(actual, required, exact) {
		return Value{}, actual, false, nil
	}
	value, err = c.v6ArrayGet(ref, index)
	return value, actual, err == nil, err
}

func (c *Collector) ArraySet(ref Ref, index uint32, value Value) error {
	return c.v6ArraySet(ref, index, value)
}

func (c *Collector) ArraySetDeferredBarrier(ref Ref, index uint32, value Value) error {
	return c.v6ArraySet(ref, index, value)
}

func (c *Collector) ArraySetTyped(ref Ref, required TypeID, exact bool, index uint32, value Value) (actual TypeID, matched bool, err error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, false, err
	}
	actual = d.ID
	if !c.typeMatches(actual, required, exact) {
		return actual, false, nil
	}
	err = c.v6ArraySet(ref, index, value)
	return actual, err == nil, err
}

func (c *Collector) ArrayFill(ref Ref, start uint32, value Value, length uint32) error {
	return c.v6ArrayFill(ref, start, value, length)
}

func (c *Collector) ArrayFillNoBarrier(ref Ref, start uint32, value Value, length uint32) error {
	return c.v6ArrayFill(ref, start, value, length)
}

func (c *Collector) ArrayInitData(dst Ref, dstStart uint32, data []byte, srcStart uint32, length uint32) error {
	return c.v6ArrayInitData(dst, dstStart, data, srcStart, length)
}

func (c *Collector) ArrayInitWords(dst Ref, dstStart uint32, words []uint64) error {
	return c.v6ArrayInitWords(dst, dstStart, words)
}

func (c *Collector) ArrayCopy(dst Ref, dstStart uint32, src Ref, srcStart uint32, length uint32) error {
	return c.v6ArrayCopy(dst, dstStart, src, srcStart, length)
}

func (c *Collector) typeMatches(actual, required TypeID, exact bool) bool {
	if actual == required {
		return true
	}
	if exact {
		return false
	}
	ok, _ := c.TypeSubtype(actual, required)
	return ok
}
