// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

// SnapshotStats describes the captured state of an InstanceSnapshot.
type SnapshotStats struct {
	MemoryCount      int
	TotalMemoryBytes uint64
	GlobalCount      int
	TableCount       int
	CoWBacked        bool
}

type snapshotMemory struct {
	backing  *wruntime.CoWMemoryBacking
	curBytes int
	maxPages uint32
}

type snapshotGlobal struct {
	typ     ValType
	mutable bool
	size    int
	raw     [16]byte
}

type snapshotTable struct {
	index    int
	size     uint32
	stride   int
	isFunc   bool
	raw      []byte  // for non-funcref tables
	funcIdxs []int32 // for funcref tables: -1 = null, >=0 = local/import function index
}

// InstanceSnapshot is an immutable, Copy-on-Write snapshot of a quiescent
// WebAssembly Instance's state (linear memories, mutable globals, tables, and
// passive data-segment state).
//
// Call Fork to spawn arbitrarily many isolated child instances sharing physical
// memory pages via kernel Copy-on-Write (memfd MAP_PRIVATE on Linux, unlinked
// file MAP_PRIVATE on macOS, byte-slice fallback elsewhere), or call
// Instance.Restore to reset an existing warm instance in place.
//
// Fork is safe for concurrent use by multiple goroutines. Call Close when the
// snapshot is no longer needed; already-forked instances remain valid.
type InstanceSnapshot struct {
	c           *Compiled
	rt          *Runtime
	imports     resolvedImports
	rawImports  *Imports
	syncMode    bool
	memories    []snapshotMemory
	globals     []snapshotGlobal
	tables      []snapshotTable
	passiveData []byte

	mu     sync.RWMutex
	closed atomic.Bool
}

