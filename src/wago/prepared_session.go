// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	goruntime "runtime"
	"sync/atomic"

	"github.com/wago-org/wago/internal/runtimebridge"
	"github.com/wago-org/wago/src/core/runtime"
)

// PreparedSession reserves one instance for repeated calls to a prepared
// function. Holding the reservation removes per-call lifecycle and invocation
// gate traffic. Copies share one close state and cannot duplicate the lease.
// The session and its instance are not safe for concurrent use; Close must be
// called before the instance is closed.
type PreparedSession struct {
	state *preparedSessionState
}

type preparedSessionState struct {
	fn             *WasmFunc
	privateHost    *privateNumericSession
	lease          preparedInvocationLease
	fast           bool
	fastDirectInt1 bool
	fastLeafInt1   bool
	host           bool
	guardCalls     bool
	entry          executionLease
	hostCall       *runtime.PreparedHostScalarCall
	hostFixed      runtime.FixedScalarHostCall
	hostActivation hostLoopActivation
	hostGate       preparedHostLeaseGate
	active         atomic.Bool
	closeRequested atomic.Bool
	closed         atomic.Bool
}

type preparedHostLeaseGate struct {
	active   *atomic.Bool
	migrated atomic.Bool
}

// OpenSession acquires an instance reservation for repeated calls. Numeric
// signatures use the specialized scalar paths; other signatures retain the
// prepared general dispatcher while sharing the same reservation.
func (fn *WasmFunc) OpenSession() (*PreparedSession, error) {
	if fn == nil || fn.in == nil {
		return nil, fmt.Errorf("wago: open prepared session: closed prepared function")
	}
	in := fn.in
	if err := in.beginInvocation(); err != nil {
		return nil, fmt.Errorf("wago: open prepared session: %w", err)
	}
	state := &preparedSessionState{fn: fn}
	s := &PreparedSession{state: state}
	if (fn.isolatedFast || fn.directIsolated && (fn.directIntFast || (directFloatForImage && fn.directFloatFast || directMixedForImage && fn.directMixedInfo != 0))) && !(codeProfileEnabled && in.boundaryProfile() != nil) && in.tryPreparedDirect() {
		state.fast = true
		state.fastDirectInt1 = !fn.guardedMemoryGrow && directFixedOrPairForImage && fn.directIntFast && !fn.usesDirectIntPairABI() && fn.paramSlots == 1 && fn.resultSlots == 1 && fn.directIntPreboundReady()
		state.fastLeafInt1 = goruntime.Compiler != "tinygo" && state.fastDirectInt1 && fn.directIntLeaf
		return s, nil
	}
	// Reserve the instance invocation identity, but acquire any shared WasmGC
	// domains only while a call is active. An idle session must not indefinitely
	// block collection or calls in another instance that shares those domains.
	state.lease = in.lockPreparedSessionInvocation()
	// A lazy local-table export can make completed-call reconciliation run a
	// producer's physical callback. Keep the session reservation through that
	// boundary even when the module has no synchronous host calls.
	state.guardCalls = in.syncMode || len(in.hostLog) != 0 || in.c.hasFuncrefImportContainers() || in.c.tableCount() != 0
	if (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64" && armPrivateNumericSessionEnabled) && privateNumericSessionEnabled && !codeProfileEnabled && fn.scalarFast && fn.boundedNumericHost && !fn.gcMaintenance && fn.paramSlots <= 4 {
		if p := in.eng.PreparedScalarHost(); p != nil && p.DetachedNumericContext() && (goruntime.GOARCH == "arm64" || p.IntegerGuestContext()) {
			state.privateHost = newPrivateNumericSession(fn, p, state.lease.state)
		}
	}
	// Synchronous host callbacks still park the independent native lease while
	// arbitrary Go runs. Reserving it across outer calls only removes repeated
	// context binding; callback re-entry and host-side access retain the normal
	// unlock/reacquire protocol.
	noGCDomains := !in.hostCallNeedsGCSuspension()
	if fn.scalarFast && !fn.boundedNumericHost && in.syncMode && noGCDomains && in.usesIndependentExecution() && in.hasSingleDirectTypedScalarHost() {
		pluginState := in.ensurePluginState()
		pluginState.nativeShareMu.Lock()
		if !in.usesIndependentExecution() {
			pluginState.nativeShareMu.Unlock()
			return s, nil
		}
		entry, err := in.beginNativeEntry()
		if err == nil {
			rawSlots, ok := in.syncHosts[0].typedScalarSlots()
			if !ok {
				entry.unlockExecution()
				pluginState.nativeShareMu.Unlock()
				state.lease.unlock()
				in.endInvocation()
				return nil, fmt.Errorf("wago: open prepared session host entry: invalid fixed scalar signature")
			}
			prepared, prepareErr := in.eng.PrepareHostScalarFixedCall(runtimebridge.GrantHostScalarCall(), fn.entry, in.serArgs, in.jm, in.trap, in.results, in.ctrl, rawSlots)
			if prepareErr != nil {
				entry.unlockExecution()
				pluginState.nativeShareMu.Unlock()
				state.lease.unlock()
				in.endInvocation()
				return nil, fmt.Errorf("wago: open prepared session host entry: %w", prepareErr)
			}
			state.host = true
			if (in.boundedHostSegments() || in.boundedFixedSharedHostPortal()) && preparedHostFixedEnabled {
				if err := prepared.EnableBoundedSegments(runtimebridge.GrantHostScalarCall()); err != nil {
					entry.unlockExecution()
					pluginState.nativeShareMu.Unlock()
					state.lease.unlock()
					in.endInvocation()
					return nil, err
				}
			}
			state.entry = entry
			state.hostCall = prepared
			if in.hostCall == nil {
				in.hostCall = in.newHostDispatch()
			}
			state.hostActivation = hostLoopActivation{
				root:                        in,
				ctrl:                        offHeapSlicePtr(in.ctrl),
				state:                       pluginState,
				entryNativeMu:               entry.local,
				preparedMigration:           &state.hostGate.migrated,
				parkedNativeContextReusable: in.parkedHostControlReusable(),
			}
			if preparedHostFixedEnabled {
				switch in.syncHosts[0].scalarKind {
				case syncHostTypedI32:
					state.hostFixed = state.hostActivation.dispatchSingleTypedI32FixedPortal
				case syncHostTypedI32x2:
					state.hostFixed = state.hostActivation.dispatchSingleTypedI32x2FixedPortal
				}
			}
			state.hostGate.active = &state.active
			pluginState.preparedHostGate = &state.hostGate
			pluginState.nativeShareMu.Unlock()
			return s, nil
		}
		pluginState.nativeShareMu.Unlock()
	}
	return s, nil
}

