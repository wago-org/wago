// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/binary"
	"fmt"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	wruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// nativeExecutionMu is the initial correctness execution lease: exactly one
// native activation runs process-wide. Cross-instance calls therefore own every
// target basedata region they may rebind without recursive per-memory lock
// ordering. Synchronous host dispatch releases the lease while arbitrary Go code
// runs, then reacquires it and rebinds the exact parked callee before resume.
var (
	nativeExecutionMu    sync.Mutex
	nativeExecutionEpoch uint64 // guarded by nativeExecutionMu; advances on every public native entry
)

const (
	executionFlagIndependent uint32 = 1 << iota
	executionFlagNativeControlShared
	executionFlagImportedGCDomain
	executionFlagDynamicGCDomain
	executionFlagStoreOwnedGCCollector
	executionFlagPreparedActive
	executionFlagNativeScalarLeaf
	executionFlagForeignNativeCalls
	executionFlagThreadedMemory
)

type invocationID uint64

var nextInvocationID atomic.Uint64

func newInvocationID() invocationID {
	for {
		if id := invocationID(nextInvocationID.Add(1)); id != 0 {
			return id
		}
	}
}

// These counts authorize parked callbacks, never native execution. The inline
// entry covers repeated and recursive callbacks in one chain. Overflow entries
// live only as long as overlapping distinct chains; empty maps are released.
type instanceActivations struct {
	// A bounded private Caller dispatcher has one invocation-gate owner. Nested
	// entries restore the previous ID; generic shared activations retain counts
	// below. Atomic publication lets cross-instance reentry observe the owner
	// after a callback publishes its native context to another instance.
	boundedID atomic.Uint64
	mu        sync.Mutex
	id        invocationID
	count     uint64
	invocationReservations
	other map[invocationID]uint64
}

func markNativeActiveID(in *Instance, id invocationID) {
	markNativeActiveState(in.ensurePluginState(), id)
}

func markNativeActiveState(state *instancePluginState, id invocationID) {
	a := &state.activations
	a.mu.Lock()
	defer a.mu.Unlock()
	if (a.count == 0 && a.other[id] == 0) || (a.count != 0 && a.id == id) {
		if a.count == ^uint64(0) {
			panic(invalidHostReference{err: fmt.Errorf("native activation count exhausted")})
		}
		a.id = id
		a.count++
		return
	}
	if a.other == nil {
		a.other = make(map[invocationID]uint64)
	}
	if a.other[id] == ^uint64(0) {
		panic(invalidHostReference{err: fmt.Errorf("native activation count exhausted")})
	}
	a.other[id]++
}

func unmarkNativeActiveID(in *Instance, id invocationID) {
	unmarkNativeActiveState(in.ensurePluginState(), id)
}

func unmarkNativeActiveState(state *instancePluginState, id invocationID) {
	a := &state.activations
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.count != 0 && a.id == id {
		a.count--
		return
	}
	if a.other[id] <= 1 {
		delete(a.other, id)
		if len(a.other) == 0 {
			a.other = nil
		}
	} else {
		a.other[id]--
	}
}

func isNativeActive(in *Instance, id invocationID) bool {
	if in == nil || id == 0 {
		return false
	}
	state := in.pluginState.Load()
	if state == nil {
		return false
	}
	a := &state.activations
	if invocationID(a.boundedID.Load()) == id && state.hostScope.active.Load() != 0 {
		return true
	}
	a.mu.Lock()
	active := (a.id == id && a.count != 0) || a.other[id] != 0
	a.mu.Unlock()
	return active
}

func (l executionLease) memoryBase(in *Instance) uintptr {
	if l.privateContext() {
		return 1
	} // PreparedScalarHost substitutes its private anchor.
	return in.jm.LinMemBase()
}

// beginNativeEntry acquires the serialized execution lease and rebinds this
// instance's pointer context before native code can observe basedata. Memory
// size/growth fields remain backing-owned; invocation control is refreshed by
// the engine entry/resume paths.
func (in *Instance) beginNativeEntry() (executionLease, error) {
	if err := railshotRetryNativeTableRetirement(in); err != nil {
		return executionLease{}, err
	}
	lease, err := in.lockAndBindNativeEntry()
	if err != nil {
		return lease, err
	}
	railshotBindNativeInvocation(in)
	lease.tables, err = railshotAcquireNativeTableTargets(in)
	if err != nil {
		in.unlockNativeEntry(lease)
		return executionLease{}, err
	}
	return lease, nil
}

