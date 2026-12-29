// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

func (f *integerEmitter) dataDrop(offset int32) {
	if f.mode.production {
		f.productionDataAddress(offset, enc.X28)
		f.a.Sw(enc.Zero, enc.X28, 8)
		return
	}
	base, off := f.contextAddress(offset + 8)
	f.a.Sd(enc.Zero, base, off)
}

// X5=destination, X6=source/value and X7=count are unsigned carriers.
// Their exact I32/I64 widths are selected by the caller per memory index.
// The caller loads canonical slots; X28/X29 and permanently reserved X31 are
// the only additional temporaries. All complete ranges are checked before the
// zero-count exit, any byte access, or the first mutation.
func (f *integerEmitter) memoryBulkAt(kind wasm.InstrKind, dataOffset int32, dst, src uint32) {
	if f.mode.production {
		f.productionMemorySizeAt(dst, enc.X29)
	} else {
		f.a.Ld(enc.X28, enc.X24, 0)
		f.a.Ld(enc.X29, enc.X28, 8)
	}
	f.bulkRange(enc.X5)
	if kind == wasm.InstrMemoryCopy {
		if f.mode.production {
			f.productionMemorySizeAt(src, enc.X29)
			f.bulkRange(enc.X6)
		} else {
			f.trap(TrapMemoryBounds, f.a.BranchLong(enc.LTU, enc.X29, enc.X6))
		}
	} else if kind == wasm.InstrMemoryInit {
		if f.mode.production {
			f.productionDataAddress(dataOffset, enc.X28)
			f.a.Lwu(enc.X29, enc.X28, 8)
		} else {
			base, off := f.contextAddress(dataOffset + 8)
			f.a.Ld(enc.X29, base, off)
		}
		f.bulkRange(enc.X6)
	}
	zero := f.a.BranchLong(enc.EQ, enc.X7, enc.Zero)
	if f.mode.production {
		f.productionMemoryBaseAt(dst, enc.X28)
	} else {
		f.a.Ld(enc.X28, enc.X28, 0)
	}
	f.a.Add(enc.X5, enc.X28, enc.X5)
	if kind == wasm.InstrMemoryFill {
		f.bulkLoop(true, false)
		f.patchBulk(zero)
		return
	}
	if kind == wasm.InstrMemoryInit {
		// Recompute the address after branches: long transfers clobber X31.
		if f.mode.production {
			f.productionDataAddress(dataOffset, enc.X29)
			f.a.Ld(enc.X29, enc.X29, 0)
		} else {
			base, off := f.contextAddress(dataOffset)
			f.a.Ld(enc.X29, base, off)
		}
		f.a.Add(enc.X6, enc.X29, enc.X6)
		f.bulkLoop(false, false)
		f.patchBulk(zero)
		return
	}
	if f.mode.production {
		f.productionMemoryBaseAt(src, enc.X28)
	}
	f.a.Add(enc.X6, enc.X28, enc.X6)
	forward := f.a.BranchLong(enc.GEU, enc.X6, enc.X5)
	f.a.Add(enc.X5, enc.X5, enc.X7)
	f.a.Add(enc.X6, enc.X6, enc.X7)
	f.bulkLoop(false, true)
	end := f.Jump()
	f.patchBulk(forward)
	f.bulkLoop(false, false)
	f.patchBulk(zero, end)
}

// X29 contains a length on entry and its length-count residual on success.
// Subtraction preflight is overflow-safe even for full-u64 offsets and counts.
func (f *integerEmitter) bulkRange(offset enc.Reg) {
	f.trap(TrapMemoryBounds, f.a.BranchLong(enc.LTU, enc.X29, enc.X7))
	f.a.Sub(enc.X29, enc.X29, enc.X7)
	f.trap(TrapMemoryBounds, f.a.BranchLong(enc.LTU, enc.X29, offset))
}

