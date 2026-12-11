// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "fmt"

// OperandTiming specifies when a recipe reads an input or writes an output.
type OperandTiming uint8

const (
	TimingNormalUse      OperandTiming = iota // read before def
	TimingEarlyUse                            // read before early-clobber defs
	TimingLateUse                             // live past normal def (cannot share reg with def)
	TimingNormalDef                           // written after normal uses
	TimingEarlyClobberDef                     // written before late uses (cannot share reg with any input)
)

// OperandConstraint describes one operand slot in a declarative RecipeHeader.
type OperandConstraint struct {
	FixedReg PhysReg       // PhysRegNone if any allocatable reg in bank is allowed
	TiedTo   int8          // >= 0 if tied to input index (e.g. x86 two-address dst==src0), -1 otherwise
	Timing   OperandTiming
	IsFP     bool
	Width    uint8 // 4, 8, or 16 bytes
}

// RecipeFlags encode semantic side-effects and flag-register behavior.
type RecipeFlags uint16

const (
	RecipeReadsFlags   RecipeFlags = 1 << iota // reads NZCV / EFLAGS
	RecipeClobberFlags                         // modifies NZCV / EFLAGS
	RecipeMayTrap                              // may trap (OOB, div0, null ref, unreachable)
	RecipeMayThrow                             // may throw a Wasm exception (try_table edge)
	RecipeIsCall                               // function or runtime call
	RecipeIsBranch                             // control transfer
	RecipeMayWriteMem                          // writes linear memory or WasmGC heap
	RecipeMayReadMem                           // reads linear memory or WasmGC heap
)

// RecipeHeader is the compact inline lowering descriptor for a machine recipe.
// Complex multi-result or call recipes escape to ExtRecipeDesc when needed.
type RecipeHeader struct {
	ID         uint16
	Flags      RecipeFlags
	NumInputs  uint8
	NumOutputs uint8
	Inputs     [3]OperandConstraint
	Outputs    [2]OperandConstraint
	ClobberGP  uint64 // additional physical GP regs clobbered beyond outputs
	ClobberFP  uint64 // additional physical FP regs clobbered beyond outputs
}

// ExtRecipeDesc handles recipes with >3 inputs or >2 outputs (e.g. calls,
// multi-value returns, bulk-memory helpers).
type ExtRecipeDesc struct {
	Header  RecipeHeader
	Inputs  []OperandConstraint
	Outputs []OperandConstraint
}

// AllowedWriteMasks returns the exact physical GP and FP register bitmasks
// that an instruction lowering this recipe is permitted to write, given its
// assigned output registers.
func (r *RecipeHeader) AllowedWriteMasks(outRegs []PhysReg) (gpMask, fpMask uint64) {
	gpMask = r.ClobberGP
	fpMask = r.ClobberFP
	for _, reg := range outRegs {
		if reg == PhysRegNone || reg >= 64 {
			continue
		}
		if reg.IsFP() {
			fpMask |= reg.Bit()
		} else {
			gpMask |= reg.Bit()
		}
	}
	return gpMask, fpMask
}

// VerifyEncoderWriteAudit checks that raw emitted instructions wrote only
// physical registers and flags permitted by the recipe's declarative contract.
func VerifyEncoderWriteAudit(r *RecipeHeader, outRegs []PhysReg, writtenGP, writtenFP uint64, wroteFlags bool) error {
	allowGP, allowFP := r.AllowedWriteMasks(outRegs)
	if extraGP := writtenGP &^ allowGP; extraGP != 0 {
		return fmt.Errorf("switchyard encoder audit: recipe %d wrote undeclared GP mask 0x%x (allowed 0x%x)", r.ID, extraGP, allowGP)
	}
	if extraFP := writtenFP &^ allowFP; extraFP != 0 {
		return fmt.Errorf("switchyard encoder audit: recipe %d wrote undeclared FP mask 0x%x (allowed 0x%x)", r.ID, extraFP, allowFP)
	}
	if wroteFlags && r.Flags&RecipeClobberFlags == 0 {
		return fmt.Errorf("switchyard encoder audit: recipe %d clobbered flags without RecipeClobberFlags", r.ID)
	}
	return nil
}