func (in *Instance) lockAndBindNativeEntry() (executionLease, error) {
	if in.usesIndependentExecution() {
		mu := in.independentNativeExecutionMu()
		mu.Lock()
		if in.usesIndependentExecution() {
			if err := in.bindAndValidateNativeContext(); err != nil {
				mu.Unlock()
				return executionLease{}, err
			}
			return executionLease{local: mu}, nil
		}
		mu.Unlock()
	}
	if in.usesPrivateThreadedExecution() {
		mu := &in.memoryDir.nativeMu
		mu.Lock()
		if err := in.bindAndValidateNativeContext(); err != nil {
			mu.Unlock()
			return executionLease{}, err
		}
		return executionLease{local: mu}, nil
	}
	nativeExecutionMu.Lock()
	nativeExecutionEpoch++
	if err := in.bindAndValidateNativeContext(); err != nil {
		nativeExecutionMu.Unlock()
		return executionLease{}, err
	}
	return executionLease{}, nil
}

// beginCachedBoundedViewEntry shares the private pointer-context observation
// across eligible numeric exports. Callback access and other native entries
// advance the epoch, and publication still transfers ownership to general entry.
func (in *Instance) beginCachedBoundedViewEntry() (executionLease, bool, error) {
	// Invocation admission already serializes the engine and its buffers. The
	// detached proof excludes every guest access to mutable resource basedata.
	if goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64" && armDetachedNumericEnabled {
		if p := in.eng.PreparedScalarHost(); p != nil && p.DetachedNumericContext() {
			return privateNumericExecutionLease(), true, nil
		}
	}
	if in.memoryDir == nil && !in.hasNativeCollector() && !in.threadedMemoryZero && !railshotRequiresNativeOwnerScope(in.c) && in.usesIndependentExecution() {
		state := in.ensurePluginState()
		mu := &state.nativeExecutionMu
		mu.Lock()
		flags := in.executionFlags.Load()
		if flags&executionFlagIndependent != 0 && flags&preparedFastBlocked == 0 {
			version := state.nativeContextVersion.Load()
			reuse := version != 0 && version != ^uint64(0) &&
				state.boundedViewVersion == version && state.boundedViewMemBase == in.jm.LinMemBase()
			if !reuse {
				if err := in.bindAndValidateNativeContext(); err != nil {
					mu.Unlock()
					return executionLease{}, false, err
				}
			}
			railshotBindNativeInvocation(in)
			return executionLease{local: mu}, reuse, nil
		}
		mu.Unlock()
	}
	entry, err := in.beginNativeEntry()
	return entry, false, err
}

// beginNativeEntry keeps ordinary prepared host calls on the same admission
// and revocation protocol as other entries. Only this resolved handle retains
// a context version: generic entries continue to rebind, and any intervening
// bind or guarded host access invalidates this handle's cached observation.
func (fn *WasmFunc) beginNativeEntry() (executionLease, bool, error) {
	in := fn.in
	if err := railshotRetryNativeTableRetirement(in); err != nil {
		return executionLease{}, false, err
	}
	if in.usesIndependentExecution() {
		mu := in.independentNativeExecutionMu()
		mu.Lock()
		if in.usesIndependentExecution() {
			state := in.ensurePluginState()
			version := state.nativeContextVersion.Load()
			// Indexed-memory metadata needs per-entry refresh. For ordinary
			// memory, a changed base also forces a full bind and re-preparation.
			reuse := version != 0 && in.memoryDir == nil &&
				(!nativeCollectorBuilt || in.executionFlags.Load()&(executionFlagImportedGCDomain|executionFlagDynamicGCDomain|executionFlagStoreOwnedGCCollector) == 0) &&
				(in.canReuseParkedNativeContextWithState(version, state) || fn.hasPrivateGCContext() && version != ^uint64(0) && !in.threadedMemoryZero) &&
				fn.hostContextVersion == version &&
				fn.hostMemBase == in.jm.LinMemBase()
			if !reuse {
				if err := in.bindAndValidateNativeContext(); err != nil {
					mu.Unlock()
					return executionLease{}, false, err
				}
			}
			railshotBindNativeInvocation(in)
			if reuse && fn.hasPrivateGCContext() {
				// Reuse only the binding, never the mutable collector validation.
				if err := validateNativeGCEntry(in); err != nil {
					mu.Unlock()
					return executionLease{}, false, err
				}
			}
			fn.hostContextVersion = state.nativeContextVersion.Load()
			lease := executionLease{local: mu}
			tables, err := railshotAcquireNativeTableTargets(in)
			lease.tables = tables
			if err != nil {
				in.unlockNativeEntry(lease)
				return executionLease{}, false, err
			}
			return lease, reuse, nil
		}
		mu.Unlock()
	}
	entry, err := in.beginNativeEntry()
	return entry, false, err
}

