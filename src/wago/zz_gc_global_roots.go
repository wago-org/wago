// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	v6types "github.com/wago-org/wago/internal/gc/types"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

var (
	errGenericGCRootMapping = errors.New("generic GC boundary collection has an invalid global root mapping")
	errGenericGCNonCompact  = errors.New("generic GC boundary collection found a non-compact reference")
)

type gcGlobalRootMapping struct {
	GlobalIndex uint32
	SlotIndex   uint32
}

// installGlobalRootMappings completes the private construction-time directory.
func (in *Instance) installGlobalRootMappings(public *gcPublicState, mappings []gcGlobalRootMapping) error {
	for i, g := range in.c.Globals {
		if !isGCRefValType(g.Type) || i >= len(in.globalCells) || in.globalCells[i] == nil {
			continue
		}
		mapped := false
		for _, mapping := range mappings {
			if mapping.GlobalIndex == uint32(i) {
				mapped = true
				break
			}
		}
		if mapped {
			continue
		}
		bits := readGlobalObject(in.globalCells[i], g.Type)
		ref := gc.Ref(uint32(bits))
		if bits != uint64(ref) {
			return fmt.Errorf("global %d contains non-compact generic GC reference %#x", i, bits)
		}
		slot, err := in.gc.NewCheckedGlobalSlot(ref)
		if err != nil {
			return fmt.Errorf("global %d generic GC root: %w", i, err)
		}
		mappings = append(mappings, gcGlobalRootMapping{GlobalIndex: uint32(i), SlotIndex: slot})
	}
	public.setGlobalRootMappings(mappings)
	if st := in.gc.V6Store(); st != nil {
		// Invariant 7: register Wasm ref globals, native GC-ref tables, and live
		// passive GC-ref element segments directly on Store.VisitRoots so Minor GC,
		// ResetEpoch, Major mark start, and Evacuation always see and patch them
		// even during background DREDGE handshakes or EmptyRoots const-expr allocs.
		var cells []*Global
		seenGlobal := make(map[int]bool, len(mappings))
		if len(mappings) > 0 {
			cells = make([]*Global, 0, len(mappings))
			for _, m := range mappings {
				gi := int(m.GlobalIndex)
				if gi < len(in.globalCells) && in.globalCells[gi] != nil {
					cells = append(cells, in.globalCells[gi])
					seenGlobal[gi] = true
				}
			}
		}
		for i, g := range in.c.Globals {
			if g.Type == ValExternRef && !seenGlobal[i] && i < len(in.globalCells) && in.globalCells[i] != nil {
				cells = append(cells, in.globalCells[i])
			}
		}
		var gcTableIndices []int
		if !in.c.usesLegacyGCTableRoots() {
			for ti := 0; ti < in.c.tableCount(); ti++ {
				et := in.c.tableElementType(ti)
				if isGCRefValType(et) || et == ValExternRef {
					gcTableIndices = append(gcTableIndices, ti)
				}
			}
		}
		var passiveGCIndices []int
		for i := range in.c.passiveElems {
			elem := &in.c.passiveElems[i]
			rt := normalizedElemRefType(elem.RefType)
			if elem.Mode == ElemModePassive && (isGCRefValType(rt) || rt == ValExternRef) {
				passiveGCIndices = append(passiveGCIndices, i)
			}
		}
		st.RegisterRootSource(func(visit func(slot *v6types.WasmRef)) {
			if in.v6RootsDetached.Load() {
				return
			}
			for _, cell := range cells {
				if cell == nil || len(cell.cell) < 8 {
					continue
				}
				oldBits := binary.LittleEndian.Uint64(cell.cell)
				oldRef := v6types.WasmRef(uint32(oldBits))
				if oldBits != uint64(oldRef) {
					continue
				}
				r := oldRef
				visit(&r)
				if r != oldRef {
					binary.LittleEndian.PutUint64(cell.cell, uint64(r))
				}
			}
			for _, ti := range gcTableIndices {
				desc := in.tableDescriptor(ti)
				if len(desc) < 8 {
					continue
				}
				n := int(binary.LittleEndian.Uint32(desc))
				for j := 0; j < n && 8+j*8+8 <= len(desc); j++ {
					off := 8 + j*8
					oldBits := binary.LittleEndian.Uint64(desc[off:])
					oldRef := v6types.WasmRef(uint32(oldBits))
					if oldBits != uint64(oldRef) {
						continue
					}
					r := oldRef
					visit(&r)
					if r != oldRef {
						binary.LittleEndian.PutUint64(desc[off:], uint64(r))
					}
				}
			}
			if len(passiveGCIndices) > 0 && in.jm != nil {
				if passiveBase := in.jm.PassiveElemPtr(); passiveBase != 0 {
					for _, ei := range passiveGCIndices {
						elem := &in.c.passiveElems[ei]
						descAddr := passiveBase + uintptr(ei*coreruntime.PassiveElemDescBytes)
						desc := unsafe.Slice((*byte)(offHeapPtr(descAddr)), coreruntime.PassiveElemDescBytes)
						entries := uintptr(binary.LittleEndian.Uint64(desc))
						length := uint64(binary.LittleEndian.Uint32(desc[8:]))
						if entries == 0 || length == 0 || length > uint64(len(elem.Values)) {
							continue
						}
						for j := uint64(0); j < length; j++ {
							slotPtr := (*uint64)(offHeapPtr(entries + uintptr(j*8)))
							oldBits := *slotPtr
							oldRef := v6types.WasmRef(uint32(oldBits))
							if oldBits != uint64(oldRef) {
								continue
							}
							r := oldRef
							visit(&r)
							if r != oldRef {
								*slotPtr = uint64(r)
							}
						}
					}
				}
			}
			// Walk parked Wasm host-call frames unconditionally (root visiting is
			// idempotent across Minor GC, Mark Start, and Evacuation) so sibling
			// instances, EmptyRoots, foreign clones, and DREDGE parked handshakes
			// all mark and relocate this instance's parked Wasm stack frames.
			if collectorObjectTokensBuilt {
				if state := in.existingPublicGCState(); state != nil && state.hasGCHostActivations() {
					roots := in.gcCollectFrameRoots(state)
					roots.rangeSuspendedRoots(in, state, func(slot gc.RootSlot) bool {
						old := v6types.WasmRef(slot.GetRef())
						r := old
						visit(&r)
						if r != old {
							slot.SetRef(gc.Ref(r))
						}
						return true
					}, nil)
				}
			}
		})
	}
	return nil
}

