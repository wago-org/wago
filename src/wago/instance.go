// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/runtime"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// offHeapPtr reinterprets a known off-heap address — JIT arena / table-descriptor
// memory, kept live by arena/table ownership and never on the Go heap — as an
// unsafe.Pointer. Routing through *uintptr avoids a direct uintptr→unsafe.Pointer
// conversion, which go vet's unsafeptr pass flags (it cannot prove the target is
// non-heap). Use ONLY for addresses into that off-heap memory; there is no
// live-pointer hazard there.
func offHeapPtr(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

// Instance is ready for repeated Invoke calls.
type Instance struct {
	c               *Compiled
	stackSwitching  *stackSwitchingInstance
	eng             *runtime.Engine
	jm              *runtime.JobMemory
	memory          *Memory // the memory object (owned or host-imported)
	ar              *runtime.Arena
	base            uintptr
	hostEvents      *hostEventBindings // nil outside deferred event mode
	imports         resolvedImports    // immutable bindings captured for this instance
	hostLog         []byte
	ctrl            []byte                              // sync host-call control frame (nil in async mode)
	syncHosts       []syncHostBinding                   // immutable per-import sync host bindings
	hostCall        resolvedHostCall                    // optional specialized/injected host dispatcher
	pluginState     atomic.Pointer[instancePluginState] // allocated only after privileged instance services activate
	closeState      atomic.Pointer[instanceCloseState]  // allocated on first Close; independent of privileged services
	lazyBacking     atomic.Pointer[lazyInstanceBacking] // non-nil while native backing is deferred until first use
	globals         []byte                              // pointer table handed to JIT code
	globalCells     []*Global
	fuelCell        []byte        // cached 8-byte backing slice of __wago_fuel global
	fuelResolved    bool          // true once fuelCell lookup has been attempted
	table           *Table        // lazily created importer-owned local export-handle chain
	tableDescPtr    uintptr       // local/imported descriptor address; arena/table ownership keeps it live
	tableDescLen    int           // descriptor byte length for safe slice reconstruction
	funcRefDescs    []byte        // canonical funcref descriptor handles for this instance's function index space
	passiveDataDesc []byte        // per-instance data-segment descriptors; active slots start dropped
	thunkMem        []byte        // instance-specific executable HostFuncRef thunks (nil for ordinary host imports)
	gc              *gc.Collector // nil for modules with no Wasm GC descriptors/runtime use
	instanceCollectorMetadata
	serArgs, results, trap  []byte
	resultVals              []uint64          // reusable Invoke result buffer (valid until the next call)
	resultInline            [2]uint64         // small results stay with their instance, not in adjacent tiny heap objects
	ic                      inlineInvokeCache // tiny fixed export resolution cache
	importState             atomic.Pointer[instanceImportState]
	refStore                *referenceStore
	lifeMu                  sync.Mutex
	resourceRefs            int
	invocationState         instanceInvocationState // lifetime leases and invocation gate share one atomic word
	guardCommitPages        uint32                  // Darwin/ARM64 guarded host extent, encoded as pages+1; zero disables it
	closed                  bool                    // logical close; retained references may defer physical release
	finalizing              bool                    // one goroutine owns quiescent finalization
	resourcesClosed         bool
	proxyReconciliation     bool                     // RV64 closed-proxy scan is non-reentrant
	proxyReconciled         bool                     // imported reference containers were transferred after close
	icNext                  uint8                    // round-robin invoke-cache replacement cursor
	ownsMem                 bool                     // false when memory 0 is host-imported (don't close it)
	syncMode                bool                     // true when host imports use the synchronous re-entry protocol
	threadedMemoryZero      bool                     // immutable compiled memory-zero shape, cached for native entry
	constructionActive      bool                     // registration through terminal instantiation observation
	finalizers              *instanceFinalizers      // optional lifecycle callbacks; lifeMu protects access
	memoryDir               *instanceMemoryDirectory // allocated only for indexed memory execution
	constructionReservation pluginReservation
	executionFlags          atomic.Uint32 // independent eligibility and cross-instance native-control sharing
	nativeContext           uintptr       // arena-backed context bytes rebound before every native entry
	instructionState        instructionState

	// rt is set when the instance is created through Runtime.Instantiate, so
	// Instance.Call and Instance.Close can fire lifecycle hooks. It is nil for
	// low-level package-level Instantiate, which stays hook-free.
	rt *Runtime

	// moduleIdentity is an opaque token, not a Compiled pointer. It lets an
	// instance finish its own lifecycle after its Module wrapper has closed.
	moduleIdentity ModuleIdentity

	// Cached v6 GC hostLoopActivation and bound dispatch closure to avoid
	// allocating a 32-byte method-value closure on every tryInvokeCachedV6GC.
	v6Activation      hostLoopActivation
	v6Dispatch        func(uintptr, uint32, []uint64, []uint64)
	v6StackFenceSet   bool
	v6RootsDetached   atomic.Bool
	v6PendingResTypes []ValType // non-nil while bridging ref return values across LeaveNative
	v6PendingCaptured bool      // true when this invocation actually captured refs into Store.pendingResultRoots

	// Per-instance atomic.wait cancellation state (zero global lock contention).
	atomicWaitMu      sync.Mutex
	atomicWaitHead    *atomicWaitInvocationContext
	atomicWaitCloseCh chan struct{}
	atomicWaitClosed  bool

	// Snapshot / dirty-tracking interval state.
	// cleanSnapValid is true only while this instance's guest state is guaranteed
	// unchanged since matching cleanSnapStateID (via Snapshot, Restore, or Fork).
	// dirtyTrackValid is true only when hardware dirty-page tracking was armed
	// while cleanSnapValid held for dirtyTrackBaseID.
	cleanSnapValid   atomic.Bool
	cleanSnapStateID [32]byte
	dirtyTrackValid  bool
	dirtyTrackBaseID [32]byte
}

// commitGuardedGrowthLocked makes successful private memory.grow effects
// directly accessible to the next native activation. The caller retains the
// native execution lease (or an isolated prepared-entry reservation), so an
// imported backing cannot race another guest while HostBytesChecked extends
// its Go-side committed view. Failures keep the old watermark and fall back to
// the ordinary guard fault on access.
func (in *Instance) commitGuardedGrowthLocked() {
	if !guardedGrowthForImage || in == nil || in.guardCommitPages == 0 || in.jm == nil {
		return
	}
	pages := in.jm.CurrentPages()
	if pages+1 <= in.guardCommitPages {
		return
	}
	if _, err := in.jm.HostBytesChecked(); err == nil {
		in.guardCommitPages = pages + 1
	}
}

func (in *Instance) commitGuardedGrowth() {
	if !guardedGrowthForImage || in == nil || in.guardCommitPages == 0 || in.jm == nil {
		return
	}
	if in.jm.CurrentPages()+1 <= in.guardCommitPages {
		return
	}
	unlock := in.lockInstanceNativeStateForHostAccess()
	in.commitGuardedGrowthLocked()
	unlock()
}

// instanceImportState shares the existing Instance import-state pointer
// between Runtime plugin policy and cold funcref-owner indexes.
type instanceImportState struct {
	pluginGCImportState
	rootAccounting   referenceRootAccounting // RV64 lazy ownership shadow; empty on existing targets
	funcrefImports   atomic.Pointer[funcrefImportContainers]
	importRefEntries []importReferenceEntry  // RV64 immutable wrappers and native attachments
	globalRefEntries []importGlobalReference // RV64 immutable cells and retained descriptor storage
}

func (in *Instance) importGlobalReferences() []importGlobalReference {
	if state := in.importState.Load(); state != nil {
		return state.globalRefEntries
	}
	return nil
}

type importReferenceEntry struct {
	address uint64
	native  *InstanceExport
	host    *HostFuncRef
}

func (in *Instance) importReferenceNative(index int) *InstanceExport {
	entries := in.importReferenceEntries()
	if index < 0 || index >= len(entries) {
		return nil
	}
	return entries[index].native
}

func (in *Instance) importReferenceHost(index int) *HostFuncRef {
	entries := in.importReferenceEntries()
	if index < 0 || index >= len(entries) {
		return nil
	}
	return entries[index].host
}

func (in *Instance) importReferenceEntries() []importReferenceEntry {
	if state := in.importState.Load(); state != nil {
		return state.importRefEntries
	}
	return nil
}

func (in *Instance) ensureImportState() *instanceImportState {
	state := in.importState.Load()
	if state != nil {
		return state
	}
	candidate := new(instanceImportState)
	if in.importState.CompareAndSwap(nil, candidate) {
		return candidate
	}
	return in.importState.Load()
}

// nativeUint64Slots views an arena-backed, 8-byte-aligned byte buffer as native
// value slots. Instance argument and result buffers satisfy both invariants.
func nativeUint64Slots(bytes []byte) []uint64 {
	if len(bytes) == 0 {
		return nil
	}
	return unsafe.Slice((*uint64)(unsafe.Pointer(&bytes[0])), len(bytes)/8)
}

// instanceMemoryDirectory is allocated only after indexed memory execution is
// admitted. Memory 0 stays in Instance.memory/ownsMem so ordinary single-memory
// instances carry only this nil sidecar pointer.
type instanceMemoryDirectory struct {
	memories []*Memory
	owns     []bool
	// Shared backings cannot move and remain attached until physical release.
	// Retaining their handles avoids taking each owner's mutex on host return;
	// their current size must still be read atomically on every refresh.
	sharedBackings []*runtime.JobMemory
	native         []byte     // ABI-sized entries consumed by indexed native code
	invokeMu       sync.Mutex // threaded memory zero: protects reusable Invoke scratch state
	nativeMu       sync.Mutex // threaded memory zero: one mutable native activation per instance
	// Immutable after construction: every entry was initialized from a shared
	// memory32 backing already at its immutable growth ceiling. Kept separate
	// from context reuse: publication/migration still requires full restoration.
	sharedEntriesStable bool
}

type cachedNumericRoute uint8

const (
	cachedNumericUnavailable cachedNumericRoute = iota
	cachedNumericI32
	cachedNumericInteger1
	cachedNumericRegisters
	cachedNumericWrapper
)

// invokeCache memoizes per-export work so hot Invoke loops skip the exports map
// probe and the fat ValType width comparisons on every call. Instance keeps a
// few fixed slots because real AS loops commonly interleave the business export
// with __collect, __pin, or paired request/response exports.
type invokeCache struct {
	export             string
	directEntry        uintptr
	li                 int // local index, or -1-import index for an InstanceExport re-export
	paramSlots         int32
	resultSlots        int32
	slotWide           []bool // parameter slots followed by result slots; false means a 32-bit scalar
	valid              bool
	entryMode          preparedEntryMode
	directIntFast      bool
	numericRoute       cachedNumericRoute
	directFloatFast    bool
	directIntLight     bool
	directIntBounded   bool
	scalarWideMask     uint8 // low bits are scalar widths; mixed direct entries use the tagged FP-bank encoding
	scalarResultWide   bool
	v6FastState        uint8 // 0=unchecked, 1=v6 fast-invoke eligible, 2=ineligible
	hasFuncRefParams   bool
	hasFuncRefResults  bool
	boundedNumericHost bool // immutable signature/binding eligibility; entry still checks execution ownership
	boundedWrapper     bool
	paramWidthClass    scalarSlotWidthClass
	resultWidthClass   scalarSlotWidthClass
	slotIndex          uint8
}

// invokeCacheOverflow exists only when an instance requests more than four
// cache slots. Reentry swaps the whole sidecar to isolate nested cache writes.
type invokeCacheOverflow struct {
	entries []invokeCache
}
