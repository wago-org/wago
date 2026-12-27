// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"runtime"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func (dm *directModule) decodeDirectCustomSection(r *reader, mode customPayloadMode) error {
	if err := r.reserve(1, 512); err != nil {
		return err
	}
	name, err := r.name()
	if err != nil {
		return err
	}
	// Enforce the same payload budget even when the caller only needs to
	// validate. Structured decoders also reserve their exact containers.
	if err := r.reserve(uint64(r.left()), 2); err != nil {
		return err
	}
	payload, err := r.bytes(r.left())
	if err != nil {
		return err
	}
	firstName := name == "name" && !dm.seenName
	if firstName {
		ns, err := decodeOptionalNameSec(payload, r.budget)
		if err != nil {
			return err
		}
		dm.m.NameSec = ns
		dm.seenName = true
	}
	if name == branchHintSectionName {
		if dm.seenBranchHints || dm.seenCode {
			return &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
		}
		hints, err := decodeBranchHintSectionWithBudget(payload, r.budget)
		if err != nil {
			return rebaseDecodeError(err, r.off()-len(payload))
		}
		dm.m.BranchHints = hints
		dm.seenBranchHints = true
	}
	if mode == omitCustomPayloads {
		return nil
	}
	if mode == copyCustomPayloads {
		payload = append([]byte(nil), payload...)
	} else {
		payload = payload[:len(payload):len(payload)]
	}
	if firstName {
		dm.m.RawNameSecPayload = payload
	}
	dm.m.Customs = append(dm.m.Customs, CustomSec{Name: name, Data: payload})
	return nil
}

func decodeDirectTableSection(dm *directModule, r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	if err := reserveDecodedSlice[Table](r, n); err != nil {
		return err
	}
	capHint := boundedVecCap(n, r.left())
	dm.m.Tables = make([]Table, 0, capHint)
	if buildfeatures.ReferenceSignatures {
		dm.direct.tableHasInit = make([]bool, 0, capHint)
		dm.direct.tableInits = make([]directConstExpr, 0, capHint)
	}
	for i := uint32(0); i < n; i++ {
		if b, ok := r.peek(); ok && b == 0x40 {
			if !buildfeatures.ReferenceSignatures {
				return disabledInstruction("reference-types", r.off())
			}
			_, _ = r.byte()
			if b2, ok := r.peek(); !ok || b2 != 0x00 {
				return &DecodeError{Code: ErrInvalidType, Offset: r.off()}
			}
			_, _ = r.byte()
			tt, err := decodeTableType(r)
			if err != nil {
				return err
			}
			init, err := readDirectConstExprBytes(r)
			if err != nil {
				return err
			}
			dm.m.Tables = append(dm.m.Tables, Table{Type: tt})
			dm.direct.tableHasInit = append(dm.direct.tableHasInit, true)
			dm.direct.tableInits = append(dm.direct.tableInits, init)
			continue
		}
		tt, err := decodeTableType(r)
		if err != nil {
			return err
		}
		dm.m.Tables = append(dm.m.Tables, Table{Type: tt})
		if buildfeatures.ReferenceSignatures {
			dm.direct.tableHasInit = append(dm.direct.tableHasInit, false)
			dm.direct.tableInits = append(dm.direct.tableInits, directConstExpr{})
		}
	}
	return nil
}

