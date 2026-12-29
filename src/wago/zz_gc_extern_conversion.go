// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	"sync"

	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type gcExternConversionKind uint8

const (
	gcExternConversionForeign gcExternConversionKind = iota + 1
	gcExternConversionData
)

type gcExternConversionEntry struct {
	kind             gcExternConversionKind
	anyWord          uint64
	externWord       uint64
	publicAnyWord    uint64
	publicExternWord uint64
	ref              gc.Ref
	rootSlot         uint32
	uses             uint32
	hasRoot          bool
}

// gcExternConversionState owns the finite identity bridge used by exact staged
// any.convert_extern/extern.convert_any products. Public externref tokens remain
// reference-store values. Converted data refs receive separate internal opaque
// extern words plus separate public any/extern tokens; foreign externrefs receive
// separate internal any words. None of those categories is exposed as a compact
// collector ref or confused with an opaque public GCRef token.
type gcExternConversionState struct {
	mu        sync.Mutex
	store     *referenceStore
	collector *gc.Collector
	entries   []gcExternConversionEntry
	freeList  []int
	byExtern  map[uint64]int
	byAny     map[uint64]int
	byRef     map[gc.Ref]int
	refGen    uint64
	count     uint32
	closed    bool
}

func (s *gcExternConversionState) entryRefLocked(e *gcExternConversionEntry) gc.Ref {
	if e.hasRoot && s.collector != nil {
		if live := s.collector.TableSlot(e.rootSlot); live != gc.Null() {
			return live
		}
	}
	return e.ref
}

func (s *gcExternConversionState) gcGenLocked() uint64 {
	if s.collector == nil {
		return 0
	}
	st := s.collector.Stats()
	return st.MinorCollections + st.FullCollections
}

func (s *gcExternConversionState) syncRefMapLocked() {
	if s.byRef == nil {
		return
	}
	gen := s.gcGenLocked()
	if gen == s.refGen {
		return
	}
	clear(s.byRef)
	for i := range s.entries {
		entry := &s.entries[i]
		if entry.kind == gcExternConversionData {
			ref := s.entryRefLocked(entry)
			entry.ref = ref
			s.byRef[ref] = i
		}
	}
	s.refGen = gen
}

func (s *gcExternConversionState) indexEntryLocked(idx int) {
	entry := &s.entries[idx]
	if s.byExtern == nil {
		s.byExtern = make(map[uint64]int, 32)
		s.byAny = make(map[uint64]int, 32)
		s.byRef = make(map[gc.Ref]int, 32)
		s.refGen = s.gcGenLocked()
	}
	switch entry.kind {
	case gcExternConversionForeign:
		s.byExtern[entry.externWord] = idx
		s.byAny[entry.anyWord] = idx
	case gcExternConversionData:
		s.byExtern[entry.externWord] = idx
		s.byExtern[entry.publicExternWord] = idx
		s.byAny[entry.publicAnyWord] = idx
		s.byRef[entry.ref] = idx
	}
}

func (s *gcExternConversionState) removeEntryIndexLocked(idx int) {
	entry := &s.entries[idx]
	switch entry.kind {
	case gcExternConversionForeign:
		delete(s.byExtern, entry.externWord)
		delete(s.byAny, entry.anyWord)
	case gcExternConversionData:
		delete(s.byExtern, entry.externWord)
		delete(s.byExtern, entry.publicExternWord)
		delete(s.byAny, entry.publicAnyWord)
		delete(s.byRef, entry.ref)
		if entry.hasRoot && s.collector != nil {
			if live := s.collector.TableSlot(entry.rootSlot); live != gc.Null() {
				delete(s.byRef, live)
			}
		}
	}
}

func (s *gcExternConversionState) insertEntryLocked(entry gcExternConversionEntry) int {
	var idx int
	if n := len(s.freeList); n > 0 {
		idx = s.freeList[n-1]
		s.freeList = s.freeList[:n-1]
		s.entries[idx] = entry
	} else {
		idx = len(s.entries)
		s.entries = append(s.entries, entry)
	}
	s.count++
	s.indexEntryLocked(idx)
	return idx
}

func newGCExternConversionState(store *referenceStore, collector *gc.Collector) (*gcExternConversionState, error) {
	if store == nil {
		return nil, fmt.Errorf("GC extern conversion requires a reference store")
	}
	if collector == nil {
		return nil, fmt.Errorf("GC extern conversion requires a collector")
	}
	return &gcExternConversionState{store: store, collector: collector}, nil
}