func (in *Instance) parkV6ForHostCall() bool {
	if in == nil || in.gc == nil {
		return false
	}
	st := in.gc.V6Store()
	if st == nil || !st.IsNativeHeld() {
		return false
	}
	st.ParkForHostCall()
	return true
}

func (in *Instance) unparkV6StoreOnly() {
	if in == nil || in.gc == nil {
		return
	}
	if st := in.gc.V6Store(); st != nil {
		st.UnparkFromHostCall()
	}
}

type v6EnteredStores struct {
	inline [4]*gc.Collector
	extra  []*gc.Collector
	n      int
}

func (e *v6EnteredStores) add(collector *gc.Collector) {
	if e.n < len(e.inline) {
		e.inline[e.n] = collector
	} else {
		e.extra = append(e.extra, collector)
	}
	e.n++
}

func (e *v6EnteredStores) at(i int) *gc.Collector {
	if i < len(e.inline) {
		return e.inline[i]
	}
	return e.extra[i-len(e.inline)]
}

func (in *Instance) enterV6NativeImportedDomains() v6EnteredStores {
	var entered v6EnteredStores
	if !collectorRuntimeForImage || in == nil || in.executionFlags.Load()&executionFlagImportedGCDomain == 0 {
		return entered
	}
	domains := in.gcInvocationDomains()
	for i := 0; i < domains.len(); i++ {
		domain := domains.at(i)
		if domain == nil || domain.collector == nil || domain.collector == in.gc {
			continue
		}
		if st := domain.collector.V6Store(); st != nil && !st.IsNativeHeld() {
			st.EnterNative()
			entered.add(domain.collector)
		}
	}
	return entered
}

func (e *v6EnteredStores) leave() {
	for i := e.n - 1; i >= 0; i-- {
		if st := e.at(i).V6Store(); st != nil {
			st.LeaveNative()
		}
	}
}

