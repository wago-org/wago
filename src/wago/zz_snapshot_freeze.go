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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

// EnableDirtyTracking activates hardware write-protection dirty-page tracking
// on the instance's linear memories (requires guard-page bounds mode).
// Guest reads run at full native speed; the first write to any tracked host
// page faults once into guardSigHandler, recording the page bit and upgrading
// that single page to RW.
func (in *Instance) EnableDirtyTracking() error {
	if in == nil {
		return fmt.Errorf("wago: enable dirty tracking on nil instance")
	}
	if err := in.beginInvocation(); err != nil {
		return fmt.Errorf("wago: enable dirty tracking: %w", err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return fmt.Errorf("wago: enable dirty tracking: %w", err)
	}
	defer state.unlockInvocation()
	if err := in.ensureMaterialized(); err != nil {
		return err
	}
	memCount := in.c.memoryCount()
	for i := 0; i < memCount; i++ {
		jm := in.memoryJobMemory(i)
		if jm == nil {
			continue
		}
		if err := jm.EnableDirtyTracking(); err != nil {
			return err
		}
	}
	return nil
}

// DisableDirtyTracking turns off hardware dirty-page tracking and restores RW
// permissions on all tracked linear-memory pages.
func (in *Instance) DisableDirtyTracking() error {
	if in == nil {
		return nil
	}
	if err := in.beginInvocation(); err != nil {
		return err
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return err
	}
	defer state.unlockInvocation()
	if err := in.ensureMaterialized(); err != nil {
		return err
	}
	var errs []error
	memCount := in.c.memoryCount()
	for i := 0; i < memCount; i++ {
		if jm := in.memoryJobMemory(i); jm != nil {
			errs = append(errs, jm.DisableDirtyTracking())
		}
	}
	return errors.Join(errs...)
}

// DirtyPages returns the sorted list of host page indices modified on primary
// linear memory since EnableDirtyTracking (or ClearDirtyPages), along with the
// host page size in bytes and whether hardware dirty tracking was active.
func (in *Instance) DirtyPages() (pages []uint32, pageSize int, tracked bool) {
	if in == nil || in.jm == nil {
		return nil, 0, false
	}
	return in.jm.DirtyPages()
}

// ClearDirtyPages re-arms write protection only on pages that were dirtied and
// clears the hardware dirty-page bitmap.
func (in *Instance) ClearDirtyPages() error {
	if in == nil {
		return nil
	}
	if err := in.beginInvocation(); err != nil {
		return err
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return err
	}
	defer state.unlockInvocation()
	var errs []error
	memCount := in.c.memoryCount()
	for i := 0; i < memCount; i++ {
		if jm := in.memoryJobMemory(i); jm != nil {
			errs = append(errs, jm.ClearDirtyPages())
		}
	}
	return errors.Join(errs...)
}

func (in *Instance) memoryJobMemory(index int) *wruntime.JobMemory {
	if index == 0 {
		return in.jm
	}
	if in.memoryDir != nil && index < len(in.memoryDir.memories) && in.memoryDir.memories[index] != nil {
		return in.memoryDir.memories[index].jobMemory()
	}
	return nil
}

// DirtyPage holds one modified page at a byte offset within a linear memory.
type DirtyPage struct {
	Offset uint32
	Data   []byte
}

type deltaMemory struct {
	curBytes uint32
	maxPages uint32
	pageSize uint32
	pages    []DirtyPage
}

// SnapshotDelta is a compact, incremental state diff relative to a base
// InstanceSnapshot. When hardware dirty-page tracking is active, Diff captures
// ONLY the host pages written by the guest (O(dirty) instead of O(heap)),
// enabling kilobyte-sized checkpoints, branching, and time-travel rewind.
type SnapshotDelta struct {
	memories    []deltaMemory
	globals     []snapshotGlobal
	tables      []snapshotTable
	passiveData []byte
	hwTracked   bool
}

// DeltaStats summarizes the size and dirty-page count of a SnapshotDelta.
type DeltaStats struct {
	DirtyPageCount  int
	DirtyBytes      uint64
	HardwareTracked bool
}

// Stats returns summary metrics for d.
func (d *SnapshotDelta) Stats() DeltaStats {
	if d == nil {
		return DeltaStats{}
	}
	var st DeltaStats
	st.HardwareTracked = d.hwTracked
	for _, m := range d.memories {
		st.DirtyPageCount += len(m.pages)
		for _, p := range m.pages {
			st.DirtyBytes += uint64(len(p.Data))
		}
	}
	return st
}

// Diff captures an incremental SnapshotDelta of in relative to base snapshot s.
// If hardware dirty-page tracking is enabled on in, only the hardware-recorded
// dirty pages are copied; otherwise pages are diffed against s.
func (s *InstanceSnapshot) Diff(in *Instance) (*SnapshotDelta, error) {
	if s == nil || in == nil {
		return nil, fmt.Errorf("wago: diff nil snapshot or instance")
	}
	if err := in.beginInvocation(); err != nil {
		return nil, fmt.Errorf("wago: diff: %w", err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(context.Background(), 0)
	if err != nil {
		return nil, fmt.Errorf("wago: diff: %w", err)
	}
	defer state.unlockInvocation()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() || s.c == nil {
		return nil, fmt.Errorf("wago: diff closed snapshot")
	}
	if in.c != s.c {
		return nil, fmt.Errorf("wago: diff compiled module mismatch")
	}
	if err := in.ensureMaterialized(); err != nil {
		return nil, err
	}

	delta := &SnapshotDelta{
		memories: make([]deltaMemory, len(s.memories)),
	}
	hwAll := len(s.memories) > 0

	for i, baseMem := range s.memories {
		jm := in.memoryJobMemory(i)
		if jm == nil {
			return nil, fmt.Errorf("wago: diff memory %d missing", i)
		}
		curSlice, err := jm.HostBytesChecked()
		if err != nil {
			return nil, fmt.Errorf("wago: diff memory %d: %w", i, err)
		}
		dm := deltaMemory{
			curBytes: uint32(len(curSlice)),
			maxPages: jm.MaxPages(),
		}
		if dirtyIdxs, ps, tracked := jm.DirtyPages(); tracked && ps > 0 {
			dm.pageSize = uint32(ps)
			dm.pages = make([]DirtyPage, 0, len(dirtyIdxs))
			for _, idx := range dirtyIdxs {
				off := int(idx) * ps
				if off >= len(curSlice) {
					continue
				}
				end := off + ps
				if end > len(curSlice) {
					end = len(curSlice)
				}
				buf := make([]byte, end-off)
				copy(buf, curSlice[off:end])
				dm.pages = append(dm.pages, DirtyPage{Offset: uint32(off), Data: buf})
			}
		} else {
			hwAll = false
			const diffPageSize = 4096
			dm.pageSize = diffPageSize
			baseBytes, err := baseMem.backing.ReadBytes()
			if err != nil {
				return nil, fmt.Errorf("wago: diff read base memory %d: %w", i, err)
			}
			for off := 0; off < len(curSlice); off += diffPageSize {
				end := off + diffPageSize
				if end > len(curSlice) {
					end = len(curSlice)
				}
				curPage := curSlice[off:end]
				if off+len(curPage) <= len(baseBytes) && bytes.Equal(curPage, baseBytes[off:off+len(curPage)]) {
					continue
				}
				buf := make([]byte, len(curPage))
				copy(buf, curPage)
				dm.pages = append(dm.pages, DirtyPage{Offset: uint32(off), Data: buf})
			}
		}
		delta.memories[i] = dm
	}
	delta.hwTracked = hwAll

	// Capture globals.
	if len(in.globalCells) > 0 {
		delta.globals = make([]snapshotGlobal, len(in.globalCells))
		for i, g := range in.globalCells {
			if g == nil || len(g.cell) == 0 {
				continue
			}
			n := len(g.cell)
			if n > len(delta.globals[i].raw) {
				n = len(delta.globals[i].raw)
			}
			sg := snapshotGlobal{typ: g.Type, mutable: g.Mutable, size: n}
			copy(sg.raw[:n], g.cell[:n])
			delta.globals[i] = sg
		}
	}

	// Capture tables.
	if len(s.tables) > 0 && in.tableDescPtr != 0 {
		functionCount := in.c.NumImports + len(in.c.Funcs)
		delta.tables = make([]snapshotTable, 0, len(s.tables))
		for _, baseTbl := range s.tables {
			desc := in.tableDescriptor(baseTbl.index)
			if len(desc) < 8 {
				continue
			}
			size := binary.LittleEndian.Uint32(desc[0:4])
			stride := baseTbl.stride
			st := snapshotTable{
				index:  baseTbl.index,
				size:   size,
				stride: stride,
				isFunc: baseTbl.isFunc,
			}
			if st.isFunc {
				st.funcIdxs = make([]int32, size)
				for entry := uint32(0); entry < size; entry++ {
					off := 8 + int(entry)*stride + wruntime.TableEntryRefSlotOffset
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
						return nil, fmt.Errorf("wago: diff table %d entry %d external funcref: %w", baseTbl.index, entry, ErrUnsupported)
					}
					st.funcIdxs[entry] = found
				}
			} else {
				dataBytes := int(size) * stride
				st.raw = make([]byte, dataBytes)
				copy(st.raw, desc[8:8+dataBytes])
			}
			delta.tables = append(delta.tables, st)
		}
	}

	// Capture passive data descriptors.
	if len(in.passiveDataDesc) > 0 {
		delta.passiveData = make([]byte, len(in.passiveDataDesc))
		copy(delta.passiveData, in.passiveDataDesc)
	}
	return delta, nil
}

// WithDelta produces a new, immutable CoW InstanceSnapshot by layering delta d
// on top of base snapshot s without mutating s.
func (s *InstanceSnapshot) WithDelta(d *SnapshotDelta) (*InstanceSnapshot, error) {
	if s == nil || d == nil {
		return nil, fmt.Errorf("wago: WithDelta nil snapshot or delta")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() || s.c == nil {
		return nil, fmt.Errorf("wago: WithDelta on closed snapshot")
	}
	if len(d.memories) != len(s.memories) {
		return nil, fmt.Errorf("wago: WithDelta memory count mismatch (%d vs %d)", len(d.memories), len(s.memories))
	}

	out := &InstanceSnapshot{
		c:        s.c,
		rt:       s.rt,
		imports:  cloneResolvedImports(s.imports),
		syncMode: s.syncMode,
		memories: make([]snapshotMemory, len(s.memories)),
	}
	cleanup := func() {
		for _, m := range out.memories {
			if m.backing != nil {
				_ = m.backing.Close()
			}
		}
	}

	for i, baseMem := range s.memories {
		dm := d.memories[i]
		baseBytes, err := baseMem.backing.ReadBytes()
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: WithDelta read base memory %d: %w", i, err)
		}
		merged := make([]byte, dm.curBytes)
		copy(merged, baseBytes)
		for _, pg := range dm.pages {
			end := int(pg.Offset) + len(pg.Data)
			if end > len(merged) {
				cleanup()
				return nil, fmt.Errorf("wago: WithDelta page offset %d+%d exceeds memory size %d", pg.Offset, len(pg.Data), len(merged))
			}
			copy(merged[pg.Offset:end], pg.Data)
		}
		backing, err := wruntime.NewCoWMemoryBacking(merged, dm.maxPages)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: WithDelta CoW backing %d: %w", i, err)
		}
		out.memories[i] = snapshotMemory{
			backing:  backing,
			curBytes: int(dm.curBytes),
			maxPages: dm.maxPages,
		}
	}

	if len(d.globals) > 0 {
		out.globals = append([]snapshotGlobal(nil), d.globals...)
	} else if len(s.globals) > 0 {
		out.globals = append([]snapshotGlobal(nil), s.globals...)
	}
	if len(d.tables) > 0 {
		out.tables = cloneSnapshotTables(d.tables)
	} else if len(s.tables) > 0 {
		out.tables = cloneSnapshotTables(s.tables)
	}
	if len(d.passiveData) > 0 {
		out.passiveData = append([]byte(nil), d.passiveData...)
	} else if len(s.passiveData) > 0 {
		out.passiveData = append([]byte(nil), s.passiveData...)
	}

	if err := out.c.retainCodeRef(); err != nil {
		cleanup()
		return nil, fmt.Errorf("wago: WithDelta retain code: %w", err)
	}
	return out, nil
}

func cloneSnapshotTables(src []snapshotTable) []snapshotTable {
	dst := make([]snapshotTable, len(src))
	for i, t := range src {
		dst[i] = t
		if len(t.raw) > 0 {
			dst[i].raw = append([]byte(nil), t.raw...)
		}
		if len(t.funcIdxs) > 0 {
			dst[i].funcIdxs = append([]int32(nil), t.funcIdxs...)
		}
	}
	return dst
}

// ============================================================================
// Portable Binary Freeze / Thaw (Sparse 4 KiB Zero-Page Elision + CRC32)
// ============================================================================

var (
	snapshotBinaryMagic = [4]byte{'W', 'A', 'G', 'S'}
	deltaBinaryMagic    = [4]byte{'W', 'A', 'G', 'D'}
)

const (
	snapshotBinaryVersion uint32 = 1
	freezeSparsePageSize  int    = 4096
)

func isAllZero(b []byte) bool {
	i := 0
	for ; i+64 <= len(b); i += 64 {
		v := binary.LittleEndian.Uint64(b[i:]) |
			binary.LittleEndian.Uint64(b[i+8:]) |
			binary.LittleEndian.Uint64(b[i+16:]) |
			binary.LittleEndian.Uint64(b[i+24:]) |
			binary.LittleEndian.Uint64(b[i+32:]) |
			binary.LittleEndian.Uint64(b[i+40:]) |
			binary.LittleEndian.Uint64(b[i+48:]) |
			binary.LittleEndian.Uint64(b[i+56:])
		if v != 0 {
			return false
		}
	}
	for ; i+8 <= len(b); i += 8 {
		if binary.LittleEndian.Uint64(b[i:]) != 0 {
			return false
		}
	}
	for ; i < len(b); i++ {
		if b[i] != 0 {
			return false
		}
	}
	return true
}

// MarshalBinary freezes an InstanceSnapshot into a compact, checksummed,
// portable byte slice with sparse 4 KiB zero-page elision. Suitable for
// hibernating idle sandboxes to disk/S3 (0 RAM) or live-migrating across hosts.
func (s *InstanceSnapshot) MarshalBinary() ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("wago: marshal nil snapshot")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() || s.c == nil {
		return nil, fmt.Errorf("wago: marshal closed snapshot")
	}

	var buf bytes.Buffer
	buf.Write(snapshotBinaryMagic[:])
	_ = binary.Write(&buf, binary.LittleEndian, snapshotBinaryVersion)

	// Memories (sparse 4 KiB non-zero pages).
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(s.memories)))
	for i, m := range s.memories {
		raw, err := m.backing.ReadBytes()
		if err != nil {
			return nil, fmt.Errorf("wago: marshal memory %d: %w", i, err)
		}
		_ = binary.Write(&buf, binary.LittleEndian, uint32(m.curBytes))
		_ = binary.Write(&buf, binary.LittleEndian, m.maxPages)
		var nonZeroOffsets []uint32
		for off := 0; off < len(raw); off += freezeSparsePageSize {
			end := off + freezeSparsePageSize
			if end > len(raw) {
				end = len(raw)
			}
			if !isAllZero(raw[off:end]) {
				nonZeroOffsets = append(nonZeroOffsets, uint32(off))
			}
		}
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(nonZeroOffsets)))
		for _, off := range nonZeroOffsets {
			end := int(off) + freezeSparsePageSize
			if end > len(raw) {
				end = len(raw)
			}
			chunk := raw[off:end]
			_ = binary.Write(&buf, binary.LittleEndian, off)
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(chunk)))
			buf.Write(chunk)
		}
	}

	// Globals.
	writeGlobals(&buf, s.globals)
	// Tables.
	writeTables(&buf, s.tables)
	// Passive data.
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(s.passiveData)))
	buf.Write(s.passiveData)

	// Append CRC32 IEEE checksum.
	payload := buf.Bytes()
	sum := crc32.ChecksumIEEE(payload)
	_ = binary.Write(&buf, binary.LittleEndian, sum)
	return buf.Bytes(), nil
}