func (s *gcExternConversionState) anyFromExtern(extern uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	return s.anyFromExternLocked(extern)
}

func (s *gcExternConversionState) anyFromExternLocked(extern uint64) (uint64, error) {
	if extern == 0 {
		return 0, nil
	}
	if s.collector != nil && s.collector.V6Store() != nil && extern>>32 == 0 {
		// Unified v6 WasmRef ABI: internal externrefs are already 32-bit WasmRefs.
		return extern, nil
	}
	if idx, ok := s.byExtern[extern]; ok {
		entry := &s.entries[idx]
		switch entry.kind {
		case gcExternConversionData:
			return uint64(s.entryRefLocked(entry)), nil
		case gcExternConversionForeign:
			if s.collector != nil && s.collector.V6Store() != nil {
				wr, ok := s.collector.V6ExternValFromToken(extern, uint32(entry.anyWord))
				if !ok {
					return 0, fmt.Errorf("GC extern conversion collector is unavailable")
				}
				newAny := uint64(wr)
				if newAny != entry.anyWord {
					delete(s.byAny, entry.anyWord)
					entry.anyWord = newAny
					s.byAny[newAny] = idx
				}
			}
			return entry.anyWord, nil
		}
	}
	if _, ok := s.store.resolveExternref(extern); !ok {
		return 0, fmt.Errorf("invalid or foreign externref token")
	}
	var anyWord uint64
	if s.collector != nil && s.collector.V6Store() != nil {
		wr, ok := s.collector.V6ExternValFromToken(extern, 0)
		if !ok {
			return 0, fmt.Errorf("GC extern conversion collector is unavailable")
		}
		anyWord = uint64(wr)
	} else {
		var err error
		anyWord, err = s.newOpaqueWordLocked(extern)
		if err != nil {
			return 0, err
		}
	}
	s.insertEntryLocked(gcExternConversionEntry{kind: gcExternConversionForeign, anyWord: anyWord, externWord: extern})
	return anyWord, nil
}

func (s *gcExternConversionState) externFromAny(anyWord uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	return s.externFromAnyLocked(anyWord)
}

func (s *gcExternConversionState) externFromAnyLocked(anyWord uint64) (uint64, error) {
	if anyWord == 0 {
		return 0, nil
	}
	if s.collector != nil && s.collector.V6Store() != nil && anyWord>>32 == 0 {
		// Unified v6 WasmRef ABI: internal anyref and externref share the exact
		// same 32-bit WasmRef encoding; conversion is identity with zero root allocation.
		return anyWord, nil
	}
	return s.ensureDataEntryLocked(anyWord)
}

func (s *gcExternConversionState) ensureDataEntryLocked(anyWord uint64) (uint64, error) {
	if anyWord == 0 {
		return 0, nil
	}
	if !nativeCollectorBuilt {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	if s.collector != nil && anyWord>>32 == 0 && s.collector.V6IsExternValRef(gc.Ref(uint32(anyWord))) {
		tok, ok := s.collector.V6TokenFromExternVal(uint32(anyWord))
		if !ok {
			return 0, fmt.Errorf("invalid externval anyref word %#x", anyWord)
		}
		return tok, nil
	}
	if idx, ok := s.byAny[anyWord]; ok {
		entry := &s.entries[idx]
		if (entry.kind == gcExternConversionForeign && entry.anyWord == anyWord) ||
			(entry.kind == gcExternConversionData && entry.publicAnyWord == anyWord) {
			return entry.externWord, nil
		}
	}
	if anyWord>>32 != 0 {
		return 0, fmt.Errorf("invalid or forged internal anyref word %#x", anyWord)
	}
	ref := gc.Ref(uint32(anyWord))
	if !ref.IsI31() {
		if !ref.IsObj() {
			return 0, fmt.Errorf("invalid internal anyref word %#x", anyWord)
		}
		if _, err := s.collector.ObjectType(ref); err != nil {
			return 0, fmt.Errorf("convert internal anyref: %w", err)
		}
	}
	s.syncRefMapLocked()
	if idx, ok := s.byRef[ref]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionData && s.entryRefLocked(entry) == ref {
			return entry.externWord, nil
		}
	}
	externWord, err := s.newOpaqueWordLocked(anyWord)
	if err != nil {
		return 0, err
	}
	publicAnyWord, err := s.newOpaqueWordLocked(anyWord, externWord)
	if err != nil {
		return 0, err
	}
	publicExternWord, err := s.newOpaqueWordLocked(anyWord, externWord, publicAnyWord)
	if err != nil {
		return 0, err
	}
	entry := gcExternConversionEntry{
		kind: gcExternConversionData, externWord: externWord,
		publicAnyWord: publicAnyWord, publicExternWord: publicExternWord, ref: ref,
	}
	if ref.IsObj() {
		slot, err := s.collector.NewCheckedTableSlot(ref)
		if err != nil {
			return 0, fmt.Errorf("root converted GC object: %w", err)
		}
		entry.rootSlot, entry.hasRoot = slot, true
	}
	s.insertEntryLocked(entry)
	return externWord, nil
}

