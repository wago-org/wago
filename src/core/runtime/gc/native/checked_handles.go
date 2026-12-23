// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import (
	"fmt"

	"github.com/wago-org/wago/internal/gc/cage"
)

// EnableCheckedHandles enables per-object generation bookkeeping for the
// checked Go API.
func (c *Collector) EnableCheckedHandles() error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	if c.v6 != nil && c.v6.allocCount != 0 {
		return fmt.Errorf("gc: checked handles require a new collector")
	}
	c.checkedEnabled = true
	c.SetPretenureAlloc(true)
	if c.checkedGen == nil {
		c.checkedGen = make(map[Ref]uint64)
	}
	return nil
}

func (c *Collector) recordCheckedAlloc(ref Ref) {
	if !c.checkedEnabled || !ref.IsObj() {
		return
	}
	c.v6Gen++
	c.checkedGen[ref] = c.v6Gen
}

func (c *Collector) v6CheckedRefLive(ref Ref) bool {
	_, _, addr, err := c.v6LookupDesc(ref)
	if err != nil {
		return false
	}
	entry := c.v6.engine.Cage.LookupAddr(addr)
	switch cage.EntryKind(entry) {
	case cage.ChunkFree:
		return false
	case cage.ChunkTenured, cage.ChunkTenuredNoPtr:
		chunk := c.v6.engine.Cage.AddrToChunk(addr)
		blockBase := c.v6.engine.Cage.ChunkAddr(chunk)
		block := (*cage.BlockHeader)(cage.Ptr(blockBase))
		return block.HasAllocBit(addr - blockBase)
	default:
		return true
	}
}

func (c *Collector) pruneCheckedAfterCollect() {
	if !c.checkedEnabled || len(c.checkedGen) == 0 {
		return
	}
	for ref := range c.checkedGen {
		if !c.v6CheckedRefLive(ref) {
			delete(c.checkedGen, ref)
		}
	}
}

// CheckedIdentity is solely for the checked parent-package adapter.
func (c *Collector) CheckedIdentity(ref Ref) (uint64, error) {
	if err := c.errIfClosed(); err != nil {
		return 0, err
	}
	if !c.checkedEnabled {
		return 0, fmt.Errorf("gc: generation bookkeeping unavailable")
	}
	if !c.v6CheckedRefLive(ref) {
		return 0, fmt.Errorf("gc: invalid object ref")
	}
	gen, ok := c.checkedGen[ref]
	if !ok {
		c.v6Gen++
		gen = c.v6Gen
		c.checkedGen[ref] = gen
	}
	return gen, nil
}