// UnmarshalSnapshot thaws a frozen binary snapshot into a live, kernel
// CoW-backed InstanceSnapshot bound to mod (and optionally host imports).
func UnmarshalSnapshot(mod *Module, data []byte, opts ...InstantiateOption) (*InstanceSnapshot, error) {
	if mod == nil {
		return nil, fmt.Errorf("wago: unmarshal snapshot nil module")
	}
	if len(data) < 12 {
		return nil, fmt.Errorf("wago: frozen snapshot truncated")
	}
	payload := data[:len(data)-4]
	wantSum := binary.LittleEndian.Uint32(data[len(data)-4:])
	if gotSum := crc32.ChecksumIEEE(payload); gotSum != wantSum {
		return nil, fmt.Errorf("wago: frozen snapshot checksum mismatch (got %#x, want %#x)", gotSum, wantSum)
	}
	r := bytes.NewReader(payload)
	var magic [4]byte
	if _, err := r.Read(magic[:]); err != nil || magic != snapshotBinaryMagic {
		return nil, fmt.Errorf("wago: invalid frozen snapshot magic")
	}
	var version uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil || version != snapshotBinaryVersion {
		return nil, fmt.Errorf("wago: unsupported frozen snapshot version %d", version)
	}

	var memCount uint32
	if err := binary.Read(r, binary.LittleEndian, &memCount); err != nil {
		return nil, fmt.Errorf("wago: frozen snapshot memory count: %w", err)
	}
	compiled := mod.Compiled()
	if int(memCount) != compiled.memoryCount() {
		return nil, fmt.Errorf("wago: frozen snapshot memory count %d does not match module %d", memCount, compiled.memoryCount())
	}

	snap := &InstanceSnapshot{
		c:        compiled,
		rt:       mod.rt,
		memories: make([]snapshotMemory, memCount),
	}
	if len(opts) > 0 {
		cfg := applyInstantiateOptions(opts)
		if cfg.imports != nil {
			snap.rawImports = cfg.imports
		}
		snap.syncMode = cfg.forceSyncHost
	}
	cleanup := func() {
		for _, m := range snap.memories {
			if m.backing != nil {
				_ = m.backing.Close()
			}
		}
	}

	for i := uint32(0); i < memCount; i++ {
		var curBytes, maxPages, chunkCount uint32
		if err := binary.Read(r, binary.LittleEndian, &curBytes); err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot memory %d header: %w", i, err)
		}
		if err := binary.Read(r, binary.LittleEndian, &maxPages); err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot memory %d maxPages: %w", i, err)
		}
		if err := binary.Read(r, binary.LittleEndian, &chunkCount); err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot memory %d chunkCount: %w", i, err)
		}
		if uint64(curBytes) > 4<<30 {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot memory %d size %d exceeds 4 GiB limit", i, curBytes)
		}
		memBuf := make([]byte, curBytes)
		for c := uint32(0); c < chunkCount; c++ {
			var off, clen uint32
			if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
				cleanup()
				return nil, fmt.Errorf("wago: frozen snapshot chunk header: %w", err)
			}
			if err := binary.Read(r, binary.LittleEndian, &clen); err != nil {
				cleanup()
				return nil, fmt.Errorf("wago: frozen snapshot chunk len: %w", err)
			}
			if uint64(off)+uint64(clen) > uint64(curBytes) || int(clen) > r.Len() {
				cleanup()
				return nil, fmt.Errorf("wago: frozen snapshot chunk out of bounds")
			}
			if _, err := io.ReadFull(r, memBuf[off:off+clen]); err != nil {
				cleanup()
				return nil, fmt.Errorf("wago: frozen snapshot chunk data: %w", err)
			}
		}
		backing, err := wruntime.NewCoWMemoryBacking(memBuf, maxPages)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: thaw CoW backing %d: %w", i, err)
		}
		snap.memories[i] = snapshotMemory{
			backing:  backing,
			curBytes: int(curBytes),
			maxPages: maxPages,
		}
	}

	var err error
	if snap.globals, err = readGlobals(r); err != nil {
		cleanup()
		return nil, err
	}
	if snap.tables, err = readTables(r); err != nil {
		cleanup()
		return nil, err
	}
	var pdLen uint32
	if err := binary.Read(r, binary.LittleEndian, &pdLen); err != nil {
		cleanup()
		return nil, fmt.Errorf("wago: frozen snapshot passive data len: %w", err)
	}
	if pdLen > 0 {
		if int(pdLen) > r.Len() {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot passive data truncated")
		}
		snap.passiveData = make([]byte, pdLen)
		if _, err := io.ReadFull(r, snap.passiveData); err != nil {
			cleanup()
			return nil, fmt.Errorf("wago: frozen snapshot passive data: %w", err)
		}
	}

	if err := compiled.retainCodeRef(); err != nil {
		cleanup()
		return nil, fmt.Errorf("wago: thaw retain code: %w", err)
	}
	return snap, nil
}

