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
	"unsafe"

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
	c               *Compiled
	rt              *Runtime
	imports         resolvedImports
	rawImports      *Imports
	syncMode        bool
	memories        []snapshotMemory
	globals         []snapshotGlobal
	tables          []snapshotTable
	passiveData     []byte
	passiveElemLens []uint32

	mu          sync.RWMutex
	closed      atomic.Bool
	parentID    StateID
	stateIDOnce sync.Once
	stateID     [32]byte
	stateIDErr  error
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

	// 2. Capture globals (local and imported values for mutable state restoration),
	// translating funcref descriptors into portable function indices.
	snap.globals, err = in.captureSnapshotGlobals()
	if err != nil {
		cleanupMemories()
		return nil, err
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

	// 4. Capture passive data-segment lengths (data.drop state) and passive
	// element-segment lengths (elem.drop state) without retaining raw pointers.
	snap.passiveData = in.capturePassiveDataDesc()
	snap.passiveElemLens = in.capturePassiveElemLens()

	// Retain compiled code ownership for the lifetime of the snapshot.
	if err := in.c.retainCodeRef(); err != nil {
		cleanupMemories()
		return nil, fmt.Errorf("wago: snapshot retain compiled code: %w", err)
	}
	if digest, derr := snap.stateDigest(); derr == nil {
		in.cleanSnapStateID = digest
		in.cleanSnapValid.Store(true)
	}
	return snap, nil
}

func (in *Instance) lookupSnapshotFuncRefIndex(descriptor uint64) (int32, bool) {
	if descriptor == 0 {
		return -1, true
	}
	functionCount := in.c.NumImports + len(in.c.Funcs)
	for fi := 0; fi < functionCount; fi++ {
		off := (fi + 1) * wruntime.FuncRefDescBytes
		if off+wruntime.FuncRefDescBytes > len(in.funcRefDescs) {
			break
		}
		if binary.LittleEndian.Uint64(in.funcRefDescs[off+wruntime.TableEntryRefSlotOffset:]) == descriptor ||
			uint64(uintptr(unsafe.Pointer(&in.funcRefDescs[off]))) == descriptor {
			return int32(fi), true
		}
	}
	return -1, false
}

func (in *Instance) captureSnapshotGlobals() ([]snapshotGlobal, error) {
	if len(in.globalCells) == 0 {
		return nil, nil
	}
	out := make([]snapshotGlobal, len(in.globalCells))
	for i, g := range in.globalCells {
		if g == nil || len(g.cell) == 0 {
			continue
		}
		if g.Type == ValFuncRef {
			if len(g.cell) < 8 {
				return nil, fmt.Errorf("wago: snapshot global %d funcref cell truncated", i)
			}
			desc := binary.LittleEndian.Uint64(g.cell[:8])
			fi, ok := in.lookupSnapshotFuncRefIndex(desc)
			if !ok {
				if g.Mutable {
					return nil, fmt.Errorf("wago: snapshot global %d references external funcref: %w", i, ErrUnsupported)
				}
				fi = -1
			}
			sg := snapshotGlobal{
				typ:     g.Type,
				mutable: g.Mutable,
				size:    8,
			}
			binary.LittleEndian.PutUint64(sg.raw[:8], uint64(int64(fi)))
			out[i] = sg
			continue
		}
		n := len(g.cell)
		if n > len(out[i].raw) {
			n = len(out[i].raw)
		}
		sg := snapshotGlobal{
			typ:     g.Type,
			mutable: g.Mutable,
			size:    n,
		}
		copy(sg.raw[:n], g.cell[:n])
		out[i] = sg
	}
	return out, nil
}

func (in *Instance) capturePassiveDataDesc() []byte {
	if len(in.passiveDataDesc) == 0 {
		return nil
	}
	out := make([]byte, len(in.passiveDataDesc))
	for off := 0; off+wruntime.PassiveDataDescBytes <= len(in.passiveDataDesc); off += wruntime.PassiveDataDescBytes {
		copy(out[off+8:off+12], in.passiveDataDesc[off+8:off+12])
	}
	return out
}

