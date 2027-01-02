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
	"fmt"
	"reflect"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/internal/runtimebridge"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

const foreignHostControlForImage = buildfeatures.StandaloneForeignHostControl

// hostControlInstances maps stable off-heap control-frame addresses to the
// physically live instance that owns the frame. Native code publishes the exact
// active frame when it parks, so cross-instance host dispatch uses the callee's
// import namespace and HostModule rather than the public root's.
var hostControlInstances sync.Map // map[uintptr]*Instance

// hostInvocationContexts carries the public root's callback identity across a
// native cross-instance transfer. Nested entries can bind a private control
// frame; foreign roots sharing a producer carry their identity explicitly.
type hostInvocationContext struct {
	//lint:ignore U1000 fields are used only by wago_profile builds; the ordinary placeholder is empty
	profileInvocationState
	gcActivation  gcHostActivationToken
	id            invocationID
	reservation   pluginReservation
	parent        context.Context
	callbackScope *hostCallScope
	scope         *hostCallScope
	// Keep the Instance rooted while avoiding its reflection graph in TinyGo
	// images that share the callback metadata types.
	reentryOwner unsafe.Pointer
}

// resolvedHostCall accepts identity derived by the runtime while its native
// lease is held. The callee must not replace the public root ID with its own ID.
type resolvedHostCall func(uintptr, uint32, []uint64, []uint64, hostInvocationContext)

func (c hostInvocationContext) empty() bool {
	return c.id == 0 && !hasPluginReservation(c.reservation) && c.parent == nil && c.callbackScope == nil && c.scope == nil && c.reentryOwner == nil && c.profileSession() == nil
}

// Sharding by control frame keeps unrelated host invocations independent.
// Typed entries retain invocation roots without boxing a value on every bind.
const hostInvocationContextShardCount = 16
const maxRetainedHostInvocationContexts = 64

type hostInvocationContextShard struct {
	mu            sync.RWMutex
	entries       map[uintptr]hostInvocationContext
	resetWhenIdle bool
}

type hostInvocationContextRegistry [hostInvocationContextShardCount]hostInvocationContextShard

var hostInvocationContexts hostInvocationContextRegistry

func (r *hostInvocationContextRegistry) shard(ctrl uintptr) *hostInvocationContextShard {
	// Control frames are arena allocations, with little entropy in low bits.
	return &r[(ctrl>>12^ctrl>>19)&(hostInvocationContextShardCount-1)]
}

func (r *hostInvocationContextRegistry) Load(ctrl uintptr) (hostInvocationContext, bool) {
	shard := r.shard(ctrl)
	shard.mu.RLock()
	value, ok := shard.entries[ctrl]
	shard.mu.RUnlock()
	return value, ok
}

func (r *hostInvocationContextRegistry) swap(ctrl uintptr, next hostInvocationContext) (hostInvocationContext, bool) {
	shard := r.shard(ctrl)
	shard.mu.Lock()
	if shard.entries == nil {
		shard.entries = make(map[uintptr]hostInvocationContext)
	}
	previous, loaded := shard.entries[ctrl]
	shard.entries[ctrl] = next
	if len(shard.entries) > maxRetainedHostInvocationContexts {
		shard.resetWhenIdle = true
	}
	shard.mu.Unlock()
	return previous, loaded
}

func (r *hostInvocationContextRegistry) Delete(ctrl uintptr) {
	shard := r.shard(ctrl)
	shard.mu.Lock()
	delete(shard.entries, ctrl)
	if shard.resetWhenIdle && len(shard.entries) == 0 {
		shard.entries = nil
		shard.resetWhenIdle = false
	}
	shard.mu.Unlock()
}

// An empty count proves the map has no active bindings. Increment before
// publishing and decrement after restoring so readers may conservatively take
// the map path during transitions but never miss a published context.
var activeHostInvocationBindings atomic.Int64

// Nonblocking internal helpers use the active invocation directly.
const hostInvocationBindingsForImage = foreignHostControlForImage || atomicBlockingWaitRuntimeBuilt || codeProfileEnabled

func hasHostInvocationBindings() bool {
	return hostInvocationBindingsForImage && activeHostInvocationBindings.Load() != 0
}

// hostLoopActivation belongs to one Go native-entry/host-resume loop. The
// invocation gate keeps the root identity/reservation stable, and the parent
// binding spans this loop. Nested entries get distinct values and control
// frames. This cache is neither execution ownership nor callback authority.
type hostLoopActivation struct {
	root                        *Instance
	ctrl                        uintptr
	invocation                  hostInvocationContext
	state                       *instancePluginState
	entryNativeMu               *sync.Mutex
	preparedMigration           *atomic.Bool
	parkedNativeContextReusable bool
}

func (a *hostLoopActivation) stateFor(active *Instance) *instancePluginState {
	if active == a.root && a.state != nil {
		return a.state
	}
	state := active.ensurePluginState()
	if active == a.root {
		a.state = state
	}
	return state
}

// The segment proof excludes guest references, helpers and foreign native
// callees. The sole ordinary Caller binding still receives the complete scope
// and reentry authority, but needs no collector-root translation or namespace
// resolution on each callback. Shared or revoked execution keeps generic
// dispatch responsible for its lease.
func (a *hostLoopActivation) dispatchBoundedHostView(args, results []uint64) {
	mu := a.localNativeMu()
	if mu == nil {
		a.dispatch(a.ctrl, 0, args, results)
		return
	}
	active := a.root
	invocation := a.context(active)
	lease := a.parkIndependentHostCallbackWithMu(a.ctrl, mu)
	defer lease.resume(a)
	previousID := a.state.activations.boundedID.Load()
	a.state.activations.boundedID.Store(uint64(invocation.id))
	defer a.state.activations.boundedID.Store(previousID)
	binding := &active.syncHosts[0]
	scope := &a.state.hostScope
	generation, parent := scope.beginGeneration(invocation.parent)
	caller := instanceHostModule{
		in: active, scope: scope, generation: generation, parentGeneration: parent,
		invocationID: invocation.id, reservation: invocation.reservation, exact: binding.exact,
	}
	scope.bindReentryOwner(generation, invocation.parent, invocation.reentryOwner)
	defer scope.end(generation, parent)
	binding.fn.(CallerHostCallFunc)(Caller{instanceHostModule: caller}, HostCall{
		params: compactHostSlots(args), results: compactHostSlots(results), sig: binding.sig, exact: binding.exact,
	})
}

func (a *hostLoopActivation) context(active *Instance) hostInvocationContext {
	if a.invocation.id != 0 && a.ctrl == offHeapSlicePtr(a.root.ctrl) {
		return a.invocation
	}
	return a.resolveContext(active)
}

func (a *hostLoopActivation) resolveContext(active *Instance) hostInvocationContext {
	invocation := activeHostInvocationContext(a.root)
	if a.root != nil && a.ctrl != 0 && a.ctrl == offHeapSlicePtr(a.root.ctrl) && invocation.id != 0 {
		a.invocation = invocation
	}
	if invocation.empty() {
		// An active callee's identity must never become a cached public root.
		invocation = activeHostInvocationContext(active)
	}
	return invocation
}

func currentHostInvocationContext(ctrl uintptr, in *Instance) hostInvocationContext {
	if hasHostInvocationBindings() {
		if value, ok := hostInvocationContexts.Load(ctrl); ok {
			return value
		}
	}
	if in != nil {
		if id := in.currentInvocationID(); id != 0 {
			return hostInvocationContext{id: id, reservation: currentInvocationReservation(in)}
		}
	}
	return hostInvocationContext{}
}

func activeHostInvocationContext(in *Instance) hostInvocationContext {
	if in == nil {
		return hostInvocationContext{}
	}
	return currentHostInvocationContext(offHeapSlicePtr(in.ctrl), in)
}

// A binding belongs to one active scope. Restoring it clears any retained
// context and makes a second restore of the same binding a no-op.
type hostInvocationBinding struct {
	ctrl     uintptr
	previous hostInvocationContext
	loaded   bool
}

func bindHostInvocationContext(ctrl uintptr, next hostInvocationContext) hostInvocationBinding {
	if !hostInvocationBindingsForImage || ctrl == 0 || next.empty() {
		return hostInvocationBinding{}
	}
	activeHostInvocationBindings.Add(1)
	previous, loaded := hostInvocationContexts.swap(ctrl, next)
	return hostInvocationBinding{ctrl: ctrl, previous: previous, loaded: loaded}
}

func (b *hostInvocationBinding) restore() {
	if b.ctrl == 0 {
		return
	}
	if b.loaded {
		hostInvocationContexts.swap(b.ctrl, b.previous)
	} else {
		hostInvocationContexts.Delete(b.ctrl)
	}
	activeHostInvocationBindings.Add(-1)
	*b = hostInvocationBinding{}
}

