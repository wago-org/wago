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
	"strconv"
	"strings"
	"time"

	wruntime "github.com/wago-org/wago/src/core/runtime"
	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

const functionIndexInvokePrefix = "\xffwago:function-index:"

func functionIndexInvokeName(index uint32) string {
	return functionIndexInvokePrefix + strconv.FormatUint(uint64(index), 10)
}

func parseFunctionIndexInvokeName(name string) (uint32, bool) {
	if !strings.HasPrefix(name, functionIndexInvokePrefix) {
		return 0, false
	}
	n, err := strconv.ParseUint(name[len(functionIndexInvokePrefix):], 10, 32)
	return uint32(n), err == nil
}

// InvokeFunctionIndexContext invokes a function by its Wasm function index.
// It is the indexed counterpart of InvokeContext and is primarily useful after
// resolving a funcref table entry with TableFunctionIndex.
func (in *Instance) InvokeFunctionIndexContext(ctx context.Context, index uint32, args ...uint64) ([]uint64, error) {
	return in.InvokeContext(ctx, functionIndexInvokeName(index), args...)
}

// InvokeValues is the high-level, context-aware, typed invocation: arguments and results
// are typed Values checked against the export's signature. It wraps the low-level
// Invoke (untyped uint64 slots). ctx is honored for cancellation before the call
// begins. When the instance was created through a Runtime, its BeforeInvoke and
// AfterInvoke hooks fire around the call. Reference Values carry one opaque
// uint64 token slot; non-null funcrefs are valid only in the Runtime store (or
// standalone private store) that issued them. The exact staged basic-struct
// result may also return one bounded GCRef token that must be released through
// its producer Instance. Accepting a reference-typed module remains controlled
// by compiler feature support. v128
// parameters/results are not expressible as a Value; use Invoke for those.
//
// Deprecated: Use Invoke for raw-slot calls or InvokeContext when cancellation
// is required. InvokeValues remains available for typed checks, independently
// owned result slices, and Runtime invoke hooks, which Invoke does not provide.
func (in *Instance) InvokeValues(ctx context.Context, export string, args ...Value) ([]Value, error) {
	if err := in.beginInvocation(); err != nil {
		return nil, fmt.Errorf("call %q: %w", export, err)
	}
	defer in.endInvocation()
	state, err := in.lockInvocationContext(ctx, 0)
	if err != nil {
		return nil, err
	}
	defer state.unlockInvocation()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	params, results, err := in.signatureViewCached(export)
	if err != nil {
		return nil, err
	}
	if len(args) != len(params) {
		return nil, fmt.Errorf("%s expects %d arg(s), got %d", export, len(params), len(args))
	}
	var inlineSlots [4]uint64
	slots := inlineSlots[:]
	if len(args) > len(inlineSlots) {
		slots = make([]uint64, len(args))
	} else {
		slots = slots[:len(args)]
	}
	for i, a := range args {
		if params[i] == ValV128 {
			return nil, fmt.Errorf("%s param %d is v128; use Invoke for v128 values", export, i)
		}
		if a.typ != params[i] {
			return nil, fmt.Errorf("%s param %d is %s, got %s", export, i, params[i], a.typ)
		}
		slots[i] = a.bits
	}
	for i, r := range results {
		if r == ValV128 {
			return nil, fmt.Errorf("%s result %d is v128; use Invoke for v128 values", export, i)
		}
	}
	contexts := invocationContextSetFor(ctx)

	// Fast path: no runtime or no invoke hooks — invoke directly under the one
	// already-admitted invocation lease, with no plugin reservation allocation.
	if !pluginRuntimeBuilt || in.rt == nil {
		out, err := in.callInnerAdmitted(export, slots, results, contexts, noPluginReservation())
		return out, contextInterruptError(ctx, err)
	}
	hooks := in.rt.loadHooks()
	if len(hooks.beforeInvoke) == 0 && len(hooks.afterInvoke) == 0 {
		out, err := in.callInnerAdmitted(export, slots, results, contexts, noPluginReservation())
		return out, contextInterruptError(ctx, err)
	}
	reservation, err := reservePluginOperation(hooks.operationGates)
	if err != nil {
		return nil, err
	}
	defer releasePluginReservation(reservation)

	request := InvocationRequest{Operation: OperationIdentity{value: &operationIdentityToken{}}, Instance: InstanceIdentity{value: in}, Export: export, Args: append([]Value(nil), args...), Start: time.Now(), reservation: reservation}
	emitAfter := func(event InvocationEvent) error {
		var hookErrs []error
		for _, fn := range hooks.afterInvoke {
			observer := fn
			copyEvent := event
			copyEvent.Results = append([]Value(nil), event.Results...)
			if panicErr := callHookSafely("InstanceInvokeObserver", func() { observer(copyEvent) }); panicErr != nil {
				hookErrs = append(hookErrs, panicErr)
			}
		}
		return errors.Join(hookErrs...)
	}
	for _, fn := range hooks.beforeInvoke {
		interceptor := fn
		copyRequest := request
		copyRequest.Args = append([]Value(nil), request.Args...)
		var interceptErr error
		panicErr := callHookSafely("InstanceInvokeInterceptor", func() { interceptErr = interceptor(copyRequest) })
		if err := joinPrimary(interceptErr, panicErr); err != nil {
			// A BeforeInvoke veto aborts the call; report it to AfterInvoke too so
			// paired hooks can unwind.
			return nil, joinPrimary(err, emitAfter(InvocationEvent{Operation: request.Operation, Instance: request.Instance, Export: export, Err: err, Start: request.Start, reservation: reservation}))
		}
	}
	out, err := in.callInnerAdmitted(export, slots, results, contexts, reservation)
	err = contextInterruptError(ctx, err)
	err = joinPrimary(err, emitAfter(InvocationEvent{Operation: request.Operation, Instance: request.Instance, Export: export, Results: out, Err: err, Start: request.Start, reservation: reservation}))
	return out, err
}

