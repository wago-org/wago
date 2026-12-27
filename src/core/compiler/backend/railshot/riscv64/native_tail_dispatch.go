// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"encoding/binary"
	"errors"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// NativeTailCodeRange is a physically retained caller image containing ordinary
// linked-call continuations. It cannot authorize arbitrary process addresses.
type NativeTailCodeRange struct{ Base, Bytes uintptr }

// NativeTailSite describes one immutable module-local return_call site after
// exact source signature and authentic defined target attachment checks. Both
// contexts, homes, target/caller images and their physical owners must remain
// retained by the instance/entry lease through native execution, host parks and
// cold decoration. HostEntry selects a retained synchronous RV64 host wrapper
// in the caller's own home/context. It never accepts a raw Go function address.
// A reexport bridge is not a proper-tail target.
// No process addresses from this descriptor may enter a persisted artifact.
type NativeTailSite struct {
	// dynamic is restricted to the package-private native-only proof. No public
	// source/product/artifact option admits dynamic tails at this boundary.
	dynamic                      *tailRADynamicSite
	CallerHome                   uintptr
	CallerContext, TargetContext []byte
	Target                       NativeImportTarget
	HostEntry                    bool
	// ContextOnlyTarget selects a retained definition with no descriptor demand.
	// Hosts and dynamic descriptor targets keep their canonical anchor.
	ContextOnlyTarget                    bool
	FrameBytes, SourceBase, SourceStride int
	FunctionIndex, SourcePC              uint32
	Parameters, Results                  []wasm.ValType
	Continuations                        []NativeTailCodeRange
}

// NativeTailDispatcher owns published factory code and capability storage.
// The owning instance binds it only after successful publication and closes it
// only on final physical retirement, after all native/parked entry leases have
// drained. Runtime graph leases may detach and later rebind a ready factory,
// retaining its code across suspended records. External native serialization
// and physical caller/target leases are required; no lease is acquired here.
type NativeTailDispatcher struct {
	code       nativeTailDispatchMapping
	arena      *coreruntime.Arena
	capability []byte
	contexts   [][]byte
	dynamic    []nativeTailDynamicLease
	callerHome uintptr
	ready      bool
	bound      bool
}

// NativeTailInstanceBudget covers a module-local factory with one retained
// caller image per site. Zero imported sites needs no dispatcher allocation.
func NativeTailInstanceBudget(count, guestCodeBytes int) (codeBytes, arenaBytes int, err error) {
	if count < 0 || count > tailRAMaxSites || guestCodeBytes < 0 || guestCodeBytes > MaxCodeBytes {
		return 0, 0, unsupported("native tail instance budget")
	}
	if count == 0 {
		return 0, 0, nil
	}
	codeBytes = count * (tailRADispatchBound + 128)
	if guestCodeBytes == 0 || codeBytes > MaxCodeBytes-guestCodeBytes {
		return 0, 0, unsupported("native tail combined instance code budget")
	}
	return codeBytes, tailRACapHeader + count*tailRASiteRow, nil
}

// NativeTailMetadataBudget charges copied signatures and one retained caller
// range per module-local site before allocating per-site type slices.
func NativeTailMetadataBudget(count, values int) error {
	if count < 0 || count > tailRAMaxSites || values < 0 || values > 512*count {
		return unsupported("native tail metadata count budget")
	}
	size := tailRACapHeader + count*(tailRASiteRow+128+16) + 16*values
	if size > MaxModuleBytes {
		return unsupported("native tail factory metadata bound")
	}
	return nil
}

func nativeTailProofSite(s NativeTailSite) tailRAProofSite {
	ranges := make([]tailRARange, len(s.Continuations))
	for n, r := range s.Continuations {
		ranges[n] = tailRARange{r.Base, r.Bytes}
	}
	return tailRAProofSite{dynamic: s.dynamic, invocationContext: true, hostEntry: s.HostEntry, contextOnlyTarget: s.ContextOnlyTarget, frameBytes: s.FrameBytes, functionIndex: s.FunctionIndex, sourcePC: s.SourcePC, callerHome: s.CallerHome, callerContext: tailRAPointer(s.CallerContext), target: nativeImportTarget{entry: s.Target.Entry, home: s.Target.Home, context: tailRAPointer(s.TargetContext), hostTrampoline: s.Target.HostTrampoline}, params: s.Parameters, results: s.Results, sourceBase: s.SourceBase, sourceStride: s.SourceStride, continuationRanges: ranges}
}