// SaveFile atomically freezes the snapshot to path on disk (with sparse 4 KiB
// zero-page elision and CRC32 checksum).
func (s *InstanceSnapshot) SaveFile(path string) error {
	data, err := s.MarshalBinary()
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// FreezeToFile captures a snapshot of in, atomically writes it to path on disk,
// and releases the temporary snapshot handle in one call.
func (in *Instance) FreezeToFile(path string) error {
	snap, err := in.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()
	return snap.SaveFile(path)
}

// LoadSnapshotFile reads a frozen snapshot file from path and thaws it into a
// live, kernel CoW-backed InstanceSnapshot bound to mod.
func LoadSnapshotFile(mod *Module, path string, opts ...InstantiateOption) (*InstanceSnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("wago: read snapshot file %q: %w", path, err)
	}
	return UnmarshalSnapshot(mod, data, opts...)
}

// SaveFile atomically writes a serialized SnapshotDelta to path on disk.
func (d *SnapshotDelta) SaveFile(path string) error {
	data, err := d.MarshalBinary()
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// LoadSnapshotDeltaFile reads and decodes a SnapshotDelta from path.
func LoadSnapshotDeltaFile(path string) (*SnapshotDelta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("wago: read snapshot delta %q: %w", path, err)
	}
	return UnmarshalSnapshotDelta(data)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wago-snap-*.tmp")
	if err != nil {
		return fmt.Errorf("wago: create temp snapshot file: %w", err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// MarshalBinary serializes a SnapshotDelta into a compact checksummed byte slice.
func (d *SnapshotDelta) MarshalBinary() ([]byte, error) {
	if d == nil {
		return nil, fmt.Errorf("wago: marshal nil delta")
	}
	var buf bytes.Buffer
	buf.Write(deltaBinaryMagic[:])
	_ = binary.Write(&buf, binary.LittleEndian, snapshotBinaryVersion)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(d.memories)))
	for _, m := range d.memories {
		_ = binary.Write(&buf, binary.LittleEndian, m.curBytes)
		_ = binary.Write(&buf, binary.LittleEndian, m.maxPages)
		_ = binary.Write(&buf, binary.LittleEndian, m.pageSize)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(m.pages)))
		for _, p := range m.pages {
			_ = binary.Write(&buf, binary.LittleEndian, p.Offset)
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(p.Data)))
			buf.Write(p.Data)
		}
	}
	writeGlobals(&buf, d.globals)
	writeTables(&buf, d.tables)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(d.passiveData)))
	buf.Write(d.passiveData)
	sum := crc32.ChecksumIEEE(buf.Bytes())
	_ = binary.Write(&buf, binary.LittleEndian, sum)
	return buf.Bytes(), nil
}

