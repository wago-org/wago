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

	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

// InstanceManager is a plugin-scoped owner for instances created through the
// instance.manage authority. It lets plugins implement bounded pools, workers,
// schedulers, and routers without exposing runtime internals. Runtime.Close
// closes every still-owned instance in reverse plugin load order.
type InstanceManager struct {
	mu           sync.Mutex
	rt           *Runtime
	owner        string
	instances    map[*ManagedInstance]struct{}
	byInstance   map[*Instance]*ManagedInstance
	closed       bool
	budget       AuthorityScope
	live         uint32
	memoryBytes  uint64
	dispatchMu   sync.Mutex
	dispatchCode *Compiled
	dispatchBase uintptr
	pending      sync.WaitGroup
	draining     []*Instance
	drainOnce    sync.Once
	drainErr     error
}

// ManagedInstance is one instance whose lifetime is owned by an
// InstanceManager. Close initiates logical close; WaitClosed waits for terminal
// completion. Manager ownership ends automatically at terminal completion.
type ManagedInstance struct {
	mu          sync.Mutex
	manager     *InstanceManager
	value       *Instance
	closed      bool
	closedValue *Instance
	memoryBytes uint64
}

var (
	voidFuncTypeKeyOnce  sync.Once
	voidFuncTypeKeyValue uint64
)

func voidFuncTypeKey() uint64 {
	voidFuncTypeKeyOnce.Do(func() {
		voidFuncTypeKeyValue = wasm.StructuralFuncTypeKey(&wasm.CompType{Kind: wasm.CompFunc})
	})
	return voidFuncTypeKeyValue
}

func newPendingInstanceManager(owner string, budget AuthorityScope) *InstanceManager {
	return &InstanceManager{owner: owner, budget: budget, instances: map[*ManagedInstance]struct{}{}, byInstance: map[*Instance]*ManagedInstance{}}
}

func (m *InstanceManager) activate(rt *Runtime) {
	m.rt = rt
	rt.managedActive.Store(true)
}

func (m *InstanceManager) caller(caller HostModule) (*Instance, error) {
	if m == nil {
		return nil, fmt.Errorf("wago: nil instance manager")
	}
	h, ok := resolveHostCaller(caller)
	if !ok || !h.valid() || h.in == nil || h.in.rt != m.rt {
		return nil, fmt.Errorf("wago: managed operation requires an active caller: %w", ErrPermissionDenied)
	}
	return h.in, nil
}

// ManagedCaller resolves a caller belonging to an instance owned by this manager.
func (m *InstanceManager) ManagedCaller(caller HostModule) (*ManagedInstance, error) {
	in, err := m.caller(caller)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	owned := m.byInstance[in]
	m.mu.Unlock()
	if owned == nil {
		return nil, fmt.Errorf("wago: caller is not owned by this plugin")
	}
	return owned, nil
}

// CallerIdentity returns only the comparable identity of the active caller.
// It does not grant invocation, close, export, memory, or management access.
func (m *InstanceManager) CallerIdentity(caller HostModule) (InstanceIdentity, error) {
	in, err := m.caller(caller)
	if err != nil {
		return InstanceIdentity{}, err
	}
	return InstanceIdentity{value: in}, nil
}

// WatchCaller returns a channel signaled when caller's synchronous authority
// expires. The cancel function must be called when the watcher is no longer used.
func (m *InstanceManager) WatchCaller(caller HostModule) (<-chan struct{}, func(), error) {
	if m == nil {
		return nil, nil, fmt.Errorf("wago: nil instance manager")
	}
	h, ok := resolveHostCaller(caller)
	if !ok || !h.valid() || h.in == nil || h.in.rt != m.rt {
		return nil, nil, fmt.Errorf("wago: managed operation requires an active caller: %w", ErrPermissionDenied)
	}
	w := &hostCallWaiter{generation: h.generation, wake: make(chan struct{}, 1)}
	if !h.registerWait(w) {
		return nil, nil, fmt.Errorf("wago: caller watcher unavailable")
	}
	return w.wake, func() { h.unregisterWait(w) }, nil
}

