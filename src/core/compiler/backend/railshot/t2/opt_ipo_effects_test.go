// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "testing"

func TestForwardDominatedLoadsAcrossNoMemWriteCall(t *testing.T) {
	buildFn := func(noMemWrite bool) (*Func, uint16, uint16) {
		f := &Func{
			HasAnyCall:     true,
			CalleeClobbers: []CalleeClobber{{GlobalsValid: true, NoMemWrite: noMemWrite}},
			Blocks:         []Block{{ID: 0, Term: TermReturn}},
		}
		addr := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpParam, Typ: MtI32, Imm32: 0, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, addr)

		ld1 := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: addr, Arg1: NoVal, Imm32: 4, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, ld1)

		call := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpCall, Typ: MtNone, Imm32: 0, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, call)

		ld2 := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpLoad, Typ: MtI32, Sub: MemI32, Arg0: addr, Arg1: NoVal, Imm32: 4, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, ld2)

		sum := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpI32Add, Typ: MtI32, Arg0: ld1, Arg1: ld2, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, sum)
		ret := uint16(len(f.Nodes))
		f.Nodes = append(f.Nodes, Node{Op: OpReturn, Typ: MtNone, Arg0: sum, Arg1: NoVal, Block: 0})
		f.Blocks[0].Nodes = append(f.Blocks[0].Nodes, ret)
		f.ComputeRPO()
		return f, ld1, ld2
	}

	t.Run("readonly_callee_forwards_load", func(t *testing.T) {
		f, ld1, ld2 := buildFn(true)
		f.forwardDominatedLoads()
		if f.Nodes[ld2].Op != OpCopy || f.Nodes[ld2].Arg0 != ld1 {
			t.Fatalf("expected ld2 to forward to OpCopy(ld1=%d) across NoMemWrite call, got op=%v arg0=%d", ld1, f.Nodes[ld2].Op, f.Nodes[ld2].Arg0)
		}
	})

	t.Run("mem_writing_callee_blocks_forwarding", func(t *testing.T) {
		f, _, ld2 := buildFn(false)
		f.forwardDominatedLoads()
		if f.Nodes[ld2].Op != OpLoad {
			t.Fatalf("load unsoundly forwarded across memory-writing call: op=%v", f.Nodes[ld2].Op)
		}
	})
}