func (in *Instance) capturePassiveElemLens() []uint32 {
	if !passiveElementsForImage || len(in.c.passiveElems) == 0 || in.jm == nil {
		return nil
	}
	base := in.jm.PassiveElemPtr()
	if base == 0 {
		return nil
	}
	lens := make([]uint32, len(in.c.passiveElems))
	for i := range in.c.passiveElems {
		desc := unsafe.Slice((*byte)(offHeapPtr(base+uintptr(i*wruntime.PassiveElemDescBytes))), wruntime.PassiveElemDescBytes)
		lens[i] = binary.LittleEndian.Uint32(desc[8:12])
	}
	return lens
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

	var iopts InstantiateOptions
	var runtimeReservation *runtimeInstanceReservation
	if rt != nil {
		_, operation, err := rt.beginOperationGeneration("Fork", false)
		if err != nil {
			return nil, fmt.Errorf("wago: fork: %w", err)
		}
		defer operation.end()
		if !standaloneBareImage {
			runtimeReservation, err = rt.reserveRuntimeInstance(&Module{c: compiled, rt: rt}, InstantiateDirect)
			if err != nil {
				return nil, fmt.Errorf("wago: fork: %w", err)
			}
			defer func() {
				if runtimeReservation != nil && !runtimeReservation.registered.Load() {
					runtimeReservation.release()
				}
			}()
		}
		if cfg := rt.Config(); cfg != nil {
			iopts = cfg.instanceExecutionOptions(cfg.independentInstances)
		}
		iopts.runtime = rt
		iopts.store = rt.references()
		iopts.origin = InstantiateDirect
		iopts.operationReservation = operation.reservation
		iopts.runtimeReservation = runtimeReservation
	}
	iopts.Imports = rawImports
	iopts.resolvedImports = baseImports
	iopts.ownedImports = baseImports != nil
	iopts.forceSyncHost = syncMode || (rt != nil && rt.callerResolverActive.Load())
	iopts.skipStart = true
	if len(opts) > 0 {
		cfg := applyInstantiateOptions(opts)
		if cfg.importErr != nil {
			return nil, fmt.Errorf("wago: fork: %w", cfg.importErr)
		}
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
		if cfg.nativeStackBytes != 0 {
			iopts.nativeStackBytes = cfg.nativeStackBytes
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
	if !standaloneStopsBeforeInstance && rt != nil && rt.isClosed() {
		return nil, joinPrimary(fmt.Errorf("wago: fork: runtime closed during instantiation"), inst.Close())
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
		if sg.typ == ValFuncRef {
			if sg.size < 8 || len(g.cell) < 8 {
				return fmt.Errorf("wago: restore global %d funcref truncated", i)
			}
			fi := int64(binary.LittleEndian.Uint64(sg.raw[:8]))
			var desc uint64
			if fi >= 0 {
				off := (int(fi) + 1) * wruntime.FuncRefDescBytes
				if off < wruntime.FuncRefDescBytes || off+wruntime.FuncRefDescBytes > len(in.funcRefDescs) {
					return fmt.Errorf("wago: restore global %d funcref %d out of range", i, fi)
				}
				desc = binary.LittleEndian.Uint64(in.funcRefDescs[off+wruntime.TableEntryRefSlotOffset:])
				if desc == 0 {
					desc = uint64(uintptr(unsafe.Pointer(&in.funcRefDescs[off])))
				}
			}
			binary.LittleEndian.PutUint64(g.cell[:8], desc)
			continue
		}
		copy(g.cell[:sg.size], sg.raw[:sg.size])
	}

	// 3. Restore tables.
	for _, st := range s.tables {
		if st.index < 0 || st.index >= in.c.tableCount() {
			return fmt.Errorf("wago: restore table %d out of range", st.index)
		}
		expectedStride := in.c.tableEntryBytes(st.index)
		if st.stride <= 0 || st.stride != expectedStride {
			return fmt.Errorf("wago: restore table %d invalid stride %d (want %d)", st.index, st.stride, expectedStride)
		}
		if st.isFunc != (in.c.tableElementType(st.index) == ValFuncRef) {
			return fmt.Errorf("wago: restore table %d element type mismatch", st.index)
		}
		desc := in.tableDescriptor(st.index)
		if len(desc) < 8 {
			return fmt.Errorf("wago: restore table %d descriptor invalid", st.index)
		}
		maxCap := (len(desc) - 8) / st.stride
		if uint64(st.size) > uint64(maxCap) {
			return fmt.Errorf("wago: restore table %d size %d exceeds capacity %d", st.index, st.size, maxCap)
		}
		if st.isFunc {
			if len(st.funcIdxs) != int(st.size) {
				return fmt.Errorf("wago: restore table %d funcref count %d does not match size %d", st.index, len(st.funcIdxs), st.size)
			}
		} else if len(st.raw) != int(st.size)*st.stride {
			return fmt.Errorf("wago: restore table %d raw bytes %d does not match size %d*stride %d", st.index, len(st.raw), st.size, st.stride)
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

	// 4. Restore passive data lengths (data.drop state), preserving target pointers.
	if len(s.passiveData) > 0 {
		if len(in.passiveDataDesc) != len(s.passiveData) {
			return fmt.Errorf("wago: restore passive data descriptor length mismatch")
		}
		for i, off := 0, 0; off+wruntime.PassiveDataDescBytes <= len(s.passiveData); i, off = i+1, off+wruntime.PassiveDataDescBytes {
			segLen := binary.LittleEndian.Uint32(s.passiveData[off+8 : off+12])
			if i < len(in.c.PassiveData) && segLen != 0 && int(segLen) != len(in.c.PassiveData[i].Bytes) {
				return fmt.Errorf("wago: restore passive data %d length %d invalid", i, segLen)
			}
			binary.LittleEndian.PutUint32(in.passiveDataDesc[off+8:off+12], segLen)
		}
	}

	// 5. Restore passive element segment lengths (elem.drop state), preserving target pointers.
	if len(s.passiveElemLens) > 0 {
		if !passiveElementsForImage || len(in.c.passiveElems) != len(s.passiveElemLens) || in.jm == nil || in.jm.PassiveElemPtr() == 0 {
			return fmt.Errorf("wago: restore passive elem descriptor mismatch")
		}
		base := in.jm.PassiveElemPtr()
		for i, elemLen := range s.passiveElemLens {
			if elemLen != 0 && int(elemLen) != len(in.c.passiveElems[i].Values) {
				return fmt.Errorf("wago: restore passive elem %d length %d invalid", i, elemLen)
			}
			desc := unsafe.Slice((*byte)(offHeapPtr(base+uintptr(i*wruntime.PassiveElemDescBytes))), wruntime.PassiveElemDescBytes)
			binary.LittleEndian.PutUint32(desc[8:12], elemLen)
		}
	}

	// 5. Clear any residual trap state.
	if len(in.trap) >= 4 {
		binary.LittleEndian.PutUint32(in.trap[0:4], 0)
	}
	in.dirtyTrackValid = false
	if digest, derr := s.stateDigest(); derr == nil {
		in.cleanSnapStateID = digest
		in.cleanSnapValid.Store(true)
	}
	return nil
}