// Instantiate creates a runtime-aware instance owned by this plugin service.
func (m *InstanceManager) Instantiate(ctx context.Context, mod *Module, opts ...InstantiateOption) (*ManagedInstance, error) {
	if m == nil {
		return nil, fmt.Errorf("wago: nil instance manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	memoryBytes, err := managedMemoryReservation(mod)
	if err != nil {
		return nil, fmt.Errorf("wago: plugin %s module memory limits: %v: %w", m.owner, err, ErrPermissionDenied)
	}
	m.mu.Lock()
	if m.closed || m.rt == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: instance manager is inactive or closed")
	}
	rt := m.rt
	if m.budget.MaxInstances != 0 && m.live >= m.budget.MaxInstances {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: plugin %s managed-instance limit %d reached: %w", m.owner, m.budget.MaxInstances, ErrPermissionDenied)
	}
	if m.budget.MaxMemoryBytes != 0 && memoryBytes > m.budget.MaxMemoryBytes-m.memoryBytes {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: plugin %s module memory total %d; aggregate managed memory reservation %d + %d exceeds budget %d: %w", m.owner, memoryBytes, m.memoryBytes, memoryBytes, m.budget.MaxMemoryBytes, ErrPermissionDenied)
	}
	m.live++
	m.memoryBytes += memoryBytes
	m.pending.Add(1)
	m.mu.Unlock()
	defer m.pending.Done()
	in, err := rt.instantiateOrigin(ctx, mod, InstantiateManaged, true, opts...)
	if err != nil {
		m.mu.Lock()
		m.live--
		m.memoryBytes -= memoryBytes
		m.mu.Unlock()
		return nil, err
	}
	return m.adopt(in, memoryBytes)
}

func managedMemoryReservation(mod *Module) (uint64, error) {
	if mod == nil || mod.c == nil || mod.c.memoryCount() == 0 {
		return 0, nil
	}
	return mod.c.declaredMemoryMaxBytes()
}

func (m *InstanceManager) adopt(in *Instance, memoryBytes uint64) (*ManagedInstance, error) {
	owned := &ManagedInstance{manager: m, value: in, memoryBytes: memoryBytes}
	in.referenceLifetime().afterPhysicalRelease(func() { m.releaseReservation(memoryBytes) })
	// Registration and terminal detachment use the same lock order. A child
	// closed during creation must not acquire an ownership record afterward.
	in.lifeMu.Lock()
	m.mu.Lock()
	if m.closed || in.isLogicallyClosed() {
		m.mu.Unlock()
		in.lifeMu.Unlock()
		closeErr := in.closeAndWait()
		return nil, joinPrimary(fmt.Errorf("wago: instance or manager closed during instantiation"), closeErr)
	}
	m.instances[owned] = struct{}{}
	m.byInstance[in] = owned
	in.finalizers.managed = owned
	m.mu.Unlock()
	in.lifeMu.Unlock()
	return owned, nil
}

// Fork creates a managed instance of the active caller's module with the same
// safe host functions, by-value globals, GC configuration, and runtime policy.
// Borrowed memories, tables, globals, and cross-instance exports are rejected.
func (m *InstanceManager) Fork(ctx context.Context, caller HostModule) (*ManagedInstance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parent, err := m.caller(caller)
	if err != nil {
		return nil, err
	}
	hooks, operation, err := m.rt.beginOperationGeneration("managed Fork", true)
	if err != nil {
		return nil, err
	}
	defer operation.end()
	imports, err := managedForkImports(parent)
	if err != nil {
		return nil, err
	}
	memoryBytes, err := managedMemoryReservation(&Module{c: parent.c})
	if err != nil {
		return nil, fmt.Errorf("wago: plugin %s module memory limits: %v: %w", m.owner, err, ErrPermissionDenied)
	}
	m.mu.Lock()
	if m.closed || m.rt == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: instance manager is inactive or closed")
	}
	if m.budget.MaxInstances != 0 && m.live >= m.budget.MaxInstances {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: plugin %s managed-instance limit %d reached: %w", m.owner, m.budget.MaxInstances, ErrPermissionDenied)
	}
	if m.budget.MaxMemoryBytes != 0 && memoryBytes > m.budget.MaxMemoryBytes-m.memoryBytes {
		m.mu.Unlock()
		return nil, fmt.Errorf("wago: plugin %s module memory total %d; aggregate managed memory reservation %d + %d exceeds budget %d: %w", m.owner, memoryBytes, m.memoryBytes, memoryBytes, m.budget.MaxMemoryBytes, ErrPermissionDenied)
	}
	m.live++
	m.memoryBytes += memoryBytes
	m.pending.Add(1)
	rt := m.rt
	m.mu.Unlock()
	defer m.pending.Done()
	rt.mu.Lock()
	bindings := rt.snapshotModuleBindingsLocked(hooks)
	rt.mu.Unlock()
	state := parent.pluginState.Load()
	var gc GCConfig
	hasGC := state != nil && state.gcConfig != nil
	if hasGC {
		gc = *state.gcConfig
	}
	pluginGCImports := parent.pluginGCImportSet()
	mod, err := buildModule(parent.c, bindings)
	var child *Instance
	if err == nil {
		child, err = rt.instantiateWithHooksOrigin(ctx, mod, imports, pluginGCImports, gc, hasGC, parent.syncMode, int(parent.invokeCacheSlotCount()), 0, InstantiateManaged, hooks, operation.reservation)
	}
	if err != nil {
		m.mu.Lock()
		m.live--
		m.memoryBytes -= memoryBytes
		m.mu.Unlock()
		return nil, err
	}
	return m.adopt(child, memoryBytes)
}