func (in *Instance) snapshotV6ImportedDomains(excludeA, excludeB *Instance) v6EnteredStores {
	var snap v6EnteredStores
	if !collectorRuntimeForImage || in == nil || in.executionFlags.Load()&executionFlagImportedGCDomain == 0 {
		return snap
	}
	var gcA, gcB *gc.Collector
	if excludeA != nil {
		gcA = excludeA.gc
	}
	if excludeB != nil {
		gcB = excludeB.gc
	}
	domains := in.gcInvocationDomains()
	for i := 0; i < domains.len(); i++ {
		domain := domains.at(i)
		if domain == nil || domain.collector == nil || domain.collector == gcA || domain.collector == gcB {
			continue
		}
		if st := domain.collector.V6Store(); st != nil && st.IsNativeHeld() {
			snap.add(domain.collector)
		}
	}
	return snap
}

func (e *v6EnteredStores) park() {
	for i := 0; i < e.n; i++ {
		if st := e.at(i).V6Store(); st != nil {
			st.ParkForHostCall()
		}
	}
}

func (e *v6EnteredStores) unpark() {
	for i := e.n - 1; i >= 0; i-- {
		if st := e.at(i).V6Store(); st != nil {
			st.UnparkFromHostCall()
		}
	}
}

func (in *Instance) unparkV6FromHostCall(activation gcHostActivationToken, results []uint64) {
	if in == nil || in.gc == nil {
		return
	}
	st := in.gc.V6Store()
	if st == nil {
		return
	}
	lockedDomain := in.lockGCCollector()
	defer unlockGCCollector(lockedDomain)
	if parkedState, index := gcHostActivationRootState(activation); parkedState != nil && int(index) < gcHostActivationLimit {
		parkedState.mu.Lock()
		defer parkedState.mu.Unlock()
		st.UnparkFromHostCall()
		if roots := parkedState.parkedRoots(index); roots != nil {
			for i := uint8(0); i < roots.results.count; i++ {
				if rIdx := int(roots.results.resultIdx[i]); rIdx != 0xff && rIdx < len(results) {
					results[rIdx] = uint64(in.gc.GlobalSlot(roots.results.slots[i]))
				}
			}
			if i, err := roots.arguments.clear(in.gc); err != nil {
				panic(gcHelperFailuref("clear GC host argument root %d: %w", i, err))
			}
			if i, err := roots.results.clear(in.gc); err != nil {
				panic(gcHelperFailuref("clear GC host result root %d: %w", i, err))
			}
		}
		return
	}
	st.UnparkFromHostCall()
}

// captureV6PendingResultRootsLocked copies raw 32-bit WasmRef return values
// from in.results into Store.pendingResultRoots while Store.mu is still held
// before LeaveNative(), preventing concurrent DREDGE cycles from collecting or
// relocating returned objects before translatePublicReferenceResults roots them.
func (in *Instance) captureV6PendingResultRootsLocked() {
	if in == nil || in.gc == nil || len(in.v6PendingResTypes) == 0 {
		return
	}
	st := in.gc.V6Store()
	if st == nil {
		return
	}
	var refsBuf [64]v6types.WasmRef
	refs := refsBuf[:0]
	slot := 0
	for _, rt := range in.v6PendingResTypes {
		if rt == ValV128 {
			slot += 2
			continue
		}
		if rt == ValAnyRef || rt == ValExnRef || rt == ValExternRef {
			off := slot * 8
			if off+4 <= len(in.results) {
				refs = append(refs, v6types.WasmRef(binary.LittleEndian.Uint32(in.results[off:])))
			} else {
				refs = append(refs, 0)
			}
		}
		slot++
	}
	if len(refs) > 0 {
		st.SetPendingResultRoots(refs)
		in.v6PendingCaptured = true
	}
}

func (in *Instance) clearV6PendingResultRoots() {
	if in == nil || in.gc == nil {
		return
	}
	if st := in.gc.V6Store(); st != nil {
		unlockNative := in.lockNativeExecutionMuOnly()
		defer unlockNative()
		acquired := in.gc.V6EnterRunning()
		st.ClearPendingResultRoots()
		in.gc.V6LeaveRunning(acquired)
	}
}

