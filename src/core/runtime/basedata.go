// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"encoding/binary"
	"fmt"
	"os"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime/abi"
)

// Basedata field offsets in bytes BELOW the linear-memory base — i.e. addressed
// by native code as [linMem - off]. Verified against WARP
// src/core/common/basedataoffsets.hpp for the Phase-0 config (x86_64,
// INTERRUPTION_REQUEST=0, LINEAR_MEMORY_BOUNDS_CHECKS=1,
// ACTIVE_STACK_OVERFLOW_CHECK=1, BUILTIN_FUNCTIONS=0, no stacktrace,
// STACKSIZE_LEFT_BEFORE_NATIVE_CALL=0).
const (
	offLinMemWasmSize         = abi.LinMemCurrentPagesOffset     // u32 (pages)
	offActualLinMemByteSize   = abi.LinMemLegacyBytesOffset      // legacy u32 byte-size cache
	offMaxLinMemPages         = abi.LinMemMaxPagesOffset         // u32 (pages); grow ceiling
	offActualLinMemByteSize64 = abi.ActualLinMemByteSize64Offset // authoritative u64 bytes
	offTrapHandlerPtr         = 16                               // u64
	offTrapStackReentry       = 24                               // u64
	offRuntimePtr             = 32                               // u64
	offCustomCtx              = 40                               // u64 (V2 host-import ctx pointer)
	offSpillRegion            = 48                               // 8B scratch
	offJobMemoryDataPtrPtr    = 56                               // u64
	offMemoryDirPtr           = abi.MemoryDirPtrOffset           // u64: indexed memory directory
	offStackFence             = abi.StackFenceOffset             // u64
	offTablePtr               = 80                               // u64: indirect-call table descriptor (wago extension)
	offFuncRefDescPtr         = abi.FuncRefDescPtrOffset
	offPassiveElemPtr         = abi.PassiveElemPtrOffset
	offGlobalsPtr             = abi.GlobalsPtrOffset
	offPassiveDataPtr         = abi.PassiveDataPtrOffset
	offTableDirPtr            = abi.TableDirPtrOffset
	offImportDispatchPtr      = abi.ImportDispatchPtrOffset
	offEHTagDirPtr            = abi.EHTagDirPtrOffset
	offTailArgs               = abi.TailArgsOffset
	offGCNativeViewPtr        = abi.GCNativeViewPtrOffset

	basedataSize = abi.BasedataSize // keeps linMem 16-byte aligned after appending wago extension fields
)

// JobMemory is the contiguous [ basedata | linear memory ] region that
// WARP-compiled code expects. The linMem base pointer it receives addresses the
// memSize cache, stack fence, mutable globals, import ctx, etc. at negative
// offsets. It is mmap'd off-heap so its address is stable for native code.
// Borrowed byte views must be dropped before Close releases the mapping.
type JobMemory struct {
	mem    []byte
	linOff int
	linLen int // byte length of the RW-usable region (initial size, or the reservation for growable memory)
	// Guard-page mode (NewJobMemoryGuarded): the full PROT_NONE reservation that
	// must be unmapped on Close and that the SIGSEGV handler range-checks. Zero in
	// the classic exactly-sized RW layout.
	reserveBase     uintptr
	reserveLen      uintptr
	retainedEnd     int               // rounded extent of pages kept warm on the last release
	hostCommitted   atomic.Uint64     // guard-page committed linear-memory bytes visible to host
	hostViewMu      sync.Mutex        // serializes growGuardedHostView on concurrent HostBytesChecked
	cowBacked       bool              // true when linear memory has a file/memfd MAP_PRIVATE CoW mapping
	cowSource       *CoWMemoryBacking // last applied CoW backing (enables surgical dirty-only restore)
	dirtyBitmap     []uint64          // pinned bitmap when hardware dirty-page tracking is active
	dirtyTracked    int               // byte extent currently write-protected for dirty tracking
	dirtyShift      uint32            // log2(hostPageSize) used by guardSigHandler
	customPageShift bool              // true when pageShift overrides the default 16 (64 KiB)
	pageShift       uint8             // log2(pageSize): 0 (1 B) or 16 (64 KiB)
}

const (
	maxClassicLinMemBytes        = 65536 * 65536
	minClassicLinMemReserveBytes = 65536
)

var jobMemoryCache struct {
	sync.Mutex
	j                  *JobMemory
	warmStart, warmEnd int // byte offsets in the parked reservation
}