func (in *Instance) signatureViewCached(export string) (params, results []ValType, err error) {
	if ic := in.findInvokeCache(export); ic != nil {
		if ic.li >= 0 && ic.li < len(in.c.Funcs) {
			sig := in.c.Funcs[ic.li]
			return sig.Params, sig.Results, nil
		}
		if gfi := -1 - ic.li; gfi >= 0 && gfi < len(in.c.importFuncSigs) {
			sig := in.c.importFuncSigs[gfi]
			return sig.Params, sig.Results, nil
		}
	}
	return in.c.signatureView(export)
}

func contextInterruptError(ctx context.Context, err error) error {
	if ctx == nil {
		return err
	}
	// A host callback may cancel the context just as native execution returns.
	// Whether or not the interrupt survives as a trap, cancellation during the
	// invocation must not be reported as success.
	if err == nil {
		return ctx.Err()
	}
	var trap *wruntime.TrapError
	if errors.As(err, &trap) && trap.Code == wruntime.TrapInterrupted {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
	}
	return err
}

// callInnerAdmitted performs the actual invocation and result decoding under
// the invocation lease already held by InvokeValues.
func (in *Instance) callInnerAdmitted(export string, slots []uint64, results []ValType, contexts invocationContextSet, reservation pluginReservation) ([]Value, error) {
	var raw []uint64
	var err error
	if !(codeProfileEnabled && in.boundaryProfile() != nil) && !hasPluginReservation(reservation) && contexts.interrupt == nil && contexts.callback == nil && (in.refStore == nil || in.refStore.private) {
		ic := in.findInvokeCache(export)
		if ic != nil && (directIntegerForImage && ic.directIntFast || directFloatOrMixedForImage && ic.directFloatFast) && ic.li >= 0 && ic.li < len(in.c.InternalEntry) && len(slots) == int(ic.paramSlots) && in.lockPreparedFastState() {
			defer in.unlockPreparedFastState()
			entry := in.base + uintptr(internalEntryOffset(in.c.InternalEntry[ic.li]))
			raw, err = in.invokeCachedDirectNumeric(ic, entry, slots)
		} else {
			raw, err = in.invokeAdmitted(export, slots, contexts, reservation)
		}
	} else {
		raw, err = in.invokeAdmitted(export, slots, contexts, reservation)
	}
	if err != nil {
		return nil, err
	}
	out := make([]Value, len(results))
	for i, r := range results {
		out[i] = Value{typ: r, bits: raw[i]}
	}
	return out, nil
}

