// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"unsafe"

	v6gc "github.com/wago-org/wago/internal/gc"
	"github.com/wago-org/wago/internal/gc/cage"
	v6types "github.com/wago-org/wago/internal/gc/types"
	wruntime "github.com/wago-org/wago/src/core/runtime"
)

// v6State bridges src/core/runtime/gc/native.Collector onto the clean-slate v6
// internal/gc Engine + Store (16 GiB cage, 4-byte headers, unified 32-bit
// WasmRef, SLUICE / DREDGE / STW / BUMP).
type v6State struct {
	engine         *v6gc.Engine
	store          *v6gc.Store
	typeMap        []v6types.TypeID          // native TypeID -> v6 canonical TypeID
	revTypeMap     map[v6types.TypeID]TypeID // v6 TypeID -> native TypeID
	rootsMu        sync.Mutex                // guards activeRoots/activeTempRefs across EnterRunning handshake wait
	activeRoots    RootSet
	activeTempRefs []Ref // temporary field/init refs rooted across alloc without boxing/closures
	tempRefBuf     [16]Ref
	allocCount     uint64
	viewCount      uint32
	views          []*NativeInstanceView
}

func v6ModeForProfile(p Profile) v6gc.CollectorMode {
	switch p {
	case ProfileDredge:
		return v6gc.ModeDredge
	case ProfileBump:
		return v6gc.ModeBumpOnly
	default:
		return v6gc.ModeSluice
	}
}

func v6StorageKind(k StorageKind) v6types.StorageKind {
	switch k {
	case StorageI8:
		return v6types.StorageI8
	case StorageI16:
		return v6types.StorageI16
	case StorageI32:
		return v6types.StorageI32
	case StorageI64, StorageFuncRef, StorageFuncRefNull:
		return v6types.StorageI64
	case StorageF32:
		return v6types.StorageF32
	case StorageF64:
		return v6types.StorageF64
	case StorageV128:
		return v6types.StorageV128
	case StorageRef, StorageRefNull, StorageExternRef, StorageExternRefNull:
		return v6types.StorageGCWord
	default:
		return v6types.StorageI32
	}
}

func newV6Collector(config Config, types []TypeDesc) (*Collector, error) {
	if err := ValidateTypeDescs(types); err != nil {
		return nil, err
	}
	v6cfg := v6gc.Config{
		Mode:               v6ModeForProfile(config.Profile),
		VerifyAfterCollect: config.VerifyAfterCollect,
		ForceMajorOnMinor:  config.ForceMajorEveryMinor,
	}
	if config.NurseryBytes > 0 {
		blocks := int((uint64(config.NurseryBytes) + cage.ChunkSize - 1) / cage.ChunkSize)
		if blocks < 1 {
			blocks = 1
		}
		v6cfg.NurseryBlocks = blocks
	}
	eng, err := v6gc.NewEngine(v6cfg)
	if err != nil {
		return nil, err
	}
	if err := wruntime.RegisterGCGuardCage(eng.Cage.Base()); err != nil {
		_ = eng.Close()
		return nil, err
	}
	st, err := eng.NewStore(v6cfg)
	if err != nil {
		wruntime.UnregisterGCGuardCage(eng.Cage.Base())
		_ = eng.Close()
		return nil, err
	}

	c := &Collector{
		cfg:   config,
		types: append([]TypeDesc(nil), types...),
		v6: &v6State{
			engine:     eng,
			store:      st,
			revTypeMap: make(map[v6types.TypeID]TypeID, len(types)),
		},
	}

	// Register canonical root walker on the v6 Store so Minor GC, Major mark
	// start, and Evacuation visit AND patch in-place all Collector globalSlots,
	// tableSlots, and active Wasm frame/public RootSet slots (Invariant 7).
	st.RegisterRootSource(func(visit func(slot *v6types.WasmRef)) {
		for i := range c.globalSlots {
			r := v6types.WasmRef(c.globalSlots[i])
			visit(&r)
			c.globalSlots[i] = Ref(r)
		}
		for i := range c.tableSlots {
			r := v6types.WasmRef(c.tableSlots[i])
			visit(&r)
			c.tableSlots[i] = Ref(r)
		}
		if c.v6 != nil {
			c.v6.rootsMu.Lock()
			if c.v6.activeRoots != nil {
				c.v6.activeRoots.RangeRoots(func(slot RootSlot) bool {
					old := v6types.WasmRef(slot.GetRef())
					r := old
					visit(&r)
					if r != old {
						slot.SetRef(Ref(r))
					}
					return true
				})
			}
			for i := range c.v6.activeTempRefs {
				old := v6types.WasmRef(c.v6.activeTempRefs[i])
				r := old
				visit(&r)
				if r != old {
					c.v6.activeTempRefs[i] = Ref(r)
				}
			}
			c.v6.rootsMu.Unlock()
		}
	})

	if err := c.v6RegisterTypesLocked(0, c.types); err != nil {
		c.v6Close()
		return nil, err
	}
	if err := c.initSubtypeIntervals(); err != nil {
		c.v6Close()
		return nil, err
	}
	c.initNativeView()
	return c, nil
}

func (c *Collector) v6RegisterTypesLocked(startIdx int, all []TypeDesc) error {
	for len(c.v6.typeMap) < len(all) {
		c.v6.typeMap = append(c.v6.typeMap, v6types.InvalidTypeID)
	}
	// Register types in dependency order (supertypes before subtypes).
	registered := make([]bool, len(all))
	for i := 0; i < startIdx; i++ {
		registered[i] = true
	}
	var registerOne func(i int) error
	registerOne = func(i int) error {
		if registered[i] {
			return nil
		}
		td := all[i]
		superID := v6types.InvalidTypeID
		if td.HasSuper {
			if err := registerOne(int(td.Super)); err != nil {
				return err
			}
			superID = c.v6.typeMap[td.Super]
		}
		var spec v6types.TypeSpec
		spec.Final = td.Final
		spec.Super = superID
		switch td.Kind {
		case KindStruct:
			spec.Kind = v6types.KindStruct
			spec.Fields = make([]v6types.FieldSpec, len(td.Fields))
			for fi, f := range td.Fields {
				spec.Fields[fi] = v6types.FieldSpec{
					Storage: v6StorageKind(f.Kind),
					Mutable: true,
				}
			}
		case KindArray:
			spec.Kind = v6types.KindArray
			spec.ElemStorage = v6StorageKind(td.Elem)
			spec.ElemMutable = true
		default:
			spec.Kind = v6types.KindFunc
		}
		desc, err := c.v6.engine.Registry.RegisterSingle(spec)
		if err != nil {
			return err
		}
		c.v6.typeMap[i] = desc.ID
		c.v6.revTypeMap[desc.ID] = td.ID
		registered[i] = true
		return nil
	}
	for i := startIdx; i < len(all); i++ {
		if err := registerOne(i); err != nil {
			return err
		}
	}
	return nil
}

