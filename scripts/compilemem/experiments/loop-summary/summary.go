// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package loopsummary is a bounded experiment, not part of the compiler path.
package loopsummary

const (
	maxDepth     = 8
	maxLoops     = 64
	maxConstants = 8
	maxCalls     = 8
)

type Constant struct {
	Value    int64
	Type     uint8
	Consumer byte
}
type Call struct {
	TypeIndex, TableIndex uint32
	Opcode                byte
}
type Summary struct {
	Offset                   uint32
	Locals                   uint64
	Constants                [maxConstants]Constant
	Calls                    [maxCalls]Call
	ConstantCount, CallCount uint8
	Barrier, Complete        bool
}
type Builder struct {
	summaries    []Summary
	active       [maxDepth]uint8
	count, depth uint8
	// Once nesting cannot be represented, existing enclosing loops are incomplete.
	overflowDepth uint32
}

func (b *Builder) Reset() {
	summaries := b.summaries[:0]
	*b = Builder{summaries: summaries}
}
func (b *Builder) Begin(offset uint32) {
	if b.overflowDepth != 0 {
		b.overflowDepth++
		return
	}
	if int(b.depth) == len(b.active) || int(b.count) == maxLoops {
		b.invalidate()
		b.overflowDepth = 1
		return
	}
	if len(b.summaries) == cap(b.summaries) {
		capacity := min(maxLoops, max(4, cap(b.summaries)*2))
		summaries := make([]Summary, len(b.summaries), capacity)
		copy(summaries, b.summaries)
		b.summaries = summaries
	}
	i := b.count
	b.count++
	b.summaries = append(b.summaries, Summary{Offset: offset, Complete: true})
	b.active[b.depth] = i
	b.depth++
}
func (b *Builder) End() {
	if b.overflowDepth != 0 {
		b.overflowDepth--
		return
	}
	if b.depth == 0 {
		b.invalidate()
		return
	}
	b.depth--
}
func (b *Builder) invalidate() {
	for _, i := range b.active[:b.depth] {
		b.summaries[i].Complete = false
	}
}
func (b *Builder) WriteLocal(index uint32) {
	for _, i := range b.active[:b.depth] {
		s := &b.summaries[i]
		if index >= 64 {
			s.Complete = false
		} else {
			s.Locals |= uint64(1) << index
		}
	}
}
func (b *Builder) AddConstant(c Constant) {
	for _, i := range b.active[:b.depth] {
		s := &b.summaries[i]
		if !s.Complete {
			continue
		}
		found := false
		for _, old := range s.Constants[:s.ConstantCount] {
			if old == c {
				found = true
				break
			}
		}
		if found {
			continue
		}
		if int(s.ConstantCount) == len(s.Constants) {
			s.Complete = false
			continue
		}
		s.Constants[s.ConstantCount] = c
		s.ConstantCount++
	}
}
func (b *Builder) AddCall(c Call) {
	for _, i := range b.active[:b.depth] {
		s := &b.summaries[i]
		if !s.Complete {
			continue
		}
		if int(s.CallCount) == len(s.Calls) {
			s.Complete = false
			continue
		}
		s.Calls[s.CallCount] = c
		s.CallCount++
	}
}
func (b *Builder) Block() {
	for _, i := range b.active[:b.depth] {
		b.summaries[i].Barrier = true
	}
}
func (b *Builder) Unsupported()         { b.invalidate() }
func (b *Builder) Summaries() []Summary { return b.summaries[:b.count] }
