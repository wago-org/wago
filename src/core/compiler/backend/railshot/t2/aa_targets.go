// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import "math/bits"

// Arch identifies a native codegen backend sharing the Tier 2/3 SSA core.
type Arch uint8

const (
	ArchAMD64 Arch = iota + 1
	ArchARM64
	ArchRISCV64
)

func (a Arch) String() string {
	switch a {
	case ArchAMD64:
		return "amd64"
	case ArchARM64:
		return "arm64"
	case ArchRISCV64:
		return "riscv64"
	default:
		return "unknown"
	}
}

// TargetRegs describes the GP and FP register banks used by shared regalloc.
type TargetRegs struct {
	MaxGP         int   // total GP register count (16 amd64, 32 arm64/rv64)
	MaxFP         int   // total FP/vector register count (16 amd64, 32 arm64/rv64)
	GPCallerOrder []Reg // preferred caller-saved GP allocation order
	GPCalleeOrder []Reg // preferred callee-saved GP allocation order
	FPCallerOrder []Reg // preferred caller-saved FP allocation order
	FPCalleeOrder []Reg // preferred callee-saved FP allocation order
	IntArgRegs    []Reg // RegABI integer argument registers
	FPArgRegs     []Reg // RegABI float argument registers
	IntRetReg     Reg   // RegABI integer return register
	FPRetReg      Reg   // RegABI float return register
	TwoAddr       bool  // true on x86-64 (prefer dst == arg0 coalescing)
	StackAlign    int32 // 16 on amd64/arm64/riscv64
}

// TargetAddrModes describes supported hardware memory addressing modes for
// unified address-mode & offset folding (t2/opt_mem.go).
type TargetAddrModes struct {
	HasScaledIndex bool   // amd64 SIB [base+idx*s+disp] / arm64 [base+UXTW idx #s]
	HasRegRegDisp  bool   // amd64 [base+idx+disp]; false on arm64/riscv64
	MaxImmDisp     uint32 // max positive immediate byte offset folded into load/store
	GuardSizeBytes uint64 // guard-page window (typically 4 GiB)
}

// TargetCaps describes target ISA & lowering capabilities.
type TargetCaps struct {
	SupportsV128        bool
	SupportsGCV6        bool
	SupportsPrefixXor   bool
	SupportsBswap32     bool
	SupportsWrapperCall bool
	VecBytes            int // 32 for AVX2, 16 for NEON, 16+ scalable for RVV
}

// Target bundles all concrete arch parameters consumed by the shared T2/T3 core
// (passed by pointer — zero interface dispatch in hot compiler loops).
type Target struct {
	Arch      Arch
	Regs      TargetRegs
	AddrModes TargetAddrModes
	Caps      TargetCaps
}

// OffEncodable reports whether byte offset off fits as a single immediate
// displacement in a memory access of kind sub on target t.
func (t *Target) OffEncodable(sub uint8, off uint32) bool {
	arch := t.Arch
	if fixedTargetArch != 0 {
		arch = fixedTargetArch
	}
	switch arch {
	case ArchARM64:
		s := sub &^ MemFlagMask
		sz := uint32(MemSizeBytes(s))
		if off%sz == 0 && off/sz <= 4095 {
			return true
		}
		if (s == MemI32 || s == MemI32U || s == MemI64 || s == MemV128) && off <= 255 {
			return true
		}
		return false
	case ArchAMD64:
		return off <= 0x7FFF_FFFF
	case ArchRISCV64:
		return off <= 2047
	default:
		return off <= t.AddrModes.MaxImmDisp
	}
}

func arm64LogicalImm(imm uint64, is64 bool) bool {
	if !is64 {
		imm &= 0xFFFFFFFF
		imm |= imm << 32
	}
	if imm == 0 || imm == ^uint64(0) {
		return false
	}
	size := 64
	for size > 2 {
		size /= 2
		mask := (uint64(1) << uint(size)) - 1
		if imm&mask != (imm>>uint(size))&mask {
			size *= 2
			break
		}
	}
	if !is64 && size == 64 {
		return false
	}
	mask := ^uint64(0)
	if size < 64 {
		mask = (uint64(1) << uint(size)) - 1
	}
	e := imm & mask
	ones := bits.OnesCount64(e)
	if ones == 0 || ones == size {
		return false
	}
	previous := (e<<1 | e>>uint(size-1)) & mask
	start := e &^ previous
	return start != 0 && start&(start-1) == 0
}

func arm64LogicalImm32(v uint32) bool { return arm64LogicalImm(uint64(v), false) }
func arm64LogicalImm64(v uint64) bool { return arm64LogicalImm(v, true) }