// NewInstanceControlMemory maps the native control fields for an instance
// without a linear memory. The native-facing view has one addressable byte
// so slice-based entry can still obtain the base. Guest-visible sizes stay zero.
func NewInstanceControlMemory() (*JobMemory, error) {
	const anchorBytes = 1
	mem, err := mmapRW(basedataSize + anchorBytes)
	if err != nil {
		return nil, err
	}
	j := &JobMemory{mem: mem, linOff: basedataSize, linLen: anchorBytes}
	if err := j.registerInterruptLinearMemory(); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

// NewJobMemory lays out basedata immediately before a fixed-size (non-growable)
// linear memory. memory.grow on it always fails (max == initial).
func NewJobMemory(linBytes int) (*JobMemory, error) {
	return NewJobMemoryGrowable(linBytes, linBytes)
}

// NewJobMemoryGrowable reserves maxBytes of RW address space (lazily backed) but
// exposes only initialBytes as in-bounds linear memory. memory.grow raises the
// size cache up to maxBytes without any remap, so the base pointer never moves.
func NewJobMemoryGrowable(initialBytes, maxBytes int) (*JobMemory, error) {
	return NewJobMemoryGrowableWithPageSize(initialBytes, maxBytes, 16)
}

// NewJobMemoryGrowableWithPageSize is like NewJobMemoryGrowable but uses a
// custom log2(pageSize) (0 for 1-byte pages, 16 for 64 KiB pages).
func NewJobMemoryGrowableWithPageSize(initialBytes, maxBytes int, pageSizeLog2 uint8) (*JobMemory, error) {
	if err := validateJobMemorySizes(initialBytes, maxBytes); err != nil {
		return nil, err
	}
	initialBytes, maxBytes, reserveBytes := normalizeMemorySizes(initialBytes, maxBytes)
	mem, err := mmapRWReserve(basedataSize + reserveBytes)
	if err != nil {
		return nil, err
	}
	preferSmallLinearPages(mem, initialBytes)
	j := &JobMemory{mem: mem, linOff: basedataSize, linLen: reserveBytes}
	j.resetWithPageSize(initialBytes, maxBytes, reserveBytes, pageSizeLog2, false)
	if err := j.registerInterruptLinearMemory(); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

func validateJobMemorySizes(initialBytes, maxBytes int) error {
	if initialBytes < 0 || maxBytes < 0 {
		return fmt.Errorf("runtime: negative linear-memory size: initial %d maximum %d", initialBytes, maxBytes)
	}
	return nil
}

func normalizeMemorySizes(initialBytes, maxBytes int) (int, int, int) {
	// memory32 is bounded at 65,536 pages (4 GiB). The authoritative byte-size
	// cache is u64; the legacy u32 cache wraps only at this exact boundary.
	if initialBytes > maxClassicLinMemBytes {
		initialBytes = maxClassicLinMemBytes
	}
	if maxBytes > maxClassicLinMemBytes {
		maxBytes = maxClassicLinMemBytes
	}
	if maxBytes < initialBytes {
		maxBytes = initialBytes
	}
	// The mapping is floored at one page so the linear-memory base is always a
	// valid address even for a zero-page logical memory; the logical max (which may
	// be smaller, even zero) is recorded separately for the grow check.
	reserveBytes := maxBytes
	if reserveBytes < minClassicLinMemReserveBytes {
		reserveBytes = minClassicLinMemReserveBytes
	}
	return initialBytes, maxBytes, reserveBytes
}

func (j *JobMemory) reset(initialBytes, maxBytes, reserveBytes int, clearMem bool) {
	j.resetWithPageSize(initialBytes, maxBytes, reserveBytes, 16, clearMem)
}

func (j *JobMemory) resetWithPageSize(initialBytes, maxBytes, reserveBytes int, pageSizeLog2 uint8, clearMem bool) {
	if clearMem {
		clear(j.mem[:basedataSize+reserveBytes])
	}
	j.linOff = basedataSize
	j.linLen = reserveBytes
	j.reserveBase = 0
	j.reserveLen = 0
	j.customPageShift = pageSizeLog2 != 16
	j.pageShift = pageSizeLog2
	if goruntime.GOOS == "linux" && goruntime.GOARCH == "arm64" && os.Getpagesize() == 4096 {
		j.putU64(abi.PrivateZeroPageTokenOffset, abi.PrivateZeroPageToken)
	}
	j.putU32(offActualLinMemByteSize, uint32(initialBytes))
	j.putU64(offActualLinMemByteSize64, uint64(initialBytes))
	curPages := uint64(initialBytes) >> pageSizeLog2
	if curPages > ^uint64(0)>>32 {
		curPages = uint64(^uint32(0))
	}
	maxPages := uint64(maxBytes) >> pageSizeLog2
	if maxPages > uint64(^uint32(0)) {
		maxPages = uint64(^uint32(0))
	}
	j.putU32(offLinMemWasmSize, uint32(curPages))
	j.putU32(offMaxLinMemPages, uint32(maxPages))
}

// PageSizeLog2 returns log2 of this memory's WebAssembly page size (16 by
// default, or 0 for 1-byte custom-page-size memories).
func (j *JobMemory) PageSizeLog2() uint8 {
	if j != nil && j.customPageShift {
		return j.pageShift
	}
	return 16
}

// PageSize returns this memory's WebAssembly page size in bytes.
func (j *JobMemory) PageSize() uint64 {
	return uint64(1) << j.PageSizeLog2()
}

// AcquireJobMemoryGrowable returns a non-guarded JobMemory, reusing one parked by
// ReleaseJobMemory when the parked reservation is at least as large as this
// module needs. ReleaseJobMemory zero-reclaims everything the previous instance
// could have dirtied, using page reclamation where supported and an explicit
// clear fallback where necessary. Every access is confined to [0,curBytes) by
// bounds checks, so reset only needs to reinstall the size caches. This lets even
// growable/exported-memory modules, whose reservation is the full ~4 GiB logical
// max, reuse the mapping instead of paying a fresh mmap+munmap of that range on
// every instantiate.
func AcquireJobMemoryGrowable(initialBytes, maxBytes int) (*JobMemory, error) {
	return AcquireJobMemoryGrowableWithPageSize(initialBytes, maxBytes, 16)
}

// AcquireJobMemoryGrowableWithPageSize is like AcquireJobMemoryGrowable but
// configures a custom log2(pageSize) (0 for 1-byte pages, 16 for 64 KiB pages).
func AcquireJobMemoryGrowableWithPageSize(initialBytes, maxBytes int, pageSizeLog2 uint8) (*JobMemory, error) {
	if err := validateJobMemorySizes(initialBytes, maxBytes); err != nil {
		return nil, err
	}
	initialBytes, maxBytes, reserveBytes := normalizeMemorySizes(initialBytes, maxBytes)
	need := basedataSize + reserveBytes
	jobMemoryCache.Lock()
	j := jobMemoryCache.j
	if j != nil && j.reserveBase == 0 && len(j.mem) >= need {
		jobMemoryCache.j = nil
		warmStart, warmEnd := jobMemoryCache.warmStart, jobMemoryCache.warmEnd
		changeInterruptLinearMemoryCache(-1)
		jobMemoryCache.Unlock()
		prepareReusedLinearPages(j.mem, initialBytes)
		if warmEnd != 0 && warmEnd > roundUpPage(basedataSize+initialBytes) {
			if err := madviseDontNeed(j.mem[warmStart:warmEnd]); err != nil {
				_ = j.Close()
				return NewJobMemoryGrowableWithPageSize(initialBytes, maxBytes, pageSizeLog2)
			}
		}
		j.resetWithPageSize(initialBytes, maxBytes, reserveBytes, pageSizeLog2, false)
		return j, nil
	}
	if j != nil && len(j.mem) < need {
		jobMemoryCache.j = nil
		changeInterruptLinearMemoryCache(-1)
		jobMemoryCache.Unlock()
		_ = j.Close()
		return NewJobMemoryGrowableWithPageSize(initialBytes, maxBytes, pageSizeLog2)
	}
	jobMemoryCache.Unlock()
	return NewJobMemoryGrowableWithPageSize(initialBytes, maxBytes, pageSizeLog2)
}

// jobMemoryReclaimThreshold splits reclaimForReuse's two zeroing strategies. At
// or below it, an in-place clear() is cheaper and keeps the pages committed, so
// the next reuse skips minor page faults — this keeps small, frequently-cycled
// modules (tiny/fib) near their ~0.7µs best. Above it, madviseDontNeed asks the
// platform to zero-reclaim the pages. Platforms that cannot guarantee zeroed
// pages may explicitly clear instead, retaining their backing memory. The
// crossover (clear cost ≈ madvise+refault cost) measures near ~384 KiB.
const jobMemoryReclaimThreshold = 384 << 10

// reclaimForReuse returns this non-guarded reservation to a zeroed state so it
// can be parked and reused without the old whole-reservation clear(). It only
// needs to reclaim what the instance could have dirtied — basedata plus linear
// memory up to its current logical size — because memory.grow just raises the
// size cache and bounds checks confine every access to [0,curBytes). Small
// regions are cleared in place (pages stay committed); large regions use the
// platform's zero-reclamation operation or its correctness-preserving explicit
// clear fallback (mirrors the guard-page path's decommitGuarded, minus the
// PROT_NONE re-arm — explicit bounds never fault, so the mapping stays RW).
func (j *JobMemory) reclaimForReuse(warmStart, warmEnd int) error {
	used := roundUpPage(basedataSize + j.curBytes())
	if used > len(j.mem) {
		used = len(j.mem)
	}
	if j.retainedEnd > used {
		if err := madviseDontNeed(j.mem[used:j.retainedEnd]); err != nil {
			return err
		}
	}
	j.retainedEnd = 0
	if used <= jobMemoryReclaimThreshold {
		mem := j.mem[:used]
		if !reclaimSmallLinearPages(mem) {
			clear(mem)
		}
		return nil
	}
	if warmEnd != 0 {
		clear(j.mem[warmStart:warmEnd])
		if err := madviseDontNeed(j.mem[:warmStart]); err != nil {
			return err
		}
		return madviseDontNeed(j.mem[warmEnd:used])
	}
	if reclaimSparseLinearPages(j.mem[:used], j.curBytes()) {
		j.retainedEnd = used
		return nil
	}
	return madviseDontNeed(j.mem[:used])
}

// curBytes is the current in-bounds linear-memory size, read from the cache that
// ordinary native growth and the shared growth helper publish.
func (j *JobMemory) curBytes() int {
	return int(atomic.LoadUint64(j.currentBytesCell()))
}

// Shared growers publish one aligned size word. Guarded mappings use the
// immutable reservation address, so reading it does not race host-view growth.
func (j *JobMemory) currentBytesCell() *uint64 {
	return (*uint64)(offHeapPointer(j.LinMemBase() - uintptr(offActualLinMemByteSize64)))
}

// CurrentPages and MaxPages expose the native size caches for exact import
// matching and indexed-memory directory construction.
func (j *JobMemory) CurrentPages() uint32 { return uint32(j.curBytes() >> j.PageSizeLog2()) }

func (j *JobMemory) MaxPages() uint32 {
	if j.reserveBase != 0 {
		// Guarded host views can grow by replacing j.mem's slice header. The
		// reservation and its basedata address stay stable across shared growth.
		cell := offHeapPointer(j.reserveBase + uintptr(j.linOff) - uintptr(offMaxLinMemPages))
		return binary.LittleEndian.Uint32(unsafe.Slice((*byte)(cell), 4))
	}
	return j.getU32(offMaxLinMemPages)
}

// GrowShared grows a shared memory while its owner holds the memory mutex.
// Commit guarded pages before publishing their extent; a failed commit leaves
// the logical size unchanged. Other agents acquire-load the aligned byte size.
func (j *JobMemory) GrowShared(delta, policyMaximum uint32) (uint32, bool) {
	shift := j.PageSizeLog2()
	current := uint64(j.curBytes())
	pages := uint32(current >> shift)
	if delta == 0 {
		return pages, true
	}
	maximum := j.MaxPages()
	if policyMaximum != 0 && policyMaximum < maximum {
		maximum = policyMaximum
	}
	if pages > maximum || delta > maximum-pages {
		return pages, false
	}
	next := current + (uint64(delta) << shift)
	if j.reserveBase != 0 {
		if err := growGuardedHostView(j, int(next)); err != nil {
			return pages, false
		}
	}
	atomic.StoreUint64(j.currentBytesCell(), next)
	return pages, true
}

// PublishSharedData orders a completed data-section initialization with shared
// operations. RMW by zero preserves concurrent growth's authoritative extent.
func (j *JobMemory) PublishSharedData() {
	atomic.AddUint64(j.currentBytesCell(), 0)
}

// CurrentBytes returns the host-facing view of linear memory at its current
// (possibly grown) logical size — what Memory.UnsafeBytes exposes.
func (j *JobMemory) CurrentBytes() []byte {
	n := j.curBytes()
	return j.mem[j.linOff : j.linOff+n : j.linOff+n]
}

// LinearMemory returns the native-facing view spanning the full reservation, so
// its base pointer is always valid; native code enforces the current logical
// size via the bounds-check size cache, not this slice's length.
func (j *JobMemory) LinearMemory() []byte {
	n := j.linLen
	return j.mem[j.linOff : j.linOff+n : j.linOff+n]
}

// HostBytesChecked returns a LIVE view of linear memory for host-side access,
// reflecting memory.grow. Guard-page growth raises the logical size before pages
// are necessarily fault-committed; this method commits the newly host-visible
// range and extends j.mem's stable-base view before returning it.
func (j *JobMemory) HostBytesChecked() ([]byte, error) {
	n := j.curBytes()
	if j.reserveBase != 0 {
		if uint64(n) > j.hostCommitted.Load() {
			if err := growGuardedHostView(j, n); err != nil {
				return nil, err
			}
		}
		return unsafe.Slice((*byte)(offHeapPointer(j.reserveBase+uintptr(j.linOff))), n), nil
	}
	return j.mem[j.linOff : j.linOff+n : j.linOff+n], nil
}

// HostBytes is the no-error convenience form used by public byte/read/write
// accessors. A rare guard-page commit failure returns nil and therefore fails
// host bounds checks rather than exposing an inaccessible slice.
func (j *JobMemory) HostBytes() []byte {
	b, _ := j.HostBytesChecked()
	return b
}

// LinMemBase is the pointer handed to native code as the linMem base
// (RSI on entry, RBX inside WARP code).
func (j *JobMemory) LinMemBase() uintptr {
	if j.reserveBase != 0 {
		return j.reserveBase + uintptr(j.linOff)
	}
	return uintptr(unsafe.Pointer(&j.mem[j.linOff]))
}

// SetStackFence writes the low stack bound checked by WARP's active stack-fence
// guard ([linMem - 72]).
func (j *JobMemory) SetStackFence(v uintptr) { j.putU64(offStackFence, uint64(v)) }

// StackFence returns the currently bound native stack's low address.
func (j *JobMemory) StackFence() uintptr { return uintptr(j.getU64(offStackFence)) }

// BindTrapCell installs the stable trap-buffer pointer used by native trap
// stubs and establishes the zero-on-entry invariant required by
// Engine.CallPrepared. Native trap stubs write through byte 23, so the caller
// must provide TrapBufferBytes stable off-heap bytes for all native calls
// (Arena-backed instance buffers satisfy this).
func (j *JobMemory) BindTrapCell(trap []byte) error {
	if err := validateTrapBuffer(trap); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(trap, 0)
	j.putU64(abi.TrapCellPtrOffset, uint64(slicePtr(trap)))
	return nil
}

// RebindTrapCell restores an active invocation's trap-cell pointer after a
// nested entry changed basedata. Unlike BindTrapCell, it preserves a concurrent
// interruption while clearing stale host-pending or ordinary trap state.
func (j *JobMemory) RebindTrapCell(trap []byte) error {
	if err := validateTrapBuffer(trap); err != nil {
		return err
	}
	clearTrapUnlessInterrupted(trap)
	j.putU64(abi.TrapCellPtrOffset, uint64(slicePtr(trap)))
	return nil
}

// HasTrapCell reports whether basedata still names this invocation's trap cell.
// Cross-instance entry replaces the pointer (and the fence alongside it), so
// this one-word identity check is sufficient for the prepared-call fast path.
func (j *JobMemory) HasTrapCell(trap []byte) bool {
	return len(trap) >= TrapBufferBytes && j.getU64(abi.TrapCellPtrOffset) == uint64(slicePtr(trap))
}

// InstanceContext is the per-instance subset of basedata. It deliberately
// excludes linear-memory size/growth state and per-invocation trap/stack fields,
// which belong to the shared Memory backing and active Engine call respectively.
type InstanceContext struct {
	CustomCtx      uintptr
	TablePtr       uintptr
	FuncRefDescPtr uintptr
	PassiveElemPtr uintptr
	GlobalsPtr     uintptr
	PassiveDataPtr uintptr
	TableDirPtr    uintptr
	MemoryDirPtr   uintptr
	ImportDispatch uintptr
	// EHTagDirPtr carries exact tag identities with the instance even when its
	// basedata belongs to a Memory shared by several instances.
	EHTagDirPtr uintptr
}

const (
	// InstanceContextImportDispatchOffset names the immutable dispatch snapshot.
	InstanceContextImportDispatchOffset = 8 * 8
	// InstanceContextGCDomainOffset is trailing immutable metadata, not a basedata
	// pointer field. Native typed-reference tails compare it before transferring
	// compact GC references across instance contexts. The following three words
	// are process-serialized tail-transfer scratch, kept outside basedata so EH tag
	// directories and the wrapper argument bank remain immutable.
	InstanceContextGCDomainOffset      = 9 * 8
	InstanceContextTailCodeOffset      = 10 * 8
	InstanceContextTailHomeOffset      = 11 * 8
	InstanceContextTailTargetCtxOffset = 12 * 8
	// InstanceContextGCNativeViewOffset carries the per-instance checked GC
	// metadata pointer for context switches over shared linear-memory basedata.
	InstanceContextGCNativeViewOffset = 13 * 8
	// InstanceContextEHTagDirOffset is appended so existing native metadata
	// offsets remain stable while exception-tag identity stays per-instance.
	InstanceContextEHTagDirOffset = 14 * 8
	InstanceContextBytes          = 15 * 8
)

// CaptureInstanceContext snapshots the per-instance pointer fields currently
// installed in basedata.
func (j *JobMemory) CaptureInstanceContext() InstanceContext {
	return InstanceContext{
		CustomCtx:      uintptr(j.getU64(offCustomCtx)),
		TablePtr:       uintptr(j.getU64(offTablePtr)),
		FuncRefDescPtr: uintptr(j.getU64(offFuncRefDescPtr)),
		PassiveElemPtr: uintptr(j.getU64(offPassiveElemPtr)),
		GlobalsPtr:     uintptr(j.getU64(offGlobalsPtr)),
		PassiveDataPtr: uintptr(j.getU64(offPassiveDataPtr)),
		TableDirPtr:    uintptr(j.getU64(offTableDirPtr)),
		MemoryDirPtr:   uintptr(j.getU64(offMemoryDirPtr)),
		ImportDispatch: uintptr(j.getU64(offImportDispatchPtr)),
		EHTagDirPtr:    uintptr(j.getU64(offEHTagDirPtr)),
	}
}

// BindInstanceContext installs one instance's pointer fields before native
// entry. Memory size/growth caches and invocation control words are untouched.
func (j *JobMemory) BindInstanceContext(ctx InstanceContext) {
	j.putU64(offCustomCtx, uint64(ctx.CustomCtx))
	j.putU64(offTablePtr, uint64(ctx.TablePtr))
	j.putU64(offFuncRefDescPtr, uint64(ctx.FuncRefDescPtr))
	j.putU64(offPassiveElemPtr, uint64(ctx.PassiveElemPtr))
	j.putU64(offGlobalsPtr, uint64(ctx.GlobalsPtr))
	j.putU64(offPassiveDataPtr, uint64(ctx.PassiveDataPtr))
	j.putU64(offTableDirPtr, uint64(ctx.TableDirPtr))
	j.putU64(offMemoryDirPtr, uint64(ctx.MemoryDirPtr))
	j.putU64(offImportDispatchPtr, uint64(ctx.ImportDispatch))
	j.putU64(offEHTagDirPtr, uint64(ctx.EHTagDirPtr))
}

// CaptureInstanceContextBytes stores the current context in a stable off-heap
// buffer owned by the instance arena.
func (j *JobMemory) CaptureInstanceContextBytes(dst []byte) {
	if len(dst) < InstanceContextBytes {
		panic("runtime: short instance context buffer")
	}
	ctx := j.CaptureInstanceContext()
	for i, value := range [...]uintptr{ctx.CustomCtx, ctx.TablePtr, ctx.FuncRefDescPtr, ctx.PassiveElemPtr, ctx.GlobalsPtr, ctx.PassiveDataPtr, ctx.TableDirPtr, ctx.MemoryDirPtr, ctx.ImportDispatch} {
		binary.LittleEndian.PutUint64(dst[i*8:], uint64(value))
	}
	clear(dst[InstanceContextGCDomainOffset:InstanceContextEHTagDirOffset])
	binary.LittleEndian.PutUint64(dst[InstanceContextEHTagDirOffset:], uint64(ctx.EHTagDirPtr))
}

// BindInstanceContextBytes restores a context captured by
// CaptureInstanceContextBytes.
func (j *JobMemory) BindInstanceContextBytes(src []byte) {
	if len(src) < InstanceContextBytes {
		panic("runtime: short instance context buffer")
	}
	// These basedata destinations are naturally uint64-aligned. Store directly
	// into the already bounds-checked basedata image instead of constructing an
	// InstanceContext and taking repeated slice/method bounds paths on every
	// native entry. Source loads stay byte-based because callers may supply an
	// arbitrarily aligned context slice.
	base := unsafe.Pointer(&j.mem[j.linOff-basedataSize])
	*(*uint64)(unsafe.Add(base, basedataSize-offCustomCtx)) = binary.LittleEndian.Uint64(src[0:])
	*(*uint64)(unsafe.Add(base, basedataSize-offTablePtr)) = binary.LittleEndian.Uint64(src[8:])
	*(*uint64)(unsafe.Add(base, basedataSize-offFuncRefDescPtr)) = binary.LittleEndian.Uint64(src[16:])
	*(*uint64)(unsafe.Add(base, basedataSize-offPassiveElemPtr)) = binary.LittleEndian.Uint64(src[24:])
	*(*uint64)(unsafe.Add(base, basedataSize-offGlobalsPtr)) = binary.LittleEndian.Uint64(src[32:])
	*(*uint64)(unsafe.Add(base, basedataSize-offPassiveDataPtr)) = binary.LittleEndian.Uint64(src[40:])
	*(*uint64)(unsafe.Add(base, basedataSize-offTableDirPtr)) = binary.LittleEndian.Uint64(src[48:])
	*(*uint64)(unsafe.Add(base, basedataSize-offMemoryDirPtr)) = binary.LittleEndian.Uint64(src[56:])
	*(*uint64)(unsafe.Add(base, basedataSize-offImportDispatchPtr)) = binary.LittleEndian.Uint64(src[InstanceContextImportDispatchOffset:])
	*(*uint64)(unsafe.Add(base, basedataSize-offGCNativeViewPtr)) = binary.LittleEndian.Uint64(src[InstanceContextGCNativeViewOffset:])
	*(*uint64)(unsafe.Add(base, basedataSize-offEHTagDirPtr)) = binary.LittleEndian.Uint64(src[InstanceContextEHTagDirOffset:])
}

// ClearEHHandler removes any native-stack handler left behind when a non-EH
// trap unwound across an active staged try_table. It is called only on the cold
// prepared-call error path; successful calls restore their prior handler.
func (j *JobMemory) ClearEHHandler() { j.putU64(abi.EHHandlerPtrOffset, 0) }

// SetCustomCtx writes the V2 host-import context pointer ([linMem - 40]).
func (j *JobMemory) SetCustomCtx(v uintptr) { j.putU64(offCustomCtx, uint64(v)) }

// CustomCtx returns the active host control pointer.
func (j *JobMemory) CustomCtx() uintptr { return uintptr(j.getU64(offCustomCtx)) }

// SetTablePtr writes the indirect-call table descriptor pointer ([linMem - 80]).
func (j *JobMemory) SetTablePtr(v uintptr) { j.putU64(offTablePtr, uint64(v)) }

// SetFuncRefDesc writes the canonical funcref descriptor-array pointer. Its
// exact range is retained and validated by Instance; native code needs no count.
func (j *JobMemory) SetFuncRefDesc(ptr uintptr) {
	j.putU64(offFuncRefDescPtr, uint64(ptr))
}

// SetPassiveElemPtr writes the passive element descriptor pointer.
func (j *JobMemory) SetPassiveElemPtr(v uintptr) { j.putU64(offPassiveElemPtr, uint64(v)) }

// PassiveElemPtr returns the currently installed passive-element descriptor
// array. Exact parked helpers use it only while the owning instance arena lives.
func (j *JobMemory) PassiveElemPtr() uintptr { return uintptr(j.getU64(offPassiveElemPtr)) }

// SetGlobalsPtr writes the globals pointer-table address at offGlobalsPtr.
func (j *JobMemory) SetGlobalsPtr(v uintptr) { j.putU64(offGlobalsPtr, uint64(v)) }

// SetPassiveDataPtr writes the passive data descriptor array address at offPassiveDataPtr.
func (j *JobMemory) SetPassiveDataPtr(v uintptr) { j.putU64(offPassiveDataPtr, uint64(v)) }

// SetMemoryDirPtr writes the indexed memory directory pointer.
func (j *JobMemory) SetMemoryDirPtr(v uintptr) { j.putU64(offMemoryDirPtr, uint64(v)) }

// MemoryDirPtr returns the runtime-owned indexed memory directory.
func (j *JobMemory) MemoryDirPtr() uintptr { return uintptr(j.getU64(offMemoryDirPtr)) }

// SetTableDirPtr writes the indexed table descriptor directory pointer.
func (j *JobMemory) SetTableDirPtr(v uintptr) { j.putU64(offTableDirPtr, uint64(v)) }

// SetImportDispatchPtr writes the imported-function target array pointer.
func (j *JobMemory) SetImportDispatchPtr(v uintptr) { j.putU64(offImportDispatchPtr, uint64(v)) }

// ImportDispatchPtr returns the active instance's import dispatch directory.
func (j *JobMemory) ImportDispatchPtr() uintptr { return uintptr(j.getU64(offImportDispatchPtr)) }

// TableDirPtr returns the runtime-owned indexed table descriptor directory.
func (j *JobMemory) TableDirPtr() uintptr { return uintptr(j.getU64(offTableDirPtr)) }

// SetEHTagDirPtr writes the bounded exact exception-tag identity directory.
func (j *JobMemory) SetEHTagDirPtr(v uintptr) { j.putU64(offEHTagDirPtr, uint64(v)) }

// SetGCNativeViewPtr writes the versioned checked collector metadata view.
func (j *JobMemory) SetGCNativeViewPtr(v uintptr) { j.putU64(offGCNativeViewPtr, uint64(v)) }

// GCNativeViewPtr returns the installed checked collector metadata view.
func (j *JobMemory) GCNativeViewPtr() uintptr { return uintptr(j.getU64(offGCNativeViewPtr)) }

// ReserveRange returns the guard-page reservation [base, base+len) for the trap
// handler's fault-address check (both zero in classic mode).
func (j *JobMemory) ReserveRange() (base, length uintptr) { return j.reserveBase, j.reserveLen }

// GuardSharedOwner is the guardRegion.ownerLinMem sentinel for a WebAssembly
// shared linear memory that may be accessed concurrently by multiple instances.
// Signal handlers match it against the faulting thread's cached shared memory
// base register (X27 on arm64, R15 on amd64) and record traps via the faulting
// thread's own primary linMem (X26 / RBX).
const GuardSharedOwner = ^uintptr(0)

// SetGuardOwner identifies the primary linMem currently executing accesses to
// this guarded reservation. Memory 0 owns itself; indexed memories are rebound
// to the invoking instance's primary linMem before native entry so a lazy-commit
// fault can be authenticated without confusing the indexed base with RBX/X26.
func (j *JobMemory) SetGuardOwner(ownerLinMem uintptr) {
	if j != nil && j.reserveBase != 0 && guardOwnerHook != nil {
		guardOwnerHook(j.reserveBase, ownerLinMem)
	}
}

// guardCloseHook, set when guard-page support is built, removes a guarded reservation
// from the trap handler's registry before it is unmapped. nil otherwise.
var guardCloseHook func(reserveBase uintptr)

// guardOwnerHook updates the active primary linMem associated with a guarded
// reservation. Native execution serialization makes each update quiescent with
// respect to Wasm, while handlers consume the published pointer locklessly.
var guardOwnerHook func(reserveBase, ownerLinMem uintptr)

// guardReleaseHook, set when guard-page support is built, offers a released guarded
// reservation to the guard-page reuse cache (keeping its registry entry) instead
// of unmapping it. It returns true when it took ownership; a false result means
// the caller should fall back to Close. nil otherwise (guarded memory is only
// created only when guard-page support is built, so this is nil only in impossible
// configurations, where Close is the correct fallback).
var guardReleaseHook func(j *JobMemory) bool

var interruptLinearMemoryRegister func(uintptr) error
var interruptLinearMemoryUnregister func(uintptr)

func (j *JobMemory) registerInterruptLinearMemory() error {
	if interruptLinearMemoryRegister == nil {
		return nil
	}
	return interruptLinearMemoryRegister(j.LinMemBase())
}

func (j *JobMemory) Close() error {
	if len(j.mem) == 0 && j.reserveBase == 0 {
		return nil
	}
	if interruptLinearMemoryUnregister != nil {
		interruptLinearMemoryUnregister(j.LinMemBase())
	}
	if j.reserveBase != 0 { // guard-page reservation
		if guardCloseHook != nil {
			guardCloseHook(j.reserveBase)
		}
	}
	if err := closeOwnedMapping(&j.mem, j.reserveBase, j.reserveLen); err != nil {
		return err
	}
	j.linOff, j.linLen = 0, 0
	j.reserveBase, j.reserveLen = 0, 0
	j.dirtyTracked = 0
	j.dirtyBitmap = nil
	return nil
}

// ReleaseJobMemory returns a memory to a bounded reuse cache or unmaps it.
// Guard-page reservations go through guardReleaseHook, which keeps the mapping
// (and its signal-handler registry entry) warm for the next instantiate; classic
// mappings use the small non-guarded cache. Anything the caches decline is
// unmapped.
func ReleaseJobMemory(j *JobMemory) error {
	return ReleaseJobMemoryWithInitializedRange(j, 0, 0)
}

// ReleaseJobMemoryWithInitializedRange keeps a bounded, zeroed initializer
// span resident in the one-slot cache. Live JobMemory objects need no cache
// metadata, and a later smaller instance can release the extra pages.
func ReleaseJobMemoryWithInitializedRange(j *JobMemory, low, high int) error {
	if j == nil {
		return nil
	}
	if j.cowBacked {
		return j.Close()
	}
	if j.reserveBase != 0 {
		if guardReleaseHook != nil && guardReleaseHook(j) {
			return nil
		}
		return j.Close()
	}
	// Skip zeroing an instance that cannot enter the reuse cache. Keep
	// reclamation outside the lock so an acquire or a competing release
	// can continue while the pages are being cleared.
	jobMemoryCache.Lock()
	full := jobMemoryCache.j != nil
	jobMemoryCache.Unlock()
	if full {
		return j.Close()
	}
	// Restore the zero-on-reuse contract for the region this instance could have
	// dirtied, then park the reservation in the one-slot cache.
	// Any size fits the slot now. A successfully decommitted reservation costs
	// address space rather than RAM; platform clear fallbacks can retain resident
	// pages, but still preserve correctness while avoiding fresh mmap churn.
	var warmStart, warmEnd int
	if low >= 0 && high > low && high-low >= 128<<10 && high-low <= 512<<10 && high <= j.curBytes() {
		start := (j.linOff + low) &^ (pageSize - 1)
		end := roundUpPage(j.linOff + high)
		if end <= len(j.mem) && end-start <= 512<<10 {
			warmStart, warmEnd = start, end
		}
	}
	if err := j.reclaimForReuse(warmStart, warmEnd); err != nil {
		return j.Close()
	}
	jobMemoryCache.Lock()
	if jobMemoryCache.j == nil {
		jobMemoryCache.j = j
		jobMemoryCache.warmStart, jobMemoryCache.warmEnd = warmStart, warmEnd
		changeInterruptLinearMemoryCache(1)
		jobMemoryCache.Unlock()
		return nil
	}
	jobMemoryCache.Unlock()
	return j.Close()
}

func (j *JobMemory) putU32(below int, v uint32) {
	binary.LittleEndian.PutUint32(j.mem[j.linOff-below:], v)
}

func (j *JobMemory) getU32(below int) uint32 {
	return binary.LittleEndian.Uint32(j.mem[j.linOff-below:])
}

func (j *JobMemory) putU64(below int, v uint64) {
	binary.LittleEndian.PutUint64(j.mem[j.linOff-below:], v)
}

func (j *JobMemory) getU64(below int) uint64 {
	return binary.LittleEndian.Uint64(j.mem[j.linOff-below:])
}

// SetSharedNotifyPending publishes registering or queued waits on shared backings.
// It must never be called on an instance control mapping.
func (j *JobMemory) SetSharedNotifyPending(pending bool) {
	value := uint32(0)
	if pending {
		value = 1
	}
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&j.mem[j.linOff-abi.SharedNotifyPendingOffset])), value)
}

func (j *JobMemory) SharedNotifyPending() uint32 {
	return atomic.LoadUint32((*uint32)(unsafe.Pointer(&j.mem[j.linOff-abi.SharedNotifyPendingOffset])))
}
