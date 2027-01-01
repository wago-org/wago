// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

// StateID is the deterministic 32-byte SHA-256 content digest of an
// InstanceSnapshot's guest state (linear memories, globals, tables, and
// passive segment states).
type StateID [32]byte

// String returns the full 64-character lowercase hexadecimal encoding of id.
func (id StateID) String() string {
	return hex.EncodeToString(id[:])
}

// Short returns the first 12 lowercase hex characters of id (git-style).
func (id StateID) Short() string {
	return hex.EncodeToString(id[:6])
}

// IsZero reports whether id is the zero StateID (e.g. a root checkpoint with
// no parent).
func (id StateID) IsZero() bool {
	return id == (StateID{})
}

// ParseStateID decodes a 64-character hex string into a StateID.
func ParseStateID(s string) (StateID, error) {
	var id StateID
	raw, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return id, fmt.Errorf("wago: invalid state id %q: %w", s, err)
	}
	if len(raw) != len(id) {
		return id, fmt.Errorf("wago: invalid state id length %d (want 32 bytes)", len(raw))
	}
	copy(id[:], raw)
	return id, nil
}

// StateID returns the deterministic SHA-256 content identity of snapshot s.
func (s *InstanceSnapshot) StateID() (StateID, error) {
	if s == nil {
		return StateID{}, fmt.Errorf("wago: StateID on nil snapshot")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() || s.c == nil {
		return StateID{}, fmt.Errorf("wago: StateID on closed snapshot")
	}
	d, err := s.stateDigest()
	return StateID(d), err
}

// ParentID returns the StateID of the ancestor snapshot from which s was
// derived via WithDelta (or the zero StateID for root snapshots).
func (s *InstanceSnapshot) ParentID() StateID {
	if s == nil {
		return StateID{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.parentID
}

// BaseStateID returns the StateID of the base snapshot from which delta d was
// captured (or the zero StateID for legacy deltas without ancestry metadata).
func (d *SnapshotDelta) BaseStateID() StateID {
	if d == nil || !d.hasBaseStateID {
		return StateID{}
	}
	return StateID(d.baseStateID)
}

// MemorySizeDiff records a change in linear memory byte length.
type MemorySizeDiff struct {
	MemoryIndex int    `json:"memory_index"`
	BeforeBytes uint32 `json:"before_bytes"`
	AfterBytes  uint32 `json:"after_bytes"`
}

// MemoryRunDiff records one contiguous changed byte run in linear memory.
type MemoryRunDiff struct {
	MemoryIndex int    `json:"memory_index"`
	Offset      uint32 `json:"offset"`
	Before      []byte `json:"before"`
	After       []byte `json:"after"`
}

// GlobalDiff records a changed global value between two snapshots.
type GlobalDiff struct {
	Index     int      `json:"index"`
	Type      ValType  `json:"type"`
	Before    uint64   `json:"before"`
	After     uint64   `json:"after"`
	BeforeRaw [16]byte `json:"-"`
	AfterRaw  [16]byte `json:"-"`
}

// TableEntryDiff records a changed entry in a Wasm table.
type TableEntryDiff struct {
	TableIndex int    `json:"table_index"`
	EntryIndex uint32 `json:"entry_index"`
	IsFunc     bool   `json:"is_func"`
	BeforeFunc int32  `json:"before_func,omitempty"`
	AfterFunc  int32  `json:"after_func,omitempty"`
	BeforeRaw  []byte `json:"before_raw,omitempty"`
	AfterRaw   []byte `json:"after_raw,omitempty"`
}

// TableDiff summarizes size and entry differences for a single table.
type TableDiff struct {
	TableIndex int              `json:"table_index"`
	BeforeSize uint32           `json:"before_size"`
	AfterSize  uint32           `json:"after_size"`
	Entries    []TableEntryDiff `json:"entries,omitempty"`
}

// PassiveDiff records passive data or element segments whose dropped state changed.
type PassiveDiff struct {
	DataSegments []int `json:"data_segments,omitempty"`
	ElemSegments []int `json:"elem_segments,omitempty"`
}

// StateDiff is a structured comparison between two Wasm execution states.
type StateDiff struct {
	FromID      StateID          `json:"from_id"`
	ToID        StateID          `json:"to_id"`
	MemorySizes []MemorySizeDiff `json:"memory_sizes,omitempty"`
	MemoryRuns  []MemoryRunDiff  `json:"memory_runs,omitempty"`
	Globals     []GlobalDiff     `json:"globals,omitempty"`
	Tables      []TableDiff      `json:"tables,omitempty"`
	Passive     PassiveDiff      `json:"passive,omitempty"`
}

// Equal reports whether the two compared states are byte-for-byte identical.
func (d *StateDiff) Equal() bool {
	if d == nil {
		return true
	}
	return len(d.MemorySizes) == 0 &&
		len(d.MemoryRuns) == 0 &&
		len(d.Globals) == 0 &&
		len(d.Tables) == 0 &&
		len(d.Passive.DataSegments) == 0 &&
		len(d.Passive.ElemSegments) == 0
}

// TotalChangedBytes returns the total number of differing bytes across all
// linear memory runs.
func (d *StateDiff) TotalChangedBytes() uint64 {
	if d == nil {
		return 0
	}
	var n uint64
	for _, r := range d.MemoryRuns {
		if len(r.Before) > len(r.After) {
			n += uint64(len(r.Before))
		} else {
			n += uint64(len(r.After))
		}
	}
	return n
}

// FirstMemoryDiff returns the earliest differing memory byte run, if any.
func (d *StateDiff) FirstMemoryDiff() (MemoryRunDiff, bool) {
	if d == nil || len(d.MemoryRuns) == 0 {
		return MemoryRunDiff{}, false
	}
	return d.MemoryRuns[0], true
}

// String renders a concise, human-readable diff summary.
func (d *StateDiff) String() string {
	if d == nil || d.Equal() {
		return "no state differences"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "diff %s -> %s\n", d.FromID.Short(), d.ToID.Short())
	for _, ms := range d.MemorySizes {
		fmt.Fprintf(&b, "  memory[%d] size: %d -> %d bytes\n", ms.MemoryIndex, ms.BeforeBytes, ms.AfterBytes)
	}
	if len(d.MemoryRuns) > 0 {
		fmt.Fprintf(&b, "  memory changes: %d run(s), %d byte(s)\n", len(d.MemoryRuns), d.TotalChangedBytes())
		limit := len(d.MemoryRuns)
		if limit > 16 {
			limit = 16
		}
		for _, r := range d.MemoryRuns[:limit] {
			bef := r.Before
			aft := r.After
			if len(bef) > 16 {
				bef = bef[:16]
			}
			if len(aft) > 16 {
				aft = aft[:16]
			}
			fmt.Fprintf(&b, "    mem[%d]+0x%06x (%d B): %x -> %x\n", r.MemoryIndex, r.Offset, max(len(r.Before), len(r.After)), bef, aft)
		}
		if len(d.MemoryRuns) > limit {
			fmt.Fprintf(&b, "    ... and %d more run(s)\n", len(d.MemoryRuns)-limit)
		}
	}
	for _, g := range d.Globals {
		fmt.Fprintf(&b, "  global[%d] (%v): 0x%x -> 0x%x\n", g.Index, g.Type, g.Before, g.After)
	}
	for _, td := range d.Tables {
		if td.BeforeSize != td.AfterSize {
			fmt.Fprintf(&b, "  table[%d] size: %d -> %d\n", td.TableIndex, td.BeforeSize, td.AfterSize)
		}
		for _, e := range td.Entries {
			if e.IsFunc {
				fmt.Fprintf(&b, "  table[%d][%d]: func %d -> func %d\n", e.TableIndex, e.EntryIndex, e.BeforeFunc, e.AfterFunc)
			} else {
				fmt.Fprintf(&b, "  table[%d][%d]: %x -> %x\n", e.TableIndex, e.EntryIndex, e.BeforeRaw, e.AfterRaw)
			}
		}
	}
	if len(d.Passive.DataSegments) > 0 {
		fmt.Fprintf(&b, "  passive data segments changed: %v\n", d.Passive.DataSegments)
	}
	if len(d.Passive.ElemSegments) > 0 {
		fmt.Fprintf(&b, "  passive elem segments changed: %v\n", d.Passive.ElemSegments)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Compare computes a structured StateDiff between two InstanceSnapshots.
func Compare(a, b *InstanceSnapshot) (*StateDiff, error) {
	if a == nil || b == nil {
		return nil, fmt.Errorf("wago: Compare nil snapshot")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a != b {
		b.mu.RLock()
		defer b.mu.RUnlock()
	}
	if a.closed.Load() || a.c == nil || b.closed.Load() || b.c == nil {
		return nil, fmt.Errorf("wago: Compare closed snapshot")
	}
	if len(a.memories) != len(b.memories) {
		return nil, fmt.Errorf("wago: Compare memory count mismatch (%d vs %d)", len(a.memories), len(b.memories))
	}
	idA, err := a.stateDigest()
	if err != nil {
		return nil, err
	}
	idB, err := b.stateDigest()
	if err != nil {
		return nil, err
	}
	diff := &StateDiff{
		FromID: StateID(idA),
		ToID:   StateID(idB),
	}
	if idA == idB {
		return diff, nil
	}

	// 1. Compare linear memories in coalesced runs.
	for mi := range a.memories {
		rawA, err := a.memories[mi].backing.ReadBytes()
		if err != nil {
			return nil, fmt.Errorf("wago: Compare read memory %d (a): %w", mi, err)
		}
		rawB, err := b.memories[mi].backing.ReadBytes()
		if err != nil {
			return nil, fmt.Errorf("wago: Compare read memory %d (b): %w", mi, err)
		}
		if len(rawA) != len(rawB) {
			diff.MemorySizes = append(diff.MemorySizes, MemorySizeDiff{
				MemoryIndex: mi,
				BeforeBytes: uint32(len(rawA)),
				AfterBytes:  uint32(len(rawB)),
			})
		}
		common := len(rawA)
		if len(rawB) < common {
			common = len(rawB)
		}
		const maxGap = 8
		pos := 0
		for pos < common {
			// Fast-skip identical 4 KiB pages.
			for pos+4096 <= common && bytes.Equal(rawA[pos:pos+4096], rawB[pos:pos+4096]) {
				pos += 4096
			}
			for pos < common && rawA[pos] == rawB[pos] {
				pos++
			}
			if pos >= common {
				break
			}
			start := pos
			lastDiff := pos
			same := 0
			for pos < common {
				if rawA[pos] == rawB[pos] {
					same++
					if same > maxGap {
						pos++
						break
					}
				} else {
					lastDiff = pos
					same = 0
				}
				pos++
			}
			end := lastDiff + 1
			if end > start {
				bef := make([]byte, end-start)
				aft := make([]byte, end-start)
				copy(bef, rawA[start:end])
				copy(aft, rawB[start:end])
				diff.MemoryRuns = append(diff.MemoryRuns, MemoryRunDiff{
					MemoryIndex: mi,
					Offset:      uint32(start),
					Before:      bef,
					After:       aft,
				})
			}
		}
		if len(rawA) != len(rawB) {
			var bef, aft []byte
			if len(rawA) > common {
				bef = append([]byte(nil), rawA[common:]...)
			}
			if len(rawB) > common {
				aft = append([]byte(nil), rawB[common:]...)
			}
			diff.MemoryRuns = append(diff.MemoryRuns, MemoryRunDiff{
				MemoryIndex: mi,
				Offset:      uint32(common),
				Before:      bef,
				After:       aft,
			})
		}
	}

	// 2. Compare globals.
	maxG := len(a.globals)
	if len(b.globals) < maxG {
		maxG = len(b.globals)
	}
	for i := 0; i < maxG; i++ {
		ga, gb := a.globals[i], b.globals[i]
		if ga.raw == gb.raw && ga.typ == gb.typ {
			continue
		}
		diff.Globals = append(diff.Globals, GlobalDiff{
			Index:     i,
			Type:      ga.typ,
			Before:    binary.LittleEndian.Uint64(ga.raw[:8]),
			After:     binary.LittleEndian.Uint64(gb.raw[:8]),
			BeforeRaw: ga.raw,
			AfterRaw:  gb.raw,
		})
	}

	// 3. Compare tables.
	if len(a.tables) == len(b.tables) {
		for ti := range a.tables {
			ta, tb := a.tables[ti], b.tables[ti]
			td := TableDiff{
				TableIndex: ta.index,
				BeforeSize: ta.size,
				AfterSize:  tb.size,
			}
			maxEntries := ta.size
			if tb.size > maxEntries {
				maxEntries = tb.size
			}
			for ei := uint32(0); ei < maxEntries; ei++ {
				if ta.isFunc && tb.isFunc {
					fa, fb := int32(-1), int32(-1)
					if int(ei) < len(ta.funcIdxs) {
						fa = ta.funcIdxs[ei]
					}
					if int(ei) < len(tb.funcIdxs) {
						fb = tb.funcIdxs[ei]
					}
					if fa != fb {
						td.Entries = append(td.Entries, TableEntryDiff{
							TableIndex: ta.index,
							EntryIndex: ei,
							IsFunc:     true,
							BeforeFunc: fa,
							AfterFunc:  fb,
						})
					}
				} else if ta.stride > 0 && ta.stride == tb.stride {
					var ra, rb []byte
					off := int(ei) * ta.stride
					if off+ta.stride <= len(ta.raw) {
						ra = ta.raw[off : off+ta.stride]
					}
					if off+tb.stride <= len(tb.raw) {
						rb = tb.raw[off : off+tb.stride]
					}
					if !bytes.Equal(ra, rb) {
						td.Entries = append(td.Entries, TableEntryDiff{
							TableIndex: ta.index,
							EntryIndex: ei,
							IsFunc:     false,
							BeforeRaw:  append([]byte(nil), ra...),
							AfterRaw:   append([]byte(nil), rb...),
						})
					}
				}
			}
			if td.BeforeSize != td.AfterSize || len(td.Entries) > 0 {
				diff.Tables = append(diff.Tables, td)
			}
		}
	}

	// 4. Compare passive data / elem segment dropped states.
	if len(a.passiveData) == len(b.passiveData) {
		for i, off := 0, 0; off+wruntime.PassiveDataDescBytes <= len(a.passiveData); i, off = i+1, off+wruntime.PassiveDataDescBytes {
			la := binary.LittleEndian.Uint32(a.passiveData[off+8 : off+12])
			lb := binary.LittleEndian.Uint32(b.passiveData[off+8 : off+12])
			if la != lb {
				diff.Passive.DataSegments = append(diff.Passive.DataSegments, i)
			}
		}
	}
	if len(a.passiveElemLens) == len(b.passiveElemLens) {
		for i := range a.passiveElemLens {
			if a.passiveElemLens[i] != b.passiveElemLens[i] {
				diff.Passive.ElemSegments = append(diff.Passive.ElemSegments, i)
			}
		}
	}

	return diff, nil
}

// CompareInstances captures temporary snapshots of two quiescent instances and
// returns their structured StateDiff.
func CompareInstances(a, b *Instance) (*StateDiff, error) {
	if a == nil || b == nil {
		return nil, fmt.Errorf("wago: CompareInstances nil instance")
	}
	sa, err := a.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("wago: CompareInstances snapshot a: %w", err)
	}
	defer sa.Close()
	sb, err := b.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("wago: CompareInstances snapshot b: %w", err)
	}
	defer sb.Close()
	return Compare(sa, sb)
}

// CheckpointInfo describes a named or content-addressed checkpoint in a
// CheckpointStore.
type CheckpointInfo struct {
	Name      string    `json:"name"`
	ID        StateID   `json:"id"`
	ParentID  StateID   `json:"parent_id"`
	CreatedAt time.Time `json:"created_at"`
}

type checkpointEntry struct {
	info CheckpointInfo
	snap *InstanceSnapshot
}

// CheckpointStore manages a content-addressed DAG of named Wasm execution
// checkpoints, enabling git-style branching, forking, incremental delta
// commits, ancestry inspection, and state diffing.
type CheckpointStore struct {
	mod  *Module
	opts []InstantiateOption

	mu     sync.RWMutex
	byName map[string]*checkpointEntry
	byID   map[StateID]*checkpointEntry
	order  []string
	closed bool
}

// NewCheckpointStore creates an empty CheckpointStore bound to mod.
func NewCheckpointStore(mod *Module, opts ...InstantiateOption) *CheckpointStore {
	return &CheckpointStore{
		mod:    mod,
		opts:   append([]InstantiateOption(nil), opts...),
		byName: make(map[string]*checkpointEntry),
		byID:   make(map[StateID]*checkpointEntry),
	}
}

// Record stores an existing InstanceSnapshot under name. Ownership of snap
// transfers to the store (closed when Store.Close is called).
func (cs *CheckpointStore) Record(name string, snap *InstanceSnapshot) (CheckpointInfo, error) {
	if cs == nil || snap == nil {
		return CheckpointInfo{}, fmt.Errorf("wago: CheckpointStore.Record nil store or snapshot")
	}
	id, err := snap.StateID()
	if err != nil {
		return CheckpointInfo{}, err
	}
	info := CheckpointInfo{
		Name:      name,
		ID:        id,
		ParentID:  snap.ParentID(),
		CreatedAt: time.Now().UTC(),
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		return CheckpointInfo{}, fmt.Errorf("wago: CheckpointStore is closed")
	}
	if name == "" {
		name = id.Short()
		info.Name = name
	}
	if prev, exists := cs.byName[name]; exists {
		if prev.snap != snap && prev.info.ID != id {
			_ = prev.snap.Close()
		}
		prev.info = info
		prev.snap = snap
		cs.byID[id] = prev
		return info, nil
	}
	e := &checkpointEntry{info: info, snap: snap}
	cs.byName[name] = e
	cs.byID[id] = e
	cs.order = append(cs.order, name)
	return info, nil
}

// Checkpoint captures a snapshot of inst and records it under name.
func (cs *CheckpointStore) Checkpoint(name string, inst *Instance) (CheckpointInfo, error) {
	if cs == nil || inst == nil {
		return CheckpointInfo{}, fmt.Errorf("wago: CheckpointStore.Checkpoint nil store or instance")
	}
	snap, err := inst.Snapshot()
	if err != nil {
		return CheckpointInfo{}, err
	}
	info, err := cs.Record(name, snap)
	if err != nil {
		_ = snap.Close()
		return CheckpointInfo{}, err
	}
	return info, nil
}

func (cs *CheckpointStore) resolveLocked(ref string) (*checkpointEntry, error) {
	if cs.closed {
		return nil, fmt.Errorf("wago: CheckpointStore is closed")
	}
	if e, ok := cs.byName[ref]; ok {
		return e, nil
	}
	if id, err := ParseStateID(ref); err == nil {
		if e, ok := cs.byID[id]; ok {
			return e, nil
		}
	}
	// Unique hex prefix lookup (git-style short IDs).
	lower := strings.ToLower(strings.TrimSpace(ref))
	if len(lower) >= 4 {
		var match *checkpointEntry
		for id, e := range cs.byID {
			if strings.HasPrefix(id.String(), lower) {
				if match != nil && match != e {
					return nil, fmt.Errorf("wago: ambiguous checkpoint prefix %q", ref)
				}
				match = e
			}
		}
		if match != nil {
			return match, nil
		}
	}
	return nil, fmt.Errorf("wago: checkpoint %q not found", ref)
}

// Get returns the InstanceSnapshot for a checkpoint name, full StateID, or
// unique hex prefix. The returned snapshot remains owned by the store.
func (cs *CheckpointStore) Get(ref string) (*InstanceSnapshot, error) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	e, err := cs.resolveLocked(ref)
	if err != nil {
		return nil, err
	}
	return e.snap, nil
}

// Fork creates a new isolated Instance from the referenced checkpoint.
func (cs *CheckpointStore) Fork(ctx context.Context, ref string, opts ...InstantiateOption) (*Instance, error) {
	snap, err := cs.Get(ref)
	if err != nil {
		return nil, err
	}
	merged := append([]InstantiateOption(nil), cs.opts...)
	merged = append(merged, opts...)
	return snap.Fork(ctx, merged...)
}

// CommitDelta captures an incremental SnapshotDelta of inst relative to
// parentRef, applies it via WithDelta to construct a new immutable child
// checkpoint with recorded ParentID, and stores it under name.
func (cs *CheckpointStore) CommitDelta(name, parentRef string, inst *Instance) (CheckpointInfo, *SnapshotDelta, error) {
	parent, err := cs.Get(parentRef)
	if err != nil {
		return CheckpointInfo{}, nil, err
	}
	delta, err := parent.Diff(inst)
	if err != nil {
		return CheckpointInfo{}, nil, err
	}
	child, err := parent.WithDelta(delta)
	if err != nil {
		return CheckpointInfo{}, nil, err
	}
	info, err := cs.Record(name, child)
	if err != nil {
		_ = child.Close()
		return CheckpointInfo{}, nil, err
	}
	return info, delta, nil
}

// Diff compares two checkpoints in the store and returns their StateDiff.
func (cs *CheckpointStore) Diff(fromRef, toRef string) (*StateDiff, error) {
	a, err := cs.Get(fromRef)
	if err != nil {
		return nil, err
	}
	b, err := cs.Get(toRef)
	if err != nil {
		return nil, err
	}
	return Compare(a, b)
}

// Ancestry returns the lineage chain from ref back to its root checkpoint.
func (cs *CheckpointStore) Ancestry(ref string) ([]CheckpointInfo, error) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	cur, err := cs.resolveLocked(ref)
	if err != nil {
		return nil, err
	}
	var chain []CheckpointInfo
	seen := make(map[StateID]bool)
	for cur != nil && !seen[cur.info.ID] {
		seen[cur.info.ID] = true
		chain = append(chain, cur.info)
		if cur.info.ParentID.IsZero() {
			break
		}
		cur = cs.byID[cur.info.ParentID]
	}
	return chain, nil
}

// List returns all recorded checkpoints in insertion order.
func (cs *CheckpointStore) List() []CheckpointInfo {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	out := make([]CheckpointInfo, 0, len(cs.order))
	for _, name := range cs.order {
		if e, ok := cs.byName[name]; ok {
			out = append(out, e.info)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// SaveCheckpoint writes the referenced checkpoint to a portable .wags file.
func (cs *CheckpointStore) SaveCheckpoint(ref, path string) error {
	snap, err := cs.Get(ref)
	if err != nil {
		return err
	}
	return snap.SaveFile(path)
}

// LoadCheckpoint loads a portable .wags file and registers it under name.
func (cs *CheckpointStore) LoadCheckpoint(name, path string) (CheckpointInfo, error) {
	if cs == nil || cs.mod == nil {
		return CheckpointInfo{}, fmt.Errorf("wago: LoadCheckpoint requires non-nil store and module")
	}
	snap, err := LoadSnapshotFile(cs.mod, path, cs.opts...)
	if err != nil {
		return CheckpointInfo{}, err
	}
	info, err := cs.Record(name, snap)
	if err != nil {
		_ = snap.Close()
		return CheckpointInfo{}, err
	}
	return info, nil
}

// ApplyDeltaFile loads a portable .wagd delta file, verifies ancestry against
// parentRef via WithDelta, and records the resulting checkpoint under name.
func (cs *CheckpointStore) ApplyDeltaFile(name, parentRef, path string) (CheckpointInfo, error) {
	parent, err := cs.Get(parentRef)
	if err != nil {
		return CheckpointInfo{}, err
	}
	delta, err := LoadSnapshotDeltaFile(path)
	if err != nil {
		return CheckpointInfo{}, err
	}
	child, err := parent.WithDelta(delta)
	if err != nil {
		return CheckpointInfo{}, err
	}
	info, err := cs.Record(name, child)
	if err != nil {
		_ = child.Close()
		return CheckpointInfo{}, err
	}
	return info, nil
}

// Close releases all snapshots owned by the store.
func (cs *CheckpointStore) Close() error {
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		return nil
	}
	cs.closed = true
	var errs []error
	closed := make(map[*InstanceSnapshot]bool, len(cs.byName))
	for _, e := range cs.byName {
		if e.snap != nil && !closed[e.snap] {
			closed[e.snap] = true
			errs = append(errs, e.snap.Close())
		}
	}
	cs.byName = nil
	cs.byID = nil
	cs.order = nil
	return errors.Join(errs...)
}

type decodedSnapshotData struct {
	id              StateID
	memories        [][]byte
	globals         []snapshotGlobal
	tables          []snapshotTable
	passiveData     []byte
	passiveElemLens []uint32
}

func decodeSnapshotBinaryOffline(data []byte) (*decodedSnapshotData, error) {
	if len(data) < 12 {
		return nil, fmt.Errorf("wago: frozen snapshot truncated")
	}
	payload := data[:len(data)-4]
	wantSum := binary.LittleEndian.Uint32(data[len(data)-4:])
	if gotSum := crc32.ChecksumIEEE(payload); gotSum != wantSum {
		return nil, fmt.Errorf("wago: frozen snapshot checksum mismatch")
	}
	r := bytes.NewReader(payload)
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil || magic != snapshotBinaryMagic {
		return nil, fmt.Errorf("wago: invalid snapshot magic")
	}
	var version, memCount uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil || version != snapshotBinaryVersion {
		return nil, fmt.Errorf("wago: unsupported snapshot version %d", version)
	}
	if err := binary.Read(r, binary.LittleEndian, &memCount); err != nil {
		return nil, err
	}
	if uint64(memCount)*12 > uint64(r.Len()) {
		return nil, fmt.Errorf("wago: snapshot memory count %d exceeds remaining bytes", memCount)
	}
	out := &decodedSnapshotData{memories: make([][]byte, memCount)}
	h := sha256.New()
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:4], memCount)
	h.Write(hdr[0:4])
	for i := uint32(0); i < memCount; i++ {
		var curBytes, maxPages, nonZeroCount uint32
		if err := binary.Read(r, binary.LittleEndian, &curBytes); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &maxPages); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &nonZeroCount); err != nil {
			return nil, err
		}
		if uint64(curBytes) > 4<<30 || uint64(nonZeroCount)*8 > uint64(r.Len()) {
			return nil, fmt.Errorf("wago: snapshot memory %d header invalid", i)
		}
		mem := make([]byte, curBytes)
		for p := uint32(0); p < nonZeroCount; p++ {
			var off, clen uint32
			if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
				return nil, err
			}
			if err := binary.Read(r, binary.LittleEndian, &clen); err != nil {
				return nil, err
			}
			if uint64(clen) > uint64(r.Len()) || uint64(off)+uint64(clen) > uint64(curBytes) {
				return nil, fmt.Errorf("wago: snapshot memory %d chunk %d out of bounds", i, p)
			}
			if clen > 0 {
				if _, err := io.ReadFull(r, mem[off:off+clen]); err != nil {
					return nil, err
				}
			}
		}
		out.memories[i] = mem
		binary.LittleEndian.PutUint32(hdr[0:4], curBytes)
		binary.LittleEndian.PutUint32(hdr[4:8], maxPages)
		h.Write(hdr[:])
		h.Write(mem)
	}
	var err error
	if out.globals, err = readGlobals(r); err != nil {
		return nil, err
	}
	if out.tables, err = readTables(r); err != nil {
		return nil, err
	}
	var pdLen uint32
	if err := binary.Read(r, binary.LittleEndian, &pdLen); err != nil {
		return nil, err
	}
	if pdLen > 0 {
		if uint64(pdLen) > uint64(r.Len()) {
			return nil, fmt.Errorf("wago: snapshot passive data truncated")
		}
		out.passiveData = make([]byte, pdLen)
		if _, err := io.ReadFull(r, out.passiveData); err != nil {
			return nil, err
		}
	}
	if r.Len() > 0 {
		if out.passiveElemLens, err = readPassiveElemLens(r); err != nil {
			return nil, err
		}
	}
	var meta bytes.Buffer
	writeGlobals(&meta, out.globals)
	writeTables(&meta, out.tables)
	_ = binary.Write(&meta, binary.LittleEndian, uint32(len(out.passiveData)))
	meta.Write(out.passiveData)
	writePassiveElemLens(&meta, out.passiveElemLens)
	h.Write(meta.Bytes())
	copy(out.id[:], h.Sum(nil))
	return out, nil
}

