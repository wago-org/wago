// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"runtime"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func (dm *directModule) populateCodeBodies() {
	for i := range dm.m.Tables {
		if i >= len(dm.direct.tableHasInit) || !dm.direct.tableHasInit[i] {
			continue
		}
		e := directExpr(dm.direct.tableInits[i])
		dm.m.Tables[i].Init = &e
	}
	for i := range dm.m.Globals {
		if i >= len(dm.direct.globalInits) {
			break
		}
		dm.m.Globals[i].Init = directExpr(dm.direct.globalInits[i])
	}
	for i := range dm.m.Elements {
		if i >= len(dm.direct.elements) {
			break
		}
		de := dm.direct.elements[i]
		if de.modeKind == ElemActive {
			dm.m.Elements[i].Mode.Offset = directExpr(de.offset)
		}
		switch de.kind {
		case ElemFuncs:
			dm.m.Elements[i].Kind.Funcs = de.funcs
		case ElemFuncExprs, ElemTypedExprs:
			dm.m.Elements[i].Kind.Exprs = make([]Expr, len(de.exprs))
			for j := range de.exprs {
				dm.m.Elements[i].Kind.Exprs[j] = directExpr(de.exprs[j])
			}
		}
	}
}

func directExpr(e directConstExpr) Expr {
	return Expr{BodyBytes: e.body}
}

func decodeDirectModuleInnerLimitsMode(data []byte, features ValidationFeatures, limits DecodeLimits, deferCodeBodies bool, storage *CompilerDecodeScratch, customPayloads customPayloadMode, compactData bool) (*directModule, error) {
	// Keep the top-level cursor in this frame. TinyGo's conservative collector
	// can otherwise lose the heap-allocated reader while its backing slice is
	// still being consumed across allocation-heavy section decoding.
	var budget decodeBudget
	initDecodeBudget(&budget, limits)
	r := reader{budget: &budget}
	r.reset(data)
	magic, err := r.bytes(4)
	if err != nil {
		return nil, err
	}
	if string(magic) != "\x00asm" {
		return nil, &DecodeError{Code: ErrBadMagic, Offset: 0}
	}
	ver, err := r.le32()
	if err != nil {
		return nil, err
	}
	if ver != 1 {
		return nil, &DecodeError{Code: ErrBadVersion, Offset: 4}
	}
	dm := &directModule{}
	var lastOrder uint8
	var seen uint16 // standard section IDs are the dense range 1..13
	sub := reader{budget: r.budget}
	for r.has() {
		id, err := r.byte()
		if err != nil {
			return nil, err
		}
		size, err := r.u32()
		if err != nil {
			return nil, err
		}
		start := r.off()
		payload, err := r.bytes(int(size))
		if err != nil {
			return nil, err
		}
		end := r.off()
		if id != secCustom {
			ord, ok := lookupSectionOrder(id)
			if !ok {
				return nil, &DecodeError{Code: ErrInvalidSection, Offset: start - 1, SectionID: id, SectionStart: start, SectionEnd: end}
			}
			if ord < lastOrder {
				return nil, &DecodeError{Code: ErrSectionOrder, Offset: start - 1, SectionID: id, SectionStart: start, SectionEnd: end}
			}
			bit := uint16(1) << id
			if seen&bit != 0 {
				return nil, &DecodeError{Code: ErrDuplicateSection, Offset: start - 1, SectionID: id, SectionStart: start, SectionEnd: end}
			}
			seen |= bit
			lastOrder = ord
		}
		sub.reset(payload)
		switch id {
		case secCustom:
			err = dm.decodeDirectCustomSection(&sub, customPayloads)
		case secTable:
			err = decodeDirectTableSection(dm, &sub)
		case secGlobal:
			err = decodeDirectGlobalSection(dm, &sub)
		case secElement:
			err = decodeDirectElementSection(dm, &sub)
		case secCode:
			if deferCodeBodies {
				var reuse []Func
				if storage != nil {
					reuse = storage.code
				}
				dm.m.Code, err = decodePendingCodeSection(&sub, reuse)
				if err == nil && storage != nil {
					storage.code = dm.m.Code
				}
			} else {
				dm.m.Code, dm.usesDataCountInstr, err = decodeDirectCodeSectionWithModule(&sub, &dm.m, features.MultiMemory)
			}
			dm.seenCode = true
		case secData:
			err = decodeDirectDataSectionInto(dm, &sub, storage, compactData)
		default:
			err = decodeSection(&dm.m, &sub, id)
		}
		if err != nil {
			if de, ok := err.(*DecodeError); ok {
				de.SectionID = id
				de.SectionStart = start
				de.SectionEnd = end
				de.Offset += start
				return nil, de
			}
			return nil, err
		}
		if sub.has() {
			return nil, &DecodeError{Code: ErrSectionSizeMismatch, Offset: start + sub.off(), SectionID: id, SectionStart: start, SectionEnd: end}
		}
	}
	if len(dm.m.FuncTypes) != len(dm.m.Code) {
		return nil, &DecodeError{Code: ErrInvalidModule, Offset: len(data)}
	}
	if dm.m.DataCount != nil && uint64(*dm.m.DataCount) != uint64(dm.m.NumDataSegments()) {
		return nil, &DecodeError{Code: ErrInvalidModule, Offset: len(data)}
	}
	if dm.m.DataCount == nil && dm.usesDataCountInstr {
		return nil, &DecodeError{Code: ErrInvalidModule, Offset: len(data)}
	}
	return dm, nil
}