// Validate all aggregate bounds and source homes before allocating native data,
// mapping factory code or materializing per-site instruction sequences.
func nativeTailDispatcherBound(sites []NativeTailSite, guestCodeBytes int) (int, error) {
	return nativeTailDispatcherBoundForBinding(sites, guestCodeBytes, true)
}

func nativeTailDispatcherBoundForBinding(sites []NativeTailSite, guestCodeBytes int, bind bool) (int, error) {
	if len(sites) == 0 || len(sites) > tailRAMaxSites || guestCodeBytes <= 0 || guestCodeBytes > MaxCodeBytes {
		return 0, unsupported("native tail factory count/code bound")
	}
	metadata := tailRACapHeader + len(sites)*tailRASiteRow
	code := 0
	for index, s := range sites {
		if s.CallerHome != sites[0].CallerHome || tailRAPointer(s.CallerContext) != tailRAPointer(sites[0].CallerContext) || len(s.CallerContext) != abi.RV64InstanceContextBytes || len(s.TargetContext) != abi.RV64InstanceContextBytes || tailRAPointer(s.CallerContext)&7 != 0 || tailRAPointer(s.TargetContext)&7 != 0 || s.Target.Context != tailRAPointer(s.TargetContext) || !s.Target.InvocationContext || !s.Target.StackOwnedActivation || s.FunctionIndex >= 2*MaxFunctions || bind && binary.LittleEndian.Uint64(s.CallerContext[abi.RV64TailCapabilityOffset:]) != 0 || len(s.Parameters) > 256 || len(s.Results) > 256 || len(s.Continuations) == 0 || len(s.Continuations) > tailRAMaxRanges {
			return 0, unsupported("native tail retained public contexts/target")
		}
		if s.ContextOnlyTarget && (s.HostEntry || s.dynamic != nil || binary.LittleEndian.Uint64(s.TargetContext[16:]) != 0) {
			return 0, unsupported("native context-only tail target cannot carry descriptor or host state")
		}
		// Account copied signatures and continuation records, not just native rows.
		cost := 128 + 16*(len(s.Parameters)+len(s.Results)+len(s.Continuations))
		dynamicMetadata, dynamicCode, err := s.dynamic.budget()
		if err != nil {
			return 0, err
		}
		for _, prior := range sites[:index] {
			if sameTailDynamicOwners(prior.dynamic, s.dynamic) {
				dynamicMetadata = int(unsafe.Sizeof(tailRADynamicSite{}))
				break
			}
		}
		cost += dynamicMetadata
		if cost > MaxModuleBytes-metadata {
			return 0, unsupported("native tail factory metadata bound")
		}
		metadata += cost
		// Validate ranges and source homes without copying their payloads first.
		p := tailRAProofSite{dynamic: s.dynamic, invocationContext: true, hostEntry: s.HostEntry, contextOnlyTarget: s.ContextOnlyTarget, frameBytes: s.FrameBytes, callerHome: s.CallerHome, callerContext: tailRAPointer(s.CallerContext), target: nativeImportTarget{entry: s.Target.Entry, home: s.Target.Home, context: s.Target.Context, hostTrampoline: s.Target.HostTrampoline}, params: s.Parameters, results: s.Results, sourceBase: s.SourceBase, sourceStride: s.SourceStride, continuationRanges: []tailRARange{{s.Continuations[0].Base, s.Continuations[0].Bytes}}}
		if err := p.validate(); err != nil {
			return 0, err
		}
		for _, r := range s.Continuations {
			if !(tailRARange{r.Base, r.Bytes}).valid(4) {
				return 0, unsupported("native tail retained continuation image")
			}
		}
		bound := tailRADispatchBound + 128*len(s.Continuations) + dynamicCode
		if bound > MaxCodeBytes-guestCodeBytes-code {
			return 0, unsupported("native tail combined guest/factory code bound")
		}
		code += bound
	}
	retainedCode, err := nativeTailDynamicCodeBytes(sites)
	if err != nil {
		return 0, err
	}
	if retainedCode > guestCodeBytes {
		return 0, unsupported("dynamic tail understated retained guest budget")
	}
	return code, nil
}