func bindHostInvocationParent(in *Instance, parent context.Context) hostInvocationBinding {
	if !hostInvocationBindingsForImage || in == nil {
		return hostInvocationBinding{}
	}
	ctrl := offHeapSlicePtr(in.ctrl)
	inherited := false
	if hasHostInvocationBindings() {
		_, inherited = hostInvocationContexts.Load(ctrl)
	}
	if parent == nil && !inherited {
		return hostInvocationBinding{}
	}
	invocation := currentHostInvocationContext(ctrl, in)
	invocation.parent = parent
	if codeProfileEnabled {
		invocation = inheritProfileContext(invocation, parent)
	}
	return bindHostInvocationContext(ctrl, invocation)
}

func registerHostControl(in *Instance) error {
	if in == nil || len(in.ctrl) == 0 || len(in.ctrl) < coreruntime.HostCtrlFrameBytes {
		return fmt.Errorf("invalid synchronous host control frame")
	}
	ptr := offHeapSlicePtr(in.ctrl)
	if foreignHostControlForImage {
		if _, loaded := hostControlInstances.LoadOrStore(ptr, in); loaded {
			return fmt.Errorf("duplicate synchronous host control frame %x", ptr)
		}
	}
	// Arena addresses are intentionally recycled after an instance closes. A
	// completed binding must never let the next owner at that address inherit
	// its invocation identity, even if an earlier unwind missed its normal
	// delete. The live-control check above makes this safe: a duplicate owner
	// returns without touching the active instance's context.
	hostInvocationContexts.Delete(ptr)
	if err := coreruntime.RegisterHostCtrlFrame(in.ctrl); err != nil {
		if foreignHostControlForImage {
			hostControlInstances.Delete(ptr)
		}
		return fmt.Errorf("register runtime synchronous host control frame: %w", err)
	}
	if hostFunctionImportsBuilt && coreruntime.NativeScalarLeafSupported && !codeProfileEnabled && in.c.nativeScalarLeafAllowed() {
		binding := in.nativeScalarLeafAliases()
		if binding != nil {
			params := uint32(1)
			var fn any = (func(int32) int32)(binding.typedI32)
			if binding.scalarKind == syncHostTypedI32x2 {
				params = 2
				fn = (func(int32, int32) int32)(binding.typedI32x2)
			}
			admitted, err := coreruntime.RegisterNativeScalarLeaf(runtimebridge.GrantHostScalarCall(), in.ctrl, fn, params)
			if err != nil {
				coreruntime.UnregisterHostCtrlFrame(in.ctrl)
				if foreignHostControlForImage {
					hostControlInstances.Delete(ptr)
				}
				return err
			}
			if admitted {
				if dispatch := in.jm.ImportDispatchPtr(); dispatch != 0 {
					cells := unsafe.Slice((*byte)(offHeapPtr(dispatch)), len(in.syncHosts)*coreruntime.ImportDispatchEntryBytes)
					for i := range in.syncHosts {
						cell := cells[i*coreruntime.ImportDispatchEntryBytes : (i+1)*coreruntime.ImportDispatchEntryBytes]
						coreruntime.BindNativeScalarLeafImport(runtimebridge.GrantHostScalarCall(), in.ctrl, cell)
					}
				}
				for {
					flags := in.executionFlags.Load()
					if flags&executionFlagNativeScalarLeaf != 0 || in.executionFlags.CompareAndSwap(flags, flags|executionFlagNativeScalarLeaf) {
						break
					}
				}
			}
		}
	}

	if err := railshotRegisterNativeHostOwner(in); err != nil {
		coreruntime.UnregisterHostCtrlFrame(in.ctrl)
		if foreignHostControlForImage {
			hostControlInstances.Delete(ptr)
		}
		return err
	}
	return nil
}

func unregisterHostControl(in *Instance) {
	if !syncHostControlForImage || in == nil || len(in.ctrl) == 0 {
		return
	}
	if foreignHostControlForImage {
		railshotUnregisterNativeHostOwner(in)
		ptr := offHeapSlicePtr(in.ctrl)
		if current, ok := hostControlInstances.Load(ptr); ok && current == in {
			hostControlInstances.Delete(ptr)
			hostInvocationContexts.Delete(ptr)
		}
	}
	coreruntime.UnregisterHostCtrlFrame(in.ctrl)
}

