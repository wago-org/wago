// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package cage

import (
	"testing"
	"unsafe"
)

func TestCageBlockAndLOSLifecycle(t *testing.T) {
	c, err := New()
	if err != nil {
		t.Fatalf("cage.New failed: %v", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("cage.Close failed: %v", err)
		}
	}()

	if c.Base()-c.CardTableBase() != CardTableSize {
		t.Fatalf("unexpected card table offset: got %#x want %#x", c.Base()-c.CardTableBase(), CardTableSize)
	}

	// Allocate a Nursery block.
	blk, err := c.AllocBlock(1, 7, ChunkNursery)
	if err != nil {
		t.Fatalf("AllocBlock failed: %v", err)
	}
	if blk.ChunkIdx < HeapStartChunk {
		t.Fatalf("chunk index %d below heap start %d", blk.ChunkIdx, HeapStartChunk)
	}

	// Verify chunk map entry.
	e := c.LookupAddr(BlockPayloadStart(blk))
	if EntryKind(e) != ChunkNursery || EntryAllocCycle(e) != 7 || EntryHeadDelta(e) != 0 {
		t.Fatalf("unexpected chunk entry: kind=%v cycle=%d delta=%d", EntryKind(e), EntryAllocCycle(e), EntryHeadDelta(e))
	}

	// Verify WasmRef round-trip.
	objAddr := BlockPayloadStart(blk)
	ref := c.AddrToRef(objAddr)
	if ref&1 != 0 || ref < 0x4000 || ref >= 0xF000_0000 {
		t.Fatalf("invalid heap ref: %#x", ref)
	}
	if got := c.RefToAddr(ref); got != objAddr {
		t.Fatalf("RefToAddr(%#x) = %#x, want %#x", ref, got, objAddr)
	}

	// Verify card table write at negative offset from CAGE_BASE.
	cardAddr := c.CardAddr(objAddr + 1024)
	*(*byte)(unsafe.Pointer(cardAddr)) = CardBothDirty
	cards := c.ChunkCards(blk.ChunkIdx)
	cardIdx := (BlockHeaderSize + 1024) >> CardShift
	if cards[cardIdx] != CardBothDirty {
		t.Fatalf("card[%d] = %#x, want %#x", cardIdx, cards[cardIdx], CardBothDirty)
	}

	// Verify AllocBits, MarkBits, LineMarks helpers.
	blk.SetAllocBit(BlockHeaderSize)
	if !blk.HasAllocBit(BlockHeaderSize) {
		t.Fatal("expected AllocBit set")
	}
	if !blk.SetMarkBit(BlockHeaderSize) {
		t.Fatal("expected SetMarkBit to return true on first mark")
	}
	if blk.SetMarkBit(BlockHeaderSize) {
		t.Fatal("expected SetMarkBit to return false on second mark")
	}
	blk.MarkLines(BlockHeaderSize, 256)
	if !blk.IsLineMarked(0) || !blk.IsLineMarked(1) || blk.IsLineMarked(2) {
		t.Fatalf("unexpected line marks: 0=%v 1=%v 2=%v", blk.IsLineMarked(0), blk.IsLineMarked(1), blk.IsLineMarked(2))
	}

	// Allocate a multi-chunk LOS extent (100 KiB).
	los, err := c.AllocLOS(1, 9, 100*1024, false)
	if err != nil {
		t.Fatalf("AllocLOS failed: %v", err)
	}
	if los.NumChunks != 4 {
		t.Fatalf("expected 4 chunks for 100KiB+128B LOS, got %d", los.NumChunks)
	}
	// Interior lookup from last chunk must resolve to los.
	interior := LOSObjectAddr(los) + 99*1024
	if got := c.LookupLOSHead(interior); got != los {
		t.Fatalf("LookupLOSHead(interior) = %p, want %p", got, los)
	}
	losEntry := c.LookupAddr(interior)
	if EntryKind(losEntry) != ChunkLOSTail || EntryAllocCycle(losEntry) != 9 {
		t.Fatalf("unexpected LOSTail entry: kind=%v cycle=%d", EntryKind(losEntry), EntryAllocCycle(losEntry))
	}

	// Free and recycle both.
	c.FreeBlock(blk, false)
	c.FreeLOS(los)
	warmBefore := c.CommittedChunks()
	if warmBefore < 1 {
		t.Fatalf("expected >=1 warm committed chunk remaining, got %d", warmBefore)
	}
	c.DecommitBlock(blk)
	if c.CommittedChunks() != warmBefore-1 {
		t.Fatalf("expected %d committed chunks after decommit, got %d", warmBefore-1, c.CommittedChunks())
	}
}
