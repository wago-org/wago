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

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

const errAtomicWaitInstanceClosed = sentinelError("wago: instance closed while waiting")

type atomicWaitHelperError struct{ err error }

func setAtomicWaitHelperPanicError(value any, err *error) bool {
	helper, ok := value.(atomicWaitHelperError)
	if !ok {
		return false
	}
	if atomicBlockingWaitRuntimeBuilt && errors.Is(helper.err, errAtomicWaitInstanceClosed) {
		*err = &coreruntime.TrapError{Code: coreruntime.TrapInterrupted}
	} else {
		*err = helper.err
	}
	return true
}

type atomicWaitInvocationContext struct {
	ctx  context.Context
	prev *atomicWaitInvocationContext
}

func (in *Instance) needsAtomicWaitContext() bool {
	return in != nil && in.c != nil && (in.c.usesAtomicWaitHelpers() || in.executionFlags.Load()&executionFlagForeignNativeCalls != 0)
}

func (in *Instance) waitCloseChan() <-chan struct{} {
	in.atomicWaitMu.Lock()
	if in.atomicWaitCloseCh == nil {
		ch := make(chan struct{})
		if in.atomicWaitClosed || in.isLogicallyClosed() {
			close(ch)
			in.atomicWaitClosed = true
		}
		in.atomicWaitCloseCh = ch
	}
	ch := in.atomicWaitCloseCh
	in.atomicWaitMu.Unlock()
	return ch
}

func (in *Instance) publishAtomicWaitContext(parent context.Context) func() {
	if !atomicBlockingWaitRuntimeBuilt || in == nil || in.c == nil || !in.needsAtomicWaitContext() {
		return noOpCancellationWatch
	}
	// Fast path: ordinary Invoke() passes parent == nil; instance close is
	// observed directly via in.waitCloseChan() with zero allocations and zero locks!
	if parent == nil {
		return noOpCancellationWatch
	}
	state := &atomicWaitInvocationContext{ctx: parent}
	in.atomicWaitMu.Lock()
	state.prev = in.atomicWaitHead
	in.atomicWaitHead = state
	in.atomicWaitMu.Unlock()
	return func() {
		in.atomicWaitMu.Lock()
		if in.atomicWaitHead == state {
			in.atomicWaitHead = state.prev
		} else {
			for node := in.atomicWaitHead; node != nil; node = node.prev {
				if node.prev == state {
					node.prev = state.prev
					break
				}
			}
		}
		in.atomicWaitMu.Unlock()
	}
}

func cancelAtomicWaitContext(in *Instance) {
	if !atomicBlockingWaitRuntimeBuilt || in == nil {
		return
	}
	in.atomicWaitMu.Lock()
	if !in.atomicWaitClosed {
		in.atomicWaitClosed = true
		if in.atomicWaitCloseCh != nil {
			close(in.atomicWaitCloseCh)
		}
	}
	in.atomicWaitMu.Unlock()
}

func (in *Instance) currentAtomicWaitContext() context.Context {
	in.atomicWaitMu.Lock()
	var ctx context.Context
	if in.atomicWaitHead != nil {
		ctx = in.atomicWaitHead.ctx
	}
	in.atomicWaitMu.Unlock()
	return ctx
}

func (in *Instance) dispatchAtomicWaitHelper(helper uint32, args, results []uint64) {
	in.dispatchAtomicWaitHelperContext(helper, args, results, nil)
}

func atomicBlockingWaitHelper(helper uint32) bool {
	return atomicWait32RuntimeBuilt && helper == shared.AtomicHelperWait32 ||
		atomicWait64RuntimeBuilt && helper == shared.AtomicHelperWait64
}