func decodeDirectGlobalSection(dm *directModule, r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	if err := reserveDecodedSlice[Global](r, n); err != nil {
		return err
	}
	capHint := boundedVecCap(n, r.left())
	dm.m.Globals = make([]Global, 0, capHint)
	dm.direct.globalInits = make([]directConstExpr, 0, capHint)
	for i := uint32(0); i < n; i++ {
		gt, err := decodeGlobalType(r)
		if err != nil {
			return err
		}
		init, err := readDirectConstExprBytes(r)
		if err != nil {
			return err
		}
		dm.m.Globals = append(dm.m.Globals, Global{Type: gt})
		dm.direct.globalInits = append(dm.direct.globalInits, init)
	}
	return nil
}

func readDirectConstExprBytes(r *reader) (directConstExpr, error) {
	start := r.off()
	depth := 0
	for {
		if !r.has() {
			return directConstExpr{}, &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
		}
		op, err := skipExprOp(r)
		if err != nil {
			return directConstExpr{}, err
		}
		switch op {
		case directBlock, directLoop, directIf, directTryTable:
			depth++
			if depth > maxInstructionNestingDepth {
				return directConstExpr{}, &DecodeError{Code: ErrInstructionNestingLimitExceeded, Offset: r.off()}
			}
		case directEnd:
			if depth == 0 {
				return directConstExpr{body: r.data[start:r.off()]}, nil
			}
			depth--
		}
	}
}

// simpleNumericConstExpr recognizes complete, valid scalar constant programs.
// Anything else follows the authoritative general validator, including all
// malformed encodings and expressions with additional instructions.
func simpleNumericConstExpr(body []byte) (ValType, bool) {
	if len(body) < 3 {
		return ValType{}, false
	}
	r := reader{data: body, pos: 1}
	var typ ValType
	var err error
	switch body[0] {
	case 0x41:
		typ = I32
		_, err = r.i32()
	case 0x42:
		typ = I64
		_, err = r.i64()
	case 0x43:
		typ = F32
		_, err = r.bytes(4)
	case 0x44:
		typ = F64
		_, err = r.bytes(8)
	default:
		return ValType{}, false
	}
	return typ, err == nil && r.left() == 1 && body[r.pos] == 0x0b
}

func (v *moduleValidator) validateConstExprDirectWithGlobalLimit(e directConstExpr, want ValType, globalLimit int) error {
	if typ, ok := simpleNumericConstExpr(e.body); ok && typ == want {
		return nil
	}
	fv := v.constFV
	if fv == nil {
		fv = &funcValidator{moduleValidator: v, funcIndex: -1, constOnly: true}
		v.constFV = fv
	}
	fv.constGlobalLimit = globalLimit
	fv.resetStacks()
	fv.constResult[0] = want
	fv.pushCtrl(ctrlFunc, nil, fv.constResult[:])
	fv.rd.reset(e.body)
	r := &fv.rd
	if v.constDirectOp == nil {
		v.constDirectOp = new(directOp)
	}
	op := v.constDirectOp
	for {
		if len(fv.ctrls) == 0 {
			if r.has() {
				return &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
			}
			return nil
		}
		if err := fv.decodeDirectOp(r, fixedMemargWidths(false), false, op); err != nil {
			return err
		}
		if op.kind != directInstr && op.kind != directEnd {
			return fv.verr(ErrConstExprRequired, "structured instruction")
		}
		if err := fv.stepDirectOp(op); err != nil {
			return err
		}
	}
}