// Snapshot captures an immutable, Copy-on-Write snapshot of a quiescent
// Instance. The caller must not have an active invocation on in; Snapshot
// acquires the instance's invocation gate for the duration of the capture.
func (in *Instance) Snapshot() (*InstanceSnapshot, error) {
	if in == nil {
		return nil, fmt.Errorf("wago: snapshot nil instance")
	}
	if err := in.beginInvocation(); err != nil {
		return nil, fmt.Errorf("wago: snapshot: %w", err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return nil, fmt.Errorf("wago: snapshot: %w", err)
	}
	defer state.unlockInvocation()

	if err := in.ensureMaterialized(); err != nil {
		return nil, fmt.Errorf("wago: snapshot materialize: %w", err)
	}
	if in.gc != nil {
		return nil, fmt.Errorf("wago: snapshot of WasmGC instances is not yet supported: %w", ErrUnsupported)
	}

	memCount := in.c.memoryCount()
	if memCount > 0 {
		if !in.ownsMem {
			return nil, fmt.Errorf("wago: snapshot requires instance-owned primary linear memory: %w", ErrUnsupported)
		}
		if in.c.memoryDef(0).Shared {
			return nil, fmt.Errorf("wago: snapshot of shared memory is unsupported: %w", ErrUnsupported)
		}
		if in.c.memoryDef(0).Addr64 {
			return nil, fmt.Errorf("wago: snapshot of memory64 is not yet supported: %w", ErrUnsupported)
		}
	}

	snap := &InstanceSnapshot{
		c:        in.c,
		rt:       in.rt,
		imports:  cloneResolvedImports(in.imports),
		syncMode: in.syncMode,
	}

	cleanupMemories := func() {
		for _, m := range snap.memories {
			if m.backing != nil {
				_ = m.backing.Close()
			}
		}
		snap.memories = nil
	}

	// 1. Capture linear memories into kernel CoW backings.
	if memCount > 0 {
		snap.memories = make([]snapshotMemory, memCount)
		for i := 0; i < memCount; i++ {
			var jm *wruntime.JobMemory
			if i == 0 {
				jm = in.jm
			} else if in.memoryDir != nil && i < len(in.memoryDir.memories) && in.memoryDir.memories[i] != nil {
				if !in.memoryDir.owns[i] {
					cleanupMemories()
					return nil, fmt.Errorf("wago: snapshot requires instance-owned memory %d: %w", i, ErrUnsupported)
				}
				if in.c.memoryDef(i).Shared {
					cleanupMemories()
					return nil, fmt.Errorf("wago: snapshot of shared memory %d is unsupported: %w", i, ErrUnsupported)
				}
				jm = in.memoryDir.memories[i].jobMemory()
			}
			if jm == nil {
				cleanupMemories()
				return nil, fmt.Errorf("wago: snapshot memory %d has nil backing", i)
			}
			bytes, err := jm.HostBytesChecked()
			if err != nil {
				cleanupMemories()
				return nil, fmt.Errorf("wago: snapshot memory %d host bytes: %w", i, err)
			}
			backing, err := wruntime.NewCoWMemoryBacking(bytes, jm.MaxPages())
			if err != nil {
				cleanupMemories()
				return nil, fmt.Errorf("wago: snapshot memory %d CoW backing: %w", i, err)
			}
			snap.memories[i] = snapshotMemory{
				backing:  backing,
				curBytes: len(bytes),
				maxPages: jm.MaxPages(),
			}
		}
	}

	// 2. Capture globals (local and imported values for mutable state restoration).
	if len(in.globalCells) > 0 {
		snap.globals = make([]snapshotGlobal, len(in.globalCells))
		for i, g := range in.globalCells {
			if g == nil || len(g.cell) == 0 {
				continue
			}
			n := len(g.cell)
			if n > len(snap.globals[i].raw) {
				n = len(snap.globals[i].raw)
			}
			sg := snapshotGlobal{
				typ:     g.Type,
				mutable: g.Mutable,
				size:    n,
			}
			copy(sg.raw[:n], g.cell[:n])
			snap.globals[i] = sg
		}
	}

	// 3. Capture local tables (mapping funcref descriptors to portable function indices).
	tableCount := in.c.tableCount()
	if tableCount > 0 && in.tableDescPtr != 0 {
		snap.tables = make([]snapshotTable, 0, tableCount)
		functionCount := in.c.NumImports + len(in.c.Funcs)
		for ti := 0; ti < tableCount; ti++ {
			desc := in.tableDescriptor(ti)
			if len(desc) < 8 {
				continue
			}
			size := binary.LittleEndian.Uint32(desc[0:4])
			stride := in.c.tableEntryBytes(ti)
			if stride <= 0 {
				continue
			}
			st := snapshotTable{
				index:  ti,
				size:   size,
				stride: stride,
				isFunc: in.c.tableElementType(ti) == ValFuncRef,
			}
			if st.isFunc {
				st.funcIdxs = make([]int32, size)
				for entry := uint32(0); entry < size; entry++ {
					off := 8 + int(entry)*stride + wruntime.TableEntryRefSlotOffset
					if off+8 > len(desc) {
						cleanupMemories()
						return nil, fmt.Errorf("wago: snapshot table %d truncated at entry %d", ti, entry)
					}
					identity := binary.LittleEndian.Uint64(desc[off:])
					if identity == 0 {
						st.funcIdxs[entry] = -1
						continue
					}
					found := int32(-1)
					for fi := 0; fi < functionCount; fi++ {
						expectedOff := (fi+1)*wruntime.FuncRefDescBytes + wruntime.TableEntryRefSlotOffset
						if expectedOff+8 > len(in.funcRefDescs) {
							break
						}
						if binary.LittleEndian.Uint64(in.funcRefDescs[expectedOff:]) == identity {
							found = int32(fi)
							break
						}
					}
					if found < 0 {
						cleanupMemories()
						return nil, fmt.Errorf("wago: snapshot table %d entry %d references external funcref: %w", ti, entry, ErrUnsupported)
					}
					st.funcIdxs[entry] = found
				}
			} else {
				dataBytes := int(size) * stride
				if 8+dataBytes > len(desc) {
					cleanupMemories()
					return nil, fmt.Errorf("wago: snapshot table %d truncated", ti)
				}
				st.raw = make([]byte, dataBytes)
				copy(st.raw, desc[8:8+dataBytes])
			}
			snap.tables = append(snap.tables, st)
		}
	}

	// 4. Capture passive data-segment descriptors (data.drop state).
	if len(in.passiveDataDesc) > 0 {
		snap.passiveData = make([]byte, len(in.passiveDataDesc))
		copy(snap.passiveData, in.passiveDataDesc)
	}

	// Retain compiled code ownership for the lifetime of the snapshot.
	if err := in.c.retainCodeRef(); err != nil {
		cleanupMemories()
		return nil, fmt.Errorf("wago: snapshot retain compiled code: %w", err)
	}
	return snap, nil
}

func cloneResolvedImports(src resolvedImports) resolvedImports {
	if len(src) == 0 {
		return nil
	}
	dst := make(resolvedImports, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// Stats returns summary metadata about the snapshot, including whether OS-level
// Copy-on-Write backing is active.
func (s *InstanceSnapshot) Stats() SnapshotStats {
	if s == nil {
		return SnapshotStats{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var st SnapshotStats
	st.MemoryCount = len(s.memories)
	st.GlobalCount = len(s.globals)
	st.TableCount = len(s.tables)
	cow := len(s.memories) > 0
	for _, m := range s.memories {
		st.TotalMemoryBytes += uint64(m.curBytes)
		if m.backing == nil || !m.backing.CoWBacked() {
			cow = false
		}
	}
	st.CoWBacked = cow
	return st
}

// Close releases the snapshot's OS Copy-on-Write backings and compiled-code
// reference. Already-forked instances remain valid and independent.
func (s *InstanceSnapshot) Close() error {
	if s == nil {
		return nil
	}
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for i := range s.memories {
		if s.memories[i].backing != nil {
			errs = append(errs, s.memories[i].backing.Close())
			s.memories[i].backing = nil
		}
	}
	if s.c != nil {
		s.c.releaseCode()
		s.c = nil
	}
	return errors.Join(errs...)
}

// Fork creates a new, completely isolated Instance initialized from this
// snapshot via Copy-on-Write without re-running the module's start function.
// Fork is safe for concurrent use by multiple goroutines.
func (s *InstanceSnapshot) Fork(ctx context.Context, opts ...InstantiateOption) (*Instance, error) {
	if s == nil {
		return nil, fmt.Errorf("wago: fork nil snapshot")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	s.mu.RLock()
	if s.closed.Load() || s.c == nil {
		s.mu.RUnlock()
		return nil, fmt.Errorf("wago: fork closed snapshot")
	}
	compiled := s.c
	rt := s.rt
	baseImports := cloneResolvedImports(s.imports)
	rawImports := s.rawImports
	syncMode := s.syncMode
	s.mu.RUnlock()

	iopts := InstantiateOptions{
		Imports:         rawImports,
		resolvedImports: baseImports,
		ownedImports:    baseImports != nil,
		forceSyncHost:   syncMode,
		skipStart:       true,
	}
	if len(opts) > 0 {
		cfg := applyInstantiateOptions(opts)
		if cfg.imports != nil {
			iopts.Imports = cfg.imports
			iopts.resolvedImports = nil
			iopts.ownedImports = false
		}
		if cfg.forceSyncHost {
			iopts.forceSyncHost = true
		}
		if cfg.invokeCacheSlots != 0 {
			iopts.InvokeCacheSlots = cfg.invokeCacheSlots
		}
	}
	if rt != nil {
		iopts.runtime = rt
		if cfg := rt.Config(); cfg != nil {
			iopts.independentInstances = cfg.independentInstances
			iopts.hasExecutionPolicy = true
		}
	}

	inst, err := Instantiate(compiled, iopts)
	if err != nil {
		return nil, fmt.Errorf("wago: fork instantiate: %w", err)
	}
	if err := inst.Restore(s); err != nil {
		_ = inst.Close()
		return nil, fmt.Errorf("wago: fork hydrate: %w", err)
	}
	return inst, nil
}

// Restore resets a quiescent Instance in place to the exact state captured in s,
// reusing its Engine, Arena, and virtual guard-page reservation.
//
// In CoW mode, any pages dirtied since the last Restore are discarded by the
// kernel via MAP_PRIVATE|MAP_FIXED and re-shared with s in a single syscall.
func (in *Instance) Restore(s *InstanceSnapshot) error {
	if in == nil {
		return fmt.Errorf("wago: restore nil instance")
	}
	if s == nil {
		return fmt.Errorf("wago: restore nil snapshot")
	}
	if err := in.beginInvocation(); err != nil {
		return fmt.Errorf("wago: restore: %w", err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return fmt.Errorf("wago: restore: %w", err)
	}
	defer state.unlockInvocation()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() || s.c == nil {
		return fmt.Errorf("wago: restore from closed snapshot")
	}
	if in.c != s.c && in.c != s.c.executionView() {
		return fmt.Errorf("wago: restore snapshot compiled module mismatch")
	}
	if err := in.ensureMaterialized(); err != nil {
		return fmt.Errorf("wago: restore materialize: %w", err)
	}

	// 1. Restore linear memories via kernel CoW MAP_PRIVATE|MAP_FIXED (or fallback copy).
	for i, sm := range s.memories {
		var jm *wruntime.JobMemory
		if i == 0 {
			jm = in.jm
		} else if in.memoryDir != nil && i < len(in.memoryDir.memories) && in.memoryDir.memories[i] != nil {
			jm = in.memoryDir.memories[i].jobMemory()
		}
		if jm == nil {
			return fmt.Errorf("wago: restore memory %d missing", i)
		}
		if err := jm.ApplyCoWBacking(sm.backing); err != nil {
			return fmt.Errorf("wago: restore memory %d: %w", i, err)
		}
		if i == 0 && in.guardCommitPages != 0 {
			in.guardCommitPages = jm.CurrentPages() + 1
		}
	}

	// 2. Restore mutable globals.
	if len(s.globals) != len(in.globalCells) {
		return fmt.Errorf("wago: restore global count mismatch (%d vs %d)", len(s.globals), len(in.globalCells))
	}
	for i, sg := range s.globals {
		g := in.globalCells[i]
		if g == nil || !sg.mutable || sg.size == 0 || len(g.cell) < sg.size {
			continue
		}
		copy(g.cell[:sg.size], sg.raw[:sg.size])
	}

	// 3. Restore tables.
	for _, st := range s.tables {
		desc := in.tableDescriptor(st.index)
		if len(desc) < 8 {
			return fmt.Errorf("wago: restore table %d descriptor invalid", st.index)
		}
		maxCap := (len(desc) - 8) / st.stride
		if int(st.size) > maxCap {
			return fmt.Errorf("wago: restore table %d size %d exceeds capacity %d", st.index, st.size, maxCap)
		}
		oldSize := binary.LittleEndian.Uint32(desc[0:4])
		binary.LittleEndian.PutUint32(desc[0:4], st.size)
		if st.isFunc {
			for entry := uint32(0); entry < st.size; entry++ {
				dstOff := 8 + int(entry)*st.stride
				fi := st.funcIdxs[entry]
				if fi < 0 {
					clear(desc[dstOff : dstOff+st.stride])
					continue
				}
				srcOff := (int(fi) + 1) * wruntime.FuncRefDescBytes
				copyLen := st.stride
				if copyLen > wruntime.FuncRefDescBytes {
					copyLen = wruntime.FuncRefDescBytes
				}
				if srcOff+copyLen > len(in.funcRefDescs) {
					return fmt.Errorf("wago: restore table %d entry %d funcref %d out of range", st.index, entry, fi)
				}
				copy(desc[dstOff:dstOff+copyLen], in.funcRefDescs[srcOff:srcOff+copyLen])
			}
		} else if len(st.raw) > 0 {
			copy(desc[8:8+len(st.raw)], st.raw)
		}
		if oldSize > st.size {
			clearStart := 8 + int(st.size)*st.stride
			clearEnd := 8 + int(oldSize)*st.stride
			if clearEnd > len(desc) {
				clearEnd = len(desc)
			}
			if clearStart < clearEnd {
				clear(desc[clearStart:clearEnd])
			}
		}
	}

	// 4. Restore passive data descriptors (data.drop state).
	if len(s.passiveData) > 0 {
		if len(in.passiveDataDesc) != len(s.passiveData) {
			return fmt.Errorf("wago: restore passive data descriptor length mismatch")
		}
		copy(in.passiveDataDesc, s.passiveData)
	}

	// 5. Clear any residual trap state.
	if len(in.trap) >= 4 {
		binary.LittleEndian.PutUint32(in.trap[0:4], 0)
	}
	return nil
}