func decodeDirectDataSectionInto(dm *directModule, r *reader, storage *CompilerDecodeScratch, compactData bool) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	if err := reserveDecodedSlice[Data](r, n); err != nil {
		return err
	}
	// Every data segment needs at least a flags byte and a payload-length
	// byte. Retain the conservative admission budget above, but allocate the
	// checked vector once instead of accumulating pointer-rich growth
	// buffers for modules with many segments.
	if uint64(n) > uint64(r.left()/2) {
		return &DecodeError{Code: ErrIndexOutOfBounds, Offset: r.off()}
	}
	useCompactData := compactData && uint64(len(r.data)) <= uint64(^uint32(0)) &&
		((runtime.GOARCH != "riscv64" && n >= 8) || (storage != nil && n >= 4096))
	if useCompactData {
		if storage != nil && uint64(cap(storage.compactData)) >= uint64(n) {
			dm.m.compactData = storage.compactData[:n]
		} else {
			dm.m.compactData = make([]compactDataRecord, n)
		}
		if storage != nil {
			storage.compactData = dm.m.compactData
		}
		dm.m.compactDataBytes = r.data
		for i := range dm.m.compactData {
			var rec compactDataRecord
			d, _, err := decodeDirectData(r, &rec)
			if err != nil {
				return err
			}
			rec.kind, rec.memory = d.Mode.Kind, uint32(d.Mode.Mem)
			dm.m.compactData[i] = rec
		}
		return nil
	}
	if storage != nil && storage.data != nil && uint64(cap(storage.data)) >= uint64(n) {
		dm.m.Data = storage.data[:n]
	} else {
		dm.m.Data = make([]Data, n)
	}
	if storage != nil {
		storage.data = dm.m.Data
	}
	for i := range dm.m.Data {
		d, off, err := decodeDirectData(r, nil)
		if err != nil {
			return err
		}
		if d.Mode.Kind == DataActive {
			d.Mode.Offset = directExpr(off)
		}
		dm.m.Data[i] = d
	}
	return nil
}

func decodeDirectData(r *reader, rec *compactDataRecord) (Data, directConstExpr, error) {
	flags, err := r.u32()
	if err != nil {
		return Data{}, directConstExpr{}, err
	}
	d := Data{}
	var off directConstExpr
	switch flags {
	case 0:
		if rec != nil {
			rec.offsetStart = uint32(r.off())
		}
		e, err := readDirectConstExprBytes(r)
		if err != nil {
			return d, off, err
		}
		off = e
		if rec != nil {
			rec.offsetEnd = uint32(r.off())
		}
		d.Mode = DataMode{Kind: DataActive}
	case 1:
		d.Mode = DataMode{Kind: DataPassive}
	case 2:
		mi, err := r.u32()
		if err != nil {
			return d, off, err
		}
		if rec != nil {
			rec.offsetStart = uint32(r.off())
		}
		e, err := readDirectConstExprBytes(r)
		if err != nil {
			return d, off, err
		}
		off = e
		if rec != nil {
			rec.offsetEnd = uint32(r.off())
		}
		d.Mode = DataMode{Kind: DataActive, Mem: MemIdx(mi)}
	default:
		return d, off, &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
	}
	n, err := r.u32()
	if err != nil {
		return d, off, err
	}
	if rec != nil {
		rec.initStart = uint32(r.off())
	}
	d.Init, err = r.bytes(int(n))
	if err != nil {
		return d, off, err
	}
	if rec != nil {
		rec.initEnd = uint32(r.off())
	}
	return d, off, nil
}

func decodeDirectElementSection(dm *directModule, r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	if err := reserveDecodedSlice[Elem](r, n); err != nil {
		return err
	}
	capHint := boundedVecCap(n, r.left())
	dm.m.Elements = make([]Elem, 0, capHint)
	dm.direct.elements = make([]directElem, 0, capHint)
	for i := uint32(0); i < n; i++ {
		var elem directElem
		if err := decodeDirectElem(r, &elem); err != nil {
			return err
		}
		dm.m.Elements = append(dm.m.Elements, Elem{
			Mode: ElemMode{Kind: elem.modeKind, Table: elem.table},
			Kind: ElemKind{Kind: elem.kind, Ref: elem.ref},
		})
		dm.direct.elements = append(dm.direct.elements, elem)
	}
	return nil
}