func (v *funcValidator) validateFuncDirect(body directCodeBody, ft *CompType, widths memargWidths, multiMemory bool, segmentCounts *validationSegmentCounts, op *directOp, scratch *scalarRunScratch) error {
	widths.multiMemory = multiMemory
	v.localParams = ft.Params
	v.localRuns = body.locals.Runs
	var overflow bool
	v.localCount, overflow = LocalCount(ft.Params, body.locals.Runs)
	if overflow {
		return v.verr(ErrInvalidLimitRange, "local count overflow")
	}
	if v.localCount > uint64(v.limits.MaxFunctionLocals) {
		return v.verr(ErrInvalidLimitRange, "parameter and local count exceeds configured limit")
	}
	v.prepareLocalLookup()
	facts := v.analysisFacts()
	if facts != nil {
		for _, p := range ft.Params {
			if p.Kind() == ValVec {
				facts.Flags |= ValidatedFuncUsesSIMD
			}
		}
		for _, res := range ft.Results {
			if res.Kind() == ValVec {
				facts.Flags |= ValidatedFuncUsesSIMD
			}
		}
	}
	for _, run := range body.locals.Runs {
		if eff := scalarLocalEffect(run.Type); eff != effectNone {
			if eff == effectV128 && facts != nil {
				facts.Flags |= ValidatedFuncUsesSIMD
			}
			continue
		}
		if err := v.validateValType(run.Type); err != nil {
			return err
		}
		if facts != nil && run.Type.Kind() == ValRef {
			facts.Flags |= ValidatedFuncNeedsDetailedRequirements
		}
	}
	v.resetLocalInitialization()
	v.pushCtrl(ctrlFunc, nil, ft.Results)
	v.rd.reset(body.body)
	r := &v.rd
	var scalarLocals []effectValue
	var address effectValue
	if scratch != nil && len(body.body) >= 8 {
		localLimit := uint64(len(scratch.localBuf))
		scalarLocals = v.scalarRunLocals(scratch.localBuf[:min(localLimit, v.localCount)])
		address = scratch.addrEff
	}
	if facts != nil {
		for {
			if len(v.ctrls) == 0 {
				if r.has() {
					return &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
				}
				return nil
			}
			// Immediate-free scalar operations need neither a decoded instruction
			// payload nor the general control/memory dispatcher.
			if scalarLocals != nil {
				v.stepScalarRunWithBuf(r, scalarLocals, address, facts, &scratch.sbuf)
				if len(v.ctrls) == 0 {
					continue
				}
			}
			if r.pos < len(r.data) {
				opcode := r.data[r.pos]
				if opcode >= 0x20 && opcode <= 0x24 || opcode >= 0x41 && opcode <= 0x44 {
					r.pos++
					if _, err := v.stepDirectScalarImmediate(r, opcode); err != nil {
						return err
					}
					if opcode == 0x23 || opcode == 0x24 {
						facts.Flags |= ValidatedFuncTouchesGlobal
					}
					continue
				}
				if opcode >= 0x28 && opcode <= 0x3e {
					r.pos++
					kind := memOpcodeKind[opcode]
					arg, err := decodeMemArgWithWidths(r, widths)
					if err != nil {
						return err
					}
					if err = v.stepDirectMemory(kind, arg); err != nil {
						return err
					}
					facts.observe(kind)
					continue
				}
				if opcode >= 0x45 && opcode <= lastDirectNumericOpcode {
					r.pos++
					kind := immediateFreeOpcode(opcode)
					if err := v.stepDirectNumeric(kind); err != nil {
						return err
					}
					facts.observe(kind)
					continue
				}
				if opcode == 0x05 || opcode >= 0x0b && opcode <= 0x0d {
					r.pos++
					kind, err := v.stepDirectControlImmediate(r, opcode)
					if err != nil {
						return err
					}
					if kind != InstrInvalid {
						facts.observe(kind)
					}
					continue
				}
				if opcode == 0x10 || buildfeatures.TailCall != 0 && opcode == 0x12 {
					r.pos++
					kind, err := v.stepDirectCallImmediate(r, opcode)
					if err != nil {
						return err
					}
					facts.observe(kind)
					continue
				}
			}
			if err := v.decodeDirectOp(r, widths, multiMemory, op); err != nil {
				return err
			}
			if err := v.stepDirectOp(op); err != nil {
				return err
			}
			if op.kind == directInstr {
				v.observeValidatedInstruction(facts, &op.instr, segmentCounts)
			} else {
				v.observeStructuredDirect(facts, op)
			}
		}
	}
	for {
		if len(v.ctrls) == 0 {
			if r.has() {
				return &DecodeError{Code: ErrSectionSizeMismatch, Offset: r.off()}
			}
			return nil
		}
		if scalarLocals != nil {
			v.stepScalarRunWithBuf(r, scalarLocals, address, facts, &scratch.sbuf)
			if len(v.ctrls) == 0 {
				continue
			}
		}
		if r.pos < len(r.data) {
			opcode := r.data[r.pos]
			if opcode >= 0x20 && opcode <= 0x24 || opcode >= 0x41 && opcode <= 0x44 {
				r.pos++
				if _, err := v.stepDirectScalarImmediate(r, opcode); err != nil {
					return err
				}
				continue
			}
			if opcode >= 0x28 && opcode <= 0x3e {
				r.pos++
				arg, err := decodeMemArgWithWidths(r, widths)
				if err != nil {
					return err
				}
				if err = v.stepDirectMemory(memOpcodeKind[opcode], arg); err != nil {
					return err
				}
				continue
			}
			if opcode >= 0x45 && opcode <= lastDirectNumericOpcode {
				r.pos++
				if err := v.stepDirectNumeric(immediateFreeOpcode(opcode)); err != nil {
					return err
				}
				continue
			}
			if opcode == 0x05 || opcode >= 0x0b && opcode <= 0x0d {
				r.pos++
				if _, err := v.stepDirectControlImmediate(r, opcode); err != nil {
					return err
				}
				continue
			}
			if opcode == 0x10 || buildfeatures.TailCall != 0 && opcode == 0x12 {
				r.pos++
				if _, err := v.stepDirectCallImmediate(r, opcode); err != nil {
					return err
				}
				continue
			}
		}
		if err := v.decodeDirectOp(r, widths, multiMemory, op); err != nil {
			return err
		}
		if err := v.stepDirectOp(op); err != nil {
			return err
		}
	}
}