func (s *gcExternConversionState) internalAnyFromPublicLocked(word uint64) (uint64, error) {
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	if word == 0 {
		return 0, nil
	}
	if idx, ok := s.byAny[word]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionData && entry.publicAnyWord == word {
			return uint64(s.entryRefLocked(entry)), nil
		}
	}
	return s.anyFromExternLocked(word)
}

func (s *gcExternConversionState) internalAnyFromPublic(word uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internalAnyFromPublicLocked(word)
}

// stageExternConversionAnyArgument resolves a public anyref token on a
// staged-extern-conversion instance, enforces exact WasmGC nullability and
// structural subtyping, and roots any non-null, non-i31 WasmRef (heap ref or
// ExternVal handle) in argumentRoots under the strict lock order
// nativeMu -> domain -> public.mu -> conversion.mu -> Store.mu so concurrent
// DREDGE cycles relocate and refresh in.serArgs cleanly before native entry.
func (in *Instance) stageExternConversionAnyArgument(conversion *gcExternConversionState, word uint64, required ValueTypeDescriptor, argSlot uint32) (uint64, error) {
	if conversion == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	if required.Kind != ValueTypeReference {
		return 0, fmt.Errorf("invalid required GC reference type")
	}
	if word == 0 {
		if !required.Ref.Nullable {
			return 0, fmt.Errorf("null GC reference for non-null argument")
		}
		return 0, nil
	}
	checkType := func(internal uint64) error {
		if internal == 0 {
			if !required.Ref.Nullable {
				return fmt.Errorf("null GC reference for non-null argument")
			}
			return nil
		}
		if internal>>32 != 0 {
			if required.Ref.Heap.Defined || required.Ref.Heap.Abstract != AbstractHeapAny {
				return fmt.Errorf("foreign anyref does not match required structural type")
			}
			return nil
		}
		ref := gc.Ref(uint32(internal))
		if !in.gcRefMatchesValueType(ref, required) {
			return fmt.Errorf("GC reference argument does not match its exact structural type")
		}
		return nil
	}
	if in == nil || in.gc == nil || in.gc.V6Store() == nil {
		internal, err := conversion.internalAnyFromPublic(word)
		if err != nil {
			return 0, err
		}
		if err := checkType(internal); err != nil {
			return 0, err
		}
		return internal, nil
	}
	unlockNative := in.lockInstanceNativeStateForHostAccess()
	defer unlockNative()
	lockedDomain := in.lockGCCollector()
	defer unlockGCCollector(lockedDomain)
	public := in.publicGCState()
	public.mu.Lock()
	defer public.mu.Unlock()
	conversion.mu.Lock()
	defer conversion.mu.Unlock()
	v6Held := in.gc.V6EnterRunning()
	defer in.gc.V6LeaveRunning(v6Held)
	internal, err := conversion.internalAnyFromPublicLocked(word)
	if err != nil {
		return 0, err
	}
	if err := checkType(internal); err != nil {
		return 0, err
	}
	if internal != 0 {
		ref := gc.Ref(uint32(internal))
		if uint64(ref) == internal && !ref.IsI31() {
			if err := public.argumentRoots().stage(in.gc, ref); err != nil {
				return 0, fmt.Errorf("root converted anyref argument: %w", err)
			}
			public.argumentRoots().setLastArgSlot(argSlot)
		}
	}
	return internal, nil
}