// UnmarshalSnapshotDelta decodes a serialized SnapshotDelta.
func UnmarshalSnapshotDelta(data []byte) (*SnapshotDelta, error) {
	if len(data) < 12 {
		return nil, fmt.Errorf("wago: delta truncated")
	}
	payload := data[:len(data)-4]
	wantSum := binary.LittleEndian.Uint32(data[len(data)-4:])
	if gotSum := crc32.ChecksumIEEE(payload); gotSum != wantSum {
		return nil, fmt.Errorf("wago: delta checksum mismatch")
	}
	r := bytes.NewReader(payload)
	var magic [4]byte
	if _, err := r.Read(magic[:]); err != nil || magic != deltaBinaryMagic {
		return nil, fmt.Errorf("wago: invalid delta magic")
	}
	var version, memCount uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil || version != snapshotBinaryVersion {
		return nil, fmt.Errorf("wago: unsupported delta version %d", version)
	}
	if err := binary.Read(r, binary.LittleEndian, &memCount); err != nil {
		return nil, err
	}
	d := &SnapshotDelta{memories: make([]deltaMemory, memCount)}
	for i := uint32(0); i < memCount; i++ {
		var m deltaMemory
		var pageCount uint32
		if err := binary.Read(r, binary.LittleEndian, &m.curBytes); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &m.maxPages); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &m.pageSize); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &pageCount); err != nil {
			return nil, err
		}
		m.pages = make([]DirtyPage, pageCount)
		for p := uint32(0); p < pageCount; p++ {
			var off, plen uint32
			if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
				return nil, err
			}
			if err := binary.Read(r, binary.LittleEndian, &plen); err != nil {
				return nil, err
			}
			pg := make([]byte, plen)
			if _, err := r.Read(pg); err != nil {
				return nil, err
			}
			m.pages[p] = DirtyPage{Offset: off, Data: pg}
		}
		d.memories[i] = m
	}
	var err error
	if d.globals, err = readGlobals(r); err != nil {
		return nil, err
	}
	if d.tables, err = readTables(r); err != nil {
		return nil, err
	}
	var pdLen uint32
	if err := binary.Read(r, binary.LittleEndian, &pdLen); err != nil {
		return nil, err
	}
	if pdLen > 0 {
		d.passiveData = make([]byte, pdLen)
		if _, err := r.Read(d.passiveData); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func writeGlobals(buf *bytes.Buffer, globals []snapshotGlobal) {
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(globals)))
	for _, g := range globals {
		buf.WriteByte(byte(g.typ))
		if g.mutable {
			buf.WriteByte(1)
		} else {
			buf.WriteByte(0)
		}
		buf.WriteByte(byte(g.size))
		buf.Write(g.raw[:g.size])
	}
}

