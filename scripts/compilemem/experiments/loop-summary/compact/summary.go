// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package loopsummary contains an experimental bounded loop summary.
package loopsummary

const maxDepth = 8
const maxLoops = 64
const invalidSummary = uint32(1 << 31)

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
	Locals               uint64
	Offset, ConstantBits uint32
}

func constantBit(value int64, typ uint8) uint32 {
	x := uint64(value) ^ uint64(typ)*0x9e3779b97f4a7c15
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return uint32(1) << (x % 31)
}
func (s Summary) Complete() bool { return s.ConstantBits&invalidSummary == 0 }
func (s Summary) MayContain(value int64, typ uint8) bool {
	return s.ConstantBits&constantBit(value, typ) != 0
}

type Builder struct {
	summaries     []Summary
	active        [maxDepth]uint8
	count, depth  uint8
	overflowDepth uint32
}

func (b *Builder) Reset() { summaries := b.summaries[:0]; *b = Builder{summaries: summaries} }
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
		s := make([]Summary, len(b.summaries), capacity)
		copy(s, b.summaries)
		b.summaries = s
	}
	i := b.count
	b.count++
	b.summaries = append(b.summaries, Summary{Offset: offset})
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
		b.summaries[i].ConstantBits |= invalidSummary
	}
}
func (b *Builder) WriteLocal(index uint32) {
	for _, i := range b.active[:b.depth] {
		if index >= 64 {
			b.summaries[i].ConstantBits |= invalidSummary
		} else {
			b.summaries[i].Locals |= uint64(1) << index
		}
	}
}
func (b *Builder) AddConstant(c Constant) {
	bit := constantBit(c.Value, c.Type)
	for _, i := range b.active[:b.depth] {
		b.summaries[i].ConstantBits |= bit
	}
}
func (b *Builder) AddCall(Call)         { b.invalidate() }
func (b *Builder) Block()               { b.invalidate() }
func (b *Builder) Unsupported()         { b.invalidate() }
func (b *Builder) Summaries() []Summary { return b.summaries[:b.count] }