// CompareSnapshotBytes compares two serialized .wags snapshot byte slices
// directly without requiring a compiled Module or live Runtime.
func CompareSnapshotBytes(dataA, dataB []byte) (*StateDiff, error) {
	a, err := decodeSnapshotBinaryOffline(dataA)
	if err != nil {
		return nil, fmt.Errorf("wago: decode snapshot a: %w", err)
	}
	b, err := decodeSnapshotBinaryOffline(dataB)
	if err != nil {
		return nil, fmt.Errorf("wago: decode snapshot b: %w", err)
	}
	if len(a.memories) != len(b.memories) {
		return nil, fmt.Errorf("wago: CompareSnapshotBytes memory count mismatch (%d vs %d)", len(a.memories), len(b.memories))
	}
	diff := &StateDiff{
		FromID: a.id,
		ToID:   b.id,
	}
	if a.id == b.id {
		return diff, nil
	}
	for mi := range a.memories {
		rawA, rawB := a.memories[mi], b.memories[mi]
		if len(rawA) != len(rawB) {
			diff.MemorySizes = append(diff.MemorySizes, MemorySizeDiff{
				MemoryIndex: mi,
				BeforeBytes: uint32(len(rawA)),
				AfterBytes:  uint32(len(rawB)),
			})
		}
		common := len(rawA)
		if len(rawB) < common {
			common = len(rawB)
		}
		const maxGap = 8
		pos := 0
		for pos < common {
			for pos+4096 <= common && bytes.Equal(rawA[pos:pos+4096], rawB[pos:pos+4096]) {
				pos += 4096
			}
			for pos < common && rawA[pos] == rawB[pos] {
				pos++
			}
			if pos >= common {
				break
			}
			start := pos
			lastDiff := pos
			same := 0
			for pos < common {
				if rawA[pos] == rawB[pos] {
					same++
					if same > maxGap {
						pos++
						break
					}
				} else {
					lastDiff = pos
					same = 0
				}
				pos++
			}
			end := lastDiff + 1
			if end > start {
				diff.MemoryRuns = append(diff.MemoryRuns, MemoryRunDiff{
					MemoryIndex: mi,
					Offset:      uint32(start),
					Before:      append([]byte(nil), rawA[start:end]...),
					After:       append([]byte(nil), rawB[start:end]...),
				})
			}
		}
		if len(rawA) != len(rawB) {
			var bef, aft []byte
			if len(rawA) > common {
				bef = append([]byte(nil), rawA[common:]...)
			}
			if len(rawB) > common {
				aft = append([]byte(nil), rawB[common:]...)
			}
			diff.MemoryRuns = append(diff.MemoryRuns, MemoryRunDiff{
				MemoryIndex: mi,
				Offset:      uint32(common),
				Before:      bef,
				After:       aft,
			})
		}
	}
	maxG := len(a.globals)
	if len(b.globals) < maxG {
		maxG = len(b.globals)
	}
	for i := 0; i < maxG; i++ {
		ga, gb := a.globals[i], b.globals[i]
		if ga.raw == gb.raw && ga.typ == gb.typ {
			continue
		}
		diff.Globals = append(diff.Globals, GlobalDiff{
			Index:     i,
			Type:      ga.typ,
			Before:    binary.LittleEndian.Uint64(ga.raw[:8]),
			After:     binary.LittleEndian.Uint64(gb.raw[:8]),
			BeforeRaw: ga.raw,
			AfterRaw:  gb.raw,
		})
	}
	if len(a.tables) == len(b.tables) {
		for ti := range a.tables {
			ta, tb := a.tables[ti], b.tables[ti]
			td := TableDiff{TableIndex: ta.index, BeforeSize: ta.size, AfterSize: tb.size}
			maxEntries := ta.size
			if tb.size > maxEntries {
				maxEntries = tb.size
			}
			for ei := uint32(0); ei < maxEntries; ei++ {
				if ta.isFunc && tb.isFunc {
					fa, fb := int32(-1), int32(-1)
					if int(ei) < len(ta.funcIdxs) {
						fa = ta.funcIdxs[ei]
					}
					if int(ei) < len(tb.funcIdxs) {
						fb = tb.funcIdxs[ei]
					}
					if fa != fb {
						td.Entries = append(td.Entries, TableEntryDiff{
							TableIndex: ta.index, EntryIndex: ei, IsFunc: true, BeforeFunc: fa, AfterFunc: fb,
						})
					}
				} else if ta.stride > 0 && ta.stride == tb.stride {
					var ra, rb []byte
					off := int(ei) * ta.stride
					if off+ta.stride <= len(ta.raw) {
						ra = ta.raw[off : off+ta.stride]
					}
					if off+tb.stride <= len(tb.raw) {
						rb = tb.raw[off : off+tb.stride]
					}
					if !bytes.Equal(ra, rb) {
						td.Entries = append(td.Entries, TableEntryDiff{
							TableIndex: ta.index, EntryIndex: ei, IsFunc: false,
							BeforeRaw: append([]byte(nil), ra...), AfterRaw: append([]byte(nil), rb...),
						})
					}
				}
			}
			if td.BeforeSize != td.AfterSize || len(td.Entries) > 0 {
				diff.Tables = append(diff.Tables, td)
			}
		}
	}
	if len(a.passiveData) == len(b.passiveData) {
		for i, off := 0, 0; off+wruntime.PassiveDataDescBytes <= len(a.passiveData); i, off = i+1, off+wruntime.PassiveDataDescBytes {
			if binary.LittleEndian.Uint32(a.passiveData[off+8:off+12]) != binary.LittleEndian.Uint32(b.passiveData[off+8:off+12]) {
				diff.Passive.DataSegments = append(diff.Passive.DataSegments, i)
			}
		}
	}
	if len(a.passiveElemLens) == len(b.passiveElemLens) {
		for i := range a.passiveElemLens {
			if a.passiveElemLens[i] != b.passiveElemLens[i] {
				diff.Passive.ElemSegments = append(diff.Passive.ElemSegments, i)
			}
		}
	}
	return diff, nil
}

// CompareSnapshotFiles compares two portable .wags files on disk without
// needing the original .wasm binary.
func CompareSnapshotFiles(pathA, pathB string) (*StateDiff, error) {
	dataA, err := os.ReadFile(pathA)
	if err != nil {
		return nil, fmt.Errorf("wago: read %s: %w", pathA, err)
	}
	dataB, err := os.ReadFile(pathB)
	if err != nil {
		return nil, fmt.Errorf("wago: read %s: %w", pathB, err)
	}
	return CompareSnapshotBytes(dataA, dataB)
}