func readGlobals(r *bytes.Reader) ([]snapshotGlobal, error) {
	var n uint32
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	out := make([]snapshotGlobal, n)
	for i := uint32(0); i < n; i++ {
		tb, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		mb, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		sb, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if int(sb) > len(out[i].raw) {
			return nil, fmt.Errorf("wago: invalid global byte size %d", sb)
		}
		out[i].typ = ValType(tb)
		out[i].mutable = mb != 0
		out[i].size = int(sb)
		if sb > 0 {
			if _, err := r.Read(out[i].raw[:sb]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func writeTables(buf *bytes.Buffer, tables []snapshotTable) {
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(tables)))
	for _, t := range tables {
		_ = binary.Write(buf, binary.LittleEndian, uint32(t.index))
		_ = binary.Write(buf, binary.LittleEndian, t.size)
		_ = binary.Write(buf, binary.LittleEndian, uint32(t.stride))
		if t.isFunc {
			buf.WriteByte(1)
			for _, fi := range t.funcIdxs {
				_ = binary.Write(buf, binary.LittleEndian, fi)
			}
		} else {
			buf.WriteByte(0)
			_ = binary.Write(buf, binary.LittleEndian, uint32(len(t.raw)))
			buf.Write(t.raw)
		}
	}
}

func readTables(r *bytes.Reader) ([]snapshotTable, error) {
	var n uint32
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	out := make([]snapshotTable, n)
	for i := uint32(0); i < n; i++ {
		var idx, size, stride uint32
		if err := binary.Read(r, binary.LittleEndian, &idx); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &stride); err != nil {
			return nil, err
		}
		fb, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		st := snapshotTable{
			index:  int(idx),
			size:   size,
			stride: int(stride),
			isFunc: fb != 0,
		}
		if st.isFunc {
			st.funcIdxs = make([]int32, size)
			for j := uint32(0); j < size; j++ {
				if err := binary.Read(r, binary.LittleEndian, &st.funcIdxs[j]); err != nil {
					return nil, err
				}
			}
		} else {
			var rlen uint32
			if err := binary.Read(r, binary.LittleEndian, &rlen); err != nil {
				return nil, err
			}
			if int(rlen) > r.Len() {
				return nil, fmt.Errorf("wago: frozen snapshot table data truncated")
			}
			st.raw = make([]byte, rlen)
			if rlen > 0 {
				if _, err := io.ReadFull(r, st.raw); err != nil {
					return nil, err
				}
			}
		}
		out[i] = st
	}
	return out, nil
}

// ============================================================================
// Built-In Warm CoW Sandbox Pool (SnapshotPool)
// ============================================================================

// SnapshotPool maintains a bounded pool of warm Instances backed by a single
// InstanceSnapshot. Acquire pops a warm instance (or CoW-forks one on miss);
// Release resets the instance in place via Restore (~3-5 us, 0 allocs) and
// returns it to the pool for the next request.
type SnapshotPool struct {
	snap   *InstanceSnapshot
	opts   []InstantiateOption
	warm   chan *Instance
	closed atomic.Bool
	mu     sync.Mutex
}

// NewSnapshotPool creates a warm CoW sandbox pool holding up to maxWarm idle
// instances. If maxWarm <= 0, a default capacity of 16 is used.
func NewSnapshotPool(snap *InstanceSnapshot, maxWarm int, opts ...InstantiateOption) *SnapshotPool {
	if maxWarm <= 0 {
		maxWarm = 16
	}
	return &SnapshotPool{
		snap: snap,
		opts: append([]InstantiateOption(nil), opts...),
		warm: make(chan *Instance, maxWarm),
	}
}

// Acquire returns a clean, isolated Instance initialized to the pool's snapshot.
func (p *SnapshotPool) Acquire(ctx context.Context) (*Instance, error) {
	if p == nil || p.closed.Load() {
		return nil, fmt.Errorf("wago: snapshot pool is closed")
	}
	select {
	case inst := <-p.warm:
		if inst != nil {
			return inst, nil
		}
	default:
	}
	return p.snap.Fork(ctx, p.opts...)
}

// Run acquires a clean CoW instance from the pool, invokes fn, and always
// restores and returns the instance to the pool when fn finishes.
func (p *SnapshotPool) Run(ctx context.Context, fn func(*Instance) error) error {
	inst, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	runErr := fn(inst)
	relErr := p.Release(inst)
	return errors.Join(runErr, relErr)
}

// Release resets inst in place to the pool's snapshot via CoW Restore and parks
// it for reuse (or closes it if the pool is full or closed).
func (p *SnapshotPool) Release(inst *Instance) error {
	if inst == nil {
		return nil
	}
	if p == nil || p.closed.Load() {
		return inst.Close()
	}
	if err := inst.Restore(p.snap); err != nil {
		return errors.Join(err, inst.Close())
	}
	p.mu.Lock()
	if p.closed.Load() {
		p.mu.Unlock()
		return inst.Close()
	}
	select {
	case p.warm <- inst:
		p.mu.Unlock()
		return nil
	default:
		p.mu.Unlock()
		return inst.Close()
	}
}

// Close closes the pool and all currently parked warm instances.
func (p *SnapshotPool) Close() error {
	if p == nil || !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for {
		select {
		case inst := <-p.warm:
			if inst != nil {
				errs = append(errs, inst.Close())
			}
		default:
			return errors.Join(errs...)
		}
	}
}
