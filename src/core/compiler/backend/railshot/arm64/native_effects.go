// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"

func (f *fn) spanProfileDirectories() ([]shared.NativeSourceRange, []shared.NativeCodeSite) {
	if !profileEnabled || f.stats == nil || !f.stats.RecordSources {
		return nil, nil
	}
	return append([]shared.NativeSourceRange{}, f.stats.SourceRanges...), append([]shared.NativeCodeSite{}, f.stats.CodeSites...)
}
func (f *fn) copySpanProfileWord(source []shared.NativeSourceRange, sites []shared.NativeCodeSite, old, new int) {
	if !profileEnabled || f.stats == nil || !f.stats.RecordSources {
		return
	}
	for _, r := range source {
		if r.Offset <= uint64(old) && r.Offset+r.Size >= uint64(old+4) {
			r.Offset, r.Size = uint64(new), 4
			f.stats.SourceRanges = append(f.stats.SourceRanges, r)
			break
		}
	}
	for _, r := range sites {
		if r.Offset <= uint64(old) && r.Offset+r.Size >= uint64(old+4) {
			r.Offset, r.Size = uint64(new), 4
			f.stats.CodeSites = append(f.stats.CodeSites, r)
			break
		}
	}
}

func spanExitClobbersDeadWith(b []byte, pc int, dirty uint32, relocs []callReloc, effects func(uint32) (guardedIntegerEffects, bool), internalCallKillsScratch ...bool) bool {
	type state struct {
		pc    int
		dirty uint32
	}
	var queue [64]state
	queue[0] = state{pc, dirty}
	count, head, steps := 1, 0, 0
	for head < count {
		s := queue[head]
		head++
		for s.dirty != 0 {
			steps++
			if steps > 512 || s.pc < 0 || s.pc+4 > len(b) {
				return false
			}
			w := rdWord(b, s.pc)
			matchedCall := false
			for _, r := range relocs {
				if int(r.at) == s.pc {
					// Ordinary register-ABI callees may clobber X9–X15, which
					// are neither argument carriers nor preserved registers.
					if len(internalCallKillsScratch) == 0 || !internalCallKillsScratch[0] ||
						!r.internal || r.tail || r.gcObject || w&0xfc000000 != 0x94000000 ||
						s.dirty & ^uint32(0xfe00) != 0 {
						return false
					}
					matchedCall = true
					break
				}
			}
			if matchedCall {
				break
			}
			if w == 0xd65f03c0 {
				// These original scratch writes already belong to the callee's clobber
				// surface. Result and fixed ABI registers cannot be discarded at RET.
				if s.dirty & ^uint32(0xfe00) != 0 {
					return false
				}
				break
			}
			if to, branch := branchTarget(s.pc, w); branch {
				if w&0xfc000000 == 0x94000000 || to < 0 || to >= len(b) {
					return false
				}
				if (w&0x7e000000 == 0x34000000 || w&0x7e000000 == 0x36000000) && s.dirty&(uint32(1)<<(w&31)&0x7fffffff) != 0 {
					return false
				}
				seen := false
				for _, prev := range queue[:count] {
					if prev.pc == to && prev.dirty == s.dirty {
						seen = true
						break
					}
				}
				if !seen {
					if count == len(queue) {
						return false
					}
					queue[count] = state{to, s.dirty}
					count++
				}
				if w&0xfc000000 == 0x14000000 {
					break
				}
				s.pc += 4
				continue
			}
			x, ok := effects(w)
			if !ok || x.reads&s.dirty != 0 {
				return false
			}
			s.dirty &^= x.writes
			s.pc += 4
		}
	}
	return true
}