func (v *funcValidator) decodeDirectOp(r *reader, widths memargWidths, multiMemory bool, out *directOp) error {
	widths.multiMemory = multiMemory
	op, err := r.byte()
	if err != nil {
		*out = directOp{}
		return err
	}
	if feature := disabledOpcodeFeature(op); feature != "" {
		*out = directOp{}
		return disabledInstruction(feature, r.off()-1)
	}
	if spec := opcodeTable[op]; spec != 0 {
		kind := spec.kind()
		var in Instruction
		var err error
		switch spec.shape() {
		case oneIndexOpcode:
			in, err = indexInst(r, kind)
		case twoIndexOpcode:
			in, err = twoIndexInst(r, kind)
		default:
			in.Kind = kind
		}
		*out = directOp{kind: directInstr, instr: in}
		return err
	}
	switch op {
	case 0x02, 0x03, 0x04:
		bt, err := decodeBlockType(r)
		if err != nil {
			*out = directOp{}
			return err
		}
		k := directBlock
		if op == 0x03 {
			k = directLoop
		} else if op == 0x04 {
			k = directIf
		}
		*out = directOp{kind: k, blockType: bt}
		return nil
	case 0x05:
		*out = directOp{kind: directElse}
		return nil
	case 0x0b:
		*out = directOp{kind: directEnd}
		return nil
	case 0x0e:
		labels, err := v.readDirectBranchLabels(r)
		if err != nil {
			*out = directOp{}
			return err
		}
		def, err := r.u32()
		v.opExt = instrExt{Indices: labels}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrBrTable, Index: def, ext: &v.opExt}}
		return err
	case 0x1c:
		vts, err := decodeResultType(r)
		v.opExt = instrExt{ValTypes: vts}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrSelect, ext: &v.opExt}}
		return err
	case 0x1f:
		if buildfeatures.ExceptionHandling == 0 {
			*out = directOp{}
			return disabledInstruction("exception-handling", r.off()-1)
		}
		bt, catches, err := decodeTryTableHeader(r)
		if err != nil {
			*out = directOp{}
			return err
		}
		*out = directOp{kind: directTryTable, blockType: bt, catches: catches}
		return nil
	case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
		ma, err := decodeMemArgWithWidths(r, widths)
		v.opExt = instrExt{MemArg: ma}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: memOpcodeKind[op], ext: &v.opExt}}
		return err
	case 0x3f, 0x40:
		in, err := decodeMemorySizeGrow(r, op, multiMemory)
		*out = directOp{kind: directInstr, instr: in}
		return err
	case 0x41:
		x, err := r.i32()
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrI32Const, I32: x}}
		return err
	case 0x42:
		x, err := r.i64()
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrI64Const, I64: x}}
		return err
	case 0x43:
		x, err := r.le32()
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrF32Const, F32Bits: x}}
		return err
	case 0x44:
		x, err := r.le64()
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrF64Const, F64Bits: x}}
		return err
	case 0xd0:
		if !buildfeatures.ReferenceSignatures {
			*out = directOp{}
			return disabledInstruction("reference-types", r.off()-1)
		}
		rt, err := decodeRefTypeForNull(r)
		v.opExt = instrExt{RefType: rt}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrRefNull, ext: &v.opExt}}
		return err
	case 0xd3:
		if buildfeatures.GC == 0 {
			*out = directOp{}
			return disabledInstruction("gc", r.off()-1)
		}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrRefEq}}
		return nil
	case 0xd4:
		if buildfeatures.TypedFunctionReferences == 0 {
			*out = directOp{}
			return disabledInstruction("typed-function-references", r.off()-1)
		}
		*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrRefAsNonNull}}
		return nil
	case 0xe0, 0xe1, 0xe2, 0xe3, 0xe4, 0xe5, 0xe6:
		if buildfeatures.StackSwitching == 0 {
			*out = directOp{}
			return disabledInstruction("stack-switching", r.off()-1)
		}
		switch op {
		case 0xe0:
			idx, err := r.u32()
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrContNew, Index: idx}}
			return err
		case 0xe1:
			a, err := r.u32()
			if err != nil {
				return err
			}
			b, err := r.u32()
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrContBind, Index: a, Index2: b}}
			return err
		case 0xe2:
			idx, err := r.u32()
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrSuspend, Index: idx}}
			return err
		case 0xe3:
			ct, err := r.u32()
			if err != nil {
				return err
			}
			clauses, err := decodeOnClausesAsCatches(r)
			v.opExt = instrExt{Catches: clauses}
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrResume, Index: ct, ext: &v.opExt}}
			return err
		case 0xe4:
			ct, err := r.u32()
			if err != nil {
				return err
			}
			tag, err := r.u32()
			if err != nil {
				return err
			}
			clauses, err := decodeOnClausesAsCatches(r)
			v.opExt = instrExt{Catches: clauses}
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrResumeThrow, Index: ct, Index2: tag, ext: &v.opExt}}
			return err
		case 0xe5:
			ct, err := r.u32()
			if err != nil {
				return err
			}
			clauses, err := decodeOnClausesAsCatches(r)
			v.opExt = instrExt{Catches: clauses}
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrResumeThrowRef, Index: ct, ext: &v.opExt}}
			return err
		case 0xe6:
			ct, err := r.u32()
			if err != nil {
				return err
			}
			tag, err := r.u32()
			*out = directOp{kind: directInstr, instr: Instruction{Kind: InstrSwitch, Index: ct, Index2: tag}}
			return err
		}
		return nil
	case 0xfb:
		if buildfeatures.GC == 0 {
			return disabledInstruction("gc", r.off()-1)
		}
		in, err := decodeFBInto(r, &v.opExt)
		*out = directOp{kind: directInstr, instr: in}
		return err
	case 0xfc:
		in, err := decodeFCWithMultiMemory(r, multiMemory)
		*out = directOp{kind: directInstr, instr: in}
		return err
	case 0xfd:
		if buildfeatures.SIMD == 0 {
			return disabledInstruction("simd", r.off()-1)
		}
		in, err := decodeFDWithMemargWidthsInto(r, widths, &v.opExt)
		*out = directOp{kind: directInstr, instr: in}
		return err
	case 0xfe:
		if buildfeatures.Threads == 0 {
			return disabledInstruction("threads", r.off()-1)
		}
		in, err := decodeFEWithMemargWidths(r, widths)
		*out = directOp{kind: directInstr, instr: in}
		return err
	default:
		*out = directOp{}
		return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
	}
}