func managedForkImports(parent *Instance) (resolvedImports, error) {
	imports := make(resolvedImports, len(parent.c.Imports)+len(parent.c.GlobalImports)+2)
	copyImport := func(key string) error {
		v, ok := parent.imports[key]
		if !ok {
			return fmt.Errorf("managed fork import %q is missing", key)
		}
		_, ownedHostRef := v.(*HostFuncRef)
		if !ownedHostRef && isHostCallback(v) {
			imports[key] = v
			return nil
		}
		switch x := v.(type) {
		case GlobalImport:
			if x.Global != nil {
				return fmt.Errorf("managed fork import %q borrows a global: %w", key, ErrManagedImportLifetime)
			}
			imports[key] = x
		default:
			return fmt.Errorf("managed fork import %q has unsafe lifetime type %T: %w", key, v, ErrManagedImportLifetime)
		}
		return nil
	}
	for i, displayKey := range parent.c.Imports {
		key := parent.c.functionImportBindingKey(i)
		if err := copyImport(key); err != nil {
			return nil, fmt.Errorf("managed fork function import %q: %w", displayKey, err)
		}
	}
	for _, imp := range parent.c.GlobalImports {
		if err := copyImport(importBindingMapKey(imp.Module, imp.Name)); err != nil {
			return nil, err
		}
	}
	if parent.c.memoryImport != "" {
		if err := copyImport(parent.c.memoryImportBindingKey(0)); err != nil {
			return nil, err
		}
	}
	if parent.c.tableImport != "" {
		if err := copyImport(parent.c.tableImportBindingKey(0)); err != nil {
			return nil, err
		}
	}
	return imports, nil
}

// ValidateVoidTableEntry verifies that index is a non-null () -> () funcref.
func (m *ManagedInstance) ValidateVoidTableEntry(index uint32) error {
	in := m.Instance()
	if in == nil {
		return fmt.Errorf("wago: managed instance is closed")
	}
	if err := in.beginInvocation(); err != nil {
		return fmt.Errorf("wago: managed instance validation: %w", err)
	}
	defer in.endInvocation()
	return validateVoidTableEntry(in, index)
}

func validateVoidTableEntry(in *Instance, index uint32) error {
	if in == nil || in.c == nil || !in.c.HasTable || in.c.tableElementType(0) != ValFuncRef {
		return fmt.Errorf("wago: instance has no funcref table")
	}
	unlockNative := in.lockInstanceNativeStateForHostAccess()
	defer unlockNative()
	desc := railshotManagedTableDescriptor(in)
	if len(desc) < 8 {
		return fmt.Errorf("wago: instance has no table")
	}
	size := binary.LittleEndian.Uint32(desc)
	if index >= size {
		return fmt.Errorf("wago: table index %d out of bounds (size %d)", index, size)
	}
	off := 8 + int(index)*coreruntime.TableEntryBytes
	if off < 8 || off+coreruntime.TableEntryBytes > len(desc) {
		return fmt.Errorf("wago: table descriptor is truncated")
	}
	entry := desc[off : off+coreruntime.TableEntryBytes]
	if binary.LittleEndian.Uint64(entry) == 0 {
		return fmt.Errorf("wago: table index %d is null", index)
	}
	if got, want := binary.LittleEndian.Uint64(entry[8:]), voidFuncTypeKey(); got != want {
		return fmt.Errorf("wago: table index %d has signature key %d, want () -> () (%d)", index, got, want)
	}
	return nil
}