func decodeDirectElem(r *reader, de *directElem) error {
	flagOffset := r.off()
	flags, err := r.u32()
	if err != nil {
		return err
	}
	switch flags {
	case 0:
		off, err := readDirectConstExprBytes(r)
		if err != nil {
			return err
		}
		de.modeKind = ElemActive
		de.offset = off
		de.kind = ElemFuncs
		if err := readDirectFuncIdxSummary(r, de); err != nil {
			return err
		}
	case 1:
		if err := readElemKind(r); err != nil {
			return err
		}
		de.modeKind = ElemPassive
		de.kind = ElemFuncs
		if err := readDirectFuncIdxSummary(r, de); err != nil {
			return err
		}
	case 2:
		t, err := r.u32()
		if err != nil {
			return err
		}
		off, err := readDirectConstExprBytes(r)
		if err != nil {
			return err
		}
		if err := readElemKind(r); err != nil {
			return err
		}
		de.modeKind = ElemActive
		de.table = TableIdx(t)
		de.offset = off
		de.kind = ElemFuncs
		if err := readDirectFuncIdxSummary(r, de); err != nil {
			return err
		}
	case 3:
		if err := readElemKind(r); err != nil {
			return err
		}
		de.modeKind = ElemDeclarative
		de.kind = ElemFuncs
		if err := readDirectFuncIdxSummary(r, de); err != nil {
			return err
		}
	case 4, 5, 6, 7:
		if !buildfeatures.ReferenceSignatures {
			return disabledInstruction("reference-types", flagOffset)
		}
		return decodeDirectReferenceElem(r, flags, de)
	default:
		return &DecodeError{Code: ErrInvalidSection, Offset: r.off()}
	}
	return nil
}

func readDirectFuncIdxSummary(r *reader, de *directElem) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	de.elemLen = n
	if err := reserveDecodedSlice[FuncIdx](r, n); err != nil {
		return err
	}
	capHint := boundedVecCap(n, r.left())
	if uint64(n) <= uint64(r.left()) {
		capHint = int(n)
	}
	de.funcs = make([]FuncIdx, 0, capHint)
	for i := uint32(0); i < n; i++ {
		x, err := r.u32()
		if err != nil {
			return err
		}
		fi := FuncIdx(x)
		de.funcs = append(de.funcs, fi)
		if !de.hasFuncs || x > uint32(de.maxFunc) {
			de.hasFuncs = true
			de.maxFunc = fi
		}
	}
	return nil
}

// readDirectBranchLabels keeps the AST decoder's count, budget and error
// rules. The streamed validation step consumes the labels before the next
// instruction, so ordinary tables can share one worker-owned buffer.
func (v *funcValidator) readDirectBranchLabels(r *reader) ([]uint32, error) {
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	if err := reserveDecodedSlice[uint32](r, count); err != nil {
		return nil, err
	}
	labels := v.branchTableLabels[:0]
	if capacity := boundedVecCap(count, r.left()); labels == nil || cap(labels) < capacity {
		labels = make([]uint32, 0, capacity)
	}
	for range count {
		label, err := r.u32()
		if err != nil {
			return nil, err
		}
		labels = append(labels, label)
	}
	const maxRetainedLabels = 4096
	if cap(labels) <= maxRetainedLabels {
		v.branchTableLabels = labels[:0]
	}
	return labels, nil
}

func (v *funcValidator) directPushCtrl(k ctrlKind, in, out []ValType) error {
	if len(v.ctrls) >= maxInstructionNestingDepth {
		return &DecodeError{Code: ErrInstructionNestingLimitExceeded}
	}
	return v.pushCtrl(k, in, out)
}

func (v *funcValidator) directStartIf(bt BlockType) error {
	// Validate the immediate before the operand stack so an out-of-scope type
	// index is reported deterministically even when the condition is absent.
	ins, outs, err := v.blockSig(bt)
	if err != nil {
		return err
	}
	if err := v.popExpect(I32); err != nil {
		return err
	}
	return v.directPushCtrl(ctrlIf, ins, outs)
}

func (v *funcValidator) directElse() error {
	if len(v.ctrls) == 0 || v.top().kind != ctrlIf || v.top().ifSeenElse {
		return &DecodeError{Code: ErrInvalidInstruction}
	}
	// popCtrl verifies the then-arm produced exactly `out` and leaves the operand
	// stack at f.height + out. The region below f.height (everything outside the
	// if) is untouched by the then-arm, so the else-arm is opened by truncating to
	// f.height and re-pushing the block inputs — no whole-stack snapshot needed.
	f, err := v.popCtrl()
	if err != nil {
		return err
	}
	thenHeight := len(v.vals)
	v.vals = v.vals[:f.height]
	if len(v.ctrls) >= maxInstructionNestingDepth {
		return &DecodeError{Code: ErrInstructionNestingLimitExceeded}
	}
	v.ctrls = append(v.ctrls, ctrlFrame{kind: ctrlIf, in: f.in, out: f.out, height: f.height, initHeight: f.initHeight, ifSeenElse: true, ifThenHeight: thenHeight})
	v.pushAll(f.in)
	return nil
}