func (c *Collector) v6AddTypes(added []TypeDesc) error {
	oldCount := len(c.types)
	combined := append(c.types, added...)
	if err := validateTypeDescsFrom(combined, oldCount); err != nil {
		clear(combined[oldCount:])
		return err
	}
	c.types = combined
	if err := c.v6RegisterTypesLocked(oldCount, c.types); err != nil {
		for i := oldCount; i < len(c.v6.typeMap); i++ {
			if vid := c.v6.typeMap[i]; vid != 0 && vid != v6types.InvalidTypeID {
				delete(c.v6.revTypeMap, vid)
			}
		}
		c.v6.typeMap = c.v6.typeMap[:oldCount]
		c.types = c.types[:oldCount]
		return err
	}
	if len(c.v6.views) > 0 {
		superDisplay := c.buildV6SuperDisplay()
		kept := c.v6.views[:0]
		for _, v := range c.v6.views {
			if v == nil || v.Version == 0 {
				continue
			}
			v.V6SuperDisplay = sliceData(superDisplay)
			v.V6SuperDisplayLen = uint32(len(superDisplay))
			v.keepV6SuperDisplay = superDisplay
			kept = append(kept, v)
		}
		clear(c.v6.views[len(kept):])
		c.v6.views = kept
	}
	if err := c.initSubtypeIntervals(); err != nil {
		return err
	}
	c.refreshNativeView()
	return nil
}

func (c *Collector) v6Close() {
	if c.v6 == nil {
		return
	}
	for _, v := range c.v6.views {
		if v != nil {
			v.owner = nil
		}
	}
	clear(c.v6.views)
	c.v6.views = nil
	wruntime.UnregisterGCGuardCage(c.v6.engine.Cage.Base())
	c.v6.store.Close()
	_ = c.v6.engine.Close()
	c.v6 = nil
}

// v6MarkDirtyIfNursery sets MutatorCtx.DirtyGlobals = 1 only when child is a
// heap reference pointing into a Nursery chunk. Pretenured/tenured objects,
// null, i31, and extern handles cannot create tenured->nursery edges, so
// skipping DirtyGlobals preserves O(1) LeaveNativeCleanBoundary fast resets.
func (c *Collector) v6MarkDirtyIfNursery(child Ref) {
	r := v6types.WasmRef(child)
	if !v6types.IsHeapRef(r) {
		return
	}
	cg := c.v6.store.Engine.Cage
	if cage.EntryKind(cg.LookupAddr(cg.RefToAddr(r))) == cage.ChunkNursery {
		c.v6.store.Ctx.DirtyGlobals = 1
	}
}

// SetPretenureAlloc toggles instantiation-time pretenured allocation (Section 3.6).
func (c *Collector) SetPretenureAlloc(enabled bool) {
	if c == nil || c.v6 == nil {
		return
	}
	c.v6.store.SetPretenureAlloc(enabled)
}

// CheckpointBumpInit pins instantiation-time bump-arena allocations (e.g. from (start)).
func (c *Collector) CheckpointBumpInit() {
	if c == nil || c.v6 == nil {
		return
	}
	c.v6.store.CheckpointBumpInit()
}

// ResetEpoch invokes the v6 Store's opt-in request-boundary ResetEpoch()
// (Section 5.2). On legacy profiles this is a no-op.
func (c *Collector) ResetEpoch() {
	if c == nil || c.closed || c.v6 == nil {
		return
	}
	c.v6.store.ResetEpoch()
}

// V6Store returns the underlying v6 Store when running on a v6 profile (nil otherwise).
func (c *Collector) V6Store() *v6gc.Store {
	if c == nil || c.v6 == nil {
		return nil
	}
	return c.v6.store
}

// MutatorCtx returns the pinned Railshot MutatorCtx when running on a v6 profile.
func (c *Collector) MutatorCtx() *v6gc.MutatorCtx {
	if c == nil || c.v6 == nil {
		return nil
	}
	return &c.v6.store.Ctx
}

// V6TypeHeaderWord returns the precomputed 4-byte immutable v6 object header
// word for a domain TypeID (0 if unavailable).
func (c *Collector) V6TypeHeaderWord(domainID TypeID) uint32 {
	if c == nil || c.v6 == nil || int(domainID) >= len(c.v6.typeMap) {
		return 0
	}
	v6ID := c.v6.typeMap[domainID]
	desc := c.v6.engine.Registry.Lookup(v6ID)
	if desc == nil {
		return 0
	}
	return desc.HeaderWord
}

// buildV6SuperDisplay builds a flat [maxID+1][16]uint32 supertype lookup table
// indexed by canonical v6 TypeID, enabling O(1) zero-park inline ref.test /
// ref.cast / br_on_cast checks for non-final types up to depth 15. Returns nil
// when no registered type has subtypes (zero memory overhead).
func (c *Collector) buildV6SuperDisplay() [][16]uint32 {
	if c == nil || c.v6 == nil || len(c.v6.typeMap) == 0 {
		return nil
	}
	var maxID v6types.TypeID
	hasSubtype := false
	for _, v6ID := range c.v6.typeMap {
		if v6ID == 0 || v6ID == v6types.InvalidTypeID {
			continue
		}
		if v6ID > maxID {
			maxID = v6ID
		}
		if desc := c.v6.engine.Registry.Lookup(v6ID); desc != nil && (desc.SuperDepth > 0 || !desc.IsFinal()) {
			hasSubtype = true
		}
	}
	if !hasSubtype || maxID == 0 {
		return nil
	}
	table := make([][16]uint32, int(maxID)+1)
	for _, v6ID := range c.v6.typeMap {
		if v6ID == 0 || v6ID == v6types.InvalidTypeID {
			continue
		}
		desc := c.v6.engine.Registry.Lookup(v6ID)
		if desc == nil {
			continue
		}
		row := &table[v6ID]
		for d := 0; d < v6types.SuperDisplayLen && d < 16; d++ {
			row[d] = uint32(desc.SuperDisplay[d])
		}
		for i, sid := range desc.SuperOverflow {
			d := v6types.SuperDisplayLen + i
			if d >= 16 {
				break
			}
			row[d] = uint32(sid)
		}
	}
	return table
}

// BuildV6NativeInstanceView constructs the NativeInstanceView for a v6 Store
// with MutatorCtx, precomputed per-local-type 4-byte HeaderWords, and the flat
// V6SuperDisplay table for inline non-final subtype checks.
func BuildV6NativeInstanceView(c *Collector, zeroCollector *NativeCollectorView, localToDomain []TypeID) *NativeInstanceView {
	localTypes := append([]TypeID(nil), localToDomain...)
	headers := make([]uint32, len(localTypes))
	for i, did := range localTypes {
		headers[i] = c.V6TypeHeaderWord(did)
	}
	superDisplay := c.buildV6SuperDisplay()
	collectorPtr := uintptr(unsafe.Pointer(zeroCollector))
	if collectorPtr == 0 && c != nil && c.nativeView != nil {
		collectorPtr = uintptr(unsafe.Pointer(c.nativeView))
	}
	view := &NativeInstanceView{
		Version:            NativeABIVersion,
		Collector:          collectorPtr,
		LocalTypes:         sliceData(localTypes),
		LocalTypeCount:     uint32(len(localTypes)),
		IdentityTypes:      nativeTypeMapIdentity(localTypes),
		MutatorCtx:         uintptr(unsafe.Pointer(c.MutatorCtx())),
		V6TypeHeaders:      sliceData(headers),
		V6SuperDisplay:     sliceData(superDisplay),
		V6SuperDisplayLen:  uint32(len(superDisplay)),
		keepTypes:          localTypes,
		keepV6Headers:      headers,
		keepV6SuperDisplay: superDisplay,
		owner:              c,
	}
	copy(view.V6InlineHeaders[:], headers)
	if ctx := c.MutatorCtx(); ctx != nil {
		if c.v6.viewCount == 0 {
			copy(ctx.InlineHeaders[:], headers)
		} else {
			clear(ctx.InlineHeaders[:])
		}
		c.v6.viewCount++
	}
	if c != nil && !c.closed && c.v6 != nil {
		kept := c.v6.views[:0]
		for _, v := range c.v6.views {
			if v != nil && v.Version != 0 {
				kept = append(kept, v)
			}
		}
		clear(c.v6.views[len(kept):])
		c.v6.views = append(kept, view)
	}
	return view
}

