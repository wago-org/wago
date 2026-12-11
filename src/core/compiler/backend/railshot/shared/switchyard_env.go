// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "math/bits"

// TargetArch identifies the physical ISA modeled by MachineEnv.
type TargetArch uint8

const (
	TargetARM64 TargetArch = iota + 1
	TargetAMD64
)

// PhysReg is a unified 0..63 physical register index:
//   - 0..31:  GP registers (ARM64 X0..X30; AMD64 RAX..R15 in 0..15)
//   - 32..63: FP/SIMD registers (ARM64 V0..V31; AMD64 XMM0..XMM15 in 32..47)
type PhysReg uint8

const (
	PhysRegNone PhysReg = 0xFF
	PhysFPBase  PhysReg = 32
)

// IsFP reports whether r lies in the FP/SIMD bank (32..63).
func (r PhysReg) IsFP() bool { return r >= PhysFPBase && r < 64 }

// BankIndex returns the 0..31 index within the register's bank.
func (r PhysReg) BankIndex() uint8 {
	if r >= PhysFPBase {
		return uint8(r - PhysFPBase)
	}
	return uint8(r)
}

// Bit returns the 64-bit mask bit for r, or 0 for PhysRegNone.
func (r PhysReg) Bit() uint64 {
	if r >= 64 {
		return 0
	}
	return uint64(1) << r
}

// MachineEnv captures target- and mode-derived register pools and ABI rules.
// Every physical register policy queries MachineEnv instead of hardcoding masks.
type MachineEnv struct {
	Arch           TargetArch
	AllocGP        uint64 // allocatable GP bits (in 0..31)
	AllocFP        uint64 // allocatable FP bits (in 32..63)
	CalleeSavedGP  uint64 // internal Wasm-to-Wasm callee-saved GP bits
	CalleeSavedFP  uint64 // internal Wasm-to-Wasm callee-saved FP bits (low 64-bit on ARM64)
	Reserved       uint64 // permanently reserved bits (linMem, SP, FP, LR, g, ehReg, GC cage/ctx, memSize)
	FixedScratch   uint64 // ISA-preferred scratch bits (allocated last)
	FPPartialSave  bool   // true on AAPCS64 where V8..V15 only preserve low 64 bits (D8..D15)
	GuardMode      bool
	ModuleEH       bool
	GCEnabled      bool
}

// Allocatable returns all allocatable bits for the requested bank.
func (e *MachineEnv) Allocatable(fp bool) uint64 {
	if fp {
		return e.AllocFP &^ e.Reserved
	}
	return e.AllocGP &^ e.Reserved
}

// CalleeSavedForWidth returns the callee-saved bits valid for a value of the
// given bank and byte width (e.g. v128 on ARM64 cannot use D8..D14).
func (e *MachineEnv) CalleeSavedForWidth(fp bool, widthBytes uint8) uint64 {
	if !fp {
		return e.CalleeSavedGP &^ e.Reserved
	}
	if e.FPPartialSave && widthBytes > 8 {
		return 0
	}
	return e.CalleeSavedFP &^ e.Reserved
}

// ARM64MachineEnv constructs a MachineEnv for ARM64 under the given module flags.
func ARM64MachineEnv(guardMode, moduleEH, gcEnabled bool, modGlobalMask uint64) MachineEnv {
	// X0..X15, X19..X25, X27 (excluding X16, X17, X18, X26=linMem, X28=g, X29=FP, X30=LR, 31=SP)
	const baseGP = uint64(0xFFFF) | (1 << 19) | (1 << 20) | (1 << 21) | (1 << 22) | (1 << 23) | (1 << 24) | (1 << 25) | (1 << 27)
	const baseReserved = (1 << 16) | (1 << 17) | (1 << 18) | (1 << 26) | (1 << 28) | (1 << 29) | (1 << 30) | (1 << 31)
	// V0..V31 in bits 32..63
	const baseFP = uint64(0xFFFFFFFF) << 32
	csGP := uint64((1 << 19) | (1 << 20) | (1 << 21) | (1 << 22) | (1 << 23) | (1 << 24) | (1 << 25))
	if guardMode {
		csGP |= 1 << 27
	}
	csFP := uint64((1<<8)|(1<<9)|(1<<10)|(1<<11)|(1<<12)|(1<<13)|(1<<14)) << 32
	reserved := baseReserved | modGlobalMask
	if !guardMode {
		if gcEnabled {
			reserved |= 1 << 24 // X24 = memSizeReg in GC explicit-bounds mode
		} else {
			reserved |= 1 << 27 // X27 = memSizeReg in explicit-bounds mode
		}
	}
	if moduleEH {
		reserved |= 1 << 22 // X22 = ehReg
	}
	if gcEnabled {
		reserved |= (1 << 19) | (1 << 20) | (1 << 27)
	}
	return MachineEnv{
		Arch:          TargetARM64,
		AllocGP:       baseGP &^ reserved,
		AllocFP:       baseFP,
		CalleeSavedGP: csGP &^ reserved,
		CalleeSavedFP: csFP,
		Reserved:      reserved,
		FixedScratch:  (1 << 0) | (1 << 1),
		FPPartialSave: true,
		GuardMode:     guardMode,
		ModuleEH:      moduleEH,
		GCEnabled:     gcEnabled,
	}
}