func (in *Instance) bindAndValidateNativeContext() error {
	if err := in.bindNativeContext(); err != nil {
		return err
	}
	return validateNativeGCEntry(in)
}

// These images retain the native context ABI for entry control. Every other
// pointer slot is zero for the lifetime of their private basedata.
const controlOnlyNativeContextForImage = standaloneBareImage &&
	!memoriesForImage && !tablesForImage && !globalsForImage && !passiveDataForImage &&
	!passiveElementsForImage && !exceptionTagsForImage && !hostFunctionImportsBuilt &&
	!foreignHostControlForImage && !referenceStoreForImage && !structuralCallKeysForImage &&
	!funcRefContextHeaderForImage && !nativeCollectorFrameRootsBuilt

func (in *Instance) bindNativeContext() error {
	in.invalidateNativeContext()
	ctx := nativeInstanceContextView(in)
	if len(ctx) != wruntime.InstanceContextBytes {
		return fmt.Errorf("native instance context is outside its retained arena")
	}
	if controlOnlyNativeContextForImage {
		in.jm.SetCustomCtx(uintptr(binary.LittleEndian.Uint64(ctx)))
	} else {
		in.jm.BindInstanceContextBytes(ctx)
	}
	railshotSetNativeContextIdentity(in.jm, in.nativeContext)
	if guardedMemoryForImage || memoryImportsForImage {
		in.jm.SetGuardOwner(in.jm.LinMemBase())
	}
	if memoriesForImage {
		return in.refreshMemoryDirectory()
	}
	return nil
}

// A saturated version permanently disables reuse. Nested entries and guarded
// host access must invalidate before changing any pointer/control state.
func (in *Instance) invalidateNativeContext() {
	v := &in.ensurePluginState().nativeContextVersion
	for {
		previous := v.Load()
		if previous == ^uint64(0) || v.CompareAndSwap(previous, previous+1) {
			return
		}
	}
}

// Host return can reuse private control while refreshing shared-memory entries.
// Collector-owned context still needs the full bind after every callback.
func (in *Instance) parkedHostControlReusable() bool {
	return !in.hostCallNeedsGCSuspension()
}

func (in *Instance) canReuseParkedNativeContext(version uint64) bool {
	return in.canReuseParkedNativeContextWithState(version, in.ensurePluginState())
}

func (in *Instance) canReuseParkedNativeContextWithState(version uint64, state *instancePluginState) bool {
	// Independent admission excludes imported resources. Exporting a resource
	// or native function revokes it. GC and threaded memory remain conservative:
	// their shared owners can change native state outside this instance's entry.
	return version != ^uint64(0) && in.usesIndependentExecution() &&
		!in.hasNativeCollector() && !in.threadedMemoryZero &&
		state.nativeContextVersion.Load() == version
}

// refreshMemoryDirectory rebinds the instance-owned indexed-memory directory
// and synchronizes every entry while the process-wide native execution lease is
// held. This makes shared memory tenants safe without copying the whole basedata.
func (in *Instance) refreshMemoryDirectory() error {
	dir := in.memoryDir
	if dir == nil {
		return nil
	}
	if len(dir.native) < len(dir.memories)*abi.MemoryDirEntryBytes {
		return fmt.Errorf("indexed memory directory is truncated")
	}
	for i, memory := range dir.memories {
		if memory == nil {
			return fmt.Errorf("indexed memory %d is unavailable", i)
		}
		var jm *wruntime.JobMemory
		if i < len(dir.sharedBackings) {
			jm = dir.sharedBackings[i]
		}
		shared := jm != nil
		if !shared {
			jm = memory.jobMemory()
			shared = in.c.memoryDef(i).Shared
		}
		if jm == nil {
			return fmt.Errorf("indexed memory %d owner is closed", i)
		}
		entry := dir.native[i*abi.MemoryDirEntryBytes:]
		if (guardedMemoryForImage || memoryImportsForImage) && !shared {
			jm.SetGuardOwner(in.jm.LinMemBase())
		}
		pages := jm.CurrentPages()
		binary.LittleEndian.PutUint64(entry[abi.MemoryDirBaseOffset:], uint64(jm.LinMemBase()))
		binary.LittleEndian.PutUint64(entry[abi.MemoryDirCurrentBytesOffset:], uint64(pages)<<jm.PageSizeLog2())
		binary.LittleEndian.PutUint32(entry[abi.MemoryDirCurrentPagesOffset:], pages)
	}
	in.jm.SetMemoryDirPtr(uintptr(unsafe.Pointer(&dir.native[0])))
	return nil
}

