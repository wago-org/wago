// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"errors"
	"fmt"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// enterNative switches to the engine's foreign stack, calls the WARP WasmWrapper
// at code following the target's native argument mapping, then restores the Go
// context. The standard toolchain implements it in target assembly; TinyGo amd64
// generates an equivalent machine-code trampoline at run time.

// Engine owns a dedicated, off-heap execution stack for native wasm code.
type Engine struct {
	stack              []byte
	stackTop           uintptr
	preparedScalarHost *PreparedScalarHost
	preparedInt        tinygoPreparedIntState

	engineHostState
}

const (
	// DefaultNativeStackBytes preserves the historical 4 MiB foreign stack.
	DefaultNativeStackBytes uint64 = 4 << 20
	// MinNativeStackBytes leaves at least one fence margin of usable stack.
	MinNativeStackBytes uint64 = 512 << 10
	// MaxNativeStackBytes bounds retained virtual address space per Engine.
	MaxNativeStackBytes uint64 = 1 << 30
)

func validateNativeStackBytes(stackBytes uint64) error {
	if stackBytes < MinNativeStackBytes || stackBytes > MaxNativeStackBytes {
		return fmt.Errorf("jit: native stack bytes must be between %d and %d, got %d", MinNativeStackBytes, MaxNativeStackBytes, stackBytes)
	}
	if stackBytes&15 != 0 {
		return fmt.Errorf("jit: native stack bytes must be 16-byte aligned, got %d", stackBytes)
	}
	return nil
}

func NewEngine() (*Engine, error) {
	return NewEngineWithStackBytes(DefaultNativeStackBytes)
}

// NewEngineWithStackBytes creates an Engine with the selected bounded foreign
// execution stack capacity.
func NewEngineWithStackBytes(stackBytes uint64) (*Engine, error) {
	if err := validateNativeStackBytes(stackBytes); err != nil {
		return nil, err
	}
	st, err := mmapRW(int(stackBytes))
	if err != nil {
		return nil, err
	}
	preferSmallStackPages(st)
	top := uintptr(unsafe.Pointer(&st[0])) + uintptr(len(st)) - engineActivationReserveBytes
	top &^= 15 // 16-byte align (page-aligned already, but be explicit)
	e := &Engine{stack: st, stackTop: top}
	if err := e.initNativeEntry(); err != nil {
		return nil, errors.Join(err, munmap(st))
	}
	e.registerNativeActivation()
	return e, nil
}

const maxExtraCachedEngines = 63

var engineCache struct {
	sync.Mutex
	e     *Engine
	extra []*Engine
}

// AcquireEngine returns a default-capacity Engine.
func AcquireEngine() (*Engine, error) {
	return AcquireEngineWithStackBytes(DefaultNativeStackBytes)
}

// AcquireEngineWithStackBytes returns an Engine with exactly the requested
// capacity. The bounded cache never substitutes a smaller stack or retains a
// mismatched large stack after a later default-capacity request.
func AcquireEngineWithStackBytes(stackBytes uint64) (*Engine, error) {
	if err := validateNativeStackBytes(stackBytes); err != nil {
		return nil, err
	}
	var mismatched *Engine
	engineCache.Lock()
	if engineCache.e != nil && engineCache.e.StackBytes() == stackBytes {
		e := engineCache.e
		engineCache.e = nil
		engineCache.Unlock()
		return e, nil
	}
	for i := len(engineCache.extra) - 1; i >= 0; i-- {
		if engineCache.extra[i].StackBytes() == stackBytes {
			e := engineCache.extra[i]
			last := len(engineCache.extra) - 1
			engineCache.extra[i] = engineCache.extra[last]
			engineCache.extra[last] = nil
			engineCache.extra = engineCache.extra[:last]
			engineCache.Unlock()
			return e, nil
		}
	}
	if engineCache.e != nil && len(engineCache.extra) == 0 {
		mismatched = engineCache.e
		engineCache.e = nil
	}
	engineCache.Unlock()
	if mismatched != nil {
		if err := mismatched.Close(); err != nil {
			return nil, err
		}
	}
	return NewEngineWithStackBytes(stackBytes)
}