func (in *Instance) dispatchAtomicWaitHelperContext(helper uint32, args, results []uint64, ctx context.Context) {
	if in == nil || in.memory == nil {
		panic(atomicWaitHelperError{err: fmt.Errorf("atomic helper has no shared memory")})
	}
	if len(results) < 1 {
		panic(atomicWaitHelperError{err: fmt.Errorf("atomic helper %d has no result slot", helper)})
	}
	memoryIndex := uint32(0)
	memory := in.memory
	if indexedAtomicHelperForImage {
		indexedGrowth := atomicGrowthRuntimeBuilt && helper == shared.AtomicHelperMemoryGrow && len(args) == 2
		indexedNotify := atomicNotifyRuntimeBuilt && helper == shared.AtomicHelperNotify && len(args) == 4
		indexedWait := atomicBlockingWaitHelper(helper) && len(args) == 5
		if indexedGrowth || indexedNotify || indexedWait {
			memoryIndex = uint32(args[len(args)-1])
			args = args[:len(args)-1]
		}
		if memoryIndex != 0 {
			if !multiMemoryRuntimeBuilt || in.memoryDir == nil || int(memoryIndex) >= len(in.memoryDir.memories) {
				panic(atomicWaitHelperError{err: fmt.Errorf("atomic helper memory index %d is unavailable", memoryIndex)})
			}
			memory = in.memoryDir.memories[memoryIndex]
		}
	}
	if atomicGrowthRuntimeBuilt && helper == shared.AtomicHelperMemoryGrow {
		if len(args) != 1 || in.memoryDir == nil || len(in.memoryDir.native) < (int(memoryIndex)+1)*abi.MemoryDirEntryBytes {
			panic(atomicWaitHelperError{err: fmt.Errorf("shared memory.grow helper has invalid arguments or directory")})
		}
		maximum := binary.LittleEndian.Uint32(in.memoryDir.native[int(memoryIndex)*abi.MemoryDirEntryBytes+abi.MemoryDirPolicyMaxPagesOffset:])
		address64 := atomicMemory64ForImage && in.c.memoryDef(int(memoryIndex)).Addr64
		if address64 && args[0] > uint64(^uint32(0)) {
			// Failed shared growth still reads the authoritative length for ordering.
			memory.currentPages()
			results[0] = ^uint64(0)
			return
		}
		previous := memory.growShared(uint32(args[0]), maximum)
		results[0] = uint64(previous)
		if address64 && previous == ^uint32(0) {
			results[0] = ^uint64(0)
		}
		return
	}
	var closeCh <-chan struct{}
	if atomicBlockingWaitRuntimeBuilt && atomicBlockingWaitHelper(helper) {
		closeCh = in.waitCloseChan()
		if ctx == nil {
			ctx = in.currentAtomicWaitContext()
		}
	}
	var (
		result uint32
		err    error
	)
	switch {
	case atomicNotifyRuntimeBuilt && helper == shared.AtomicHelperNotify:
		if len(args) != 3 {
			err = fmt.Errorf("atomic notify helper arity = %d, want 3", len(args))
			break
		}
		result, err = memory.notify(in.atomicHelperAddressAt(memoryIndex, args[0], args[2], 4), uint32(args[1]))
	case atomicWait32RuntimeBuilt && helper == shared.AtomicHelperWait32:
		if len(args) != 4 {
			err = fmt.Errorf("atomic wait32 helper arity = %d, want 4", len(args))
			break
		}
		result, err = memory.wait32(ctx, closeCh, in.atomicHelperAddressAt(memoryIndex, args[0], args[3], 4), uint32(args[1]), int64(args[2]))
	case atomicWait64RuntimeBuilt && helper == shared.AtomicHelperWait64:
		if len(args) != 4 {
			err = fmt.Errorf("atomic wait64 helper arity = %d, want 4", len(args))
			break
		}
		result, err = memory.wait64(ctx, closeCh, in.atomicHelperAddressAt(memoryIndex, args[0], args[3], 8), args[1], int64(args[2]))
	default:
		err = fmt.Errorf("unknown atomic wait helper %d", helper)
	}
	if err != nil {
		panic(atomicWaitHelperError{err: err})
	}
	results[0] = uint64(result)
}

func (in *Instance) atomicHelperAddressAt(memoryIndex uint32, address, offset, width uint64) uint64 {
	if !atomicMemory64ForImage {
		// The native Memory32 bridge carries a validated u32 memarg offset.
		return uint64(uint32(address)) + offset
	}
	if in.c == nil || !in.c.memoryDef(int(memoryIndex)).Addr64 {
		address = uint64(uint32(address))
	}
	effective := address + offset
	if effective < address {
		// Preserve the alignment-before-bounds trap order even when addition
		// exceeds 64 bits. An aligned impossible address cannot wrap into backing.
		return (^uint64(0) &^ (width - 1)) | (effective & (width - 1))
	}
	return effective
}