func (l executionLease) unlockExecution() {
	if l.privateContext() {
		return
	}
	err := railshotRetireNativeTableTargets(l.tables)
	if l.local != nil {
		l.local.Unlock()
	} else {
		nativeExecutionMu.Unlock()
	}
	if err != nil {
		panic(invalidHostReference{err: err})
	}
	railshotReleaseNativeTableTargets(l.tables)
}

// unlockNativeEntry releases the mutex held after a host callback returns. A
// resource published while an independent activation is parked revokes local
// execution and makes the callback migrate to the process-wide mutex.
func (in *Instance) unlockNativeEntry(l executionLease) {
	if l.privateContext() {
		return
	}
	if l.local != nil && !in.usesPrivateThreadedExecution() && !in.usesIndependentExecution() {
		err := railshotRetireNativeTableTargets(l.tables)
		nativeExecutionMu.Unlock()
		if err != nil {
			panic(invalidHostReference{err: err})
		}
		railshotReleaseNativeTableTargets(l.tables)
		return
	}
	l.unlockExecution()
}

func (in *Instance) independentNativeExecutionMu() *sync.Mutex {
	if in.memoryDir != nil {
		return &in.memoryDir.nativeMu
	}

	return &in.ensurePluginState().nativeExecutionMu
}

func (in *Instance) usesIndependentExecution() bool {
	if in == nil {
		return false
	}
	flags := in.executionFlags.Load()

	return flags&executionFlagIndependent != 0 && flags&executionFlagNativeControlShared == 0
}

// Sharing linear memory leaves each instance's control private. Exporting or
// importing native callables also shares basedata and parked control frames;
// those graphs use the process-wide lease until native contexts are isolated.
func (in *Instance) usesPrivateThreadedExecution() bool {
	if !sharedMemoryRuntimeBuilt || in == nil {
		return false
	}
	flags := in.executionFlags.Load()
	return (in.threadedMemoryZero || flags&executionFlagThreadedMemory != 0) && flags&(executionFlagNativeControlShared|executionFlagForeignNativeCalls) == 0
}

func (in *Instance) prepareThreadedExecution(threadedControl, collectorShared bool) {
	c := in.c
	memoryCount := c.memoryCount()
	sharedMemory := threadedControl
	for i := 1; !sharedMemory && i < memoryCount; i++ {
		sharedMemory = c.memoryDef(i).Shared
	}
	if !sharedMemory {
		if !atomicBlockingWaitRuntimeBuilt {
			return
		}
		foreignWait := tableImportsForImage && c.tableImportCount() != 0
		for i := 0; !foreignWait && i < len(c.Imports); i++ {
			if exp, ok := in.imports[c.functionImportBindingKey(i)].(*InstanceExport); ok && exp != nil && exp.inst != nil && exp.inst.needsAtomicWaitContext() {
				foreignWait = true
			}
		}
		if foreignWait {
			in.executionFlags.Store(in.executionFlags.Load() | executionFlagForeignNativeCalls)
		}
		return
	}
	flags := in.executionFlags.Load() | executionFlagThreadedMemory
	foreign := collectorShared || c.needsFuncRefContext() || tableImportsForImage && c.tableImportCount() != 0
	for _, global := range c.GlobalImports {
		// A private memory backing does not make an imported cell private.
		foreign = foreign || global.Mutable
	}
	for i := 0; !foreign && i < memoryCount; i++ {
		def := c.memoryDef(i)
		// Ordinary imported backing can alias a host accessor or another
		// instance. Its non-atomic accesses need the shared lease.
		foreign = def.ImportKey != "" && !def.Shared
	}
	for i := 0; !foreign && i < len(c.Imports); i++ {
		_, foreign = in.imports[c.functionImportBindingKey(i)].(*InstanceExport)
	}
	if foreign {
		flags = flags&^executionFlagIndependent | executionFlagForeignNativeCalls
	}
	in.executionFlags.Store(flags)
}