// ReleaseEngine transfers an idle Engine to the bounded cache, or closes it.
// All native calls, parked continuations, and borrowed stack addresses must
// have been released before this ownership transfer.
func ReleaseEngine(e *Engine) error {
	if e == nil {
		return nil
	}
	e.preparedScalarHost = nil
	e.resetNativeInvocation()
	engineCache.Lock()
	if engineCache.e == nil {
		if !e.prepareIdleStackForCache() {
			engineCache.Unlock()
			return e.Close()
		}
		engineCache.e = e
		engineCache.Unlock()
		return nil
	}
	if len(engineCache.extra) < maxExtraCachedEngines {
		if !e.prepareIdleStackForCache() {
			engineCache.Unlock()
			return e.Close()
		}
		engineCache.extra = append(engineCache.extra, e)
		engineCache.Unlock()
		return nil
	}
	engineCache.Unlock()
	return e.Close()
}

// stackFenceMargin is the headroom above the foreign stack's low bound at which
// the prologue stack-fence check trips. It must exceed the deepest stack a
// single function descends after its check (call argument buffers, the trap
// unwind path) so the trap fires before any access faults.
const stackFenceMargin = 256 << 10 // 256 KiB

// StackLimit is the address below which the foreign execution stack is exhausted.
// Native code compares its stack pointer against this (installed via
// JobMemory.SetStackFence) to trap on unbounded recursion instead of faulting.
func (e *Engine) StackLimit() uintptr {
	return uintptr(unsafe.Pointer(&e.stack[0])) + stackFenceMargin
}

// StackTop returns the exclusive high address of the current foreign stack.
// Exact native frame walkers use it only to bound cold parked-wrapper scans.
func (e *Engine) StackTop() uintptr {
	if e == nil || len(e.stack) == 0 {
		return 0
	}
	base := uintptr(unsafe.Pointer(&e.stack[0]))
	usable := uintptr(len(e.stack))
	if engineActivationReserveBytes > 0 && e.stackTop != 0 && usable > engineActivationReserveBytes {
		return (base + usable - engineActivationReserveBytes) &^ 15
	}
	return base + usable
}

// NativeStackRange returns an alias within the usable owned foreign stack.
// It checks addresses without following them. The caller must retain the active
// Engine and its stack lease for the lifetime of the returned view.
func (e *Engine) NativeStackRange(address uintptr, size int) []byte {
	if e == nil || len(e.stack) == 0 || size <= 0 {
		return nil
	}
	base := slicePtr(e.stack)
	usable := e.StackTop() - base
	if address < base || address-base < stackFenceMargin || address-base > usable {
		return nil
	}
	offset := address - base
	if uintptr(size) > usable-offset {
		return nil
	}
	start := int(offset)
	return e.stack[start : start+size : start+size]
}

// StackBytes reports the mapped foreign execution stack capacity.
func (e *Engine) StackBytes() uint64 {
	if e == nil {
		return 0
	}
	return uint64(len(e.stack))
}

// Call enters native code at code following WARP's WasmWrapper ABI. serArgs,
// linMem, trap and results MUST be backed by off-heap memory (Arena/JobMemory)
// so their addresses are stable across the call. trap must contain at least
// TrapBufferBytes bytes because native trap stubs write the code and source
// location. It returns a *TrapError if the wrapper set a non-zero trap code.
//
// The trap cell is zeroed and its pointer installed in basedata here, once per
// entry, so generated code never passes or clears it: emitTrap (the only
// consumer, cold) reads [linMem-abi.TrapCellPtrOffset], and function returns
// carry no trap protocol at all (WARP's model).
func (e *Engine) Call(code uintptr, serArgs, linMem, trap, results []byte) error {
	if len(trap) < TrapBufferBytes {
		return errIncompleteTrapBuffer
	}
	if len(linMem) != 0 {
		interrupted := clearTrapUnlessInterrupted(trap)
		base := unsafe.Pointer(&linMem[0])
		*(*uint64)(unsafe.Add(base, -int(abi.TrapCellPtrOffset))) = uint64(slicePtr(trap))
		if buildfeatures.StandaloneExceptionHandling {
			*(*uint64)(unsafe.Add(base, -int(abi.EHHandlerPtrOffset))) = 0
		}
		if interrupted {
			return trapErrorFromBuffer(TrapInterrupted, trap)
		}
	}
	e.prepareNativeInvocation(serArgs, results)
	e.enterNative(code, slicePtr(serArgs), slicePtr(linMem), slicePtr(trap), slicePtr(results))
	// Keep the backing stores alive across native entry without boxing slice
	// headers into interfaces in TinyGo builds.
	goruntime.KeepAlive(unsafe.SliceData(serArgs))
	goruntime.KeepAlive(unsafe.SliceData(linMem))
	goruntime.KeepAlive(unsafe.SliceData(trap))
	goruntime.KeepAlive(unsafe.SliceData(results))
	goruntime.KeepAlive(e)
	if tc := TrapCode(loadTrap(trap)); tc != TrapNone {
		err := trapErrorFromBuffer(tc, trap)
		clearTrapUnlessInterrupted(trap)
		return err
	}
	return nil
}