func offHeapSlicePtr(b []byte) uintptr {
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

// dispatchSynchronousHostCall routes the common root-instance host call without
// touching the process-wide registry. A cross-instance callee falls back to the
// active control-frame lookup published by its native host stub.
func (root *Instance) dispatchSynchronousHostCall(ctrl uintptr, importIdx uint32, args, results []uint64) {
	activation := hostLoopActivation{root: root}
	if root != nil {
		activation.ctrl = offHeapSlicePtr(root.ctrl)
	}
	activation.dispatch(ctrl, importIdx, args, results)
}

func (a *hostLoopActivation) dispatch(ctrl uintptr, importIdx uint32, args, results []uint64) {
	// The exact type helper only reads retained descriptor/type metadata. It
	// cannot collect, invoke host code, or change an owner edge, so its existing
	// entry lease remains current. Other portals still refresh before resume.
	if railshotNativeContextTrapABI() && !(functionSubtypeHelperForImage && importIdx == functionSubtypeDispatchIndex) {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	root := a.root
	active := root
	if root == nil || ctrl != offHeapSlicePtr(root.ctrl) {
		active = nil
		if buildfeatures.StandaloneNativeStackHostControl || foreignHostControlForImage {
			active = railshotResolveNativeHostControl(root, ctrl)
		}
		if foreignHostControlForImage && active == nil {
			value, known := hostControlInstances.Load(ctrl)
			if known {
				active, _ = value.(*Instance)
			}
		}
		if active == nil {
			panic(invalidHostReference{err: fmt.Errorf("host control frame %x has no live instance", ctrl)})
		}
	}
	if atomicWaitRuntimeBuilt && importIdx&shared.AtomicWaitDispatchBit != 0 {
		if codeProfileEnabled && a.invocation.profileSession() != nil {
			span := a.profileHelper(active, "atomic-wait-helper", int(importIdx&^shared.AtomicWaitDispatchBit))
			defer finishProfileBoundary(span, nil)
		}
		if importIdx&(gcStructDispatchBit|hostFuncRefDispatchBit) != 0 {
			panic(atomicWaitHelperError{err: fmt.Errorf("invalid overlapping atomic helper dispatch index %#x", importIdx)})
		}
		helper := importIdx &^ shared.AtomicWaitDispatchBit
		blocking := atomicBlockingWaitRuntimeBuilt && atomicBlockingWaitHelper(helper) &&
			(len(args) == 4 || indexedAtomicHelperForImage && len(args) == 5) && int64(args[2]) != 0
		if blocking && root != nil && !root.usesPrivateThreadedExecution() && !root.usesIndependentExecution() {
			a.dispatchSharedAtomicWait(active, ctrl, helper, args, results)
		} else {
			active.dispatchAtomicWaitHelper(helper, args, results)
		}
		return
	}
	if foreignHostControlForImage && active != root {
		a.dispatchForeignControl(active, ctrl, importIdx, args, results)
		return
	}
	a.dispatchActive(active, ctrl, importIdx, args, results)
}

// Foreign callables can park multiple roots on the same producer control frame.
// Save its resumable register prefix while the execution lease is held and
// restore it after dispatch has reacquired that lease. Root-only calls avoid
// this additional frame and copy.
func (a *hostLoopActivation) dispatchForeignControl(active *Instance, ctrl uintptr, importIdx uint32, args, results []uint64) {
	control := (*parkedHostRegisters)(offHeapPtr(ctrl))
	saved := *control
	defer func() { *control = saved }()
	a.dispatchActive(active, ctrl, importIdx, args, results)
}

func (a *hostLoopActivation) dispatchActive(active *Instance, ctrl uintptr, importIdx uint32, args, results []uint64) {
	if lazyCompilationSupported && importIdx&shared.LazyCompileDispatchBit != 0 && active.c.isLazy() {
		slot := int(importIdx &^ shared.LazyCompileDispatchBit)
		localIdx := slot >> 1
		if err := active.c.ensureLazyCompiled1(localIdx); err != nil {
			panic(err)
		}
		if slot&1 == 0 {
			results[0] = uint64(active.base + uintptr(internalEntryOffset(active.c.InternalEntry[localIdx])))
		} else {
			results[0] = uint64(active.base + uintptr(active.c.Entry[localIdx]))
		}
		return
	}
	if tierUpCompilationSupported && importIdx&shared.TierUpDispatchBit != 0 && active.c.isTierUp() {
		localIdx := int(importIdx &^ shared.TierUpDispatchBit)
		addr, err := active.c.lazyState().tierUpFunc(localIdx)
		if err != nil {
			panic(err)
		}
		results[0] = uint64(addr)
		return
	}
	root := a.root
	if functionSubtypeHelperForImage && importIdx == functionSubtypeDispatchIndex {
		if codeProfileEnabled && a.invocation.profileSession() != nil {
			span := a.profileHelper(active, "gc-helper", gcFuncRefTest)
			defer finishProfileBoundary(span, nil)
		}
		active.dispatchGCFunctionRefTest(root, args, results)
		return
	}
	if nativeCollectorBuilt && importIdx&gcStructDispatchBit != 0 {
		if codeProfileEnabled && a.invocation.profileSession() != nil {
			span := a.profileHelper(active, "gc-helper", int(importIdx&^gcStructDispatchBit))
			defer finishProfileBoundary(span, nil)
		}
		// Internal GC helpers cannot re-enter Wasm or arbitrary host code. Keep the
		// native execution lease while operating on the parked frame instead of
		// paying the public host-call release/reacquire protocol at every GC opcode.
		// Dispatch directly here: routing through hostCall would repeat the GC-bit
		// branch and add an indirect closure call on every helper transition.
		if importIdx&hostFuncRefDispatchBit != 0 {
			panic(gcHelperFailuref("invalid overlapping GC/host dispatch index %#x", importIdx))
		}
		if standaloneBareImage || active.hasNativeCollector() {
			helper, safepoint := shared.DecodeGCDispatch(importIdx &^ gcStructDispatchBit)
			physicalStack := active.eng
			if root != nil && root.eng != nil {
				physicalStack = root.eng
			}
			(&zColdInstance{active}).dispatchGCHelperParkedOnStack(ctrl, helper, safepoint, args, results, physicalStack)
			return
		}
		// Preserve the injected dispatcher path used by hardening tests and by a
		// partially constructed instance so missing-collector diagnostics remain
		// centralized in the configured host dispatcher.
		active.callHostDispatch(ctrl, importIdx, args, results, hostInvocationContext{}, nil)
		return
	}
	if foreignHostControlForImage || guestGlobalStoreForImage {
		a.dispatchParkedHost(active, ctrl, importIdx, args, results)
		return
	}
	panic(missingHostFunc{importIdx: importIdx})
}

func (a *hostLoopActivation) dispatchParkedHost(active *Instance, ctrl uintptr, importIdx uint32, args, results []uint64) {
	if !foreignHostControlForImage && !(railshotNativeContextTrapABI() && importIdx == hostFuncRefDispatchBit && active.c.usesGuestGlobalStoreHelper()) {
		panic(missingHostFunc{importIdx: importIdx})
	}
	root := a.root
	// Run arbitrary Go host code without the non-reentrant native execution
	// lease. The deferred reacquire covers normal return, HostExit, validation
	// panics, and arbitrary host panics. Rebind the exact parked callee because a
	// nested wasm entry may have replaced its shared basedata context.
	var activation gcHostActivationToken
	if nativeCollectorFrameRootsBuilt && foreignHostControlForImage {
		physicalStack := active.eng
		if root != nil && root.eng != nil {
			// Cross-instance native calls remain on the public root's foreign stack
			// even though the parked control frame and callsite map belong to active.
			physicalStack = root.eng
		}
		activation = active.pushGCHostActivation(ctrl, importIdx, physicalStack)
		if err := active.rootGCHostArguments(activation, importIdx, args); err != nil {
			active.clearGCHostResultRoots(activation)
			popGCHostActivation(activation)
			panic(invalidHostReference{err: err})
		}
	}
	// Cross-instance native dispatch parks the producer while the public root still
	// owns the invocation identity and collector lease. Carry that identity into
	// the producer's HostModule instead of reading its zero local invocation ID.
	invocation := a.context(active)
	invocation.gcActivation = activation
	if root != nil && active != root {
		// Concurrent relays own distinct scope generations even when the parked
		// producer is the same instance. The public root retains this scope.
		invocation.scope = &a.stateFor(root).hostScope
	}
	// Exact parked native roots and translated GC host arguments are now
	// published. Release every collector lease owned by the public native root
	// while arbitrary host code runs. A non-GC relay may have pre-acquired more
	// imported GC domains than the active producer whose frame parked here.
	leaseOwner := hostGCLeaseOwner(active, root)
	id := invocation.id
	// The no-domain branch does not construct a zero-value suspension. The
	// conditional value stays on this Go frame; only its pointer is captured by
	// cleanup. Keeping the original dispatch frame avoids extra GC-path calls.
	var gcSuspension *gcInvocationSuspension
	parkedNativeInvocation := railshotParkedNativeInvocation(active)
	var localMu *sync.Mutex
	var epoch uint64
	var localVersion uint64
	state := a.stateFor(active)
	invocation.callbackScope = railshotRetainedCallbackHostScope(active, ctrl, state, invocation.parent)
	if invocation.callbackScope == nil && active == root && ctrl != offHeapSlicePtr(active.ctrl) {
		// A stack-owned direct tail frame still belongs to this public root. Its
		// invocation gate serializes the instance scope just like an ordinary call.
		invocation.callbackScope = &state.hostScope
	}
	// ARM64/AMD64 foreign host descriptors execute under the public root's
	// lease. The producer's independent flag does not prove its mutex is held.
	// RV64 retained native contexts can instead own a producer-local lease.
	rootLocalLease := active == root || !railshotNativeContextTrapABI()
	if rootLocalLease && a.localNativeMu() != nil {
		localMu = a.localNativeMu()
		localVersion = state.nativeContextVersion.Load()
	} else if railshotNativeContextTrapABI() && active.usesIndependentExecution() {
		localMu = active.independentNativeExecutionMu()
		localVersion = state.nativeContextVersion.Load()
	}
	// An authenticated RV64 guest-global helper receives a raw descriptor that
	// native code may have loaded from a mutable imported container. Resolve and
	// retain its canonical owner immediately before releasing the native lease:
	// another host entry may overwrite the source container as soon as the lease
	// is dropped. The helper transaction acquires the destination's independent
	// root while this temporary unit keeps the descriptor arena live.
	var guestDescriptorOwner *Instance
	if guestGlobalStoreForImage && importIdx == hostFuncRefDispatchBit {
		var err error
		guestDescriptorOwner, err = active.retainGuestGlobalStoreDescriptor(importIdx, args, results)
		if err != nil {
			panic(invalidHostReference{err: err})
		}
	}
	// Descriptor validation above can fail. Keep the original GC lease until
	// it succeeds so entry cleanup never releases a reader already suspended
	// before the parked-host resume journal was installed.
	var v6ParkedImported v6EnteredStores
	if collectorRuntimeForImage {
		v6ParkedImported = leaseOwner.snapshotV6ImportedDomains(active, root)
	}
	if leaseOwner.hostCallNeedsGCSuspension() {
		suspension := leaseOwner.suspendGCInvocation(id)
		gcSuspension = &suspension
	}
	var v6ParkedActive, v6ParkedRoot bool
	if collectorRuntimeForImage {
		v6ParkedActive = active.parkV6ForHostCall()
		if root != nil && root != active && root.gc != active.gc {
			v6ParkedRoot = root.parkV6ForHostCall()
		}
		v6ParkedImported.park()
	}
	if localMu != nil {
		localMu.Unlock()
	} else {
		epoch = nativeExecutionEpoch
		nativeExecutionMu.Unlock()
	}
	// Keep the parked activation and any GC host-result roots published until the
	// native execution lease is reacquired. A competing entry may collect while
	// arbitrary host code runs, but cannot observe the unrooted handoff window
	// between host result validation and the caller's resumed native frame.
	if nativeCollectorFrameRootsBuilt && foreignHostControlForImage {
		defer popGCHostActivation(activation)
	}
	defer func() {
		var primary any
		var cleanup resourceCleanup
		// Fallback for a failure between acquisition and the callback-scoped drain
		// below. The normal path has already claimed and cleared this pointer while
		// callback authority was still published.
		if guestDescriptorOwner != nil {
			// Only a descriptor release needs to preserve a primary panic
			// against a secondary cleanup panic. Otherwise let the original
			// panic unwind through this defer. TinyGo can run a recovering
			// defer again if it panics, reacquiring an already-held mutex.
			primary = recover()
			owner := guestDescriptorOwner
			guestDescriptorOwner = nil
			cleanup.run(owner.releaseResourceRoot)
		}
		if nativeCollectorFrameRootsBuilt && gcSuspension != nil {
			gcSuspension.resume()
		}
		migrated := false
		if localMu != nil {
			if rootLocalLease {
				migrated = reacquireRootNative(root, localMu)
				if migrated && a.preparedMigration != nil {
					a.preparedMigration.Store(true)
				}
			} else {
				localMu.Lock()
			}
		} else {
			nativeExecutionMu.Lock()
		}
		if collectorRuntimeForImage {
			v6ParkedImported.unpark()
		}
		if collectorRuntimeForImage && v6ParkedRoot {
			root.unparkV6StoreOnly()
		}
		if collectorRuntimeForImage && v6ParkedActive {
			active.unparkV6FromHostCall(activation, results)
		} else if nativeCollectorFrameRootsBuilt && foreignHostControlForImage {
			active.clearGCHostResultRoots(activation)
		}
		// Reuse only private, non-collector context with no intervening native
		// entry or guarded host mutation. Do not read the global epoch under a
		// local lease. All root, interruption, and resume steps remain required.
		restore := false
		if localMu != nil {
			restore = migrated || !active.canReuseParkedNativeContextWithState(localVersion, state)
		} else {
			restore = nativeExecutionEpoch != epoch
		}
		restore = restore || railshotParkedNativeContextChanged(active, ctrl, parkedNativeInvocation)
		if restore {
			// Foreign producer reentry can replace its custom-context word while
			// preparing its own engine. Read that Go snapshot under its life lock.
			foreignRV := railshotNativeContextTrapABI() && active != root
			if foreignRV {
				active.lifeMu.Lock()
			}
			bindErr := active.bindNativeContext()
			if foreignRV {
				active.lifeMu.Unlock()
			}
			if bindErr != nil {
				panic(invalidHostReference{err: bindErr})
			}
			stackOwner := active
			if railshotNativeContextTrapABI() && root != nil {
				stackOwner = root
			}
			active.jm.SetStackFence(stackOwner.eng.StackLimit())
			if err := active.jm.RebindTrapCell(stackOwner.trap); err != nil {
				panic(invalidHostReference{err: err})
			}
			// bindNativeContext restores the instance's immutable context image,
			// whose custom-context word names its original control frame. A nested
			// host re-entry has a distinct live frame; republish that exact frame
			// before resuming its parked native activation.
			active.jm.SetCustomCtx(ctrl)
		}
		railshotRestoreNativeInvocation(active, root, parkedNativeInvocation)
		if primary != nil {
			panic(primary)
		}
		cleanup.finish()
	}()
	// Only arbitrary host code can synchronously re-enter this instance. The
	// active marker includes the callback-scoped invocation identity, so another
	// call chain cannot masquerade as this parked activation.
	// Callback authority covers the active producer. RV64 separately checks
	// ownership of its public gate before allowing a scratch-swapping reentry.
	markNativeActiveState(state, id)
	defer unmarkNativeActiveState(state, id)
	if root != nil && root != active {
		// The producer parked on the root's native activation and invocation gate.
		// A callback authorized by that invocation may therefore re-enter either
		// the active producer or the public relay without waiting on its own gate.
		rootState := a.stateFor(root)
		markNativeActiveState(rootState, id)
		defer unmarkNativeActiveState(rootState, id)
	}
	if hostInvocationBindingsForImage && railshotNativeContextTrapABI() && active != root {
		restoreInvocationContext := bindHostInvocationContext(ctrl, invocation)
		defer restoreInvocationContext.restore()
	}
	if guestDescriptorOwner != nil {
		// Release while native execution is parked and the active/root callback
		// markers and cross-instance invocation binding are still published.
		// Physical finalization may synchronously reenter this invocation. Claim
		// the unit before the callback so an unwinding fallback cannot double it.
		defer func() {
			primary := recover()
			owner := guestDescriptorOwner
			guestDescriptorOwner = nil
			var cleanup resourceCleanup
			cleanup.run(owner.releaseResourceRoot)
			if primary != nil {
				panic(primary)
			}
			cleanup.finish()
		}()
	}
	if codeProfileEnabled && invocation.profileSession() != nil {
		a.callProfiledHost(active, ctrl, importIdx, args, results, invocation, guestDescriptorOwner)
	} else {
		active.callHostDispatch(ctrl, importIdx, args, results, invocation, guestDescriptorOwner)
	}
}

// A blocking wait must let other roots enter native code to perform stores and
// notifications. The producer's saved registers and exact context are restored
// before native continuation, even if another entry used its basedata meanwhile.
func (a *hostLoopActivation) dispatchSharedAtomicWait(active *Instance, ctrl uintptr, helper uint32, args, results []uint64) {
	control := (*parkedHostRegisters)(offHeapPtr(ctrl))
	saved := *control
	ctx := a.context(active).parent
	if a.root != nil {
		if rootCtx := a.root.currentAtomicWaitContext(); rootCtx != nil {
			ctx = rootCtx
		}
	}
	if nativeCollectorFrameRootsBuilt {
		physicalStack := active.eng
		if a.root != nil {
			physicalStack = a.root.eng
		}
		activation := active.pushGCHostActivation(ctrl, helper|shared.AtomicWaitDispatchBit, physicalStack)
		defer popGCHostActivation(activation)
	}
	leaseOwner := hostGCLeaseOwner(active, a.root)
	parkedNativeInvocation := railshotParkedNativeInvocation(active)
	var v6ParkedImported v6EnteredStores
	if collectorRuntimeForImage {
		v6ParkedImported = leaseOwner.snapshotV6ImportedDomains(active, a.root)
	}
	var gcSuspension *gcInvocationSuspension
	if leaseOwner.hostCallNeedsGCSuspension() {
		suspension := leaseOwner.suspendGCInvocation(a.context(active).id)
		gcSuspension = &suspension
	}
	var v6ParkedActive, v6ParkedRoot bool
	if collectorRuntimeForImage {
		v6ParkedActive = active.parkV6ForHostCall()
		if a.root != nil && a.root != active && a.root.gc != active.gc {
			v6ParkedRoot = a.root.parkV6ForHostCall()
		}
		v6ParkedImported.park()
	}
	nativeExecutionMu.Unlock()
	defer func() {
		if nativeCollectorFrameRootsBuilt && gcSuspension != nil {
			gcSuspension.resume()
		}
		nativeExecutionMu.Lock()
		if collectorRuntimeForImage {
			v6ParkedImported.unpark()
			if v6ParkedRoot {
				a.root.unparkV6StoreOnly()
			}
			if v6ParkedActive {
				active.unparkV6StoreOnly()
			}
		}
		nativeExecutionEpoch++
		if err := active.bindNativeContext(); err != nil {
			panic(invalidHostReference{err: err})
		}
		stackOwner := active
		if railshotNativeContextTrapABI() && a.root != nil {
			stackOwner = a.root
		}
		active.jm.SetStackFence(stackOwner.eng.StackLimit())
		if err := active.jm.RebindTrapCell(stackOwner.trap); err != nil {
			panic(invalidHostReference{err: err})
		}
		active.jm.SetCustomCtx(ctrl)
		*control = saved
		railshotRestoreNativeInvocation(active, a.root, parkedNativeInvocation)
	}()
	active.dispatchAtomicWaitHelperContext(helper, args, results, ctx)
}

func (in *Instance) callHostDispatch(ctrl uintptr, importIdx uint32, args, results []uint64, invocation hostInvocationContext, guestDescriptorOwner *Instance) {
	if guestGlobalStoreForImage && in.dispatchGuestGlobalStoreWithOwner(importIdx, args, results, guestDescriptorOwner) {
		return
	}
	if !foreignHostControlForImage {
		panic(missingHostFunc{importIdx: importIdx})
	}
	if in.hostCall != nil {
		in.hostCall(ctrl, importIdx, args, results, invocation)
		return
	}
	in.dispatchHostCall(ctrl, importIdx, args, results, invocation)
}

// parkIndependentHostCallback gives closure-based public host access the same
// lease contract as the generic dispatcher. Reacquisition is deferred by the
// caller, so errors and panics restore ownership too. No other goroutine gains
// callback authority; public state access still acquires the native mutex.
type parkedIndependentHostLease struct {
	mu      *sync.Mutex
	version uint64
	ctrl    uintptr
}

func (a *hostLoopActivation) parkIndependentHostCallback(ctrl uintptr) parkedIndependentHostLease {
	mu := a.localNativeMu()
	if mu == nil {
		panic("wago: local host callback has no native execution lease")
	}
	// Keep generic parking flat; a wrapper call adds cost to every Caller.
	lease := parkedIndependentHostLease{mu: mu, version: a.state.nativeContextVersion.Load(), ctrl: ctrl}
	lease.mu.Unlock()
	return lease
}

// Fixed dispatch already resolved the currently owned native mutex. Reuse
// that decision: ownership cannot migrate before this same goroutine parks.
func (a *hostLoopActivation) parkIndependentHostCallbackWithMu(ctrl uintptr, mu *sync.Mutex) parkedIndependentHostLease {
	if mu == nil {
		panic("wago: local host callback has no native execution lease")
	}
	// Snapshot only state that can change while parked. Resume receives the
	// stable entry activation separately, avoiding a larger lease copy and
	// preventing the activation from escaping through this returned record.
	lease := parkedIndependentHostLease{mu: mu, version: a.state.nativeContextVersion.Load(), ctrl: ctrl}
	lease.mu.Unlock()
	return lease
}

func (l parkedIndependentHostLease) resume(a *hostLoopActivation) {
	migrated := false
	if goruntime.GOARCH == "arm64" {
		// ARM64 benefits from separating publication migration from normal
		// resumption. AMD64 retains its measured faster shared helper.
		l.mu.Lock()
		if !a.root.usesPrivateThreadedExecution() && !a.root.usesIndependentExecution() {
			l.resumeMigrated(a)
			return
		}
	} else {
		migrated = reacquireRootNative(a.root, l.mu)
		if migrated && a.preparedMigration != nil {
			a.preparedMigration.Store(true)
		}
	}
	if migrated || !a.parkedNativeContextReusable || l.version == ^uint64(0) || a.state.nativeContextVersion.Load() != l.version {
		a.root.restoreTypedScalarNativeContext(l.ctrl)
		return
	}
	// Shared memory zero has instance-private basedata and control, so another
	// tenant cannot overwrite this invocation's trap, stack or import context.
	// A growable or mixed directory still needs live sizes after every
	// callback: another goroutine may have grown a backing while we parked.
	// All-shared memory32 entries captured at their physical growth ceilings
	// cannot change, so retain them without refreshing their owner metadata.
	if memoriesForImage && a.root.threadedMemoryZero && (a.root.memoryDir == nil || !a.root.memoryDir.sharedEntriesStable) {
		if err := a.root.refreshMemoryDirectory(); err != nil {
			panic(invalidHostReference{err: err})
		}
	}
}

// Publication while parked transfers the lease to process-wide execution.
// Keep this uncommon transition separate from ordinary callback resumption.
func (l parkedIndependentHostLease) resumeMigrated(a *hostLoopActivation) {
	l.mu.Unlock()
	nativeExecutionMu.Lock()
	nativeExecutionEpoch++
	if a.preparedMigration != nil {
		a.preparedMigration.Store(true)
	}
	a.root.restoreTypedScalarNativeContext(l.ctrl)
}

// reacquireRootNative preserves the lease chosen at entry unless resource
// publication revoked independent execution while the activation was parked.
// In that case, transfer ownership to the process-wide lease before native code
// can resume. The outer entry observes the revoked mode when it releases.
func reacquireRootNative(root *Instance, localMu *sync.Mutex) bool {
	localMu.Lock()
	if root.usesPrivateThreadedExecution() || root.usesIndependentExecution() {
		return false
	}
	localMu.Unlock()
	nativeExecutionMu.Lock()
	nativeExecutionEpoch++
	return true
}

// localNativeMu reports ownership separately from pending prepared revocation.
func (a *hostLoopActivation) localNativeMu() *sync.Mutex {
	if a == nil {
		return nil
	}
	if a.preparedMigration != nil {
		if a.preparedMigration.Load() {
			return nil
		}
		return a.entryNativeMu
	}
	root := a.root
	if root == nil {
		return nil
	}
	// Decide both local-execution modes from one publication snapshot. Fold
	// the instance-private shared-memory marker into that same predicate.
	flags := root.executionFlags.Load()
	if buildfeatures.Threads != 0 && root.threadedMemoryZero {
		flags |= executionFlagThreadedMemory
	}
	if flags&executionFlagNativeControlShared == 0 && (flags&executionFlagIndependent != 0 || buildfeatures.Threads != 0 && flags&(executionFlagThreadedMemory|executionFlagForeignNativeCalls) == executionFlagThreadedMemory) {
		return a.entryNativeMu
	}
	return nil
}

// dispatchTypedScalarPortal is the capability-free root portal. Its callback
// type cannot inspect Caller or obtain supported re-entry authority, and non-GC
// activations have no native roots to publish while parked. Independent
// and shared instances release their native lease while arbitrary Go runs. The context version or
// global epoch still decides whether native context must be rebound before resume.
func (a *hostLoopActivation) dispatchTypedScalarExpandedPortal(ctrl uintptr, importIdx, rawSlots uint32, a0, a1 uint64) (uint64, bool) {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	active := a.root
	if active == nil || ctrl != a.ctrl ||
		importIdx&hostFuncRefDispatchBit != 0 || int(importIdx) >= len(active.syncHosts) ||
		active.hostCallNeedsGCSuspension() {
		return 0, false
	}
	binding := &active.syncHosts[importIdx]
	if binding.callbackGate() != nil || binding.scalarKind < syncHostTypedI32 {
		return 0, false
	}
	if binding.scalarKind == syncHostTypedI32 {
		if rawSlots != 1|1<<16 {
			return 0, false
		}
	} else if binding.scalarKind == syncHostTypedI32x2 {
		if rawSlots != 2|1<<16 {
			return 0, false
		}
	} else if !binding.matchesTypedScalarSlots(rawSlots) {
		return 0, false
	}

	if a.localNativeMu() != nil {
		resume := a.parkIndependentHostCallback(ctrl)
		defer resume.resume(a)
		var result uint64
		if binding.scalarKind == syncHostTypedI32 {
			result = I32(binding.typedI32(AsI32(a0)))
		} else if binding.scalarKind == syncHostTypedI32x2 {
			result = I32(binding.typedI32x2(AsI32(a0), AsI32(a1)))
		} else {
			result = binding.callTypedScalar(a0, a1)
		}
		return result, true
	}

	epoch := nativeExecutionEpoch
	nativeExecutionMu.Unlock()
	defer func() {
		nativeExecutionMu.Lock()
		if nativeExecutionEpoch != epoch {
			active.restoreTypedScalarNativeContext(ctrl)
		}
	}()

	if binding.scalarKind == syncHostTypedI32 {
		return I32(binding.typedI32(AsI32(a0))), true
	}
	if binding.scalarKind == syncHostTypedI32x2 {
		return I32(binding.typedI32x2(AsI32(a0), AsI32(a1))), true
	}
	return binding.callTypedScalar(a0, a1), true
}

// dispatchTypedScalarPortal preserves the compact one-result ABI and hot path
// for the original typed scalar imports. Expanded signatures use the separate
// portal above so adding them cannot perturb this path's register allocation.
func (a *hostLoopActivation) dispatchTypedScalarPortal(ctrl uintptr, importIdx, rawSlots uint32, a0, a1 uint64) (uint64, bool) {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	active := a.root
	if active == nil || ctrl != a.ctrl ||
		importIdx&hostFuncRefDispatchBit != 0 || int(importIdx) >= len(active.syncHosts) ||
		active.hostCallNeedsGCSuspension() {
		return 0, false
	}
	binding := &active.syncHosts[importIdx]
	if binding.callbackGate() != nil || binding.scalarKind < syncHostTypedI32 {
		return 0, false
	}
	typedScalarArity := uint32(binding.scalarKind - syncHostScalar)
	if rawSlots != typedScalarArity|1<<16 {
		return 0, false
	}

	if a.localNativeMu() != nil {
		resume := a.parkIndependentHostCallback(ctrl)
		defer resume.resume(a)
		var result uint64
		if binding.scalarKind == syncHostTypedI32 {
			result = I32(binding.typedI32(AsI32(a0)))
		} else {
			result = I32(binding.typedI32x2(AsI32(a0), AsI32(a1)))
		}
		return result, true
	}

	epoch := nativeExecutionEpoch
	nativeExecutionMu.Unlock()
	defer func() {
		nativeExecutionMu.Lock()
		if nativeExecutionEpoch != epoch {
			active.restoreTypedScalarNativeContext(ctrl)
		}
	}()

	if binding.scalarKind == syncHostTypedI32 {
		return I32(binding.typedI32(AsI32(a0))), true
	}
	return I32(binding.typedI32x2(AsI32(a0), AsI32(a1))), true
}

// dispatchSingleTypedScalarPortal specializes the common instance shape with
// one capability-free scalar import. Selection validates the binding and
// immutable GC-domain constraints once at native entry; the portal retains the
// control-frame, import, slot, and execution-version checks that can vary while
// the activation is live.
func (a *hostLoopActivation) dispatchSingleTypedScalarPortal(ctrl uintptr, importIdx, rawSlots uint32, a0, a1 uint64) (uint64, bool) {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	if ctrl != a.ctrl || importIdx != 0 {
		return 0, false
	}
	active := a.root
	binding := &active.syncHosts[0]
	typedScalarArity := uint32(binding.scalarKind - syncHostScalar)
	if rawSlots != typedScalarArity|1<<16 {
		return 0, false
	}

	if a.localNativeMu() == nil {
		return a.dispatchTypedScalarPortal(ctrl, importIdx, rawSlots, a0, a1)
	}
	resume := a.parkIndependentHostCallback(ctrl)
	defer resume.resume(a)
	var result uint64
	if binding.scalarKind == syncHostTypedI32 {
		result = I32(binding.typedI32(AsI32(a0)))
	} else {
		result = I32(binding.typedI32x2(AsI32(a0), AsI32(a1)))
	}
	return result, true
}

func (a *hostLoopActivation) dispatchSingleTypedScalarExpandedPortal(ctrl uintptr, importIdx, rawSlots uint32, a0, a1 uint64) (uint64, bool) {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	if ctrl != a.ctrl || importIdx != 0 {
		return 0, false
	}
	active := a.root
	binding := &active.syncHosts[0]
	if !binding.matchesTypedScalarSlots(rawSlots) {
		return 0, false
	}

	if a.localNativeMu() == nil {
		return a.dispatchTypedScalarExpandedPortal(ctrl, importIdx, rawSlots, a0, a1)
	}
	resume := a.parkIndependentHostCallback(ctrl)
	defer resume.resume(a)
	result := binding.callTypedScalar(a0, a1)
	return result, true
}

// dispatchSingleHostCall is selected once for an instance whose only import is
// an ungated, capability-free HostCallFunc with no reference values. Such a
// callback cannot obtain supported re-entry authority and needs no GC root
// translation, so it can share the typed portal's compact park/resume protocol
// while retaining the generic slice ABI for arbitrary scalar arity.
func (a *hostLoopActivation) dispatchSingleHostCall(ctrl uintptr, importIdx uint32, args, results []uint64) {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	if ctrl != a.ctrl || importIdx != 0 {
		a.dispatch(ctrl, importIdx, args, results)
		return
	}
	active := a.root
	binding := &active.syncHosts[0]
	call := func() {
		binding.fn.(HostCallFunc)(HostCall{
			params: compactHostSlots(args), results: compactHostSlots(results), sig: binding.sig, exact: binding.exact,
		})
	}

	if a.localNativeMu() != nil {
		resume := a.parkIndependentHostCallback(ctrl)
		defer resume.resume(a)
		call()
		return
	}

	epoch := nativeExecutionEpoch
	nativeExecutionMu.Unlock()
	defer func() {
		nativeExecutionMu.Lock()
		if nativeExecutionEpoch != epoch {
			active.restoreTypedScalarNativeContext(ctrl)
		}
	}()
	call()
}

// dispatchSingleHostCallView is selected for wide instances whose only import is
// an ungated, capability-free HostCallFunc with no reference values. Such a
// callback cannot obtain supported re-entry authority and needs no GC root
// translation, so it can share the typed portal's compact park/resume protocol
// while operating directly on the parked argument and result areas. A foreign
// control frame falls back to the activation's generic dispatcher.
func (a *hostLoopActivation) dispatchSingleHostCallView(ctrl uintptr, importIdx uint32, args, results []uint64) bool {
	if railshotNativeContextTrapABI() {
		defer railshotRefreshNativeTableTargets(railshotCurrentNativeTableTargets(a.root))
	}
	if ctrl != a.ctrl || importIdx != 0 {
		return false
	}
	active := a.root
	binding := &active.syncHosts[0]
	call := func() {
		binding.fn.(HostCallFunc)(HostCall{
			params: compactHostSlots(args), results: compactHostSlots(results), sig: binding.sig, exact: binding.exact,
		})
	}

	if a.localNativeMu() != nil {
		resume := a.parkIndependentHostCallback(ctrl)
		defer resume.resume(a)
		call()
		return true
	}

	epoch := nativeExecutionEpoch
	nativeExecutionMu.Unlock()
	defer func() {
		nativeExecutionMu.Lock()
		if nativeExecutionEpoch != epoch {
			active.restoreTypedScalarNativeContext(ctrl)
		}
	}()
	call()
	return true
}

func (b *syncHostBinding) matchesTypedScalarSlots(raw uint32) bool {
	want, ok := b.typedScalarSlots()
	return ok && raw == want
}

func (b *syncHostBinding) typedScalarSlots() (uint32, bool) {
	switch b.scalarKind {
	case syncHostTypedNone:
		return 0, true
	case syncHostTypedI32V:
		return 1, true
	case syncHostTypedI32:
		return 1 | 1<<16, true
	case syncHostTypedI32x2V:
		return 2, true
	case syncHostTypedI32x2:
		return 2 | 1<<16, true
	case syncHostTypedI32R2:
		return 1 | 2<<16, true
	case syncHostTypedI32x2R2:
		return 2 | 2<<16, true
	case syncHostTypedI64, syncHostTypedF32, syncHostTypedF64:
		return 1 | 1<<16, true
	case syncHostTypedI64x2, syncHostTypedF32x2, syncHostTypedF64x2:
		return 2 | 1<<16, true
	default:
		return 0, false
	}
}

func (b *syncHostBinding) callTypedScalar(a0, a1 uint64) uint64 {
	switch b.scalarKind {
	case syncHostTypedNone:
		b.typedNone()
	case syncHostTypedI32V:
		b.typedI32V(AsI32(a0))
	case syncHostTypedI32:
		return I32(b.typedI32(AsI32(a0)))
	case syncHostTypedI32x2V:
		b.typedI32x2V(AsI32(a0), AsI32(a1))
	case syncHostTypedI32x2:
		return I32(b.typedI32x2(AsI32(a0), AsI32(a1)))
	case syncHostTypedI32R2:
		a, c := b.typedI32R2(AsI32(a0))
		return uint64(uint32(a)) | uint64(uint32(c))<<32
	case syncHostTypedI32x2R2:
		a, c := b.typedI32x2R2(AsI32(a0), AsI32(a1))
		return uint64(uint32(a)) | uint64(uint32(c))<<32
	case syncHostTypedI64:
		return I64(b.fn.(func(int64) int64)(AsI64(a0)))
	case syncHostTypedI64x2:
		return I64(b.fn.(func(int64, int64) int64)(AsI64(a0), AsI64(a1)))
	case syncHostTypedF32:
		return F32(b.fn.(func(float32) float32)(AsF32(a0)))
	case syncHostTypedF32x2:
		return F32(b.fn.(func(float32, float32) float32)(AsF32(a0), AsF32(a1)))
	case syncHostTypedF64:
		return F64(b.fn.(func(float64) float64)(AsF64(a0)))
	case syncHostTypedF64x2:
		return F64(b.fn.(func(float64, float64) float64)(AsF64(a0), AsF64(a1)))
	}
	return 0
}

func (in *Instance) restoreTypedScalarNativeContext(ctrl uintptr) {
	if err := in.bindNativeContext(); err != nil {
		panic(invalidHostReference{err: err})
	}
	in.jm.SetStackFence(in.eng.StackLimit())
	if err := in.jm.RebindTrapCell(in.trap); err != nil {
		panic(invalidHostReference{err: err})
	}
	in.jm.SetCustomCtx(ctrl)
	// These optimized portals are root-only. A shared-home entry while parked
	// can replace RV64's live view independently of the 120-byte context copy.
	railshotBindNativeInvocation(in)
}

func (in *Instance) hasDirectTypedScalarHost() bool {
	for i := range in.syncHosts {
		binding := &in.syncHosts[i]
		if binding.callbackGate() == nil && (binding.scalarKind == syncHostTypedI32 || binding.scalarKind == syncHostTypedI32x2) {
			return true
		}
	}
	return false
}

// The runtime owns one native leaf per control frame. Multiple import cells
// can share it only when their typed callback code and shape match. The runtime
// independently proves the copied body reads no closure/receiver/Go state, so
// equal PCs are sufficient here even for distinct Go function values. Unknown
// or mixed callbacks retain their normal dispatch and scheduling contract.
func (in *Instance) nativeScalarLeafAliases() *syncHostBinding {
	if len(in.syncHosts) == 0 || in.c == nil || len(in.syncHosts) != in.c.NumImports || in.hostCallNeedsGCSuspension() {
		return nil
	}
	first := &in.syncHosts[0]
	if first.callbackGate() != nil || (first.scalarKind != syncHostTypedI32 && first.scalarKind != syncHostTypedI32x2) {
		return nil
	}
	// Preserve the common single-import path without reflection.
	if len(in.syncHosts) == 1 {
		return first
	}
	pc := func(b *syncHostBinding) uintptr {
		if b.scalarKind == syncHostTypedI32 {
			return reflect.ValueOf(b.typedI32).Pointer()
		}
		return reflect.ValueOf(b.typedI32x2).Pointer()
	}
	code := pc(first)
	if code == 0 {
		return nil
	}
	for i := 1; i < len(in.syncHosts); i++ {
		b := &in.syncHosts[i]
		if b.callbackGate() != nil || b.scalarKind != first.scalarKind || pc(b) != code {
			return nil
		}
	}
	return first
}

func (in *Instance) hasSingleDirectTypedScalarHost() bool {
	if !in.singleTypedScalarHostEligible() {
		return false
	}
	binding := &in.syncHosts[0]
	return binding.callbackGate() == nil && (binding.scalarKind == syncHostTypedI32 || binding.scalarKind == syncHostTypedI32x2)
}

// privateBoundedTypedHost reports the exact typed shapes with dedicated
// context adapters for the bounded private bridge. Keep this narrower than the
// expanded typed-scalar ABI: every admitted shape needs its own correct Go ABI.
func (b *syncHostBinding) privateBoundedTypedHost() bool {
	return b.scalarKind == syncHostTypedI32 || b.scalarKind == syncHostTypedI32x2 || b.scalarKind == syncHostTypedI64
}

func (in *Instance) hasSingleExpandedTypedScalarHost() bool {
	if !in.singleTypedScalarHostEligible() {
		return false
	}
	binding := &in.syncHosts[0]
	return binding.callbackGate() == nil && binding.scalarKind >= syncHostTypedNone
}

func (in *Instance) singleTypedScalarHostEligible() bool {
	return len(in.syncHosts) == 1 && !in.hostCallNeedsGCSuspension() && !in.c.hasLazyStubs()
}

func (in *Instance) hasSingleHostCallPortal() bool {
	if !in.singleTypedScalarHostEligible() {
		return false
	}
	binding := &in.syncHosts[0]
	return binding.hostCall && !binding.hostCallView && binding.callbackGate() == nil && binding.scalarKind != syncHostNonScalar
}

func (in *Instance) hasSingleHostCallFixedViewPortal() bool {
	if !in.singleTypedScalarHostEligible() {
		return false
	}
	binding := &in.syncHosts[0]
	return binding.hostCall && binding.callbackGate() == nil && binding.scalarKind != syncHostNonScalar &&
		len(binding.sig.Params) <= coreruntime.MaxHostArity && len(binding.sig.Results) <= coreruntime.MaxHostArity &&
		len(binding.sig.Params)+len(binding.sig.Results) < directHostCallViewSlots
}

// The compact copy loop remains faster below this crossover on native AMD64.
// Calls exceeding the inline capacity already receive a direct extension view
// from the generic loop, so this portal is only marked for wide inline shapes.
const directHostCallViewSlots = 96

func (in *Instance) hasSingleHostCallViewPortal() bool {
	if !in.singleTypedScalarHostEligible() {
		return false
	}
	binding := &in.syncHosts[0]
	return binding.hostCallView && binding.callbackGate() == nil && binding.scalarKind != syncHostNonScalar
}

func (in *Instance) hasExpandedTypedScalarHost() bool {
	for i := range in.syncHosts {
		binding := &in.syncHosts[i]
		if binding.callbackGate() == nil && binding.scalarKind >= syncHostTypedNone {
			return true
		}
	}
	return false
}

type hostActivationSnapshot struct {
	eng              *coreruntime.Engine
	ctrl             []byte
	serArgs          []byte
	results          []byte
	trap             []byte
	resultVals       []uint64
	invokeCache      inlineInvokeCache
	invokeCacheNext  uint8
	hostInvokeCache  []*WasmFunc
	invokeCacheExtra *invokeCacheOverflow
	instructionState instructionState
	nativeInvocation uintptr
	nativeCustomCtx  uint64
}

func captureHostActivation(in *Instance, pluginState *instancePluginState) hostActivationSnapshot {
	nativeCtx := unsafe.Slice((*byte)(offHeapPtr(in.nativeContext)), coreruntime.InstanceContextBytes)
	return hostActivationSnapshot{
		eng:              in.eng,
		ctrl:             in.ctrl,
		serArgs:          in.serArgs,
		results:          in.results,
		trap:             in.trap,
		resultVals:       in.resultVals,
		invokeCache:      in.ic,
		invokeCacheNext:  in.icNext,
		hostInvokeCache:  pluginState.hostInvokeCache,
		invokeCacheExtra: pluginState.invokeCacheExtra,
		instructionState: in.instructionState,
		nativeInvocation: railshotSaveNativeInvocation(in),
		nativeCustomCtx:  binary.LittleEndian.Uint64(nativeCtx),
	}
}

func installHostActivation(in *Instance, pluginState *instancePluginState, state hostActivationSnapshot) {
	nativeCtx := unsafe.Slice((*byte)(offHeapPtr(in.nativeContext)), coreruntime.InstanceContextBytes)
	binary.LittleEndian.PutUint64(nativeCtx, state.nativeCustomCtx)
	railshotRestoreSavedNativeInvocation(in, state.nativeInvocation)
	in.eng, in.ctrl = state.eng, state.ctrl
	if in.jm != nil && len(state.ctrl) != 0 {
		in.jm.SetCustomCtx(offHeapSlicePtr(state.ctrl))
	}
	in.serArgs, in.results, in.trap = state.serArgs, state.results, state.trap
	in.resultVals = state.resultVals
	in.ic, in.icNext = state.invokeCache, state.invokeCacheNext
	pluginState.hostInvokeCache = state.hostInvokeCache
	pluginState.invokeCacheExtra = state.invokeCacheExtra
	in.instructionState = state.instructionState
}

// prepareHostRelayScratch protects a parked activation whose public gate is
// resumed under a later Component invocation. The logical/native control frame
// must remain installed so the Component continuation can run, but its call
// arguments, results, trap cell, and instruction scratch must not be reused by
// the nested relay entry.
func (in *Instance) prepareHostRelayScratch() func() {
	in.lifeMu.Lock()
	pluginState := in.ensurePluginState()
	serArgs, results, trap := in.serArgs, in.results, in.trap
	resultVals, instruction := in.resultVals, in.instructionState
	invokeCaches, invokeCacheNext := in.ic, in.icNext
	hostInvokeCache, invokeCacheExtra := pluginState.hostInvokeCache, pluginState.invokeCacheExtra
	in.serArgs = make([]byte, len(serArgs))
	in.results = make([]byte, len(results))
	in.trap = make([]byte, len(trap))
	in.resultVals = make([]uint64, len(resultVals), cap(resultVals))
	in.instructionState = instructionState{}
	in.ic = inlineInvokeCache{}
	in.icNext = 0
	pluginState.hostInvokeCache = nil
	if invokeCacheExtra != nil {
		pluginState.invokeCacheExtra = &invokeCacheOverflow{
			entries: make([]invokeCache, len(invokeCacheExtra.entries)),
		}
	}
	in.lifeMu.Unlock()
	return func() {
		in.lifeMu.Lock()
		in.serArgs, in.results, in.trap = serArgs, results, trap
		in.resultVals, in.instructionState = resultVals, instruction
		in.ic, in.icNext = invokeCaches, invokeCacheNext
		pluginState.hostInvokeCache, pluginState.invokeCacheExtra = hostInvokeCache, invokeCacheExtra
		in.lifeMu.Unlock()
	}
}

// prepareHostRelayEngine gives a cross-invocation relay a private native stack
// while keeping the installed control-frame address. Native import bindings use
// that stable address and the nested call needs the current frame contents, but
// any mutations must be rolled back before the parked continuation resumes.
func (in *Instance) prepareHostRelayEngine(activeTrap, outerTrap []byte) (func(), error) {
	in.invalidateNativeContext()
	in.lifeMu.Lock()
	outerEngine := in.eng
	outerFence := in.jm.StackFence()
	ctrlSnapshot := append([]byte(nil), in.ctrl...)
	stackBytes := coreruntime.DefaultNativeStackBytes
	if outerEngine != nil && outerEngine.StackBytes() != 0 {
		stackBytes = outerEngine.StackBytes()
	}
	eng, err := coreruntime.AcquireEngineWithStackBytes(stackBytes)
	if err != nil {
		in.lifeMu.Unlock()
		return nil, fmt.Errorf("acquire host relay engine: %w", err)
	}
	in.eng = eng
	in.jm.SetStackFence(eng.StackLimit())
	if err := in.jm.RebindTrapCell(activeTrap); err != nil {
		in.eng = outerEngine
		in.jm.SetStackFence(outerFence)
		_ = coreruntime.ReleaseEngine(eng)
		in.lifeMu.Unlock()
		return nil, fmt.Errorf("bind host relay trap cell: %w", err)
	}
	in.lifeMu.Unlock()
	return func() {
		in.lifeMu.Lock()
		copy(in.ctrl, ctrlSnapshot)
		in.eng = outerEngine
		in.jm.SetStackFence(outerFence)
		if err := in.jm.RebindTrapCell(outerTrap); err != nil {
			in.lifeMu.Unlock()
			panic(invalidHostReference{err: fmt.Errorf("restore host relay trap cell: %w", err)})
		}
		releaseErr := coreruntime.ReleaseEngine(eng)
		in.lifeMu.Unlock()
		if releaseErr != nil {
			panic(invalidHostReference{err: fmt.Errorf("release host relay engine: %w", releaseErr)})
		}
	}, nil
}

type hostReentryState struct {
	pluginState       *instancePluginState
	parent            *hostReentryState
	outer             hostActivationSnapshot
	nested            hostActivationSnapshot
	allocatedEngine   *coreruntime.Engine
	allocatedArena    *coreruntime.Arena
	invocationBinding hostInvocationBinding
	active            bool
}

// HostReentrySuspension represents one temporarily suspended re-entry
// activation. Resume must be called exactly once before its callback continues
// or unwinds.
type HostReentrySuspension struct {
	mu     sync.Mutex
	resume func()
}

func (s *HostReentrySuspension) Resume() {
	if s == nil {
		panic(invalidHostReference{err: fmt.Errorf("wago: invalid host re-entry suspension")})
	}
	s.mu.Lock()
	resume := s.resume
	s.resume = nil
	s.mu.Unlock()
	if resume == nil {
		panic(invalidHostReference{err: fmt.Errorf("wago: invalid host re-entry suspension")})
	}
	resume()
}

// SuspendHostReentry temporarily reinstalls the activation parked beneath the
// callback represented by caller.
func SuspendHostReentry(caller HostModule) (*HostReentrySuspension, error) {
	h, ok := resolveHostCaller(caller)
	if !ok || !h.valid() {
		return nil, fmt.Errorf("wago: suspending re-entry requires the active host caller: %w", ErrPermissionDenied)
	}
	in := h.in
	if owner := h.reentryTarget(); owner != nil {
		in = owner
	}
	return in.suspendHostReentry(true)
}

// SuspendHostActivation isolates the active nested invocation of the table
// function's owner. The active callback may originate in a linked shim.
// A top-level activation has no outer state to restore.
func (f *TableFunctionReference) SuspendHostActivation(caller HostModule) (*HostReentrySuspension, error) {
	if !f.HasParkedCaller(caller) {
		return nil, fmt.Errorf("wago: suspending table activation requires its active host caller: %w", ErrPermissionDenied)
	}
	return f.owner.suspendHostReentry(false)
}

func (in *Instance) suspendHostReentry(requireNested bool) (*HostReentrySuspension, error) {
	in.lifeMu.Lock()
	pluginState := in.ensurePluginState()
	state := pluginState.hostReentryState
	if state == nil || !state.active {
		in.lifeMu.Unlock()
		if !requireNested {
			return nil, nil
		}
		return nil, fmt.Errorf("wago: active host call is not a re-entry activation: %w", ErrPermissionDenied)
	}
	state.nested = captureHostActivation(in, state.pluginState)
	installHostActivation(in, state.pluginState, state.outer)
	pluginState.hostReentryState = state.parent
	state.active = false
	in.lifeMu.Unlock()

	return &HostReentrySuspension{resume: func() {
		in.lifeMu.Lock()
		if state.active || pluginState.hostReentryState != state.parent {
			in.lifeMu.Unlock()
			panic(invalidHostReference{err: fmt.Errorf("wago: invalid host re-entry resume")})
		}
		state.outer = captureHostActivation(in, state.pluginState)
		installHostActivation(in, state.pluginState, state.nested)
		pluginState.hostReentryState = state
		state.active = true
		in.lifeMu.Unlock()
	}}, nil
}

// prepareHostReentryState gives arbitrary host code an isolated native stack,
// control frame, trap cell, and call scratch. A host function may synchronously
// call this same Instance through a component cycle while the outer activation
// is parked. Reusing any of those buffers corrupts the parked frame and can turn
// an ordinary guest trap into a process fault.
func (in *Instance) prepareHostReentryState() (func(), error) {
	if in.hasLazyBacking() {
		if err := in.ensureMaterialized(); err != nil {
			return nil, err
		}
	}
	in.invalidateNativeContext()
	in.lifeMu.Lock()
	invocation := activeHostInvocationContext(in)
	pluginState := in.ensurePluginState()
	outer := captureHostActivation(in, pluginState)
	stackBytes := coreruntime.DefaultNativeStackBytes
	if in.eng != nil && in.eng.StackBytes() != 0 {
		stackBytes = in.eng.StackBytes()
	}
	eng, err := coreruntime.AcquireEngineWithStackBytes(stackBytes)
	if err != nil {
		in.lifeMu.Unlock()
		return nil, fmt.Errorf("acquire host re-entry engine: %w", err)
	}
	scratchBytes := len(outer.ctrl) + len(outer.serArgs) + len(outer.results) + len(outer.trap) + 4*7
	arena, err := coreruntime.AcquireArena(scratchBytes)
	if err != nil {
		_ = coreruntime.ReleaseEngine(eng)
		in.lifeMu.Unlock()
		return nil, fmt.Errorf("acquire host re-entry arena: %w", err)
	}
	ctrl := arena.Alloc(len(outer.ctrl))
	if err := coreruntime.InitHostCtrlFrame(ctrl); err != nil {
		_ = coreruntime.ReleaseArena(arena)
		_ = coreruntime.ReleaseEngine(eng)
		in.lifeMu.Unlock()
		return nil, err
	}

	in.eng = eng
	in.ctrl = ctrl
	in.serArgs = arena.Alloc(len(outer.serArgs))
	in.results = arena.Alloc(len(outer.results))
	in.trap = arena.Alloc(len(outer.trap))
	in.resultVals = make([]uint64, len(outer.resultVals), cap(outer.resultVals))
	in.ic = inlineInvokeCache{}
	in.icNext = 0
	pluginState.hostInvokeCache = nil
	if outer.invokeCacheExtra != nil {
		pluginState.invokeCacheExtra = &invokeCacheOverflow{
			entries: make([]invokeCache, len(outer.invokeCacheExtra.entries)),
		}
	}
	in.instructionState = instructionState{}
	if err := registerHostControl(in); err != nil {
		installHostActivation(in, pluginState, outer)
		_ = coreruntime.ReleaseArena(arena)
		_ = coreruntime.ReleaseEngine(eng)
		in.lifeMu.Unlock()
		return nil, err
	}
	binding := bindHostInvocationContext(offHeapSlicePtr(ctrl), invocation)
	// Cross-instance and imported-host dispatch descriptors restore their target
	// from this stable context image. Publish the activation's private control
	// frame there as well as in basedata, otherwise a nested import switches back
	// to the instance's original frame and overwrites the parked outer activation.
	nativeCtx := unsafe.Slice((*byte)(offHeapPtr(in.nativeContext)), coreruntime.InstanceContextBytes)
	binary.LittleEndian.PutUint64(nativeCtx, uint64(offHeapSlicePtr(ctrl)))
	state := &hostReentryState{
		pluginState: pluginState, parent: pluginState.hostReentryState, outer: outer,
		allocatedEngine: eng, allocatedArena: arena,
		invocationBinding: binding, active: true,
	}
	pluginState.hostReentryState = state
	in.lifeMu.Unlock()

	return func() {
		in.lifeMu.Lock()
		if !state.active || pluginState.hostReentryState != state {
			in.lifeMu.Unlock()
			panic(invalidHostReference{err: fmt.Errorf("wago: restoring inactive host re-entry")})
		}
		// Close may race after the nested trap cell is installed. Stop any async
		// interrupt goroutine targeting state.allocatedArena BEFORE releasing
		// the arena, then carry the close request back to the outer trap cell.
		propagateCloseInterrupt := in.isLogicallyClosed()
		var stopNestedInterrupt func()
		if cs := in.closeState.Load(); cs != nil && cs.interruptStop != nil {
			stopNestedInterrupt = cs.interruptStop
			cs.interruptStop = nil
		}
		state.invocationBinding.restore()
		unregisterHostControl(in)
		installHostActivation(in, pluginState, state.outer)
		pluginState.hostReentryState = state.parent
		state.active = false
		if stopNestedInterrupt != nil {
			stopNestedInterrupt()
		}
		if err := coreruntime.ReleaseEngine(state.allocatedEngine); err != nil {
			in.lifeMu.Unlock()
			panic(invalidHostReference{err: fmt.Errorf("release host re-entry engine: %w", err)})
		}
		if err := coreruntime.ReleaseArena(state.allocatedArena); err != nil {
			in.lifeMu.Unlock()
			panic(invalidHostReference{err: fmt.Errorf("release host re-entry arena: %w", err)})
		}
		if propagateCloseInterrupt && functionCodeForImage && in.invocationState.Load()&instanceInvocationCount != 0 && len(state.outer.trap) >= 4 {
			if cs := in.closeState.Load(); cs != nil && cs.interruptStop == nil {
				cs.interruptStop = coreruntime.RequestInterruptAsync(state.outer.trap)
			}
		}
		in.lifeMu.Unlock()
		if propagateCloseInterrupt {
			coreruntime.RequestInterrupt(state.outer.trap)
		}
	}, nil
}

// A host-authorized entry may reach an already parked instance through native
// imports without invoking that instance through its Go API. Give those sources
// private control frames before their import descriptors bind the context.
func (in *Instance) prepareNativeImportReentries(id invocationID) (func(), error) {
	// RV64 native imports allocate their control frame and transport on the
	// calling activation's stack and never enter the producer's Go engine.
	// A foreign callback's authority does not own the producer's public gate:
	// swapping its scratch here races unrelated parked producer invocations.
	if !hostFunctionImportsBuilt || railshotNativeContextTrapABI() {
		return nil, nil
	}
	for _, binding := range in.imports {
		if ex, ok := binding.(*InstanceExport); ok && ex != nil && ex.inst != nil {
			return in.prepareNativeImportReentriesSlow(id)
		}
	}
	return nil, nil
}

func (in *Instance) prepareNativeImportReentriesSlow(id invocationID) (func(), error) {
	seen := map[*Instance]bool{in: true}
	var restores []func()
	restore := func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}
	var visit func(*Instance) error
	visit = func(source *Instance) error {
		if source == nil || seen[source] {
			return nil
		}
		seen[source] = true
		if isNativeActive(source, id) {
			undo, err := source.prepareHostReentryState()
			if err != nil {
				return err
			}
			restores = append(restores, undo)
		}
		for i := range source.c.Imports {
			if ex, ok := source.imports[source.c.functionImportBindingKey(i)].(*InstanceExport); ok && ex != nil {
				if err := visit(ex.inst); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i := range in.c.Imports {
		if ex, ok := in.imports[in.c.functionImportBindingKey(i)].(*InstanceExport); ok && ex != nil {
			if err := visit(ex.inst); err != nil {
				restore()
				return nil, err
			}
		}
	}
	if len(restores) == 0 {
		return nil, nil
	}
	return restore, nil
}