func (in *Instance) markNativeControlShared() {
	state := in.ensurePluginState()
	state.invokeMu.revokeFast()
	var localMu *sync.Mutex
	var retainedGate *preparedHostLeaseGate
	state.nativeShareMu.Lock()
	if in.usesIndependentExecution() || in.usesPrivateThreadedExecution() {
		if gate := state.preparedHostGate; gate != nil {
			retainedGate = gate
		} else {
			localMu = in.independentNativeExecutionMu()
			localMu.Lock()
		}
	}
	for {
		flags := in.executionFlags.Load()
		if flags&executionFlagNativeControlShared != 0 ||
			in.executionFlags.CompareAndSwap(flags, flags|executionFlagNativeControlShared) {
			break
		}
	}
	if retainedGate != nil && retainedGate.active.Load() {
		mu := in.independentNativeExecutionMu()
		mu.Lock()
		mu.Unlock()
	} else if localMu != nil {
		localMu.Unlock()
	}
	state.nativeShareMu.Unlock()
	// Publishing the shared bit prevents new specialized entries. Do not return
	// a shareable resource until the previous fast activation has left native
	// code. The gate notification closes the check/wait race without spinning.
	if in.executionFlags.Load()&executionFlagPreparedActive != 0 {
		gate := &state.invokeMu
		gate.mu.Lock()
		for in.executionFlags.Load()&executionFlagPreparedActive != 0 {
			slow := gate.slowStateLocked()
			if slow.changed == nil {
				slow.changed = make(chan struct{})
			}
			changed := slow.changed
			gate.mu.Unlock()
			<-changed
			gate.mu.Lock()
		}
		gate.mu.Unlock()
	}
}

func (in *Instance) nativeControlIsShared() bool {
	return in != nil && in.executionFlags.Load()&executionFlagNativeControlShared != 0
}

func (in *Instance) lockThreadedInstanceState() *sync.Mutex {
	if !sharedMemoryRuntimeBuilt || in == nil || (!in.threadedMemoryZero && in.executionFlags.Load()&executionFlagThreadedMemory == 0) {
		return nil
	}
	in.memoryDir.invokeMu.Lock()
	return &in.memoryDir.invokeMu
}

func (in *Instance) lockInstanceNativeStateForHostAccess() func() {
	return in.acquireInstanceNativeStateForHostAccess().Unlock
}

// lockNativeExecutionMuOnly serializes with native execution on the same
// instance/shared mutex without revoking the private cached GC entry or
// invalidating the bound native context (used by post-invoke global-root sync).
func (in *Instance) lockNativeExecutionMuOnly() func() {
	if in.usesIndependentExecution() {
		mu := in.independentNativeExecutionMu()
		mu.Lock()
		if in.usesIndependentExecution() {
			return mu.Unlock
		}
		mu.Unlock()
	}
	if in != nil && in.usesPrivateThreadedExecution() {
		mu := &in.memoryDir.nativeMu
		mu.Lock()
		if in.usesPrivateThreadedExecution() {
			return mu.Unlock
		}
		mu.Unlock()
	}
	mu := &nativeExecutionMu
	mu.Lock()
	return mu.Unlock
}

func (in *Instance) acquireInstanceNativeStateForHostAccess() *sync.Mutex {
	in.revokePrivateGCEntry()
	if in.usesIndependentExecution() {
		mu := in.independentNativeExecutionMu()
		mu.Lock()
		if in.usesIndependentExecution() {
			in.invalidateNativeContext()
			return mu
		}
		mu.Unlock()
	}
	if in != nil && in.usesPrivateThreadedExecution() {
		mu := &in.memoryDir.nativeMu
		mu.Lock()
		if in.usesPrivateThreadedExecution() {
			in.invalidateNativeContext()
			return mu
		}
		mu.Unlock()
	}
	mu := &nativeExecutionMu
	mu.Lock()
	if in != nil {
		in.invalidateNativeContext()
	}
	return mu
}

// lockNativeExecutionForHostAccess serializes direct host access to native-visible
// global cells with guest execution without rebinding any instance context. Host
// callbacks may call this safely because synchronous dispatch releases the native
// execution lease before arbitrary Go code runs. Lock order while this guard is
// held is nativeExecutionMu -> globalOwner.mu -> referenceStore.mu -> Instance.lifeMu;
// no container lock may be held while acquiring the guard.
func lockNativeExecutionForHostAccess() func() {
	nativeExecutionMu.Lock()
	return nativeExecutionMu.Unlock
}

