// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"
)

var csetLineageEnabled = os.Getenv("WAGO_ARM64_NO_CSET_LINEAGE") != "1"

const csetLineageFunctionLimit = 8192

// The replaced CMP has a different NZCV value from the producer. Require an
// unconditional overwrite or RET before any subsequent flag consumer, using
// only exact known words over a bounded straight path.
func csetLineageFlagsDead(b []byte, pc, n int) bool {
	for steps := 0; steps < 12 && pc >= 0 && pc+4 <= n; steps++ {
		w := rdWord(b, pc)
		if w == 0xd65f03c0 {
			return true
		}
		if w&0xfc000000 == 0x14000000 {
			next, ok := branchTarget(pc, w)
			if !ok {
				return false
			}
			pc = next
			continue
		}
		x, ok := csetLineageWord(w)
		if !ok || x.readsFlags {
			return false
		}
		if x.flags {
			return true
		}
		pc += 4
	}
	return false
}

// The comparison boolean itself is dead when the recovered CSEL overwrites its
// register without any intervening read. In that case the original CSET can be
// replaced by a NOP along with the redundant CMP. Keep this deliberately local:
// copies and unknown words decline through the exact integer-effect decoder.
func csetLineageSetDead(b []byte, set, cmp, sel, n int, reg uint32) bool {
	if set < 0 || set+4 > cmp || sel != cmp+4 || sel+4 > n || rdWord(b, sel)&31 != reg {
		return false
	}
	mask := uint32(1) << reg
	for pc := set + 4; pc < cmp; pc += 4 {
		x, ok := csetLineageWord(rdWord(b, pc))
		if !ok || x.reads&mask != 0 || x.writes&mask != 0 {
			return false
		}
	}
	x, ok := csetLineageWord(rdWord(b, sel))
	return ok && x.writes&mask != 0 && x.reads&mask == 0
}

// Reuse the producer's flags for a canonical CSET boolean, retaining the CSET
// itself for other value uses. Facts are scoped to a straight-line NZCV epoch;
// only exact W/X MOV copies propagate them. The pass adds no function metadata
// and caps both function size and producer-to-consumer distance.
func (f *fn) foldCsetLineage(b []byte, n, firstSet int, targets []uint64, entries ...int) {
	f.foldCsetLineageUntil(b, n, firstSet, n-4, targets, entries...)
}