// AMD64MachineEnv constructs a MachineEnv for AMD64 under the given module flags.
func AMD64MachineEnv(guardMode, moduleEH, gcEnabled bool, modGlobalMask uint64) MachineEnv {
	// RAX(0)..R15(15) excluding RBX(3)=linMem, RSP(4)
	const baseGP = uint64(0xFFFF) &^ ((1 << 3) | (1 << 4))
	const baseReserved = uint64((1 << 3) | (1 << 4))
	// XMM0..XMM15 in bits 32..47
	const baseFP = uint64(0xFFFF) << 32
	csGP := uint64((1 << 5) | (1 << 12) | (1 << 13) | (1 << 14)) // RBP, R12..R14
	if guardMode {
		csGP |= 1 << 15 // R15
	}
	reserved := baseReserved | modGlobalMask
	if !guardMode {
		reserved |= 1 << 15 // R15 = memSizeReg
	}
	if moduleEH {
		reserved |= 1 << 5 // RBP = ehReg
	}
	if gcEnabled {
		reserved |= (1 << 12) | (1 << 13) | (1 << 14) // R12=cage, R13=mutator, R14=g
	}
	return MachineEnv{
		Arch:          TargetAMD64,
		AllocGP:       baseGP &^ reserved,
		AllocFP:       baseFP,
		CalleeSavedGP: csGP &^ reserved,
		CalleeSavedFP: 0,
		Reserved:      reserved,
		FixedScratch:  (1 << 0) | (1 << 1) | (1 << 2) | (1 << 8), // RAX, RCX, RDX, R8
		FPPartialSave: false,
		GuardMode:     guardMode,
		ModuleEH:      moduleEH,
		GCEnabled:     gcEnabled,
	}
}

// NoValueID is the sentinel for an unoccupied physical register.
const NoValueID uint32 = 0

// RegSnapshot is the 144-byte exact physical ownership snapshot at a block
// boundary (64x uint16 compact ValueID + 8B DirtyMask + 8B HomeValidMask).
// In Level 0/1 where ValueIDs may exceed uint16, RegOwner tracks full uint32
// generation-tagged IDs; in Level 2 (RailIR) ValueIDs are strictly uint16.
type RegSnapshot struct {
	Owners        [64]uint16
	DirtyMask     uint64
	HomeValidMask uint64
}

// RegOwner is the single authoritative physical register ownership table.
// It enforces the Sparse Nonresident Invariant and path-specific spill elision:
//   - DirtyMask bit r == 1: register r holds a newer value than HomeID(owner)
//     (or HomeID has never been materialized on all reaching paths).
//   - HomeValidMask bit r == 1: HomeID(owner) is proved to hold the exact current
//     dynamic instance of owner on every incoming path reaching this point.
type RegOwner struct {
	Owners        [64]uint32
	OccupiedMask  uint64
	DirtyMask     uint64
	HomeValidMask uint64
	LockMask      uint64
}

// Reset clears all register ownership state without allocating.
func (o *RegOwner) Reset() {
	for m := o.OccupiedMask; m != 0; m &= m - 1 {
		o.Owners[bits.TrailingZeros64(m)] = NoValueID
	}
	o.OccupiedMask = 0
	o.DirtyMask = 0
	o.HomeValidMask = 0
	o.LockMask = 0
}

// Assign defines or binds valID into physical register r.
// If homeValid is false (e.g. a fresh definition or loop re-definition kill),
// the register is marked dirty and homeValid is cleared.
func (o *RegOwner) Assign(r PhysReg, valID uint32, homeValid bool) {
	if r >= 64 {
		return
	}
	bit := uint64(1) << r
	o.Owners[r] = valID
	o.OccupiedMask |= bit
	if homeValid {
		o.DirtyMask &^= bit
		o.HomeValidMask |= bit
	} else {
		o.DirtyMask |= bit
		o.HomeValidMask &^= bit
	}
}

// MarkHomePublished records that the current register value in r has been
// stored to its canonical HomeID, making future evictions spill-free until
// redefined or invalidated by a relocating safepoint.
func (o *RegOwner) MarkHomePublished(r PhysReg) {
	if r >= 64 {
		return
	}
	bit := uint64(1) << r
	if o.OccupiedMask&bit != 0 {
		o.DirtyMask &^= bit
		o.HomeValidMask |= bit
	}
}