// GlobalValue returns an exported global's current value, typed. Non-null
// funcrefs are translated from internal descriptors to opaque store-owned tokens;
// non-null externrefs are returned only after exact store validation.
func (in *Instance) GlobalValue(name string) (Value, error) {
	if err := in.beginInvocation(); err != nil {
		return Value{}, fmt.Errorf("global %q: %w", name, err)
	}
	defer in.endInvocation()
	unlockNative := in.lockInstanceNativeStateForHostAccess()
	defer unlockNative()
	idx, err := in.exportedGlobalIndex(name)
	if err != nil {
		return Value{}, err
	}
	g := in.c.Globals[idx]
	if g.Type == ValV128 {
		return Value{}, fmt.Errorf("exported global %q is v128; use GlobalV128", name)
	}
	cell := in.globalCells[idx]
	if value, handled, err := railshotImportedGlobalValue(in, cell); handled {
		return value, err
	}
	bits := readGlobalObject(cell, g.Type)
	if wasmGCBuilt && in.c.usesGenericGCExecution() && (g.Type == ValAnyRef || g.Type == ValI31Ref) {
		exact, err := in.c.globalExactType(idx)
		if err != nil {
			return Value{}, fmt.Errorf("global %q exact type: %w", name, err)
		}
		for {
			in.lifeMu.Lock()
			store := in.refStore
			in.lifeMu.Unlock()
			lockedDomain := in.lockGCCollector()
			state := in.publicGCState()
			state.mu.Lock()
			v6Held := in.gc != nil && in.gc.V6EnterRunning()
			bits := readGlobalObject(cell, g.Type)
			if bits != uint64(uint32(bits)) {
				if in.gc != nil {
					in.gc.V6LeaveRunning(v6Held)
				}
				state.mu.Unlock()
				unlockGCCollector(lockedDomain)
				return Value{}, fmt.Errorf("global %q contains a non-compact collector reference", name)
			}
			ref := gc.Ref(uint32(bits))
			if !in.gcRefMatchesValueType(ref, exact) {
				if in.gc != nil {
					in.gc.V6LeaveRunning(v6Held)
				}
				state.mu.Unlock()
				unlockGCCollector(lockedDomain)
				return Value{}, fmt.Errorf("global %q contains a collector reference with an incompatible exact structural type", name)
			}
			if ref.IsNull() || ref.IsI31() {
				if in.gc != nil {
					in.gc.V6LeaveRunning(v6Held)
				}
				state.mu.Unlock()
				unlockGCCollector(lockedDomain)
				return Value{typ: g.Type, bits: bits}, nil
			}
			if store == nil {
				if in.gc != nil {
					in.gc.V6LeaveRunning(v6Held)
				}
				state.mu.Unlock()
				unlockGCCollector(lockedDomain)
				if _, err := in.referenceStoreForBoundary(); err != nil {
					return Value{}, fmt.Errorf("global %q collector reference store: %w", name, err)
				}
				continue
			}
			token, err := store.issueGCRefLocked(in, state, ref, exact)
			if in.gc != nil {
				in.gc.V6LeaveRunning(v6Held)
			}
			state.mu.Unlock()
			unlockGCCollector(lockedDomain)
			if err != nil {
				return Value{}, fmt.Errorf("global %q collector reference: %w", name, err)
			}
			return Value{typ: g.Type, bits: token}, nil
		}
	}
	if isReferenceValType(g.Type) && cell.owner != nil {
		value, err := cell.getValueNoLease()
		if err != nil {
			return Value{}, fmt.Errorf("global %q: %w", name, err)
		}
		return value, nil
	}
	if (g.Type == ValAnyRef || g.Type == ValExnRef) && bits != 0 {
		return Value{}, fmt.Errorf("global %q contains a non-null %s value; public GC/exception reference egress is unsupported", name, g.Type)
	}
	if g.Type == ValFuncRef {
		exact, err := in.c.globalExactType(idx)
		if err != nil {
			return Value{}, fmt.Errorf("global %q exact type: %w", name, err)
		}
		if bits == 0 {
			if exact.Kind == ValueTypeReference && !exact.Ref.Nullable {
				return Value{}, fmt.Errorf("global %q contains null for a non-null reference type", name)
			}
		} else {
			store, err := in.funcrefStoreForEgress()
			if err != nil {
				return Value{}, fmt.Errorf("global %q: invalid funcref value: %w", name, err)
			}
			actual, actualTypes, ok := store.descriptorFuncrefExactType(in, bits)
			if !ok || !valueTypeSubtype(actual, actualTypes, exact, in.c.Types) {
				return Value{}, fmt.Errorf("global %q contains a funcref with an incompatible exact structural type", name)
			}
			token, err := store.issue(in, bits)
			if err != nil {
				return Value{}, fmt.Errorf("global %q: invalid funcref value: %w", name, err)
			}
			bits = token
		}
	}
	if g.Type == ValExternRef && bits != 0 {
		public, handled, err := in.publicExternFromGlobal(bits)
		if err != nil {
			return Value{}, fmt.Errorf("global %q: invalid externref value: %w", name, err)
		}
		if handled {
			bits = public
		} else if !in.validExternrefToken(bits) {
			return Value{}, fmt.Errorf("global %q: invalid externref value", name)
		}
	}
	return Value{typ: g.Type, bits: bits}, nil
}