func (in *Instance) callNativeAsync(entry uintptr, prepared bool) error {
	return in.callNativeAsyncWithTrap(entry, prepared, in.trap)
}

// callNativeAsyncWithTrap enters this instance while preserving an outer
// caller's trap cell across a Go-level re-export delegation.
func (in *Instance) callNativeAsyncWithTrap(entry uintptr, prepared bool, activeTrap []byte) error {
	locked, err := in.beginNativeEntry()
	if err != nil {
		return err
	}
	defer locked.unlockExecution()
	if prepared {
		if err := refreshNativeControl(true, in.eng, in.jm, activeTrap); err != nil {
			return err
		}
		return in.decorateTrap(in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), activeTrap, in.results))
	}
	return in.decorateTrap(callNative(in.c, in.eng, in.jm, true, entry, in.serArgs, activeTrap, in.results))
}

type preparedEntryMode uint8

const preparedPrivateGlobalsSupported = goruntime.GOOS == "linux" && (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64") ||
	goruntime.GOOS == "darwin" && goruntime.GOARCH == "arm64"

const (
	preparedEntryGeneral preparedEntryMode = iota
	preparedEntryPrivate
	preparedEntryIsolated
)

func (in *Instance) preparedEntryMode() preparedEntryMode {
	return in.preparedEntryModeFor(false)
}

// preparedMemoryFreeEntryMode is reserved for entries whose compiler metadata
// proves they cannot access linear memory. Signal-backed bounds checks do not
// participate in such an entry, so they need not force the general guarded
// adapter. All ownership, table, GC, import, and shared-control exclusions stay
// identical to ordinary prepared entry.
func (in *Instance) preparedMemoryFreeEntryMode() preparedEntryMode {
	return in.preparedEntryModeFor(true)
}

func (in *Instance) preparedEntryModeFor(memoryFree bool) preparedEntryMode {
	if in.isolatedNativeScalarLeaf() {
		return preparedEntryIsolated
	}
	if in == nil || in.c == nil || in.memoryDir != nil || in.nativeControlIsShared() || in.syncMode ||
		railshotRequiresNativeOwnerScope(in.c) {
		return preparedEntryGeneral
	}
	if memoriesForImage && in.memory != nil {
		if !in.ownsMem {
			return preparedEntryGeneral
		}
		_, shared := in.memory.importShape()
		if shared {
			return preparedEntryGeneral
		}
	}
	privateRefStore := in.refStore == nil || in.refStore.private
	isolatedTables := privateRefStore && in.tableDescPtr != 0 && in.c.preparedIsolatedTables &&
		!in.c.needsFuncRefContextHeader
	// With no global imports or exports, every cell belongs solely to this
	// instance. Publishing a callable still revokes isolated admission.
	privateGlobals := len(in.globalCells) == 0 || preparedPrivateGlobalsSupported &&
		len(in.c.GlobalImports) == 0 && len(in.c.GlobalExports) == 0 && len(in.c.customInstructions) == 0
	if privateGlobals && (in.tableDescPtr == 0 || isolatedTables) && !in.hasNativeCollector() &&
		in.c.NumImports == 0 && (!in.c.needsFuncRefContext() || isolatedTables) {
		if !memoryFree && in.c.boundsMode == BoundsChecksSignalsBased && in.tableDescPtr != 0 {
			return preparedEntryGeneral
		}
		return preparedEntryIsolated
	}
	if !memoryFree && in.c.boundsMode == BoundsChecksSignalsBased {
		return preparedEntryGeneral
	}
	return preparedEntryPrivate
}

func (in *Instance) preparedPrivateEligible() bool {
	return in.preparedEntryMode() != preparedEntryGeneral
}

// preparedIsolatedEligible identifies instances whose native execution has no
// process-visible state that direct host access or another instance can observe.
// WasmFunc already forbids concurrent calls on one Instance; each such
// instance owns its Engine, stack, trap cell, argument/result buffers, and memory.
func (in *Instance) preparedIsolatedEligible() bool {
	return in.preparedEntryMode() == preparedEntryIsolated
}

// Shared control requires native locking/rebinding. Imported, dynamic, and
// store-owned GC domains require general GC admission, even for numeric exports.
// Non-private domains are registered before public entry. Late boundary stores
// are private; an isolated module has no collector or imports to attach there.
// Resource sharing revokes direct gate admission before setting the shared bit.
const preparedFastBlocked = executionFlagNativeControlShared | executionFlagImportedGCDomain | executionFlagDynamicGCDomain | executionFlagStoreOwnedGCCollector

// Reservation and ownership revocation use the same atomic word. Thus a
// revoker either prevents entry or waits for its reservation to finish. The
// invocation gate permits only one fast activation per instance. Private paths
// acquire the global lease first, since a revoker can already own that lease.
func (in *Instance) lockPreparedFastState() bool {
	const blocked = preparedFastBlocked | executionFlagPreparedActive
	for {
		flags := in.executionFlags.Load()
		if flags&blocked != 0 {
			return false
		}
		if in.executionFlags.CompareAndSwap(flags, flags|executionFlagPreparedActive) {
			return true
		}
	}
}

func (in *Instance) unlockPreparedFastState() {
	for {
		flags := in.executionFlags.Load()
		if !in.executionFlags.CompareAndSwap(flags, flags&^executionFlagPreparedActive) {
			continue
		}
		if flags&executionFlagNativeControlShared != 0 {
			gate := &in.ensurePluginState().invokeMu
			gate.mu.Lock()
			if slow := gate.slow; slow != nil && slow.changed != nil {
				close(slow.changed)
				slow.changed = nil
				slow.revocationWaiters = false
				gate.updateWaiterBitLocked()
			}
			gate.mu.Unlock()
		}
		return
	}
}

func (in *Instance) callPreparedPrivate(entry uintptr, activeTrap []byte) error {
	if railshotRequiresNativeOwnerScope(in.c) {
		return in.callNativeAsyncWithTrap(entry, true, activeTrap)
	}
	nativeExecutionMu.Lock()
	if !in.lockPreparedFastState() {
		nativeExecutionMu.Unlock()
		return in.callNativeAsyncWithTrap(entry, true, activeTrap)
	}
	defer in.unlockPreparedFastState()
	nativeExecutionEpoch++
	defer nativeExecutionMu.Unlock()
	if err := validateNativeGCEntry(in); err != nil {
		return err
	}
	if err := refreshNativeControl(true, in.eng, in.jm, activeTrap); err != nil {
		return err
	}
	railshotSetNativeContextIdentity(in.jm, in.nativeContext)
	railshotBindNativeInvocation(in)
	return in.decorateTrap(in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), activeTrap, in.results))
}

