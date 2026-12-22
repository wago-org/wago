// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && riscv64 && !tinygo && !wago_target_tinygo

package gc

import (
	"errors"

	"github.com/wago-org/wago/internal/gc/cage"
	v6types "github.com/wago-org/wago/internal/gc/types"
)

// ObjectTraceCursor keeps a descriptor position across a runtime's joint-domain
// mark steps. It contains no object pointer and must be reset for each object.
type ObjectTraceCursor struct {
	payloadIdx uint32
	edgeIdx    uint32
	payloadEnd bool
}

// ObjectRefVisitor consumes a child reference in this collector's domain.
// The visitor must not mutate collector objects, roots, or the edge source.
type ObjectRefVisitor interface{ VisitObjectRef(Ref) }

// PersistentSlotCount and PersistentSlotRef expose the stable slot directories
// to a bounded joint-domain owner walk. The collector mutator lock is required.
func (c *Collector) PersistentSlotCount(kind SlotKind) uint32 {
	switch kind {
	case SlotGlobal:
		return uint32(len(c.globalSlots))
	case SlotTable:
		return uint32(len(c.tableSlots))
	default:
		panic("gc: invalid persistent slot directory")
	}
}

func (c *Collector) PersistentSlotRef(kind SlotKind, index uint32) (Ref, error) {
	if err := c.errIfClosed(); err != nil {
		return Null(), err
	}
	switch kind {
	case SlotGlobal:
		return c.CheckedGlobalSlot(index)
	case SlotTable:
		return c.CheckedTableSlot(index)
	default:
		return Null(), errors.New("gc: invalid persistent slot directory")
	}
}

// ObjectMayHaveChildren lets a joint mark avoid a queue row for scalar leaves.
// A private Env can still carry a cross-domain producer edge in runtime metadata.
func (c *Collector) ObjectMayHaveChildren(ref Ref) (bool, error) {
	desc, _, _, err := c.v6LookupDesc(ref)
	if err != nil {
		return false, err
	}
	return desc.HasRefs || c.objectEdgeCount(ref) != 0, nil
}

// TraceObjectChildren reads at most entries descriptor or ownership entries.
// It does not change collector marks. The runtime must hold this collector's
// mutator lock; the cursor and edge indexes follow ObjectEdgeSource's rules.
func (c *Collector) TraceObjectChildren(ref Ref, cursor *ObjectTraceCursor, entries uint32, visitor ObjectRefVisitor) (used uint32, complete bool, err error) {
	if cursor == nil || visitor == nil || entries == 0 || entries > 65536 {
		return 0, false, errors.New("gc: invalid bounded object trace request")
	}
	if err := c.errIfClosed(); err != nil {
		return 0, false, err
	}
	desc, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, false, errors.New("gc: object trace requires a live object")
	}
	if !cursor.payloadEnd && desc.HasRefs {
		switch desc.Kind {
		case KindStruct:
			for int(cursor.payloadIdx) < len(desc.Fields) && used < entries {
				i := int(cursor.payloadIdx)
				cursor.payloadIdx++
				if desc.Fields[i].Kind != StorageRef && desc.Fields[i].Kind != StorageRefNull {
					continue
				}
				used++
				raw := *(*v6types.WasmRef)(cage.Ptr(addr + uintptr(v6Desc.Fields[i].Offset)))
				child := Ref(raw)
				if child.IsObj() {
					visitor.VisitObjectRef(child)
				}
			}
			if int(cursor.payloadIdx) >= len(desc.Fields) {
				cursor.payloadEnd = true
			}
		case KindArray:
			arrLen := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
			elemBase := addr + v6types.ArrayPayloadOffset
			elemSize := uintptr(v6Desc.ElemSize)
			for cursor.payloadIdx < arrLen && used < entries {
				raw := *(*v6types.WasmRef)(cage.Ptr(elemBase + uintptr(cursor.payloadIdx)*elemSize))
				cursor.payloadIdx++
				used++
				child := Ref(raw)
				if child.IsObj() {
					visitor.VisitObjectRef(child)
				}
			}
			if cursor.payloadIdx >= arrLen {
				cursor.payloadEnd = true
			}
		default:
			cursor.payloadEnd = true
		}
	} else {
		cursor.payloadEnd = true
	}
	if !cursor.payloadEnd {
		return used, false, nil
	}
	source := c.objectEdgeSource()
	if source == nil {
		return used, true, nil
	}
	edgeCount := source.ObjectEdgeCount(ref)
	for cursor.edgeIdx < edgeCount && used < entries {
		child := source.ObjectEdgeAt(ref, cursor.edgeIdx)
		cursor.edgeIdx++
		used++
		if child.IsObj() {
			visitor.VisitObjectRef(child)
		}
	}
	return used, cursor.edgeIdx >= edgeCount, nil
}

// TracePersistentRoots reads a bounded range of one persistent slot directory.
// Conditional slots are omitted: the runtime must reach their managed owner.
// The callback always receives references belonging to this collector.
func (c *Collector) TracePersistentRoots(kind SlotKind, index, entries uint32, visitor ObjectRefVisitor) (next uint32, complete bool, err error) {
	if visitor == nil || entries == 0 || entries > 65536 {
		return index, false, errors.New("gc: invalid bounded persistent root trace request")
	}
	if err := c.errIfClosed(); err != nil {
		return index, false, err
	}
	var slots []Ref
	switch kind {
	case SlotGlobal:
		slots = c.globalSlots
	case SlotTable:
		slots = c.tableSlots
	default:
		return index, false, errors.New("gc: invalid persistent root trace directory")
	}
	if uint64(index) > uint64(len(slots)) {
		return index, false, errors.New("gc: persistent root trace cursor outside directory")
	}
	for entries != 0 && uint64(index) < uint64(len(slots)) {
		if c.persistentRootIsStrong(kind, index) {
			visitor.VisitObjectRef(slots[index])
		}
		index++
		entries--
	}
	return index, uint64(index) == uint64(len(slots)), nil
}