// ReleaseV6NativeInstanceView removes view from the collector's tracked view
// list so closed instances do not leak NativeInstanceViews.
func (c *Collector) ReleaseV6NativeInstanceView(view *NativeInstanceView) {
	if c == nil || c.v6 == nil || view == nil {
		return
	}
	views := c.v6.views
	for i, v := range views {
		if v == view {
			last := len(views) - 1
			views[i] = views[last]
			views[last] = nil
			c.v6.views = views[:last]
			break
		}
	}
	if view.owner == c {
		view.owner = nil
	}
}

func (c *Collector) v6Stats() Stats {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	st := c.v6.store.Stats
	return Stats{
		Allocations:      c.v6.allocCount,
		MinorCollections: st.MinorCollections,
		FullCollections:  st.MajorCycles,
		PromotedBytes:    c.v6.store.TenuredLiveBytes(),
	}
}

func (c *Collector) v6EnterDredge() bool {
	if c != nil && !c.closed && c.v6 != nil && c.v6.store.Mode() == v6gc.ModeDredge && !c.v6.store.IsNativeHeld() {
		c.v6.store.EnterRunning()
		return true
	}
	return false
}

func (c *Collector) v6LeaveDredge(locked bool) {
	if locked {
		c.v6.store.LeaveRunning()
	}
}

func (c *Collector) v6BeginRoots(roots RootSet, tempRefs []Ref) (prevRoots RootSet, prevTemps []Ref, alreadyHeld bool) {
	if c.v6.store.Mode() == v6gc.ModeBumpOnly {
		return nil, nil, true
	}
	alreadyHeld = c.v6.store.IsNativeHeld()
	// Acquire EnterRunning() BEFORE installing activeRoots/activeTempRefs when
	// not already held so an in-flight DREDGE handshake past VisitRoots cannot
	// see half-installed or unforwarded transient roots (eliminates TOCTOU).
	if !alreadyHeld {
		c.v6.store.EnterRunning()
	}
	c.v6.rootsMu.Lock()
	prevRoots = c.v6.activeRoots
	prevTemps = c.v6.activeTempRefs
	c.v6.activeRoots = roots
	c.v6.activeTempRefs = tempRefs
	c.v6.rootsMu.Unlock()
	c.v6.store.CheckSafepoint()
	return prevRoots, prevTemps, alreadyHeld
}

func (c *Collector) v6EndRoots(prevRoots RootSet, prevTemps []Ref, alreadyHeld bool) {
	if c.v6.store.Mode() == v6gc.ModeBumpOnly {
		return
	}
	c.v6.rootsMu.Lock()
	c.v6.activeRoots = prevRoots
	c.v6.activeTempRefs = prevTemps
	c.v6.rootsMu.Unlock()
	if !alreadyHeld {
		c.v6.store.LeaveRunning()
	}
}

func (c *Collector) v6WithRoots(roots RootSet, fn func()) {
	prevR, prevT, held := c.v6BeginRoots(roots, nil)
	fn()
	c.v6EndRoots(prevR, prevT, held)
}

func (c *Collector) v6LookupDesc(r Ref) (*TypeDesc, *v6types.TypeDesc, uintptr, error) {
	if c.closed || c.v6 == nil {
		return nil, nil, 0, errCollectorClosed
	}
	wr := v6types.WasmRef(r)
	if !v6types.IsHeapRef(wr) {
		return nil, nil, 0, errors.New("gc: ref is not object")
	}
	cg := c.v6.engine.Cage
	addr := cg.RefToAddr(wr)
	if (addr & (cage.GranuleSize - 1)) != 0 {
		return nil, nil, 0, errors.New("gc: invalid object ref")
	}
	e := cg.LookupAddr(addr)
	switch cage.EntryKind(e) {
	case cage.ChunkFree, cage.ChunkLOSTail:
		return nil, nil, 0, errors.New("gc: invalid object ref")
	case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
		blk := cg.BlockAt(cg.AddrToChunk(addr))
		off := addr - uintptr(unsafe.Pointer(blk))
		if off < cage.BlockHeaderSize || off >= cage.ChunkSize || !blk.HasAllocBit(off) {
			return nil, nil, 0, errors.New("gc: invalid object ref")
		}
	case cage.ChunkLOSHead:
		los := cg.LookupLOSHead(addr)
		if los == nil || addr != cage.LOSObjectAddr(los) {
			return nil, nil, 0, errors.New("gc: invalid object ref")
		}
	case cage.ChunkNursery:
		if !c.v6.store.IsInActiveNursery(addr) {
			return nil, nil, 0, errors.New("gc: invalid object ref")
		}
	default:
		return nil, nil, 0, errors.New("gc: invalid object ref")
	}
	hdr := *(*uint32)(cage.Ptr(addr))
	if hdr == 0 || v6types.IsForwarded(hdr) {
		return nil, nil, 0, errors.New("gc: invalid object ref")
	}
	v6ID := v6types.HeaderTypeID(hdr)
	v6Desc := c.v6.engine.Registry.Lookup(v6ID)
	if v6Desc == nil {
		return nil, nil, 0, errors.New("gc: unknown v6 type id")
	}
	nativeID, ok := c.v6.revTypeMap[v6ID]
	if !ok || int(nativeID) >= len(c.types) {
		return nil, nil, 0, errors.New("gc: unmapped v6 type id")
	}
	return &c.types[nativeID], v6Desc, addr, nil
}