// Close releases the session reservation. It is safe to call more than once.
func (s *PreparedSession) Close() {
	if s == nil || s.state == nil {
		return
	}
	state := s.state
	// A host callback may close the session that is currently invoking it. The
	// native activation has temporarily parked its lease at that point, so defer
	// destruction until the outer call has restored and left native execution.
	if state.guardCalls && state.active.Load() {
		state.closeRequested.Store(true)
		return
	}
	state.closeNow()
}

func (state *preparedSessionState) closeNow() {
	if !state.closed.CompareAndSwap(false, true) {
		return
	}
	fn := state.fn
	var cleanup resourceCleanup
	if state.fast {
		cleanup.run(fn.in.ensurePluginState().invokeMu.Unlock)
	} else {
		if state.host {
			cleanup.run(func() { state.dropHostLease(state.hostGate.migrated.Load()) })
		}
		cleanup.run(state.lease.unlock)
	}
	cleanup.run(fn.in.endInvocation)
	cleanup.finish()
}

// Invoke calls the reserved prepared function. Returned results have the same
// instance-owned lifetime as WasmFunc.Invoke results.
func (s *PreparedSession) Invoke(args ...uint64) ([]uint64, error) {
	if s != nil && s.state != nil && !s.state.closed.Load() {
		switch len(args) {
		case 0:
			return s.invokeFixed(0, 0, 0, 0, 0)
		case 1:
			return s.invokeFixed(1, args[0], 0, 0, 0)
		case 2:
			return s.invokeFixed(2, args[0], args[1], 0, 0)
		case 3:
			return s.invokeFixed(3, args[0], args[1], args[2], 0)
		case 4:
			return s.invokeFixed(4, args[0], args[1], args[2], args[3])
		}
	}
	return s.invokeArgs(args)
}