// stepDirectOp validates one decoded direct op. op is taken by pointer: directOp
// embeds a ~56-byte Instruction, so a value parameter here is a per-opcode
// duffcopy on the validator's hot path.
func (v *funcValidator) stepDirectOp(op *directOp) error {
	switch op.kind {
	case directInstr:
		return v.step(&op.instr)
	case directBlock:
		ins, outs, err := v.blockSig(op.blockType)
		if err != nil {
			return err
		}
		return v.directPushCtrl(ctrlBlock, ins, outs)
	case directLoop:
		ins, outs, err := v.blockSig(op.blockType)
		if err != nil {
			return err
		}
		return v.directPushCtrl(ctrlLoop, ins, outs)
	case directIf:
		return v.directStartIf(op.blockType)
	case directTryTable:
		if buildfeatures.ExceptionHandling == 0 {
			return v.verr(ErrUnsupportedFeature, "exception-handling is disabled in this build")
		}
		return v.directStartTryTable(op.blockType, op.catches)
	case directElse:
		return v.directElse()
	case directEnd:
		return v.directEnd()
	default:
		return v.verr(ErrUnsupportedValidationOpcode, "direct")
	}
}

func (v *funcValidator) directEnd() error {
	if len(v.ctrls) == 0 {
		return &DecodeError{Code: ErrInvalidInstruction}
	}
	f := *v.top()
	if _, err := v.popCtrl(); err != nil {
		return err
	}
	if f.kind == ctrlIf {
		if f.ifSeenElse {
			if len(v.vals) != f.ifThenHeight {
				return v.verr(ErrTypeMismatch, "if branch heights")
			}
		} else if !v.matchValTypes(f.in, f.out) {
			return v.verr(ErrTypeMismatch, "if without else")
		}
	}
	return nil
}