// V6ExternValFromToken interns a 64-bit host externref token into the cage
// Store's 32-bit ExternValTable (>= 0xF000_0000), reusing cached when it still
// maps to the exact same token and touching its mark bit during active SATB.
func (c *Collector) V6ExternValFromToken(token uint64, cached uint32) (uint32, bool) {
	if c == nil || c.v6 == nil || c.closed {
		return 0, false
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	s := c.v6.store
	if cached != 0 && v6types.IsExternVal(v6types.WasmRef(cached)) {
		if v, ok := s.GetExternVal(v6types.WasmRef(cached)); ok && v == token {
			s.TouchExternVal(v6types.WasmRef(cached))
			return cached, true
		}
	}
	return uint32(s.NewExternVal(token)), true
}

// V6TokenFromExternVal recovers the 64-bit host externref token stored behind a
// 32-bit ExternValTable WasmRef (>= 0xF000_0000).
func (c *Collector) V6TokenFromExternVal(ref uint32) (uint64, bool) {
	if c == nil || c.v6 == nil || c.closed {
		return 0, false
	}
	wr := v6types.WasmRef(ref)
	if !v6types.IsExternVal(wr) {
		return 0, false
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	v, ok := c.v6.store.GetExternVal(wr)
	if !ok {
		return 0, false
	}
	tok, ok := v.(uint64)
	return tok, ok
}

// V6ValidExternVal reports whether r is a live 32-bit ExternValTable handle.
func (c *Collector) V6ValidExternVal(r Ref) bool {
	if c == nil || c.v6 == nil || c.closed {
		return false
	}
	wr := v6types.WasmRef(r)
	if !v6types.IsExternVal(wr) {
		return false
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	_, ok := c.v6.store.GetExternVal(wr)
	return ok
}

// V6IsExternValRef reports whether r falls in the ExternValTable encoding range.
func (c *Collector) V6IsExternValRef(r Ref) bool {
	return c != nil && c.v6 != nil && v6types.IsExternVal(v6types.WasmRef(r))
}

func (c *Collector) v6CardMarkArray(array Ref, elementIndex uint32) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6d, addr, err := c.v6LookupDesc(array)
	if err != nil || d.Kind != KindArray || !d.ArrayElementsAreRefs() {
		return
	}
	arrLen := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	if elementIndex >= arrLen {
		return
	}
	slotAddr := addr + uintptr(v6types.ArrayPayloadOffset) + uintptr(elementIndex)*uintptr(v6d.ElemSize)
	c.v6.store.MarkSlotCard(slotAddr)
}

// V6LogSATBRoot sets DirtyGlobals = 1 and logs oldRef into the Yuasa SATB
// buffer when concurrent/incremental marking is active (Invariant 6).
func (c *Collector) V6LogSATBRoot(oldRef Ref) {
	if c == nil || c.v6 == nil || c.closed {
		return
	}
	defer c.v6LeaveDredge(c.v6EnterDredge())
	s := c.v6.store
	s.Ctx.DirtyGlobals = 1
	wr := v6types.WasmRef(oldRef)
	if wr != 0 {
		s.LogSATB(wr)
	}
}

// V6EnterRunning acquires the v6 Store lock if not already held by this mutator.
func (c *Collector) V6EnterRunning() bool {
	if c == nil || c.v6 == nil || c.closed {
		return false
	}
	return c.v6EnterDredge()
}

// V6LeaveRunning releases the v6 Store lock acquired by V6EnterRunning.
func (c *Collector) V6LeaveRunning(acquired bool) {
	if c == nil || c.v6 == nil {
		return
	}
	c.v6LeaveDredge(acquired)
}

func isV6TracedStorageKind(k StorageKind) bool {
	return isCollectorRefKind(k) || k == StorageExternRef || k == StorageExternRefNull
}

func v6StorageRefOf(k StorageKind, v Value) Ref {
	if isCollectorRefKind(k) {
		return v.Ref
	}
	return Ref(uint32(v.Bits))
}

func (c *Collector) v6WriteField(addr uintptr, f FieldDesc, v6Off uint32, v Value) error {
	if err := checkFieldValue(f.Kind, v); err != nil {
		return err
	}
	slotAddr := addr + uintptr(v6Off)
	switch f.Kind {
	case StorageI8:
		*(*byte)(cage.Ptr(slotAddr)) = byte(v.Bits)
	case StorageI16:
		binary.LittleEndian.PutUint16(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 2), uint16(v.Bits))
	case StorageI32, StorageF32:
		binary.LittleEndian.PutUint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4), uint32(v.Bits))
	case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
		binary.LittleEndian.PutUint64(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 8), v.Bits)
	case StorageV128:
		b := unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 16)
		binary.LittleEndian.PutUint64(b[0:8], v.Bits)
		binary.LittleEndian.PutUint64(b[8:16], v.BitsHi)
	case StorageRef, StorageRefNull:
		if v.Ref.IsNull() && f.Kind == StorageRef {
			return errors.New("gc: cannot store null in non-null ref slot")
		}
		c.v6.store.WriteRefSlot(slotAddr, v6types.WasmRef(v.Ref))
	case StorageExternRef, StorageExternRefNull:
		if v.Bits == 0 && f.Kind == StorageExternRef {
			return errors.New("gc: cannot store null in non-null externref slot")
		}
		c.v6.store.WriteRefSlot(slotAddr, v6types.WasmRef(uint32(v.Bits)))
	}
	return nil
}

func (c *Collector) v6ReadField(addr uintptr, f FieldDesc, v6Off uint32) Value {
	slotAddr := addr + uintptr(v6Off)
	switch f.Kind {
	case StorageI8:
		return Value{Kind: StorageI8, Bits: uint64(*(*byte)(cage.Ptr(slotAddr)))}
	case StorageI16:
		return Value{Kind: StorageI16, Bits: uint64(binary.LittleEndian.Uint16(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 2)))}
	case StorageI32:
		return Value{Kind: StorageI32, Bits: uint64(binary.LittleEndian.Uint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4)))}
	case StorageF32:
		return Value{Kind: StorageF32, Bits: uint64(binary.LittleEndian.Uint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4)))}
	case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
		return Value{Kind: f.Kind, Bits: binary.LittleEndian.Uint64(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 8))}
	case StorageV128:
		b := unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 16)
		return Value{Kind: StorageV128, Bits: binary.LittleEndian.Uint64(b[0:8]), BitsHi: binary.LittleEndian.Uint64(b[8:16])}
	case StorageRef, StorageRefNull:
		r := *(*v6types.WasmRef)(cage.Ptr(slotAddr))
		return Value{Kind: f.Kind, Ref: Ref(r)}
	case StorageExternRef, StorageExternRefNull:
		r := *(*v6types.WasmRef)(cage.Ptr(slotAddr))
		return Value{Kind: f.Kind, Bits: uint64(r)}
	default:
		return Value{}
	}
}

func checkFieldValue(kind StorageKind, v Value) error {
	if isCollectorRefKind(kind) {
		if v.Kind != 0 && !referenceStorageCompatible(kind, v.Kind) && !isCollectorRefKind(v.Kind) {
			return fmt.Errorf("gc: storage kind mismatch %d vs %d", kind, v.Kind)
		}
		return nil
	}
	return nil
}

func (c *Collector) v6NewStruct(typeID TypeID, fields []Value, checkDef bool, roots RootSet) (Ref, error) {
	d, err := c.desc(typeID)
	if err != nil {
		return Null(), err
	}
	if d.Kind != KindStruct {
		return Null(), errors.New("gc: type is not struct")
	}
	if checkDef {
		if err := checkDefaultable(d); err != nil {
			return Null(), err
		}
	}
	if fields != nil && len(fields) != len(d.Fields) {
		return Null(), fmt.Errorf("gc: struct field count %d != %d", len(fields), len(d.Fields))
	}
	if fields != nil {
		for i, f := range d.Fields {
			fv := fields[i]
			if err := checkFieldValue(f.Kind, fv); err != nil {
				return Null(), err
			}
			if f.Kind == StorageRef && fv.Ref.IsNull() {
				return Null(), errors.New("gc: cannot store null in non-null ref slot")
			}
		}
	}
	// If fields contains refs, root them across allocation in case Minor GC moves them!
	var fieldRefs []Ref
	for i, fv := range fields {
		fk := d.Fields[i].Kind
		if isV6TracedStorageKind(fk) || fv.Ref != 0 {
			fieldRefs = append(fieldRefs, v6StorageRefOf(fk, fv))
		}
	}
	var combinedRoots RootSet = roots
	if len(fieldRefs) > 0 {
		combinedRoots = v6CombinedRoots{a: roots, slice: fieldRefs}
	}

	v6ID := c.v6.typeMap[typeID]
	var outRef v6types.WasmRef
	var allocErr error
	c.v6WithRoots(combinedRoots, func() {
		outRef, allocErr = c.v6.store.AllocStruct(v6ID)
		if allocErr != nil {
			return
		}
		c.v6.allocCount++
		c.recordCheckedAlloc(Ref(outRef))
		if fields != nil {
			addr := c.v6.engine.Cage.RefToAddr(outRef)
			v6Desc := c.v6.engine.Registry.Lookup(v6ID)
			refIdx := 0
			for i, f := range d.Fields {
				fv := fields[i]
				if isV6TracedStorageKind(f.Kind) || fv.Ref != 0 {
					if isCollectorRefKind(f.Kind) {
						fv.Ref = fieldRefs[refIdx]
					} else {
						fv.Bits = uint64(fieldRefs[refIdx])
					}
					refIdx++
				}
				if err := c.v6WriteField(addr, f, v6Desc.Fields[i].Offset, fv); err != nil {
					allocErr = err
					return
				}
			}
			// Direct LOS rule if struct > 8192 B
			if v6Desc.Size > cage.MaxSmallObject && !v6Desc.IsPointerFree() {
				c.v6.store.MarkLOSInitializedCards(outRef, v6types.ObjectHeaderSize, uintptr(v6Desc.Size))
			}
		}
	})
	if allocErr != nil {
		return Null(), allocErr
	}
	return Ref(outRef), nil
}