// Invoke0 calls the reserved function with no argument slots.
func (s *PreparedSession) Invoke0() ([]uint64, error) { return s.invokeFixed(0, 0, 0, 0, 0) }

// Invoke1 calls the reserved function with one argument slot.
func (s *PreparedSession) Invoke1(a0 uint64) ([]uint64, error) {
	if s != nil && s.state != nil && !s.state.closed.Load() {
		if s.state.fastLeafInt1 {
			return s.state.fn.invokeDirectInt1Leaf(a0)
		}
		if s.state.fastDirectInt1 {
			return s.state.fn.invokeDirectInt1Prebound(a0)
		}
	}
	return s.invokeFixed(1, a0, 0, 0, 0)
}

// Invoke2 calls the reserved function with two argument slots.
func (s *PreparedSession) Invoke2(a0, a1 uint64) ([]uint64, error) {
	if (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64") && s != nil && s.state != nil && s.state.privateHost != nil && s.state.privateHost.owner != nil {
		if out, err, admitted := s.tryPrivateFixed2(a0, a1); admitted {
			return out, err
		}
	}
	if (goruntime.GOARCH == "amd64" || goruntime.GOARCH == "arm64") && s != nil && s.state != nil && s.state.privateHost != nil && s.state.privateHost.viewOwner != nil {
		if out, err, admitted := s.tryPrivateViewFixed2(a0, a1); admitted {
			return out, err
		}
	}
	return s.invokeFixed(2, a0, a1, 0, 0)
}

// Invoke3 calls the reserved function with three argument slots.
func (s *PreparedSession) Invoke3(a0, a1, a2 uint64) ([]uint64, error) {
	return s.invokeFixed(3, a0, a1, a2, 0)
}

// Invoke4 calls the reserved function with four argument slots.
func (s *PreparedSession) Invoke4(a0, a1, a2, a3 uint64) ([]uint64, error) {
	return s.invokeFixed(4, a0, a1, a2, a3)
}

func (s *PreparedSession) invokeFixed(count int, a0, a1, a2, a3 uint64) (result []uint64, resultErr error) {
	if s == nil || s.state == nil || s.state.closed.Load() {
		return nil, fmt.Errorf("wago: invoke closed prepared session")
	}
	state := s.state
	fn := state.fn
	if count != fn.paramSlots {
		return nil, fmt.Errorf("%s expects %d arg slot(s), got %d", fn.export, fn.paramSlots, count)
	}

	if state.fast {
		if guardedGrowthForImage && fn.guardedMemoryGrow {
			defer state.commitGuardedGrowth()
		}
		if directWideArityForImage && fn.directIntFast && fn.resultSlots > 2 {
			args := [4]uint64{a0, a1, a2, a3}
			return fn.invokeDirectIntWideSession(args[:count])
		}
		if directFloatForImage && fn.directFloatFast {
			args := [4]uint64{a0, a1, a2, a3}
			return fn.invokeDirectFloatSession(args[:count])
		}
		if directMixedForImage && fn.directMixedInfo != 0 {
			args := [4]uint64{a0, a1, a2, a3}
			return fn.invokeDirectMixedSession(args[:count])
		}
		if !directFixedOrPairForImage || !fn.directIntFast {
			args := [4]uint64{a0, a1, a2, a3}
			return fn.invokeScalarAdmitted(args[:count])
		}
		return fn.invokeDirectIntSession(a0, a1, a2, a3)
	}
	var gcLease gcInvocationLease
	var owned bool
	var cleanup resourceCleanup
	cleanup.run(func() {
		if resultErr = state.beginCallOwned(&gcLease, &owned); resultErr == nil {
			result, resultErr = state.invokeFixedCall(count, a0, a1, a2, a3)
		}
	})
	if owned {
		if guardedGrowthForImage && fn.guardedMemoryGrow {
			cleanup.run(state.commitGuardedGrowth)
		}
		cleanup.run(func() { state.endCall(&gcLease) })
	}
	cleanup.finish()
	return result, resultErr
}

