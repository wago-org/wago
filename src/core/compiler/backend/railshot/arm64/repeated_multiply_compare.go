// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func multiplyCompareWords(mul, cmp uint32) bool {
	return mul&0x7fe0fc00 == 0x1b007c00 && cmp&0x7fe0fc1f == 0x6b00001f &&
		(mul^cmp)&0x80000000 == 0 && cmp>>5&31 == mul&31
}

// repeatedMultiplyCompare finds a repeated flag-only comparison of a register
// product. The second multiply still writes its original destination. Every
// path reaching the second comparison must pass the first one, and nothing
// in between may change its operands or NZCV.
func repeatedMultiplyCompare(b []byte, first int, targets []uint64, entries []int) (int, bool) {
	if first+12 > len(b) {
		return 0, false
	}
	mul, cmp := rdWord(b, first), rdWord(b, first+4)
	if !multiplyCompareWords(mul, cmp) || rdWord(b, first+8)&0xff000010 != 0x54000000 {
		return 0, false
	}
	lhs, rhs, product := mul>>5&31, mul>>16&31, mul&31
	limit := cmp >> 16 & 31
	if lhs == 31 || rhs == 31 || product == 31 || limit == 31 ||
		product == lhs || product == rhs || product == limit {
		return 0, false
	}
	operands := uint32(1)<<lhs | uint32(1)<<rhs | uint32(1)<<limit
	end := min(first+48, len(b)-4)
	for pc := first + 4; pc <= end; pc += 4 {
		if branchTargeted(targets, pc) || nativeEntryAt(entries, pc) {
			break
		}
		if pc == first+4 {
			continue // the first comparison establishes NZCV
		}
		word := rdWord(b, pc)
		if pc+8 <= len(b) && (word^mul)&^uint32(31) == 0 && word&31 != limit && word&31 != 31 {
			next := rdWord(b, pc+4)
			if (next^cmp)&^uint32(31<<5) == 0 && next>>5&31 == word&31 &&
				!branchTargeted(targets, pc+4) && !nativeEntryAt(entries, pc+4) {
				return pc + 4, true
			}
		}
		if word&0xff000010 == 0x54000000 || word&0x7e000000 == 0x34000000 || word&0x7e000000 == 0x36000000 {
			continue // conditional branches preserve NZCV and all registers
		}
		if word&0x7fe0fc00 == 0x1ac00800 { // UDIV
			if operands&(1<<(word&31)) != 0 {
				break
			}
			continue
		}
		effect, ok := guardedIntegerWord(word)
		if !ok || effect.flags || effect.writes&operands != 0 {
			break
		}
	}
	return 0, false
}

// Fold CSET tmp; ADD tmp,tmp,#1; ADD sum,sum,tmp into ADD sum,sum,#1;
// CINC sum,sum,condition. Neither form writes flags. The old temporary must
// be dead on every continuation, including branches away from the loop.
func foldConditionalAccumulatorIncrement(b []byte, pc int, targets []uint64, entries []int) bool {
	if pc+12 > len(b) {
		return false
	}
	set, increment, sum := rdWord(b, pc), rdWord(b, pc+4), rdWord(b, pc+8)
	if set&0x7fff0fe0 != 0x1a9f07e0 || set>>12&15 >= 14 ||
		increment&0x7ffffc00 != 0x11000400 || sum&0x7fe0fc00 != 0x0b000000 ||
		(set^increment)&0x80000000 != 0 || (set^sum)&0x80000000 != 0 {
		return false
	}
	tmp, dest := set&31, sum&31
	if tmp < 9 || tmp > 15 || dest == 31 || dest == tmp ||
		increment&31 != tmp || increment>>5&31 != tmp ||
		sum>>5&31 != dest || sum>>16&31 != tmp {
		return false
	}
	if branchTargeted(targets, pc+4) || branchTargeted(targets, pc+8) ||
		nativeEntryAt(entries, pc+4) || nativeEntryAt(entries, pc+8) ||
		!guardedClobbersDead(b, pc+12, len(b), 1<<tmp, 0, 0, targets) {
		return false
	}
	wide := set & 0x80000000
	wrWord(b, pc, wide|0x11000400|dest<<5|dest)
	wrWord(b, pc+4, wide|0x1a800400|dest<<16|(set&0xf000)|dest<<5|dest)
	wrWord(b, pc+8, nopWord)
	return true
}