// stepDirectNumeric validates an immediate-free scalar stack effect in place.
// The common case replaces its operands with the result without repeatedly
// popping and pushing the same backing slice. The ordinary path retains exact
// error order and polymorphic-stack handling for underflow and mismatched types.
func (v *funcValidator) stepDirectNumeric(kind InstrKind) error {
	effect := opEffectFor(kind)
	input := effect.a.valType()
	output := input
	operands := 1
	switch effect.cat {
	case effBinary:
		operands = 2
	case effCompare:
		operands = 2
		output = I32
	case effTest:
		output = I32
	case effConv:
		output = effect.b.valType()
	case effUnary:
	default:
		return v.step(&Instruction{Kind: kind})
	}
	n := len(v.vals)
	if !v.constOnly && n-v.top().height >= operands {
		matched := true
		for i := n - operands; i < n; i++ {
			value := v.vals[i]
			if !value.unknown() && value.t != input {
				matched = false
				break
			}
		}
		if matched {
			result := n - operands
			v.vals = v.vals[:result+1]
			v.vals[result] = val{t: output}
			return nil
		}
	}
	return v.step(&Instruction{Kind: kind})
}

// stepDirectMemory preserves the ordinary memory/type check order while
// replacing a load's address in place or consuming a store's two operands.
func (v *funcValidator) stepDirectMemory(kind InstrKind, arg MemArg) error {
	effect := opEffectFor(kind)
	address, err := v.checkMemArg(arg, uint32(effect.align))
	if err != nil {
		return err
	}
	n := len(v.vals)
	height := v.top().height
	valueType := effect.a.valType()
	if effect.cat == effLoad {
		if n > height && (v.vals[n-1].unknown() || v.vals[n-1].t == address) {
			v.vals[n-1] = val{t: valueType}
			return nil
		}
		if err = v.popExpect(address); err != nil {
			return err
		}
		v.push(valueType)
		return nil
	}
	if n-height >= 2 && (v.vals[n-1].unknown() || v.vals[n-1].t == valueType) && (v.vals[n-2].unknown() || v.vals[n-2].t == address) {
		v.vals = v.vals[:n-2]
		return nil
	}
	if err = v.popExpect(valueType); err != nil {
		return err
	}
	return v.popExpect(address)
}

func (v *funcValidator) stepDirectCallImmediate(r *reader, opcode byte) (InstrKind, error) {
	index, err := r.u32()
	if err != nil {
		return InstrInvalid, err
	}
	ft, ok := v.funcType(index)
	if !ok {
		return InstrInvalid, v.verr(ErrUnknownFunc, "")
	}
	if err := v.popAll(ft.Params); err != nil {
		return InstrInvalid, err
	}
	if facts := v.analysisFacts(); facts != nil {
		for _, p := range ft.Params {
			if p.Kind() == ValVec {
				facts.Flags |= ValidatedFuncUsesSIMD
				break
			}
		}
		if facts.Flags&ValidatedFuncUsesSIMD == 0 {
			for _, res := range ft.Results {
				if res.Kind() == ValVec {
					facts.Flags |= ValidatedFuncUsesSIMD
					break
				}
			}
		}
	}
	if buildfeatures.TailCall != 0 && opcode == 0x12 {
		if !v.matchValTypes(ft.Results, v.ctrls[0].out) {
			return InstrInvalid, v.verr(ErrTypeMismatch, "return_call")
		}
		v.unreachable()
		return InstrReturnCall, nil
	}
	v.pushAll(ft.Results)
	return InstrCall, nil
}
