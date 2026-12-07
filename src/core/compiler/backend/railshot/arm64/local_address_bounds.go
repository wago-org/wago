// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// prepareLocalAddressBounds proves invariants over every assignment, rather
// than carrying assignment-version facts across control edges. Declared locals
// start at zero; parameters remain unknown. Only immediately adjacent constant,
// constant-mask, remainder, multiplication, and left-shift producers are admitted. Unknown writes
// invalidate a local for the entire function, including reads before the write.
// The independent bytecode/local limits bound the extra compilation work.
func (f *fn) prepareLocalAddressBounds(body []byte) {
	if !f.opt(optMemoryMinimumBounds) || f.nLocals <= f.nParams || f.nLocals > 64 || len(body) > 4096 {
		return
	}
	memory, ok := f.memoryType(0)
	if !ok || memory.Limits.Addr64 || memory.Limits.Min == 0 {
		return
	}
	proof := newLocalAddressProof(f.localType, f.nParams)
	if proof.exhausted() {
		return
	}
	r := wasm.NewReader(body)
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return
		}
		var immediate uint32
		switch op {
		case 0x41:
			value, err := r.I32()
			if err != nil {
				return
			}
			immediate = uint32(value)
		case 0x21, 0x22:
			immediate, err = r.U32()
			if err != nil || int(immediate) >= f.nLocals {
				return
			}
		default:
			if (op < 0x45 || op > 0xc4) && f.classifier.SkipImmediate(r, op) != nil {
				return
			}
		}
		if !proof.step(op, immediate) {
			return
		}
	}
	aligned8, invalid, bounds := proof.aligned8, proof.invalid, proof.bounds
	f.localAddressAligned8 = aligned8
	useful := false
	for i := 0; i < f.nLocals; i++ {
		if invalid&(uint64(1)<<uint(i)) != 0 {
			bounds[i] = ^uint32(0)
		}
		if bounds[i] != ^uint32(0) {
			useful = true
		}
	}
	if useful {
		f.localAddressBounds = append([]uint32(nil), bounds[:f.nLocals]...)
	}
}

// localAddressProof consumes decoded instructions in source order. Its two
// producer slots deliberately describe adjacent instructions, not values on
// the Wasm operand stack; unknown and intervening producers erase facts.
// The same state can be fed by the hint walk once its lifetime and policy
// gates are shared with the backend.
type localAddressProof struct {
	bounds                       [64]uint32
	invalid, aligned8, allLocals uint64
	previous, beforePrevious     localAddressProducer
}

type localAddressProducer struct {
	op              byte
	bound           uint32
	known, aligned8 bool
}

func newLocalAddressProof(types []machineType, params int) localAddressProof {
	var p localAddressProof
	for i, typ := range types {
		if i < params || typ != mtI32 {
			p.invalid |= uint64(1) << uint(i)
		} else {
			p.aligned8 |= uint64(1) << uint(i)
		}
	}
	p.allLocals = uint64(1)<<uint(len(types)) - 1
	return p
}

func (p *localAddressProof) exhausted() bool {
	return p.invalid == p.allLocals && p.aligned8 == 0
}

// step returns false when no proof can survive. immediate is the decoded
// constant or local index for instructions that need it.
func (p *localAddressProof) step(op byte, immediate uint32) bool {
	previous, beforePrevious := p.previous, p.beforePrevious
	current := localAddressProducer{op: op}
	switch op {
	case 0x41:
		current.bound, current.known = immediate, true
		current.aligned8 = immediate&7 == 0
	case 0x71:
		if previous.op == 0x41 {
			current.bound, current.known = previous.bound, true
			current.aligned8 = previous.bound&7 == 0 || beforePrevious.aligned8
		}
	case 0x70:
		if previous.op == 0x41 && previous.bound != 0 {
			current.bound, current.known = previous.bound-1, true
		}
	case 0x74:
		if previous.op == 0x41 {
			current.aligned8 = previous.bound&31 >= 3 || beforePrevious.aligned8
		}
		if previous.op == 0x41 && beforePrevious.known {
			maximum := uint64(beforePrevious.bound) << (previous.bound & 31)
			if maximum <= uint64(^uint32(0)) {
				current.bound, current.known = uint32(maximum), true
			}
		}
	case 0x6c:
		current.aligned8 = previous.op == 0x41 && (previous.aligned8 || beforePrevious.aligned8)
		if previous.op == 0x41 && beforePrevious.known {
			maximum := uint64(beforePrevious.bound) * uint64(previous.bound)
			if maximum <= uint64(^uint32(0)) {
				current.bound, current.known = uint32(maximum), true
			}
		}
	case 0x6a, 0x6b, 0x72, 0x73:
		current.aligned8 = previous.op == 0x41 && previous.aligned8 && beforePrevious.aligned8
	case 0x21, 0x22:
		bit := uint64(1) << immediate
		if !previous.aligned8 {
			p.aligned8 &^= bit
		}
		if !previous.known {
			p.invalid |= bit
		} else if previous.bound > p.bounds[immediate] {
			p.bounds[immediate] = previous.bound
		}
		if p.exhausted() {
			return false
		}
	}
	p.beforePrevious, p.previous = previous, current
	return true
}