// A retained host session still owns its native execution lease after the call.
// Other entry modes release theirs before this deferred commit runs.
func (state *preparedSessionState) commitGuardedGrowth() {
	if state.host {
		state.fn.in.commitGuardedGrowthLocked()
	} else {
		state.fn.in.commitGuardedGrowth()
	}
}

func (state *preparedSessionState) invokeFixedCall(count int, a0, a1, a2, a3 uint64) (result []uint64, resultErr error) {
	fn := state.fn
	if codeProfileEnabled && fn.in.boundaryProfile() != nil {
		span, restore := fn.in.beginProfileInvocation(fn.export)
		defer restore()
		completed := false
		defer finishProfileBoundary(span, &resultErr, &completed)
		result, resultErr = state.invokeFixedCallBody(count, a0, a1, a2, a3)
		completed = true
		return result, resultErr
	}
	return state.invokeFixedCallBody(count, a0, a1, a2, a3)
}

func (state *preparedSessionState) invokeFixedCallBody(count int, a0, a1, a2, a3 uint64) (result []uint64, resultErr error) {
	fn := state.fn
	args := [4]uint64{a0, a1, a2, a3}
	if state.host {
		return state.invokeScalarHostReserved(args[:count])
	}
	if fn.scalarFast {
		if !codeProfileEnabled && fn.boundedNumericHost && !fn.gcMaintenance && fn.in.preparedFastStateValid() && fn.in.usesIndependentExecution() && !fn.in.guestStorageBorrowed() {
			if state.privateHost != nil && fn.in.eng.PreparedScalarHost() == state.privateHost.prepared && offHeapSlicePtr(fn.in.ctrl) == state.privateHost.activation.ctrl {
				return state.privateHost.invokeOwned(fn, args[:count])
			}
			return fn.invokeBoundedNumericAdmitted(args[:count])
		}
		return fn.invokeScalarAdmitted(args[:count])
	}
	return fn.invokeGeneralAdmitted(args[:count])
}

func (s *PreparedSession) invokeArgs(args []uint64) (result []uint64, resultErr error) {
	if s == nil || s.state == nil || s.state.closed.Load() {
		return nil, fmt.Errorf("wago: invoke closed prepared session")
	}
	state := s.state
	fn := state.fn
	if len(args) != fn.paramSlots {
		return nil, fmt.Errorf("%s expects %d arg slot(s), got %d", fn.export, fn.paramSlots, len(args))
	}
	if state.fast {
		if guardedGrowthForImage && fn.guardedMemoryGrow {
			defer state.commitGuardedGrowth()
		}
		if directWideArityForImage && fn.directIntFast && (len(args) > 4 || fn.resultSlots > 2) {
			return fn.invokeDirectIntWideSession(args)
		}
		if directFloatForImage && fn.directFloatFast {
			return fn.invokeDirectFloatSession(args)
		}
		return fn.invokeScalarAdmitted(args)
	}
	var gcLease gcInvocationLease
	var owned bool
	var cleanup resourceCleanup
	cleanup.run(func() {
		if resultErr = state.beginCallOwned(&gcLease, &owned); resultErr == nil {
			result, resultErr = state.invokeArgsCall(args)
		}
	})
	if owned {
		if guardedGrowthForImage && fn.guardedMemoryGrow {
			cleanup.run(state.commitGuardedGrowth)
		}
		cleanup.run(func() { state.endCall(&gcLease) })
	}
	cleanup.finish()
	return result, resultErr
}

func (state *preparedSessionState) invokeArgsCall(args []uint64) (result []uint64, resultErr error) {
	fn := state.fn
	if codeProfileEnabled && fn.in.boundaryProfile() != nil {
		span, restore := fn.in.beginProfileInvocation(fn.export)
		defer restore()
		completed := false
		defer finishProfileBoundary(span, &resultErr, &completed)
		result, resultErr = state.invokeArgsCallBody(args)
		completed = true
		return result, resultErr
	}
	return state.invokeArgsCallBody(args)
}