func (c *Collector) v6StructGet(ref Ref, fieldIndex int) (Value, error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return Value{}, err
	}
	if d.Kind != KindStruct || fieldIndex < 0 || fieldIndex >= len(d.Fields) {
		return Value{}, errors.New("gc: invalid struct field")
	}
	return c.v6ReadField(addr, d.Fields[fieldIndex], v6Desc.Fields[fieldIndex].Offset), nil
}

func (c *Collector) v6StructSet(ref Ref, fieldIndex int, v Value) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return err
	}
	if d.Kind != KindStruct || fieldIndex < 0 || fieldIndex >= len(d.Fields) {
		return errors.New("gc: invalid struct field")
	}
	return c.v6WriteField(addr, d.Fields[fieldIndex], v6Desc.Fields[fieldIndex].Offset, v)
}

func (c *Collector) v6NewArray(typeID TypeID, length uint32, initVal *Value, fixed []Value, checkDef bool, roots RootSet) (Ref, error) {
	d, err := c.desc(typeID)
	if err != nil {
		return Null(), err
	}
	if d.Kind != KindArray {
		return Null(), errors.New("gc: type is not array")
	}
	if checkDef {
		if err := checkDefaultable(d); err != nil {
			return Null(), err
		}
	}
	if _, err := ArraySize(d, length); err != nil {
		return Null(), err
	}
	var tempRefs []Ref
	if initVal != nil && isV6TracedStorageKind(d.Elem) {
		r := v6StorageRefOf(d.Elem, *initVal)
		if (d.Elem == StorageRef || d.Elem == StorageExternRef) && r.IsNull() {
			return Null(), errors.New("gc: cannot store null in non-null ref slot")
		}
		c.v6.tempRefBuf[0] = r
		tempRefs = c.v6.tempRefBuf[:1]
	} else if fixed != nil && isV6TracedStorageKind(d.Elem) {
		if len(fixed) <= len(c.v6.tempRefBuf) {
			tempRefs = c.v6.tempRefBuf[:len(fixed)]
		} else {
			tempRefs = make([]Ref, len(fixed))
		}
		for i, fv := range fixed {
			r := v6StorageRefOf(d.Elem, fv)
			if (d.Elem == StorageRef || d.Elem == StorageExternRef) && r.IsNull() {
				return Null(), errors.New("gc: cannot store null in non-null ref slot")
			}
			tempRefs[i] = r
		}
	}

	v6ID := c.v6.typeMap[typeID]
	prevR, prevT, held := c.v6BeginRoots(roots, tempRefs)
	var outRef v6types.WasmRef
	var allocErr error
	if length > 0 && (initVal != nil || (fixed != nil && len(fixed) == int(length))) {
		outRef, allocErr = c.v6.store.AllocArrayRaw(v6ID, length)
	} else {
		outRef, allocErr = c.v6.store.AllocArray(v6ID, length)
	}
	if allocErr == nil {
		c.v6.allocCount++
		c.recordCheckedAlloc(Ref(outRef))
		v6Desc := c.v6.engine.Registry.Lookup(v6ID)
		addr := c.v6.engine.Cage.RefToAddr(outRef)
		if initVal != nil && length > 0 {
			iv := *initVal
			if isV6TracedStorageKind(d.Elem) {
				wr := v6types.WasmRef(tempRefs[0])
				base := addr + v6types.ArrayPayloadOffset
				slots := unsafe.Slice((*v6types.WasmRef)(cage.Ptr(base)), length)
				for i := range slots {
					slots[i] = wr
				}
				if c.v6.store.Ctx.BarrierFlags != 0 && v6types.IsHeapRef(wr) && !c.v6.store.IsNurseryRef(outRef) {
					if !c.v6.store.PretenureAlloc() || c.v6.store.CycleActive() || c.v6.store.IsNurseryRef(wr) {
						if v6Desc.ObjectSize(length) > cage.MaxSmallObject {
							c.v6.store.MarkLOSInitializedCards(outRef, v6types.ArrayPayloadOffset, v6types.ArrayPayloadOffset+uintptr(length)*4)
						} else {
							c.v6.store.MarkRangeCards(base, base+uintptr(length)*4)
						}
					}
				}
			} else if d.Elem == StorageV128 {
				for i := uint32(0); i < length; i++ {
					off := v6types.ArrayPayloadOffset + uintptr(i)*16
					*(*uint64)(cage.Ptr(addr + off)) = iv.Bits
					*(*uint64)(cage.Ptr(addr + off + 8)) = iv.BitsHi
				}
			} else {
				v6FillScalarSlice(addr, d.Elem, v6Desc.ElemSize, 0, length, iv.Bits)
			}
		} else if fixed != nil && length > 0 {
			if isV6TracedStorageKind(d.Elem) {
				base := addr + v6types.ArrayPayloadOffset
				slots := unsafe.Slice((*v6types.WasmRef)(cage.Ptr(base)), length)
				hasHeapRef := false
				for i := uint32(0); i < length; i++ {
					wr := v6types.WasmRef(tempRefs[i])
					slots[i] = wr
					if v6types.IsHeapRef(wr) {
						hasHeapRef = true
					}
				}
				if c.v6.store.Ctx.BarrierFlags != 0 && hasHeapRef && !c.v6.store.IsNurseryRef(outRef) {
					needCards := !c.v6.store.PretenureAlloc() || c.v6.store.CycleActive()
					if !needCards {
						for _, tr := range tempRefs[:length] {
							if c.v6.store.IsNurseryRef(v6types.WasmRef(tr)) {
								needCards = true
								break
							}
						}
					}
					if needCards {
						if v6Desc.ObjectSize(length) > cage.MaxSmallObject {
							c.v6.store.MarkLOSInitializedCards(outRef, v6types.ArrayPayloadOffset, v6types.ArrayPayloadOffset+uintptr(length)*4)
						} else {
							c.v6.store.MarkRangeCards(base, base+uintptr(length)*4)
						}
					}
				}
			} else {
				for i := uint32(0); i < length; i++ {
					_ = c.v6WriteElem(addr, d.Elem, v6Desc.ElemSize, i, fixed[i])
				}
			}
		}
	}
	c.v6EndRoots(prevR, prevT, held)
	if allocErr != nil {
		return Null(), allocErr
	}
	return Ref(outRef), nil
}