// stepDirectScalarImmediate consumes scalar immediates directly into validation
// state. Values of constants are irrelevant to typing, but their complete LEB
// or fixed-width encodings are still checked before pushing the result type.
func (v *funcValidator) stepDirectScalarImmediate(r *reader, opcode byte) (InstrKind, error) {
	var kind InstrKind
	var typ ValType
	var err error
	switch opcode {
	case 0x20, 0x21, 0x22:
		switch opcode {
		case 0x20:
			kind = InstrLocalGet
		case 0x21:
			kind = InstrLocalSet
		case 0x22:
			kind = InstrLocalTee
		}
		if r.pos < len(r.data) {
			index := r.data[r.pos]
			if index < 0x80 {
				r.pos++
				return kind, v.stepLocalIndex(kind, uint32(index))
			}
		}
		index, e := r.leb(false, 32)
		if e != nil {
			return kind, e
		}
		return kind, v.stepLocalIndex(kind, uint32(index))
	case 0x23, 0x24:
		kind = InstrGlobalGet
		if opcode == 0x24 {
			kind = InstrGlobalSet
		}
		index, e := r.u32()
		if e != nil {
			return kind, e
		}
		if err = v.step(&Instruction{Kind: kind, Index: index}); err != nil {
			return kind, err
		}
		if facts := v.analysisFacts(); facts != nil {
			if gt, _, ok := v.globalProperties(index); ok && gt.Kind() == ValVec {
				facts.Flags |= ValidatedFuncUsesSIMD
			}
		}
		return kind, nil
	case 0x41, 0x42:
		kind, typ = InstrI32Const, I32
		width := uint32(32)
		if opcode == 0x42 {
			kind, typ = InstrI64Const, I64
			width = 64
		}
		// The validator needs the type, so one-byte constants need no
		// decoded or sign-extended value.
		if r.pos < len(r.data) && r.data[r.pos] < 0x80 {
			r.pos++
		} else {
			_, err = r.leb(true, width)
		}
	case 0x43:
		kind, typ = InstrF32Const, F32
		_, err = r.le32()
	case 0x44:
		kind, typ = InstrF64Const, F64
		_, err = r.le64()
	}
	if err == nil {
		v.push(typ)
	}
	return kind, err
}