// TargetAMD64 describes the x86-64 Railshot Tier 2/3 backend configuration.
// Registers match src/core/encoder/amd64: RAX=0, RCX=1, RDX=2, RBX=3, RSP=4,
// RBP=5, RSI=6, RDI=7, R8=8..R15=15.
var TargetAMD64 = Target{
	Arch: ArchAMD64,
	Regs: TargetRegs{
		MaxGP:         16,
		MaxFP:         16,
		GPCallerOrder: []Reg{7, 6, 5, 8, 9, 10, 11, 1}, // RDI, RSI, RBP, R8..R11, RCX
		GPCalleeOrder: []Reg{12, 13, 14, 15},           // R12..R15
		FPCallerOrder: []Reg{2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
		FPCalleeOrder: []Reg{12, 13, 14, 15},
		IntArgRegs:    []Reg{0, 1, 2, 8, 9, 10, 11, 7}, // RAX, RCX, RDX, R8..R11, RDI
		FPArgRegs:     []Reg{0, 1, 2, 3, 4, 5, 6, 7},   // XMM0..XMM7
		IntRetReg:     0,                               // RAX
		FPRetReg:      0,                               // XMM0
		TwoAddr:       true,
		StackAlign:    16,
	},
	AddrModes: TargetAddrModes{
		HasScaledIndex: true,
		HasRegRegDisp:  true,
		MaxImmDisp:     0x7FFF_FFFF,
		GuardSizeBytes: 1 << 32,
	},
	Caps: TargetCaps{
		SupportsV128:        true,
		SupportsGCV6:        true,
		SupportsPrefixXor:   false,
		SupportsBswap32:     true,
		SupportsWrapperCall: true,
		VecBytes:            32,
	},
}

// TargetARM64 describes the AArch64 Railshot Tier 2/3 backend configuration.
// Registers match src/core/encoder/arm64: X0..X30 (X1/X16/X17 scratch, X26 linMem, X28 ctx).
var TargetARM64 = Target{
	Arch: ArchARM64,
	Regs: TargetRegs{
		MaxGP:         32,
		MaxFP:         32,
		GPCallerOrder: []Reg{9, 10, 11, 12, 13, 14, 15, 8, 2, 3, 4, 5, 6, 7}, // + X0 when !hasBulkOrGrow
		GPCalleeOrder: []Reg{19, 20, 21, 22, 23, 24, 25, 27},
		FPCallerOrder: []Reg{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 4, 5, 6, 7, 2, 3}, // + V0 when !hasBulkOrGrow
		FPCalleeOrder: []Reg{8, 9, 10, 11, 12, 13, 14},
		IntArgRegs:    []Reg{0, 1, 2, 3, 4, 5, 6, 7},
		FPArgRegs:     []Reg{0, 1, 2, 3, 4, 5, 6, 7},
		IntRetReg:     0, // X0
		FPRetReg:      0, // V0
		TwoAddr:       false,
		StackAlign:    16,
	},
	AddrModes: TargetAddrModes{
		HasScaledIndex: true,
		HasRegRegDisp:  false,
		MaxImmDisp:     32760,
		GuardSizeBytes: 1 << 32,
	},
	Caps: TargetCaps{
		SupportsV128:        true,
		SupportsGCV6:        true,
		SupportsPrefixXor:   true,
		SupportsBswap32:     true,
		SupportsWrapperCall: true,
		VecBytes:            16,
	},
}

// TargetRISCV64 describes the RV64GC (+ optional RVV 1.0) Railshot Tier 2/3
// backend configuration. Registers match src/core/encoder/riscv64:
// X0=Zero, X1=RA, X2=SP, X3=GP, X4=TP, X8=FP, X24..X27 reserved/ctx/mem,
// X30/X31=Scratch0/Scratch1. Allocatable GP: X5..X7 (t0..t2), X10..X17 (a0..a7),
// X28..X29 (t3..t4), X9, X18..X23 (s1, s2..s7).
// Allocatable FP: F0..F7, F10..F17, F28..F31 (caller), F8..F9, F18..F27 (callee).
var TargetRISCV64 = Target{
	Arch: ArchRISCV64,
	Regs: TargetRegs{
		MaxGP:         32,
		MaxFP:         32,
		GPCallerOrder: []Reg{10, 11, 12, 13, 14, 15, 16, 17, 5, 6, 7, 28, 29},
		GPCalleeOrder: []Reg{9, 18, 19, 20, 21, 22, 23},
		FPCallerOrder: []Reg{10, 11, 12, 13, 14, 15, 16, 17, 0, 1, 2, 3, 4, 5, 6, 7, 28, 29},
		FPCalleeOrder: []Reg{8, 9, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27},
		IntArgRegs:    []Reg{10, 11, 12, 13, 14, 15, 16, 17}, // a0..a7
		FPArgRegs:     []Reg{10, 11, 12, 13, 14, 15, 16, 17}, // fa0..fa7
		IntRetReg:     10,                                    // a0
		FPRetReg:      10,                                    // fa0
		TwoAddr:       false,
		StackAlign:    16,
	},
	AddrModes: TargetAddrModes{
		HasScaledIndex: false,
		HasRegRegDisp:  false,
		MaxImmDisp:     2047,
		GuardSizeBytes: 1 << 32,
	},
	Caps: TargetCaps{
		SupportsV128:        false,
		SupportsGCV6:        false,
		SupportsPrefixXor:   false,
		SupportsBswap32:     false,
		SupportsWrapperCall: false,
		VecBytes:            16,
	},
}
