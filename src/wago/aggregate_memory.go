// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import "encoding/binary"

// WithMaxAggregateMemoryBytes sets the aggregate declared-memory ceiling across
// direct instances owned by a Runtime. Zero removes the ceiling.
func (c *RuntimeConfig) WithMaxAggregateMemoryBytes(bytes uint64) *RuntimeConfig {
	var n RuntimeConfig
	if c != nil {
		n = *c
	} else {
		n = *NewRuntimeConfig()
	}
	limits := runtimeInstanceLimits{}
	if n.instanceLimits != nil {
		limits = *n.instanceLimits
	}
	limits.maxMemoryBytes = bytes
	n.instanceLimits = &limits
	return &n
}

// AggregateMemoryStats reports live memory usage across all attached instances
// owned by a Runtime, including dynamically grown linear memories and tables.
type AggregateMemoryStats struct {
	LiveInstances     int
	LinearMemoryBytes uint64
	TableMemoryBytes  uint64
	TotalBytes        uint64
	LimitBytes        uint64
}

// AggregateMemoryStats inspects all currently live instances attached to rt
// and sums their live linear-memory bytes (including memory.grow) and table
// storage bytes.
func (rt *Runtime) AggregateMemoryStats() AggregateMemoryStats {
	if rt == nil {
		return AggregateMemoryStats{}
	}
	rt.mu.Lock()
	var stats AggregateMemoryStats
	if rt.cfg != nil && rt.cfg.instanceLimits != nil {
		stats.LimitBytes = rt.cfg.instanceLimits.maxMemoryBytes
	}
	insts := make([]*Instance, 0, len(rt.instances)+1)
	if rt.firstInst != nil {
		insts = append(insts, rt.firstInst)
	}
	for in := range rt.instances {
		if in != nil && in != rt.firstInst {
			insts = append(insts, in)
		}
	}
	rt.mu.Unlock()

	for _, in := range insts {
		if in == nil {
			continue
		}
		in.lifeMu.Lock()
		if in.closed || in.resourcesClosed {
			in.lifeMu.Unlock()
			continue
		}
		stats.LiveInstances++
		if in.jm != nil && in.ownsMem {
			stats.LinearMemoryBytes += uint64(in.jm.CurrentPages()) * in.jm.PageSize()
		}
		if in.memoryDir != nil {
			for i := 1; i < len(in.memoryDir.memories); i++ {
				if in.memoryDir.owns[i] && in.memoryDir.memories[i] != nil {
					if jm := in.memoryDir.memories[i].jobMemory(); jm != nil {
						stats.LinearMemoryBytes += uint64(jm.CurrentPages()) * jm.PageSize()
					}
				}
			}
		}
		if in.tableDescPtr != 0 && in.c != nil {
			for ti := 0; ti < in.c.tableCount(); ti++ {
				desc := in.tableDescriptor(ti)
				if len(desc) >= 4 {
					sz := uint64(binary.LittleEndian.Uint32(desc[0:4]))
					stride := uint64(in.c.tableEntryBytes(ti))
					stats.TableMemoryBytes += sz * stride
				}
			}
		}
		in.lifeMu.Unlock()
	}
	stats.TotalBytes = stats.LinearMemoryBytes + stats.TableMemoryBytes
	return stats
}

// AggregateMemoryBytes returns the live total linear-memory + table bytes
// across all instances attached to rt.
func (rt *Runtime) AggregateMemoryBytes() uint64 {
	return rt.AggregateMemoryStats().TotalBytes
}