func (s *gcExternConversionState) publicAnyFromInternalLocked(word uint64) (uint64, error) {
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	if word == 0 {
		return 0, nil
	}
	if s.collector != nil && word>>32 == 0 && s.collector.V6IsExternValRef(gc.Ref(uint32(word))) {
		tok, ok := s.collector.V6TokenFromExternVal(uint32(word))
		if !ok {
			return 0, fmt.Errorf("invalid externval anyref word %#x", word)
		}
		return tok, nil
	}
	if idx, ok := s.byAny[word]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionForeign && entry.anyWord == word {
			return entry.externWord, nil
		}
	}
	if word>>32 == 0 {
		s.syncRefMapLocked()
		ref := gc.Ref(uint32(word))
		if idx, ok := s.byRef[ref]; ok {
			entry := &s.entries[idx]
			if entry.kind == gcExternConversionData && s.entryRefLocked(entry) == ref {
				return entry.publicAnyWord, nil
			}
		}
	}
	if _, err := s.ensureDataEntryLocked(word); err != nil {
		return 0, err
	}
	if word>>32 == 0 {
		ref := gc.Ref(uint32(word))
		if idx, ok := s.byRef[ref]; ok {
			entry := &s.entries[idx]
			if entry.kind == gcExternConversionData && s.entryRefLocked(entry) == ref {
				return entry.publicAnyWord, nil
			}
		}
	}
	return 0, fmt.Errorf("GC public anyref conversion identity is unavailable")
}

func (s *gcExternConversionState) publicAnyFromInternal(word uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publicAnyFromInternalLocked(word)
}

// publicAnyFromPending converts a returned internal anyref while holding
// nativeMu -> domain -> conversion.mu -> Store.mu in strict lock order and
// refreshing from Store.pendingResultRoots when captured across LeaveNative.
func (s *gcExternConversionState) publicAnyFromPending(in *Instance, pendingIdx int, word uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	if in != nil && in.gc != nil && in.gc.V6Store() != nil {
		unlockNative := in.lockNativeExecutionMuOnly()
		defer unlockNative()
		lockedDomain := in.lockGCCollector()
		defer unlockGCCollector(lockedDomain)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v6Held := in != nil && in.gc != nil && in.gc.V6EnterRunning()
	if in != nil && in.gc != nil {
		defer in.gc.V6LeaveRunning(v6Held)
	}
	if in != nil && pendingIdx >= 0 {
		if live, ok := in.pendingV6ResultRefLocked(pendingIdx); ok {
			word = uint64(live)
		}
	}
	return s.publicAnyFromInternalLocked(word)
}

func (s *gcExternConversionState) internalExternFromPublic(word uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	if word == 0 {
		return 0, nil
	}
	if s.collector != nil && s.collector.V6Store() != nil {
		if idx, ok := s.byExtern[word]; ok {
			entry := &s.entries[idx]
			if entry.kind == gcExternConversionData && entry.publicExternWord == word {
				return uint64(s.entryRefLocked(entry)), nil
			}
		}
		return s.anyFromExternLocked(word)
	}
	if idx, ok := s.byExtern[word]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionData && entry.publicExternWord == word {
			return entry.externWord, nil
		}
	}
	if _, ok := s.store.resolveExternref(word); !ok {
		return 0, fmt.Errorf("invalid or foreign externref token")
	}
	return word, nil
}

func (s *gcExternConversionState) publicExternFromInternal(word uint64) (uint64, error) {
	if s == nil {
		return 0, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, fmt.Errorf("GC extern conversion state is closed")
	}
	if word == 0 {
		return 0, nil
	}
	if s.collector != nil && s.collector.V6Store() != nil && word>>32 == 0 {
		if s.collector.V6IsExternValRef(gc.Ref(uint32(word))) {
			tok, ok := s.collector.V6TokenFromExternVal(uint32(word))
			if !ok {
				return 0, fmt.Errorf("invalid externval word %#x", word)
			}
			return tok, nil
		}
		if _, err := s.ensureDataEntryLocked(word); err != nil {
			return 0, err
		}
		ref := gc.Ref(uint32(word))
		if idx, ok := s.byRef[ref]; ok {
			entry := &s.entries[idx]
			if entry.kind == gcExternConversionData && s.entryRefLocked(entry) == ref {
				return entry.publicExternWord, nil
			}
		}
		return 0, fmt.Errorf("GC public externref conversion identity is unavailable")
	}
	if idx, ok := s.byExtern[word]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionData && entry.externWord == word {
			return entry.publicExternWord, nil
		}
	}
	if _, ok := s.store.resolveExternref(word); !ok {
		return 0, fmt.Errorf("invalid internal externref word")
	}
	return word, nil
}

func (s *gcExternConversionState) isForeignAny(anyWord uint64) (bool, error) {
	if s == nil {
		return false, fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, fmt.Errorf("GC extern conversion state is closed")
	}
	if s.collector != nil && anyWord>>32 == 0 && s.collector.V6IsExternValRef(gc.Ref(uint32(anyWord))) {
		return s.collector.V6ValidExternVal(gc.Ref(uint32(anyWord))), nil
	}
	if idx, ok := s.byAny[anyWord]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionForeign && entry.anyWord == anyWord {
			return true, nil
		}
	}
	return false, nil
}