// CallPrepared enters native code after JobMemory.BindTrapCell established a
// stable trap pointer and a zero trap buffer of at least TrapBufferBytes bytes.
// Successful native execution never writes that buffer, so repeated calls avoid
// clearing/rebinding it. A cold trap is consumed and cleared before returning,
// re-establishing the invariant for the next call.
func (e *Engine) CallPrepared(code uintptr, serArgs []byte, linMemBase uintptr, trap, results []byte) error {
	if err := validateTrapBuffer(trap); err != nil {
		return err
	}
	e.prepareNativeInvocation(serArgs, results)
	e.enterNative(code, slicePtr(serArgs), linMemBase, slicePtr(trap), slicePtr(results))
	goruntime.KeepAlive(unsafe.SliceData(serArgs))
	goruntime.KeepAlive(unsafe.SliceData(trap))
	goruntime.KeepAlive(unsafe.SliceData(results))
	goruntime.KeepAlive(e)
	if tc := TrapCode(loadTrap(trap)); tc != TrapNone {
		err := trapErrorFromBuffer(tc, trap)
		clearTrapUnlessInterrupted(trap)
		return err
	}
	return nil
}

// CallPreparedBounded uses the compiler's straight-line work proof to keep a
// short wrapper entry on the Go P. All trap and owner handling is unchanged.
func (e *Engine) CallPreparedBounded(code uintptr, serArgs []byte, linMemBase uintptr, trap, results []byte) error {
	if err := validateTrapBuffer(trap); err != nil {
		return err
	}
	e.prepareNativeInvocation(serArgs, results)
	enterNativeBounded(code, slicePtr(serArgs), linMemBase, slicePtr(trap), slicePtr(results), e.stackTop)
	goruntime.KeepAlive(unsafe.SliceData(serArgs))
	goruntime.KeepAlive(unsafe.SliceData(trap))
	goruntime.KeepAlive(unsafe.SliceData(results))
	goruntime.KeepAlive(e)
	if tc := TrapCode(loadTrap(trap)); tc != TrapNone {
		err := trapErrorFromBuffer(tc, trap)
		clearTrapUnlessInterrupted(trap)
		return err
	}
	return nil
}

var errIncompleteTrapBuffer = errors.New("jit: trap buffer needs at least 24 bytes")

func validateTrapBuffer(trap []byte) error {
	if len(trap) < TrapBufferBytes {
		return errIncompleteTrapBuffer
	}
	return nil
}

// clearTrapUnlessInterrupted clears a stale non-interrupt trap. A concurrent
// close/context interruption wins the CAS reset and returns true so callers
// can abort before entering native code.
func clearTrapUnlessInterrupted(trap []byte) bool {
	if len(trap) < 4 {
		return false
	}
	cell := (*uint32)(unsafe.Pointer(&trap[0]))
	for {
		old := atomic.LoadUint32(cell)
		// A zero or TrapInterrupted cell needs no store over trap[0:4], so a
		// concurrent close/cancellation interruption remains visible. Always
		// clear stale trap payload bytes (TrapInterrupted carries no payload).
		interrupted := TrapCode(old) == TrapInterrupted
		if old == 0 || interrupted || atomic.CompareAndSwapUint32(cell, old, 0) {
			if len(trap) >= TrapBufferBytes {
				if goruntime.GOARCH == "riscv64" {
					clear(trap[8:24])
				} else {
					clear(trap[16:24])
				}
			}
			return interrupted
		}
	}
}