// NewNativeTailDispatcher returns a cleanup owner on any failure after the
// first allocation. Call Close even when err!=nil and the owner is nonnil.
// Capability words remain zero until every factory byte is sealed executable
// and process-wide Linux instruction-cache synchronization has completed.
func NewNativeTailDispatcher(sites []NativeTailSite, guestCodeBytes int) (*NativeTailDispatcher, error) {
	return NewNativeTailDispatcherInArena(sites, guestCodeBytes, nil)
}

// NewNativeTailDispatcherInArena borrows instance-owned capability storage.
// The caller must close the dispatcher before releasing that arena. A nil
// arena selects the independently owned storage used by standalone factories.
func NewNativeTailDispatcherInArena(sites []NativeTailSite, guestCodeBytes int, arena *coreruntime.Arena) (*NativeTailDispatcher, error) {
	return newNativeTailDispatcher(sites, guestCodeBytes, arena, true)
}

// NewNativeTailDispatcherDetached publishes a complete factory without changing
// any caller binding. Its individually owned capability arena can be retired
// separately from the instance and other suspended generations. Bind requires
// the caller and complete target graph to be authenticated again before use.
func NewNativeTailDispatcherDetached(sites []NativeTailSite, guestCodeBytes int) (*NativeTailDispatcher, error) {
	return newNativeTailDispatcher(sites, guestCodeBytes, nil, false)
}