func (in *Instance) callPreparedIsolated(entry uintptr, activeTrap []byte, reserved, bounded bool) error {
	if railshotRequiresNativeOwnerScope(in.c) {
		return in.callNativeAsyncWithTrap(entry, true, activeTrap)
	}
	if !reserved {
		if !in.lockPreparedFastState() {
			if syncHostControlForImage && in.syncMode {
				return in.callNativeSyncWithTrapContext(entry, activeTrap, nil)
			}
			return in.callNativeAsyncWithTrap(entry, true, activeTrap)
		}
		defer in.unlockPreparedFastState()
	}
	railshotSetNativeContextIdentity(in.jm, in.nativeContext)
	railshotBindNativeInvocation(in)
	// Isolated ownership keeps the instantiation-time trap binding intact.
	// A publisher must first revoke this reservation before sharing control.
	if bounded && preparedBoundedWrapperSchedulerSupported {
		return in.decorateTrap(in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), activeTrap, in.results))
	}
	return in.decorateTrap(in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), activeTrap, in.results))
}

// tryPreparedDirect reserves both invocation ownership and private entry. The
// caller holds a lifetime lease and has the compiler's direct-entry proof plus
// the immutable isolated module shape: no imports/host calls, collector, global
// cells, external memory, or externally reachable function context. A scalar
// signature alone is not sufficient. Non-private GC domains are registered
// during construction; late private stores cannot add GC to this module shape.
// Resource export revokes this gate before publishing shared ownership. Direct
// memory-free code uses its own engine and cannot need native context rebinding.
func (in *Instance) tryPreparedDirect() bool {
	gate := &in.ensurePluginState().invokeMu
	if !gate.state.CompareAndSwap(0, invocationGateHeld|invocationGateFast) {
		return false
	}
	if !in.preparedFastStateValid() {
		gate.Unlock()
		return false
	}
	return true
}
