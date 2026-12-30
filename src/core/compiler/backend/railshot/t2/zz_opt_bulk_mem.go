// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

type bulkChunk struct {
	off uint32
	sub uint8
	typ MachineType
}

func decomposeBulkChunks(n uint32) (chunks [8]bulkChunk, count int) {
	off := uint32(0)
	for n >= 8 {
		chunks[count] = bulkChunk{off: off, sub: MemI64, typ: MtI64}
		count++
		off += 8
		n -= 8
	}
	if n >= 4 {
		chunks[count] = bulkChunk{off: off, sub: MemI32, typ: MtI32}
		count++
		off += 4
		n -= 4
	}
	if n >= 2 {
		chunks[count] = bulkChunk{off: off, sub: MemI16U, typ: MtI32}
		count++
		off += 2
		n -= 2
	}
	if n == 1 {
		chunks[count] = bulkChunk{off: off, sub: MemI8U, typ: MtI32}
		count++
	}
	return chunks, count
}

// inlineConstBulkMem lowers small constant-size memory.copy(dst, src, N) and
// memory.fill(dst, constVal, N) (1 <= N <= 32) in 32-bit guarded linear memory
// into direct scalar OpLoad/OpStore chunks:
//   - For memory.copy: all loads execute before any store (exact memmove
//     overlap semantics), and stores execute highest-offset-first so any OOB
//     dst faults on the guard page before modifying a single byte.
//   - For memory.fill: stores execute highest-offset-first for zero partial
//     writes on OOB guard-page trap.
//
// Running in OptimizeIR catches constant lengths exposed by inlining and
// constant propagation, removes hasBulkOrGrow register clobbers, and unlocks
// store-to-load forwarding, dead-store elimination, and ARM64 LDP/STP pairing.
//
//go:noinline
func (f *Func) inlineConstBulkMem(cfg *OptimizeConfig) bool {
	if !cfg.GuardMode || f.MemAddr64 || cfg.Module == nil || len(f.Nodes) >= MaxNodes-64 {
		return false
	}
	mt, ok := cfg.Module.MemoryType(0)
	if !ok || mt.Limits.Addr64 || mt.Shared || mt.HasPageSize {
		return false
	}
	hasCand := false
	for _, bid := range f.RPO {
		for _, nid := range f.Blocks[bid].Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpMemCopy || nd.Op == OpMemFill) {
				hasCand = true
				break
			}
		}
		if hasCand {
			break
		}
	}
	if !hasCand {
		return false
	}

	changed := false
	for _, bid := range f.RPO {
		b := &f.Blocks[bid]
		if len(f.Nodes) >= MaxNodes-64 {
			break
		}
		blkHas := false
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if !nd.Dead && (nd.Op == OpMemCopy || nd.Op == OpMemFill) {
				blkHas = true
				break
			}
		}
		if !blkHas {
			continue
		}
		var newNodes []uint16
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead || (nd.Op != OpMemCopy && nd.Op != OpMemFill) || len(f.Nodes) >= MaxNodes-32 {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				continue
			}
			nVal := nd.Arg2
			if nVal == NoVal || f.Nodes[nVal].Op != OpConstI32 {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				continue
			}
			n := uint32(f.Nodes[nVal].Imm64)
			if n == 0 || n > 32 {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				continue
			}
			chunks, count := decomposeBulkChunks(n)
			if count == 0 || count > 6 {
				newNodes = SlabAppendOne(f.Slab, newNodes, nid)
				continue
			}
			dst := nd.Arg0
			if nd.Op == OpMemCopy {
				src := nd.Arg1
				var loaded [8]uint16
				for i := count - 1; i >= 0; i-- {
					c := chunks[i]
					ldID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpLoad, Typ: c.typ, Sub: c.sub,
						Arg0: src, Arg1: NoVal, Arg2: NoVal, Imm32: c.off,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					loaded[i] = ldID
					newNodes = SlabAppendOne(f.Slab, newNodes, ldID)
				}
				for i := count - 1; i >= 0; i-- {
					c := chunks[i]
					stID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpStore, Typ: MtNone, Sub: c.sub,
						Arg0: dst, Arg1: loaded[i], Arg2: NoVal, Imm32: c.off,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					newNodes = SlabAppendOne(f.Slab, newNodes, stID)
				}
				f.Nodes[nid].Dead = true
				f.OpFlags |= FlagMem | FlagLoad | FlagStore
				changed = true
			} else {
				val := nd.Arg1
				if val == NoVal || f.Nodes[val].Op != OpConstI32 {
					newNodes = SlabAppendOne(f.Slab, newNodes, nid)
					continue
				}
				bv := uint64(uint8(f.Nodes[val].Imm64))
				splat64 := bv * 0x0101010101010101
				var c64, c32 uint16 = NoVal, NoVal
				for i := count - 1; i >= 0; i-- {
					c := chunks[i]
					var sv uint16
					if c.typ == MtI64 {
						if c64 == NoVal {
							c64 = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
								Op: OpConstI64, Typ: MtI64, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Imm64: splat64, Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
							newNodes = SlabAppendOne(f.Slab, newNodes, c64)
						}
						sv = c64
					} else {
						if c32 == NoVal {
							c32 = uint16(len(f.Nodes))
							f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
								Op: OpConstI32, Typ: MtI32, Arg0: NoVal, Arg1: NoVal, Arg2: NoVal,
								Imm64: uint64(uint32(splat64)), Block: bid, Remat: true, PhysReg: RegNone, HomeSlot: NoSlot,
							})
							newNodes = SlabAppendOne(f.Slab, newNodes, c32)
						}
						sv = c32
					}
					stID := uint16(len(f.Nodes))
					f.Nodes = SlabAppendOne(f.Slab, f.Nodes, Node{
						Op: OpStore, Typ: MtNone, Sub: c.sub,
						Arg0: dst, Arg1: sv, Arg2: NoVal, Imm32: c.off,
						Block: bid, PhysReg: RegNone, HomeSlot: NoSlot,
					})
					newNodes = SlabAppendOne(f.Slab, newNodes, stID)
				}
				f.Nodes[nid].Dead = true
				f.OpFlags |= FlagMem | FlagStore
				changed = true
			}
		}
		f.Blocks[bid].Nodes = newNodes
	}
	return changed
}
