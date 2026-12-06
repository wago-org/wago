// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64


package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Admit only a read-only, unsigned ascending integer reduction. The complete body
// is checked, including its exit, accumulator update and unit-stride backedge.
// A failed runtime range guard executes the original scalar loop unchanged.
func (f *fn) inspectByteReduceLoop(reader *wasm.Reader) (p byteReducePlan, ok bool) {
	r := *reader
	op := func(want byte) bool { got, err := r.Byte(); return err == nil && got == want }
	local := func(want byte) (int, bool) {
		if !op(want) {
			return 0, false
		}
		x, err := r.U32()
		return int(x), err == nil && x < uint32(f.nLocals) && f.localType[x] == mtI32
	}
	label := func(want uint32) bool { x, err := r.U32(); return err == nil && x == want }
	constant := func() (int32, bool) {
		if !op(0x41) {
			return 0, false
		}
		x, err := r.I32()
		return x, err == nil
	}
	var yes bool
	if p.counter, yes = local(0x20); !yes {
		return p, false
	}
	if p.limit, yes = local(0x20); !yes || p.limit == p.counter || !op(0x4f) || !op(0x0d) || !label(1) {
		return p, false
	}
	if p.acc, yes = local(0x20); !yes || p.acc == p.counter || p.acc == p.limit {
		return p, false
	}
	var base uint32
	var hasBase bool
	if next, _ := r.Peek(); next == 0x41 {
		x, yes := constant()
		if !yes {
			return p, false
		}
		base, hasBase = uint32(x), true
	}
	index, yes := local(0x20)
	if !yes || index != p.counter {
		return p, false
	}
	if next, _ := r.Peek(); next == 0x41 {
		stride, yes := constant()
		if !yes {
			return p, false
		}
		addressOp, err := r.Byte()
		if err != nil {
			return p, false
		}
		switch {
		case addressOp == 0x74 && stride == 2:
			p.words = true
		case addressOp == 0x6c && !hasBase && stride > 0 && stride <= 4095/4:
			mask, yes := constant()
			if !yes || mask <= 0 || uint32(mask)&uint32(mask+1) != 0 || !op(0x71) {
				return p, false
			}
			p.stride, p.mask = uint32(stride), uint32(mask)
		default:
			return p, false
		}
	}
	if hasBase && (!p.words || !op(0x6a)) {
		return p, false
	}
	load := byte(0x2d) // i32.load8_u
	if p.words {
		load = 0x28 // i32.load
	}
	if !op(load) {
		return p, false
	}
	mem, offset, err := f.readMemArg(&r)
	if err != nil || mem != 0 || offset > 0xffffffff-uint64(base) {
		return p, false
	}
	p.offset = uint32(offset) + base
	// Optional wrapping i32 weight: counter + any constant bias.
	next := r
	if weight, yes := local(0x20); yes {
		if weight != p.counter || p.mask != 0 || p.words {
			return p, false
		}
		if p.bias, yes = constant(); !yes || !op(0x6a) || !op(0x6c) {
			return p, false
		}
		p.weighted = true
	} else {
		r = next
	}
	if !op(0x6a) {
		return p, false
	}
	if x, yes := local(0x21); !yes || x != p.acc {
		return p, false
	}
	if x, yes := local(0x20); !yes || x != p.counter {
		return p, false
	}
	if step, yes := constant(); !yes || step != 1 || !op(0x6a) {
		return p, false
	}
	if x, yes := local(0x21); !yes || x != p.counter || !op(0x0c) || !label(0) || !op(0x0b) || !op(0x0b) {
		return p, false
	}
	return p, true
}

func (f *fn) emitByteReduceLoop(r *wasm.Reader) {
	if !f.opt(optByteReduceLoop) || f.byteReduceLoop != nil || f.dotLoop != nil ||
		f.usesCalls || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || len(f.intervalLast) != 0 ||
		f.depth() != 0 || f.memoryAddr64(0) || f.threadedMemory0 ||
		len(f.ctrl) == 0 || f.ctrl[len(f.ctrl)-1].kind != cfBlock || f.ctrl[len(f.ctrl)-1].branchArity() != 0 ||
		profileEnabled && f.stats != nil && f.stats.RecordSources {
		return
	}
	p, ok := f.inspectByteReduceLoop(r)
	if !ok {
		return
	}
	if p.words {
		f.emitWordReduceLoop(p)
		return
	}
	if p.mask != 0 {
		memory, ok := f.memoryType(0)
		if ok && shared.ProvenMinimumAccess(memory, uint64(p.mask), uint64(p.offset), 1) {
			f.emitMaskedByteReduceLoop(p)
		}
		return
	}
	f.emitProvedByteReduceLoop(r, p)
}

func (f *fn) finishByteReduceLoop(depth int) {
	state := f.byteReduceLoop
	if state == nil || state.depth != depth {
		return
	}
	f.patchBranch26(state.endSite, f.a.Len())
	f.setFactsForLocal(state.counter, 0)
	f.setFactsForLocal(state.acc, 0)
	f.invalidateBoundsCert()
	f.invalidateStoreForward()
	f.byteReduceLoop = nil
}