func newNativeTailDispatcher(sites []NativeTailSite, guestCodeBytes int, arena *coreruntime.Arena, bind bool) (*NativeTailDispatcher, error) {
	if buildfeatures.TailCall == 0 {
		return nil, unsupported("tail calls are disabled in this build")
	}
	bound, err := nativeTailDispatcherBoundForBinding(sites, guestCodeBytes, bind)
	if err != nil {
		return nil, err
	}
	// Private dynamic targets are borrowed physical owners. Publish every actual
	// framed target before a capability can expose it; their owners retain failed
	// Seal mappings for cleanup. All aggregate checks above precede these calls.
	for _, s := range sites {
		if s.dynamic != nil {
			for n := range s.dynamic.owners {
				owner := &s.dynamic.owners[n]
				for i := 0; i < len(owner.functions)+len(owner.targets); i++ {
					f := owner.retainedFunction(i)
					if err := f.publishCode(); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	exit, err := nativeTailExitPointer()
	if err != nil {
		return nil, err
	}
	o := &NativeTailDispatcher{callerHome: sites[0].CallerHome}
	var base uintptr
	o.code, base, err = coreruntime.ReserveWritableCode(bound)
	if err != nil {
		return o, err
	}
	image := nativeTailDispatchImage{remaining: o.code[:bound:bound], next: base}
	if arena == nil {
		o.arena, err = coreruntime.NewArena(tailRACapHeader + len(sites)*tailRASiteRow)
		if err != nil {
			return o, err
		}
		arena = o.arena
	}
	o.capability = arena.Alloc(tailRACapHeader + len(sites)*tailRASiteRow)
	clear(o.capability)
	binary.LittleEndian.PutUint64(o.capability, tailRACapMagic)
	binary.LittleEndian.PutUint32(o.capability[8:], tailRAVersion)
	binary.LittleEndian.PutUint32(o.capability[12:], uint32(len(sites)))
	for n, s := range sites {
		p := nativeTailProofSite(s)
		p.dynamic = nil
		if s.dynamic != nil {
			leaseIndex := 0
			for _, prior := range sites[:n] {
				if prior.dynamic == nil {
					continue
				}
				if sameTailDynamicOwners(prior.dynamic, s.dynamic) {
					p.dynamic = s.dynamic.freezeShared(o.dynamic[leaseIndex].site.owners)
					break
				}
				leaseIndex++
			}
			if p.dynamic == nil {
				p.dynamic = s.dynamic.freeze()
			}
		}
		p.params = append([]wasm.ValType(nil), s.Parameters...)
		p.results = append([]wasm.ValType(nil), s.Results...)
		if p.dynamic != nil {
			o.dynamic = append(o.dynamic, nativeTailDynamicLease{site: p.dynamic, trampoline: s.Target.HostTrampoline, params: p.params, results: p.results})
		}
		finalAddress := image.next
		final, err := tailRAFinalizeInto(p, exit, image.remaining[:0])
		if err != nil {
			return o, err
		}
		if err = image.appendAligned(final); err != nil {
			return o, err
		}
		preAddress := image.next
		pre, err := tailRAPreflightInto(p, exit, finalAddress, image.remaining[:0])
		if err != nil {
			return o, err
		}
		_, dynamicCode, _ := p.dynamic.budget()
		if len(final)+len(pre)+32 > tailRADispatchBound+128*len(s.Continuations)+dynamicCode {
			return o, unsupported("native tail actual dispatcher bound")
		}
		if err = image.appendAligned(pre); err != nil {
			return o, err
		}
		row := o.capability[tailRACapHeader+n*tailRASiteRow:]
		binary.LittleEndian.PutUint64(row, uint64(preAddress))
		binary.LittleEndian.PutUint64(row[8:], uint64(finalAddress))
		found := false
		for _, ctx := range o.contexts {
			if tailRAPointer(ctx) == tailRAPointer(s.CallerContext) {
				found = true
				break
			}
		}
		if !found {
			o.contexts = append(o.contexts, s.CallerContext)
		}
	}
	if err = coreruntime.SealCode(o.code); err != nil {
		return o, errors.Join(err, o.unmapCode())
	}
	if bind {
		for _, ctx := range o.contexts {
			binary.LittleEndian.PutUint64(ctx[abi.RV64TailCapabilityOffset:], uint64(tailRAPointer(o.capability)))
		}
	}
	o.ready, o.bound = true, bind
	return o, nil
}

type nativeTailDispatchMapping []byte

func (mapping nativeTailDispatchMapping) Base() uintptr { return tailRAPointer(mapping) }

// nativeTailDispatchImage emits aligned stubs into a fixed reservation. Each
// recorded entry address stays valid for the lifetime of the mapping.
type nativeTailDispatchImage struct {
	remaining []byte
	next      uintptr
}

func (image *nativeTailDispatchImage) appendAligned(code []byte) error {
	const alignment = 16
	size := (len(code) + alignment - 1) &^ (alignment - 1)
	if len(code)&3 != 0 || size > len(image.remaining) {
		return unsupported("native tail stable mapping bound")
	}
	// The assembler normally writes directly into remaining. Copy also handles
	// assembler output backed by a separate allocation.
	if len(code) != 0 && unsafe.SliceData(code) != unsafe.SliceData(image.remaining) {
		copy(image.remaining, code)
	}
	for offset := len(code); offset < size; offset += 4 {
		binary.LittleEndian.PutUint32(image.remaining[offset:], 0x13) // nop
	}
	image.remaining = image.remaining[size:]
	image.next += uintptr(size)
	return nil
}

func (o *NativeTailDispatcher) unmapCode() error {
	if o.code == nil {
		return nil
	}
	if err := coreruntime.Unmap(o.code); err != nil {
		return err
	}
	o.code = nil
	return nil
}

// Close detaches before releasing either mapping, and retains failed cleanup
// owners for a retry. Final instance retirement must exclude live guest entries.
// Failed Detach still borrows the caller context; keep its arena alive through
// retry. After successful Detach, failed mapping cleanup may outlive that arena.
func (o *NativeTailDispatcher) Close() error {
	if buildfeatures.TailCall == 0 || o == nil {
		return nil
	}
	return o.closeMappings()
}

func (o *NativeTailDispatcher) closeMappings() error {
	// Cleanup failure must never make a partially retired factory callable again.
	o.ready = false
	if err := o.Detach(); err != nil {
		return err
	}
	// Detached owners retry only mappings; they must not retain borrowed context
	// or capability slices after the instance releases its arena.
	o.contexts = nil
	o.dynamic = nil
	if o.arena == nil {
		o.capability = nil
	}
	var errs []error
	if err := o.unmapCode(); err != nil {
		errs = append(errs, err)
	}
	if o.arena != nil {
		if err := o.arena.Close(); err != nil {
			errs = append(errs, err)
		} else {
			o.arena = nil
			o.capability = nil
			o.contexts = nil
		}
	}
	return errors.Join(errs...)
}