// TableFunctionIndex reports the Wasm function index stored in one entry of an
// exported funcref table. A null entry returns nonNull=false. The method compares
// canonical descriptor identities and never exposes or allocates a reference
// token. It fails if a non-null entry is not a function in this instance's Wasm
// function index space.
func (in *Instance) TableFunctionIndex(name string, entry uint64) (index uint32, nonNull bool, err error) {
	if err := in.beginInvocation(); err != nil {
		return 0, false, fmt.Errorf("table %q: %w", name, err)
	}
	defer in.endInvocation()
	unlockNative := in.lockInstanceNativeStateForHostAccess()
	defer unlockNative()
	if in.c == nil {
		return 0, false, fmt.Errorf("instance has no compiled module")
	}
	tableIndex, ok := in.c.tableExports[name]
	if !ok {
		return 0, false, fmt.Errorf("no exported table %q", name)
	}
	if in.c.tableElementType(tableIndex) != ValFuncRef {
		return 0, false, fmt.Errorf("exported table %q is not a funcref table", name)
	}
	desc := in.tableDescriptor(tableIndex)
	if len(desc) < 8 {
		return 0, false, fmt.Errorf("exported table %q descriptor is invalid", name)
	}
	size := uint64(binary.LittleEndian.Uint32(desc))
	if entry >= size {
		return 0, false, fmt.Errorf("table %q index %d out of bounds (size %d)", name, entry, size)
	}
	stride := in.c.tableEntryBytes(tableIndex)
	if entry > uint64((maxInt()-8-wruntime.TableEntryRefSlotOffset)/stride) {
		return 0, false, fmt.Errorf("table %q index %d overflows host addressing", name, entry)
	}
	offset := 8 + int(entry)*stride + wruntime.TableEntryRefSlotOffset
	if offset < 8 || offset+8 > len(desc) {
		return 0, false, fmt.Errorf("exported table %q descriptor is truncated", name)
	}
	identity := binary.LittleEndian.Uint64(desc[offset:])
	if identity == 0 {
		return 0, false, nil
	}
	functionCount := in.c.NumImports + len(in.c.Funcs)
	for functionIndex := 0; functionIndex < functionCount; functionIndex++ {
		expectedOffset := (functionIndex+1)*wruntime.FuncRefDescBytes + wruntime.TableEntryRefSlotOffset
		if expectedOffset < wruntime.FuncRefDescBytes || expectedOffset+8 > len(in.funcRefDescs) {
			break
		}
		if binary.LittleEndian.Uint64(in.funcRefDescs[expectedOffset:]) == identity {
			return uint32(functionIndex), true, nil
		}
	}
	return 0, false, fmt.Errorf("table %q index %d contains a function outside this instance", name, entry)
}

// TableFunctionReference is a callable function resolved from a funcref table.
// It retains the owning instance identity internally, including when the table
// is imported from another instance.
type TableFunctionReference struct {
	owner   *Instance
	index   uint32
	params  []ValType
	results []ValType
}

func (f *TableFunctionReference) ParamTypes() []ValType {
	if f == nil {
		return nil
	}
	return append([]ValType(nil), f.params...)
}
func (f *TableFunctionReference) ResultTypes() []ValType {
	if f == nil {
		return nil
	}
	return append([]ValType(nil), f.results...)
}

// HasParkedCaller reports whether caller identifies a live native activation
// of the function's owning instance. It does not keep the callback alive.
func (f *TableFunctionReference) HasParkedCaller(caller HostModule) bool {
	return f != nil && f.owner.HasParkedCaller(caller)
}