func (c *Collector) v6WriteElem(addr uintptr, kind StorageKind, elemSize, index uint32, v Value) error {
	slotAddr := addr + v6types.ArrayPayloadOffset + uintptr(index)*uintptr(elemSize)
	switch kind {
	case StorageI8:
		*(*byte)(cage.Ptr(slotAddr)) = byte(v.Bits)
	case StorageI16:
		binary.LittleEndian.PutUint16(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 2), uint16(v.Bits))
	case StorageI32, StorageF32:
		binary.LittleEndian.PutUint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4), uint32(v.Bits))
	case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
		binary.LittleEndian.PutUint64(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 8), v.Bits)
	case StorageV128:
		b := unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 16)
		binary.LittleEndian.PutUint64(b[0:8], v.Bits)
		binary.LittleEndian.PutUint64(b[8:16], v.BitsHi)
	case StorageRef, StorageRefNull:
		if v.Ref.IsNull() && kind == StorageRef {
			return errors.New("gc: cannot store null in non-null ref slot")
		}
		c.v6.store.WriteRefSlot(slotAddr, v6types.WasmRef(v.Ref))
	case StorageExternRef, StorageExternRefNull:
		if v.Bits == 0 && kind == StorageExternRef {
			return errors.New("gc: cannot store null in non-null externref slot")
		}
		c.v6.store.WriteRefSlot(slotAddr, v6types.WasmRef(uint32(v.Bits)))
	}
	return nil
}

func (c *Collector) v6ReadElem(addr uintptr, kind StorageKind, elemSize, index uint32) Value {
	slotAddr := addr + v6types.ArrayPayloadOffset + uintptr(index)*uintptr(elemSize)
	switch kind {
	case StorageI8:
		return Value{Kind: StorageI8, Bits: uint64(*(*byte)(cage.Ptr(slotAddr)))}
	case StorageI16:
		return Value{Kind: StorageI16, Bits: uint64(binary.LittleEndian.Uint16(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 2)))}
	case StorageI32:
		return Value{Kind: StorageI32, Bits: uint64(binary.LittleEndian.Uint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4)))}
	case StorageF32:
		return Value{Kind: StorageF32, Bits: uint64(binary.LittleEndian.Uint32(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 4)))}
	case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
		return Value{Kind: kind, Bits: binary.LittleEndian.Uint64(unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 8))}
	case StorageV128:
		b := unsafe.Slice((*byte)(cage.Ptr(slotAddr)), 16)
		return Value{Kind: StorageV128, Bits: binary.LittleEndian.Uint64(b[0:8]), BitsHi: binary.LittleEndian.Uint64(b[8:16])}
	case StorageRef, StorageRefNull:
		r := *(*v6types.WasmRef)(cage.Ptr(slotAddr))
		return Value{Kind: kind, Ref: Ref(r)}
	case StorageExternRef, StorageExternRefNull:
		r := *(*v6types.WasmRef)(cage.Ptr(slotAddr))
		return Value{Kind: kind, Bits: uint64(r)}
	default:
		return Value{}
	}
}

func (c *Collector) v6ArrayLen(ref Ref) (uint32, error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, _, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return 0, err
	}
	if d.Kind != KindArray {
		return 0, errors.New("gc: ref is not array")
	}
	return *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset)), nil
}

func (c *Collector) v6ArrayGet(ref Ref, index uint32) (Value, error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return Value{}, err
	}
	if d.Kind != KindArray {
		return Value{}, errors.New("gc: ref is not array")
	}
	length := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	if index >= length {
		return Value{}, errors.New("gc: index out of range")
	}
	return c.v6ReadElem(addr, d.Elem, v6Desc.ElemSize, index), nil
}

func (c *Collector) v6ArraySet(ref Ref, index uint32, v Value) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return err
	}
	if d.Kind != KindArray {
		return errors.New("gc: ref is not array")
	}
	length := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	if index >= length {
		return errors.New("gc: index out of range")
	}
	return c.v6WriteElem(addr, d.Elem, v6Desc.ElemSize, index, v)
}

func v6FillScalarSlice(addr uintptr, kind StorageKind, elemSize, start, length uint32, bits uint64) {
	if length == 0 {
		return
	}
	basePtr := cage.Ptr(addr + v6types.ArrayPayloadOffset + uintptr(start)*uintptr(elemSize))
	switch kind {
	case StorageI8:
		b := unsafe.Slice((*byte)(basePtr), int(length))
		bv := byte(bits)
		if bv == 0 {
			clear(b)
		} else {
			b[0] = bv
			for n := 1; n < len(b); n *= 2 {
				copy(b[n:], b[:n])
			}
		}
	case StorageI16:
		s := unsafe.Slice((*uint16)(basePtr), int(length))
		sv := uint16(bits)
		if sv == 0 {
			clear(s)
		} else {
			s[0] = sv
			for n := 1; n < len(s); n *= 2 {
				copy(s[n:], s[:n])
			}
		}
	case StorageI32, StorageF32:
		s := unsafe.Slice((*uint32)(basePtr), int(length))
		sv := uint32(bits)
		if sv == 0 {
			clear(s)
		} else {
			s[0] = sv
			for n := 1; n < len(s); n *= 2 {
				copy(s[n:], s[:n])
			}
		}
	case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
		s := unsafe.Slice((*uint64)(basePtr), int(length))
		if bits == 0 {
			clear(s)
		} else {
			s[0] = bits
			for n := 1; n < len(s); n *= 2 {
				copy(s[n:], s[:n])
			}
		}
	}
}

func (c *Collector) v6ArrayFill(ref Ref, start uint32, v Value, length uint32) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return err
	}
	if d.Kind != KindArray {
		return errors.New("gc: ref is not array")
	}
	arrLen := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	if uint64(start)+uint64(length) > uint64(arrLen) {
		return errors.New("gc: index out of range")
	}
	if length == 0 {
		return nil
	}
	if isV6TracedStorageKind(d.Elem) {
		r := v6StorageRefOf(d.Elem, v)
		if r.IsNull() && (d.Elem == StorageRef || d.Elem == StorageExternRef) {
			return errors.New("gc: cannot store null in non-null ref slot")
		}
		return c.v6.store.ArrayFillRef(v6types.WasmRef(ref), start, v6types.WasmRef(r), length)
	}
	if d.Elem == StorageV128 {
		for i := uint32(0); i < length; i++ {
			_ = c.v6WriteElem(addr, d.Elem, v6Desc.ElemSize, start+i, v)
		}
		return nil
	}
	v6FillScalarSlice(addr, d.Elem, v6Desc.ElemSize, start, length, v.Bits)
	return nil
}

func (c *Collector) v6ArrayCopy(dst Ref, dstStart uint32, src Ref, srcStart uint32, length uint32) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	dstD, dstV6, dstAddr, err := c.v6LookupDesc(dst)
	if err != nil {
		return err
	}
	srcD, srcV6, srcAddr, err := c.v6LookupDesc(src)
	if err != nil {
		return err
	}
	if dstD.Kind != KindArray || srcD.Kind != KindArray {
		return errors.New("gc: array.copy requires array refs")
	}
	if dstD.Elem != srcD.Elem && !referenceStorageCompatible(dstD.Elem, srcD.Elem) {
		return errors.New("gc: array.copy incompatible element storage")
	}
	dstLen := *(*uint32)(cage.Ptr(dstAddr + v6types.ArrayLengthOffset))
	srcLen := *(*uint32)(cage.Ptr(srcAddr + v6types.ArrayLengthOffset))
	if uint64(dstStart)+uint64(length) > uint64(dstLen) || uint64(srcStart)+uint64(length) > uint64(srcLen) {
		return errors.New("gc: index out of range")
	}
	if length == 0 {
		return nil
	}
	if isV6TracedStorageKind(dstD.Elem) && isV6TracedStorageKind(srcD.Elem) {
		return c.v6.store.ArrayCopyRef(v6types.WasmRef(dst), dstStart, v6types.WasmRef(src), srcStart, length)
	}
	elemBytes := uintptr(dstV6.ElemSize)
	if elemBytes != uintptr(srcV6.ElemSize) {
		return errors.New("gc: array.copy element size mismatch")
	}
	dstSlice := unsafe.Slice((*byte)(cage.Ptr(dstAddr+v6types.ArrayPayloadOffset+uintptr(dstStart)*elemBytes)), uintptr(length)*elemBytes)
	srcSlice := unsafe.Slice((*byte)(cage.Ptr(srcAddr+v6types.ArrayPayloadOffset+uintptr(srcStart)*elemBytes)), uintptr(length)*elemBytes)
	copy(dstSlice, srcSlice)
	return nil
}