// Reset severs references to the previous input and drops unusual capacities.
func (s *CompilerDecodeScratch) Reset() {
	remaining := 64 << 10
	s.code = retainDecodeDescriptors(s.code, &remaining)
	s.data = retainDecodeDescriptors(s.data, &remaining)
	if cap(s.compactData) > remaining/int(unsafe.Sizeof(compactDataRecord{})) {
		s.compactData = nil
	} else {
		s.compactData = s.compactData[:0]
	}
}

func retainDecodeDescriptors[T Func | Data](values []T, remaining *int) []T {
	var record T
	width := int(unsafe.Sizeof(record))
	if cap(values) > *remaining/width {
		return nil
	}
	*remaining -= cap(values) * width
	clear(values[:cap(values)])
	return values[:0]
}

// DecodeForCompilation is the private compiler path. Large data sections use
// compact byte-backed records until the frontend publishes owned metadata.
func (s *CompilerDecodeScratch) DecodeForCompilation(data []byte, features ValidationFeatures) (*Module, error) {
	return s.decodeForValidationMode(data, features, borrowCustomPayloads, true)
}

func (s *CompilerDecodeScratch) decodeForValidationMode(data []byte, features ValidationFeatures, customPayloads customPayloadMode, compactData bool) (*Module, error) {
	dm, err := decodeDirectModuleInnerLimitsMode(data, features, DecodeLimits{}, true, s, customPayloads, compactData)
	runtime.KeepAlive(data)
	if err != nil {
		return nil, err
	}
	dm.populateCodeBodies()
	if len(dm.m.BranchHints) != 0 {
		if err = validateBranchHints(&dm.m); err != nil {
			return nil, err
		}
	}
	return &dm.m, nil
}

func (s *compilerLocalRuns) decode(r *reader) (Locals, error) {
	count, err := r.u32()
	if err != nil {
		return Locals{}, err
	}
	if err = reserveDecodedSlice[LocalRun](r, count); err != nil {
		return Locals{}, err
	}
	capacity := boundedVecCap(count, r.left())
	var runs []LocalRun
	packed := capacity != 0 && capacity <= s.hint && uint32(capacity) == count
	if packed {
		if capacity > len(s.free) {
			s.free = make([]LocalRun, s.hint)
		}
		runs = s.free[:0:capacity]
	} else {
		runs = make([]LocalRun, 0, capacity)
	}
	var total uint64
	for i := uint32(0); i < count; i++ {
		run, err := decodeLocalRun(r, &total)
		if err != nil {
			return Locals{}, err
		}
		if n := len(runs); n != 0 && runs[n-1].Type == run.Type {
			runs[n-1].Count += run.Count // The complete count was checked during decoding.
		} else {
			runs = append(runs, run)
		}
	}
	if packed {
		s.free = s.free[len(runs):]
		runs = runs[:len(runs):len(runs)]
	}
	return Locals{Runs: runs}, nil
}