// HasParkedCaller reports whether caller's live invocation owns a native
// activation of this instance, including through a linked shim.
func (in *Instance) HasParkedCaller(caller HostModule) bool {
	h, ok := resolveHostCaller(caller)
	return in != nil && ok && h.valid() && isNativeActive(in, h.invocationID) &&
		railshotCanReenter(in, h.invocationID)
}

func (f *TableFunctionReference) InvokeContext(ctx context.Context, args ...uint64) ([]uint64, error) {
	if f == nil || f.owner == nil {
		return nil, fmt.Errorf("wago: nil table function reference")
	}
	return f.owner.InvokeFunctionIndexContext(ctx, f.index, args...)
}
func (f *TableFunctionReference) InvokeFromHost(ctx context.Context, caller HostModule, args ...uint64) ([]uint64, error) {
	if f == nil || f.owner == nil {
		return nil, fmt.Errorf("wago: nil table function reference")
	}
	return f.owner.InvokeFunctionIndexFromHost(ctx, caller, f.index, args...)
}

// InvokeFromParkedHost is the indexed counterpart of Instance.InvokeFromParkedHost.
func (f *TableFunctionReference) InvokeFromParkedHost(ctx context.Context, caller HostModule, args ...uint64) ([]uint64, error) {
	if f == nil || f.owner == nil {
		return nil, fmt.Errorf("wago: nil table function reference")
	}
	return f.owner.InvokeFromParkedHost(ctx, caller, functionIndexInvokeName(f.index), args...)
}

// ResolveTableFunction resolves an exported funcref table entry to a callable
// reference. A null entry returns nonNull=false. Unlike TableFunctionIndex, it
// follows cross-instance table entries to their actual owning instance.
func (in *Instance) ResolveTableFunction(name string, entry uint64) (ref *TableFunctionReference, nonNull bool, err error) {
	if err := in.beginInvocation(); err != nil {
		return nil, false, fmt.Errorf("table %q: %w", name, err)
	}
	defer in.endInvocation()
	unlockNative := in.lockInstanceNativeStateForHostAccess()
	defer unlockNative()
	if in.c == nil {
		return nil, false, fmt.Errorf("instance has no compiled module")
	}
	tableIndex, ok := in.c.tableExports[name]
	if !ok {
		return nil, false, fmt.Errorf("no exported table %q", name)
	}
	if in.c.tableElementType(tableIndex) != ValFuncRef {
		return nil, false, fmt.Errorf("exported table %q is not a funcref table", name)
	}
	desc := in.tableDescriptor(tableIndex)
	if len(desc) < 8 {
		return nil, false, fmt.Errorf("exported table %q descriptor is invalid", name)
	}
	size := uint64(binary.LittleEndian.Uint32(desc))
	if entry >= size {
		return nil, false, fmt.Errorf("table %q index %d out of bounds (size %d)", name, entry, size)
	}
	stride := in.c.tableEntryBytes(tableIndex)
	if entry > uint64((maxInt()-8-wruntime.TableEntryRefSlotOffset)/stride) {
		return nil, false, fmt.Errorf("table %q index %d overflows host addressing", name, entry)
	}
	offset := 8 + int(entry)*stride + wruntime.TableEntryRefSlotOffset
	if offset < 8 || offset+8 > len(desc) {
		return nil, false, fmt.Errorf("exported table %q descriptor is truncated", name)
	}
	identity := binary.LittleEndian.Uint64(desc[offset:])
	if identity == 0 {
		return nil, false, nil
	}
	owner, canonical := in, identity
	if _, local := in.funcrefDescriptorIndex(identity); !local {
		if in.refStore == nil {
			return nil, false, fmt.Errorf("table %q index %d has no reference store", name, entry)
		}
		in.refStore.mu.Lock()
		var valid bool
		owner, canonical, valid = in.refStore.canonicalFuncrefOwnerLocked(in, identity)
		in.refStore.mu.Unlock()
		if !valid || owner == nil {
			return nil, false, fmt.Errorf("table %q index %d contains an invalid function reference", name, entry)
		}
	}
	functionIndex, ok := owner.funcrefDescriptorIndex(canonical)
	if !ok {
		return nil, false, fmt.Errorf("table %q index %d contains an invalid function descriptor", name, entry)
	}
	var params, results []ValType
	if functionIndex < owner.c.NumImports {
		if functionIndex >= len(owner.c.importFuncSigs) {
			return nil, false, fmt.Errorf("table %q index %d function signature is unavailable", name, entry)
		}
		params, results = owner.c.importFuncSigs[functionIndex].Params, owner.c.importFuncSigs[functionIndex].Results
	} else {
		local := functionIndex - owner.c.NumImports
		if local < 0 || local >= len(owner.c.Funcs) {
			return nil, false, fmt.Errorf("table %q index %d function is out of range", name, entry)
		}
		params, results = owner.c.Funcs[local].Params, owner.c.Funcs[local].Results
	}
	return &TableFunctionReference{owner: owner, index: uint32(functionIndex), params: append([]ValType(nil), params...), results: append([]ValType(nil), results...)}, true, nil
}

