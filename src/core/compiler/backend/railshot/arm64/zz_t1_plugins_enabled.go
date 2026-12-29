// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !wago_runtime_no_plugins

package arm64

import (
	"fmt"

	plugincodegen "github.com/wago-org/wago/codegen/arm64"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

type pluginARM64Context struct {
	f            *zT1Body
	paramSlots   []int
	paramWidth   []int32
	paramElems   []*elem
	paramCustom  []coreplugins.CustomType
	customRead   []bool
	gp, vector   regMask
	output       Reg
	outputSet    bool
	customOutput *coreplugins.CustomType
	customRegs   []Reg
}

func pluginARM64Lowering(instruction coreplugins.Instruction) *plugincodegen.Lowering {
	lowering, _ := instruction.Codegen.(*plugincodegen.Lowering)
	return lowering
}

func (c *pluginARM64Context) Encoder() *a64.Asm { return c.f.a }

func (c *pluginARM64Context) scalarInputSlot(index int) (int, error) {
	if index < 0 || index >= len(c.paramSlots) {
		return 0, fmt.Errorf("arm64 plugin input %d out of range", index)
	}
	if index < len(c.paramCustom) && !c.paramCustom[index].IsZero() {
		return 0, fmt.Errorf("arm64 plugin input %d is custom", index)
	}
	return c.paramSlots[index], nil
}

func (c *pluginARM64Context) InputI32(index int) (a64.Reg, error) {
	slot, err := c.scalarInputSlot(index)
	if err != nil {
		return 0, err
	}
	r := c.AllocGP()
	c.f.ld64(r, SP, c.f.spillOff(slot))
	if width := c.paramWidth[index]; width < 32 {
		mask := uint32((uint64(1) << uint(width)) - 1)
		if !c.f.a.AndImm32(r, r, mask) {
			tmp := c.AllocGP(r)
			c.f.a.MovImm64(tmp, uint64(mask))
			c.f.a.And32(r, r, tmp)
			c.ReleaseGP(tmp)
		}
	}
	return r, nil
}

func (c *pluginARM64Context) InputCustom(index int) ([]a64.Reg, error) {
	if index < 0 || index >= len(c.paramElems) || index >= len(c.paramCustom) || c.paramCustom[index].IsZero() {
		return nil, fmt.Errorf("arm64 plugin custom input %d out of range", index)
	}
	e := c.paramElems[index]
	want := c.paramCustom[index]
	cold := c.f.s.elemCold(e)
	if e.elemKind() != ekValue || e.st.typ != mtCustom || cold == nil || cold.custom == nil || !cold.custom.Equal(want) {
		return nil, fmt.Errorf("arm64 plugin custom input %d has incompatible custom type", index)
	}
	regs := c.f.materializePluginCustom(e)
	out := append([]Reg(nil), regs...)
	for _, reg := range out {
		c.f.fregUser[reg] = nilNodeID
		c.f.fpinned = c.f.fpinned.add(reg)
		c.vector = c.vector.add(reg)
	}
	cold.vregs = nil
	c.customRead[index] = true
	return out, nil
}

func arm64ExclusionMask(regs []a64.Reg) regMask { return maskOf(regs...) }

func (c *pluginARM64Context) AllocGP(exclude ...a64.Reg) a64.Reg {
	r := c.f.allocReg(arm64ExclusionMask(exclude))
	c.f.pinned = c.f.pinned.add(r)
	c.gp = c.gp.add(r)
	return r
}

func (c *pluginARM64Context) AllocVector(exclude ...a64.Reg) a64.Reg {
	r := c.f.allocFReg(arm64ExclusionMask(exclude))
	c.f.fpinned = c.f.fpinned.add(r)
	c.vector = c.vector.add(r)
	return r
}

func (c *pluginARM64Context) ReserveGP(reg a64.Reg) error {
	if gpAllocPos(reg) < 0 || c.f.reserved.has(reg) || c.f.pinnedLocalMask.has(reg) {
		return fmt.Errorf("arm64 plugin cannot reserve GP register %d", reg)
	}
	if c.gp.has(reg) {
		return nil
	}
	c.f.spillIfUsed(reg)
	c.f.pinned = c.f.pinned.add(reg)
	c.gp = c.gp.add(reg)
	return nil
}

func (c *pluginARM64Context) ReserveVector(reg a64.Reg) error {
	if reg >= 32 || c.f.fpinnedLocalMask.has(reg) || c.f.fconstMask().has(reg) {
		return fmt.Errorf("arm64 plugin cannot reserve vector register %d", reg)
	}
	if c.vector.has(reg) {
		return nil
	}
	if user := c.f.s.node(c.f.fregUser[reg]); user != nil {
		c.f.spillF(user)
	}
	c.f.fpinned = c.f.fpinned.add(reg)
	c.vector = c.vector.add(reg)
	return nil
}

func (c *pluginARM64Context) Release(reg a64.Reg) {
	c.ReleaseGP(reg)
	c.ReleaseVector(reg)
}

func (c *pluginARM64Context) ReleaseGP(reg a64.Reg) {
	if c.outputSet && reg == c.output {
		return
	}
	if c.gp.has(reg) {
		c.gp = c.gp.remove(reg)
		c.f.pinned = c.f.pinned.remove(reg)
		c.f.release(reg)
	}
}

func (c *pluginARM64Context) ReleaseVector(reg a64.Reg) {
	for _, output := range c.customRegs {
		if reg == output {
			return
		}
	}
	if c.vector.has(reg) {
		c.vector = c.vector.remove(reg)
		c.f.fpinned = c.f.fpinned.remove(reg)
		c.f.releaseF(reg)
	}
}

func (*pluginARM64Context) MemoryBase() a64.Reg { return linMemReg }

func (c *pluginARM64Context) CheckedMemory(input int, offset uint32, size int) (a64.Reg, a64.Reg, int32, error) {
	slot, err := c.scalarInputSlot(input)
	if err != nil {
		return 0, 0, 0, err
	}
	if size <= 0 {
		return 0, 0, 0, fmt.Errorf("arm64 plugin memory access has invalid size %d", size)
	}
	c.f.pushValue(storage{kind: stSlot, typ: mtI32, aux: uint32(slot)})
	ea, owned, _, disp := c.f.memAddr(uint64(offset), size, true, 0, c.f.guardMode)
	if owned {
		c.f.pinned = c.f.pinned.add(ea)
		c.gp = c.gp.add(ea)
	}
	return linMemReg, ea, disp, nil
}

func (c *pluginARM64Context) OutputI32(reg a64.Reg) error {
	if c.customOutput != nil {
		return fmt.Errorf("arm64 plugin custom instruction cannot set an i32 output")
	}
	if !c.gp.has(reg) {
		return fmt.Errorf("arm64 plugin output register %d is not owned by the lowering", reg)
	}
	if c.outputSet && c.output != reg {
		return fmt.Errorf("arm64 plugin output already assigned")
	}
	c.output, c.outputSet = reg, true
	return nil
}

func (c *pluginARM64Context) OutputCustom(regs ...a64.Reg) error {
	if c.customOutput == nil {
		return fmt.Errorf("arm64 plugin instruction has no custom output")
	}
	want := int(c.customOutput.Size() / 16)
	if len(regs) != want {
		return fmt.Errorf("arm64 plugin custom output has %d register(s), want %d", len(regs), want)
	}
	if c.outputSet || len(c.customRegs) != 0 {
		return fmt.Errorf("arm64 plugin output already assigned")
	}
	seen := regMask(0)
	for _, reg := range regs {
		if !c.vector.has(reg) {
			return fmt.Errorf("arm64 plugin custom output register %d is not owned by the lowering (bundle %v)", reg, regs)
		}
		if seen.has(reg) {
			return fmt.Errorf("arm64 plugin custom output register %d is duplicated (bundle %v)", reg, regs)
		}
		seen = seen.add(reg)
	}
	c.customRegs = append([]Reg(nil), regs...)
	return nil
}

func (f *zT1Body) materializePluginCustom(e *elem) []Reg {
	cold := f.s.elemCold(e)
	if e.st.kind == stReg {
		return cold.vregs
	}
	if e.st.kind != stSlot || cold == nil || cold.custom == nil {
		panic("arm64: cannot materialize custom plugin value")
	}
	count := int(cold.custom.Size() / 16)
	regs := make([]Reg, count)
	var avoid regMask
	for i := 0; i < count; i++ {
		reg := f.allocFReg(avoid)
		avoid = avoid.add(reg)
		f.fpinned = f.fpinned.add(reg)
		regs[i] = reg
		f.a.LdrQ(reg, SP, f.spillOff(e.st.slotIndex()+i*2))
	}
	owner := f.s.id(e)
	for i := 0; i < count; i++ {
		f.fpinned = f.fpinned.remove(regs[i])
		f.fregUser[regs[i]] = owner
	}
	e.st.kind, e.st.typ, e.st.reg = stReg, mtCustom, regs[0]
	cold.vregs = regs
	return cold.vregs
}

func (c *pluginARM64Context) finish(resultWidth int32) {
	for r := Reg(0); r < 32; r++ {
		if c.gp.has(r) && (!c.outputSet || r != c.output) {
			c.ReleaseGP(r)
		}
		if c.vector.has(r) {
			c.ReleaseVector(r)
		}
	}
	if !c.outputSet {
		return
	}
	c.gp = c.gp.remove(c.output)
	c.f.pinned = c.f.pinned.remove(c.output)
	c.f.release(c.output)
	c.f.pushReg(c.output, mtI32)
	if resultWidth < 32 {
		mask := uint32((uint64(1) << uint(resultWidth)) - 1)
		if !c.f.a.AndImm32(c.output, c.output, mask) {
			tmp := c.f.allocReg(maskOf(c.output))
			c.f.a.MovImm64(tmp, uint64(mask))
			c.f.a.And32(c.output, c.output, tmp)
			c.f.release(tmp)
		}
	}
}

func (f *zT1Body) emitPluginARM64(lowering *plugincodegen.Lowering, inputWidths []int32, resultWidth int32, resultCount int, customInputs []coreplugins.CustomType, customOutput *coreplugins.CustomType) error {
	if len(customInputs) != 0 || customOutput != nil {
		return f.emitPluginARM64Custom(lowering, inputWidths, resultCount, customInputs, customOutput)
	}
	paramCount := len(inputWidths)
	types := f.currentLogicalTypes()
	if len(types) < paramCount {
		return fmt.Errorf("arm64 plugin lowering has %d stack argument(s), want %d", len(types), paramCount)
	}
	base := len(types) - paramCount
	f.flush()
	roots := f.rootsBottomToTop()
	ctx := &pluginARM64Context{f: f, paramSlots: make([]int, paramCount), paramWidth: inputWidths, output: regNone}
	for i := range ctx.paramSlots {
		e := f.s.node(roots[base+i])
		if e.elemKind() != ekValue || e.st.kind != stSlot || e.st.typ != mtI32 {
			return fmt.Errorf("arm64 plugin input %d is not a canonical i32 slot", i)
		}
		ctx.paramSlots[i] = e.st.slotIndex()
	}
	switch lowering.Compatibility {
	case plugincodegen.CompatibilityManaged:
		if err := lowering.Managed((*managedPluginARM64Context)(ctx)); err != nil {
			return err
		}
	case plugincodegen.CompatibilityFullAccess:
		if err := lowering.Emit(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported arm64 plugin compatibility mode %d", lowering.Compatibility)
	}
	if resultCount == 1 && !ctx.outputSet {
		return fmt.Errorf("arm64 plugin lowering did not set its i32 output")
	}
	if resultCount == 0 && ctx.outputSet {
		return fmt.Errorf("void arm64 plugin lowering set an output")
	}
	f.setDepthTypes(types[:base])
	ctx.finish(resultWidth)
	f.stats.call("custom-machine-code")
	return nil
}

func (f *zT1Body) emitPluginARM64Custom(lowering *plugincodegen.Lowering, inputWidths []int32, resultCount int, customInputs []coreplugins.CustomType, customOutput *coreplugins.CustomType) error {
	paramCount := len(inputWidths)
	if len(customInputs) != paramCount {
		return fmt.Errorf("arm64 plugin custom signature has %d inputs, want %d", len(customInputs), paramCount)
	}
	roots := f.rootsBottomToTop()
	if len(roots) < paramCount {
		return fmt.Errorf("arm64 plugin lowering has %d stack argument(s), want %d", len(roots), paramCount)
	}
	base := len(roots) - paramCount
	params := make([]*elem, paramCount)
	for i, id := range roots[base:] {
		params[i] = f.s.node(id)
	}
	ctx := &pluginARM64Context{
		f: f, paramSlots: make([]int, paramCount), paramWidth: inputWidths,
		paramElems: params, paramCustom: customInputs, customRead: make([]bool, paramCount),
		output: regNone, customOutput: customOutput,
	}
	for i, typ := range customInputs {
		e := ctx.paramElems[i]
		if !typ.IsZero() {
			cold := f.s.elemCold(e)
			if e.elemKind() != ekValue || e.st.typ != mtCustom || cold == nil || cold.custom == nil || !cold.custom.Equal(typ) {
				return fmt.Errorf("arm64 plugin custom input %d has incompatible custom type", i)
			}
			continue
		}
		if e.elemKind() != ekValue || e.st.typ != mtI32 {
			return fmt.Errorf("arm64 plugin input %d is not i32", i)
		}
		r := f.materialize(e)
		f.spill(e)
		f.release(r)
		ctx.paramSlots[i] = e.st.slotIndex()
	}
	switch lowering.Compatibility {
	case plugincodegen.CompatibilityManaged:
		if err := lowering.Managed((*managedPluginARM64Context)(ctx)); err != nil {
			return err
		}
	case plugincodegen.CompatibilityFullAccess:
		if err := lowering.Emit(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported arm64 plugin compatibility mode %d", lowering.Compatibility)
	}
	for i, typ := range customInputs {
		if !typ.IsZero() && !ctx.customRead[i] {
			return fmt.Errorf("arm64 plugin lowering did not consume custom input %d", i)
		}
	}
	if customOutput != nil {
		if resultCount != 1 || len(ctx.customRegs) == 0 {
			return fmt.Errorf("arm64 plugin lowering did not set its custom output")
		}
	} else if resultCount != 0 || len(ctx.customRegs) != 0 || ctx.outputSet {
		return fmt.Errorf("arm64 custom plugin lowering has an invalid physical output")
	}
	outputs := make(map[Reg]bool, len(ctx.customRegs))
	for _, reg := range ctx.customRegs {
		outputs[reg] = true
	}
	for reg := Reg(0); reg < 32; reg++ {
		if ctx.gp.has(reg) {
			ctx.ReleaseGP(reg)
		}
		if ctx.vector.has(reg) && !outputs[reg] {
			ctx.ReleaseVector(reg)
		}
	}
	for _, root := range ctx.paramElems {
		if root.st.typ == mtCustom {
			for _, reg := range f.s.elemCold(root).vregs {
				f.releaseF(reg)
			}
		}
		f.erase(root)
	}
	if customOutput != nil {
		e := f.pushValue(storage{kind: stReg, typ: mtCustom, reg: ctx.customRegs[0]})
		f.s.setElemCold(e, customOutput, append([]Reg(nil), ctx.customRegs...))
		owner := f.s.head.prev
		for _, reg := range ctx.customRegs {
			ctx.vector = ctx.vector.remove(reg)
			f.fpinned = f.fpinned.remove(reg)
			f.fregUser[reg] = owner
		}
	}
	f.stats.call("custom-machine-code-custom")
	return nil
}

// managedPluginARM64Context narrows the dynamic method set without allocating
// a second context object.
type managedPluginARM64Context pluginARM64Context

func (c *managedPluginARM64Context) full() *pluginARM64Context       { return (*pluginARM64Context)(c) }
func (c *managedPluginARM64Context) InputI32(i int) (a64.Reg, error) { return c.full().InputI32(i) }
func (c *managedPluginARM64Context) InputCustom(i int) ([]a64.Reg, error) {
	return c.full().InputCustom(i)
}
func (c *managedPluginARM64Context) Release(r a64.Reg)         { c.full().Release(r) }
func (c *managedPluginARM64Context) ReleaseGP(r a64.Reg)       { c.full().ReleaseGP(r) }
func (c *managedPluginARM64Context) ReleaseVector(r a64.Reg)   { c.full().ReleaseVector(r) }
func (c *managedPluginARM64Context) OutputI32(r a64.Reg) error { return c.full().OutputI32(r) }
func (c *managedPluginARM64Context) OutputCustom(regs ...a64.Reg) error {
	return c.full().OutputCustom(regs...)
}
