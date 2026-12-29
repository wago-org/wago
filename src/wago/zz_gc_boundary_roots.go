// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import gc "github.com/wago-org/wago/src/core/runtime/gc/native"

// gcArgumentRoots keeps incoming references live until the native invocation
// takes ownership. It reuses the same collector slots across calls.
type gcArgumentRoots struct {
	count          uint32
	made           uint32
	refreshBase    uint32
	pendingRefresh bool
	slots          [gcPublicSlotLimit]uint32
	argSlots       [gcPublicSlotLimit]uint32
	extra          []uint32
	extraArgSlots  []uint32
}

func (r *gcArgumentRoots) slot(index uint32) uint32 {
	if index < gcPublicSlotLimit {
		return r.slots[index]
	}
	return r.extra[index-gcPublicSlotLimit]
}

func (r *gcArgumentRoots) beginScope() (prevBase uint32, prevPending bool, prevCount uint32) {
	prevBase = r.refreshBase
	prevPending = r.pendingRefresh
	prevCount = r.count
	r.refreshBase = r.count
	r.pendingRefresh = false
	return prevBase, prevPending, prevCount
}

func (r *gcArgumentRoots) setLastArgSlot(argSlot uint32) {
	if r.count == 0 {
		return
	}
	idx := r.count - 1
	if idx < gcPublicSlotLimit {
		r.argSlots[idx] = argSlot
	} else {
		ex := int(idx - gcPublicSlotLimit)
		for len(r.extraArgSlots) <= ex {
			r.extraArgSlots = append(r.extraArgSlots, 0)
		}
		r.extraArgSlots[ex] = argSlot
	}
	r.pendingRefresh = true
}

func (r *gcArgumentRoots) refreshSerArgs(collector *gc.Collector, serArgs []byte) {
	if r == nil || !r.pendingRefresh || r.count <= r.refreshBase || collector == nil {
		return
	}
	for i := r.refreshBase; i < r.count; i++ {
		var argSlot uint32
		if i < gcPublicSlotLimit {
			argSlot = r.argSlots[i]
		} else if ex := int(i - gcPublicSlotLimit); ex < len(r.extraArgSlots) {
			argSlot = r.extraArgSlots[ex]
		} else {
			continue
		}
		off := int(argSlot) * 8
		if off+8 <= len(serArgs) {
			live := collector.GlobalSlot(r.slot(i))
			serArgs[off+0] = byte(live)
			serArgs[off+1] = byte(live >> 8)
			serArgs[off+2] = byte(live >> 16)
			serArgs[off+3] = byte(live >> 24)
			serArgs[off+4] = 0
			serArgs[off+5] = 0
			serArgs[off+6] = 0
			serArgs[off+7] = 0
		}
	}
	r.pendingRefresh = false
}

func (r *gcArgumentRoots) stage(collector *gc.Collector, ref gc.Ref) error {
	if r.count == r.made {
		slot, err := collector.NewCheckedClassifiedGlobalSlot(ref, gc.RootForeignInstance)
		if err != nil {
			return err
		}
		if r.made < gcPublicSlotLimit {
			r.slots[r.made] = slot
		} else {
			r.extra = append(r.extra, slot)
		}
		r.made++
	} else if err := collector.SetGlobalSlot(r.slot(r.count), ref); err != nil {
		return err
	}
	r.count++
	return nil
}

func (r *gcArgumentRoots) clearFrom(collector *gc.Collector, prevBase uint32, prevPending bool, prevCount uint32) {
	for i := prevCount; i < r.count; i++ {
		if err := collector.SetGlobalSlot(r.slot(i), gc.Null()); err != nil {
			panic(gcHelperFailuref("clear GC reference argument root %d: %w", i, err))
		}
	}
	r.count = prevCount
	r.refreshBase = prevBase
	r.pendingRefresh = prevPending
}

func (r *gcArgumentRoots) clear(collector *gc.Collector) {
	r.clearFrom(collector, 0, false, 0)
}

// gcCloneRoot holds the reconstructed graph through public token publication.
type gcCloneRoot struct {
	slot uint32
	made bool
}

func (r *gcCloneRoot) stage(collector *gc.Collector, ref gc.Ref) error {
	if r.made {
		return collector.SetGlobalSlot(r.slot, ref)
	}
	slot, err := collector.NewCheckedClassifiedGlobalSlot(ref, gc.RootForeignInstance)
	if err != nil {
		return err
	}
	r.slot = slot
	r.made = true
	return nil
}

func (r *gcCloneRoot) clear(collector *gc.Collector) {
	if r.made {
		_ = collector.SetGlobalSlot(r.slot, gc.Null())
	}
}