// SetGlobalValue writes a mutable exported global, checking the value's type
// against the global's declared type. Non-null funcref tokens are resolved and
// non-null externref tokens are validated only through the instance's exact
// reference store before native-visible storage.
func (in *Instance) SetGlobalValue(name string, v Value) (err error) {
	if err := in.beginInvocation(); err != nil {
		return fmt.Errorf("set global %q: %w", name, err)
	}
	nativeMu := in.acquireInstanceNativeStateForHostAccess()
	var roots globalValueRoots
	var cleanup resourceCleanup
	var markShared bool
	defer func() {
		cleanup.run(nativeMu.Unlock)
		cleanup.run(func() { railshotFlushGlobalDescriptorDependencies(&roots.descriptorDependencies) })
		cleanup.run(roots.release)
		if markShared {
			cleanup.run(in.markNativeControlShared)
		}
		cleanup.run(in.endInvocation)
		cleanup.finish()
	}()
	cleanup.run(func() { err = in.setGlobalValueNoLease(name, v, &roots, &markShared) })
	return err
}

func (in *Instance) setGlobalValueNoLease(name string, v Value, roots *globalValueRoots, markShared *bool) error {
	idx, err := in.exportedGlobalIndex(name)
	if err != nil {
		return err
	}
	g := &in.c.Globals[idx]
	if v.typ != g.Type {
		return fmt.Errorf("global %q is %s, got %s", name, g.Type, v.typ)
	}
	if !g.Mutable {
		return fmt.Errorf("exported global %q is immutable", name)
	}
	cell := in.globalCells[idx]
	if wasmGCBuilt && in.c.usesGenericGCExecution() && (g.Type == ValAnyRef || g.Type == ValI31Ref) {
		exact, exactErr := in.c.globalExactType(idx)
		if exactErr != nil {
			return fmt.Errorf("global %q exact type: %w", name, exactErr)
		}
		state := in.existingPublicGCState()
		if state == nil {
			return fmt.Errorf("global %q collector root state is unavailable", name)
		}
		var slot uint32
		found := false
		for _, mapping := range state.globalRootMappings() {
			if int(mapping.GlobalIndex) == idx {
				slot, found = mapping.SlotIndex, true
				break
			}
		}
		if !found {
			return fmt.Errorf("global %q collector root mapping is unavailable", name)
		}
		bits := v.bits
		var ref gc.Ref
		if bits == 0 {
			if !exact.Ref.Nullable {
				return fmt.Errorf("global %q requires a non-null reference value", name)
			}
		} else if g.Type == ValI31Ref {
			if bits>>32 != 0 || uint32(bits)&1 == 0 {
				return fmt.Errorf("global %q has an invalid i31ref value", name)
			}
			ref = gc.Ref(uint32(bits))
			if !in.gcRefMatchesValueType(ref, exact) {
				return fmt.Errorf("global %q i31ref does not match its exact type", name)
			}
		} else if bits == uint64(uint32(bits)) && gc.Ref(uint32(bits)).IsI31() {
			ref = gc.Ref(uint32(bits))
			if !in.gcRefMatchesValueType(ref, exact) {
				return fmt.Errorf("global %q i31 anyref does not match its exact type", name)
			}
		} else {
			store, storeErr := in.referenceStoreForBoundary()
			if storeErr != nil {
				return fmt.Errorf("global %q collector reference store: %w", name, storeErr)
			}
			if _, publishErr := store.publishGCRefGlobal(in, bits, exact, slot, cell, g.Type); publishErr != nil {
				return fmt.Errorf("global %q: %w", name, publishErr)
			}
			return nil
		}
		lockedDomain := in.lockGCCollector()
		v6Held := in.gc.V6EnterRunning()
		if err := in.gc.SetGlobalSlot(slot, ref); err != nil {
			in.gc.V6LeaveRunning(v6Held)
			unlockGCCollector(lockedDomain)
			return fmt.Errorf("global %q collector root: %w", name, err)
		}
		oldBits := readGlobalObject(cell, g.Type)
		if oldRef := gc.Ref(uint32(oldBits)); oldBits == uint64(oldRef) {
			in.gc.V6LogSATBRoot(oldRef)
		}
		writeGlobalObject(cell, g.Type, uint64(ref))
		in.gc.V6LeaveRunning(v6Held)
		unlockGCCollector(lockedDomain)
		return nil
	}
	managedReference := false
	if g.Type == ValFuncRef {
		in.lifeMu.Lock()
		if cell.owner == nil {
			exact, exactErr := in.c.globalExactType(idx)
			if exactErr != nil {
				in.lifeMu.Unlock()
				return fmt.Errorf("global %q exact type: %w", name, exactErr)
			}
			owner := &globalOwner{store: in.refStore, instance: in, typ: g.Type, mutable: g.Mutable, valueType: exact, types: in.c.Types, hasValueType: true}
			railshotLinkOwnedGlobalDescriptorHolderLocked(in, owner)
			cell.owner = owner
			if markShared != nil {
				*markShared = true
			}
		}
		managedReference = cell.owner != nil
		in.lifeMu.Unlock()
	} else if g.Type == ValExternRef {
		in.lifeMu.Lock()
		managedReference = cell.owner != nil
		in.lifeMu.Unlock()
	}
	if managedReference {
		if err := cell.setValueNoLease(v, roots); err != nil {
			return fmt.Errorf("global %q: %w", name, err)
		}
		return nil
	}
	bits := v.bits
	if bits == 0 && g.HasValueType && isReferenceValType(g.Type) {
		exact := in.c.ValueTypes[g.ValueTypeIndex]
		if !exact.Ref.Nullable {
			return fmt.Errorf("global %q requires a non-null reference value", name)
		}
	}
	if (g.Type == ValAnyRef || g.Type == ValExnRef) && bits != 0 {
		return fmt.Errorf("global %q: non-null %s ingress is unsupported", name, g.Type)
	}
	if g.Type == ValFuncRef && bits != 0 {
		exact, err := in.c.globalExactType(idx)
		if err != nil {
			return fmt.Errorf("global %q exact type: %w", name, err)
		}
		if in.refStore == nil {
			return fmt.Errorf("global %q: invalid funcref token", name)
		}
		actual, actualTypes, ok := in.refStore.tokenFuncrefExactType(bits)
		if !ok {
			return fmt.Errorf("global %q: invalid funcref token", name)
		}
		if !valueTypeSubtype(actual, actualTypes, exact, in.c.Types) {
			return fmt.Errorf("global %q: funcref token does not match its exact structural type", name)
		}
		descriptor, ok := in.refStore.resolve(bits)
		if !ok {
			return fmt.Errorf("global %q: invalid funcref token", name)
		}
		bits = descriptor
	}
	if g.Type == ValExternRef && bits != 0 {
		internal, handled, err := in.internalExternForGlobal(bits)
		if err != nil {
			return fmt.Errorf("global %q: invalid externref token: %w", name, err)
		}
		if handled {
			bits = internal
		} else if !in.validExternrefToken(bits) {
			return fmt.Errorf("global %q: invalid externref token", name)
		}
	}
	if g.Type == ValV128 {
		return fmt.Errorf("global %q is v128; use SetGlobalV128", name)
	}
	writeGlobalObject(cell, g.Type, bits)
	return nil
}

// exportedGlobalNameForCell resolves a public name without crossing another
// invocation or native-state boundary. Callers already own both leases.
func (in *Instance) exportedGlobalNameForCell(cell *Global) (string, bool) {
	if in == nil || in.c == nil || cell == nil {
		return "", false
	}
	for name, index := range in.c.GlobalExports {
		if index >= 0 && index < len(in.globalCells) && in.globalCells[index] == cell {
			return name, true
		}
	}
	return "", false
}