func (state *preparedSessionState) invokeArgsCallBody(args []uint64) (result []uint64, resultErr error) {
	fn := state.fn
	if state.host {
		return state.invokeScalarHostReserved(args)
	}
	if fn.scalarFast {
		if !codeProfileEnabled && fn.boundedNumericHost && !fn.gcMaintenance && fn.in.preparedFastStateValid() && fn.in.usesIndependentExecution() && !fn.in.guestStorageBorrowed() {
			return fn.invokeBoundedNumericAdmitted(args)
		}
		return fn.invokeScalarAdmitted(args)
	}
	return fn.invokeGeneralAdmitted(args)
}

// Specialized private drivers share this acquisition boundary while retaining
// their existing host-panic conversion and native restoration.
func (state *preparedSessionState) beginCall(gcLease *gcInvocationLease) (err error) {
	var owned bool
	var cleanup resourceCleanup
	cleanup.run(func() { err = state.beginCallOwned(gcLease, &owned) })
	if cleanup.panicked && owned {
		cleanup.run(func() { state.endCall(gcLease) })
	}
	cleanup.finish()
	return err
}

func (state *preparedSessionState) beginCallOwned(gcLease *gcInvocationLease, owned *bool) error {
	if state.guardCalls && !state.active.CompareAndSwap(false, true) {
		return fmt.Errorf("wago: prepared session is already active")
	}
	*owned = true
	in := state.fn.in
	// Cached host admission proves that the instance has no local or reachable
	// collector domain. Recheck the revocable flags on every call so resource
	// sharing falls back to the ordinary per-call GC lease before dispatch.
	if state.host {
		if state.hostLeaseValid() {
			return nil
		}
		state.dropHostLease(false)
	}
	// Avoid materializing a domain lease for instances with no reachable GC.
	// These flags are revocable and must be checked on every call.
	if !in.mayNeedGCInvocationLease() {
		return nil
	}
	*gcLease = in.lockGCInvocation(state.lease.state.invocationID)
	return nil
}

func (state *preparedSessionState) endCall(gcLease *gcInvocationLease) {
	var cleanup resourceCleanup
	// Migration can retain the process native mutex. Drop it before GC/global/
	// table reconciliation, while callbacks still observe an active session.
	if state.host && !state.hostLeaseValid() {
		cleanup.run(func() { state.dropHostLease(state.hostGate.migrated.Load()) })
	}
	if gcLease.isAcquired() {
		gcLease.release(&cleanup)
	}
	if in := state.fn.in; in.table != nil || in.mayImportFuncrefStorage() && in.importsFuncrefStorage() {
		cleanup.run(in.reconcileFuncrefRoots)
	}
	if !state.guardCalls {
		cleanup.finish()
		return
	}
	if state.closeRequested.Load() {
		cleanup.run(state.closeNow)
	}
	state.active.Store(false)
	cleanup.finish()
}

func (state *preparedSessionState) invokeScalarHostReserved(args []uint64) ([]uint64, error) {
	// endCall drops a revoked cached lease before shared reconciliation and
	// preserves a raw body panic through later cleanup.
	return state.fn.invokeScalarHostReserved(args, state.hostCall, state.hostFixed, &state.hostActivation)
}

func (state *preparedSessionState) hostLeaseValid() bool {
	in := state.fn.in
	flags := in.executionFlags.Load()
	return !in.hasNativeCollector() && flags&executionFlagIndependent != 0 && flags&preparedFastBlocked == 0
}

func (state *preparedSessionState) dropHostLease(migrated bool) {
	// Failed RV64 detachment retains its exact scope in the root pool. This
	// prepared session must still forget its released native mutex, so later
	// Close/endCall cannot unlock it twice while quarantine awaits a retry.
	defer state.clearHostLease()
	if migrated {
		err := railshotRetireNativeTableTargets(state.entry.tables)
		nativeExecutionMu.Unlock()
		if err != nil {
			panic(invalidHostReference{err: err})
		}
		railshotReleaseNativeTableTargets(state.entry.tables)
	} else {
		state.entry.unlockExecution()
	}
}

func (state *preparedSessionState) clearHostLease() {
	pluginState := state.fn.in.ensurePluginState()
	pluginState.nativeShareMu.Lock()
	if pluginState.preparedHostGate == &state.hostGate {
		pluginState.preparedHostGate = nil
	}
	pluginState.nativeShareMu.Unlock()
	state.entry = executionLease{}
	state.host = false
	state.hostCall = nil
}