func (f *integerEmitter) bulkLoop(fill, backward bool) {
	// Fast 8-byte word loop for forward aligned fills and non-backward copies.
	// Periodically polls interrupts every 256 words and falls through to the
	// byte loop for any <8-byte tail or unaligned range.
	if !backward {
		var skipFast []int
		f.a.Addi(enc.X28, enc.Zero, 8)
		skipFast = append(skipFast, f.a.Len())
		f.a.Branch(enc.LTU, enc.X7, enc.X28, 0)
		if fill {
			f.a.Andi(enc.X28, enc.X5, 7)
		} else {
			f.a.Or(enc.X28, enc.X5, enc.X6)
			f.a.Andi(enc.X28, enc.X28, 7)
		}
		skipFast = append(skipFast, f.a.Len())
		f.a.Branch(enc.NE, enc.X28, enc.Zero, 0)

		if fill {
			// Broadcast low byte across all 8 bytes in X6 (survives
			// emitProductionInterruptPoll which clobbers X28/X29; low byte of
			// X6 stays identical for any remaining byte tail).
			f.a.Andi(enc.X6, enc.X6, 0xff)
			f.a.Constant64(enc.X29, 0x0101010101010101)
			f.a.Mul(enc.X6, enc.X6, enc.X29)
		}
		wordLoop := f.Position()
		f.emitProductionInterruptPoll()
		if fill {
			f.a.Sd(enc.X6, enc.X5, 0)
			f.a.Addi(enc.X5, enc.X5, 8)
		} else {
			f.a.Ld(enc.X29, enc.X6, 0)
			f.a.Sd(enc.X29, enc.X5, 0)
			f.a.Addi(enc.X5, enc.X5, 8)
			f.a.Addi(enc.X6, enc.X6, 8)
		}
		f.a.Addi(enc.X7, enc.X7, -8)
		f.a.Addi(enc.X29, enc.Zero, 8)
		backWord := f.a.Len()
		f.a.Branch(enc.GEU, enc.X7, enc.X29, 0)
		if err := f.a.PatchBranch(backWord, wordLoop); err != nil {
			f.err = err
		}
		allDone := f.a.Len()
		f.a.Branch(enc.EQ, enc.X7, enc.Zero, 0)
		for _, site := range skipFast {
			if err := f.a.PatchBranch(site, f.Position()); err != nil {
				f.err = err
			}
		}

		loop := f.Position()
		f.emitProductionInterruptPoll()
		if fill {
			f.a.Sb(enc.X6, enc.X5, 0)
		} else {
			f.a.Lbu(enc.X29, enc.X6, 0)
			f.a.Sb(enc.X29, enc.X5, 0)
		}
		f.a.Addi(enc.X5, enc.X5, 1)
		if !fill {
			f.a.Addi(enc.X6, enc.X6, 1)
		}
		f.a.Addi(enc.X7, enc.X7, -1)
		back := f.a.Len()
		f.a.Branch(enc.NE, enc.X7, enc.Zero, 0)
		if err := f.a.PatchBranch(back, loop); err != nil {
			f.err = err
		}
		if err := f.a.PatchBranch(allDone, f.Position()); err != nil {
			f.err = err
		}
		return
	}

	loop := f.Position()
	f.emitProductionInterruptPoll()
	f.a.Addi(enc.X5, enc.X5, -1)
	f.a.Addi(enc.X6, enc.X6, -1)
	f.a.Lbu(enc.X29, enc.X6, 0)
	f.a.Sb(enc.X29, enc.X5, 0)
	f.a.Addi(enc.X7, enc.X7, -1)
	back := f.a.Len()
	f.a.Branch(enc.NE, enc.X7, enc.Zero, 0)
	if err := f.a.PatchBranch(back, loop); err != nil {
		f.err = err
	}
}
func (f *integerEmitter) patchBulk(sites ...int) {
	for _, site := range sites {
		if err := f.Patch(site, f.Position()); err != nil {
			f.err = err
		}
	}
}