func (c *Collector) v6ArrayInitData(dst Ref, dstStart uint32, data []byte, srcStart uint32, length uint32) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(dst)
	if err != nil {
		return err
	}
	if d.Kind != KindArray || !isNumericStorage(d.Elem) {
		return errors.New("gc: array.init_data requires numeric array")
	}
	arrLen := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	elemBytes := uint64(v6Desc.ElemSize)
	if uint64(dstStart)+uint64(length) > uint64(arrLen) {
		return errors.New("gc: index out of range")
	}
	if uint64(srcStart)+uint64(length)*elemBytes > uint64(len(data)) {
		return errors.New("gc: data source out of range")
	}
	if length == 0 {
		return nil
	}
	byteLen := uintptr(uint64(length) * elemBytes)
	dstSlice := unsafe.Slice((*byte)(cage.Ptr(addr+v6types.ArrayPayloadOffset+uintptr(dstStart)*uintptr(elemBytes))), byteLen)
	copy(dstSlice, data[srcStart:uint64(srcStart)+uint64(byteLen)])
	return nil
}

func (c *Collector) v6ArrayInitWords(dst Ref, dstStart uint32, words []uint64) error {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(dst)
	if err != nil {
		return err
	}
	if d.Kind != KindArray {
		return errors.New("gc: ref is not array")
	}
	arrLen := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	if d.Elem == StorageV128 {
		if len(words)%2 != 0 {
			return errors.New("gc: v128 array.init requires even word count")
		}
		elemCount := uint64(len(words) / 2)
		if uint64(dstStart)+elemCount > uint64(arrLen) {
			return errors.New("gc: index out of range")
		}
		for i := uint32(0); uint64(i) < elemCount; i++ {
			v := Value{Kind: StorageV128, Bits: words[2*i], BitsHi: words[2*i+1]}
			if err := c.v6WriteElem(addr, d.Elem, v6Desc.ElemSize, dstStart+i, v); err != nil {
				return err
			}
		}
		return nil
	}
	if uint64(dstStart)+uint64(len(words)) > uint64(arrLen) {
		return errors.New("gc: index out of range")
	}
	if d.Elem == StorageRef {
		for _, w := range words {
			if Ref(uint32(w)).IsNull() {
				return errors.New("gc: cannot store null in non-null ref slot")
			}
		}
	}
	for i, w := range words {
		var v Value
		if isCollectorRefKind(d.Elem) {
			v = Value{Kind: d.Elem, Ref: Ref(uint32(w))}
		} else {
			v = Value{Kind: d.Elem, Bits: w}
		}
		if err := c.v6WriteElem(addr, d.Elem, v6Desc.ElemSize, dstStart+uint32(i), v); err != nil {
			return err
		}
	}
	return nil
}

func (c *Collector) v6ArrayPayload(ref Ref) (ArrayPayloadView, error) {
	defer c.v6LeaveDredge(c.v6EnterDredge())
	d, v6Desc, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return ArrayPayloadView{}, err
	}
	if d.Kind != KindArray {
		return ArrayPayloadView{}, errors.New("gc: not array")
	}
	if isAnyReferenceStorage(d.Elem) {
		return ArrayPayloadView{}, errors.New("gc: reference array has no raw payload view")
	}
	length := *(*uint32)(cage.Ptr(addr + v6types.ArrayLengthOffset))
	byteLen := uint64(length) * uint64(v6Desc.ElemSize)
	if byteLen > math.MaxInt {
		return ArrayPayloadView{}, errors.New("gc: array payload exceeds addressable size")
	}
	return ArrayPayloadView{
		Storage: d.Elem,
		Length:  length,
		Bytes:   unsafe.Slice((*byte)(cage.Ptr(addr+v6types.ArrayPayloadOffset)), int(byteLen)),
	}, nil
}

func (c *Collector) v6NewArrayDataWithRoots(typeID TypeID, length uint32, data []byte, source uint32, roots RootSet) (Ref, error) {
	d, err := c.desc(typeID)
	if err != nil {
		return Null(), err
	}
	if d.Kind != KindArray || !isNumericStorage(d.Elem) {
		return Null(), errors.New("gc: array data destination is not numeric")
	}
	if _, err := ArraySize(d, length); err != nil {
		return Null(), err
	}
	byteLen := uint64(length) * uint64(d.ElemSize)
	end := uint64(source) + byteLen
	if end > uint64(len(data)) {
		return Null(), errors.New("gc: data source out of range")
	}
	v6ID := c.v6.typeMap[typeID]
	prevR, prevT, held := c.v6BeginRoots(roots, nil)
	var outRef v6types.WasmRef
	var allocErr error
	if byteLen > 0 {
		outRef, allocErr = c.v6.store.AllocArrayRaw(v6ID, length)
	} else {
		outRef, allocErr = c.v6.store.AllocArray(v6ID, length)
	}
	if allocErr == nil {
		c.v6.allocCount++
		c.recordCheckedAlloc(Ref(outRef))
		if byteLen > 0 {
			addr := c.v6.engine.Cage.RefToAddr(outRef)
			dst := unsafe.Slice((*byte)(cage.Ptr(addr+v6types.ArrayPayloadOffset)), int(byteLen))
			copy(dst, data[uint64(source):end])
		}
	}
	c.v6EndRoots(prevR, prevT, held)
	if allocErr != nil {
		return Null(), allocErr
	}
	return Ref(outRef), nil
}

