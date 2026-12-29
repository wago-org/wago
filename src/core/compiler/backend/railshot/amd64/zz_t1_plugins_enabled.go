// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !wago_runtime_no_plugins

package amd64

import (
	"fmt"

	plugincodegen "github.com/wago-org/wago/codegen/amd64"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	x86 "github.com/wago-org/wago/src/core/encoder/amd64"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

type pluginAMD64Context struct {
	featureError error
	f            *zT1Body
	paramSlots   []int
	paramWidth   []int32
	paramElems   []*elem
	paramCustom  []coreplugins.CustomType
	customRead   []bool
	gp, ymm      regMask
	output       Reg
	outputSet    bool
	customOutput *coreplugins.CustomType
	customRegs   []Reg
}

func pluginAMD64Lowering(instruction coreplugins.Instruction) *plugincodegen.Lowering {
	lowering, _ := instruction.Codegen.(*plugincodegen.Lowering)
	return lowering
}

func (c *pluginAMD64Context) Encoder() *x86.Asm { return c.f.a }

func (c *pluginAMD64Context) requireCPU(features shared.AMD64Features) error {
	if c.featureError != nil {
		return c.featureError
	}
	if !c.f.cpuHas(features) {
		c.featureError = fmt.Errorf("amd64: managed plugin operation requires unavailable CPU features %#x", features)
	}
	return c.featureError
}

func (c *pluginAMD64Context) scalarInputSlot(index int) (int, error) {
	if index < 0 || index >= len(c.paramSlots) {
		return 0, fmt.Errorf("amd64 plugin input %d out of range", index)
	}
	if index < len(c.paramCustom) && !c.paramCustom[index].IsZero() {
		return 0, fmt.Errorf("amd64 plugin input %d is custom", index)
	}
	return c.paramSlots[index], nil
}

func (c *pluginAMD64Context) InputI32(index int) (x86.Reg, error) {
	slot, err := c.scalarInputSlot(index)
	if err != nil {
		return 0, err
	}
	r := c.AllocGP()
	c.f.a.Load64(r, RSP, c.f.spillOff(slot))
	if width := c.paramWidth[index]; width < 32 {
		c.f.a.AluRI(4, r, int32((uint64(1)<<uint(width))-1), false)
	}
	return r, nil
}

func (c *pluginAMD64Context) InputCustom(index int) ([]x86.Reg, error) {
	if index < 0 || index >= len(c.paramElems) || index >= len(c.paramCustom) || c.paramCustom[index].IsZero() {
		return nil, fmt.Errorf("amd64 plugin custom input %d out of range", index)
	}
	e := c.paramElems[index]
	want := c.paramCustom[index]
	cold := c.f.s.elemCold(e)
	if !e.isValue() || e.st.typ != mtCustom || cold == nil || cold.custom == nil || !cold.custom.Equal(want) {
		return nil, fmt.Errorf("amd64 plugin custom input %d has incompatible custom type", index)
	}
	regs := c.f.materializePluginCustom(e)
	out := append([]Reg(nil), regs...)
	for _, reg := range out {
		c.f.fregUser[reg] = nil
		c.f.fpinned = c.f.fpinned.add(reg)
		c.ymm = c.ymm.add(reg)
	}
	cold.vregs = nil
	c.customRead[index] = true
	return out, nil
}

func exclusionMask(regs []x86.Reg) regMask {
	var m regMask
	for _, r := range regs {
		if r < 16 {
			m = m.add(r)
		}
	}
	return m
}

func (c *pluginAMD64Context) AllocGP(exclude ...x86.Reg) x86.Reg {
	r := c.f.allocReg(exclusionMask(exclude))
	c.f.pinned = c.f.pinned.add(r)
	c.gp = c.gp.add(r)
	return r
}

func (c *pluginAMD64Context) AllocYMM(exclude ...x86.Reg) x86.Reg {
	r := c.f.allocFReg(exclusionMask(exclude))
	c.f.fpinned = c.f.fpinned.add(r)
	c.ymm = c.ymm.add(r)
	return r
}

func (c *pluginAMD64Context) ConstYMMRepeated128(lo, hi uint64) x86.Reg {
	if c.requireCPU(shared.AMD64AVX|shared.AMD64AVX2) != nil {
		return 0
	}
	r := c.f.v128ConstReg(lo, hi)
	c.f.fpinned = c.f.fpinned.add(r)
	upper := c.f.v128ConstReg(lo, hi)
	c.f.a.YInsertI128(r, r, upper, 1)
	c.f.releaseF(upper)
	c.ymm = c.ymm.add(r)
	return r
}

func (c *pluginAMD64Context) LoadYMM(input int, offset uint32) (x86.Reg, error) {
	if err := c.requireCPU(shared.AMD64AVX); err != nil {
		return 0, err
	}
	base, index, disp, err := c.CheckedMemory(input, offset, 32)
	if err != nil {
		return 0, err
	}
	x := c.AllocYMM()
	c.f.a.YMovdquLoadIdx(x, base, index, disp)
	c.ReleaseGP(index)
	return x, nil
}

func (c *pluginAMD64Context) StoreYMM(input int, offset uint32, value x86.Reg) error {
	if err := c.requireCPU(shared.AMD64AVX); err != nil {
		return err
	}
	if !c.ymm.has(value) {
		return fmt.Errorf("amd64 plugin YMM register %d is not owned by the lowering", value)
	}
	base, index, disp, err := c.CheckedMemory(input, offset, 32)
	if err != nil {
		return err
	}
	c.f.a.YMovdquStoreIdx(base, index, value, disp)
	c.ReleaseGP(index)
	return nil
}

func (c *pluginAMD64Context) LoadZMM(input int, offset uint32) (x86.Reg, error) {
	if err := c.requireCPU(shared.AMD64AVX | shared.AMD64AVX2 | shared.AMD64AVX512); err != nil {
		return 0, err
	}
	base, index, disp, err := c.CheckedMemory(input, offset, 64)
	if err != nil {
		return 0, err
	}
	x := c.AllocYMM()
	c.f.a.ZMovdqu64LoadIdx(x, base, index, disp)
	c.ReleaseGP(index)
	return x, nil
}

func (c *pluginAMD64Context) StoreZMM(input int, offset uint32, value x86.Reg) error {
	if err := c.requireCPU(shared.AMD64AVX | shared.AMD64AVX2 | shared.AMD64AVX512); err != nil {
		return err
	}
	if !c.ymm.has(value) {
		return fmt.Errorf("amd64 plugin ZMM register %d is not owned by the lowering", value)
	}
	base, index, disp, err := c.CheckedMemory(input, offset, 64)
	if err != nil {
		return err
	}
	c.f.a.ZMovdqu64StoreIdx(base, index, value, disp)
	c.ReleaseGP(index)
	return nil
}

func (c *pluginAMD64Context) ReserveGP(reg x86.Reg) error {
	if reg >= 16 || reg == RBX || reg == RSP || reg == RBP || c.f.reserved.has(reg) || c.f.pinnedLocalMask.has(reg) {
		return fmt.Errorf("amd64 plugin cannot reserve GP register %d", reg)
	}
	if c.gp.has(reg) {
		return nil
	}
	c.f.spillIfUsed(reg)
	c.f.pinned = c.f.pinned.add(reg)
	c.gp = c.gp.add(reg)
	return nil
}

func (c *pluginAMD64Context) ReserveYMM(reg x86.Reg) error {
	if reg >= 16 || c.f.fpinnedLocalMask.has(reg) || c.f.fconstMask().has(reg) {
		return fmt.Errorf("amd64 plugin cannot reserve YMM register %d", reg)
	}
	if c.ymm.has(reg) {
		return nil
	}
	if user := c.f.fregUser[reg]; user != nil {
		c.f.spillF(user)
	}
	c.f.fpinned = c.f.fpinned.add(reg)
	c.ymm = c.ymm.add(reg)
	return nil
}

func (c *pluginAMD64Context) Release(reg x86.Reg) {
	c.ReleaseGP(reg)
	c.ReleaseVector(reg)
}

func (c *pluginAMD64Context) ReleaseGP(reg x86.Reg) {
	if c.outputSet && reg == c.output {
		return
	}
	if c.gp.has(reg) {
		c.gp = c.gp.remove(reg)
		c.f.pinned = c.f.pinned.remove(reg)
		c.f.release(reg)
	}
}

func (c *pluginAMD64Context) ReleaseVector(reg x86.Reg) {
	for _, output := range c.customRegs {
		if reg == output {
			return
		}
	}
	if c.ymm.has(reg) {
		c.ymm = c.ymm.remove(reg)
		c.f.fpinned = c.f.fpinned.remove(reg)
		c.f.releaseF(reg)
	}
}

func (*pluginAMD64Context) MemoryBase() x86.Reg { return RBX }

func (c *pluginAMD64Context) CheckedMemory(input int, offset uint32, size int) (x86.Reg, x86.Reg, int32, error) {
	slot, err := c.scalarInputSlot(input)
	if err != nil {
		return 0, 0, 0, err
	}
	if size <= 0 {
		return 0, 0, 0, fmt.Errorf("amd64 plugin memory access has invalid size %d", size)
	}
	c.f.pushValue(storage{kind: stSlot, typ: mtI32, aux: uint32(slot)})
	ea, owned, _, disp := c.f.memAddr(offset, size, true, 0)
	if owned {
		c.f.pinned = c.f.pinned.add(ea)
		c.gp = c.gp.add(ea)
	}
	return RBX, ea, disp, nil
}

func (c *pluginAMD64Context) OutputI32(reg x86.Reg) error {
	if c.customOutput != nil {
		return fmt.Errorf("amd64 plugin custom instruction cannot set an i32 output")
	}
	if !c.gp.has(reg) {
		return fmt.Errorf("amd64 plugin output register %d is not owned by the lowering", reg)
	}
	if c.outputSet && c.output != reg {
		return fmt.Errorf("amd64 plugin output already assigned")
	}
	c.output, c.outputSet = reg, true
	return nil
}

func (c *pluginAMD64Context) OutputCustom(regs ...x86.Reg) error {
	if c.customOutput == nil {
		return fmt.Errorf("amd64 plugin instruction has no custom output")
	}
	want := int((c.customOutput.Size() + 31) / 32)
	if len(regs) != want {
		return fmt.Errorf("amd64 plugin custom output has %d register(s), want %d", len(regs), want)
	}
	if c.outputSet || len(c.customRegs) != 0 {
		return fmt.Errorf("amd64 plugin output already assigned")
	}
	seen := regMask(0)
	for _, reg := range regs {
		if !c.ymm.has(reg) || seen.has(reg) {
			return fmt.Errorf("amd64 plugin custom output register %d is not uniquely owned by the lowering", reg)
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
		panic("amd64: cannot materialize custom plugin value")
	}
	count := int((cold.custom.Size() + 31) / 32)
	regs := make([]Reg, count)
	var avoid regMask
	for i := 0; i < count; i++ {
		reg := f.allocFReg(avoid)
		avoid = avoid.add(reg)
		f.fpinned = f.fpinned.add(reg)
		regs[i] = reg
		f.a.YMovdquLoadDisp(reg, RSP, f.spillOff(e.st.slotIndex()+i*4))
	}
	for i := 0; i < count; i++ {
		f.fpinned = f.fpinned.remove(regs[i])
		f.fregUser[regs[i]] = e
	}
	f.s.canonicalSlots = false
	f.s.forgetSpill(e)
	e.st.kind, e.st.typ, e.st.reg = stReg, mtCustom, regs[0]
	cold.vregs = regs
	return cold.vregs
}

func (c *pluginAMD64Context) finish(resultWidth int32) {
	for r := Reg(0); r < 16; r++ {
		if c.gp.has(r) && (!c.outputSet || r != c.output) {
			c.ReleaseGP(r)
		}
		if c.ymm.has(r) {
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
		c.f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64((uint64(1) << uint(resultWidth)) - 1)})
		c.f.pushBinOp(opAnd, mtI32)
	}
}

func (f *zT1Body) emitPluginAMD64(lowering *plugincodegen.Lowering, inputWidths []int32, resultWidth int32, resultCount int, customInputs []coreplugins.CustomType, customOutput *coreplugins.CustomType) error {
	// Check before invoking either emitter and record only lowerings that reach
	// code generation. Unused imports and unreachable calls impose no CPU tier.
	required, err := pluginAMD64Requirements(lowering.Features)
	if err != nil {
		return err
	}
	if !f.cpuHas(required) {
		return fmt.Errorf("amd64: plugin lowering requires unavailable CPU features %#x", required)
	}
	if len(customInputs) != 0 || customOutput != nil {
		if !f.cpuHas(shared.AMD64AVX) {
			return fmt.Errorf("amd64: custom vector plugin ABI requires AVX")
		}
		return f.emitPluginAMD64Custom(lowering, inputWidths, resultCount, customInputs, customOutput)
	}
	paramCount := len(inputWidths)
	types := f.currentLogicalTypes()
	if len(types) < paramCount {
		return fmt.Errorf("amd64 plugin lowering has %d stack argument(s), want %d", len(types), paramCount)
	}
	base := len(types) - paramCount
	f.flush()
	roots := f.rootsBottomToTop()
	ctx := &pluginAMD64Context{f: f, paramSlots: make([]int, paramCount), paramWidth: inputWidths, output: regNone}
	for i := range ctx.paramSlots {
		e := roots[base+i]
		if !e.isValue() || e.st.kind != stSlot || e.st.typ != mtI32 {
			return fmt.Errorf("amd64 plugin input %d is not a canonical i32 slot", i)
		}
		ctx.paramSlots[i] = e.st.slotIndex()
	}
	switch lowering.Compatibility {
	case plugincodegen.CompatibilityManaged:
		if err := lowering.Managed((*managedPluginAMD64Context)(ctx)); err != nil {
			return err
		}
	case plugincodegen.CompatibilityFullAccess:
		if err := lowering.Emit(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported amd64 plugin compatibility mode %d", lowering.Compatibility)
	}
	if ctx.featureError != nil {
		return ctx.featureError
	}
	if resultCount == 1 && !ctx.outputSet {
		return fmt.Errorf("amd64 plugin lowering did not set its i32 output")
	}
	if resultCount == 0 && ctx.outputSet {
		return fmt.Errorf("void amd64 plugin lowering set an output")
	}
	f.setDepthTypes(types[:base])
	ctx.finish(resultWidth)
	if lowering.Features&(plugincodegen.FeatureAVX|plugincodegen.FeatureAVX2|plugincodegen.FeatureAVX512|plugincodegen.FeatureFMA) != 0 {
		f.usesWide = true
	}
	f.stats.call("custom-machine-code")
	return nil
}

func (f *zT1Body) emitPluginAMD64Custom(lowering *plugincodegen.Lowering, inputWidths []int32, resultCount int, customInputs []coreplugins.CustomType, customOutput *coreplugins.CustomType) error {
	paramCount := len(inputWidths)
	if len(customInputs) != paramCount {
		return fmt.Errorf("amd64 plugin custom signature has %d inputs, want %d", len(customInputs), paramCount)
	}
	roots := append([]*elem(nil), f.rootsBottomToTop()...)
	if len(roots) < paramCount {
		return fmt.Errorf("amd64 plugin lowering has %d stack argument(s), want %d", len(roots), paramCount)
	}
	base := len(roots) - paramCount
	ctx := &pluginAMD64Context{
		f: f, paramSlots: make([]int, paramCount), paramWidth: inputWidths,
		paramElems: roots[base:], paramCustom: customInputs, customRead: make([]bool, paramCount),
		output: regNone, customOutput: customOutput,
	}
	for i, typ := range customInputs {
		e := ctx.paramElems[i]
		if !typ.IsZero() {
			cold := f.s.elemCold(e)
			if !e.isValue() || e.st.typ != mtCustom || cold == nil || cold.custom == nil || !cold.custom.Equal(typ) {
				return fmt.Errorf("amd64 plugin custom input %d has incompatible custom type", i)
			}
			continue
		}
		if !e.isValue() || e.st.typ != mtI32 {
			return fmt.Errorf("amd64 plugin input %d is not i32", i)
		}
		r := f.materialize(e)
		f.spill(e)
		f.release(r)
		ctx.paramSlots[i] = e.st.slotIndex()
	}
	switch lowering.Compatibility {
	case plugincodegen.CompatibilityManaged:
		if err := lowering.Managed((*managedPluginAMD64Context)(ctx)); err != nil {
			return err
		}
	case plugincodegen.CompatibilityFullAccess:
		if err := lowering.Emit(ctx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported amd64 plugin compatibility mode %d", lowering.Compatibility)
	}
	if ctx.featureError != nil {
		return ctx.featureError
	}
	for i, typ := range customInputs {
		if !typ.IsZero() && !ctx.customRead[i] {
			return fmt.Errorf("amd64 plugin lowering did not consume custom input %d", i)
		}
	}
	if customOutput != nil {
		if resultCount != 1 || len(ctx.customRegs) == 0 {
			return fmt.Errorf("amd64 plugin lowering did not set its custom output")
		}
	} else if resultCount != 0 || len(ctx.customRegs) != 0 || ctx.outputSet {
		return fmt.Errorf("amd64 custom plugin lowering has an invalid physical output")
	}
	outputs := make(map[Reg]bool, len(ctx.customRegs))
	for _, reg := range ctx.customRegs {
		outputs[reg] = true
	}
	for reg := Reg(0); reg < 16; reg++ {
		if ctx.gp.has(reg) {
			ctx.ReleaseGP(reg)
		}
		if ctx.ymm.has(reg) && !outputs[reg] {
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
		for _, reg := range ctx.customRegs {
			ctx.ymm = ctx.ymm.remove(reg)
			f.fpinned = f.fpinned.remove(reg)
			f.fregUser[reg] = e
		}
	}
	if lowering.Features&(plugincodegen.FeatureAVX|plugincodegen.FeatureAVX2|plugincodegen.FeatureAVX512|plugincodegen.FeatureFMA) != 0 {
		f.usesWide = true
	}
	f.stats.call("custom-machine-code-custom")
	return nil
}

func pluginAMD64Requirements(features plugincodegen.Features) (shared.AMD64Features, error) {
	const known = plugincodegen.FeatureAVX2 | plugincodegen.FeatureAVX512 |
		plugincodegen.FeatureSSSE3 | plugincodegen.FeatureSSE41 | plugincodegen.FeatureSSE42 |
		plugincodegen.FeatureAVX | plugincodegen.FeatureBMI1 | plugincodegen.FeatureBMI2 |
		plugincodegen.FeatureLZCNT | plugincodegen.FeaturePOPCNT | plugincodegen.FeatureFMA
	if features&^known != 0 {
		return 0, fmt.Errorf("unknown plugin CPU requirements %#x", features)
	}
	var required shared.AMD64Features
	if features&plugincodegen.FeatureSSSE3 != 0 {
		required |= shared.AMD64SSSE3
	}
	if features&plugincodegen.FeatureSSE41 != 0 {
		required |= shared.AMD64SSE41
	}
	if features&plugincodegen.FeatureSSE42 != 0 {
		required |= shared.AMD64SSE42
	}
	if features&plugincodegen.FeatureAVX != 0 {
		required |= shared.AMD64AVX
	}
	if features&plugincodegen.FeatureAVX2 != 0 {
		required |= shared.AMD64AVX | shared.AMD64AVX2
	}
	if features&plugincodegen.FeatureAVX512 != 0 {
		required |= shared.AMD64AVX | shared.AMD64AVX2 | shared.AMD64AVX512
	}
	if features&plugincodegen.FeatureBMI1 != 0 {
		required |= shared.AMD64BMI1
	}
	if features&plugincodegen.FeatureBMI2 != 0 {
		required |= shared.AMD64BMI2
	}
	if features&plugincodegen.FeatureLZCNT != 0 {
		required |= shared.AMD64LZCNT
	}
	if features&plugincodegen.FeaturePOPCNT != 0 {
		required |= shared.AMD64POPCNT
	}
	if features&plugincodegen.FeatureFMA != 0 {
		required |= shared.AMD64AVX | shared.AMD64FMA
	}
	return required, nil
}

// managedPluginAMD64Context has the same storage as pluginAMD64Context but a
// deliberately smaller dynamic method set. Pointer conversion adds no wrapper
// allocation while preventing managed callbacks from asserting the raw Context.
type managedPluginAMD64Context pluginAMD64Context

func (c *managedPluginAMD64Context) full() *pluginAMD64Context {
	return (*pluginAMD64Context)(c)
}
func (c *managedPluginAMD64Context) InputI32(i int) (x86.Reg, error) { return c.full().InputI32(i) }
func (c *managedPluginAMD64Context) InputCustom(i int) ([]x86.Reg, error) {
	return c.full().InputCustom(i)
}
func (c *managedPluginAMD64Context) Release(r x86.Reg)       { c.full().Release(r) }
func (c *managedPluginAMD64Context) ReleaseGP(r x86.Reg)     { c.full().ReleaseGP(r) }
func (c *managedPluginAMD64Context) ReleaseVector(r x86.Reg) { c.full().ReleaseVector(r) }
func (c *managedPluginAMD64Context) ConstYMMRepeated128(lo, hi uint64) x86.Reg {
	return c.full().ConstYMMRepeated128(lo, hi)
}
func (c *managedPluginAMD64Context) LoadYMM(i int, off uint32) (x86.Reg, error) {
	return c.full().LoadYMM(i, off)
}
func (c *managedPluginAMD64Context) StoreYMM(i int, off uint32, r x86.Reg) error {
	return c.full().StoreYMM(i, off, r)
}
func (c *managedPluginAMD64Context) LoadZMM(i int, off uint32) (x86.Reg, error) {
	return c.full().LoadZMM(i, off)
}
func (c *managedPluginAMD64Context) StoreZMM(i int, off uint32, r x86.Reg) error {
	return c.full().StoreZMM(i, off, r)
}
func (c *managedPluginAMD64Context) OutputI32(r x86.Reg) error { return c.full().OutputI32(r) }
func (c *managedPluginAMD64Context) OutputCustom(regs ...x86.Reg) error {
	return c.full().OutputCustom(regs...)
}