// Evict removes the owner of physical register r and reports whether a spill
// store to HomeID is required (true iff the register is dirty or home is not
// proved current on all reaching paths).
func (o *RegOwner) Evict(r PhysReg) (valID uint32, needsSpill bool) {
	if r >= 64 {
		return NoValueID, false
	}
	bit := uint64(1) << r
	if o.OccupiedMask&bit == 0 {
		return NoValueID, false
	}
	valID = o.Owners[r]
	needsSpill = (o.DirtyMask&bit != 0) || (o.HomeValidMask&bit == 0)
	o.Owners[r] = NoValueID
	o.OccupiedMask &^= bit
	o.DirtyMask &^= bit
	o.HomeValidMask &^= bit
	o.LockMask &^= bit
	return valID, needsSpill
}

// ClobberMask invalidates all registers in mask (e.g. call clobbers).
// Returns the bitmask of registers that were occupied and needed spilling
// (callers must spill those before invoking ClobberMask).
func (o *RegOwner) ClobberMask(mask uint64) uint64 {
	dirty := o.OccupiedMask & mask & (o.DirtyMask | ^o.HomeValidMask)
	for m := o.OccupiedMask & mask; m != 0; m &= m - 1 {
		o.Owners[bits.TrailingZeros64(m)] = NoValueID
	}
	o.OccupiedMask &^= mask
	o.DirtyMask &^= mask
	o.HomeValidMask &^= mask
	o.LockMask &^= mask
	return dirty
}

// InvalidateSafepointHomes enforces the Relocating Safepoint Invalidation rule:
// any resident WasmRef (indicated by refRegMask) whose register was rooted
// without simultaneously updating HomeID(v) unconditionally loses homeValid and
// becomes dirty so a subsequent eviction cannot elide the spill store.
func (o *RegOwner) InvalidateSafepointHomes(refRegMask uint64) {
	affected := o.OccupiedMask & refRegMask
	o.HomeValidMask &^= affected
	o.DirtyMask |= affected
}

// Lock / Unlock pin physical registers during instruction operand lowering.
func (o *RegOwner) Lock(mask uint64)   { o.LockMask |= mask }
func (o *RegOwner) Unlock(mask uint64) { o.LockMask &^= mask }

// Snapshot16 captures a compact 144-byte RegSnapshot for Level-2 uint16 ValueIDs.
func (o *RegOwner) Snapshot16() RegSnapshot {
	var s RegSnapshot
	for m := o.OccupiedMask; m != 0; m &= m - 1 {
		r := bits.TrailingZeros64(m)
		s.Owners[r] = uint16(o.Owners[r])
	}
	s.DirtyMask = o.DirtyMask
	s.HomeValidMask = o.HomeValidMask
	return s
}

// Restore16 restores RegOwner from a compact 144-byte RegSnapshot.
func (o *RegOwner) Restore16(s RegSnapshot) {
	o.Reset()
	for r := 0; r < 64; r++ {
		if s.Owners[r] != 0 {
			o.Owners[r] = uint32(s.Owners[r])
			o.OccupiedMask |= uint64(1) << r
		}
	}
	o.DirtyMask = s.DirtyMask & o.OccupiedMask
	o.HomeValidMask = s.HomeValidMask & o.OccupiedMask
}

// MergeJoinSnapshots merges two incoming predecessor snapshots at a CFG join:
//   - A register remains resident only if both predecessors agree on its ValueID.
//   - HomeValid merges by intersection (&): home is valid iff valid on ALL paths.
//   - Dirty merges by union (|): dirty if dirty on ANY path.
func MergeJoinSnapshots(a, b RegSnapshot) RegSnapshot {
	var out RegSnapshot
	var common uint64
	for r := 0; r < 64; r++ {
		if a.Owners[r] != 0 && a.Owners[r] == b.Owners[r] {
			out.Owners[r] = a.Owners[r]
			common |= uint64(1) << r
		}
	}
	out.HomeValidMask = a.HomeValidMask & b.HomeValidMask & common
	out.DirtyMask = ((a.DirtyMask | b.DirtyMask) | ^out.HomeValidMask) & common
	return out
}

// EdgeEditKind identifies a self-contained logical edge transfer operation.
type EdgeEditKind uint8

const (
	EdgeEditRegMove EdgeEditKind = iota + 1 // DstReg <- SrcReg
	EdgeEditSpill                           // HomeID <- SrcReg
	EdgeEditReload                          // DstReg <- HomeID
	EdgeEditRemat                           // DstReg <- Remat(ValID)
	EdgeEditHomeCopy                        // DstHomeID <- SrcHomeID (phi mem-to-mem)
)

// EdgeEdit is a 12-byte self-contained logical edge or gap edit built during
// Sweep 3a and lowered after Sweep 3b physical slot packing.
type EdgeEdit struct {
	ValID    uint16
	HomeID   uint16
	DstHome  uint16 // used only for EdgeEditHomeCopy
	SrcReg   PhysReg
	DstReg   PhysReg
	Kind     EdgeEditKind
	Width    uint8 // 4, 8, or 16 bytes
	Reason   TrafficReason
	_        uint8
}