func (c *Collector) v6NewStructWords(typeID TypeID, words []uint64, roots RootSet) (Ref, error) {
	if err := c.errIfClosed(); err != nil {
		return Null(), err
	}
	if int(typeID) >= len(c.types) {
		return Null(), fmt.Errorf("gc: unknown type id %d", typeID)
	}
	d := &c.types[typeID]
	if d.Kind != KindStruct {
		return Null(), errors.New("gc: type is not struct")
	}

	// Fast single-pass path for ModeBumpOnly (no moving GC, no SATB/card barriers
	// needed on brand-new bump objects, no payload pre-zeroing).
	if c.v6.store.Mode() == v6gc.ModeBumpOnly && !c.v6.store.PretenureAlloc() {
		cursor := 0
		for _, f := range d.Fields {
			switch f.Kind {
			case StorageV128:
				if cursor+2 > len(words) {
					return Null(), errors.New("gc: insufficient struct words for v128")
				}
				cursor += 2
			case StorageRef:
				if cursor >= len(words) {
					return Null(), errors.New("gc: insufficient struct words")
				}
				if Ref(uint32(words[cursor])).IsNull() {
					return Null(), errors.New("gc: cannot store null in non-null ref slot")
				}
				cursor++
			default:
				if cursor >= len(words) {
					return Null(), errors.New("gc: insufficient struct words")
				}
				cursor++
			}
		}
		v6ID := c.v6.typeMap[typeID]
		outRef, allocErr := c.v6.store.AllocStructRaw(v6ID)
		if allocErr != nil {
			return Null(), allocErr
		}
		c.v6.allocCount++
		c.recordCheckedAlloc(Ref(outRef))
		addr := c.v6.engine.Cage.RefToAddr(outRef)
		v6Desc := c.v6.engine.Registry.Lookup(v6ID)
		wCursor := 0
		for i, f := range d.Fields {
			slotAddr := addr + uintptr(v6Desc.Fields[i].Offset)
			switch f.Kind {
			case StorageI8:
				*(*byte)(cage.Ptr(slotAddr)) = byte(words[wCursor])
				wCursor++
			case StorageI16:
				*(*uint16)(cage.Ptr(slotAddr)) = uint16(words[wCursor])
				wCursor++
			case StorageI32, StorageF32:
				*(*uint32)(cage.Ptr(slotAddr)) = uint32(words[wCursor])
				wCursor++
			case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
				*(*uint64)(cage.Ptr(slotAddr)) = words[wCursor]
				wCursor++
			case StorageV128:
				*(*uint64)(cage.Ptr(slotAddr)) = words[wCursor]
				*(*uint64)(cage.Ptr(slotAddr + 8)) = words[wCursor+1]
				wCursor += 2
			case StorageRef, StorageRefNull, StorageExternRef, StorageExternRefNull:
				*(*v6types.WasmRef)(cage.Ptr(slotAddr)) = v6types.WasmRef(uint32(words[wCursor]))
				wCursor++
			}
		}
		if v6Desc.Size > cage.MaxSmallObject && !v6Desc.IsPointerFree() {
			c.v6.store.MarkLOSInitializedCards(outRef, v6types.ObjectHeaderSize, uintptr(v6Desc.Size))
		}
		return Ref(outRef), nil
	}

	// Collect any traced ref arguments directly into c.v6.tempRefBuf (zero Go
	// heap allocations for structs with <= 16 ref fields) so Minor GC patches
	// them in-place if AllocStruct triggers collection.
	nRefs := 0
	var overflowRefs []Ref
	cursor := 0
	for _, f := range d.Fields {
		switch f.Kind {
		case StorageV128:
			if cursor+2 > len(words) {
				return Null(), errors.New("gc: insufficient struct words for v128")
			}
			cursor += 2
		case StorageRef, StorageRefNull, StorageExternRef, StorageExternRefNull:
			if cursor >= len(words) {
				return Null(), errors.New("gc: insufficient struct words")
			}
			r := Ref(uint32(words[cursor]))
			if f.Kind == StorageRef && r.IsNull() {
				return Null(), errors.New("gc: cannot store null in non-null ref slot")
			}
			if overflowRefs == nil && nRefs < len(c.v6.tempRefBuf) {
				c.v6.tempRefBuf[nRefs] = r
				nRefs++
			} else {
				if overflowRefs == nil {
					overflowRefs = make([]Ref, nRefs+1)
					copy(overflowRefs, c.v6.tempRefBuf[:nRefs])
					overflowRefs[nRefs] = r
				} else {
					overflowRefs = append(overflowRefs, r)
				}
				nRefs++
			}
			cursor++
		default:
			if cursor >= len(words) {
				return Null(), errors.New("gc: insufficient struct words")
			}
			cursor++
		}
	}

	var tempRefs []Ref
	if overflowRefs != nil {
		tempRefs = overflowRefs
	} else if nRefs > 0 {
		tempRefs = c.v6.tempRefBuf[:nRefs]
	}

	v6ID := c.v6.typeMap[typeID]
	prevR, prevT, held := c.v6BeginRoots(roots, tempRefs)
	outRef, allocErr := c.v6.store.AllocStruct(v6ID)
	if allocErr == nil {
		c.v6.allocCount++
		c.recordCheckedAlloc(Ref(outRef))
		addr := c.v6.engine.Cage.RefToAddr(outRef)
		v6Desc := c.v6.engine.Registry.Lookup(v6ID)
		wCursor := 0
		refIdx := 0
		for i, f := range d.Fields {
			slotAddr := addr + uintptr(v6Desc.Fields[i].Offset)
			switch f.Kind {
			case StorageI8:
				*(*byte)(cage.Ptr(slotAddr)) = byte(words[wCursor])
				wCursor++
			case StorageI16:
				*(*uint16)(cage.Ptr(slotAddr)) = uint16(words[wCursor])
				wCursor++
			case StorageI32, StorageF32:
				*(*uint32)(cage.Ptr(slotAddr)) = uint32(words[wCursor])
				wCursor++
			case StorageI64, StorageF64, StorageFuncRef, StorageFuncRefNull:
				*(*uint64)(cage.Ptr(slotAddr)) = words[wCursor]
				wCursor++
			case StorageV128:
				*(*uint64)(cage.Ptr(slotAddr)) = words[wCursor]
				*(*uint64)(cage.Ptr(slotAddr + 8)) = words[wCursor+1]
				wCursor += 2
			case StorageRef, StorageRefNull, StorageExternRef, StorageExternRefNull:
				r := tempRefs[refIdx]
				refIdx++
				wCursor++
				if r.IsNull() && (f.Kind == StorageRef || f.Kind == StorageExternRef) {
					allocErr = errors.New("gc: cannot store null in non-null ref slot")
					break
				}
				c.v6.store.WriteRefSlot(slotAddr, v6types.WasmRef(r))
			}
			if allocErr != nil {
				break
			}
		}
		if allocErr == nil && v6Desc.Size > cage.MaxSmallObject && !v6Desc.IsPointerFree() {
			c.v6.store.MarkLOSInitializedCards(outRef, v6types.ObjectHeaderSize, uintptr(v6Desc.Size))
		}
	}
	c.v6EndRoots(prevR, prevT, held)
	if allocErr != nil {
		return Null(), allocErr
	}
	return Ref(outRef), nil
}

func (c *Collector) v6CollectFull(roots RootSet) error {
	if c.closed {
		return errCollectorClosed
	}
	c.v6WithRoots(roots, func() {
		c.v6.store.CollectMajorLocked()
	})
	return nil
}

func (c *Collector) v6CollectMinor(roots RootSet) error {
	if c.closed {
		return errCollectorClosed
	}
	c.v6WithRoots(roots, func() {
		c.v6.store.MinorGCLocked()
	})
	return nil
}

func (c *Collector) v6Verify(roots RootSet) error {
	if c.closed {
		return errCollectorClosed
	}
	c.v6WithRoots(roots, func() {
		c.v6.store.VerifyHeap("manual Verify")
	})
	return nil
}

// v6CombinedRoots merges an existing RootSet with a temporary Go slice of Refs.
type v6CombinedRoots struct {
	a     RootSet
	slice []Ref
}

type v6SliceRootSlot struct {
	ptr *Ref
}

func (s v6SliceRootSlot) GetRef() Ref  { return *s.ptr }
func (s v6SliceRootSlot) SetRef(r Ref) { *s.ptr = r }

func (r v6CombinedRoots) RangeRoots(fn func(RootSlot) bool) {
	if r.a != nil {
		keep := true
		r.a.RangeRoots(func(slot RootSlot) bool {
			keep = fn(slot)
			return keep
		})
		if !keep {
			return
		}
	}
	for i := range r.slice {
		if !fn(v6SliceRootSlot{ptr: &r.slice[i]}) {
			return
		}
	}
}