// InvokeVoidTable invokes a validated () -> () table entry on this managed
// instance. Calls on one instance must be serialized by the owning plugin.
func (m *ManagedInstance) InvokeVoidTable(ctx context.Context, index uint32) error {
	if m == nil {
		return fmt.Errorf("wago: managed instance is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	in, manager := m.value, m.manager
	m.mu.Unlock()
	if in == nil || manager == nil {
		return fmt.Errorf("wago: managed instance is closed")
	}
	if err := in.beginInvocation(); err != nil {
		return fmt.Errorf("wago: managed instance invocation: %w", err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(ctx, 0)
	if err != nil {
		return err
	}
	defer state.unlockInvocation()
	if err := validateVoidTableEntry(in, index); err != nil {
		return err
	}
	if entry, handled, err := railshotManagedVoidTableEntry(in, index); handled {
		if err != nil {
			return err
		}
		return in.invokeVoidEntry(ctx, entry, noPluginReservation())
	}
	base, err := manager.ensureVoidDispatcher()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(in.serArgs) < 8 {
		return fmt.Errorf("wago: managed invocation argument buffer is unavailable")
	}
	binary.LittleEndian.PutUint64(in.serArgs, uint64(index))
	return in.invokeVoidEntry(ctx, base, noPluginReservation())
}

func (m *InstanceManager) ensureVoidDispatcher() (uintptr, error) {
	m.dispatchMu.Lock()
	defer m.dispatchMu.Unlock()
	if m.dispatchBase != 0 {
		return m.dispatchBase, nil
	}
	m.mu.Lock()
	closed, rt := m.closed, m.rt
	m.mu.Unlock()
	if closed || rt == nil {
		return 0, fmt.Errorf("wago: instance manager is closed")
	}
	c, err := compileManagedVoidDispatcher(rt.cfg)
	if err != nil {
		return 0, fmt.Errorf("compile managed call_indirect dispatcher: %w", err)
	}
	base, err := c.acquireCode()
	if err != nil {
		_ = c.Close()
		return 0, err
	}
	if len(c.Entry) != 1 {
		c.releaseCode()
		_ = c.Close()
		return 0, fmt.Errorf("managed dispatcher has %d entries", len(c.Entry))
	}
	if c.isLazy() {
		if err := c.ensureLazyCompiled1(0); err != nil {
			c.releaseCode()
			_ = c.Close()
			return 0, err
		}
	}
	m.dispatchCode, m.dispatchBase = c, base+uintptr(c.Entry[0])
	return m.dispatchBase, nil
}

var managedVoidDispatcherWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x08, 0x02, 0x60, 0x00, 0x00, 0x60, 0x01, 0x7f, 0x00,
	0x03, 0x02, 0x01, 0x01,
	0x04, 0x04, 0x01, 0x70, 0x00, 0x00,
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x20, 0x00, 0x11, 0x00, 0x00, 0x0b,
}

// Instance returns the managed runtime instance. It is nil after Close.
func (m *ManagedInstance) Instance() *Instance {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	in := m.value
	m.mu.Unlock()
	return in
}

// Identity returns the opaque comparable identity of this managed instance.
// It is zero after the managed instance has been logically closed.
func (m *ManagedInstance) Identity() InstanceIdentity {
	return InstanceIdentity{value: m.Instance()}
}

// Close initiates logical close without waiting for active invocations or
// terminal close hooks. The first call runs BeforeClose synchronously and
// returns its logical-close error. Repeated calls, including calls from
// BeforeClose and AfterClose, join the same operation without waiting for it.
// Manager ownership is removed automatically at terminal completion.
func (m *ManagedInstance) Close() error {
	_, err := m.closeLogical()
	return err
}

// WaitClosed initiates close if necessary, then waits until logical close,
// admitted invocations, and terminal close hooks are complete. It returns the
// joined logical and terminal errors, without waiting for retained references
// to release physical resources. Do not call it from a close callback on the
// same instance: that callback is part of the completion condition.
func (m *ManagedInstance) WaitClosed() error {
	in, err := m.closeLogical()
	if in != nil {
		return in.waitTerminalClose()
	}
	return err
}

type managedTerminalClose struct {
	manager  *InstanceManager
	instance *Instance
}

// detachTerminalClose is called exactly once with the instance lifeMu held.
// An in-flight record bridges removal from instances to terminal publication,
// so manager drain sees either the ManagedInstance or its exact Instance.
func (m *ManagedInstance) detachTerminalClose() managedTerminalClose {
	m.mu.Lock()
	manager := m.manager
	m.manager = nil
	if !m.closed {
		m.closed, m.closedValue, m.value = true, m.value, nil
		m.memoryBytes = 0
	}
	detached := managedTerminalClose{manager: manager, instance: m.closedValue}
	if manager != nil {
		manager.mu.Lock()
		delete(manager.instances, m)
		delete(manager.byInstance, m.closedValue)
		manager.draining = append(manager.draining, m.closedValue)
		manager.mu.Unlock()
	}
	m.mu.Unlock()
	return detached
}

// completeTerminalClose publishes terminal completion under the manager lock,
// then removes the in-flight bridge. Collection, finalization and callbacks run
// before this method and therefore never hold manager or ManagedInstance locks.
func (m *ManagedInstance) completeTerminalClose(detached managedTerminalClose, state *instanceCloseState) {
	manager := detached.manager
	if manager == nil {
		state.signalTerminalDone()
		return
	}
	manager.mu.Lock()
	state.signalTerminalDone()
	for i := len(manager.draining) - 1; i >= 0; i-- {
		if manager.draining[i] != detached.instance {
			continue
		}
		copy(manager.draining[i:], manager.draining[i+1:])
		manager.draining[len(manager.draining)-1] = nil
		manager.draining = manager.draining[:len(manager.draining)-1]
		break
	}
	manager.mu.Unlock()
}

func (m *ManagedInstance) closeLogical() (*Instance, error) {
	if m == nil {
		return nil, nil
	}
	m.mu.Lock()
	if !m.closed {
		m.closed, m.closedValue, m.value = true, m.value, nil
		m.memoryBytes = 0
	}
	in, manager := m.closedValue, m.manager
	m.mu.Unlock()
	if manager != nil {
		manager.mu.Lock()
		delete(manager.byInstance, in)
		manager.mu.Unlock()
	}
	// Instance.Close owns preparation and its result. Calling it even when
	// another managed caller won admission avoids a second publication barrier.
	if in != nil {
		return in, in.Close()
	}
	return nil, nil
}

func (m *InstanceManager) releaseReservation(memoryBytes uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.live > 0 {
		m.live--
	}
	if memoryBytes <= m.memoryBytes {
		m.memoryBytes -= memoryBytes
	} else {
		m.memoryBytes = 0
	}
	m.mu.Unlock()
}

func (m *InstanceManager) closeLogical() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	// Phase 1 closes only creation/fork admission. Existing managed instances
	// remain usable by Plugin.Stop; phase 3 closes and drains them afterward.
	return nil
}

func (m *InstanceManager) drain() error {
	if m == nil {
		return nil
	}
	m.drainOnce.Do(func() { m.drainErr = m.drainInstances() })
	return m.drainErr
}

func (m *InstanceManager) drainInstances() error {
	// closed was published under m.mu before this wait, so no later pending.Add
	// can race the Wait. In-flight creators either fail or close their partial
	// instance in adopt before signaling Done.
	m.pending.Wait()
	m.mu.Lock()
	owned := make([]*ManagedInstance, 0, len(m.instances))
	for instance := range m.instances {
		owned = append(owned, instance)
	}
	// Snapshot both complementary states under one lock. Any owned instance
	// which detaches after this point is covered by its ManagedInstance waiter;
	// any already-detached terminal bridge is covered by list. No instance can
	// appear in both snapshots or disappear between them.
	list := append([]*Instance(nil), m.draining...)
	m.mu.Unlock()
	var errs []error
	for _, managed := range owned {
		_ = managed.Close()
	}
	for _, managed := range owned {
		if err := managed.WaitClosed(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, in := range list {
		if err := in.waitTerminalClose(); err != nil {
			errs = append(errs, err)
		}
	}
	m.mu.Lock()
	m.draining = nil
	m.mu.Unlock()
	m.dispatchMu.Lock()
	if m.dispatchCode != nil {
		if err := m.dispatchCode.Close(); err != nil {
			errs = append(errs, err)
		}
		m.dispatchCode.releaseCode()
		m.dispatchCode, m.dispatchBase = nil, 0
	}
	m.dispatchMu.Unlock()
	return errors.Join(errs...)
}

func (m *InstanceManager) close() error {
	return errors.Join(m.closeLogical(), m.drain())
}
