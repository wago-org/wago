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

var dotLoopEnabled = os.Getenv("WAGO_ARM64_NO_DOT_LOOP") != "1"

// A bounded symbolic scan proves a read-only modular i32 dot reduction. No
// expression, local, memory or control effect outside this grammar is admitted.
type dotNode struct {
	op   byte
	a, b int
	v    uint32
}

// Both symbolic scans complete before another probe can use the worker.
// Nodes, stack slots, and local values are written before they are read.
type symbolicLoopScratch struct {
	nodes       [128]dotNode
	third       [128]int
	stack       [24]int
	values      [32]int
	written     [32]bool
	initialRead [32]bool
	n, depth    int
}

type dotAlias struct {
	local, base int
	offset      uint32
}
type dotLoopPlan struct {
	counter, acc, baseA, baseB int
	step, limit, biasA, biasB  uint32
	aliases                    [8]dotAlias
	nAliases                   int
}

// affineDotAddress flattens only addition of two distinct original locals and
// nonnegative constants. The range guard later excludes modular address wrap.
func affineDotAddress(nodes []dotNode, x int, counter int) (base int, offset uint32, ok bool) {
	var locals [2]int
	n := 0
	visits := 0
	var visit func(int) bool
	visit = func(x int) bool {
		visits++
		if visits > 128 {
			return false
		}
		v := nodes[x]
		switch v.op {
		case 0x20:
			if n == 2 {
				return false
			}
			locals[n] = v.a
			n++
			return true
		case 0x41:
			if v.v > 1<<20 || uint64(offset)+uint64(v.v) > 1<<20 {
				return false
			}
			offset += v.v
			return true
		case 0x6a:
			return visit(v.a) && visit(v.b)
		}
		return false
	}
	if !visit(x) || n != 2 || locals[0] == locals[1] {
		return 0, 0, false
	}
	if locals[0] == counter {
		return locals[1], offset, true
	}
	if locals[1] == counter {
		return locals[0], offset, true
	}
	return 0, 0, false
}

func proveDotLoop(nodes []dotNode, values []int, written []bool, plan dotLoopPlan) (dotLoopPlan, bool) {
	var usedLoads [128]bool
	load := func(x int) (base int, offset, bias uint32, ok bool) {
		v := nodes[x]
		if v.op == 0x6a || v.op == 0x6b {
			left, right := v.a, v.b
			if v.op == 0x6a && nodes[left].op == 0x41 {
				left, right = right, left
			}
			if nodes[right].op != 0x41 {
				return
			}
			bias = nodes[right].v
			if v.op == 0x6b {
				bias = -bias
			}
			x = left
			v = nodes[x]
		}
		if v.op != 0x28 {
			return
		}
		base, offset, ok = affineDotAddress(nodes, v.a, plan.counter)
		if !ok || uint64(offset)+uint64(v.v) >= uint64(plan.step) {
			return 0, 0, 0, false
		}
		offset += v.v
		usedLoads[x] = true
		return
	}
	for acc := range values {
		if !written[acc] || acc == plan.counter {
			continue
		}
		var products [4]int
		count, identities := 0, 0
		visits := 0
		var flatten func(int) bool
		flatten = func(x int) bool {
			visits++
			if visits > 128 {
				return false
			}
			v := nodes[x]
			if v.op == 0x6a {
				return flatten(v.a) && flatten(v.b)
			}
			if v.op == 0x20 && v.a == acc {
				identities++
				return identities == 1
			}
			if v.op == 0x6c && count < len(products) {
				products[count] = x
				count++
				return true
			}
			return false
		}
		if !flatten(values[acc]) || identities != 1 || uint32(count*4) != plan.step {
			continue
		}
		clear(usedLoads[:])
		seen := uint32(0)
		valid := true
		for i := 0; i < count; i++ {
			p := nodes[products[i]]
			a, oa, ba, oka := load(p.a)
			b, ob, bb, okb := load(p.b)
			if i == 0 {
				plan.baseA, plan.baseB, plan.biasA, plan.biasB = a, b, ba, bb
			}
			if (a != plan.baseA || ba != plan.biasA) && a == plan.baseB && b == plan.baseA {
				a, b, oa, ob, ba, bb = b, a, ob, oa, bb, ba
			}
			if !oka || !okb || a != plan.baseA || b != plan.baseB || ba != plan.biasA || bb != plan.biasB || oa != ob || oa%4 != 0 || seen&(1<<(oa/4)) != 0 {
				valid = false
				break
			}
			seen |= 1 << (oa / 4)
		}
		if !valid || seen != (1<<count)-1 || written[plan.baseA] || written[plan.baseB] {
			continue
		}
		plan.acc = acc
		plan.nAliases = 0
		for local, changed := range written {
			if !changed || local == acc || local == plan.counter {
				continue
			}
			base, offset, yes := affineDotAddress(nodes, values[local], plan.counter)
			if !yes || (base != plan.baseA && base != plan.baseB) || offset >= plan.step || plan.nAliases == len(plan.aliases) {
				valid = false
				break
			}
			plan.aliases[plan.nAliases] = dotAlias{local, base, offset}
			plan.nAliases++
		}
		// Even an overwritten load can trap. The vector path must account for
		// every source load, not just the final values of locals.
		for x, node := range nodes {
			if node.op == 0x28 && !usedLoads[x] {
				valid = false
				break
			}
		}
		if valid {
			return plan, true
		}
	}
	return plan, false
}

type dotLoopState struct {
	plan           dotLoopPlan
	depth, endSite int
}