func (in *Instance) pendingV6ResultRefLocked(idx int) (gc.Ref, bool) {
	if in == nil || in.gc == nil || !in.v6PendingCaptured || idx < 0 {
		return gc.Null(), false
	}
	st := in.gc.V6Store()
	if st == nil {
		return gc.Null(), false
	}
	r, ok := st.GetPendingResultRoot(idx)
	if !ok {
		return gc.Null(), false
	}
	return gc.Ref(r), true
}

// syncGenericGCGlobalRootsLocked mirrors native object references into
// collector slots before a collection. The caller holds the required locks.
func (in *Instance) syncGenericGCGlobalRootsLocked(public *gcPublicState) error {
	if !collectorObjectTokensBuilt || in == nil || in.gc == nil || public == nil {
		return nil
	}
	for _, mapping := range public.globalRootMappings() {
		if int(mapping.GlobalIndex) >= len(in.globalCells) || in.globalCells[mapping.GlobalIndex] == nil {
			return errGenericGCRootMapping
		}
		typ := ValAnyRef
		if int(mapping.GlobalIndex) < len(in.c.Globals) {
			typ = in.c.Globals[mapping.GlobalIndex].Type
		}
		bits := readGlobalObject(in.globalCells[mapping.GlobalIndex], typ)
		ref := gc.Ref(uint32(bits))
		if bits != uint64(ref) {
			return errGenericGCNonCompact
		}
		if err := in.gc.SetGlobalSlot(mapping.SlotIndex, ref); err != nil {
			return err
		}
	}
	return nil
}

// reconcileGCGlobalRoots synchronizes exact staged mutable GC global cells with
// their checked collector slots after every successful native invocation. Native
// allocation can now satisfy several constructors without a Go helper boundary,
// so helper-triggered synchronization alone is no longer authoritative.
func (in *Instance) reconcileGCGlobalRoots() error {
	if !collectorObjectTokensBuilt || in == nil || in.gc == nil || in.c == nil || !in.c.hasGCRefGlobals() {
		return nil
	}
	var staged []gcGlobalRootMapping
	if wasmGCBuilt {
		if state := in.pluginState.Load(); state != nil {
			staged = state.stagedGlobalRoots()
		}
	}
	public := in.existingPublicGCState()
	hasGeneric := public != nil && len(public.globalRootMappings()) != 0
	if !hasGeneric && len(staged) == 0 {
		return nil
	}
	if public == nil {
		public = in.publicGCState()
	}
	unlockNative := in.lockNativeExecutionMuOnly()
	defer unlockNative()
	public.mu.Lock()
	defer public.mu.Unlock()
	v6Held := in.gc.V6EnterRunning()
	defer in.gc.V6LeaveRunning(v6Held)
	if hasGeneric {
		if err := in.syncGenericGCGlobalRootsLocked(public); err != nil {
			return err
		}
	}
	for i, mapping := range staged {
		if int(mapping.GlobalIndex) >= len(in.globalCells) || in.globalCells[mapping.GlobalIndex] == nil {
			return fmt.Errorf("GC global root mapping %d names unavailable global %d", i, mapping.GlobalIndex)
		}
		bits := readGlobalObject(in.globalCells[mapping.GlobalIndex], ValAnyRef)
		ref := gc.Ref(uint32(bits))
		if bits != uint64(ref) {
			return fmt.Errorf("GC global %d contains non-compact reference %#x", mapping.GlobalIndex, bits)
		}
		if err := in.gc.SetGlobalSlot(mapping.SlotIndex, ref); err != nil {
			return fmt.Errorf("GC global %d root slot %d: %w", mapping.GlobalIndex, mapping.SlotIndex, err)
		}
	}
	return nil
}

// reconcileGCGlobalRootsAfter publishes guest global writes even when native
// execution traps or is interrupted. A trap unwinds the native frame, so the
// global cell is the only remaining owner of a reference stored before failure.
// Keep the execution failure first when root maintenance also fails.
func (in *Instance) reconcileGCGlobalRootsAfter(primary error) error {
	if !collectorObjectTokensBuilt {
		return primary
	}
	return joinPrimary(primary, in.reconcileGCGlobalRoots())
}

//lint:ignore U1000 retained for feature-gated GC global admission checks
func (c *Compiled) hasGCRefGlobals() bool {
	if !collectorObjectTokensBuilt || c == nil {
		return false
	}
	for _, global := range c.Globals {
		if isGCRefValType(global.Type) {
			return true
		}
	}
	return false
}