func decodePendingCodeSection(r *reader, reuse []Func) ([]Func, error) {
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	if err = reserveDecodedSlice[Func](r, count); err != nil {
		return nil, err
	}
	// Every valid body needs a size byte, a local-vector byte and an end.
	// The metadata budget above bounds the full vector allocation. Reserve it
	// once when the byte count can hold it, avoiding old growth buffers for
	// large modules; retain the conservative path for impossible counts.
	capacity := boundedVecCap(count, r.left())
	if uint64(count) <= uint64(r.left()/3) {
		capacity = int(count)
	}
	out := reuse[:0]
	if out == nil || cap(out) < capacity {
		out = make([]Func, 0, capacity)
	}
	// Keep the same decode-budget reservation as the syntax-only path, even
	// though the validation control stack replaces its structural scratch.
	if err = r.reserve(uint64(min(r.left(), maxInstructionNestingDepth)), 32); err != nil {
		return nil, err
	}
	// TinyGo's collector walks back to the head of the allocation for each
	// interior pointer. Pack small bodies into bounded allocations to avoid
	// these walks through an entire module with many functions.
	const bodyChunkSize = 16 << 10
	packBodies := runtime.Compiler == "tinygo" && count >= 64 && r.left() >= 4*bodyChunkSize
	var bodyChunk []byte
	sub := reader{budget: r.budget}
	localRuns := compilerLocalRuns{hint: min(max(capacity*2, 16), 4096)}
	data := r.data
	nData := len(data)
	localRunWidth := uint64(unsafe.Sizeof(LocalRun{}))
	for i := uint32(0); i < count; i++ {
		var size int
		pos := r.pos
		if pos < nData {
			b0 := data[pos]
			if b0 < 0x80 {
				size = int(b0)
				r.pos = pos + 1
			} else if pos+1 < nData && data[pos+1] < 0x80 {
				size = int(b0&0x7f) | int(data[pos+1])<<7
				r.pos = pos + 2
			} else {
				u, err := r.u32()
				if err != nil {
					return nil, err
				}
				size = int(u)
			}
		} else {
			u, err := r.u32()
			if err != nil {
				return nil, err
			}
			size = int(u)
		}
		if size < 0 || size > nData-r.pos {
			_, err := r.bytes(size)
			return nil, err
		}
		start := r.pos
		body := data[start : start+size]
		r.pos = start + size

		// Fast path: 0 local runs (body[0] == 0) or small 1-byte scalar runs.
		var locals Locals
		var declarations int
		var expression []byte
		if size >= 2 && body[0] == 0 {
			declarations = 1
			expression = body[1:]
		} else if size >= 4 && body[0] > 0 && body[0] <= 8 && int(body[0])*2+1 < size &&
			r.budget != nil && uint64(body[0])*localRunWidth <= r.budget.remaining {
			nRuns := int(body[0])
			fastOK := true
			for k := 0; k < nRuns; k++ {
				if body[1+2*k] >= 0x80 {
					fastOK = false
					break
				}
				vt := body[2+2*k]
				if vt < 0x7c || vt > 0x7f {
					fastOK = false
					break
				}
			}
			if fastOK {
				r.budget.remaining -= uint64(nRuns) * localRunWidth
				if nRuns > len(localRuns.free) {
					localRuns.free = make([]LocalRun, max(localRuns.hint, nRuns))
				}
				runs := localRuns.free[:0:nRuns]
				for k := 0; k < nRuns; k++ {
					cnt := uint32(body[1+2*k])
					var vt ValType
					switch body[2+2*k] {
					case 0x7f:
						vt = I32
					case 0x7e:
						vt = I64
					case 0x7d:
						vt = F32
					case 0x7c:
						vt = F64
					}
					if n := len(runs); n != 0 && runs[n-1].Type == vt {
						runs[n-1].Count += cnt
					} else {
						runs = append(runs, LocalRun{Count: cnt, Type: vt})
					}
				}
				localRuns.free = localRuns.free[len(runs):]
				locals = Locals{Runs: runs[:len(runs):len(runs)]}
				declarations = 1 + 2*nRuns
				expression = body[declarations:]
			} else {
				sub.reset(body)
				var err error
				locals, err = localRuns.decode(&sub)
				if err != nil {
					return nil, rebaseDecodeError(err, start)
				}
				declarations = sub.off()
				if !sub.has() {
					return nil, &DecodeError{Code: ErrSectionSizeMismatch, Offset: start + sub.off()}
				}
				expression = body[declarations:]
			}
		} else {
			sub.reset(body)
			var err error
			locals, err = localRuns.decode(&sub)
			if err != nil {
				return nil, rebaseDecodeError(err, start)
			}
			declarations = sub.off()
			if !sub.has() {
				return nil, &DecodeError{Code: ErrSectionSizeMismatch, Offset: start + sub.off()}
			}
			expression = body[declarations:]
		}
		if packBodies && len(expression) <= bodyChunkSize {
			if len(bodyChunk) < len(expression) {
				bodyChunk = make([]byte, min(bodyChunkSize, len(expression)+r.left()))
			}
			packed := bodyChunk[:len(expression):len(expression)]
			copy(packed, expression)
			bodyChunk = bodyChunk[len(expression):]
			expression = packed
		}
		out = append(out, Func{Locals: locals, LocalDeclBytes: uint32(declarations), BodyBytes: expression})
	}
	return out, nil
}

func (v *funcValidator) stepDirectControlImmediate(r *reader, opcode byte) (InstrKind, error) {
	switch opcode {
	case 0x05:
		return InstrInvalid, v.directElse()
	case 0x0b:
		return InstrInvalid, v.directEnd()
	}
	index, err := r.u32()
	if err != nil {
		return InstrInvalid, err
	}
	kind := InstrBr
	if opcode == 0x0d {
		kind = InstrBrIf
	}
	return kind, v.stepBranch(kind, index)
}