func (e *Engine) Close() error {
	e.preparedScalarHost = nil
	preparedErr := e.preparedInt.close()
	e.unregisterNativeActivation()
	stackErr := closeOwnedMapping(&e.stack, 0, 0)
	if stackErr == nil {
		e.stackTop = 0
	}
	return errors.Join(preparedErr, stackErr)
}

// MapWritableCode copies a complete image into a fresh writable code mapping.
// The caller owns the returned mapping and can publish it with SealCode.
func MapWritableCode(code []byte) ([]byte, uintptr, error) {
	mem, base, err := ReserveWritableCode(len(code))
	if err != nil {
		return nil, 0, err
	}
	copy(mem, code)
	return mem, base, nil
}

// ReserveWritableCode allocates a writable code mapping of at least size bytes.
// The caller owns the mapping and can publish it with SealCode.
func ReserveWritableCode(size int) ([]byte, uintptr, error) {
	mem, err := mmapCodeRW(size)
	if err != nil {
		return nil, 0, err
	}
	return mem, slicePtr(mem), nil
}

// MapCode copies machine code into a fresh W^X executable mapping and returns
// the mapping (keep it alive / Unmap to free) plus the entry-point pointer to
// pass to Engine.Call.
// On failure entry is zero. A nonnil mapping retains cleanup ownership when
// rollback failed; the caller must keep it and retry Unmap.
func MapCode(code []byte) (mem []byte, entry uintptr, err error) {
	return mapCodeWith(code, mmapExec, registerExecutableCode, Unmap)
}

func mapCodeWith(code []byte, mapExec func([]byte) ([]byte, error), register func([]byte) error, unmap func([]byte) error) (mem []byte, entry uintptr, err error) {
	mem, err = mapExec(code)
	if err != nil {
		return mem, 0, err
	}
	if err = register(mem); err != nil {
		mem, err = rollbackCodeMapping(mem, err, unmap)
		return mem, 0, err
	}
	return mem, slicePtr(mem), nil
}

// mmapExecWith keeps a failed RX/flush rollback attached to the return value.
// Function arguments provide local fault injection without process-wide hooks.
func mmapExecWith(code []byte, mapRW func(int) ([]byte, error), protect func([]byte) error, unmap func([]byte) error) ([]byte, error) {
	mem, err := mapRW(len(code))
	if err != nil {
		return mem, err
	}
	copy(mem, code)
	if err := protect(mem); err != nil {
		return rollbackCodeMapping(mem, err, unmap)
	}
	return mem, nil
}

func rollbackCodeMapping(mem []byte, primary error, unmap func([]byte) error) ([]byte, error) {
	if cleanup := unmap(mem); cleanup != nil {
		return mem, errors.Join(primary, cleanup)
	}
	return nil, primary
}

// SealCode changes an existing code mapping from RW to RX and registers it for
// safe host interruption. The caller retains ownership on failure.
func SealCode(mem []byte) error {
	if len(mem) == 0 {
		return fmt.Errorf("seal executable code: empty mapping")
	}
	if err := protectCodeRX(mem); err != nil {
		return err
	}
	return registerExecutableCode(mem)
}

// Unmap releases a mapping returned by MapCode.
func Unmap(mem []byte) error {
	unregisterExecutableCode(mem)
	return munmap(mem)
}

// slicePtr returns the address of the first element of an off-heap slice as a
// uintptr. Safe only for mmap-backed slices, whose backing array the GC never
// moves.
func slicePtr(b []byte) uintptr {
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

// storeOffHeapU64 writes through a known mmap-backed address. Routing the
// uintptr bits through a pointer-sized local mirrors the public runtime's
// offHeapPtr helper and avoids pretending the address belongs to the Go heap.
func offHeapPointer(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

// The engine's retained native-memory lease authenticates addr. This store
// never accepts a Go-heap address; avoid a temporary pointer-sized Go object.
//
//go:nocheckptr
func storeOffHeapU64(addr uintptr, value uint64) {
	*(*uint64)(offHeapPointer(addr)) = value
}

// The active native lease owns the complete mmap-backed control or instance
// word at addr. This reader must never receive an address into the Go heap.
//
//go:nocheckptr
func loadOffHeapU64(addr uintptr) uint64 {
	return *(*uint64)(offHeapPointer(addr))
}
