// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// ComputeSCCWaves runs Tarjan's strongly connected components algorithm over
// the direct-call graph (edges[u] = slice of callee function indices in 0..n-1)
// and returns a deterministic topological wave number for every function:
//   - Leaf functions (no callees) get wave 0.
//   - For any edge u -> v in different SCCs, wave[v] < wave[u].
//   - Functions in the same SCC share the same wave.
//
// Callers may consume a callee's physical clobber summary strictly when
// wave[callee] < wave[caller], guaranteeing 100% deterministic code generation
// regardless of parallel worker count or OS scheduling.
func ComputeSCCWaves(n int, edges [][]int) (wave []uint32, numWaves uint32) {
	if n <= 0 {
		return nil, 0
	}
	index := make([]int32, n)
	lowlink := make([]int32, n)
	onStack := make([]bool, n)
	comp := make([]int32, n)
	for i := range index {
		index[i] = -1
		comp[i] = -1
	}
	stack := make([]int32, 0, n)
	// Iterative Tarjan DFS so deep call graphs never overflow the Go stack.
	type frame struct {
		u int32
		e int
	}
	dfs := make([]frame, 0, 64)
	nextIdx := int32(0)
	numComps := int32(0)

	for start := 0; start < n; start++ {
		if index[start] != -1 {
			continue
		}
		u := int32(start)
		index[u] = nextIdx
		lowlink[u] = nextIdx
		nextIdx++
		stack = append(stack, u)
		onStack[u] = true
		dfs = append(dfs, frame{u: u, e: 0})

		for len(dfs) > 0 {
			top := &dfs[len(dfs)-1]
			cur := top.u
			adj := edges[cur]
			if top.e < len(adj) {
				v := int32(adj[top.e])
				top.e++
				if v < 0 || int(v) >= n {
					continue
				}
				if index[v] == -1 {
					index[v] = nextIdx
					lowlink[v] = nextIdx
					nextIdx++
					stack = append(stack, v)
					onStack[v] = true
					dfs = append(dfs, frame{u: v, e: 0})
				} else if onStack[v] && index[v] < lowlink[cur] {
					lowlink[cur] = index[v]
				}
				continue
			}
			// Finished all outgoing edges of cur.
			dfs = dfs[:len(dfs)-1]
			if len(dfs) > 0 {
				parent := dfs[len(dfs)-1].u
				if lowlink[cur] < lowlink[parent] {
					lowlink[parent] = lowlink[cur]
				}
			}
			if lowlink[cur] == index[cur] {
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp[w] = numComps
					if w == cur {
						break
					}
				}
				numComps++
			}
		}
	}

	// Tarjan emits SCCs in reverse topological order: leaves have smaller comp IDs
	// than their callers, so one forward pass computes exact longest-path waves!
	compWave := make([]uint32, numComps)
	// Group vertices by comp ID via a simple pass over all vertices/edges.
	// Since comp[v] <= comp[u] for every edge u -> v, process comps 0..numComps-1.
	compMembers := make([][]int32, numComps)
	for u := int32(0); u < int32(n); u++ {
		c := comp[u]
		compMembers[c] = append(compMembers[c], u)
	}
	var maxWave uint32
	for c := int32(0); c < numComps; c++ {
		var w uint32
		for _, u := range compMembers[c] {
			for _, v := range edges[u] {
				if v < 0 || v >= n {
					continue
				}
				cv := comp[v]
				if cv != c && compWave[cv]+1 > w {
					w = compWave[cv] + 1
				}
			}
		}
		compWave[c] = w
		if w > maxWave {
			maxWave = w
		}
	}

	wave = make([]uint32, n)
	for u := 0; u < n; u++ {
		wave[u] = compWave[comp[u]]
	}
	return wave, maxWave + 1
}