// replaceExtern transfers one extern-table slot from oldWord to newWord. Public
// store tokens require no collector root. Internal data-conversion words retain
// one bounded checked root per distinct live table value and are reclaimed when
// their final slot is overwritten.
func (s *gcExternConversionState) replaceExtern(oldWord, newWord uint64) error {
	if s == nil {
		return fmt.Errorf("GC extern conversion state is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("GC extern conversion state is closed")
	}
	if s.collector != nil && s.collector.V6Store() != nil {
		// Unified v6 WasmRef ABI: table slots are traced directly by Store.VisitRoots.
		return nil
	}
	if oldWord == newWord {
		return s.validateExternWordLocked(newWord)
	}
	newEntry, err := s.dataEntryForExternLocked(newWord)
	if err != nil {
		return err
	}
	oldEntry, err := s.dataEntryForExternLocked(oldWord)
	if err != nil {
		return err
	}
	if oldEntry != nil && oldEntry.uses > 0 {
		oldEntry.uses--
	}
	if newEntry != nil {
		if newEntry.uses == ^uint32(0) {
			return fmt.Errorf("GC extern conversion ownership overflow")
		}
		newEntry.uses++
	}
	return nil
}

func (s *gcExternConversionState) validateExternWordLocked(word uint64) error {
	_, err := s.dataEntryForExternLocked(word)
	return err
}

func (s *gcExternConversionState) dataEntryForExternLocked(word uint64) (*gcExternConversionEntry, error) {
	if word == 0 {
		return nil, nil
	}
	if idx, ok := s.byExtern[word]; ok {
		entry := &s.entries[idx]
		if entry.kind == gcExternConversionData && entry.externWord == word {
			return entry, nil
		}
	}
	if _, ok := s.store.resolveExternref(word); !ok {
		return nil, fmt.Errorf("invalid or foreign externref token")
	}
	return nil, nil
}

func (s *gcExternConversionState) newOpaqueWordLocked(disallow ...uint64) (uint64, error) {
	for {
		word, err := randomNonzeroUint64()
		if err != nil {
			return 0, fmt.Errorf("create GC extern conversion identity: %w", err)
		}
		if word>>32 == 0 {
			continue
		}
		blocked := false
		for _, other := range disallow {
			if word == other {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		if _, ok := s.store.resolveExternref(word); ok {
			continue
		}
		if _, exists := s.byExtern[word]; exists {
			continue
		}
		if _, exists := s.byAny[word]; exists {
			continue
		}
		return word, nil
	}
}

func (s *gcExternConversionState) close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var first error
	for i := range s.entries {
		entry := &s.entries[i]
		if entry.hasRoot {
			if err := s.collector.SetTableSlot(entry.rootSlot, gc.Null()); err != nil && first == nil {
				first = err
			}
		}
		*entry = gcExternConversionEntry{}
	}
	s.freeList = nil
	s.byExtern = nil
	s.byAny = nil
	s.byRef = nil
	s.count = 0
	s.store = nil
	s.collector = nil
	return first
}

func (in *Instance) dispatchGCExternConversionLocked(helper uint32, args, results []uint64, domain *gcStoreDomain, roots gc.RootSet, compact bool) {
	if len(args) != 1 || len(results) < 1 {
		panic(gcHelperFailuref("gc extern conversion helper arity = %d/%d, want 1/at-least-1", len(args), len(results)))
	}
	if gcCompactExternDispatchForImage && compact {
		results[0] = in.dispatchCompactExternConversion(domain, helper, args[0], roots)
		return
	}
	state := in.existingGCRefTestTableState()
	if !gcExternConversionForImage || state == nil || state.Conversion == nil {
		panic(gcHelperFailuref("gc extern conversion state is unavailable"))
	}
	var value uint64
	var err error
	switch {
	case gcHelperMaskForImage&(1<<gcAnyConvertExtern) != 0 && helper == gcAnyConvertExtern:
		value, err = state.Conversion.anyFromExtern(args[0])
	case gcHelperMaskForImage&(1<<gcExternConvertAny) != 0 && helper == gcExternConvertAny:
		value, err = state.Conversion.externFromAny(args[0])
	default:
		panic(gcHelperFailuref("unknown gc extern conversion helper %d", helper))
	}
	if err != nil {
		panic(gcHelperFailure(err))
	}
	results[0] = value
}
