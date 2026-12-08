// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// The original entry check guards the first body. After four bodies, repeat
// that check and branch directly to the already-guarded body on continuation.
// For an alternating pair this removes the separate unconditional group
// backedge without skipping condition-prefix work or any iteration's exit
// check. Other scalar loops retain their established backedge layout. The
// four-copy group has restored canonical register roles before this prefix.
func (f *fn) emitScalarPretestLatch(start int, words []uint32, exit int, owner *ctrlFrame, coldCode []byte) {
	for _, word := range words[:exit] {
		f.a.B = binary.LittleEndian.AppendUint32(f.a.B, word)
	}
	word := words[exit]
	if word&0x7e000000 == 0x34000000 {
		word ^= 1 << 24 // CBZ <-> CBNZ, retaining the original operand width.
	} else {
		word ^= 1 // B.cond's inverse condition.
	}
	site := f.a.Len()
	f.a.B = binary.LittleEndian.AppendUint32(f.a.B, word)
	f.patchBranch19(site, start+4*(exit+1))
	// A false latch condition is an exit after four complete iterations. Cold
	// tuple payloads contain the same canonical result stores as the first edge.
	f.a.B = append(f.a.B, coldCode...)
	f.appendFrameEnd(owner, f.a.Branch(), false)
	f.stats.peep("scalar-loop-unroll-latch")
}

// unrollScalarCounter batches a unit increment whose local is neither read nor
// written elsewhere in the loop. An exit after k complete iterations restores
// base+k in a cold stub. The original phase-zero exit remains at its old site.
func (f *fn) unrollScalarCounter(header, start int, words []uint32, exit int, owner *ctrlFrame, after ...*wasm.Reader) bool {
	increment := -1
	for i, word := range words {
		rd := Reg(word & 31)
		if i <= exit || word&0x7fc00000 != 0x11000000 || word>>10&0xfff != 1 || rd != Reg(word>>5&31) || !f.pinnedLocalMask.has(rd) {
			continue
		}
		independent := true
		for j, other := range words {
			if j == i {
				continue
			}
			if j == exit {
				if other&0x7e000000 == 0x34000000 && Reg(other&31) == rd {
					independent = false
				}
				continue
			}
			destination, _ := scalarLoopWord(other)
			if destination == rd {
				independent = false
				break
			}
			fields := scalarLoopSources(other)
			for _, shift := range []uint{5, 10, 16} {
				if fields&(1<<shift) != 0 && Reg(other>>shift&31) == rd {
					independent = false
				}
			}
		}
		if independent {
			if increment != -1 {
				return false
			}
			increment = i
		}
	}
	if increment < 0 {
		return false
	}
	if f.unrollRemainderPair(header, start, words, exit, increment, owner, after...) {
		return true
	}
	update := words[increment]
	f.truncateNativeCode(start)
	var exits [3]int
	for phase := 0; phase < 4; phase++ {
		for i, word := range words {
			if i == increment {
				continue
			}
			if i == exit && phase != 0 {
				exits[phase-1] = f.a.Len()
			}
			f.a.B = binary.LittleEndian.AppendUint32(f.a.B, word)
		}
	}
	// Integer ADD retains the original operand width, including modular wrapping.
	f.a.B = binary.LittleEndian.AppendUint32(f.a.B, update&^uint32(0xfff<<10)|4<<10)
	f.patchBranch26(f.a.Branch(), header)
	for phase, site := range exits {
		f.patchBranch19(site, f.a.Len())
		f.a.B = binary.LittleEndian.AppendUint32(f.a.B, update&^uint32(0xfff<<10)|uint32(phase+1)<<10)
		f.appendFrameEnd(owner, f.a.Branch(), false)
	}
	f.stats.peep("scalar-loop-unroll-pretest")
	f.stats.peep("scalar-loop-unroll-counter")
	return true
}
